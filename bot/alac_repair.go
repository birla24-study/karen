package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	alacHeaderBits         = 23
	alacEndTagBits         = 3
	alacTypeSCE            = 0
	alacTypeCPE            = 1
	alacTypeEnd            = 7
	alacMaxRepairFrameSize = 4096 * 4
	alacDefaultRiceMult    = 40
	alacDefaultRiceInit    = 10
	alacDefaultRiceLimit   = 14
	alacMacEpochOffsetSec  = 2_082_844_800 // 1904-01-01T00:00:00Z -> 1970-01-01T00:00:00Z
	alacMaxMoovBytes       = 64 << 20
	alacMaxSampleCount     = 10_000_000
	alacAtomToo            = "\xa9too"
)

type alacTailStatus uint8

const (
	alacTailClean alacTailStatus = iota
	alacTailMissingEnd
	alacTailDirtyPadding
)

type alacRiceParams struct {
	historyMult    int
	initialHistory int
	limit          int
}

func defaultALACRiceParams() alacRiceParams {
	return alacRiceParams{
		historyMult:    alacDefaultRiceMult,
		initialHistory: alacDefaultRiceInit,
		limit:          alacDefaultRiceLimit,
	}
}

type alacMP4Box struct {
	typ   string
	start int
	end   int
}

type alacInitInfo struct {
	PackDate   time.Time
	Software   string
	Timescale  int
	SampleRate int
	MaxBlock   int
	BitDepth   int
	Channels   int
	Rice       alacRiceParams
}

type alacSampleEntry struct {
	offset   int64
	size     int
	duration int
}

// alacIntegrityReport summarizes a pure-Go ALAC frame integrity scan and any
// in-place repairs applied to the file.
type alacIntegrityReport struct {
	IsALAC             bool
	PackDate           string // UTC YYYY-MM-DD from mvhd creation_time, if available
	Software           string // udta/swre or udta/meta/ilst/©too, if available
	Bits               int
	SampleRate         int
	Channels           int
	TotalFrames        int
	EscapeFrames       int
	MissingEndFrames   int
	DirtyPaddingFrames int
	RepairedEscape     int
	RepairedCompressed int
}

func (r alacIntegrityReport) RepairedTotal() int {
	return r.RepairedEscape + r.RepairedCompressed
}

func (r alacIntegrityReport) HasDefects() bool {
	return r.MissingEndFrames > 0 || r.DirtyPaddingFrames > 0
}

func (r *alacIntegrityReport) mergeFrom(other alacIntegrityReport) {
	if !r.IsALAC && other.IsALAC {
		r.IsALAC = true
		r.Bits = other.Bits
		r.SampleRate = other.SampleRate
		r.Channels = other.Channels
		r.TotalFrames = other.TotalFrames
		r.EscapeFrames = other.EscapeFrames
	}
	if r.PackDate == "" {
		r.PackDate = other.PackDate
	}
	if r.Software == "" {
		r.Software = other.Software
	}
	if other.EscapeFrames > r.EscapeFrames {
		r.EscapeFrames = other.EscapeFrames
	}
	r.MissingEndFrames += other.MissingEndFrames
	r.DirtyPaddingFrames += other.DirtyPaddingFrames
	r.RepairedEscape += other.RepairedEscape
	r.RepairedCompressed += other.RepairedCompressed
}

func (r alacIntegrityReport) eventFields(fileName, mode string, initialErr error) map[string]any {
	fields := map[string]any{
		"file":                 fileName,
		"mode":                 mode,
		"bits":                 r.Bits,
		"sample_rate":          r.SampleRate,
		"channels":             r.Channels,
		"total_frames":         r.TotalFrames,
		"escape_frames":        r.EscapeFrames,
		"missing_end_frames":   r.MissingEndFrames,
		"dirty_padding_frames": r.DirtyPaddingFrames,
		"repaired_packets":     r.RepairedTotal(),
		"repaired_escape":      r.RepairedEscape,
		"repaired_compressed":  r.RepairedCompressed,
	}
	if r.PackDate != "" {
		fields["pack_date"] = r.PackDate
	}
	if r.Software != "" {
		fields["software"] = r.Software
	}
	if initialErr != nil {
		fields["initial_err"] = initialErr
	}
	return fields
}

// isALACSyntaxVerifyErr reports whether verifyAudioFile failed with FFmpeg's
// native ALAC decoder syntax/channel-element errors (commonly triggered by
// Apple Music uncompressed escape frames or near-max-size compressed frames
// with a missing/corrupted TYPE_END terminator).
func isALACSyntaxVerifyErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "alac") {
		return false
	}
	return strings.Contains(s, "invalid element channel count") ||
		strings.Contains(s, "not yet implemented in ffmpeg") ||
		(strings.Contains(s, "syntax element") && strings.Contains(s, "is not implemented"))
}

func alacExpectedElementTag(channels int) (uint32, bool) {
	switch channels {
	case 1:
		return alacTypeSCE, true
	case 2:
		return alacTypeCPE, true
	default:
		return 0, false
	}
}

func alacExpectedUncompressedPacketSize(frameSamples, channels, bitDepth int) (size int, endBitOffset int, ok bool) {
	if frameSamples <= 0 || frameSamples > alacMaxRepairFrameSize {
		return 0, 0, false
	}
	if channels != 1 && channels != 2 {
		return 0, 0, false
	}
	switch bitDepth {
	case 16, 20, 24, 32:
	default:
		return 0, 0, false
	}
	endBitOffset = alacHeaderBits + frameSamples*channels*bitDepth
	totalBits := endBitOffset + alacEndTagBits
	return (totalBits + 7) / 8, endBitOffset, true
}

func readBitFieldBE(buf []byte, bitOffset, width int) uint32 {
	var val uint32
	for i := 0; i < width; i++ {
		idx := bitOffset + i
		bit := (buf[idx/8] >> (7 - uint(idx%8))) & 1
		val = (val << 1) | uint32(bit)
	}
	return val
}

func writeBitFieldBE(buf []byte, bitOffset, width int, val uint32) {
	for i := 0; i < width; i++ {
		idx := bitOffset + i
		shift := uint(7 - (idx % 8))
		bit := byte((val >> uint(width-1-i)) & 1)
		buf[idx/8] = (buf[idx/8] &^ (1 << shift)) | (bit << shift)
	}
}

