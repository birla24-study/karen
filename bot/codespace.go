package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// codespaceAutoStopGrace is how long the queue must stay idle after the last
	// task finishes before stopping the Codespace.
	codespaceAutoStopGrace = 2 * time.Minute
	// codespaceAutoStopRecheck is the retry interval while detached uploads still
	// hold downloaded files via anyInUse().
	codespaceAutoStopRecheck = 30 * time.Second
	// codespaceAutoStopMaxAttempts caps API attempts for transient /stop errors.
	codespaceAutoStopMaxAttempts = 3
	// codespaceAutoStopRetryDelay is the wait between retryable /stop failures.
	codespaceAutoStopRetryDelay = 30 * time.Second
)

type codespaceStopErr struct {
	status int
	msg    string
}

func (e *codespaceStopErr) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("HTTP %d", e.status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.status, e.msg)
}

func isRetryableStopErr(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *codespaceStopErr
	if errors.As(err, &httpErr) {
		switch httpErr.status {
		case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
			return true
		default:
			return httpErr.status >= 500
		}
	}
	return true
}

func codespaceCancelMarkup() *InlineKeyboardMarkup {
	return &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{{
		{Text: "❌ Cancel shutdown", CallbackData: "cs:cancel", Style: "danger"},
	}}}
}

func codespaceName() string {
	if v := strings.TrimSpace(Config.CodespaceName); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("CODESPACE_NAME"))
}

func ghStopToken() string {
	if v := strings.TrimSpace(Config.GHStopToken); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("GH_STOP_TOKEN"))
}

func codespaceGraceLabel() string {
	return fmt.Sprintf("%d min", int(codespaceAutoStopGrace.Minutes()))
}

func (b *TelegramBot) isAutoStopEnabled() bool {
	prefs := b.getGlobalPrefs()
	return prefs.AutoStopCodespace != nil && *prefs.AutoStopCodespace
}

func (b *TelegramBot) setAutoStop(enabled bool) {
	b.setPrefs(func(p *UserPrefs) {
		v := enabled
		p.AutoStopCodespace = &v
	})
	if !enabled {
		b.cancelAutoStopTimer()
	}
}

func (b *TelegramBot) notifyCodespaceStatus(chatID int64, text string) {
	b.notifyCodespaceStatusMarkup(chatID, text, nil)
}

func (b *TelegramBot) notifyCodespaceStatusMarkup(chatID int64, text string, markup *InlineKeyboardMarkup) {
	if chatID != 0 {
		_ = b.sendMessage(chatID, text, markup)
		return
	}
	for _, adminID := range Config.TelegramAdminIDs {
		if adminID != 0 {
			_ = b.sendMessage(adminID, text, markup)
		}
	}
}

func (b *TelegramBot) handleCodespaceCallback(cb *CallbackQuery, action string) string {
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID
	switch action {
	case "cancel":
		b.setAutoStop(false)
		_ = b.editMessageText(chatID, messageID, "✅ Auto-stop cancelled — Codespace will stay awake.", nil)
	}
	return ""
}

func (b *TelegramBot) cancelAutoStopTimer() {
	b.autoStopMu.Lock()
	b.autoStopGen++
	b.autoStopWaitNotified = false
	if b.autoStopTimer != nil {
		b.autoStopTimer.Stop()
		b.autoStopTimer = nil
	}
	b.autoStopMu.Unlock()
}

// scheduleAutoStopCheck arms a delayed shutdown check once the worker finishes
// the last queued task. Lock order is always queueMu -> autoStopMu.
func (b *TelegramBot) scheduleAutoStopCheck(lastChatID int64) {
	if !b.isAutoStopEnabled() {
		b.cancelAutoStopTimer()
		return
	}

	name := codespaceName()
	configured := name != "" && ghStopToken() != ""

	b.queueMu.Lock()
	idle := !b.inProgress && len(b.queuedReqs) == 0
	if !idle {
		b.queueMu.Unlock()
		return
	}
	if !configured {
		b.queueMu.Unlock()
		b.cancelAutoStopTimer()
		b.notifyCodespaceStatus(lastChatID, "⚠️ Auto-stop Codespace is On, but GH_STOP_TOKEN or CODESPACE_NAME is missing. Skipping shutdown.")
		return
	}

	b.autoStopMu.Lock()
	b.autoStopGen++
	gen := b.autoStopGen
	b.autoStopWaitNotified = false
	if b.autoStopTimer != nil {
		b.autoStopTimer.Stop()
	}
	b.autoStopTimer = time.AfterFunc(codespaceAutoStopGrace, func() {
		b.executeAutoStopIfIdle(gen, lastChatID, 0)
	})
	b.autoStopMu.Unlock()
	b.queueMu.Unlock()

	b.notifyCodespaceStatusMarkup(lastChatID, fmt.Sprintf("⏳ All tasks finished — Codespace %s will shut down in %s. Tap Cancel below or start a new task to keep it awake.", name, codespaceGraceLabel()), codespaceCancelMarkup())
}

