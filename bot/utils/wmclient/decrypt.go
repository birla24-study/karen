package wmclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	Timeout: 30 * time.Second,
}

func downloadBytes(ctx context.Context, url string) ([]byte, error) {
	return downloadBytesWithRetry(ctx, url, false, 0, 0)
}

func downloadBytesRange(ctx context.Context, url string, offset, limit int64) ([]byte, error) {
	return downloadBytesWithRetry(ctx, url, limit > 0, offset, limit)
}

func downloadBytesWithRetry(ctx context.Context, rawURL string, useRange bool, offset, limit int64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 3
	var lastErr error
	const maxBodyBytes = 32 << 20
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		if err != nil {
			return nil, err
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
			} else if len(body) > maxBodyBytes {
				return nil, fmt.Errorf("response exceeds %d MiB limit: %s", maxBodyBytes>>20, rawURL)
			} else if resp.StatusCode == http.StatusOK || (useRange && resp.StatusCode == http.StatusPartialContent) {
				if useRange {
					if resp.StatusCode == http.StatusOK {
						// Server ignored Range and returned the full resource — slice the requested range.
						if offset < 0 || limit <= 0 || offset+limit > int64(len(body)) {
							return nil, fmt.Errorf("range [%d,%d) out of bounds for HTTP 200 body of %d bytes: %s", offset, offset+limit, len(body), rawURL)
						}
						return body[offset : offset+limit], nil
					}
					if int64(len(body)) != limit {
						lastErr = fmt.Errorf("short range response: got %d bytes, want %d: %s", len(body), limit, rawURL)
					} else {
						return body, nil
					}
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
			backoff := time.Duration(attempt) * 300 * time.Millisecond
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
			lastSlash := strings.LastIndex(playlistURL, "/")
			if lastSlash >= 0 {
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

	initReader := bytes.NewReader(initData)
	initSeg := mp4.NewMP4Init()
	var offset uint64 = 0
	for i := 0; i < 2; i++ {
		box, err := mp4.DecodeBox(offset, initReader)
		if err != nil {
			return fmt.Errorf("decode init box %d: %w", i, err)
		}
		bt := box.Type()
		if bt != "ftyp" && bt != "moov" {
			return fmt.Errorf("unexpected init box type: %s", bt)
		}
		initSeg.AddChild(box)
		offset += box.Size()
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

	ofh, err := os.Create(outfile)
	if err != nil {
		return fmt.Errorf("create output: %w", err)
	}
	defer func() { _ = ofh.Close() }()
	outBuf := bufio.NewWriter(ofh)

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
			segChan <- segResult{i, data, segmentKeyURIs[i]}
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
			bt := box.Type()
			soffset += box.Size()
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
		for fragIdx, seg := range frags {
			type trackSamples struct {
				trackID     uint32
				samples     []mp4.FullSample
				extraGroups []mp4.Box
			}
			var allTracks []trackSamples
			for _, traf := range seg.frag.Moof.Trafs {
				trackID := traf.Tfhd.TrackID
				ti, ok := trackMap[trackID]
				if !ok {
					fmt.Printf("  seg[%d.%d] skipping unknown trackID=%d\n", segIdx, fragIdx, trackID)
					continue
				}
				samples, err := seg.frag.GetFullSamples(ti.Trex)
				if err != nil {
					return fmt.Errorf("get samples segment %d (frag %d): %w", segIdx, fragIdx, err)
				}
				if len(samples) == 0 {
					continue
				}
				// Preserve decode-time continuity if the fragment omitted tfdt.
				if traf.Tfdt == nil {
					baseTime := nextDecodeTime[trackID]
					for j := range samples {
						samples[j].DecodeTime += baseTime
					}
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
					for j := range samples {
						samples[j].Data = decrypted[j]
						totalDecrypted += int64(len(decrypted[j]))
					}
				} else {
					for j := range samples {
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
					_ = newFrag.Moof.Traf.AddChild(grp)
				}
				if err := newFrag.Encode(outBuf); err != nil {
					return fmt.Errorf("write segment %d (frag %d): %w", segIdx, fragIdx, err)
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

	if err := outBuf.Flush(); err != nil {
		return fmt.Errorf("flush output: %w", err)
	}

	// Sanity-check total decrypted sample duration against the M3U8 playlist duration
	// so truncated or skipped segments fail loudly instead of being cached/delivered.
	if playlistDuration > 1.0 && len(trackOrder) > 0 {
		for _, trackID := range trackOrder {
			ts := timescaleByTrack[trackID]
			dur := totalDurByTrack[trackID]
			if ts == 0 || dur == 0 {
				continue
			}
			actualDur := float64(dur) / float64(ts)
			tol := playlistDuration * 0.05
			if tol < 2.0 {
				tol = 2.0
			}
			if actualDur < playlistDuration-tol {
				return fmt.Errorf("incomplete audio track %d: got %.2fs, playlist declares %.2fs", trackID, actualDur, playlistDuration)
			}
			if actualDur > playlistDuration+tol {
				fmt.Printf("  warning: track %d duration %.2fs exceeds playlist duration %.2fs\n", trackID, actualDur, playlistDuration)
			}
			break
		}
	}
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
