package runv3

import (
	"context"
	"encoding/base64"
	"fmt"
	"path/filepath"

	"github.com/go-resty/resty/v2"
	"google.golang.org/protobuf/proto"

	cdm "main/utils/runv3/cdm"
	key "main/utils/runv3/key"
	"os"

	"bytes"
	"errors"
	"io"
	"math"

	"github.com/itouakirai/mp4ff/mp4"

	"encoding/json"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafov/m3u8"
	"github.com/schollz/progressbar/v3"
)

// runv3HTTP bounds runv3's bare HTTP calls (webplayback, account info) with a
// timeout. Those call sites used http.DefaultClient, which has NO timeout, so a
// stalled Apple endpoint could hang a track — and a hung track blocks the batch
// rip's per-release drain + 20 GB flush. Mutating the global DefaultClient would
// affect the whole process, so this is a dedicated client.
var runv3HTTP = &http.Client{Timeout: 90 * time.Second}
var runv3SegHTTP = &http.Client{Timeout: 180 * time.Second} // bound per-segment fetch (was unbounded)

type ProgressFunc func(phase string, done, total int64)

type progressWriter struct {
	cb    ProgressFunc
	phase string
	total int64
	done  int64
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n := len(b)
	p.done += int64(n)
	if p.cb != nil {
		p.cb(p.phase, p.done, p.total)
	}
	return n, nil
}

type PlaybackLicense struct {
	ErrorCode  int    `json:"errorCode"`
	License    string `json:"license"`
	RenewAfter int    `json:"renew-after"`
	Status     int    `json:"status"`
}

func getPSSH(contentId string, kidBase64 string) (string, error) {
	kidBytes, err := base64.StdEncoding.DecodeString(kidBase64)
	if err != nil {
		return "", fmt.Errorf("failed to decode base64 KID: %v", err)
	}
	contentIdEncoded := base64.StdEncoding.EncodeToString([]byte(contentId))
	algo := cdm.WidevineCencHeader_AESCTR
	widevineCencHeader := &cdm.WidevineCencHeader{
		KeyId:     [][]byte{kidBytes},
		Algorithm: &algo,
		Provider:  new(string),
		ContentId: []byte(contentIdEncoded),
		Policy:    new(string),
	}
	widevineCenc, err := proto.Marshal(widevineCencHeader)
	if err != nil {
		return "", fmt.Errorf("failed to marshal WidevineCencHeader: %v", err)
	}
	//最前面添加32字节
	widevineCenc = append([]byte("0123456789abcdef0123456789abcdef"), widevineCenc...)
	pssh := base64.StdEncoding.EncodeToString(widevineCenc)
	return pssh, nil
}

type ctxKey string

const (
	ctxKeyPSSH      ctxKey = "pssh"
	ctxKeyAdamID    ctxKey = "adamId"
	ctxKeyURIPrefix ctxKey = "uriPrefix"
)

func BeforeRequest(cl *resty.Client, ctx context.Context, url string, body []byte) (*resty.Response, error) {
	uriPrefix, _ := ctx.Value(ctxKeyURIPrefix).(string)
	pssh, _ := ctx.Value(ctxKeyPSSH).(string)
	adamID, _ := ctx.Value(ctxKeyAdamID).(string)
	jsondata := map[string]interface{}{
		"challenge":      base64.StdEncoding.EncodeToString(body), // 'body' is passed in directly
		"key-system":     "com.widevine.alpha",
		"uri":            uriPrefix + "," + pssh,
		"adamId":         adamID,
		"isLibrary":      false,
		"user-initiated": true,
	}

	resp, err := cl.R().
		SetContext(ctx).
		SetBody(jsondata).
		Post(url)

	if err != nil {
		fmt.Println(err)
	}

	return resp, err
}

func AfterRequest(response *resty.Response) ([]byte, error) {
	var responseData PlaybackLicense

	err := json.Unmarshal(response.Body(), &responseData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse response JSON: %v", err)
	}

	if responseData.ErrorCode != 0 || responseData.Status != 0 {
		return nil, fmt.Errorf("error in license response, code: %d, status: %d", responseData.ErrorCode, responseData.Status)
	}

	license, err := base64.StdEncoding.DecodeString(responseData.License)
	if err != nil {
		return nil, fmt.Errorf("failed to decode license: %v", err)
	}

	return license, nil
}

