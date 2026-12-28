package wmclient

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/grafov/m3u8"
	"github.com/itouakirai/mp4ff/mp4"
)

func TestResolveSegmentKeyURIsInheritsActiveKey(t *testing.T) {
	contentKey := "skd://itunes.apple.com/content/key"
	segments := []*m3u8.MediaSegment{
		{Key: &m3u8.Key{URI: prefetchKey}},
		{Key: &m3u8.Key{URI: contentKey}},
		{},
		nil,
		{},
	}

	got := resolveSegmentKeyURIs(segments)
	want := []string{
		prefetchKey,
		contentKey,
		contentKey,
		"",
		contentKey,
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segment %d key = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestResolveSegmentKeyURIsHandlesMethodNone(t *testing.T) {
	contentKey := "skd://itunes.apple.com/content/key"
	segments := []*m3u8.MediaSegment{
		{Key: &m3u8.Key{Method: "SAMPLE-AES", URI: contentKey}},
		{},
		{Key: &m3u8.Key{Method: "NONE"}},
		{},
		{Key: &m3u8.Key{Method: "SAMPLE-AES", URI: contentKey}},
	}

	got := resolveSegmentKeyURIs(segments)
	want := []string{contentKey, contentKey, "", "", contentKey}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segment %d key = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestResolveSegmentByteRangesTracksOmittedOffsets(t *testing.T) {
	playlist := `#EXTM3U
#EXT-X-MAP:URI="init.mp4",BYTERANGE="100@0"
#EXTINF:6.0,
#EXT-X-BYTERANGE:500@100
media.mp4
#EXTINF:6.0,
#EXT-X-BYTERANGE:400
media.mp4
#EXTINF:6.0,
#EXT-X-BYTERANGE:300
media.mp4
#EXTINF:6.0,
#EXT-X-BYTERANGE:200@1000
media.mp4
`
	base, _ := url.Parse("https://example.com/audio/prog.m3u8")
	segs := []*m3u8.MediaSegment{
		{URI: "media.mp4"},
		{URI: "media.mp4"},
		{URI: "media.mp4"},
		{URI: "media.mp4"},
	}
	resolveSegmentByteRanges([]byte(playlist), base, segs)

	want := [][2]int64{
		{100, 500},
		{600, 400},
		{1000, 300},
		{1000, 200},
	}
	for i, w := range want {
		if segs[i].Offset != w[0] || segs[i].Limit != w[1] {
			t.Fatalf("segment %d range = %d@%d, want %d@%d", i, segs[i].Limit, segs[i].Offset, w[1], w[0])
		}
	}
}

func TestValidateContentRange(t *testing.T) {
	if err := validateContentRange("bytes 100-599/1000", 100, 500); err != nil {
		t.Fatalf("unexpected error for valid range: %v", err)
	}
	if err := validateContentRange("bytes 0-99/*", 0, 100); err != nil {
		t.Fatalf("unexpected error for wildcard total: %v", err)
	}
	cases := []struct {
		name   string
		header string
		offset int64
		limit  int64
	}{
		{"missing header", "", 0, 100},
		{"wrong start", "bytes 10-109/1000", 0, 100},
		{"wrong end", "bytes 0-98/1000", 0, 100},
		{"total too small", "bytes 0-99/99", 0, 100},
		{"malformed", "items 0-99/1000", 0, 100},
		{"overflow", "bytes 0-10/*", math.MaxInt64 - 5, 10},
	}
	for _, tc := range cases {
		if err := validateContentRange(tc.header, tc.offset, tc.limit); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestCheckPlaylistMapAndDiscontinuity(t *testing.T) {
	base, _ := url.Parse("https://example.com/audio/prog.m3u8")
	clean := `#EXTM3U
#EXT-X-DISCONTINUITY-SEQUENCE:0
#EXT-X-MAP:URI="init.mp4"
#EXTINF:6.0,
seg0.m4s
`
	segs := []*m3u8.MediaSegment{
		{URI: "seg0.m4s", Map: &m3u8.Map{URI: "init.mp4"}},
		{URI: "seg1.m4s", Map: &m3u8.Map{URI: "https://example.com/audio/init.mp4"}},
	}
	if err := checkPlaylistMapAndDiscontinuity([]byte(clean), base, segs); err != nil {
		t.Fatalf("unexpected error for clean playlist: %v", err)
	}

	disc := clean + "#EXT-X-DISCONTINUITY\n#EXTINF:6.0,\nseg1.m4s\n"
	if err := checkPlaylistMapAndDiscontinuity([]byte(disc), base, segs); err == nil {
		t.Fatal("expected error for #EXT-X-DISCONTINUITY")
	}

	changedMap := []*m3u8.MediaSegment{
		{URI: "seg0.m4s", Map: &m3u8.Map{URI: "init.mp4"}},
		{URI: "seg1.m4s", Map: &m3u8.Map{URI: "init2.mp4"}},
	}
	if err := checkPlaylistMapAndDiscontinuity([]byte(clean), base, changedMap); err == nil {
		t.Fatal("expected error for mid-stream EXT-X-MAP change")
	}
}

func buildTestInitBytes(t *testing.T, includeFree bool) []byte {
	t.Helper()
	init := mp4.CreateEmptyInit()
	init.AddEmptyTrack(48000, "audio", "und")
	var buf bytes.Buffer
	if err := init.Ftyp.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	if includeFree {
		free := mp4.NewFreeBox([]byte("pad!"))
		if err := free.Encode(&buf); err != nil {
			t.Fatal(err)
		}
	}
	if err := init.Moov.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseInitSegment(t *testing.T) {
	if _, err := parseInitSegment(nil); err == nil {
		t.Fatal("expected error for empty init")
	}
	init, err := parseInitSegment(buildTestInitBytes(t, true))
	if err != nil {
		t.Fatalf("expected init with free box to succeed, got: %v", err)
	}
	if len(init.Moov.Traks) != 1 {
		t.Fatalf("got %d tracks, want 1", len(init.Moov.Traks))
	}
	// Trailing moof should be rejected.
	frag, err := mp4.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	var bad bytes.Buffer
	bad.Write(buildTestInitBytes(t, false))
	if err := frag.Encode(&bad); err != nil {
		t.Fatal(err)
	}
	if _, err := parseInitSegment(bad.Bytes()); err == nil {
		t.Fatal("expected error for trailing moof in init segment")
	}
}

func TestValidateFragmentForTrack(t *testing.T) {
	frag, err := mp4.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	frag.AddFullSample(mp4.FullSample{
		Sample:     mp4.Sample{Dur: 1024, Size: 8},
		DecodeTime: 0,
		Data:       []byte("12345678"),
	})
	var raw bytes.Buffer
	if err := frag.Encode(&raw); err != nil {
		t.Fatal(err)
	}
	parsed, err := mp4.DecodeFile(&raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) != 1 {
		t.Fatalf("unexpected parsed segment structure")
	}
	f := parsed.Segments[0].Fragments[0]
	trex := &mp4.TrexBox{TrackID: 1}
	if err := validateFragmentForTrack(f, trex, 1, 0, 0); err != nil {
		t.Fatalf("unexpected error for valid fragment: %v", err)
	}
	// Single-track fragment without trex is valid (Apple ALAC often omits mvex/trex).
	if err := validateFragmentForTrack(f, nil, 1, 0, 0); err != nil {
		t.Fatalf("unexpected error for single-track fragment without trex: %v", err)
	}
	// Multi-track fragment without trex must fail so mp4ff cannot read the wrong traf.
	f.Moof.Trafs = append(f.Moof.Trafs, &mp4.TrafBox{Tfhd: mp4.CreateTfhd(2)})
	if err := validateFragmentForTrack(f, nil, 2, 0, 0); err == nil {
		t.Fatal("expected error when trex is nil on multi-track fragment")
	}
	f.Moof.Trafs = f.Moof.Trafs[:1]
	// Truncate mdat payload to verify bounds check catches it before GetFullSamples panics.
	f.Mdat.Data = f.Mdat.Data[:4]
	if err := validateFragmentForTrack(f, trex, 1, 0, 0); err == nil {
		t.Fatal("expected error for truncated mdat")
	}
}

func TestVerifySampleContinuity(t *testing.T) {
	okSamples := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 0},
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 1024},
	}
	if err := verifySampleContinuity(1, okSamples, false, 0, 48000, 0, 0); err != nil {
		t.Fatalf("unexpected error for initial fragment: %v", err)
	}
	nextSamples := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 2048},
	}
	if err := verifySampleContinuity(1, nextSamples, true, 2048, 48000, 1, 0); err != nil {
		t.Fatalf("unexpected error for contiguous fragment: %v", err)
	}
	// 1-tick rounding slack should pass.
	roundSamples := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 2049},
	}
	if err := verifySampleContinuity(1, roundSamples, true, 2048, 48000, 1, 0); err != nil {
		t.Fatalf("unexpected error for 1-tick rounding: %v", err)
	}
	// Gap (dropped frame) should fail.
	gapSamples := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 3072},
	}
	if err := verifySampleContinuity(1, gapSamples, true, 2048, 48000, 1, 0); err == nil {
		t.Fatal("expected error for decode-time gap")
	}
	// Overlap / tfdt reset to 0 should fail.
	resetSamples := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 0},
	}
	if err := verifySampleContinuity(1, resetSamples, true, 2048, 48000, 1, 0); err == nil {
		t.Fatal("expected error for decode-time overlap/reset")
	}
	// Intra-fragment discontinuity should fail.
	badInner := []mp4.FullSample{
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 0},
		{Sample: mp4.Sample{Dur: 1024}, DecodeTime: 2048},
	}
	if err := verifySampleContinuity(1, badInner, false, 0, 48000, 0, 0); err == nil {
		t.Fatal("expected error for intra-fragment discontinuity")
	}
}

