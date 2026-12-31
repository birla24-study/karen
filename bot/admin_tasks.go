package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"main/utils/ampapi"
)

// =============================================================================
// Persistent bot state (global /profile)
//
// Lives in telegram-state.json next to the media cache inside the bind-mounted
// ./bot/state directory so atomic saves persist across deploys.
// =============================================================================

// UserPrefs stores the global saved rip profile. Every field is "unset" at its
// zero value (empty string, nil pointer, or 0), and an unset field means "inherit
// the global config default". Pointers are used for tri-state booleans (nil =
// inherit, &true / &false = explicit) so a saved "off" is distinguishable from
// "never set".
type UserPrefs struct {
	// Core
	Codec          string `json:"codec"`                     // "" | alac | flac | aac | atmos | ask
	Quality        string `json:"quality"`                   // "" | redbook | hires  (AlacMax/AtmosMax)
	LyricMode      string `json:"lyric_mode"`                // "" | off | static | synced | word
	LyricProvider  string `json:"lyric_provider,omitempty"`  // "" | lrclib | netease
	EmbedLrc       *bool  `json:"embed_lrc"`                 // nil = inherit config default
	CoverDelivery  string `json:"cover_delivery"`            // "" | photo | document
	AnimatedArt    *bool  `json:"animated_art"`              // include motion artwork
	EmbedCover     *bool  `json:"embed_cover"`               // embed cover in the audio file
	// Selected extras
	AacType        string `json:"aac_type"`        // "" | aac-lc | aac | he-aac | binaural | downmix
	ExplicitChoice string `json:"explicit_choice"` // "" | explicit | clean
	AppleMaster    *bool  `json:"apple_master"`    // prefer Apple Digital Master
	CoverFormat    string `json:"cover_format"`    // "" | jpg | png | original
	CoverSize      string `json:"cover_size"`      // "" | e.g. 1000x1000 | 3000x3000
	Language       string `json:"language"`        // "" | metadata/lyric locale (e.g. ja, en)
	MVMax            int    `json:"mv_max"`                       // 0=inherit | -1=best (uncapped) | 360|480|720|1080|2160
	SilentDelivery   *bool  `json:"silent_delivery"`              // disable_notification on sends
	ArtistDryRun      *bool  `json:"artist_dry_run,omitempty"`      // send dummy track lists instead of ripping
	ArtistSkipDeluxe  *bool  `json:"artist_skip_deluxe,omitempty"`  // skip deluxe/alternate editions when original exists
	ArtistIncludeMVs  *bool  `json:"artist_include_mvs,omitempty"`  // also download music videos when ripping entire discography
	AutoStopCodespace *bool  `json:"auto_stop_codespace,omitempty"` // stop Codespace after queue goes idle (one-shot)
	UpdatedAtUnix     int64  `json:"updated_at_unix"`
}

// telegramStateFile persists the single global /profile. UserPrefs is kept only
// for one-time backward-compatible migration of legacy per-admin profiles.
type telegramStateFile struct {
	Version       int                  `json:"version"`
	GlobalProfile *UserPrefs           `json:"global_profile,omitempty"`
	UserPrefs     map[int64]*UserPrefs `json:"user_prefs,omitempty"`
}

// stateFilePayloadLocked snapshots the persistable global profile. Caller must
// hold stateMu.
func (b *TelegramBot) stateFilePayloadLocked() telegramStateFile {
	return telegramStateFile{
		Version:       1,
		GlobalProfile: b.globalProfile,
	}
}

// loadState reads telegram-state.json into globalProfile.
func (b *TelegramBot) loadState() {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	b.globalProfile = nil
	if b.stateFile == "" {
		return
	}
	data, err := os.ReadFile(b.stateFile)
	if err != nil || len(data) == 0 {
		return
	}
	var payload telegramStateFile
	if err := json.Unmarshal(data, &payload); err != nil {
		corruptBackup := b.stateFile + ".corrupt-" + time.Now().Format("20060102-150405")
		if rerr := os.WriteFile(corruptBackup, data, 0644); rerr == nil {
			fmt.Printf("state load: corrupt telegram-state.json backed up to %s: %v\n", corruptBackup, err)
		} else {
			fmt.Println("state load: corrupt telegram-state.json, starting fresh:", err)
		}
		return
	}
	if payload.GlobalProfile != nil {
		p := *payload.GlobalProfile
		b.globalProfile = &p
	}
	// Migrate legacy per-admin UserPrefs into the single global profile once.
	if b.globalProfile == nil && len(payload.UserPrefs) > 0 {
		var migrated *UserPrefs
		for _, adminID := range Config.TelegramAdminIDs {
			if p := payload.UserPrefs[adminID]; p != nil {
				migrated = p
				break
			}
		}
		if migrated == nil {
			for id, p := range payload.UserPrefs {
				if p == nil || !b.admins[id] {
					continue
				}
				if migrated == nil || p.UpdatedAtUnix > migrated.UpdatedAtUnix {
					migrated = p
				}
			}
		}
		if migrated == nil && len(payload.UserPrefs) == 1 {
			for _, p := range payload.UserPrefs {
				migrated = p
			}
		}
		if migrated != nil {
			p := *migrated
			b.globalProfile = &p
		}
	}
}

// saveStateLocked persists current state. Caller must hold stateMu. Atomic tmp +
// rename so a crash mid-write can't truncate it.
func (b *TelegramBot) saveStateLocked() {
	if b.stateFile == "" {
		return
	}
	dir := filepath.Dir(b.stateFile)
	if dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0755)
	}
	payload := b.stateFilePayloadLocked()
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	tmp := b.stateFile + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		fmt.Printf("state save: open %s failed: %v\n", tmp, err)
		return
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		fmt.Printf("state save: write %s failed: %v\n", tmp, err)
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		fmt.Printf("state save: sync %s failed: %v\n", tmp, err)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		fmt.Printf("state save: close %s failed: %v\n", tmp, err)
		return
	}
	if err := os.Rename(tmp, b.stateFile); err != nil {
		_ = os.Remove(tmp)
		fmt.Printf("state save: rename %s -> %s failed: %v\n", tmp, b.stateFile, err)
	}
}

// getGlobalPrefs returns a copy of the global admin profile, or a zero-value
// UserPrefs (every field "unset" → inherit global config) when unset.
func (b *TelegramBot) getGlobalPrefs() UserPrefs {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.globalProfile != nil {
		return *b.globalProfile
	}
	return UserPrefs{}
}

// hasGlobalPrefs reports whether a global profile has been saved.
func (b *TelegramBot) hasGlobalPrefs() bool {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	return b.globalProfile != nil
}

// getPrefs returns the single global profile.
func (b *TelegramBot) getPrefs() UserPrefs {
	return b.getGlobalPrefs()
}

// setPrefs mutates the single global profile under stateMu via the supplied
// callback, stamps UpdatedAtUnix, and persists the whole state file.
func (b *TelegramBot) setPrefs(mutate func(*UserPrefs)) {
	if mutate == nil {
		return
	}
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.globalProfile == nil {
		b.globalProfile = &UserPrefs{}
	}
	mutate(b.globalProfile)
	b.globalProfile.UpdatedAtUnix = time.Now().Unix()
	b.saveStateLocked()
}

// resetPrefs clears the global profile (every field back to inherit-global)
// and persists, preserving AutoStopCodespace since it lives outside /settings.
func (b *TelegramBot) resetPrefs() {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.globalProfile == nil {
		return
	}
	if b.globalProfile.AutoStopCodespace != nil {
		keep := *b.globalProfile.AutoStopCodespace
		b.globalProfile = &UserPrefs{
			AutoStopCodespace: &keep,
			UpdatedAtUnix:     time.Now().Unix(),
		}
	} else {
		b.globalProfile = nil
	}
	b.saveStateLocked()
}

// =============================================================================
// Admin helpers
// =============================================================================

// isAdmin reports whether userID is in the configured admin list (or allows the
// single owner when no admin list is configured? — wait: keep strict match when
// configured, see handleMessage).
func (b *TelegramBot) isAdmin(userID int64) bool {
	return userID != 0 && b.admins[userID]
}

// dryRunDeleteMaxAge is Telegram's Bot API limit for deleting bot messages.
const dryRunDeleteMaxAge = 48 * time.Hour

func (b *TelegramBot) isTransferBusy() bool {
	b.queueMu.Lock()
	busy := b.inProgress
	b.queueMu.Unlock()
	return busy || anyInUse()
}

func (b *TelegramBot) recordDryRunMessage(chatID int64, messageID int, sentAt time.Time) {
	if chatID == 0 || messageID <= 0 {
		return
	}
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	if b.db != nil {
		if err := b.db.RecordDryRunMessage(chatID, messageID, sentAt); err != nil {
			fmt.Printf("dry-run message record failed: %v\n", err)
		}
		return
	}
	b.dryRunMu.Lock()
	b.dryRunMsgs = append(b.dryRunMsgs, DryRunMessage{
		ChatID:    chatID,
		MessageID: messageID,
		SentAt:    sentAt,
	})
	b.dryRunMu.Unlock()
}

