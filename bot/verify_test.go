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

func TestIsRetryableForWrapperOp(t *testing.T) {
	// Bare "EOF" in a non-transport error must not look transient.
	if isTransientWrapperErr(errors.New("decode box failed: bad EOF marker")) {
		t.Fatal("expected bare EOF substring not to match as transient wrapper error")
	}
	// wrapper HTTP EOF IS transient.
	if !isRetryableForWrapperOp("DownloadAndDecrypt", errors.New("wrapper HTTP /key: unexpected EOF")) {
		t.Fatal("expected wrapper HTTP EOF to be retryable")
	}
	// CDN timeout during DownloadAndDecrypt must NOT trigger 5x wrapper retry.
	if isRetryableForWrapperOp("DownloadAndDecrypt", errors.New("download segment 3: context deadline exceeded")) {
		t.Fatal("expected CDN segment timeout not to trigger wrapper retry")
	}
	// Pool busy during DownloadAndDecrypt SHOULD retry.
	if !isRetryableForWrapperOp("DownloadAndDecrypt", errors.New("no available instance")) {
		t.Fatal("expected no available instance to trigger wrapper retry")
	}
	// M3U8 still retries general transient transport errors.
	if !isRetryableForWrapperOp("M3U8", errors.New("Client.Timeout exceeded")) {
		t.Fatal("expected M3U8 timeout to trigger wrapper retry")
	}
}

func TestIsRetryableMVErr(t *testing.T) {
	if isRetryableMVErr(errors.New("media-user-token may be wrong or expired")) {
		t.Fatal("expected missing token error not to retry")
	}
	if isRetryableMVErr(errors.New("music video 123 not found or unavailable")) {
		t.Fatal("expected not found MV not to retry")
	}
	if !isRetryableMVErr(errors.New("video track download failed: incomplete")) {
		t.Fatal("expected incomplete MV download to retry")
	}
}

func TestParseFFmpegProgressDurationSec(t *testing.T) {
	out := "frame=0\nout_time_us=12500000\nout_time_us=N/A\nout_time_us=184250000\nprogress=end\n"
	got := parseFFmpegProgressDurationSec(out)
	if got != 184.25 {
		t.Fatalf("got %.2f, want 184.25", got)
	}
	if got := parseFFmpegProgressDurationSec("out_time_us=N/A\n"); got != 0 {
		t.Fatalf("expected 0 for N/A, got %.2f", got)
	}
}
