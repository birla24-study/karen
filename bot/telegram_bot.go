package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"mime/multipart"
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
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	apputils "main/utils"
	"main/utils/ampapi"
	"main/utils/structs"
	"main/utils/task"
)

const (
	defaultSearchLimit           = 8
	defaultQueueSize             = 200
	pendingTTL                   = 10 * time.Minute
	defaultTelegramFormat        = "alac"
	defaultTelegramDownloadMaxGB = 22
	// downloadPurgeInterval is how often the background routine wipes the local
	// download cache folders. This is a hard time-based purge (separate from the
	// size-threshold cleanupDownloadsIfNeeded) so the disk never creeps over time.
	downloadPurgeInterval = 12 * time.Hour
)

const (
	telegramFormatAlac  = "alac"
	telegramFormatFlac  = "flac"
	telegramFormatAtmos = "atmos"
	telegramFormatAac   = "aac"

	transferModeTelegramIndividual = "tg_individual"
	transferModeMv                 = "mv"  // music video → native Telegram video
	transferModeArt                = "art" // artwork (cover + motion) → Telegram photo/video
)

// Outline-style status board symbols. Variation selector U+FE0E forces text
// (outline) presentation on emoji that have it; the rest are inherently
// non-colored Unicode symbols. Renders identically across iOS/Android/Desktop
// Telegram clients.
const (
	symDownload = "\u25B8"          // ▸ right-pointing small triangle
	symQueue    = "\u2261"          // ≡ identical-to (three lines)
	symSpeed    = "\u26A1\uFE0E"    // ⚡︎ outline lightning
	symElapsed  = "\u231B\uFE0E"    // ⌛︎ outline hourglass
	symActive   = "\u25B8"          // ▸ active track
	symDone     = "\u2713"          // ✓ done
	symQueued   = "\u2026"          // … queued
	symFailed   = "\u2717"          // ✗ failed
	symCancel   = "\u2715"          // ✕ cancel
	symBarFull  = "\u25B0"          // ▰ filled hex (or █)
	symBarEmpty = "\u25B1"          // ▱ empty hex
)

// Per-board limits so the rendered text never blows Telegram's 4096-char limit.
const (
	statusTrackListCap = 30 // top-N active tracks shown; rest collapse into "and N more"
)

var telegramBotTokenPattern = regexp.MustCompile(`bot[0-9]+:[A-Za-z0-9_-]+`)

type TelegramBot struct {
	token        string
	apiBase      string
	appleToken   string
	client       *http.Client // long-timeout client for multipart Bot API file uploads
	pollClient   *http.Client // 45s client dedicated to getUpdates long-polling
	apiClient    *http.Client // 30s client for fast JSON Bot API control calls
	cacheChatID  int64
	searchLimit  int
	maxFileBytes int64
	mtproto      *MTProtoClient

	// username is the bot's own @username (lowercased, no @), fetched via getMe at
	// startup. Used to reject commands explicitly addressed to a different bot
	// (e.g. "/help@otherbot"). Empty if getMe failed → mention check is skipped.
	username string

	// richUnavailable latches true the first time the Bot API rejects a Rich
	// Message (Bot API 10.1+) — e.g. when pointed at a self-hosted API server
	// that predates 10.1. Once latched, all rich helpers transparently fall back
	// to plain text so we never spam the API with calls it can't serve.
	richUnavailable atomic.Bool

	pendingMu sync.Mutex
	pending   map[string]*PendingSelection

	// artistSelMu guards pendingArtistSels, the open artist-scope selector prompts
	// keyed by "chatID:messageID" (mirrors the /profile owner-tracked panels).
	artistSelMu       sync.Mutex
	pendingArtistSels map[string]*pendingArtistSel

	// askMu guards pendingAsks, the open quality-target prompts for Ask mode.
	askMu       sync.Mutex
	pendingAsks map[string]*pendingAsk

	queueMu     sync.Mutex
	queuedReqs  []*downloadRequest // download queue (guarded by queueMu)
	queueCap    int
	queueNotify chan struct{}
	inProgress  bool
	activeReq   *downloadRequest

	// activeBoards is the per-task render/data source keyed by taskID (guarded by queueMu).
	activeBoards map[string]*DownloadStatus
	// chatBoards owns the single live Telegram message per chat (guarded by queueMu).
	chatBoards map[int64]*chatBoard
	// idleStatus* track the single board shown by /status when nothing is running,
	// so each /status replaces the previous one instead of stacking messages.
	idleStatusMsgID  int
	idleStatusChatID int64

	cacheMu   sync.Mutex
	cacheFile string
	cache     map[string]CachedAudio
	docCache  map[string]CachedDocument
	db        *SongDB

	// dryRunMu/dryRunMsgs are only used when db is nil (in-memory fallback for
	// tracking dry-run messages so /purge can delete them).
	dryRunMu   sync.Mutex
	dryRunMsgs []DryRunMessage

	// admins is built once from Config.TelegramAdminIDs and is immutable after
	// construction (no lock needed to read).
	admins map[int64]bool

	// stateMu guards globalProfile and the telegram-state.json file.
	stateMu       sync.Mutex
	stateFile     string
	globalProfile *UserPrefs // single global profile managed via /profile (persisted)

	// bootTime is when this process started; used for the bot-uptime line in /sys.
	// Immutable after construction (no lock needed).
	bootTime time.Time

	// rateLimitMu/rateLimitNotice debounce standalone chat warnings when Apple
	// returns 429 Too Many Requests so queued failures don't spam identical replies.
	rateLimitMu     sync.Mutex
	rateLimitNotice map[int64]time.Time

	// autoStopMu guards the delayed Codespace shutdown timer. Lock order is
	// always queueMu -> autoStopMu.
	autoStopMu           sync.Mutex
	autoStopTimer        *time.Timer
	autoStopGen          uint64
	autoStopWaitNotified bool
}

type PendingSelection struct {
	Kind             string
	Query            string
	Title            string
	Offset           int
	HasNext          bool
	Items            []apputils.SearchResultItem
	CreatedAt        time.Time
	ReplyToMessageID int
	ResultsMessageID int
}

// bulkItem is one resolved link in a bulk /dl command. kind ∈ song|album|mv|station.
type bulkItem struct {
	kind       string
	id         string
	storefront string
}

// dlFlags bundles the one-off force-flags parsed from a /dl command so they can be
// threaded through the bulk helpers without a long parameter list.
type dlFlags struct {
	aac, atmos, flac, ask, noCache bool
}

type downloadRequest struct {
	taskID          string
	transferID      string
	transfer        *transferSpec
	chatID          int64
	replyToID       int
	single          bool
	format          string
	transferMode    string
	albumID         string
	noCache         bool
	prefs           *UserPrefs
	setupRip        func(*RipState)
	fn              func(ctx context.Context) error
	after           func()
	ctx             context.Context
	cancel          context.CancelFunc
	statusMessageID int
	startedAt       time.Time
	rip             *RipState
}

func generateTaskID() string {
	b := make([]byte, 4)
	cryptorand.Read(b)
	return hex.EncodeToString(b)
}

type Update struct {
	UpdateID           int                 `json:"update_id"`
	Message            *Message            `json:"message,omitempty"`
	CallbackQuery      *CallbackQuery      `json:"callback_query,omitempty"`
	InlineQuery        *InlineQuery        `json:"inline_query,omitempty"`
	ChosenInlineResult *ChosenInlineResult `json:"chosen_inline_result,omitempty"`
}

type Message struct {
	MessageID int    `json:"message_id"`
	From      *User  `json:"from,omitempty"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text,omitempty"`
}

type CallbackQuery struct {
	ID              string   `json:"id"`
	From            *User    `json:"from,omitempty"`
	Message         *Message `json:"message,omitempty"`
	InlineMessageID string   `json:"inline_message_id,omitempty"`
	Data            string   `json:"data,omitempty"`
}

type InlineQuery struct {
	ID    string `json:"id"`
	From  *User  `json:"from,omitempty"`
	Query string `json:"query"`
}

type ChosenInlineResult struct {
	ResultID        string `json:"result_id"`
	From            *User  `json:"from,omitempty"`
	Query           string `json:"query,omitempty"`
	InlineMessageID string `json:"inline_message_id,omitempty"`
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username,omitempty"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type InlineKeyboardButton struct {
	Text                         string  `json:"text"`
	CallbackData                 string  `json:"callback_data,omitempty"`
	Style                        string  `json:"style,omitempty"`
	SwitchInlineQuery            *string `json:"switch_inline_query,omitempty"`
	SwitchInlineQueryCurrentChat *string `json:"switch_inline_query_current_chat,omitempty"`
	Url                          string  `json:"url,omitempty"`
}

type ReplyKeyboardMarkup struct {
	Keyboard        [][]KeyboardButton `json:"keyboard"`
	ResizeKeyboard  bool               `json:"resize_keyboard,omitempty"`
	OneTimeKeyboard bool               `json:"one_time_keyboard,omitempty"`
}

type ReplyKeyboardRemove struct {
	RemoveKeyboard bool `json:"remove_keyboard"`
}

type KeyboardButton struct {
	Text string `json:"text"`
}

type getUpdatesResponse struct {
	OK          bool     `json:"ok"`
	Result      []Update `json:"result"`
	Description string   `json:"description,omitempty"`
}

type apiResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description,omitempty"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after,omitempty"`
	} `json:"parameters,omitempty"`
}

func parseTelegramRetryAfter(resp *http.Response, body []byte) time.Duration {
	if resp != nil {
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				d := time.Duration(secs) * time.Second
				if d > 30*time.Second {
					return 30 * time.Second
				}
				return d
			}
		}
	}
	if len(body) > 0 {
		var ar apiResponse
		if json.Unmarshal(body, &ar) == nil && ar.Parameters != nil && ar.Parameters.RetryAfter > 0 {
			d := time.Duration(ar.Parameters.RetryAfter) * time.Second
			if d > 30*time.Second {
				return 30 * time.Second
			}
			return d
		}
	}
	return 0
}

func ensureDiskSpace(dir string, minFreeBytes uint64) error {
	target := strings.TrimSpace(dir)
	if target == "" {
		target = "."
	}
	for {
		var st syscall.Statfs_t
		if err := syscall.Statfs(target, &st); err == nil {
			avail := st.Bavail * uint64(st.Bsize)
			if avail < minFreeBytes {
				return fmt.Errorf("low disk space (%s free, need at least %s)", formatBytes(int64(avail)), formatBytes(int64(minFreeBytes)))
			}
			return nil
		}
		parent := filepath.Dir(target)
		if parent == target {
			return nil
		}
		target = parent
	}
}

type sendMessageResponse struct {
	OK          bool    `json:"ok"`
	Result      Message `json:"result"`
	Description string  `json:"description,omitempty"`
}

type sendAudioResponse struct {
	OK          bool         `json:"ok"`
	Result      AudioMessage `json:"result"`
	Description string       `json:"description,omitempty"`
}

type sendDocumentResponse struct {
	OK          bool            `json:"ok"`
	Result      DocumentMessage `json:"result"`
	Description string          `json:"description,omitempty"`
}

type AudioMessage struct {
	MessageID int   `json:"message_id"`
	Audio     Audio `json:"audio"`
}

type DocumentMessage struct {
	MessageID int      `json:"message_id"`
	Document  Document `json:"document"`
}

type Audio struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
}

type Document struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	FileName     string `json:"file_name,omitempty"`
}

type CachedAudio struct {
	FileID         string    `json:"file_id"`
	FileSize       int64     `json:"file_size"`
	Compressed     bool      `json:"compressed"`
	Format         string    `json:"format,omitempty"`
	QualityTier    string    `json:"quality_tier,omitempty"`
	SizeBytes      int64     `json:"size_bytes,omitempty"`
	BitrateKbps    float64   `json:"bitrate_kbps,omitempty"`
	DurationMillis int64     `json:"duration_millis,omitempty"`
	Title          string    `json:"title,omitempty"`
	Performer      string    `json:"performer,omitempty"`
	AlbumName      string    `json:"album_name,omitempty"`
	AlbumID        string    `json:"album_id,omitempty"`
	ISRC           string    `json:"isrc,omitempty"`
	ChatID         int64     `json:"chat_id,omitempty"`
	MessageID      int       `json:"message_id,omitempty"`
	DocID          int64     `json:"doc_id,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
}