func (b *TelegramBot) sendDryRunMessage(chatID int64, text string, replyToID int) {
	msgID, err := b.sendMessageWithReplyReturn(chatID, text, nil, replyToID)
	if err == nil && msgID > 0 {
		b.recordDryRunMessage(chatID, msgID, time.Now())
	}
}

func (b *TelegramBot) listDryRunMessages() []DryRunMessage {
	cutoff := time.Now().Add(-dryRunDeleteMaxAge)
	if b.db != nil {
		_ = b.db.PruneDryRunMessagesBefore(cutoff)
		msgs, err := b.db.ListDryRunMessages()
		if err != nil {
			fmt.Printf("dry-run message list failed: %v\n", err)
			return nil
		}
		return msgs
	}
	b.dryRunMu.Lock()
	defer b.dryRunMu.Unlock()
	kept := make([]DryRunMessage, 0, len(b.dryRunMsgs))
	for _, m := range b.dryRunMsgs {
		if !m.SentAt.IsZero() && m.SentAt.Before(cutoff) {
			continue
		}
		kept = append(kept, m)
	}
	b.dryRunMsgs = kept
	out := make([]DryRunMessage, len(kept))
	copy(out, kept)
	return out
}

func (b *TelegramBot) removeDryRunMessage(chatID int64, messageID int) {
	if b.db != nil {
		_ = b.db.DeleteDryRunMessage(chatID, messageID)
		return
	}
	b.dryRunMu.Lock()
	defer b.dryRunMu.Unlock()
	for i, m := range b.dryRunMsgs {
		if m.ChatID == chatID && m.MessageID == messageID {
			b.dryRunMsgs = append(b.dryRunMsgs[:i], b.dryRunMsgs[i+1:]...)
			return
		}
	}
}

func (b *TelegramBot) purgeMenuView() (string, InlineKeyboardMarkup) {
	fileCount, fileBytes := b.scanDownloadCaches()
	dryMsgs := b.listDryRunMessages()
	busy := b.isTransferBusy()

	var dbLine string
	var dbBtnLabel string
	if b.db != nil {
		st, err := b.db.Stats()
		if err != nil {
			dbLine = fmt.Sprintf("• Database: error reading stats (%v)", err)
			dbBtnLabel = "🗄 Database"
		} else {
			total := st.Songs + st.Docs + st.Transfers
			dbLine = fmt.Sprintf("• Database: %d song(s), %d doc(s), %d transfer(s)", st.Songs, st.Docs, st.Transfers)
			if st.FileSize > 0 {
				dbLine += fmt.Sprintf(" (%s)", formatBytes(st.FileSize))
			}
			dbBtnLabel = fmt.Sprintf("🗄 Database (%d)", total)
		}
	} else {
		b.cacheMu.Lock()
		memSongs := len(b.cache)
		memDocs := len(b.docCache)
		b.cacheMu.Unlock()
		total := memSongs + memDocs
		dbLine = fmt.Sprintf("• Database: %d song(s), %d doc(s) (memory/JSON)", memSongs, memDocs)
		dbBtnLabel = fmt.Sprintf("🗄 Database (%d)", total)
	}

	var sb strings.Builder
	sb.WriteString("🧹 Purge Menu\n\n")
	fmt.Fprintf(&sb, "• Files: %d item(s) (%s)\n", fileCount, formatBytes(fileBytes))
	sb.WriteString(dbLine)
	sb.WriteByte('\n')
	fmt.Fprintf(&sb, "• Dry-run messages: %d msg(s) (<48h)", len(dryMsgs))
	if busy {
		sb.WriteString("\n\n⚠️ Transfer in progress — files & database purge paused until idle.")
	}

	kb := InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: fmt.Sprintf("🗂 Files (%s)", formatBytes(fileBytes)), CallbackData: "purge:files"},
				{Text: dbBtnLabel, CallbackData: "purge:db"},
			},
			{
				{Text: fmt.Sprintf("🧪 Dry run (%d msgs)", len(dryMsgs)), CallbackData: "purge:dry"},
			},
			{
				{Text: "❌ Cancel", CallbackData: "purge:cancel", Style: "danger"},
			},
		},
	}
	return sb.String(), kb
}

func purgeBackKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: "‹ Back", CallbackData: "purge:menu"},
				{Text: "Close", CallbackData: "purge:cancel"},
			},
		},
	}
}

// sendPurgeMenu posts the interactive /purge (/clean, /delete) menu showing
// live file size, database entry counts, and tracked dry-run message count.
func (b *TelegramBot) sendPurgeMenu(chatID int64, replyToID int) {
	text, kb := b.purgeMenuView()
	_ = b.sendMessageWithReply(chatID, text, kb, replyToID)
}

func (b *TelegramBot) handlePurgeCallback(cb *CallbackQuery, action string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID

	switch action {
	case "cancel":
		_ = b.editMessageText(chatID, messageID, "Purge cancelled.", nil)
		return ""
	case "menu":
		text, kb := b.purgeMenuView()
		_ = b.editMessageText(chatID, messageID, text, kb)
		return ""
	case "files":
		if b.isTransferBusy() {
			return "A transfer is in progress — files purge skipped. Try again when idle."
		}
		_ = b.editMessageText(chatID, messageID, "🧹 Purging cached files…", nil)
		go func() {
			msg := b.executePurgeFiles()
			_ = b.editMessageText(chatID, messageID, msg, purgeBackKeyboard())
		}()
		return ""
	case "db":
		if b.isTransferBusy() {
			return "A transfer is in progress — database purge skipped. Try again when idle."
		}
		_ = b.editMessageText(chatID, messageID, "🧹 Purging database…", nil)
		go func() {
			msg := b.executePurgeDB()
			_ = b.editMessageText(chatID, messageID, msg, purgeBackKeyboard())
		}()
		return ""
	case "dry":
		msgs := b.listDryRunMessages()
		if len(msgs) == 0 {
			_ = b.editMessageText(chatID, messageID, "🧹 No tracked dry-run messages to delete.", purgeBackKeyboard())
			return ""
		}
		_ = b.editMessageText(chatID, messageID, fmt.Sprintf("🧪 Deleting %d dry-run message(s)…", len(msgs)), nil)
		go func() {
			msg := b.executePurgeDryRun(msgs)
			_ = b.editMessageText(chatID, messageID, msg, purgeBackKeyboard())
		}()
		return ""
	default:
		return "Unknown purge action."
	}
}

// executePurgeFiles wipes the local download caches on demand. It refuses while
// a transfer is in progress (purgeDownloadCaches also self-guards) so it can
// never yank files out from under an active upload.
func (b *TelegramBot) executePurgeFiles() string {
	if b.isTransferBusy() {
		return "A transfer is in progress — purge skipped. Try again when idle."
	}
	removed, freed, failed := b.purgeDownloadCaches()
	if removed == 0 && failed == 0 {
		return "🧹 Cache already clean (0 B freed)."
	}
	msg := fmt.Sprintf("🧹 Purged %d cached item(s) (%s freed).", removed, formatBytes(freed))
	if failed > 0 {
		msg += fmt.Sprintf(" ⚠️ Failed to remove %d item(s) — check logs.", failed)
	}
	return msg
}

// executePurgeDB clears the SQLite song/document/transfer database along with
// the in-memory caches and legacy telegram-cache.json (so old entries are not
// re-imported on restart). User prefs/state (telegram-state.json), tracked
// dry-run messages, and the MTProto session are untouched.
func (b *TelegramBot) executePurgeDB() string {
	if b.isTransferBusy() {
		return "A transfer is in progress — database purge skipped. Try again when idle."
	}

	var songs, docs, transfers int64
	if b.db != nil {
		var err error
		songs, docs, transfers, err = b.db.PurgeAll()
		if err != nil {
			fmt.Printf("Database purge failed: %v\n", err)
			return fmt.Sprintf("⚠️ Failed to purge database: %v", err)
		}
	}

	b.cacheMu.Lock()
	memSongs := len(b.cache)
	memDocs := len(b.docCache)
	b.cache = make(map[string]CachedAudio)
	b.docCache = make(map[string]CachedDocument)
	b.saveCacheLocked()
	b.cacheMu.Unlock()

	if songs == 0 && docs == 0 && transfers == 0 && memSongs == 0 && memDocs == 0 {
		return "🧹 Database already clean."
	}
	if b.db == nil {
		return fmt.Sprintf("🧹 Purged JSON/memory cache: %d song(s), %d doc(s) cleared.", memSongs, memDocs)
	}
	if songs == 0 && docs == 0 && transfers == 0 {
		return fmt.Sprintf("🧹 Cleared memory/JSON cache: %d song(s), %d doc(s) (SQLite already empty).", memSongs, memDocs)
	}
	return fmt.Sprintf("🧹 Purged database: %d song(s), %d doc(s), %d transfer(s) cleared.", songs, docs, transfers)
}

