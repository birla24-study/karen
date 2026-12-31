package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apputils "main/utils"
	"main/utils/ampapi"
	"main/utils/lyrics"
	"main/utils/runv3"
	"main/utils/structs"
	"main/utils/task"
	"main/utils/wmclient"

	"github.com/fatih/color"
	"github.com/grafov/m3u8"
	"github.com/olekukonko/tablewriter"
	"github.com/spf13/pflag"
	"github.com/zhaarey/go-mp4tag"
	"gopkg.in/yaml.v2"
)

var (
	forbiddenNames = regexp.MustCompile(`[/\\<>:"|?*]`)
	wmClient       *wmclient.Client
	artist_select  bool
	debug_mode     bool
	Config         structs.ConfigSet
	searchMetaMu   sync.Mutex
	searchMetaByID = make(map[string]AudioMeta)
)

type AudioMeta struct {
	TrackID        string
	Title          string
	Performer      string
	DurationMillis int64
	AlbumName      string
	ReleaseDate    string
	ContentRating  string
	Quality        string
	Codec          string
	// ActualFormat is the REAL codec of the delivered file, probed from disk with
	// ffprobe after remux (alac|aac|flac|atmos), as opposed to Codec which is the
	// REQUESTED codec. They diverge whenever a rip falls back (lossless→AAC, the
	// Widevine AAC fallback) or -atmos degrades. Only this may set the catalog tier.
	// Empty when ffprobe is unavailable or the probe fails (→ caption falls back to
	// the requested format, the old behavior).
	ActualFormat string
	// ISRC is the cross-source recording identity (catalog identity fallback after
	// adamID, D6). AlbumID is the parent album's adamID (set for album rips), used
	// for the album_zip artifact key. Both empty when unknown.
	ISRC       string
	AlbumID    string
	LyricsSync string
	// PlaylistName / PlaylistArtist are set only when the track was downloaded as
	// part of a playlist, so the Telegram caption can show the playlist's identity
	// instead of masquerading as the first track's album. Empty for albums/songs.
	PlaylistName       string
	PlaylistArtist     string
	PlaylistArtworkURL string
	PlaylistTrackCount int
	AlbumTrackCount    int
	SizeBytes          int64
}

func normalizeStorefront(sf string) string {
	sf = strings.ToLower(strings.TrimSpace(sf))
	if len(sf) != 2 {
		return ""
	}
	for i := 0; i < 2; i++ {
		if sf[i] < 'a' || sf[i] > 'z' {
			return ""
		}
	}
	return sf
}

func firstValidRegion(regions []string) string {
	for _, r := range regions {
		if sf := normalizeStorefront(r); sf != "" {
			return sf
		}
	}
	return ""
}

func resolveStorefront(sf string) string {
	if norm := normalizeStorefront(sf); norm != "" {
		return norm
	}
	if norm := normalizeStorefront(Config.Storefront); norm != "" {
		return norm
	}
	return "in"
}

func loadConfig() error {
	data, err := os.ReadFile("config.yaml")
	if err != nil {
		return err
	}
	err = yaml.Unmarshal(data, &Config)
	if err != nil {
		return err
	}
	Config.Storefront = normalizeStorefront(Config.Storefront)
	// MV defaults tuned for Telegram inline playback when unset in config.
	// Negative values (e.g. -1) mean uncapped ("Best").
	if Config.MVMax == 0 {
		Config.MVMax = 1080
	}
	if Config.MVAudioType == "" {
		Config.MVAudioType = "aac"
	}
	if Config.CoverSize == "" {
		Config.CoverSize = "5000x5000"
	}
	if Config.CoverFormat == "" {
		Config.CoverFormat = "jpg"
	}
	return nil
}

// probeAudioFormat reads the REAL codec of a delivered audio file via ffprobe and
// maps it to a canonical catalog format (alac|aac|flac|atmos). This is ground truth
// for the #karenidx caption + catalog tier — unlike the requested codec, it reflects
// fallbacks (lossless→AAC, Widevine AAC) and -atmos degradation. Returns "" on any
// error (ffprobe missing, unreadable file), so callers keep the requested format.
func canonicalAudioFormat(codec string) string {
	switch {
	case codec == "alac":
		return "alac"
	case codec == "flac":
		return "flac"
	case strings.Contains(codec, "eac3"), strings.Contains(codec, "ec-3"), strings.Contains(codec, "ac3"):
		return "atmos"
	case strings.Contains(codec, "aac"):
		return "aac"
	}
	return ""
}

func formatProbedQuality(codec string, sampleRate, bitDepth int) string {
	switch canonicalAudioFormat(codec) {
	case "alac", "flac":
		if bitDepth > 0 && sampleRate > 0 {
			return fmt.Sprintf("%dB-%gkHz", bitDepth, float64(sampleRate)/1000)
		}
	case "aac":
		return "256Kbps"
	}
	return ""
}

func probeAudioFormat(ctx context.Context, path string) string {
	codec, _, _ := probeAudioSpec(ctx, path)
	return canonicalAudioFormat(codec)
}

// probeAudioSpec reads codec_name, sample_rate, and bit depth of the primary audio
// stream via ffprobe (cached per RipState path). Returns ("", 0, 0) on error.
func probeAudioSpec(ctx context.Context, path string) (string, int, int) {
	if path == "" {
		return "", 0, 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rs := ripStateFrom(ctx)
	if codec, sr, bd, ok := rs.getProbedSpec(path); ok {
		return codec, sr, bd
	}
	// Hard cap: ffprobe on a local file returns in well under a second, but this runs
	// in EVERY track's completion path on the hours-long rip context. An unbounded
	// call that ever stalls would wedge that track — and a wedged track blocks the
	// per-release drain + the 20 GB mid-rip flush, stalling the whole batch rip.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,bits_per_raw_sample,sample_fmt",
		"-of", "default=nw=1",
		path,
	).Output()
	if err != nil {
		return "", 0, 0
	}
	var codec, sampleFmt string
	var sampleRate, bitDepth int
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "codec_name="):
			codec = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "codec_name=")))
		case strings.HasPrefix(line, "sample_rate="):
			sampleRate, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "sample_rate=")))
		case strings.HasPrefix(line, "bits_per_raw_sample="):
			raw := strings.TrimSpace(strings.TrimPrefix(line, "bits_per_raw_sample="))
			if raw != "" && raw != "N/A" {
				bitDepth, _ = strconv.Atoi(raw)
			}
		case strings.HasPrefix(line, "sample_fmt="):
			sampleFmt = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "sample_fmt=")))
		}
	}
	if bitDepth == 0 {
		switch {
		case strings.HasPrefix(sampleFmt, "s16"):
			bitDepth = 16
		case strings.HasPrefix(sampleFmt, "s24"):
			bitDepth = 24
		case strings.HasPrefix(sampleFmt, "s32"):
			bitDepth = 24 // ALAC/FLAC 24-bit is commonly decoded into s32p/s32
		}
	}
	rs.setProbedSpec(path, codec, sampleRate, bitDepth)
	return codec, sampleRate, bitDepth
}

var remuxFatalMarkers = []string{
	"non-monotonic dts",
	"discarding",
	"corrupt",
	"invalid data",
	"truncat",
	"header missing",
	"packet corrupt",
	"error submitting packet",
	"queue input is backward",
	"out of order",
	"overread",
}

func findRemuxWarning(output string) (string, bool) {
	lower := strings.ToLower(output)
	for _, marker := range remuxFatalMarkers {
		if strings.Contains(lower, marker) {
			return marker, true
		}
	}
	return "", false
}

type mediaProbeResult struct {
	HasVideo    bool
	HasAudio    bool
	VideoDurSec float64
	AudioDurSec float64
	FormatDur   float64
}

func probeMediaStreamsAndDuration(ctx context.Context, path string) (mediaProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, "ffprobe",
		"-v", "error",
		"-show_entries", "stream=codec_type,duration:format=duration",
		"-of", "json",
		path,
	).Output()
	if err != nil {
		return mediaProbeResult{}, fmt.Errorf("ffprobe failed: %w", err)
	}
	return parseMediaProbeJSON(out)
}

func parseMediaProbeJSON(raw []byte) (mediaProbeResult, error) {
	var parsed struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Duration  string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return mediaProbeResult{}, fmt.Errorf("parse ffprobe json: %w", err)
	}
	parseDur := func(s string) float64 {
		s = strings.TrimSpace(s)
		if s == "" || s == "N/A" {
			return 0
		}
		d, err := strconv.ParseFloat(s, 64)
		if err != nil || d <= 0 {
			return 0
		}
		return d
	}
	var res mediaProbeResult
	for _, st := range parsed.Streams {
		d := parseDur(st.Duration)
		switch strings.ToLower(strings.TrimSpace(st.CodecType)) {
		case "video":
			res.HasVideo = true
			if d > res.VideoDurSec {
				res.VideoDurSec = d
			}
		case "audio":
			res.HasAudio = true
			if d > res.AudioDurSec {
				res.AudioDurSec = d
			}
		}
	}
	res.FormatDur = parseDur(parsed.Format.Duration)
	return res, nil
}

func checkMuxedMVProbe(probe mediaProbeResult, expectedDurSec float64) error {
	if !probe.HasVideo || !probe.HasAudio {
		return fmt.Errorf("muxed MV missing required streams (video=%v, audio=%v)", probe.HasVideo, probe.HasAudio)
	}
	calcTol := func(ref float64) float64 {
		tol := ref * 0.03
		if tol < 2.0 {
			tol = 2.0
		}
		return tol
	}
	if expectedDurSec > 0 {
		tol := calcTol(expectedDurSec)
		if probe.VideoDurSec > 0 && (probe.VideoDurSec < expectedDurSec-tol || probe.VideoDurSec > expectedDurSec+tol) {
			return fmt.Errorf("muxed MV video duration %.2fs mismatches expected %.2fs (tol %.2fs)", probe.VideoDurSec, expectedDurSec, tol)
		}
		if probe.AudioDurSec > 0 && (probe.AudioDurSec < expectedDurSec-tol || probe.AudioDurSec > expectedDurSec+tol) {
			return fmt.Errorf("muxed MV audio duration %.2fs mismatches expected %.2fs (tol %.2fs)", probe.AudioDurSec, expectedDurSec, tol)
		}
		if probe.VideoDurSec == 0 && probe.AudioDurSec == 0 && probe.FormatDur > 0 &&
			(probe.FormatDur < expectedDurSec-tol || probe.FormatDur > expectedDurSec+tol) {
			return fmt.Errorf("muxed MV duration %.2fs mismatches expected %.2fs (tol %.2fs)", probe.FormatDur, expectedDurSec, tol)
		}
	}
	if probe.VideoDurSec > 0 && probe.AudioDurSec > 0 {
		ref := probe.VideoDurSec
		if probe.AudioDurSec > ref {
			ref = probe.AudioDurSec
		}
		tol := calcTol(ref)
		diff := probe.VideoDurSec - probe.AudioDurSec
		if diff < 0 {
			diff = -diff
		}
		if diff > tol {
			return fmt.Errorf("muxed MV stream duration mismatch (video=%.2fs, audio=%.2fs, tol %.2fs)", probe.VideoDurSec, probe.AudioDurSec, tol)
		}
	}
	return nil
}

func parseFFmpegProgressDurationSec(progressOut string) float64 {
	var maxUS int64
	for _, line := range strings.Split(progressOut, "\n") {
		line = strings.TrimSpace(line)
		var raw string
		if strings.HasPrefix(line, "out_time_us=") {
			raw = strings.TrimPrefix(line, "out_time_us=")
		} else if strings.HasPrefix(line, "out_time_ms=") {
			// ffmpeg historically emits microseconds in out_time_ms too.
			raw = strings.TrimPrefix(line, "out_time_ms=")
		} else {
			continue
		}
		if raw == "" || raw == "N/A" {
			continue
		}
		if us, err := strconv.ParseInt(raw, 10, 64); err == nil && us > maxUS {
			maxUS = us
		}
	}
	if maxUS <= 0 {
		return 0
	}
	return float64(maxUS) / 1e6
}

// verifyAudioFile validates a remuxed audio file via ffprobe stream/duration
// checks and a full ffmpeg null decode pass (catching frame corruption that
// stream-copy remuxing does not detect).
func verifyAudioFile(ctx context.Context, path string, expectedDurSec float64) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat remuxed audio: %w", err)
	}
	if info.Size() == 0 {
		return errors.New("remuxed audio file is empty")
	}
	probe, err := probeMediaStreamsAndDuration(ctx, path)
	if err != nil {
		return fmt.Errorf("probe remuxed audio: %w", err)
	}
	if !probe.HasAudio {
		return errors.New("remuxed file contains no audio stream")
	}
	actualDur := probe.AudioDurSec
	if actualDur == 0 {
		actualDur = probe.FormatDur
	}
	checkDuration := func(dur float64) error {
		if expectedDurSec > 0 && dur > 0 {
			tol := expectedDurSec * 0.02
			if tol < 1.5 {
				tol = 1.5
			}
			if dur < expectedDurSec-tol || dur > expectedDurSec+tol {
				return fmt.Errorf("remuxed duration %.2fs mismatches expected %.2fs (tol %.2fs)", dur, expectedDurSec, tol)
			}
		}
		return nil
	}
	if err := checkDuration(actualDur); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	decodeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	decCmd := exec.CommandContext(decodeCtx, "ffmpeg",
		"-v", "error",
		"-nostdin",
		"-progress", "pipe:1",
		"-i", path,
		"-map", "0:a:0",
		"-f", "null",
		"-",
	)
	decCmd.Stdout = &stdout
	decCmd.Stderr = &stderr
	err = decCmd.Run()
	if err != nil {
		return fmt.Errorf("audio decode verification failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("audio decode verification reported errors: %s", msg)
	}
	if actualDur == 0 && expectedDurSec > 0 {
		if decodedDur := parseFFmpegProgressDurationSec(stdout.String()); decodedDur > 0 {
			if err := checkDuration(decodedDur); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyMuxedMV validates that a muxed music video is non-empty, contains both
// video and audio streams, and that each stream matches the expected catalog
// duration and the other stream.
func verifyMuxedMV(ctx context.Context, path string, expectedDurSec float64) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat muxed MV: %w", err)
	}
	if info.Size() == 0 {
		return errors.New("muxed MV file is empty")
	}
	probe, err := probeMediaStreamsAndDuration(ctx, path)
	if err != nil {
		return fmt.Errorf("probe muxed MV: %w", err)
	}
	return checkMuxedMVProbe(probe, expectedDurSec)
}

func remuxAndVerifyAudio(ctx context.Context, inputPath, outputPath string, expectedDurSec float64) error {
	remuxCmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-nostdin",
		"-loglevel", "warning",
		"-i", inputPath,
		"-map", "0:a:0",
		"-c", "copy",
		"-movflags", "+faststart",
		outputPath,
	)
	out, err := remuxCmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(outputPath)
		return fmt.Errorf("ffmpeg remux failed: %w, output: %s", err, strings.TrimSpace(string(out)))
	}
	if marker, bad := findRemuxWarning(string(out)); bad {
		_ = os.Remove(outputPath)
		return fmt.Errorf("ffmpeg remux warning (%s): %s", marker, strings.TrimSpace(string(out)))
	}
	// Proactive pure-Go ALAC escape-frame & dirty-padding check (zero ffprobe cost).
	proactiveReport, proactiveErr := scanAndRepairALACFile(outputPath, false, inputPath)
	if proactiveErr != nil {
		fmt.Printf("[remux/repair] ALAC proactive scan skipped for %s: %v\n", filepath.Base(outputPath), proactiveErr)
	} else if proactiveReport.RepairedTotal() > 0 {
		fmt.Printf("[remux/repair] Proactively repaired %d ALAC escape frame(s) in %s (missing_end=%d dirty_pad=%d)\n",
			proactiveReport.RepairedTotal(), filepath.Base(outputPath), proactiveReport.MissingEndFrames, proactiveReport.DirtyPaddingFrames)
	}
	checkSampleIntegrity := func() error {
		mismatch, want, got, merr := checkMP4SampleIntegrity(inputPath, outputPath)
		if merr != nil {
			fmt.Printf("[remux/integrity] sample table check skipped for %s: %v\n", filepath.Base(outputPath), merr)
			return nil
		}
		if mismatch == "" {
			return nil
		}
		logEdgeEvent("mp4_integrity_mismatch", map[string]any{
			"file":        filepath.Base(outputPath),
			"reason":      mismatch,
			"src_samples": want.Samples,
			"dst_samples": got.Samples,
			"src_sec":     want.seconds(),
			"dst_sec":     got.seconds(),
			"fragments":   want.Fragments,
		})
		_ = os.Remove(outputPath)
		return fmt.Errorf("post-remux sample integrity failed: %s", mismatch)
	}
	if err := verifyAudioFile(ctx, outputPath, expectedDurSec); err != nil {
		if isALACSyntaxVerifyErr(err) {
			initialErr := err
			fullReport, repairErr := scanAndRepairALACFile(outputPath, true, inputPath)
			repairedNew := fullReport.RepairedTotal()
			fullReport.mergeFrom(proactiveReport)
			if repairErr == nil && repairedNew > 0 {
				if recheckErr := verifyAudioFile(ctx, outputPath, expectedDurSec); recheckErr == nil {
					if ierr := checkSampleIntegrity(); ierr != nil {
						return ierr
					}
					fmt.Printf("[remux/repair] Patched %d malformed ALAC frame(s) in %s (escape=%d compressed=%d missing_end=%d dirty_pad=%d)\n",
						fullReport.RepairedTotal(), filepath.Base(outputPath), fullReport.RepairedEscape, fullReport.RepairedCompressed, fullReport.MissingEndFrames, fullReport.DirtyPaddingFrames)
					logEdgeEvent("alac_escape_repaired", fullReport.eventFields(filepath.Base(outputPath), "reactive", initialErr))
					return nil
				} else {
					fmt.Printf("[remux/repair] Patched %d malformed ALAC frame(s) in %s, but verification still failed: %v\n", fullReport.RepairedTotal(), filepath.Base(outputPath), recheckErr)
					err = fmt.Errorf("%w (after repairing %d ALAC frame(s))", recheckErr, fullReport.RepairedTotal())
				}
			} else if repairErr != nil {
				fmt.Printf("[remux/repair] ALAC frame repair failed for %s: %v\n", filepath.Base(outputPath), repairErr)
			} else if proactiveReport.RepairedTotal() > 0 {
				err = fmt.Errorf("%w (after proactively repairing %d ALAC frame(s))", err, proactiveReport.RepairedTotal())
			}
		}
		_ = os.Remove(outputPath)
		return fmt.Errorf("post-remux verification failed: %w", err)
	}
	if ierr := checkSampleIntegrity(); ierr != nil {
		return ierr
	}
	if proactiveReport.RepairedTotal() > 0 {
		logEdgeEvent("alac_escape_repaired", proactiveReport.eventFields(filepath.Base(outputPath), "proactive", nil))
	}
	return nil
}

func isRetryableWidevineErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "unavailable") ||
		strings.Contains(s, "not fragmented") ||
		strings.Contains(s, "exceeds") && strings.Contains(s, "mib") {
		return false
	}
	return strings.Contains(s, "timed out") ||
		strings.Contains(s, "timeout") ||
		strings.Contains(s, "deadline exceeded") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "eof") ||
		strings.Contains(s, "incomplete download") ||
		strings.Contains(s, "http 429") ||
		strings.Contains(s, "http 500") ||
		strings.Contains(s, "http 502") ||
		strings.Contains(s, "http 503") ||
		strings.Contains(s, "http 504") ||
		strings.Contains(s, "429 too many") ||
		strings.Contains(s, "500 internal") ||
		strings.Contains(s, "502 bad gateway") ||
		strings.Contains(s, "503 service") ||
		strings.Contains(s, "504 gateway") ||
		strings.Contains(s, "temporary failure")
}

// resampleToRedBook converts a flat ALAC .m4a file in-place to 16-bit / 44.1 kHz
// using ffmpeg's built-in swresample with triangular dither.
func resampleToRedBook(ctx context.Context, trackPath string, expectedDurSec float64, progress apputils.ProgressFunc) error {
	if progress != nil {
		progress("Resampling 16/44.1", 0, 0)
	}
	outPath := trackPath + ".rb.m4a"
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y",
		"-nostdin",
		"-loglevel", "warning",
		"-i", trackPath,
		"-map", "0:a",
		"-c:a", "alac",
		"-sample_fmt", "s16p",
		"-ar", "44100",
		"-af", "aresample=dither_method=triangular",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(outPath)
		return fmt.Errorf("ffmpeg redbook resample failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := verifyAudioFile(ctx, outPath, expectedDurSec); err != nil {
		_ = os.Remove(outPath)
		return fmt.Errorf("redbook resample verification failed: %w", err)
	}
	if err := os.Rename(outPath, trackPath); err != nil {
		_ = os.Remove(outPath)
		return fmt.Errorf("rename resampled file: %w", err)
	}
	return nil
}

// parseAudioGroupSpec parses the sample rate and bit depth from an ALAC audio group
// ID such as "audio-alac-stereo-48000-24". Returns (0, 0, false) if unrecognized.
func parseAudioGroupSpec(audio string) (sampleRate int, bitDepth int, ok bool) {
	split := strings.Split(audio, "-")
	if len(split) < 3 {
		return 0, 0, false
	}
	sr, err1 := strconv.Atoi(split[len(split)-2])
	bd, err2 := strconv.Atoi(split[len(split)-1])
	if err1 != nil || err2 != nil || sr <= 0 || bd <= 0 {
		return 0, 0, false
	}
	return sr, bd, true
}