type CachedDocument struct {
	FileID    string    `json:"file_id"`
	FileSize  int64     `json:"file_size,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type telegramCacheFile struct {
	Version   int                       `json:"version"`
	Items     map[string]CachedAudio    `json:"items"`
	Documents map[string]CachedDocument `json:"documents,omitempty"`
}

type InlineQueryResultCachedAudio struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	AudioFileID string `json:"audio_file_id"`
	Caption     string `json:"caption,omitempty"`
}

type InlineQueryResultArticle struct {
	Type                string                `json:"type"`
	ID                  string                `json:"id"`
	Title               string                `json:"title"`
	Description         string                `json:"description,omitempty"`
	ThumbnailURL        string                `json:"thumbnail_url,omitempty"`
	ReplyMarkup         *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
	InputMessageContent InputMessageContent   `json:"input_message_content"`
}

type InputMessageContent struct {
	MessageText string `json:"message_text"`
}

type InputMediaAudio struct {
	Type      string `json:"type"`
	Media     string `json:"media"`
	Caption   string `json:"caption,omitempty"`
	Title     string `json:"title,omitempty"`
	Performer string `json:"performer,omitempty"`
}

func runTelegramBot(appleToken string) {
	botToken := strings.TrimSpace(Config.TelegramBotToken)
	if botToken == "" {
		botToken = strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	}
	if botToken == "" {
		fmt.Println("telegram-bot-token is not set. Add it to config.yaml or TELEGRAM_BOT_TOKEN.")
		return
	}
	if Config.TelegramDownloadFolder != "" {
		Config.AlacSaveFolder = Config.TelegramDownloadFolder
	}

	// Initialize MTProto client for direct Telegram uploads (>50MB, up to 2GB).
	// Keep the session file in the bind-mounted state dir (same place as the cache,
	// default "state/") so it survives a `--build` deploy — otherwise it lives in
	// the container layer and every deploy forces a cold re-auth ("Generating new
	// auth key"). Mirrors the cache-file default resolved in newTelegramBot.
	var mtprotoClient *MTProtoClient
	if Config.TelegramApiID != 0 && Config.TelegramApiHash != "" {
		sessionDir := strings.TrimSpace(Config.TelegramCacheFile)
		if sessionDir == "" {
			sessionDir = "state/telegram-cache.json"
		}
		sessionDir = filepath.Dir(sessionDir)
		var err error
		mtprotoClient, err = NewMTProtoClient(Config.TelegramApiID, Config.TelegramApiHash, botToken, sessionDir)
		if err != nil {
			fmt.Printf("Warning: MTProto init failed: %v\nFiles >50MB will fail to upload until MTProto is ready.\n", err)
		}
	} else {
		fmt.Println("MTProto not configured — set telegram-api-id and telegram-api-hash for direct Telegram uploads (up to 2GB).")
	}

	bot := newTelegramBot(botToken, appleToken)
	bot.mtproto = mtprotoClient

	bot.fetchUsername()
	fmt.Println("Telegram bot started. Waiting for updates...")
	bot.loop()
}

func normalizeTelegramAPIBase(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return "https://api.telegram.org"
	}
	return strings.TrimRight(base, "/")
}

func telegramDownloadMaxBytes() int64 {
	gb := Config.TelegramDownloadMaxGB
	if gb <= 0 {
		gb = defaultTelegramDownloadMaxGB
	}
	return int64(gb) * 1024 * 1024 * 1024
}

func (b *TelegramBot) sanitizeTelegramError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", b.sanitizeTelegramText(err.Error()))
}

func (b *TelegramBot) sanitizeTelegramText(text string) string {
	text = telegramBotTokenPattern.ReplaceAllString(text, "bot<redacted>")
	if b != nil && b.token != "" {
		text = strings.ReplaceAll(text, b.token, "<redacted>")
	}
	if tok := ghStopToken(); tok != "" {
		text = strings.ReplaceAll(text, tok, "<redacted>")
	}
	return text
}

func newTelegramBot(token, appleToken string) *TelegramBot {
	admins := make(map[int64]bool)
	for _, id := range Config.TelegramAdminIDs {
		admins[id] = true
	}
	searchLimit := Config.TelegramSearchLimit
	if searchLimit <= 0 {
		searchLimit = defaultSearchLimit
	}
	maxFileBytes := int64(Config.TelegramMaxFileMB) * 1024 * 1024
	if maxFileBytes <= 0 {
		maxFileBytes = 50 * 1024 * 1024
	}
	// All mutable JSON state lives together in the bind-mounted state/ directory
	// (see docker-compose.yml) so atomic tmp+rename saves actually persist. The
	// cache file defaults into that dir; the state + schedule files are derived
	// from its directory so an explicit telegram-cache-file override keeps them
	// colocated.
	cacheFile := strings.TrimSpace(Config.TelegramCacheFile)
	if cacheFile == "" {
		cacheFile = "state/telegram-cache.json"
	}
	stateDir := filepath.Dir(cacheFile)
	stateFile := "telegram-state.json"
	dbPath := "karen.db"
	if stateDir != "." && stateDir != "" {
		stateFile = filepath.Join(stateDir, "telegram-state.json")
		dbPath = filepath.Join(stateDir, "karen.db")
	}
	songDB, dbErr := openSongDB(dbPath)
	if dbErr != nil {
		fmt.Printf("sqlite open %s failed (falling back to JSON cache): %v\n", dbPath, dbErr)
	}
	apiBase := normalizeTelegramAPIBase(Config.TelegramAPIURL)
	bot := &TelegramBot{
		token:           token,
		appleToken:      appleToken,
		apiBase:         apiBase,
		client:          &http.Client{Timeout: time.Duration(Config.TelegramRequestTimeoutSeconds) * time.Second},
		pollClient:      &http.Client{Timeout: 45 * time.Second},
		apiClient:       &http.Client{Timeout: 30 * time.Second},
		cacheChatID:     Config.TelegramCacheChatID,
		searchLimit:     searchLimit,
		maxFileBytes:    maxFileBytes,
		pending:         make(map[string]*PendingSelection),
		queueCap:        defaultQueueSize,
		queueNotify:     make(chan struct{}, 1),
		activeBoards:    make(map[string]*DownloadStatus),
		chatBoards:      make(map[int64]*chatBoard),
		cacheFile:       cacheFile,
		cache:           make(map[string]CachedAudio),
		docCache:        make(map[string]CachedDocument),
		db:              songDB,
		admins:          admins,
		stateFile:       stateFile,
		bootTime:        time.Now(),
		rateLimitNotice: make(map[int64]time.Time),
	}
	bot.loadCache()
	bot.loadState()
	bot.initResumeTracking()
	bot.startDownloadWorker()
	bot.startPurgeRoutine()
	return bot
}

// startPurgeRoutine runs an immediate startup purge (to clear anything orphaned
// before the previous exit/crash) and launches a background ticker that wipes
// the local download cache folders every downloadPurgeInterval. It's a safety
// net so finished downloads never accumulate on disk between size cleanups.
func (b *TelegramBot) startPurgeRoutine() {
	b.purgeDownloadCaches()
	go func() {
		ticker := time.NewTicker(downloadPurgeInterval)
		defer ticker.Stop()
		for range ticker.C {
			b.purgeDownloadCaches()
		}
	}()
}

// downloadSaveFolders returns the deduplicated, safety-checked list of
// configured download root directories (ALAC / Atmos / AAC).
func downloadSaveFolders(logUnsafe bool) []string {
	var roots []string
	seen := make(map[string]bool)
	for _, root := range []string{Config.AlacSaveFolder, Config.AtmosSaveFolder, Config.AacSaveFolder} {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		cleanRoot := filepath.Clean(root)
		// Guard against wiping the working dir or filesystem root if a folder is
		// misconfigured.
		if cleanRoot == "." || cleanRoot == string(filepath.Separator) {
			if logUnsafe {
				fmt.Printf("Skip cleanup for unsafe download folder: %s\n", root)
			}
			continue
		}
		if seen[cleanRoot] {
			continue
		}
		seen[cleanRoot] = true
		roots = append(roots, cleanRoot)
	}
	return roots
}

// isOrphanTempName matches temporary files/directories created by Karen in
// zipTempDir() or os.TempDir().
func isOrphanTempName(name string) bool {
	return strings.HasPrefix(name, "amdl-thumb-") ||
		strings.HasPrefix(name, "amdl-photo-") ||
		strings.HasPrefix(name, "amdl-flac-cover-") ||
		strings.HasPrefix(name, "karencover") ||
		(strings.HasPrefix(name, "enc_mv_data-") && strings.HasSuffix(name, ".mp4")) ||
		(strings.HasPrefix(name, "amdl-") && (strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".flac")))
}

// pruneEmptyAncestors removes empty parent directories above filePath, stopping
// strictly inside root so root itself is never removed.
func pruneEmptyAncestors(filePath, root string) {
	cleanRoot := filepath.Clean(root)
	prefix := cleanRoot + string(filepath.Separator)
	for dir := filepath.Dir(filepath.Clean(filePath)); dir != cleanRoot && strings.HasPrefix(dir, prefix); dir = filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil {
			break
		}
	}
}

type purgeDirSpec struct {
	dir   string
	match func(name, fullPath string) bool
}

// purgeDirSpecs returns the deduplicated set of directories and matchers that
// /purge both previews and deletes (configured save folders plus orphaned temp
// files in zipTempDir and os.TempDir, always excluding Config.TelegramCacheFile).
func purgeDirSpecs(logUnsafe bool) []purgeDirSpec {
	cacheFile := ""
	if cf := strings.TrimSpace(Config.TelegramCacheFile); cf != "" {
		cacheFile = filepath.Clean(cf)
	}

	var specs []purgeDirSpec
	seen := make(map[string]bool)
	for _, cleanRoot := range downloadSaveFolders(logUnsafe) {
		seen[cleanRoot] = true
		specs = append(specs, purgeDirSpec{
			dir: cleanRoot,
			match: func(_, fullPath string) bool {
				return cacheFile == "" || filepath.Clean(fullPath) != cacheFile
			},
		})
	}

	// Also sweep orphaned temp ZIPs, transcoded FLACs, cover/thumb temps, and
	// encrypted MV downloads left behind by interrupted tasks in zipTempDir()
	// and os.TempDir().
	seenTmp := make(map[string]bool)
	for _, tmpDir := range []string{zipTempDir(), os.TempDir()} {
		tmpDir = strings.TrimSpace(tmpDir)
		if tmpDir == "" {
			continue
		}
		cleanTmp := filepath.Clean(tmpDir)
		if seen[cleanTmp] || seenTmp[cleanTmp] {
			continue
		}
		seenTmp[cleanTmp] = true
		specs = append(specs, purgeDirSpec{
			dir: cleanTmp,
			match: func(name, fullPath string) bool {
				if cacheFile != "" && filepath.Clean(fullPath) == cacheFile {
					return false
				}
				return isOrphanTempName(name)
			},
		})
	}
	return specs
}

// scanDownloadCaches counts purgeable items and their total size without
// deleting anything (used by the /purge menu).
func (b *TelegramBot) scanDownloadCaches() (int, int64) {
	totalItems := 0
	var totalBytes int64
	for _, spec := range purgeDirSpecs(false) {
		entries, err := os.ReadDir(spec.dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			p := filepath.Join(spec.dir, name)
			if spec.match != nil && !spec.match(name, p) {
				continue
			}
			totalItems++
			totalBytes += pathSize(p)
		}
	}
	return totalItems, totalBytes
}

// purgeDownloadCaches empties every configured save folder (ALAC / Atmos / AAC)
// plus orphaned temp ZIPs/transcodes/covers/MVs, and returns the removed entry
// count, freed byte total, and failed removal count. It skips while a download
// or upload is active so it never yanks files out from under an in-flight
// transfer, and keeps the save directories themselves intact so volume mounts
// stay valid.
func (b *TelegramBot) purgeDownloadCaches() (int, int64, int) {
	b.queueMu.Lock()
	busy := b.inProgress
	b.queueMu.Unlock()
	if busy {
		fmt.Println("Scheduled download purge skipped: a transfer is in progress.")
		return 0, 0, 0
	}
	// A detached/concurrent upload can still be reading downloaded files even when
	// inProgress has cleared, so also skip while any rip holds files in use — the
	// purge does a recursive RemoveAll and would wipe them out from under it.
	if anyInUse() {
		fmt.Println("Scheduled download purge skipped: files still in use by an active rip.")
		return 0, 0, 0
	}

	totalRemoved := 0
	var totalFreed int64
	totalFailed := 0

	for _, spec := range purgeDirSpecs(true) {
		n, freed, failed := b.purgeMatchingEntries(spec.dir, spec.match)
		totalRemoved += n
		totalFreed += freed
		totalFailed += failed
	}

	return totalRemoved, totalFreed, totalFailed
}

func pathSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// purgeMatchingEntries deletes every entry inside dir satisfying match (keeping
// dir itself), returning the number of removed top-level entries, bytes freed,
// and failed removals.
func (b *TelegramBot) purgeMatchingEntries(dir string, match func(name, fullPath string) bool) (int, int64, int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("Purge scan failed for %s: %v\n", dir, err)
		}
		return 0, 0, 0
	}
	removed := 0
	var freed int64
	failed := 0
	for _, entry := range entries {
		name := entry.Name()
		p := filepath.Join(dir, name)
		if match != nil && !match(name, p) {
			continue
		}
		sz := pathSize(p)
		if err := os.RemoveAll(p); err != nil {
			fmt.Printf("Purge failed to remove %s: %v\n", p, err)
			failed++
			continue
		}
		removed++
		freed += sz
	}
	if removed > 0 || failed > 0 {
		fmt.Printf("Purged %d item(s) (%s, %d failed) from %s\n", removed, formatBytes(freed), failed, dir)
	}
	return removed, freed, failed
}

func (b *TelegramBot) loop() {
	offset := 0
	sem := make(chan struct{}, 32)
	for {
		updates, err := b.getUpdates(offset)
		if err != nil {
			fmt.Println("getUpdates error:", err)
			time.Sleep(2 * time.Second)
			continue
		}
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			u := upd
			sem <- struct{}{}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						fmt.Printf("update handler panic: %v\n", r)
					}
					<-sem
				}()
				if u.Message != nil {
					b.handleMessage(u.Message)
				} else if u.CallbackQuery != nil {
					b.handleCallback(u.CallbackQuery)
				} else if u.InlineQuery != nil {
					b.handleInlineQuery(u.InlineQuery)
				} else if u.ChosenInlineResult != nil {
					b.handleChosenInlineResult(u.ChosenInlineResult)
				}
			}()
		}
	}
}

func (b *TelegramBot) startDownloadWorker() {
	go func() {
		for {
			b.queueMu.Lock()
			if len(b.queuedReqs) == 0 {
				b.queueMu.Unlock()
				<-b.queueNotify
				continue
			}
			req := b.queuedReqs[0]
			b.queuedReqs = b.queuedReqs[1:]
			b.inProgress = true
			b.activeReq = req
			req.startedAt = time.Now()
			b.queueMu.Unlock()

			b.runDownload(req)
			if req.after != nil {
				req.after()
			}
			if req.cancel != nil {
				req.cancel()
			}

			b.queueMu.Lock()
			b.inProgress = false
			b.activeReq = nil
			idle := len(b.queuedReqs) == 0
			b.queueMu.Unlock()

			if idle {
				b.scheduleAutoStopCheck(req.chatID)
			}
		}
	}()
}

func normalizeTelegramFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case telegramFormatAlac:
		return telegramFormatAlac
	case telegramFormatFlac:
		return telegramFormatFlac
	case telegramFormatAtmos:
		return telegramFormatAtmos
	case telegramFormatAac:
		return telegramFormatAac
	default:
		return ""
	}
}

func (b *TelegramBot) cacheKey(trackID, format string, compressed bool) string {
	return b.cacheKeyForTier(trackID, format, "", compressed)
}

func (b *TelegramBot) cacheKeyForTier(trackID, format, tier string, compressed bool) string {
	normalized := normalizeTelegramFormat(format)
	if normalized == "" {
		normalized = telegramFormatFlac
	}
	if (normalized == telegramFormatAlac || normalized == telegramFormatFlac) && (tier == "redbook" || tier == "hires") {
		return fmt.Sprintf("%s|%s|%s|%t", trackID, normalized, tier, compressed)
	}
	return fmt.Sprintf("%s|%s|%t", trackID, normalized, compressed)
}

func (b *TelegramBot) loadCache() {
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	b.cache = make(map[string]CachedAudio)
	b.docCache = make(map[string]CachedDocument)
	if b.cacheFile == "" {
		return
	}
	data, err := os.ReadFile(b.cacheFile)
	if err != nil {
		return
	}
	var payload telegramCacheFile
	if err := json.Unmarshal(data, &payload); err != nil {
		corruptBackup := b.cacheFile + ".corrupt-" + time.Now().Format("20060102-150405")
		if werr := os.WriteFile(corruptBackup, data, 0644); werr == nil {
			fmt.Printf("cache load: corrupt %s backed up to %s: %v\n", b.cacheFile, corruptBackup, err)
		} else {
			fmt.Printf("cache load: corrupt %s: %v\n", b.cacheFile, err)
		}
		return
	}
	if payload.Documents != nil {
		b.docCache = payload.Documents
	}
	if payload.Items == nil {
		if payload.Version > 0 && payload.Version < 3 {
			b.saveCacheLocked()
		}
		return
	}
	if payload.Version < 2 {
		migrated := make(map[string]CachedAudio)
		for key, entry := range payload.Items {
			parts := strings.Split(key, "|")
			if len(parts) == 2 {
				trackID := parts[0]
				compressed, err := strconv.ParseBool(parts[1])
				if err != nil {
					continue
				}
				entry.Compressed = compressed
				if entry.Format == "" {
					entry.Format = telegramFormatFlac
				}
				migrated[b.cacheKey(trackID, entry.Format, entry.Compressed)] = entry
				continue
			}
			if len(parts) >= 3 {
				trackID := parts[0]
				format := normalizeTelegramFormat(parts[1])
				compressed, err := strconv.ParseBool(parts[2])
				if err != nil {
					continue
				}
				if format == "" {
					format = telegramFormatFlac
				}
				entry.Compressed = compressed
				if entry.Format == "" {
					entry.Format = format
				}
				migrated[b.cacheKey(trackID, format, entry.Compressed)] = entry
			}
		}
		b.cache = migrated
		b.saveCacheLocked()
		return
	}
	b.cache = payload.Items
	for key, entry := range b.cache {
		if entry.Format == "" {
			parts := strings.Split(key, "|")
			if len(parts) >= 2 {
				entry.Format = normalizeTelegramFormat(parts[1])
			}
			if entry.Format == "" {
				entry.Format = telegramFormatFlac
			}
			b.cache[key] = entry
		}
	}
	if payload.Version < 3 {
		b.saveCacheLocked()
	}
	if b.db != nil && (len(b.cache) > 0 || len(b.docCache) > 0) {
		if nSongs, nDocs, err := b.db.ImportLegacyCache(b.cache, b.docCache); err != nil {
			fmt.Printf("sqlite legacy cache import failed: %v\n", err)
		} else if nSongs > 0 || nDocs > 0 {
			fmt.Printf("sqlite imported %d song(s) and %d document(s) from %s\n", nSongs, nDocs, b.cacheFile)
		}
	}
}

func (b *TelegramBot) saveCacheLocked() {
	if b.cacheFile == "" {
		return
	}
	dir := filepath.Dir(b.cacheFile)
	if dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0755)
	}
	payload := telegramCacheFile{
		Version:   3,
		Items:     b.cache,
		Documents: b.docCache,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	tmp := b.cacheFile + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		fmt.Printf("cache save: open %s failed: %v\n", tmp, err)
		return
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		fmt.Printf("cache save: write %s failed: %v\n", tmp, err)
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		fmt.Printf("cache save: sync %s failed: %v\n", tmp, err)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		fmt.Printf("cache save: close %s failed: %v\n", tmp, err)
		return
	}
	if err := os.Rename(tmp, b.cacheFile); err != nil {
		_ = os.Remove(tmp)
		fmt.Printf("cache save: rename %s -> %s failed: %v\n", tmp, b.cacheFile, err)
	}
}

func (b *TelegramBot) fetchTrackMeta(trackID string) (AudioMeta, error) {
	if trackID == "" {
		return AudioMeta{}, fmt.Errorf("empty track id")
	}
	resp, err := ampapi.GetSongResp(Config.Storefront, trackID, b.searchLanguage(), b.appleToken)
	if err != nil || resp == nil || len(resp.Data) == 0 {
		if err != nil {
			return AudioMeta{}, err
		}
		return AudioMeta{}, fmt.Errorf("empty song response")
	}
	data := resp.Data[0]
	return AudioMeta{
		TrackID:        trackID,
		Title:          strings.TrimSpace(data.Attributes.Name),
		Performer:      strings.TrimSpace(data.Attributes.ArtistName),
		DurationMillis: int64(data.Attributes.DurationInMillis),
	}, nil
}

func (b *TelegramBot) enrichCachedAudio(trackID string, entry CachedAudio) CachedAudio {
	updated := false
	sizeBytes := entry.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = entry.FileSize
		if sizeBytes > 0 {
			entry.SizeBytes = sizeBytes
			updated = true
		}
	}
	if trackID != "" && (entry.DurationMillis <= 0 || entry.Title == "" || entry.Performer == "") {
		if meta, err := b.fetchTrackMeta(trackID); err == nil {
			if entry.DurationMillis <= 0 && meta.DurationMillis > 0 {
				entry.DurationMillis = meta.DurationMillis
				updated = true
			}
			if entry.Title == "" && meta.Title != "" {
				entry.Title = meta.Title
				updated = true
			}
			if entry.Performer == "" && meta.Performer != "" {
				entry.Performer = meta.Performer
				updated = true
			}
		}
	}
	if entry.BitrateKbps <= 0 && sizeBytes > 0 && entry.DurationMillis > 0 {
		entry.BitrateKbps = calcBitrateKbps(sizeBytes, entry.DurationMillis)
		updated = true
	}
	if updated && trackID != "" {
		b.storeCachedAudio(trackID, entry)
	}
	return entry
}

func (b *TelegramBot) storeCachedAudio(trackID string, entry CachedAudio) {
	if trackID == "" || (entry.FileID == "" && (entry.ChatID == 0 || entry.MessageID <= 0)) {
		return
	}
	entry.Format = normalizeTelegramFormat(entry.Format)
	if entry.Format == "" {
		entry.Format = telegramFormatFlac
	}
	entry.UpdatedAt = time.Now()
	if b.db != nil {
		if err := b.db.UpsertSong(trackID, entry); err != nil {
			fmt.Printf("sqlite upsert song %s failed: %v\n", trackID, err)
		}
		return
	}
	if entry.FileID == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		b.cache = make(map[string]CachedAudio)
	}
	b.cache[b.cacheKeyForTier(trackID, entry.Format, entry.QualityTier, entry.Compressed)] = entry
	for len(b.cache) > 10000 {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range b.cache {
			if oldestKey == "" || v.UpdatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(b.cache, oldestKey)
	}
	b.saveCacheLocked()
}

func (b *TelegramBot) deleteCachedAudio(trackID, format, tier string, compressed bool) {
	if trackID == "" {
		return
	}
	if b.db != nil {
		if err := b.db.DeleteSong(trackID, format, tier, compressed); err != nil {
			fmt.Printf("sqlite delete song %s failed: %v\n", trackID, err)
		}
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		return
	}
	delete(b.cache, b.cacheKeyForTier(trackID, format, tier, compressed))
	b.saveCacheLocked()
}

func (b *TelegramBot) storeCachedDocument(key string, entry CachedDocument) {
	if key == "" || entry.FileID == "" {
		return
	}
	entry.UpdatedAt = time.Now()
	if b.db != nil {
		if err := b.db.UpsertDocument(key, entry); err != nil {
			fmt.Printf("sqlite upsert document %s failed: %v\n", key, err)
		}
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		b.docCache = make(map[string]CachedDocument)
	}
	b.docCache[key] = entry
	for len(b.docCache) > 2000 {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range b.docCache {
			if oldestKey == "" || v.UpdatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(b.docCache, oldestKey)
	}
	b.saveCacheLocked()
}

func (b *TelegramBot) getCachedDocument(key string) (CachedDocument, bool) {
	if key == "" {
		return CachedDocument{}, false
	}
	if b.db != nil {
		if entry, ok := b.db.GetDocument(key); ok {
			return entry, true
		}
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		return CachedDocument{}, false
	}
	entry, ok := b.docCache[key]
	return entry, ok
}

func (b *TelegramBot) deleteCachedDocument(key string) {
	if key == "" {
		return
	}
	if b.db != nil {
		if err := b.db.DeleteDocument(key); err != nil {
			fmt.Printf("sqlite delete document %s failed: %v\n", key, err)
		}
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		return
	}
	delete(b.docCache, key)
	b.saveCacheLocked()
}

func (b *TelegramBot) getCachedAudio(trackID string, maxBytes int64, format string, tier string) (CachedAudio, bool) {
	if trackID == "" {
		return CachedAudio{}, false
	}
	if b.db != nil {
		if entry, ok := b.db.GetBestSong(trackID, maxBytes, format, tier); ok {
			return entry, true
		}
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		return CachedAudio{}, false
	}
	var candidates []CachedAudio
	normalized := normalizeTelegramFormat(format)
	if normalized != "" {
		if entry, ok := b.cache[b.cacheKeyForTier(trackID, normalized, tier, false)]; ok {
			if entry.Format == "" {
				entry.Format = normalized
			}
			candidates = append(candidates, entry)
		}
		if entry, ok := b.cache[b.cacheKeyForTier(trackID, normalized, tier, true)]; ok {
			if entry.Format == "" {
				entry.Format = normalized
			}
			candidates = append(candidates, entry)
		}
	} else {
		prefix := trackID + "|"
		for key, entry := range b.cache {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			if entry.Format == "" {
				parts := strings.Split(key, "|")
				if len(parts) >= 3 {
					entry.Format = normalizeTelegramFormat(parts[1])
				}
				if entry.Format == "" {
					entry.Format = telegramFormatFlac
				}
			}
			candidates = append(candidates, entry)
		}
	}
	var best *CachedAudio
	for _, entry := range candidates {
		entrySize := entry.SizeBytes
		if entrySize <= 0 {
			entrySize = entry.FileSize
		}
		if maxBytes > 0 && entrySize > 0 && entrySize > maxBytes {
			continue
		}
		if best == nil {
			copyEntry := entry
			best = &copyEntry
			continue
		}
		if best.Compressed && !entry.Compressed {
			copyEntry := entry
			best = &copyEntry
			continue
		}
		bestSize := best.SizeBytes
		if bestSize <= 0 {
			bestSize = best.FileSize
		}
		if best.Compressed == entry.Compressed && entrySize > bestSize {
			copyEntry := entry
			best = &copyEntry
		}
	}
	if best == nil {
		return CachedAudio{}, false
	}
	return *best, true
}

func (b *TelegramBot) handleMessage(msg *Message) {
	if msg.Text == "" {
		return
	}
	userID := int64(0)
	if msg.From != nil {
		userID = msg.From.ID
	}
	if len(b.admins) > 0 && !b.isAdmin(userID) {
		return
	}
	text := strings.TrimSpace(msg.Text)
	if cmd, mention, args, ok := parseCommand(text); ok {
		// In a group, "/help@OtherBot" is addressed to a different bot — ignore it.
		if mention != "" && b.username != "" && mention != b.username {
			return
		}
		b.handleCommand(msg.Chat.ID, cmd, args, msg.MessageID)
		return
	}
	// Direct link download: if a non-command message contains Apple Music links,
	// extract the links and any flags, and route directly to /dl.
	if dlArgs, ok := extractDirectDownloadArgs(text); ok {
		b.handleCommand(msg.Chat.ID, "dl", dlArgs, msg.MessageID)
		return
	}
	// Anything else (not a command and not an Apple Music URL) is treated as a search keyword.
	if isPlainSearchQuery(text) {
		b.promptSearchType(msg.Chat.ID, text, msg.MessageID)
	}
}

func (b *TelegramBot) handleCallback(cb *CallbackQuery) {
	if cb == nil || cb.Message == nil {
		return
	}
	clickerID := int64(0)
	if cb.From != nil {
		clickerID = cb.From.ID
	}
	if len(b.admins) > 0 && !b.isAdmin(clickerID) {
		return
	}
	data := strings.TrimSpace(cb.Data)
	alert := ""
	if strings.HasPrefix(data, "sel:") {
		numStr := strings.TrimPrefix(data, "sel:")
		if n, err := strconv.Atoi(numStr); err == nil {
			alert = b.handleSelection(cb.Message.Chat.ID, cb.Message.MessageID, n)
		}
	} else if strings.HasPrefix(data, "page:") {
		deltaStr := strings.TrimPrefix(data, "page:")
		if delta, err := strconv.Atoi(deltaStr); err == nil {
			alert = b.handlePage(cb.Message.Chat.ID, cb.Message.MessageID, delta)
		}
	} else if strings.HasPrefix(data, "help:") {
		alert = b.handleHelpCallback(cb, data)
	} else if strings.HasPrefix(data, "pf:") {
		alert = b.handleProfileCallback(cb, data)
	} else if strings.HasPrefix(data, "artsel:") {
		alert = b.handleArtistScope(cb, strings.TrimPrefix(data, "artsel:"))
	} else if strings.HasPrefix(data, "ask:") {
		alert = b.handleAskCallback(cb, strings.TrimPrefix(data, "ask:"))
	} else if strings.HasPrefix(data, "srch:") {
		alert = b.handleSearchCallback(cb, strings.TrimPrefix(data, "srch:"))
	} else if strings.HasPrefix(data, "cs:") {
		alert = b.handleCodespaceCallback(cb, strings.TrimPrefix(data, "cs:"))
	} else if strings.HasPrefix(data, "purge:") {
		alert = b.handlePurgeCallback(cb, strings.TrimPrefix(data, "purge:"))
	} else if strings.HasPrefix(data, "resume:") {
		alert = b.handleResumeCallback(cb, strings.TrimPrefix(data, "resume:"))
	}
	if alert != "" {
		_ = b.answerCallbackAlert(cb.ID, alert)
	} else {
		_ = b.answerCallbackQuery(cb.ID)
	}
}

func (b *TelegramBot) handleInlineQuery(q *InlineQuery) {
	if q == nil || q.ID == "" {
		return
	}
	query := strings.TrimSpace(q.Query)
	if query == "" {
		_ = b.answerInlineQuery(q.ID, []any{}, true)
		return
	}
	b.answerInlineSearch(q.ID, "song", normalizeInlineSongSearchTerm(query))
}

func (b *TelegramBot) answerInlineSearch(inlineQueryID string, kind string, term string) {
	items, _, err := b.fetchSearchPage(kind, term, 0)
	if err != nil || len(items) == 0 {
		_ = b.answerInlineQuery(inlineQueryID, []any{}, true)
		return
	}
	results := make([]any, 0, len(items))
	for i, item := range items {
		if kind == "song" && item.ID == "" {
			continue
		}
		if kind == "song" {
			if cached, ok := b.inlineCachedAudioResult(item, i); ok {
				results = append(results, cached)
				continue
			}
		}
		messageText := inlineSearchMessageText(kind, item)
		if messageText == "" {
			continue
		}
		results = append(results, InlineQueryResultArticle{
			Type:         "article",
			ID:           inlineSearchResultID(kind, item.ID, i),
			Title:        inlineSearchTitle(item),
			Description:  item.Detail,
			ThumbnailURL: apputils.SearchArtworkURL(item.ArtworkURL, 160),
			ReplyMarkup:  inlineSearchReplyMarkup(item),
			InputMessageContent: InputMessageContent{
				MessageText: inlinePendingMessageText(kind, item, messageText),
			},
		})
	}
	_ = b.answerInlineQuery(inlineQueryID, results, true)
}

func (b *TelegramBot) inlineCachedAudioResult(item apputils.SearchResultItem, index int) (InlineQueryResultCachedAudio, bool) {
	entry, ok := b.getCachedAudio(item.ID, b.maxFileBytes, "", "")
	if !ok {
		return InlineQueryResultCachedAudio{}, false
	}
	entry = b.enrichCachedAudio(item.ID, entry)
	format := normalizeTelegramFormat(entry.Format)
	if format == "" {
		format = telegramFormatAlac
	}
	resultID := fmt.Sprintf("cached:%s:%d", item.ID, index)
	return InlineQueryResultCachedAudio{
		Type:        "audio",
		ID:          resultID,
		AudioFileID: entry.FileID,
		Caption:     formatTelegramCaption(entry.SizeBytes, entry.BitrateKbps, format),
	}, true
}

func (b *TelegramBot) handleChosenInlineResult(result *ChosenInlineResult) {
	if result == nil || result.From == nil {
		return
	}
	if len(b.admins) > 0 && !b.isAdmin(result.From.ID) {
		return
	}
	songID := songIDFromInlineResultID(result.ResultID)
	if songID == "" {
		return
	}
	chatID := result.From.ID
	b.queueInlineSongDownload(chatID, songID, result.InlineMessageID)
}

func (b *TelegramBot) handleCommand(chatID int64, cmd string, args []string, replyToID int) {
	if strings.HasPrefix(cmd, "stop_") {
		taskID := strings.TrimPrefix(cmd, "stop_")
		b.cancelTask(chatID, taskID, replyToID)
		return
	}

	switch cmd {
	case "start", "help":
		b.handleHelpCommand(chatID, replyToID)
	case "settings", "profile":
		b.handleProfileCommand(chatID, replyToID)
	case "status", "queue":
		// Split active boards into this chat's and others'. Boards in this chat are
		// resurfaced (each dropped + re-sent at the bottom); active tasks living in
		// other chats get a plain snapshot here without disturbing their live board.
		var mine, others []*DownloadStatus
		for _, s := range b.activeBoardsSnapshot() {
			if s.chatID == chatID {
				mine = append(mine, s)
			} else {
				others = append(others, s)
			}
		}
		switch {
		case len(mine) > 0:
			// All of this chat's tasks share one combined board; resurface it once.
			b.queueMu.Lock()
			grp := b.chatBoards[chatID]
			b.queueMu.Unlock()
			if grp != nil {
				grp.relocate(replyToID)
			} else {
				// The chat's last task retired in the window between the snapshot and
				// this lookup, so there's no live board to resurface — fall back to the
				// idle/queue board instead of producing no /status output at all.
				b.replaceIdleStatusBoard(chatID, replyToID, "📊 Karen Status Board\n\nNo active tasks."+b.queueBoardSuffix())
			}
		case len(others) > 0:
			var sb strings.Builder
			for i, s := range others {
				if i > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(s.RenderSnapshotBare())
			}
			sb.WriteString(b.queueBoardSuffix())
			_ = b.sendMessageWithReply(chatID, sb.String(), nil, replyToID)
		default:
			// Idle: keep exactly one board, replacing any previous /status message.
			b.replaceIdleStatusBoard(chatID, replyToID, "📊 Karen Status Board\n\nNo active tasks."+b.queueBoardSuffix())
		}
	case "dl":
		if len(args) == 0 {
			_ = b.sendMessageWithReply(chatID, "Usage: /dl <apple-music-link> [-aac|-atmos|-flac|-ask] [-art] [-nc]", nil, replyToID)
			return
		}

		forceAAC := false
		forceAtmos := false
		forceFlac := false
		forceAsk := false
		forceArt := false
		forceNoCache := false
		forceDryRun := false
		var links []string
		for _, arg := range args {
			switch strings.ToLower(arg) {
			case "-aac", "aac":
				forceAAC = true
			case "-atmos", "atmos":
				forceAtmos = true
			case "-flac", "flac":
				forceFlac = true
			case "-ask", "ask":
				forceAsk = true
			case "-art", "art":
				forceArt = true
			case "-nc", "nc":
				forceNoCache = true
			case "-dryrun", "-dry-run", "dryrun", "dry-run":
				forceDryRun = true
			case "-tgu", "tgu":
				// Telegram is always used; accepted for compatibility.
			default:
				links = append(links, arg)
			}
		}

		switch {
		case forceAAC && forceAtmos:
			_ = b.sendMessageWithReply(chatID, "Pick one codec flag: -aac or -atmos.", nil, replyToID)
			return
		case forceAtmos && forceFlac:
			_ = b.sendMessageWithReply(chatID, "Can't combine -atmos with -flac (Atmos is lossy E-AC-3). Use -atmos or -flac.", nil, replyToID)
			return
		case forceAAC && forceFlac:
			_ = b.sendMessageWithReply(chatID, "Can't combine -aac with -flac (AAC is lossy). Use -aac or -flac.", nil, replyToID)
			return
		case forceAsk && (forceAAC || forceAtmos || forceFlac):
			_ = b.sendMessageWithReply(chatID, "Can't combine -ask with -aac/-atmos/-flac.", nil, replyToID)
			return
		}

		// Seed unset choices from the global admin profile so /dl runs zero-prompt.
		// Explicit command flags ALWAYS win, and never mutate the stored profile.
		forceAAC, forceAtmos, forceFlac, forceAsk = b.applyGlobalProfileDefaults(forceAAC, forceAtmos, forceFlac, forceAsk)

		if len(links) > 1 {
			if forceAsk {
				_ = b.sendMessageWithReply(chatID, "🎛 -ask supports one link at a time.", nil, replyToID)
				return
			}
			b.handleBulkDl(chatID, links, replyToID,
				dlFlags{aac: forceAAC, atmos: forceAtmos, flac: forceFlac, noCache: forceNoCache},
				forceArt)
			return
		}
		var link string
		if len(links) == 1 {
			link = links[0]
		}

		// -art short-circuits everything else: grab only the cover + motion artwork.
		link = resolveAppleMusicURL(link)
		if forceArt {
			b.queueDownloadArtwork(chatID, link, replyToID)
			return
		}

		// Music video URLs are distinct from song/album/playlist; check first.
		mvStorefront, mvID := checkUrlMv(link)
		if mvID != "" {
			b.queueDownloadMvWithReply(chatID, mvStorefront, mvID, replyToID, forceNoCache)
			return
		}

		songStorefront, songID := checkUrlSong(link)
		if songID == "" {
			if albumSF, albumID := checkUrl(link); albumID != "" {
				songStorefront = albumSF
				songID = songIDFromURLParam(link)
			}
		}
		if songID != "" {
			songStorefront = resolveStorefront(songStorefront)
			if forceAsk {
				go b.promptAskQuality(chatID, "song", songStorefront, songID, replyToID, forceNoCache)
				return
			}
			b.queueDownloadSongWithReply(chatID, songStorefront, songID, replyToID, forceAAC, forceAtmos, forceFlac, forceNoCache)
			return
		}

		albumStorefront, albumID := checkUrl(link)
		if albumID != "" {
			albumStorefront = resolveStorefront(albumStorefront)
			if forceAsk {
				go b.promptAskQuality(chatID, "album", albumStorefront, albumID, replyToID, forceNoCache)
				return
			}
			b.enqueueAlbumDownload(chatID, albumStorefront, albumID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, forceNoCache)
			return
		}

		playlistStorefront, playlistID := checkUrlPlaylist(link)
		if playlistID != "" {
			playlistStorefront = resolveStorefront(playlistStorefront)
			if forceAsk {
				go b.promptAskQuality(chatID, "playlist", playlistStorefront, playlistID, replyToID, forceNoCache)
				return
			}
			b.enqueuePlaylistDownload(chatID, playlistStorefront, playlistID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, forceNoCache)
			return
		}

		stationStorefront, stationID := checkUrlStation(link)
		if stationID != "" {
			stationStorefront = resolveStorefront(stationStorefront)
			if forceAsk {
				go b.promptAskQuality(chatID, "station", stationStorefront, stationID, replyToID, forceNoCache)
				return
			}
			b.enqueueStationDownload(chatID, stationStorefront, stationID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, forceNoCache)
			return
		}

		artistStorefront, artistID := checkUrlArtist(link)
		if artistID != "" {
			sel := &pendingArtistSel{
				chatID:     chatID,
				storefront: artistStorefront,
				artistID:   artistID,
				link:       link,
				replyToID:  replyToID,
				forceAAC:   forceAAC,
				forceAtmos: forceAtmos,
				forceFlac:  forceFlac,
				forceAsk:   forceAsk,
				noCache:    forceNoCache,
				dryRun:     forceDryRun,
				autoStop:   b.isAutoStopEnabled(),
			}
			if section := artistURLSection(link); section != "" {
				if _, ok := artistScopeFor(section); ok {
					go b.startArtistScope(sel, section)
					return
				}
			}
			b.promptArtistScope(chatID, sel)
			return
		}

		switch {
		case strings.TrimSpace(link) == "":
			_ = b.sendMessageWithReply(chatID, "No Apple Music link found. Paste a music.apple.com URL after /dl (flags like -aac/-atmos/-flac can go before or after it).", nil, replyToID)
		case !strings.Contains(link, "music.apple.com"):
			_ = b.sendMessageWithReply(chatID, "That doesn't look like an Apple Music link. Copy the share URL from the Apple Music app — it should start with music.apple.com.", nil, replyToID)
		default:
			_ = b.sendMessageWithReply(chatID, "Couldn't recognize that Apple Music link. Supported: songs, albums, playlists, stations, artists, and music videos.", nil, replyToID)
		}
	case "check":
		if len(args) == 0 {
			_ = b.sendMessageWithReply(chatID, "Usage: /check <apple-music-link> (album, playlist, song, music video, or artist).", nil, replyToID)
			return
		}
		go b.handleCount(chatID, args[0], replyToID)
	case "search":
		query := strings.TrimSpace(strings.Join(args, " "))
		if query == "" {
			_ = b.sendMessageWithReply(chatID, "Usage: /search <song, artist, album, or playlist name>", nil, replyToID)
			return
		}
		b.promptSearchType(chatID, query, replyToID)
	case "purge", "clean", "delete":
		b.sendPurgeMenu(chatID, replyToID)
	case "resume":
		b.handleResumeCommand(chatID, replyToID)
	case "sys":
		go b.handleSysStatus(chatID, replyToID)
	case "logs":
		go b.handleLogsCommand(chatID, args, replyToID)
	case "stopall":
		b.cancelAllTasks(chatID, replyToID)
	case "restart":
		go b.adminRestart(chatID, replyToID)
	default:
		// Silently ignore unknown commands
	}
}

func (b *TelegramBot) effectiveConfig() structs.ConfigSet {
	cfg := Config
	if b != nil && b.hasGlobalPrefs() {
		p := b.getGlobalPrefs()
		applyPrefsToConfig(&cfg, &p)
	}
	return cfg
}

func (b *TelegramBot) effectiveLanguage() string {
	if b != nil {
		if lang := strings.TrimSpace(b.getGlobalPrefs().Language); lang != "" {
			return lang
		}
	}
	return Config.Language
}

func (b *TelegramBot) searchLanguage() string {
	if b != nil {
		if lang := strings.TrimSpace(b.getGlobalPrefs().Language); lang != "" {
			return lang
		}
	}
	lang := strings.TrimSpace(Config.TelegramSearchLanguage)
	if lang == "" {
		lang = strings.TrimSpace(Config.Language)
	}
	return lang
}

func (b *TelegramBot) applyGlobalProfileDefaults(forceAAC, forceAtmos, forceFlac, forceAsk bool) (bool, bool, bool, bool) {
	if b == nil {
		return forceAAC, forceAtmos, forceFlac, forceAsk
	}
	prefs := b.getGlobalPrefs()
	if !forceAAC && !forceAtmos && !forceFlac && !forceAsk {
		switch prefs.Codec {
		case "aac":
			forceAAC = true
		case "atmos":
			forceAtmos = true
		case "flac":
			forceFlac = true
		case "ask":
			forceAsk = true
		}
	}
	return forceAAC, forceAtmos, forceFlac, forceAsk
}

func isPlainSearchQuery(text string) bool {
	if text == "" || strings.HasPrefix(text, "/") {
		return false
	}
	return utf8.RuneCountInString(text) <= 200
}

func isValidSearchKind(kind string) bool {
	switch kind {
	case "song", "album", "artist", "playlist":
		return true
	default:
		return false
	}
}

func (b *TelegramBot) promptSearchType(chatID int64, query string, replyToID int) {
	text := fmt.Sprintf("Search %q in:", query)
	messageID, err := b.sendMessageWithReplyReturn(chatID, text, searchTypeKeyboard(), replyToID)
	if err != nil || messageID == 0 {
		return
	}
	b.setPending(chatID, messageID, "", query, 0, nil, false, replyToID, "")
}

func (b *TelegramBot) handleSearchCallback(cb *CallbackQuery, rest string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID

	if rest == "nop" {
		return ""
	}

	pending, ok := b.getPending(chatID, messageID)
	if !ok {
		_ = b.editMessageText(chatID, messageID, "Search expired. Send your query again.", nil)
		return ""
	}
	if time.Since(pending.CreatedAt) > pendingTTL {
		b.clearPending(chatID, messageID)
		_ = b.editMessageText(chatID, messageID, "Search expired. Send your query again.", nil)
		return ""
	}

	switch {
	case rest == "cancel":
		b.clearPending(chatID, messageID)
		_ = b.editMessageText(chatID, messageID, "Search cancelled.", nil)
		return ""
	case rest == "back":
		if pending.Query == "" {
			return ""
		}
		_ = b.editMessageText(chatID, messageID, fmt.Sprintf("Search %q in:", pending.Query), searchTypeKeyboard())
		b.setPending(chatID, messageID, "", pending.Query, 0, nil, false, pending.ReplyToMessageID, "")
		return ""
	case rest == "artist_scope":
		if pending.Kind != "artist_album" || pending.Query == "" {
			return ""
		}
		b.clearPending(chatID, messageID)
		title := strings.TrimSpace(pending.Title)
		if title == "" {
			title = pending.Query
		}
		_ = b.editMessageText(chatID, messageID, fmt.Sprintf("Selected artist: %s", title), nil)
		forceAAC, forceAtmos, forceFlac, forceAsk := b.applyGlobalProfileDefaults(false, false, false, false)
		sel := &pendingArtistSel{
			chatID:     chatID,
			storefront: Config.Storefront,
			artistID:   pending.Query,
			replyToID:  pending.ReplyToMessageID,
			forceAAC:   forceAAC,
			forceAtmos: forceAtmos,
			forceFlac:  forceFlac,
			forceAsk:   forceAsk,
			autoStop:   b.isAutoStopEnabled(),
		}
		b.promptArtistScope(chatID, sel)
		return ""
	case strings.HasPrefix(rest, "type:"):
		kind := strings.TrimPrefix(rest, "type:")
		if !isValidSearchKind(kind) || pending.Query == "" {
			return ""
		}
		b.renderSearchPage(chatID, messageID, kind, pending.Query, 0, pending.ReplyToMessageID)
		return ""
	}
	return ""
}

func (b *TelegramBot) renderSearchPage(chatID int64, messageID int, kind string, query string, offset int, replyToID int) {
	items, hasNext, err := b.fetchSearchPage(kind, query, offset)
	if err != nil {
		msg := fmt.Sprintf("Search failed: %v", err)
		if isAppleRateLimitErr(err) {
			msg = appleRateLimitUserNotice
		}
		_ = b.editMessageText(chatID, messageID, msg, searchEmptyKeyboard())
		return
	}
	if len(items) == 0 {
		if offset == 0 {
			_ = b.editMessageText(chatID, messageID, fmt.Sprintf("No %ss found for %q.", kind, query), searchEmptyKeyboard())
			b.setPending(chatID, messageID, "", query, 0, nil, false, replyToID, "")
		}
		return
	}
	page := offset/b.searchLimit + 1
	message := apputils.FormatSearchResultsPage(kind, query, page, items)
	markup := buildSearchKeyboard(len(items), page, offset > 0, hasNext, true)
	_ = b.editMessageText(chatID, messageID, message, markup)
	b.setPending(chatID, messageID, kind, query, offset, items, hasNext, replyToID, "")
}

func (b *TelegramBot) fetchSearchPage(kind string, query string, offset int) ([]apputils.SearchResultItem, bool, error) {
	apiType := kind + "s"
	resp, err := ampapi.Search(Config.Storefront, query, apiType, b.searchLanguage(), b.appleToken, b.searchLimit, offset)
	if err != nil {
		return nil, false, err
	}
	items, hasNext := apputils.BuildSearchItems(kind, resp)
	return items, hasNext, nil
}

// handleSelection processes a numbered selection button.
func (b *TelegramBot) handleSelection(chatID int64, messageID int, choice int) string {
	pending, ok := b.getPending(chatID, messageID)
	if !ok {
		_ = b.sendMessage(chatID, "No active selection. Send a song, artist, album, or playlist name (or /search <query>) to search.", nil)
		return ""
	}
	replyToID := pending.ReplyToMessageID
	if time.Since(pending.CreatedAt) > pendingTTL {
		b.clearPending(chatID, messageID)
		_ = b.sendMessageWithReply(chatID, "Selection expired. Please search again.", nil, replyToID)
		return ""
	}
	if choice < 1 || choice > len(pending.Items) {
		_ = b.sendMessageWithReply(chatID, "Selection out of range.", nil, replyToID)
		return ""
	}
	selected := pending.Items[choice-1]
	switch pending.Kind {
	case "song":
		setSearchMeta(selected.ID, selected.Name, selected.Artist)
		forceAAC, forceAtmos, forceFlac, forceAsk := b.applyGlobalProfileDefaults(false, false, false, false)
		if forceAsk {
			go b.promptAskQuality(chatID, "song", Config.Storefront, selected.ID, replyToID, false)
			return ""
		}
		b.queueDownloadSongWithReply(chatID, Config.Storefront, selected.ID, replyToID, forceAAC, forceAtmos, forceFlac, false)
	case "album", "artist_album":
		forceAAC, forceAtmos, forceFlac, forceAsk := b.applyGlobalProfileDefaults(false, false, false, false)
		if forceAsk {
			go b.promptAskQuality(chatID, "album", Config.Storefront, selected.ID, replyToID, false)
			return ""
		}
		b.enqueueAlbumDownload(chatID, Config.Storefront, selected.ID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, false)
	case "playlist":
		forceAAC, forceAtmos, forceFlac, forceAsk := b.applyGlobalProfileDefaults(false, false, false, false)
		if forceAsk {
			go b.promptAskQuality(chatID, "playlist", Config.Storefront, selected.ID, replyToID, false)
			return ""
		}
		b.enqueuePlaylistDownload(chatID, Config.Storefront, selected.ID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, false)
	case "artist":
		b.showArtistAlbums(chatID, selected.ID, selected.Name, replyToID)
	default:
		b.clearPending(chatID, messageID)
	}
	return ""
}

func (b *TelegramBot) showArtistAlbums(chatID int64, artistID string, artistName string, replyToID int) {
	artistName = strings.TrimSpace(artistName)
	if artistName == "" {
		artistName = artistID
	}
	albums, hasNext, err := apputils.FetchArtistAlbums(Config.Storefront, artistID, b.appleToken, b.searchLimit, 0, b.searchLanguage())
	if err != nil {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
			return
		}
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to load artist albums: %v", err), nil, replyToID)
		return
	}
	if len(albums) == 0 {
		_ = b.sendMessageWithReply(chatID, "No albums found for this artist.", nil, replyToID)
		return
	}
	message := apputils.FormatArtistAlbums(artistName, albums)
	messageID, err := b.sendMessageWithReplyReturn(chatID, message, buildArtistAlbumsKeyboard(len(albums), 1, false, hasNext), replyToID)
	if err != nil {
		return
	}
	b.setPending(chatID, messageID, "artist_album", artistID, 0, albums, hasNext, replyToID, artistName)
}

func (b *TelegramBot) handlePage(chatID int64, messageID int, delta int) string {
	pending, ok := b.getPending(chatID, messageID)
	if !ok {
		return ""
	}
	if pending.Query == "" {
		return ""
	}
	newOffset := pending.Offset + delta*b.searchLimit
	if newOffset < 0 {
		return ""
	}
	switch pending.Kind {
	case "song", "album", "artist", "playlist":
		b.renderSearchPage(chatID, messageID, pending.Kind, pending.Query, newOffset, pending.ReplyToMessageID)
	case "artist_album":
		items, hasNext, err := apputils.FetchArtistAlbums(Config.Storefront, pending.Query, b.appleToken, b.searchLimit, newOffset, b.searchLanguage())
		if err != nil {
			msg := fmt.Sprintf("Failed to load artist albums: %v", err)
			if isAppleRateLimitErr(err) {
				msg = appleRateLimitUserNotice
			}
			_ = b.editMessageText(chatID, messageID, msg, nil)
			return ""
		}
		if len(items) == 0 {
			return ""
		}
		page := newOffset/b.searchLimit + 1
		message := apputils.FormatArtistAlbums(pending.Title, items)
		_ = b.editMessageText(chatID, messageID, message, buildArtistAlbumsKeyboard(len(items), page, newOffset > 0, hasNext))
		b.setPending(chatID, messageID, pending.Kind, pending.Query, newOffset, items, hasNext, pending.ReplyToMessageID, pending.Title)
	}
	return ""
}

// resolveFormat returns the delivery format for a download from explicit flags
// or the global profile, falling back to defaultTelegramFormat.
func (b *TelegramBot) resolveFormat(forceAAC, forceAtmos, forceFlac bool) string {
	switch {
	case forceFlac:
		return telegramFormatFlac
	case forceAtmos:
		return telegramFormatAtmos
	case forceAAC:
		return telegramFormatAac
	}
	if b != nil {
		switch b.getGlobalPrefs().Codec {
		case "flac":
			return telegramFormatFlac
		case "atmos":
			return telegramFormatAtmos
		case "aac":
			return telegramFormatAac
		case "alac":
			return telegramFormatAlac
		}
	}
	return defaultTelegramFormat
}

func (b *TelegramBot) currentCacheTier(forceAAC, forceAtmos, forceFlac bool) string {
	if forceAAC || forceAtmos || b == nil {
		return ""
	}
	q := b.getGlobalPrefs().Quality
	if q == "redbook" || q == "hires" {
		return q
	}
	return ""
}

func (b *TelegramBot) queueDownloadSongWithReply(chatID int64, storefront string, songID string, replyToID int, forceAAC bool, forceAtmos bool, forceFlac bool, noCache bool) {
	if songID == "" {
		_ = b.sendMessage(chatID, "Song ID is empty.", nil)
		return
	}
	storefront = resolveStorefront(storefront)
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	tier := b.currentCacheTier(forceAAC, forceAtmos, forceFlac)
	// --no-cache bypasses the file_id cache so the track is genuinely re-ripped.
	if !noCache && b.trySendCachedTrack(chatID, replyToID, songID, format, tier) {
		return
	}
	spec := &transferSpec{
		kind:     "song",
		sourceID: songID,
		params: TransferParams{
			Storefront: storefront,
			ForceAAC:   forceAAC,
			ForceAtmos: forceAtmos,
			ForceFlac:  forceFlac,
			NoCache:    noCache,
			Single:     true,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, 0, true, format, transferModeTelegramIndividual, "", noCache, spec, func(rs *RipState) {
		if forceAtmos {
			rs.Atmos = true
		}
	}, func(ctx context.Context) error {
		return ripSong(songID, b.appleToken, storefront, forceAAC, ctx)
	}, nil)
}

func (b *TelegramBot) queueInlineSongDownload(chatID int64, songID string, inlineMessageID string) {
	if songID == "" {
		_ = b.sendMessage(chatID, "Song ID is empty.", nil)
		return
	}
	forceAAC, forceAtmos, forceFlac, _ := b.applyGlobalProfileDefaults(false, false, false, false)
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	tier := b.currentCacheTier(forceAAC, forceAtmos, forceFlac)
	if inlineMessageID != "" && b.tryEditInlineCachedTrack(inlineMessageID, songID, format, tier) {
		return
	}
	uploadChatID := chatID
	if inlineMessageID != "" {
		if b.cacheChatID == 0 {
			_ = b.editInlineMessageText(inlineMessageID, "Preparing audio failed: telegram-cache-chat-id is not set.")
			return
		}
		uploadChatID = b.cacheChatID
	}
	after := func() {
		if inlineMessageID == "" {
			return
		}
		if b.tryEditInlineCachedTrack(inlineMessageID, songID, format, tier) {
			return
		}
		_ = b.editInlineMessageText(inlineMessageID, "Download failed. Please check bot logs or cache chat permissions.")
	}
	ok := b.enqueueDownloadWithAfter(uploadChatID, 0, 0, true, format, transferModeTelegramIndividual, "", false, func(ctx context.Context) error {
		if forceAtmos {
			if rs := ripStateFrom(ctx); rs != nil {
				rs.Atmos = true
			}
		}
		return ripSong(songID, b.appleToken, Config.Storefront, forceAAC, ctx)
	}, after)
	if !ok && inlineMessageID != "" {
		_ = b.editInlineMessageText(inlineMessageID, "Download queue is full. Please try again later.")
	}
}

func (b *TelegramBot) queueDownloadAlbumWithReply(chatID int64, storefront string, albumID string, replyToID int, forceAAC bool, forceAtmos bool, forceFlac bool, noCache bool) {
	b.enqueueAlbumDownload(chatID, storefront, albumID, replyToID, 0, transferModeTelegramIndividual, forceAAC, forceAtmos, forceFlac, noCache)
}

func (b *TelegramBot) queueDownloadMvWithReply(chatID int64, storefront string, mvID string, replyToID int, noCache bool) {
	if mvID == "" {
		_ = b.sendMessage(chatID, "Music video ID is empty.", nil)
		return
	}
	storefront = resolveStorefront(storefront)
	b.enqueueMvDownload(chatID, storefront, mvID, replyToID, 0, transferModeMv, noCache)
}

// enqueueMvDownload queues a music-video rip for native Telegram video delivery.
func (b *TelegramBot) enqueueMvDownload(chatID int64, storefront string, mvID string, replyToID int, statusMessageID int, transferMode string, noCache bool) {
	storefront = resolveStorefront(storefront)
	saveDir := Config.AlacSaveFolder
	if saveDir == "" {
		saveDir = "."
	}
	spec := &transferSpec{
		kind:     "mv",
		sourceID: mvID,
		params: TransferParams{
			Storefront: storefront,
			NoCache:    noCache,
			Single:     true,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, statusMessageID, true, "", transferMode, "", noCache, spec, nil, func(ctx context.Context) error {
		return mvDownloaderWithRetry(ctx, mvID, saveDir, b.appleToken, storefront, nil, nil)
	}, nil)
}

func (b *TelegramBot) enqueueBulkItem(item bulkItem, fl dlFlags, chatID int64, replyToID int) {
	switch item.kind {
	case "song":
		b.queueDownloadSongWithReply(chatID, item.storefront, item.id, replyToID, fl.aac, fl.atmos, fl.flac, fl.noCache)
	case "album":
		b.enqueueAlbumDownload(chatID, item.storefront, item.id, replyToID, 0, transferModeTelegramIndividual, fl.aac, fl.atmos, fl.flac, fl.noCache)
	case "station":
		b.enqueueStationDownload(chatID, item.storefront, item.id, replyToID, 0, transferModeTelegramIndividual, fl.aac, fl.atmos, fl.flac, fl.noCache)
	case "mv":
		b.enqueueMvDownload(chatID, item.storefront, item.id, replyToID, 0, transferModeMv, fl.noCache)
	}
}

// handleBulkDl handles a /dl command carrying two or more links.
func (b *TelegramBot) handleBulkDl(chatID int64, links []string, replyToID int, fl dlFlags, forceArt bool) {
	if forceArt {
		_ = b.sendMessageWithReply(chatID, "🎨 -art isn't supported with bulk /dl. Send artwork links one at a time.", nil, replyToID)
		return
	}

	var eligible []bulkItem
	skipped := 0
	for _, raw := range links {
		link := resolveAppleMusicURL(raw)
		if st, mvID := checkUrlMv(link); mvID != "" {
			eligible = append(eligible, bulkItem{kind: "mv", id: mvID, storefront: st})
			continue
		}
		if st, songID := checkUrlSong(link); songID != "" {
			eligible = append(eligible, bulkItem{kind: "song", id: songID, storefront: st})
			continue
		}
		if st, albumID := checkUrl(link); albumID != "" {
			if songID := songIDFromURLParam(link); songID != "" {
				eligible = append(eligible, bulkItem{kind: "song", id: songID, storefront: st})
			} else {
				eligible = append(eligible, bulkItem{kind: "album", id: albumID, storefront: st})
			}
			continue
		}
		if st, stationID := checkUrlStation(link); stationID != "" {
			eligible = append(eligible, bulkItem{kind: "station", id: stationID, storefront: st})
			continue
		}
		skipped++ // playlist, artist, or unrecognized
	}

	if len(eligible) == 0 {
		_ = b.sendMessageWithReply(chatID, "No bulk-eligible links found. Bulk /dl supports songs, albums, music videos, and stations — send playlists or artists one at a time.", nil, replyToID)
		return
	}

	for _, it := range eligible {
		b.enqueueBulkItem(it, fl, chatID, replyToID)
	}

	if skipped > 0 {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("📦 Bulk: %d skipped (playlist/artist/unrecognized — send individually).", skipped), nil, replyToID)
	}
}

// pendingArtistSel is an open artist-scope selector prompt: everything needed to
// start (or schedule) a scoped rip once the user taps a button.
type pendingArtistSel struct {
	chatID          int64
	storefront      string
	artistID        string
	link            string
	replyToID       int
	forceAAC        bool
	forceAtmos      bool
	forceFlac       bool
	forceAsk        bool
	noCache         bool
	dryRun          bool
	dryRunTouched   bool
	autoStop        bool
	autoStopTouched bool
	createdAt       time.Time
}

func artistScopePromptText(sel *pendingArtistSel) string {
	text := "Which part of this artist's catalog?"
	if sel.dryRun {
		text += "\n🧪 Dry run is On — the selected scope will only list items (no downloads)."
	}
	if sel.autoStop {
		if sel.dryRun {
			text += "\n🛑 Auto-stop is skipped during dry runs."
		} else {
			text += fmt.Sprintf("\n🛑 Codespace will shut down %s after the queue finishes.", codespaceGraceLabel())
		}
	}
	return text
}

// buildArtistScopeKeyboard renders the scope selector for an artist link.
func buildArtistScopeKeyboard(dryRun, autoStop bool) InlineKeyboardMarkup {
	dryLabel, dryStyle := "🧪 Dry run: Off", ""
	if dryRun {
		dryLabel, dryStyle = "🧪 Dry run: On", "success"
	}
	stopLabel, stopStyle := "🛑 Auto-stop: Off", ""
	if autoStop {
		stopLabel, stopStyle = "🛑 Auto-stop: On", "success"
	}
	return InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{
		{{Text: "🎼 Entire discography", CallbackData: "artsel:all", Style: "primary"}},
		{
			{Text: "💿 Full albums", CallbackData: "artsel:full-albums"},
			{Text: "🎵 Singles & EPs", CallbackData: "artsel:singles"},
		},
		{
			{Text: "⭐ Essential albums", CallbackData: "artsel:featured-albums"},
			{Text: "🗂 Compilations", CallbackData: "artsel:compilation-albums"},
		},
		{{Text: "📺 Music videos", CallbackData: "artsel:music-videos"}},
		{
			{Text: dryLabel, CallbackData: "artsel:toggle-dry-run", Style: dryStyle},
			{Text: stopLabel, CallbackData: "artsel:toggle-autostop", Style: stopStyle},
		},
		{{Text: "❌ Cancel", CallbackData: "artsel:cancel", Style: "danger"}},
	}}
}

// promptArtistScope sends the scope selector and records the pending selection
// keyed by chatID:messageID (owner-guarded on tap).
func (b *TelegramBot) promptArtistScope(chatID int64, sel *pendingArtistSel) {
	sel.createdAt = time.Now()
	if !sel.dryRun {
		prefs := b.getGlobalPrefs()
		if prefs.ArtistDryRun != nil && *prefs.ArtistDryRun {
			sel.dryRun = true
		}
	}
	messageID, err := b.sendMessageWithReplyReturn(chatID, artistScopePromptText(sel), buildArtistScopeKeyboard(sel.dryRun, sel.autoStop), sel.replyToID)
	if err != nil || messageID == 0 {
		return
	}
	b.artistSelMu.Lock()
	if b.pendingArtistSels == nil {
		b.pendingArtistSels = make(map[string]*pendingArtistSel)
	}
	now := time.Now()
	for k, v := range b.pendingArtistSels {
		if now.Sub(v.createdAt) > pendingTTL {
			delete(b.pendingArtistSels, k)
		}
	}
	for len(b.pendingArtistSels) >= 500 {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range b.pendingArtistSels {
			if oldestKey == "" || v.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.createdAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(b.pendingArtistSels, oldestKey)
	}
	b.pendingArtistSels[profileKey(chatID, messageID)] = sel
	b.artistSelMu.Unlock()
}

// handleArtistScope processes a scope-selector tap and queues the chosen scope.
func (b *TelegramBot) handleArtistScope(cb *CallbackQuery, choice string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID
	key := profileKey(chatID, messageID)

	if choice == "toggle-dry-run" || choice == "toggle-autostop" {
		b.artistSelMu.Lock()
		sel, ok := b.pendingArtistSels[key]
		if !ok {
			b.artistSelMu.Unlock()
			return ""
		}
		if time.Since(sel.createdAt) > pendingTTL {
			delete(b.pendingArtistSels, key)
			b.artistSelMu.Unlock()
			_ = b.editMessageText(chatID, messageID, "Selection expired — send the artist link again.", nil)
			return ""
		}
		var alert string
		if choice == "toggle-dry-run" {
			sel.dryRun = !sel.dryRun
			sel.dryRunTouched = true
		} else {
			if !sel.autoStop && (codespaceName() == "" || ghStopToken() == "") {
				alert = "GH_STOP_TOKEN or CODESPACE_NAME is missing."
			} else {
				sel.autoStop = !sel.autoStop
				sel.autoStopTouched = true
			}
		}
		text := artistScopePromptText(sel)
		kb := buildArtistScopeKeyboard(sel.dryRun, sel.autoStop)
		b.artistSelMu.Unlock()
		if alert != "" {
			return alert
		}
		_ = b.editMessageText(chatID, messageID, text, &kb)
		return ""
	}

	b.artistSelMu.Lock()
	sel, ok := b.pendingArtistSels[key]
	if ok {
		delete(b.pendingArtistSels, key)
	}
	b.artistSelMu.Unlock()
	if !ok {
		return ""
	}

	if time.Since(sel.createdAt) > pendingTTL {
		_ = b.editMessageText(chatID, messageID, "Selection expired — send the artist link again.", nil)
		return ""
	}

	if choice == "cancel" {
		_ = b.editMessageText(chatID, messageID, "Cancelled.", nil)
		return ""
	}
	scope, valid := artistScopeFor(choice)
	if !valid {
		_ = b.editMessageText(chatID, messageID, "Unknown option.", nil)
		return ""
	}

	var notes []string
	if sel.dryRun {
		notes = append(notes, "dry run")
		if sel.autoStop && sel.autoStopTouched {
			notes = append(notes, "auto-stop skipped")
		}
	} else if sel.autoStop {
		b.setAutoStop(true)
		notes = append(notes, "auto-stop after")
	} else if sel.autoStopTouched {
		b.setAutoStop(false)
	}

	msg := fmt.Sprintf("Selected: %s.", scope.label)
	if len(notes) > 0 {
		msg = fmt.Sprintf("Selected: %s (%s).", scope.label, strings.Join(notes, ", "))
	}
	_ = b.editMessageText(chatID, messageID, msg, nil)
	go b.startArtistScope(sel, choice)
	return ""
}

// startArtistScope enumerates and queues the chosen artist catalog scope.
func (b *TelegramBot) startArtistScope(sel *pendingArtistSel, section string) {
	queued := b.runArtistRipScoped(sel.chatID, sel.storefront, sel.artistID, section, sel.replyToID, sel.forceAAC, sel.forceAtmos, sel.forceFlac, sel.forceAsk, sel.noCache, sel.dryRun, !sel.dryRunTouched)
	if !queued && sel.autoStop && !sel.dryRun {
		b.setAutoStop(false)
		_ = b.sendMessageWithReply(sel.chatID, "ℹ️ Auto-stop cancelled because nothing was queued.", nil, sel.replyToID)
	}
}

func (b *TelegramBot) enqueueAlbumDownload(chatID int64, storefront string, albumID string, replyToID int, statusMessageID int, transferMode string, forceAAC bool, forceAtmos bool, forceFlac bool, noCache bool) {
	if albumID == "" {
		_ = b.sendMessage(chatID, "Album ID is empty.", nil)
		return
	}
	storefront = resolveStorefront(storefront)
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	spec := &transferSpec{
		kind:     "album",
		sourceID: albumID,
		params: TransferParams{
			Storefront: storefront,
			ForceAAC:   forceAAC,
			ForceAtmos: forceAtmos,
			ForceFlac:  forceFlac,
			NoCache:    noCache,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, statusMessageID, false, format, transferMode, albumID, noCache, spec, func(rs *RipState) {
		if forceAtmos {
			rs.Atmos = true
		}
	}, func(ctx context.Context) error {
		return ripAlbum(albumID, b.appleToken, storefront, "", forceAAC, ctx)
	}, nil)
}

func (b *TelegramBot) enqueuePlaylistDownload(chatID int64, storefront string, playlistID string, replyToID int, statusMessageID int, transferMode string, forceAAC bool, forceAtmos bool, forceFlac bool, noCache bool) {
	if playlistID == "" {
		_ = b.sendMessage(chatID, "Playlist ID is empty.", nil)
		return
	}
	storefront = resolveStorefront(storefront)
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	spec := &transferSpec{
		kind:     "playlist",
		sourceID: playlistID,
		params: TransferParams{
			Storefront: storefront,
			ForceAAC:   forceAAC,
			ForceAtmos: forceAtmos,
			ForceFlac:  forceFlac,
			NoCache:    noCache,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, statusMessageID, false, format, transferMode, playlistID, noCache, spec, func(rs *RipState) {
		if forceAtmos {
			rs.Atmos = true
		}
	}, func(ctx context.Context) error {
		return ripPlaylist(playlistID, b.appleToken, storefront, forceAAC, ctx)
	}, nil)
}

// enqueueStationDownload queues an Apple Music radio/station rip.
func (b *TelegramBot) enqueueStationDownload(chatID int64, storefront string, stationID string, replyToID int, statusMessageID int, transferMode string, forceAAC bool, forceAtmos bool, forceFlac bool, noCache bool) {
	if stationID == "" {
		_ = b.sendMessage(chatID, "Station ID is empty.", nil)
		return
	}
	storefront = resolveStorefront(storefront)
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	spec := &transferSpec{
		kind:     "station",
		sourceID: stationID,
		params: TransferParams{
			Storefront: storefront,
			ForceAAC:   forceAAC,
			ForceAtmos: forceAtmos,
			ForceFlac:  forceFlac,
			NoCache:    noCache,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, statusMessageID, false, format, transferMode, "", noCache, spec, func(rs *RipState) {
		if forceAtmos {
			rs.Atmos = true
		}
		if forceAAC {
			rs.AAC = true
		}
	}, func(ctx context.Context) error {
		return ripStation(stationID, b.appleToken, storefront, ctx)
	}, nil)
}

func (b *TelegramBot) queueDownloadArtwork(chatID int64, link string, replyToID int) {
	_, albumID := checkUrl(link)
	_, playlistID := checkUrlPlaylist(link)
	_, stationID := checkUrlStation(link)
	if albumID == "" && playlistID == "" && stationID == "" {
		_ = b.sendMessageWithReply(chatID, "Artwork extraction supports album, playlist, and station links.", nil, replyToID)
		return
	}
	b.enqueueDownload(chatID, replyToID, 0, true, "", transferModeArt, "", false, func(ctx context.Context) error {
		return ripArtwork(link, b.appleToken, Config.Storefront, ctx)
	})
}

func (b *TelegramBot) enqueueDownload(chatID int64, replyToID int, statusMessageID int, single bool, format string, transferMode string, albumID string, noCache bool, fn func(ctx context.Context) error) {
	_ = b.enqueueDownloadWithAfter(chatID, replyToID, statusMessageID, single, format, transferMode, albumID, noCache, fn, nil)
}

func (b *TelegramBot) enqueueDownloadWithAfter(chatID int64, replyToID int, statusMessageID int, single bool, format string, transferMode string, albumID string, noCache bool, fn func(ctx context.Context) error, after func()) bool {
	return b.enqueueDownloadConfigured(chatID, replyToID, statusMessageID, single, format, transferMode, albumID, noCache, nil, fn, after)
}

func (b *TelegramBot) enqueueDownloadConfigured(chatID int64, replyToID int, statusMessageID int, single bool, format string, transferMode string, albumID string, noCache bool, setupRip func(*RipState), fn func(ctx context.Context) error, after func()) bool {
	return b.enqueueDownloadWithTransfer(chatID, replyToID, statusMessageID, single, format, transferMode, albumID, noCache, nil, setupRip, fn, after)
}

func (b *TelegramBot) enqueueDownloadWithTransfer(chatID int64, replyToID int, statusMessageID int, single bool, format string, transferMode string, albumID string, noCache bool, spec *transferSpec, setupRip func(*RipState), fn func(ctx context.Context) error, after func()) bool {
	taskID := generateTaskID()
	if spec != nil && spec.reuseID != "" {
		taskID = spec.reuseID
	}
	ctx, cancelFn := context.WithCancel(context.Background())
	var prefsCopy *UserPrefs
	if b != nil && b.hasGlobalPrefs() {
		p := b.getGlobalPrefs()
		prefsCopy = &p
	}
	req := &downloadRequest{
		taskID:          taskID,
		transfer:        spec,
		chatID:          chatID,
		replyToID:       replyToID,
		single:          single,
		format:          format,
		transferMode:    transferMode,
		albumID:         albumID,
		noCache:         noCache,
		prefs:           prefsCopy,
		setupRip:        setupRip,
		fn:              fn,
		after:           after,
		ctx:             ctx,
		cancel:          cancelFn,
		statusMessageID: statusMessageID,
	}
	var preCreatedID string
	if spec != nil {
		req.transferID = b.recordTransferQueued(spec, taskID, chatID, replyToID, format, transferMode)
		if spec.reuseID == "" {
			preCreatedID = req.transferID
		}
	}
	b.queueMu.Lock()
	inProgress := b.inProgress
	queueLen := len(b.queuedReqs)
	queueCap := b.queueCap
	if queueCap <= 0 {
		queueCap = defaultQueueSize
	}
	position := queueLen + 1
	if inProgress {
		position++
	}
	if queueLen >= queueCap {
		b.queueMu.Unlock()
		if preCreatedID != "" && b.db != nil {
			_ = b.db.DeleteTransfer(preCreatedID)
		}
		if cancelFn != nil {
			cancelFn()
		}
		_ = b.sendMessageWithReply(chatID, "Download queue is full. Please try again later.", nil, replyToID)
		return false
	}
	b.queuedReqs = append(b.queuedReqs, req)
	b.cancelAutoStopTimer()
	select {
	case b.queueNotify <- struct{}{}:
	default:
	}
	grp := b.chatBoards[chatID]
	b.queueMu.Unlock()

	// A new task was added. Instead of a separate "Queued" message, refresh this
	// chat's combined board — its queue section now lists this task — and resurface
	// it. If nothing is running here, the worker will create the board momentarily.
	if grp != nil {
		grp.relocate(replyToID)
	} else if inProgress || queueLen > 0 {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Queued (ID: %s). Position: %d\nStop: /stop_%s", taskID, position, taskID), nil, replyToID)
	}
	return true
}

func (b *TelegramBot) trySendCachedTrack(chatID int64, replyToID int, trackID string, format string, tier string) bool {
	entry, ok := b.getCachedAudio(trackID, b.maxFileBytes, format, tier)
	if !ok {
		return false
	}
	if entry.FileID != "" {
		b.sendSongCover(chatID, trackID, entry, format, replyToID)
		if err := b.sendAudioByFileID(chatID, entry, 0, trackID); err == nil {
			return true
		}
	}
	if entry.ChatID != 0 && entry.MessageID > 0 && b.mtproto != nil && b.mtproto.IsReady() {
		if entry.FileID == "" {
			b.sendSongCover(chatID, trackID, entry, format, replyToID)
		}
		if err := b.mtproto.DeliverFromDump(context.Background(), entry.ChatID, entry.MessageID, chatID, replyToID); err == nil {
			return true
		}
	}
	b.deleteCachedAudio(trackID, entry.Format, entry.QualityTier, entry.Compressed)
	return false
}

func (b *TelegramBot) sendSongCover(chatID int64, trackID string, entry CachedAudio, format string, replyToID int) {
	if b == nil || trackID == "" {
		return
	}
	resp, err := ampapi.GetSongResp(Config.Storefront, trackID, b.searchLanguage(), b.appleToken)
	if err != nil {
		fmt.Printf("[cover] sendSongCover: GetSongResp failed for %s: %v\n", trackID, err)
		return
	}
	if resp == nil || len(resp.Data) == 0 {
		fmt.Printf("[cover] sendSongCover: empty song response for %s\n", trackID)
		return
	}
	data := resp.Data[0]
	artworkURL := strings.TrimSpace(data.Attributes.Artwork.URL)
	if artworkURL == "" {
		fmt.Printf("[cover] sendSongCover: empty artwork URL for %s\n", trackID)
		return
	}
	artist := strings.TrimSpace(data.Attributes.ArtistName)
	if artist == "" {
		artist = entry.Performer
	}
	albumName := strings.TrimSpace(data.Attributes.AlbumName)
	if albumName == "" {
		albumName = entry.AlbumName
	}
	if albumName == "" {
		albumName = strings.TrimSpace(data.Attributes.Name)
	}
	b.sendCollectionCover(chatID, &collectionMeta{
		artworkURL:  artworkURL,
		artist:      artist,
		name:        albumName,
		releaseDate: strings.TrimSpace(data.Attributes.ReleaseDate),
	}, format, 1, replyToID)
}

func (b *TelegramBot) tryEditInlineCachedTrack(inlineMessageID string, trackID string, format string, tier string) bool {
	if inlineMessageID == "" {
		return false
	}
	entry, ok := b.getCachedAudio(trackID, b.maxFileBytes, format, tier)
	if !ok {
		return false
	}
	if err := b.editInlineMessageAudio(inlineMessageID, entry, trackID); err != nil {
		fmt.Println("edit inline audio failed:", err)
		return false
	}
	return true
}

type collectionMeta struct {
	trackIDs    []string
	artworkURL  string
	artist      string
	name        string
	releaseDate string
	isPlaylist  bool
}

type playlistCollectionKey struct{}

func (b *TelegramBot) sendCollectionCover(chatID int64, m *collectionMeta, format string, totalTracks, replyToID int) {
	if m == nil || strings.TrimSpace(m.artworkURL) == "" {
		fmt.Printf("[cover] sendCollectionCover: empty artwork URL for %q\n", func() string {
			if m == nil {
				return ""
			}
			return m.name
		}())
		return
	}
	dir, err := os.MkdirTemp("", "karencover")
	if err != nil {
		fmt.Printf("[cover] sendCollectionCover: mkdir temp failed: %v\n", err)
		return
	}
	defer os.RemoveAll(dir)
	cfg := b.effectiveConfig()
	coverPath, err := writeCoverWithConfig(&cfg, dir, "cover", m.artworkURL)
	if err != nil || coverPath == "" {
		fmt.Printf("[cover] sendCollectionCover: download failed for %q: %v\n", m.name, err)
		return
	}
	b.sendCoverWithPref(chatID, coverPath, buildCachedCoverCaption(m, format, totalTracks), replyToID)
}

func (b *TelegramBot) sendCoverWithPref(chatID int64, coverPath, caption string, replyToID int) {
	sendAsDoc := func() error {
		err := b.sendDocumentFile(chatID, coverPath, filepath.Base(coverPath), replyToID, nil, "")
		if err != nil {
			return err
		}
		if strings.TrimSpace(caption) != "" {
			_ = b.sendMessageWithReply(chatID, caption, nil, replyToID)
		}
		return nil
	}

	if b != nil && b.getGlobalPrefs().CoverDelivery == "document" {
		if err := sendAsDoc(); err == nil {
			return
		} else {
			fmt.Printf("[cover] document delivery failed for %s: %v — falling back to photo\n", filepath.Base(coverPath), err)
		}
	}

	photoPath, cleanup, prepErr := prepareTelegramPhoto(coverPath)
	if prepErr != nil {
		fmt.Printf("[cover] prepareTelegramPhoto failed for %s: %v — trying document fallback\n", filepath.Base(coverPath), prepErr)
		if derr := sendAsDoc(); derr != nil {
			fmt.Printf("[cover] document fallback failed for %s: %v\n", filepath.Base(coverPath), derr)
		}
		return
	}
	defer cleanup()

	if err := b.sendPhotoWithReply(chatID, photoPath, caption, replyToID); err != nil {
		fmt.Printf("[cover] sendPhoto failed for %s: %v — trying document fallback\n", filepath.Base(coverPath), err)
		if derr := sendAsDoc(); derr != nil {
			fmt.Printf("[cover] document fallback failed for %s: %v\n", filepath.Base(coverPath), derr)
		}
	}
}

func buildCachedCoverCaption(m *collectionMeta, format string, totalTracks int) string {
	if m.isPlaylist {
		return buildPlaylistCoverCaption(m.name, totalTracks)
	}
	lines := []string{}
	if m.artist != "" {
		lines = append(lines, fmt.Sprintf("Artist : %s", m.artist))
	}
	if m.name != "" {
		lines = append(lines, fmt.Sprintf("Album : %s", m.name))
	}
	if !m.isPlaylist && m.releaseDate != "" {
		lines = append(lines, fmt.Sprintf("Release Date : %s", formatReleaseDate(m.releaseDate)))
	}
	lines = append(lines, fmt.Sprintf("Total Tracks : %d", totalTracks))
	lines = append(lines, fmt.Sprintf("Quality : %s", cachedQualityLabel(format)))
	return strings.Join(lines, "\n")
}

// formatReleaseDate formats an Apple Music release date (e.g. "YYYY-MM-DD"
// or RFC3339) as "dd-mm-yyyy", falling back to the trimmed raw string for
// partial ("YYYY-MM", "YYYY") or unrecognized values.
func formatReleaseDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("02-01-2006")
		}
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.Format("02-01-2006")
		}
	}
	return s
}

// cachedQualityLabel maps a rip format to the quality tier shown on a cached cover.
func cachedQualityLabel(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "alac", "flac", "lossless":
		return "Lossless"
	case "atmos":
		return "Dolby Atmos"
	case "aac":
		return "AAC"
	}
	if strings.TrimSpace(format) == "" {
		return "Unknown"
	}
	return strings.ToUpper(format)
}

const (
	appleRateLimitUserNotice     = "⚠️ Apple Music is returning Too Many Requests (429). Please stop sending download/search requests for a few minutes and try again later."
	appleRateLimitNoticeCooldown = 30 * time.Second
)

func isAppleRateLimitErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ampapi.ErrRateLimited) {
		return true
	}
	return isAppleRateLimitMessage(err.Error())
}

func (b *TelegramBot) sendAppleRateLimitNotice(chatID int64, replyToID int) {
	if b == nil || chatID == 0 {
		return
	}
	b.rateLimitMu.Lock()
	if b.rateLimitNotice == nil {
		b.rateLimitNotice = make(map[int64]time.Time)
	}
	if last, ok := b.rateLimitNotice[chatID]; ok && time.Since(last) < appleRateLimitNoticeCooldown {
		b.rateLimitMu.Unlock()
		return
	}
	b.rateLimitNotice[chatID] = time.Now()
	b.rateLimitMu.Unlock()
	_ = b.sendMessageWithReply(chatID, appleRateLimitUserNotice, nil, replyToID)
}

// friendlyTaskError turns an internal error into a concise, user-facing one-liner
// for the status board. Cancellation reads as "Cancelled"; everything else is
// trimmed to a single capped line so raw ffmpeg/mp4decrypt stderr and segment URLs
// don't spill into the chat. The full error is still logged for debugging.
func friendlyTaskError(prefix string, err error) string {
	if err == nil {
		return prefix
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "⛔ Cancelled."
	}
	if isAppleRateLimitErr(err) {
		return "❌ " + prefix + ": Apple rate limit (429 Too Many Requests) — please stop sending requests and wait a few minutes."
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.IndexAny(msg, "\n\r"); i >= 0 {
		msg = strings.TrimSpace(msg[:i]) // first line only — drop multi-line stderr dumps
	}
	const maxLen = 180
	if len(msg) > maxLen {
		msg = msg[:maxLen] + "…"
	}
	if msg == "" {
		return "❌ " + prefix + "."
	}
	return "❌ " + prefix + ": " + msg
}

func (b *TelegramBot) runDownload(req *downloadRequest) {
	// Last-resort safety net: a panic on the single-track/song/MV path (which does
	// not go through the per-track recover in main.go) must not take the whole bot
	// down with it. The per-rip cleanup defers below still run during the unwind.
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("runDownload panic recovered (chat %d): %v\n", req.chatID, r)
		}
	}()
	chatID := req.chatID
	fn := req.fn
	single := req.single
	replyToID := req.replyToID
	format := req.format
	transferMode := req.transferMode

	if req.ctx != nil && req.ctx.Err() != nil {
		b.setTransferStatus(req.transferID, transferStatusCancelled, "")
		return
	}

	if err := ensureDiskSpace(Config.AlacSaveFolder, 512<<20); err != nil {
		b.setTransferStatus(req.transferID, transferStatusFailed, err.Error())
		_ = b.sendMessageWithReply(chatID, "Cannot start download: "+err.Error(), nil, replyToID)
		return
	}

	format = normalizeTelegramFormat(format)
	if format == "" {
		format = defaultTelegramFormat
	}
	defer b.cleanupDownloadsIfNeeded()

	// Each rip carries its own RipState through ctx (snapshotted at enqueue time).
	rs := req.rip
	if rs == nil {
		rs = newRipState()
		rs.NoCache = req.noCache
		rs.Song = single
		rs.Prefs = req.prefs
	}
	if req.transferID != "" {
		rs.TransferID = req.transferID
		if req.transfer != nil && (len(req.transfer.skipTrackIDs) > 0 || len(req.transfer.skipAlbumIDs) > 0) {
			rs.setSkipIDs(req.transfer.skipTrackIDs, req.transfer.skipAlbumIDs)
		}
		tid := req.transferID
		rs.setAlbumDoneHook(func(albumID string) {
			b.recordTransferAlbumDone(tid, albumID)
		})
		rs.setTotalPlannedHook(func(total int) {
			b.setTransferTotal(tid, total)
		})
		b.setTransferStatus(tid, transferStatusRunning, "")
	}
	if req.setupRip != nil {
		req.setupRip(rs)
	}
	rctx := withRipState(req.ctx, rs)
	defer rs.releaseAllHeld()

	// Conversion overrides: written to the per-rip state.
	convertAfter := format == telegramFormatFlac
	convertFormat := ""
	if format == telegramFormatFlac {
		convertFormat = telegramFormatFlac
		if _, err := exec.LookPath(Config.FFmpegPath); err != nil {
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("ffmpeg not found at '%s'.", Config.FFmpegPath), nil, replyToID)
			return
		}
	}
	rs.ConvertAfterDownload = convertAfter
	rs.ConvertFormat = convertFormat
	rs.ConvertKeepOriginal = false
	rs.ConvertSkipLossyToLossless = true

	// Register this task into its chat's combined status board (head and sticky
	// borrower stack into one message keyed by chat), retire any idle board left by
	// a previous /status, and ensure the section is removed when this task finishes.
	status, err := b.attachBoard(chatID, replyToID, req)
	if err != nil {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to create status message: %v", err), nil, replyToID)
		return
	}
	defer b.retireBoard(status)

	progressFactory := func(track *task.Track) apputils.ProgressFunc {
		totalTracks := track.TaskTotal
		if single {
			totalTracks = 1
		}
		// releaseTitle: for a playlist use the playlist's own name (otherwise the
		// board would show the first track's album); for albums prefer the album
		// name; fall back to the track's own name for a single-track download.
		releaseTitle := strings.TrimSpace(track.Resp.Attributes.AlbumName)
		if track.PreType == "playlists" && strings.TrimSpace(track.PlaylistData.Attributes.Name) != "" {
			releaseTitle = strings.TrimSpace(track.PlaylistData.Attributes.Name)
		}
		if releaseTitle == "" {
			releaseTitle = track.Resp.Attributes.Name
		}
		return func(phase string, done, total int64) {
			status.UpdateTrack(track.ID, track.Resp.Attributes.Name, releaseTitle, track.WorkerID, track.TaskNum, totalTracks, phase, done, total)
		}
	}
	rs.setProgressFactory(progressFactory)
	defer rs.setProgressFactory(nil)

	// 1-song-at-a-time streaming delivery: for Telegram individual collection rips,
	// upload and delete each track as soon as it finishes downloading/processing
	// instead of holding the whole album on disk until the end.
	if rs != nil && !single && transferMode == transferModeTelegramIndividual {
		var (
			sentCoverDirs     = make(map[string]bool)
			sentAnimPaths     = make(map[string]bool)
			sentPlaylistCover bool
		)
		rs.setTrackHandler(func(tctx context.Context, path string) bool {
			if tctx != nil && tctx.Err() != nil {
				return false
			}
			meta, hasMeta := getDownloadedMeta(tctx, path)
			if meta.PlaylistName != "" {
				if !sentPlaylistCover {
					sentPlaylistCover = true
					b.sendCollectionCover(chatID, &collectionMeta{
						name:       meta.PlaylistName,
						artworkURL: meta.PlaylistArtworkURL,
						isPlaylist: true,
					}, "", meta.PlaylistTrackCount, replyToID)
				}
			} else {
				dir := filepath.Dir(path)
				if !sentCoverDirs[dir] {
					sentCoverDirs[dir] = true
					if coverPath := findCoverFile(dir); coverPath != "" {
						b.sendCoverWithPref(chatID, coverPath, buildCoverCaption(tctx, []string{path}), replyToID)
					}
				}
			}
			for _, p := range rs.snapshotPaths() {
				if isAnimatedArtwork(p) && !sentAnimPaths[p] {
					caption := "Animated Artwork"
					if strings.Contains(filepath.Base(p), "tall") {
						caption = "Animated Artwork (Tall)"
					}
					if err := b.sendVideoWithReply(chatID, p, caption, replyToID); err != nil {
						fmt.Printf("animated artwork send failed for %s: %v\n", filepath.Base(p), err)
					} else {
						sentAnimPaths[p] = true
						rs.removeFlushedFiles([]string{p})
					}
				}
			}
			if isVideoFile(path) {
				ok := b.deliverStreamedVideo(chatID, path, replyToID, status, tctx)
				if ok && rs.TransferID != "" && meta.TrackID != "" {
					b.recordTransferTrackDone(rs.TransferID, meta.TrackID, chatID, 0)
				}
				return ok
			}
			ok, msgID := b.deliverStreamedAudioTrack(chatID, path, format, meta, hasMeta, status, rs, tctx)
			if ok && rs.TransferID != "" && meta.TrackID != "" {
				b.recordTransferTrackDone(rs.TransferID, meta.TrackID, chatID, msgID)
			}
			return ok
		})
	}

	status.Update("Downloading", 0, 0)
	err = fn(rctx)
	if err != nil {
		fmt.Printf("rip failed (chat %d, task %s): %v\n", chatID, req.taskID, err)
		status.UpdateSync(friendlyTaskError("Download failed", err), 0, 0)
		if errors.Is(err, context.Canceled) || rctx.Err() != nil {
			b.setTransferStatus(req.transferID, transferStatusCancelled, "")
		} else if isAppleRateLimitErr(err) {
			// Leave rate-limited transfers resumable instead of failed.
			b.setTransferStatus(req.transferID, transferStatusInterrupted, err.Error())
		} else {
			b.setTransferStatus(req.transferID, transferStatusFailed, err.Error())
		}
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
		}
		return
	}

	rs.setProgressFactory(nil)
	if rs.hasRateLimitFailure() {
		b.sendAppleRateLimitNotice(chatID, replyToID)
	}
	if warning := rs.releaseWarningSummary(); warning != "" {
		_ = b.sendMessageWithReply(chatID, "⚠️ Release incomplete after the automatic retry:\n"+warning, nil, replyToID)
	}

	// remainderPaths holds any tracks not already streamed 1-by-1.
	paths := rs.remainderPaths()
	if rs != nil && rs.streamedTracks() > 0 {
		for _, p := range paths {
			if rctx.Err() != nil {
				status.UpdateSync("Cancelled", 0, 0)
				b.setTransferStatus(req.transferID, transferStatusCancelled, "")
				return
			}
			if isAnimatedArtwork(p) {
				caption := "Animated Artwork"
				if strings.Contains(filepath.Base(p), "tall") {
					caption = "Animated Artwork (Tall)"
				}
				_ = b.sendVideoWithReply(chatID, p, caption, replyToID)
				rs.removeFlushedFiles([]string{p})
				continue
			}
			if isVideoFile(p) {
				if b.deliverStreamedVideo(chatID, p, replyToID, status, rctx) {
					if meta, ok := getDownloadedMeta(rctx, p); ok && rs.TransferID != "" && meta.TrackID != "" {
						b.recordTransferTrackDone(rs.TransferID, meta.TrackID, chatID, 0)
					}
					rs.removeFlushedFiles([]string{p})
				}
				continue
			}
			meta, hasMeta := getDownloadedMeta(rctx, p)
			if ok, msgID := b.deliverStreamedAudioTrack(chatID, p, format, meta, hasMeta, status, rs, rctx); ok {
				if rs.TransferID != "" && meta.TrackID != "" {
					b.recordTransferTrackDone(rs.TransferID, meta.TrackID, chatID, msgID)
				}
				rs.removeFlushedFiles([]string{p})
			}
		}
		status.Stop()
		b.sendDeliverySummaryFromMetas(rctx, chatID, rs.streamedMetaList(), format, replyToID)
		if rctx.Err() != nil {
			b.setTransferStatus(req.transferID, transferStatusCancelled, "")
		} else {
			b.setTransferStatus(req.transferID, transferStatusDone, "")
		}
		return
	}
	ctr := rs.ctr()
	if len(paths) == 0 {
		if rctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			b.setTransferStatus(req.transferID, transferStatusCancelled, "")
			return
		}
		if (rs.skippedCount() > 0 || rs.releasesDone.Load() > 0) && ctr.Error == 0 && ctr.Unavailable == 0 {
			status.UpdateSync("✅ All tracks were already sent before shutdown.", 0, 0)
			b.setTransferStatus(req.transferID, transferStatusDone, "")
			return
		}
		if rs.hasRateLimitFailure() {
			status.UpdateSync("No files were downloaded: Apple rate limit (429 Too Many Requests) — please stop sending requests and wait a few minutes.", 0, 0)
			b.setTransferStatus(req.transferID, transferStatusInterrupted, "Apple rate limit (429)")
			return
		}
		if summary := rs.failureSummary(); summary != "" {
			status.UpdateSync("No files were downloaded: "+summary, 0, 0)
			b.setTransferStatus(req.transferID, transferStatusFailed, summary)
			return
		}
		if ctr.Error > 0 || ctr.Unavailable > 0 {
			msg := fmt.Sprintf("No files were downloaded. Errors: %d, unavailable: %d.", ctr.Error, ctr.Unavailable)
			status.UpdateSync(msg, 0, 0)
			b.setTransferStatus(req.transferID, transferStatusFailed, msg)
			return
		}
		status.UpdateSync("No files were downloaded.", 0, 0)
		b.setTransferStatus(req.transferID, transferStatusFailed, "no files were downloaded")
		return
	}

	switch transferMode {
	case transferModeMv:
		if b.deliverMusicVideo(chatID, paths[0], replyToID, status, rctx) {
			if req.transferID != "" && req.transfer != nil && req.transfer.sourceID != "" {
				b.recordTransferTrackDone(req.transferID, req.transfer.sourceID, chatID, 0)
			}
			b.setTransferStatus(req.transferID, transferStatusDone, "")
		} else if rctx.Err() != nil {
			b.setTransferStatus(req.transferID, transferStatusCancelled, "")
		} else {
			b.setTransferStatus(req.transferID, transferStatusFailed, "music video delivery failed")
		}
	case transferModeArt:
		b.deliverArtwork(chatID, paths, replyToID, status, rctx)
	default:
		if b.deliverTelegramIndividual(chatID, paths, replyToID, format, status, rctx) {
			if req.transferID != "" && single && req.transfer != nil && req.transfer.sourceID != "" {
				b.recordTransferTrackDone(req.transferID, req.transfer.sourceID, chatID, 0)
			}
			b.setTransferStatus(req.transferID, transferStatusDone, "")
		} else if rctx.Err() != nil {
			b.setTransferStatus(req.transferID, transferStatusCancelled, "")
		} else {
			b.setTransferStatus(req.transferID, transferStatusFailed, "delivery failed")
		}
	}
}

func (b *TelegramBot) deliverStreamedVideo(chatID int64, path string, replyToID int, status *DownloadStatus, ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if err := b.sendVideoFileMTProto(chatID, path, replyToID, status, ctx); err == nil {
		return true
	} else if errors.Is(err, context.Canceled) {
		return false
	}
	return false
}

func (b *TelegramBot) deliverStreamedAudioTrack(chatID int64, path, format string, meta AudioMeta, hasMeta bool, status *DownloadStatus, rs *RipState, ctx context.Context) (bool, int) {
	if ctx != nil && ctx.Err() != nil {
		return false, 0
	}
	phase := "Uploading"
	if total := rs.plannedTrackTotal(); total > 1 {
		phase = fmt.Sprintf("Uploading %d/%d", rs.streamedTracks()+1, total)
	}
	if b.mtproto != nil && b.mtproto.IsReady() {
		ok, msgID, _ := b.deliverSingleTrackWithPhaseMsgID(chatID, path, 0, format, meta, hasMeta, phase, status, ctx)
		return ok, msgID
	}
	if info, err := os.Stat(path); err == nil && info.Size() <= b.maxFileBytes {
		if err := b.sendAudioFile(ctx, chatID, path, 0, status, format); err == nil {
			return true, 0
		}
	}
	return false, 0
}

// deliverTelegramIndividual uploads tracks one at a time as standalone audio
// messages via MTProto with cover art (ungrouped, never batched into a media group).
func (b *TelegramBot) deliverTelegramIndividual(chatID int64, paths []string, replyToID int, format string, status *DownloadStatus, ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		status.UpdateSync("Cancelled", 0, 0)
		return false
	}
	if b.mtproto == nil || !b.mtproto.IsReady() {
		// Fallback: try Bot API sendAudioFile for small files.
		b.deliverTelegramIndividualFallback(chatID, paths, replyToID, format, status, ctx)
		return ctx == nil || ctx.Err() == nil
	}

	sentAny := false
	var lastErr error
	// Send cover art as standalone photo with album info
	b.sendDownloadedCollectionCover(ctx, chatID, paths, replyToID)

	// Send animated artwork as labeled videos right after the cover photo,
	// then exclude them from the regular track delivery.
	var remaining []string
	for _, p := range paths {
		if isAnimatedArtwork(p) {
			caption := "Animated Artwork"
			if strings.Contains(filepath.Base(p), "tall") {
				caption = "Animated Artwork (Tall)"
			}
			if err := b.sendVideoWithReply(chatID, p, caption, replyToID); err != nil {
				lastErr = err
				fmt.Printf("animated artwork send failed for %s: %v\n", filepath.Base(p), err)
			} else {
				sentAny = true
			}
			continue
		}
		remaining = append(remaining, p)
	}
	paths = remaining

	// Music videos that land inside an album/playlist rip (e.g. a playlist that mixes
	// songs and MVs) must go out as native Telegram video, not as an audio message —
	// otherwise Telegram tags the .mp4 with an audio attribute and plays it as a song.
	// Partition them out and send the videos first; the rest go through the audio group.
	var audioPaths []string
	for _, p := range paths {
		if !isVideoFile(p) {
			audioPaths = append(audioPaths, p)
			continue
		}
		if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return false
		}
		if err := b.sendVideoFileMTProto(chatID, p, replyToID, status, ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				status.UpdateSync("Cancelled", 0, 0)
				return false
			}
			lastErr = err
			fmt.Printf("MV delivery failed for %s: %v\n", filepath.Base(p), err)
		} else {
			sentAny = true
		}
	}

	// Send each audio track individually (never grouped via SendMultiMedia).
	for i, path := range audioPaths {
		if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return false
		}
		meta, hasMeta := getDownloadedMeta(ctx, path)
		phase := "Uploading"
		if len(audioPaths) > 1 {
			phase = fmt.Sprintf("Uploading %d/%d", i+1, len(audioPaths))
		}
		if ok, msgID, err := b.deliverSingleTrackWithPhaseMsgID(chatID, path, 0, format, meta, hasMeta, phase, status, ctx); ok {
			sentAny = true
			if rs := ripStateFrom(ctx); rs != nil && rs.TransferID != "" && meta.TrackID != "" {
				b.recordTransferTrackDone(rs.TransferID, meta.TrackID, chatID, msgID)
			}
		} else if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return false
		} else if err != nil {
			lastErr = err
		}
	}

	if sentAny {
		status.Stop()
		b.sendDeliverySummary(ctx, chatID, paths, format, replyToID)
		return true
	}
	b.reportDeliveryFailure(chatID, replyToID, status, lastErr)
	return false
}

// deliverSingleTrackWithPhase sends one track directly to the user via the main
// MTProto client (using phase for the status board).
func (b *TelegramBot) deliverSingleTrackWithPhase(chatID int64, path string, replyToID int, format string, meta AudioMeta, hasMeta bool, phase string, status *DownloadStatus, ctx context.Context) (bool, error) {
	ok, _, err := b.deliverSingleTrackWithPhaseMsgID(chatID, path, replyToID, format, meta, hasMeta, phase, status, ctx)
	return ok, err
}

func (b *TelegramBot) deliverSingleTrackWithPhaseMsgID(chatID int64, path string, replyToID int, format string, meta AudioMeta, hasMeta bool, phase string, status *DownloadStatus, ctx context.Context) (bool, int, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	title := filepath.Base(path)
	performer := ""
	durationSecs := 0
	if hasMeta {
		if meta.Title != "" {
			title = meta.Title
		}
		performer = meta.Performer
		if meta.DurationMillis > 0 {
			durationSecs = int(meta.DurationMillis / 1000)
		}
	}
	thumbPath := ""
	if coverPath := findCoverFile(filepath.Dir(path)); coverPath != "" {
		if tp, err := makeTelegramThumb(coverPath); err == nil {
			thumbPath = tp
			defer os.Remove(tp)
		}
	}
	var sizeBytes int64
	if info, err := os.Stat(path); err == nil {
		sizeBytes = info.Size()
	}
	caption := formatTelegramCaption(sizeBytes, calcBitrateKbps(sizeBytes, meta.DurationMillis), format)

	if b.mtproto != nil && b.mtproto.IsReady() {
		sent, err := b.mtproto.UploadAndSendAudioWithPhaseResult(chatID, path, title, performer, durationSecs, caption, thumbPath, replyToID, phase, status, ctx)
		if err == nil {
			if hasMeta && meta.TrackID != "" && sent.MessageID > 0 {
				actualFmt := format
				if meta.ActualFormat != "" {
					actualFmt = meta.ActualFormat
				}
				tier := ""
				if rs := ripStateFrom(ctx); rs != nil {
					tier = rs.cacheQualityTier()
				}
				b.storeCachedAudio(meta.TrackID, CachedAudio{
					ChatID:         chatID,
					MessageID:      sent.MessageID,
					DocID:          sent.DocID,
					Format:         actualFmt,
					QualityTier:    tier,
					SizeBytes:      sizeBytes,
					BitrateKbps:    calcBitrateKbps(sizeBytes, meta.DurationMillis),
					DurationMillis: meta.DurationMillis,
					Title:          meta.Title,
					Performer:      meta.Performer,
					AlbumName:      meta.AlbumName,
					AlbumID:        meta.AlbumID,
					ISRC:           meta.ISRC,
				})
			}
			return true, sent.MessageID, nil
		} else if ctx != nil && ctx.Err() != nil {
			return false, 0, ctx.Err()
		} else {
			fmt.Printf("direct MTProto upload failed for %s: %v\n", filepath.Base(path), err)
			return false, 0, err
		}
	}
	return false, 0, errors.New("MTProto client not ready")
}

// deliverTelegramIndividualFallback sends tracks via Bot API (limited to maxFileBytes).
func (b *TelegramBot) deliverTelegramIndividualFallback(chatID int64, paths []string, replyToID int, format string, status *DownloadStatus, ctx context.Context) {
	sentAny := false
	var lastErr error
	// Send cover art as standalone photo with album info
	b.sendDownloadedCollectionCover(ctx, chatID, paths, replyToID)
	// Send animated artwork as labeled videos, then exclude from track delivery.
	var remaining []string
	for _, p := range paths {
		if isAnimatedArtwork(p) {
			caption := "Animated Artwork"
			if strings.Contains(filepath.Base(p), "tall") {
				caption = "Animated Artwork (Tall)"
			}
			if err := b.sendVideoWithReply(chatID, p, caption, replyToID); err != nil {
				fmt.Printf("animated artwork send failed for %s: %v\n", filepath.Base(p), err)
			} else {
				sentAny = true
			}
			continue
		}
		remaining = append(remaining, p)
	}
	paths = remaining
	for _, path := range paths {
		if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			lastErr = err
			continue
		}
		if info.Size() <= b.maxFileBytes {
			// Small enough for Bot API
			err = b.sendAudioFile(ctx, chatID, path, 0, status, format)
			if err == nil {
				sentAny = true
				continue
			}
			lastErr = err
			fmt.Printf("Bot API audio upload failed for %s: %v\n", filepath.Base(path), err)
		}

		if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return
		}
	}
	if sentAny {
		status.Stop()
		b.sendDeliverySummary(ctx, chatID, paths, format, replyToID)
		return
	}
	b.reportDeliveryFailure(chatID, replyToID, status, lastErr)
}

// reportDeliveryFailure gives the user a clear terminal message when nothing could be
// delivered, and freezes the status board on a definitive "failed" state (rather than
// leaving a stale "Uploading..." that never resolves). If the failure was a context
// cancellation, it reports that instead of a generic error.
func (b *TelegramBot) reportDeliveryFailure(chatID int64, replyToID int, status *DownloadStatus, lastErr error) {
	if lastErr != nil && errors.Is(lastErr, context.Canceled) {
		if status != nil {
			status.UpdateSync("Cancelled", 0, 0)
		}
		return
	}
	detail := "delivery failed"
	if lastErr != nil {
		detail = lastErr.Error()
	}
	if status != nil {
		status.UpdateSync(fmt.Sprintf("Failed: %s", detail), 0, 0)
		status.Stop()
	}
	_ = b.sendMessageWithReply(chatID, fmt.Sprintf("❌ Upload failed — no files could be delivered.\n%s", detail), nil, replyToID)
}

// isVideoFile reports whether a downloaded path is a music video (or other video)
// rather than an audio track, by extension. Used to route MVs that land inside an
// album/playlist rip to the native-video sender instead of the audio-group path.
func isVideoFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov":
		return true
	}
	return false
}

func isAnimatedArtwork(path string) bool {
	base := filepath.Base(path)
	return base == "square_animated_artwork.mp4" || base == "tall_animated_artwork.mp4"
}

// sendVideoFileMTProto uploads a single video as a native Telegram video (inline player +
// thumbnail) via MTProto, falling back to a document. It does NOT resolve the status board
// — callers decide terminal handling. Returns nil
// once the file is delivered (as video or document), context.Canceled if cancelled mid-send,
// or the last error otherwise (including when MTProto is unavailable or the file is too large).
func (b *TelegramBot) sendVideoFileMTProto(chatID int64, path string, replyToID int, status *DownloadStatus, ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return context.Canceled
	}
	if b.mtproto == nil || !b.mtproto.IsReady() {
		return fmt.Errorf("mtproto not ready")
	}

	var sizeBytes int64
	if info, err := os.Stat(path); err == nil {
		sizeBytes = info.Size()
	}
	// MTProto upload ceiling (~2GB).
	const mtprotoMaxBytes = 2 * 1000 * 1000 * 1024
	if sizeBytes > mtprotoMaxBytes {
		return fmt.Errorf("file exceeds MTProto size ceiling (%d bytes)", sizeBytes)
	}

	// Caption from metadata when available.
	caption := filepath.Base(path)
	durationSecs := 0
	if meta, ok := getDownloadedMeta(ctx, path); ok {
		if meta.Title != "" {
			caption = meta.Title
			if meta.Performer != "" {
				caption = fmt.Sprintf("%s — %s", meta.Performer, meta.Title)
			}
		}
		if meta.DurationMillis > 0 {
			durationSecs = int(meta.DurationMillis / 1000)
		}
	}

	// Best-effort probe + thumbnail; failures are non-fatal (Telegram tolerates zeros).
	width, height, probedDur := probeVideo(ctx, path)
	if probedDur > 0 {
		durationSecs = probedDur
	}
	thumbPath := makeVideoThumb(ctx, path)
	if thumbPath != "" {
		defer os.Remove(thumbPath)
	}

	// Append a video-quality + file-size line to the caption (best-effort; only
	// the parts we actually have are shown).
	var details []string
	if quality := videoQualityLabel(height); quality != "" {
		if width > 0 && height > 0 {
			details = append(details, fmt.Sprintf("%s (%d×%d)", quality, width, height))
		} else {
			details = append(details, quality)
		}
	}
	if sizeBytes > 0 {
		details = append(details, formatBytes(sizeBytes))
	}
	if len(details) > 0 {
		caption = fmt.Sprintf("%s\n%s", caption, strings.Join(details, " · "))
	}

	// Try native video first.
	err := b.mtproto.UploadAndSendVideo(chatID, path, caption, durationSecs, width, height, thumbPath, replyToID, status, ctx)
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return context.Canceled
	}
	fmt.Printf("MV video upload failed: %v. Trying document...\n", err)
	status.Update(fmt.Sprintf("⚠️ Video send failed: %v. Sending as document...", err), 0, 0)

	// Fall back to sending the same file as a document.
	errDoc := b.mtproto.UploadAndSendDocument(chatID, path, filepath.Base(path), caption, replyToID, status, ctx)
	if errDoc == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return context.Canceled
	}
	fmt.Printf("MV document upload failed: %v.\n", errDoc)
	return errDoc
}

// mvBoardTitle derives a human heading for the status board from the MV's recorded
// metadata ("Performer — Title"), falling back to the file's base name (sans
// extension) when no metadata is available. Mirrors the caption logic in
// sendVideoFileMTProto.
func mvBoardTitle(ctx context.Context, path string) string {
	if meta, ok := getDownloadedMeta(ctx, path); ok && meta.Title != "" {
		if meta.Performer != "" {
			return fmt.Sprintf("%s — %s", meta.Performer, meta.Title)
		}
		return meta.Title
	}
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// deliverMusicVideo sends a downloaded music video as a native Telegram video (inline
// player + thumbnail), falling back to a document. The status board is
// always resolved to a terminal state.
func (b *TelegramBot) deliverMusicVideo(chatID int64, path string, replyToID int, status *DownloadStatus, ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		status.UpdateSync("Cancelled", 0, 0)
		return false
	}

	// Give the board a real heading; MV progress flows through status.Update, which
	// never sets releaseTitle, so without this the board reads "Untitled".
	status.SetReleaseTitle(mvBoardTitle(ctx, path))

	var sizeBytes int64
	if info, err := os.Stat(path); err == nil {
		sizeBytes = info.Size()
	}

	// MTProto upload ceiling (~2GB).
	const mtprotoMaxBytes = 2 * 1000 * 1000 * 1024
	if b.mtproto != nil && b.mtproto.IsReady() && (sizeBytes == 0 || sizeBytes <= mtprotoMaxBytes) {
		err := b.sendVideoFileMTProto(chatID, path, replyToID, status, ctx)
		if err == nil {
			status.Stop()
			return true
		}
		if errors.Is(err, context.Canceled) || (ctx != nil && ctx.Err() != nil) {
			status.UpdateSync("Cancelled", 0, 0)
			return false
		}
		b.reportDeliveryFailure(chatID, replyToID, status, err)
		return false
	}
	b.reportDeliveryFailure(chatID, replyToID, status, fmt.Errorf("MV exceeds Telegram limit or MTProto is unavailable"))
	return false
}

// deliverArtwork sends extracted artwork to Telegram: image files as photos and the
// motion artwork (.mp4) as a video. These are small, so the Bot API is sufficient.
// The status board is always resolved to a terminal state.
func (b *TelegramBot) deliverArtwork(chatID int64, paths []string, replyToID int, status *DownloadStatus, ctx context.Context) {
	if ctx != nil && ctx.Err() != nil {
		status.UpdateSync("Cancelled", 0, 0)
		return
	}
	status.UpdateSync("Uploading artwork...", 0, 0)

	// Cover-delivery profile pref: "document" sends still images as a plain file
	// (full quality, no Telegram re-compression) instead of an inline photo.
	preferDoc := false
	if rs := ripStateFrom(ctx); rs != nil && rs.Prefs != nil && rs.Prefs.CoverDelivery == "document" {
		preferDoc = true
	}

	sentAny := false
	var lastErr error
	for _, p := range paths {
		if ctx != nil && ctx.Err() != nil {
			status.UpdateSync("Cancelled", 0, 0)
			return
		}
		caption := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		var err error
		switch strings.ToLower(filepath.Ext(p)) {
		case ".mp4", ".mov", ".m4v":
			err = b.sendVideoWithReply(chatID, p, caption, replyToID)
		case ".jpg", ".jpeg", ".png", ".webp":
			if preferDoc {
				err = b.sendDocumentFile(chatID, p, filepath.Base(p), replyToID, nil, "")
			} else {
				err = b.sendPhotoWithReply(chatID, p, caption, replyToID)
			}
		default:
			err = b.sendPhotoWithReply(chatID, p, caption, replyToID)
		}
		// sendPhoto caps at 10MB and sendVideo at 50MB; a full-res 5000x5000 cover
		// can exceed the photo limit. Fall back to a plain document (≤50MB) so the
		// file is still delivered, just without the inline preview.
		if err != nil {
			fmt.Printf("artwork inline send failed for %s: %v — trying document...\n", filepath.Base(p), err)
			if derr := b.sendDocumentFile(chatID, p, filepath.Base(p), replyToID, nil, ""); derr != nil {
				lastErr = derr
				fmt.Printf("artwork document send failed for %s: %v\n", filepath.Base(p), derr)
			} else {
				sentAny = true
			}
		} else {
			sentAny = true
		}
	}

	if !sentAny {
		b.reportDeliveryFailure(chatID, replyToID, status, lastErr)
		return
	}
	status.Stop()
}

// probeVideo returns the video's width, height, and duration (seconds) via ffprobe.
// Any failure yields zeros — Telegram accepts a video document without these hints.
func probeVideo(ctx context.Context, path string) (width int, height int, durationSecs int) {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height:format=duration",
		"-of", "default=noprint_wrappers=1",
		path).Output()
	if err != nil {
		return 0, 0, 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "width="):
			width, _ = strconv.Atoi(strings.TrimPrefix(line, "width="))
		case strings.HasPrefix(line, "height="):
			height, _ = strconv.Atoi(strings.TrimPrefix(line, "height="))
		case strings.HasPrefix(line, "duration="):
			if f, perr := strconv.ParseFloat(strings.TrimPrefix(line, "duration="), 64); perr == nil {
				durationSecs = int(f)
			}
		}
	}
	return width, height, durationSecs
}

// makeVideoThumb extracts a JPEG thumbnail (~320px wide) from the video for Telegram's
// inline preview. Returns "" if extraction fails; the caller treats a thumb as optional.
func makeVideoThumb(ctx context.Context, path string) string {
	thumb := path + ".thumb.jpg"
	cmd := exec.CommandContext(ctx, Config.FFmpegPath, "-y", "-ss", "1", "-i", path,
		"-frames:v", "1", "-vf", "scale=320:-2", thumb)
	if err := cmd.Run(); err != nil {
		return ""
	}
	if info, err := os.Stat(thumb); err != nil || info.Size() == 0 {
		_ = os.Remove(thumb)
		return ""
	}
	return thumb
}

type downloadFileEntry struct {
	root    string
	path    string
	size    int64
	modTime time.Time
}

func (b *TelegramBot) cleanupDownloadsIfNeeded() {
	roots := downloadSaveFolders(true)
	if len(roots) == 0 {
		return
	}
	var totalSize int64
	var files []downloadFileEntry
	for _, cleanRoot := range roots {
		info, err := os.Stat(cleanRoot)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			fmt.Printf("Download folder check failed for %s: %v\n", cleanRoot, err)
			continue
		}
		if !info.IsDir() {
			continue
		}
		sz, entries, err := scanDownloadFolder(cleanRoot, Config.TelegramCacheFile)
		if err != nil {
			fmt.Printf("Download folder scan failed for %s: %v\n", cleanRoot, err)
			continue
		}
		totalSize += sz
		files = append(files, entries...)
	}
	maxBytes := telegramDownloadMaxBytes()
	if totalSize <= maxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	for _, entry := range files {
		if totalSize <= maxBytes {
			break
		}
		// Never delete a file an active rip is still delivering. The download folder
		// is content-keyed, so one rip's trailing cleanup runs while a *different*
		// concurrent rip is still uploading the same/oldest files — deleting them
		// here is what produced "open …: no such file or directory" mid-upload. A
		// single album can exceed maxBytes (default 22 GB) on its own, so this guard
		// can legitimately leave the folder over the cap until in-flight rips finish;
		// the next cleanup reclaims the space once they release their files.
		if isInUse(entry.path) {
			continue
		}
		if err := os.Remove(entry.path); err != nil {
			continue
		}
		pruneEmptyAncestors(entry.path, entry.root)
		totalSize -= entry.size
	}
}

func scanDownloadFolder(root string, cacheFile string) (int64, []downloadFileEntry, error) {
	var totalSize int64
	entries := []downloadFileEntry{}
	cachePath := ""
	if cacheFile != "" {
		cachePath = filepath.Clean(cacheFile)
	}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if cachePath != "" && filepath.Clean(path) == cachePath {
			return nil
		}
		size := info.Size()
		totalSize += size
		entries = append(entries, downloadFileEntry{
			root:    root,
			path:    path,
			size:    size,
			modTime: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return totalSize, entries, err
	}
	return totalSize, entries, nil
}

// zipTempDir returns a directory on the roomy /downloads bind mount for large
// temporary files (such as compressed FLACs). Empty string falls back to OS temp.
func zipTempDir() string {
	if Config.AlacSaveFolder == "" {
		return ""
	}
	dir := filepath.Dir(Config.AlacSaveFolder)
	if dir == "." || dir == "" {
		return ""
	}
	return dir
}

func (b *TelegramBot) sendAudioFile(ctx context.Context, chatID int64, filePath string, replyToID int, status *DownloadStatus, format string) error {
	format = normalizeTelegramFormat(format)
	if format == "" {
		format = defaultTelegramFormat
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	switch format {
	case telegramFormatFlac:
		if ext != ".flac" {
			return fmt.Errorf("output is not FLAC: %s", filepath.Base(filePath))
		}
	case telegramFormatAlac, telegramFormatAtmos, telegramFormatAac:
		if ext != ".m4a" && ext != ".mp4" {
			return fmt.Errorf("output is not %s: %s", strings.ToUpper(format), filepath.Base(filePath))
		}
	}
	sendPath := filePath
	displayName := filepath.Base(filePath)
	thumbPath := ""
	compressed := false
	meta, hasMeta := getDownloadedMeta(ctx, filePath)
	cleanup := func() {
		if thumbPath != "" {
			_ = os.Remove(thumbPath)
		}
	}
	defer cleanup()

	info, err := os.Stat(sendPath)
	if err != nil {
		return err
	}
	if info.Size() > b.maxFileBytes {
		if format != telegramFormatFlac {
			return fmt.Errorf("ALAC file exceeds the %dMB Telegram limit; re-run /dl with -flac to compress it under the limit, or raise telegram-max-file-mb", b.maxFileBytes/1024/1024)
		}
		if status != nil {
			status.Update("Compressing", 0, 0)
		}
		compressedPath, err := b.compressFlacToSize(sendPath, b.maxFileBytes)
		if err != nil {
			return err
		}
		sendPath = compressedPath
		compressed = true
		defer func() {
			_ = os.Remove(compressedPath)
		}()
		info, err = os.Stat(sendPath)
		if err != nil {
			return err
		}
		if info.Size() > b.maxFileBytes {
			return fmt.Errorf("compressed file still too large: %s", filepath.Base(sendPath))
		}
	}
	file, err := os.Open(sendPath)
	if err != nil {
		return err
	}
	defer file.Close()

	sizeBytes := info.Size()
	durationMillis := int64(0)
	if hasMeta {
		durationMillis = meta.DurationMillis
	}
	bitrateKbps := calcBitrateKbps(sizeBytes, durationMillis)
	if bitrateKbps <= 0 {
		if seconds, err := getAudioDurationSeconds(sendPath); err == nil && seconds > 0 {
			durationMillis = int64(seconds * 1000.0)
			bitrateKbps = calcBitrateKbps(sizeBytes, durationMillis)
		}
	}
	caption := formatTelegramCaption(sizeBytes, bitrateKbps, format)
	if status != nil {
		status.Update("Uploading", 0, 0)
	}
	coverPath := findCoverFile(filepath.Dir(filePath))
	if coverPath != "" {
		if path, err := makeTelegramThumb(coverPath); err != nil {
			fmt.Printf("makeTelegramThumb failed: %v\n", err)
		} else {
			thumbPath = path
		}
	}

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()
	writeErrCh := make(chan error, 1)

	req, err := http.NewRequest("POST", b.apiURL("sendAudio"), pr)
	if err != nil {
		_ = pw.CloseWithError(err)
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", contentType)
	go func() {
		err := func() error {
			if err := writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
				return err
			}
			if caption != "" {
				if err := writer.WriteField("caption", caption); err != nil {
					return err
				}
			}
			if hasMeta {
				if meta.Title != "" {
					if err := writer.WriteField("title", meta.Title); err != nil {
						return err
					}
				}
				if meta.Performer != "" {
					if err := writer.WriteField("performer", meta.Performer); err != nil {
						return err
					}
				}
			}
			part, err := writer.CreateFormFile("audio", displayName)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, file); err != nil {
				return err
			}
			if thumbPath != "" {
				thumbFile, err := os.Open(thumbPath)
				if err == nil {
					defer thumbFile.Close()
					thumbPart, err := writer.CreateFormFile("thumbnail", filepath.Base(thumbPath))
					if err == nil {
						if _, err := io.Copy(thumbPart, thumbFile); err != nil {
							return err
						}
					}
				}
			}
			return writer.Close()
		}()
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		writeErrCh <- err
	}()
	resp, err := b.client.Do(req)
	if err != nil {
		_ = pw.CloseWithError(err)
		writeErr := <-writeErrCh
		if writeErr != nil {
			return writeErr
		}
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	writeErr := <-writeErrCh
	if writeErr != nil {
		return writeErr
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram sendAudio failed: %s", resp.Status)
	}
	apiResp := sendAudioResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram sendAudio error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	if hasMeta && meta.TrackID != "" && apiResp.Result.Audio.FileID != "" {
		tier := ""
		if rs := ripStateFrom(ctx); rs != nil {
			tier = rs.cacheQualityTier()
		}
		actualFmt := format
		if meta.ActualFormat != "" {
			actualFmt = meta.ActualFormat
		}
		b.storeCachedAudio(meta.TrackID, CachedAudio{
			FileID:         apiResp.Result.Audio.FileID,
			FileSize:       apiResp.Result.Audio.FileSize,
			Compressed:     compressed,
			Format:         actualFmt,
			QualityTier:    tier,
			SizeBytes:      sizeBytes,
			BitrateKbps:    bitrateKbps,
			DurationMillis: durationMillis,
			Title:          meta.Title,
			Performer:      meta.Performer,
			AlbumName:      meta.AlbumName,
			AlbumID:        meta.AlbumID,
			ISRC:           meta.ISRC,
			ChatID:         chatID,
			MessageID:      apiResp.Result.MessageID,
		})
	}
	return nil
}

func (b *TelegramBot) sendDocumentFile(chatID int64, filePath string, displayName string, replyToID int, status *DownloadStatus, cacheKey string) error {
	if displayName == "" {
		displayName = filepath.Base(filePath)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	if info.Size() > b.maxFileBytes {
		return fmt.Errorf("ZIP exceeds Telegram limit (%dMB)", b.maxFileBytes/1024/1024)
	}
	if status != nil {
		status.Update("Uploading ZIP", 0, 0)
	}

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()
	writeErrCh := make(chan error, 1)

	req, err := http.NewRequest("POST", b.apiURL("sendDocument"), pr)
	if err != nil {
		_ = pw.CloseWithError(err)
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", contentType)
	go func() {
		err := func() error {
			if err := writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
				return err
			}
			part, err := writer.CreateFormFile("document", displayName)
			if err != nil {
				return err
			}
			file, err := os.Open(filePath)
			if err != nil {
				return err
			}
			defer file.Close()
			if _, err := io.Copy(part, file); err != nil {
				return err
			}
			return writer.Close()
		}()
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		writeErrCh <- err
	}()
	resp, err := b.client.Do(req)
	if err != nil {
		_ = pw.CloseWithError(err)
		writeErr := <-writeErrCh
		if writeErr != nil {
			return writeErr
		}
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	writeErr := <-writeErrCh
	if writeErr != nil {
		return writeErr
	}
	if resp.StatusCode != http.StatusOK {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		return fmt.Errorf("telegram sendDocument failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := sendDocumentResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram sendDocument error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	if cacheKey != "" && apiResp.Result.Document.FileID != "" {
		b.storeCachedDocument(cacheKey, CachedDocument{
			FileID:   apiResp.Result.Document.FileID,
			FileSize: apiResp.Result.Document.FileSize,
		})
	}
	return nil
}

func (b *TelegramBot) sendDocumentByFileID(chatID int64, entry CachedDocument, replyToID int) error {
	if entry.FileID == "" {
		return fmt.Errorf("document file_id is empty")
	}
	payload := map[string]any{
		"chat_id":  chatID,
		"document": entry.FileID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("sendDocument"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		return fmt.Errorf("telegram sendDocument failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := apiResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram sendDocument error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return nil
}

// queueBoardSuffix returns the queued-tasks listing appended to a status board, or
// "" when the queue is empty (so a clean single download shows no queue section).
// It reads the display-only queuedReqs mirror so it never touches the live channel
// (no draining/blocking) even when called every few seconds from the update loop.
// Renders with outline-style symbols to match the active-task board.
// activeBoardsSnapshot returns the live status boards for all running tasks. The
// returned slice is a copy, so callers can iterate without holding queueMu.
func (b *TelegramBot) activeBoardsSnapshot() []*DownloadStatus {
	b.queueMu.Lock()
	defer b.queueMu.Unlock()
	if len(b.activeBoards) == 0 {
		return nil
	}
	boards := make([]*DownloadStatus, 0, len(b.activeBoards))
	for _, s := range b.activeBoards {
		boards = append(boards, s)
	}
	return boards
}

func (b *TelegramBot) queueBoardSuffix() string {
	b.queueMu.Lock()
	reqs := make([]*downloadRequest, len(b.queuedReqs))
	copy(reqs, b.queuedReqs)
	b.queueMu.Unlock()
	if len(reqs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n\n%s Queue · %d waiting", symQueue, len(reqs))
	for i, r := range reqs {
		fmt.Fprintf(&sb, "\n#%d %s · /stop_%s",
			i+1, shortMode(r.transferMode), r.taskID)
	}
	return sb.String()
}

// queueBoardSuffixRich is the Rich-Markdown counterpart of queueBoardSuffix. It
// renders the waiting queue as a small heading + ordered list so the leading
// "#N" can't be mistaken for an H1 heading.
func (b *TelegramBot) queueBoardSuffixRich() string {
	b.queueMu.Lock()
	reqs := make([]*downloadRequest, len(b.queuedReqs))
	copy(reqs, b.queuedReqs)
	b.queueMu.Unlock()
	if len(reqs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n\n### %s Queue · %d waiting\n", symQueue, len(reqs))
	for i, r := range reqs {
		// /stop_<id> stays bare (no code span) so Telegram auto-links it as a
		// tappable command; task IDs are hex, safe from GFM emphasis.
		fmt.Fprintf(&sb, "%d. %s · /stop_%s\n",
			i+1, escapeRichMD(shortMode(r.transferMode)), r.taskID)
	}
	return sb.String()
}

// removeQueuedReqLocked drops a task from the display-only queue mirror.
// The caller must hold queueMu.
func (b *TelegramBot) removeQueuedReqLocked(taskID string) {
	for i, r := range b.queuedReqs {
		if r.taskID == taskID {
			b.queuedReqs = append(b.queuedReqs[:i], b.queuedReqs[i+1:]...)
			return
		}
	}
}

// replaceIdleStatusBoard shows a single idle/queue board, deleting any previous one
// so /status never stacks duplicate messages when no download is running.
func (b *TelegramBot) replaceIdleStatusBoard(chatID int64, replyToID int, text string) {
	b.queueMu.Lock()
	oldID := b.idleStatusMsgID
	oldChat := b.idleStatusChatID
	b.queueMu.Unlock()
	if oldID != 0 {
		_ = b.deleteMessage(oldChat, oldID)
	}
	newID, err := b.sendMessageWithReplyReturn(chatID, text, nil, replyToID)
	if err != nil {
		return
	}
	b.queueMu.Lock()
	b.idleStatusMsgID = newID
	b.idleStatusChatID = chatID
	b.queueMu.Unlock()
}

// progressSample is one (time, bytesDone) point in the rolling speed window.
type progressSample struct {
	at   time.Time
	done int64
}

type trackProgressState struct {
	id           string
	title        string
	number       int
	total        int
	phase        string
	done         int64
	size         int64
	// maxBytes is the high-water mark of every byte count ever seen for this track
	// (max of `done` and `total` across all phases). `size` mirrors only the reported
	// `total`, which stays 0 for the HLS-segment download path and gets clobbered to
	// 0/1 by the post-download Decrypting/Converting sentinels — so it can't be trusted
	// as the final size. maxBytes survives those, giving finishedSizes a real number
	// (and keeping the upload bar's aggregate total honest) while `size` is left alone
	// so the live per-track % stays indeterminate for unknown-total downloads.
	maxBytes     int64
	startedAt    time.Time
	updatedAt    time.Time
	workerID     string
	speedSamples []progressSample
}

// speedWindow is how far back the live speed/ETA readout looks. Computing speed
// over a trailing window (rather than cumulative bytes ÷ phase-elapsed) gives a
// responsive "current rate" that reacts within a few seconds and reads on the
// same basis for a 7 MB audio file and a 300 MB video. Samples are recorded
// in-memory on every progress callback; this does NOT change how often the board
// is edited (still throttled to ≥3s in flush), so it adds zero FloodWait risk.
const speedWindow = 6 * time.Second

type DownloadStatus struct {
	bot   *TelegramBot
	group *chatBoard // chat's combined-message owner (message + edit loop)
	chatID         int64
	taskID         string
	mode           string
	startedAt      time.Time
	phaseStartedAt time.Time
	mu             sync.Mutex
	latestPhase    string
	latestDone     int64
	latestTotal    int64
	dirty          bool
	retired        bool // set once retired (idempotent); guarded by queueMu
	speedSamples   []progressSample
	tracks         map[string]trackProgressState
	finishedTracks int
	// finishedSizes retains the byte size of every track that has completed, so
	// the aggregated progress bar keeps a stable total as active tracks come and
	// go. Without this, the denominator shrinks with each finishing track and
	// done can exceed total (the "30MB / 18MB" overflow bug).
	finishedSizes []int64
	trackTotal    int
	workerLimit   int
	// releaseTitle is captured from the first track's album name (or the track
	// name itself for a single-track download). It's the user-facing heading on
	// the status board, set lazily so the task runner doesn't have to plumb it.
	releaseTitle string
	// single is true for a one-shot track download (--song / direct URL). The
	// renderer uses it to skip the per-track list and show a single-track view.
	single bool

	// Upload-phase accounting. During the "Uploading" phase the per-file byte
	// counter (latestDone/latestTotal) rewinds to 0 for each file, so it can't drive
	// a stable board on its own. uploadDoneBytes is a MONOTONIC running total of
	// bytes pushed across all files; uploadPrevDone is the previous file's counter
	// used to fold per-file deltas into it. Both reset when the upload phase begins.
	// The denominator is the aggregate track size (sum of finishedSizes), since the
	// files being uploaded are exactly the tracks that finished downloading.
	uploadDoneBytes int64
	uploadPrevDone  int64
	uploading       bool
}

// isUploadPhase reports whether a phase string denotes the Telegram upload step. The
// group path tags it "Uploading i/N"; the single/document/video paths use "Uploading".
func isUploadPhase(phase string) bool {
	return strings.HasPrefix(strings.TrimSpace(phase), "Uploading")
}

// newDownloadStatus builds the per-task render/data source. It performs no I/O —
// the owning chatBoard sends and edits the actual Telegram message. attachBoard
// wires the returned status into its chat's group.
func newDownloadStatus(bot *TelegramBot, chatID int64, req *downloadRequest) *DownloadStatus {
	status := &DownloadStatus{
		bot:            bot,
		chatID:         chatID,
		taskID:         req.taskID,
		mode:           req.transferMode,
		startedAt:      req.startedAt,
		phaseStartedAt: req.startedAt,
		tracks:         make(map[string]trackProgressState),
		finishedSizes:  nil,
		workerLimit:    poolSize(),
		single:         req.single,
	}
	if status.workerLimit < 1 {
		status.workerLimit = 1
	}
	return status
}

// chatBoard owns the single live status message for one chat. Every active task in
// the chat is a member; the board renders them stacked (head first, then borrower)
// into one message and edits it from a single 3s loop, so N concurrent tasks never
// produce N messages or N edit streams (the source of the double-edit floodwait risk
// once task-concurrency could run two rips at once). Guarded by mu; the bot's
// chatBoards map is guarded by queueMu.
type chatBoard struct {
	bot        *TelegramBot
	chatID     int64
	editMu     sync.Mutex // serializes Telegram send/edit/delete HTTP calls
	mu         sync.Mutex
	messageID  int
	pinned     bool
	started    bool
	members    []*DownloadStatus
	lastText   string
	lastUpdate time.Time
	updateCh   chan struct{}
	stopCh     chan struct{}
	stopOnce   sync.Once
}

// signal nudges the loop to re-render soon (non-blocking; the loop coalesces).
func (g *chatBoard) signal() {
	if g == nil {
		return
	}
	select {
	case g.updateCh <- struct{}{}:
	default:
	}
}

func (g *chatBoard) stop() {
	if g == nil {
		return
	}
	g.stopOnce.Do(func() { close(g.stopCh) })
}

func (g *chatBoard) loop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-g.updateCh:
			g.flush(false)
		case <-ticker.C:
			g.flush(false)
		case <-g.stopCh:
			return
		}
	}
}

// membersSnapshot copies the live members slice under lock.
func (g *chatBoard) membersSnapshot() []*DownloadStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]*DownloadStatus, len(g.members))
	copy(out, g.members)
	return out
}

// renderCombined builds the plain + rich text for the whole chat: each live member's
// section stacked in registration order, joined by a divider, with the queue listing
// appended exactly once.
func (g *chatBoard) renderCombined() (plain, rich string) {
	members := g.membersSnapshot()
	var pb, rb strings.Builder
	for i, m := range members {
		if i > 0 {
			pb.WriteString("\n\n──────────\n\n")
			rb.WriteString("\n\n---\n\n")
		}
		pb.WriteString(m.RenderSnapshotBare())
		rb.WriteString(m.renderSnapshotBareRich())
	}
	pb.WriteString(g.bot.queueBoardSuffix())
	rb.WriteString(g.bot.queueBoardSuffixRich())
	return pb.String(), rb.String()
}

func (g *chatBoard) isStopped() bool {
	if g == nil {
		return true
	}
	select {
	case <-g.stopCh:
		return true
	default:
		return false
	}
}

// flush re-renders the combined board and edits the chat's single message, with the
// same 3s dedup/throttle the old per-board loop used. On throttle it simply returns;
// the 3s ticker guarantees a follow-up edit, so there's no busy-loop.
func (g *chatBoard) flush(force bool) {
	if g == nil || g.bot == nil {
		return
	}
	g.editMu.Lock()
	defer g.editMu.Unlock()
	if g.isStopped() {
		return
	}
	g.mu.Lock()
	msgID := g.messageID
	lastText := g.lastText
	lastUpdate := g.lastUpdate
	g.mu.Unlock()
	if msgID == 0 {
		return
	}
	plain, rich := g.renderCombined()
	now := time.Now()
	if !force {
		if plain == lastText {
			return
		}
		if now.Sub(lastUpdate) < 3*time.Second {
			return
		}
	}
	if _, err := g.bot.editMessageRich(g.chatID, msgID, rich, plain, nil); err != nil {
		return
	}
	g.mu.Lock()
	g.lastText = plain
	g.lastUpdate = now
	g.mu.Unlock()
}

// relocate deletes the current message and re-sends the combined board at the bottom
// of the chat, so /status and new enqueues resurface a single up-to-date board (no
// stale duplicates). The board is re-sent as a Rich Message so it stays born-rich and
// the loop's live edits remain rich→rich (Bot API 10.1 can't edit a plain re-send into
// rich); a plain send is used only if the rich send is rejected outright.
func (g *chatBoard) relocate(replyToID int) {
	if g == nil || g.bot == nil {
		return
	}
	g.editMu.Lock()
	defer g.editMu.Unlock()
	if g.isStopped() {
		return
	}
	g.mu.Lock()
	started := g.started
	g.mu.Unlock()
	if !started {
		return
	}
	plain, rich := g.renderCombined()
	res, _ := g.bot.sendRichMessage(g.chatID, rich, plain, nil, replyToID)
	newID := res.messageID
	if newID == 0 {
		id, err := g.bot.sendMessageWithReplyReturn(g.chatID, plain, nil, replyToID)
		if err != nil {
			return
		}
		newID = id
	}
	g.mu.Lock()
	oldID := g.messageID
	oldPinned := g.pinned
	g.messageID = newID
	g.pinned = false
	g.lastText = plain
	g.lastUpdate = time.Now()
	g.mu.Unlock()
	if oldID != 0 && oldID != newID {
		if oldPinned {
			_ = g.bot.unpinChatMessage(g.chatID, oldID)
		}
		_ = g.bot.deleteMessage(g.chatID, oldID)
	}
	if err := g.bot.pinChatMessage(g.chatID, newID, true); err != nil {
		fmt.Printf("pinChatMessage failed (chat=%d msg=%d): %v\n", g.chatID, newID, err)
	} else {
		g.mu.Lock()
		if g.messageID == newID {
			g.pinned = true
		}
		g.mu.Unlock()
	}
}

// ensureStarted creates the board's initial Telegram message and launches its
// edit loop if not already started. Serialized by g.editMu so concurrent joiners
// cannot double-send or leave a zombie board with messageID == 0.
func (g *chatBoard) ensureStarted(replyToID int) (alreadyStarted bool, err error) {
	g.editMu.Lock()
	defer g.editMu.Unlock()
	if g.isStopped() {
		return false, fmt.Errorf("board stopped")
	}
	g.mu.Lock()
	if g.started && g.messageID != 0 {
		g.mu.Unlock()
		return true, nil
	}
	g.mu.Unlock()

	res, _ := g.bot.sendRichMessage(g.chatID, "Starting download...", "Starting download...", nil, replyToID)
	msgID := res.messageID
	if msgID == 0 {
		id, perr := g.bot.sendMessageWithReplyReturn(g.chatID, "Starting download...", nil, replyToID)
		if perr != nil {
			return false, perr
		}
		msgID = id
	}
	g.mu.Lock()
	g.messageID = msgID
	g.started = true
	g.mu.Unlock()
	if err := g.bot.pinChatMessage(g.chatID, msgID, true); err != nil {
		fmt.Printf("pinChatMessage failed (chat=%d msg=%d): %v\n", g.chatID, msgID, err)
	} else {
		g.mu.Lock()
		if g.messageID == msgID {
			g.pinned = true
		}
		g.mu.Unlock()
	}
	go g.loop()
	return false, nil
}

// attachBoard registers a task's render source into its chat's combined board,
// creating the board (message + loop) on the first task in the chat and joining the
// existing one otherwise. Returns the per-task DownloadStatus the runner updates.
func (b *TelegramBot) attachBoard(chatID int64, replyToID int, req *downloadRequest) (*DownloadStatus, error) {
	status := newDownloadStatus(b, chatID, req)

	b.queueMu.Lock()
	grp := b.chatBoards[chatID]
	if grp == nil {
		grp = &chatBoard{
			bot:      b,
			chatID:   chatID,
			updateCh: make(chan struct{}, 1),
			stopCh:   make(chan struct{}),
		}
		b.chatBoards[chatID] = grp
	}
	status.group = grp
	grp.mu.Lock()
	grp.members = append(grp.members, status)
	grp.mu.Unlock()
	b.activeBoards[req.taskID] = status
	idleID := b.idleStatusMsgID
	idleChat := b.idleStatusChatID
	b.idleStatusMsgID = 0
	b.queueMu.Unlock()

	if idleID != 0 {
		_ = b.deleteMessage(idleChat, idleID)
	}
	if req.statusMessageID > 0 {
		_ = b.deleteMessage(chatID, req.statusMessageID)
	}

	alreadyStarted, err := grp.ensureStarted(replyToID)
	if err != nil {
		b.queueMu.Lock()
		delete(b.activeBoards, req.taskID)
		grp.mu.Lock()
		for i, m := range grp.members {
			if m == status {
				grp.members = append(grp.members[:i], grp.members[i+1:]...)
				break
			}
		}
		empty := len(grp.members) == 0
		grp.mu.Unlock()
		if empty && b.chatBoards[chatID] == grp {
			delete(b.chatBoards, chatID)
		}
		b.queueMu.Unlock()
		return nil, err
	}
	if alreadyStarted {
		grp.signal()
	}
	return status, nil
}

// retireBoard removes a finished task's section from its chat's combined board. It is
// idempotent. When other tasks remain in the chat, the section simply disappears
// (success or failure alike). When this was the last task, the message is deleted on
// success, or kept showing the final state on a terminal failure/cancel — so a lone
// error stays visible, matching the pre-combined single-board behavior.
func (b *TelegramBot) retireBoard(s *DownloadStatus) {
	if s == nil {
		return
	}
	b.queueMu.Lock()
	if s.retired {
		b.queueMu.Unlock()
		return
	}
	s.retired = true
	delete(b.activeBoards, s.taskID)
	grp := s.group
	empty := false
	if grp != nil {
		grp.mu.Lock()
		for i, m := range grp.members {
			if m == s {
				grp.members = append(grp.members[:i], grp.members[i+1:]...)
				break
			}
		}
		empty = len(grp.members) == 0
		grp.mu.Unlock()
		if empty && b.chatBoards[s.chatID] == grp {
			delete(b.chatBoards, s.chatID)
		}
	}
	b.queueMu.Unlock()

	if grp == nil {
		return
	}
	if !empty {
		grp.signal() // re-render without this section
		return
	}
	// Last task in this chat: stop the loop, then finalize the single message under editMu.
	grp.stop()
	grp.editMu.Lock()
	defer grp.editMu.Unlock()
	grp.mu.Lock()
	msgID := grp.messageID
	wasPinned := grp.pinned
	grp.messageID = 0
	grp.pinned = false
	grp.mu.Unlock()
	if msgID == 0 {
		return
	}
	if wasPinned {
		_ = b.unpinChatMessage(s.chatID, msgID)
	}
	if s.finishedAsFailure() {
		plain := s.RenderSnapshotBare() + b.queueBoardSuffix()
		rich := s.renderSnapshotBareRich() + b.queueBoardSuffixRich()
		_, _ = b.editMessageRich(s.chatID, msgID, rich, plain, nil)
		return
	}
	_ = b.deleteMessage(s.chatID, msgID)
}

// finishedAsFailure reports whether the task's final phase denotes a terminal failure
// or cancellation (vs a clean finish), so retireBoard can keep a lone error visible
// instead of deleting the message.
func (s *DownloadStatus) finishedAsFailure() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	p := strings.ToLower(strings.TrimSpace(s.latestPhase))
	s.mu.Unlock()
	return strings.Contains(p, "fail") || strings.Contains(p, "cancel") || strings.HasPrefix(p, "no files") ||
		strings.Contains(p, "rate limit") || strings.Contains(p, "too many requests")
}

// Stop retires this task's board (idempotent). It's a thin alias to retireBoard so
// the delivery call sites can mark completion without reaching into chatBoard.
func (s *DownloadStatus) Stop() {
	if s == nil || s.bot == nil {
		return
	}
	s.bot.retireBoard(s)
}

func (s *DownloadStatus) Update(phase string, done, total int64) {
	if s == nil || s.bot == nil {
		return
	}
	s.mu.Lock()
	s.setLatestLocked(phase, done, total)
	s.mu.Unlock()
	s.group.signal()
}

func (s *DownloadStatus) UpdateSync(phase string, done, total int64) {
	if s == nil || s.bot == nil {
		return
	}
	s.mu.Lock()
	s.setLatestLocked(phase, done, total)
	s.mu.Unlock()
	s.group.flush(true)
}

// SetReleaseTitle sets the board's heading when no per-track UpdateTrack call will
// supply one — e.g. music-video / artwork deliveries, whose progress flows through
// status.Update (not UpdateTrack), leaving releaseTitle empty and the board showing
// "Untitled". First non-empty value wins, mirroring UpdateTrack.
func (s *DownloadStatus) SetReleaseTitle(title string) {
	if s == nil {
		return
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return
	}
	s.mu.Lock()
	if s.releaseTitle == "" {
		s.releaseTitle = title
	}
	s.mu.Unlock()
}

func (s *DownloadStatus) UpdateTrack(id, title, releaseTitle, workerID string, number, trackTotal int, phase string, done, total int64) {
	if s == nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	if trackTotal > s.trackTotal {
		s.trackTotal = trackTotal
	}
	if releaseTitle != "" && s.releaseTitle == "" {
		s.releaseTitle = releaseTitle
	}
	if phase == "Finished" {
		if prev, ok := s.tracks[id]; ok {
			// Retain the size so the aggregate progress bar keeps a stable total.
			// maxBytes is the trustworthy high-water size (see field doc); fall back to
			// the reported total, then the last seen done, for older/edge cases.
			size := prev.maxBytes
			if size <= 0 {
				size = prev.size
			}
			if size <= 0 {
				size = prev.done
			}
			if size > 0 {
				s.finishedSizes = append(s.finishedSizes, size)
			}
			delete(s.tracks, id)
			s.finishedTracks++
		}
	} else {
		state, ok := s.tracks[id]
		if !ok {
			state = trackProgressState{
				id:        id,
				title:     title,
				number:    number,
				total:     trackTotal,
				startedAt: now,
			}
		}
		// Per-track speed: reset on phase change or byte rewind, then append sample.
		// Compare against OLD values before overwriting.
		oldPhase := state.phase
		oldDone := state.done
		state.phase = phase
		state.done = done
		state.size = total
		// Maintain maxBytes as the true-size high-water mark (see field doc). The
		// direct-stream path reports total=resp.ContentLength; the HLS-segment path
		// reports total=0 and exposes size only via accumulated `done`. Post-download
		// phases report 0/1 sentinels and Decrypting rewinds `done` to 0 — none of
		// which can lower maxBytes, so finishedSizes captures the real track size and
		// the upload bar no longer collapses to "7.00MB / 7.00MB".
		if total > state.maxBytes {
			state.maxBytes = total
		}
		if done > state.maxBytes {
			state.maxBytes = done
		}
		state.updatedAt = now
		if workerID != "" {
			state.workerID = workerID
		}
		if phase != oldPhase || done < oldDone {
			state.speedSamples = state.speedSamples[:0]
		}
		state.speedSamples = append(state.speedSamples, progressSample{at: now, done: done})
		state.speedSamples = pruneSpeedSamples(state.speedSamples, now)
		s.tracks[id] = state
	}
	s.dirty = true
	s.mu.Unlock()
	s.group.signal()
}

// RenderSnapshot returns the current status board text using the same renderer
// as the live message, so /status shows the identical rich view (progress bar,
// speed, ETA, mode) plus the queue section when the queue is non-empty.
func (s *DownloadStatus) RenderSnapshot() string {
	if s == nil {
		return ""
	}
	return s.RenderSnapshotBare() + s.bot.queueBoardSuffix()
}

// RenderSnapshotBare is RenderSnapshot without the trailing queue section, so a
// caller rendering several boards at once can append the queue list just once.
func (s *DownloadStatus) RenderSnapshotBare() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	phase := s.latestPhase
	done := s.latestDone
	total := s.latestTotal
	s.mu.Unlock()
	if strings.TrimSpace(phase) == "" {
		phase = "Working"
	}
	percent := -1
	if total > 0 {
		percent = int(float64(done) / float64(total) * 100)
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
	}
	return s.formatProgressText(phase, done, total, percent)
}

// renderSnapshotBareRich is the Rich-Markdown counterpart of RenderSnapshotBare: the
// task's section without the queue suffix, so chatBoard.renderCombined can stack
// several sections and append the queue listing exactly once.
func (s *DownloadStatus) renderSnapshotBareRich() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	phase := s.latestPhase
	done := s.latestDone
	total := s.latestTotal
	s.mu.Unlock()
	if strings.TrimSpace(phase) == "" {
		phase = "Working"
	}
	percent := -1
	if total > 0 {
		percent = int(float64(done) / float64(total) * 100)
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
	}
	return s.formatProgressRich(phase, done, total, percent)
}

func (s *DownloadStatus) setLatestLocked(phase string, done, total int64) {
	normalizedPhase := strings.TrimSpace(phase)
	if normalizedPhase == "" {
		normalizedPhase = "Working"
	}
	now := time.Now()
	phaseChanged := normalizedPhase != s.latestPhase
	if phaseChanged {
		s.phaseStartedAt = now
	} else if s.phaseStartedAt.IsZero() {
		s.phaseStartedAt = now
	}
	uploading := isUploadPhase(normalizedPhase)
	if uploading {
		// Upload phase: the per-file counter (done) rewinds to 0 for each of the N
		// files and the phase text changes ("Uploading 1/N" → "2/N"), so sampling
		// `done` directly would reset the speed window every file (the old jitter
		// bug). Fold each file's progress into a monotonic running total and sample
		// THAT — giving a steady cross-file upload speed and a bar that climbs across
		// the whole batch instead of sticking at the finished-download 100%.
		if !s.uploading {
			s.uploadDoneBytes = 0
			s.uploadPrevDone = 0
			s.speedSamples = s.speedSamples[:0]
		}
		delta := done - s.uploadPrevDone
		if delta < 0 {
			// Counter rewound → a new file started; its `done` is the fresh contribution.
			delta = done
		}
		if delta > 0 {
			s.uploadDoneBytes += delta
		}
		s.uploadPrevDone = done
		s.speedSamples = append(s.speedSamples, progressSample{at: now, done: s.uploadDoneBytes})
		s.speedSamples = pruneSpeedSamples(s.speedSamples, now)
	} else {
		// Maintain a short rolling window of (time, bytes) samples for a live speed
		// readout. Reset it whenever the phase changes or the byte counter rewinds
		// (the per-file audio group reports each file starting from 0), so we never
		// compute a delta across a discontinuity.
		if phaseChanged || done < s.latestDone {
			s.speedSamples = s.speedSamples[:0]
		}
		s.speedSamples = append(s.speedSamples, progressSample{at: now, done: done})
		s.speedSamples = pruneSpeedSamples(s.speedSamples, now)
	}
	s.uploading = uploading

	s.latestPhase = normalizedPhase
	s.latestDone = done
	s.latestTotal = total
	s.dirty = true
}

// pruneSpeedSamples drops samples older than speedWindow. The caller always appends
// a now-stamped sample before pruning, so the result is never empty.
func pruneSpeedSamples(samples []progressSample, now time.Time) []progressSample {
	cutoff := now.Add(-speedWindow)
	n := 0
	for _, smp := range samples {
		if !smp.at.Before(cutoff) {
			samples[n] = smp
			n++
		}
	}
	return samples[:n]
}

// rollingSpeedBytesPerSec returns the upload/processing rate over the trailing
// speedWindow, or 0 when there isn't enough spread to measure. It takes its own
// lock and must be called WITHOUT s.mu held (flush/RenderSnapshot release it first).
func (s *DownloadStatus) rollingSpeedBytesPerSec() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.speedSamples) < 2 {
		return 0
	}
	first := s.speedSamples[0]
	last := s.speedSamples[len(s.speedSamples)-1]
	dt := last.at.Sub(first.at).Seconds()
	db := last.done - first.done
	if dt <= 0 || db <= 0 {
		return 0
	}
	return float64(db) / dt
}

func formatDuration(d time.Duration) string {
	d = d.Truncate(time.Second)
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	s := d / time.Second

	if h > 0 {
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func truncateStatusTitle(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes-1]) + "…"
}

// shortMode returns a compact, terminal-aesthetic label for a transfer mode.
// Used in the status board header; full human labels still live in formatUploadMode.
func shortMode(mode string) string {
	switch mode {
	case transferModeTelegramIndividual:
		return "TG"
	case transferModeMv:
		return "MV_TG"
	case transferModeArt:
		return "Cover"
	default:
		return mode
	}
}

// renderBar returns a fixed-width progress bar using outline hex cells.
// Uses ▰ (filled) and ▱ (empty) — no half-cell, so the percentage label
// (printed next to it) carries the granular readout.
func renderBar(pct, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	if width < 1 {
		width = 1
	}
	filled := (pct * width) / 100
	b := make([]byte, 0, width*3)
	for i := 0; i < width; i++ {
		if i < filled {
			b = append(b, symBarFull...)
		} else {
			b = append(b, symBarEmpty...)
		}
	}
	return string(b)
}

// medianSpeed returns the median bytes/sec across adjacent speed samples in the
// rolling window. Median (not mean) kills the "412MB/s" outlier that happens
// when one sample in the window catches a track transitioning through a phase
// boundary or finishing. Returns 0 when there's not enough data to estimate.
func medianSpeed(samples []progressSample) float64 {
	if len(samples) < 2 {
		return 0
	}
	deltas := make([]float64, 0, len(samples)-1)
	for i := 1; i < len(samples); i++ {
		dt := samples[i].at.Sub(samples[i-1].at).Seconds()
		db := float64(samples[i].done - samples[i-1].done)
		if dt > 0 && db > 0 {
			deltas = append(deltas, db/dt)
		}
	}
	if len(deltas) == 0 {
		return 0
	}
	sort.Float64s(deltas)
	return deltas[len(deltas)/2]
}

// aggregatedProgress snapshots everything the renderer needs in a single locked
// block, so formatProgressText can be called without juggling mutexes.
//   - active:     currently downloading tracks, sorted by track number
//   - finished:   count of completed tracks
//   - total:      planned track count
//   - aggDone,
//     aggTotal:   bytes — sum of finished track sizes plus live track progress.
//                 Stable denominator: finished tracks are retained, not forgotten.
type progressSnapshot struct {
	active        []trackProgressState
	finished      int
	total         int
	aggDone       int64
	aggTotal      int64
	hasActiveData bool
	releaseTitle  string
	workerLimit   int
	single        bool
	// uploading is set while the Telegram upload step runs; uploadDone is the
	// monotonic running total of bytes uploaded across all files so far (the bar
	// numerator during upload; aggTotal is its denominator).
	uploading  bool
	uploadDone int64
}

func (s *DownloadStatus) snapshot() progressSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := progressSnapshot{
		finished:     s.finishedTracks,
		total:        s.trackTotal,
		releaseTitle: s.releaseTitle,
		workerLimit:  s.workerLimit,
		single:       s.single,
		uploading:    s.uploading,
		uploadDone:   s.uploadDoneBytes,
	}
	snap.active = make([]trackProgressState, 0, len(s.tracks))
	for _, st := range s.tracks {
		snap.active = append(snap.active, st)
		// Clamp done to size so an over-shoot at the phase boundary can't
		// push aggDone past aggTotal (the symptom of the original bug).
		d := st.done
		if st.size > 0 && d > st.size {
			d = st.size
		}
		if d < 0 {
			d = 0
		}
		snap.aggDone += d
		snap.aggTotal += st.size
		snap.hasActiveData = true
	}
	for _, sz := range s.finishedSizes {
		snap.aggDone += sz
		snap.aggTotal += sz
	}
	if snap.total < snap.finished+len(snap.active) {
		snap.total = snap.finished + len(snap.active)
	}
	sort.Slice(snap.active, func(i, j int) bool {
		if snap.active[i].number == snap.active[j].number {
			return snap.active[i].id < snap.active[j].id
		}
		return snap.active[i].number < snap.active[j].number
	})
	return snap
}

// uploadAwareBar picks the progress-bar numerator/denominator for the current phase.
// During the upload phase the per-track download aggregate is frozen at 100% (every
// track already finished downloading), so the bar would stick there; instead we drive
// it from the monotonic uploaded-bytes total over the same aggregate size. Outside the
// upload phase it keeps the original behaviour: per-track aggregate when available,
// else the raw (done, total) for phases like Zipping that don't stream track progress.
func uploadAwareBar(snap progressSnapshot, done, total int64) (barDone, barTotal int64, hasBar bool) {
	if snap.uploading && snap.aggTotal > 0 {
		d := snap.uploadDone
		if d > snap.aggTotal {
			d = snap.aggTotal
		}
		if d < 0 {
			d = 0
		}
		return d, snap.aggTotal, true
	}
	if snap.hasActiveData || snap.finished > 0 {
		return snap.aggDone, snap.aggTotal, true
	}
	return done, total, total > 0
}

// formatProgressText is the single renderer for the active-task status board.
// The output uses outline-style symbols (see sym* constants) and a single
// monospace code block for the bar+stats+per-track list so columns align
// across Telegram's font variations.
func (s *DownloadStatus) formatProgressText(phase string, done, total int64, percent int) string {
	snap := s.snapshot()

	barDone, barTotal, hasBar := uploadAwareBar(snap, done, total)
	barPct := -1
	if hasBar && barTotal > 0 {
		barPct = int(barDone * 100 / barTotal)
		if barPct < 0 {
			barPct = 0
		}
		if barPct > 100 {
			barPct = 100
		}
	}

	// Speed: aggregate median across active tracks, or fall back to the global
	// rolling sample when we're in a post-download phase.
	var totalSpeed float64
	for _, st := range snap.active {
		if v := medianSpeed(st.speedSamples); v > 0 {
			totalSpeed += v
		}
	}
	if totalSpeed == 0 {
		totalSpeed = s.rollingSpeedBytesPerSec()
	}

	// Elapsed only. ETA was removed: on small screens it never had room and was
	// frequently unknown (stuck at "-"), so it added noise without value.
	elapsedStr := "-"
	if !s.startedAt.IsZero() {
		elapsedStr = formatDuration(time.Since(s.startedAt))
	}

	// Header (plain proportional-font text — the board uses no parse_mode, so we
	// must not wrap the body in ``` fences; Telegram would render them literally).
	header := s.formatHeader(phase, snap)
	bar := renderBar(barPct, 10)

	var b strings.Builder
	b.WriteString(header)
	b.WriteString("\n\n") // blank line between the header and the progress block

	// Progress block, each element on its own line so it reads cleanly on narrow
	// screens: bar + percent, then the byte counter, then speed · elapsed.
	// (ETA was removed earlier — usually unknown and space-hungry.)
	if hasBar {
		if barPct >= 0 {
			fmt.Fprintf(&b, "%s  %d%%\n", bar, barPct)
		} else {
			fmt.Fprintf(&b, "%s\n", bar)
		}
		fmt.Fprintf(&b, "%s / %s\n", formatBytes(barDone), formatBytes(barTotal))
	}
	fmt.Fprintf(&b, "%s %s/s  ·  %s %s\n",
		symSpeed, formatBytes(int64(totalSpeed)),
		symElapsed, elapsedStr,
	)

	// Per-track list (only when we have track data and not a single-track download).
	// Suppressed during upload: active is empty there, so the block would show only
	// the DOWNLOAD tally ("10 done"), contradicting the "Uploading · i/N" header.
	if !snap.single && !snap.uploading && (len(snap.active) > 0 || snap.finished > 0 || snap.total > 0) {
		b.WriteString("\n")
		shown := 0
		for _, st := range snap.active {
			if shown >= statusTrackListCap {
				break
			}
			fmt.Fprintf(&b, "%s%s %02d %s   %s/%s · %s/s\n",
				workerPrefix(st.workerID),
				symActive, st.number, truncateStatusTitle(st.title, 28),
				formatBytes(st.done), formatBytes(st.size),
				formatBytes(int64(medianSpeed(st.speedSamples))),
			)
			shown++
		}
		if snap.finished > 0 {
			fmt.Fprintf(&b, "     %s %d done\n", symDone, snap.finished)
		}
		remaining := snap.total - snap.finished - len(snap.active)
		if remaining > 0 {
			if shown >= statusTrackListCap {
				fmt.Fprintf(&b, "     %s %d more queued\n", symQueued, remaining)
			} else {
				fmt.Fprintf(&b, "     %s %d queued\n", symQueued, remaining)
			}
		}
	}
	return b.String()
}