// executePurgeDryRun deletes all tracked dry-run messages from Telegram.
func (b *TelegramBot) executePurgeDryRun(msgs []DryRunMessage) string {
	deleted := 0
	gone := 0
	failed := 0
	for _, m := range msgs {
		err := b.deleteMessage(m.ChatID, m.MessageID)
		if err == nil {
			deleted++
			b.removeDryRunMessage(m.ChatID, m.MessageID)
			continue
		}
		errLower := strings.ToLower(err.Error())
		if strings.Contains(errLower, "message to delete not found") {
			gone++
			b.removeDryRunMessage(m.ChatID, m.MessageID)
			continue
		}
		if strings.Contains(errLower, "message can't be deleted") {
			failed++
			b.removeDryRunMessage(m.ChatID, m.MessageID)
			continue
		}
		failed++
		fmt.Printf("Dry-run delete failed (chat=%d msg=%d): %v\n", m.ChatID, m.MessageID, err)
	}
	msg := fmt.Sprintf("🧹 Deleted %d dry-run message(s).", deleted)
	if gone > 0 {
		msg += fmt.Sprintf(" (%d already gone)", gone)
	}
	if failed > 0 {
		msg += fmt.Sprintf(" ⚠️ Failed to delete %d message(s).", failed)
	}
	return msg
}

// dhakaZone is UTC+6, used to format /sys timestamps.
var dhakaZone = time.FixedZone("Asia/Dhaka", 6*3600)

// =============================================================================
// Artist rips
// =============================================================================

// artistScope describes a rippable slice of an artist's catalog. apiPath is
// appended to /artists/{id}/ (a relationship like "albums"/"music-videos" or a
// "view/<name>" path). The same keys serve both URL section suffixes and the
// selector-button callback data.
type artistScope struct {
	key     string
	apiPath string
	label   string
	isMV    bool
}

// artistScopeFor maps a section key (URL suffix or button choice) to its Apple
// endpoint. Unknown keys return ok=false so the caller falls back to the
// selector prompt rather than guessing.
func artistScopeFor(key string) (artistScope, bool) {
	switch key {
	case "", "all", "albums":
		return artistScope{key: "all", apiPath: "albums", label: "entire discography"}, true
	case "full-albums":
		return artistScope{key: "full-albums", apiPath: "view/full-albums", label: "full albums"}, true
	case "featured-albums", "essential-albums":
		return artistScope{key: "featured-albums", apiPath: "view/featured-albums", label: "essential albums"}, true
	case "compilation-albums", "compilations":
		return artistScope{key: "compilation-albums", apiPath: "view/compilation-albums", label: "compilations"}, true
	case "singles":
		return artistScope{key: "singles", apiPath: "view/singles", label: "singles & EPs"}, true
	case "music-videos":
		return artistScope{key: "music-videos", apiPath: "music-videos", label: "music videos", isMV: true}, true
	}
	return artistScope{}, false
}

// parseReleaseDate parses Apple Music release dates ("YYYY-MM-DD", "YYYY-MM",
// or "YYYY"). Returns ok=false for empty or unparseable values so callers can
// sort undated releases deterministically after dated ones.
func parseReleaseDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{"2006-01-02", "2006-01", "2006"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func artistReleaseKey(artistName, name string) string {
	normName := strings.Join(strings.Fields(strings.ToLower(name)), " ")
	if normName == "" {
		return ""
	}
	normArtist := strings.Join(strings.Fields(strings.ToLower(artistName)), " ")
	return normArtist + "\x00" + normName
}

func contentRatingRank(rating string) int {
	switch strings.ToLower(strings.TrimSpace(rating)) {
	case "explicit":
		return 2
	case "clean":
		return 0
	default:
		return 1
	}
}

func audioTraitsRank(traits []string) int {
	hasHiRes := false
	hasLossless := false
	hasAtmos := false
	hasLossy := false
	for _, t := range traits {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "hi-res-lossless":
			hasHiRes = true
		case "lossless":
			hasLossless = true
		case "atmos", "spatial":
			hasAtmos = true
		case "lossy-stereo":
			hasLossy = true
		}
	}
	switch {
	case hasHiRes:
		if hasAtmos {
			return 41
		}
		return 40
	case hasLossless:
		if hasAtmos {
			return 31
		}
		return 30
	case hasAtmos:
		return 20
	case hasLossy:
		return 10
	default:
		return 0
	}
}

// isBetterArtistRelease reports whether candidate should replace current when
// two catalog entries represent the same (artistName, name) release.
// Order: explicit > unrated > clean, audioTraits quality, trackCount,
// artwork pixel area, newest releaseDate, then lexicographically smaller ID.
func isBetterArtistRelease(candidate, current ampapi.ArtistSectionItem) bool {
	if cr, cur := contentRatingRank(candidate.ContentRating), contentRatingRank(current.ContentRating); cr != cur {
		return cr > cur
	}
	if ar, cur := audioTraitsRank(candidate.AudioTraits), audioTraitsRank(current.AudioTraits); ar != cur {
		return ar > cur
	}
	if candidate.TrackCount != current.TrackCount {
		return candidate.TrackCount > current.TrackCount
	}
	candArea := int64(candidate.ArtworkWidth) * int64(candidate.ArtworkHeight)
	curArea := int64(current.ArtworkWidth) * int64(current.ArtworkHeight)
	if candArea != curArea {
		return candArea > curArea
	}
	ti, oki := parseReleaseDate(candidate.ReleaseDate)
	tj, okj := parseReleaseDate(current.ReleaseDate)
	if oki != okj {
		return oki // dated beats undated
	}
	if oki && !ti.Equal(tj) {
		return ti.After(tj) // newest beats oldest
	}
	return candidate.ID < current.ID
}

