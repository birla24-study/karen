package wmclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/grafov/m3u8"
	"github.com/itouakirai/mp4ff/mp4"
)

type ProgressFunc func(phase string, done, total int64)

const prefetchKey = "skd://itunes.apple.com/P000000000/s1/e1"

// fairPlayKeyScheme is the URI scheme of Apple's FairPlay Streaming key. Some
// releases ship a multi-DRM media playlist whose segments carry several
// #EXT-X-KEY tags — FairPlay (skd://) plus Widevine/PlayReady, whose URI is a
// data:;base64,… blob the wrapper-manager cannot license.
const fairPlayKeyScheme = "skd://"

// ErrNoFairPlayKey means the media playlist is encrypted but exposes no FairPlay
// (skd://) key — only schemes (Widevine/PlayReady) the FairPlay-only wrapper can't
// decrypt. Callers treat it as a clean, NON-retryable per-track failure: it must
// never reach the wrapper (a non-FairPlay key crashes the wrapper process).
var ErrNoFairPlayKey = errors.New("playlist has no FairPlay (skd://) key; unsupported encryption")

// keepFairPlayKeysOnly strips every #EXT-X-KEY line whose URI is not a FairPlay
// (skd://) key. The grafov/m3u8 parser keeps only ONE key per segment (the last
// #EXT-X-KEY seen), so on a multi-DRM playlist where FairPlay is not listed last we
// would otherwise hand the wrapper a Widevine data:;base64, key → "Invalid CKC" →
// the wrapper process crashes, browning out the shared pool for every concurrent
// rip. Filtering on the raw text BEFORE parsing guarantees the skd:// key survives.
// Returns ErrNoFairPlayKey when the playlist has (non-NONE) key tags but none are
// FairPlay.
func keepFairPlayKeysOnly(playlist []byte) ([]byte, error) {
	lines := strings.Split(string(playlist), "\n")
	out := make([]string, 0, len(lines))
	var sawDRMKey, sawFairPlayKey bool
	for _, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "#EXT-X-KEY") {
			if strings.Contains(ln, "METHOD=NONE") {
				out = append(out, ln) // explicit "unencrypted from here" marker — keep
				continue
			}
			sawDRMKey = true
			if strings.Contains(ln, fairPlayKeyScheme) {
				sawFairPlayKey = true
				out = append(out, ln)
			}
			// Drop non-FairPlay key tags (Widevine/PlayReady data:;base64,…).
			continue
		}
		out = append(out, ln)
	}
	if sawDRMKey && !sawFairPlayKey {
		return nil, ErrNoFairPlayKey
	}
	return []byte(strings.Join(out, "\n")), nil
}

var segmentHTTPClient = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	},
}

func downloadBytes(ctx context.Context, url string) ([]byte, error) {
	return downloadBytesWithRetry(ctx, url, false, 0, 0)
}

func downloadBytesRange(ctx context.Context, url string, offset, limit int64) ([]byte, error) {
	return downloadBytesWithRetry(ctx, url, limit > 0, offset, limit)
}

// validateContentRange verifies an HTTP 206 Content-Range header matches the
// requested byte range [offset, offset+limit).
func validateContentRange(header string, offset, limit int64) error {
	if offset < 0 || limit <= 0 || offset > math.MaxInt64-limit {
		return fmt.Errorf("invalid requested range offset=%d limit=%d", offset, limit)
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return errors.New("missing Content-Range header on HTTP 206 response")
	}
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bytes") {
		return fmt.Errorf("unexpected Content-Range header %q", header)
	}
	rangeAndTotal := strings.SplitN(parts[1], "/", 2)
	if len(rangeAndTotal) != 2 {
		return fmt.Errorf("malformed Content-Range header %q", header)
	}
	bounds := strings.SplitN(rangeAndTotal[0], "-", 2)
	if len(bounds) != 2 {
		return fmt.Errorf("malformed Content-Range bounds %q", header)
	}
	start, err := strconv.ParseInt(bounds[0], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Content-Range start in %q: %w", header, err)
	}
	end, err := strconv.ParseInt(bounds[1], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Content-Range end in %q: %w", header, err)
	}
	wantEnd := offset + limit - 1
	if start != offset || end != wantEnd {
		return fmt.Errorf("Content-Range mismatch: got bytes %d-%d, want %d-%d", start, end, offset, wantEnd)
	}
	if rangeAndTotal[1] != "*" {
		total, err := strconv.ParseInt(rangeAndTotal[1], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid Content-Range total in %q: %w", header, err)
		}
		if total <= end {
			return fmt.Errorf("Content-Range total %d <= end %d in %q", total, end, header)
		}
	}
	return nil
}

