package ampapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAmpGateEpochAware429(t *testing.T) {
	now := time.Unix(1000, 0)
	g := newAmpGate(4.0, 2.0)
	g.nowFn = func() time.Time { return now }
	g.sleepFn = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}

	e1, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e2, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// First 429 bumps penalty to 2s and increments epoch.
	if w := g.throttled(0, e1); w != 2*time.Second {
		t.Fatalf("first wait = %v, want 2s", w)
	}
	// Second 429 from the SAME pre-pause epoch must NOT double the penalty to 4s.
	if w := g.throttled(0, e2); w != 2*time.Second {
		t.Fatalf("stale epoch wait = %v, want 2s", w)
	}

	// A success from a stale epoch must NOT reset penalty.
	g.succeeded(e1)
	if g.penalty != 2*time.Second {
		t.Fatalf("stale succeeded reset penalty to %v", g.penalty)
	}

	// A request acquired in the new epoch DOES double penalty on another 429.
	e3, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if w := g.throttled(0, e3); w != 4*time.Second {
		t.Fatalf("new epoch wait = %v, want 4s", w)
	}

	// Retry-After overrides and caps at maxRetryAfter.
	e4, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if w := g.throttled(500*time.Second, e4); w != maxRetryAfter {
		t.Fatalf("capped Retry-After = %v, want %v", w, maxRetryAfter)
	}

	// Success in current epoch resets penalty back to 0.
	e5, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	g.succeeded(e5)
	if g.penalty != 0 {
		t.Fatalf("penalty = %v, want 0", g.penalty)
	}
}

func TestAmpGateRespectsContextCancel(t *testing.T) {
	now := time.Unix(1000, 0)
	g := newAmpGate(1.0, 1.0)
	g.nowFn = func() time.Time { return now }
	e, err := g.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	g.throttled(30*time.Second, e)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.acquire(ctx); err == nil {
		t.Fatal("expected context error while gate is paused")
	}
}

func TestAmpDoWithCatalogCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/v1/catalog/us/albums/1":
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":1}`))
		case "/v1/catalog/us/albums/404":
			w.Header().Set("Cache-Control", "max-age=60")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"err":"missing"}`))
		case "/v1/catalog/us/albums/nostore":
			w.Header().Set("Cache-Control", "no-store, max-age=60")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":2}`))
		default:
			w.Header().Set("Cache-Control", "max-age=60")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":3}`))
		}
	}))
	defer srv.Close()

	now := time.Unix(2000, 0)
	cache := newAmpResponseCache(8)
	cache.nowFn = func() time.Time { return now }

	do := func(path string, hdr map[string]string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := ampDoWith(srv.Client(), nil, cache, req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b)
	}

	// 200 cached
	code, body := do("/v1/catalog/us/albums/1", nil)
	if code != 200 || body != `{"ok":1}` {
		t.Fatalf("unexpected: %d %s", code, body)
	}
	code, body = do("/v1/catalog/us/albums/1", nil)
	if code != 200 || body != `{"ok":1}` || hits.Load() != 1 {
		t.Fatalf("expected cache hit (hits=%d): %d %s", hits.Load(), code, body)
	}

	// 404 cached
	hits.Store(0)
	code, _ = do("/v1/catalog/us/albums/404", nil)
	code2, _ := do("/v1/catalog/us/albums/404", nil)
	if code != 404 || code2 != 404 || hits.Load() != 1 {
		t.Fatalf("expected 404 cache hit (hits=%d): %d %d", hits.Load(), code, code2)
	}

	// Expires after TTL
	now = now.Add(61 * time.Second)
	do("/v1/catalog/us/albums/1", nil)
	if hits.Load() != 2 {
		t.Fatalf("expected refetch after expiry, hits=%d", hits.Load())
	}

	// no-store never cached
	hits.Store(0)
	do("/v1/catalog/us/albums/nostore", nil)
	do("/v1/catalog/us/albums/nostore", nil)
	if hits.Load() != 2 {
		t.Fatalf("expected no-store bypass, hits=%d", hits.Load())
	}

	// Media-User-Token never cached
	hits.Store(0)
	do("/v1/catalog/us/albums/1?mut=1", map[string]string{"Media-User-Token": "secret"})
	do("/v1/catalog/us/albums/1?mut=1", map[string]string{"Media-User-Token": "secret"})
	if hits.Load() != 2 {
		t.Fatalf("expected subscriber request bypass, hits=%d", hits.Load())
	}

	// Non-catalog path never cached
	hits.Store(0)
	do("/v1/play/assets", nil)
	do("/v1/play/assets", nil)
	if hits.Load() != 2 {
		t.Fatalf("expected non-catalog bypass, hits=%d", hits.Load())
	}
}
