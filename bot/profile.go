package main

import (
	"fmt"
	"strconv"
	"strings"
)

// =============================================================================
// /profile — fully button-driven saved rip preferences (Bot API 10.1 Rich UI)
//
// Everything is buttons: no typed input anywhere. The panel is one Rich Message
// edited in place. A menu router (root card → Audio / Lyrics / Artwork / Delivery
// sub-panels) keeps each keyboard within Telegram's row/width caps. Callbacks are
// namespaced under "pf:" and guarded to the user who opened the panel.
//
// Built entirely on the existing rich helpers (sendRichMessage / editMessageRich /
// escapeRichMD) so it degrades to plain text + identical keyboards on a pre-10.1
// API server.
// =============================================================================

// pfChoice is one selectable value in a choice row; an empty value means
// "Default" (inherit the global config).
type pfChoice struct {
	value string
	label string
}

var (
	pfCodecChoices = []pfChoice{
		{"", "Default"}, {"alac", "ALAC"}, {"flac", "FLAC"}, {"aac", "AAC"}, {"atmos", "Atmos"}, {"ask", "Ask"},
	}
	pfQualityChoices = []pfChoice{
		{"", "Default"}, {"redbook", "Red Book 16/44.1"}, {"hires", "Hi-Res 24/192"},
	}
	pfAacChoices = []pfChoice{
		{"", "Default"}, {"aac-lc", "AAC-LC 256"}, {"aac", "AAC"}, {"aac-binaural", "Binaural"}, {"aac-downmix", "Downmix"},
	}
	pfLyricChoices = []pfChoice{
		{"", "Default"}, {"off", "Off"}, {"static", "Static"}, {"synced", "Line-synced"},
	}
	pfLyricProviderChoices = []pfChoice{
		{"", "Default"}, {"lrclib", "LRCLIB (+NetEase)"}, {"netease", "NetEase only"},
	}
	pfCoverDelivChoices = []pfChoice{
		{"", "Default"}, {"photo", "Photo"}, {"document", "Document"},
	}
	pfLanguageChoices = []pfChoice{
		{"", "Default"}, {"en", "English"}, {"ja", "日本語"}, {"ko", "한국어"}, {"zh-Hans", "简体"}, {"zh-Hant", "繁體"},
	}
	pfMVChoices = []pfChoice{
		{"0", "Default"}, {"360", "360p"}, {"480", "480p"}, {"720", "720p"}, {"1080", "1080p"}, {"2160", "2160p"}, {"-1", "Best"},
	}
)

// profileKey is the ownership map key: a Rich Message panel is owned by the user
// who opened it, identified by chat+message so two users in one group can each
// hold their own panel.
func profileKey(chatID int64, messageID int) string {
	return fmt.Sprintf("%d:%d", chatID, messageID)
}

// handleProfileCommand renders the root profile card.
func (b *TelegramBot) handleProfileCommand(chatID int64, replyToID int) {
	prefs := b.getGlobalPrefs()
	rich, plain := b.renderProfile("root", prefs)
	markup := b.profileMarkup("root", prefs)
	_, _ = b.sendRichMessage(chatID, rich, plain, markup, replyToID)
}

// handleProfileCallback routes a "pf:*" callback, mutates the saved profile,
// and re-renders the same message in place.
func (b *TelegramBot) handleProfileCallback(cb *CallbackQuery, data string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID

	// data is "pf:<action>[:<rest>]".
	rest := strings.TrimPrefix(data, "pf:")
	parts := strings.SplitN(rest, ":", 3)
	action := parts[0]

	panel := "root"
	switch action {
	case "nop":
		return ""
	case "nav":
		if len(parts) >= 2 {
			panel = parts[1]
		}
	case "set":
		if len(parts) >= 3 {
			field, value := parts[1], parts[2]
			b.setPrefs(func(p *UserPrefs) { applyProfileSet(p, field, value) })
		}
		panel = panelForField(parts)
	case "toggle":
		if len(parts) >= 2 {
			field := parts[1]
			b.setPrefs(func(p *UserPrefs) { applyProfileToggle(p, field) })
			if field == "auto_stop_codespace" && !b.isAutoStopEnabled() {
				b.cancelAutoStopTimer()
			}
			panel = panelForToggle(field)
		}
	case "reset":
		b.resetPrefs()
		b.cancelAutoStopTimer()
		panel = "root"
	case "done":
		prefs := b.getGlobalPrefs()
		rich, plain := b.renderProfile("done", prefs)
		_, _ = b.editMessageRich(chatID, messageID, rich, plain, nil)
		return ""
	}

	prefs := b.getGlobalPrefs()
	rich, plain := b.renderProfile(panel, prefs)
	markup := b.profileMarkup(panel, prefs)
	_, _ = b.editMessageRich(chatID, messageID, rich, plain, markup)
	return ""
}

