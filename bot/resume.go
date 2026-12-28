package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"main/utils/ampapi"
)

// transferSpec describes a download job for SQLite persistence and /resume replay.
// When reuseID is non-empty, enqueueing reuses the existing transfers row and
// preloads any already-completed track/album IDs into RipState.
type transferSpec struct {
	reuseID      string
	kind         string // song | album | playlist | station | artist | mv
	sourceID     string
	params       TransferParams
	skipTrackIDs map[string]bool
	skipAlbumIDs map[string]bool
}

func (b *TelegramBot) initResumeTracking() {
	if b == nil || b.db == nil {
		return
	}
	n, err := b.db.MarkInFlightTransfersInterrupted()
	if err != nil {
		fmt.Printf("resume: failed to mark in-flight transfers interrupted: %v\n", err)
		return
	}
	if n > 0 {
		fmt.Printf("resume: marked %d previous transfer(s) as interrupted.\n", n)
		go b.notifyResumableOnStartup()
	}
}

func (b *TelegramBot) notifyResumableOnStartup() {
	time.Sleep(3 * time.Second)
	if b == nil || b.db == nil {
		return
	}
	recs, err := b.db.ListResumableTransfers()
	if err != nil || len(recs) == 0 {
		return
	}
	text, markup := renderResumeList(recs, true)
	targets := make(map[int64]bool)
	for _, id := range Config.TelegramAdminIDs {
		if id != 0 {
			targets[id] = true
		}
	}
	if len(targets) == 0 {
		for _, r := range recs {
			if r.ChatID != 0 {
				targets[r.ChatID] = true
			}
		}
	}
	for chatID := range targets {
		_ = b.sendMessage(chatID, text, markup)
	}
}

func (b *TelegramBot) recordTransferQueued(spec *transferSpec, taskID string, chatID int64, replyToID int, format, transferMode string) string {
	if b == nil || b.db == nil || spec == nil || spec.kind == "" {
		return ""
	}
	if spec.reuseID != "" {
		if err := b.db.SetTransferStatus(spec.reuseID, transferStatusQueued, ""); err != nil {
			fmt.Printf("resume: failed to re-queue transfer %s: %v\n", spec.reuseID, err)
		}
		return spec.reuseID
	}
	tier := b.currentCacheTier(spec.params.ForceAAC, spec.params.ForceAtmos, spec.params.ForceFlac)
	rec := TransferRecord{
		ID:           taskID,
		ChatID:       chatID,
		ReplyToID:    replyToID,
		Kind:         spec.kind,
		SourceID:     spec.sourceID,
		Format:       normalizeTelegramFormat(format),
		QualityTier:  tier,
		TransferMode: transferMode,
		Status:       transferStatusQueued,
		Params:       spec.params,
	}
	if err := b.db.CreateTransfer(rec); err != nil {
		fmt.Printf("resume: failed to record queued transfer %s: %v\n", taskID, err)
		return ""
	}
	return taskID
}

func (b *TelegramBot) setTransferStatus(transferID, status, lastError string) {
	if b == nil || b.db == nil || transferID == "" {
		return
	}
	if err := b.db.SetTransferStatus(transferID, status, lastError); err != nil {
		fmt.Printf("resume: failed to set transfer %s -> %s: %v\n", transferID, status, err)
	}
}

func (b *TelegramBot) setTransferTotal(transferID string, total int) {
	if b == nil || b.db == nil || transferID == "" || total <= 0 {
		return
	}
	if err := b.db.SetTransferTotal(transferID, total); err != nil {
		fmt.Printf("resume: failed to update total for transfer %s: %v\n", transferID, err)
	}
}

func (b *TelegramBot) recordTransferTrackDone(transferID, trackID string, chatID int64, messageID int) {
	if b == nil || b.db == nil || transferID == "" || trackID == "" {
		return
	}
	if err := b.db.MarkTransferItemDone(transferID, trackID, chatID, messageID); err != nil {
		fmt.Printf("resume: failed to checkpoint track %s on transfer %s: %v\n", trackID, transferID, err)
	}
}

func (b *TelegramBot) recordTransferAlbumDone(transferID, albumID string) {
	if b == nil || b.db == nil || transferID == "" || albumID == "" {
		return
	}
	if err := b.db.MarkTransferItemDone(transferID, transferAlbumSentinelPrefix+albumID, 0, 0); err != nil {
		fmt.Printf("resume: failed to checkpoint album %s on transfer %s: %v\n", albumID, transferID, err)
	}
}

