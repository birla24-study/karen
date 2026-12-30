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

func TestParseALACRiceParams(t *testing.T) {
	dump := `
00000000: 0000 0024 616c 6163 0000 0000 0000 1000  ...$alac........
00000010: 0010 280a 0e02 00ff 0000 4004 0015 8880
`
	got := parseALACRiceParams(dump)
	if got.historyMult != 40 || got.initialHistory != 10 || got.limit != 14 {
		t.Fatalf("unexpected parsed rice params: %+v", got)
	}
	// Custom values in bare 24-byte cookie (pb=32, mb=12, kb=15).
	rawDump := "00000000: 0000 1000 0018 200c 0f02 00ff 0000 6004 0020 4cc0 0000 ac44"
	got2 := parseALACRiceParams(rawDump)
	if got2.historyMult != 32 || got2.initialHistory != 12 || got2.limit != 15 {
		t.Fatalf("unexpected parsed bare-cookie rice params: %+v", got2)
	}
	// Fallback on empty/invalid input.
	def := parseALACRiceParams("not hex")
	if def != defaultALACRiceParams() {
		t.Fatalf("expected defaults for invalid extradata, got %+v", def)
	}
}

func TestPatchALACCompressedCPEPacket(t *testing.T) {
	params := defaultALACRiceParams()
	buf := make([]byte, 11) // 88 bits total
	pos := 0
	write := func(w int, val uint32) {
		writeBitFieldBE(buf, pos, w, val)
		pos += w
	}
	// TYPE_CPE header (23 bits)
	write(3, alacTypeCPE)
	write(4, 0) // elem_inst
	write(12, 0) // unused
	write(1, 0) // has_size
	write(2, 0) // unused_bytes
	write(1, 0) // is_uncompressed
	// mix_bits=2, mix_res=2
	write(8, 2)
	write(8, 2)
	// ch0 & ch1 predictor headers (mode=0, quant=9, pb_factor=4, num_pred=0)
	for ch := 0; ch < 2; ch++ {
		write(4, 0)
		write(4, 9)
		write(3, 4)
		write(5, 0)
	}
	// ch0 & ch1 residuals for frameSamples=2:
	//   sample 0: k=1, unary '0' -> x=0, history=10 < 128, k2=7-3+0=4
	//   zero run: unary '0' + 4-bit extra '0010' (2) -> blockSize = 1 -> finishes frame
	for ch := 0; ch < 2; ch++ {
		write(1, 0)
		write(1, 0)
		write(4, 2)
	}
	endBit := pos // 83
	// Write corrupt TYPE_SCE (0) + non-zero pad bits (11)
	write(3, 0)
	write(2, 3)

	if !patchALACCompressedCPEPacket(buf, 2, 2, 16, params) {
		t.Fatal("expected compressed CPE packet missing TYPE_END to be patched")
	}
	if got := readBitFieldBE(buf, endBit, 3); got != alacTypeEnd {
		t.Fatalf("expected TYPE_END (7) at bit %d, got %d", endBit, got)
	}
	if got := readBitFieldBE(buf, endBit+3, 2); got != 0 {
		t.Fatalf("expected zeroed pad bits, got %d", got)
	}
	// Already valid packet must be untouched.
	if patchALACCompressedCPEPacket(buf, 2, 2, 16, params) {
		t.Fatal("expected already-valid compressed packet not to be patched")
	}
	// Extra trailing byte beyond padding boundary must be rejected.
	tooLong := append(append([]byte(nil), buf...), 0)
	writeBitFieldBE(tooLong, endBit, 3, 0)
	if patchALACCompressedCPEPacket(tooLong, 2, 2, 16, params) {
		t.Fatal("expected packet with trailing garbage byte not to be patched")
	}
}
