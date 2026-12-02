package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	defaultDraftKeepaliveInterval = 15 * time.Second
	completedToolsTTL             = 30 * time.Second
	groupProgressEditInterval     = 3 * time.Second
)

// richDraftSender abstracts Bot API 10.5 SendRichMessageDraft for testability.
// *tgbot.Bot satisfies this interface.
type richDraftSender interface {
	SendRichMessageDraft(ctx context.Context, params *tgbot.SendRichMessageDraftParams) (bool, error)
}

var _ richDraftSender = (*tgbot.Bot)(nil)

type draftKey struct {
	chatID   int64
	threadID int
}

type richDraftHandle struct {
	chatID   int64
	threadID int
	draftID  int
}

type richDraftState struct {
	draftID         int
	startedAt       time.Time
	items           []core.ProgressCardEntry
	lastContent     string
	lastDraft       models.InputRichMessage
	cancelKeepalive context.CancelFunc
	keepaliveDone   chan struct{}
}

type completedToolsEntry struct {
	items    []core.ProgressCardEntry
	elapsed  time.Duration
	storedAt time.Time
}

func (r *richPlatform) allocateDraftID() int {
	for {
		n := r.nextDraftID.Add(1)
		id := int(n & 0x7fffffff)
		if id > 0 {
			return id
		}
	}
}

func (r *richPlatform) draftKeepalivePeriod() time.Duration {
	if r != nil && r.keepaliveInterval > 0 {
		return r.keepaliveInterval
	}
	return defaultDraftKeepaliveInterval
}

func (r *richPlatform) startOrUpdateDraft(ctx context.Context, rc replyContext, content string) (*richDraftHandle, error) {
	bot, err := r.connectedBot("rich draft")
	if err != nil {
		return nil, err
	}
	sender, ok := bot.(richDraftSender)
	if !ok {
		return nil, fmt.Errorf("telegram-rich: client lacks SendRichMessageDraft")
	}

	key := draftKey{chatID: rc.chatID, threadID: rc.threadID}
	payload, isPayload := core.ParseProgressCardPayload(content)

	r.draftMu.Lock()
	if r.activeDrafts == nil {
		r.activeDrafts = make(map[draftKey]*richDraftState)
	}
	state, exists := r.activeDrafts[key]
	if !exists {
		draftID := r.allocateDraftID()
		state = &richDraftState{
			draftID:   draftID,
			startedAt: time.Now(),
		}
		r.activeDrafts[key] = state
	}
	created := !exists
	if isPayload {
		state.items = mergeDraftItems(state.items, payloadItems(payload))
	}
	elapsed := time.Since(state.startedAt)
	priorItems := append([]core.ProgressCardEntry(nil), state.items...)
	draftMsg := r.buildRichDraftMessage(content, priorItems, elapsed)
	draftID := state.draftID
	state.lastContent = content
	state.lastDraft = draftMsg
	r.draftMu.Unlock()

	_, sendErr := sender.SendRichMessageDraft(ctx, &tgbot.SendRichMessageDraftParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		DraftID:         draftID,
		RichMessage:     draftMsg,
		CanStop:         true,
	})
	if sendErr != nil {
		// Roll back tentative state if this call created it without blocking on
		// an unstarted keepalive goroutine.
		if created {
			r.draftMu.Lock()
			if cur, ok := r.activeDrafts[key]; ok && cur == state {
				delete(r.activeDrafts, key)
			}
			r.draftMu.Unlock()
		}
		return nil, sendErr
	}

	r.draftMu.Lock()
	if cur, ok := r.activeDrafts[key]; ok && cur == state && cur.cancelKeepalive == nil {
		keepaliveCtx, keepaliveCancel := context.WithCancel(context.Background())
		keepaliveDone := make(chan struct{})
		cur.cancelKeepalive = keepaliveCancel
		cur.keepaliveDone = keepaliveDone
		r.draftMu.Unlock()
		go r.runDraftKeepalive(keepaliveCtx, keepaliveDone, key, draftID, sender)
	} else {
		r.draftMu.Unlock()
	}

	return &richDraftHandle{
		chatID:   rc.chatID,
		threadID: rc.threadID,
		draftID:  draftID,
	}, nil
}

