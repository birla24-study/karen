package main

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"main/utils/ampapi"
	"main/utils/task"

	"github.com/grafov/m3u8"
)

// =============================================================================
// Ask mode (-ask / /profile Codec -> Ask)
//
// Probes the item's HLS master playlist first, presents every available audio
// target as inline buttons, and enqueues the exact selected target.
// =============================================================================

type askTarget struct {
	Label          string
	TargetAudio    string // exact HLS variant Audio group ID (empty = policy/FLAC)
	Atmos          bool
	AAC            bool
	Flac           bool
	RedBook        bool
	UseWebPlayback bool
}

type pendingAsk struct {
	chatID        int64
	kind          string // song | album | playlist | station | artist
	id            string
	storefront    string
	title         string
	replyToID     int
	noCache       bool
	artistSection string
	artistAlbums  []ampapi.ArtistSectionItem
	artistLabel   string
	targets       []askTarget
	createdAt     time.Time
}

func (b *TelegramBot) promptAskQuality(chatID int64, kind, storefront, id string, replyToID int, noCache bool) {
	storefront = resolveStorefront(storefront)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lang := b.effectiveLanguage()
	var title, manifestURL string

	switch kind {
	case "song":
		resp, err := ampapi.GetSongResp(storefront, id, lang, b.appleToken)
		if err != nil {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to inspect song: %v", err), nil, replyToID)
			return
		}
		if resp == nil || len(resp.Data) == 0 {
			_ = b.sendMessageWithReply(chatID, "Song not found.", nil, replyToID)
			return
		}
		a := resp.Data[0].Attributes
		title = strings.TrimSpace(a.ArtistName + " — " + a.Name)
		manifestURL = a.ExtendedAssetUrls.EnhancedHls

	case "album":
		resp, err := ampapi.GetAlbumResp(storefront, id, lang, b.appleToken)
		if err != nil {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to inspect album: %v", err), nil, replyToID)
			return
		}
		if resp == nil || len(resp.Data) == 0 {
			_ = b.sendMessageWithReply(chatID, "Album not found.", nil, replyToID)
			return
		}
		a := resp.Data[0].Attributes
		title = strings.TrimSpace(a.ArtistName + " — " + a.Name)
		for _, tr := range resp.Data[0].Relationships.Tracks.Data {
			if tr.Attributes.ExtendedAssetUrls.EnhancedHls != "" {
				manifestURL = tr.Attributes.ExtendedAssetUrls.EnhancedHls
				break
			}
		}

	case "playlist":
		resp, err := ampapi.GetPlaylistResp(storefront, id, lang, b.appleToken)
		if err != nil {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to inspect playlist: %v", err), nil, replyToID)
			return
		}
		if resp == nil || len(resp.Data) == 0 {
			_ = b.sendMessageWithReply(chatID, "Playlist not found.", nil, replyToID)
			return
		}
		title = strings.TrimSpace(resp.Data[0].Attributes.Name)
		for _, tr := range resp.Data[0].Relationships.Tracks.Data {
			if tr.Attributes.ExtendedAssetUrls.EnhancedHls != "" {
				manifestURL = tr.Attributes.ExtendedAssetUrls.EnhancedHls
				break
			}
		}

	case "station":
		st := task.NewStation(storefront, id)
		if err := st.GetResp(mediaUserToken(), b.appleToken, lang); err != nil {
			if isAppleRateLimitErr(err) {
				b.sendAppleRateLimitNotice(chatID, replyToID)
				return
			}
			_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to inspect station: %v", err), nil, replyToID)
			return
		}
		if st.Type == "stream" {
			b.enqueueStationDownload(chatID, storefront, id, replyToID, 0, transferModeTelegramIndividual, true, false, false, noCache)
			return
		}
		title = strings.TrimSpace(st.Name)
		for _, tr := range st.Tracks {
			if tr.M3u8 != "" {
				manifestURL = tr.M3u8
				break
			}
		}
	}

	targets, note := b.discoverAskTargets(ctx, manifestURL)
	if len(targets) == 0 {
		_ = b.sendMessageWithReply(chatID, "No downloadable audio targets found.", nil, replyToID)
		return
	}

	b.sendAskPrompt(pendingAsk{
		chatID:     chatID,
		kind:       kind,
		id:         id,
		storefront: storefront,
		title:      title,
		replyToID:  replyToID,
		noCache:    noCache,
		targets:    targets,
		createdAt:  time.Now(),
	}, note)
}

