package ampapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultGatePerSecond = 4.0
	defaultGateBurst     = 8.0
	defaultPenaltyMin    = 2 * time.Second
	defaultPenaltyMax    = 60 * time.Second
	maxRetryAfter        = 120 * time.Second

	defaultCacheMaxEntries = 256
	maxCacheableBodyBytes  = 8 << 20
	maxCacheTTL            = 5 * time.Minute
)

// ampGate paces amp-api requests with a monotonic token bucket and applies a
// global, epoch-aware pause whenever Apple returns HTTP 429 so a burst of
// concurrent 429s counts as one throttle event instead of jumping straight to
// the maximum backoff.
type ampGate struct {
	perSecond float64
	burst     float64
	nowFn     func() time.Time
	sleepFn   func(context.Context, time.Duration) error

	mu          sync.Mutex
	tokens      float64
	refilledAt  time.Time
	pausedUntil time.Time
	penalty     time.Duration
	epoch       uint64
}

func newAmpGate(perSecond, burst float64) *ampGate {
	now := time.Now()
	return &ampGate{
		perSecond:  perSecond,
		burst:      burst,
		nowFn:      time.Now,
		sleepFn:    sleepWithContext,
		tokens:     burst,
		refilledAt: now,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if ctx == nil {
		time.Sleep(d)
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *ampGate) acquire(ctx context.Context) (uint64, error) {
	for {
		if ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		g.mu.Lock()
		now := g.nowFn()
		if now.Before(g.pausedUntil) {
			wait := g.pausedUntil.Sub(now)
			g.mu.Unlock()
			if err := g.sleepFn(ctx, wait); err != nil {
				return 0, err
			}
			continue
		}
		elapsed := now.Sub(g.refilledAt).Seconds()
		if elapsed > 0 {
			g.tokens += elapsed * g.perSecond
			if g.tokens > g.burst {
				g.tokens = g.burst
			}
			g.refilledAt = now
		}
		if g.tokens >= 1.0 {
			g.tokens -= 1.0
			epoch := g.epoch
			g.mu.Unlock()
			return epoch, nil
		}
		waitSec := (1.0 - g.tokens) / g.perSecond
		wait := time.Duration(waitSec * float64(time.Second))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		g.mu.Unlock()
		if err := g.sleepFn(ctx, wait); err != nil {
			return 0, err
		}
	}
}

func (g *ampGate) throttled(retryAfter time.Duration, sentIn uint64) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sentIn >= g.epoch {
		if g.penalty <= 0 {
			g.penalty = defaultPenaltyMin
		} else {
			g.penalty *= 2
			if g.penalty > defaultPenaltyMax {
				g.penalty = defaultPenaltyMax
			}
		}
		g.epoch++
	}
	wait := g.penalty
	if retryAfter > 0 {
		wait = retryAfter
		if wait > maxRetryAfter {
			wait = maxRetryAfter
		}
	}
	until := g.nowFn().Add(wait)
	if until.After(g.pausedUntil) {
		g.pausedUntil = until
	}
	return wait
}

func (g *ampGate) succeeded(sentIn uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sentIn >= g.epoch {
		g.penalty = 0
	}
}

func parseRetryAfterHeader(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	return 0
}

type ampCacheEntry struct {
	statusCode int
	status     string
	proto      string
	protoMajor int
	protoMinor int
	header     http.Header
	body       []byte
	expiresAt  time.Time
}

// ampResponseCache caches public /v1/catalog/ GET responses honoring HTTP
// Cache-Control max-age directives (including 404s). Subscriber/playback
// endpoints are never cached.
type ampResponseCache struct {
	mu         sync.Mutex
	maxEntries int
	nowFn      func() time.Time
	entries    map[string]ampCacheEntry
}

func newAmpResponseCache(maxEntries int) *ampResponseCache {
	return &ampResponseCache{
		maxEntries: maxEntries,
		nowFn:      time.Now,
		entries:    make(map[string]ampCacheEntry),
	}
}

func (c *ampResponseCache) get(key string, req *http.Request) (*http.Response, bool) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return nil, false
	}
	if !c.nowFn().Before(entry.expiresAt) {
		delete(c.entries, key)
		c.mu.Unlock()
		return nil, false
	}
	c.mu.Unlock()

	return &http.Response{
		StatusCode:    entry.statusCode,
		Status:        entry.status,
		Proto:         entry.proto,
		ProtoMajor:    entry.protoMajor,
		ProtoMinor:    entry.protoMinor,
		Header:        entry.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(entry.body)),
		ContentLength: int64(len(entry.body)),
		Request:       req,
	}, true
}