func GetWebplayback(adamId string, authtoken string, mutoken string, mvmode bool) (string, string, string, error) {
	return GetWebplaybackWithContext(context.Background(), adamId, authtoken, mutoken, mvmode)
}

func GetWebplaybackWithContext(ctx context.Context, adamId string, authtoken string, mutoken string, mvmode bool) (string, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	url := "https://play.music.apple.com/WebObjects/MZPlay.woa/wa/webPlayback"
	postData := map[string]string{
		"salableAdamId": adamId,
	}
	jsonData, err := json.Marshal(postData)
	if err != nil {
		fmt.Println("Error encoding JSON:", err)
		return "", "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		fmt.Println("Error creating request:", err)
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://music.apple.com")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36")
	req.Header.Set("Referer", "https://music.apple.com/")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", authtoken))
	req.Header.Set("x-apple-music-user-token", mutoken)
	resp, err := runv3HTTP.Do(req)
	if err != nil {
		fmt.Println("Error sending request:", err)
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("webPlayback HTTP %d", resp.StatusCode)
	}
	obj := new(Songlist)
	err = json.NewDecoder(resp.Body).Decode(&obj)
	if err != nil {
		fmt.Println("json err:", err)
		return "", "", "", err
	}
	if len(obj.List) > 0 {
		if mvmode {
			return obj.List[0].HlsPlaylistUrl, "", "", nil
		}
		// 遍历 Assets
		for i := range obj.List[0].Assets {
			if obj.List[0].Assets[i].Flavor == "28:ctrp256" {
				kidBase64, fileurl, uriPrefix, err := extractKidBase64WithContext(ctx, obj.List[0].Assets[i].URL, false)
				if err != nil {
					return "", "", "", err
				}
				return fileurl, kidBase64, uriPrefix, nil
			}
			continue
		}
	}
	return "", "", "", errors.New("Unavailable")
}

type Songlist struct {
	List []struct {
		Hlsurl         string `json:"hls-key-cert-url"`
		HlsPlaylistUrl string `json:"hls-playlist-url"`
		Assets         []struct {
			Flavor string `json:"flavor"`
			URL    string `json:"URL"`
		} `json:"assets"`
	} `json:"songList"`
	Status int `json:"status"`
}

const (
	maxWidevinePlaylistBytes int64 = 4 << 20
	maxWidevineAudioBytes    int64 = 128 << 20
)

func parseRetryAfter(header string) time.Duration {
	ra := strings.TrimSpace(header)
	if ra == "" {
		return 0
	}
	if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > 30*time.Second {
			return 30 * time.Second
		}
		return d
	}
	return 0
}

// MVSegment describes one media or init segment in a Widevine MV download plan.
type MVSegment struct {
	URL    string
	Offset int64
	Limit  int64
}

// MVDownloadPlan holds the decryption key and resolved segments for mp4decrypt.
type MVDownloadPlan struct {
	Key      string
	Segments []MVSegment
}

func resolveRefURL(base *url.URL, raw string) (string, error) {
	ref, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if base == nil {
		return ref.String(), nil
	}
	return base.ResolveReference(ref).String(), nil
}

