package utils

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"main/utils/structs"
	"main/utils/task"
)

// ProgressFunc reports conversion progress.
type ProgressFunc func(phase string, done, total int64)

// CONVERSION FEATURE: Determine if source codec is lossy (rough heuristic by extension/codec name).
func isLossySource(ext string, codec string) bool {
	ext = strings.ToLower(ext)
	if ext == ".m4a" && (codec == "AAC" || strings.Contains(codec, "AAC") || strings.Contains(codec, "ATMOS")) {
		return true
	}
	if ext == ".mp3" || ext == ".opus" || ext == ".ogg" {
		return true
	}
	return false
}

func normalizeLyrics(lrc string) string {
	lrc = strings.ReplaceAll(lrc, "\r\n", "\n")
	lrc = strings.ReplaceAll(lrc, "\r", "\n")
	return lrc
}

// FLAC stores METADATA_BLOCK_PICTURE length in a 24-bit integer (max 16,777,215 bytes),
// including the picture header, MIME type, and description. Reserve 64 KiB headroom.
const flacMaxCoverBytes = 16*1024*1024 - 64*1024

// PrepareFlacCover ensures the image passed to ffmpeg fits inside FLAC's 16 MiB
// METADATA_BLOCK_PICTURE limit. Oversized covers are re-encoded to a temporary
// JPEG without modifying the original cover file on disk.
func PrepareFlacCover(ffmpegPath, coverPath string) (string, func(), error) {
	noop := func() {}
	if coverPath == "" {
		return "", noop, nil
	}
	info, err := os.Stat(coverPath)
	if err != nil {
		return "", noop, err
	}
	if info.Size() <= flacMaxCoverBytes {
		return coverPath, noop, nil
	}
	return reencodeFlacCover(ffmpegPath, coverPath, info.Size())
}

// reencodeFlacCover always re-encodes coverPath to a temporary JPEG under flacMaxCoverBytes.
func reencodeFlacCover(ffmpegPath, coverPath string, origSize int64) (string, func(), error) {
	noop := func() {}
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}

	tiers := []struct {
		maxSide int
		qv      int
	}{
		{0, 2},
		{0, 4},
		{3000, 3},
		{2048, 4},
		{1600, 5},
		{1280, 6},
	}

	var lastErr error
	for _, tier := range tiers {
		tmp, err := os.CreateTemp("", "amdl-flac-cover-*.jpg")
		if err != nil {
			return "", noop, err
		}
		tmpPath := tmp.Name()
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", noop, err
		}

		args := []string{"-y", "-i", coverPath}
		label := fmt.Sprintf("orig q%d", tier.qv)
		if tier.maxSide > 0 {
			vf := fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", tier.maxSide, tier.maxSide)
			args = append(args, "-vf", vf)
			label = fmt.Sprintf("max %dpx q%d", tier.maxSide, tier.qv)
		}
		args = append(args, "-frames:v", "1", "-q:v", strconv.Itoa(tier.qv), tmpPath)

		resizeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(resizeCtx, ffmpegPath, args...)
		output, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("ffmpeg cover encode (%s) failed: %v: %s", label, runErr, strings.TrimSpace(string(output)))
			continue
		}

		outInfo, statErr := os.Stat(tmpPath)
		if statErr != nil || outInfo.Size() == 0 {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("ffmpeg cover encode (%s) produced empty output", label)
			continue
		}
		if outInfo.Size() <= flacMaxCoverBytes {
			fmt.Printf("[cover] Re-encoded cover for FLAC embed (%.2fMB -> %.2fMB, %s): %s\n",
				float64(origSize)/(1024*1024), float64(outInfo.Size())/(1024*1024), label, filepath.Base(coverPath))
			return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
		}
		_ = os.Remove(tmpPath)
		lastErr = fmt.Errorf("re-encoded cover still too large (%.2fMB > %.2fMB) at %s",
			float64(outInfo.Size())/(1024*1024), float64(flacMaxCoverBytes)/(1024*1024), label)
	}
	return "", noop, lastErr
}

// HasFlacPicture reports whether a FLAC file contains a METADATA_BLOCK_PICTURE (type 6) block.
func HasFlacPicture(flacPath string) bool {
	f, err := os.Open(flacPath)
	if err != nil {
		return false
	}
	defer f.Close()

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return false
	}

	var hdr [4]byte
	for {
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return false
		}
		isLast := (hdr[0] & 0x80) != 0
		blockType := hdr[0] & 0x7f
		if blockType == 6 {
			return true
		}
		if isLast {
			return false
		}
		blockLen := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		if _, err := f.Seek(blockLen, io.SeekCurrent); err != nil {
			return false
		}
	}
}

