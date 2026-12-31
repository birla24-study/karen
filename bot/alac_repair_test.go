package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

	// Already valid TYPE_END (111) with clean zero padding must be left untouched.
	if patchALACUncompressedEscapePacket(p2, 4096, 2, 24) {
		t.Fatal("expected already-valid packet not to be patched")
	}

	// Case 3: valid TYPE_END (111) with dirty trailing padding bits must be zeroed.
	dirty := makePacket(0x60, 0xff, 0xc5)
	isEsc, status, patched := inspectAndRepairALACUncompressedEscapePacket(dirty, 4096, 2, 24)
	if !isEsc || status != alacTailDirtyPadding || !patched {
		t.Fatalf("expected dirty padding repair, got isEsc=%v status=%v patched=%v", isEsc, status, patched)
	}
	if dirty[sz-2] != 0xff || dirty[sz-1] != 0xc0 {
		t.Fatalf("expected clean tail after dirty padding repair, got %x %x", dirty[sz-2], dirty[sz-1])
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

func TestPatchALACUncompressedEscapePacketMono(t *testing.T) {
	sz, endBit, ok := alacExpectedUncompressedPacketSize(4096, 1, 24)
	if !ok || sz != 12292 || endBit != 98327 {
		t.Fatalf("unexpected mono 24-bit params: sz=%d endBit=%d ok=%v", sz, endBit, ok)
	}
	buf := make([]byte, sz)
	// 00 00 02: tag=0 (TYPE_SCE), elem=0, unused=0, has_size=0, unused_bytes=0, is_uncompressed=1
	buf[0], buf[1], buf[2] = 0x00, 0x00, 0x02
	buf[sz-2] = 0xaa
	buf[sz-1] = 0x41

	isEsc, status, patched := inspectAndRepairALACUncompressedEscapePacket(buf, 4096, 1, 24)
	if !isEsc || status != alacTailMissingEnd || !patched {
		t.Fatalf("expected mono missing END repair, got isEsc=%v status=%v patched=%v", isEsc, status, patched)
	}
	if buf[sz-2] != 0xab || buf[sz-1] != 0xc0 {
		t.Fatalf("unexpected patched mono tail: %x %x", buf[sz-2], buf[sz-1])
	}

	// Dirty padding on mono escape frame.
	buf[sz-1] = 0xc3
	isEsc, status, patched = inspectAndRepairALACUncompressedEscapePacket(buf, 4096, 1, 24)
	if !isEsc || status != alacTailDirtyPadding || !patched {
		t.Fatalf("expected mono dirty padding repair, got isEsc=%v status=%v patched=%v", isEsc, status, patched)
	}
	if buf[sz-1] != 0xc0 {
		t.Fatalf("expected zeroed mono pad bits, got %x", buf[sz-1])
	}

	// Stereo header (TYPE_CPE) must be rejected when channels == 1.
	stereoHdr := append([]byte(nil), buf...)
	stereoHdr[0] = 0x20
	stereoHdr[sz-1] = 0x00
	if patchALACUncompressedEscapePacket(stereoHdr, 4096, 1, 24) {
		t.Fatal("expected TYPE_CPE packet to be ignored for mono stream")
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

func makeSyntheticCompressedALAC(t *testing.T, channels int, endTag uint32, padBits uint32) ([]byte, int) {
	t.Helper()
	wantTag, ok := alacExpectedElementTag(channels)
	if !ok {
		t.Fatalf("invalid channels %d", channels)
	}
	// Stereo fits in 11 bytes (endBit=83, 2 pad bits); mono fits in 8 bytes (endBit=61, 0 pad bits) -> use 9 bytes for pad check?
	// Let's compute exact bit length:
	// 23 (hdr) + 16 (decorr) + 16*ch (pred) + 6*ch (sample0=0 + zero run blockSize=1)
	endBit := 23 + 16 + 16*channels + 6*channels
	totalBytes := (endBit + alacEndTagBits + 7) / 8
	buf := make([]byte, totalBytes)
	pos := 0
	write := func(w int, val uint32) {
		writeBitFieldBE(buf, pos, w, val)
		pos += w
	}
	write(3, wantTag)
	write(4, 0)  // elem_inst
	write(12, 0) // unused
	write(1, 0)  // has_size
	write(2, 0)  // unused_bytes
	write(1, 0)  // is_uncompressed
	write(8, 2)  // decorr_shift
	write(8, 2)  // decorr_left_weight
	for ch := 0; ch < channels; ch++ {
		write(4, 0) // mode
		write(4, 9) // quant
		write(3, 4) // pb_factor
		write(5, 0) // num_pred
	}
	for ch := 0; ch < channels; ch++ {
		write(1, 0) // sample 0: x=0
		write(1, 0) // zero run unary
		write(4, 2) // blockSize=1 -> finishes frameSamples=2
	}
	if pos != endBit {
		t.Fatalf("computed endBit=%d, wrote pos=%d", endBit, pos)
	}
	write(alacEndTagBits, endTag)
	rem := totalBytes*8 - pos
	if rem > 0 {
		write(rem, padBits&((1<<uint(rem))-1))
	}
	return buf, endBit
}

func TestPatchALACCompressedCPEPacket(t *testing.T) {
	params := defaultALACRiceParams()
	buf, endBit := makeSyntheticCompressedALAC(t, 2, 0, 3)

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
	// Valid TYPE_END with dirty padding must be repaired.
	writeBitFieldBE(buf, endBit+3, 2, 2)
	status, patched := inspectAndRepairALACCompressedPacket(buf, 2, 2, 16, params)
	if status != alacTailDirtyPadding || !patched {
		t.Fatalf("expected dirty padding repair on compressed CPE, got status=%v patched=%v", status, patched)
	}
	if got := readBitFieldBE(buf, endBit+3, 2); got != 0 {
		t.Fatalf("expected zeroed pad bits after dirty pad fix, got %d", got)
	}
	// Extra trailing byte beyond padding boundary must be rejected.
	tooLong := append(append([]byte(nil), buf...), 0)
	writeBitFieldBE(tooLong, endBit, 3, 0)
	if patchALACCompressedCPEPacket(tooLong, 2, 2, 16, params) {
		t.Fatal("expected packet with trailing garbage byte not to be patched")
	}
}

func TestInspectAndRepairALACCompressedMonoPacket(t *testing.T) {
	params := defaultALACRiceParams()
	buf, endBit := makeSyntheticCompressedALAC(t, 1, alacTypeCPE, 0)
	status, patched := inspectAndRepairALACCompressedPacket(buf, 2, 1, 16, params)
	if status != alacTailMissingEnd || !patched {
		t.Fatalf("expected mono compressed missing END repair, got status=%v patched=%v", status, patched)
	}
	if got := readBitFieldBE(buf, endBit, 3); got != alacTypeEnd {
		t.Fatalf("expected TYPE_END (7) at bit %d, got %d", endBit, got)
	}
}

// --- Synthetic MP4 helpers for pure-Go scanner tests ---

func mp4TestBox(typ string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], body)
	return out
}

func mp4TestFullBox(typ string, ver byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = ver
	body[1] = byte((flags >> 16) & 0xff)
	body[2] = byte((flags >> 8) & 0xff)
	body[3] = byte(flags & 0xff)
	copy(body[4:], payload)
	return mp4TestBox(typ, body)
}

func buildSyntheticALACMP4(
	t *testing.T,
	codecType string,
	channels int,
	bitDepth int,
	sampleRate int,
	maxBlock int,
	packDate time.Time,
	software string,
	useCo64 bool,
	prependNonAudioTrak bool,
	samples [][]byte,
	durations []int,
) []byte {
	t.Helper()
	if len(samples) != len(durations) {
		t.Fatalf("samples/durations length mismatch")
	}
	ftyp := mp4TestBox("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))

	var mdatBody bytes.Buffer
	for _, s := range samples {
		mdatBody.Write(s)
	}
	mdat := mp4TestBox("mdat", mdatBody.Bytes())
	firstSampleOffset := uint64(len(ftyp) + 8)

	// mvhd (v0)
	mvhdPayload := make([]byte, 96)
	if !packDate.IsZero() {
		macSec := uint32(packDate.Unix() + alacMacEpochOffsetSec)
		binary.BigEndian.PutUint32(mvhdPayload[0:4], macSec)
	}
	mvhd := mp4TestFullBox("mvhd", 0, 0, mvhdPayload)

	var udta []byte
	if software != "" {
		swPayload := append([]byte{0, 0}, []byte(software+"\x00")...)
		udta = mp4TestBox("udta", mp4TestFullBox("swre", 0, 0, swPayload))
	}

	var traks []byte
	if prependNonAudioTrak {
		vmhd := mp4TestFullBox("vmhd", 0, 1, make([]byte, 8))
		nonAudio := mp4TestBox("trak", mp4TestBox("mdia", mp4TestBox("minf", vmhd)))
		traks = append(traks, nonAudio...)
	}

	mdhdPayload := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhdPayload[8:12], uint32(sampleRate))
	mdhd := mp4TestFullBox("mdhd", 0, 0, mdhdPayload)

	smhd := mp4TestFullBox("smhd", 0, 0, make([]byte, 4))

	var sampleEntry []byte
	if codecType == "alac" {
		cookie := make([]byte, 24)
		binary.BigEndian.PutUint32(cookie[0:4], uint32(maxBlock))
		cookie[5] = byte(bitDepth)
		cookie[6] = alacDefaultRiceMult
		cookie[7] = alacDefaultRiceInit
		cookie[8] = alacDefaultRiceLimit
		cookie[9] = byte(channels)
		binary.BigEndian.PutUint32(cookie[20:24], uint32(sampleRate))
		alacBox := mp4TestFullBox("alac", 0, 0, cookie)
		entryBody := append(make([]byte, 28), alacBox...)
		sampleEntry = mp4TestBox("alac", entryBody)
	} else {
		sampleEntry = mp4TestBox(codecType, make([]byte, 28))
	}
	stsdPayload := make([]byte, 4)
	binary.BigEndian.PutUint32(stsdPayload, 1)
	stsd := mp4TestFullBox("stsd", 0, 0, append(stsdPayload, sampleEntry...))

	// stts (one entry per sample for simplicity)
	sttsPayload := make([]byte, 4+len(durations)*8)
	binary.BigEndian.PutUint32(sttsPayload[0:4], uint32(len(durations)))
	for i, d := range durations {
		binary.BigEndian.PutUint32(sttsPayload[4+i*8:8+i*8], 1)
		binary.BigEndian.PutUint32(sttsPayload[8+i*8:12+i*8], uint32(d))
	}
	stts := mp4TestFullBox("stts", 0, 0, sttsPayload)

	// stsc: 1 chunk holding all samples
	stscPayload := make([]byte, 4+12)
	binary.BigEndian.PutUint32(stscPayload[0:4], 1)
	binary.BigEndian.PutUint32(stscPayload[4:8], 1)
	binary.BigEndian.PutUint32(stscPayload[8:12], uint32(len(samples)))
	binary.BigEndian.PutUint32(stscPayload[12:16], 1)
	stsc := mp4TestFullBox("stsc", 0, 0, stscPayload)

	// stsz
	stszPayload := make([]byte, 8+len(samples)*4)
	binary.BigEndian.PutUint32(stszPayload[4:8], uint32(len(samples)))
	for i, s := range samples {
		binary.BigEndian.PutUint32(stszPayload[8+i*4:12+i*4], uint32(len(s)))
	}
	stsz := mp4TestFullBox("stsz", 0, 0, stszPayload)

	var chunkBox []byte
	if useCo64 {
		p := make([]byte, 12)
		binary.BigEndian.PutUint32(p[0:4], 1)
		binary.BigEndian.PutUint64(p[4:12], firstSampleOffset)
		chunkBox = mp4TestFullBox("co64", 0, 0, p)
	} else {
		p := make([]byte, 8)
		binary.BigEndian.PutUint32(p[0:4], 1)
		binary.BigEndian.PutUint32(p[4:8], uint32(firstSampleOffset))
		chunkBox = mp4TestFullBox("stco", 0, 0, p)
	}

	var stblBody []byte
	stblBody = append(stblBody, stsd...)
	stblBody = append(stblBody, stts...)
	stblBody = append(stblBody, stsc...)
	stblBody = append(stblBody, stsz...)
	stblBody = append(stblBody, chunkBox...)
	stbl := mp4TestBox("stbl", stblBody)
	minf := mp4TestBox("minf", append(smhd, stbl...))
	mdia := mp4TestBox("mdia", append(mdhd, minf...))
	traks = append(traks, mp4TestBox("trak", mdia)...)

	var moovBody []byte
	moovBody = append(moovBody, mvhd...)
	moovBody = append(moovBody, udta...)
	moovBody = append(moovBody, traks...)
	moov := mp4TestBox("moov", moovBody)

	var file bytes.Buffer
	file.Write(ftyp)
	file.Write(mdat)
	file.Write(moov)
	return file.Bytes()
}

func TestScanAndRepairALACFilePureGo(t *testing.T) {
	dir := t.TempDir()
	packDate := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)

	escSize, escEndBit, ok := alacExpectedUncompressedPacketSize(2, 2, 24)
	if !ok {
		t.Fatal("failed to compute escape frame size")
	}

	makeEsc := func(endTag uint32, pad byte) []byte {
		p := make([]byte, escSize)
		p[0], p[1], p[2] = 0x20, 0x00, 0x02
		writeBitFieldBE(p, escEndBit, 3, endTag)
		p[escSize-1] |= pad
		return p
	}

	cleanEsc := makeEsc(alacTypeEnd, 0x00)
	missingEndEsc := makeEsc(0, 0x00)
	dirtyPadEsc := makeEsc(alacTypeEnd, 0x03)
	// A compressed stereo frame with wrong TYPE_END (missing END).
	brokenComp, compEndBit := makeSyntheticCompressedALAC(t, 2, 0, 0)

	// Non-audio trak first + co64 + missing swre in main file (populated via fallbackMetaPath).
	mainMP4 := buildSyntheticALACMP4(
		t, "alac", 2, 24, 48000, 4096,
		time.Time{}, "", true, true,
		[][]byte{cleanEsc, missingEndEsc, dirtyPadEsc, brokenComp},
		[]int{2, 2, 2, 2},
	)
	mainPath := filepath.Join(dir, "track.m4a")
	if err := os.WriteFile(mainPath, mainMP4, 0644); err != nil {
		t.Fatal(err)
	}

	// Fallback pre-remux MP4 carrying Apple mvhd creation time + udta/swre.
	fbMP4 := buildSyntheticALACMP4(
		t, "alac", 2, 24, 48000, 4096,
		packDate, "ApplePackager 1.2.3", false, false,
		[][]byte{cleanEsc},
		[]int{2},
	)
	fbPath := filepath.Join(dir, "raw.mp4")
	if err := os.WriteFile(fbPath, fbMP4, 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Proactive scan repairs the 2 escape frames only (skips compressed frame).
	rep1, err := scanAndRepairALACFile(mainPath, false, fbPath)
	if err != nil {
		t.Fatalf("proactive scan failed: %v", err)
	}
	if !rep1.IsALAC || rep1.TotalFrames != 4 || rep1.EscapeFrames != 3 {
		t.Fatalf("unexpected counts: %+v", rep1)
	}
	if rep1.MissingEndFrames != 1 || rep1.DirtyPaddingFrames != 1 || rep1.RepairedEscape != 2 || rep1.RepairedCompressed != 0 {
		t.Fatalf("unexpected proactive repair report: %+v", rep1)
	}
	if rep1.PackDate != "2026-04-15" || rep1.Software != "ApplePackager 1.2.3" {
		t.Fatalf("expected fallback metadata, got packDate=%q sw=%q", rep1.PackDate, rep1.Software)
	}

	// 2. Reactive scan repairs the remaining compressed frame.
	rep2, err := scanAndRepairALACFile(mainPath, true, fbPath)
	if err != nil {
		t.Fatalf("reactive scan failed: %v", err)
	}
	if rep2.RepairedEscape != 0 || rep2.RepairedCompressed != 1 || rep2.MissingEndFrames != 1 {
		t.Fatalf("unexpected reactive repair report: %+v", rep2)
	}

	// 3. Re-scan confirms file is now completely clean.
	rep3, err := scanAndRepairALACFile(mainPath, true, fbPath)
	if err != nil {
		t.Fatalf("verification scan failed: %v", err)
	}
	if rep3.HasDefects() || rep3.RepairedTotal() != 0 {
		t.Fatalf("expected clean file after repair, got %+v", rep3)
	}

	// Double-check the compressed packet byte actually holds TYPE_END in the file.
	repairedBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	// Header ftyp + mdat header:
	compStart := len(mp4TestBox("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))) + 8 + len(cleanEsc) + len(missingEndEsc) + len(dirtyPadEsc)
	compSlice := repairedBytes[compStart : compStart+len(brokenComp)]
	if got := readBitFieldBE(compSlice, compEndBit, 3); got != alacTypeEnd {
		t.Fatalf("expected repaired compressed TYPE_END (7) on disk, got %d", got)
	}
}

func TestScanAndRepairALACFileNonALAC(t *testing.T) {
	dir := t.TempDir()
	aacMP4 := buildSyntheticALACMP4(
		t, "mp4a", 2, 16, 44100, 1024,
		time.Time{}, "", false, false,
		[][]byte{{1, 2, 3, 4}},
		[]int{1024},
	)
	p := filepath.Join(dir, "aac.m4a")
	if err := os.WriteFile(p, aacMP4, 0644); err != nil {
		t.Fatal(err)
	}
	rep, err := scanAndRepairALACFile(p, true, "")
	if err != nil {
		t.Fatalf("unexpected error on non-ALAC file: %v", err)
	}
	if rep.IsALAC || rep.RepairedTotal() != 0 {
		t.Fatalf("expected non-ALAC no-op, got %+v", rep)
	}
}

func buildSyntheticFragmentedMP4(trackID, timescale, trexDur uint32, frags []struct {
	trackID    uint32
	defaultDur uint32
	useDefault bool
	durations  []uint32
}) []byte {
	ftyp := mp4TestBox("ftyp", []byte("isom\x00\x00\x00\x00isom"))

	tkhdPayload := make([]byte, 80)
	binary.BigEndian.PutUint32(tkhdPayload[8:12], trackID)
	tkhd := mp4TestFullBox("tkhd", 0, 1, tkhdPayload)

	mdhdPayload := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhdPayload[8:12], timescale)
	mdhd := mp4TestFullBox("mdhd", 0, 0, mdhdPayload)
	smhd := mp4TestFullBox("smhd", 0, 0, make([]byte, 4))
	mdia := mp4TestBox("mdia", append(mdhd, mp4TestBox("minf", smhd)...))
	trak := mp4TestBox("trak", append(tkhd, mdia...))

	trexPayload := make([]byte, 20)
	binary.BigEndian.PutUint32(trexPayload[0:4], trackID)
	binary.BigEndian.PutUint32(trexPayload[8:12], trexDur)
	mvex := mp4TestBox("mvex", mp4TestFullBox("trex", 0, 0, trexPayload))
	moov := mp4TestBox("moov", append(trak, mvex...))

	var out bytes.Buffer
	out.Write(ftyp)
	out.Write(moov)
	for _, fr := range frags {
		var tfhd []byte
		if fr.useDefault {
			p := make([]byte, 4)
			binary.BigEndian.PutUint32(p, fr.trackID)
			tfhd = mp4TestFullBox("tfhd", 0, 0, p)
		} else {
			p := make([]byte, 8)
			binary.BigEndian.PutUint32(p[0:4], fr.trackID)
			binary.BigEndian.PutUint32(p[4:8], fr.defaultDur)
			tfhd = mp4TestFullBox("tfhd", 0, 0x08, p)
		}
		var trun []byte
		if fr.useDefault {
			p := make([]byte, 4)
			binary.BigEndian.PutUint32(p, uint32(len(fr.durations)))
			trun = mp4TestFullBox("trun", 0, 0, p)
		} else {
			p := make([]byte, 4+len(fr.durations)*4)
			binary.BigEndian.PutUint32(p[0:4], uint32(len(fr.durations)))
			for i, d := range fr.durations {
				binary.BigEndian.PutUint32(p[4+i*4:8+i*4], d)
			}
			trun = mp4TestFullBox("trun", 0, 0x100, p)
		}
		traf := mp4TestBox("traf", append(tfhd, trun...))
		out.Write(mp4TestBox("moof", traf))
		out.Write(mp4TestBox("mdat", []byte{0, 1, 2, 3}))
	}
	return out.Bytes()
}

func TestCheckMP4SampleIntegrity(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.fmp4")
	const sr = 48000

	// Audio track 1 has 2 fragments:
	// - frag 1 uses trex default (4096) for 2 samples -> 8192 ticks
	// - frag 2 has explicit durations [4096, 2048] -> 6144 ticks
	// Video track 99 traf must be ignored.
	fmp4 := buildSyntheticFragmentedMP4(1, sr, 4096, []struct {
		trackID    uint32
		defaultDur uint32
		useDefault bool
		durations  []uint32
	}{
		{trackID: 1, useDefault: true, durations: []uint32{0, 0}},
		{trackID: 99, defaultDur: 1000, durations: []uint32{1000, 1000, 1000}},
		{trackID: 1, durations: []uint32{4096, 2048}},
	})
	if err := os.WriteFile(srcPath, fmp4, 0644); err != nil {
		t.Fatal(err)
	}

	makeSample := func() []byte { return []byte{1, 2, 3, 4} }

	// Clean match: 4 samples, durations [4096, 4096, 4096, 2048].
	okPath := filepath.Join(dir, "ok.m4a")
	okMP4 := buildSyntheticALACMP4(t, "alac", 2, 24, sr, 4096, time.Time{}, "", false, false,
		[][]byte{makeSample(), makeSample(), makeSample(), makeSample()},
		[]int{4096, 4096, 4096, 2048},
	)
	if err := os.WriteFile(okPath, okMP4, 0644); err != nil {
		t.Fatal(err)
	}
	if mismatch, want, got, err := checkMP4SampleIntegrity(srcPath, okPath); err != nil {
		t.Fatalf("unexpected err: %v", err)
	} else if mismatch != "" {
		t.Fatalf("expected clean match, got %q (want=%+v got=%+v)", mismatch, want, got)
	}

	// Dropped sample mismatch: only 3 samples.
	shortPath := filepath.Join(dir, "short.m4a")
	shortMP4 := buildSyntheticALACMP4(t, "alac", 2, 24, sr, 4096, time.Time{}, "", false, false,
		[][]byte{makeSample(), makeSample(), makeSample()},
		[]int{4096, 4096, 4096},
	)
	if err := os.WriteFile(shortPath, shortMP4, 0644); err != nil {
		t.Fatal(err)
	}
	if mismatch, _, _, err := checkMP4SampleIntegrity(srcPath, shortPath); err != nil {
		t.Fatalf("unexpected err: %v", err)
	} else if !strings.Contains(mismatch, "3 of 4") {
		t.Fatalf("expected sample count mismatch, got %q", mismatch)
	}

	// Same sample count, wrong timing (>0.25s off: add 24000 ticks = 0.5s).
	badTimingPath := filepath.Join(dir, "timing.m4a")
	badTimingMP4 := buildSyntheticALACMP4(t, "alac", 2, 24, sr, 4096, time.Time{}, "", false, false,
		[][]byte{makeSample(), makeSample(), makeSample(), makeSample()},
		[]int{4096, 4096, 4096, 26048},
	)
	if err := os.WriteFile(badTimingPath, badTimingMP4, 0644); err != nil {
		t.Fatal(err)
	}
	if mismatch, _, _, err := checkMP4SampleIntegrity(srcPath, badTimingPath); err != nil {
		t.Fatalf("unexpected err: %v", err)
	} else if !strings.Contains(mismatch, "timing mismatch") {
		t.Fatalf("expected timing mismatch, got %q", mismatch)
	}
}
