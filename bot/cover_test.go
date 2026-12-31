package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"main/utils/structs"
)

func TestDetectCoverImageFormat(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00}
	if ext, mime, ok := detectCoverImageFormat(png); !ok || ext != "png" || mime != "image/png" {
		t.Fatalf("PNG detect failed: %q %q %v", ext, mime, ok)
	}
	jpg := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	if ext, mime, ok := detectCoverImageFormat(jpg); !ok || ext != "jpg" || mime != "image/jpeg" {
		t.Fatalf("JPEG detect failed: %q %q %v", ext, mime, ok)
	}
	if _, _, ok := detectCoverImageFormat([]byte("<html>error</html>")); ok {
		t.Fatal("HTML body must not be accepted as an image")
	}
	if _, _, ok := detectCoverImageFormat([]byte{0x89, 0x50}); ok {
		t.Fatal("truncated header must not be accepted")
	}
}

func TestBuildCoverCandidatesLadderAndFormatFallback(t *testing.T) {
	tpl := "https://is1-ssl.mzstatic.com/image/thumb/a.jpg/{w}x{h}bb.jpg"
	cands := buildCoverCandidates(tpl, "5000x5000", "png")
	if len(cands) < 10 {
		t.Fatalf("expected full size/format ladder, got %d candidates: %v", len(cands), cands)
	}
	if !strings.HasSuffix(cands[0], "/a.jpg/10000x10000-999.png") {
		t.Fatalf("first candidate should be 10k png preserving prefix, got %q", cands[0])
	}
	if !strings.HasSuffix(cands[1], "/a.jpg/10000x10000-999.jpg") {
		t.Fatalf("second candidate should fall back to jpg at 10k, got %q", cands[1])
	}
	foundSmall := false
	for _, u := range cands {
		if strings.HasSuffix(u, "/300x300bb.jpg") {
			foundSmall = true
			break
		}
	}
	if !foundSmall {
		t.Fatalf("expected ladder to step down to 300x300bb.jpg, got %v", cands)
	}
}

func TestWriteCoverWithConfigRejectsHTMLAndFallsBack(t *testing.T) {
	jpgPayload := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "10000x10000-999.png"):
			// Fake 200 HTML error page must be rejected.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>oops</html>"))
		case strings.Contains(r.URL.Path, "10000x10000-999.jpg"):
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(r.URL.Path, "300x300bb.jpg"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(jpgPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := &structs.ConfigSet{CoverFormat: "png", CoverSize: "5000x5000"}
	gotPath, err := writeCoverWithConfig(cfg, dir, "cover", srv.URL+"/{w}x{h}bb.jpg")
	if err != nil {
		t.Fatalf("writeCoverWithConfig failed: %v", err)
	}
	if filepath.Base(gotPath) != "cover.jpg" {
		t.Fatalf("expected fallback JPEG to be saved as cover.jpg, got %q", gotPath)
	}
	data, err := os.ReadFile(gotPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(jpgPayload) {
		t.Fatalf("unexpected cover bytes: %x", data)
	}
}