func resolveMVSegmentByteRanges(mediaBytes []byte, mediaParsed *url.URL, segments []*m3u8.MediaSegment) {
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
			if u, err := resolveRefURL(mediaParsed, line); err == nil {
				resolvedURI = u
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

func resolveMVPlaylistPlan(mediaBytes []byte, mediaParsed *url.URL, mvmode bool) (kidBase64, uriPrefix string, segments []MVSegment, err error) {
	for _, rawLine := range strings.Split(string(mediaBytes), "\n") {
		if strings.TrimSpace(rawLine) == "#EXT-X-DISCONTINUITY" {
			return "", "", nil, errors.New("playlist contains #EXT-X-DISCONTINUITY; refusing to stitch across discontinuity")
		}
	}
	from, listType, err := m3u8.DecodeFrom(bytes.NewReader(mediaBytes), true)
	if err != nil {
		return "", "", nil, err
	}
	if listType != m3u8.MEDIA {
		return "", "", nil, errors.New("not a media playlist")
	}
	mediaPlaylist := from.(*m3u8.MediaPlaylist)
	if mediaPlaylist.Key == nil || strings.TrimSpace(mediaPlaylist.Key.URI) == "" {
		return "", "", nil, errors.New("no key information found in media playlist")
	}
	split := strings.Split(mediaPlaylist.Key.URI, ",")
	uriPrefix = split[0]
	if len(split) > 1 {
		kidBase64 = split[1]
	}
	if kidBase64 == "" {
		return "", "", nil, errors.New("missing KID in media playlist key URI")
	}
	if mediaPlaylist.Map == nil || strings.TrimSpace(mediaPlaylist.Map.URI) == "" {
		return "", "", nil, errors.New("missing init map in media playlist")
	}
	initURL, err := resolveRefURL(mediaParsed, mediaPlaylist.Map.URI)
	if err != nil {
		return "", "", nil, fmt.Errorf("parse init URI: %w", err)
	}
	initSeg := MVSegment{
		URL:    initURL,
		Offset: mediaPlaylist.Map.Offset,
		Limit:  mediaPlaylist.Map.Limit,
	}
	active := make([]*m3u8.MediaSegment, 0, len(mediaPlaylist.Segments))
	for _, seg := range mediaPlaylist.Segments {
		if seg != nil {
			active = append(active, seg)
		}
	}
	if len(active) == 0 {
		return "", "", nil, errors.New("media playlist contains no segments")
	}
	resolveMVSegmentByteRanges(mediaBytes, mediaParsed, active)

	// Guard against mid-stream EXT-X-MAP changes.
	for i, seg := range active {
		if seg.Map == nil || strings.TrimSpace(seg.Map.URI) == "" {
			continue
		}
		segMapURL, mErr := resolveRefURL(mediaParsed, seg.Map.URI)
		if mErr != nil {
			return "", "", nil, fmt.Errorf("parse segment %d init URI: %w", i, mErr)
		}
		if segMapURL != initSeg.URL || seg.Map.Offset != initSeg.Offset || seg.Map.Limit != initSeg.Limit {
			return "", "", nil, fmt.Errorf("segment %d changes EXT-X-MAP mid-stream", i)
		}
	}

	segments = append(segments, initSeg)
	if mvmode {
		for i, seg := range active {
			if strings.TrimSpace(seg.URI) == "" {
				return "", "", nil, fmt.Errorf("segment %d has empty URI", i)
			}
			segURL, uErr := resolveRefURL(mediaParsed, seg.URI)
			if uErr != nil {
				return "", "", nil, fmt.Errorf("parse segment %d URI: %w", i, uErr)
			}
			segments = append(segments, MVSegment{
				URL:    segURL,
				Offset: seg.Offset,
				Limit:  seg.Limit,
			})
		}
	}
	return kidBase64, uriPrefix, segments, nil
}

func fetchWidevinePlaylist(ctx context.Context, rawURL string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := runv3HTTP.Do(req)
		var retryAfter time.Duration
		if err != nil {
			lastErr = err
		} else {
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWidevinePlaylistBytes+1))
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					return nil, lastErr
				}
				retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			} else if readErr != nil {
				lastErr = readErr
			} else if int64(len(data)) > maxWidevinePlaylistBytes {
				return nil, fmt.Errorf("playlist exceeds %d MiB limit", maxWidevinePlaylistBytes>>20)
			} else if resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
				lastErr = fmt.Errorf("incomplete download: got %d of %d bytes", len(data), resp.ContentLength)
			} else {
				return data, nil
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

func extractMVPlanWithContext(ctx context.Context, playlistURL string) (kidBase64, uriPrefix string, segments []MVSegment, err error) {
	body, err := fetchWidevinePlaylist(ctx, playlistURL)
	if err != nil {
		return "", "", nil, err
	}
	mediaParsed, err := url.Parse(playlistURL)
	if err != nil {
		return "", "", nil, fmt.Errorf("parse media playlist URL: %w", err)
	}
	return resolveMVPlaylistPlan(body, mediaParsed, true)
}

func extractKidBase64(b string, mvmode bool) (string, string, string, error) {
	return extractKidBase64WithContext(context.Background(), b, mvmode)
}

func extractKidBase64WithContext(ctx context.Context, b string, mvmode bool) (string, string, string, error) {
	body, err := fetchWidevinePlaylist(ctx, b)
	if err != nil {
		return "", "", "", err
	}
	mediaParsed, err := url.Parse(b)
	if err != nil {
		return "", "", "", fmt.Errorf("parse media playlist URL: %w", err)
	}
	kidBase64, uriPrefix, segments, err := resolveMVPlaylistPlan(body, mediaParsed, mvmode)
	if err != nil {
		return "", "", "", err
	}
	var urlBuilder strings.Builder
	for i, seg := range segments {
		if i > 0 {
			urlBuilder.WriteString(";")
		}
		urlBuilder.WriteString(seg.URL)
	}
	return kidBase64, urlBuilder.String(), uriPrefix, nil
}
func extsong(ctx context.Context, b string, progress ProgressFunc) (bytes.Buffer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return bytes.Buffer{}, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", b, nil)
		if err != nil {
			fmt.Printf("创建请求失败: %v\n", err)
			return bytes.Buffer{}, err
		}
		resp, err := runv3HTTP.Do(req)
		var retryAfter time.Duration
		if err != nil {
			lastErr = err
		} else {
			if resp.StatusCode != http.StatusOK {
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					fmt.Printf("下载文件失败: %v\n", lastErr)
					return bytes.Buffer{}, lastErr
				}
				retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			} else if resp.ContentLength > maxWidevineAudioBytes {
				_ = resp.Body.Close()
				return bytes.Buffer{}, fmt.Errorf("audio exceeds %d MiB limit (%d bytes)", maxWidevineAudioBytes>>20, resp.ContentLength)
			} else {
				var buffer bytes.Buffer
				var written int64
				limitedBody := io.LimitReader(resp.Body, maxWidevineAudioBytes+1)
				if progress != nil {
					pw := &progressWriter{
						cb:    progress,
						phase: "Downloading",
						total: resp.ContentLength,
					}
					written, err = io.Copy(io.MultiWriter(&buffer, pw), limitedBody)
				} else {
					bar := progressbar.NewOptions64(
						resp.ContentLength,
						progressbar.OptionClearOnFinish(),
						progressbar.OptionSetElapsedTime(false),
						progressbar.OptionSetPredictTime(false),
						progressbar.OptionShowElapsedTimeOnFinish(),
						progressbar.OptionShowCount(),
						progressbar.OptionEnableColorCodes(true),
						progressbar.OptionShowBytes(true),
						progressbar.OptionSetDescription("Downloading..."),
						progressbar.OptionSetTheme(progressbar.Theme{
							Saucer:        "",
							SaucerHead:    "",
							SaucerPadding: "",
							BarStart:      "",
							BarEnd:        "",
						}),
					)
					written, err = io.Copy(io.MultiWriter(&buffer, bar), limitedBody)
				}
				_ = resp.Body.Close()
				if err != nil {
					lastErr = fmt.Errorf("download body failed: %w", err)
				} else if written > maxWidevineAudioBytes {
					return bytes.Buffer{}, fmt.Errorf("audio exceeds %d MiB limit", maxWidevineAudioBytes>>20)
				} else if resp.ContentLength > 0 && written != resp.ContentLength {
					lastErr = fmt.Errorf("incomplete download: got %d of %d bytes", written, resp.ContentLength)
				} else {
					return buffer, nil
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
				return bytes.Buffer{}, ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	fmt.Printf("下载文件失败: %v\n", lastErr)
	return bytes.Buffer{}, lastErr
}
func Run(ctx context.Context, adamId string, trackpath string, authtoken string, mutoken string, mvmode bool, serverUrl string, progress ProgressFunc) (string, error) {
	var keystr string //for mv key
	var fileurl string
	var kidBase64 string
	var uriPrefix string
	var err error
	if mvmode {
		kidBase64, fileurl, uriPrefix, err = extractKidBase64WithContext(ctx, trackpath, true)
		if err != nil {
			return "", err
		}
	} else {
		fileurl, kidBase64, uriPrefix, err = GetWebplaybackWithContext(ctx, adamId, authtoken, mutoken, false)
		if err != nil {
			return "", err
		}
	}
	ctx = context.WithValue(ctx, ctxKeyPSSH, kidBase64)
	ctx = context.WithValue(ctx, ctxKeyAdamID, adamId)
	ctx = context.WithValue(ctx, ctxKeyURIPrefix, uriPrefix)
	pssh, err := getPSSH("", kidBase64)
	//fmt.Println(pssh)
	if err != nil {
		fmt.Println(err)
		return "", err
	}
	headers := map[string]string{
		"authorization":            "Bearer " + authtoken,
		"x-apple-music-user-token": mutoken,
	}
	client := resty.New()
	client.SetTimeout(90 * time.Second) // bound the license request (was unbounded)
	client.SetHeaders(headers)
	key := key.Key{
		ReqCli:        client,
		BeforeRequest: BeforeRequest,
		AfterRequest:  AfterRequest,
	}
	key.CdmInit()
	var keybt []byte
	if serverUrl != "" {
		keystr, keybt, err = key.GetKey(ctx, serverUrl, pssh, nil)
		if err != nil {
			fmt.Println(err)
			return "", err
		}
	} else {
		keystr, keybt, err = key.GetKey(ctx, "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense", pssh, nil)
		if err != nil {
			fmt.Println(err)
			return "", err
		}
	}
	if mvmode {
		keyAndUrls := "1:" + keystr + ";" + fileurl
		return keyAndUrls, nil
	}
	body, err := extsong(ctx, fileurl, progress)
	if err != nil {
		return "", err
	}
	fmt.Print("Downloaded\n")

	if progress != nil {
		progress("Decrypting", 0, 0)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// create output file
	ofh, err := os.Create(trackpath)
	if err != nil {
		fmt.Printf("创建文件失败: %v\n", err)
		return "", err
	}
	err = DecryptMP4(&body, keybt, ofh)
	closeErr := ofh.Close()
	if err != nil {
		_ = os.Remove(trackpath)
		fmt.Print("Decryption failed\n")
		return "", err
	}
	if closeErr != nil {
		_ = os.Remove(trackpath)
		return "", closeErr
	}
	fmt.Print("Decrypted\n")
	if progress != nil {
		progress("Decrypting", 1, 1)
	}
	return "", nil
}

// RunMV fetches Widevine license keys and resolved segment descriptors (including
// optional byte ranges) without packing URLs into a delimiter-separated string.
func RunMV(ctx context.Context, adamId string, playlistURL string, authtoken string, mutoken string, serverUrl string, progress ProgressFunc) (*MVDownloadPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	kidBase64, uriPrefix, segments, err := extractMVPlanWithContext(ctx, playlistURL)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, ctxKeyPSSH, kidBase64)
	ctx = context.WithValue(ctx, ctxKeyAdamID, adamId)
	ctx = context.WithValue(ctx, ctxKeyURIPrefix, uriPrefix)
	pssh, err := getPSSH("", kidBase64)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"authorization":            "Bearer " + authtoken,
		"x-apple-music-user-token": mutoken,
	}
	client := resty.New()
	client.SetTimeout(90 * time.Second)
	client.SetHeaders(headers)
	k := key.Key{
		ReqCli:        client,
		BeforeRequest: BeforeRequest,
		AfterRequest:  AfterRequest,
	}
	k.CdmInit()
	licenseURL := serverUrl
	if licenseURL == "" {
		licenseURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"
	}
	keystr, _, err := k.GetKey(ctx, licenseURL, pssh, nil)
	if err != nil {
		return nil, err
	}
	return &MVDownloadPlan{
		Key:      "1:" + keystr,
		Segments: segments,
	}, nil
}

// Segment 结构体用于在 Channel 中传递分段数据
type Segment struct {
	Index int
	Data  []byte
}

const maxMVSegmentBytes int64 = 128 << 20

func validateMVContentRange(header string, offset, limit int64) error {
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

func downloadSegment(ctx context.Context, seg MVSegment, index int, wg *sync.WaitGroup, segmentsChan chan<- Segment, client *http.Client, limiter chan struct{}, failed *int32) {
	// 函数退出时，从 limiter 中接收一个值，释放一个并发槽位
	defer func() {
		<-limiter
		wg.Done()
	}()

	useRange := seg.Limit > 0
	if useRange && (seg.Offset < 0 || seg.Offset > math.MaxInt64-seg.Limit) {
		fmt.Printf("错误(分段 %d): 无效字节范围 [%d, +%d)\n", index, seg.Offset, seg.Limit)
		atomic.AddInt32(failed, 1)
		return
	}
	maxBodyBytes := maxMVSegmentBytes
	if useRange {
		maxBodyBytes = 256 << 20
	}

	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			atomic.AddInt32(failed, 1)
			return
		}
		req, err := http.NewRequestWithContext(ctx, "GET", seg.URL, nil)
		if err != nil {
			fmt.Printf("错误(分段 %d): 创建请求失败: %v\n", index, err)
			atomic.AddInt32(failed, 1)
			return
		}
		if useRange {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seg.Offset, seg.Offset+seg.Limit-1))
		}
		resp, err := client.Do(req)
		var retryAfter time.Duration
		if err != nil {
			lastErr = err
		} else {
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if int64(len(data)) > maxBodyBytes {
				fmt.Printf("错误(分段 %d): 分段大小超过 %d MiB 上限\n", index, maxBodyBytes>>20)
				atomic.AddInt32(failed, 1)
				return
			} else if resp.StatusCode == http.StatusOK || (useRange && resp.StatusCode == http.StatusPartialContent) {
				if useRange {
					if resp.StatusCode == http.StatusOK {
						if seg.Offset+seg.Limit > int64(len(data)) {
							fmt.Printf("错误(分段 %d): 字节范围越界\n", index)
							atomic.AddInt32(failed, 1)
							return
						}
						if resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
							lastErr = fmt.Errorf("incomplete segment: got %d of %d bytes", len(data), resp.ContentLength)
						} else {
							data = data[seg.Offset : seg.Offset+seg.Limit]
							select {
							case segmentsChan <- Segment{Index: index, Data: data}:
							case <-ctx.Done():
								atomic.AddInt32(failed, 1)
							}
							return
						}
					} else if crErr := validateMVContentRange(resp.Header.Get("Content-Range"), seg.Offset, seg.Limit); crErr != nil {
						lastErr = crErr
					} else if int64(len(data)) != seg.Limit {
						lastErr = fmt.Errorf("short range segment: got %d of %d bytes", len(data), seg.Limit)
					} else {
						select {
						case segmentsChan <- Segment{Index: index, Data: data}:
						case <-ctx.Done():
							atomic.AddInt32(failed, 1)
						}
						return
					}
				} else if resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
					lastErr = fmt.Errorf("incomplete segment: got %d of %d bytes", len(data), resp.ContentLength)
				} else {
					select {
					case segmentsChan <- Segment{Index: index, Data: data}:
					case <-ctx.Done():
						atomic.AddInt32(failed, 1)
					}
					return
				}
			} else {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					fmt.Printf("错误(分段 %d): 服务器返回状态码 %d\n", index, resp.StatusCode)
					atomic.AddInt32(failed, 1)
					return
				}
				retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			}
		}
		if attempt < maxAttempts {
			backoff := time.Duration(attempt) * 300 * time.Millisecond
			if retryAfter > backoff {
				backoff = retryAfter
			}
			select {
			case <-ctx.Done():
				atomic.AddInt32(failed, 1)
				return
			case <-time.After(backoff):
			}
		}
	}
	fmt.Printf("错误(分段 %d): 下载失败: %v\n", index, lastErr)
	atomic.AddInt32(failed, 1)
}