func (b *TelegramBot) rearmAutoStopCheck(expectedGen uint64, lastChatID int64, delay time.Duration, attempt int) {
	b.autoStopMu.Lock()
	defer b.autoStopMu.Unlock()
	if b.autoStopGen != expectedGen {
		return
	}
	b.autoStopTimer = time.AfterFunc(delay, func() {
		b.executeAutoStopIfIdle(expectedGen, lastChatID, attempt)
	})
}

func (b *TelegramBot) executeAutoStopIfIdle(gen uint64, lastChatID int64, attempt int) {
	b.autoStopMu.Lock()
	if b.autoStopGen != gen {
		b.autoStopMu.Unlock()
		return
	}
	b.autoStopTimer = nil
	waitNotified := b.autoStopWaitNotified
	b.autoStopMu.Unlock()

	if !b.isAutoStopEnabled() {
		return
	}

	b.queueMu.Lock()
	busy := b.inProgress || len(b.queuedReqs) > 0
	b.queueMu.Unlock()
	if busy {
		return
	}

	name := codespaceName()
	token := ghStopToken()
	if name == "" || token == "" {
		b.setAutoStop(false)
		b.notifyCodespaceStatus(lastChatID, "⚠️ Auto-stop Codespace skipped: GH_STOP_TOKEN or CODESPACE_NAME is missing. Auto-stop reset to Off.")
		return
	}

	if anyInUse() {
		if !waitNotified {
			b.autoStopMu.Lock()
			if b.autoStopGen == gen {
				b.autoStopWaitNotified = true
			}
			b.autoStopMu.Unlock()
			fmt.Printf("Codespace auto-stop for %s waiting: active upload/files still in use, rechecking every %s.\n", name, codespaceAutoStopRecheck)
			b.notifyCodespaceStatusMarkup(lastChatID, fmt.Sprintf("⏳ Waiting for active uploads/files to finish before shutting down Codespace %s (rechecking every %ds).", name, int(codespaceAutoStopRecheck.Seconds())), codespaceCancelMarkup())
		}
		b.rearmAutoStopCheck(gen, lastChatID, codespaceAutoStopRecheck, 0)
		return
	}

	if attempt == 0 {
		b.notifyCodespaceStatus(lastChatID, fmt.Sprintf("🛑 Queue is idle — shutting down Codespace %s now. Auto-stop will reset to Off for the next boot.", name))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := stopCodespace(ctx, b.apiClient, name, token); err != nil {
		msg := b.sanitizeTelegramText(err.Error())
		if isRetryableStopErr(err) && attempt+1 < codespaceAutoStopMaxAttempts {
			b.autoStopMu.Lock()
			stillActive := b.autoStopGen == gen
			b.autoStopMu.Unlock()
			if stillActive && b.isAutoStopEnabled() {
				fmt.Printf("Codespace auto-stop failed for %s (attempt %d/%d): %s — retrying in %s\n", name, attempt+1, codespaceAutoStopMaxAttempts, msg, codespaceAutoStopRetryDelay)
				b.notifyCodespaceStatusMarkup(lastChatID, fmt.Sprintf("⚠️ Failed to stop Codespace %s (%s). Retrying in %ds (attempt %d/%d)...", name, msg, int(codespaceAutoStopRetryDelay.Seconds()), attempt+1, codespaceAutoStopMaxAttempts), codespaceCancelMarkup())
				b.rearmAutoStopCheck(gen, lastChatID, codespaceAutoStopRetryDelay, attempt+1)
				return
			}
		}
		b.setAutoStop(false)
		fmt.Printf("Codespace auto-stop failed for %s: %s\n", name, msg)
		b.notifyCodespaceStatus(lastChatID, fmt.Sprintf("⚠️ Failed to stop Codespace %s: %s\nAuto-stop has been reset to Off. Verify that GH_STOP_TOKEN has codespaces_lifecycle_admin (write).", name, msg))
		return
	}
	// Reset to Off only after GitHub accepts /stop so transient failures don't
	// silently disarm auto-stop.
	b.setAutoStop(false)
	fmt.Printf("Codespace auto-stop requested for %s.\n", name)
}

func stopCodespace(ctx context.Context, client *http.Client, name, token string) error {
	endpoint := fmt.Sprintf("https://api.github.com/user/codespaces/%s/stop", url.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), token, "<redacted>"))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(strings.ReplaceAll(string(body), token, "<redacted>"))
	return &codespaceStopErr{status: resp.StatusCode, msg: msg}
}
