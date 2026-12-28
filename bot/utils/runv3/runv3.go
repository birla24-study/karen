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

	"github.com/itouakirai/mp4ff/mp4"

	"encoding/json"
	"net/http"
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

func extractKidBase64(b string, mvmode bool) (string, string, string, error) {
	return extractKidBase64WithContext(context.Background(), b, mvmode)
}

func extractKidBase64WithContext(ctx context.Context, b string, mvmode bool) (string, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 3
	var body []byte
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", "", "", ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", b, nil)
		if err != nil {
			return "", "", "", err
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
					return "", "", "", lastErr
				}
				retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
			} else if readErr != nil {
				lastErr = readErr
			} else if int64(len(data)) > maxWidevinePlaylistBytes {
				return "", "", "", fmt.Errorf("playlist exceeds %d MiB limit", maxWidevinePlaylistBytes>>20)
			} else if resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
				lastErr = fmt.Errorf("incomplete download: got %d of %d bytes", len(data), resp.ContentLength)
			} else {
				body = data
				lastErr = nil
				break
			}
		}
		if attempt < maxAttempts {
			backoff := time.Duration(attempt) * 300 * time.Millisecond
			if retryAfter > backoff {
				backoff = retryAfter
			}
			select {
			case <-ctx.Done():
				return "", "", "", ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	if lastErr != nil {
		return "", "", "", lastErr
	}
	masterString := string(body)
	from, listType, err := m3u8.DecodeFrom(strings.NewReader(masterString), true)
	if err != nil {
		return "", "", "", err
	}
	var kidbase64 string
	var uriPrefix string
	var urlBuilder strings.Builder
	if listType == m3u8.MEDIA {
		mediaPlaylist := from.(*m3u8.MediaPlaylist)
		if mediaPlaylist.Key != nil {
			split := strings.Split(mediaPlaylist.Key.URI, ",")
			uriPrefix = split[0]
			if len(split) > 1 {
				kidbase64 = split[1]
			}
			lastSlashIndex := strings.LastIndex(b, "/")
			if lastSlashIndex < 0 {
				return "", "", "", fmt.Errorf("invalid media playlist URL %q", b)
			}
			if mediaPlaylist.Map == nil {
				return "", "", "", fmt.Errorf("missing init map in media playlist")
			}
			urlBuilder.WriteString(b[:lastSlashIndex])
			urlBuilder.WriteString("/")
			urlBuilder.WriteString(mediaPlaylist.Map.URI)
			//fileurl = b[:lastSlashIndex] + "/" + mediaPlaylist.Map.URI
			//fmt.Println("Extracted URI:", mediaPlaylist.Map.URI)
			if mvmode {
				for _, segment := range mediaPlaylist.Segments {
					if segment != nil {
						//fmt.Println("Extracted URI:", segment.URI)
						urlBuilder.WriteString(";")
						urlBuilder.WriteString(b[:lastSlashIndex])
						urlBuilder.WriteString("/")
						urlBuilder.WriteString(segment.URI)
						//fileurl = fileurl + ";" + b[:lastSlashIndex] + "/" + segment.URI
					}
				}
			}
		} else {
			fmt.Println("No key information found")
		}
	} else {
		fmt.Println("Not a media playlist")
	}
	return kidbase64, urlBuilder.String(), uriPrefix, nil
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

// Segment 结构体用于在 Channel 中传递分段数据
type Segment struct {
	Index int
	Data  []byte
}

const maxMVSegmentBytes int64 = 128 << 20

func downloadSegment(ctx context.Context, url string, index int, wg *sync.WaitGroup, segmentsChan chan<- Segment, client *http.Client, limiter chan struct{}, failed *int32) {
	// 函数退出时，从 limiter 中接收一个值，释放一个并发槽位
	defer func() {
		<-limiter
		wg.Done()
	}()

	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			atomic.AddInt32(failed, 1)
			return
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			fmt.Printf("错误(分段 %d): 创建请求失败: %v\n", index, err)
			atomic.AddInt32(failed, 1)
			return
		}
		resp, err := client.Do(req)
		var retryAfter time.Duration
		if err != nil {
			lastErr = err
		} else {
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxMVSegmentBytes+1))
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
					fmt.Printf("错误(分段 %d): 服务器返回状态码 %d\n", index, resp.StatusCode)
					atomic.AddInt32(failed, 1)
					return
				}
				if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
					if secs, convErr := strconv.Atoi(ra); convErr == nil && secs > 0 {
						retryAfter = time.Duration(secs) * time.Second
						if retryAfter > 30*time.Second {
							retryAfter = 30 * time.Second
						}
					}
				}
			} else if readErr != nil {
				lastErr = readErr
			} else if int64(len(data)) > maxMVSegmentBytes {
				fmt.Printf("错误(分段 %d): 分段大小超过 %d MiB 上限\n", index, maxMVSegmentBytes>>20)
				atomic.AddInt32(failed, 1)
				return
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
	segments := strings.Split(keyAndUrls, ";")
	key := segments[0]
	//fmt.Println(key)
	urls := segments[1:]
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
	// --- 新增代码: 创建带缓冲的 Channel 作为信号量 ---
	limiter := make(chan struct{}, maxConcurrency)
	client := runv3SegHTTP

	// 初始化进度条。When the bot supplies a progress callback, feed byte counts to
	// the status board (total is unknown for the concatenated HLS segments, so it
	// stays 0 — the board still renders bytes-downloaded and speed). Otherwise fall
	// back to the stdout progressbar.
	var barWriter io.Writer
	if progress != nil {
		pw := &progressWriter{cb: progress, phase: "Downloading", total: 0}
		barWriter = io.MultiWriter(tempFile, pw)
	} else {
		bar := progressbar.DefaultBytes(-1, "Downloading...")
		barWriter = io.MultiWriter(tempFile, bar)
	}

	// 启动写入 Goroutine
	downloadCtx, cancelDownloads := context.WithCancel(ctx)
	defer cancelDownloads()
	var writtenSegments int
	var writeErr error
	writerWg.Add(1)
	go func() {
		writtenSegments, writeErr = fileWriter(&writerWg, segmentsChan, barWriter, len(urls), cancelDownloads)
	}()

	// 启动下载 Goroutines
	for i, url := range urls {
		select {
		case limiter <- struct{}{}:
		case <-downloadCtx.Done():
			break
		}
		if downloadCtx.Err() != nil {
			break
		}

		downloadWg.Add(1)
		// 将 limiter 传递给下载函数
		go downloadSegment(downloadCtx, url, i, &downloadWg, segmentsChan, client, limiter, &failed)
	}

	// 等待所有下载任务完成
	downloadWg.Wait()
	// 下载完成后，关闭 Channel。写入 Goroutine 会在处理完 Channel 中所有数据后退出。
	close(segmentsChan)

	// 等待写入 Goroutine 完成所有写入和缓冲处理
	writerWg.Wait()

	// Report cancellation as cancellation; otherwise fail loudly on any download,
	// write, duplicate, or missing-segment error instead of muxing a corrupt video.
	if err := ctx.Err(); err != nil {
		return err
	}
	if n := atomic.LoadInt32(&failed); n > 0 {
		return fmt.Errorf("music video download incomplete: %d of %d segment(s) failed", n, len(urls))
	}
	if writeErr != nil {
		return writeErr
	}
	if writtenSegments != len(urls) {
		return fmt.Errorf("music video download incomplete: wrote %d of %d segment(s)", writtenSegments, len(urls))
	}

	// 显式关闭文件（defer会再次调用，但重复关闭是安全的）
	if err := tempFile.Close(); err != nil {
		fmt.Printf("关闭临时文件失败: %v\n", err)
		return err
	}
	fmt.Println("\nDownloaded.")

	if progress != nil {
		progress("Decrypting", 0, 0)
	}
	cmd1 := exec.CommandContext(ctx, "mp4decrypt", "--key", key, tempFile.Name(), filepath.Base(savePath))
	cmd1.Dir = filepath.Dir(savePath) //设置mp4decrypt的工作目录以解决中文路径错误
	outlog, err := cmd1.CombinedOutput()
	if err != nil {
		_ = os.Remove(savePath)
		fmt.Printf("Decrypt failed: %v\n", err)
		fmt.Printf("Output:\n%s\n", outlog)
		return err
	}
	if info, statErr := os.Stat(savePath); statErr != nil || info.Size() == 0 {
		_ = os.Remove(savePath)
		return fmt.Errorf("mp4decrypt produced empty or missing output for %s", filepath.Base(savePath))
	}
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
	if inMp4.Init == nil {
		return errors.New("no init part of file")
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