func formatTransferLabel(rec TransferRecord) string {
	label := strings.TrimSpace(rec.Params.Label)
	if label == "" {
		if rec.SourceID != "" {
			label = fmt.Sprintf("%s %s", rec.Kind, rec.SourceID)
		} else {
			label = rec.Kind
		}
	}
	return label
}

func formatTransferLine(rec TransferRecord) string {
	kindEmoji := "📥"
	switch rec.Kind {
	case "artist":
		kindEmoji = "📀"
	case "album":
		kindEmoji = "💿"
	case "playlist":
		kindEmoji = "🎶"
	case "station":
		kindEmoji = "📻"
	case "song":
		kindEmoji = "🎵"
	case "mv":
		kindEmoji = "🎬"
	}
	progress := ""
	if rec.TotalTracks > 0 {
		progress = fmt.Sprintf("%d/%d tracks", rec.DoneTracks, rec.TotalTracks)
	} else if rec.DoneTracks > 0 {
		progress = fmt.Sprintf("%d done", rec.DoneTracks)
	} else {
		progress = "0 done"
	}
	fmtLabel := strings.ToUpper(strings.TrimSpace(rec.Format))
	if fmtLabel == "" {
		if rec.Kind == "mv" {
			fmtLabel = "VIDEO"
		} else {
			fmtLabel = "AUTO"
		}
	}
	return fmt.Sprintf("%s %s\n   %s · %s · %s · id:%s", kindEmoji, formatTransferLabel(rec), progress, fmtLabel, rec.Status, rec.ID)
}

func renderResumeList(recs []TransferRecord, fromStartup bool) (string, *InlineKeyboardMarkup) {
	var sb strings.Builder
	if fromStartup {
		fmt.Fprintf(&sb, "🟡 Found %d interrupted download(s) from before shutdown.\nSend /resume or tap below to continue:\n", len(recs))
	} else {
		fmt.Fprintf(&sb, "♻️ Resumable downloads (%d):\n", len(recs))
	}
	const maxListed = 8
	limit := len(recs)
	if limit > maxListed {
		limit = maxListed
	}
	var rows [][]InlineKeyboardButton
	for i := 0; i < limit; i++ {
		rec := recs[i]
		sb.WriteString("\n")
		sb.WriteString(formatTransferLine(rec))
		rows = append(rows, []InlineKeyboardButton{
			{Text: fmt.Sprintf("▶️ Resume %s", shortResumeLabel(rec)), CallbackData: "resume:run:" + rec.ID, Style: "primary"},
			{Text: "🗑 Discard", CallbackData: "resume:drop:" + rec.ID, Style: "danger"},
		})
	}
	if len(recs) > maxListed {
		fmt.Fprintf(&sb, "\n\n…and %d more.", len(recs)-maxListed)
	}
	if len(recs) > 1 {
		rows = append(rows, []InlineKeyboardButton{
			{Text: fmt.Sprintf("▶️ Resume all (%d)", len(recs)), CallbackData: "resume:all", Style: "primary"},
			{Text: "🗑 Discard all", CallbackData: "resume:dropall", Style: "danger"},
		})
	}
	rows = append(rows, []InlineKeyboardButton{
		{Text: "Close", CallbackData: "resume:cancel"},
	})
	return sb.String(), &InlineKeyboardMarkup{InlineKeyboard: rows}
}

func shortResumeLabel(rec TransferRecord) string {
	lbl := formatTransferLabel(rec)
	r := []rune(lbl)
	if len(r) > 22 {
		return string(r[:21]) + "…"
	}
	return lbl
}

func (b *TelegramBot) handleResumeCommand(chatID int64, replyToID int) {
	if b == nil || b.db == nil {
		_ = b.sendMessageWithReply(chatID, "Resume tracking requires SQLite, which is unavailable.", nil, replyToID)
		return
	}
	recs, err := b.db.ListResumableTransfers()
	if err != nil {
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("⚠️ Failed to load resumable downloads: %v", err), nil, replyToID)
		return
	}
	if len(recs) == 0 {
		_ = b.sendMessageWithReply(chatID, "No interrupted downloads to resume.", nil, replyToID)
		return
	}
	text, markup := renderResumeList(recs, false)
	_ = b.sendMessageWithReply(chatID, text, markup, replyToID)
}