func (b *TelegramBot) promptAskArtist(chatID int64, storefront, artistID, section string, albums []ampapi.ArtistSectionItem, replyToID int, label string, noCache bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lang := b.effectiveLanguage()
	var manifestURL string
	for _, alb := range albums {
		if alb.ID == "" {
			continue
		}
		resp, err := ampapi.GetAlbumResp(storefront, alb.ID, lang, b.appleToken)
		if err != nil || resp == nil || len(resp.Data) == 0 {
			continue
		}
		for _, tr := range resp.Data[0].Relationships.Tracks.Data {
			if tr.Attributes.ExtendedAssetUrls.EnhancedHls != "" {
				manifestURL = tr.Attributes.ExtendedAssetUrls.EnhancedHls
				break
			}
		}
		if manifestURL != "" {
			break
		}
	}

	targets, note := b.discoverAskTargets(ctx, manifestURL)
	if len(targets) == 0 {
		_ = b.sendMessageWithReply(chatID, "No downloadable audio targets found.", nil, replyToID)
		return
	}

	b.sendAskPrompt(pendingAsk{
		chatID:        chatID,
		kind:          "artist",
		id:            artistID,
		storefront:    storefront,
		title:         fmt.Sprintf("%s (%d releases)", label, len(albums)),
		replyToID:     replyToID,
		noCache:       noCache,
		artistSection: section,
		artistAlbums:  albums,
		artistLabel:   label,
		targets:       targets,
		createdAt:     time.Now(),
	}, note)
}

func (b *TelegramBot) discoverAskTargets(ctx context.Context, manifestURL string) ([]askTarget, string) {
	if manifestURL == "" {
		return []askTarget{{
			Label:          "🎵 AAC-LC 256 kbps",
			AAC:            true,
			UseWebPlayback: true,
		}}, "No Enhanced HLS manifest exposed; only AAC-LC 256 kbps is available."
	}

	body, err := qualityGet(ctx, manifestURL, "")
	if err != nil {
		return []askTarget{{
			Label:          "🎵 AAC-LC 256 kbps",
			AAC:            true,
			UseWebPlayback: true,
		}}, fmt.Sprintf("Could not probe HLS variants (%v); offering AAC-LC fallback.", err)
	}

	playlist, listType, err := m3u8.DecodeFrom(bytes.NewReader(body), true)
	if err != nil || listType != m3u8.MASTER {
		return []askTarget{{
			Label:          "🎵 AAC-LC 256 kbps",
			AAC:            true,
			UseWebPlayback: true,
		}}, "Manifest had no master variants; offering AAC-LC fallback."
	}

	master := playlist.(*m3u8.MasterPlaylist)

	var note string
	if rep := probeTrackQualityFromBody(ctx, manifestURL, body); rep != nil && rep.stereo != nil && rep.stereoReal != nil {
		if inflated(rep.stereo, rep.stereoReal) {
			note = fmt.Sprintf("Advertised %s is actually %s.", qualityLabel(rep.stereo), qualityLabel(rep.stereoReal))
		}
	}

	return buildAskTargets(master.Variants), note
}

func buildAskTargets(variants []*m3u8.Variant) []askTarget {
	type alacItem struct {
		audio string
		sr    int
		bd    int
		label string
	}
	type atmosItem struct {
		audio string
		kbps  int
		label string
	}
	type aacItem struct {
		audio string
		kbps  int
		label string
	}

	seen := make(map[string]bool)
	var atmosList, ac3List []atmosItem
	var alacList []alacItem
	var aacList []aacItem
	hasNativeRedBook := false

	for _, v := range variants {
		if v == nil || v.Audio == "" || seen[v.Audio] {
			continue
		}
		seen[v.Audio] = true
		codec := strings.ToLower(v.Codecs)

		switch {
		case strings.Contains(codec, "ec-3"):
			kbps := askAtmosKbps(v.Audio, v.Bandwidth)
			lbl := "🎧 Atmos"
			if kbps > 0 {
				lbl = fmt.Sprintf("🎧 Atmos %d kbps", kbps)
			}
			atmosList = append(atmosList, atmosItem{audio: v.Audio, kbps: kbps, label: lbl})

		case strings.Contains(codec, "ac-3"):
			kbps := askAtmosKbps(v.Audio, v.Bandwidth)
			lbl := "🔊 Dolby Audio (AC-3)"
			if kbps > 0 {
				lbl = fmt.Sprintf("🔊 AC-3 %d kbps", kbps)
			}
			ac3List = append(ac3List, atmosItem{audio: v.Audio, kbps: kbps, label: lbl})

		case strings.Contains(codec, "alac"):
			sr, bd, ok := parseAudioGroupSpec(v.Audio)
			if !ok {
				continue
			}
			if sr == 44100 && bd == 16 {
				hasNativeRedBook = true
			}
			lbl := fmt.Sprintf("💿 ALAC %d-bit/%s kHz", bd, formatKHz(sr))
			alacList = append(alacList, alacItem{audio: v.Audio, sr: sr, bd: bd, label: lbl})

		case strings.Contains(codec, "mp4a.40.2"):
			kbps := askAacKbps(v.Audio, v.Bandwidth)
			lbl := askAacLabel(v.Audio, kbps)
			aacList = append(aacList, aacItem{audio: v.Audio, kbps: kbps, label: lbl})
		}
	}

	sort.Slice(atmosList, func(i, j int) bool { return atmosList[i].kbps > atmosList[j].kbps })
	sort.Slice(ac3List, func(i, j int) bool { return ac3List[i].kbps > ac3List[j].kbps })
	sort.Slice(alacList, func(i, j int) bool {
		if alacList[i].sr != alacList[j].sr {
			return alacList[i].sr > alacList[j].sr
		}
		return alacList[i].bd > alacList[j].bd
	})
	sort.Slice(aacList, func(i, j int) bool { return aacList[i].kbps > aacList[j].kbps })

	var out []askTarget
	for _, x := range atmosList {
		out = append(out, askTarget{Label: x.label, TargetAudio: x.audio, Atmos: true})
	}
	for _, x := range ac3List {
		out = append(out, askTarget{Label: x.label, TargetAudio: x.audio, Atmos: true})
	}
	for _, x := range alacList {
		out = append(out, askTarget{Label: x.label, TargetAudio: x.audio, RedBook: x.sr == 44100 && x.bd == 16})
	}
	if len(alacList) > 0 {
		if !hasNativeRedBook {
			out = append(out, askTarget{
				Label:   "💿 ALAC 16-bit/44.1 kHz (ffmpeg)",
				RedBook: true,
			})
		}
		out = append(out, askTarget{
			Label: "📦 Best ALAC → FLAC",
			Flac:  true,
		})
		out = append(out, askTarget{
			Label:   "📦 Red Book 16/44.1 → FLAC",
			Flac:    true,
			RedBook: true,
		})
	}
	for _, x := range aacList {
		out = append(out, askTarget{Label: x.label, TargetAudio: x.audio, AAC: true})
	}
	return out
}