// EmbedFlacPicture re-encodes coverPath to a JPEG under FLAC's 16 MiB picture
// block limit and remuxes it into an existing FLAC file without re-encoding audio.
func EmbedFlacPicture(ffmpegPath, flacPath, coverPath string) error {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	info, err := os.Stat(coverPath)
	if err != nil {
		return err
	}
	coverJPG, cleanup, err := reencodeFlacCover(ffmpegPath, coverPath, info.Size())
	if err != nil {
		return err
	}
	defer cleanup()

	tmpPath := flacPath + ".pic.tmp.flac"
	args := []string{
		"-y",
		"-i", flacPath,
		"-i", coverJPG,
		"-map", "0:a",
		"-map", "1:v",
		"-map_metadata", "0",
		"-c:a", "copy",
		"-c:v", "copy",
		"-disposition:v", "attached_pic",
		tmpPath,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ffmpeg cover remux error: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if !HasFlacPicture(tmpPath) {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("no METADATA_BLOCK_PICTURE written after cover re-encode")
	}
	if err := os.Rename(tmpPath, flacPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// CONVERSION FEATURE: Build ffmpeg arguments for desired target.
func buildFFmpegArgs(ffmpegPath, inPath, outPath, targetFmt, extraArgs string, coverPath string, lyrics string) ([]string, error) {
	args := []string{"-y", "-i", inPath}
	if coverPath != "" {
		args = append(args, "-i", coverPath)
	}
	switch targetFmt {
	case "flac":
		if coverPath != "" {
			args = append(args,
				"-map", "0:a",
				"-map", "1:v",
				"-c:a", "flac",
				"-c:v", "copy",
				"-disposition:v", "attached_pic",
			)
		} else {
			args = append(args, "-map", "0:a", "-c:a", "flac")
		}
	case "mp3":
		args = append(args, "-vn")
		// VBR quality 2 ~ high quality
		args = append(args, "-c:a", "libmp3lame", "-qscale:a", "2")
	case "opus":
		args = append(args, "-vn")
		// Medium/high quality
		args = append(args, "-c:a", "libopus", "-b:a", "192k", "-vbr", "on")
	case "wav":
		args = append(args, "-vn")
		args = append(args, "-c:a", "pcm_s16le")
	case "copy":
		args = append(args, "-vn")
		// Just container copy (probably pointless for same container)
		args = append(args, "-c", "copy")
	default:
		return nil, fmt.Errorf("unsupported convert-format: %s", targetFmt)
	}
	if targetFmt == "flac" && lyrics != "" {
		args = append(args, "-metadata", fmt.Sprintf("LYRICS=%s", normalizeLyrics(lyrics)))
	}
	if extraArgs != "" {
		// naive split; for complex quoting you could enhance
		args = append(args, strings.Fields(extraArgs)...)
	}
	args = append(args, outPath)
	return args, nil
}

// findConvertDecodeError inspects ffmpeg conversion output for audio decode
// errors that can leave ffmpeg exiting 0 while silently dropping corrupted
// frames from the output stream.
func findConvertDecodeError(output string) (string, bool) {
	lower := strings.ToLower(output)
	for _, marker := range []string{
		"error submitting packet to decoder",
		"invalid element channel count",
		"invalid data found when processing input",
		"error while decoding stream",
		"not yet implemented in ffmpeg",
		"corrupt input packet",
		"corrupt decoded frame",
	} {
		if strings.Contains(lower, marker) {
			return marker, true
		}
	}
	return "", false
}

func probeAudioStreamDurationSec(parentCtx context.Context, path string) float64 {
	if path == "" {
		return 0
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	).Output()
	if err == nil {
		if s := strings.TrimSpace(string(out)); s != "" && s != "N/A" {
			if dur, convErr := strconv.ParseFloat(s, 64); convErr == nil && dur > 0 {
				return dur
			}
		}
	}
	out, err = exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	).Output()
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(out))
	if s == "" || s == "N/A" {
		return 0
	}
	dur, convErr := strconv.ParseFloat(s, 64)
	if convErr != nil || dur <= 0 {
		return 0
	}
	return dur
}

func checkConvertedDuration(srcDurSec, outDurSec float64) error {
	if srcDurSec <= 0 || outDurSec <= 0 {
		return nil
	}
	tol := srcDurSec * 0.01
	if tol < 0.5 {
		tol = 0.5
	}
	if outDurSec < srcDurSec-tol || outDurSec > srcDurSec+tol {
		return fmt.Errorf("converted duration %.3fs mismatches source %.3fs (tol %.3fs)", outDurSec, srcDurSec, tol)
	}
	return nil
}

// ConvertIfNeeded performs post-download conversion when enabled.
func ConvertIfNeeded(track *task.Track, lrc string, cfg *structs.ConfigSet, coverPath string, progress ProgressFunc) {
	_ = ConvertIfNeededWithContext(context.Background(), track, lrc, cfg, coverPath, progress)
}

// ConvertIfNeededWithContext performs post-download conversion honoring ctx
// cancellation and returning any cancellation or ffmpeg error.
func ConvertIfNeededWithContext(parentCtx context.Context, track *task.Track, lrc string, cfg *structs.ConfigSet, coverPath string, progress ProgressFunc) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := parentCtx.Err(); err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	if !cfg.ConvertAfterDownload {
		return nil
	}
	if cfg.ConvertFormat == "" {
		return nil
	}
	srcPath := track.SavePath
	if srcPath == "" {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(srcPath))
	targetFmt := strings.ToLower(cfg.ConvertFormat)

	// Map extension for output
	if targetFmt == "copy" {
		fmt.Println("Convert (copy) requested; skipping because it produces no new format.")
		return nil
	}

	if cfg.ConvertSkipIfSourceMatch {
		if ext == "."+targetFmt {
			fmt.Printf("Conversion skipped (already %s)\n", targetFmt)
			return nil
		}
	}

	outBase := strings.TrimSuffix(srcPath, ext)
	outPath := outBase + "." + targetFmt

	// Handle lossy -> lossless cases: optionally skip or warn
	if (targetFmt == "flac" || targetFmt == "wav") && isLossySource(ext, track.Codec) {
		if cfg.ConvertSkipLossyToLossless {
			fmt.Println("Skipping conversion: source appears lossy and target is lossless; configured to skip.")
			return nil
		}
		if cfg.ConvertWarnLossyToLossless {
			fmt.Println("Warning: Converting lossy source to lossless container will not improve quality.")
		}
	}

	if _, err := exec.LookPath(cfg.FFmpegPath); err != nil {
		fmt.Printf("ffmpeg not found at '%s'; skipping conversion.\n", cfg.FFmpegPath)
		return fmt.Errorf("ffmpeg not found at %q: %w", cfg.FFmpegPath, err)
	}

	if progress != nil {
		progress("Converting", 0, 0)
	}
	embedCoverPath := coverPath
	if targetFmt == "flac" && coverPath != "" {
		var cleanupCover func()
		var prepErr error
		embedCoverPath, cleanupCover, prepErr = PrepareFlacCover(cfg.FFmpegPath, coverPath)
		if prepErr != nil {
			fmt.Printf("[cover] Failed to prepare cover art for FLAC embed: %v\n", prepErr)
			embedCoverPath = ""
		}
		if cleanupCover != nil {
			defer cleanupCover()
		}
	}

	args, err := buildFFmpegArgs(cfg.FFmpegPath, srcPath, outPath, targetFmt, cfg.ConvertExtraArgs, embedCoverPath, lrc)
	if err != nil {
		fmt.Println("Conversion config error:", err)
		return err
	}

	ctx, cancel := context.WithTimeout(parentCtx, 5*time.Minute)
	defer cancel()
	fmt.Printf("Converting -> %s ...\n", targetFmt)
	cmd := exec.CommandContext(ctx, cfg.FFmpegPath, args...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(outPath)
		fmt.Printf("Conversion failed: %v\n%s\n", err, strings.TrimSpace(string(out)))
		// leave original
		return err
	}
	if marker, bad := findConvertDecodeError(string(out)); bad {
		_ = os.Remove(outPath)
		fmt.Printf("Conversion rejected due to decode error (%s): %s\n", marker, filepath.Base(outPath))
		return fmt.Errorf("conversion reported decode error (%s): %s", marker, strings.TrimSpace(string(out)))
	}
	srcDur := probeAudioStreamDurationSec(ctx, srcPath)
	outDur := probeAudioStreamDurationSec(ctx, outPath)
	if durErr := checkConvertedDuration(srcDur, outDur); durErr != nil {
		_ = os.Remove(outPath)
		fmt.Printf("Conversion rejected due to duration mismatch: %v\n", durErr)
		return durErr
	}
	fmt.Printf("Conversion completed in %s: %s\n", time.Since(start).Truncate(time.Millisecond), filepath.Base(outPath))

	if targetFmt == "flac" {
		if embedCoverPath != "" {
			if HasFlacPicture(outPath) {
				fmt.Printf("[cover] Embedded cover art in FLAC: %s\n", filepath.Base(outPath))
			} else {
				fmt.Printf("[cover] Missing cover art in FLAC after conversion, re-encoding and retrying: %s\n", filepath.Base(outPath))
				for _, line := range strings.Split(string(out), "\n") {
					if strings.Contains(strings.ToLower(line), "picture") {
						fmt.Printf("[cover] ffmpeg: %s\n", strings.TrimSpace(line))
					}
				}
				if retryErr := EmbedFlacPicture(cfg.FFmpegPath, outPath, coverPath); retryErr != nil {
					fmt.Printf("[cover] Failed to embed cover art in FLAC: %v\n", retryErr)
				} else {
					fmt.Printf("[cover] Embedded cover art in FLAC (after re-encode): %s\n", filepath.Base(outPath))
				}
			}
		}
		if lrc != "" {
			fmt.Printf("[lyrics] Embedded lyrics in FLAC: %s\n", filepath.Base(outPath))
		} else {
			fmt.Printf("[lyrics] No lyrics embedded in FLAC: %s\n", filepath.Base(outPath))
		}
	}

	if !cfg.ConvertKeepOriginal {
		if err := os.Remove(srcPath); err != nil {
			fmt.Println("Failed to remove original after conversion:", err)
		} else {
			track.SavePath = outPath
			track.SaveName = filepath.Base(outPath)
			fmt.Println("Original removed.")
		}
	} else {
		// Keep both but point track to new file (optional decision)
		track.SavePath = outPath
		track.SaveName = filepath.Base(outPath)
	}
	return nil
}

