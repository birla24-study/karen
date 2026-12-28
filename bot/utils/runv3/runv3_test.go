package runv3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