func (r *richPlatform) updateDraft(ctx context.Context, h *richDraftHandle, content string) error {
	bot, err := r.connectedBot("rich draft update")
	if err != nil {
		return err
	}
	sender, ok := bot.(richDraftSender)
	if !ok {
		return fmt.Errorf("telegram-rich: client lacks SendRichMessageDraft")
	}

	key := draftKey{chatID: h.chatID, threadID: h.threadID}
	payload, isPayload := core.ParseProgressCardPayload(content)

	// Terminal card progress (completed/failed): stop keepalive and stash tools
	// for the upcoming final Send/Reply without sending a new active draft.
	if isPayload && payload.State != core.ProgressCardStateRunning {
		r.draftMu.Lock()
		if state, ok := r.activeDrafts[key]; ok && state.draftID == h.draftID {
			state.items = mergeDraftItems(state.items, payloadItems(payload))
		}
		r.draftMu.Unlock()
		r.cancelDraft(key, true)
		return nil
	}

	r.draftMu.Lock()
	state, ok := r.activeDrafts[key]
	if !ok || state.draftID != h.draftID {
		r.draftMu.Unlock()
		// Re-open if draft was cleared prematurely.
		_, err := r.startOrUpdateDraft(ctx, replyContext{chatID: h.chatID, threadID: h.threadID}, content)
		return err
	}
	if isPayload {
		state.items = mergeDraftItems(state.items, payloadItems(payload))
	}
	elapsed := time.Since(state.startedAt)
	priorItems := append([]core.ProgressCardEntry(nil), state.items...)
	draftMsg := r.buildRichDraftMessage(content, priorItems, elapsed)
	state.lastContent = content
	state.lastDraft = draftMsg
	draftID := state.draftID
	r.draftMu.Unlock()

	_, err = sender.SendRichMessageDraft(ctx, &tgbot.SendRichMessageDraftParams{
		ChatID:          h.chatID,
		MessageThreadID: h.threadID,
		DraftID:         draftID,
		RichMessage:     draftMsg,
		CanStop:         true,
	})
	if err != nil {
		if strings.Contains(err.Error(), "not modified") {
			return nil
		}
		r.cancelDraft(key, true)
		return err
	}
	return nil
}

func (r *richPlatform) runDraftKeepalive(ctx context.Context, done chan struct{}, key draftKey, draftID int, sender richDraftSender) {
	defer close(done)
	ticker := time.NewTicker(r.draftKeepalivePeriod())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.draftMu.Lock()
			state, ok := r.activeDrafts[key]
			if !ok || state.draftID != draftID {
				r.draftMu.Unlock()
				return
			}
			elapsed := time.Since(state.startedAt)
			priorItems := append([]core.ProgressCardEntry(nil), state.items...)
			content := state.lastContent
			draftMsg := r.buildRichDraftMessage(content, priorItems, elapsed)
			state.lastDraft = draftMsg
			r.draftMu.Unlock()

			reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := sender.SendRichMessageDraft(reqCtx, &tgbot.SendRichMessageDraftParams{
				ChatID:          key.chatID,
				MessageThreadID: key.threadID,
				DraftID:         draftID,
				RichMessage:     draftMsg,
				CanStop:         true,
			})
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Debug("telegram-rich: draft keepalive failed", "chat", key.chatID, "draft_id", draftID, "error", err)
			}
		}
	}
}

