package main

import (
	"errors"
	"testing"
)

func TestIsALACSyntaxVerifyErr(t *testing.T) {
	yes := []error{
		errors.New("audio decode verification reported errors: [aist#0:0/alac @ 0x1] [dec:alac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome"),
		errors.New("audio decode verification reported errors: [alac @ 0x1] invalid element channel count"),
		errors.New("[alac @ 0x1] Syntax element 4 is not implemented."),
	}
	for _, err := range yes {
		if !isALACSyntaxVerifyErr(err) {
			t.Fatalf("expected match for %q", err)
		}
	}
	no := []error{
		nil,
		errors.New("remuxed duration 10.00s mismatches expected 20.00s"),
		errors.New("[aac @ 0x1] Error submitting packet to decoder: Not yet implemented in FFmpeg"),
		errors.New("[flac @ 0x1] invalid element channel count"),
	}
	for _, err := range no {
		if isALACSyntaxVerifyErr(err) {
			t.Fatalf("expected non-match for %v", err)
		}
	}
}

func TestPatchALACUncompressedEscapePacket24Bit(t *testing.T) {
	sz, endBit, ok := alacExpectedUncompressedPacketSize(4096, 2, 24)
	if !ok || sz != 24580 || endBit != 196631 {
		t.Fatalf("unexpected 24-bit params: sz=%d endBit=%d ok=%v", sz, endBit, ok)
	}

	makePacket := func(tailByte2, tailByte1, tailByte0 byte) []byte {
		buf := make([]byte, sz)
		// 20 00 02: tag=1, elem=0, unused=0, has_size=0, unused_bytes=0, is_uncompressed=1
		buf[0], buf[1], buf[2] = 0x20, 0x00, 0x02
		// Sentinel payload bit inside last sample (must stay untouched).
		buf[sz-3] = tailByte2
		buf[sz-2] = tailByte1
		buf[sz-1] = tailByte0
		return buf
	}

	// Case 1: trailing bits 100 000000 (Syntax element 4).
	p1 := makePacket(0xe0, 0x01, 0x00)
	if !patchALACUncompressedEscapePacket(p1, 4096, 2, 24) {
		t.Fatal("expected Syntax element 4 escape packet to be patched")
	}
	if p1[sz-3] != 0xe0 || p1[sz-2] != 0x01 || p1[sz-1] != 0xc0 {
		t.Fatalf("unexpected patched tail for case 1: %x %x %x", p1[sz-3], p1[sz-2], p1[sz-1])
	}
	if got := readBitFieldBE(p1, endBit, 3); got != alacTypeEnd {
		t.Fatalf("expected TYPE_END (7), got %d", got)
	}

	// Case 2: trailing bits 000 000000 (TYPE_SCE -> invalid element channel count),
	// with sample bits 0xfe in buf[sz-2] preserved untouched.
	p2 := makePacket(0x60, 0xfe, 0x55)
	if !patchALACUncompressedEscapePacket(p2, 4096, 2, 24) {
		t.Fatal("expected TYPE_SCE escape packet to be patched")
	}
	if p2[sz-2] != 0xff || p2[sz-1] != 0xc0 {
		t.Fatalf("unexpected patched tail for case 2: %x %x", p2[sz-2], p2[sz-1])
	}

	// Already valid TYPE_END (111) must be left untouched.
	if patchALACUncompressedEscapePacket(p2, 4096, 2, 24) {
		t.Fatal("expected already-valid packet not to be patched")
	}

	// Compressed packet (is_uncompressed=0) must be ignored.
	comp := makePacket(0xe0, 0x00, 0x00)
	comp[2] = 0x04
	if patchALACUncompressedEscapePacket(comp, 4096, 2, 24) {
		t.Fatal("expected compressed packet not to be patched")
	}

	// has_size=1 must be ignored.
	withSize := makePacket(0xe0, 0x00, 0x00)
	withSize[2] = 0x12
	if patchALACUncompressedEscapePacket(withSize, 4096, 2, 24) {
		t.Fatal("expected has_size=1 packet not to be patched")
	}

	// Wrong packet size must be ignored.
	if patchALACUncompressedEscapePacket(p1[:sz-1], 4096, 2, 24) {
		t.Fatal("expected wrong-size packet not to be patched")
	}
}

func TestPatchALACUncompressedEscapePacket16Bit(t *testing.T) {
	sz, endBit, ok := alacExpectedUncompressedPacketSize(4096, 2, 16)
	if !ok || sz != 16388 || endBit != 131095 {
		t.Fatalf("unexpected 16-bit params: sz=%d endBit=%d ok=%v", sz, endBit, ok)
	}
	buf := make([]byte, sz)
	buf[0], buf[1], buf[2] = 0x20, 0x00, 0x02
	buf[sz-2] = 0x42
	buf[sz-1] = 0x00
	if !patchALACUncompressedEscapePacket(buf, 4096, 2, 16) {
		t.Fatal("expected 16-bit escape packet to be patched")
	}
	if buf[sz-2] != 0x43 || buf[sz-1] != 0xc0 {
		t.Fatalf("unexpected patched 16-bit tail: %x %x", buf[sz-2], buf[sz-1])
	}
}