// fileWriter 从 Channel 接收分段并按顺序写入文件；遇到索引越界、重复分段或写入错误时立即报告。
func fileWriter(wg *sync.WaitGroup, segmentsChan <-chan Segment, outputFile io.Writer, totalSegments int, cancelDownloads context.CancelFunc) (int, error) {
	defer wg.Done()

	segmentBuffer := make(map[int][]byte)
	nextIndex := 0
	var firstErr error
	recordErr := func(err error) {
		if firstErr == nil {
			firstErr = err
			if cancelDownloads != nil {
				cancelDownloads()
			}
		}
	}

	for segment := range segmentsChan {
		if firstErr != nil {
			continue
		}
		if segment.Index < 0 || segment.Index >= totalSegments {
			recordErr(fmt.Errorf("segment index %d out of range [0, %d)", segment.Index, totalSegments))
			continue
		}
		if segment.Index < nextIndex {
			recordErr(fmt.Errorf("duplicate segment index %d (already wrote through %d)", segment.Index, nextIndex-1))
			continue
		}
		if _, exists := segmentBuffer[segment.Index]; exists {
			recordErr(fmt.Errorf("duplicate buffered segment index %d", segment.Index))
			continue
		}

		if segment.Index == nextIndex {
			if _, err := outputFile.Write(segment.Data); err != nil {
				recordErr(fmt.Errorf("write segment %d: %w", segment.Index, err))
				continue
			}
			nextIndex++

			for {
				data, ok := segmentBuffer[nextIndex]
				if !ok {
					break
				}
				if _, err := outputFile.Write(data); err != nil {
					recordErr(fmt.Errorf("write buffered segment %d: %w", nextIndex, err))
					break
				}
				delete(segmentBuffer, nextIndex)
				nextIndex++
			}
		} else {
			segmentBuffer[segment.Index] = segment.Data
		}
	}

	if firstErr == nil && (nextIndex != totalSegments || len(segmentBuffer) != 0) {
		firstErr = fmt.Errorf("music video segment stitch incomplete: wrote %d of %d segment(s) (%d buffered)", nextIndex, totalSegments, len(segmentBuffer))
	}
	return nextIndex, firstErr
}