// existingFileMatchesTarget reports whether a locally cached audio file satisfies
// the currently requested codec and quality tier so stale Hi-Res/Red Book/Ask
// outputs are never silently reused.
func existingFileMatchesTarget(ctx context.Context, path string, rs *RipState, cfg structs.ConfigSet, expectedCodec string) bool {
	if rs == nil {
		return true
	}
	codec, sampleRate, bitDepth := probeAudioSpec(ctx, path)
	if codec == "" {
		return false
	}
	switch {
	case rs.isRedBook():
		return (codec == "alac" || codec == "flac") && sampleRate == 44100 && bitDepth == 16
	case rs.targetAudio() != "":
		if expectedCodec == "ATMOS" {
			return strings.Contains(codec, "eac3") || strings.Contains(codec, "ec-3") || strings.Contains(codec, "ac3")
		}
		if expectedCodec == "AAC" {
			return strings.Contains(codec, "aac")
		}
		if sr, bd, ok := parseAudioGroupSpec(rs.targetAudio()); ok {
			return (codec == "alac" || codec == "flac") && sampleRate == sr && (bitDepth == 0 || bitDepth == bd)
		}
		return false
	case rs.atmos():
		return strings.Contains(codec, "eac3") || strings.Contains(codec, "ec-3") || strings.Contains(codec, "ac3")
	case rs.aac():
		return strings.Contains(codec, "aac")
	case rs.Prefs != nil && rs.Prefs.Quality == "hires":
		return codec == "alac" || codec == "flac"
	default:
		if cfg.AlacMax > 0 && sampleRate > cfg.AlacMax {
			return false
		}
		if cfg.AlacMaxBitDepth > 0 && bitDepth > cfg.AlacMaxBitDepth {
			return false
		}
		return codec == "alac" || codec == "flac"
	}
}

func recordDownloadedTrack(ctx context.Context, track *task.Track) {
	if track == nil || track.SavePath == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rs := ripStateFrom(ctx)
	rs.addPath(track.SavePath)
	meta := AudioMeta{
		TrackID:        strings.TrimSpace(track.ID),
		Title:          strings.TrimSpace(track.Resp.Attributes.Name),
		Performer:      strings.TrimSpace(track.Resp.Attributes.ArtistName),
		DurationMillis: int64(track.Resp.Attributes.DurationInMillis),
		AlbumName:      strings.TrimSpace(track.Resp.Attributes.AlbumName),
		ReleaseDate:    strings.TrimSpace(track.Resp.Attributes.ReleaseDate),
		ContentRating:  strings.TrimSpace(track.Resp.Attributes.ContentRating),
		Quality:        strings.TrimSpace(track.Quality),
		Codec:          strings.TrimSpace(track.Codec),
		ISRC:           strings.ToUpper(strings.TrimSpace(track.Resp.Attributes.Isrc)),
		LyricsSync:     strings.TrimSpace(track.LyricsSync),
	}
	// For an album rip the parent is the album; PreID is its adamID (used as the
	// album_zip artifact key). Playlists/stations have no album identity here.
	if track.PreType == "albums" {
		meta.AlbumID = strings.TrimSpace(track.PreID)
		if !rs.song() {
			meta.AlbumTrackCount = track.TaskTotal
		}
	}
	if info, err := os.Stat(track.SavePath); err == nil {
		meta.SizeBytes = info.Size()
	}
	if track.PreType == "playlists" {
		meta.PlaylistName = strings.TrimSpace(track.PlaylistData.Attributes.Name)
		meta.PlaylistArtist = strings.TrimSpace(track.PlaylistData.Attributes.ArtistName)
		meta.PlaylistArtworkURL = track.PlaylistData.Attributes.Artwork.URL
		meta.PlaylistTrackCount = track.TaskTotal
	}
	// Catalog gap downloads use ripSong, whose task has no playlist parent.
	if playlist, ok := ctx.Value(playlistCollectionKey{}).(*collectionMeta); ok {
		meta.PlaylistName = playlist.name
		meta.PlaylistArtist = playlist.artist
		meta.PlaylistArtworkURL = playlist.artworkURL
		meta.PlaylistTrackCount = len(playlist.trackIDs)
	}
	if meta.TrackID != "" {
		if override, ok := popSearchMeta(meta.TrackID); ok {
			if override.Title != "" {
				meta.Title = override.Title
			}
			if override.Performer != "" {
				meta.Performer = override.Performer
			}
		}
	}
	// Record the REAL codec from the finalized file on disk so the caption/catalog
	// tier reflects what was actually delivered, not what was requested.
	meta.ActualFormat = probeAudioFormat(ctx, track.SavePath)
	if meta.Title != "" || meta.Performer != "" {
		rs.putMeta(track.SavePath, meta)
	}
}

func getDownloadedMeta(ctx context.Context, path string) (AudioMeta, bool) {
	return ripStateFrom(ctx).getMeta(path)
}

func recordDownloadFailure(ctx context.Context, format string, args ...any) {
	ripStateFrom(ctx).recordFailure(fmt.Sprintf(format, args...))
}

func downloadFailureSummary(ctx context.Context) string {
	return ripStateFrom(ctx).failureSummary()
}

// summarizeFailures renders up to the first 3 failure messages plus an overflow
// count. Shared by the global and per-rip failure logs.
func summarizeFailures(failures []string) string {
	if len(failures) == 0 {
		return ""
	}
	limit := len(failures)
	if limit > 3 {
		limit = 3
	}
	summary := strings.Join(failures[:limit], "; ")
	if len(failures) > limit {
		summary += fmt.Sprintf("; and %d more", len(failures)-limit)
	}
	return summary
}

func setSearchMeta(trackID string, title string, performer string) {
	trackID = strings.TrimSpace(trackID)
	if trackID == "" {
		return
	}
	meta := AudioMeta{
		TrackID:   trackID,
		Title:     strings.TrimSpace(title),
		Performer: strings.TrimSpace(performer),
	}
	if meta.Title == "" && meta.Performer == "" {
		return
	}
	searchMetaMu.Lock()
	searchMetaByID[trackID] = meta
	searchMetaMu.Unlock()
}

func popSearchMeta(trackID string) (AudioMeta, bool) {
	searchMetaMu.Lock()
	defer searchMetaMu.Unlock()
	meta, ok := searchMetaByID[trackID]
	if ok {
		delete(searchMetaByID, trackID)
	}
	return meta, ok
}

func LimitString(s string) string {
	if Config.LimitMax <= 0 || len(s) <= Config.LimitMax {
		return s
	}
	last := 0
	for i := range s {
		if i > Config.LimitMax {
			return s[:last]
		}
		last = i
	}
	return s[:last]
}

func isInArray(arr []int, target int) bool {
	for _, num := range arr {
		if num == target {
			return true
		}
	}
	return false
}

func fileExists(path string) (bool, error) {
	f, err := os.Stat(path)
	if err == nil {
		return !f.IsDir() && f.Size() > 0, nil
	} else if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

var (
	albumURLRe           = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music|classical\.music)\.apple\.com\/(\w{2})(?:\/album|\/album\/.+))\/(?:id)?(\d[^\D]+)(?:$|\?)`)
	mvURLRe              = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music)\.apple\.com\/(\w{2})(?:\/music-video|\/music-video\/.+))\/(?:id)?(\d[^\D]+)(?:$|\?)`)
	songURLRe            = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music|classical\.music)\.apple\.com\/(\w{2})(?:\/song|\/song\/.+))\/(?:id)?(\d[^\D]+)(?:$|\?)`)
	playlistURLRe        = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music|classical\.music)\.apple\.com\/(\w{2})(?:\/playlist|\/playlist\/.+))\/(?:id)?(pl\.[\w-]+)(?:$|\?)`)
	stationURLRe         = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music)\.apple\.com\/(\w{2})(?:\/station|\/station\/.+))\/(?:id)?(ra\.[\w-]+)(?:$|\?)`)
	artistURLRe          = regexp.MustCompile(`^(?:https:\/\/(?:beta\.music|music|classical\.music)\.apple\.com\/(\w{2})(?:\/artist|\/artist\/.+))\/(?:id)?(\d[^\D]+)(?:$|\?|\/)`)
	artistSectionRe      = regexp.MustCompile(`(?:beta\.music|music|classical\.music)\.apple\.com\/\w{2}\/artist\/[^\/]+\/(?:id)?\d[^\D]*\/([a-z-]+)(?:$|\?)`)
	appleMusicURLMatchRe = regexp.MustCompile(`https://(?:beta\.)?music\.apple\.com/[a-z]{2}/(?:album|song|playlist|station|music-video|artist)/[^"'<>\s?]+(?:\?[^"'<>\s]*)?`)
	extractAudioGroupRe  = regexp.MustCompile(`_gr(\d+)_`)
	extractMediaAACRe    = regexp.MustCompile(`audio-stereo-\d+`)
	extractVideoDimRe    = regexp.MustCompile(`_(\d+)x(\d+)`)
)

func checkUrl(url string) (string, string) {
	matches := albumURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}
func checkUrlMv(url string) (string, string) {
	matches := mvURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}
func checkUrlSong(url string) (string, string) {
	matches := songURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}
func checkUrlPlaylist(url string) (string, string) {
	matches := playlistURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}

func checkUrlStation(url string) (string, string) {
	matches := stationURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}

func checkUrlArtist(url string) (string, string) {
	// Trailing anchor allows a section suffix (…/<id>/full-albums) to still match
	// and return (storefront, id); the section itself is read by artistURLSection.
	matches := artistURLRe.FindAllStringSubmatch(url, -1)

	if matches == nil {
		return "", ""
	} else {
		return matches[0][1], matches[0][2]
	}
}

// artistURLSection extracts the section word that follows an artist id in the
// path (e.g. "full-albums", "singles", "music-videos"), or "" for a bare artist
// link. The web routes use these words; the API path mapping lives in the bot
// package (artistSectionPath).
func artistURLSection(link string) string {
	m := artistSectionRe.FindStringSubmatch(link)
	if m == nil {
		return ""
	}
	return m[1]
}
var (
	mainHTTPClient  = &http.Client{Timeout: 30 * time.Second}
	coverHTTPClient = &http.Client{Timeout: 45 * time.Second}
	mvHTTPClient    = &http.Client{Timeout: 15 * time.Second}
)

func httpGetWithTimeout(ctx context.Context, rawURL string) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return mainHTTPClient.Do(req)
}

func resolveAppleMusicURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if strings.Contains(rawURL, "/album/") || strings.Contains(rawURL, "/playlist/") || strings.Contains(rawURL, "/station/") || strings.Contains(rawURL, "/song/") || strings.Contains(rawURL, "/music-video/") || strings.Contains(rawURL, "/artist/") {
		return rawURL
	}
	if !strings.Contains(rawURL, "music.apple.com") && !strings.Contains(rawURL, "apple.co/") {
		return rawURL
	}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return rawURL
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := mainHTTPClient.Do(req)
	if err != nil {
		return rawURL
	}
	defer resp.Body.Close()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL := resp.Request.URL.String()
		if strings.Contains(finalURL, "/album/") || strings.Contains(finalURL, "/playlist/") || strings.Contains(finalURL, "/station/") || strings.Contains(finalURL, "/song/") || strings.Contains(finalURL, "/music-video/") || strings.Contains(finalURL, "/artist/") {
			return finalURL
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return rawURL
	}
	if match := appleMusicURLMatchRe.Find(body); match != nil {
		return string(match)
	}
	return rawURL
}
func getUrlArtistName(artistUrl string, token string) (string, string, error) {
	storefront, artistId := checkUrlArtist(artistUrl)
	req, err := http.NewRequest("GET", fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s", storefront, artistId), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")
	req.Header.Set("Origin", "https://music.apple.com")
	query := url.Values{}
	query.Set("l", Config.Language)
	req.URL.RawQuery = query.Encode()
	do, err := mainHTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer do.Body.Close()
	if do.StatusCode != http.StatusOK {
		return "", "", ampapi.StatusError(do)
	}
	obj := new(structs.AutoGeneratedArtist)
	err = json.NewDecoder(do.Body).Decode(&obj)
	if err != nil {
		return "", "", err
	}
	if len(obj.Data) == 0 {
		return "", "", errors.New("artist response contained no data")
	}
	return obj.Data[0].Attributes.Name, obj.Data[0].ID, nil
}

func checkArtist(artistUrl string, token string, relationship string) ([]string, error) {
	storefront, artistId := checkUrlArtist(artistUrl)
	Num := 0
	//id := 1
	var args []string
	var urls []string
	var options [][]string
	for {
		req, err := http.NewRequest("GET", fmt.Sprintf("https://amp-api.music.apple.com/v1/catalog/%s/artists/%s/%s?limit=100&offset=%d&l=%s", storefront, artistId, relationship, Num, Config.Language), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")
		req.Header.Set("Origin", "https://music.apple.com")
		do, err := mainHTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		if do.StatusCode != http.StatusOK {
			statusErr := ampapi.StatusError(do)
			_ = do.Body.Close()
			return nil, statusErr
		}
		obj := new(structs.AutoGeneratedArtist)
		err = json.NewDecoder(do.Body).Decode(&obj)
		_ = do.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, album := range obj.Data {
			options = append(options, []string{album.Attributes.Name, album.Attributes.ReleaseDate, album.ID, album.Attributes.URL})
		}
		Num = Num + 100
		if len(obj.Next) == 0 {
			break
		}
	}
	sort.SliceStable(options, func(i, j int) bool {
		dateI, okI := parseReleaseDate(options[i][1])
		dateJ, okJ := parseReleaseDate(options[j][1])
		if okI != okJ {
			return okI // dated releases come before undated ones
		}
		if okI && !dateI.Equal(dateJ) {
			return dateI.Before(dateJ)
		}
		nameI := strings.ToLower(strings.TrimSpace(options[i][0]))
		nameJ := strings.ToLower(strings.TrimSpace(options[j][0]))
		if nameI != nameJ {
			return nameI < nameJ
		}
		return options[i][2] < options[j][2]
	})

	table := tablewriter.NewWriter(os.Stdout)
	switch relationship {
	case "albums":
		table.SetHeader([]string{"", "Album Name", "Date", "Album ID"})
	case "music-videos":
		table.SetHeader([]string{"", "MV Name", "Date", "MV ID"})
	}
	table.SetRowLine(false)
	table.SetHeaderColor(tablewriter.Colors{},
		tablewriter.Colors{tablewriter.FgRedColor, tablewriter.Bold},
		tablewriter.Colors{tablewriter.Bold, tablewriter.FgBlackColor},
		tablewriter.Colors{tablewriter.Bold, tablewriter.FgBlackColor})

	table.SetColumnColor(tablewriter.Colors{tablewriter.FgCyanColor},
		tablewriter.Colors{tablewriter.Bold, tablewriter.FgRedColor},
		tablewriter.Colors{tablewriter.Bold, tablewriter.FgBlackColor},
		tablewriter.Colors{tablewriter.Bold, tablewriter.FgBlackColor})
	for i, v := range options {
		urls = append(urls, v[3])
		options[i] = append([]string{fmt.Sprint(i + 1)}, v[:3]...)
		table.Append(options[i])
	}
	table.Render()
	if artist_select {
		fmt.Println("You have selected all options:")
		return urls, nil
	}
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("Please select from the " + relationship + " options above (multiple options separated by commas, ranges supported, or type 'all' to select all)")
	cyanColor := color.New(color.FgCyan)
	cyanColor.Print("Enter your choice: ")
	input, _ := reader.ReadString('\n')

	input = strings.TrimSpace(input)
	if input == "all" {
		fmt.Println("You have selected all options:")
		return urls, nil
	}

	selectedOptions := [][]string{}
	parts := strings.Split(input, ",")
	for _, part := range parts {
		if strings.Contains(part, "-") {
			rangeParts := strings.Split(part, "-")
			selectedOptions = append(selectedOptions, rangeParts)
		} else {
			selectedOptions = append(selectedOptions, []string{part})
		}
	}

	fmt.Println("You have selected the following options:")
	for _, opt := range selectedOptions {
		if len(opt) == 1 {
			num, err := strconv.Atoi(opt[0])
			if err != nil {
				fmt.Println("Invalid option:", opt[0])
				continue
			}
			if num > 0 && num <= len(options) {
				fmt.Println(options[num-1])
				args = append(args, urls[num-1])
			} else {
				fmt.Println("Option out of range:", opt[0])
			}
		} else if len(opt) == 2 {
			start, err1 := strconv.Atoi(opt[0])
			end, err2 := strconv.Atoi(opt[1])
			if err1 != nil || err2 != nil {
				fmt.Println("Invalid range:", opt)
				continue
			}
			if start < 1 || end > len(options) || start > end {
				fmt.Println("Range out of range:", opt)
				continue
			}
			for i := start; i <= end; i++ {
				fmt.Println(options[i-1])
				args = append(args, urls[i-1])
			}
		} else {
			fmt.Println("Invalid option:", opt)
		}
	}
	return args, nil
}

const maxCoverImageBytes = 64 << 20

var (
	pngMagicBytes  = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	jpegMagicBytes = []byte{0xFF, 0xD8, 0xFF}
)

func detectCoverImageFormat(head []byte) (ext, mime string, ok bool) {
	if len(head) >= len(pngMagicBytes) && bytes.Equal(head[:len(pngMagicBytes)], pngMagicBytes) {
		return "png", "image/png", true
	}
	if len(head) >= len(jpegMagicBytes) && bytes.Equal(head[:len(jpegMagicBytes)], jpegMagicBytes) {
		return "jpg", "image/jpeg", true
	}
	return "", "", false
}

func coverURLWithFormat(rawURL, size, format string) string {
	u := rawURL
	if idx := strings.Index(u, "{w}x{h}"); idx >= 0 {
		prefix := u[:idx]
		suffix := u[idx+len("{w}x{h}"):]
		switch format {
		case "png":
			suffix = strings.Replace(suffix, ".jpg", ".png", 1)
		case "jpg":
			suffix = strings.Replace(suffix, ".png", ".jpg", 1)
		}
		return prefix + size + suffix
	}
	switch format {
	case "png":
		if strings.HasSuffix(u, ".jpg") {
			return strings.TrimSuffix(u, ".jpg") + ".png"
		}
	case "jpg":
		if strings.HasSuffix(u, ".png") {
			return strings.TrimSuffix(u, ".png") + ".jpg"
		}
	}
	return u
}

// buildCoverCandidates orders cover URLs highest quality first: Karen's
// 10000x10000-999 master, then a descending size ladder down to 300x300,
// trying both the preferred and alternate image formats at each size.
func buildCoverCandidates(rawURL, coverSize, coverFormat string) []string {
	var formats []string
	switch strings.ToLower(coverFormat) {
	case "png":
		formats = []string{"png", "jpg"}
	case "original":
		formats = []string{"original", "jpg", "png"}
	default:
		formats = []string{"jpg", "png"}
	}

	seen := make(map[string]bool)
	var candidates []string
	add := func(u string) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		candidates = append(candidates, u)
	}

	// Candidate 1: Apple CDN 10000x10000-999 master (highest quality uncompressed source).
	if strings.Contains(rawURL, "{w}x{h}bb.") {
		masterTpl := strings.Replace(rawURL, "{w}x{h}bb.", "{w}x{h}-999.", 1)
		for _, f := range formats {
			add(coverURLWithFormat(masterTpl, "10000x10000", f))
		}
	} else if strings.Contains(rawURL, "{w}x{h}") {
		for _, f := range formats {
			add(coverURLWithFormat(rawURL, "10000x10000-999", f))
		}
	}

	// Remaining candidates: descending size ladder down to a small guaranteed cover.
	ladder := []string{
		coverSize,
		"3000x3000",
		"2400x2400",
		"2000x2000",
		"1600x1600",
		"1400x1400",
		"1200x1200",
		"1000x1000",
		"600x600",
		"300x300",
	}
	for _, size := range ladder {
		if size == "" {
			continue
		}
		for _, f := range formats {
			add(coverURLWithFormat(rawURL, size, f))
		}
	}
	return candidates
}

func writeCoverWithConfig(cfg *structs.ConfigSet, sanAlbumFolder, name string, rawURL string) (string, error) {
	if rawURL == "" {
		return "", errors.New("empty cover artwork URL")
	}
	if cfg == nil {
		c := Config
		cfg = &c
	}
	coverFormat := cfg.CoverFormat
	if coverFormat == "" {
		coverFormat = "jpg"
	}
	coverSize := cfg.CoverSize
	if coverSize == "" {
		coverSize = "5000x5000"
	}

	candidates := buildCoverCandidates(rawURL, coverSize, coverFormat)

	var lastErr error
	var lastStatus string
	var covPath string
	var written int64
	for _, targetURL := range candidates {
		const maxAttempts = 2
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			req, err := http.NewRequest("GET", targetURL, nil)
			if err != nil {
				lastErr = err
				break
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
			r, err := coverHTTPClient.Do(req)
			if err != nil {
				lastErr = err
				if attempt < maxAttempts {
					time.Sleep(300 * time.Millisecond)
					continue
				}
				break
			}
			if r.StatusCode != http.StatusOK {
				lastStatus = r.Status
				statusCode := r.StatusCode
				r.Body.Close()
				if attempt < maxAttempts && (statusCode == http.StatusTooManyRequests || statusCode >= 500) {
					time.Sleep(300 * time.Millisecond)
					continue
				}
				break
			}

			// Verify JPEG/PNG magic bytes before streaming to disk so an HTML error
			// page or empty body with HTTP 200 never overwrites a real cover.
			var headBuf [16]byte
			headN, headErr := io.ReadFull(r.Body, headBuf[:])
			if headErr != nil && headErr != io.EOF && headErr != io.ErrUnexpectedEOF {
				r.Body.Close()
				lastErr = headErr
				if attempt < maxAttempts {
					time.Sleep(300 * time.Millisecond)
					continue
				}
				break
			}
			head := headBuf[:headN]
			actualExt, _, validImg := detectCoverImageFormat(head)
			if !validImg {
				r.Body.Close()
				lastErr = fmt.Errorf("cover response is not a valid JPEG/PNG (%d header bytes)", headN)
				break
			}

			// Stream to a hidden temp file in the same directory and atomically rename
			// over covPath so concurrent rips never observe a deleted or truncated cover.
			tmpFile, err := os.CreateTemp(sanAlbumFolder, "."+name+".*.tmp")
			if err != nil {
				r.Body.Close()
				return "", err
			}
			tmpPath := tmpFile.Name()
			reader := io.LimitReader(io.MultiReader(bytes.NewReader(head), r.Body), maxCoverImageBytes+1)
			n, copyErr := io.Copy(tmpFile, reader)
			closeErr := tmpFile.Close()
			r.Body.Close()
			if copyErr == nil && closeErr != nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(tmpPath)
				lastErr = copyErr
				if attempt < maxAttempts {
					time.Sleep(300 * time.Millisecond)
					continue
				}
				break
			}
			if n > maxCoverImageBytes {
				_ = os.Remove(tmpPath)
				lastErr = fmt.Errorf("cover exceeds %d MiB limit", maxCoverImageBytes>>20)
				break
			}
			if r.ContentLength > 0 && n != r.ContentLength {
				_ = os.Remove(tmpPath)
				lastErr = fmt.Errorf("truncated cover download: got %d of %d bytes", n, r.ContentLength)
				if attempt < maxAttempts {
					time.Sleep(300 * time.Millisecond)
					continue
				}
				break
			}
			targetPath := filepath.Join(sanAlbumFolder, name+"."+actualExt)
			if err := os.Rename(tmpPath, targetPath); err != nil {
				_ = os.Remove(tmpPath)
				return "", err
			}
			covPath = targetPath
			written = n
			break
		}
		if covPath != "" {
			break
		}
	}

	if covPath == "" {
		if lastErr != nil {
			return "", fmt.Errorf("failed to download cover: %v", lastErr)
		}
		if lastStatus != "" {
			return "", fmt.Errorf("failed to download cover: all candidate URLs returned non-200 (last: %s)", lastStatus)
		}
		return "", errors.New("failed to download cover: all candidate URLs returned non-200")
	}

	// Log the actual downloaded resolution and size
	if imgF, err := os.Open(covPath); err == nil {
		if imgCfg, _, err := image.DecodeConfig(imgF); err == nil {
			fmt.Printf("[cover] Downloaded cover art (%dx%d, %s): %s\n", imgCfg.Width, imgCfg.Height, formatBytes(written), filepath.Base(covPath))
		}
		_ = imgF.Close()
	}

	return covPath, nil
}