// cancelDraft stops and removes the active draft for key. If stashTools is true
// and the draft collected tool/progress items, they are cached briefly (30s TTL)
// for the upcoming final Send/Reply.
func (r *richPlatform) cancelDraft(key draftKey, stashTools bool) ([]core.ProgressCardEntry, time.Duration) {
	r.draftMu.Lock()
	state, ok := r.activeDrafts[key]
	if !ok {
		r.draftMu.Unlock()
		return nil, 0
	}
	delete(r.activeDrafts, key)
	items := append([]core.ProgressCardEntry(nil), state.items...)
	elapsed := time.Since(state.startedAt)
	cancel := state.cancelKeepalive
	done := state.keepaliveDone
	if stashTools && len(items) > 0 {
		if r.completedTools == nil {
			r.completedTools = make(map[draftKey]completedToolsEntry)
		}
		r.completedTools[key] = completedToolsEntry{
			items:    items,
			elapsed:  elapsed,
			storedAt: time.Now(),
		}
	}
	r.draftMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	return items, elapsed
}

func (r *richPlatform) cancelDraftByStop(chatID int64, threadID int, draftID int) {
	key := draftKey{chatID: chatID, threadID: threadID}
	r.draftMu.Lock()
	state, ok := r.activeDrafts[key]
	if !ok || (draftID != 0 && state.draftID != draftID) {
		r.draftMu.Unlock()
		return
	}
	r.draftMu.Unlock()
	r.cancelDraft(key, false)
}

func (r *richPlatform) stopAllDrafts() {
	r.draftMu.Lock()
	keys := make([]draftKey, 0, len(r.activeDrafts))
	for k := range r.activeDrafts {
		keys = append(keys, k)
	}
	r.draftMu.Unlock()

	for _, k := range keys {
		r.cancelDraft(k, false)
	}
}

// consumeDraftTools stops any active draft for (chatID, threadID) and returns
// either its collected items or any recently stashed items from completedTools.
func (r *richPlatform) consumeDraftTools(chatID int64, threadID int) ([]core.ProgressCardEntry, time.Duration) {
	key := draftKey{chatID: chatID, threadID: threadID}
	items, elapsed := r.cancelDraft(key, false)
	if len(items) > 0 {
		r.draftMu.Lock()
		delete(r.completedTools, key)
		r.draftMu.Unlock()
		return items, elapsed
	}

	r.draftMu.Lock()
	defer r.draftMu.Unlock()
	now := time.Now()
	for k, v := range r.completedTools {
		if now.Sub(v.storedAt) > completedToolsTTL {
			delete(r.completedTools, k)
		}
	}
	entry, ok := r.completedTools[key]
	if !ok {
		return nil, 0
	}
	delete(r.completedTools, key)
	return entry.items, entry.elapsed
}

func (r *richPlatform) shouldThrottleGroupProgress(chatID int64, threadID int, payload *core.ProgressCardPayload) bool {
	if chatID >= 0 || payload == nil || payload.State != core.ProgressCardStateRunning {
		return false
	}
	if r == nil || !r.draftStream {
		return false
	}
	key := draftKey{chatID: chatID, threadID: threadID}
	r.draftMu.Lock()
	defer r.draftMu.Unlock()
	if r.groupLastEdit == nil {
		r.groupLastEdit = make(map[draftKey]time.Time)
	}
	last := r.groupLastEdit[key]
	now := time.Now()
	if !last.IsZero() && now.Sub(last) < groupProgressEditInterval {
		return true
	}
	r.groupLastEdit[key] = now
	return false
}

func (r *richPlatform) markGroupProgressSent(chatID int64, threadID int) {
	if chatID >= 0 {
		return
	}
	key := draftKey{chatID: chatID, threadID: threadID}
	r.draftMu.Lock()
	if r.groupLastEdit == nil {
		r.groupLastEdit = make(map[draftKey]time.Time)
	}
	r.groupLastEdit[key] = time.Now()
	r.draftMu.Unlock()
}