// sortAndDedupeArtistReleases removes duplicate release IDs, collapses
// duplicate (artistName, name) catalog entries using isBetterArtistRelease, and
// sorts surviving releases chronologically (oldest first). Undated entries sort
// last, with deterministic tie-breaking on name and ID.
func sortAndDedupeArtistReleases(items []ampapi.ArtistSectionItem) []ampapi.ArtistSectionItem {
	seenID := make(map[string]bool, len(items))
	bestByKey := make(map[string]int, len(items))
	out := make([]ampapi.ArtistSectionItem, 0, len(items))
	for _, it := range items {
		if it.ID != "" {
			if seenID[it.ID] {
				continue
			}
			seenID[it.ID] = true
		}
		key := artistReleaseKey(it.ArtistName, it.Name)
		if key != "" {
			if idx, exists := bestByKey[key]; exists {
				prev := out[idx]
				if isBetterArtistRelease(it, prev) {
					fmt.Printf("Artist dedupe: dropped %q (%s, tracks=%d, rating=%q, traits=%v, art=%dx%d, date=%s) in favor of %s\n",
						prev.Name, prev.ID, prev.TrackCount, prev.ContentRating, prev.AudioTraits, prev.ArtworkWidth, prev.ArtworkHeight, prev.ReleaseDate, it.ID)
					out[idx] = it
				} else {
					fmt.Printf("Artist dedupe: dropped %q (%s, tracks=%d, rating=%q, traits=%v, art=%dx%d, date=%s) in favor of %s\n",
						it.Name, it.ID, it.TrackCount, it.ContentRating, it.AudioTraits, it.ArtworkWidth, it.ArtworkHeight, it.ReleaseDate, prev.ID)
				}
				continue
			}
			bestByKey[key] = len(out)
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, oki := parseReleaseDate(out[i].ReleaseDate)
		tj, okj := parseReleaseDate(out[j].ReleaseDate)
		if oki != okj {
			return oki // dated releases come before undated ones
		}
		if oki && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		ni := strings.ToLower(strings.TrimSpace(out[i].Name))
		nj := strings.ToLower(strings.TrimSpace(out[j].Name))
		if ni != nj {
			return ni < nj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// artistEditionSuffixRe matches trailing edition qualifiers on Apple Music
// release titles such as "(Deluxe)", "[Expanded Edition]", or " - Special Edition".
var artistEditionSuffixRe = regexp.MustCompile(`(?i)\s*(?:\([^)]*\b(?:deluxe|expanded|special|collector'?s?|bonus\s+tracks?|anniversary|tour\s+edition|international|platinum|diamond|complete\s+(?:edition|collection)|limited\s+edition|exclusive\s+edition|reissue|extended\s+(?:edition|version)|remaster(?:ed)?)\b[^)]*\)|\[[^\]]*\b(?:deluxe|expanded|special|collector'?s?|bonus\s+tracks?|anniversary|tour\s+edition|international|platinum|diamond|complete\s+(?:edition|collection)|limited\s+edition|exclusive\s+edition|reissue|extended\s+(?:edition|version)|remaster(?:ed)?)\b[^\]]*\]|\s+-\s+(?:super\s+)?(?:deluxe|expanded|special|collector'?s?|anniversary|tour|international|platinum|diamond|complete|limited|exclusive|extended|remaster(?:ed)?)(?:\s+(?:edition|version|reissue|collection|set|release|box\s+set|bonus\s+tracks?))?(?:\s+\d{4})?)$`)

// splitReleaseEdition strips any trailing deluxe/alternate edition qualifier
// and reports whether one was found.
func splitReleaseEdition(name string) (base string, isVariant bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", false
	}
	stripped := strings.TrimSpace(artistEditionSuffixRe.ReplaceAllString(trimmed, ""))
	if stripped == "" || stripped == trimmed {
		return trimmed, false
	}
	// Strip repeatedly in case a title stacks suffixes like "(Remastered) (Deluxe Edition)".
	for {
		next := strings.TrimSpace(artistEditionSuffixRe.ReplaceAllString(stripped, ""))
		if next == "" || next == stripped {
			break
		}
		stripped = next
	}
	return stripped, true
}

// filterSkipDeluxeReleases drops deluxe and other alternate edition releases
// whenever an original (non-variant) release with the same base title exists.
// Input should already be sorted chronologically (oldest first) so that if no
// un-suffixed original exists, the earliest edition is kept.
func filterSkipDeluxeReleases(items []ampapi.ArtistSectionItem) (filtered []ampapi.ArtistSectionItem, skipped int) {
	hasOriginal := make(map[string]bool, len(items))
	for _, it := range items {
		base, isVariant := splitReleaseEdition(it.Name)
		key := strings.ToLower(base)
		if key != "" && !isVariant {
			hasOriginal[key] = true
		}
	}
	keptVariant := make(map[string]bool, len(items))
	out := make([]ampapi.ArtistSectionItem, 0, len(items))
	for _, it := range items {
		base, isVariant := splitReleaseEdition(it.Name)
		key := strings.ToLower(base)
		if !isVariant || key == "" {
			out = append(out, it)
			continue
		}
		if hasOriginal[key] || keptVariant[key] {
			skipped++
			continue
		}
		// No un-suffixed original exists in the catalog; keep the earliest variant.
		keptVariant[key] = true
		out = append(out, it)
	}
	return out, skipped
}

// runArtistRipScoped enumerates one section of an artist's catalog and enqueues
// it for 1-by-1 Telegram delivery. Music videos are queued per item.
// When respectDryRunPref is true, a saved ArtistDryRun preference turns dry run on.
// Returns true when at least one job/prompt was queued (or a dry run ran).
// Blocks on network — call in a goroutine from the update loop.
func (b *TelegramBot) runArtistRipScoped(chatID int64, storefront, artistID, sectionKey string, replyToID int, forceAAC, forceAtmos, forceFlac, forceAsk, noCache, dryRun, respectDryRunPref bool) bool {
	if storefront == "" {
		storefront = Config.Storefront
	}
	scope, ok := artistScopeFor(sectionKey)
	if !ok {
		scope, _ = artistScopeFor("all")
	}

	lang := b.effectiveLanguage()
	items, err := ampapi.ListArtistSection(storefront, artistID, scope.apiPath, lang, b.appleToken)
	if err != nil {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
			return false
		}
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to load this artist's %s: %v", scope.label, err), nil, replyToID)
		return false
	}
	if len(items) == 0 {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("No %s found for this artist.", scope.label), nil, replyToID)
		return false
	}

	prefs := b.getGlobalPrefs()
	if respectDryRunPref && !dryRun && prefs.ArtistDryRun != nil && *prefs.ArtistDryRun {
		dryRun = true
	}

	if scope.isMV {
		if dryRun {
			b.sendArtistMVDryRun(chatID, items, replyToID)
			return true
		}
		b.runArtistMusicVideos(chatID, storefront, items, replyToID, noCache)
		return true
	}

	items = sortAndDedupeArtistReleases(items)
	skippedDeluxe := 0
	if prefs.ArtistSkipDeluxe != nil && *prefs.ArtistSkipDeluxe {
		items, skippedDeluxe = filterSkipDeluxeReleases(items)
	}
	label := scope.label
	if artistName := strings.TrimSpace(ampapi.GetArtistName(storefront, artistID, lang, b.appleToken)); artistName != "" {
		label = fmt.Sprintf("%s — %s", artistName, scope.label)
	}
	if skippedDeluxe > 0 {
		label = fmt.Sprintf("%s (skipped %d deluxe/alt)", label, skippedDeluxe)
	}

	if dryRun {
		b.runArtistDryRun(chatID, storefront, lang, label, items, replyToID)
		if scope.key == "all" && prefs.ArtistIncludeMVs != nil && *prefs.ArtistIncludeMVs {
			b.runArtistMusicVideosDryRun(chatID, storefront, artistID, lang, replyToID)
		}
		return true
	}

	if forceAsk {
		b.promptAskArtist(chatID, storefront, artistID, sectionKey, items, replyToID, label, noCache)
		return true
	}

	b.runArtistRip(chatID, storefront, artistID, sectionKey, items, replyToID, forceAAC, forceAtmos, forceFlac, noCache, label)
	if scope.key == "all" && prefs.ArtistIncludeMVs != nil && *prefs.ArtistIncludeMVs {
		if mvItems, ok := b.listArtistMusicVideos(chatID, storefront, artistID, lang, replyToID); ok && len(mvItems) > 0 {
			b.runArtistMusicVideos(chatID, storefront, mvItems, replyToID, noCache)
		}
	}
	return true
}

func artistReleaseTypeLabel(alb ampapi.ArtistSectionItem) string {
	switch {
	case alb.IsCompilation:
		return "Compilation"
	case isLiveAlbum(alb.Name):
		return "Live"
	case alb.IsSingle && strings.HasSuffix(strings.ToLower(strings.TrimSpace(alb.Name)), " - ep"):
		return "EP"
	case alb.IsSingle:
		return "Single"
	default:
		return "Album"
	}
}

// runArtistDryRun walks the sorted artist release list and sends dummy text
// messages listing each release and its track names without downloading or
// uploading any audio files.
func (b *TelegramBot) runArtistDryRun(chatID int64, storefront, lang, label string, albums []ampapi.ArtistSectionItem, replyToID int) {
	b.sendDryRunMessage(chatID, fmt.Sprintf("🧪 Dry run: %s (%d releases, chronological — no downloads).", label, len(albums)), replyToID)

	totalTracks := 0
	okReleases := 0
	failedReleases := 0
	comp := newQualityComposition()

	for i, alb := range albums {
		if alb.ID == "" {
			continue
		}
		name := strings.TrimSpace(alb.Name)
		if name == "" {
			name = alb.ID
		}
		date := strings.TrimSpace(alb.ReleaseDate)
		if date == "" {
			date = "undated"
		}
		kind := artistReleaseTypeLabel(alb)

		resp, err := ampapi.GetAlbumResp(storefront, alb.ID, lang, b.appleToken)
		if err != nil {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				summary := fmt.Sprintf("🧪 Dry run stopped at %d/%d due to Apple rate limit (429).", i+1, len(albums))
				if compText := comp.format(); compText != "" {
					summary += "\n\n" + compText
				}
				b.sendDryRunMessage(chatID, summary, replyToID)
				return
			}
			failedReleases++
			b.sendDryRunMessage(chatID, fmt.Sprintf("⚠️ [%d/%d] %s (%s · %s) — failed to load tracks: %v", i+1, len(albums), name, date, kind, err), replyToID)
			continue
		}

		tracks := resp.Data[0].Relationships.Tracks.Data
		okReleases++
		totalTracks += len(tracks)

		urls := make([]string, len(tracks))
		withURL := 0
		for tIdx, tr := range tracks {
			urls[tIdx] = tr.Attributes.ExtendedAssetUrls.EnhancedHls
			if urls[tIdx] != "" {
				withURL++
			}
		}
		var reports []*trackQualityReport
		if withURL > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			reports = probeTracksQuality(ctx, urls, 24)
			cancel()
		}

		header := fmt.Sprintf("🧪 [%d/%d] %s (%s · %s · %d tracks)", i+1, len(albums), name, date, kind, len(tracks))
		var chunk strings.Builder
		chunk.WriteString(header)
		for tIdx, tr := range tracks {
			trName := strings.TrimSpace(tr.Attributes.Name)
			if trName == "" {
				trName = tr.ID
			}
			var rep *trackQualityReport
			if tIdx < len(reports) {
				rep = reports[tIdx]
			}
			comp.record(rep, tr.Attributes.AudioTraits)
			qLabel := qualityCell(rep)
			if qLabel == "—" {
				if badge := qualityBadge(tr.Attributes.AudioTraits); badge != "" {
					qLabel = badge
				}
			}
			line := fmt.Sprintf("\n%02d. %s — %s", tIdx+1, trName, qLabel)
			if chunk.Len()+len(line) > 3500 {
				b.sendDryRunMessage(chatID, chunk.String(), replyToID)
				chunk.Reset()
				fmt.Fprintf(&chunk, "🧪 [%d/%d] %s (cont.)", i+1, len(albums), name)
			}
			chunk.WriteString(line)
		}
		b.sendDryRunMessage(chatID, chunk.String(), replyToID)
	}

	summary := fmt.Sprintf("✅ Dry run complete: %d/%d releases, %d tracks (%d failed).", okReleases, len(albums), totalTracks, failedReleases)
	if compText := comp.format(); compText != "" {
		summary += "\n\n" + compText
	}
	b.sendDryRunMessage(chatID, summary, replyToID)
}