func TestVerifyStitchedDurations(t *testing.T) {
	ts := map[uint32]uint32{1: 48000, 2: 48000}
	// Both tracks exact (240s).
	if err := verifyStitchedDurations([]uint32{1, 2}, ts, map[uint32]uint64{1: 240 * 48000, 2: 240 * 48000}, 240); err != nil {
		t.Fatalf("unexpected error for exact durations: %v", err)
	}
	// Missing 6s segment on a 240s track must fail (old 5% tolerance allowed 12s).
	if err := verifyStitchedDurations([]uint32{1}, ts, map[uint32]uint64{1: 234 * 48000}, 240); err == nil {
		t.Fatal("expected error for 6s missing segment on 240s track")
	}
	// Second track incomplete must also fail (old loop broke after track 1).
	if err := verifyStitchedDurations([]uint32{1, 2}, ts, map[uint32]uint64{1: 240 * 48000, 2: 230 * 48000}, 240); err == nil {
		t.Fatal("expected error when second track is incomplete")
	}
	// Over-length track must fail.
	if err := verifyStitchedDurations([]uint32{1}, ts, map[uint32]uint64{1: 250 * 48000}, 240); err == nil {
		t.Fatal("expected error for oversized track")
	}
	if err := verifyStitchedDurations(nil, ts, nil, 10); err == nil {
		t.Fatal("expected error for empty trackOrder")
	}
}

func TestDownloadBytesWithRetryValidatesContentRangeAndLength(t *testing.T) {
	payload := []byte("0123456789abcdefghij")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-cr":
			w.Header().Set("Content-Range", "bytes 0-4/20")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[5:10])
		case "/ok-cr":
			w.Header().Set("Content-Range", "bytes 5-9/20")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[5:10])
		case "/ok-200-fallback":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if _, err := downloadBytesRange(context.Background(), srv.URL+"/bad-cr", 5, 5); err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatalf("expected Content-Range error, got %v", err)
	}
	got, err := downloadBytesRange(context.Background(), srv.URL+"/ok-cr", 5, 5)
	if err != nil || string(got) != "56789" {
		t.Fatalf("ok-cr got (%q, %v), want (%q, nil)", got, err, "56789")
	}
	got, err = downloadBytesRange(context.Background(), srv.URL+"/ok-200-fallback", 5, 5)
	if err != nil || string(got) != "56789" {
		t.Fatalf("ok-200-fallback got (%q, %v), want (%q, nil)", got, err, "56789")
	}
}
