package main

import (
	"context"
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
)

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

func (b *TelegramBot) notifyCodespaceStatus(chatID int64, text string) {
	if chatID != 0 {
		_ = b.sendMessage(chatID, text, nil)
		return
	}
	for _, adminID := range Config.TelegramAdminIDs {
		if adminID != 0 {
			_ = b.sendMessage(adminID, text, nil)
		}
	}
}

func (b *TelegramBot) cancelAutoStopTimer() {
	b.autoStopMu.Lock()
	b.autoStopGen++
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
	if b.autoStopTimer != nil {
		b.autoStopTimer.Stop()
	}
	b.autoStopTimer = time.AfterFunc(codespaceAutoStopGrace, func() {
		b.executeAutoStopIfIdle(gen, lastChatID)
	})
	b.autoStopMu.Unlock()
	b.queueMu.Unlock()

	b.notifyCodespaceStatus(lastChatID, fmt.Sprintf("⏳ All tasks finished — Codespace %s will shut down in %s. Toggle Auto-stop Off in /settings or start a new task to cancel.", name, codespaceGraceLabel()))
}

func (b *TelegramBot) rearmAutoStopCheck(expectedGen uint64, lastChatID int64, delay time.Duration) {
	b.autoStopMu.Lock()
	defer b.autoStopMu.Unlock()
	if b.autoStopGen != expectedGen {
		return
	}
	b.autoStopTimer = time.AfterFunc(delay, func() {
		b.executeAutoStopIfIdle(expectedGen, lastChatID)
	})
}

func (b *TelegramBot) executeAutoStopIfIdle(gen uint64, lastChatID int64) {
	b.autoStopMu.Lock()
	if b.autoStopGen != gen {
		b.autoStopMu.Unlock()
		return
	}
	b.autoStopTimer = nil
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
	if anyInUse() {
		b.rearmAutoStopCheck(gen, lastChatID, codespaceAutoStopRecheck)
		return
	}

	name := codespaceName()
	token := ghStopToken()
	if name == "" || token == "" {
		b.notifyCodespaceStatus(lastChatID, "⚠️ Auto-stop Codespace skipped: GH_STOP_TOKEN or CODESPACE_NAME is missing.")
		return
	}

	// Reset to Off before stopping (one-shot) so the next boot stays awake until
	// auto-stop is explicitly turned on again.
	b.setPrefs(func(p *UserPrefs) {
		off := false
		p.AutoStopCodespace = &off
	})

	b.notifyCodespaceStatus(lastChatID, fmt.Sprintf("🛑 Queue is idle — shutting down Codespace %s now. Auto-stop has been reset to Off for the next boot.", name))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := stopCodespace(ctx, b.apiClient, name, token); err != nil {
		msg := b.sanitizeTelegramText(err.Error())
		fmt.Printf("Codespace auto-stop failed for %s: %s\n", name, msg)
		b.notifyCodespaceStatus(lastChatID, fmt.Sprintf("⚠️ Failed to stop Codespace %s: %s\nVerify that GH_STOP_TOKEN has the codespace scope.", name, msg))
		return
	}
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
	if msg == "" {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
}