// listArtistMusicVideos fetches an artist's music-videos section, reporting
// rate-limit or fetch errors to the user and returning ok=false on failure.
func (b *TelegramBot) listArtistMusicVideos(chatID int64, storefront, artistID, lang string, replyToID int) ([]ampapi.ArtistSectionItem, bool) {
	mvItems, err := ampapi.ListArtistSection(storefront, artistID, "music-videos", lang, b.appleToken)
	if err != nil {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
		} else {
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⚠️ Failed to load this artist's music videos: %v", err), nil, replyToID)
		}
		return nil, false
	}
	return mvItems, true
}

// runArtistMusicVideosDryRun lists an artist's music videos without downloading.
func (b *TelegramBot) runArtistMusicVideosDryRun(chatID int64, storefront, artistID, lang string, replyToID int) {
	mvItems, ok := b.listArtistMusicVideos(chatID, storefront, artistID, lang, replyToID)
	if !ok {
		return
	}
	b.sendArtistMVDryRun(chatID, mvItems, replyToID)
}

func (b *TelegramBot) sendArtistMVDryRun(chatID int64, mvItems []ampapi.ArtistSectionItem, replyToID int) {
	if len(mvItems) == 0 {
		b.sendDryRunMessage(chatID, "🧪 Dry run: 0 music videos found.", replyToID)
		return
	}
	var chunk strings.Builder
	fmt.Fprintf(&chunk, "🧪 Dry run: %d music video(s):", len(mvItems))
	for i, mv := range mvItems {
		name := strings.TrimSpace(mv.Name)
		if name == "" {
			name = mv.ID
		}
		line := fmt.Sprintf("\n%02d. %s", i+1, name)
		if chunk.Len()+len(line) > 3500 {
			b.sendDryRunMessage(chatID, chunk.String(), replyToID)
			chunk.Reset()
			chunk.WriteString("🧪 Dry run: music videos (cont.)")
		}
		chunk.WriteString(line)
	}
	b.sendDryRunMessage(chatID, chunk.String(), replyToID)
}

// runArtistMusicVideos queues each of an artist's music videos for Telegram delivery.
func (b *TelegramBot) runArtistMusicVideos(chatID int64, storefront string, items []ampapi.ArtistSectionItem, replyToID int, noCache bool) {
	queued := 0
	for _, mv := range items {
		if mv.ID == "" {
			continue
		}
		b.enqueueMvDownload(chatID, storefront, mv.ID, replyToID, 0, transferModeMv, noCache)
		queued++
	}
	_ = b.sendMessageWithReply(chatID, fmt.Sprintf("📺 Queued %d music video(s).", queued), nil, replyToID)
}

// executeArtistRip rips an artist's releases sequentially, reporting any
// non-fatal release failures to the user via RipState release warnings.
func (b *TelegramBot) executeArtistRip(ctx context.Context, albums []ampapi.ArtistSectionItem, storefront string, forceAAC bool, artistLabel string) error {
	rs := ripStateFrom(ctx)
	if rs != nil {
		rs.setCollectionTitle(artistLabel)
		totalTracks := 0
		for _, alb := range albums {
			if alb.TrackCount > 0 {
				totalTracks += alb.TrackCount
			}
		}
		if totalTracks > 0 {
			rs.setPlannedTracks(totalTracks)
		}
	}
	for i, alb := range albums {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if alb.ID == "" {
			continue
		}
		if rs.shouldSkipAlbum(alb.ID) {
			rs.markReleaseDelivered()
			for j := 0; j < alb.TrackCount; j++ {
				rs.trackDone()
			}
			continue
		}
		if err := ripAlbum(alb.ID, b.appleToken, storefront, "", forceAAC, ctx); err != nil {
			name := strings.TrimSpace(alb.Name)
			if name == "" {
				name = alb.ID
			}
			fmt.Printf("Artist rip: release %d/%d (%s) failed: %v\n", i+1, len(albums), name, err)
			if isAppleRateLimitErr(err) {
				return err
			}
			rs.recordReleaseWarning(fmt.Sprintf("%s: %v", name, err))
		} else {
			rs.markReleaseDelivered()
			if ctx.Err() == nil {
				rs.notifyAlbumDone(alb.ID)
			}
		}
	}
	return nil
}

// runArtistRip enqueues ONE download job that rips an artist's releases sequentially,
// delivering each track 1-by-1 directly to Telegram and freeing disk as it goes.
func (b *TelegramBot) runArtistRip(chatID int64, storefront, artistID, section string, albums []ampapi.ArtistSectionItem, replyToID int, forceAAC, forceAtmos, forceFlac, noCache bool, label string) {
	format := b.resolveFormat(forceAAC, forceAtmos, forceFlac)
	prefs := b.getGlobalPrefs()
	skipDeluxe := prefs.ArtistSkipDeluxe != nil && *prefs.ArtistSkipDeluxe
	spec := &transferSpec{
		kind:     "artist",
		sourceID: artistID,
		params: TransferParams{
			Storefront: storefront,
			Section:    section,
			Label:      label,
			ForceAAC:   forceAAC,
			ForceAtmos: forceAtmos,
			ForceFlac:  forceFlac,
			NoCache:    noCache,
			SkipDeluxe: skipDeluxe,
		},
	}
	b.enqueueDownloadWithTransfer(chatID, replyToID, 0, false, format, transferModeTelegramIndividual, "artist:"+artistID, noCache, spec, func(rs *RipState) {
		if forceAtmos {
			rs.Atmos = true
		}
	}, func(ctx context.Context) error {
		return b.executeArtistRip(ctx, albums, storefront, forceAAC, label)
	}, nil)
	_ = b.sendMessageWithReply(chatID, fmt.Sprintf("📀 Queued %s (%d releases → Telegram).", label, len(albums)), nil, replyToID)
}

// =============================================================================
// /check — metadata + track count for any Apple Music link (album, playlist,
// song, music video), or a full categorized breakdown for an artist
// =============================================================================

// countTracklistCap bounds inline rows so the message stays well under
// Telegram's size limit. Extra tracks fold into an "…and N more" line.
const countTracklistCap = 60

// countStreamable counts tracks that are actually playable/rip-able: a track
// with an empty PlayParams.ID is unavailable (region-locked, pulled, etc.).
func countStreamable(tracks []ampapi.TrackRespData) int {
	n := 0
	for _, t := range tracks {
		if t.Attributes.PlayParams.ID != "" {
			n++
		}
	}
	return n
}

func orStorefront(sf string) string {
	if sf == "" {
		return Config.Storefront
	}
	return sf
}

// regionBadge turns a 2-letter storefront code ("us", "jp") into a flag + code
// ("🇺🇸 US"), composing the flag from Unicode regional-indicator symbols. Odd or
// empty codes degrade to the upper-cased code (or "").
func regionBadge(sf string) string {
	sf = strings.ToLower(strings.TrimSpace(sf))
	if len(sf) != 2 || sf[0] < 'a' || sf[0] > 'z' || sf[1] < 'a' || sf[1] > 'z' {
		return strings.ToUpper(sf)
	}
	const base = 0x1F1E6 // 🇦
	flag := string(rune(base+int(sf[0]-'a'))) + string(rune(base+int(sf[1]-'a')))
	return flag + " " + strings.ToUpper(sf)
}

// qualityBadge maps Apple's album/song audioTraits to a friendly, ordered label
// such as "Hi-Res Lossless · Dolby Atmos". Returns "" when no known trait is
// present (so the caller can omit the line entirely).
func qualityBadge(traits []string) string {
	has := func(t string) bool {
		for _, x := range traits {
			if x == t {
				return true
			}
		}
		return false
	}
	var parts []string
	switch {
	case has("hi-res-lossless"):
		parts = append(parts, "Hi-Res Lossless")
	case has("lossless"):
		parts = append(parts, "Lossless")
	}
	if has("atmos") || has("spatial") {
		parts = append(parts, "Dolby Atmos")
	}
	if len(parts) == 0 && has("lossy-stereo") {
		parts = append(parts, "AAC")
	}
	return strings.Join(parts, " · ")
}

// primaryGenre returns the most specific genre, skipping the catch-all "Music".
func primaryGenre(genres []string) string {
	for _, g := range genres {
		if g != "" && g != "Music" {
			return g
		}
	}
	if len(genres) > 0 {
		return genres[0]
	}
	return ""
}

// sumTrackDuration totals the runtime across a track list.
func sumTrackDuration(tracks []ampapi.TrackRespData) time.Duration {
	ms := 0
	for _, t := range tracks {
		ms += t.Attributes.DurationInMillis
	}
	return time.Duration(ms) * time.Millisecond
}