// inspectALACTail checks the 3-bit TYPE_END (0b111) marker and verifies that
// every remaining byte-alignment padding bit in buf after TYPE_END is zero.
func inspectALACTail(buf []byte, endBitOffset int) alacTailStatus {
	if readBitFieldBE(buf, endBitOffset, alacEndTagBits) != alacTypeEnd {
		return alacTailMissingEnd
	}
	totalBits := len(buf) * 8
	for bit := endBitOffset + alacEndTagBits; bit < totalBits; bit++ {
		shift := uint(7 - (bit % 8))
		if (buf[bit/8]>>shift)&1 != 0 {
			return alacTailDirtyPadding
		}
	}
	return alacTailClean
}

// repairALACTail inspects and repairs the 3-bit TYPE_END (0b111) marker and
// clears any dirty trailing byte-alignment padding bits.
func repairALACTail(buf []byte, endBitOffset int) (alacTailStatus, bool) {
	status := inspectALACTail(buf, endBitOffset)
	if status == alacTailClean {
		return alacTailClean, false
	}
	writeBitFieldBE(buf, endBitOffset, alacEndTagBits, alacTypeEnd)
	totalBits := len(buf) * 8
	for bit := endBitOffset + alacEndTagBits; bit < totalBits; bit++ {
		shift := uint(7 - (bit % 8))
		buf[bit/8] &^= 1 << shift
	}
	return status, true
}

// isALACUncompressedEscapeHeader validates the 23-bit ALAC element header for
// mono (TYPE_SCE) or stereo (TYPE_CPE) uncompressed escape frames:
//   [0..2]   tag = TYPE_SCE (0) or TYPE_CPE (1)
//   [3..6]   element_instance_tag = 0
//   [7..18]  unused = 0
//   [19]     has_size = 0
//   [20..21] unused_bytes = 0
//   [22]     is_not_compressed = 1
func isALACUncompressedEscapeHeader(hdr []byte, channels int) bool {
	if len(hdr) < 3 {
		return false
	}
	wantTag, ok := alacExpectedElementTag(channels)
	if !ok {
		return false
	}
	tag := readBitFieldBE(hdr, 0, 3)
	elemInst := readBitFieldBE(hdr, 3, 4)
	unused := readBitFieldBE(hdr, 7, 12)
	hasSize := readBitFieldBE(hdr, 19, 1)
	unusedBytes := readBitFieldBE(hdr, 20, 2)
	isUncompressed := readBitFieldBE(hdr, 22, 1)
	return tag == wantTag && elemInst == 0 && unused == 0 && hasSize == 0 && unusedBytes == 0 && isUncompressed == 1
}

// parseALACRiceParams extracts pb/mb/kb (historyMult/initialHistory/limit) from
// ffprobe's hex-dumped ALAC extradata. Falls back to standard Apple ALAC
// defaults if extradata is missing or unrecognized.
func parseALACRiceParams(extradataDump string) alacRiceParams {
	defaults := defaultALACRiceParams()
	if strings.TrimSpace(extradataDump) == "" {
		return defaults
	}
	var hexBuf strings.Builder
	for _, line := range strings.Split(extradataDump, "\n") {
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		rest := line[idx+1:]
		// Strip trailing ASCII column separated by at least two spaces.
		if gap := strings.Index(rest, "  "); gap >= 0 {
			rest = rest[:gap]
		}
		for _, tok := range strings.Fields(rest) {
			hexBuf.WriteString(tok)
		}
	}
	raw, err := hex.DecodeString(hexBuf.String())
	if err != nil {
		return defaults
	}
	// FFprobe emits either the 36-byte full atom (size + "alac" + version/flags
	// + 24-byte cookie) or the bare 24-byte ALACSpecificConfig cookie.
	cookie := raw
	if len(raw) >= 36 && string(raw[4:8]) == "alac" {
		cookie = raw[12:]
	}
	if len(cookie) < 24 {
		return defaults
	}
	return riceParamsFromCookie(cookie)
}

func riceParamsFromCookie(cookie []byte) alacRiceParams {
	defaults := defaultALACRiceParams()
	if len(cookie) < 24 {
		return defaults
	}
	pb, mb, kb := int(cookie[6]), int(cookie[7]), int(cookie[8])
	if pb <= 0 || kb <= 0 || kb > 31 {
		return defaults
	}
	return alacRiceParams{
		historyMult:    pb,
		initialHistory: mb,
		limit:          kb,
	}
}

// inspectAndRepairALACUncompressedEscapePacket inspects a single raw ALAC
// packet and, if it is a mono/stereo uncompressed escape frame whose 3-bit
// TYPE_END (0b111) marker is missing/corrupted OR whose trailing alignment
// padding bits are non-zero, repairs it in place.
func inspectAndRepairALACUncompressedEscapePacket(buf []byte, frameSamples, channels, bitDepth int) (isEscape bool, status alacTailStatus, patched bool) {
	expectedSize, endBitOffset, ok := alacExpectedUncompressedPacketSize(frameSamples, channels, bitDepth)
	if !ok || len(buf) != expectedSize || len(buf) < 4 {
		return false, alacTailClean, false
	}
	if !isALACUncompressedEscapeHeader(buf[:3], channels) {
		return false, alacTailClean, false
	}
	status, patched = repairALACTail(buf, endBitOffset)
	return true, status, patched
}

// inspectAndRepairALACUncompressedEscapeTail checks and repairs only the
// trailing bytes of an uncompressed escape frame whose 23-bit header has
// already been validated via isALACUncompressedEscapeHeader.
func inspectAndRepairALACUncompressedEscapeTail(tail []byte, expectedSize, endBitOffset int) (alacTailStatus, bool) {
	if len(tail) == 0 || len(tail) > expectedSize {
		return alacTailClean, false
	}
	tailStartBit := (expectedSize - len(tail)) * 8
	relEndBit := endBitOffset - tailStartBit
	if relEndBit < 0 || relEndBit+alacEndTagBits > len(tail)*8 {
		return alacTailClean, false
	}
	return repairALACTail(tail, relEndBit)
}

// patchALACUncompressedEscapePacket inspects a single raw ALAC packet and, if
// it is a mono or stereo uncompressed escape frame whose 3-bit TYPE_END (0b111)
// marker is missing/corrupted or whose trailing pad bits are dirty, repairs it
// and returns true.
func patchALACUncompressedEscapePacket(buf []byte, frameSamples, channels, bitDepth int) bool {
	_, _, patched := inspectAndRepairALACUncompressedEscapePacket(buf, frameSamples, channels, bitDepth)
	return patched
}

type alacBitReader struct {
	buf []byte
	n   int
	pos int
}

func (br *alacBitReader) read(w int) (uint32, bool) {
	if w <= 0 {
		return 0, true
	}
	if br.pos+w > br.n {
		return 0, false
	}
	var v uint32
	for i := 0; i < w; i++ {
		idx := br.pos + i
		v = (v << 1) | uint32((br.buf[idx>>3]>>uint(7-(idx&7)))&1)
	}
	br.pos += w
	return v, true
}