// richMDEscaper backslash-escapes the GitHub-Flavored-Markdown metacharacters
// that Rich Messages (Bot API 10.1) interpret, so user/track text can't smuggle
// in stray formatting. The pipe is the critical one inside table cells.
var richMDEscaper = strings.NewReplacer(
	`\`, `\\`,
	"`", "\\`",
	"*", `\*`,
	"_", `\_`,
	"~", `\~`,
	"|", `\|`,
	"[", `\[`,
	"]", `\]`,
	"#", `\#`,
	// '<' opens an HTML tag in the Bot API 10.1 Rich renderer (which interprets the
	// <details>/<summary> tags we emit), so a track/album/user name containing '<'
	// could break rendering or smuggle in markup. Map it to the HTML entity, which
	// the renderer decodes back to a literal '<' and never treats as a tag.
	"<", "&lt;",
	">", `\>`,
	"=", `\=`,
)

// escapeRichMD escapes inline text and collapses newlines (which would break a
// table row or a single-line heading) into spaces.
func escapeRichMD(s string) string {
	return richMDEscaper.Replace(strings.ReplaceAll(s, "\n", " "))
}

// formatProgressRich renders the live status board as Bot API 10.1 Rich Markdown:
// an H1 release heading, a status line, an aggregate progress bar, a per-track
// table (active tracks with live percent + speed), a finished/queued task-list
// summary, and a blockquote footer with the aggregate speed and elapsed time. It
// reads from the same snapshot() the plain renderer uses, so the two stay in
// lockstep; flush() falls back to formatProgressText if the rich edit is
// rejected.
func (s *DownloadStatus) formatProgressRich(phase string, done, total int64, percent int) string {
	snap := s.snapshot()

	// Bar source — identical logic to formatProgressText (upload-aware).
	barDone, barTotal, hasBar := uploadAwareBar(snap, done, total)
	barPct := -1
	if hasBar && barTotal > 0 {
		barPct = int(barDone * 100 / barTotal)
		if barPct < 0 {
			barPct = 0
		}
		if barPct > 100 {
			barPct = 100
		}
	}

	var totalSpeed float64
	for _, st := range snap.active {
		if v := medianSpeed(st.speedSamples); v > 0 {
			totalSpeed += v
		}
	}
	if totalSpeed == 0 {
		totalSpeed = s.rollingSpeedBytesPerSec()
	}
	elapsedStr := "-"
	if !s.startedAt.IsZero() {
		elapsedStr = formatDuration(time.Since(s.startedAt))
	}

	title := strings.TrimSpace(snap.releaseTitle)
	if title == "" {
		title = "Untitled"
	}

	// Status line: phase + finished/total counter, mirroring formatHeader's
	// double-counter guard for upload phases that bake in their own "i/N".
	statusLine := strings.TrimSpace(phase)
	if m := phaseTrailingCounter.FindStringSubmatch(statusLine); m != nil {
		statusLine = m[1] + " · " + m[2]
	} else if snap.total > 0 {
		counter := fmt.Sprintf("%d/%d", snap.finished, snap.total)
		if statusLine == "" {
			statusLine = counter
		} else {
			statusLine += " · " + counter
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s %s\n", symDownload, escapeRichMD(truncateStatusTitle(title, 80)))
	if statusLine != "" {
		fmt.Fprintf(&b, "%s\n", escapeRichMD(statusLine))
	}

	if hasBar {
		bar := renderBar(barPct, 12)
		if barPct >= 0 {
			fmt.Fprintf(&b, "\n`%s`  **%d%%**  ·  %s / %s\n", bar, barPct, formatBytes(barDone), formatBytes(barTotal))
		} else {
			fmt.Fprintf(&b, "\n`%s`\n", bar)
		}
	}

	// Per-track table — only for multi-track releases with live data. The track
	// number folds into the Track cell ("01 · Title") so there's no wide right-
	// aligned "#" column shoving the rest of the table to the right. The table is
	// wrapped in a collapsed <details> block (Bot API 10.1 Rich Markdown renders
	// supported HTML directly) so the board stays compact — important now that two
	// tasks can share one combined message; the user taps "Tracks · N active" to
	// expand. Blank lines around the table keep GFM parsing it as a table inside the
	// details block.
	if !snap.single && len(snap.active) > 0 {
		fmt.Fprintf(&b, "\n<details>\n<summary>Tracks · %d active</summary>\n\n", len(snap.active))
		b.WriteString("| Track | Progress | Speed |\n|:------|:--------:|------:|\n")
		shown := 0
		for _, st := range snap.active {
			if shown >= statusTrackListCap {
				break
			}
			prog := "…"
			if st.size > 0 {
				p := int(st.done * 100 / st.size)
				if p > 100 {
					p = 100
				}
				prog = fmt.Sprintf("%d%%", p)
			}
			spd := "—"
			if v := medianSpeed(st.speedSamples); v > 0 {
				spd = formatBytes(int64(v)) + "/s"
			}
			// Tag the track with the wrapper-manager instance handling it (e.g.
			// "[wm-1]") so a slow/stuck worker is easy to spot at a glance. Omitted
			// while a track is still between workers (Preparing phase, no worker yet).
			title := escapeRichMD(truncateStatusTitle(st.title, 32))
			if st.workerID != "" {
				title += " [" + escapeRichMD(st.workerID) + "]"
			}
			fmt.Fprintf(&b, "| %02d · %s | %s | %s |\n",
				st.number, title, prog, spd)
			shown++
		}
		b.WriteString("\n</details>\n")
	}

	// Finished / queued task-list summary (checkboxes read naturally in rich).
	// Hidden during the upload phase: there it's the DOWNLOAD tally ("10 done"),
	// which reads as a contradiction next to the "Uploading · i/N" file counter on
	// the status line. The bar + status line carry upload progress on their own.
	if !snap.single && !snap.uploading && (snap.finished > 0 || snap.total > 0) {
		b.WriteString("\n")
		if snap.finished > 0 {
			fmt.Fprintf(&b, "- [x] %d done\n", snap.finished)
		}
		remaining := snap.total - snap.finished - len(snap.active)
		if remaining > 0 {
			fmt.Fprintf(&b, "- [ ] %d queued\n", remaining)
		}
	}

	// Footer blockquote: three lines — speed+elapsed, mode, then the cancel
	// command. Each non-final line ends in TWO spaces (a GFM hard break): without it
	// Telegram's rich blockquote soft-wraps the lines into one run-on (the old
	// four-line footer rendered as a single line). The stray "✕" is gone. /stop_<id>
	// stays bare so Telegram auto-links it as a tappable command; task IDs are hex,
	// safe from GFM emphasis.
	fmt.Fprintf(&b, "\n> %s %s/s  %s %s  \n> %s  \n> cancel /stop_%s\n",
		symSpeed, formatBytes(int64(totalSpeed)),
		symElapsed, elapsedStr,
		escapeRichMD(shortMode(s.mode)),
		s.taskID,
	)
	return b.String()
}

// phaseTrailingCounter matches a phase that ends in its own "i/N" progress
// counter (e.g. "Uploading 7/7"), so we can detect it and normalize the spacing
// to "Uploading · 7/7" rather than double up with the track counter.
var (
	phaseTrailingCounter  = regexp.MustCompile(`^(.*\S)\s+(\d+/\d+)$`)
	ffmpegDurationPattern = regexp.MustCompile(`Duration:\s+(\d+):(\d+):(\d+(?:\.\d+)?)`)
	codecSpecPattern      = regexp.MustCompile(`^(\d+)B-(\d+(?:\.\d+)?)kHz$`)
)

// formatHeader produces the four-line task heading for the status board:
//
//	▸ <title>
//	<phase> · <counter>
//	<mode>
//	✕ cancel  /stop_<id>
//
// It's plain proportional-font text (the board uses no parse_mode). Each piece
// sits on its own line so the header doesn't read as one dense run-on.
func (s *DownloadStatus) formatHeader(phase string, snap progressSnapshot) string {
	title := strings.TrimSpace(snap.releaseTitle)
	if title == "" {
		title = "Untitled"
	}
	title = truncateStatusTitle(title, 56)

	// Status line = phase plus the finished/total track counter. The upload phase
	// bakes its own "i/N" file counter into the phase string, so only append the
	// track counter when the phase carries none — otherwise we'd render the count
	// twice (e.g. "Uploading 7/7 · 7/7").
	statusLine := strings.TrimSpace(phase)
	if m := phaseTrailingCounter.FindStringSubmatch(statusLine); m != nil {
		statusLine = m[1] + " · " + m[2]
	} else if snap.total > 0 {
		counter := fmt.Sprintf("%d/%d", snap.finished, snap.total)
		if statusLine == "" {
			statusLine = counter
		} else {
			statusLine += " · " + counter
		}
	}

	lines := []string{fmt.Sprintf("%s %s", symDownload, title)}
	if statusLine != "" {
		lines = append(lines, statusLine)
	}
	lines = append(lines, shortMode(s.mode))
	lines = append(lines, fmt.Sprintf("%s cancel  /stop_%s", symCancel, s.taskID))
	return strings.Join(lines, "\n")
}

// workerPrefix returns the "wm-1 " (with trailing space) prefix for a per-track
// line, or 5 spaces of padding when the track has no worker attached yet (e.g.
// during the "Preparing" phase before a wrapper-manager is acquired). The fixed
// width keeps the track title column aligned across rows.
func workerPrefix(id string) string {
	if id == "" {
		return "     "
	}
	if len(id) >= 5 {
		return id + " "
	}
	return id + strings.Repeat(" ", 5-len(id))
}

func formatBytes(value int64) string {
	if value < 1024 {
		return fmt.Sprintf("%dB", value)
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	size := float64(value)
	unitIndex := 0
	for size >= 1024 && unitIndex < len(units)-1 {
		size /= 1024
		unitIndex++
	}
	precision := 1
	if unitIndex >= 2 {
		precision = 2
	}
	return fmt.Sprintf("%.*f%s", precision, size, units[unitIndex])
}

// videoQualityLabel maps a video's pixel height to a familiar quality tag
// (e.g. 1080 -> "1080p", 2160 -> "4K"). Returns "" when the height is unknown.
func videoQualityLabel(height int) string {
	switch {
	case height <= 0:
		return ""
	case height >= 2160:
		return "4K"
	case height >= 1440:
		return "1440p"
	case height >= 1080:
		return "1080p"
	case height >= 720:
		return "720p"
	case height >= 480:
		return "480p"
	case height >= 360:
		return "360p"
	default:
		return fmt.Sprintf("%dp", height)
	}
}

func calcBitrateKbps(sizeBytes int64, durationMillis int64) float64 {
	if sizeBytes <= 0 || durationMillis <= 0 {
		return 0
	}
	seconds := float64(durationMillis) / 1000.0
	if seconds <= 0 {
		return 0
	}
	return (float64(sizeBytes) * 8.0) / (seconds * 1000.0)
}

func formatTelegramCaption(sizeBytes int64, bitrateKbps float64, format string) string {
	return ""
}

func findCoverFile(dir string) string {
	candidates := []string{
		"cover.jpg",
		"cover.jpeg",
		"cover.png",
		"folder.jpg",
		"folder.jpeg",
		"folder.png",
	}
	for _, name := range candidates {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

const (
	// Telegram Bot API sendPhoto caps: 10 MB file size (use decimal 10,000,000
	// bytes to stay safely under both decimal and binary caps), width+height <= 10,000,
	// and aspect ratio <= 20:1.
	telegramPhotoMaxBytes  int64 = 10 * 1000 * 1000
	telegramPhotoMaxDimSum       = 10000
	telegramPhotoMaxAspect       = 20.0
)

// prepareTelegramPhoto returns a path safe to upload via Telegram's sendPhoto API.
// If coverPath already fits within Telegram's limits, it is returned untouched.
// Otherwise a resized/recompressed temporary JPEG copy is created with ffmpeg while
// leaving the original master cover on disk intact (for audio embedding/document mode).
func prepareTelegramPhoto(coverPath string) (string, func(), error) {
	noop := func() {}
	info, err := os.Stat(coverPath)
	if err != nil {
		return "", noop, err
	}

	origW, origH := 0, 0
	ext := strings.ToLower(filepath.Ext(coverPath))
	if f, openErr := os.Open(coverPath); openErr == nil {
		if cfg, _, decErr := image.DecodeConfig(f); decErr == nil {
			origW, origH = cfg.Width, cfg.Height
		}
		_ = f.Close()
	}

	if origW > 0 && origH > 0 {
		maxDim, minDim := origW, origH
		if origH > origW {
			maxDim, minDim = origH, origW
		}
		if float64(maxDim)/float64(minDim) > telegramPhotoMaxAspect {
			return "", noop, fmt.Errorf("aspect ratio %dx%d exceeds Telegram limit", origW, origH)
		}
	}

	isSupportedPhotoExt := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp"
	fitsSize := info.Size() > 0 && info.Size() <= telegramPhotoMaxBytes
	fitsDims := origW > 0 && origH > 0 && (origW+origH) <= telegramPhotoMaxDimSum
	if isSupportedPhotoExt && fitsSize && fitsDims {
		return coverPath, noop, nil
	}

	ffmpegBin := strings.TrimSpace(Config.FFmpegPath)
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}

	// Descending (maxSide, JPEG q:v) tiers. Any maxSide <= 4000 guarantees
	// width + height <= 8000 <= 10,000 for all aspect ratios.
	tiers := []struct {
		maxSide int
		qv      int
	}{
		{4000, 2},
		{3000, 3},
		{2048, 4},
		{1600, 6},
		{1280, 8},
	}

	var lastErr error
	for _, tier := range tiers {
		tmp, err := os.CreateTemp("", "amdl-photo-*.jpg")
		if err != nil {
			return "", noop, err
		}
		tmpPath := tmp.Name()
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", noop, err
		}

		vf := fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", tier.maxSide, tier.maxSide)
		args := []string{
			"-y", "-i", coverPath,
			"-vf", vf,
			"-frames:v", "1",
			"-q:v", strconv.Itoa(tier.qv),
			tmpPath,
		}
		resizeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(resizeCtx, ffmpegBin, args...)
		output, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("ffmpeg resize (%dpx q%d) failed: %v: %s", tier.maxSide, tier.qv, runErr, strings.TrimSpace(string(output)))
			continue
		}

		outInfo, statErr := os.Stat(tmpPath)
		if statErr != nil || outInfo.Size() == 0 {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("ffmpeg resize (%dpx q%d) produced empty output", tier.maxSide, tier.qv)
			continue
		}
		if outInfo.Size() <= telegramPhotoMaxBytes {
			fmt.Printf("[cover] Resized cover for Telegram photo (%dx%d %s -> max %dpx q%d %s): %s\n",
				origW, origH, formatBytes(info.Size()), tier.maxSide, tier.qv, formatBytes(outInfo.Size()), filepath.Base(coverPath))
			return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
		}
		_ = os.Remove(tmpPath)
		lastErr = fmt.Errorf("resized cover still too large (%s > %s) at %dpx q%d",
			formatBytes(outInfo.Size()), formatBytes(telegramPhotoMaxBytes), tier.maxSide, tier.qv)
	}
	return "", noop, lastErr
}

func makeTelegramThumb(coverPath string) (string, error) {
	tmp, err := os.CreateTemp("", "amdl-thumb-*.jpg")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		return "", err
	}
	args := []string{
		"-y", "-i", coverPath,
		"-vf", "scale=320:320:force_original_aspect_ratio=decrease",
		"-frames:v", "1",
		"-q:v", "5",
		tmpPath,
	}
	thumbCtx, thumbCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer thumbCancel()
	cmd := exec.CommandContext(thumbCtx, Config.FFmpegPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("ffmpeg thumb failed: %v: %s", err, strings.TrimSpace(string(output)))
	}
	if info, err := os.Stat(tmpPath); err == nil && info.Size() > 200*1024 {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("thumb too large")
	}
	return tmpPath, nil
}

func (b *TelegramBot) compressFlacToSize(srcPath string, maxBytes int64) (string, error) {
	outPath, err := makeTempFlacPath()
	if err != nil {
		return "", err
	}
	coverPath := findCoverFile(filepath.Dir(srcPath))
	if err := runFlacCompress(srcPath, outPath, 0, 0, false, coverPath); err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	info, err := os.Stat(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if info.Size() <= maxBytes {
		return outPath, nil
	}

	duration, err := getAudioDurationSeconds(srcPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if duration <= 0 {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("invalid duration for %s", filepath.Base(srcPath))
	}

	targetBitsPerSec := (float64(maxBytes) * 8.0 / duration) * 0.95
	sampleRate, channels := chooseResamplePlan(targetBitsPerSec)
	if err := runFlacCompress(srcPath, outPath, sampleRate, channels, true, coverPath); err != nil {
		_ = os.Remove(outPath)
		return "", err
	}

	info, err = os.Stat(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if info.Size() > maxBytes {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("cannot compress below %dMB", maxBytes/1024/1024)
	}
	return outPath, nil
}

func runFlacCompress(srcPath, outPath string, sampleRate int, channels int, force16 bool, coverPath string) error {
	args := []string{"-y", "-i", srcPath}
	if coverPath != "" {
		args = append(args, "-i", coverPath)
		args = append(args,
			"-map", "0:a",
			"-map", "1:v",
			"-c:v", "mjpeg",
			"-disposition:v", "attached_pic",
		)
	} else {
		args = append(args, "-map", "0:a", "-map", "0:v?")
	}
	args = append(args,
		"-c:a", "flac",
		"-compression_level", "12",
	)
	if force16 {
		args = append(args, "-sample_fmt", "s16")
	}
	if sampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(sampleRate))
	}
	if channels > 0 {
		args = append(args, "-ac", strconv.Itoa(channels))
	}
	args = append(args, outPath)
	compCtx, compCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer compCancel()
	cmd := exec.CommandContext(compCtx, Config.FFmpegPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg compress failed: %v: %s", err, strings.TrimSpace(string(output)))
	}
	if coverPath != "" && !apputils.HasFlacPicture(outPath) {
		fmt.Printf("[cover] Missing cover art in compressed FLAC, re-encoding and retrying: %s\n", filepath.Base(outPath))
		if retryErr := apputils.EmbedFlacPicture(Config.FFmpegPath, outPath, coverPath); retryErr != nil {
			fmt.Printf("[cover] Failed to embed cover art in compressed FLAC: %v\n", retryErr)
		} else {
			fmt.Printf("[cover] Embedded cover art in compressed FLAC (after re-encode): %s\n", filepath.Base(outPath))
		}
	}
	return nil
}

func chooseResamplePlan(targetBitsPerSec float64) (int, int) {
	channels := 2
	targetRate := targetBitsPerSec / float64(16*channels)
	if targetRate < 12000 {
		channels = 1
		targetRate = targetBitsPerSec / float64(16*channels)
	}
	return pickSampleRate(targetRate), channels
}

func pickSampleRate(target float64) int {
	rates := []int{48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000}
	for _, rate := range rates {
		if float64(rate) <= target {
			return rate
		}
	}
	return rates[len(rates)-1]
}

func makeTempFlacPath() (string, error) {
	// Onto /downloads (see zipTempDir): a transcoded FLAC can be large, so keep it off
	// the small container overlay /tmp.
	tmp, err := os.CreateTemp(zipTempDir(), "amdl-*.flac")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, nil
}

func getAudioDurationSeconds(path string) (float64, error) {
	if _, err := exec.LookPath("ffprobe"); err == nil {
		cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
		out, err := cmd.Output()
		if err == nil {
			value := strings.TrimSpace(string(out))
			if value != "" {
				if secs, err := strconv.ParseFloat(value, 64); err == nil && secs > 0 {
					return secs, nil
				}
			}
		}
	}

	cmd := exec.Command(Config.FFmpegPath, "-i", path)
	out, _ := cmd.CombinedOutput()
	match := ffmpegDurationPattern.FindStringSubmatch(string(out))
	if len(match) != 4 {
		return 0, fmt.Errorf("failed to read duration from ffmpeg output")
	}
	hours, _ := strconv.ParseFloat(match[1], 64)
	minutes, _ := strconv.ParseFloat(match[2], 64)
	seconds, _ := strconv.ParseFloat(match[3], 64)
	return hours*3600 + minutes*60 + seconds, nil
}

func (b *TelegramBot) sendMediaWithReply(chatID int64, endpoint, fieldName, filePath, caption string, replyToID int, extraFields map[string]string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	pr, pw := io.Pipe()
	defer pr.Close()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()

	go func() {
		var wErr error
		defer func() {
			if closeErr := writer.Close(); wErr == nil && closeErr != nil {
				wErr = closeErr
			}
			_ = pw.CloseWithError(wErr)
		}()
		if wErr = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); wErr != nil {
			return
		}
		if caption != "" {
			if wErr = writer.WriteField("caption", caption); wErr != nil {
				return
			}
		}
		for k, v := range extraFields {
			if wErr = writer.WriteField(k, v); wErr != nil {
				return
			}
		}
		part, err := writer.CreateFormFile(fieldName, filepath.Base(filePath))
		if err != nil {
			wErr = err
			return
		}
		if _, err := io.Copy(part, file); err != nil {
			wErr = err
			return
		}
	}()

	req, err := http.NewRequest("POST", b.apiURL(endpoint), pr)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := b.client.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var apiResp apiResponse
		if json.Unmarshal(body, &apiResp) == nil && strings.TrimSpace(apiResp.Description) != "" {
			return fmt.Errorf("telegram %s failed: %s (%s)", endpoint, resp.Status, b.sanitizeTelegramText(apiResp.Description))
		}
		detail := b.sanitizeTelegramText(strings.TrimSpace(string(body)))
		if detail != "" {
			return fmt.Errorf("telegram %s failed: %s (%s)", endpoint, resp.Status, detail)
		}
		return fmt.Errorf("telegram %s failed: %s", endpoint, resp.Status)
	}
	return nil
}