func (c *ampResponseCache) put(key string, resp *http.Response, body []byte, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	if ttl > maxCacheTTL {
		ttl = maxCacheTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowFn()
	if len(c.entries) >= c.maxEntries {
		for k, e := range c.entries {
			if !now.Before(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			// Drop the soonest-to-expire quarter.
			dropTarget := c.maxEntries / 4
			if dropTarget < 1 {
				dropTarget = 1
			}
			for dropped := 0; dropped < dropTarget && len(c.entries) > 0; dropped++ {
				var oldestKey string
				var oldestExp time.Time
				first := true
				for k, e := range c.entries {
					if first || e.expiresAt.Before(oldestExp) {
						oldestKey = k
						oldestExp = e.expiresAt
						first = false
					}
				}
				delete(c.entries, oldestKey)
			}
		}
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	c.entries[key] = ampCacheEntry{
		statusCode: resp.StatusCode,
		status:     resp.Status,
		proto:      resp.Proto,
		protoMajor: resp.ProtoMajor,
		protoMinor: resp.ProtoMinor,
		header:     resp.Header.Clone(),
		body:       cp,
		expiresAt:  now.Add(ttl),
	}
}

func parseCacheControlMaxAge(cc string) time.Duration {
	if cc == "" {
		return 0
	}
	var maxAge int
	for _, part := range strings.Split(cc, ",") {
		p := strings.TrimSpace(strings.ToLower(part))
		switch p {
		case "no-store", "no-cache", "private":
			return 0
		}
		if strings.HasPrefix(p, "max-age=") {
			val := strings.Trim(strings.TrimPrefix(p, "max-age="), "\"")
			if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
				maxAge = secs
			}
		}
	}
	if maxAge <= 0 {
		return 0
	}
	d := time.Duration(maxAge) * time.Second
	if d > maxCacheTTL {
		return maxCacheTTL
	}
	return d
}

func isCacheableAmpRequest(req *http.Request) bool {
	if req == nil || req.URL == nil || req.Method != http.MethodGet {
		return false
	}
	if req.Header.Get("Media-User-Token") != "" {
		return false
	}
	return strings.HasPrefix(req.URL.Path, "/v1/catalog/")
}

var (
	defaultAmpGate  = newAmpGate(defaultGatePerSecond, defaultGateBurst)
	defaultAmpCache = newAmpResponseCache(defaultCacheMaxEntries)
)

// ampDo sends an amp-api request through the shared pacer, epoch-aware 429
// pause gate, and short-lived catalog response cache.
func ampDo(req *http.Request) (*http.Response, error) {
	return ampDoWith(httpClient, defaultAmpGate, defaultAmpCache, req)
}

func ampDoWith(client *http.Client, gate *ampGate, cache *ampResponseCache, req *http.Request) (*http.Response, error) {
	cacheable := cache != nil && isCacheableAmpRequest(req)
	var cacheKey string
	if cacheable {
		cacheKey = req.URL.String()
		if cached, ok := cache.get(cacheKey, req); ok {
			return cached, nil
		}
	}

	var epoch uint64
	if gate != nil {
		var err error
		epoch, err = gate.acquire(req.Context())
		if err != nil {
			return nil, err
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		if gate != nil {
			retryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"), gate.nowFn())
			gate.throttled(retryAfter, epoch)
		}
		return resp, nil
	}

	if gate != nil && resp.StatusCode < 500 {
		gate.succeeded(epoch)
	}

	if cacheable && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound) {
		if ttl := parseCacheControlMaxAge(resp.Header.Get("Cache-Control")); ttl > 0 && resp.Body != nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCacheableBodyBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				return nil, readErr
			}
			if len(body) <= maxCacheableBodyBytes {
				cache.put(cacheKey, resp, body, ttl)
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
		}
	}
	return resp, nil
}