func (br *alacBitReader) peekZeroPadded(w int) (uint32, bool) {
	if w <= 0 {
		return 0, true
	}
	var v uint32
	avail := br.n - br.pos
	if avail < 0 {
		return 0, false
	}
	for i := 0; i < w; i++ {
		v <<= 1
		if i < avail {
			idx := br.pos + i
			v |= uint32((br.buf[idx>>3] >> uint(7-(idx&7))) & 1)
		}
	}
	return v, true
}

func alacLog2(x uint32) int {
	if x == 0 {
		return 0
	}
	return bits.Len32(x) - 1
}

// decodeALACScalar matches FFmpeg libavcodec/alac.c decode_scalar().
func (br *alacBitReader) decodeALACScalar(k, bps int) (uint32, bool) {
	var x uint32
	for x < 9 {
		bit, ok := br.read(1)
		if !ok {
			return 0, false
		}
		if bit == 0 {
			break
		}
		x++
	}
	if x > 8 {
		return br.read(bps)
	}
	if k != 1 {
		extra, ok := br.peekZeroPadded(k)
		if !ok {
			return 0, false
		}
		x = (x << uint(k)) - x
		if extra > 1 {
			if br.pos+k > br.n {
				return 0, false
			}
			br.pos += k
			x += extra - 1
		} else {
			if k > 1 {
				if br.pos+k-1 > br.n {
					return 0, false
				}
				br.pos += k - 1
			}
		}
	}
	return x, true
}

// walkALACRiceChannel consumes one channel's entropy-coded residual stream
// matching FFmpeg libavcodec/alac.c rice_decompress().
func (br *alacBitReader) walkALACRiceChannel(nbSamples, bps int, params alacRiceParams, riceHistoryMult int) bool {
	history := uint32(params.initialHistory)
	var signModifier uint32
	for i := 0; i < nbSamples; i++ {
		if br.pos >= br.n {
			return false
		}
		k := alacLog2((history >> 9) + 3)
		if k > params.limit {
			k = params.limit
		}
		x, ok := br.decodeALACScalar(k, bps)
		if !ok {
			return false
		}
		x += signModifier
		signModifier = 0
		if x > 0xffff {
			history = 0xffff
		} else {
			history += x*uint32(riceHistoryMult) - ((history * uint32(riceHistoryMult)) >> 9)
		}
		if history < 128 && i+1 < nbSamples {
			k2 := 7 - alacLog2(history) + int((history+16)>>6)
			if k2 > params.limit {
				k2 = params.limit
			}
			blockSize, ok := br.decodeALACScalar(k2, 16)
			if !ok {
				return false
			}
			if int(blockSize) >= nbSamples-i {
				return false
			}
			i += int(blockSize)
			if blockSize <= 0xffff {
				signModifier = 1
			}
			history = 0
		}
	}
	return true
}

// findALACCompressedEndBit walks a single compressed mono (TYPE_SCE) or stereo
// (TYPE_CPE) ALAC packet and returns the exact bit offset of its trailing 3-bit
// element tag.
func findALACCompressedEndBit(buf []byte, frameSamples, channels, bitDepth int, params alacRiceParams) (int, bool) {
	if len(buf) < 4 || frameSamples <= 0 || frameSamples > alacMaxRepairFrameSize {
		return 0, false
	}
	wantTag, ok := alacExpectedElementTag(channels)
	if !ok {
		return 0, false
	}
	switch bitDepth {
	case 16, 20, 24, 32:
	default:
		return 0, false
	}
	br := alacBitReader{buf: buf, n: len(buf) * 8}
	tag, ok := br.read(3)
	if !ok || tag != wantTag {
		return 0, false
	}
	elemInst, ok := br.read(4)
	if !ok || elemInst != 0 {
		return 0, false
	}
	unused, ok := br.read(12)
	if !ok || unused != 0 {
		return 0, false
	}
	hasSize, ok := br.read(1)
	if !ok {
		return 0, false
	}
	unusedBytes, ok := br.read(2)
	if !ok {
		return 0, false
	}
	isUncompressed, ok := br.read(1)
	if !ok || isUncompressed != 0 {
		return 0, false
	}
	outSamples := frameSamples
	if hasSize == 1 {
		v, ok := br.read(32)
		if !ok || v == 0 || v > alacMaxRepairFrameSize {
			return 0, false
		}
		outSamples = int(v)
	}
	extraBits := int(unusedBytes) * 8
	if extraBits >= bitDepth {
		return 0, false
	}
	// decorr_shift (8) + decorr_left_weight (8) — always present in both SCE and CPE.
	if _, ok := br.read(16); !ok {
		return 0, false
	}
	var pbFactors [2]int
	for ch := 0; ch < channels; ch++ {
		// mode (4), quant (4), pb_factor (3), num_pred (5)
		if _, ok := br.read(8); !ok {
			return 0, false
		}
		pbf, ok := br.read(3)
		if !ok {
			return 0, false
		}
		numPred, ok := br.read(5)
		if !ok {
			return 0, false
		}
		pbFactors[ch] = int(pbf)
		br.pos += int(numPred) * 16
		if br.pos > br.n {
			return 0, false
		}
	}
	if extraBits > 0 {
		br.pos += outSamples * channels * extraBits
		if br.pos > br.n {
			return 0, false
		}
	}
	// Matches FFmpeg libavcodec/alac.c: bps = sample_size - extra_bits + channels - 1.
	readBps := bitDepth - extraBits + channels - 1
	if readBps <= 0 || readBps > 32 {
		return 0, false
	}
	for ch := 0; ch < channels; ch++ {
		hm := (pbFactors[ch] * params.historyMult) >> 2
		if !br.walkALACRiceChannel(outSamples, readBps, params, hm) {
			return 0, false
		}
	}
	return br.pos, true
}

func findALACCompressedCPEEndBit(buf []byte, frameSamples, bitDepth int, params alacRiceParams) (int, bool) {
	return findALACCompressedEndBit(buf, frameSamples, 2, bitDepth, params)
}

