package runv3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
)

type errWriter struct {
	failAfter int
	written   int
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.written >= e.failAfter {
		return 0, errors.New("disk full")
	}
	e.written += len(p)
	return len(p), nil
}

func TestFileWriterReordersSegments(t *testing.T) {
	ch := make(chan Segment, 4)
	ch <- Segment{Index: 2, Data: []byte("CC")}
	ch <- Segment{Index: 0, Data: []byte("AA")}
	ch <- Segment{Index: 1, Data: []byte("BB")}
	close(ch)

	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	n, err := fileWriter(&wg, ch, &buf, 3, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 3 || buf.String() != "AABBCC" {
		t.Fatalf("got (%d, %q), want (3, %q)", n, buf.String(), "AABBCC")
	}
}

func TestFileWriterRejectsDuplicateAndOutOfRange(t *testing.T) {
	ch := make(chan Segment, 4)
	ch <- Segment{Index: 0, Data: []byte("AA")}
	ch <- Segment{Index: 0, Data: []byte("XX")}
	close(ch)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	if _, err := fileWriter(&wg, ch, &buf, 2, cancel); err == nil {
		t.Fatal("expected duplicate segment error")
	}
	if ctx.Err() == nil {
		t.Fatal("expected downloads context to be canceled on duplicate")
	}

	ch2 := make(chan Segment, 2)
	ch2 <- Segment{Index: 5, Data: []byte("ZZ")}
	close(ch2)
	wg.Add(1)
	if _, err := fileWriter(&wg, ch2, &buf, 2, nil); err == nil {
		t.Fatal("expected out-of-range segment error")
	}
}

func TestFileWriterPropagatesWriteErrorAndMissingSegment(t *testing.T) {
	ch := make(chan Segment, 2)
	ch <- Segment{Index: 0, Data: []byte("AA")}
	ch <- Segment{Index: 1, Data: []byte("BB")}
	close(ch)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	if _, err := fileWriter(&wg, ch, &errWriter{failAfter: 1}, 2, cancel); err == nil {
		t.Fatal("expected write error")
	}
	if ctx.Err() == nil {
		t.Fatal("expected downloads context to be canceled on write error")
	}

	ch2 := make(chan Segment, 2)
	ch2 <- Segment{Index: 0, Data: []byte("AA")}
	close(ch2)
	var buf bytes.Buffer
	wg.Add(1)
	if _, err := fileWriter(&wg, ch2, &buf, 2, nil); err == nil {
		t.Fatal("expected incomplete segment stitch error")
	}
}

func TestExtSongRetriesTransientAndRejectsPermanent(t *testing.T) {
	var transientCalls int32
	var notFoundCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky":
			n := atomic.AddInt32(&transientCalls, 1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Length", "5")
			_, _ = w.Write([]byte("hello"))
		case "/short":
			if atomic.AddInt32(&transientCalls, 1) == 3 {
				w.Header().Set("Content-Length", "10")
				_, _ = w.Write([]byte("12345"))
				return
			}
			w.Header().Set("Content-Length", "5")
			_, _ = w.Write([]byte("hello"))
		case "/missing":
			atomic.AddInt32(&notFoundCalls, 1)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	buf, err := extsong(context.Background(), srv.URL+"/flaky", nil)
	if err != nil {
		t.Fatalf("expected flaky request to succeed on retry, got: %v", err)
	}
	if buf.String() != "hello" || atomic.LoadInt32(&transientCalls) != 2 {
		t.Fatalf("unexpected flaky result: body=%q calls=%d", buf.String(), transientCalls)
	}

	buf, err = extsong(context.Background(), srv.URL+"/short", nil)
	if err != nil {
		t.Fatalf("expected short response to succeed on retry, got: %v", err)
	}
	if buf.String() != "hello" || atomic.LoadInt32(&transientCalls) != 4 {
		t.Fatalf("unexpected short result: body=%q calls=%d", buf.String(), transientCalls)
	}

	if _, err := extsong(context.Background(), srv.URL+"/missing", nil); err == nil {
		t.Fatal("expected 404 to fail")
	}
	if got := atomic.LoadInt32(&notFoundCalls); got != 1 {
		t.Fatalf("expected 404 not to be retried, got %d calls", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := extsong(ctx, srv.URL+"/flaky", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestExtractKidBase64RetriesAndHonorsContext(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		playlist := `#EXTM3U
#EXT-X-VERSION:6
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,QUJD",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.0,
seg0.m4s
`
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(playlist)))
		_, _ = w.Write([]byte(playlist))
	}))
	defer srv.Close()

	kid, fileURL, prefix, err := extractKidBase64WithContext(context.Background(), srv.URL+"/prog.m3u8", false)
	if err != nil {
		t.Fatalf("expected retry to succeed, got: %v", err)
	}
	if kid != "QUJD" || prefix != "data:text/plain;base64" || fileURL != srv.URL+"/init.mp4" {
		t.Fatalf("unexpected result: kid=%q prefix=%q url=%q", kid, prefix, fileURL)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("expected 2 attempts, got %d", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := extractKidBase64WithContext(ctx, srv.URL+"/prog.m3u8", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestResolveMVPlaylistPlanHandlesByteRangesAndAbsoluteURIs(t *testing.T) {
	base, _ := url.Parse("https://example.com/mv/1080p/prog.m3u8")
	playlist := []byte(`#EXTM3U
#EXT-X-VERSION:7
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,QUJD",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="/shared/init.mp4",BYTERANGE="100@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:500@100
media.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:400
media.mp4
#EXTINF:4.0,
https://cdn.example.net/abs/seg2.m4s
`)
	kid, prefix, segs, err := resolveMVPlaylistPlan(playlist, base, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if kid != "QUJD" || prefix != "data:text/plain;base64" {
		t.Fatalf("unexpected key info: kid=%q prefix=%q", kid, prefix)
	}
	if len(segs) != 4 {
		t.Fatalf("got %d segments (incl init), want 4", len(segs))
	}
	want := []MVSegment{
		{URL: "https://example.com/shared/init.mp4", Offset: 0, Limit: 100},
		{URL: "https://example.com/mv/1080p/media.mp4", Offset: 100, Limit: 500},
		{URL: "https://example.com/mv/1080p/media.mp4", Offset: 600, Limit: 400},
		{URL: "https://cdn.example.net/abs/seg2.m4s", Offset: 0, Limit: 0},
	}
	for i := range want {
		if segs[i] != want[i] {
			t.Fatalf("seg[%d] = %+v, want %+v", i, segs[i], want[i])
		}
	}

	disc := append(append([]byte{}, playlist...), []byte("#EXT-X-DISCONTINUITY\n#EXTINF:4.0,\nseg3.m4s\n")...)
	if _, _, _, err := resolveMVPlaylistPlan(disc, base, true); err == nil {
		t.Fatal("expected error for #EXT-X-DISCONTINUITY")
	}

	empty := []byte(`#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,QUJD"
#EXT-X-MAP:URI="init.mp4"
`)
	if _, _, _, err := resolveMVPlaylistPlan(empty, base, true); err == nil {
		t.Fatal("expected error for empty segments")
	}

	noKey := []byte(`#EXTM3U
#EXT-X-MAP:URI="init.mp4"
#EXTINF:4.0,
seg0.m4s
`)
	if _, _, _, err := resolveMVPlaylistPlan(noKey, base, true); err == nil {
		t.Fatal("expected error for missing key")
	}
}

func TestDownloadSegmentRangeAndEmptyPlan(t *testing.T) {
	payload := []byte("0123456789abcdefghij")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok-206":
			w.Header().Set("Content-Range", "bytes 5-9/20")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[5:10])
		case "/bad-206":
			w.Header().Set("Content-Range", "bytes 0-4/20")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[5:10])
		case "/ok-200":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload)
		}
	}))
	defer srv.Close()

	run := func(seg MVSegment) ([]byte, int32) {
		var wg sync.WaitGroup
		ch := make(chan Segment, 1)
		lim := make(chan struct{}, 1)
		lim <- struct{}{}
		var failed int32
		wg.Add(1)
		downloadSegment(context.Background(), seg, 0, &wg, ch, srv.Client(), lim, &failed)
		wg.Wait()
		close(ch)
		var out []byte
		for s := range ch {
			out = s.Data
		}
		return out, failed
	}

	if got, failed := run(MVSegment{URL: srv.URL + "/ok-206", Offset: 5, Limit: 5}); failed != 0 || string(got) != "56789" {
		t.Fatalf("ok-206 got (%q, failed=%d), want (\"56789\", 0)", got, failed)
	}
	if _, failed := run(MVSegment{URL: srv.URL + "/bad-206", Offset: 5, Limit: 5}); failed != 1 {
		t.Fatalf("bad-206 expected failure, got failed=%d", failed)
	}
	if got, failed := run(MVSegment{URL: srv.URL + "/ok-200", Offset: 10, Limit: 4}); failed != 0 || string(got) != "abcd" {
		t.Fatalf("ok-200 got (%q, failed=%d), want (\"abcd\", 0)", got, failed)
	}
	if err := ExtMvPlan(context.Background(), &MVDownloadPlan{Key: "1:aa"}, "/tmp/unused.mp4", nil); err == nil {
		t.Fatal("expected error for empty MVDownloadPlan")
	}
	if err := ExtMvData(context.Background(), "1:aa", "/tmp/unused.mp4", nil); err == nil {
		t.Fatal("expected error for empty ExtMvData")
	}
}