// shortDuration renders a millisecond duration as "m:ss" (or "h:mm:ss"), the
// compact form used inside tracklist rows.
func shortDuration(ms int) string {
	s := ms / 1000
	if h := s / 3600; h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, (s%3600)/60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// countCard is the assembled metadata for an album- or playlist-style /check
// reply. Empty fields are dropped from the render, so the same struct serves a
// bare playlist (just name + tracks) and a fully-tagged album.
type countCard struct {
	emoji       string // 💿 album, 🎶 playlist
	title       string
	subtitle    string // artist or curator (may be "")
	label       string
	release     string
	genre       string
	quality     string
	region      string
	upc         string
	copyright   string
	streamable  int
	totalTracks int
	duration    time.Duration
	tracks      []ampapi.TrackRespData
	// quality holds the coarse audioTraits badge ("Hi-Res Lossless · Dolby Atmos").
	// preciseQuality, when set, is the exact probed spec ("ALAC 24-bit/48 kHz · …")
	// and supersedes it on the headline. qualityReports is aligned to the rendered
	// (capped) tracklist, one entry per shown track ("" / nil = lossy/unavailable).
	preciseQuality string
	qualityReports []*trackQualityReport
	// seqNumbers numbers the tracklist by position (1…N) rather than by each
	// track's source-album TrackNumber — correct for playlists, where album
	// numbers repeat.
	seqNumbers bool
}

// richLines joins body lines with GFM hard breaks (two trailing spaces + a
// newline) so Telegram's Rich renderer keeps them on separate lines instead of
// soft-wrapping the paragraph into one run-on — the same trick the status
// board's footer blockquote uses.
func richLines(lines []string) string {
	return strings.Join(lines, "  \n")
}

// render builds the Bot API 10.1 Rich-Markdown body and a plain-text fallback.
// The tracklist lives in a collapsed <details> block (same construct the live
// board and completion summary use) so even a 60-row table stays out of the way
// until the user expands it.
func (c countCard) render() (rich, plain string) {
	var rb, pb strings.Builder

	fmt.Fprintf(&rb, "## %s %s\n\n", c.emoji, escapeRichMD(c.title))
	fmt.Fprintf(&pb, "%s %s\n", c.emoji, c.title)

	var meta []string
	if c.label != "" {
		meta = append(meta, "🏷️ "+c.label)
	}
	if c.release != "" {
		meta = append(meta, "📅 "+c.release)
	}
	if c.genre != "" {
		meta = append(meta, "🎸 "+c.genre)
	}

	count := fmt.Sprintf("%d streamable track(s)", c.streamable)
	if c.totalTracks > c.streamable {
		count = fmt.Sprintf("%d of %d tracks streamable", c.streamable, c.totalTracks)
	}
	headline := "🔢 " + count
	if c.duration > 0 {
		headline += " · ⏱️ " + formatDuration(c.duration)
	}

	// Body lines, each its own visual line via hard breaks (rich) / newlines (plain).
	var richBody, plainBody []string
	if c.subtitle != "" {
		richBody = append(richBody, "**"+escapeRichMD(c.subtitle)+"**")
		plainBody = append(plainBody, c.subtitle)
	}
	if len(meta) > 0 {
		richBody = append(richBody, escapeRichMD(strings.Join(meta, " · ")))
		plainBody = append(plainBody, strings.Join(meta, " · "))
	}
	// Prefer the exact probed spec over the coarse audioTraits badge when available.
	qualityLine := c.quality
	if c.preciseQuality != "" {
		qualityLine = c.preciseQuality
	}
	if qualityLine != "" {
		richBody = append(richBody, "🎧 "+escapeRichMD(qualityLine))
		plainBody = append(plainBody, "🎧 "+qualityLine)
	}
	richBody = append(richBody, escapeRichMD(headline))
	plainBody = append(plainBody, headline)
	if c.region != "" {
		richBody = append(richBody, "🌍 "+escapeRichMD(c.region))
		plainBody = append(plainBody, "🌍 "+c.region)
	}
	rb.WriteString(richLines(richBody))
	rb.WriteString("\n")
	pb.WriteString(strings.Join(plainBody, "\n"))
	pb.WriteString("\n")

	if len(c.tracks) > 0 {
		shown := c.tracks
		extra := 0
		if len(shown) > countTracklistCap {
			extra = len(shown) - countTracklistCap
			shown = shown[:countTracklistCap]
		}
		withQuality := len(c.qualityReports) > 0
		fmt.Fprintf(&rb, "\n<details>\n<summary>Tracklist · %d track(s)</summary>\n\n", len(c.tracks))
		if withQuality {
			rb.WriteString("| Track | Quality | ⏱ |\n|:------|:------|--:|\n")
		} else {
			rb.WriteString("| Track | ⏱ |\n|:------|--:|\n")
		}
		pb.WriteString("\nTracklist:\n")
		for i, t := range shown {
			num := t.Attributes.TrackNumber
			if c.seqNumbers || num == 0 {
				num = i + 1
			}
			mark := ""
			if t.Attributes.PlayParams.ID == "" {
				mark = " ⚠️" // unavailable / not rip-able
			}
			dur := shortDuration(t.Attributes.DurationInMillis)
			label := fmt.Sprintf("%d. %s", num, truncateStatusTitle(t.Attributes.Name, 48))
			name := escapeRichMD(label)
			if withQuality {
				q := "—"
				if i < len(c.qualityReports) {
					q = qualityCell(c.qualityReports[i])
				}
				fmt.Fprintf(&rb, "| %s%s | %s | %s |\n", name, mark, escapeRichMD(q), dur)
				fmt.Fprintf(&pb, "%s%s [%s] — %s\n", label, mark, q, dur)
			} else {
				fmt.Fprintf(&rb, "| %s%s | %s |\n", name, mark, dur)
				fmt.Fprintf(&pb, "%s%s — %s\n", label, mark, dur)
			}
		}
		if extra > 0 {
			fmt.Fprintf(&rb, "\n…and %d more\n", extra)
			fmt.Fprintf(&pb, "…and %d more\n", extra)
		}
		rb.WriteString("\n</details>\n")
	}

	var foot []string
	if c.upc != "" {
		foot = append(foot, "🆔 "+c.upc)
	}
	if c.copyright != "" {
		foot = append(foot, "©️ "+c.copyright)
	}
	if len(foot) > 0 {
		fmt.Fprintf(&rb, "\n> %s\n", escapeRichMD(strings.Join(foot, " · ")))
		fmt.Fprintf(&pb, "%s\n", strings.Join(foot, " · "))
	}

	return rb.String(), strings.TrimRight(pb.String(), "\n")
}

// probeCardQuality reads exact per-track audio quality for up to countTracklistCap
// rendered tracks from each track's HLS manifest and fills the card's
// preciseQuality + qualityReports. Bounded-concurrency network work; runs silently
// (the result folds into the single /check card, so no interim progress message).
func (b *TelegramBot) probeCardQuality(chatID int64, card *countCard, replyToID int) {
	shown := card.tracks
	if len(shown) > countTracklistCap {
		shown = shown[:countTracklistCap]
	}
	urls := make([]string, len(shown))
	withURL := 0
	for i, t := range shown {
		urls[i] = t.Attributes.ExtendedAssetUrls.EnhancedHls
		if urls[i] != "" {
			withURL++
		}
	}
	if withURL == 0 {
		// Every track came back without an enhancedHls manifest URL, so there's
		// nothing to probe — the card shows the coarse audioTraits badge only. Log it
		// so a card full of "—" is explained rather than mysterious.
		fmt.Printf("/check quality: 0/%d tracks expose an enhancedHls URL — skipping per-track probe\n", len(shown))
		return
	}
	// Per-track probes are network-bound (one CDN manifest fetch each), so scale the
	// timeout generously and fan out wide.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	reports := probeTracksQuality(ctx, urls, 24)
	card.qualityReports = reports
	card.preciseQuality = bestQualitySummary(reports)
	// Diagnostic: how many probes actually yielded a quality. A card full of "—"
	// despite manifest URLs being present points the finger at the probe/manifest,
	// not at the cap — this line distinguishes the two.
	got := 0
	for _, r := range reports {
		if r != nil {
			got++
		}
	}
	fmt.Printf("/check quality: %d/%d tracks had a manifest URL, %d returned quality\n", withURL, len(shown), got)
}

// handleCount replies with the number of streamable tracks behind a link. Runs
// on its own goroutine (album/artist fetches are blocking HTTP) so it never
// stalls the update loop.
func (b *TelegramBot) handleCount(chatID int64, link string, replyToID int) {
	link = strings.TrimSpace(link)

	if sf, mvID := checkUrlMv(link); mvID != "" {
		b.countMusicVideo(chatID, orStorefront(sf), mvID, sf, replyToID)
		return
	}
	if sf, songID := checkUrlSong(link); songID != "" {
		b.countSong(chatID, orStorefront(sf), songID, sf, replyToID)
		return
	}
	if sf, albumID := checkUrl(link); albumID != "" {
		// A shared-song link is an album URL with ?i=<songID>; treat it as one song.
		if songID := songIDFromURLParam(link); songID != "" {
			b.countSong(chatID, orStorefront(sf), songID, sf, replyToID)
			return
		}
		resp, err := ampapi.GetAlbumResp(orStorefront(sf), albumID, b.searchLanguage(), b.appleToken)
		if err != nil || resp == nil || len(resp.Data) == 0 {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, "Couldn't load that album.", nil, replyToID)
			return
		}
		a := resp.Data[0].Attributes
		tracks := resp.Data[0].Relationships.Tracks.Data
		card := countCard{
			emoji:       "💿",
			title:       a.Name,
			subtitle:    a.ArtistName,
			label:       a.RecordLabel,
			release:     a.ReleaseDate,
			genre:       primaryGenre(a.GenreNames),
			quality:     qualityBadge(a.AudioTraits),
			region:      regionBadge(orStorefront(sf)),
			upc:         a.Upc,
			copyright:   a.Copyright,
			streamable:  countStreamable(tracks),
			totalTracks: len(tracks),
			duration:    sumTrackDuration(tracks),
			tracks:      tracks,
		}
		b.probeCardQuality(chatID, &card, replyToID)
		rich, plain := card.render()
		_, _ = b.sendRichMessage(chatID, rich, plain, nil, replyToID)
		return
	}
	if sf, playlistID := checkUrlPlaylist(link); playlistID != "" {
		resp, err := ampapi.GetPlaylistResp(orStorefront(sf), playlistID, b.searchLanguage(), b.appleToken)
		if err != nil || resp == nil || len(resp.Data) == 0 {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, "Couldn't load that playlist.", nil, replyToID)
			return
		}
		a := resp.Data[0].Attributes
		tracks := resp.Data[0].Relationships.Tracks.Data
		card := countCard{
			emoji:       "🎶",
			title:       a.Name,
			subtitle:    a.ArtistName,
			genre:       primaryGenre(a.GenreNames),
			quality:     qualityBadge(a.AudioTraits),
			region:      regionBadge(orStorefront(sf)),
			streamable:  countStreamable(tracks),
			totalTracks: len(tracks),
			duration:    sumTrackDuration(tracks),
			tracks:      tracks,
			seqNumbers:  true, // playlist: number by position, not source-album track #
		}
		b.probeCardQuality(chatID, &card, replyToID)
		rich, plain := card.render()
		_, _ = b.sendRichMessage(chatID, rich, plain, nil, replyToID)
		return
	}
	if _, stationID := checkUrlStation(link); stationID != "" {
		_ = b.sendMessageWithReply(chatID, "📻 Stations stream continuously and have no fixed track count.", nil, replyToID)
		return
	}
	if sf, artistID := checkUrlArtist(link); artistID != "" {
		b.countArtist(chatID, orStorefront(sf), artistID, sf, replyToID)
		return
	}
	switch {
	case strings.TrimSpace(link) == "":
		_ = b.sendMessageWithReply(chatID, "Usage: /check <apple-music-link> (album, playlist, song, music video, or artist).", nil, replyToID)
	case !strings.Contains(link, "music.apple.com"):
		_ = b.sendMessageWithReply(chatID, "That doesn't look like an Apple Music link. Copy the share URL from the Apple Music app — it should start with music.apple.com.", nil, replyToID)
	default:
		_ = b.sendMessageWithReply(chatID, "Couldn't recognize that Apple Music link. /check supports songs, albums, playlists, stations, music videos, and artists.", nil, replyToID)
	}
}