// panelForField / panelForToggle map a just-edited field back to the sub-panel to
// re-render so the user stays where they were.
func panelForField(parts []string) string {
	if len(parts) < 2 {
		return "root"
	}
	switch parts[1] {
	case "codec", "quality", "aac_type":
		return "audio"
	case "mv_max":
		return "video"
	case "lyric_mode", "lyric_provider":
		return "lyrics"
	case "cover_delivery":
		return "artwork"
	case "language":
		return "general"
	}
	return "root"
}

func panelForToggle(field string) string {
	switch field {
	case "embed_lrc":
		return "lyrics"
	case "embed_cover", "animated_art":
		return "artwork"
	case "apple_master":
		return "audio"
	case "artist_dry_run", "artist_skip_deluxe", "artist_include_mvs":
		return "discography"
	case "auto_stop_codespace":
		return "general"
	}
	return "root"
}

// applyProfileSet writes a choice value onto the profile. Tapping the already-active
// value clears it back to "Default" (inherit) — the tap-to-unset affordance.
func applyProfileSet(p *UserPrefs, field, value string) {
	switch field {
	case "codec":
		p.Codec = toggleSame(p.Codec, value)
	case "quality":
		p.Quality = toggleSame(p.Quality, value)
	case "aac_type":
		p.AacType = toggleSame(p.AacType, value)
	case "lyric_mode":
		p.LyricMode = toggleSame(p.LyricMode, value)
	case "lyric_provider":
		p.LyricProvider = toggleSame(p.LyricProvider, value)
	case "cover_delivery":
		p.CoverDelivery = toggleSame(p.CoverDelivery, value)
	case "language":
		p.Language = toggleSame(p.Language, value)
	case "mv_max":
		n, _ := strconv.Atoi(value)
		if p.MVMax == n {
			p.MVMax = 0
		} else {
			p.MVMax = n
		}
	}
}

// applyProfileToggle flips a tri-state boolean: nil (inherit) → true → false → true.
func applyProfileToggle(p *UserPrefs, field string) {
	switch field {
	case "embed_lrc":
		p.EmbedLrc = togglePtr(p.EmbedLrc)
	case "embed_cover":
		p.EmbedCover = togglePtr(p.EmbedCover)
	case "animated_art":
		p.AnimatedArt = togglePtr(p.AnimatedArt)
	case "apple_master":
		p.AppleMaster = togglePtr(p.AppleMaster)
	case "artist_dry_run":
		p.ArtistDryRun = togglePtr(p.ArtistDryRun)
	case "artist_skip_deluxe":
		p.ArtistSkipDeluxe = togglePtr(p.ArtistSkipDeluxe)
	case "artist_include_mvs":
		p.ArtistIncludeMVs = togglePtr(p.ArtistIncludeMVs)
	case "auto_stop_codespace":
		p.AutoStopCodespace = togglePtr(p.AutoStopCodespace)
	}
}

// toggleSame returns "" when value already equals current (tap-to-unset), else value.
func toggleSame(current, value string) string {
	if current == value {
		return ""
	}
	return value
}

func togglePtr(b *bool) *bool {
	v := true
	if b != nil {
		v = !*b
	}
	return &v
}

// =============================================================================
// Rendering
// =============================================================================