func ExtMvData(ctx context.Context, keyAndUrls string, savePath string, progress ProgressFunc) error {
	parts := strings.Split(keyAndUrls, ";")
	if len(parts) < 2 {
		return errors.New("music video download plan has no segments")
	}
	segs := make([]MVSegment, 0, len(parts)-1)
	for _, u := range parts[1:] {
		if strings.TrimSpace(u) != "" {
			segs = append(segs, MVSegment{URL: u})
		}
	}
	return ExtMvPlan(ctx, &MVDownloadPlan{Key: parts[0], Segments: segs}, savePath, progress)
}

func ExtMvPlan(ctx context.Context, plan *MVDownloadPlan, savePath string, progress ProgressFunc) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if plan == nil || strings.TrimSpace(plan.Key) == "" || len(plan.Segments) == 0 {
		return errors.New("music video download plan is empty or missing key")
	}
	key := plan.Key
	segs := plan.Segments
	tempFile, err := os.CreateTemp("", "enc_mv_data-*.mp4")
	if err != nil {
		fmt.Printf("创建文件失败：%v\n", err)
		return err
	}
	defer func() { _ = os.Remove(tempFile.Name()) }()
	defer func() { _ = tempFile.Close() }()

	var downloadWg, writerWg sync.WaitGroup
	var failed int32
	const maxConcurrency = 10
	segmentsChan := make(chan Segment, maxConcurrency*2)
	limiter := make(chan struct{}, maxConcurrency)
	client := runv3SegHTTP

	var barWriter io.Writer
	if progress != nil {
		pw := &progressWriter{cb: progress, phase: "Downloading", total: 0}
		barWriter = io.MultiWriter(tempFile, pw)
	} else {
		bar := progressbar.DefaultBytes(-1, "Downloading...")
		barWriter = io.MultiWriter(tempFile, bar)
	}

	downloadCtx, cancelDownloads := context.WithCancel(ctx)
	defer cancelDownloads()
	var writtenSegments int
	var writeErr error
	writerWg.Add(1)
	go func() {
		writtenSegments, writeErr = fileWriter(&writerWg, segmentsChan, barWriter, len(segs), cancelDownloads)
	}()

	for i, seg := range segs {
		select {
		case limiter <- struct{}{}:
		case <-downloadCtx.Done():
			break
		}
		if downloadCtx.Err() != nil {
			break
		}

		downloadWg.Add(1)
		go downloadSegment(downloadCtx, seg, i, &downloadWg, segmentsChan, client, limiter, &failed)
	}

	downloadWg.Wait()
	close(segmentsChan)
	writerWg.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}
	if n := atomic.LoadInt32(&failed); n > 0 {
		return fmt.Errorf("music video download incomplete: %d of %d segment(s) failed", n, len(segs))
	}
	if writeErr != nil {
		return writeErr
	}
	if writtenSegments != len(segs) {
		return fmt.Errorf("music video download incomplete: wrote %d of %d segment(s)", writtenSegments, len(segs))
	}

	if err := tempFile.Close(); err != nil {
		fmt.Printf("关闭临时文件失败: %v\n", err)
		return err
	}
	fmt.Println("\nDownloaded.")

	if progress != nil {
		progress("Decrypting", 0, 0)
	}
	outDir := filepath.Dir(savePath)
	decTmp, err := os.CreateTemp(outDir, ".mvdec-*.mp4")
	if err != nil {
		return fmt.Errorf("create temp decrypt output: %w", err)
	}
	decTmpPath := decTmp.Name()
	_ = decTmp.Close()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(decTmpPath)
		}
	}()

	cmd1 := exec.CommandContext(ctx, "mp4decrypt", "--key", key, tempFile.Name(), filepath.Base(decTmpPath))
	cmd1.Dir = outDir //设置mp4decrypt的工作目录以解决中文路径错误
	outlog, err := cmd1.CombinedOutput()
	if err != nil {
		fmt.Printf("Decrypt failed: %v\n", err)
		fmt.Printf("Output:\n%s\n", outlog)
		return err
	}
	if info, statErr := os.Stat(decTmpPath); statErr != nil || info.Size() == 0 {
		return fmt.Errorf("mp4decrypt produced empty or missing output for %s", filepath.Base(savePath))
	}
	if err := os.Rename(decTmpPath, savePath); err != nil {
		return fmt.Errorf("commit decrypted MV output: %w", err)
	}
	committed = true
	fmt.Println("Decrypted.")
	if progress != nil {
		progress("Decrypting", 1, 1)
	}
	return nil
}