func (b *TelegramBot) handleResumeCallback(cb *CallbackQuery, action string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID
	if b == nil || b.db == nil {
		return "SQLite is unavailable."
	}

	switch {
	case action == "cancel":
		_ = b.editMessageText(chatID, messageID, "Resume menu closed.", nil)
		return ""
	case strings.HasPrefix(action, "run:"):
		id := strings.TrimPrefix(action, "run:")
		go func() {
			msg, _ := b.resumeTransferByID(chatID, id, 0)
			b.refreshResumeMessage(chatID, messageID, msg)
		}()
		return "Resuming…"
	case strings.HasPrefix(action, "drop:"):
		id := strings.TrimPrefix(action, "drop:")
		if err := b.db.DeleteTransfer(id); err != nil {
			return fmt.Sprintf("Failed to discard: %v", err)
		}
		b.refreshResumeMessage(chatID, messageID, fmt.Sprintf("🗑 Discarded transfer %s.", id))
		return ""
	case action == "all":
		recs, err := b.db.ListResumableTransfers()
		if err != nil {
			return fmt.Sprintf("Failed: %v", err)
		}
		if len(recs) == 0 {
			_ = b.editMessageText(chatID, messageID, "No interrupted downloads left to resume.", nil)
			return ""
		}
		go func() {
			resumed := 0
			failed := 0
			for _, rec := range recs {
				if _, ok := b.resumeTransferByID(chatID, rec.ID, 0); ok {
					resumed++
				} else {
					failed++
				}
			}
			note := fmt.Sprintf("▶️ Resumed %d transfer(s).", resumed)
			if failed > 0 {
				note += fmt.Sprintf(" (%d skipped/failed)", failed)
			}
			b.refreshResumeMessage(chatID, messageID, note)
		}()
		return "Resuming all…"
	case action == "dropall":
		n, err := b.db.DeleteResumableTransfers()
		if err != nil {
			return fmt.Sprintf("Failed: %v", err)
		}
		_ = b.editMessageText(chatID, messageID, fmt.Sprintf("🗑 Discarded %d resumable transfer(s).", n), nil)
		return ""
	default:
		return "Unknown resume action."
	}
}

func (b *TelegramBot) refreshResumeMessage(chatID int64, messageID int, header string) {
	recs, err := b.db.ListResumableTransfers()
	if err != nil || len(recs) == 0 {
		_ = b.editMessageText(chatID, messageID, header, nil)
		return
	}
	text, markup := renderResumeList(recs, false)
	if header != "" {
		text = header + "\n\n" + text
	}
	_ = b.editMessageText(chatID, messageID, text, markup)
}

