package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	alacHeaderBits         = 23
	alacEndTagBits         = 3
	alacTypeCPE            = 1
	alacTypeEnd            = 7
	alacMaxRepairFrameSize = 4096 * 4
	alacDefaultRiceMult    = 40
	alacDefaultRiceInit    = 10
	alacDefaultRiceLimit   = 14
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

type alacProbeData struct {
	Packets []struct {
		Duration int    `json:"duration"`
		Size     string `json:"size"`
		Pos      string `json:"pos"`
	} `json:"packets"`
	Streams []struct {
		CodecName        string `json:"codec_name"`
		SampleRate       string `json:"sample_rate"`
		TimeBase         string `json:"time_base"`
		Channels         int    `json:"channels"`
		BitsPerRawSample string `json:"bits_per_raw_sample"`
		SampleFmt        string `json:"sample_fmt"`
		Extradata        string `json:"extradata"`
	} `json:"streams"`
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

func alacExpectedUncompressedPacketSize(frameSamples, channels, bitDepth int) (size int, endBitOffset int, ok bool) {
	if frameSamples <= 0 || frameSamples > alacMaxRepairFrameSize {
		return 0, 0, false
	}
	if channels != 2 {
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

// patchALACUncompressedEscapePacket inspects a single raw ALAC packet and, if
// it is a stereo uncompressed escape frame whose 3-bit TYPE_END (0b111) marker
// is missing or corrupted, restores TYPE_END and zeroes trailing pad bits.
// It returns true only when buf was modified.
func patchALACUncompressedEscapePacket(buf []byte, frameSamples, channels, bitDepth int) bool {
	expectedSize, endBitOffset, ok := alacExpectedUncompressedPacketSize(frameSamples, channels, bitDepth)
	if !ok || len(buf) != expectedSize || len(buf) < 4 {
		return false
	}
	// ALAC CPE header (23 bits):
	//   [0..2]   tag = 1 (TYPE_CPE)
	//   [3..6]   element_instance_tag = 0
	//   [7..18]  unused = 0
	//   [19]     has_size = 0
	//   [20..21] unused_bytes = 0
	//   [22]     is_not_compressed = 1
	tag := readBitFieldBE(buf, 0, 3)
	elemInst := readBitFieldBE(buf, 3, 4)
	unused := readBitFieldBE(buf, 7, 12)
	hasSize := readBitFieldBE(buf, 19, 1)
	unusedBytes := readBitFieldBE(buf, 20, 2)
	isUncompressed := readBitFieldBE(buf, 22, 1)
	if tag != alacTypeCPE || elemInst != 0 || unused != 0 || hasSize != 0 || unusedBytes != 0 || isUncompressed != 1 {
		return false
	}
	if readBitFieldBE(buf, endBitOffset, alacEndTagBits) == alacTypeEnd {
		return false
	}
	writeBitFieldBE(buf, endBitOffset, alacEndTagBits, alacTypeEnd)
	// Clear remaining byte-alignment padding bits after TYPE_END.
	for bit := endBitOffset + alacEndTagBits; bit < len(buf)*8; bit++ {
		shift := uint(7 - (bit % 8))
		buf[bit/8] &^= 1 << shift
	}
	return true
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

// findALACCompressedCPEEndBit walks a single compressed stereo TYPE_CPE ALAC
// packet and returns the exact bit offset of its trailing 3-bit element tag.
func findALACCompressedCPEEndBit(buf []byte, frameSamples, bitDepth int, params alacRiceParams) (int, bool) {
	if len(buf) < 4 || frameSamples <= 0 || frameSamples > alacMaxRepairFrameSize {
		return 0, false
	}
	switch bitDepth {
	case 16, 20, 24, 32:
	default:
		return 0, false
	}
	br := alacBitReader{buf: buf, n: len(buf) * 8}
	tag, ok := br.read(3)
	if !ok || tag != alacTypeCPE {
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
	// mix_bits (8) + mix_res (8)
	if _, ok := br.read(16); !ok {
		return 0, false
	}
	var pbFactors [2]int
	for ch := 0; ch < 2; ch++ {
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
		br.pos += outSamples * 2 * extraBits
		if br.pos > br.n {
			return 0, false
		}
	}
	readBps := bitDepth - extraBits + 1
	for ch := 0; ch < 2; ch++ {
		hm := (pbFactors[ch] * params.historyMult) >> 2
		if !br.walkALACRiceChannel(outSamples, readBps, params, hm) {
			return 0, false
		}
	}
	return br.pos, true
}

// patchALACCompressedCPEPacket inspects a compressed stereo TYPE_CPE ALAC
// packet and, if its exact end-of-frame bit position lands in the final byte
// boundary with a corrupted 3-bit TYPE_END marker, restores TYPE_END (0b111)
// and zeroes trailing alignment bits.
func patchALACCompressedCPEPacket(buf []byte, frameSamples, channels, bitDepth int, params alacRiceParams) bool {
	if channels != 2 || len(buf) < 4 {
		return false
	}
	endBit, ok := findALACCompressedCPEEndBit(buf, frameSamples, bitDepth, params)
	if !ok {
		return false
	}
	remBits := len(buf)*8 - endBit
	// TYPE_END is 3 bits followed by 0..7 byte-alignment padding bits.
	if remBits < alacEndTagBits || remBits > alacEndTagBits+7 {
		return false
	}
	if readBitFieldBE(buf, endBit, alacEndTagBits) == alacTypeEnd {
		return false
	}
	writeBitFieldBE(buf, endBit, alacEndTagBits, alacTypeEnd)
	for bit := endBit + alacEndTagBits; bit < len(buf)*8; bit++ {
		shift := uint(7 - (bit % 8))
		buf[bit/8] &^= 1 << shift
	}
	return true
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

// repairALACEscapeFramesInPlace scans a remuxed flat MP4/M4A ALAC file and
// patches any stereo uncompressed escape packets or compressed TYPE_CPE packets
// missing the trailing 3-bit TYPE_END terminator. Returns the number of patched
// packets.
func repairALACEscapeFramesInPlace(ctx context.Context, path string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_data",
		"-show_entries", "stream=codec_name,sample_rate,time_base,channels,bits_per_raw_sample,sample_fmt,extradata",
		"-show_entries", "packet=pos,size,duration",
		"-of", "json",
		path,
	).Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe ALAC packets: %w", err)
	}
	var data alacProbeData
	if err := json.Unmarshal(out, &data); err != nil {
		return 0, fmt.Errorf("parse ffprobe ALAC JSON: %w", err)
	}
	if len(data.Streams) == 0 {
		return 0, nil
	}
	st := data.Streams[0]
	if strings.ToLower(strings.TrimSpace(st.CodecName)) != "alac" || st.Channels != 2 {
		return 0, nil
	}
	sampleRate, err := strconv.Atoi(strings.TrimSpace(st.SampleRate))
	if err != nil || sampleRate <= 0 {
		return 0, nil
	}
	// Packet duration must be in audio sample units for our packet size check.
	if strings.TrimSpace(st.TimeBase) != fmt.Sprintf("1/%d", sampleRate) {
		return 0, nil
	}
	bitDepth := resolveALACBitDepth(st.BitsPerRawSample, st.SampleFmt)
	if bitDepth == 0 {
		return 0, nil
	}
	riceParams := parseALACRiceParams(st.Extradata)

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	fileSize := info.Size()

	var repaired int
	var buf []byte
	for _, pkt := range data.Packets {
		if pkt.Size == "" || pkt.Pos == "" || pkt.Duration <= 0 {
			continue
		}
		sz, err1 := strconv.ParseInt(pkt.Size, 10, 64)
		pos, err2 := strconv.ParseInt(pkt.Pos, 10, 64)
		if err1 != nil || err2 != nil || pos < 0 || sz <= 0 || pos+sz > fileSize {
			continue
		}
		if sz < 4 {
			continue
		}
		expectedSize, _, ok := alacExpectedUncompressedPacketSize(pkt.Duration, st.Channels, bitDepth)
		if !ok {
			continue
		}
		if cap(buf) < int(sz) {
			buf = make([]byte, int(sz))
		} else {
			buf = buf[:int(sz)]
		}
		if _, err := f.ReadAt(buf, pos); err != nil {
			return repaired, fmt.Errorf("read ALAC packet at %d: %w", pos, err)
		}
		var patched bool
		if sz == int64(expectedSize) && readBitFieldBE(buf, 22, 1) == 1 {
			patched = patchALACUncompressedEscapePacket(buf, pkt.Duration, st.Channels, bitDepth)
		} else if sz < int64(expectedSize) && readBitFieldBE(buf, 0, 3) == alacTypeCPE && readBitFieldBE(buf, 22, 1) == 0 {
			// Check near-max-size compressed frames (and any compressed CPE packet
			// whose end bit lands cleanly in the final byte boundary).
			patched = patchALACCompressedCPEPacket(buf, pkt.Duration, st.Channels, bitDepth, riceParams)
		}
		if !patched {
			continue
		}
		if _, err := f.WriteAt(buf, pos); err != nil {
			return repaired, fmt.Errorf("write repaired ALAC packet at %d: %w", pos, err)
		}
		repaired++
	}
	return repaired, nil
}