func (r *richPlatform) buildRichDraftMessage(content string, priorItems []core.ProgressCardEntry, elapsed time.Duration) models.InputRichMessage {
	if payload, ok := core.ParseProgressCardPayload(content); ok {
		items := payloadItems(payload)
		if len(items) == 0 {
			items = priorItems
		}
		if len(items) == 0 {
			return models.InputRichMessage{
				Blocks: []models.InputRichBlock{{
					Type: models.RichBlockTypeThinking,
					InputRichBlockThinking: &models.InputRichBlockThinking{
						Type: models.RichBlockTypeThinking,
						Text: models.RichText{PlainText: formatThinkingTimer("💭 Думаю…", elapsed)},
					},
				}},
			}
		}

		if payload.State != core.ProgressCardStateRunning {
			return models.InputRichMessage{
				Blocks: []models.InputRichBlock{buildDetailsBlock(items, elapsed)},
			}
		}

		last := items[len(items)-1]
		var earlier []core.ProgressCardEntry
		var activeText string
		if last.Kind == core.ProgressEntryThinking || last.Kind == core.ProgressEntryToolUse {
			earlier = items[:len(items)-1]
			activeText = formatThinkingTimer(formatDraftStepLine(last), elapsed)
		} else {
			earlier = items
			activeText = formatThinkingTimer("💭 Обрабатываю…", elapsed)
		}

		blocks := make([]models.InputRichBlock, 0, 2)
		if len(earlier) > 0 {
			blocks = append(blocks, buildDetailsBlock(earlier, elapsed))
		}
		blocks = append(blocks, models.InputRichBlock{
			Type: models.RichBlockTypeThinking,
			InputRichBlockThinking: &models.InputRichBlockThinking{
				Type: models.RichBlockTypeThinking,
				Text: models.RichText{PlainText: activeText},
			},
		})
		return models.InputRichMessage{Blocks: blocks}
	}

	md := r.richEditMarkdown(content)
	if r != nil && r.toolDetails && !r.noDetails && len(priorItems) > 0 {
		if details := formatCompletedToolsDetails(priorItems, elapsed); details != "" {
			md = details + "\n\n" + md
		}
	}
	return models.InputRichMessage{Markdown: md}
}

func buildDetailsBlock(items []core.ProgressCardEntry, elapsed time.Duration) models.InputRichBlock {
	nested := make([]models.InputRichBlock, 0, len(items))
	for _, it := range items {
		nested = append(nested, models.InputRichBlock{
			Type: models.RichBlockTypeParagraph,
			InputRichBlockParagraph: &models.InputRichBlockParagraph{
				Type: models.RichBlockTypeParagraph,
				Text: models.RichText{PlainText: formatDraftStepLine(it)},
			},
		})
	}
	return models.InputRichBlock{
		Type: models.RichBlockTypeDetails,
		InputRichBlockDetails: &models.InputRichBlockDetails{
			Type:    models.RichBlockTypeDetails,
			Summary: models.RichText{PlainText: formatDetailsSummary(items, elapsed)},
			Blocks:  nested,
			IsOpen:  false,
		},
	}
}

func payloadItems(payload *core.ProgressCardPayload) []core.ProgressCardEntry {
	if payload == nil {
		return nil
	}
	if len(payload.Items) > 0 {
		return payload.Items
	}
	out := make([]core.ProgressCardEntry, 0, len(payload.Entries))
	for _, entry := range payload.Entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		out = append(out, core.ProgressCardEntry{
			Kind: core.ProgressEntryInfo,
			Text: entry,
		})
	}
	return out
}

func mergeDraftItems(existing, incoming []core.ProgressCardEntry) []core.ProgressCardEntry {
	if len(incoming) == 0 {
		return existing
	}
	// ProgressCardPayload carries the full sliding window of items so far.
	// If incoming is at least as long or replaces truncated tail, prefer incoming
	// while retaining prefix if existing had more items before truncation.
	if len(incoming) >= len(existing) {
		return append([]core.ProgressCardEntry(nil), incoming...)
	}
	return append([]core.ProgressCardEntry(nil), incoming...)
}