// countSong renders a one-track card for a song link (a /song URL or an album
// link carrying an ?i=<songID> param). Falls back to a one-line reply if the
// song can't be loaded. sfCode is the link's storefront code for the region
// badge ("" → configured default).
func (b *TelegramBot) countSong(chatID int64, storefront, songID, sfCode string, replyToID int) {
	resp, err := ampapi.GetSongResp(storefront, songID, b.searchLanguage(), b.appleToken)
	if err != nil || resp == nil || len(resp.Data) == 0 {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
			return
		}
		_ = b.sendMessageWithReply(chatID, "🎵 1 streamable track.", nil, replyToID)
		return
	}
	a := resp.Data[0].Attributes

	var meta []string
	if a.AlbumName != "" {
		meta = append(meta, "💿 "+a.AlbumName)
	}
	if g := primaryGenre(a.GenreNames); g != "" {
		meta = append(meta, "🎸 "+g)
	}
	if a.ReleaseDate != "" {
		meta = append(meta, "📅 "+a.ReleaseDate)
	}

	headline := "🔢 1 streamable track"
	if a.PlayParams.ID == "" {
		headline = "🔢 1 track (unavailable)"
	}
	if a.DurationInMillis > 0 {
		headline += " · ⏱️ " + shortDuration(a.DurationInMillis)
	}

	var richBody, plainBody []string
	if a.ArtistName != "" {
		richBody = append(richBody, "**"+escapeRichMD(a.ArtistName)+"**")
		plainBody = append(plainBody, a.ArtistName)
	}
	if len(meta) > 0 {
		richBody = append(richBody, escapeRichMD(strings.Join(meta, " · ")))
		plainBody = append(plainBody, strings.Join(meta, " · "))
	}
	// Exact probed spec when the manifest is readable; else the coarse badge.
	quality := qualityBadge(a.AudioTraits)
	if a.ExtendedAssetUrls.EnhancedHls != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		if s := bestQualitySummary([]*trackQualityReport{probeTrackQuality(ctx, a.ExtendedAssetUrls.EnhancedHls)}); s != "" {
			quality = s
		}
		cancel()
	}
	if quality != "" {
		richBody = append(richBody, "🎧 "+escapeRichMD(quality))
		plainBody = append(plainBody, "🎧 "+quality)
	}
	richBody = append(richBody, escapeRichMD(headline))
	plainBody = append(plainBody, headline)
	if r := regionBadge(orStorefront(sfCode)); r != "" {
		richBody = append(richBody, "🌍 "+escapeRichMD(r))
		plainBody = append(plainBody, "🌍 "+r)
	}

	rich := fmt.Sprintf("## 🎵 %s\n\n%s\n", escapeRichMD(a.Name), richLines(richBody))
	plain := "🎵 " + a.Name + "\n" + strings.Join(plainBody, "\n")
	_, _ = b.sendRichMessage(chatID, rich, plain, nil, replyToID)
}

// countMusicVideo renders a card for a music-video link: title, artist, album,
// genre, duration, region, and a video-quality line (4K / HDR) read from the
// MV's catalog attributes. Falls back to a one-liner if it can't be loaded.
func (b *TelegramBot) countMusicVideo(chatID int64, storefront, mvID, sfCode string, replyToID int) {
	resp, err := ampapi.GetMusicVideoResp(storefront, mvID, b.searchLanguage(), b.appleToken)
	if err != nil || resp == nil || len(resp.Data) == 0 {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
			return
		}
		_ = b.sendMessageWithReply(chatID, "🎬 That's a music video — 1 rip-able item.", nil, replyToID)
		return
	}
	a := resp.Data[0].Attributes

	var meta []string
	if a.AlbumName != "" {
		meta = append(meta, "💿 "+a.AlbumName)
	}
	if g := primaryGenre(a.GenreNames); g != "" {
		meta = append(meta, "🎸 "+g)
	}
	if a.ReleaseDate != "" {
		meta = append(meta, "📅 "+a.ReleaseDate)
	}

	// Video-quality line: the real top rung of the stream. The catalog flags only say
	// "HD" and are wrong for legacy videos (a 1983 video the catalog calls HD streams
	// at 504×378), so when the stream can't be read the line is left out rather than
	// guessed.
	video := ""
	if w, h, rng, err := mvStreamTopRung(mvID, b.appleToken); err == nil {
		video = fmt.Sprintf("%s (%d×%d)", videoQualityLabel(h), w, h)
		if rng != "" && !strings.EqualFold(rng, "SDR") {
			video += " · " + rng
		}
	}

	headline := "🔢 1 music video"
	if a.PlayParams.ID == "" {
		headline = "🔢 1 music video (unavailable)"
	}
	if a.DurationInMillis > 0 {
		headline += " · ⏱️ " + shortDuration(a.DurationInMillis)
	}

	var richBody, plainBody []string
	if a.ArtistName != "" {
		richBody = append(richBody, "**"+escapeRichMD(a.ArtistName)+"**")
		plainBody = append(plainBody, a.ArtistName)
	}
	if len(meta) > 0 {
		richBody = append(richBody, escapeRichMD(strings.Join(meta, " · ")))
		plainBody = append(plainBody, strings.Join(meta, " · "))
	}
	if video != "" {
		richBody = append(richBody, "📺 "+escapeRichMD(video))
		plainBody = append(plainBody, "📺 "+video)
	}
	richBody = append(richBody, escapeRichMD(headline))
	plainBody = append(plainBody, headline)
	if r := regionBadge(orStorefront(sfCode)); r != "" {
		richBody = append(richBody, "🌍 "+escapeRichMD(r))
		plainBody = append(plainBody, "🌍 "+r)
	}

	rich := fmt.Sprintf("## 🎬 %s\n\n%s\n", escapeRichMD(a.Name), richLines(richBody))
	plain := "🎬 " + a.Name + "\n" + strings.Join(plainBody, "\n")
	_, _ = b.sendRichMessage(chatID, rich, plain, nil, replyToID)
}