func writeLyrics(sanAlbumFolder, filename string, lrc string) error {
	lyricspath := filepath.Join(sanAlbumFolder, filename)
	f, err := os.Create(lyricspath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(lrc)
	if err != nil {
		return err
	}
	return nil
}

func setDlFlags(rs *RipState, quality string) {
	if rs != nil {
		rs.Atmos = false
		rs.AAC = false
	}

	switch quality {
	case "atmos":
		if rs != nil {
			rs.Atmos = true
		}
		fmt.Println("Quality set to: Dolby Atmos")
	case "aac":
		if rs != nil {
			rs.AAC = true
		}
		Config.AacType = "aac"
		fmt.Println("Quality set to: High-Quality (AAC)")
	case "alac":
		fmt.Println("Quality set to: Lossless (ALAC)")
	}
}

func handleSearch(searchType string, queryParts []string, token string, rs *RipState) (string, error) {
	selection, err := apputils.HandleSearch(searchType, queryParts, token, Config.Storefront, Config.Language)
	if err != nil {
		return "", err
	}
	if selection == nil || selection.URL == "" {
		return "", nil
	}
	if selection.IsSong && rs != nil {
		rs.Song = true
	}
	if selection.Quality != "" && selection.Quality != "default" {
		setDlFlags(rs, selection.Quality)
	}
	return selection.URL, nil
}

func convertIfNeeded(ctx context.Context, cfg *structs.ConfigSet, track *task.Track, lrc string, progress apputils.ProgressFunc) error {
	coverPath := ""
	if cfg != nil && cfg.EmbedCover && strings.EqualFold(cfg.ConvertFormat, "flac") {
		if track.CoverPath != "" {
			if _, err := os.Stat(track.CoverPath); err == nil {
				coverPath = track.CoverPath
			}
		}
		if coverPath == "" && track.SaveDir != "" {
			coverPath = findCoverFile(track.SaveDir)
		}
	}
	return apputils.ConvertIfNeededWithContext(ctx, track, lrc, cfg, coverPath, progress)
}

// lrcLineTimestampRe matches a line-level LRC timestamp tag like "[00:12.34]" or
// "[01:02:123]"; lrcWordTimestampRe matches the word/syllable variant "<00:12.34>".
// Metadata tags ("[ti:...]", "[ar:...]") are left intact — only digit-shaped time
// tags are removed.
var lrcLineTimestampRe = regexp.MustCompile(`\[\d{1,2}:\d{2}(?:[.:]\d{1,3})?\]`)
var lrcWordTimestampRe = regexp.MustCompile(`<\d{1,2}:\d{2}(?:[.:]\d{1,3})?>`)

// stripLrcTimestamps turns timed lyrics into plain text by removing the per-line
// and per-word timestamp tags, then trimming the whitespace they leave behind.
// Used for the profile's "static" lyric mode (best-effort).
func stripLrcTimestamps(s string) string {
	s = lrcLineTimestampRe.ReplaceAllString(s, "")
	s = lrcWordTimestampRe.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = strings.TrimLeft(ln, " \t")
	}
	return strings.Join(lines, "\n")
}

// isTransientWrapperErr reports whether the manager or one of its account
// instances is temporarily unavailable. The v2 manager performs account routing;
// Karen retries the shared HTTP gateway after a backoff.
func isTransientWrapperErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "no available instance") ||
		(strings.Contains(s, "instance") && strings.Contains(s, "busy")) ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "Client.Timeout") ||
		strings.Contains(s, "context deadline exceeded") ||
		strings.Contains(s, "upstream error") ||
		strings.Contains(s, "connection reset by peer") ||
		strings.Contains(s, "server closed idle connection") ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		(strings.Contains(s, "wrapper HTTP") && strings.Contains(s, "EOF"))
}

// isRetryableForWrapperOp scopes DownloadAndDecrypt retries to actual
// wrapper-manager errors so CDN timeouts or segment errors do not trigger 5x
// full-track re-downloads on top of per-segment and whole-track retries.
func isRetryableForWrapperOp(op string, err error) bool {
	if !isTransientWrapperErr(err) {
		return false
	}
	if op != "DownloadAndDecrypt" {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "wrapper HTTP") ||
		strings.Contains(s, "no available instance") ||
		(strings.Contains(s, "instance") && strings.Contains(s, "busy")) ||
		strings.Contains(s, "upstream error")
}

// withWrapperRetry retries transient calls to the shared HTTP manager. Permanent
// playlist/decryption failures return immediately.
func withWrapperRetry(ctx context.Context, op string, fn func(wm *wmclient.Client) error) error {
	const maxAttempts = 5
	backoff := 2 * time.Second
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = fn(wmClient)
		if err == nil {
			return nil
		}
		if errors.Is(err, wmclient.ErrNoFairPlayKey) || !isRetryableForWrapperOp(op, err) {
			return err
		}
		if attempt == maxAttempts {
			break
		}
		fmt.Printf("%s attempt %d/%d failed (%v); waiting for wrapper-manager...\n", op, attempt, maxAttempts, err)
		logEdgeEvent("wrapper_retry", map[string]any{
			"op":           op,
			"attempt":      attempt,
			"max_attempts": maxAttempts,
			"err":          err,
		})
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		if backoff < 16*time.Second {
			backoff *= 2
		}
	}
	return err
}

type trackOutcome uint8

const (
	trackNotAttempted trackOutcome = iota
	trackSucceeded
	trackRetryableFailure
	trackUnavailable
	trackCancelled
)

// runTrackAttempt contains an unforeseen per-track panic and turns it into a
// retryable result. Callers can therefore reconcile a release without a panic in
// one malformed track taking down the whole bot.
func runTrackAttempt(track *task.Track, token string, ctx context.Context) (outcome trackOutcome) {
	outcome = trackRetryableFailure
	defer func() {
		if r := recover(); r != nil {
			recordDownloadFailure(ctx, "%s: internal error: %v", track.Name, r)
			logEdgeEvent("track_panic", map[string]any{
				"track":    track.Name,
				"track_id": track.ID,
				"panic":    fmt.Sprint(r),
			})
			ctr := ripStateFrom(ctx).ctr()
			ctr.Inc(&ctr.Error)
		}
	}()
	return ripTrack(track, token, ctx)
}

// runTrackAttemptWithRetry runs a track once and retries a single time on a
// retryable failure after removing any incomplete first-attempt output.
func runTrackAttemptWithRetry(track *task.Track, token string, ctx context.Context) trackOutcome {
	outcome := runTrackAttempt(track, token, ctx)
	if outcome != trackRetryableFailure || ctx.Err() != nil {
		return outcome
	}
	rs := ripStateFrom(ctx)
	fmt.Printf("Track failed (%s); retrying once.\n", track.Name)
	logEdgeEvent("track_retry", map[string]any{
		"scope":    "single_or_batch",
		"track":    track.Name,
		"track_id": track.ID,
	})
	prepareTrackRetry(track, rs.ripConfig())
	next := runTrackAttempt(track, token, ctx)
	if next != trackCancelled {
		rs.ctr().ReconcileErrorRetry()
		return next
	}
	return outcome
}

// prepareTrackRetry removes an incomplete first-attempt output so ripTrack cannot
// mistake a partial fMP4/remux/tag failure for a valid cached track. A completed
// file held by another concurrent rip is left alone and can be reused safely.
func prepareTrackRetry(track *task.Track, cfg structs.ConfigSet) {
	if track == nil || track.SaveDir == "" || track.SaveName == "" {
		return
	}
	trackPath := filepath.Join(track.SaveDir, track.SaveName)
	if !isInUse(trackPath) {
		_ = os.Remove(trackPath)
		_ = os.Remove(trackPath + ".remux.m4a")
		_ = os.Remove(trackPath + ".dl.m4a")
		_ = os.Remove(trackPath + ".wv.m4a")
		_ = os.Remove(trackPath + ".rb.m4a")
	}
	if cfg.ConvertAfterDownload && cfg.ConvertFormat != "" && !strings.EqualFold(cfg.ConvertFormat, "copy") {
		convertedPath := strings.TrimSuffix(trackPath, filepath.Ext(trackPath)) + "." + strings.ToLower(cfg.ConvertFormat)
		if !isInUse(convertedPath) {
			_ = os.Remove(convertedPath)
		}
	}
	track.SavePath = ""
}

// reconcileRelease performs a memory-only completeness check after an album's
// first pass. Successful tracks are already recorded in okDict, including tracks
// whose source files were uploaded and deleted by a mid-rip flush. Only ordinary
// errors get one concurrent retry pass; known-unavailable tracks are reported but
// not retried. The common all-success path only scans a short integer slice.
func reconcileRelease(releaseID, releaseName string, tracks []task.Track, selected []int, outcomes []trackOutcome, token string, ctx context.Context, sem chan struct{}) {
	if len(selected) == 0 || ctx.Err() != nil {
		return
	}
	rs := ripStateFrom(ctx)
	completed := 0
	retryIndexes := make([]int, 0)
	for _, taskNum := range selected {
		if rs.isDone(releaseID, taskNum) {
			completed++
			continue
		}
		idx := taskNum - 1
		if idx >= 0 && idx < len(outcomes) && outcomes[idx] == trackRetryableFailure {
			retryIndexes = append(retryIndexes, idx)
		}
	}

	if len(retryIndexes) == 0 && completed == len(selected) {
		fmt.Printf("Release check: %d/%d tracks complete.\n", completed, len(selected))
		return
	}

	if len(retryIndexes) > 0 && !rs.hasTrackHandler() {
		fmt.Printf("Release check: %d/%d tracks complete; retrying %d failed track(s).\n", completed, len(selected), len(retryIndexes))
		logEdgeEvent("release_retry_pass", map[string]any{
			"release_id":  releaseID,
			"release":     releaseName,
			"completed":   completed,
			"selected":    len(selected),
			"retry_count": len(retryIndexes),
		})
		cfg := rs.ripConfig()
		for _, idx := range retryIndexes {
			prepareTrackRetry(&tracks[idx], cfg)
		}
		var retryWG sync.WaitGroup
		for _, idx := range retryIndexes {
			idx := idx
			retryWG.Add(1)
			sem <- struct{}{}
			go func() {
				defer retryWG.Done()
				defer func() { <-sem }()
				next := runTrackAttempt(&tracks[idx], token, ctx)
				// A cancelled attempt exits before ripTrack increments Total. Keep the
				// original failure accounting in that case; otherwise replace it with
				// the retry's final result.
				if next != trackCancelled {
					rs.ctr().ReconcileErrorRetry()
					outcomes[idx] = next
				}
			}()
		}
		retryWG.Wait()
	}

	if ctx.Err() != nil {
		return
	}
	reportReleaseGaps(releaseID, releaseName, tracks, selected, ctx)
}

// reportReleaseGaps checks completion in memory and records a single concise
// release warning if any selected tracks remain missing after retries.
func reportReleaseGaps(releaseID, releaseName string, tracks []task.Track, selected []int, ctx context.Context) {
	if len(selected) == 0 || ctx.Err() != nil {
		return
	}
	rs := ripStateFrom(ctx)
	completed := 0
	missing := make([]string, 0)
	for _, taskNum := range selected {
		if rs.isDone(releaseID, taskNum) {
			completed++
			continue
		}
		name := fmt.Sprintf("track %d", taskNum)
		idx := taskNum - 1
		if idx >= 0 && idx < len(tracks) && strings.TrimSpace(tracks[idx].Name) != "" {
			name = fmt.Sprintf("%02d %s", taskNum, strings.TrimSpace(tracks[idx].Name))
		}
		missing = append(missing, name)
	}
	if len(missing) == 0 {
		fmt.Printf("Release check: %d/%d tracks complete.\n", completed, len(selected))
		return
	}

	display := missing
	if len(display) > 3 {
		display = display[:3]
	}
	detail := strings.Join(display, ", ")
	if len(missing) > len(display) {
		detail += fmt.Sprintf(", and %d more", len(missing)-len(display))
	}
	if strings.TrimSpace(releaseName) == "" {
		releaseName = releaseID
	}
	warning := fmt.Sprintf("%s: %d/%d track(s) missing after release check (%s)", releaseName, len(missing), len(selected), detail)
	fmt.Println("Release incomplete:", warning)
	logEdgeEvent("release_incomplete", map[string]any{
		"release_id": releaseID,
		"release":    releaseName,
		"missing":    len(missing),
		"selected":   len(selected),
		"warning":    warning,
	})
	rs.recordReleaseWarning(warning)
}

const songFetchCooldown = 3 * time.Second

