package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	botLogFileName    = "bot.log"
	eventsLogFileName = "events.jsonl"

	botLogMaxBytes    int64 = 10 * 1024 * 1024 // 10 MiB per file
	botLogMaxBackups        = 5                // up to ~60 MiB total

	eventsLogMaxBytes int64 = 5 * 1024 * 1024 // 5 MiB per file
	eventsLogMaxBackups     = 3               // up to ~20 MiB total

	maxPersistedLineBytes = 64 * 1024
	defaultLogTailLines   = 40
	maxLogTailLines       = 120
	maxTelegramTextChars  = 3800
)

var (
	bearerTokenPattern = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]{20,}`)
	mediaTokenPattern  = regexp.MustCompile(`(?i)(media-user-token["']?\s*[:=]\s*["']?)[^\s"',;]+`)
)

// persistentStateDir mirrors the state directory resolution used across
// telegram_bot.go so logs stay colocated with telegram-state.json and karen.db
// inside the bind-mounted state/ directory (surviving container recreation).
func persistentStateDir() string {
	cacheFile := strings.TrimSpace(Config.TelegramCacheFile)
	if cacheFile == "" {
		cacheFile = "state/telegram-cache.json"
	}
	dir := filepath.Dir(cacheFile)
	if dir == "" {
		return "."
	}
	return dir
}

func persistentLogsDir() string {
	return filepath.Join(persistentStateDir(), "logs")
}

// rotatingFileWriter appends to path and rotates path -> path.1 -> ... -> path.N
// whenever appending p would exceed maxBytes.
type rotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
	warnOnce   sync.Once
	fallback   io.Writer
}

func newRotatingFileWriter(path string, maxBytes int64, maxBackups int, fallback io.Writer) (*rotatingFileWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	w := &rotatingFileWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		fallback:   fallback,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	var size int64
	if info, serr := f.Stat(); serr == nil {
		size = info.Size()
	}
	w.file = f
	w.size = size
	return nil
}

func (w *rotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	if w.maxBackups <= 0 {
		_ = os.Remove(w.path)
		return w.openLocked()
	}
	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)
	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	if _, err := os.Stat(w.path); err == nil {
		_ = os.Rename(w.path, w.path+".1")
	}
	return w.openLocked()
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			w.reportWriteErr(err)
			return 0, err
		}
	}
	if w.maxBytes > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			w.reportWriteErr(err)
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	if err != nil {
		w.reportWriteErr(err)
	}
	return n, err
}

func (w *rotatingFileWriter) reportWriteErr(err error) {
	if w.fallback == nil {
		return
	}
	w.warnOnce.Do(func() {
		_, _ = fmt.Fprintf(w.fallback, "persistent log write failed (%s): %v\n", w.path, err)
	})
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

type logRuntime struct {
	dir        string
	botLog     *rotatingFileWriter
	eventsLog  *rotatingFileWriter
	origStdout *os.File
	origStderr *os.File
	closeOnce  sync.Once
	closeFn    func()
	secrets    []string
}

var (
	activeLogsMu sync.RWMutex
	activeLogs   *logRuntime
)

func collectLogSecrets() []string {
	candidates := []string{
		strings.TrimSpace(Config.TelegramBotToken),
		strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		strings.TrimSpace(Config.TelegramApiHash),
		strings.TrimSpace(Config.MediaUserToken),
		strings.TrimSpace(ghStopToken()),
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, s := range candidates {
		if len(s) < 8 || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func sanitizePersistedLogText(text string, secrets []string) string {
	text = telegramBotTokenPattern.ReplaceAllString(text, "bot<redacted>")
	text = bearerTokenPattern.ReplaceAllString(text, "Bearer <redacted>")
	text = mediaTokenPattern.ReplaceAllString(text, "${1}<redacted>")
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			text = strings.ReplaceAll(text, secret, "<redacted>")
		}
	}
	if tok := ghStopToken(); tok != "" && strings.Contains(text, tok) {
		text = strings.ReplaceAll(text, tok, "<redacted>")
	}
	return text
}

// normalizeConsoleLine removes terminal carriage-return overwrite frames
// (keeping the final non-empty segment) so progress updates stay readable.
func normalizeConsoleLine(raw string) string {
	raw = strings.TrimRight(raw, "\r\n")
	if strings.ContainsRune(raw, '\r') {
		parts := strings.Split(raw, "\r")
		raw = ""
		for i := len(parts) - 1; i >= 0; i-- {
			if strings.TrimSpace(parts[i]) != "" {
				raw = parts[i]
				break
			}
		}
	}
	return strings.TrimRight(raw, " \t")
}

// detectConsoleAnomaly catches warnings and edge cases emitted by lower-level
// packages (wmclient, runv3, convert, lyrics, gotd) or state loaders that do
// not call logEdgeEvent directly.
func detectConsoleAnomaly(line string) bool {
	if line == "" {
		return false
	}
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "warning:"),
		strings.Contains(lower, "decrypt failed"),
		strings.Contains(line, "错误("),
		strings.Contains(lower, "forcibly closed"),
		strings.Contains(lower, "pong missed"),
		strings.Contains(lower, "flood_wait"),
		strings.Contains(lower, "\terror\tgotd"),
		strings.Contains(lower, "\twarn\tgotd"),
		strings.Contains(lower, "\tdpanic\tgotd"),
		strings.Contains(lower, "\tpanic\tgotd"),
		strings.Contains(lower, "state load: corrupt"),
		strings.Contains(lower, "cache load: corrupt"),
		strings.Contains(lower, "[cover] failed"),
		strings.Contains(lower, "[cover] missing cover art"),
		strings.Contains(lower, "[lyrics] failed"),
		strings.Contains(lower, "failed to write tags"),
		strings.Contains(lower, "embed failed:"),
		strings.Contains(lower, "failed to replace with remuxed"),
		strings.Contains(lower, "failed to commit station stream"),
		strings.Contains(lower, "mv webplayback failed"),
		strings.Contains(lower, "sqlite open"):
		return true
	default:
		return false
	}
}

func setupPersistentLogs() func() {
	logsDir := persistentLogsDir()
	origStdout := os.Stdout
	origStderr := os.Stderr

	botWriter, err := newRotatingFileWriter(filepath.Join(logsDir, botLogFileName), botLogMaxBytes, botLogMaxBackups, origStderr)
	if err != nil {
		fmt.Fprintf(origStderr, "Warning: failed to initialize persistent bot log in %s: %v\n", logsDir, err)
		return func() {}
	}
	eventsWriter, err := newRotatingFileWriter(filepath.Join(logsDir, eventsLogFileName), eventsLogMaxBytes, eventsLogMaxBackups, origStderr)
	if err != nil {
		_ = botWriter.Close()
		fmt.Fprintf(origStderr, "Warning: failed to initialize persistent events log in %s: %v\n", logsDir, err)
		return func() {}
	}

	rOut, wOut, err := os.Pipe()
	if err != nil {
		_ = botWriter.Close()
		_ = eventsWriter.Close()
		fmt.Fprintf(origStderr, "Warning: failed to create stdout log pipe: %v\n", err)
		return func() {}
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		_ = rOut.Close()
		_ = wOut.Close()
		_ = botWriter.Close()
		_ = eventsWriter.Close()
		fmt.Fprintf(origStderr, "Warning: failed to create stderr log pipe: %v\n", err)
		return func() {}
	}

	rt := &logRuntime{
		dir:        logsDir,
		botLog:     botWriter,
		eventsLog:  eventsWriter,
		origStdout: origStdout,
		origStderr: origStderr,
		secrets:    collectLogSecrets(),
	}

	var wg sync.WaitGroup
	pipeLoop := func(stream string, r *os.File, orig *os.File) {
		defer wg.Done()
		defer func() { _ = r.Close() }()
		buf := make([]byte, 32*1024)
		var pending []byte
		flushLine := func(raw string) {
			line := normalizeConsoleLine(raw)
			if strings.TrimSpace(line) == "" {
				return
			}
			clean := sanitizePersistedLogText(line, rt.secrets)
			ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			_, _ = rt.botLog.Write([]byte(ts + " [" + stream + "] " + clean + "\n"))
			if detectConsoleAnomaly(clean) {
				rt.writeEvent("console_anomaly", map[string]any{
					"stream": stream,
					"msg":    clean,
				})
			}
		}
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				_, _ = orig.Write(chunk)
				for len(chunk) > 0 {
					idx := bytes.IndexByte(chunk, '\n')
					if idx < 0 {
						pending = append(pending, chunk...)
						if len(pending) > maxPersistedLineBytes {
							flushLine(string(pending))
							pending = pending[:0]
						}
						break
					}
					pending = append(pending, chunk[:idx]...)
					flushLine(string(pending))
					pending = pending[:0]
					chunk = chunk[idx+1:]
				}
			}
			if rerr != nil {
				if len(pending) > 0 {
					flushLine(string(pending))
				}
				return
			}
		}
	}

	os.Stdout = wOut
	os.Stderr = wErr
	log.SetOutput(wErr)

	activeLogsMu.Lock()
	activeLogs = rt
	activeLogsMu.Unlock()

	wg.Add(2)
	go pipeLoop("stdout", rOut, origStdout)
	go pipeLoop("stderr", rErr, origStderr)

	closeFn := func() {
		rt.closeOnce.Do(func() {
			os.Stdout = origStdout
			os.Stderr = origStderr
			log.SetOutput(origStderr)
			_ = wOut.Close()
			_ = wErr.Close()
			done := make(chan struct{})
			go func() {
				wg.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
			activeLogsMu.Lock()
			if activeLogs == rt {
				activeLogs = nil
			}
			activeLogsMu.Unlock()
			_ = rt.botLog.Close()
			_ = rt.eventsLog.Close()
		})
	}
	rt.closeFn = closeFn

	fmt.Printf("Persistent logging enabled: dir=%s (bot.log %dMiBx%d, events.jsonl %dMiBx%d)\n",
		logsDir,
		botLogMaxBytes>>20, botLogMaxBackups+1,
		eventsLogMaxBytes>>20, eventsLogMaxBackups+1,
	)
	return closeFn
}

func flushAndClosePersistentLogs() {
	activeLogsMu.RLock()
	rt := activeLogs
	activeLogsMu.RUnlock()
	if rt != nil && rt.closeFn != nil {
		rt.closeFn()
	}
}

func (rt *logRuntime) sanitizeValue(v any) any {
	switch x := v.(type) {
	case string:
		return sanitizePersistedLogText(x, rt.secrets)
	case error:
		if x == nil {
			return nil
		}
		return sanitizePersistedLogText(x.Error(), rt.secrets)
	default:
		return v
	}
}

func (rt *logRuntime) writeEvent(event string, fields map[string]any) {
	if rt == nil || rt.eventsLog == nil {
		return
	}
	payload := make(map[string]any, len(fields)+2)
	payload["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	payload["event"] = event
	for k, v := range fields {
		if k == "ts" || k == "event" {
			continue
		}
		payload[k] = rt.sanitizeValue(v)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	data = append(data, '\n')
	_, _ = rt.eventsLog.Write(data)
}

// logEdgeEvent records a structured edge-case/anomaly event in events.jsonl.
// It is a safe no-op when persistent logging is disabled (e.g. CLI mode).
func logEdgeEvent(event string, fields map[string]any) {
	activeLogsMu.RLock()
	rt := activeLogs
	activeLogsMu.RUnlock()
	if rt == nil {
		return
	}
	rt.writeEvent(event, fields)
}

func tailLogFileLines(path string, maxLines int, maxBytes int64) ([]string, error) {
	if maxLines <= 0 {
		maxLines = defaultLogTailLines
	}
	if maxLines > maxLogTailLines {
		maxLines = maxLogTailLines
	}
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	offset := int64(0)
	if size > maxBytes {
		offset = size - maxBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			data = data[idx+1:]
		}
	}
	rawLines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\n")
	if len(rawLines) > maxLines {
		rawLines = rawLines[len(rawLines)-maxLines:]
	}
	return rawLines, nil
}

// copyTailToTempFile snapshots srcPath (or the last maxBytes starting at a line
// boundary) into a temp file so Telegram upload never races log rotation or
// exceeds Bot API upload limits.
func copyTailToTempFile(srcPath string, maxBytes int64, prefix string) (string, bool, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", false, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", false, err
	}
	if info.Size() == 0 {
		return "", false, os.ErrNotExist
	}
	truncated := false
	if maxBytes > 0 && info.Size() > maxBytes {
		truncated = true
		if _, err := src.Seek(info.Size()-maxBytes, io.SeekStart); err != nil {
			return "", false, err
		}
	}
	tmp, err := os.CreateTemp("", prefix+"-*")
	if err != nil {
		return "", false, err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if truncated {
		// Advance to the next newline so the first line isn't cut mid-JSON/mid-entry.
		data, rerr := io.ReadAll(io.LimitReader(src, maxBytes))
		if rerr != nil {
			cleanup()
			return "", false, rerr
		}
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 && idx+1 < len(data) {
			data = data[idx+1:]
		}
		if _, werr := tmp.Write(data); werr != nil {
			cleanup()
			return "", false, werr
		}
	} else {
		if _, cerr := io.Copy(tmp, src); cerr != nil {
			cleanup()
			return "", false, cerr
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", false, err
	}
	return tmpPath, truncated, nil
}

func persistentLogsSummary() string {
	dir := persistentLogsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Sprintf("Log dir: %s (unavailable: %v)", dir, err)
	}
	type fileStat struct {
		name string
		size int64
	}
	var files []fileStat
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files = append(files, fileStat{name: e.Name(), size: info.Size()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Persisted logs: %s (%s total)", dir, formatBytes(total)))
	for _, f := range files {
		sb.WriteString(fmt.Sprintf("\n• %s — %s", f.name, formatBytes(f.size)))
	}
	if len(files) == 0 {
		sb.WriteString("\n(no log files yet)")
	}
	return sb.String()
}

func parseTailCount(args []string) int {
	if len(args) == 0 {
		return defaultLogTailLines
	}
	n, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil || n <= 0 {
		return defaultLogTailLines
	}
	if n > maxLogTailLines {
		return maxLogTailLines
	}
	return n
}