func askAtmosKbps(audio string, bandwidth uint32) int {
	if raw, ok := parseVariantBitrate(audio); ok {
		if raw >= 2000 && raw < 3000 {
			return raw - 2000
		}
		return raw
	}
	if bandwidth > 0 {
		return int(bandwidth / 1000)
	}
	return 0
}

func askAacKbps(audio string, bandwidth uint32) int {
	split := strings.Split(audio, "-")
	if len(split) >= 3 {
		if n, err := strconv.Atoi(split[2]); err == nil && n > 0 {
			return n
		}
	}
	if bandwidth > 0 {
		return int(bandwidth / 1000)
	}
	return 0
}

func askAacLabel(audio string, kbps int) string {
	lower := strings.ToLower(audio)
	kind := "AAC"
	switch {
	case strings.Contains(lower, "binaural"):
		kind = "AAC Binaural"
	case strings.Contains(lower, "downmix"):
		kind = "AAC Downmix"
	case strings.Contains(lower, "stereo"):
		kind = "AAC-LC"
	}
	if kbps > 0 {
		return fmt.Sprintf("🎵 %s %d kbps", kind, kbps)
	}
	return "🎵 " + kind
}

func (b *TelegramBot) sendAskPrompt(p pendingAsk, note string) {
	var rb, pb strings.Builder
	rb.WriteString("## 🎛 Select quality target\n")
	pb.WriteString("Select quality target\n")
	if p.title != "" {
		rb.WriteString("**" + escapeRichMD(p.title) + "**\n")
		pb.WriteString(p.title + "\n")
	}
	if note != "" {
		rb.WriteString("\n> ⚠️ " + escapeRichMD(note))
		pb.WriteString("\nNote: " + note)
	}

	var rows [][]InlineKeyboardButton
	for i := 0; i < len(p.targets); i += 2 {
		row := []InlineKeyboardButton{{
			Text:         p.targets[i].Label,
			CallbackData: fmt.Sprintf("ask:%d", i),
		}}
		if i+1 < len(p.targets) {
			row = append(row, InlineKeyboardButton{
				Text:         p.targets[i+1].Label,
				CallbackData: fmt.Sprintf("ask:%d", i+1),
			})
		}
		rows = append(rows, row)
	}
	rows = append(rows, []InlineKeyboardButton{{
		Text:         "❌ Cancel",
		CallbackData: "ask:cancel",
		Style:        "danger",
	}})
	markup := &InlineKeyboardMarkup{InlineKeyboard: rows}

	res, err := b.sendRichMessage(p.chatID, rb.String(), pb.String(), markup, p.replyToID)
	if err != nil || res.messageID == 0 {
		return
	}
	b.askMu.Lock()
	if b.pendingAsks == nil {
		b.pendingAsks = make(map[string]*pendingAsk)
	}
	now := time.Now()
	for k, v := range b.pendingAsks {
		if now.Sub(v.createdAt) > pendingTTL {
			delete(b.pendingAsks, k)
		}
	}
	for len(b.pendingAsks) >= 500 {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range b.pendingAsks {
			if oldestKey == "" || v.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.createdAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(b.pendingAsks, oldestKey)
	}
	b.pendingAsks[profileKey(p.chatID, res.messageID)] = &p
	b.askMu.Unlock()
}

func (b *TelegramBot) handleAskCallback(cb *CallbackQuery, choice string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID
	key := profileKey(chatID, messageID)

	b.askMu.Lock()
	p, ok := b.pendingAsks[key]
	if ok {
		delete(b.pendingAsks, key)
	}
	b.askMu.Unlock()
	if !ok {
		return ""
	}

	if time.Since(p.createdAt) > pendingTTL {
		_ = b.editMessageText(chatID, messageID, "Selection expired — send the link again.", nil)
		return ""
	}
	if choice == "cancel" {
		_ = b.editMessageText(chatID, messageID, "Cancelled.", nil)
		return ""
	}
	idx, err := strconv.Atoi(choice)
	if err != nil || idx < 0 || idx >= len(p.targets) {
		_ = b.editMessageText(chatID, messageID, "Invalid selection.", nil)
		return ""
	}
	target := p.targets[idx]
	_ = b.editMessageText(chatID, messageID, fmt.Sprintf("Selected: %s", target.Label), nil)

	format := telegramFormatAlac
	switch {
	case target.Flac:
		format = telegramFormatFlac
	case target.Atmos:
		format = telegramFormatAtmos
	case target.AAC:
		format = telegramFormatAac
	}

	setup := func(rs *RipState) {
		rs.Atmos = target.Atmos
		rs.AAC = target.AAC
		rs.TargetAudio = target.TargetAudio
		rs.ForceRedBook = target.RedBook
		rs.UseWebPlayback = target.UseWebPlayback
	}

	baseParams := TransferParams{
		Storefront:     p.storefront,
		Label:          p.title,
		ForceAAC:       target.AAC,
		ForceAtmos:     target.Atmos,
		ForceFlac:      target.Flac,
		NoCache:        p.noCache,
		TargetAudio:    target.TargetAudio,
		ForceRedBook:   target.RedBook,
		UseWebPlayback: target.UseWebPlayback,
	}

	switch p.kind {
	case "song":
		baseParams.Single = true
		spec := &transferSpec{kind: "song", sourceID: p.id, params: baseParams}
		b.enqueueDownloadWithTransfer(chatID, p.replyToID, 0, true, format, transferModeTelegramIndividual, "", p.noCache, spec, setup, func(ctx context.Context) error {
			return ripSong(p.id, b.appleToken, p.storefront, target.AAC, ctx)
		}, nil)
	case "album":
		spec := &transferSpec{kind: "album", sourceID: p.id, params: baseParams}
		b.enqueueDownloadWithTransfer(chatID, p.replyToID, 0, false, format, transferModeTelegramIndividual, p.id, p.noCache, spec, setup, func(ctx context.Context) error {
			return ripAlbum(p.id, b.appleToken, p.storefront, "", target.AAC, ctx)
		}, nil)
	case "playlist":
		spec := &transferSpec{kind: "playlist", sourceID: p.id, params: baseParams}
		b.enqueueDownloadWithTransfer(chatID, p.replyToID, 0, false, format, transferModeTelegramIndividual, p.id, p.noCache, spec, setup, func(ctx context.Context) error {
			return ripPlaylist(p.id, b.appleToken, p.storefront, target.AAC, ctx)
		}, nil)
	case "station":
		spec := &transferSpec{kind: "station", sourceID: p.id, params: baseParams}
		b.enqueueDownloadWithTransfer(chatID, p.replyToID, 0, false, format, transferModeTelegramIndividual, "", p.noCache, spec, setup, func(ctx context.Context) error {
			return ripStation(p.id, b.appleToken, p.storefront, ctx)
		}, nil)
	case "artist":
		prefs := b.getGlobalPrefs()
		baseParams.Section = p.artistSection
		baseParams.Label = p.artistLabel
		baseParams.SkipDeluxe = prefs.ArtistSkipDeluxe != nil && *prefs.ArtistSkipDeluxe
		spec := &transferSpec{kind: "artist", sourceID: p.id, params: baseParams}
		b.enqueueDownloadWithTransfer(chatID, p.replyToID, 0, false, format, transferModeTelegramIndividual, "artist:"+p.id, p.noCache, spec, setup, func(ctx context.Context) error {
			return b.executeArtistRip(ctx, p.artistAlbums, p.storefront, target.AAC, p.artistLabel)
		}, nil)
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("📀 Queued %s (%d releases → Telegram).", p.artistLabel, len(p.artistAlbums)), nil, p.replyToID)
	}
	return ""
}