func sleepWithContext(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	if ctx == nil {
		time.Sleep(d)
		return
	}
	if ctx.Err() != nil {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func ripTrack(track *task.Track, token string, ctx context.Context) trackOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return trackCancelled
	}
	var err error
	rs := ripStateFrom(ctx)
	ctr := rs.ctr()
	cfg := rs.ripConfig()
	ctr.Inc(&ctr.Total)
	fetchedFromApple := false
	defer func() {
		if fetchedFromApple && ctx.Err() == nil {
			sleepWithContext(ctx, songFetchCooldown)
		}
	}()
	var trackProgress apputils.ProgressFunc
	if tp := rs.progress(track); tp != nil {
		trackProgress = tp
		trackProgress("Preparing", 0, 0)
		defer trackProgress("Finished", 0, 0)
	}
	fmt.Printf("Track %d of %d: %s\n", track.TaskNum, track.TaskTotal, track.Type)

	if track.PreType == "playlists" && cfg.UseSongInfoForPlaylist {
		fetchedFromApple = true
		track.GetAlbumData(token)
	}

	if track.Type == "music-videos" {
		fetchedFromApple = true
		err := mvDownloader(ctx, track.ID, track.SaveDir, token, track.Storefront, track, trackProgress)
		if err != nil {
			fmt.Println("\u26A0 Failed to dl MV:", err)
			recordDownloadFailure(ctx, "%s: music video failed: %v", track.Name, err)
			ctr.Inc(&ctr.Error)
			return trackRetryableFailure
		}
		rs.markDone(track.PreID, track.TaskNum)
		ctr.Inc(&ctr.Success)
		return trackSucceeded
	}

	needDlAacLc := rs.useWebPlayback() || (!rs.atmos() && rs.targetAudio() == "" && (rs.aac() || track.Codec == "AAC") && (cfg.AacType == "" || cfg.AacType == "aac-lc"))
	if track.WebM3u8 == "" && !needDlAacLc {
		if rs.atmos() {
			fmt.Println("Unavailable")
			recordDownloadFailure(ctx, "%s: Dolby Atmos is unavailable", track.Name)
			ctr.Inc(&ctr.Unavailable)
			return trackUnavailable
		}
		fmt.Println("Unavailable, trying to dl aac-lc")
		needDlAacLc = true
		track.Codec = "AAC"
	}

	stringsToJoin := []string{}
	if track.Resp.Attributes.IsAppleDigitalMaster {
		if cfg.AppleMasterChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.AppleMasterChoice)
		}
	}
	if track.Resp.Attributes.ContentRating == "explicit" {
		if cfg.ExplicitChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.ExplicitChoice)
		}
	}
	if track.Resp.Attributes.ContentRating == "clean" {
		if cfg.CleanChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.CleanChoice)
		}
	}
	Tag_string := strings.Join(stringsToJoin, " ")

	lrcExt := cfg.LrcFormat
	if lrcExt == "" || lrcExt == "ttml" {
		lrcExt = "lrc"
	}
	conversionEnabled := cfg.ConvertAfterDownload &&
		cfg.ConvertFormat != "" &&
		strings.ToLower(cfg.ConvertFormat) != "copy"
	considerConverted := conversionEnabled && !cfg.ConvertKeepOriginal

	buildTrackPaths := func(quality string) (songName, filename, trackPath, lrcFilename, convertedPath string) {
		songName = strings.NewReplacer(
			"{SongId}", track.ID,
			"{SongNumer}", fmt.Sprintf("%02d", track.TaskNum),
			"{SongName}", LimitString(track.Resp.Attributes.Name),
			"{ArtistName}", LimitString(track.Resp.Attributes.ArtistName),
			"{DiscNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.DiscNumber),
			"{TrackNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.TrackNumber),
			"{Quality}", quality,
			"{Tag}", Tag_string,
			"{Codec}", track.Codec,
		).Replace(cfg.SongFileFormat)
		sanitized := forbiddenNames.ReplaceAllString(songName, "_")
		filename = fmt.Sprintf("%s.m4a", sanitized)
		trackPath = filepath.Join(track.SaveDir, filename)
		lrcFilename = fmt.Sprintf("%s.%s", sanitized, lrcExt)
		if conversionEnabled {
			convertedPath = strings.TrimSuffix(trackPath, filepath.Ext(trackPath)) + "." + strings.ToLower(cfg.ConvertFormat)
		}
		return songName, filename, trackPath, lrcFilename, convertedPath
	}

	track.LyricsSync = "none"
	fetchLyrics := func(lrcFilename string) string {
		if !(cfg.EmbedLrc || cfg.SaveLrcFile) {
			return ""
		}
		lrcReq := lyrics.Request{
			Title:       track.Resp.Attributes.Name,
			Artist:      track.Resp.Attributes.ArtistName,
			Album:       track.Resp.Attributes.AlbumName,
			DurationSec: track.Resp.Attributes.DurationInMillis / 1000,
			ISRC:        track.Resp.Attributes.Isrc,
			Provider:    cfg.LyricsProvider,
		}
		lyrRes, err := lyrics.Fetch(ctx, lrcReq)
		if err != nil {
			fmt.Printf("[lyrics] Failed to fetch lyrics for %s - %s: %v\n", track.Resp.Attributes.ArtistName, track.Resp.Attributes.Name, err)
			return ""
		}
		if lyrRes == nil {
			return ""
		}
		if lyrRes.LRC != "" {
			fmt.Printf("[lyrics] Retrieved %s-synced lyrics from %s for: %s - %s\n", lyrRes.SyncType, lyrRes.Provider, track.Resp.Attributes.ArtistName, track.Resp.Attributes.Name)
			track.LyricsSync = lyrRes.SyncType
			lrcStr := lyrRes.LRC
			// "static" profile mode: fetch the timed lyrics, then strip the
			// per-line "[mm:ss.xx]" timestamps so the saved .lrc is plain text.
			if rs.lyricStripTimestamps() {
				lrcStr = stripLrcTimestamps(lrcStr)
			}
			if cfg.SaveLrcFile {
				if werr := writeLyrics(track.SaveDir, lrcFilename, lrcStr); werr != nil {
					fmt.Printf("Failed to write lyrics: %v\n", werr)
				}
			}
			if cfg.EmbedLrc {
				return lrcStr
			}
		} else if lyrRes.Instrumental {
			fmt.Printf("[lyrics] Track is instrumental: %s - %s\n", track.Resp.Attributes.ArtistName, track.Resp.Attributes.Name)
		}
		return ""
	}

	tryUseCached := func(songName, filename, trackPath, lrcFilename, convertedPath string) (bool, bool, trackOutcome) {
		existsOriginal, err := fileExists(trackPath)
		if err != nil {
			fmt.Println("Failed to check if track exists.")
		}
		if existsOriginal && !rs.noCache() && !existingFileMatchesTarget(ctx, trackPath, rs, cfg, track.Codec) {
			if !isInUse(trackPath) {
				fmt.Println("Existing local track does not match requested quality/codec; re-ripping fresh.")
				_ = os.Remove(trackPath)
				rs.invalidateProbedSpec(trackPath)
				existsOriginal = false
			}
		}
		if rs.noCache() && !isInUse(trackPath) {
			if existsOriginal {
				fmt.Println("--no-cache: removing existing track to re-rip fresh.")
			}
			_ = os.Remove(trackPath)
			rs.invalidateProbedSpec(trackPath)
			if considerConverted && !isInUse(convertedPath) {
				_ = os.Remove(convertedPath)
				rs.invalidateProbedSpec(convertedPath)
			}
			existsOriginal = false
		}
		if existsOriginal {
			fmt.Println(songName)
			fmt.Println("Track already exists locally.")
			track.SavePath = trackPath
			track.SaveName = filename
			if track.Quality == "" {
				codec, sr, bd := probeAudioSpec(ctx, trackPath)
				if q := formatProbedQuality(codec, sr, bd); q != "" {
					track.Quality = q
				}
			}
			if conversionEnabled {
				if considerConverted {
					existsConverted, err2 := fileExists(convertedPath)
					if err2 == nil && existsConverted && !existingFileMatchesTarget(ctx, convertedPath, rs, cfg, track.Codec) && !isInUse(convertedPath) {
						_ = os.Remove(convertedPath)
						rs.invalidateProbedSpec(convertedPath)
						existsConverted = false
					}
					if err2 == nil && existsConverted {
						track.SavePath = convertedPath
						track.SaveName = filepath.Base(convertedPath)
						if cfg.EmbedLrc {
							lrc := fetchLyrics(lrcFilename)
							if apputils.CheckOrEmbedFlacLyrics(ctx, cfg.FFmpegPath, convertedPath, lrc, cfg.EmbedLrc) && track.LyricsSync == "none" {
								track.LyricsSync = "line"
							}
						}
					} else {
						lrc := fetchLyrics(lrcFilename)
						if cerr := convertIfNeeded(ctx, &cfg, track, lrc, trackProgress); cerr != nil {
							if ctx.Err() != nil {
								return true, false, trackCancelled
							}
							recordDownloadFailure(ctx, "%s: conversion failed: %v", track.Name, cerr)
							logEdgeEvent("convert_verify_failed", map[string]any{
								"track":    track.Name,
								"track_id": track.ID,
								"err":      cerr,
							})
							ctr.Inc(&ctr.Error)
							return true, false, trackRetryableFailure
						}
					}
				} else {
					lrc := fetchLyrics(lrcFilename)
					if cerr := convertIfNeeded(ctx, &cfg, track, lrc, trackProgress); cerr != nil {
						if ctx.Err() != nil {
							return true, false, trackCancelled
						}
						recordDownloadFailure(ctx, "%s: conversion failed: %v", track.Name, cerr)
						logEdgeEvent("convert_verify_failed", map[string]any{
							"track":    track.Name,
							"track_id": track.ID,
							"err":      cerr,
						})
						ctr.Inc(&ctr.Error)
						return true, false, trackRetryableFailure
					}
				}
			}
			recordDownloadedTrack(ctx, track)
			ctr.Inc(&ctr.Success)
			rs.markDone(track.PreID, track.TaskNum)
			return true, false, trackSucceeded
		}
		if considerConverted && !rs.noCache() {
			existsConverted, err2 := fileExists(convertedPath)
			if err2 == nil && existsConverted && !existingFileMatchesTarget(ctx, convertedPath, rs, cfg, track.Codec) && !isInUse(convertedPath) {
				_ = os.Remove(convertedPath)
				rs.invalidateProbedSpec(convertedPath)
				existsConverted = false
			}
			if err2 == nil && existsConverted {
				fmt.Println(songName)
				fmt.Println("Converted track already exists locally.")
				track.SavePath = convertedPath
				track.SaveName = filepath.Base(convertedPath)
				if track.Quality == "" {
					codec, sr, bd := probeAudioSpec(ctx, convertedPath)
					if q := formatProbedQuality(codec, sr, bd); q != "" {
						track.Quality = q
					}
				}
				if cfg.EmbedLrc {
					lrc := fetchLyrics(lrcFilename)
					if apputils.CheckOrEmbedFlacLyrics(ctx, cfg.FFmpegPath, convertedPath, lrc, cfg.EmbedLrc) && track.LyricsSync == "none" {
						track.LyricsSync = "line"
					}
				}
				recordDownloadedTrack(ctx, track)
				ctr.Inc(&ctr.Success)
				rs.markDone(track.PreID, track.TaskNum)
				return true, false, trackSucceeded
			}
		}
		return existsOriginal, true, trackSucceeded
	}

	// Fast cache-hit check before hitting Apple M3U8/WebPlayback, lyrics, or
	// triggering the 3s songFetchCooldown (possible whenever the filename
	// template doesn't depend on {Quality}, or for AAC-LC whose quality is fixed).
	qualityInTemplate := strings.Contains(cfg.SongFileFormat, "{Quality}")
	if !rs.noCache() && (!qualityInTemplate || needDlAacLc) {
		initialQuality := ""
		if needDlAacLc {
			initialQuality = "256Kbps"
			track.Quality = initialQuality
		}
		sn, fn, tp, lf, cp := buildTrackPaths(initialQuality)
		if handled, _, outcome := tryUseCached(sn, fn, tp, lf, cp); handled {
			return outcome
		}
	}

	// If AAC-LC, get M3U8 via WebPlayback; otherwise use track.M3u8
	var downloadM3u8 string
	fetchedFromApple = true
	if needDlAacLc {
		err = withWrapperRetry(ctx, "WebPlayback", func(wm *wmclient.Client) error {
			var e error
			downloadM3u8, e = wm.WebPlayback(ctx, track.ID)
			return e
		})
		if err != nil {
			fmt.Println("Failed to get AAC-LC playback URL:", err)
			recordDownloadFailure(ctx, "%s: AAC-LC WebPlayback failed: %v", track.Name, err)
			if isTransientWrapperErr(err) {
				ctr.Inc(&ctr.Error)
				return trackRetryableFailure
			}
			ctr.Inc(&ctr.Unavailable)
			return trackUnavailable
		}
	} else {
		err = withWrapperRetry(ctx, "M3U8", func(wm *wmclient.Client) error {
			var e error
			downloadM3u8, e = wm.M3U8(ctx, track.ID)
			return e
		})
		if err != nil {
			fmt.Println("Failed to get ALAC/Atmos playback URL:", err)
			recordDownloadFailure(ctx, "%s: ALAC/Atmos M3U8 failed: %v", track.Name, err)
			if isTransientWrapperErr(err) {
				ctr.Inc(&ctr.Error)
				return trackRetryableFailure
			}
			ctr.Inc(&ctr.Unavailable)
			return trackUnavailable
		}
	}

	var Quality string
	if needDlAacLc {
		Quality = "256Kbps"
	} else {
		var variantURL string
		variantURL, Quality, err = extractMedia(ctx, downloadM3u8, true)
		if err != nil {
			if rs.atmos() {
				fmt.Println("Failed to select Dolby Atmos variant:", err)
				if errors.Is(err, errNoMatchingCodec) {
					recordDownloadFailure(ctx, "%s: Dolby Atmos is unavailable", track.Name)
					ctr.Inc(&ctr.Unavailable)
					return trackUnavailable
				}
				recordDownloadFailure(ctx, "%s: failed to read Atmos manifest: %v", track.Name, err)
				ctr.Inc(&ctr.Error)
				return trackRetryableFailure
			}
			fmt.Println("Failed to extract quality from manifest.\n", err)
			recordDownloadFailure(ctx, "%s: failed to read quality from manifest: %v", track.Name, err)
			ctr.Inc(&ctr.Error)
			return trackRetryableFailure
		}
		if variantURL != "" {
			downloadM3u8 = variantURL
		}
	}
	track.Quality = Quality

	songName, filename, trackPath, lrcFilename, convertedPath := buildTrackPaths(Quality)
	if handled, _, outcome := tryUseCached(songName, filename, trackPath, lrcFilename, convertedPath); handled {
		return outcome
	}

	fmt.Println(songName)
	track.SaveName = filename
	lrc := fetchLyrics(lrcFilename)

	dlPath := trackPath
	if rs.noCache() && isInUse(trackPath) {
		// Another concurrent rip is still reading trackPath; stage to a unique
		// temp file and atomically rename into place once ready.
		dlPath = filepath.Join(track.SaveDir, fmt.Sprintf(".nocache-%d-%s", time.Now().UnixNano(), filepath.Base(trackPath)))
		defer os.Remove(dlPath)
	}

	// The manager supplies playlist/key context over HTTP. Temari decrypts samples
	// locally in Karen, in parallel batches, while later segments keep downloading.
	err = withWrapperRetry(ctx, "DownloadAndDecrypt", func(wm *wmclient.Client) error {
		track.WorkerID = "temari"
		return wmclient.DownloadAndDecrypt(ctx, wm, track.ID, downloadM3u8, dlPath, rs.atmos(), wmclient.ProgressFunc(trackProgress))
	})
	if err != nil && errors.Is(err, wmclient.ErrNoFairPlayKey) {
		// No FairPlay key for this track — Widevine/PlayReady-only content the
		// FairPlay wrapper can't license. Fall back to karen's bundled Widevine CDM
		// (runv3, the same path music videos use): it acquires a Widevine license
		// directly from Apple and writes the decrypted file to the SAME trackPath,
		// so the rest of the pipeline (remux → tag → deliver) is unchanged. Output is
		// AAC — the best available when there's no FairPlay (hence no lossless)
		// stream. runv3 talks to Apple with the local CDM and never touches the
		// wrapper manager, so this can't affect concurrent rips.
		fmt.Println("No FairPlay key; trying Widevine (runv3) fallback:", track.Name)
		logEdgeEvent("widevine_fallback_attempt", map[string]any{
			"track":    track.Name,
			"track_id": track.ID,
		})
		// Bound the fallback. runv3 has unbounded internal HTTP clients (GetWebplayback
		// uses http.DefaultClient with no timeout and no ctx), so a stalled webplayback/
		// license/segment fetch could hang this track forever — which blocks the
		// per-release drain and the 20 GB mid-rip flush, wedging the entire batch rip.
		// Run it off-goroutine and abandon it on timeout so the rip always progresses.
		wvCtx, wvCancel := context.WithTimeout(ctx, 6*time.Minute)
		wvTmpPath := dlPath + ".wv.m4a"
		done := make(chan error, 1)
		go func() {
			_, e := runv3.Run(wvCtx, track.ID, wvTmpPath, token, mediaUserToken(), false, "", runv3.ProgressFunc(trackProgress))
			if e != nil || wvCtx.Err() != nil {
				_ = os.Remove(wvTmpPath)
			}
			done <- e
		}()
		var werr error
		select {
		case werr = <-done:
			if werr == nil && wvCtx.Err() != nil {
				werr = wvCtx.Err()
			}
		case <-wvCtx.Done():
			werr = fmt.Errorf("widevine fallback timed out (or cancelled) after 6m: %w", wvCtx.Err())
		}
		wvCancel()
		if werr == nil {
			if rerr := os.Rename(wvTmpPath, dlPath); rerr != nil {
				_ = os.Remove(wvTmpPath)
				werr = rerr
			}
		}
		if werr != nil {
			if ctx.Err() != nil {
				return trackCancelled
			}
			fmt.Println("Widevine fallback failed:", werr)
			recordDownloadFailure(ctx, "%s: no FairPlay key; Widevine fallback failed: %v", track.Name, werr)
			retryable := isRetryableWidevineErr(werr)
			logEdgeEvent("widevine_fallback_failed", map[string]any{
				"track":     track.Name,
				"track_id":  track.ID,
				"err":       werr,
				"retryable": retryable,
			})
			if retryable {
				ctr.Inc(&ctr.Error)
				return trackRetryableFailure
			}
			ctr.Inc(&ctr.Unavailable)
			return trackUnavailable
		}
		err = nil // Widevine rip wrote trackPath; continue the normal pipeline.
	}
	if err != nil {
		fmt.Println("Failed to download/decrypt:", err)
		recordDownloadFailure(ctx, "%s: download/decrypt failed: %v", track.Name, err)
		unavailable := strings.Contains(err.Error(), "wrapper HTTP") && strings.Contains(err.Error(), "Unavailable")
		logEdgeEvent("download_decrypt_failed", map[string]any{
			"track":       track.Name,
			"track_id":    track.ID,
			"err":         err,
			"unavailable": unavailable,
		})
		if unavailable {
			ctr.Inc(&ctr.Unavailable)
			return trackUnavailable
		}
		ctr.Inc(&ctr.Error)
		return trackRetryableFailure
	}

	{
		// Remux fMP4 → flat MP4 so go-mp4tag can tag it safely.
		// Do not pass +genpts: stitched fragments already carry exact tfdt/trun
		// timestamps, and +genpts would mask missing/corrupt timestamps.
		remuxPath := dlPath + ".remux.m4a"
		expectedDurSec := float64(track.Resp.Attributes.DurationInMillis) / 1000.0
		if err := remuxAndVerifyAudio(ctx, dlPath, remuxPath, expectedDurSec); err != nil {
			// Remove the unverified raw fMP4 so a subsequent run cannot treat it
			// as a valid cached track and skip download/remux verification.
			_ = os.Remove(dlPath)
			rs.invalidateProbedSpec(dlPath)
			fmt.Printf("[remux/verify] Failed for %s: %v\n", track.Name, err)
			recordDownloadFailure(ctx, "%s: %v", track.Name, err)
			logEdgeEvent("remux_verify_failed", map[string]any{
				"track":            track.Name,
				"track_id":         track.ID,
				"expected_dur_sec": expectedDurSec,
				"err":              err,
			})
			ctr.Inc(&ctr.Error)
			return trackRetryableFailure
		}
		if err := os.Rename(remuxPath, dlPath); err != nil {
			_ = os.Remove(remuxPath)
			fmt.Println("Failed to replace with remuxed file:", err)
			recordDownloadFailure(ctx, "%s: rename failed: %v", track.Name, err)
			ctr.Inc(&ctr.Error)
			return trackRetryableFailure
		}
	}

	// Enforce true Red Book (16-bit / 44.1 kHz) when requested: Apple often omits
	// a 16/44.1 variant (or inflates/mislabeled manifests). Probe the real file and
	// downsample with ffmpeg before tagging / optional FLAC conversion.
	if rs.isRedBook() && track.Codec == "ALAC" {
		if codec, sr, bd := probeAudioSpec(ctx, dlPath); codec == "alac" && (sr != 44100 || bd != 16) {
			fmt.Printf("Red Book requested; resampling %d-bit/%d Hz ALAC -> 16-bit/44.1 kHz via ffmpeg\n", bd, sr)
			expectedDurSec := float64(track.Resp.Attributes.DurationInMillis) / 1000.0
			if err := resampleToRedBook(ctx, dlPath, expectedDurSec, trackProgress); err != nil {
				fmt.Println("Red Book resample failed:", err)
				recordDownloadFailure(ctx, "%s: %v", track.Name, err)
				logEdgeEvent("resample_verify_failed", map[string]any{
					"track":           track.Name,
					"track_id":        track.ID,
					"src_bit_depth":   bd,
					"src_sample_rate": sr,
					"err":             err,
				})
				ctr.Inc(&ctr.Error)
				return trackRetryableFailure
			}
			rs.invalidateProbedSpec(dlPath)
			track.Quality = "16B-44.1kHz"
		}
	}

	// Download per-track cover for playlist/station entries if needed.
	if cfg.EmbedCover {
		if (strings.Contains(track.PreID, "pl.") || strings.Contains(track.PreID, "ra.")) && cfg.DlAlbumcoverForPlaylist {
			track.CoverPath, err = writeCoverWithConfig(&cfg, track.SaveDir, track.ID, track.Resp.Attributes.Artwork.URL)
			if err != nil {
				fmt.Println("Failed to write cover.")
			}
		}
	}

	track.SavePath = dlPath
	err = writeMP4Tags(track, lrc, &cfg, rs)
	if err != nil {
		if track.CoverPath != "" && (strings.Contains(track.PreID, "pl.") || strings.Contains(track.PreID, "ra.")) && cfg.DlAlbumcoverForPlaylist {
			_ = os.Remove(track.CoverPath)
		}
		fmt.Println("\u26A0 Failed to write tags in media:", err)
		recordDownloadFailure(ctx, "%s: failed to write MP4 tags: %v", track.Name, err)
		ctr.Inc(&ctr.Error)
		return trackRetryableFailure
	}
	if dlPath != trackPath {
		if err := os.Rename(dlPath, trackPath); err != nil {
			recordDownloadFailure(ctx, "%s: rename staged track failed: %v", track.Name, err)
			ctr.Inc(&ctr.Error)
			return trackRetryableFailure
		}
		rs.invalidateProbedSpec(dlPath)
		rs.invalidateProbedSpec(trackPath)
		track.SavePath = trackPath
	}

	if cerr := convertIfNeeded(ctx, &cfg, track, lrc, trackProgress); cerr != nil {
		if ctx.Err() != nil {
			return trackCancelled
		}
		recordDownloadFailure(ctx, "%s: conversion failed: %v", track.Name, cerr)
		logEdgeEvent("convert_verify_failed", map[string]any{
			"track":    track.Name,
			"track_id": track.ID,
			"err":      cerr,
		})
		ctr.Inc(&ctr.Error)
		return trackRetryableFailure
	}

	// Clean up per-track cover written above (not the shared album cover).
	if cfg.EmbedCover && (strings.Contains(track.PreID, "pl.") || strings.Contains(track.PreID, "ra.")) && cfg.DlAlbumcoverForPlaylist {
		_ = os.Remove(track.CoverPath)
	}

	recordDownloadedTrack(ctx, track)
	ctr.Inc(&ctr.Success)
	rs.markDone(track.PreID, track.TaskNum)
	return trackSucceeded
}