// inspectAndRepairALACCompressedPacket inspects a compressed mono/stereo ALAC
// packet and, if its exact end-of-frame bit position lands in the final byte
// boundary with a missing/corrupted TYPE_END marker or dirty trailing padding
// bits, restores TYPE_END (0b111) and zeroes trailing alignment bits.
func inspectAndRepairALACCompressedPacket(buf []byte, frameSamples, channels, bitDepth int, params alacRiceParams) (alacTailStatus, bool) {
	if len(buf) < 4 {
		return alacTailClean, false
	}
	endBit, ok := findALACCompressedEndBit(buf, frameSamples, channels, bitDepth, params)
	if !ok {
		return alacTailClean, false
	}
	remBits := len(buf)*8 - endBit
	// TYPE_END is 3 bits followed by 0..7 byte-alignment padding bits.
	if remBits < alacEndTagBits || remBits > alacEndTagBits+7 {
		return alacTailClean, false
	}
	return repairALACTail(buf, endBit)
}

func patchALACCompressedCPEPacket(buf []byte, frameSamples, channels, bitDepth int, params alacRiceParams) bool {
	if channels != 2 {
		return false
	}
	_, patched := inspectAndRepairALACCompressedPacket(buf, frameSamples, channels, bitDepth, params)
	return patched
}

// --- Pure-Go MP4 box parser (zero ffprobe dependency, never reads mdat) ---

func mp4Children(b []byte, from, to int) []alacMP4Box {
	if from < 0 || to > len(b) || from >= to {
		return nil
	}
	var out []alacMP4Box
	at := from
	for at+8 <= to {
		sz := uint64(binary.BigEndian.Uint32(b[at : at+4]))
		hdr := 8
		if sz == 1 {
			if at+16 > to {
				break
			}
			sz = binary.BigEndian.Uint64(b[at+8 : at+16])
			hdr = 16
		} else if sz == 0 {
			sz = uint64(to - at)
		}
		if sz < uint64(hdr) || sz > uint64(to-at) {
			break
		}
		typ := string(b[at+4 : at+8])
		end := at + int(sz)
		out = append(out, alacMP4Box{typ: typ, start: at + hdr, end: end})
		at = end
	}
	return out
}

func mp4Find(b []byte, from, to int, path ...string) (alacMP4Box, bool) {
	lo, hi := from, to
	var hit alacMP4Box
	for _, name := range path {
		found := false
		for _, child := range mp4Children(b, lo, hi) {
			if child.typ == name {
				hit = child
				lo, hi = child.start, child.end
				found = true
				break
			}
		}
		if !found {
			return alacMP4Box{}, false
		}
	}
	return hit, true
}

func mp4ReadMoov(r io.ReaderAt, fileSize int64) ([]byte, error) {
	if fileSize < 16 {
		return nil, nil
	}
	var hdr [16]byte
	var pos int64
	for pos+8 <= fileSize {
		if _, err := r.ReadAt(hdr[:8], pos); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		sz := uint64(binary.BigEndian.Uint32(hdr[:4]))
		boxHdr := int64(8)
		if sz == 1 {
			if pos+16 > fileSize {
				break
			}
			if _, err := r.ReadAt(hdr[8:16], pos+8); err != nil {
				return nil, err
			}
			sz = binary.BigEndian.Uint64(hdr[8:16])
			boxHdr = 16
		} else if sz == 0 {
			sz = uint64(fileSize - pos)
		}
		if sz < uint64(boxHdr) || sz > uint64(fileSize-pos) {
			break
		}
		typ := string(hdr[4:8])
		if typ == "moov" {
			if sz > alacMaxMoovBytes {
				return nil, fmt.Errorf("moov box too large (%d bytes)", sz)
			}
			buf := make([]byte, int(sz))
			if _, err := r.ReadAt(buf, pos); err != nil {
				return nil, err
			}
			return buf, nil
		}
		pos += int64(sz)
	}
	return nil, nil
}

func parseMP4PackDate(b []byte, moov alacMP4Box) time.Time {
	mvhd, ok := mp4Find(b, moov.start, moov.end, "mvhd")
	if !ok || mvhd.start+8 > mvhd.end {
		return time.Time{}
	}
	ver := b[mvhd.start]
	var sec uint64
	switch ver {
	case 0:
		sec = uint64(binary.BigEndian.Uint32(b[mvhd.start+4 : mvhd.start+8]))
	case 1:
		if mvhd.start+12 > mvhd.end {
			return time.Time{}
		}
		sec = binary.BigEndian.Uint64(b[mvhd.start+4 : mvhd.start+12])
	default:
		return time.Time{}
	}
	if sec <= alacMacEpochOffsetSec {
		return time.Time{}
	}
	unixSec := sec - alacMacEpochOffsetSec
	if unixSec > math.MaxInt64 {
		return time.Time{}
	}
	return time.Unix(int64(unixSec), 0).UTC()
}

func parseMP4Software(b []byte, moov alacMP4Box) string {
	udta, ok := mp4Find(b, moov.start, moov.end, "udta")
	if !ok {
		return ""
	}
	// Apple packager software tag: moov/udta/swre (4-byte FullBox header + 2-byte lang/reserved).
	if swre, ok := mp4Find(b, udta.start, udta.end, "swre"); ok && swre.start+6 <= swre.end {
		raw := b[swre.start+6 : swre.end]
		if nul := bytes.IndexByte(raw, 0); nul >= 0 {
			raw = raw[:nul]
		}
		if s := strings.TrimSpace(string(raw)); s != "" {
			return s
		}
	}
	// iTunes/FFmpeg encoder tag: moov/udta/meta(FullBox)/ilst/©too/data(8-byte header).
	if meta, ok := mp4Find(b, udta.start, udta.end, "meta"); ok && meta.start+4 <= meta.end {
		if data, ok := mp4Find(b, meta.start+4, meta.end, "ilst", alacAtomToo, "data"); ok && data.start+8 <= data.end {
			raw := b[data.start+8 : data.end]
			if nul := bytes.IndexByte(raw, 0); nul >= 0 {
				raw = raw[:nul]
			}
			if s := strings.TrimSpace(string(raw)); s != "" {
				return s
			}
		}
	}
	return ""
}

