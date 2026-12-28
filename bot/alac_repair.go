package main

import (
	"context"
	"encoding/json"
	"fmt"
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
)

type alacProbeData struct {
	Packets []struct {
		Duration int    `json:"duration"`
		Size     string `json:"size"`
		Pos      string `json:"pos"`
	} `json:"packets"`
	Streams []struct {
		CodecName         string `json:"codec_name"`
		SampleRate        string `json:"sample_rate"`
		TimeBase          string `json:"time_base"`
		Channels          int    `json:"channels"`
		BitsPerRawSample  string `json:"bits_per_raw_sample"`
		SampleFmt         string `json:"sample_fmt"`
	} `json:"streams"`
}

// isALACSyntaxVerifyErr reports whether verifyAudioFile failed with FFmpeg's
// native ALAC decoder syntax/channel-element errors (commonly triggered by
// Apple Music 24-bit uncompressed escape frames with a missing/corrupted
// TYPE_END terminator).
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
// patches any stereo uncompressed escape packets missing the 3-bit TYPE_END
// terminator. Returns the number of patched packets.
func repairALACEscapeFramesInPlace(ctx context.Context, path string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,time_base,channels,bits_per_raw_sample,sample_fmt",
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
		expectedSize, _, ok := alacExpectedUncompressedPacketSize(pkt.Duration, st.Channels, bitDepth)
		if !ok || sz != int64(expectedSize) {
			continue
		}
		if cap(buf) < expectedSize {
			buf = make([]byte, expectedSize)
		} else {
			buf = buf[:expectedSize]
		}
		if _, err := f.ReadAt(buf, pos); err != nil {
			return repaired, fmt.Errorf("read ALAC packet at %d: %w", pos, err)
		}
		if !patchALACUncompressedEscapePacket(buf, pkt.Duration, st.Channels, bitDepth) {
			continue
		}
		if _, err := f.WriteAt(buf, pos); err != nil {
			return repaired, fmt.Errorf("write repaired ALAC packet at %d: %w", pos, err)
		}
		repaired++
	}
	return repaired, nil
}