// HasFlacLyrics checks whether a FLAC file has lyrics embedded in its metadata tags (LYRICS or UNSYNCEDLYRICS).
func HasFlacLyrics(ctx context.Context, flacPath string) bool {
	if flacPath == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format_tags=LYRICS:format_tags=lyrics:format_tags=UNSYNCEDLYRICS:format_tags=unsyncedlyrics",
		"-of", "default=noprint_wrappers=1:nokey=1",
		flacPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return len(strings.TrimSpace(string(out))) > 0
}

// EmbedFlacLyrics losslessly injects Vorbis LYRICS into an existing FLAC file in-place using ffmpeg stream copy.
func EmbedFlacLyrics(ffmpegPath, flacPath, lrc string) error {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	tmpPath := flacPath + ".tmp.flac"
	args := []string{
		"-y",
		"-i", flacPath,
		"-map", "0",
		"-c", "copy",
		"-metadata", fmt.Sprintf("LYRICS=%s", normalizeLyrics(lrc)),
		tmpPath,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ffmpeg stream-copy error: %v, out: %s", err, string(out))
	}
	if err := os.Rename(tmpPath, flacPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// CheckOrEmbedFlacLyrics checks whether an existing FLAC file already has lyrics embedded.
// If missing and lyrics are available with embed enabled, embeds them losslessly in-place.
// Logs whether lyrics were already embedded, newly embedded, or not embedded.
// Returns true if the FLAC file currently has embedded lyrics.
func CheckOrEmbedFlacLyrics(ctx context.Context, ffmpegPath string, flacPath string, lrc string, embedEnabled bool) bool {
	if !strings.EqualFold(filepath.Ext(flacPath), ".flac") {
		return false
	}
	base := filepath.Base(flacPath)
	if HasFlacLyrics(ctx, flacPath) {
		fmt.Printf("[lyrics] Lyrics already embedded in FLAC: %s\n", base)
		return true
	}
	if lrc != "" && embedEnabled {
		if err := EmbedFlacLyrics(ffmpegPath, flacPath, lrc); err != nil {
			fmt.Printf("[lyrics] Failed to embed lyrics in existing FLAC: %v\n", err)
			return false
		}
		fmt.Printf("[lyrics] Embedded lyrics in existing FLAC: %s\n", base)
		return true
	}
	fmt.Printf("[lyrics] No lyrics embedded in FLAC: %s\n", base)
	return false
}
