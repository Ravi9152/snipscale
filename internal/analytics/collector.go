package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/snipscale/snipscale/internal/metrics"
	"github.com/snipscale/snipscale/internal/store"
)

// Broker fans out live ClickEvents to connected SSE dashboard clients.
type Broker struct {
	mu      sync.RWMutex
	clients map[chan store.ClickEvent]struct{}
}

// NewBroker constructs a live event pub/sub hub.
func NewBroker() *Broker {
	return &Broker{
		clients: make(map[chan store.ClickEvent]struct{}),
	}
}

// Subscribe registers a buffered client channel and returns an unsubscribe func.
func (b *Broker) Subscribe() (<-chan store.ClickEvent, func()) {
	ch := make(chan store.ClickEvent, 64)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()

	return ch, func() {
		b.mu.Lock()
		if _, ok := b.clients[ch]; ok {
			delete(b.clients, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// Publish performs non-blocking fan-out so slow browser tabs never stall redirects.
func (b *Broker) Publish(ev store.ClickEvent) {
	b.mu.RLock()
	for ch := range b.clients {
		select {
		case ch <- ev:
		default:
		}
	}
	b.mu.RUnlock()
}

// Collector decouples the hot redirect path from PostgreSQL analytics writes
// using a bounded buffered channel, batch flushes, and graceful shutdown draining.
type Collector struct {
	repo          store.Repository
	metrics       *metrics.Registry
	broker        *Broker
	logger        *slog.Logger
	salt          string
	ch            chan store.ClickEvent
	batchSize     int
	flushInterval time.Duration
	workers       int
	wg            sync.WaitGroup
	stopOnce      sync.Once
	done          chan struct{}
}

// NewCollector creates an async click analytics collector.
func NewCollector(
	repo store.Repository,
	m *metrics.Registry,
	broker *Broker,
	logger *slog.Logger,
	salt string,
	bufferSize, batchSize, workers int,
	flushInterval time.Duration,
) *Collector {
	if workers <= 0 {
		workers = 1
	}
	return &Collector{
		repo:          repo,
		metrics:       m,
		broker:        broker,
		logger:        logger,
		salt:          salt,
		ch:            make(chan store.ClickEvent, bufferSize),
		batchSize:     batchSize,
		flushInterval: flushInterval,
		workers:       workers,
		done:          make(chan struct{}),
	}
}

// Start launches background batch-flush worker goroutines.
func (c *Collector) Start() {
	for i := 0; i < c.workers; i++ {
		c.wg.Add(1)
		go c.runWorker(i)
	}
}

// Stop signals workers to drain buffered events and waits for completion.
func (c *Collector) Stop(ctx context.Context) {
	c.stopOnce.Do(func() {
		close(c.done)
		finished := make(chan struct{})
		go func() {
			c.wg.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-ctx.Done():
			c.logger.Warn("analytics collector shutdown timed out before full drain")
		}
	})
}

// Record parses metadata and enqueues a click without blocking the caller.
func (c *Collector) Record(shortCode, clientIP, userAgent, referrer string, cacheHit bool) {
	device, browser, osName := ParseUserAgent(userAgent)
	ev := store.ClickEvent{
		ShortCode:  shortCode,
		ClickedAt:  time.Now().UTC(),
		IPHash:     HashIP(clientIP, c.salt),
		Referrer:   NormalizeReferrer(referrer),
		DeviceType: device,
		Browser:    browser,
		OS:         osName,
		CacheHit:   cacheHit,
	}

	// Broadcast immediately to live dashboard SSE streams.
	if c.broker != nil {
		c.broker.Publish(ev)
	}

	select {
	case c.ch <- ev:
		c.metrics.AnalyticsEnqueued.Add(1)
	default:
		// Shed analytics load instead of hurting redirect latency.
		c.metrics.AnalyticsDropped.Add(1)
	}
}

func (c *Collector) runWorker(id int) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.flushInterval)
	defer ticker.Stop()

	batch := make([]store.ClickEvent, 0, c.batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.repo.InsertClickBatch(ctx, batch)
		cancel()
		if err != nil {
			c.metrics.AnalyticsFlushErrs.Add(1)
			c.logger.Error("failed to flush click analytics batch",
				"worker", id, "count", len(batch), "err", err)
		} else {
			c.metrics.AnalyticsFlushed.Add(uint64(len(batch)))
		}
		batch = batch[:0]
	}

	for {
		select {
		case ev := <-c.ch:
			batch = append(batch, ev)
			if len(batch) >= c.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-c.done:
			// Drain remaining queued events before exiting.
			for {
				select {
				case ev := <-c.ch:
					batch = append(batch, ev)
					if len(batch) >= c.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// HashIP produces a privacy-preserving 16-hex-char salted SHA-256 fingerprint.
func HashIP(ip, salt string) string {
	sum := sha256.Sum256([]byte(salt + ":" + ip))
	return hex.EncodeToString(sum[:8])
}

// NormalizeReferrer extracts a clean source label from an HTTP Referer header.
func NormalizeReferrer(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "Direct"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "Direct"
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	if len(host) > 120 {
		host = host[:120]
	}
	return host
}

// ParseUserAgent performs fast zero-allocation-friendly device/browser/OS classification.
func ParseUserAgent(ua string) (device, browser, osName string) {
	lower := strings.ToLower(ua)
	if lower == "" {
		return "Desktop", "Unknown", "Unknown"
	}

	// Device
	switch {
	case strings.Contains(lower, "bot") || strings.Contains(lower, "crawl") ||
		strings.Contains(lower, "spider") || strings.Contains(lower, "curl") ||
		strings.Contains(lower, "wget") || strings.Contains(lower, "python-requests") ||
		strings.Contains(lower, "go-http-client") || strings.Contains(lower, "httpie"):
		device = "API / Bot"
	case strings.Contains(lower, "ipad") || strings.Contains(lower, "tablet"):
		device = "Tablet"
	case strings.Contains(lower, "mobile") || strings.Contains(lower, "android") ||
		strings.Contains(lower, "iphone"):
		device = "Mobile"
	default:
		device = "Desktop"
	}

	// Browser
	switch {
	case strings.Contains(lower, "curl"):
		browser = "curl"
	case strings.Contains(lower, "edg/"):
		browser = "Edge"
	case strings.Contains(lower, "opr/") || strings.Contains(lower, "opera"):
		browser = "Opera"
	case strings.Contains(lower, "chrome") && !strings.Contains(lower, "chromium"):
		browser = "Chrome"
	case strings.Contains(lower, "firefox"):
		browser = "Firefox"
	case strings.Contains(lower, "safari") && !strings.Contains(lower, "chrome"):
		browser = "Safari"
	case strings.Contains(lower, "go-http-client"):
		browser = "Go HTTP"
	default:
		browser = "Other"
	}

	// OS
	switch {
	case strings.Contains(lower, "iphone") || strings.Contains(lower, "ipad"):
		osName = "iOS"
	case strings.Contains(lower, "android"):
		osName = "Android"
	case strings.Contains(lower, "windows"):
		osName = "Windows"
	case strings.Contains(lower, "mac os") || strings.Contains(lower, "macintosh"):
		osName = "macOS"
	case strings.Contains(lower, "linux"):
		osName = "Linux"
	default:
		osName = "Other"
	}

	return device, browser, osName
}
