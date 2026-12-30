package utils

import "testing"

func TestFindConvertDecodeError(t *testing.T) {
	bad := []string{
		"[alac @ 0x1] invalid element channel count",
		"[aist#0:0/alac @ 0x1] Error submitting packet to decoder: Invalid data found when processing input",
		"[aist#0:0/alac @ 0x1] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome",
		"Error while decoding stream #0:0: Invalid data found when processing input",
		"corrupt input packet in stream 0",
	}
	for _, s := range bad {
		if _, ok := findConvertDecodeError(s); !ok {
			t.Fatalf("expected decode error match for %q", s)
		}
	}
	okOutputs := []string{
		"",
		"[ipod @ 0x1] track 0: codec frame size is not set",
		"Input #0, mov,mp4,m4a: Metadata: encoder: Lavf62.3.100",
	}
	for _, s := range okOutputs {
		if marker, bad := findConvertDecodeError(s); bad {
			t.Fatalf("unexpected match (%q) for benign output %q", marker, s)
		}
	}
}

func TestCheckConvertedDuration(t *testing.T) {
	if err := checkConvertedDuration(235.355, 235.355); err != nil {
		t.Fatalf("expected equal durations to pass: %v", err)
	}
	if err := checkConvertedDuration(235.355, 235.300); err != nil {
		t.Fatalf("expected tiny rounding difference to pass: %v", err)
	}
	// Missing 3.53s (38 dropped 4096-sample ALAC frames) must fail.
	if err := checkConvertedDuration(235.355, 231.825); err == nil {
		t.Fatal("expected error for 3.53s dropped audio")
	}
	// Missing 1s on a short track must fail.
	if err := checkConvertedDuration(10.0, 9.0); err == nil {
		t.Fatal("expected error for 1s missing on 10s track")
	}
	// Unknown durations (0) are skipped.
	if err := checkConvertedDuration(0, 100.0); err != nil {
		t.Fatalf("expected unknown source duration to pass: %v", err)
	}
	if err := checkConvertedDuration(100.0, 0); err != nil {
		t.Fatalf("expected unknown output duration to pass: %v", err)
	}
}