// renderProfile builds the rich Markdown and plain-text fallback for a panel.
func (b *TelegramBot) renderProfile(panel string, p UserPrefs) (rich, plain string) {
	var rb, pb strings.Builder
	switch panel {
	case "done":
		rb.WriteString("# " + symDone + " Settings saved\n")
		rb.WriteString(profileCompactRich(p))
		pb.WriteString("Settings saved.\n")
		pb.WriteString(profileCompactPlain(p))
		return rb.String(), pb.String()
	case "audio":
		writeProfilePanelHeader(&rb, &pb, "🎵 Audio", audioSummaryRows(p))
		return rb.String(), pb.String()
	case "video", "delivery":
		writeProfilePanelHeader(&rb, &pb, "🎬 Video", videoSummaryRows(p))
		return rb.String(), pb.String()
	case "lyrics":
		writeProfilePanelHeader(&rb, &pb, "🎤 Lyrics", lyricsSummaryRows(p))
		return rb.String(), pb.String()
	case "artwork":
		writeProfilePanelHeader(&rb, &pb, "🖼 Artwork", artworkSummaryRows(p))
		return rb.String(), pb.String()
	case "discography":
		rb.WriteString("# 🎼 Discography\n")
		rb.WriteString("Active choice is marked " + symDone + ". Tap it again to clear. Include MVs applies when ripping Entire discography.\n")
		rb.WriteString(panelTableRich(discographySummaryRows(p)))
		pb.WriteString("🎼 Discography\n")
		pb.WriteString("Active choice is marked. Tap it again to clear. Include MVs applies when ripping Entire discography.\n")
		pb.WriteString(panelTablePlain(discographySummaryRows(p)))
		return rb.String(), pb.String()
	case "general", "codespace":
		rb.WriteString("# ⚙︎ General\n")
		rb.WriteString(fmt.Sprintf("When Auto-stop is On, the Codespace stops %s after the last queued task finishes, then resets to Off for the next boot.\n", codespaceGraceLabel()))
		rb.WriteString(panelTableRich(generalPanelRows(p)))
		pb.WriteString("⚙︎ General\n")
		pb.WriteString(fmt.Sprintf("When Auto-stop is On, the Codespace stops %s after the last queued task finishes, then resets to Off for the next boot.\n", codespaceGraceLabel()))
		pb.WriteString(panelTablePlain(generalPanelRows(p)))
		return rb.String(), pb.String()
	default: // root
		rb.WriteString("# ⚙︎ Settings\n")
		rb.WriteString("Applies globally to all downloads. Tap a category to change it; unset values follow the bot defaults.\n")
		rb.WriteString(profileCompactRich(p))
		pb.WriteString("⚙︎ Settings\n")
		pb.WriteString("Applies globally to all downloads. Tap a category to change it; unset values follow the bot defaults.\n")
		pb.WriteString(profileCompactPlain(p))
		return rb.String(), pb.String()
	}
}

func writeProfilePanelHeader(rb, pb *strings.Builder, title string, rows [][2]string) {
	rb.WriteString("# " + escapeRichMD(title) + "\n")
	rb.WriteString("Active choice is marked " + symDone + ". Tap it again to clear.\n")
	rb.WriteString(panelTableRich(rows))
	pb.WriteString(title + "\n")
	pb.WriteString("Active choice is marked. Tap it again to clear.\n")
	pb.WriteString(panelTablePlain(rows))
}

// panelTableRich renders a small two-column table for a sub-panel.
func panelTableRich(rows [][2]string) string {
	var b strings.Builder
	b.WriteString("\n| Setting | Value |\n|:--------|:------|\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| %s | %s |\n", escapeRichMD(row[0]), escapeRichMD(row[1]))
	}
	return b.String()
}

func panelTablePlain(rows [][2]string) string {
	var b strings.Builder
	b.WriteString("\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "%s: %s\n", row[0], row[1])
	}
	return b.String()
}

// profileCompactRich renders all settings as one condensed line per category
// (much smaller than the old 12-row table).
func profileCompactRich(p UserPrefs) string {
	var b strings.Builder
	b.WriteString("\n")
	for _, g := range profileGroups(p) {
		fmt.Fprintf(&b, "%s  %s\n", g.icon, escapeRichMD(g.line))
	}
	return b.String()
}

func profileCompactPlain(p UserPrefs) string {
	var b strings.Builder
	b.WriteString("\n")
	for _, g := range profileGroups(p) {
		fmt.Fprintf(&b, "%s  %s\n", g.icon, g.line)
	}
	return b.String()
}

type profileGroup struct {
	icon string
	line string
}

