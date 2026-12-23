package wmclient

import (
	"net/url"
	"testing"

	"github.com/grafov/m3u8"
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