func ripStation(albumId string, token string, storefront string, ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rs := ripStateFrom(ctx)
	ctr := rs.ctr()
	cfg := rs.ripConfig()
	station := task.NewStation(storefront, albumId)
	err := station.GetResp(mediaUserToken(), token, cfg.Language)
	if err != nil {
		return err
	}
	fmt.Println(" -", station.Type)
	meta := station.Resp
	if len(meta.Data) == 0 {
		return errors.New("station response contained no data")
	}

	// Live radio (e.g. Apple Music 1) is a continuous broadcast with no finite asset —
	// the stream path would chase a VOD index that doesn't exist and die with a cryptic
	// subprocess error. Bail out early with a message the user can actually act on.
	if meta.Data[0].Attributes.IsLive {
		return errors.New("this is a live radio station (continuous broadcast) — it can't be downloaded as a file")
	}

	var Codec string
	if rs.atmos() {
		Codec = "ATMOS"
	} else if rs.aac() {
		Codec = "AAC"
	} else {
		Codec = "ALAC"
	}
	station.Codec = Codec
	var singerFoldername string
	if cfg.ArtistFolderFormat != "" {
		singerFoldername = strings.NewReplacer(
			"{ArtistName}", "Apple Music Station",
			"{ArtistId}", "",
			"{UrlArtistName}", "Apple Music Station",
		).Replace(cfg.ArtistFolderFormat)
		if strings.HasSuffix(singerFoldername, ".") {
			singerFoldername = strings.TrimRight(singerFoldername, ". ")
		}
		singerFoldername = strings.TrimSpace(singerFoldername)
		fmt.Println(singerFoldername)
	}
	singerFolder := filepath.Join(cfg.AlacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	if rs.atmos() {
		singerFolder = filepath.Join(cfg.AtmosSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	}
	if rs.aac() {
		singerFolder = filepath.Join(cfg.AacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	}
	os.MkdirAll(singerFolder, os.ModePerm)
	station.SaveDir = singerFolder

	playlistFolder := strings.NewReplacer(
		"{ArtistName}", "Apple Music Station",
		"{PlaylistName}", LimitString(station.Name),
		"{PlaylistId}", station.ID,
		"{Quality}", "",
		"{Codec}", Codec,
		"{Tag}", "",
	).Replace(cfg.PlaylistFolderFormat)
	if strings.HasSuffix(playlistFolder, ".") {
		playlistFolder = strings.TrimRight(playlistFolder, ". ")
	}
	playlistFolder = strings.TrimSpace(playlistFolder)
	playlistFolderPath := filepath.Join(singerFolder, forbiddenNames.ReplaceAllString(playlistFolder, "_"))
	os.MkdirAll(playlistFolderPath, os.ModePerm)
	station.SaveName = playlistFolder
	fmt.Println(playlistFolder)

	covPath, err := writeCoverWithConfig(&cfg, playlistFolderPath, "cover", meta.Data[0].Attributes.Artwork.URL)
	if err != nil {
		fmt.Println("Failed to write cover.")
	} else if covPath != "" {
		rs.retain(covPath)
	}
	station.CoverPath = covPath

	if ripStateFrom(ctx).ripConfig().SaveAnimatedArtwork && meta.Data[0].Attributes.EditorialVideo.MotionSquare.Video != "" {
		fmt.Println("Found Animation Artwork.")

		motionvideoUrlSquare, err := extractVideo(ctx, meta.Data[0].Attributes.EditorialVideo.MotionSquare.Video)
		if err != nil {
			fmt.Println("no motion video square.\n", err)
		} else {
			squarePath := filepath.Join(playlistFolderPath, "square_animated_artwork.mp4")
			exists, err := fileExists(squarePath)
			if err != nil {
				fmt.Println("Failed to check if animated artwork square exists.")
			}
			if exists {
				fmt.Println("Animated artwork square already exists locally.")
				ripStateFrom(ctx).addPath(squarePath)
			} else {
				fmt.Println("Animation Artwork Square Downloading...")
				cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", motionvideoUrlSquare, "-c", "copy", squarePath)
				if err := cmd.Run(); err != nil {
					fmt.Printf("animated artwork square dl err: %v\n", err)
				} else {
					fmt.Println("Animation Artwork Square Downloaded")
					ripStateFrom(ctx).addPath(squarePath)
				}
			}
		}

		if cfg.EmbyAnimatedArtwork {
			cmd3 := exec.CommandContext(ctx, "ffmpeg", "-i", filepath.Join(playlistFolderPath, "square_animated_artwork.mp4"), "-vf", "scale=440:-1", "-r", "24", "-f", "gif", filepath.Join(playlistFolderPath, "folder.jpg"))
			if err := cmd3.Run(); err != nil {
				fmt.Printf("animated artwork square to gif err: %v\n", err)
			}
		}
	}
	if station.Type == "stream" {
		ctr.Total++
		if rs.isDone(station.ID, 1) {
			ctr.Success++
			return nil
		}
		songName := strings.NewReplacer(
			"{SongId}", station.ID,
			"{SongNumer}", "01",
			"{SongName}", LimitString(station.Name),
			"{ArtistName}", "Apple Music Station",
			"{DiscNumber}", "1",
			"{TrackNumber}", "1",
			"{Quality}", "256Kbps",
			"{Tag}", "",
			"{Codec}", "AAC",
		).Replace(cfg.SongFileFormat)
		fmt.Println(songName)
		trackPath := filepath.Join(playlistFolderPath, fmt.Sprintf("%s.m4a", forbiddenNames.ReplaceAllString(songName, "_")))
		exists, existsErr := fileExists(trackPath)
		if existsErr != nil {
			fmt.Printf("Failed to check if radio exists: %v\n", existsErr)
		}
		if exists {
			ctr.Success++
			rs.markDone(station.ID, 1)
			rs.addPath(trackPath)
			rs.putMeta(trackPath, AudioMeta{
				TrackID:   station.ID,
				Title:     station.Name,
				Performer: "Apple Music Station",
				AlbumName: station.Name,
				Quality:   "256Kbps",
				Codec:     "AAC",
			})
			if rs.hasTrackHandler() {
				rs.streamTrack(ctx, trackPath)
				rs.removeFlushedFiles([]string{covPath})
				_ = os.Remove(playlistFolderPath)
			}

			fmt.Println("Radio already exists locally.")
			return nil
		}
		assetsUrl, _, err := ampapi.GetStationAssetsUrlAndServerUrl(station.ID, mediaUserToken(), token)
		if err != nil {
			fmt.Println("Failed to get station assets url.", err)
			ctr.Error++
			return err
		}
		trackM3U8 := strings.ReplaceAll(assetsUrl, "index.m3u8", "256/prog_index.m3u8")
		dlTmpPath := trackPath + ".dl.m4a"
		remuxTmpPath := trackPath + ".remux.m4a"
		defer func() {
			_ = os.Remove(dlTmpPath)
			_ = os.Remove(remuxTmpPath)
		}()
		tags := []string{
			"tool=",
			"disk=1/1",
			"track=1",
			"tracknum=1/1",
			fmt.Sprintf("artist=%s", "Apple Music Station"),
			fmt.Sprintf("performer=%s", "Apple Music Station"),
			fmt.Sprintf("album_artist=%s", "Apple Music Station"),
			fmt.Sprintf("album=%s", station.Name),
			fmt.Sprintf("title=%s", station.Name),
		}
		if cfg.EmbedCover && station.CoverPath != "" {
			tags = append(tags, fmt.Sprintf("cover=%s", station.CoverPath))
		}
		tagsString := joinMP4BoxTags(tags)

		var streamErr error
		for attempt := 1; attempt <= 2; attempt++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_ = os.Remove(dlTmpPath)
			_ = os.Remove(remuxTmpPath)
			streamErr = withWrapperRetry(ctx, "DownloadAndDecrypt", func(wm *wmclient.Client) error {
				return wmclient.DownloadAndDecrypt(ctx, wm, station.ID, trackM3U8, dlTmpPath, false, nil)
			})
			if streamErr == nil {
				streamErr = remuxAndVerifyAudio(ctx, dlTmpPath, remuxTmpPath, 0)
			}
			if streamErr == nil {
				break
			}
			if attempt == 1 && ctx.Err() == nil && !errors.Is(streamErr, wmclient.ErrNoFairPlayKey) {
				fmt.Printf("Station stream failed (%v); retrying once.\n", streamErr)
				logEdgeEvent("station_stream_retry", map[string]any{
					"station_id": station.ID,
					"station":    station.Name,
					"attempt":    attempt,
					"err":        streamErr,
				})
				continue
			}
			break
		}
		if streamErr != nil {
			fmt.Println("Failed to download station stream.", streamErr)
			logEdgeEvent("station_stream_failed", map[string]any{
				"station_id": station.ID,
				"station":    station.Name,
				"err":        streamErr,
			})
			ctr.Error++
			return streamErr
		}
		cmd := exec.CommandContext(ctx, "MP4Box", "-itags", tagsString, remuxTmpPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Printf("Embed failed: %v: %s\n", err, strings.TrimSpace(string(out)))
			ctr.Error++
			return fmt.Errorf("embed station tags: %w", err)
		}
		if err := os.Rename(remuxTmpPath, trackPath); err != nil {
			fmt.Println("Failed to commit station stream:", err)
			ctr.Error++
			return err
		}
		ctr.Success++
		rs.markDone(station.ID, 1)
		rs.addPath(trackPath)
		rs.putMeta(trackPath, AudioMeta{
			TrackID:   station.ID,
			Title:     station.Name,
			Performer: "Apple Music Station",
			AlbumName: station.Name,
			Quality:   "256Kbps",
			Codec:     "AAC",
		})
		if rs.hasTrackHandler() {
			rs.streamTrack(ctx, trackPath)
			rs.removeFlushedFiles([]string{covPath})
			_ = os.Remove(playlistFolderPath)
		}
		return nil
	}

	for i := range station.Tracks {
		station.Tracks[i].CoverPath = covPath
		station.Tracks[i].SaveDir = playlistFolderPath
		station.Tracks[i].Codec = Codec
	}

	trackTotal := len(station.Tracks)
	arr := make([]int, trackTotal)
	for i := 0; i < trackTotal; i++ {
		arr[i] = i + 1
	}
	var selected []int

	if true {
		selected = arr
	}

	concurrency := rs.wrapperBudget()
	if rs.hasTrackHandler() {
		concurrency = 1
	}
	// Record the full planned track count up front so the scheduler's head
	// remaining-tracks gate sees album-remaining, not the sem-capped in-flight count.
	rs.planTracks(len(selected))
	if rs.hasTrackHandler() {
		for i := range station.Tracks {
			i++
			if !isInArray(selected, i) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			trackIdx := i - 1
			outcome := runTrackAttempt(&station.Tracks[trackIdx], token, ctx)
			if outcome == trackRetryableFailure && ctx.Err() == nil {
				logEdgeEvent("track_retry", map[string]any{
					"scope":    "station_stream",
					"track":    station.Tracks[trackIdx].Name,
					"track_id": station.Tracks[trackIdx].ID,
				})
				rs.ctr().ReconcileErrorRetry()
				prepareTrackRetry(&station.Tracks[trackIdx], cfg)
				outcome = runTrackAttempt(&station.Tracks[trackIdx], token, ctx)
			}
			if outcome == trackSucceeded {
				rs.streamTrack(ctx, station.Tracks[trackIdx].SavePath)
			}
			rs.trackDone()
		}
		reportReleaseGaps(station.ID, station.SaveName, station.Tracks, selected, ctx)
		rs.removeFlushedFiles([]string{covPath})
		_ = os.Remove(playlistFolderPath)
		return nil
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range station.Tracks {
		i++
		if !isInArray(selected, i) {
			continue
		}
		trackIdx := i - 1
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer rs.trackDone()
			defer func() { <-sem }()
			runTrackAttemptWithRetry(&station.Tracks[idx], token, ctx)
		}(trackIdx)
	}
	wg.Wait()
	reportReleaseGaps(station.ID, station.SaveName, station.Tracks, selected, ctx)
	return nil
}

// firstNonEmpty returns the first non-empty string from vals, or "".
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ripArtwork downloads only the cover image and, when available, the animated
// (motion) artwork for an album, playlist, or station — no tracks. A song URL
// resolves to its parent album's artwork (checkUrl matches both). Output paths are
// appended to lastDownloadedPaths so the Telegram layer delivers the cover as a
// photo and the motion artwork as a video. Unlike the per-track rips, this ignores
// Config.SaveAnimatedArtwork — the user asked for artwork explicitly via -art.
func ripArtwork(link string, token string, storefront string, ctx context.Context) error {
	cfg := ripStateFrom(ctx).ripConfig()
	var artworkURL, motionURL, name, idForDir string

	if sf, id := checkUrlPlaylist(link); id != "" {
		if sf != "" {
			storefront = sf
		}
		pl := task.NewPlaylist(storefront, id)
		if err := pl.GetResp(token, cfg.Language); err != nil {
			return err
		}
		if len(pl.Resp.Data) == 0 {
			return errors.New("playlist not found")
		}
		a := pl.Resp.Data[0].Attributes
		artworkURL = a.Artwork.URL
		motionURL = firstNonEmpty(a.EditorialVideo.MotionDetailSquare.Video, a.EditorialVideo.MotionSquare.Video, a.EditorialVideo.MotionDetailTall.Video, a.EditorialVideo.MotionTall.Video)
		name = a.Name
		idForDir = id
	} else if sf, id := checkUrlStation(link); id != "" {
		if sf != "" {
			storefront = sf
		}
		st := task.NewStation(storefront, id)
		if err := st.GetResp(mediaUserToken(), token, cfg.Language); err != nil {
			return err
		}
		if len(st.Resp.Data) == 0 {
			return errors.New("station not found")
		}
		a := st.Resp.Data[0].Attributes
		artworkURL = a.Artwork.URL
		motionURL = firstNonEmpty(a.EditorialVideo.MotionSquare.Video, a.EditorialVideo.MotionDetailSquare.Video)
		name = st.Name
		idForDir = id
	} else if sf, id := checkUrl(link); id != "" {
		if sf != "" {
			storefront = sf
		}
		al := task.NewAlbum(storefront, id)
		if err := al.GetResp(token, cfg.Language); err != nil {
			return err
		}
		if len(al.Resp.Data) == 0 {
			return errors.New("album not found")
		}
		a := al.Resp.Data[0].Attributes
		artworkURL = a.Artwork.URL
		motionURL = firstNonEmpty(a.EditorialVideo.MotionDetailSquare.Video, a.EditorialVideo.MotionSquare.Video, a.EditorialVideo.MotionDetailTall.Video, a.EditorialVideo.MotionTall.Video)
		name = a.Name
		idForDir = id
	} else {
		return errors.New("unsupported link for artwork (use an album, playlist, or station link)")
	}

	if artworkURL == "" {
		return errors.New("no artwork available for this item")
	}

	// Dedicated output dir keyed by ID so cover.jpg never collides with a real download.
	baseDir := cfg.AlacSaveFolder
	if baseDir == "" {
		baseDir = "."
	}
	outDir := filepath.Join(baseDir, "artwork", forbiddenNames.ReplaceAllString(idForDir, "_"))
	if err := os.MkdirAll(outDir, os.ModePerm); err != nil {
		return err
	}

	coverName := "cover"
	if name != "" {
		coverName = forbiddenNames.ReplaceAllString(LimitString(name), "_")
	}
	coverPath, err := writeCoverWithConfig(&cfg, outDir, coverName, artworkURL)
	if err != nil {
		return fmt.Errorf("failed to download cover: %w", err)
	}
	ripStateFrom(ctx).addPath(coverPath)

	// Motion artwork is best-effort; its absence (or a muxing failure) is not fatal.
	if motionURL != "" {
		if hlsURL, err := extractVideo(ctx, motionURL); err != nil {
			fmt.Println("animated artwork unavailable:", err)
		} else {
			motionPath := filepath.Join(outDir, coverName+"_animated.mp4")
			cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", hlsURL, "-c", "copy", motionPath)
			if err := cmd.Run(); err != nil {
				fmt.Printf("animated artwork download failed: %v\n", err)
			} else {
				ripStateFrom(ctx).addPath(motionPath)
			}
		}
	}
	return nil
}

func ripAlbum(albumId string, token string, storefront string, urlArg_i string, forceAAC bool, ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rs := ripStateFrom(ctx)
	if rs != nil && forceAAC && !rs.Atmos {
		rs.AAC = true
	}
	ctr := rs.ctr()
	cfg := rs.ripConfig()
	album := task.NewAlbum(storefront, albumId)
	err := album.GetResp(token, cfg.Language)
	if err != nil {
		fmt.Printf("Failed to get album response: %v\n", err)
		return err
	}
	meta := album.Resp
	if len(meta.Data) == 0 {
		return errors.New("album response contained no data")
	}
	if debug_mode {
		fmt.Println(meta.Data[0].Attributes.ArtistName)
		fmt.Println(meta.Data[0].Attributes.Name)

		for trackNum, track := range meta.Data[0].Relationships.Tracks.Data {
			trackNum++
			fmt.Printf("\nTrack %d of %d:\n", trackNum, len(meta.Data[0].Relationships.Tracks.Data))
			fmt.Printf("%02d. %s\n", trackNum, track.Attributes.Name)

			manifest, err := ampapi.GetSongResp(storefront, track.ID, album.Language, token)
			if err != nil {
				fmt.Printf("Failed to get manifest for track %d: %v\n", trackNum, err)
				continue
			}

			var m3u8Url string
			if len(manifest.Data) > 0 && manifest.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls != "" {
				m3u8Url = manifest.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls
			}

			_, _, err = extractMedia(ctx, m3u8Url, true)
			if err != nil {
				fmt.Printf("Failed to extract quality info for track %d: %v\n", trackNum, err)
				continue
			}
		}
		return nil
	}
	var Codec string
	if rs.atmos() {
		Codec = "ATMOS"
	} else if rs.aac() || forceAAC {
		Codec = "AAC"
	} else {
		Codec = "ALAC"
	}
	album.Codec = Codec
	var singerFoldername string
	if cfg.ArtistFolderFormat != "" {
		if len(meta.Data[0].Relationships.Artists.Data) > 0 {
			singerFoldername = strings.NewReplacer(
				"{UrlArtistName}", LimitString(meta.Data[0].Attributes.ArtistName),
				"{ArtistName}", LimitString(meta.Data[0].Attributes.ArtistName),
				"{ArtistId}", meta.Data[0].Relationships.Artists.Data[0].ID,
			).Replace(cfg.ArtistFolderFormat)
		} else {
			singerFoldername = strings.NewReplacer(
				"{UrlArtistName}", LimitString(meta.Data[0].Attributes.ArtistName),
				"{ArtistName}", LimitString(meta.Data[0].Attributes.ArtistName),
				"{ArtistId}", "",
			).Replace(cfg.ArtistFolderFormat)
		}
		if strings.HasSuffix(singerFoldername, ".") {
			singerFoldername = strings.TrimRight(singerFoldername, ". ")
		}
		singerFoldername = strings.TrimSpace(singerFoldername)
		fmt.Println(singerFoldername)
	}
	singerFolder := filepath.Join(cfg.AlacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	if rs.atmos() {
		singerFolder = filepath.Join(cfg.AtmosSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	} else if rs.aac() || forceAAC {
		singerFolder = filepath.Join(cfg.AacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	}
	os.MkdirAll(singerFolder, os.ModePerm)
	album.SaveDir = singerFolder
	var Quality string
	if strings.Contains(cfg.AlbumFolderFormat, "Quality") {
		if rs.atmos() {
			Quality = fmt.Sprintf("%dKbps", cfg.AtmosMax-2000)
		} else if (rs.aac() || forceAAC) && (cfg.AacType == "" || cfg.AacType == "aac-lc") {
			Quality = "256Kbps"
		} else if len(meta.Data[0].Relationships.Tracks.Data) > 0 {
			manifest1, err := ampapi.GetSongResp(storefront, meta.Data[0].Relationships.Tracks.Data[0].ID, album.Language, token)
			if err != nil {
				fmt.Println("Failed to get manifest.\n", err)
			} else if len(manifest1.Data) > 0 {
				if manifest1.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls == "" {
					Quality = "256Kbps"
				} else {
					_, Quality, err = extractMedia(ctx, manifest1.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls, true)
					if err != nil {
						fmt.Println("Failed to extract quality from manifest.\n", err)
					}
				}
			}
		}
	}
	stringsToJoin := []string{}
	if meta.Data[0].Attributes.IsAppleDigitalMaster || meta.Data[0].Attributes.IsMasteredForItunes {
		if cfg.AppleMasterChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.AppleMasterChoice)
		}
	}
	if meta.Data[0].Attributes.ContentRating == "explicit" {
		if cfg.ExplicitChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.ExplicitChoice)
		}
	}
	if meta.Data[0].Attributes.ContentRating == "clean" {
		if cfg.CleanChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.CleanChoice)
		}
	}
	Tag_string := strings.Join(stringsToJoin, " ")
	// ReleaseDate can be empty or shorter than 4 chars; slicing [:4] blindly would
	// panic in this recover-less goroutine. Derive the year defensively.
	releaseDate := meta.Data[0].Attributes.ReleaseDate
	releaseYear := releaseDate
	if len(releaseDate) >= 4 {
		releaseYear = releaseDate[:4]
	}
	var albumFolderName string
	albumFolderName = strings.NewReplacer(
		"{ReleaseDate}", releaseDate,
		"{ReleaseYear}", releaseYear,
		"{ArtistName}", LimitString(meta.Data[0].Attributes.ArtistName),
		"{AlbumName}", LimitString(meta.Data[0].Attributes.Name),
		"{UPC}", meta.Data[0].Attributes.Upc,
		"{RecordLabel}", meta.Data[0].Attributes.RecordLabel,
		"{Copyright}", meta.Data[0].Attributes.Copyright,
		"{AlbumId}", albumId,
		"{Quality}", Quality,
		"{Codec}", Codec,
		"{Tag}", Tag_string,
	).Replace(cfg.AlbumFolderFormat)

	if strings.HasSuffix(albumFolderName, ".") {
		albumFolderName = strings.TrimRight(albumFolderName, ". ")
	}
	albumFolderName = strings.TrimSpace(albumFolderName)
	albumFolderPath := filepath.Join(singerFolder, forbiddenNames.ReplaceAllString(albumFolderName, "_"))
	os.MkdirAll(albumFolderPath, os.ModePerm)
	album.SaveName = albumFolderName
	fmt.Println(albumFolderName)
	if cfg.SaveArtistCover && len(meta.Data[0].Relationships.Artists.Data) > 0 {
		if meta.Data[0].Relationships.Artists.Data[0].Attributes.Artwork.Url != "" {
			_, err = writeCoverWithConfig(&cfg, singerFolder, "folder", meta.Data[0].Relationships.Artists.Data[0].Attributes.Artwork.Url)
			if err != nil {
				fmt.Println("Failed to write artist cover.")
			}
		}
	}
	covPath, err := writeCoverWithConfig(&cfg, albumFolderPath, "cover", meta.Data[0].Attributes.Artwork.URL)
	if err != nil {
		fmt.Println("Failed to write cover.")
	} else if covPath != "" {
		rs.retain(covPath)
	}
	if ripStateFrom(ctx).ripConfig().SaveAnimatedArtwork && meta.Data[0].Attributes.EditorialVideo.MotionDetailSquare.Video != "" {
		fmt.Println("Found Animation Artwork.")

		motionvideoUrlSquare, err := extractVideo(ctx, meta.Data[0].Attributes.EditorialVideo.MotionDetailSquare.Video)
		if err != nil {
			fmt.Println("no motion video square.\n", err)
		} else {
			squarePath := filepath.Join(albumFolderPath, "square_animated_artwork.mp4")
			exists, err := fileExists(squarePath)
			if err != nil {
				fmt.Println("Failed to check if animated artwork square exists.")
			}
			if exists {
				fmt.Println("Animated artwork square already exists locally.")
				ripStateFrom(ctx).addPath(squarePath)
			} else {
				fmt.Println("Animation Artwork Square Downloading...")
				cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", motionvideoUrlSquare, "-c", "copy", squarePath)
				if err := cmd.Run(); err != nil {
					fmt.Printf("animated artwork square dl err: %v\n", err)
				} else {
					fmt.Println("Animation Artwork Square Downloaded")
					ripStateFrom(ctx).addPath(squarePath)
				}
			}
		}

		if cfg.EmbyAnimatedArtwork {
			cmd3 := exec.CommandContext(ctx, "ffmpeg", "-i", filepath.Join(albumFolderPath, "square_animated_artwork.mp4"), "-vf", "scale=440:-1", "-r", "24", "-f", "gif", filepath.Join(albumFolderPath, "folder.jpg"))
			if err := cmd3.Run(); err != nil {
				fmt.Printf("animated artwork square to gif err: %v\n", err)
			}
		}

		motionvideoUrlTall, err := extractVideo(ctx, meta.Data[0].Attributes.EditorialVideo.MotionDetailTall.Video)
		if err != nil {
			fmt.Println("no motion video tall.\n", err)
		} else {
			tallPath := filepath.Join(albumFolderPath, "tall_animated_artwork.mp4")
			exists, err := fileExists(tallPath)
			if err != nil {
				fmt.Println("Failed to check if animated artwork tall exists.")
			}
			if exists {
				fmt.Println("Animated artwork tall already exists locally.")
				ripStateFrom(ctx).addPath(tallPath)
			} else {
				fmt.Println("Animation Artwork Tall Downloading...")
				cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", motionvideoUrlTall, "-c", "copy", tallPath)
				if err := cmd.Run(); err != nil {
					fmt.Printf("animated artwork tall dl err: %v\n", err)
				} else {
					fmt.Println("Animation Artwork Tall Downloaded")
					ripStateFrom(ctx).addPath(tallPath)
				}
			}
		}
	}
	for i := range album.Tracks {
		album.Tracks[i].CoverPath = covPath
		album.Tracks[i].SaveDir = albumFolderPath
		album.Tracks[i].Codec = Codec
	}
	trackTotal := len(meta.Data[0].Relationships.Tracks.Data)
	arr := make([]int, trackTotal)
	for i := 0; i < trackTotal; i++ {
		arr[i] = i + 1
	}

	if rs.song() {
		if urlArg_i == "" {
		} else {
			for i := range album.Tracks {
				if urlArg_i == album.Tracks[i].ID {
					runTrackAttemptWithRetry(&album.Tracks[i], token, ctx)
					return nil
				}
			}
			return ripAlbumSongFallback(album, urlArg_i, token, storefront, albumFolderPath, covPath, Codec, forceAAC, ctx)
		}
		return nil
	}
	var selected []int
	if !rs.selectMode() {
		selected = arr
	} else {
		selected = album.ShowSelect()
	}

	// Run track downloads in parallel, one goroutine per pool slot. The semaphore
	// (sem) limits concurrency to this rip's wrapper budget — the full pool for the
	// head (and for CLI / flag-off), a smaller k for a borrower — so we never hold
	// more wrapper clients than granted.
	concurrency := rs.wrapperBudget()
	if rs.hasTrackHandler() {
		concurrency = 1
	}
	// Record the full planned track count up front so the scheduler's head
	// remaining-tracks gate sees album-remaining, not the sem-capped in-flight count.
	// (Already-downloaded tracks skipped on resume keep this slightly conservative,
	// which only makes the head marginally more willing to lend — harmless.)
	rs.planTracks(len(selected))
	outcomes := make([]trackOutcome, len(album.Tracks))
	if rs.hasTrackHandler() {
		for i := range album.Tracks {
			i++
			if rs.isDone(albumId, i) || rs.shouldSkipTrack(album.Tracks[i-1].ID) {
				ctr.Inc(&ctr.Total)
				ctr.Inc(&ctr.Success)
				outcomes[i-1] = trackSucceeded
				rs.trackDone()
				continue
			}
			if !isInArray(selected, i) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			trackIdx := i - 1
			outcomes[trackIdx] = runTrackAttempt(&album.Tracks[trackIdx], token, ctx)
			if outcomes[trackIdx] == trackRetryableFailure && ctx.Err() == nil {
				logEdgeEvent("track_retry", map[string]any{
					"scope":    "album_stream",
					"track":    album.Tracks[trackIdx].Name,
					"track_id": album.Tracks[trackIdx].ID,
				})
				ctr.ReconcileErrorRetry()
				prepareTrackRetry(&album.Tracks[trackIdx], cfg)
				outcomes[trackIdx] = runTrackAttempt(&album.Tracks[trackIdx], token, ctx)
			}
			if outcomes[trackIdx] == trackSucceeded {
				rs.streamTrack(ctx, album.Tracks[trackIdx].SavePath)
			}
			rs.trackDone()
		}
		reconcileRelease(albumId, album.SaveName, album.Tracks, selected, outcomes, token, ctx, nil)
		rs.removeFlushedFiles([]string{covPath})
		_ = os.Remove(albumFolderPath)
		return nil
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range album.Tracks {
		i++
		if rs.isDone(albumId, i) || rs.shouldSkipTrack(album.Tracks[i-1].ID) {
			ctr.Inc(&ctr.Total)
			ctr.Inc(&ctr.Success)
			outcomes[i-1] = trackSucceeded
			rs.trackDone()
			continue
		}
		if !isInArray(selected, i) {
			continue
		}
		trackIdx := i - 1
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer rs.trackDone()
			defer func() { <-sem }()
			outcomes[idx] = runTrackAttempt(&album.Tracks[idx], token, ctx)
		}(trackIdx)
	}
	wg.Wait()
	reconcileRelease(albumId, album.SaveName, album.Tracks, selected, outcomes, token, ctx, sem)
	return nil

}
func ripPlaylist(playlistId string, token string, storefront string, forceAAC bool, ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rs := ripStateFrom(ctx)
	if rs != nil && forceAAC && !rs.Atmos {
		rs.AAC = true
	}
	ctr := rs.ctr()
	cfg := rs.ripConfig()
	playlist := task.NewPlaylist(storefront, playlistId)
	err := playlist.GetResp(token, cfg.Language)
	if err != nil {
		fmt.Printf("Failed to get playlist response: %v\n", err)
		return err
	}
	meta := playlist.Resp
	if len(meta.Data) == 0 {
		return errors.New("playlist response contained no data")
	}
	if debug_mode {
		fmt.Println(meta.Data[0].Attributes.ArtistName)
		fmt.Println(meta.Data[0].Attributes.Name)

		for trackNum, track := range meta.Data[0].Relationships.Tracks.Data {
			trackNum++
			fmt.Printf("\nTrack %d of %d:\n", trackNum, len(meta.Data[0].Relationships.Tracks.Data))
			fmt.Printf("%02d. %s\n", trackNum, track.Attributes.Name)

			manifest, err := ampapi.GetSongResp(storefront, track.ID, playlist.Language, token)
			if err != nil {
				fmt.Printf("Failed to get manifest for track %d: %v\n", trackNum, err)
				continue
			}

			var m3u8Url string
			if len(manifest.Data) > 0 && manifest.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls != "" {
				m3u8Url = manifest.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls
			}

			_, _, err = extractMedia(ctx, m3u8Url, true)
			if err != nil {
				fmt.Printf("Failed to extract quality info for track %d: %v\n", trackNum, err)
				continue
			}
		}
		return nil
	}
	var Codec string
	if rs.atmos() {
		Codec = "ATMOS"
	} else if rs.aac() || forceAAC {
		Codec = "AAC"
	} else {
		Codec = "ALAC"
	}
	playlist.Codec = Codec
	var singerFoldername string
	if cfg.ArtistFolderFormat != "" {
		singerFoldername = strings.NewReplacer(
			"{ArtistName}", "Apple Music",
			"{ArtistId}", "",
			"{UrlArtistName}", "Apple Music",
		).Replace(cfg.ArtistFolderFormat)
		if strings.HasSuffix(singerFoldername, ".") {
			singerFoldername = strings.TrimRight(singerFoldername, ". ")
		}
		singerFoldername = strings.TrimSpace(singerFoldername)
		fmt.Println(singerFoldername)
	}
	singerFolder := filepath.Join(cfg.AlacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	if rs.atmos() {
		singerFolder = filepath.Join(cfg.AtmosSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	} else if rs.aac() || forceAAC {
		singerFolder = filepath.Join(cfg.AacSaveFolder, forbiddenNames.ReplaceAllString(singerFoldername, "_"))
	}
	os.MkdirAll(singerFolder, os.ModePerm)
	playlist.SaveDir = singerFolder

	var Quality string
	if strings.Contains(cfg.PlaylistFolderFormat, "Quality") {
		if rs.atmos() {
			Quality = fmt.Sprintf("%dKbps", cfg.AtmosMax-2000)
		} else if (rs.aac() || forceAAC) && (cfg.AacType == "" || cfg.AacType == "aac-lc") {
			Quality = "256Kbps"
		} else if len(meta.Data[0].Relationships.Tracks.Data) > 0 {
			manifest1, err := ampapi.GetSongResp(storefront, meta.Data[0].Relationships.Tracks.Data[0].ID, playlist.Language, token)
			if err != nil {
				fmt.Println("Failed to get manifest.\n", err)
			} else if len(manifest1.Data) > 0 {
				if manifest1.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls == "" {
					Quality = "256Kbps"
				} else {
					_, Quality, err = extractMedia(ctx, manifest1.Data[0].Attributes.ExtendedAssetUrls.EnhancedHls, true)
					if err != nil {
						fmt.Println("Failed to extract quality from manifest.\n", err)
					}
				}
			}
		}
	}
	stringsToJoin := []string{}
	if meta.Data[0].Attributes.IsAppleDigitalMaster || meta.Data[0].Attributes.IsMasteredForItunes {
		if cfg.AppleMasterChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.AppleMasterChoice)
		}
	}
	if meta.Data[0].Attributes.ContentRating == "explicit" {
		if cfg.ExplicitChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.ExplicitChoice)
		}
	}
	if meta.Data[0].Attributes.ContentRating == "clean" {
		if cfg.CleanChoice != "" {
			stringsToJoin = append(stringsToJoin, cfg.CleanChoice)
		}
	}
	Tag_string := strings.Join(stringsToJoin, " ")
	playlistFolder := strings.NewReplacer(
		"{ArtistName}", "Apple Music",
		"{PlaylistName}", LimitString(meta.Data[0].Attributes.Name),
		"{PlaylistId}", playlistId,
		"{Quality}", Quality,
		"{Codec}", Codec,
		"{Tag}", Tag_string,
	).Replace(cfg.PlaylistFolderFormat)
	if strings.HasSuffix(playlistFolder, ".") {
		playlistFolder = strings.TrimRight(playlistFolder, ". ")
	}
	playlistFolder = strings.TrimSpace(playlistFolder)
	playlistFolderPath := filepath.Join(singerFolder, forbiddenNames.ReplaceAllString(playlistFolder, "_"))
	os.MkdirAll(playlistFolderPath, os.ModePerm)
	playlist.SaveName = playlistFolder
	fmt.Println(playlistFolder)
	covPath, err := writeCoverWithConfig(&cfg, playlistFolderPath, "cover", meta.Data[0].Attributes.Artwork.URL)
	if err != nil {
		fmt.Println("Failed to write cover.")
	} else if covPath != "" {
		rs.retain(covPath)
	}

	for i := range playlist.Tracks {
		playlist.Tracks[i].CoverPath = covPath
		playlist.Tracks[i].SaveDir = playlistFolderPath
		playlist.Tracks[i].Codec = Codec
	}

	if ripStateFrom(ctx).ripConfig().SaveAnimatedArtwork && meta.Data[0].Attributes.EditorialVideo.MotionDetailSquare.Video != "" {
		fmt.Println("Found Animation Artwork.")

		motionvideoUrlSquare, err := extractVideo(ctx, meta.Data[0].Attributes.EditorialVideo.MotionDetailSquare.Video)
		if err != nil {
			fmt.Println("no motion video square.\n", err)
		} else {
			squarePath := filepath.Join(playlistFolderPath, "square_animated_artwork.mp4")
			exists, err := fileExists(squarePath)
			if err != nil {
				fmt.Println("Failed to check if animated artwork square exists.")
			}
			if exists {
				fmt.Println("Animated artwork square already exists locally.")
				ripStateFrom(ctx).addPath(squarePath)
			} else {
				fmt.Println("Animation Artwork Square Downloading...")
				cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", motionvideoUrlSquare, "-c", "copy", squarePath)
				if err := cmd.Run(); err != nil {
					fmt.Printf("animated artwork square dl err: %v\n", err)
				} else {
					fmt.Println("Animation Artwork Square Downloaded")
					ripStateFrom(ctx).addPath(squarePath)
				}
			}
		}

		if cfg.EmbyAnimatedArtwork {
			cmd3 := exec.CommandContext(ctx, "ffmpeg", "-i", filepath.Join(playlistFolderPath, "square_animated_artwork.mp4"), "-vf", "scale=440:-1", "-r", "24", "-f", "gif", filepath.Join(playlistFolderPath, "folder.jpg"))
			if err := cmd3.Run(); err != nil {
				fmt.Printf("animated artwork square to gif err: %v\n", err)
			}
		}

		motionvideoUrlTall, err := extractVideo(ctx, meta.Data[0].Attributes.EditorialVideo.MotionDetailTall.Video)
		if err != nil {
			fmt.Println("no motion video tall.\n", err)
		} else {
			tallPath := filepath.Join(playlistFolderPath, "tall_animated_artwork.mp4")
			exists, err := fileExists(tallPath)
			if err != nil {
				fmt.Println("Failed to check if animated artwork tall exists.")
			}
			if exists {
				fmt.Println("Animated artwork tall already exists locally.")
				ripStateFrom(ctx).addPath(tallPath)
			} else {
				fmt.Println("Animation Artwork Tall Downloading...")
				cmd := exec.CommandContext(ctx, "ffmpeg", "-loglevel", "quiet", "-y", "-i", motionvideoUrlTall, "-c", "copy", tallPath)
				if err := cmd.Run(); err != nil {
					fmt.Printf("animated artwork tall dl err: %v\n", err)
				} else {
					fmt.Println("Animation Artwork Tall Downloaded")
					ripStateFrom(ctx).addPath(tallPath)
				}
			}
		}
	}
	trackTotal := len(meta.Data[0].Relationships.Tracks.Data)
	arr := make([]int, trackTotal)
	for i := 0; i < trackTotal; i++ {
		arr[i] = i + 1
	}
	var selected []int

	if !rs.selectMode() {
		selected = arr
	} else {
		selected = playlist.ShowSelect()
	}

	if rs.hasTrackHandler() {
		rs.planTracks(len(selected))
		for i := range playlist.Tracks {
			i++
			if rs.isDone(playlistId, i) || rs.shouldSkipTrack(playlist.Tracks[i-1].ID) {
				ctr.Inc(&ctr.Total)
				ctr.Inc(&ctr.Success)
				rs.trackDone()
				continue
			}
			if !isInArray(selected, i) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			trackIdx := i - 1
			outcome := runTrackAttempt(&playlist.Tracks[trackIdx], token, ctx)
			if outcome == trackRetryableFailure && ctx.Err() == nil {
				logEdgeEvent("track_retry", map[string]any{
					"scope":    "playlist_stream",
					"track":    playlist.Tracks[trackIdx].Name,
					"track_id": playlist.Tracks[trackIdx].ID,
				})
				ctr.ReconcileErrorRetry()
				prepareTrackRetry(&playlist.Tracks[trackIdx], cfg)
				outcome = runTrackAttempt(&playlist.Tracks[trackIdx], token, ctx)
			}
			if outcome == trackSucceeded {
				rs.streamTrack(ctx, playlist.Tracks[trackIdx].SavePath)
			}
			rs.trackDone()
		}
		reportReleaseGaps(playlistId, playlist.SaveName, playlist.Tracks, selected, ctx)
		rs.removeFlushedFiles([]string{covPath})
		_ = os.Remove(playlistFolderPath)
		return nil
	}
	concurrency := rs.wrapperBudget()
	// Record the full planned track count up front so the scheduler's head
	// remaining-tracks gate sees album-remaining, not the sem-capped in-flight count.
	// (Already-downloaded tracks skipped on resume keep this slightly conservative,
	// which only makes the head marginally more willing to lend — harmless.)
	rs.planTracks(len(selected))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range playlist.Tracks {
		i++
		if rs.isDone(playlistId, i) || rs.shouldSkipTrack(playlist.Tracks[i-1].ID) {
			ctr.Inc(&ctr.Total)
			ctr.Inc(&ctr.Success)
			rs.trackDone()
			continue
		}
		if !isInArray(selected, i) {
			continue
		}
		trackIdx := i - 1
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer rs.trackDone()
			defer func() { <-sem }()
			runTrackAttemptWithRetry(&playlist.Tracks[idx], token, ctx)
		}(trackIdx)
	}
	wg.Wait()
	reportReleaseGaps(playlistId, playlist.SaveName, playlist.Tracks, selected, ctx)
	return nil
}