func downloadBytesWithRetry(ctx context.Context, rawURL string, useRange bool, offset, limit int64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if useRange && (offset < 0 || limit <= 0 || offset > math.MaxInt64-limit) {
		return nil, fmt.Errorf("invalid byte range [%d, +%d) for %s", offset, limit, rawURL)
	}
	const maxAttempts = 3
	var lastErr error
	maxBodyBytes := int64(32 << 20)
	if useRange {
		// Allow larger bodies when a CDN ignores Range and returns HTTP 200 for a
		// full-track byte-range asset (e.g., Hi-Res ALAC >32 MiB).
		maxBodyBytes = 256 << 20
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		if err != nil {
			return nil, err
		}
		if attempt > 1 {
			// Force a fresh connection on retry so a stalled CDN socket is not reused.
			req.Close = true
		}
		if useRange {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+limit-1))
		}
		resp, err := segmentHTTPClient.Do(req)
		var retryAfter time.Duration
		if err != nil {
			lastErr = err
		} else {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if int64(len(body)) > maxBodyBytes {
				return nil, fmt.Errorf("response exceeds %d MiB limit: %s", maxBodyBytes>>20, rawURL)
			} else if resp.StatusCode == http.StatusOK || (useRange && resp.StatusCode == http.StatusPartialContent) {
				if useRange {
					if resp.StatusCode == http.StatusOK {
						// Server ignored Range and returned the full resource — slice the requested range.
						if offset+limit > int64(len(body)) {
							return nil, fmt.Errorf("range [%d,%d) out of bounds for HTTP 200 body of %d bytes: %s", offset, offset+limit, len(body), rawURL)
						}
						if resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength {
							lastErr = fmt.Errorf("incomplete HTTP 200 response: got %d bytes, want %d: %s", len(body), resp.ContentLength, rawURL)
						} else {
							return body[offset : offset+limit], nil
						}
					} else if crErr := validateContentRange(resp.Header.Get("Content-Range"), offset, limit); crErr != nil {
						lastErr = fmt.Errorf("%w: %s", crErr, rawURL)
					} else if int64(len(body)) != limit {
						lastErr = fmt.Errorf("short range response: got %d bytes, want %d: %s", len(body), limit, rawURL)
					} else {
						return body, nil
					}
				} else if resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength {
					lastErr = fmt.Errorf("incomplete HTTP 200 response: got %d bytes, want %d: %s", len(body), resp.ContentLength, rawURL)
				} else {
					return body, nil
				}
			} else {
				lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, rawURL)
				// Only retry 429 and 5xx; 4xx (except 429) is permanent.
				if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					return nil, lastErr
				}
				if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
					if secs, convErr := strconv.Atoi(ra); convErr == nil && secs > 0 {
						retryAfter = time.Duration(secs) * time.Second
						if retryAfter > 30*time.Second {
							retryAfter = 30 * time.Second
						}
					}
				}
			}
		}
		if attempt < maxAttempts {
			backoff := time.Duration(attempt) * time.Second
			if retryAfter > backoff {
				backoff = retryAfter
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	return nil, lastErr
}

func parseMediaPlaylist(r io.Reader) ([]*m3u8.MediaSegment, error) {
	playlist, listType, err := m3u8.DecodeFrom(r, true)
	if err != nil {
		return nil, err
	}
	if listType != m3u8.MEDIA {
		return nil, errors.New("not a media playlist")
	}
	return playlist.(*m3u8.MediaPlaylist).Segments, nil
}

func resolveSegmentKeyURIs(segments []*m3u8.MediaSegment) []string {
	keyURIs := make([]string, len(segments))
	currentKey := prefetchKey
	for i, seg := range segments {
		if seg == nil {
			continue
		}
		if seg.Key != nil {
			if strings.EqualFold(seg.Key.Method, "NONE") {
				currentKey = ""
			} else if seg.Key.URI != "" {
				currentKey = seg.Key.URI
			}
		}
		keyURIs[i] = currentKey
	}
	return keyURIs
}

// resolveSegmentByteRanges fixes missing @offset values in #EXT-X-BYTERANGE tags.
// grafov/m3u8 v0.11.1 resets Offset to 0 whenever @offset is omitted, violating
// RFC 8216 §4.3.2.2 (which requires continuing immediately after the previous
// sub-range for the same resource URI).
func resolveSegmentByteRanges(mediaBytes []byte, mediaParsed *url.URL, segments []*m3u8.MediaSegment) {
	prevEnd := make(map[string]int64)
	var pendingRange, hasExplicitOffset bool
	var pendingLimit, pendingOffset int64
	segIdx := 0

	for _, rawLine := range strings.Split(string(mediaBytes), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			params := strings.SplitN(line[len("#EXT-X-BYTERANGE:"):], "@", 2)
			limit, err := strconv.ParseInt(strings.TrimSpace(params[0]), 10, 64)
			if err != nil || limit <= 0 {
				pendingRange = false
				hasExplicitOffset = false
				continue
			}
			pendingRange = true
			pendingLimit = limit
			hasExplicitOffset = false
			pendingOffset = 0
			if len(params) > 1 {
				if off, offErr := strconv.ParseInt(strings.TrimSpace(params[1]), 10, 64); offErr == nil && off >= 0 {
					pendingOffset = off
					hasExplicitOffset = true
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if segIdx >= len(segments) {
			break
		}
		seg := segments[segIdx]
		segIdx++
		if pendingRange && seg != nil {
			resolvedURI := line
			if mediaParsed != nil {
				if parsed, err := url.Parse(line); err == nil {
					resolvedURI = mediaParsed.ResolveReference(parsed).String()
				}
			}
			seg.Limit = pendingLimit
			if hasExplicitOffset {
				seg.Offset = pendingOffset
			} else {
				seg.Offset = prevEnd[resolvedURI]
			}
			prevEnd[resolvedURI] = seg.Offset + seg.Limit
		}
		pendingRange = false
		hasExplicitOffset = false
	}
}

// checkPlaylistMapAndDiscontinuity rejects mid-stream discontinuities and init
// segment changes that would otherwise be silently stitched under segment 0's moov.
func checkPlaylistMapAndDiscontinuity(mediaBytes []byte, mediaParsed *url.URL, segments []*m3u8.MediaSegment) error {
	for _, rawLine := range strings.Split(string(mediaBytes), "\n") {
		if strings.TrimSpace(rawLine) == "#EXT-X-DISCONTINUITY" {
			return errors.New("playlist contains #EXT-X-DISCONTINUITY; refusing to stitch across discontinuity")
		}
	}
	if len(segments) == 0 || segments[0] == nil || segments[0].Map == nil || segments[0].Map.URI == "" {
		return nil
	}
	resolveMapURI := func(raw string) (string, error) {
		p, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		if mediaParsed == nil {
			return p.String(), nil
		}
		return mediaParsed.ResolveReference(p).String(), nil
	}
	baseURI, err := resolveMapURI(segments[0].Map.URI)
	if err != nil {
		return fmt.Errorf("parse segment 0 init URI: %w", err)
	}
	baseOffset := segments[0].Map.Offset
	baseLimit := segments[0].Map.Limit
	for i := 1; i < len(segments); i++ {
		seg := segments[i]
		if seg == nil || seg.Map == nil || seg.Map.URI == "" {
			continue
		}
		uri, err := resolveMapURI(seg.Map.URI)
		if err != nil {
			return fmt.Errorf("parse segment %d init URI: %w", i, err)
		}
		if uri != baseURI || seg.Map.Offset != baseOffset || seg.Map.Limit != baseLimit {
			return fmt.Errorf(
				"segment %d changes EXT-X-MAP from %s (%d@%d) to %s (%d@%d)",
				i, baseURI, baseLimit, baseOffset, uri, seg.Map.Limit, seg.Map.Offset,
			)
		}
	}
	return nil
}

// parseInitSegment decodes an fMP4 initialization segment until EOF, tolerating
// benign container boxes (free/skip/styp/sidx/pdin) while requiring exactly one
// ftyp (or styp) and one moov containing at least one track.
func parseInitSegment(initData []byte) (*mp4.InitSegment, error) {
	if len(initData) == 0 {
		return nil, errors.New("empty init segment")
	}
	initReader := bytes.NewReader(initData)
	initSeg := mp4.NewMP4Init()
	var offset uint64
	var sawFtyp, sawMoov bool
	for {
		box, err := mp4.DecodeBox(offset, initReader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode init box at offset %d: %w", offset, err)
		}
		boxSize := box.Size()
		if boxSize == 0 {
			return nil, fmt.Errorf("init box %q at offset %d has zero size", box.Type(), offset)
		}
		bt := box.Type()
		switch bt {
		case "ftyp":
			if sawFtyp {
				return nil, errors.New("duplicate ftyp box in init segment")
			}
			sawFtyp = true
			initSeg.AddChild(box)
		case "moov":
			if sawMoov {
				return nil, errors.New("duplicate moov box in init segment")
			}
			sawMoov = true
			initSeg.AddChild(box)
		case "styp":
			sawFtyp = true
			// Drop styp in output init segment; ftyp/moov are canonical.
		case "free", "skip", "sidx", "pdin":
			// Tolerate benign metadata/padding boxes between/after ftyp and moov.
		default:
			return nil, fmt.Errorf("unexpected init box type %q at offset %d", bt, offset)
		}
		offset += boxSize
	}
	if !sawFtyp {
		return nil, errors.New("init segment missing ftyp box")
	}
	if !sawMoov || initSeg.Moov == nil {
		return nil, errors.New("init segment missing moov box")
	}
	if len(initSeg.Moov.Traks) == 0 {
		return nil, errors.New("init segment moov has no tracks")
	}
	return initSeg, nil
}

// validateFragmentForTrack checks box invariants and bounds-checks every sample
// byte range against mdat before calling mp4ff's GetFullSamples (which slices
// mdat.Data without bounds checks and falls back to the first traf if trex==nil).
func validateFragmentForTrack(frag *mp4.Fragment, trex *mp4.TrexBox, trackID uint32, segIdx, fragIdx int) error {
	if frag == nil || frag.Moof == nil || frag.Mdat == nil {
		return fmt.Errorf("segment %d (frag %d): incomplete fragment (missing moof/mdat)", segIdx, fragIdx)
	}
	if trex == nil && len(frag.Moof.Trafs) > 1 {
		return fmt.Errorf("segment %d (frag %d): missing trex for track %d in multi-track fragment", segIdx, fragIdx, trackID)
	}
	var traf *mp4.TrafBox
	for _, candidate := range frag.Moof.Trafs {
		if candidate.Tfhd == nil {
			return fmt.Errorf("segment %d (frag %d): traf missing tfhd", segIdx, fragIdx)
		}
		if candidate.Tfhd.TrackID == trackID {
			traf = candidate
			break
		}
	}
	if traf == nil {
		return nil
	}
	tfhd := traf.Tfhd
	var defaultSampleSize uint32
	if tfhd.HasDefaultSampleSize() {
		defaultSampleSize = tfhd.DefaultSampleSize
	} else if trex != nil {
		defaultSampleSize = trex.DefaultSampleSize
	}
	mdatLen := uint64(len(frag.Mdat.Data))
	mdatPayloadStart := frag.Mdat.PayloadAbsoluteOffset()
	moofStartPos := frag.Moof.StartPos
	for ti, trun := range traf.Truns {
		count := trun.SampleCount()
		if int(count) != len(trun.Samples) {
			return fmt.Errorf("segment %d (frag %d) track %d trun %d: sample count mismatch (%d != %d)", segIdx, fragIdx, trackID, ti, count, len(trun.Samples))
		}
		baseOffset := moofStartPos
		if tfhd.HasBaseDataOffset() {
			baseOffset = tfhd.BaseDataOffset
		} else if tfhd.DefaultBaseIfMoof() {
			baseOffset = moofStartPos
		}
		if trun.HasDataOffset() {
			signedBase := int64(baseOffset) + int64(trun.DataOffset)
			if signedBase < 0 {
				return fmt.Errorf("segment %d (frag %d) track %d trun %d: negative data offset %d", segIdx, fragIdx, trackID, ti, signedBase)
			}
			baseOffset = uint64(signedBase)
		}
		var offsetInMdat uint64
		if baseOffset > 0 {
			if baseOffset < mdatPayloadStart {
				return fmt.Errorf("segment %d (frag %d) track %d trun %d: data offset %d before mdat payload %d", segIdx, fragIdx, trackID, ti, baseOffset, mdatPayloadStart)
			}
			offsetInMdat = baseOffset - mdatPayloadStart
			if offsetInMdat > mdatLen {
				return fmt.Errorf("segment %d (frag %d) track %d trun %d: offset %d exceeds mdat size %d", segIdx, fragIdx, trackID, ti, offsetInMdat, mdatLen)
			}
		}
		inferredSize := defaultSampleSize
		useInferred := false
		if !trun.HasSampleSize() && len(traf.Truns)-ti != 1 && count > 0 {
			if trun.HasDataOffset() && traf.Truns[ti+1].HasDataOffset() {
				delta := int64(traf.Truns[ti+1].DataOffset) - int64(trun.DataOffset)
				if delta < 0 {
					return fmt.Errorf("segment %d (frag %d) track %d trun %d: non-monotonic trun data offsets", segIdx, fragIdx, trackID, ti)
				}
				perSample := delta / int64(count)
				if perSample > math.MaxUint32 {
					return fmt.Errorf("segment %d (frag %d) track %d trun %d: inferred sample size %d overflows uint32", segIdx, fragIdx, trackID, ti, perSample)
				}
				inferredSize = uint32(perSample)
				useInferred = true
			}
		}
		for si, s := range trun.Samples {
			sampleSize := uint64(s.Size)
			if !trun.HasSampleSize() {
				if useInferred {
					sampleSize = uint64(inferredSize)
				} else {
					sampleSize = uint64(defaultSampleSize)
				}
			}
			if sampleSize > mdatLen-offsetInMdat {
				return fmt.Errorf(
					"segment %d (frag %d) track %d trun %d sample %d: range [%d, +%d) exceeds mdat size %d",
					segIdx, fragIdx, trackID, ti, si, offsetInMdat, sampleSize, mdatLen,
				)
			}
			offsetInMdat += sampleSize
		}
	}
	return nil
}

// verifySampleContinuity verifies internal decode-time monotonicity inside a
// fragment and continuity against the expected decode time from the previous fragment.
func verifySampleContinuity(trackID uint32, samples []mp4.FullSample, hasPrev bool, expectedDecodeTime uint64, timescale uint32, segIdx, fragIdx int) error {
	if len(samples) == 0 {
		return nil
	}
	for j := 1; j < len(samples); j++ {
		want := samples[j-1].DecodeTime + uint64(samples[j-1].Dur)
		if samples[j].DecodeTime != want {
			return fmt.Errorf(
				"segment %d (frag %d) track %d sample %d decode time discontinuity: got %d, want %d",
				segIdx, fragIdx, trackID, j, samples[j].DecodeTime, want,
			)
		}
	}
	if !hasPrev {
		return nil
	}
	got := samples[0].DecodeTime
	if got == expectedDecodeTime {
		return nil
	}
	var diff uint64
	kind := "gap"
	if got > expectedDecodeTime {
		diff = got - expectedDecodeTime
	} else {
		diff = expectedDecodeTime - got
		kind = "overlap"
	}
	// Allow up to 1 ms of tick rounding (minimum 1 tick) so legitimate encoder
	// rounding passes while any dropped/duplicated audio frame fails loudly.
	tol := uint64(1)
	if timescale > 1000 {
		tol = uint64(timescale / 1000)
	}
	if diff > tol {
		return fmt.Errorf(
			"segment %d (frag %d) track %d decode time %s: got %d, want %d (diff=%d ticks, tol=%d)",
			segIdx, fragIdx, trackID, kind, got, expectedDecodeTime, diff, tol,
		)
	}
	return nil
}

// verifyStitchedDurations verifies that every stitched track's total sample
// duration matches the playlist's declared duration within a tight tolerance.
func verifyStitchedDurations(trackOrder []uint32, timescaleByTrack map[uint32]uint32, totalDurByTrack map[uint32]uint64, playlistDuration float64) error {
	if len(trackOrder) == 0 {
		return errors.New("no audio track samples written")
	}
	if playlistDuration <= 0 {
		return nil
	}
	tol := playlistDuration * 0.01
	if tol < 0.5 {
		tol = 0.5
	}
	for _, trackID := range trackOrder {
		ts := timescaleByTrack[trackID]
		dur := totalDurByTrack[trackID]
		if ts == 0 {
			return fmt.Errorf("track %d missing valid timescale", trackID)
		}
		if dur == 0 {
			return fmt.Errorf("track %d has zero total sample duration", trackID)
		}
		actualDur := float64(dur) / float64(ts)
		if actualDur < playlistDuration-tol {
			return fmt.Errorf("incomplete audio track %d: got %.2fs, playlist declares %.2fs (tol %.2fs)", trackID, actualDur, playlistDuration, tol)
		}
		if actualDur > playlistDuration+tol {
			return fmt.Errorf("oversized audio track %d: got %.2fs, playlist declares %.2fs (tol %.2fs)", trackID, actualDur, playlistDuration, tol)
		}
	}
	return nil
}

func sbgpSampleCountExceeds(box *mp4.SbgpBox, sampleCount int) bool {
	var total uint64
	for _, e := range box.SampleCounts {
		total += uint64(e)
		if total > uint64(sampleCount) {
			return true
		}
	}
	return false
}

// firstVariantWithCodec returns the URI of the first master-playlist variant whose
// CODECS attribute contains sub (case-insensitive), e.g. "ec-3" for Dolby Atmos or
// "alac" for lossless. Apple's enhanced master lists each rendition as its own
// variant, so this is how we target a codec instead of blindly taking Variants[0].
func firstVariantWithCodec(variants []*m3u8.Variant, sub string) (string, bool) {
	for _, v := range variants {
		if v != nil && strings.Contains(strings.ToLower(v.Codecs), sub) {
			return v.URI, true
		}
	}
	return "", false
}

func DownloadAndDecrypt(ctx context.Context, wm *Client, adamID string, playlistURL string, outfile string, preferAtmos bool, progress ProgressFunc) error {
	if ctx == nil {
		ctx = context.Background()
	}
	masterBytes, err := downloadBytes(ctx, playlistURL)
	if err != nil {
		return fmt.Errorf("download master playlist: %w", err)
	}

	masterPlaylist, listType, err := m3u8.DecodeFrom(bytes.NewReader(masterBytes), true)
	if err != nil {
		return fmt.Errorf("decode master playlist: %w", err)
	}

	var mediaURL string
	switch listType {
	case m3u8.MASTER:
		master := masterPlaylist.(*m3u8.MasterPlaylist)
		if len(master.Variants) == 0 {
			return errors.New("no variants in master playlist")
		}
		// Default to the first variant (historic behavior for ALAC/AAC). Only
		// -atmos overrides it: pick the Dolby Atmos (ec-3) variant explicitly,
		// since it is rarely listed first and the old Variants[0] grab silently
		// downloaded stereo ALAC/AAC instead. If no ec-3 variant exists, warn and
		// fall back rather than failing.
		mediaURL = master.Variants[0].URI
		if preferAtmos {
			if uri, ok := firstVariantWithCodec(master.Variants, "ec-3"); ok {
				mediaURL = uri
			} else {
				return fmt.Errorf("Atmos requested but no ec-3 variant among %d master variants", len(master.Variants))
			}
		}
		if !strings.HasPrefix(mediaURL, "http") {
			masterParsed, pErr := url.Parse(playlistURL)
			mediaRef, rErr := url.Parse(mediaURL)
			if pErr == nil && rErr == nil {
				mediaURL = masterParsed.ResolveReference(mediaRef).String()
			} else if lastSlash := strings.LastIndex(playlistURL, "/"); lastSlash >= 0 {
				mediaURL = playlistURL[:lastSlash+1] + mediaURL
			}
		}
	case m3u8.MEDIA:
		mediaURL = playlistURL
	default:
		return fmt.Errorf("unexpected playlist type: %d", listType)
	}

	mediaBytes, err := downloadBytes(ctx, mediaURL)
	if err != nil {
		return fmt.Errorf("download media playlist: %w", err)
	}

	// Drop non-FairPlay #EXT-X-KEY lines so the single-key m3u8 parser retains the
	// skd:// key (see keepFairPlayKeysOnly). Returns ErrNoFairPlayKey for content
	// that only ships Widevine/PlayReady keys — bubbled up as a non-retryable failure.
	mediaBytes, err = keepFairPlayKeysOnly(mediaBytes)
	if err != nil {
		return err
	}

	segments, err := parseMediaPlaylist(bytes.NewReader(mediaBytes))
	if err != nil {
		return fmt.Errorf("parse media playlist: %w", err)
	}

	mediaParsed, err := url.Parse(mediaURL)
	if err != nil {
		return fmt.Errorf("parse media URL: %w", err)
	}

	rawKeyURIs := resolveSegmentKeyURIs(segments)
	// Compact non-nil segments so any mid-slice nil entry cannot stall nextToDecrypt.
	activeSegments := make([]*m3u8.MediaSegment, 0, len(segments))
	segmentKeyURIs := make([]string, 0, len(segments))
	for i, seg := range segments {
		if seg == nil {
			continue
		}
		activeSegments = append(activeSegments, seg)
		segmentKeyURIs = append(segmentKeyURIs, rawKeyURIs[i])
	}
	resolveSegmentByteRanges(mediaBytes, mediaParsed, activeSegments)
	if err := checkPlaylistMapAndDiscontinuity(mediaBytes, mediaParsed, activeSegments); err != nil {
		return err
	}

	totalSegments := len(activeSegments)
	var playlistDuration float64
	for i, seg := range activeSegments {
		fmt.Printf(
			"  seg[%d] key=%s duration=%.3f start=%.3f range=%d@%d\n",
			i,
			segmentKeyURIs[i],
			seg.Duration,
			playlistDuration,
			seg.Limit,
			seg.Offset,
		)
		playlistDuration += seg.Duration
	}
	fmt.Printf("M3U8: %d segments, duration=%.3fs\n", totalSegments, playlistDuration)

	if totalSegments == 0 {
		return errors.New("no segments in playlist")
	}
	segment0 := activeSegments[0]

	var initURL string
	if segment0.Map != nil && segment0.Map.URI != "" {
		initParsed, err := url.Parse(segment0.Map.URI)
		if err != nil {
			return fmt.Errorf("parse init URI: %w", err)
		}
		initURL = mediaParsed.ResolveReference(initParsed).String()
	}

	if initURL == "" {
		return errors.New("no init segment URL in playlist")
	}

	var initData []byte
	if segment0.Map != nil && segment0.Map.Limit > 0 {
		initData, err = downloadBytesRange(ctx, initURL, segment0.Map.Offset, segment0.Map.Limit)
	} else {
		initData, err = downloadBytes(ctx, initURL)
	}
	if err != nil {
		return fmt.Errorf("download init segment: %w", err)
	}

	initSeg, err := parseInitSegment(initData)
	if err != nil {
		return err
	}

	tracks, err := mp4.DecryptInit(initSeg)
	if err != nil {
		return fmt.Errorf("decrypt init: %w", err)
	}
	trackMap := make(map[uint32]mp4.DecryptTrackInfo)
	for _, ti := range tracks.TrackInfos {
		trackMap[ti.TrackID] = ti
	}
	timescaleByTrack := make(map[uint32]uint32, len(initSeg.Moov.Traks))
	for _, trak := range initSeg.Moov.Traks {
		if trak.Tkhd != nil && trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
			timescaleByTrack[trak.Tkhd.TrackID] = trak.Mdia.Mdhd.Timescale
		}
		stbl := trak.Mdia.Minf.Stbl
		stbl.Children, _ = filterSbgpSgpd(stbl.Children)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(outfile), ".stitch-*.part")
	if err != nil {
		return fmt.Errorf("create temp output: %w", err)
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	outBuf := bufio.NewWriter(tmpFile)

	err = initSeg.Encode(outBuf)
	if err != nil {
		return fmt.Errorf("write init: %w", err)
	}

	totalBytes := int64(len(initData)) * int64(1+totalSegments)

	if progress != nil {
		progress("Downloading", int64(len(initData)), totalBytes)
	}
	decryptor := wm.NewDecryptSession(adamID)
	defer decryptor.Close()

	// Download segments with bounded concurrency
	type segResult struct {
		index  int
		data   []byte
		keyURI string
	}
	const maxSegConcurrency = 8
	segSem := make(chan struct{}, maxSegConcurrency)
	segChan := make(chan segResult, maxSegConcurrency*2)
	errChan := make(chan error, 1)
	downloadCtx, cancelDownloads := context.WithCancel(ctx)
	defer cancelDownloads()
	var dlProgress int64
	for i := 0; i < totalSegments; i++ {
		i := i
		seg := activeSegments[i]
		go func() {
			select {
			case segSem <- struct{}{}:
			case <-downloadCtx.Done():
				return
			}
			defer func() { <-segSem }()
			segParsed, err := url.Parse(seg.URI)
			if err != nil {
				select {
				case errChan <- fmt.Errorf("parse segment %d URI: %w", i, err):
				case <-downloadCtx.Done():
				}
				return
			}
			segURL := mediaParsed.ResolveReference(segParsed).String()

			var data []byte
			if seg.Limit > 0 {
				data, err = downloadBytesRange(downloadCtx, segURL, seg.Offset, seg.Limit)
			} else {
				data, err = downloadBytes(downloadCtx, segURL)
			}
			if err != nil {
				// ctx-aware send: errChan is buffered to 1, so once the consumer has
				// read one error and returned, a second failing goroutine would block
				// here forever. Bail out when downloads are cancelled instead.
				select {
				case errChan <- fmt.Errorf("download segment %d: %w", i, err):
				case <-downloadCtx.Done():
				}
				return
			}
			select {
			case segChan <- segResult{i, data, segmentKeyURIs[i]}:
			case <-downloadCtx.Done():
			}
		}()
	}

	// Pipelined collect + decrypt: process segments in order as they arrive.
	// As soon as segment[nextToDecrypt] lands, decrypt+write it immediately —
	// while the remaining goroutines are still downloading later segments.
	// This overlaps the two most expensive phases rather than running them serially.
	type parsedSeg struct {
		frag         *mp4.Fragment
		keyForSample string
	}

	parseSeg := func(res struct {
		index  int
		data   []byte
		keyURI string
	}) ([]parsedSeg, error) {
		segReader := bytes.NewReader(res.data)
		frag := mp4.NewFragment()
		var frags []parsedSeg
		var soffset uint64 = 0
		for {
			box, err := mp4.DecodeBox(soffset, segReader)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("decode segment %d box: %w", res.index, err)
			}
			boxSize := box.Size()
			if boxSize == 0 {
				return nil, fmt.Errorf("segment %d: box %q at offset %d has zero size", res.index, box.Type(), soffset)
			}
			bt := box.Type()
			soffset += boxSize
			switch bt {
			case "moof":
				if frag.Moof != nil {
					return nil, fmt.Errorf("segment %d: moof without preceding mdat", res.index)
				}
				frag.AddChild(box)
			case "emsg", "prft":
				frag.AddChild(box)
			case "mdat":
				if frag.Moof == nil {
					return nil, fmt.Errorf("segment %d: mdat without preceding moof", res.index)
				}
				frag.AddChild(box)
				frags = append(frags, parsedSeg{frag, res.keyURI})
				frag = mp4.NewFragment()
			case "ftyp", "moov":
				return nil, fmt.Errorf("segment %d: unexpected %s box in media segment", res.index, bt)
			case "styp", "sidx", "free", "skip", "pdin", "uuid", "meta", "udta":
				// Benign top-level container/metadata boxes allowed in fMP4 segments.
			default:
				fmt.Printf("  warning: seg[%d] ignoring unexpected top-level box %q\n", res.index, bt)
			}
		}
		if frag.Moof != nil {
			return nil, fmt.Errorf("segment %d: trailing moof without mdat", res.index)
		}
		if len(frags) == 0 {
			return nil, fmt.Errorf("segment %d: no moof", res.index)
		}
		return frags, nil
	}

	// readyMap holds segments that arrived but whose predecessors aren't decrypted yet.
	type rawSeg = struct {
		index  int
		data   []byte
		keyURI string
	}
	readyMap := make(map[int][]parsedSeg, totalSegments)
	received := 0
	nextToDecrypt := 0
	totalBytes = int64(len(initData)) + int64(totalSegments)*512*1024 // rough estimate
	var totalDecrypted int64
	var nextSeqNum uint32 = 1
	nextDecodeTime := make(map[uint32]uint64)
	totalDurByTrack := make(map[uint32]uint64)
	var trackOrder []uint32
	seenTrack := make(map[uint32]bool)

	decryptAndWrite := func(frags []parsedSeg, segIdx int) error {
		segDurByTrack := make(map[uint32]uint64)
		for fragIdx, seg := range frags {
			type trackSamples struct {
				trackID     uint32
				samples     []mp4.FullSample
				extraGroups []mp4.Box
			}
			var allTracks []trackSamples
			for _, traf := range seg.frag.Moof.Trafs {
				if traf.Tfhd == nil {
					return fmt.Errorf("segment %d (frag %d): traf missing tfhd", segIdx, fragIdx)
				}
				trackID := traf.Tfhd.TrackID
				ti, ok := trackMap[trackID]
				if !ok {
					fmt.Printf("  seg[%d.%d] skipping unknown trackID=%d\n", segIdx, fragIdx, trackID)
					continue
				}
				if err := validateFragmentForTrack(seg.frag, ti.Trex, trackID, segIdx, fragIdx); err != nil {
					return err
				}
				samples, err := seg.frag.GetFullSamples(ti.Trex)
				if err != nil {
					return fmt.Errorf("get samples segment %d (frag %d): %w", segIdx, fragIdx, err)
				}
				if len(samples) == 0 {
					fmt.Printf("  warning: seg[%d.%d] track %d has 0 samples\n", segIdx, fragIdx, trackID)
					continue
				}
				// Preserve decode-time continuity if the fragment omitted tfdt.
				if traf.Tfdt == nil {
					baseTime := nextDecodeTime[trackID]
					for j := range samples {
						samples[j].DecodeTime += baseTime
					}
				}
				if err := verifySampleContinuity(trackID, samples, seenTrack[trackID], nextDecodeTime[trackID], timescaleByTrack[trackID], segIdx, fragIdx); err != nil {
					return err
				}
				// Decrypt only encrypted tracks when the active HLS key is non-empty (not METHOD=NONE).
				if ti.Sinf != nil && seg.keyForSample != "" {
					encrypted := make([][]byte, len(samples))
					for j := range samples {
						encrypted[j] = samples[j].Data
					}
					decrypted, err := decryptor.DecryptSamples(ctx, seg.keyForSample, encrypted)
					if err != nil {
						return fmt.Errorf("decrypt segment %d (frag %d): %w", segIdx, fragIdx, err)
					}
					if len(decrypted) != len(samples) {
						return fmt.Errorf("decrypt segment %d (frag %d) track %d: sample count mismatch (got %d, want %d)", segIdx, fragIdx, trackID, len(decrypted), len(samples))
					}
					for j := range samples {
						if len(decrypted[j]) != int(samples[j].Size) {
							return fmt.Errorf("decrypt segment %d (frag %d) track %d sample %d: size mismatch (got %d, want %d)", segIdx, fragIdx, trackID, j, len(decrypted[j]), samples[j].Size)
						}
						samples[j].Data = decrypted[j]
						totalDecrypted += int64(len(decrypted[j]))
					}
				} else {
					for j := range samples {
						if len(samples[j].Data) != int(samples[j].Size) {
							return fmt.Errorf("segment %d (frag %d) track %d sample %d: size mismatch (got %d, want %d)", segIdx, fragIdx, trackID, j, len(samples[j].Data), samples[j].Size)
						}
						totalDecrypted += int64(len(samples[j].Data))
					}
				}
				if progress != nil {
					progress("Decrypting", totalDecrypted, totalBytes)
				}
				var extraGroups []mp4.Box
				for _, ch := range traf.Children {
					switch box := ch.(type) {
					case *mp4.SbgpBox:
						if box.GroupingType != "seam" && box.GroupingType != "seig" {
							if sbgpSampleCountExceeds(box, len(samples)) {
								fmt.Printf("  warning: seg[%d.%d] track %d dropping sbgp(%s) exceeding %d samples\n", segIdx, fragIdx, trackID, box.GroupingType, len(samples))
								continue
							}
							extraGroups = append(extraGroups, ch)
						}
					case *mp4.SgpdBox:
						if box.GroupingType != "seam" && box.GroupingType != "seig" {
							extraGroups = append(extraGroups, ch)
						}
					}
				}
				last := samples[len(samples)-1]
				nextDecodeTime[trackID] = last.DecodeTime + uint64(last.Dur)
				for _, s := range samples {
					totalDurByTrack[trackID] += uint64(s.Dur)
					segDurByTrack[trackID] += uint64(s.Dur)
				}
				if !seenTrack[trackID] {
					seenTrack[trackID] = true
					trackOrder = append(trackOrder, trackID)
				}
				allTracks = append(allTracks, trackSamples{trackID, samples, extraGroups})
			}
			if len(allTracks) == 0 {
				continue
			}
			for _, ts := range allTracks {
				newFrag, err := mp4.CreateFragment(nextSeqNum, ts.trackID)
				if err != nil {
					return fmt.Errorf("create fragment seg %d (frag %d): %w", segIdx, fragIdx, err)
				}
				nextSeqNum++
				for _, s := range ts.samples {
					newFrag.AddFullSample(s)
				}
				for _, grp := range ts.extraGroups {
					if err := newFrag.Moof.Traf.AddChild(grp); err != nil {
						return fmt.Errorf("attach group box seg %d (frag %d) track %d: %w", segIdx, fragIdx, ts.trackID, err)
					}
				}
				if err := newFrag.Encode(outBuf); err != nil {
					return fmt.Errorf("write segment %d (frag %d): %w", segIdx, fragIdx, err)
				}
			}
		}
		if declaredDur := activeSegments[segIdx].Duration; declaredDur > 0 {
			tol := declaredDur * 0.05
			if tol < 0.25 {
				tol = 0.25
			}
			for trackID, segDur := range segDurByTrack {
				ts := timescaleByTrack[trackID]
				if ts == 0 {
					continue
				}
				actualSegDur := float64(segDur) / float64(ts)
				if actualSegDur < declaredDur-tol || actualSegDur > declaredDur+tol {
					return fmt.Errorf(
						"segment %d track %d duration mismatch: got %.3fs, EXTINF declares %.3fs (tol %.3fs)",
						segIdx, trackID, actualSegDur, declaredDur, tol,
					)
				}
			}
		}
		return nil
	}

	for nextToDecrypt < totalSegments {
		// If the next segment we need is already buffered, decrypt it immediately.
		if frags, ok := readyMap[nextToDecrypt]; ok {
			delete(readyMap, nextToDecrypt)
			if err := decryptAndWrite(frags, nextToDecrypt); err != nil {
				cancelDownloads()
				return err
			}
			nextToDecrypt++
			continue
		}
		// Otherwise block until a download completes.
		select {
		case res := <-segChan:
			received++
			dlProgress += int64(len(res.data))
			if progress != nil {
				progress("Downloading", dlProgress, totalBytes)
			}
			parsed, err := parseSeg(rawSeg(res))
			if err != nil {
				cancelDownloads()
				return err
			}
			if res.index == nextToDecrypt {
				// This is exactly the segment we're waiting for — decrypt inline.
				if err := decryptAndWrite(parsed, res.index); err != nil {
					cancelDownloads()
					return err
				}
				nextToDecrypt++
			} else {
				// Arrived out of order — buffer it.
				readyMap[res.index] = parsed
			}
		case err := <-errChan:
			cancelDownloads()
			return err
		case <-ctx.Done():
			// Cancellation (e.g. user /stop) or any unforeseen producer stall must not
			// leave this loop blocked forever while holding a wrapper-pool token.
			cancelDownloads()
			return ctx.Err()
		}
	}

	if received != totalSegments || nextToDecrypt != totalSegments || len(readyMap) != 0 {
		return fmt.Errorf("stitch invariant violated: received=%d next=%d buffered=%d total=%d", received, nextToDecrypt, len(readyMap), totalSegments)
	}

	if err := outBuf.Flush(); err != nil {
		return fmt.Errorf("flush output: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return fmt.Errorf("close output: %w", err)
	}
	tmpFile = nil

	// Verify total stitched sample duration across every track against the M3U8
	// playlist duration before committing the output file atomically.
	if err := verifyStitchedDurations(trackOrder, timescaleByTrack, totalDurByTrack, playlistDuration); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, outfile); err != nil {
		return fmt.Errorf("commit stitched output: %w", err)
	}
	committed = true
	return nil
}

func filterSbgpSgpd(children []mp4.Box) ([]mp4.Box, uint64) {
	var removed uint64
	remaining := make([]mp4.Box, 0, len(children))
	for _, child := range children {
		switch box := child.(type) {
		case *mp4.SbgpBox:
			if box.GroupingType == "seam" || box.GroupingType == "seig" {
				removed += child.Size()
				continue
			}
		case *mp4.SgpdBox:
			if box.GroupingType == "seam" || box.GroupingType == "seig" {
				removed += child.Size()
				continue
			}
		}
		remaining = append(remaining, child)
	}
	return remaining, removed
}