// profileGroups builds the compact one-liner-per-category view.
func profileGroups(p UserPrefs) []profileGroup {
	join := func(rows [][2]string) string {
		parts := make([]string, len(rows))
		for i, r := range rows {
			parts[i] = r[0] + ": " + r[1]
		}
		return strings.Join(parts, " · ")
	}
	return []profileGroup{
		{"🎵", join(audioSummaryRows(p))},
		{"🎬", join(videoSummaryRows(p))},
		{"🎤", join(lyricsSummaryRows(p))},
		{"🖼", join(artworkSummaryRows(p))},
		{"🎼", join(discographySummaryRows(p))},
		{"⚙︎", join(generalSummaryRows(p))},
	}
}

func audioSummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"Codec", choiceLabel(pfCodecChoices, p.Codec)},
		{"Quality", choiceLabel(pfQualityChoices, p.Quality)},
		{"AAC variant", choiceLabel(pfAacChoices, p.AacType)},
		{"ADM tag [M]", boolLabel(p.AppleMaster)},
	}
}

func videoSummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"MV resolution", mvLabel(p.MVMax)},
	}
}

func lyricsSummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"Lyrics", choiceLabel(pfLyricChoices, p.LyricMode)},
		{"Provider", choiceLabel(pfLyricProviderChoices, p.LyricProvider)},
		{"Embed lyrics", boolLabel(p.EmbedLrc)},
	}
}

func artworkSummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"Cover delivery", choiceLabel(pfCoverDelivChoices, p.CoverDelivery)},
		{"Animated artwork", boolLabel(p.AnimatedArt)},
		{"Embed cover", boolLabel(p.EmbedCover)},
	}
}

func discographySummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"Dry run", boolLabel(p.ArtistDryRun)},
		{"Skip deluxe", boolLabel(p.ArtistSkipDeluxe)},
		{"Include MVs", boolLabel(p.ArtistIncludeMVs)},
	}
}

func generalSummaryRows(p UserPrefs) [][2]string {
	return [][2]string{
		{"Language", choiceLabel(pfLanguageChoices, p.Language)},
		{"Auto-stop", autoStopLabel(p.AutoStopCodespace)},
	}
}

func generalPanelRows(p UserPrefs) [][2]string {
	name := codespaceName()
	if name == "" {
		name = "Not set"
	}
	tokenState := "Missing"
	if ghStopToken() != "" {
		tokenState = "Configured"
	}
	return [][2]string{
		{"Catalog language", choiceLabel(pfLanguageChoices, p.Language)},
		{"Auto-stop", autoStopLabel(p.AutoStopCodespace)},
		{"Codespace", name},
		{"Stop token", tokenState},
		{"Idle grace", codespaceGraceLabel()},
	}
}

func autoStopLabel(b *bool) string {
	if b != nil && *b {
		return "On"
	}
	return "Off"
}

func choiceLabel(choices []pfChoice, value string) string {
	if value == "word" {
		value = "synced"
	}
	for _, c := range choices {
		if c.value == value {
			if c.value == "" {
				return "Default"
			}
			return c.label
		}
	}
	if value == "" {
		return "Default"
	}
	return value
}

func boolLabel(b *bool) string {
	if b == nil {
		return "Default"
	}
	if *b {
		return "On"
	}
	return "Off"
}

func mvLabel(n int) string {
	switch {
	case n == 0:
		return "Default"
	case n < 0:
		return "Best"
	default:
		return strconv.Itoa(n) + "p"
	}
}

// =============================================================================
// Keyboards
// =============================================================================