func writeMP4Tags(track *task.Track, lrc string, cfg *structs.ConfigSet, rs *RipState) error {
	if cfg == nil {
		c := Config
		cfg = &c
	}
	// GenreNames is absent for many tracks (region-locked, pre-release); indexing [0]
	// unconditionally would panic and — since ripTrack runs in a recover-less goroutine
	// — crash the whole bot. Default to no genre instead.
	genre := ""
	if len(track.Resp.Attributes.GenreNames) > 0 {
		genre = track.Resp.Attributes.GenreNames[0]
	}
	t := &mp4tag.MP4Tags{
		Title:      track.Resp.Attributes.Name,
		TitleSort:  track.Resp.Attributes.Name,
		Artist:     track.Resp.Attributes.ArtistName,
		ArtistSort: track.Resp.Attributes.ArtistName,
		Custom: map[string]string{
			"PERFORMER":   track.Resp.Attributes.ArtistName,
			"RELEASETIME": track.Resp.Attributes.ReleaseDate,
			"ISRC":        track.Resp.Attributes.Isrc,
			"LABEL":       "",
			"UPC":         "",
		},
		Composer:     track.Resp.Attributes.ComposerName,
		ComposerSort: track.Resp.Attributes.ComposerName,
		CustomGenre:  genre,
		Lyrics:       lrc,
		TrackNumber:  int16(track.Resp.Attributes.TrackNumber),
		DiscNumber:   int16(track.Resp.Attributes.DiscNumber),
		Album:        track.Resp.Attributes.AlbumName,
		AlbumSort:    track.Resp.Attributes.AlbumName,
	}

	if track.PreType == "albums" {
		albumID, _ := strconv.ParseUint(track.PreID, 10, 64)
		t.ItunesAlbumID = int32(albumID)
	}

	if len(track.Resp.Relationships.Artists.Data) > 0 {
		artistID, _ := strconv.ParseUint(track.Resp.Relationships.Artists.Data[0].ID, 10, 64)
		t.ItunesArtistID = int32(artistID)
	}

	if (track.PreType == "playlists" || track.PreType == "stations") && !cfg.UseSongInfoForPlaylist {
		t.DiscNumber = 1
		t.DiscTotal = 1
		t.TrackNumber = int16(track.TaskNum)
		t.TrackTotal = int16(track.TaskTotal)
		t.Album = track.PlaylistData.Attributes.Name
		t.AlbumSort = track.PlaylistData.Attributes.Name
		t.AlbumArtist = track.PlaylistData.Attributes.ArtistName
		t.AlbumArtistSort = track.PlaylistData.Attributes.ArtistName
	} else if (track.PreType == "playlists" || track.PreType == "stations") && cfg.UseSongInfoForPlaylist {
		t.DiscTotal = int16(track.DiscTotal)
		t.TrackTotal = int16(track.AlbumData.Attributes.TrackCount)
		t.AlbumArtist = track.AlbumData.Attributes.ArtistName
		t.AlbumArtistSort = track.AlbumData.Attributes.ArtistName
		t.Custom["UPC"] = track.AlbumData.Attributes.Upc
		t.Custom["LABEL"] = track.AlbumData.Attributes.RecordLabel
		t.Date = track.AlbumData.Attributes.ReleaseDate
		t.Copyright = track.AlbumData.Attributes.Copyright
		t.Publisher = track.AlbumData.Attributes.RecordLabel
	} else {
		t.DiscTotal = int16(track.DiscTotal)
		t.TrackTotal = int16(track.AlbumData.Attributes.TrackCount)
		t.AlbumArtist = track.AlbumData.Attributes.ArtistName
		t.AlbumArtistSort = track.AlbumData.Attributes.ArtistName
		t.Custom["UPC"] = track.AlbumData.Attributes.Upc
		t.Date = track.AlbumData.Attributes.ReleaseDate
		t.Copyright = track.AlbumData.Attributes.Copyright
		t.Publisher = track.AlbumData.Attributes.RecordLabel
	}

	switch track.Resp.Attributes.ContentRating {
	case "explicit":
		t.ItunesAdvisory = mp4tag.ItunesAdvisoryExplicit
	case "clean":
		t.ItunesAdvisory = mp4tag.ItunesAdvisoryClean
	default:
		t.ItunesAdvisory = mp4tag.ItunesAdvisoryNone
	}

	if track.CoverPath != "" && cfg.EmbedCover {
		if coverData, err := rs.readCoverCached(track.CoverPath); err == nil {
			t.Pictures = []*mp4tag.MP4Picture{
				{Data: coverData},
			}
			fmt.Printf("[cover] Embedded cover art in M4A: %s\n", filepath.Base(track.SavePath))
		}
	}

	mp4, err := mp4tag.Open(track.SavePath)
	if err != nil {
		return err
	}
	defer mp4.Close()
	err = mp4.Write(t, []string{})
	if err != nil {
		return err
	}
	return nil
}