func parseALACMoov(moov []byte) (*alacInitInfo, alacMP4Box, bool) {
	if len(moov) < 8 {
		return nil, alacMP4Box{}, false
	}
	moovBox, ok := mp4Find(moov, 0, len(moov), "moov")
	if !ok {
		return nil, alacMP4Box{}, false
	}
	var audioMdia, audioStbl alacMP4Box
	foundAudio := false
	for _, trak := range mp4Children(moov, moovBox.start, moovBox.end) {
		if trak.typ != "trak" {
			continue
		}
		mdia, ok := mp4Find(moov, trak.start, trak.end, "mdia")
		if !ok {
			continue
		}
		// Filter strictly by sound media header (smhd) so we never pick a video/cover/text track.
		if _, ok := mp4Find(moov, mdia.start, mdia.end, "minf", "smhd"); !ok {
			continue
		}
		stbl, ok := mp4Find(moov, mdia.start, mdia.end, "minf", "stbl")
		if !ok {
			continue
		}
		audioMdia = mdia
		audioStbl = stbl
		foundAudio = true
		break
	}
	if !foundAudio {
		return nil, alacMP4Box{}, false
	}

	mdhd, ok := mp4Find(moov, audioMdia.start, audioMdia.end, "mdhd")
	if !ok || mdhd.start+16 > mdhd.end {
		return nil, alacMP4Box{}, false
	}
	mdhdVer := moov[mdhd.start]
	tsOff := mdhd.start + 12
	if mdhdVer == 1 {
		tsOff = mdhd.start + 20
	}
	if tsOff+4 > mdhd.end {
		return nil, alacMP4Box{}, false
	}
	timescale := int(binary.BigEndian.Uint32(moov[tsOff : tsOff+4]))

	stsd, ok := mp4Find(moov, audioStbl.start, audioStbl.end, "stsd")
	if !ok || stsd.start+8 > stsd.end {
		return nil, alacMP4Box{}, false
	}
	var cookie []byte
	for _, entry := range mp4Children(moov, stsd.start+8, stsd.end) {
		if entry.start+28 > entry.end {
			continue
		}
		// AudioSampleEntry base header is 28 bytes; QuickTime v1 adds 16 bytes, v2 adds 36 bytes.
		childStart := entry.start + 28
		switch binary.BigEndian.Uint16(moov[entry.start+8 : entry.start+10]) {
		case 1:
			childStart = entry.start + 44
		case 2:
			childStart = entry.start + 64
		}
		if childStart > entry.end {
			continue
		}
		if alacBox, ok := mp4Find(moov, childStart, entry.end, "alac"); ok {
			// FullBox version/flags (4 bytes) + 24-byte ALACSpecificConfig.
			off := alacBox.start + 4
			if off+24 <= alacBox.end {
				cookie = moov[off : off+24]
				break
			}
		}
	}
	if len(cookie) < 24 {
		return nil, alacMP4Box{}, false
	}

	maxBlock := int(binary.BigEndian.Uint32(cookie[0:4]))
	bitDepth := int(cookie[5])
	channels := int(cookie[9])
	sampleRate := int(binary.BigEndian.Uint32(cookie[20:24]))
	if maxBlock <= 0 || maxBlock > alacMaxRepairFrameSize || (channels != 1 && channels != 2) {
		return nil, alacMP4Box{}, false
	}
	switch bitDepth {
	case 16, 20, 24, 32:
	default:
		return nil, alacMP4Box{}, false
	}
	info := &alacInitInfo{
		PackDate:   parseMP4PackDate(moov, moovBox),
		Software:   parseMP4Software(moov, moovBox),
		Timescale:  timescale,
		SampleRate: sampleRate,
		MaxBlock:   maxBlock,
		BitDepth:   bitDepth,
		Channels:   channels,
		Rice:       riceParamsFromCookie(cookie),
	}
	return info, audioStbl, true
}

func parseALACSampleTable(moov []byte, stbl alacMP4Box) ([]alacSampleEntry, error) {
	stsz, ok := mp4Find(moov, stbl.start, stbl.end, "stsz")
	if !ok || stsz.start+12 > stsz.end {
		return nil, fmt.Errorf("missing or truncated stsz box")
	}
	fixedSize := binary.BigEndian.Uint32(moov[stsz.start+4 : stsz.start+8])
	sampleCountU32 := binary.BigEndian.Uint32(moov[stsz.start+8 : stsz.start+12])
	if sampleCountU32 == 0 {
		return nil, nil
	}
	if sampleCountU32 > alacMaxSampleCount {
		return nil, fmt.Errorf("sample count %d exceeds limit", sampleCountU32)
	}
	sampleCount := int(sampleCountU32)
	if fixedSize == 0 && stsz.start+12+sampleCount*4 > stsz.end {
		return nil, fmt.Errorf("truncated stsz size table")
	}

	var chunkOffsets []int64
	if stco, ok := mp4Find(moov, stbl.start, stbl.end, "stco"); ok {
		if stco.start+8 > stco.end {
			return nil, fmt.Errorf("truncated stco box")
		}
		n := int(binary.BigEndian.Uint32(moov[stco.start+4 : stco.start+8]))
		if stco.start+8+n*4 > stco.end {
			return nil, fmt.Errorf("truncated stco offset table")
		}
		chunkOffsets = make([]int64, n)
		for i := 0; i < n; i++ {
			off := stco.start + 8 + i*4
			chunkOffsets[i] = int64(binary.BigEndian.Uint32(moov[off : off+4]))
		}
	} else if co64, ok := mp4Find(moov, stbl.start, stbl.end, "co64"); ok {
		if co64.start+8 > co64.end {
			return nil, fmt.Errorf("truncated co64 box")
		}
		n := int(binary.BigEndian.Uint32(moov[co64.start+4 : co64.start+8]))
		if co64.start+8+n*8 > co64.end {
			return nil, fmt.Errorf("truncated co64 offset table")
		}
		chunkOffsets = make([]int64, n)
		for i := 0; i < n; i++ {
			off := co64.start + 8 + i*8
			v := binary.BigEndian.Uint64(moov[off : off+8])
			if v > math.MaxInt64 {
				return nil, fmt.Errorf("co64 offset overflow at chunk %d", i)
			}
			chunkOffsets[i] = int64(v)
		}
	} else {
		return nil, fmt.Errorf("missing stco/co64 box")
	}

	stsc, ok := mp4Find(moov, stbl.start, stbl.end, "stsc")
	if !ok || stsc.start+8 > stsc.end {
		return nil, fmt.Errorf("missing or truncated stsc box")
	}
	stscCount := int(binary.BigEndian.Uint32(moov[stsc.start+4 : stsc.start+8]))
	if stscCount <= 0 || stsc.start+8+stscCount*12 > stsc.end {
		return nil, fmt.Errorf("invalid or truncated stsc table")
	}
	type stscRun struct {
		firstChunk      uint32
		samplesPerChunk uint32
	}
	stscRuns := make([]stscRun, stscCount)
	for i := 0; i < stscCount; i++ {
		off := stsc.start + 8 + i*12
		stscRuns[i] = stscRun{
			firstChunk:      binary.BigEndian.Uint32(moov[off : off+4]),
			samplesPerChunk: binary.BigEndian.Uint32(moov[off+4 : off+8]),
		}
	}

	stts, ok := mp4Find(moov, stbl.start, stbl.end, "stts")
	if !ok || stts.start+8 > stts.end {
		return nil, fmt.Errorf("missing or truncated stts box")
	}
	sttsCount := int(binary.BigEndian.Uint32(moov[stts.start+4 : stts.start+8]))
	if sttsCount <= 0 || stts.start+8+sttsCount*8 > stts.end {
		return nil, fmt.Errorf("invalid or truncated stts table")
	}
	type sttsRun struct {
		count uint32
		delta uint32
	}
	sttsRuns := make([]sttsRun, sttsCount)
	for i := 0; i < sttsCount; i++ {
		off := stts.start + 8 + i*8
		sttsRuns[i] = sttsRun{
			count: binary.BigEndian.Uint32(moov[off : off+4]),
			delta: binary.BigEndian.Uint32(moov[off+4 : off+8]),
		}
	}

	samples := make([]alacSampleEntry, 0, sampleCount)
	scIdx := 0
	sttsIdx := 0
	sttsRem := sttsRuns[0].count
	nextDuration := func() int {
		for sttsIdx < len(sttsRuns) && sttsRem == 0 {
			sttsIdx++
			if sttsIdx < len(sttsRuns) {
				sttsRem = sttsRuns[sttsIdx].count
			}
		}
		if sttsIdx >= len(sttsRuns) {
			return 0
		}
		sttsRem--
		return int(sttsRuns[sttsIdx].delta)
	}

	sampleIdx := 0
	for chunkIdx, chunkOff := range chunkOffsets {
		if sampleIdx >= sampleCount {
			break
		}
		chunkNum := uint32(chunkIdx + 1)
		for scIdx+1 < len(stscRuns) && chunkNum >= stscRuns[scIdx+1].firstChunk {
			scIdx++
		}
		spc := int(stscRuns[scIdx].samplesPerChunk)
		offset := chunkOff
		for k := 0; k < spc && sampleIdx < sampleCount; k++ {
			var sz uint32
			if fixedSize != 0 {
				sz = fixedSize
			} else {
				off := stsz.start + 12 + sampleIdx*4
				sz = binary.BigEndian.Uint32(moov[off : off+4])
			}
			samples = append(samples, alacSampleEntry{
				offset:   offset,
				size:     int(sz),
				duration: nextDuration(),
			})
			offset += int64(sz)
			sampleIdx++
		}
	}
	return samples, nil
}

