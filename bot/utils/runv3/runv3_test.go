package runv3

import (
	"bytes"
	"context"
	"errors"
	"sync"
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