func main() {
	err := loadConfig()
	if err != nil {
		fmt.Printf("load Config failed: %v", err)
		return
	}
	token, err := ampapi.GetToken()
	if err != nil {
		if Config.AuthorizationToken != "" && Config.AuthorizationToken != "your-authorization-token" {
			token = strings.ReplaceAll(Config.AuthorizationToken, "Bearer ", "")
		} else {
			fmt.Println("Failed to get token.")
			return
		}
	}
	var search_type string
	var bot_mode bool
	var dl_flac bool
	var dl_atmos, dl_aac, dl_select, dl_song, dl_noCache bool
	pflag.StringVar(&search_type, "search", "", "Search for 'album', 'song', or 'artist'. Provide query after flags.")
	pflag.BoolVar(&bot_mode, "bot", false, "Run Telegram bot mode")
	pflag.BoolVar(&dl_atmos, "atmos", false, "Enable atmos download mode")
	pflag.BoolVar(&dl_aac, "aac", false, "Enable adm-aac download mode")
	pflag.BoolVar(&dl_flac, "flac", false, "Convert downloaded tracks to FLAC")
	pflag.BoolVar(&dl_select, "select", false, "Enable selective download")
	pflag.BoolVar(&dl_song, "song", false, "Enable single song download mode")
	pflag.BoolVar(&dl_noCache, "no-cache", false, "Force re-rip: delete any existing file and download fresh")
	pflag.BoolVar(&artist_select, "all-album", false, "Download all artist albums")
	pflag.BoolVar(&debug_mode, "debug", false, "Enable debug mode to show audio quality information")
	alac_max := pflag.Int("alac-max", Config.AlacMax, "Specify the max quality for download alac")
	atmos_max := pflag.Int("atmos-max", Config.AtmosMax, "Specify the max quality for download atmos")
	aac_type := pflag.String("aac-type", Config.AacType, "Select AAC type, aac aac-binaural aac-downmix")
	mv_audio_type := pflag.String("mv-audio-type", Config.MVAudioType, "Select MV audio type, atmos ac3 aac")
	mv_max := pflag.Int("mv-max", Config.MVMax, "Specify the max quality for download MV (-1 for best/uncapped)")

	pflag.Usage = func() {
		bin := filepath.Base(os.Args[0])
		fmt.Fprintf(os.Stderr, "Usage: %s [options] [url1 url2 ...]\n", bin)
		fmt.Fprintf(os.Stderr, "Search Usage: %s --search [album|song|artist] [query]\n", bin)
		fmt.Println("\nOptions:")
		pflag.PrintDefaults()
	}

	pflag.Parse()
	Config.AlacMax = *alac_max
	Config.AtmosMax = *atmos_max
	Config.AacType = *aac_type
	Config.MVAudioType = *mv_audio_type
	Config.MVMax = *mv_max
	if dl_flac {
		Config.ConvertAfterDownload = true
		Config.ConvertFormat = "flac"
		Config.ConvertKeepOriginal = false
		Config.ConvertSkipLossyToLossless = false
	}
	if bot_mode {
		closeLogs := setupPersistentLogs()
		defer closeLogs()
	}

	var initErr error
	wmClient, initErr = wmclient.NewClient(Config.WrapperManagerURL, Config.TemariLibraryPath)
	if initErr != nil {
		log.Fatalf("Failed to initialize wrapper-manager/Temari: %v", initErr)
	}
	defer wmClient.Close()
	readyCtx, readyCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer readyCancel()
	for {
		status, statusErr := wmClient.Status(readyCtx)
		if statusErr == nil && status.Ready && status.ClientCount > 0 {
			setWrapperCapacity(status.ClientCount)
			if Config.Storefront == "" {
				if region := firstValidRegion(status.Regions); region != "" {
					Config.Storefront = region
				} else {
					Config.Storefront = "in"
				}
			}
			fmt.Printf("wrapper-manager ready: %d account(s), regions=%v, default storefront=%s\n", status.ClientCount, status.Regions, Config.Storefront)
			break
		}
		if readyCtx.Err() != nil {
			if statusErr != nil {
				log.Fatalf("wrapper-manager did not become ready: %v", statusErr)
			}
			log.Fatal("wrapper-manager is ready but has no logged-in Apple accounts")
		}
		time.Sleep(2 * time.Second)
	}

	if bot_mode {
		runTelegramBot(token)
		return
	}

	args := pflag.Args()
	cliRS := newRipState()
	cliRS.Atmos = dl_atmos
	cliRS.AAC = dl_aac
	cliRS.Select = dl_select
	cliRS.Song = dl_song
	cliRS.NoCache = dl_noCache
	if dl_flac {
		cliRS.ConvertAfterDownload = true
		cliRS.ConvertFormat = "flac"
		cliRS.ConvertKeepOriginal = false
		cliRS.ConvertSkipLossyToLossless = false
	}

	if search_type != "" {
		if len(args) == 0 {
			fmt.Println("Error: --search flag requires a query.")
			pflag.Usage()
			return
		}
		selectedUrl, err := handleSearch(search_type, args, token, cliRS)
		if err != nil {
			fmt.Printf("\nSearch process failed: %v\n", err)
			return
		}
		if selectedUrl == "" {
			fmt.Println("\nExiting.")
			return
		}
		os.Args = []string{selectedUrl}
	} else {
		if len(args) == 0 {
			fmt.Println("No URLs provided. Please provide at least one URL.")
			pflag.Usage()
			return
		}
		for i := range args {
			args[i] = resolveAppleMusicURL(args[i])
		}
		os.Args = args
	}

	cliCtr := cliRS.ctr()
	cliCtx := withRipState(context.Background(), cliRS)
	type cliTarget struct {
		url        string
		artistName string
		artistID   string
	}
	var targets []cliTarget
	for _, raw := range os.Args {
		resolved := resolveAppleMusicURL(raw)
		if strings.Contains(resolved, "/artist/") {
			urlArtistName, urlArtistID, err := getUrlArtistName(resolved, token)
			if err != nil {
				fmt.Printf("Failed to get artistname for %s: %v\n", resolved, err)
				cliCtr.Error++
				continue
			}
			albumArgs, err := checkArtist(resolved, token, "albums")
			if err != nil {
				fmt.Printf("Failed to get artist albums for %s: %v\n", resolved, err)
				cliCtr.Error++
			} else {
				for _, u := range albumArgs {
					targets = append(targets, cliTarget{url: u, artistName: urlArtistName, artistID: urlArtistID})
				}
			}
			mvArgs, err := checkArtist(resolved, token, "music-videos")
			if err != nil {
				fmt.Printf("Failed to get artist music-videos for %s: %v\n", resolved, err)
			} else {
				for _, u := range mvArgs {
					targets = append(targets, cliTarget{url: u, artistName: urlArtistName, artistID: urlArtistID})
				}
			}
			continue
		}
		targets = append(targets, cliTarget{url: resolved})
	}

	albumTotal := len(targets)
	for albumNum, target := range targets {
		fmt.Printf("Queue %d of %d: ", albumNum+1, albumTotal)
		var storefront, albumId string
		urlRaw := resolveAppleMusicURL(target.url)

		if strings.Contains(urlRaw, "/music-video/") {
			fmt.Println("Music Video")
			if debug_mode {
				continue
			}
			cliCtr.Total++
			mvSaveDir := strings.NewReplacer(
				"{ArtistName}", LimitString(target.artistName),
				"{UrlArtistName}", LimitString(target.artistName),
				"{ArtistId}", target.artistID,
			).Replace(Config.ArtistFolderFormat)
			mvSaveDir = strings.TrimSpace(mvSaveDir)
			if mvSaveDir != "" {
				mvSaveDir = filepath.Join(Config.AlacSaveFolder, forbiddenNames.ReplaceAllString(mvSaveDir, "_"))
			} else {
				mvSaveDir = Config.AlacSaveFolder
			}
			storefront, albumId = checkUrlMv(urlRaw)
			err := mvDownloaderWithRetry(cliCtx, albumId, mvSaveDir, token, storefront, nil, nil)
			if err != nil {
				fmt.Println("\u26A0 Failed to dl MV:", err)
				cliCtr.Error++
				continue
			}
			cliCtr.Success++
			continue
		}
		if strings.Contains(urlRaw, "/song/") {
			fmt.Printf("Song->")
			storefront, songId := checkUrlSong(urlRaw)
			if storefront == "" || songId == "" {
				fmt.Println("Invalid song URL format.")
				cliCtr.Error++
				continue
			}
			err := ripSong(songId, token, storefront, false, cliCtx)
			if err != nil {
				fmt.Println("Failed to rip song:", err)
				cliCtr.Error++
			}
			continue
		}
		parse, err := url.Parse(urlRaw)
		if err != nil {
			fmt.Printf("Invalid URL %s: %v\n", urlRaw, err)
			cliCtr.Error++
			continue
		}
		var urlArg_i = parse.Query().Get("i")

		if strings.Contains(urlRaw, "/album/") {
			fmt.Println("Album")
			storefront, albumId = checkUrl(urlRaw)
			err := ripAlbum(albumId, token, storefront, urlArg_i, false, cliCtx)
			if err != nil {
				fmt.Println("Failed to rip album:", err)
				cliCtr.Error++
			}
		} else if strings.Contains(urlRaw, "/playlist/") {
			fmt.Println("Playlist")
			storefront, albumId = checkUrlPlaylist(urlRaw)
			err := ripPlaylist(albumId, token, storefront, false, cliCtx)
			if err != nil {
				fmt.Println("Failed to rip playlist:", err)
				cliCtr.Error++
			}
		} else if strings.Contains(urlRaw, "/station/") {
			fmt.Printf("Station")
			storefront, albumId = checkUrlStation(urlRaw)
			err := ripStation(albumId, token, storefront, cliCtx)
			if err != nil {
				fmt.Println("Failed to rip station:", err)
				cliCtr.Error++
			}
		} else {
			fmt.Println("Invalid type")
			cliCtr.Error++
		}
	}
	fmt.Printf("=======  [\u2714 ] Completed: %d/%d  |  [\u26A0 ] Warnings: %d  |  [\u2716 ] Errors: %d  =======\n", cliCtr.Success, cliCtr.Total, cliCtr.Unavailable+cliCtr.NotSong, cliCtr.Error)
	if cliCtr.Error > 0 {
		wmClient.Close()
		os.Exit(1)
	}
}

func isRetryableMVErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "not found or unavailable") ||
		strings.Contains(s, "media-user-token may be wrong or expired") ||
		strings.Contains(s, "no suitable video stream") ||
		strings.Contains(s, "no suitable audio stream") ||
		strings.Contains(s, "#ext-x-discontinuity") ||
		(strings.Contains(s, "exceeds") && strings.Contains(s, "mib")) {
		return false
	}
	return true
}

func mvDownloaderWithRetry(ctx context.Context, adamID string, saveDir string, token string, storefront string, track *task.Track, progress apputils.ProgressFunc) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := mvDownloader(ctx, adamID, saveDir, token, storefront, track, progress)
	if err == nil || ctx.Err() != nil || !isRetryableMVErr(err) {
		return err
	}
	fmt.Printf("MV download failed (%v); retrying once.\n", err)
	logEdgeEvent("mv_retry", map[string]any{
		"adam_id": adamID,
		"err":     err,
	})
	return mvDownloader(ctx, adamID, saveDir, token, storefront, track, progress)
}

func mvDownloader(ctx context.Context, adamID string, saveDir string, token string, storefront string, track *task.Track, progress apputils.ProgressFunc) error {
	cfg := ripStateFrom(ctx).ripConfig()
	MVInfo, err := ampapi.GetMusicVideoResp(storefront, adamID, cfg.Language, token)
	if err != nil {
		fmt.Println("\u26A0 Failed to get MV manifest:", err)
		// Returning nil here previously reported a hard failure as a successful rip,
		// delivering nothing. Surface the error so the user sees it failed.
		return fmt.Errorf("failed to get music video info: %w", err)
	}
	if MVInfo == nil || len(MVInfo.Data) == 0 {
		return fmt.Errorf("music video %s not found or unavailable", adamID)
	}

	if strings.HasSuffix(saveDir, ".") {
		saveDir = strings.TrimRight(saveDir, ". ")
	}
	saveDir = strings.TrimSpace(saveDir)

	vidPath := filepath.Join(saveDir, fmt.Sprintf("%s_vid.mp4", adamID))
	audPath := filepath.Join(saveDir, fmt.Sprintf("%s_aud.mp4", adamID))
	// Register cleanup of the intermediate video/audio files up front so they are
	// removed even when a download/decrypt step fails partway (previously the defers
	// sat after each ExtMvData call and were skipped on its error path, leaking temps).
	defer os.Remove(vidPath)
	defer os.Remove(audPath)
	mvSaveName := fmt.Sprintf("%s (%s)", MVInfo.Data[0].Attributes.Name, adamID)
	if track != nil {
		mvSaveName = fmt.Sprintf("%02d. %s", track.TaskNum, MVInfo.Data[0].Attributes.Name)
	}

	mvOutPath := filepath.Join(saveDir, fmt.Sprintf("%s.mp4", forbiddenNames.ReplaceAllString(mvSaveName, "_")))

	fmt.Println(MVInfo.Data[0].Attributes.Name)

	// Register the muxed MV with the rip state so the Telegram delivery layer can find
	// it the same way it finds audio tracks. Used by both the cached and freshly-ripped
	// paths so a cached file is still delivered/uploaded. Harmless for the CLI path.
	registerMV := func() {
		if track != nil {
			track.SavePath = mvOutPath
		}
		rs := ripStateFrom(ctx)
		rs.addPath(mvOutPath)
		mvMeta := AudioMeta{
			TrackID:        strings.TrimSpace(adamID),
			Title:          strings.TrimSpace(MVInfo.Data[0].Attributes.Name),
			Performer:      strings.TrimSpace(MVInfo.Data[0].Attributes.ArtistName),
			DurationMillis: int64(MVInfo.Data[0].Attributes.DurationInMillis),
			AlbumName:      strings.TrimSpace(MVInfo.Data[0].Attributes.AlbumName),
			ReleaseDate:    strings.TrimSpace(MVInfo.Data[0].Attributes.ReleaseDate),
			ContentRating:  strings.TrimSpace(MVInfo.Data[0].Attributes.ContentRating),
			Codec:          "MV",
		}
		if mvMeta.Title != "" || mvMeta.Performer != "" {
			rs.putMeta(mvOutPath, mvMeta)
		}
	}

	exists, _ := fileExists(mvOutPath)
	if ripStateFrom(ctx).noCache() && exists {
		fmt.Println("--no-cache: removing existing MV to re-rip fresh.")
		_ = os.Remove(mvOutPath)
		exists = false
	}
	if exists {
		if probe, perr := probeMediaStreamsAndDuration(ctx, mvOutPath); perr != nil || !probe.HasVideo || !probe.HasAudio {
			if !isInUse(mvOutPath) {
				fmt.Println("Cached MV is missing required streams or unreadable; re-ripping fresh.")
				logEdgeEvent("mv_probe_corrupt_cache", map[string]any{
					"adam_id":   adamID,
					"has_video": probe.HasVideo,
					"has_audio": probe.HasAudio,
					"err":       perr,
				})
				_ = os.Remove(mvOutPath)
				exists = false
			}
		}
	}
	if exists {
		fmt.Println("MV already cached locally — skipping download, will upload.")
		if progress != nil {
			progress("Cached, preparing upload", 0, 0)
		}
		registerMV()
		return nil
	}

	// Music videos are Widevine-encrypted (PSSH keys), not FairPlay (skd://).
	// wrapper-manager only decrypts FairPlay, so MV uses the bundled Widevine CDM
	// (runv3) + mp4decrypt path instead of the Temari audio path.
	mvm3u8url, _, _, wvpErr := runv3.GetWebplaybackWithContext(ctx, adamID, token, mediaUserToken(), true)
	if wvpErr != nil {
		return fmt.Errorf("MV webplayback failed: %w (check media-user-token / ./do-token.sh if unauthorized)", wvpErr)
	}
	if mvm3u8url == "" {
		return errors.New("media-user-token may be wrong or expired (refresh it with ./do-token.sh on the VPS)")
	}

	os.MkdirAll(saveDir, os.ModePerm)
	videom3u8url, err := extractVideo(ctx, mvm3u8url)
	if err != nil {
		return fmt.Errorf("extract video manifest: %w", err)
	}
	videoPlan, err := runv3.RunMV(ctx, adamID, videom3u8url, token, mediaUserToken(), "", nil)
	if err != nil {
		return fmt.Errorf("video key retrieval failed: %w", err)
	}
	if err := runv3.ExtMvPlan(ctx, videoPlan, vidPath, runv3.ProgressFunc(progress)); err != nil {
		return fmt.Errorf("video track download failed: %w", err)
	}
	audiom3u8url, err := extractMvAudio(ctx, mvm3u8url, cfg.MVAudioType)
	if err != nil {
		return fmt.Errorf("extract audio manifest: %w", err)
	}
	audioPlan, err := runv3.RunMV(ctx, adamID, audiom3u8url, token, mediaUserToken(), "", nil)
	if err != nil {
		return fmt.Errorf("audio key retrieval failed: %w", err)
	}
	if err := runv3.ExtMvPlan(ctx, audioPlan, audPath, runv3.ProgressFunc(progress)); err != nil {
		return fmt.Errorf("audio track download failed: %w", err)
	}

	mvGenre := ""
	if len(MVInfo.Data[0].Attributes.GenreNames) > 0 {
		mvGenre = MVInfo.Data[0].Attributes.GenreNames[0]
	}
	tags := []string{
		"tool=",
		fmt.Sprintf("artist=%s", MVInfo.Data[0].Attributes.ArtistName),
		fmt.Sprintf("title=%s", MVInfo.Data[0].Attributes.Name),
		fmt.Sprintf("genre=%s", mvGenre),
		fmt.Sprintf("created=%s", MVInfo.Data[0].Attributes.ReleaseDate),
		fmt.Sprintf("ISRC=%s", MVInfo.Data[0].Attributes.Isrc),
	}

	switch MVInfo.Data[0].Attributes.ContentRating {
	case "explicit":
		tags = append(tags, "rating=1")
	case "clean":
		tags = append(tags, "rating=2")
	default:
		tags = append(tags, "rating=0")
	}

	if track != nil {
		if track.PreType == "playlists" && !cfg.UseSongInfoForPlaylist {
			tags = append(tags, "disk=1/1")
			tags = append(tags, fmt.Sprintf("album=%s", track.PlaylistData.Attributes.Name))
			tags = append(tags, fmt.Sprintf("track=%d", track.TaskNum))
			tags = append(tags, fmt.Sprintf("tracknum=%d/%d", track.TaskNum, track.TaskTotal))
			tags = append(tags, fmt.Sprintf("album_artist=%s", track.PlaylistData.Attributes.ArtistName))
			tags = append(tags, fmt.Sprintf("performer=%s", track.Resp.Attributes.ArtistName))
		} else if track.PreType == "playlists" && cfg.UseSongInfoForPlaylist {
			tags = append(tags, fmt.Sprintf("album=%s", track.AlbumData.Attributes.Name))
			tags = append(tags, fmt.Sprintf("disk=%d/%d", track.Resp.Attributes.DiscNumber, track.DiscTotal))
			tags = append(tags, fmt.Sprintf("track=%d", track.Resp.Attributes.TrackNumber))
			tags = append(tags, fmt.Sprintf("tracknum=%d/%d", track.Resp.Attributes.TrackNumber, track.AlbumData.Attributes.TrackCount))
			tags = append(tags, fmt.Sprintf("album_artist=%s", track.AlbumData.Attributes.ArtistName))
			tags = append(tags, fmt.Sprintf("performer=%s", track.Resp.Attributes.ArtistName))
			tags = append(tags, fmt.Sprintf("copyright=%s", track.AlbumData.Attributes.Copyright))
			tags = append(tags, fmt.Sprintf("UPC=%s", track.AlbumData.Attributes.Upc))
		} else {
			tags = append(tags, fmt.Sprintf("album=%s", track.AlbumData.Attributes.Name))
			tags = append(tags, fmt.Sprintf("disk=%d/%d", track.Resp.Attributes.DiscNumber, track.DiscTotal))
			tags = append(tags, fmt.Sprintf("track=%d", track.Resp.Attributes.TrackNumber))
			tags = append(tags, fmt.Sprintf("tracknum=%d/%d", track.Resp.Attributes.TrackNumber, track.AlbumData.Attributes.TrackCount))
			tags = append(tags, fmt.Sprintf("album_artist=%s", track.AlbumData.Attributes.ArtistName))
			tags = append(tags, fmt.Sprintf("performer=%s", track.Resp.Attributes.ArtistName))
			tags = append(tags, fmt.Sprintf("copyright=%s", track.AlbumData.Attributes.Copyright))
			tags = append(tags, fmt.Sprintf("UPC=%s", track.AlbumData.Attributes.Upc))
		}
	} else {
		tags = append(tags, fmt.Sprintf("album=%s", MVInfo.Data[0].Attributes.AlbumName))
		tags = append(tags, fmt.Sprintf("disk=%d", MVInfo.Data[0].Attributes.DiscNumber))
		tags = append(tags, fmt.Sprintf("track=%d", MVInfo.Data[0].Attributes.TrackNumber))
		tags = append(tags, fmt.Sprintf("tracknum=%d", MVInfo.Data[0].Attributes.TrackNumber))
		tags = append(tags, fmt.Sprintf("performer=%s", MVInfo.Data[0].Attributes.ArtistName))
	}

	var covPath string
	if cfg.EmbedCover {
		thumbURL := MVInfo.Data[0].Attributes.Artwork.URL
		baseThumbName := forbiddenNames.ReplaceAllString(mvSaveName, "_") + "_thumbnail"
		covPath, err = writeCoverWithConfig(&cfg, saveDir, baseThumbName, thumbURL)
		if err != nil {
			fmt.Println("Failed to save MV thumbnail:", err)
		} else {
			tags = append(tags, fmt.Sprintf("cover=%s", covPath))
		}
	}
	defer os.Remove(covPath)

	tagsString := joinMP4BoxTags(tags)
	if progress != nil {
		progress("Remuxing", 0, 0)
	}
	muxCmd := exec.CommandContext(ctx, "MP4Box", "-itags", tagsString, "-quiet", "-add", vidPath, "-add", audPath, "-keep-utc", "-new", mvOutPath)
	fmt.Printf("MV Remuxing...")
	if err := muxCmd.Run(); err != nil {
		_ = os.Remove(mvOutPath)
		fmt.Printf("MV mux failed: %v\n", err)
		logEdgeEvent("mv_mux_failed", map[string]any{
			"adam_id": adamID,
			"name":    MVInfo.Data[0].Attributes.Name,
			"err":     err,
		})
		return err
	}
	expectedMVDurSec := float64(MVInfo.Data[0].Attributes.DurationInMillis) / 1000.0
	if err := verifyMuxedMV(ctx, mvOutPath, expectedMVDurSec); err != nil {
		_ = os.Remove(mvOutPath)
		fmt.Printf("MV verification failed: %v\n", err)
		logEdgeEvent("mv_verify_failed", map[string]any{
			"adam_id":          adamID,
			"name":             MVInfo.Data[0].Attributes.Name,
			"expected_dur_sec": expectedMVDurSec,
			"err":              err,
		})
		return err
	}
	fmt.Printf("\rMV Remuxed.   \n")

	// Register the muxed MV so the Telegram delivery layer can find it (same as the
	// cached path above).
	registerMV()
	return nil
}