func readFallbackMP4Meta(path string) (packDate, software string) {
	if path == "" {
		return "", ""
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", ""
	}
	moov, err := mp4ReadMoov(f, info.Size())
	if err != nil || len(moov) == 0 {
		return "", ""
	}
	moovBox, ok := mp4Find(moov, 0, len(moov), "moov")
	if !ok {
		return "", ""
	}
	if dt := parseMP4PackDate(moov, moovBox); !dt.IsZero() {
		packDate = dt.Format("2006-01-02")
	}
	software = parseMP4Software(moov, moovBox)
	return packDate, software
}

func resolveALACBitDepth(bitsPerRawSample, sampleFmt string) int {
	if raw := strings.TrimSpace(bitsPerRawSample); raw != "" && raw != "N/A" {
		if bd, err := strconv.Atoi(raw); err == nil && bd > 0 {
			return bd
		}
	}
	sf := strings.ToLower(strings.TrimSpace(sampleFmt))
	switch {
	case strings.HasPrefix(sf, "s16"):
		return 16
	case strings.HasPrefix(sf, "s24"):
		return 24
	case strings.HasPrefix(sf, "s32"):
		return 24
	default:
		return 0
	}
}

// scanAndRepairALACFile inspects a flat MP4/M4A ALAC file directly via pure-Go
// MP4 box parsing (no ffprobe subprocess). It always checks mono/stereo
// uncompressed escape frames (reading only 3 header bytes + 4 tail bytes per
// candidate frame) and repairs missing TYPE_END markers or dirty trailing
// alignment padding bits in place. When checkCompressed is true, it also walks
// compressed mono/stereo ALAC frames to repair missing/corrupted TYPE_END or
// dirty padding.
//
// The file is opened read-only until a repair is actually required, so clean
// files are never modified. When defects are found and pack_date/software are
// missing from path's moov, fallbackMetaPath (e.g., the pre-remux Apple fMP4)
// is consulted lazily for diagnostics.
func scanAndRepairALACFile(path string, checkCompressed bool, fallbackMetaPath string) (alacIntegrityReport, error) {
	var report alacIntegrityReport
	rf, err := os.Open(path)
	if err != nil {
		return report, err
	}
	defer func() { _ = rf.Close() }()
	info, err := rf.Stat()
	if err != nil {
		return report, err
	}
	fileSize := info.Size()
	moov, err := mp4ReadMoov(rf, fileSize)
	if err != nil {
		return report, fmt.Errorf("read moov: %w", err)
	}
	if len(moov) == 0 {
		return report, nil
	}
	init, stbl, isALAC := parseALACMoov(moov)
	if !isALAC {
		return report, nil
	}
	report.IsALAC = true
	report.Bits = init.BitDepth
	report.SampleRate = init.SampleRate
	if report.SampleRate <= 0 {
		report.SampleRate = init.Timescale
	}
	report.Channels = init.Channels
	if !init.PackDate.IsZero() {
		report.PackDate = init.PackDate.Format("2006-01-02")
	}
	report.Software = init.Software

	// Packet duration must be in audio sample units for packet size matching.
	if init.Timescale <= 0 || (init.SampleRate > 0 && init.Timescale != init.SampleRate) {
		return report, nil
	}
	wantTag, ok := alacExpectedElementTag(init.Channels)
	if !ok {
		return report, nil
	}

	samples, err := parseALACSampleTable(moov, stbl)
	if err != nil {
		return report, fmt.Errorf("parse ALAC sample table: %w", err)
	}
	report.TotalFrames = len(samples)

	var wf *os.File
	defer func() {
		if wf != nil {
			_ = wf.Close()
		}
	}()
	writeAt := func(p []byte, off int64) error {
		if wf == nil {
			wf, err = os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				return err
			}
		}
		_, err = wf.WriteAt(p, off)
		return err
	}

	var hdr [3]byte
	var tail [4]byte
	var compBuf []byte
	for _, s := range samples {
		if s.duration <= 0 || s.size < 4 || s.offset < 0 || s.offset+int64(s.size) > fileSize {
			continue
		}
		expectedSize, endBitOffset, ok := alacExpectedUncompressedPacketSize(s.duration, init.Channels, init.BitDepth)
		if !ok {
			continue
		}
		if s.size == expectedSize {
			// Fast path: read only the 3-byte element header and 4-byte tail.
			if _, err := rf.ReadAt(hdr[:], s.offset); err != nil {
				return report, fmt.Errorf("read ALAC escape header at %d: %w", s.offset, err)
			}
			if !isALACUncompressedEscapeHeader(hdr[:], init.Channels) {
				continue
			}
			report.EscapeFrames++
			tailOff := s.offset + int64(s.size) - 4
			if _, err := rf.ReadAt(tail[:], tailOff); err != nil {
				return report, fmt.Errorf("read ALAC escape tail at %d: %w", tailOff, err)
			}
			status, patched := inspectAndRepairALACUncompressedEscapeTail(tail[:], expectedSize, endBitOffset)
			if !patched {
				continue
			}
			if status == alacTailMissingEnd {
				report.MissingEndFrames++
			} else if status == alacTailDirtyPadding {
				report.DirtyPaddingFrames++
			}
			if err := writeAt(tail[:], tailOff); err != nil {
				return report, fmt.Errorf("write repaired ALAC escape tail at %d: %w", tailOff, err)
			}
			report.RepairedEscape++
			continue
		}
		if !checkCompressed || s.size >= expectedSize {
			continue
		}
		if _, err := rf.ReadAt(hdr[:], s.offset); err != nil {
			return report, fmt.Errorf("read ALAC header at %d: %w", s.offset, err)
		}
		if readBitFieldBE(hdr[:], 0, 3) != wantTag || readBitFieldBE(hdr[:], 22, 1) != 0 {
			continue
		}
		if cap(compBuf) < s.size {
			compBuf = make([]byte, s.size)
		} else {
			compBuf = compBuf[:s.size]
		}
		if _, err := rf.ReadAt(compBuf, s.offset); err != nil {
			return report, fmt.Errorf("read ALAC packet at %d: %w", s.offset, err)
		}
		status, patched := inspectAndRepairALACCompressedPacket(compBuf, s.duration, init.Channels, init.BitDepth, init.Rice)
		if !patched {
			continue
		}
		if status == alacTailMissingEnd {
			report.MissingEndFrames++
		} else if status == alacTailDirtyPadding {
			report.DirtyPaddingFrames++
		}
		// Only write the trailing bytes (TYPE_END + padding span at most the last 2 bytes).
		writeStart := s.size - 2
		if err := writeAt(compBuf[writeStart:], s.offset+int64(writeStart)); err != nil {
			return report, fmt.Errorf("write repaired ALAC packet tail at %d: %w", s.offset+int64(writeStart), err)
		}
		report.RepairedCompressed++
	}

	if report.HasDefects() && fallbackMetaPath != "" && (report.PackDate == "" || report.Software == "") {
		fbDate, fbSw := readFallbackMP4Meta(fallbackMetaPath)
		if report.PackDate == "" {
			report.PackDate = fbDate
		}
		if report.Software == "" {
			report.Software = fbSw
		}
	}
	return report, nil
}