func (b *TelegramBot) profileMarkup(panel string, p UserPrefs) InlineKeyboardMarkup {
	switch panel {
	case "audio":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			labelRow("Codec"),
			choiceRows("codec", pfCodecChoices, p.Codec),
			labelRow("Quality"),
			choiceRows("quality", pfQualityChoices, p.Quality),
			labelRow("AAC variant"),
			choiceRows("aac_type", pfAacChoices, p.AacType),
			toggleRow("apple_master", "ADM tag [M]", p.AppleMaster),
			backRow(),
		)}
	case "video", "delivery":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			labelRow("MV resolution"),
			choiceRowsPerRow("mv_max", pfMVChoices, strconv.Itoa(p.MVMax), 4),
			backRow(),
		)}
	case "lyrics":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			labelRow("Lyrics mode"),
			choiceRows("lyric_mode", pfLyricChoices, p.LyricMode),
			labelRow("Provider"),
			choiceRows("lyric_provider", pfLyricProviderChoices, p.LyricProvider),
			toggleRow("embed_lrc", "Embed lyrics", p.EmbedLrc),
			backRow(),
		)}
	case "artwork":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			labelRow("Cover delivery"),
			choiceRows("cover_delivery", pfCoverDelivChoices, p.CoverDelivery),
			toggleRow("animated_art", "Animated artwork", p.AnimatedArt),
			toggleRow("embed_cover", "Embed cover", p.EmbedCover),
			backRow(),
		)}
	case "discography":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			toggleRow("artist_dry_run", "Dry run", p.ArtistDryRun),
			toggleRow("artist_skip_deluxe", "Skip deluxe", p.ArtistSkipDeluxe),
			toggleRow("artist_include_mvs", "Include MVs", p.ArtistIncludeMVs),
			backRow(),
		)}
	case "general", "codespace":
		return InlineKeyboardMarkup{InlineKeyboard: concatRows(
			labelRow("Catalog language"),
			choiceRows("language", pfLanguageChoices, p.Language),
			labelRow("Codespace"),
			autoStopToggleRow(p.AutoStopCodespace),
			backRow(),
		)}
	default: // root
		return InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{
			{
				{Text: "🎵 Audio", CallbackData: "pf:nav:audio", Style: "primary"},
				{Text: "🎬 Video", CallbackData: "pf:nav:video", Style: "primary"},
			},
			{
				{Text: "🎤 Lyrics", CallbackData: "pf:nav:lyrics", Style: "primary"},
				{Text: "🖼 Artwork", CallbackData: "pf:nav:artwork", Style: "primary"},
			},
			{
				{Text: "🎼 Discography", CallbackData: "pf:nav:discography", Style: "primary"},
				{Text: "⚙︎ General", CallbackData: "pf:nav:general", Style: "primary"},
			},
			{
				{Text: "↺ Reset", CallbackData: "pf:reset", Style: "danger"},
				{Text: "✓ Done", CallbackData: "pf:done", Style: "success"},
			},
		}}
	}
}

// choiceRows lays out a field's choices as tappable buttons (max 3 per row), the
// active value marked with a leading symDone.
func choiceRows(field string, choices []pfChoice, current string) [][]InlineKeyboardButton {
	return choiceRowsPerRow(field, choices, current, 3)
}

func choiceRowsPerRow(field string, choices []pfChoice, current string, perRow int) [][]InlineKeyboardButton {
	var rows [][]InlineKeyboardButton
	var row []InlineKeyboardButton
	for _, c := range choices {
		label := c.label
		style := ""
		if c.value == current {
			label = symDone + " " + label
			style = "success"
		}
		row = append(row, InlineKeyboardButton{
			Text:         label,
			CallbackData: "pf:set:" + field + ":" + c.value,
			Style:        style,
		})
		if len(row) == perRow {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// toggleRow renders a tri-state boolean as a single button showing its state.
func toggleRow(field, label string, v *bool) [][]InlineKeyboardButton {
	state := "Default"
	style := ""
	if v != nil {
		if *v {
			state = "On"
			style = "success"
		} else {
			state = "Off"
			style = "danger"
		}
	}
	return [][]InlineKeyboardButton{{
		{Text: fmt.Sprintf("%s: %s", label, state), CallbackData: "pf:toggle:" + field, Style: style},
	}}
}

func autoStopToggleRow(v *bool) [][]InlineKeyboardButton {
	state := autoStopLabel(v)
	style := "danger"
	if v != nil && *v {
		style = "success"
	}
	return [][]InlineKeyboardButton{{
		{Text: "Auto-stop when idle: " + state, CallbackData: "pf:toggle:auto_stop_codespace", Style: style},
	}}
}

func labelRow(text string) [][]InlineKeyboardButton {
	return [][]InlineKeyboardButton{{
		{Text: "── " + text + " ──", CallbackData: "pf:nop", Style: "primary"},
	}}
}

func backRow() [][]InlineKeyboardButton {
	return [][]InlineKeyboardButton{{
		{Text: "‹ Back", CallbackData: "pf:nav:root"},
	}}
}

func concatRows(groups ...[][]InlineKeyboardButton) [][]InlineKeyboardButton {
	var out [][]InlineKeyboardButton
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}