func toolStepEmoji(item core.ProgressCardEntry) string {
	switch item.Kind {
	case core.ProgressEntryThinking:
		return "💭"
	case core.ProgressEntryError:
		return "❌"
	case core.ProgressEntryToolResult:
		return "🧾"
	case core.ProgressEntryToolUse:
		name := strings.ToLower(strings.TrimSpace(item.Tool))
		switch {
		case name == "bash" || name == "shell" || name == "exec" || name == "terminal" ||
			name == "run_command" || name == "run_shell_command" || name == "run_terminal_command":
			return "⚡"
		case name == "read" || name == "read_file" || name == "view" || name == "view_file":
			return "📖"
		case name == "edit" || name == "edit_file" || name == "write" || name == "write_file" ||
			name == "multiedit" || name == "search_replace" || name == "apply_patch" ||
			name == "patch" || name == "notebookedit":
			return "✏️"
		case name == "grep" || name == "glob" || name == "search" || name == "find" ||
			name == "list_dir" || name == "search_files" || name == "websearch" ||
			name == "webfetch" || name == "web_search" || name == "web_fetch" ||
			name == "web_extract" || name == "open_page" || name == "x_search" ||
			name == "x_user_search" || name == "x_thread_fetch":
			return "🔍"
		case name == "agent" || name == "subagent" || name == "task" ||
			name == "delegate_task" || name == "invoke_subagent":
			return "🤖"
		case strings.HasPrefix(name, "mcp__"):
			return "🔌"
		default:
			return "🔧"
		}
	default:
		return "•"
	}
}

func toolDisplayName(tool string) string {
	name := strings.TrimSpace(tool)
	if name == "" {
		return "tool"
	}
	lower := strings.ToLower(name)
	if lower == "task" || lower == "agent" || lower == "delegate_task" {
		return "subagent"
	}
	if strings.HasPrefix(lower, "mcp__") {
		parts := strings.SplitN(strings.TrimPrefix(lower, "mcp__"), "__", 2)
		if len(parts) == 2 && parts[1] != "" {
			return parts[0] + ":" + parts[1]
		}
		return parts[0]
	}
	return name
}

func compactOneLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes > 0 {
		return truncateRunes(s, maxRunes)
	}
	return s
}

func formatDraftStepLine(item core.ProgressCardEntry) string {
	emoji := toolStepEmoji(item)
	summary := compactOneLine(item.Text, 120)
	switch item.Kind {
	case core.ProgressEntryToolUse:
		name := toolDisplayName(item.Tool)
		if summary == "" {
			return emoji + " " + name
		}
		return fmt.Sprintf("%s %s: %s", emoji, name, summary)
	case core.ProgressEntryThinking:
		if summary == "" {
			return "💭 Думаю…"
		}
		return "💭 " + summary
	case core.ProgressEntryToolResult:
		name := toolDisplayName(item.Tool)
		if summary == "" {
			return "🧾 " + name
		}
		return fmt.Sprintf("🧾 %s: %s", name, summary)
	case core.ProgressEntryError:
		return "❌ " + summary
	default:
		return emoji + " " + summary
	}
}

func formatThinkingTimer(line string, elapsed time.Duration) string {
	sec := int(elapsed.Seconds())
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%s · %ds", line, sec)
}

func formatRussianStepCount(n int) string {
	mod10 := n % 10
	mod100 := n % 100
	switch {
	case mod10 == 1 && mod100 != 11:
		return fmt.Sprintf("%d шаг", n)
	case mod10 >= 2 && mod10 <= 4 && (mod100 < 10 || mod100 >= 20):
		return fmt.Sprintf("%d шага", n)
	default:
		return fmt.Sprintf("%d шагов", n)
	}
}

func collectToolNames(items []core.ProgressCardEntry) string {
	var names []string
	seen := make(map[string]bool)
	for _, it := range items {
		if it.Kind != core.ProgressEntryToolUse {
			continue
		}
		name := toolDisplayName(it.Tool)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + ", …"
	}
	return strings.Join(names, ", ")
}