// sendPhotoWithReply sends a photo file with an optional caption, replying to a specific message.
func (b *TelegramBot) sendPhotoWithReply(chatID int64, photoPath string, caption string, replyToID int) error {
	return b.sendMediaWithReply(chatID, "sendPhoto", "photo", photoPath, caption, replyToID, nil)
}

// sendVideoWithReply uploads a small video file via the Bot API (used for motion
// artwork). Streams inline in Telegram's player; subject to the Bot API's 50MB cap.
func (b *TelegramBot) sendVideoWithReply(chatID int64, videoPath string, caption string, replyToID int) error {
	return b.sendMediaWithReply(chatID, "sendVideo", "video", videoPath, caption, replyToID, map[string]string{
		"supports_streaming": "true",
	})
}

func (b *TelegramBot) sendMessage(chatID int64, text string, markup any) error {
	return b.sendMessageWithReply(chatID, text, markup, 0)
}

func (b *TelegramBot) sendMessageWithReply(chatID int64, text string, markup any, replyToID int) error {
	_, err := b.sendMessageWithReplyReturn(chatID, text, markup, replyToID)
	return err
}

func (b *TelegramBot) sendMessageWithReplyReturn(chatID int64, text string, markup any, replyToID int) (int, error) {
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest("POST", b.apiURL("sendMessage"), bytes.NewReader(body))
	if err != nil {
		return 0, b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return 0, b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("telegram sendMessage failed: %s", resp.Status)
	}
	apiResp := sendMessageResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return 0, err
	}
	if !apiResp.OK {
		return 0, fmt.Errorf("telegram sendMessage error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return apiResp.Result.MessageID, nil
}

// InputRichMessage mirrors the Bot API 10.1 type. Exactly one of Markdown or
// HTML must be set; Telegram parses it into a structured block tree server-side.
type InputRichMessage struct {
	Markdown            string `json:"markdown,omitempty"`
	HTML                string `json:"html,omitempty"`
	IsRTL               bool   `json:"is_rtl,omitempty"`
	SkipEntityDetection bool   `json:"skip_entity_detection,omitempty"`
}

// richSendResult is the value returned by the rich send/edit helpers so callers
// can learn the message ID and whether the rich path was actually taken (vs. a
// plain-text fallback) without threading two return values everywhere.
type richSendResult struct {
	messageID int
	rich      bool // true if sent as a Rich Message; false if it fell back to plain
}

// isNotModified reports whether a Telegram error description is the benign
// "message is not modified" — expected when a live-edited board lands on an
// identical render between ticks.
func isNotModified(desc string) bool {
	return strings.Contains(desc, "message is not modified")
}

// richSupported reports whether we should still attempt Rich Messages. Once the
// API has rejected one with an "unsupported"/"unknown method/field" style error
// we latch off and stop trying for the lifetime of the process.
func (b *TelegramBot) richSupported() bool {
	return !b.richUnavailable.Load()
}

// markRichUnsupported latches the rich path off after a capability-style
// rejection, logging once so the operator knows why boards went plain.
func (b *TelegramBot) markRichUnsupported(method, desc string) {
	if b.richUnavailable.CompareAndSwap(false, true) {
		fmt.Printf("[rich] %s rejected (%s); falling back to plain text for the rest of this run\n", method, b.sanitizeTelegramText(desc))
	}
}

// looksLikeCapabilityError distinguishes "this server/method doesn't know about
// Rich Messages" (latch off, fall back) from ordinary content errors like a
// malformed table (don't latch — that would be a bug we want surfaced).
func looksLikeCapabilityError(desc string) bool {
	d := strings.ToLower(desc)
	// Content/parse rejections (a malformed table, a bad entity, an oversized
	// payload) name "rich message" in their text too — but those are per-edit
	// bugs to surface, NOT a signal the server lacks Rich Messages. Never latch
	// on them, or a single bad board poisons rich for the whole process. This
	// guard is why we no longer match a bare "rich message"/"rich_message"
	// substring: it caught "can't parse rich message: …" and killed rich runwide.
	if strings.Contains(d, "parse") ||
		strings.Contains(d, "entit") ||
		strings.Contains(d, "too long") ||
		strings.Contains(d, "too many requests") {
		return false
	}
	switch {
	case strings.Contains(d, "method not found"),
		strings.Contains(d, "unknown field"),
		strings.Contains(d, "unsupported"),
		strings.Contains(d, `field "rich_message"`),
		strings.Contains(d, "field rich_message"):
		return true
	}
	return false
}

// sendRichMessage posts a Rich Message (Bot API 10.1). On any capability error
// it latches the rich path off and falls back to plainFallback via the normal
// sendMessage path, so callers always get a usable message. markup may be nil.
func (b *TelegramBot) sendRichMessage(chatID int64, markdown, plainFallback string, markup any, replyToID int) (richSendResult, error) {
	if !b.richSupported() {
		id, err := b.sendMessageWithReplyReturn(chatID, plainFallback, markup, replyToID)
		return richSendResult{messageID: id, rich: false}, err
	}
	payload := map[string]any{
		"chat_id":      chatID,
		"rich_message": InputRichMessage{Markdown: markdown},
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	id, desc, ok, err := b.doRichRequest("sendRichMessage", payload)
	if err == nil && ok {
		return richSendResult{messageID: id, rich: true}, nil
	}
	if desc != "" && looksLikeCapabilityError(desc) {
		b.markRichUnsupported("sendRichMessage", desc)
		id, ferr := b.sendMessageWithReplyReturn(chatID, plainFallback, markup, replyToID)
		return richSendResult{messageID: id, rich: false}, ferr
	}
	if err != nil {
		return richSendResult{}, err
	}
	return richSendResult{}, fmt.Errorf("telegram sendRichMessage error: %s", b.sanitizeTelegramText(desc))
}

// editMessageRich edits an existing message into rich content (Bot API 10.1),
// preserving its inline keyboard. Returns rich=false (and edits as plain text)
// when the rich path is unavailable, so the live board degrades gracefully. A
// benign "message is not modified" is treated as success.
func (b *TelegramBot) editMessageRich(chatID int64, messageID int, markdown, plainFallback string, markup any) (bool, error) {
	if messageID == 0 {
		return false, nil
	}
	if !b.richSupported() {
		return false, b.editMessageText(chatID, messageID, plainFallback, markup)
	}
	payload := map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"rich_message": InputRichMessage{Markdown: markdown},
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	_, desc, ok, err := b.doRichRequest("editMessageText", payload)
	if err == nil && ok {
		return true, nil
	}
	if desc != "" && isNotModified(desc) {
		return true, nil
	}
	if desc != "" && looksLikeCapabilityError(desc) {
		b.markRichUnsupported("editMessageText(rich)", desc)
		return false, b.editMessageText(chatID, messageID, plainFallback, markup)
	}
	// Rate-limited: don't burn a second edit — let the caller keep the board and
	// retry on the next flush tick.
	if desc != "" && strings.Contains(strings.ToLower(desc), "too many requests") {
		return false, fmt.Errorf("telegram editMessageText(rich) rate-limited: %s", b.sanitizeTelegramText(desc))
	}
	// Any other API-level rejection is content-level (a bad entity/markdown in
	// THIS payload), not a capability loss. Degrade just this edit to plain so
	// the board still updates, and keep the rich path live for every other board.
	if desc != "" {
		fmt.Printf("[rich] content rejection (%s); this edit fell back to plain (rich stays on)\n", b.sanitizeTelegramText(desc))
		return false, b.editMessageText(chatID, messageID, plainFallback, markup)
	}
	if err != nil {
		return false, err
	}
	return false, fmt.Errorf("telegram editMessageText(rich) error: %s", b.sanitizeTelegramText(desc))
}

// doRichRequest performs a POST for a rich method and decodes the standard
// envelope. It returns (messageID, description, ok, transportErr). messageID is
// 0 when the result isn't a Message (e.g. editing an inline message yields
// True). A non-nil transportErr is a network/HTTP failure; a false ok with a
// description is an API-level rejection the caller decides how to handle.
func (b *TelegramBot) doRichRequest(method string, payload map[string]any) (int, string, bool, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, "", false, err
	}
	req, err := http.NewRequest("POST", b.apiURL(method), bytes.NewReader(body))
	if err != nil {
		return 0, "", false, b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return 0, "", false, b.sanitizeTelegramError(err)
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	_ = resp.Body.Close()
	if err != nil {
		return 0, "", false, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if wait := parseTelegramRetryAfter(resp, respBody); wait > 0 {
			time.Sleep(wait)
			if retryReq, rerr := http.NewRequest("POST", b.apiURL(method), bytes.NewReader(body)); rerr == nil {
				retryReq.Header.Set("Content-Type", "application/json")
				if rresp, rdoErr := b.apiClient.Do(retryReq); rdoErr == nil {
					resp = rresp
					respBody, err = io.ReadAll(io.LimitReader(rresp.Body, 512<<10))
					_ = rresp.Body.Close()
					if err != nil {
						return 0, "", false, err
					}
				}
			}
		}
	}
	// TEMP DIAGNOSTIC: dump the raw server response for any non-OK rich call (sends and
	// edits both route through here) so we can see exactly why e.g. the second board's
	// sendRichMessage is rejected. Skips the benign "not modified". Remove once diagnosed.
	if (resp.StatusCode != http.StatusOK || !bytes.Contains(respBody, []byte(`"ok":true`))) &&
		!bytes.Contains(respBody, []byte("message is not modified")) {
		fmt.Printf("[rich-debug] %s chat=%v msg=%v status=%d raw=%s\n",
			method, payload["chat_id"], payload["message_id"], resp.StatusCode, string(respBody))
	}
	envelope := sendMessageResponse{}
	if jerr := json.Unmarshal(respBody, &envelope); jerr != nil {
		// Result may be a bare `true` (inline edits) which doesn't fit Message;
		// retry with a description-only envelope before giving up.
		alt := apiResponse{}
		if aerr := json.Unmarshal(respBody, &alt); aerr == nil {
			return 0, alt.Description, alt.OK, nil
		}
		return 0, "", false, jerr
	}
	return envelope.Result.MessageID, envelope.Description, envelope.OK, nil
}

func (b *TelegramBot) sendAudioByFileID(chatID int64, entry CachedAudio, replyToID int, trackID string) error {
	entry = b.enrichCachedAudio(trackID, entry)
	sizeBytes := entry.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = entry.FileSize
	}
	bitrateKbps := entry.BitrateKbps
	format := normalizeTelegramFormat(entry.Format)
	if format == "" {
		format = telegramFormatFlac
	}
	caption := formatTelegramCaption(sizeBytes, bitrateKbps, format)
	payload := map[string]any{
		"chat_id": chatID,
		"audio":   entry.FileID,
		"caption": caption,
	}
	if entry.Title != "" {
		payload["title"] = entry.Title
	}
	if entry.Performer != "" {
		payload["performer"] = entry.Performer
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("sendAudio"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		return fmt.Errorf("telegram sendAudio failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := sendAudioResponse{}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram sendAudio error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return nil
}

func (b *TelegramBot) editInlineMessageAudio(inlineMessageID string, entry CachedAudio, trackID string) error {
	if inlineMessageID == "" {
		return nil
	}
	if entry.FileID == "" {
		return fmt.Errorf("cached audio file_id is empty")
	}
	entry = b.enrichCachedAudio(trackID, entry)
	sizeBytes := entry.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = entry.FileSize
	}
	format := normalizeTelegramFormat(entry.Format)
	if format == "" {
		format = telegramFormatFlac
	}
	media := InputMediaAudio{
		Type:    "audio",
		Media:   entry.FileID,
		Caption: formatTelegramCaption(sizeBytes, entry.BitrateKbps, format),
	}
	if entry.Title != "" {
		media.Title = entry.Title
	}
	if entry.Performer != "" {
		media.Performer = entry.Performer
	}
	payload := map[string]any{
		"inline_message_id": inlineMessageID,
		"media":             media,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("editMessageMedia"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		apiResp := apiResponse{}
		if err := json.Unmarshal(responseBody, &apiResp); err == nil && apiResp.Description != "" {
			if strings.Contains(apiResp.Description, "message is not modified") {
				return nil
			}
			return fmt.Errorf("telegram editMessageMedia error: %s", b.sanitizeTelegramText(apiResp.Description))
		}
		return fmt.Errorf("telegram editMessageMedia failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := apiResponse{}
	if err := json.Unmarshal(responseBody, &apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		if strings.Contains(apiResp.Description, "message is not modified") {
			return nil
		}
		return fmt.Errorf("telegram editMessageMedia error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return nil
}

func (b *TelegramBot) editInlineMessageText(inlineMessageID string, text string) error {
	if inlineMessageID == "" {
		return nil
	}
	payload := map[string]any{
		"inline_message_id": inlineMessageID,
		"text":              text,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("editMessageText"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		apiResp := apiResponse{}
		if err := json.Unmarshal(responseBody, &apiResp); err == nil && apiResp.Description != "" {
			if strings.Contains(apiResp.Description, "message is not modified") {
				return nil
			}
			return fmt.Errorf("telegram editMessageText error: %s", b.sanitizeTelegramText(apiResp.Description))
		}
		return fmt.Errorf("telegram editMessageText failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := apiResponse{}
	if err := json.Unmarshal(responseBody, &apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		if strings.Contains(apiResp.Description, "message is not modified") {
			return nil
		}
		return fmt.Errorf("telegram editMessageText error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return nil
}

func (b *TelegramBot) answerCallbackQuery(callbackID string) error {
	if callbackID == "" {
		return nil
	}
	payload := map[string]any{
		"callback_query_id": callbackID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("answerCallbackQuery"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	return nil
}

// answerCallbackAlert acks a callback query with a visible alert/toast — used to tell a
// non-owner that the buttons they tapped aren't theirs.
func (b *TelegramBot) answerCallbackAlert(callbackID string, text string) error {
	if callbackID == "" {
		return nil
	}
	payload := map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
		"show_alert":        true,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("answerCallbackQuery"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	return nil
}

func (b *TelegramBot) answerInlineQuery(inlineQueryID string, results any, personal bool) error {
	if inlineQueryID == "" {
		return nil
	}
	payload := map[string]any{
		"inline_query_id": inlineQueryID,
		"results":         results,
		"is_personal":     personal,
		"cache_time":      0,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("answerInlineQuery"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	return nil
}

func (b *TelegramBot) editMessageText(chatID int64, messageID int, text string, markup any) error {
	if messageID == 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("editMessageText"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		apiResp := apiResponse{}
		if err := json.Unmarshal(responseBody, &apiResp); err == nil {
			if strings.Contains(apiResp.Description, "message is not modified") {
				return nil
			}
			if apiResp.Description != "" {
				return fmt.Errorf("telegram editMessageText error: %s", b.sanitizeTelegramText(apiResp.Description))
			}
		}
		return fmt.Errorf("telegram editMessageText failed: %s", b.sanitizeTelegramText(strings.TrimSpace(string(responseBody))))
	}
	apiResp := apiResponse{}
	if err := json.Unmarshal(responseBody, &apiResp); err != nil {
		return err
	}
	if !apiResp.OK {
		if strings.Contains(apiResp.Description, "message is not modified") {
			return nil
		}
		return fmt.Errorf("telegram editMessageText error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	return nil
}

func (b *TelegramBot) pinChatMessage(chatID int64, messageID int, disableNotification bool) error {
	if messageID == 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":              chatID,
		"message_id":           messageID,
		"disable_notification": disableNotification,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("pinChatMessage"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	var apiResp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("telegram pinChatMessage failed: %s", resp.Status)
		}
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram pinChatMessage error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram pinChatMessage failed: %s", resp.Status)
	}
	return nil
}

func (b *TelegramBot) unpinChatMessage(chatID int64, messageID int) error {
	if messageID == 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("unpinChatMessage"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	var apiResp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("telegram unpinChatMessage failed: %s", resp.Status)
		}
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram unpinChatMessage error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram unpinChatMessage failed: %s", resp.Status)
	}
	return nil
}

func (b *TelegramBot) deleteMessage(chatID int64, messageID int) error {
	if messageID == 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", b.apiURL("deleteMessage"), bytes.NewReader(body))
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.apiClient.Do(req)
	if err != nil {
		return b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	var apiResp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("telegram deleteMessage failed: %s", resp.Status)
		}
		return err
	}
	if !apiResp.OK {
		return fmt.Errorf("telegram deleteMessage error: %s", b.sanitizeTelegramText(apiResp.Description))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram deleteMessage failed: %s", resp.Status)
	}
	return nil
}

// fetchUsername populates b.username from getMe so command @-mention filtering can tell
// "/help@ThisBot" from "/help@OtherBot". Best-effort: on failure b.username stays empty
// and the mention check is skipped (fail-open, so a transient error can't deafen the bot).
func (b *TelegramBot) fetchUsername() {
	req, err := http.NewRequest("GET", b.apiURL("getMe"), nil)
	if err != nil {
		fmt.Printf("getMe request build failed: %v\n", b.sanitizeTelegramError(err))
		return
	}
	resp, err := b.apiClient.Do(req)
	if err != nil {
		fmt.Printf("getMe failed: %v\n", b.sanitizeTelegramError(err))
		return
	}
	defer resp.Body.Close()
	var data struct {
		OK     bool `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		fmt.Printf("getMe decode failed: %v\n", err)
		return
	}
	if !data.OK || data.Result.Username == "" {
		fmt.Println("getMe returned no username; @-mention filtering disabled")
		return
	}
	b.username = strings.ToLower(data.Result.Username)
	fmt.Printf("Bot username: @%s\n", data.Result.Username)
}

func (b *TelegramBot) getUpdates(offset int) ([]Update, error) {
	req, err := http.NewRequest("GET", b.apiURL("getUpdates"), nil)
	if err != nil {
		return nil, b.sanitizeTelegramError(err)
	}
	query := req.URL.Query()
	query.Set("timeout", "30")
	query.Set("allowed_updates", `["message","callback_query","inline_query","chosen_inline_result"]`)
	if offset > 0 {
		query.Set("offset", strconv.Itoa(offset))
	}
	req.URL.RawQuery = query.Encode()
	resp, err := b.pollClient.Do(req)
	if err != nil {
		return nil, b.sanitizeTelegramError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getUpdates failed: %s", resp.Status)
	}
	var data getUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	if !data.OK {
		return nil, fmt.Errorf("getUpdates error: %s", b.sanitizeTelegramText(data.Description))
	}
	return data.Result, nil
}

func (b *TelegramBot) apiURL(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", b.apiBase, b.token, method)
}

func (b *TelegramBot) setPending(chatID int64, messageID int, kind string, query string, offset int, items []apputils.SearchResultItem, hasNext bool, replyToID int, title string) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	now := time.Now()
	for k, v := range b.pending {
		if now.Sub(v.CreatedAt) > pendingTTL {
			delete(b.pending, k)
		}
	}
	b.pending[profileKey(chatID, messageID)] = &PendingSelection{
		Kind:             kind,
		Query:            query,
		Title:            title,
		Offset:           offset,
		HasNext:          hasNext,
		Items:            items,
		CreatedAt:        now,
		ReplyToMessageID: replyToID,
		ResultsMessageID: messageID,
	}
}

func (b *TelegramBot) getPending(chatID int64, messageID int) (*PendingSelection, bool) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	pending, ok := b.pending[profileKey(chatID, messageID)]
	return pending, ok
}

func (b *TelegramBot) clearPending(chatID int64, messageID int) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	delete(b.pending, profileKey(chatID, messageID))
}

// parseCommand splits a "/cmd@bot args..." message. It returns the lowercased command,
// the lowercased @-mention target ("" if none), the remaining args, and whether the text
// was a command at all. The caller decides whether a non-empty mention belongs to us.
func parseCommand(text string) (cmd string, mention string, args []string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", nil, false
	}
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return "", "", nil, false
	}
	cmd = strings.TrimPrefix(parts[0], "/")
	if idx := strings.Index(cmd, "@"); idx != -1 {
		mention = strings.ToLower(cmd[idx+1:])
		cmd = cmd[:idx]
	}
	return strings.ToLower(cmd), mention, parts[1:], true
}

// isAppleMusicURL checks if a cleaned token looks like an Apple Music or iTunes URL.
func isAppleMusicURL(token string) bool {
	lower := strings.ToLower(token)
	return strings.Contains(lower, "music.apple.com/") ||
		strings.Contains(lower, "apple.co/") ||
		strings.Contains(lower, "itunes.apple.com/")
}

// isRecognizedDlFlag checks if a token is one of the supported /dl flags.
// If requireHyphen is true, only flags with a leading '-' are matched.
func isRecognizedDlFlag(token string, requireHyphen bool) bool {
	lower := strings.ToLower(token)
	if requireHyphen {
		switch lower {
		case "-aac", "-atmos", "-flac", "-ask", "-art", "-nc", "-tgu", "-dryrun", "-dry-run":
			return true
		default:
			return false
		}
	}
	switch lower {
	case "-aac", "aac", "-atmos", "atmos", "-flac", "flac", "-ask", "ask", "-art", "art",
		"-nc", "nc", "-tgu", "tgu", "-dryrun", "dryrun", "-dry-run", "dry-run":
		return true
	default:
		return false
	}
}

// cleanURLToken strips surrounding brackets, quotes, and trailing punctuation
// often attached to URLs in chat messages. If the URL lacks an explicit scheme,
// it prepends https://.
func cleanURLToken(raw string) string {
	s := strings.Trim(raw, `<>"'()[]{}*`)
	for len(s) > 0 {
		last := s[len(s)-1]
		if last == '.' || last == ',' || last == '!' || last == '?' || last == ':' || last == ';' {
			s = s[:len(s)-1]
		} else {
			break
		}
	}
	s = strings.Trim(s, `<>"'()[]{}*`)
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "music.apple.com/") ||
		strings.HasPrefix(lower, "beta.music.apple.com/") ||
		strings.HasPrefix(lower, "classical.music.apple.com/") ||
		strings.HasPrefix(lower, "apple.co/") ||
		strings.HasPrefix(lower, "itunes.apple.com/") {
		s = "https://" + s
	}
	return s
}

// extractDirectDownloadArgs inspects a non-command message. If it contains at least
// one Apple Music link, it returns the args (links + flags) to be forwarded to /dl.
func extractDirectDownloadArgs(text string) ([]string, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil, false
	}

	hasURL := false
	allRecognized := true
	for _, f := range fields {
		cleaned := cleanURLToken(f)
		if isAppleMusicURL(cleaned) {
			hasURL = true
		} else if !isRecognizedDlFlag(f, false) {
			allRecognized = false
		}
	}

	if !hasURL {
		return nil, false
	}

	var args []string
	if allRecognized {
		// The message consists solely of links and flags (bare or hyphenated).
		for _, f := range fields {
			cleaned := cleanURLToken(f)
			if isAppleMusicURL(cleaned) {
				args = append(args, cleaned)
			} else {
				args = append(args, f)
			}
		}
	} else {
		// The message includes surrounding/conversational text (e.g. share sheet title).
		// Extract only valid Apple Music URLs and explicit hyphenated flags.
		for _, f := range fields {
			cleaned := cleanURLToken(f)
			if isAppleMusicURL(cleaned) {
				args = append(args, cleaned)
			} else if isRecognizedDlFlag(f, true) {
				args = append(args, f)
			}
		}
	}

	return args, len(args) > 0
}

func normalizeInlineSongSearchTerm(query string) string {
	fields := strings.Fields(strings.TrimSpace(query))
	if len(fields) < 2 {
		return strings.TrimSpace(query)
	}
	cmd := strings.TrimPrefix(strings.ToLower(fields[0]), "/")
	switch cmd {
	case "search_song", "serach_song":
		return strings.Join(fields[1:], " ")
	default:
		return strings.TrimSpace(query)
	}
}

func inlineSearchResultID(kind string, itemID string, index int) string {
	return fmt.Sprintf("%s:%s:%d", kind, itemID, index)
}

// songIDFromURLParam returns the song id carried in an Apple Music album link's
// ?i= query param, or "" if absent/unparseable.
func songIDFromURLParam(link string) string {
	parsed, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Query().Get("i"))
}

func songIDFromInlineResultID(resultID string) string {
	parts := strings.Split(resultID, ":")
	if len(parts) < 2 || parts[0] != "song" {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func inlineSearchTitle(item apputils.SearchResultItem) string {
	title := strings.TrimSpace(item.Name)
	switch strings.ToLower(item.ContentRating) {
	case "explicit":
		title = "[E] " + title
	case "clean":
		title = "[C] " + title
	}
	return title
}

func inlineSearchMessageText(kind string, item apputils.SearchResultItem) string {
	switch kind {
	case "song":
		title := inlineSearchTitle(item)
		if title == "" {
			return strings.TrimSpace(item.Detail)
		}
		if item.Detail != "" {
			return title + "\n" + item.Detail
		}
		return title
	case "album":
		if item.ID == "" {
			return ""
		}
		return "/albumid " + item.ID
	case "artist":
		if item.ID == "" {
			return ""
		}
		text := "/artistid " + item.ID
		if item.Name != "" {
			text += " " + item.Name
		}
		return text
	default:
		return ""
	}
}

func inlinePendingMessageText(kind string, item apputils.SearchResultItem, fallback string) string {
	if kind != "song" {
		return fallback
	}
	text := strings.TrimSpace(fallback)
	if text == "" {
		text = strings.TrimSpace(item.Name)
	}
	if text == "" {
		return "Preparing audio..."
	}
	return text + "\nPreparing audio..."
}

func inlineSearchReplyMarkup(item apputils.SearchResultItem) *InlineKeyboardMarkup {
	url := strings.TrimSpace(item.URL)
	if url == "" {
		return nil
	}
	return &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{
					Text: "Apple Music",
					Url:  url,
				},
			},
		},
	}
}

func searchTypeKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: "🎵 Songs", CallbackData: "srch:type:song", Style: "primary"},
				{Text: "💿 Albums", CallbackData: "srch:type:album", Style: "primary"},
			},
			{
				{Text: "🎤 Artists", CallbackData: "srch:type:artist", Style: "primary"},
				{Text: "📃 Playlists", CallbackData: "srch:type:playlist", Style: "primary"},
			},
			{
				{Text: "✕ Cancel", CallbackData: "srch:cancel", Style: "danger"},
			},
		},
	}
}

func searchEmptyKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: "‹ Change type", CallbackData: "srch:back"},
				{Text: "✕ Cancel", CallbackData: "srch:cancel", Style: "danger"},
			},
		},
	}
}

func buildSearchKeyboard(count int, page int, hasPrev bool, hasNext bool, allowBack bool) InlineKeyboardMarkup {
	rowSize := 4
	rows := [][]InlineKeyboardButton{}
	row := []InlineKeyboardButton{}
	for i := 1; i <= count; i++ {
		row = append(row, InlineKeyboardButton{
			Text:         strconv.Itoa(i),
			CallbackData: fmt.Sprintf("sel:%d", i),
		})
		if len(row) == rowSize {
			rows = append(rows, row)
			row = []InlineKeyboardButton{}
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if hasPrev || hasNext {
		navRow := []InlineKeyboardButton{}
		if hasPrev {
			navRow = append(navRow, InlineKeyboardButton{
				Text:         "‹ Prev",
				CallbackData: "page:-1",
			})
		}
		navRow = append(navRow, InlineKeyboardButton{
			Text:         fmt.Sprintf("Page %d", page),
			CallbackData: "srch:nop",
		})
		if hasNext {
			navRow = append(navRow, InlineKeyboardButton{
				Text:         "Next ›",
				CallbackData: "page:1",
			})
		}
		rows = append(rows, navRow)
	}
	if allowBack {
		rows = append(rows, []InlineKeyboardButton{
			{Text: "‹ Change type", CallbackData: "srch:back"},
			{Text: "✕ Cancel", CallbackData: "srch:cancel", Style: "danger"},
		})
	} else {
		rows = append(rows, []InlineKeyboardButton{
			{Text: "✕ Close", CallbackData: "srch:cancel", Style: "danger"},
		})
	}
	return InlineKeyboardMarkup{
		InlineKeyboard: rows,
	}
}

// buildArtistAlbumsKeyboard extends the paginated album selector with a button
// to open the full artist discography / scope selector.
func buildArtistAlbumsKeyboard(count int, page int, hasPrev bool, hasNext bool) InlineKeyboardMarkup {
	kb := buildSearchKeyboard(count, page, hasPrev, hasNext, false)
	discRow := []InlineKeyboardButton{
		{Text: "🎼 Download discography", CallbackData: "srch:artist_scope", Style: "primary"},
	}
	if len(kb.InlineKeyboard) == 0 {
		kb.InlineKeyboard = [][]InlineKeyboardButton{discRow}
		return kb
	}
	// Insert right before the trailing Close row.
	insertAt := len(kb.InlineKeyboard) - 1
	rows := make([][]InlineKeyboardButton, 0, len(kb.InlineKeyboard)+1)
	rows = append(rows, kb.InlineKeyboard[:insertAt]...)
	rows = append(rows, discRow)
	rows = append(rows, kb.InlineKeyboard[insertAt:]...)
	kb.InlineKeyboard = rows
	return kb
}

// buildCoverCaption creates a caption for the album cover photo using track metadata.
// sendDeliverySummary posts a Bot API 10.1 Rich Message summarizing a completed
// multi-track delivery: an H2 release heading and a table of (#, track, size,
// format) plus a footer with the total. Single-track and music-video/artwork
// deliveries skip it (the file itself is the summary). It is best-effort — a
// failure is swallowed so it never blocks the delivery flow — and degrades to a
// plain-text list when the API can't serve rich content.
func (b *TelegramBot) sendDeliverySummary(ctx context.Context, chatID int64, paths []string, format string, replyToID int) {
	if len(paths) < 2 {
		return
	}
	metas := make([]AudioMeta, 0, len(paths))
	for _, p := range paths {
		m, ok := getDownloadedMeta(ctx, p)
		if !ok {
			m.Title = filepath.Base(p)
		} else if m.Title == "" {
			m.Title = filepath.Base(p)
		}
		if m.AlbumName == "" && m.PlaylistName == "" {
			dir := filepath.Base(filepath.Dir(p))
			if dir != "." && dir != "" {
				m.AlbumName = dir
			}
		}
		if m.SizeBytes <= 0 {
			if info, err := os.Stat(p); err == nil {
				m.SizeBytes = info.Size()
			}
		}
		metas = append(metas, m)
	}
	b.sendDeliverySummaryFromMetas(ctx, chatID, metas, format, replyToID)
}

func (b *TelegramBot) sendDeliverySummaryFromMetas(ctx context.Context, chatID int64, metas []AudioMeta, format string, replyToID int) {
	if len(metas) < 2 {
		return
	}

	type row struct {
		num    int
		title  string
		artist string
		size   int64
	}
	rows := make([]row, 0, len(metas))
	var totalBytes int64
	albumName, albumArtist, quality, codec, actualFormat, playlistName, playlistArtist := "", "", "", "", "", "", ""

	for i, meta := range metas {
		title := meta.Title
		if title == "" {
			title = fmt.Sprintf("Track %d", i+1)
		}
		r := row{num: i + 1, title: title, artist: meta.Performer, size: meta.SizeBytes}
		totalBytes += r.size
		if albumName == "" {
			albumName = meta.AlbumName
			albumArtist = meta.Performer
		}
		if quality == "" {
			quality = meta.Quality
			codec = meta.Codec
		}
		if actualFormat == "" && meta.ActualFormat != "" {
			actualFormat = meta.ActualFormat
		}
		if playlistName == "" && meta.PlaylistName != "" {
			playlistName = meta.PlaylistName
			playlistArtist = meta.PlaylistArtist
		}
		rows = append(rows, r)
	}

	if playlistName != "" {
		albumName = playlistName
		albumArtist = playlistArtist
	}
	if albumName == "" {
		albumName = "Unknown"
	}
	fmtLabel := strings.ToUpper(normalizeTelegramFormat(format))
	if q := formatQualityDisplay(quality, codec, actualFormat); q != "" {
		fmtLabel = q
	}

	heading := albumName
	if albumArtist != "" {
		heading = albumArtist + " — " + albumName
	}
	if rs := ripStateFrom(ctx); rs != nil {
		if title := rs.getCollectionTitle(); title != "" {
			heading = title
		}
	}

	// Rich Markdown. The track list lives in a collapsible <details> block (Bot API
	// 10.1 renders supported HTML directly) — collapsed by default since this is a
	// historical summary the user can expand on demand. The track number folds into
	// the Track cell ("1 · Artist — Title") so there's no wide right-aligned "#"
	// column. Blank lines around the table keep GFM parsing it inside the details.
	var rb strings.Builder
	fmt.Fprintf(&rb, "## %s %s\n", symDone, escapeRichMD(truncateStatusTitle(heading, 80)))
	fmt.Fprintf(&rb, "<details>\n<summary>%d tracks · %s · %s</summary>\n\n", len(rows), formatBytes(totalBytes), escapeRichMD(fmtLabel))
	rb.WriteString("| Track | Size |\n|:------|-----:|\n")
	for _, r := range rows {
		t := r.title
		if r.artist != "" {
			t = r.artist + " — " + t
		}
		fmt.Fprintf(&rb, "| %d · %s | %s |\n", r.num, escapeRichMD(truncateStatusTitle(t, 48)), formatBytes(r.size))
	}
	rb.WriteString("\n</details>\n")
	fmt.Fprintf(&rb, "\n> Delivered %d files · %s total\n", len(rows), formatBytes(totalBytes))

	// Plain fallback.
	var pb strings.Builder
	fmt.Fprintf(&pb, "%s %s\n%d tracks · %s · %s\n", symDone, heading, len(rows), formatBytes(totalBytes), fmtLabel)
	for _, r := range rows {
		t := r.title
		if r.artist != "" {
			t = r.artist + " — " + t
		}
		fmt.Fprintf(&pb, "%2d. %s  (%s)\n", r.num, t, formatBytes(r.size))
	}

	_, _ = b.sendRichMessage(chatID, rb.String(), strings.TrimRight(pb.String(), "\n"), nil, replyToID)
}

func buildCoverCaption(ctx context.Context, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	for _, p := range paths {
		if meta, ok := getDownloadedMeta(ctx, p); ok && meta.PlaylistName != "" {
			total := meta.PlaylistTrackCount
			if total <= 0 {
				total = len(paths)
			}
			return buildPlaylistCoverCaption(meta.PlaylistName, total)
		}
	}
	artist := ""
	albumName := ""
	releaseDate := ""
	quality := ""
	codec := ""
	actualFormat := ""
	albumTrackCount := 0

	for _, p := range paths {
		if meta, ok := getDownloadedMeta(ctx, p); ok {
			if albumTrackCount == 0 && meta.AlbumTrackCount > 0 {
				albumTrackCount = meta.AlbumTrackCount
			}
			if actualFormat == "" && meta.ActualFormat != "" {
				actualFormat = meta.ActualFormat
			}
			if artist == "" && meta.Performer != "" {
				artist = meta.Performer
			}
			if albumName == "" && meta.AlbumName != "" {
				albumName = meta.AlbumName
			}
			if releaseDate == "" && meta.ReleaseDate != "" {
				releaseDate = meta.ReleaseDate
			}
			if quality == "" && meta.Quality != "" {
				quality = meta.Quality
			}
			if codec == "" && meta.Codec != "" {
				codec = meta.Codec
			}
		}
	}

	if albumName == "" {
		albumName = filepath.Base(filepath.Dir(paths[0]))
		if albumName == "." || albumName == "" {
			albumName = "Unknown"
		}
	}

	qualityDisplay := formatQualityDisplay(quality, codec, actualFormat)

	lines := []string{}
	// Skip the Artist line entirely when unknown rather than printing a blank field.
	if artist != "" {
		lines = append(lines, fmt.Sprintf("Artist : %s", artist))
	}
	lines = append(lines, fmt.Sprintf("Album : %s", albumName))
	// Omit an unknown release date rather than printing a blank field.
	if releaseDate != "" {
		lines = append(lines, fmt.Sprintf("Release Date : %s", formatReleaseDate(releaseDate)))
	}
	totalTracks := len(paths)
	if albumTrackCount > totalTracks {
		totalTracks = albumTrackCount
	}
	lines = append(lines,
		fmt.Sprintf("Total Tracks : %d", totalTracks),
		fmt.Sprintf("Quality : %s", qualityDisplay),
	)
	return strings.Join(lines, "\n")
}

func buildPlaylistCoverCaption(name string, totalTracks int) string {
	return fmt.Sprintf("Playlist : %s\nTotal Tracks : %d", name, totalTracks)
}

// Playlist gap tracks live in their own album folders. Use the playlist's
// artwork explicitly rather than discovering a song's album cover there.
func (b *TelegramBot) sendDownloadedCollectionCover(ctx context.Context, chatID int64, paths []string, replyToID int) {
	if len(paths) == 0 {
		return
	}
	for _, p := range paths {
		if meta, ok := getDownloadedMeta(ctx, p); ok && meta.PlaylistName != "" {
			b.sendCollectionCover(chatID, &collectionMeta{
				name:       meta.PlaylistName,
				artworkURL: meta.PlaylistArtworkURL,
				isPlaylist: true,
			}, "", meta.PlaylistTrackCount, replyToID)
			return
		}
	}
	if coverPath := findCoverFile(filepath.Dir(paths[0])); coverPath != "" {
		b.sendCoverWithPref(chatID, coverPath, buildCoverCaption(ctx, paths), replyToID)
	}
}

// formatQualityDisplay renders the caption's Quality field as "<codec> <spec>",
// e.g. "ALAC 24Bit - 48kHz", "AAC 256Kbps", "Dolby Atmos (E-AC3) 768Kbps". The
// codec label prefers the REAL probed format (actualFormat) over the requested one
// (codec), so a fallback (lossless→AAC, Widevine AAC) is labelled correctly.
func formatQualityDisplay(quality, codec, actualFormat string) string {
	label := codecLabel(actualFormat)
	if label == "" {
		label = codecLabel(codec)
	}

	spec := quality
	// ALAC quality format: "24B-48.0kHz" → "24Bit - 48kHz"
	if m := codecSpecPattern.FindStringSubmatch(spec); len(m) == 3 {
		sampleRate := strings.TrimSuffix(m[2], ".0")
		spec = fmt.Sprintf("%sBit - %skHz", m[1], sampleRate)
	}

	switch {
	case label != "" && spec != "":
		return label + " " + spec
	case label != "":
		return label
	case spec != "":
		return spec
	}
	return "Unknown"
}

// codecLabel maps a format/codec token (either the canonical ActualFormat
// "alac|aac|flac|atmos" or the requested "ALAC|AAC|ATMOS") to a caption label.
// Returns "" for unknown tokens so callers can fall back.
func codecLabel(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "alac":
		return "ALAC"
	case "aac":
		return "AAC"
	case "flac":
		return "FLAC"
	case "atmos", "ec-3", "ec3", "eac3", "e-ac3":
		return "Dolby Atmos (E-AC3)"
	}
	return ""
}

// cancelTask cancels a task by its ID.
func (b *TelegramBot) cancelTask(chatID int64, taskID string, replyToID int) {
	if taskID == "" {
		_ = b.sendMessageWithReply(chatID, "Usage: /stop_<task_id>", nil, replyToID)
		return
	}
	b.queueMu.Lock()
	// Check active task
	if b.activeReq != nil && b.activeReq.taskID == taskID {
		if b.activeReq.cancel != nil {
			b.activeReq.cancel()
		}
		b.queueMu.Unlock()
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⛔ Task %s stopped.", taskID), nil, replyToID)
		return
	}
	// Check queued tasks
	found := false
	var cancelledTransferID string
	for i, req := range b.queuedReqs {
		if req.taskID == taskID {
			if req.cancel != nil {
				req.cancel()
			}
			cancelledTransferID = req.transferID
			b.queuedReqs = append(b.queuedReqs[:i], b.queuedReqs[i+1:]...)
			found = true
			break
		}
	}
	b.queueMu.Unlock()
	if found {
		b.setTransferStatus(cancelledTransferID, transferStatusCancelled, "")
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⛔ Queued task %s stopped.", taskID), nil, replyToID)
	} else {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Task %s not found.", taskID), nil, replyToID)
	}
}

// cancelAllTasksLocked cancels every in-flight unit of work — the active task
// and everything queued — and returns how many it stopped along with the
// transfer IDs of removed queued jobs so callers can mark them cancelled after
// releasing queueMu. It assumes b.queueMu is already held.
func (b *TelegramBot) cancelAllTasksLocked() (int, []string) {
	n := 0
	var queuedTransferIDs []string
	if b.activeReq != nil {
		if b.activeReq.cancel != nil {
			b.activeReq.cancel()
		}
		n++
	}
	for _, req := range b.queuedReqs {
		if req.cancel != nil {
			req.cancel()
		}
		if req.transferID != "" {
			queuedTransferIDs = append(queuedTransferIDs, req.transferID)
		}
		n++
	}
	b.queuedReqs = nil
	return n, queuedTransferIDs
}

// cancelAllTasks is the /stopall handler: admin-only blanket cancel of all running
// and queued tasks, with a single summary reply.
func (b *TelegramBot) cancelAllTasks(chatID int64, replyToID int) {
	b.queueMu.Lock()
	n, queuedTransferIDs := b.cancelAllTasksLocked()
	b.queueMu.Unlock()
	for _, id := range queuedTransferIDs {
		b.setTransferStatus(id, transferStatusCancelled, "")
	}
	if n == 0 {
		_ = b.sendMessageWithReply(chatID, "No active or queued tasks to stop.", nil, replyToID)
		return
	}
	_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⛔ Stopped %d task(s).", n), nil, replyToID)
}

// adminRestart is the /restart handler: stop in-flight work, purge the local audio
// caches, cycle the wrapper-manager containers, then exit the process so Docker's
// `restart: unless-stopped` policy brings the bot back. Restarting the wrappers
// needs the Docker socket mounted into the bot (docker-compose.yml); if it isn't,
// that step degrades to a warning and the bot still restarts itself. All mutable
// state (cache, schedule, profiles) is persisted atomically to bot/state/, so an
// abrupt exit is safe.
func (b *TelegramBot) adminRestart(chatID int64, replyToID int) {
	// Send the confirmation FIRST — sendMessageWithReply is a synchronous HTTP call,
	// so it returns only once Telegram has accepted the message, guaranteeing it lands
	// before os.Exit below.
	_ = b.sendMessageWithReply(chatID, "♻️ Restarting Karen and the wrapper-managers… back in a few seconds.", nil, replyToID)

	// Cancel everything in-flight so files are released (otherwise purgeDownloadCaches
	// self-skips on its busy / anyInUse() guards) and no rip is mid-decrypt on a
	// wrapper we're about to cycle.
	b.queueMu.Lock()
	_, queuedTransferIDs := b.cancelAllTasksLocked()
	b.queueMu.Unlock()
	for _, id := range queuedTransferIDs {
		b.setTransferStatus(id, transferStatusCancelled, "")
	}

	// Give just-cancelled downloads a brief window to unwind and release in-use
	// refs so the purge below can actually reclaim disk before exit.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b.queueMu.Lock()
		busy := b.inProgress
		b.queueMu.Unlock()
		if !busy && !anyInUse() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Best-effort: the startup purge and periodic purge ticker are backstops if a
	// just-cancelled upload still briefly holds files past the wait window.
	b.purgeDownloadCaches()

	// Cycle the wrapper-manager containers via the Docker socket. Best-effort: a
	// missing socket / permission denial / absent container just yields a warning;
	// the bot still restarts itself below.
	if failed := restartAllWrappers(); len(failed) > 0 {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⚠️ Couldn't restart wrapper(s): %s. Is the Docker socket mounted? Restarting the bot anyway.", strings.Join(failed, ", ")), nil, replyToID)
	}

	fmt.Println("Admin /restart: exiting for Docker to restart the container.")
	flushAndClosePersistentLogs()
	os.Exit(0)
}

func (b *TelegramBot) handleLogsCommand(chatID int64, args []string, replyToID int) {
	mode := "events"
	tailArgs := args
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "events", "event", "anomalies":
			mode = "events"
			tailArgs = args[1:]
		case "bot", "full", "all":
			mode = "bot"
			tailArgs = args[1:]
		case "tail":
			mode = "tail"
			tailArgs = args[1:]
		case "status", "summary", "info":
			mode = "status"
		}
	}

	summary := persistentLogsSummary()
	if mode == "status" {
		_ = b.sendMessageWithReply(chatID, summary, nil, replyToID)
		return
	}

	logsDir := persistentLogsDir()
	if mode == "tail" {
		n := parseTailCount(tailArgs)
		target := filepath.Join(logsDir, botLogFileName)
		lines, err := tailLogFileLines(target, n, 256*1024)
		if err != nil {
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("%s\n\nCouldn't read %s: %v", summary, botLogFileName, err), nil, replyToID)
			return
		}
		if len(lines) == 0 {
			_ = b.sendMessageWithReply(chatID, summary+"\n\n(bot.log is empty)", nil, replyToID)
			return
		}
		body := strings.Join(lines, "\n")
		if len(body) > maxTelegramTextChars {
			body = "…(truncated)…\n" + body[len(body)-maxTelegramTextChars:]
		}
		_ = b.sendMessageWithReply(chatID, body, nil, replyToID)
		return
	}

	srcName := eventsLogFileName
	displayName := "karen-events.jsonl"
	if mode == "bot" {
		srcName = botLogFileName
		displayName = "karen-bot.log"
	}
	srcPath := filepath.Join(logsDir, srcName)
	maxBytes := b.maxFileBytes
	if maxBytes <= 0 {
		maxBytes = 50 * 1024 * 1024
	}
	// Leave headroom below Bot API's upload cap for multipart overhead.
	if maxBytes > 45*1024*1024 {
		maxBytes = 45 * 1024 * 1024
	}
	tmpPath, truncated, err := copyTailToTempFile(srcPath, maxBytes, "karen-log")
	if err != nil {
		if os.IsNotExist(err) {
			if mode == "events" {
				_ = b.sendMessageWithReply(chatID, summary+"\n\nNo edge-case events recorded yet.", nil, replyToID)
			} else {
				_ = b.sendMessageWithReply(chatID, summary+"\n\nNo bot log data recorded yet.", nil, replyToID)
			}
			return
		}
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("%s\n\nFailed to snapshot %s: %v", summary, srcName, err), nil, replyToID)
		return
	}
	defer os.Remove(tmpPath)
	if truncated {
		summary += fmt.Sprintf("\n(Sending latest %s of %s)", formatBytes(maxBytes), srcName)
	}
	_ = b.sendMessageWithReply(chatID, summary, nil, replyToID)
	if err := b.sendDocumentFile(chatID, tmpPath, displayName, replyToID, nil, ""); err != nil {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to send %s: %v", displayName, err), nil, replyToID)
	}
}

// =============================================================================
// /help and /start — a compact, button-driven help card (Bot API 10.1 Rich UI).
//
// The old help dumped four tables in one wall of text. This is a short landing
// card with nav buttons; each section (Commands / Flags / Delivery / Examples)
// is one Rich Message edited in place, with a Back button home. Navigation is
// stateless and read-only, so — unlike /profile — taps aren't owner-guarded;
// anyone in the chat can browse. Callbacks are namespaced under "help:".
// =============================================================================

// handleHelpCommand sends the help landing card.
func (b *TelegramBot) handleHelpCommand(chatID int64, replyToID int) {
	_, _ = b.sendRichMessage(chatID, helpRich("home"), helpPlain("home"), helpMarkup("home"), replyToID)
}

// handleHelpCallback routes a "help:nav:<panel>" tap by editing the card in place.
func (b *TelegramBot) handleHelpCallback(cb *CallbackQuery, data string) string {
	panel := strings.TrimPrefix(data, "help:nav:")
	if panel == "" {
		panel = "home"
	}
	_, _ = b.editMessageRich(cb.Message.Chat.ID, cb.Message.MessageID,
		helpRich(panel), helpPlain(panel), helpMarkup(panel))
	return ""
}

// helpMarkup returns the keyboard for a help panel: nav buttons on home, a single
// Back button on every section.
func helpMarkup(panel string) InlineKeyboardMarkup {
	if panel == "home" {
		return InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: "📥 Commands", CallbackData: "help:nav:commands", Style: "primary"},
				{Text: "🚩 Flags", CallbackData: "help:nav:flags", Style: "primary"},
			},
			{
				{Text: "📦 Delivery", CallbackData: "help:nav:delivery", Style: "primary"},
				{Text: "💡 Examples", CallbackData: "help:nav:examples", Style: "primary"},
			},
		}}
	}
	return InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{
		{{Text: "‹ Back", CallbackData: "help:nav:home"}},
	}}
}