// groupThousands renders an int with comma thousands separators (1842 → "1,842").
func groupThousands(n int) string {
	neg := ""
	if n < 0 {
		neg = "-"
		n = -n
	}
	s := strconv.Itoa(n)
	var out []byte
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return neg + string(out)
}

// countLabel formats a count with its noun, pluralized regularly and grouped
// with thousands separators: countLabel(1, "album") → "1 album",
// countLabel(120, "album") → "120 albums".
func countLabel(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return groupThousands(n) + " " + noun + "s"
}

// isLiveAlbum is a conservative live-release heuristic: it only fires on an
// explicit parenthesized/suffixed "live" marker so studio titles like
// "Live and Let Die" aren't miscategorized.
func isLiveAlbum(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "(live") || strings.HasSuffix(l, " - live") || strings.HasSuffix(l, " [live]")
}

// artistBreakdown is the tallied, categorized view of an artist's catalog used
// by the /check artist card. Track totals are summed from each release's
// catalog trackCount (no per-album tracklist fetch), so it scales to any
// discography size.
type artistBreakdown struct {
	name        string
	region      string
	genre       string
	releases    int // total album-type releases (albums + EPs + singles + compilations + live)
	tracks      int // summed catalog trackCount across all releases
	fullAlbums  int
	eps         int
	singles     int
	comps       int
	live        int
	musicVideos int
	playlists   int
	appearsOn   int
	// Max-quality breakdown, tallied from each release's album-level audioTraits
	// (no per-release probing — Apple only exposes the tier, not exact kHz, at album
	// level). Each release counts once toward its top lossless tier (hi-res >
	// lossless > lossy); Atmos is orthogonal and counted separately.
	hiResReleases, hiResTracks       int
	losslessReleases, losslessTracks int
	lossyReleases, lossyTracks       int
	atmosReleases, atmosTracks       int
}

// hasTrait reports whether an album's audioTraits slice contains t.
func hasTrait(traits []string, t string) bool {
	for _, x := range traits {
		if x == t {
			return true
		}
	}
	return false
}

// countArtist builds a categorized breakdown of an artist's entire catalog:
// albums / EPs / singles / compilations / live releases (split from the single
// paginated `albums` relationship via Apple's isSingle/isCompilation flags +
// name heuristics), plus music-video / playlist / appears-on counts from their
// own relationships. Track totals come from each release's catalog trackCount,
// so there are no per-album fetches and no discography-size cap. sfCode is the
// link's storefront code for the region badge.
func (b *TelegramBot) countArtist(chatID int64, storefront, artistID, sfCode string, replyToID int) {
	albums, err := ampapi.GetArtistAlbums(storefront, artistID, b.searchLanguage(), b.appleToken)
	if err != nil {
		if isAppleRateLimitErr(err) {
			b.sendAppleRateLimitNotice(chatID, replyToID)
			return
		}
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to load this artist: %v", err), nil, replyToID)
		return
	}

	bd := artistBreakdown{
		name:     "This artist",
		region:   regionBadge(orStorefront(sfCode)),
		releases: len(albums),
	}

	var genres []string
	for _, a := range albums {
		if bd.name == "This artist" && a.ArtistName != "" {
			bd.name = a.ArtistName
		}
		if len(genres) == 0 {
			genres = a.GenreNames
		}
		bd.tracks += a.TrackCount
		switch {
		case a.IsCompilation:
			bd.comps++
		case isLiveAlbum(a.Name):
			bd.live++
		case a.IsSingle && strings.HasSuffix(strings.ToLower(a.Name), " - ep"):
			bd.eps++
		case a.IsSingle:
			bd.singles++
		default:
			bd.fullAlbums++
		}

		// Max-quality tier from the album's audioTraits (instant, no probing).
		switch {
		case hasTrait(a.AudioTraits, "hi-res-lossless"):
			bd.hiResReleases++
			bd.hiResTracks += a.TrackCount
		case hasTrait(a.AudioTraits, "lossless"):
			bd.losslessReleases++
			bd.losslessTracks += a.TrackCount
		default:
			bd.lossyReleases++
			bd.lossyTracks += a.TrackCount
		}
		if hasTrait(a.AudioTraits, "atmos") || hasTrait(a.AudioTraits, "spatial") {
			bd.atmosReleases++
			bd.atmosTracks += a.TrackCount
		}
	}
	bd.genre = primaryGenre(genres)

	// Count-only relationships. A missing bucket (some artists/storefronts lack
	// playlists or appears-on) just contributes 0; the error is ignored on
	// purpose so one absent relationship doesn't sink the whole card.
	bd.musicVideos, _ = ampapi.CountArtistRelationship(storefront, artistID, "music-videos", b.searchLanguage(), b.appleToken)
	bd.playlists, _ = ampapi.CountArtistRelationship(storefront, artistID, "playlists", b.searchLanguage(), b.appleToken)
	bd.appearsOn, _ = ampapi.CountArtistRelationship(storefront, artistID, "view/appears-on-albums", b.searchLanguage(), b.appleToken)

	if bd.releases == 0 && bd.musicVideos == 0 && bd.playlists == 0 && bd.appearsOn == 0 {
		_ = b.sendMessageWithReply(chatID, "Nothing found for this artist.", nil, replyToID)
		return
	}

	rich, plain := bd.render()
	_, _ = b.sendRichMessage(chatID, rich, plain, nil, replyToID)
}

// render builds the artist /check card: a name heading, a region/genre line, a
// track + release total, a release-type breakdown, and a media line. Any line
// (or any bucket within a line) whose count is zero is dropped, so a singles-only
// artist and a 177-release composer both read cleanly.
func (bd artistBreakdown) render() (rich, plain string) {
	var body []string // each entry becomes its own visual line

	// Region · genre.
	var head []string
	if bd.region != "" {
		head = append(head, "🌍 "+bd.region)
	}
	if bd.genre != "" {
		head = append(head, "🎸 "+bd.genre)
	}
	if len(head) > 0 {
		body = append(body, strings.Join(head, " · "))
	}

	// Track + release totals.
	if bd.releases > 0 {
		body = append(body, fmt.Sprintf("🔢 %s across %s", countLabel(bd.tracks, "track"), countLabel(bd.releases, "release")))
	}

	// Release-type breakdown — only non-zero buckets.
	var rel []string
	if bd.fullAlbums > 0 {
		rel = append(rel, "💿 "+countLabel(bd.fullAlbums, "album"))
	}
	if bd.eps > 0 {
		rel = append(rel, "💽 "+countLabel(bd.eps, "EP"))
	}
	if bd.singles > 0 {
		rel = append(rel, "🎵 "+countLabel(bd.singles, "single"))
	}
	if bd.comps > 0 {
		rel = append(rel, "🗂 "+countLabel(bd.comps, "compilation"))
	}
	if bd.live > 0 {
		rel = append(rel, "🎤 "+countLabel(bd.live, "live release"))
	}
	if len(rel) > 0 {
		body = append(body, strings.Join(rel, " · "))
	}

	// Max-quality breakdown — releases + tracks per top lossless tier, plus an Atmos
	// row. Header + one line per non-zero tier; dropped entirely for an artist whose
	// releases expose no audioTraits at all.
	if bd.hiResReleases+bd.losslessReleases+bd.lossyReleases > 0 {
		body = append(body, "🎚 Max quality")
		if bd.hiResReleases > 0 {
			body = append(body, fmt.Sprintf("💎 Hi-Res Lossless · %s · %s", countLabel(bd.hiResReleases, "release"), countLabel(bd.hiResTracks, "track")))
		}
		if bd.losslessReleases > 0 {
			body = append(body, fmt.Sprintf("🔷 Lossless · %s · %s", countLabel(bd.losslessReleases, "release"), countLabel(bd.losslessTracks, "track")))
		}
		if bd.lossyReleases > 0 {
			body = append(body, fmt.Sprintf("🔸 AAC / Lossy · %s · %s", countLabel(bd.lossyReleases, "release"), countLabel(bd.lossyTracks, "track")))
		}
		if bd.atmosReleases > 0 {
			body = append(body, fmt.Sprintf("🎧 Dolby Atmos · %s · %s", countLabel(bd.atmosReleases, "release"), countLabel(bd.atmosTracks, "track")))
		}
	}

	// Media + related — only non-zero buckets.
	var media []string
	if bd.musicVideos > 0 {
		media = append(media, "📺 "+countLabel(bd.musicVideos, "music video"))
	}
	if bd.playlists > 0 {
		media = append(media, "🎶 "+countLabel(bd.playlists, "playlist"))
	}
	if bd.appearsOn > 0 {
		media = append(media, "🤝 "+groupThousands(bd.appearsOn)+" appears-on")
	}
	if len(media) > 0 {
		body = append(body, strings.Join(media, " · "))
	}

	var richBody []string
	for _, line := range body {
		richBody = append(richBody, escapeRichMD(line))
	}
	rich = fmt.Sprintf("## 👤 %s\n\n%s\n", escapeRichMD(bd.name), richLines(richBody))
	plain = "👤 " + bd.name + "\n" + strings.Join(body, "\n")
	return rich, plain
}
