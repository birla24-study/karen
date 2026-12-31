package main

import (
	"strings"
	"testing"
)

func TestTrackBestQualityBucket(t *testing.T) {
	repReal := &trackQualityReport{
		stereo:     &trackQuality{Format: "alac", BitDepth: 24, SampleRate: 192000},
		stereoReal: &trackQuality{Format: "alac", BitDepth: 24, SampleRate: 48000},
		atmos:      &trackQuality{Format: "ec+3", BitRate: 768000, IsAtmos: true},
	}
	if got := trackBestQualityBucket(repReal, nil); got != "ALAC 24-bit/48 kHz" {
		t.Fatalf("expected real ALAC bucket, got %q", got)
	}

	repAtmosOnly := &trackQualityReport{
		atmos: &trackQuality{Format: "ec+3", BitRate: 768000, IsAtmos: true},
	}
	if got := trackBestQualityBucket(repAtmosOnly, nil); got != "Atmos 768 kbps" {
		t.Fatalf("expected Atmos bucket, got %q", got)
	}

	if got := trackBestQualityBucket(nil, []string{"lossless"}); got != "Lossless" {
		t.Fatalf("expected audioTraits fallback, got %q", got)
	}

	if got := trackBestQualityBucket(nil, nil); got != "Unknown" {
		t.Fatalf("expected Unknown fallback, got %q", got)
	}
}

func TestQualityCompositionFormat(t *testing.T) {
	comp := newQualityComposition()
	if got := comp.format(); got != "" {
		t.Fatalf("expected empty format for 0 tracks, got %q", got)
	}

	inflatedRep := &trackQualityReport{
		stereo:     &trackQuality{Format: "alac", BitDepth: 24, SampleRate: 192000},
		stereoReal: &trackQuality{Format: "alac", BitDepth: 24, SampleRate: 48000},
		atmos:      &trackQuality{Format: "ec+3", BitRate: 768000, IsAtmos: true},
	}
	cdRep := &trackQualityReport{
		stereo: &trackQuality{Format: "alac", BitDepth: 16, SampleRate: 44100},
	}

	// 4 total: 2x 24/48 (50.0%, 1 inflated + 1 Atmos), 1x 16/44.1 (25.0%), 1x Unknown (25.0%)
	comp.record(inflatedRep, nil)
	comp.record(&trackQualityReport{stereo: &trackQuality{Format: "alac", BitDepth: 24, SampleRate: 48000}}, nil)
	comp.record(cdRep, nil)
	comp.record(nil, nil)

	out := comp.format()
	wantParts := []string{
		"Quality composition:",
		"• ALAC 24-bit/48 kHz: 2 (50.0%)",
		"• ALAC 16-bit/44.1 kHz: 1 (25.0%)",
		"• Unknown: 1 (25.0%)",
		"• Dolby Atmos available: 1 (25.0%)",
		"• Inflated hi-res flagged (⚠️): 1 (25.0%)",
	}
	for _, want := range wantParts {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in composition output:\n%s", want, out)
		}
	}
	// Verify tie-breaking order: ALAC 16-bit/44.1 kHz before Unknown.
	idxCD := strings.Index(out, "ALAC 16-bit/44.1 kHz")
	idxUnk := strings.Index(out, "Unknown")
	if idxCD > idxUnk {
		t.Fatalf("expected ALAC 16-bit/44.1 kHz before Unknown in output:\n%s", out)
	}
}