func (b *TelegramBot) resumeTransferByID(fallbackChatID int64, id string, replyToID int) (string, bool) {
	if b == nil || b.db == nil || id == "" {
		return "Transfer not found.", false
	}
	rec, ok := b.db.GetTransfer(id)
	if !ok {
		return fmt.Sprintf("Transfer %s not found.", id), false
	}
	// Atomically claim the row so double-tapping Resume cannot enqueue duplicates.
	claimed, err := b.db.TransitionTransferStatus(id, []string{transferStatusInterrupted, transferStatusQueued}, transferStatusQueued)
	if err != nil {
		return fmt.Sprintf("Failed to claim transfer %s: %v", id, err), false
	}
	if !claimed {
		return fmt.Sprintf("Transfer %s is already running or finished.", id), false
	}
	trackIDs, albumIDs, err := b.db.ListDoneTransferItemIDs(id)
	if err != nil {
		fmt.Printf("resume: failed to load completed items for %s: %v\n", id, err)
	}

	targetChatID := rec.ChatID
	if targetChatID == 0 {
		targetChatID = fallbackChatID
	}
	if replyToID == 0 {
		replyToID = rec.ReplyToID
	}
	p := rec.Params
	storefront := resolveStorefront(p.Storefront)
	format := normalizeTelegramFormat(rec.Format)
	if format == "" {
		format = b.resolveFormat(p.ForceAAC, p.ForceAtmos, p.ForceFlac)
	}
	transferMode := rec.TransferMode
	if transferMode == "" {
		transferMode = transferModeTelegramIndividual
		if rec.Kind == "mv" {
			transferMode = transferModeMv
		}
	}

	spec := &transferSpec{
		reuseID:      rec.ID,
		kind:         rec.Kind,
		sourceID:     rec.SourceID,
		params:       p,
		skipTrackIDs: trackIDs,
		skipAlbumIDs: albumIDs,
	}
	setup := func(rs *RipState) {
		if p.ForceAtmos {
			rs.Atmos = true
		}
		if p.ForceAAC {
			rs.AAC = true
		}
		if p.TargetAudio != "" {
			rs.TargetAudio = p.TargetAudio
		}
		if p.ForceRedBook {
			rs.ForceRedBook = true
		}
		if p.UseWebPlayback {
			rs.UseWebPlayback = true
		}
	}

	queued := false
	switch rec.Kind {
	case "song":
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, true, format, transferMode, "", p.NoCache, spec, setup, func(ctx context.Context) error {
			return ripSong(rec.SourceID, b.appleToken, storefront, p.ForceAAC, ctx)
		}, nil)
	case "mv":
		saveDir := Config.AlacSaveFolder
		if saveDir == "" {
			saveDir = "."
		}
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, true, "", transferMode, "", p.NoCache, spec, setup, func(ctx context.Context) error {
			return mvDownloaderWithRetry(ctx, rec.SourceID, saveDir, b.appleToken, storefront, nil, nil)
		}, nil)
	case "album":
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, false, format, transferMode, rec.SourceID, p.NoCache, spec, setup, func(ctx context.Context) error {
			return ripAlbum(rec.SourceID, b.appleToken, storefront, "", p.ForceAAC, ctx)
		}, nil)
	case "playlist":
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, false, format, transferMode, rec.SourceID, p.NoCache, spec, setup, func(ctx context.Context) error {
			return ripPlaylist(rec.SourceID, b.appleToken, storefront, p.ForceAAC, ctx)
		}, nil)
	case "station":
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, false, format, transferMode, "", p.NoCache, spec, setup, func(ctx context.Context) error {
			return ripStation(rec.SourceID, b.appleToken, storefront, ctx)
		}, nil)
	case "artist":
		section := p.Section
		if section == "" {
			section = "all"
		}
		scope, ok := artistScopeFor(section)
		if !ok {
			scope, _ = artistScopeFor("all")
		}
		lang := b.effectiveLanguage()
		items, fetchErr := ampapi.ListArtistSection(storefront, rec.SourceID, scope.apiPath, lang, b.appleToken)
		if fetchErr != nil {
			b.setTransferStatus(rec.ID, transferStatusInterrupted, fetchErr.Error())
			if isAppleRateLimitErr(fetchErr) {
				b.sendAppleRateLimitNotice(targetChatID, replyToID)
			}
			return fmt.Sprintf("⚠️ Failed to resume %s: %v", formatTransferLabel(rec), fetchErr), false
		}
		items = sortAndDedupeArtistReleases(items)
		if p.SkipDeluxe {
			items, _ = filterSkipDeluxeReleases(items)
		}
		label := formatTransferLabel(rec)
		queued = b.enqueueDownloadWithTransfer(targetChatID, replyToID, 0, false, format, transferMode, "artist:"+rec.SourceID, p.NoCache, spec, setup, func(ctx context.Context) error {
			return b.executeArtistRip(ctx, items, storefront, p.ForceAAC, label)
		}, nil)
		if queued {
			_ = b.sendMessageWithReply(targetChatID, fmt.Sprintf("♻️ Resuming %s (%d releases, skipping %d done album(s) / %d done track(s)).", label, len(items), len(albumIDs), len(trackIDs)), nil, replyToID)
		}
	default:
		b.setTransferStatus(rec.ID, transferStatusFailed, "unknown transfer kind: "+rec.Kind)
		return fmt.Sprintf("Unknown transfer kind for %s: %s", id, rec.Kind), false
	}

	if !queued {
		b.setTransferStatus(rec.ID, transferStatusInterrupted, "queue full")
		return fmt.Sprintf("Could not queue %s (queue full).", formatTransferLabel(rec)), false
	}
	return fmt.Sprintf("▶️ Queued resume for %s.", formatTransferLabel(rec)), true
}
