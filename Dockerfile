# syntax=docker/dockerfile:1.7

# --- Stage 1: Build static Go binary ---
FROM golang:1.24-alpine AS builder

RUN apk add --no-cache ca-certificates git

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/snipscale ./cmd/server

# --- Stage 2: Minimal hardened runtime ---
FROM alpine:3.21 AS runtime

RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -S snipscale && \
    adduser -S -G snipscale -u 10001 snipscale

WORKDIR /app
COPY --from=builder /out/snipscale /app/snipscale

USER snipscale:snipscale

EXPOSE 8080

HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1

ENTRYPOINT ["/app/snipscale"]