// helpRich renders one help panel as Bot API 10.1 Rich Markdown.
func helpRich(panel string) string {
	switch panel {
	case "commands":
		return strings.TrimSpace(`
## 📥 Commands

| Command | What it does |
|:--------|:-------------|
| ` + "`/dl <link> [flags]`" + ` | Download a song, album, MV, station, artist, or playlist |
| ` + "`/search <query>`" + ` | Search Apple Music (or type a name directly in DM) |
| ` + "`/check <link>`" + ` | Inspect a link: track count + metadata, or an artist breakdown |
| ` + "`/status`" + ` · ` + "`/queue`" + ` | Show the active task and queue |
| ` + "`/resume`" + ` | Resume downloads interrupted by a stop/restart |
| ` + "`/settings`" + ` | Configure global rip settings (all buttons) |
| ` + "`/stop_<id>`" + ` | Cancel a running or queued download |
| ` + "`/help`" + ` | Show this card |

> Tip: set your defaults once in ` + "`/settings`" + ` and you can paste an Apple Music link directly without ` + "`/dl`" + `!
`)
	case "flags":
		return strings.TrimSpace(`
## 🚩 Flags

Append to any ` + "`/dl`" + `. Default quality is **ALAC**.

| Flag | Effect |
|:-----|:-------|
| ` + "`-aac`" + ` | Download in AAC-LC format |
| ` + "`-atmos`" + ` | Download in Dolby Atmos format |
| ` + "`-flac`" + ` | Re-encode lossless ALAC to FLAC |
| ` + "`-ask`" + ` | List available quality targets first and pick one |
| ` + "`-art`" + ` | Grab cover + motion artwork (no audio) |
| ` + "`-nc`" + ` | No-cache: delete any cached copy, re-rip fresh |

> ` + "`-aac`" + `, ` + "`-atmos`" + `, ` + "`-flac`" + `, and ` + "`-ask`" + ` are mutually exclusive.
`)
	case "delivery":
		return strings.TrimSpace(`
## 📦 Delivery & limits

**1-by-1 streaming** — tracks are downloaded, processed, uploaded directly to Telegram, and cleaned off disk one song at a time in track order.

**Bulk** — pass several links (space- or line-separated) to queue them at once. Covers songs, albums, MVs, and stations; send playlists and artists one at a time. Flags apply to every link.
`)
	case "examples":
		return strings.TrimSpace(`
## 💡 Examples

` + "```" + `
/dl https://music.apple.com/album/123456
/dl https://music.apple.com/album/123456 -aac
/dl https://music.apple.com/song/789012 -atmos
/dl <album> <song> <mv>          (bulk: queue all three)
/check https://music.apple.com/artist/123456
` + "```" + `
`)
	default: // home
		return strings.TrimSpace(`
# 🎧 Karen — Apple Music downloader

Rips lossless **ALAC**, **Dolby Atmos**, and **AAC** from Apple Music straight to your chat.

**Quick start:** paste an Apple Music link directly or send ` + "`/dl <apple-music-link>`" + ` — that's it.

Tap below for the rest, or set your defaults in ` + "`/settings`" + `.
`)
	}
}