// DecryptMP4 decrypts a fragmented MP4 file with keys from widevice license. Supports CENC and CBCS schemes.
func DecryptMP4(r io.Reader, key []byte, w io.Writer) error {
	// Initialization
	inMp4, err := mp4.DecodeFile(r)
	if err != nil {
		return fmt.Errorf("failed to decode file: %w", err)
	}
	if !inMp4.IsFragmented() {
		return errors.New("file is not fragmented")
	}
	// Handle init segment
	if inMp4.Init == nil || inMp4.Init.Moov == nil || len(inMp4.Init.Moov.Traks) == 0 {
		return errors.New("no valid init/moov tracks in file")
	}
	if len(inMp4.Segments) == 0 {
		return errors.New("file contains no media segments")
	}
	decryptInfo, err := mp4.DecryptInit(inMp4.Init)
	if err != nil {
		return fmt.Errorf("failed to decrypt init: %w", err)
	}
	if err = inMp4.Init.Encode(w); err != nil {
		return fmt.Errorf("failed to write init: %w", err)
	}
	// Decode segments
	for _, seg := range inMp4.Segments {
		if err = mp4.DecryptSegment(seg, decryptInfo, key); err != nil {
			if err.Error() == "no senc box in traf" {
				// No SENC box, skip decryption for this segment as samples can have
				// unencrypted segments followed by encrypted segments. See:
				// https://github.com/iyear/gowidevine/pull/26#issuecomment-2385960551
				err = nil
			} else {
				return fmt.Errorf("failed to decrypt segment: %w", err)
			}
		}
		if err = seg.Encode(w); err != nil {
			return fmt.Errorf("failed to encode segment: %w", err)
		}
	}
	return nil
}