// --- Fragmented (moof/trun) vs progressive (stsz/stts) MP4 sample integrity ---

const mp4IntegrityDurationTolSec = 0.25

type mp4SampleStats struct {
	Samples   uint64
	Ticks     uint64
	Timescale uint32
	Fragments int
}

func (s mp4SampleStats) seconds() float64 {
	if s.Timescale == 0 {
		return 0
	}
	return float64(s.Ticks) / float64(s.Timescale)
}

func parseMP4TrackID(b []byte, trak alacMP4Box) uint32 {
	tkhd, ok := mp4Find(b, trak.start, trak.end, "tkhd")
	if !ok || tkhd.start+16 > tkhd.end {
		return 0
	}
	off := tkhd.start + 12
	if b[tkhd.start] == 1 {
		off = tkhd.start + 20
	}
	if off+4 > tkhd.end {
		return 0
	}
	return binary.BigEndian.Uint32(b[off : off+4])
}

func parseMP4MediaTimescale(b []byte, trak alacMP4Box) uint32 {
	mdhd, ok := mp4Find(b, trak.start, trak.end, "mdia", "mdhd")
	if !ok || mdhd.start+16 > mdhd.end {
		return 0
	}
	off := mdhd.start + 12
	if b[mdhd.start] == 1 {
		off = mdhd.start + 20
	}
	if off+4 > mdhd.end {
		return 0
	}
	return binary.BigEndian.Uint32(b[off : off+4])
}

func findAudioTrak(b []byte, moov alacMP4Box) (alacMP4Box, bool) {
	for _, trak := range mp4Children(b, moov.start, moov.end) {
		if trak.typ != "trak" {
			continue
		}
		if _, ok := mp4Find(b, trak.start, trak.end, "mdia", "minf", "smhd"); ok {
			return trak, true
		}
	}
	return alacMP4Box{}, false
}