func joinMP4BoxTags(tags []string) string {
	escaped := make([]string, len(tags))
	for i, tag := range tags {
		// MP4Box -itags splits tags on ':' — escape backslashes and colons inside values.
		s := strings.ReplaceAll(tag, `\`, `\\`)
		escaped[i] = strings.ReplaceAll(s, `:`, `\:`)
	}
	return strings.Join(escaped, ":")
}

func extractMvAudio(ctx context.Context, c, mvAudioType string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	MediaUrl, err := url.Parse(c)
	if err != nil {
		return "", err
	}

	resp, err := httpGetWithTimeout(ctx, c)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", ampapi.StatusError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}

	audioString := string(body)
	from, listType, err := m3u8.DecodeFrom(strings.NewReader(audioString), true)
	if err != nil || listType != m3u8.MASTER {
		return "", errors.New("m3u8 not of media type")
	}

	audio := from.(*m3u8.MasterPlaylist)

	re := extractAudioGroupRe

	type AudioStream struct {
		URL     string
		Rank    int
		Score   int
		GroupID string
	}
	var audioStreams []AudioStream
	seenGroups := make(map[string]bool)

	for _, variant := range audio.Variants {
		for _, audiov := range variant.Alternatives {
			if audiov.URI == "" {
				continue
			}
			seenGroups[audiov.GroupId] = true
			score := mvAudioScore(audiov.GroupId, mvAudioType)
			if score < 0 {
				continue
			}
			// The "_gr<N>_" rank is only a tie-breaker; not every playlist carries it.
			rank := 0
			if matches := re.FindStringSubmatch(audiov.URI); len(matches) == 2 {
				fmt.Sscanf(matches[1], "%d", &rank)
			}
			streamUrl, err := MediaUrl.Parse(audiov.URI)
			if err != nil {
				continue
			}
			audioStreams = append(audioStreams, AudioStream{
				URL:     streamUrl.String(),
				Rank:    rank,
				Score:   score,
				GroupID: audiov.GroupId,
			})
		}
	}

	if len(audioStreams) == 0 {
		groups := make([]string, 0, len(seenGroups))
		for g := range seenGroups {
			groups = append(groups, g)
		}
		sort.Strings(groups)
		return "", fmt.Errorf("no suitable audio stream found (playlist offers: %s)", strings.Join(groups, ", "))
	}

	sort.Slice(audioStreams, func(i, j int) bool {
		if audioStreams[i].Score != audioStreams[j].Score {
			return audioStreams[i].Score > audioStreams[j].Score
		}
		return audioStreams[i].Rank > audioStreams[j].Rank
	})
	fmt.Println("Audio: " + audioStreams[0].GroupID)
	return audioStreams[0].URL, nil
}

// mvAudioScore ranks a music-video audio group (higher is better, -1 = excluded by
// the mv-audio-type setting). Ported from upstream zhaarey/apple-music-downloader,
// which accepts every stereo/HE-AAC bitrate instead of only audio-stereo-256 — a
// video offering only e.g. audio-HE-stereo-64 used to be reported as having no audio.
func mvAudioScore(groupID, preferredType string) int {
	switch {
	case groupID == "audio-atmos":
		if preferredType == "ac3" || preferredType == "aac" {
			return -1
		}
		return 10000
	case groupID == "audio-ac3":
		if preferredType == "aac" {
			return -1
		}
		if preferredType == "ac3" {
			return 10000
		}
		return 9000
	case strings.HasPrefix(groupID, "audio-stereo-"):
		return 8000 + mvAudioBitrate(groupID, "audio-stereo-")
	case strings.HasPrefix(groupID, "audio-HE-stereo-"):
		return 7000 + mvAudioBitrate(groupID, "audio-HE-stereo-")
	case strings.HasPrefix(groupID, "audio-HE2-stereo-"):
		return 6000 + mvAudioBitrate(groupID, "audio-HE2-stereo-")
	default:
		return -1
	}
}

func mvAudioBitrate(groupID, prefix string) int {
	bitrate, err := strconv.Atoi(strings.TrimPrefix(groupID, prefix))
	if err != nil {
		return 0
	}
	return bitrate
}

func formatAvailability(available bool, quality string) string {
	if !available {
		return "Not Available"
	}
	return quality
}

var errNoMatchingCodec = errors.New("no codec found")

func parseVariantBitrate(audio string) (int, bool) {
	split := strings.Split(audio, "-")
	if len(split) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(split[len(split)-1])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func formatAtmosQuality(audio string, bandwidth uint32) string {
	if raw, ok := parseVariantBitrate(audio); ok {
		if raw >= 2000 && raw < 3000 {
			return fmt.Sprintf("%d Kbps", raw-2000)
		}
		return fmt.Sprintf("%d Kbps", raw)
	}
	if bandwidth > 0 {
		return fmt.Sprintf("%d Kbps", bandwidth/1000)
	}
	return ""
}

func formatVariantQuality(variant *m3u8.Variant) string {
	if variant == nil {
		return ""
	}
	codec := strings.ToLower(variant.Codecs)
	switch {
	case strings.Contains(codec, "ec-3") || strings.Contains(codec, "ac-3"):
		return formatAtmosQuality(variant.Audio, variant.Bandwidth)
	case strings.Contains(codec, "alac"):
		if sr, bd, ok := parseAudioGroupSpec(variant.Audio); ok {
			return fmt.Sprintf("%dB-%.1fkHz", bd, float64(sr)/1000.0)
		}
	case strings.Contains(codec, "mp4a.40.2"):
		split := strings.Split(variant.Audio, "-")
		if len(split) >= 3 {
			return fmt.Sprintf("%s Kbps", split[2])
		}
		if variant.Bandwidth > 0 {
			return fmt.Sprintf("%d Kbps", variant.Bandwidth/1000)
		}
	}
	return ""
}

func extractMedia(ctx context.Context, b string, more_mode bool) (string, string, error) {
	rs := ripStateFrom(ctx)
	cfg := rs.ripConfig()
	masterUrl, err := url.Parse(b)
	if err != nil {
		return "", "", err
	}
	resp, err := httpGetWithTimeout(ctx, b)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", ampapi.StatusError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", "", err
	}
	masterString := string(body)
	from, listType, err := m3u8.DecodeFrom(strings.NewReader(masterString), true)
	if err != nil || listType != m3u8.MASTER {
		return "", "", errors.New("m3u8 not of master type")
	}
	master := from.(*m3u8.MasterPlaylist)
	var streamUrl *url.URL
	sort.Slice(master.Variants, func(i, j int) bool {
		return master.Variants[i].AverageBandwidth > master.Variants[j].AverageBandwidth
	})
	if debug_mode && more_mode {
		fmt.Println("\nDebug: All Available Variants:")
		var data [][]string
		for _, variant := range master.Variants {
			data = append(data, []string{variant.Codecs, variant.Audio, fmt.Sprint(variant.Bandwidth)})
		}
		table := tablewriter.NewWriter(os.Stdout)
		table.SetHeader([]string{"Codec", "Audio", "Bandwidth"})
		table.SetAutoMergeCells(true)
		table.SetRowLine(true)
		table.AppendBulk(data)
		table.Render()

		var hasAAC, hasLossless, hasHiRes, hasAtmos, hasDolbyAudio bool
		var aacQuality, losslessQuality, hiResQuality, atmosQuality, dolbyAudioQuality string

		for _, variant := range master.Variants {
			if variant.Codecs == "mp4a.40.2" { // AAC
				hasAAC = true
				split := strings.Split(variant.Audio, "-")
				if len(split) >= 3 {
					bitrate, _ := strconv.Atoi(split[2])
					currentBitrate := 0
					if aacQuality != "" {
						current := strings.Split(aacQuality, " | ")[2]
						current = strings.Split(current, " ")[0]
						currentBitrate, _ = strconv.Atoi(current)
					}
					if bitrate > currentBitrate {
						aacQuality = fmt.Sprintf("AAC | 2 Channel | %d Kbps", bitrate)
					}
				}
			} else if variant.Codecs == "ec-3" && strings.Contains(variant.Audio, "atmos") { // Dolby Atmos
				hasAtmos = true
				split := strings.Split(variant.Audio, "-")
				if len(split) > 0 {
					bitrateStr := split[len(split)-1]
					if len(bitrateStr) == 4 && bitrateStr[0] == '2' {
						bitrateStr = bitrateStr[1:]
					}
					bitrate, _ := strconv.Atoi(bitrateStr)
					currentBitrate := 0
					if atmosQuality != "" {
						current := strings.Split(strings.Split(atmosQuality, " | ")[2], " ")[0]
						currentBitrate, _ = strconv.Atoi(current)
					}
					if bitrate > currentBitrate {
						atmosQuality = fmt.Sprintf("E-AC-3 | 16 Channel | %d Kbps", bitrate)
					}
				}
			} else if variant.Codecs == "alac" { // ALAC (Lossless or Hi-Res)
				split := strings.Split(variant.Audio, "-")
				if len(split) >= 3 {
					bitDepth := split[len(split)-1]
					sampleRate := split[len(split)-2]
					sampleRateInt, _ := strconv.Atoi(sampleRate)
					if sampleRateInt > 48000 { // Hi-Res
						hasHiRes = true
						hiResQuality = fmt.Sprintf("ALAC | 2 Channel | %s-bit/%d kHz", bitDepth, sampleRateInt/1000)
					} else { // Standard Lossless
						hasLossless = true
						losslessQuality = fmt.Sprintf("ALAC | 2 Channel | %s-bit/%d kHz", bitDepth, sampleRateInt/1000)
					}
				}
			} else if variant.Codecs == "ac-3" { // Dolby Audio
				hasDolbyAudio = true
				split := strings.Split(variant.Audio, "-")
				if len(split) > 0 {
					bitrate, _ := strconv.Atoi(split[len(split)-1])
					dolbyAudioQuality = fmt.Sprintf("AC-3 |  16 Channel | %d Kbps", bitrate)
				}
			}
		}

		fmt.Println("Available Audio Formats:")
		fmt.Println("------------------------")
		fmt.Printf("AAC             : %s\n", formatAvailability(hasAAC, aacQuality))
		fmt.Printf("Lossless        : %s\n", formatAvailability(hasLossless, losslessQuality))
		fmt.Printf("Hi-Res Lossless : %s\n", formatAvailability(hasHiRes, hiResQuality))
		fmt.Printf("Dolby Atmos     : %s\n", formatAvailability(hasAtmos, atmosQuality))
		fmt.Printf("Dolby Audio     : %s\n", formatAvailability(hasDolbyAudio, dolbyAudioQuality))
		fmt.Println("------------------------")

		return "", "", nil
	}
	var Quality string
	// If Ask mode pinned an exact HLS variant Audio group ID, pick it first.
	if target := rs.targetAudio(); target != "" {
		for _, variant := range master.Variants {
			if variant != nil && variant.Audio == target {
				streamUrlTemp, err := masterUrl.Parse(variant.URI)
				if err != nil {
					return "", "", err
				}
				return streamUrlTemp.String(), formatVariantQuality(variant), nil
			}
		}
		fmt.Printf("Requested variant %q not found in manifest (%d variants); falling back to codec policy.\n", target, len(master.Variants))
	}
	if rs.atmos() {
		// Two-pass selection: ALWAYS prefer E-AC-3 (Dolby Atmos) over AC-3 (Dolby Audio),
		// and prefer "atmos"-tagged ec-3 within cfg.AtmosMax before relaxed ec-3 matches.
		var bestEc3URL, bestUnlabeledEc3URL, bestAc3URL *url.URL
		var bestEc3Q, bestUnlabeledEc3Q, bestAc3Q string
		var bestEc3Audio, bestUnlabeledEc3Audio, bestAc3Audio string
		for _, variant := range master.Variants {
			if variant == nil {
				continue
			}
			codec := strings.ToLower(variant.Codecs)
			if strings.Contains(codec, "ec-3") {
				audioLower := strings.ToLower(variant.Audio)
				isAtmosTagged := strings.Contains(audioLower, "atmos")
				if br, ok := parseVariantBitrate(variant.Audio); ok && cfg.AtmosMax > 0 && br > cfg.AtmosMax {
					continue
				}
				streamUrlTemp, err := masterUrl.Parse(variant.URI)
				if err != nil {
					continue
				}
				q := formatAtmosQuality(variant.Audio, variant.Bandwidth)
				if isAtmosTagged && bestEc3URL == nil {
					bestEc3URL, bestEc3Q, bestEc3Audio = streamUrlTemp, q, variant.Audio
				} else if !isAtmosTagged && bestUnlabeledEc3URL == nil {
					bestUnlabeledEc3URL, bestUnlabeledEc3Q, bestUnlabeledEc3Audio = streamUrlTemp, q, variant.Audio
				}
			} else if strings.Contains(codec, "ac-3") && bestAc3URL == nil {
				streamUrlTemp, err := masterUrl.Parse(variant.URI)
				if err != nil {
					continue
				}
				bestAc3URL = streamUrlTemp
				bestAc3Q = formatAtmosQuality(variant.Audio, variant.Bandwidth)
				bestAc3Audio = variant.Audio
			}
		}
		switch {
		case bestEc3URL != nil:
			if !debug_mode && !more_mode {
				fmt.Printf("%s\n", bestEc3Audio)
			}
			return bestEc3URL.String(), bestEc3Q, nil
		case bestUnlabeledEc3URL != nil:
			if !debug_mode && !more_mode {
				fmt.Printf("%s\n", bestUnlabeledEc3Audio)
			}
			return bestUnlabeledEc3URL.String(), bestUnlabeledEc3Q, nil
		case bestAc3URL != nil:
			if !debug_mode && !more_mode {
				fmt.Printf("%s (AC-3 fallback)\n", bestAc3Audio)
			}
			return bestAc3URL.String(), bestAc3Q, nil
		default:
			return "", "", errNoMatchingCodec
		}
	}
	var alacFallbackURL, alacLowestURL *url.URL
	var alacFallbackQuality, alacFallbackBitDepth, alacFallbackSampleRate string
	var alacLowestQuality, alacLowestBitDepth string
	var alacLowestRate, alacLowestBits int
	for _, variant := range master.Variants {
		if rs.aac() {
			if variant.Codecs == "mp4a.40.2" {
				if debug_mode && !more_mode {
					fmt.Printf("Debug: Found AAC variant - %s (Bitrate: %d)\n", variant.Audio, variant.Bandwidth)
				}
				replaced := extractMediaAACRe.ReplaceAllString(variant.Audio, "aac")
				if replaced == cfg.AacType {
					if !debug_mode && !more_mode {
						fmt.Printf("%s\n", variant.Audio)
					}
					streamUrlTemp, err := masterUrl.Parse(variant.URI)
					if err != nil {
						return "", "", err
					}
					streamUrl = streamUrlTemp
					split := strings.Split(variant.Audio, "-")
					if len(split) >= 3 {
						Quality = fmt.Sprintf("%s Kbps", split[2])
					}
					break
				}
			}
		} else {
			if variant.Codecs == "alac" {
				length_int, bitDepth, ok := parseAudioGroupSpec(variant.Audio)
				if !ok {
					continue
				}
				bitDepthStr := strconv.Itoa(bitDepth)
				sampleRateStr := strconv.Itoa(length_int)
				streamUrlTemp, err := masterUrl.Parse(variant.URI)
				if err != nil {
					continue
				}
				KHZ := float64(length_int) / 1000.0
				qualityStr := fmt.Sprintf("%sB-%.1fkHz", bitDepthStr, KHZ)
				if alacLowestURL == nil || length_int < alacLowestRate || (length_int == alacLowestRate && bitDepth < alacLowestBits) {
					alacLowestURL = streamUrlTemp
					alacLowestQuality = qualityStr
					alacLowestBitDepth = bitDepthStr
					alacLowestRate = length_int
					alacLowestBits = bitDepth
				}
				if length_int <= cfg.AlacMax {
					if cfg.AlacMaxBitDepth > 0 && bitDepth > cfg.AlacMaxBitDepth {
						if alacFallbackURL == nil {
							alacFallbackURL = streamUrlTemp
							alacFallbackQuality = qualityStr
							alacFallbackBitDepth = bitDepthStr
							alacFallbackSampleRate = sampleRateStr
						}
						continue
					}
					if !debug_mode && !more_mode {
						fmt.Printf("%s-bit / %s Hz\n", bitDepthStr, sampleRateStr)
					}
					streamUrl = streamUrlTemp
					Quality = qualityStr
					break
				}
			}
		}
	}
	if streamUrl == nil && alacFallbackURL != nil {
		if !debug_mode && !more_mode {
			fmt.Printf("%s-bit / %s Hz\n", alacFallbackBitDepth, alacFallbackSampleRate)
		}
		streamUrl = alacFallbackURL
		Quality = alacFallbackQuality
	}
	// If Red Book (or a tight AlacMax) found no stream <= cap, pick the lowest
	// available ALAC variant so ripTrack's ffmpeg resampler can convert it cleanly.
	if streamUrl == nil && !rs.aac() && alacLowestURL != nil {
		if !debug_mode && !more_mode {
			fmt.Printf("%s-bit / %d Hz (will resample)\n", alacLowestBitDepth, alacLowestRate)
		}
		streamUrl = alacLowestURL
		Quality = alacLowestQuality
	}
	if streamUrl == nil {
		return "", "", errNoMatchingCodec
	}
	return streamUrl.String(), Quality, nil
}
// mvVariantHeight extracts the vertical resolution of an HLS video variant from
// its URI (matching extractVideoDimRe) or, as a fallback, its RESOLUTION tag.
func mvVariantHeight(variant *m3u8.Variant, re *regexp.Regexp) (int, bool) {
	if matches := re.FindStringSubmatch(variant.URI); len(matches) == 3 {
		var h int
		if _, err := fmt.Sscanf(matches[2], "%d", &h); err == nil && h > 0 {
			return h, true
		}
	}
	var w, h int
	if _, err := fmt.Sscanf(variant.Resolution, "%dx%d", &w, &h); err == nil && h > 0 {
		return h, true
	}
	return 0, false
}

func extractVideo(ctx context.Context, c string) (string, error) {
	MediaUrl, err := url.Parse(c)
	if err != nil {
		return "", err
	}

	resp, err := httpGetWithTimeout(ctx, c)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", ampapi.StatusError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	videoString := string(body)

	from, listType, err := m3u8.DecodeFrom(strings.NewReader(videoString), true)
	if err != nil || listType != m3u8.MASTER {
		return "", errors.New("m3u8 not of media type")
	}

	video := from.(*m3u8.MasterPlaylist)

	re := extractVideoDimRe

	var streamUrl *url.URL
	sort.Slice(video.Variants, func(i, j int) bool {
		return video.Variants[i].AverageBandwidth > video.Variants[j].AverageBandwidth
	})

	maxHeight := ripStateFrom(ctx).ripConfig().MVMax

	for _, variant := range video.Variants {
		h, ok := mvVariantHeight(variant, re)
		if !ok {
			continue
		}
		if maxHeight > 0 && h > maxHeight {
			continue
		}
		streamUrl, err = MediaUrl.Parse(variant.URI)
		if err != nil {
			return "", err
		}
		fmt.Println("Video: " + variant.Resolution + "-" + variant.VideoRange)
		break
	}

	if streamUrl == nil {
		return "", errors.New("no suitable video stream found")
	}

	return streamUrl.String(), nil
}

// mvStreamTopRung reads a music video's real HLS master playlist and returns its
// highest video rung (by pixel height) and dynamic range. /check uses it instead of
// the catalog flags, which say "HD" even for legacy videos whose stream tops out at
// 360p. Needs a working media-user-token (webplayback is account-gated).
func mvStreamTopRung(mvID, token string) (width, height int, videoRange string, err error) {
	masterURL, _, _, _ := runv3.GetWebplayback(mvID, token, mediaUserToken(), true)
	if masterURL == "" {
		return 0, 0, "", errors.New("no webplayback manifest (media-user-token missing or expired)")
	}
	resp, err := mvHTTPClient.Get(masterURL)
	if err != nil {
		return 0, 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, "", ampapi.StatusError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return 0, 0, "", err
	}
	from, listType, err := m3u8.DecodeFrom(strings.NewReader(string(body)), true)
	if err != nil || listType != m3u8.MASTER {
		return 0, 0, "", errors.New("m3u8 not of media type")
	}
	for _, variant := range from.(*m3u8.MasterPlaylist).Variants {
		var w, h int
		if _, scanErr := fmt.Sscanf(variant.Resolution, "%dx%d", &w, &h); scanErr != nil {
			continue
		}
		if h > height {
			width, height, videoRange = w, h, variant.VideoRange
		}
	}
	if height == 0 {
		return 0, 0, "", errors.New("no video variants in playlist")
	}
	return width, height, videoRange, nil
}

func ripSong(songId string, token string, storefront string, forceAAC bool, ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := ripStateFrom(ctx).ripConfig()
	// Get song info to find album ID
	manifest, err := ampapi.GetSongResp(storefront, songId, cfg.Language, token)
	if err != nil {
		fmt.Printf("Failed to get song response: %v\n", err)
		return err
	}
	if manifest == nil || len(manifest.Data) == 0 {
		return fmt.Errorf("empty song response for %s", songId)
	}

	songData := manifest.Data[0]
	if len(songData.Relationships.Albums.Data) == 0 {
		return fmt.Errorf("song %s has no album relationship", songId)
	}
	albumId := songData.Relationships.Albums.Data[0].ID

	// Use album approach but only download the specific song
	rs := ripStateFrom(ctx)
	if rs == nil {
		rs = newRipState()
		ctx = withRipState(ctx, rs)
	}
	rs.Song = true
	err = ripAlbum(albumId, token, storefront, songId, forceAAC, ctx)
	if err != nil {
		fmt.Println("Failed to rip song:", err)
		return err
	}

	return nil
}

func songRespDataToTrackRespData(song ampapi.SongRespData) (ampapi.TrackRespData, error) {
	var track ampapi.TrackRespData
	data, err := json.Marshal(song)
	if err != nil {
		return track, err
	}
	if err := json.Unmarshal(data, &track); err != nil {
		return track, err
	}
	if track.ID == "" {
		track.ID = song.ID
	}
	if track.Type == "" {
		track.Type = "songs"
	}
	return track, nil
}

func songBelongsToAlbum(song ampapi.SongRespData, albumID string) bool {
	if albumID == "" || len(song.Relationships.Albums.Data) == 0 {
		return true
	}
	for _, album := range song.Relationships.Albums.Data {
		if album.ID == albumID {
			return true
		}
	}
	return false
}

func buildAlbumTrackFromSongData(song ampapi.SongRespData, album *task.Album, albumFolderPath string, coverPath string, codec string) (*task.Track, error) {
	if album == nil || len(album.Resp.Data) == 0 {
		return nil, errors.New("album metadata is empty")
	}
	if song.ID == "" {
		return nil, errors.New("song id is empty")
	}
	if !songBelongsToAlbum(song, album.ID) {
		return nil, fmt.Errorf("song %s does not belong to album %s", song.ID, album.ID)
	}
	trackResp, err := songRespDataToTrackRespData(song)
	if err != nil {
		return nil, err
	}
	discTotal := song.Attributes.DiscNumber
	for _, track := range album.Resp.Data[0].Relationships.Tracks.Data {
		if track.Attributes.DiscNumber > discTotal {
			discTotal = track.Attributes.DiscNumber
		}
	}
	if discTotal <= 0 {
		discTotal = 1
	}
	taskNum := song.Attributes.TrackNumber
	if taskNum <= 0 {
		taskNum = 1
	}
	taskTotal := album.Resp.Data[0].Attributes.TrackCount
	if taskTotal <= 0 {
		taskTotal = len(album.Resp.Data[0].Relationships.Tracks.Data)
	}
	if taskTotal <= 0 {
		taskTotal = 1
	}
	trackType := song.Type
	if trackType == "" {
		trackType = "songs"
	}
	return &task.Track{
		ID:         song.ID,
		Type:       trackType,
		Name:       song.Attributes.Name,
		Language:   album.Language,
		Storefront: album.Storefront,
		SaveDir:    albumFolderPath,
		Codec:      codec,
		TaskNum:    taskNum,
		TaskTotal:  taskTotal,
		M3u8:       song.Attributes.ExtendedAssetUrls.EnhancedHls,
		WebM3u8:    song.Attributes.ExtendedAssetUrls.EnhancedHls,
		CoverPath:  coverPath,
		Resp:       trackResp,
		PreType:    "albums",
		PreID:      album.ID,
		DiscTotal:  discTotal,
		AlbumData:  album.Resp.Data[0],
	}, nil
}

func ripAlbumSongFallback(album *task.Album, songID string, token string, storefront string, albumFolderPath string, coverPath string, codec string, forceAAC bool, ctx context.Context) error {
	manifest, err := ampapi.GetSongResp(storefront, songID, album.Language, token)
	if err != nil {
		recordDownloadFailure(ctx, "song %s: failed to fetch direct song metadata: %v", songID, err)
		return err
	}
	if manifest == nil || len(manifest.Data) == 0 {
		err := fmt.Errorf("empty song response for %s", songID)
		recordDownloadFailure(ctx, "song %s: %v", songID, err)
		return err
	}
	track, err := buildAlbumTrackFromSongData(manifest.Data[0], album, albumFolderPath, coverPath, codec)
	if err != nil {
		recordDownloadFailure(ctx, "song %s: failed to build direct download metadata: %v", songID, err)
		return err
	}
	fmt.Println("Song was not found in album track list, downloading by song metadata.")
	runTrackAttemptWithRetry(track, token, ctx)
	return nil
}
