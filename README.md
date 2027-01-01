# SnipScale — Scalable URL Shortener, Sliding-Window Rate Limiter & Live Analytics

[![CI](https://github.com/Ravi9152/snipscale/actions/workflows/ci.yml/badge.svg)](https://github.com/Ravi9152/snipscale/actions/workflows/ci.yml)

> **Live Demo:** [https://snipscale-2e5s3ywq4a-as.a.run.app](https://snipscale-2e5s3ywq4a-as.a.run.app) *(Google Cloud Run Starter Tier: `STORAGE_BACKEND=firestore` + `CACHE_BACKEND=memory`, single instance; seeded baseline demo data is clearly labeled)*

Production-style URL shortening and traffic-control platform engineered in **Go 1.25**, **Redis 7**, **PostgreSQL 16**, **Firestore Enterprise**, and **GitHub Actions CI/CD**. Designed to demonstrate real-world High-Level Design (HLD), concurrency safety, caching resilience, API security, and automated DevOps pipelines.

---

## Screenshots

| Analytics Dashboard (Desktop) | Live Cloud Run Mobile View (390px) |
| :---: | :---: |
| ![SnipScale Analytics Dashboard](docs/images/dashboard-desktop.png) | ![SnipScale Mobile View](docs/images/dashboard-mobile.png) |

**Sliding-Window Rate Limiter Lab — Live `HTTP 200 → 429` Burst Proof**

![SnipScale Rate Limiter Burst Test](docs/images/rate-limiter-burst.png)

---

## Key Highlights

- **Collision-Free, Non-Sequential Base62 Short Codes** — PostgreSQL sequence IDs pass through a bijective **4-round balanced Feistel permutation** over a 40-bit domain (`2^40 ≈ 1.1 trillion` IDs) before encoding to fixed-width 7-char Base62 (`62^7 ≈ 3.5 trillion`). Mathematically zero collisions, zero DB retry loops, and unguessable short codes.
- **High-Read Redis Cache-Aside Layer** — Sub-millisecond redirect resolution protected against all three classic caching failure modes:
  - **Cache Penetration**: negative caching (`__SNIP_NOT_FOUND__`, 30s TTL) shields PostgreSQL from random invalid-code scans.
  - **Cache Avalanche**: `±10%` TTL jitter prevents simultaneous mass expiration.
  - **Cache Stampede**: `golang.org/x/sync/singleflight` coalesces concurrent misses for a cold viral link into a single DB query.
- **Atomic Redis Lua Sliding-Window Rate Limiter** — Single-roundtrip Lua script (`ZREMRANGEBYSCORE` → `ZCARD` → `ZADD` → `PEXPIRE`) executed with **Redis server `TIME`** so multiple stateless API replicas share one authoritative clock. Unique `timestamp_ns:seq` members prevent same-millisecond collisions. Returns standards-compliant **HTTP 429 Too Many Requests** with `Retry-After` and `X-RateLimit-*` headers.
- **Non-Blocking Async Analytics + Live SSE Dashboard** — Redirects never wait for analytics writes; click events enter a bounded Go channel drained by batch-insert workers into PostgreSQL (with graceful flush on `SIGTERM`) and simultaneously stream to the embedded dashboard via **Server-Sent Events (SSE)**.
- **Production Observability & Security** — Strict URL validation (`http`/`https` only, blocks `javascript:`/`data:` and optional private/loopback SSRF hosts), CSP & security headers, salted SHA-256 IP hashing, structured JSON logs (`log/slog`), `/healthz`, `/readyz`, and Prometheus `/metrics`.
- **Automated GitHub Actions CI/CD** — `ci.yml` runs `gofmt`, `go vet`, `-race` unit + Redis/Postgres integration tests, benchmarks, multi-stage Docker build, and **Trivy** vulnerability scanning; `cd.yml` publishes to **GHCR**, triggers deploy webhooks, and executes post-deploy readiness checks.

---

## High-Level Architecture (HLD)

```mermaid
flowchart LR
    Client["Browser / API Client"] -->|HTTP / SSE| MW["Middleware Stack\nRequestID · Security Headers · CORS\nStructured JSON Logs · Metrics"]
    MW --> RL["Redis Sliding-Window\nRate Limiter (Lua Script)"]
    RL -->|"HTTP 429 + Retry-After"| Client
    RL -->|"Allowed"| API["Go 1.24 HTTP API\n(net/http ServeMux)"]

    API -->|"POST /api/v1/links"| F["4-Round Feistel +\nBase62 Encoder"]
    F --> PG[("PostgreSQL 16\nlinks + click_events")]
    API -->|"Warm Cache"| R[("Redis 7\nCache-Aside + Neg Cache")]

    API -->|"GET /{code}"| R
    R -->|"Cache HIT (~sub-ms)"| API
    R -->|"MISS + Singleflight"| PG

    API -.->|"Non-blocking chan"| W["Async Batch Worker Pool\n(flush every 500ms / 50 rows)"]
    W --> PG
    API -.->|"Pub/Sub"| SSE["SSE Live Broker\n(/api/v1/events)"]
    SSE -.->|"Live Clicks"| Dash["Embedded Analytics Dashboard"]
```

---

## Quick Start (One Command)

```bash
git clone https://github.com/Ravi9152/snipscale.git
cd snipscale
docker compose up --build -d
```

Open:
- **Live Analytics Dashboard & Rate-Limit Lab**: [http://localhost:8080](http://localhost:8080)
- **Prometheus Metrics**: [http://localhost:8080/metrics](http://localhost:8080/metrics)
- **Readiness Probe**: [http://localhost:8080/readyz](http://localhost:8080/readyz)

Run the end-to-end verification + HTTP 429 burst demo script:
```bash
./scripts/loadtest.sh http://localhost:8080
```

Stop and remove volumes:
```bash
make docker-down
```

---

## REST API Reference

| Method | Endpoint | Rate Policy | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/links` | `15 req / 1m` | Shorten a URL (auto Feistel+Base62 or `custom_alias` + optional `expires_in`) |
| `GET` | `/{code}` | `120 req / 1m` | Redirect (`302 Found`) via Redis cache-aside (`X-Cache: HIT\|MISS`) |
| `GET` | `/api/v1/links` | `60 req / 1m` | Paginated link listing with `?q=` search |
| `GET` | `/api/v1/links/{code}` | `60 req / 1m` | Link metadata |
| `DELETE` | `/api/v1/links/{code}` | `15 req / 1m` | Delete link from PostgreSQL and invalidate Redis key |
| `GET` | `/api/v1/links/{code}/analytics?range=24h` | `60 req / 1m` | Time-series, unique visitors, cache hit %, device/browser/referrer breakdown |
| `GET` | `/api/v1/overview?range=1h\|24h\|7d` | `60 req / 1m` | Dashboard KPIs, traffic series, top links, runtime metrics |
| `GET` | `/api/v1/events` | Streaming | Server-Sent Events (SSE) live click stream |
| `GET` | `/api/v1/ratelimit/status` | Unthrottled | Peek current caller's sliding-window quota usage |
| `POST` | `/api/v1/ratelimit/probe` | `10 req / 15s` | Interactive burst-test endpoint to trigger HTTP 429 |
| `POST` | `/api/v1/ratelimit/reset` | Unthrottled | Reset caller's `burst_probe` sliding window |
| `GET` | `/healthz` | Unthrottled | Liveness probe |
| `GET` | `/readyz` | Unthrottled | PostgreSQL + Redis readiness probe |
| `GET` | `/metrics` | Unthrottled | Prometheus text exposition metrics |

### Example: Create & Verify Cache HIT

```bash
curl -s -X POST http://localhost:8080/api/v1/links \
  -H "Content-Type: application/json" \
  -d '{"url":"https://go.dev/doc/","custom_alias":"go-docs","expires_in":"7d"}'

curl -i http://localhost:8080/go-docs
# HTTP/1.1 302 Found
# Location: https://go.dev/doc/
# X-Cache: HIT
# X-RateLimit-Limit: 120
# X-RateLimit-Remaining: 119
```

---

## Development & Testing

```bash
make build             # Compile static binary into bin/snipscale
make test-race         # Run unit tests with Go race detector & coverage
make test-integration  # Run Redis Lua sliding-window concurrency tests
make bench             # Run Base62 Feistel encoding benchmark
make vet               # Static analysis
```

---

## Project Structure

```text
snipscale/
├── cmd/server/
│   ├── main.go                 # Startup wiring, demo seeder, graceful shutdown
│   └── web/                    # Embedded Live Analytics Dashboard (HTML/CSS/JS)
├── internal/
│   ├── analytics/              # Non-blocking async batch worker + SSE broker + UA parser
│   ├── api/                    # Go 1.22+ ServeMux router, handlers, URL security validation
│   ├── base62/                 # 4-round Feistel bijective Base62 codec + benchmarks
│   ├── cache/                  # Redis cache-aside, negative caching, jitter, singleflight
│   ├── config/                 # 12-factor environment configuration
│   ├── metrics/                # Lock-free atomic + Prometheus text exporter
│   ├── middleware/             # RequestID, CSP headers, CORS, recovery, logs, HTTP 429 RL
│   ├── ratelimit/              # Atomic Redis Lua sliding-window rate limiter
│   └── store/                  # PostgreSQL pgxpool store + embedded SQL migrations
├── .github/workflows/
│   ├── ci.yml                  # Auto-test (Redis+Postgres services), Docker build, Trivy scan
│   └── cd.yml                  # GHCR publish, webhook deploy, post-deploy readiness smoke test
├── scripts/loadtest.sh         # CLI verification & HTTP 429 burst demo
├── Dockerfile                  # Hardened multi-stage Alpine non-root image
├── docker-compose.yml          # Full stack orchestration
└── Makefile
```

---

## System Design Trade-Offs (Interview Talking Points)

1. **Why Feistel + Base62 instead of random strings or MD5 hashing?**
   Random codes require collision-check retries under high write load; MD5 truncation risks birthday-paradox collisions. A 4-round Feistel bijection over a DB sequence guarantees zero collisions in O(1) while hiding creation counts from scrapers.
2. **Why `302 Found` instead of `301 Moved Permanently`?**
   `301` tells browsers to cache redirects permanently, bypassing the server and breaking click analytics and link expiration. `302` (configurable via `REDIRECT_STATUS_CODE`) ensures every click hits Redis and records accurate telemetry.
3. **Why Sliding-Window Log (Lua) over Fixed-Window Counter?**
   Fixed windows allow `2×` traffic spikes right across window boundaries (e.g., 10 req at `00:59` + 10 req at `01:01`). A Redis sorted-set sliding window executed atomically inside Lua eliminates boundary bursts and clock skew across replicas (via Redis `TIME`).
4. **Why fail-open (`RATE_LIMIT_FAIL_OPEN=true`)?**
   If Redis temporarily blips, legitimate redirect traffic stays available (graceful degradation) while alerting on `snipscale_cache_errors_total` — configurable to fail-closed for strict security endpoints.

---

## Resume Bullet Points

Copy and customize with your GitHub link and measured local benchmark numbers:

> **SnipScale — Scalable URL Shortener & Rate Limiter** | *Go, Redis, PostgreSQL, Docker, GitHub Actions*
> - Engineered a collision-free URL shortener in **Go** using a **4-round bijective Feistel permutation + Base62 encoding** (`1.1T` non-sequential IDs), eliminating database retry loops and preventing sequential enumeration.
> - Implemented a **Redis cache-aside layer** with negative caching, `±10%` TTL jitter, and `singleflight` request coalescing to mitigate cache penetration, avalanche, and stampede under concurrent reads.
> - Built an atomic **Redis Lua sliding-window rate limiter** using Redis server `TIME` and unique sorted-set members, enforcing **HTTP 429** throttling with `Retry-After` headers across concurrent bursts with zero race conditions.
> - Decoupled redirect latency from **PostgreSQL** writes via an async buffered batch worker pool and **Server-Sent Events (SSE)** hub, powering a real-time click analytics dashboard and Prometheus `/metrics` endpoint.
> - Automated CI/CD with **GitHub Actions** (race-detector integration tests against containerized Redis/PostgreSQL, **Trivy** image scans, GHCR publishing, and post-deploy readiness checks) and hardened multi-stage **Docker** builds.