// parseFragmentedMP4AudioStats walks top-level moov and moof boxes via ReadAt
// (never reading mdat) and sums every audio sample and tick declared across all
// fragments and trun boxes. Returns zero Samples for non-fragmented files.
func parseFragmentedMP4AudioStats(path string) (mp4SampleStats, error) {
	var stats mp4SampleStats
	f, err := os.Open(path)
	if err != nil {
		return stats, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return stats, err
	}
	fileSize := info.Size()
	var audioTrackID uint32
	var trexDuration uint64

	var hdr [16]byte
	var pos int64
	for pos+8 <= fileSize {
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			if err == io.EOF {
				break
			}
			return stats, err
		}
		sz := uint64(binary.BigEndian.Uint32(hdr[:4]))
		boxHdr := int64(8)
		if sz == 1 {
			if pos+16 > fileSize {
				break
			}
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return stats, err
			}
			sz = binary.BigEndian.Uint64(hdr[8:16])
			boxHdr = 16
		} else if sz == 0 {
			sz = uint64(fileSize - pos)
		}
		if sz < uint64(boxHdr) || sz > uint64(fileSize-pos) {
			break
		}
		typ := string(hdr[4:8])
		if typ == "moov" || typ == "moof" {
			bodyLen := int64(sz) - boxHdr
			if bodyLen > alacMaxMoovBytes {
				return stats, fmt.Errorf("%s box too large (%d bytes)", typ, bodyLen)
			}
			body := make([]byte, int(bodyLen))
			if bodyLen > 0 {
				if _, err := f.ReadAt(body, pos+boxHdr); err != nil {
					return stats, err
				}
			}
			if typ == "moov" {
				moovBox := alacMP4Box{typ: "moov", start: 0, end: len(body)}
				if trak, ok := findAudioTrak(body, moovBox); ok {
					audioTrackID = parseMP4TrackID(body, trak)
					stats.Timescale = parseMP4MediaTimescale(body, trak)
				}
				if mvex, ok := mp4Find(body, 0, len(body), "mvex"); ok {
					var fallbackDur uint64
					hasFallback := false
					for _, child := range mp4Children(body, mvex.start, mvex.end) {
						if child.typ != "trex" || child.start+16 > child.end {
							continue
						}
						tid := binary.BigEndian.Uint32(body[child.start+4 : child.start+8])
						dur := uint64(binary.BigEndian.Uint32(body[child.start+12 : child.start+16]))
						if !hasFallback {
							fallbackDur = dur
							hasFallback = true
						}
						if audioTrackID != 0 && tid == audioTrackID {
							trexDuration = dur
							hasFallback = false
							break
						}
					}
					if hasFallback {
						trexDuration = fallbackDur
					}
				}
			} else {
				stats.Fragments++
				for _, traf := range mp4Children(body, 0, len(body)) {
					if traf.typ != "traf" {
						continue
					}
					kids := mp4Children(body, traf.start, traf.end)
					defaultDur := trexDuration
					skipTraf := false
					for _, k := range kids {
						if k.typ != "tfhd" || k.start+8 > k.end {
							continue
						}
						tid := binary.BigEndian.Uint32(body[k.start+4 : k.start+8])
						if audioTrackID != 0 && tid != audioTrackID {
							skipTraf = true
							break
						}
						flags := binary.BigEndian.Uint32(body[k.start:k.start+4]) & 0xFFFFFF
						p := k.start + 8
						if flags&0x01 != 0 {
							p += 8 // base_data_offset
						}
						if flags&0x02 != 0 {
							p += 4 // sample_description_index
						}
						if flags&0x08 != 0 && p+4 <= k.end {
							defaultDur = uint64(binary.BigEndian.Uint32(body[p : p+4]))
						}
						break
					}
					if skipTraf {
						continue
					}
					for _, trun := range kids {
						if trun.typ != "trun" || trun.start+8 > trun.end {
							continue
						}
						flags := binary.BigEndian.Uint32(body[trun.start:trun.start+4]) & 0xFFFFFF
						count := uint64(binary.BigEndian.Uint32(body[trun.start+4 : trun.start+8]))
						if count > alacMaxSampleCount || stats.Samples > alacMaxSampleCount-count {
							return stats, fmt.Errorf("fragmented sample count exceeds limit")
						}
						stats.Samples += count
						if flags&0x100 == 0 {
							stats.Ticks += count * defaultDur
							continue
						}
						p := trun.start + 8
						if flags&0x01 != 0 {
							p += 4 // data_offset
						}
						if flags&0x04 != 0 {
							p += 4 // first_sample_flags
						}
						if p > trun.end {
							return stats, fmt.Errorf("truncated trun box header")
						}
						stride := uint64(4) // sample_duration
						if flags&0x200 != 0 {
							stride += 4 // sample_size
						}
						if flags&0x400 != 0 {
							stride += 4 // sample_flags
						}
						if flags&0x800 != 0 {
							stride += 4 // sample_composition_time_offset
						}
						if count > 0 && stride > uint64(trun.end-p)/count {
							return stats, fmt.Errorf("truncated trun sample table")
						}
						for i := uint64(0); i < count; i++ {
							off := p + int(i*stride)
							stats.Ticks += uint64(binary.BigEndian.Uint32(body[off : off+4]))
						}
					}
				}
			}
		}
		pos += int64(sz)
	}
	return stats, nil
}

// parseProgressiveMP4AudioStats reads the audio track's stsz sample count and
// stts total duration ticks from a flat MP4/M4A file's moov box.
func parseProgressiveMP4AudioStats(path string) (mp4SampleStats, error) {
	var stats mp4SampleStats
	f, err := os.Open(path)
	if err != nil {
		return stats, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return stats, err
	}
	moov, err := mp4ReadMoov(f, info.Size())
	if err != nil || len(moov) == 0 {
		return stats, err
	}
	moovBox, ok := mp4Find(moov, 0, len(moov), "moov")
	if !ok {
		return stats, nil
	}
	trak, ok := findAudioTrak(moov, moovBox)
	if !ok {
		return stats, nil
	}
	stats.Timescale = parseMP4MediaTimescale(moov, trak)
	stbl, ok := mp4Find(moov, trak.start, trak.end, "mdia", "minf", "stbl")
	if !ok {
		return stats, nil
	}
	if stsz, ok := mp4Find(moov, stbl.start, stbl.end, "stsz"); ok && stsz.start+12 <= stsz.end {
		stats.Samples = uint64(binary.BigEndian.Uint32(moov[stsz.start+8 : stsz.start+12]))
	}
	if stts, ok := mp4Find(moov, stbl.start, stbl.end, "stts"); ok && stts.start+8 <= stts.end {
		entries := uint64(binary.BigEndian.Uint32(moov[stts.start+4 : stts.start+8]))
		if entries > uint64(stts.end-stts.start-8)/8 {
			return stats, fmt.Errorf("truncated stts table")
		}
		for i := uint64(0); i < entries; i++ {
			off := stts.start + 8 + int(i*8)
			count := uint64(binary.BigEndian.Uint32(moov[off : off+4]))
			delta := uint64(binary.BigEndian.Uint32(moov[off+4 : off+8]))
			stats.Ticks += count * delta
		}
	}
	return stats, nil
}

// checkMP4SampleIntegrity verifies that the remuxed progressive MP4 holds the
// same audio sample count and duration as the fragmented source package. It
// returns a human-readable mismatch reason (empty when clean or non-fragmented).
func checkMP4SampleIntegrity(srcPath, dstPath string) (string, mp4SampleStats, mp4SampleStats, error) {
	want, err := parseFragmentedMP4AudioStats(srcPath)
	if err != nil {
		return "", want, mp4SampleStats{}, err
	}
	if want.Samples == 0 {
		return "", want, mp4SampleStats{}, nil
	}
	got, err := parseProgressiveMP4AudioStats(dstPath)
	if err != nil {
		return "", want, got, err
	}
	if got.Samples != want.Samples {
		return fmt.Sprintf("remuxed file has %d of %d audio frames (%.1fs of %.1fs across %d fragments)",
			got.Samples, want.Samples, got.seconds(), want.seconds(), want.Fragments), want, got, nil
	}
	if want.Timescale > 0 && got.Timescale > 0 && math.Abs(got.seconds()-want.seconds()) > mp4IntegrityDurationTolSec {
		return fmt.Sprintf("remuxed file timing mismatch: %.3fs declared for %.3fs source (%d frames)",
			got.seconds(), want.seconds(), got.Samples), want, got, nil
	}
	return "", want, got, nil
}
