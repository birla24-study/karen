package main

import (
	"context"
	"errors"
	"testing"
)

func TestParseMediaProbeJSONAndCheckMuxedMVProbe(t *testing.T) {
	raw := []byte(`{
		"streams": [
			{"codec_type": "video", "duration": "180.000000"},
			{"codec_type": "audio", "duration": "12.500000"}
		],
		"format": {"duration": "180.000000"}
	}`)
	probe, err := parseMediaProbeJSON(raw)
	if err != nil {
		t.Fatalf("parseMediaProbeJSON failed: %v", err)
	}
	if !probe.HasVideo || !probe.HasAudio {
		t.Fatalf("expected both video and audio, got %+v", probe)
	}
	if probe.VideoDurSec != 180 || probe.AudioDurSec != 12.5 {
		t.Fatalf("unexpected durations: %+v", probe)
	}
	// Must catch truncated audio even though video matches expected duration.
	if err := checkMuxedMVProbe(probe, 180); err == nil {
		t.Fatal("expected error for truncated audio stream in MV")
	}
	// Must also catch truncated video when expected duration is omitted.
	truncVideo := mediaProbeResult{HasVideo: true, HasAudio: true, VideoDurSec: 20, AudioDurSec: 180}
	if err := checkMuxedMVProbe(truncVideo, 0); err == nil {
		t.Fatal("expected error for video/audio duration mismatch without expected duration")
	}
	// Healthy MV passes.
	okProbe := mediaProbeResult{HasVideo: true, HasAudio: true, VideoDurSec: 180.1, AudioDurSec: 179.9, FormatDur: 180.1}
	if err := checkMuxedMVProbe(okProbe, 180); err != nil {
		t.Fatalf("expected healthy MV to pass, got: %v", err)
	}
}

func TestIsRetryableWidevineErr(t *testing.T) {
	retryable := []error{
		context.DeadlineExceeded,
		errors.New("widevine fallback timed out (or cancelled) after 6m"),
		errors.New("HTTP 503"),
		errors.New("HTTP 429"),
		errors.New("incomplete download: got 10 of 20 bytes"),
		errors.New("connection reset by peer"),
	}
	for _, err := range retryable {
		if !isRetryableWidevineErr(err) {
			t.Fatalf("expected retryable for %q", err)
		}
	}
	permanent := []error{
		nil,
		errors.New("Unavailable"),
		errors.New("HTTP 403"),
		errors.New("HTTP 404"),
		errors.New("audio exceeds 128 MiB limit"),
		errors.New("file is not fragmented"),
	}
	for _, err := range permanent {
		if isRetryableWidevineErr(err) {
			t.Fatalf("expected non-retryable for %v", err)
		}
	}
}