// helpPlain is the pre-10.1 fallback for each help panel.
func helpPlain(panel string) string {
	switch panel {
	case "commands":
		return strings.TrimSpace(`
Commands:
/dl <link> [flags]   download a song, album, MV, station, artist, or playlist
/search <query>      search Apple Music (or type a name directly in DM)
/check <link>        inspect a link: track count + metadata, or artist breakdown
/status or /queue    show the active task and queue
/resume              resume downloads interrupted by a stop/restart
/settings            configure global rip settings (buttons)
/stop_<id>           cancel a running or queued download
/help                show this message
`)
	case "flags":
		return strings.TrimSpace(`
Flags (append to any /dl; default quality is ALAC):
  -aac     download in AAC-LC format
  -atmos   download in Dolby Atmos format
  -flac    re-encode lossless ALAC to FLAC
  -ask     list available quality targets first and pick one
  -art     grab cover + motion artwork (no audio)
  -nc      no-cache: delete any cached copy and re-rip fresh

-aac, -atmos, -flac, and -ask are mutually exclusive.
`)
	case "delivery":
		return strings.TrimSpace(`
Delivery & limits

1-by-1 streaming: tracks are downloaded, processed, uploaded directly to
Telegram, and cleaned off disk one song at a time in track order.

Bulk: pass several links (space- or line-separated) to queue them at once. Covers
songs, albums, music videos, and stations; send playlists and artists one at a
time. Flags apply to every link.
`)
	case "examples":
		return strings.TrimSpace(`
Examples:
/dl https://music.apple.com/album/123456
/dl https://music.apple.com/album/123456 -aac
/dl https://music.apple.com/song/789012 -atmos
/dl <album> <song> <mv>          (bulk: queue all three)
/check https://music.apple.com/artist/123456
`)
	default: // home
		return strings.TrimSpace(`
Karen — Apple Music downloader

Rips lossless ALAC, Dolby Atmos, and AAC from Apple Music straight to your chat.

Quick start: paste an Apple Music link directly or send /dl <apple-music-link>.

Commands: /dl, /check, /status, /resume, /settings, /stop_<id>, /help
Set your defaults in /settings.
`)
	}
}