func formatDetailsSummary(items []core.ProgressCardEntry, elapsed time.Duration) string {
	toolCount := 0
	for _, it := range items {
		if it.Kind == core.ProgressEntryToolUse {
			toolCount++
		}
	}
	count := toolCount
	if count == 0 {
		count = len(items)
	}
	summary := "🔧 " + formatRussianStepCount(count)
	if names := collectToolNames(items); names != "" {
		summary += " (" + names + ")"
	}
	if elapsed >= 0 {
		summary += fmt.Sprintf(" · %ds", int(elapsed.Seconds()))
	}
	return summary
}

func formatCompletedToolsDetails(items []core.ProgressCardEntry, elapsed time.Duration) string {
	var toolLines []string
	var toolOnly []core.ProgressCardEntry
	for _, it := range items {
		if it.Kind != core.ProgressEntryToolUse {
			continue
		}
		toolOnly = append(toolOnly, it)
		emoji := toolStepEmoji(it)
		name := strings.ReplaceAll(strings.ToLower(toolDisplayName(it.Tool)), "*", "∗")
		arg := strings.ReplaceAll(compactOneLine(it.Text, 140), "*", "∗")
		if arg == "" {
			toolLines = append(toolLines, fmt.Sprintf("%s **%s**", emoji, name))
		} else {
			toolLines = append(toolLines, fmt.Sprintf("%s **%s** *%s*", emoji, name, arg))
		}
	}
	if len(toolOnly) == 0 {
		return ""
	}
	summary := formatDetailsSummary(toolOnly, elapsed)
	return "<details>\n<summary>" + summary + "</summary>\n\n" + strings.Join(toolLines, "\n") + "\n\n</details>"
}

// renderProgressCardRichMarkdown renders a structured ProgressCardPayload into
// clean compact Rich Markdown for group chats and ephemeral progress (never raw
// JSON and never <tg-thinking>).
func renderProgressCardRichMarkdown(payload *core.ProgressCardPayload) string {
	if payload == nil {
		return ""
	}
	en := strings.HasPrefix(strings.ToLower(strings.TrimSpace(payload.Lang)), "en")
	var header string
	switch payload.State {
	case core.ProgressCardStateCompleted:
		if en {
			header = "✅ **Done**"
		} else {
			header = "✅ **Готово**"
		}
	case core.ProgressCardStateFailed:
		if en {
			header = "❌ **Failed**"
		} else {
			header = "❌ **Ошибка**"
		}
	default:
		if en {
			header = "⏳ **Working…**"
		} else {
			header = "⏳ **Выполняю…**"
		}
	}

	var b strings.Builder
	b.WriteString(header)
	if payload.Truncated {
		if en {
			b.WriteString("\n_Showing latest updates only._")
		} else {
			b.WriteString("\n_Показаны последние шаги._")
		}
	}
	for _, it := range payloadItems(payload) {
		b.WriteString("\n")
		switch it.Kind {
		case core.ProgressEntryToolUse:
			name := strings.ReplaceAll(strings.ToLower(toolDisplayName(it.Tool)), "*", "∗")
			arg := strings.ReplaceAll(compactOneLine(it.Text, 120), "*", "∗")
			b.WriteString(toolStepEmoji(it))
			b.WriteString(" **")
			b.WriteString(name)
			b.WriteString("**")
			if arg != "" {
				b.WriteString(" *")
				b.WriteString(arg)
				b.WriteString("*")
			}
		case core.ProgressEntryThinking:
			b.WriteString("💭 ")
			b.WriteString(compactOneLine(it.Text, 120))
		case core.ProgressEntryToolResult:
			b.WriteString("🧾 ")
			b.WriteString(compactOneLine(it.Text, 120))
		case core.ProgressEntryError:
			b.WriteString("❌ ")
			b.WriteString(compactOneLine(it.Text, 160))
		default:
			b.WriteString("• ")
			b.WriteString(compactOneLine(it.Text, 140))
		}
	}
	return b.String()
}
