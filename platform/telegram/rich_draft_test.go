package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// stubBot105 extends stubTelegramBot with Bot API 10.1–10.5 methods for tests.
type stubBot105 struct {
	*stubTelegramBot

	mu105 sync.Mutex

	setMySettingsCalls []*tgbot.SetMySettingsParams
	setMySettingsErr   error

	sendRichCalls []*tgbot.SendRichMessageParams
	sendRichErr   error
	nextRichMsgID int

	sendDraftCalls []*tgbot.SendRichMessageDraftParams
	sendDraftErr   error

	editMsgParams []*tgbot.EditMessageTextParams
	sendMsgParams []*tgbot.SendMessageParams

	editEphemeralCalls []*tgbot.EditEphemeralMessageTextParams
	editEphemeralErr   error

	setCommandsCalls []*tgbot.SetMyCommandsParams
	setCommandsErr   error

	deleteCommandsCalls []*tgbot.DeleteMyCommandsParams
	deleteCommandsErr   error
}

func newStubBot105() *stubBot105 {
	return &stubBot105{
		stubTelegramBot: newStubTelegramBot(),
		nextRichMsgID:   100,
	}
}

func (b *stubBot105) SetMySettings(_ context.Context, params *tgbot.SetMySettingsParams) (bool, error) {
	b.mu105.Lock()
	b.setMySettingsCalls = append(b.setMySettingsCalls, params)
	err := b.setMySettingsErr
	b.mu105.Unlock()
	if err != nil {
		return false, err
	}
	return true, nil
}

func (b *stubBot105) SendRichMessage(_ context.Context, params *tgbot.SendRichMessageParams) (*models.Message, error) {
	b.mu105.Lock()
	b.sendRichCalls = append(b.sendRichCalls, params)
	b.nextRichMsgID++
	id := b.nextRichMsgID
	err := b.sendRichErr
	b.mu105.Unlock()
	if err != nil {
		return nil, err
	}
	msg := &models.Message{ID: id}
	if params.EphemeralMessageParameters != nil {
		msg.ID = 0
		msg.EphemeralMessageID = id + 5000
	}
	return msg, nil
}

func (b *stubBot105) SendRichMessageDraft(_ context.Context, params *tgbot.SendRichMessageDraftParams) (bool, error) {
	b.mu105.Lock()
	b.sendDraftCalls = append(b.sendDraftCalls, params)
	err := b.sendDraftErr
	b.mu105.Unlock()
	if err != nil {
		return false, err
	}
	return true, nil
}

func (b *stubBot105) EditMessageText(ctx context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error) {
	b.mu105.Lock()
	b.editMsgParams = append(b.editMsgParams, params)
	b.mu105.Unlock()
	return b.stubTelegramBot.EditMessageText(ctx, params)
}

func (b *stubBot105) SendMessage(ctx context.Context, params *tgbot.SendMessageParams) (*models.Message, error) {
	b.mu105.Lock()
	b.sendMsgParams = append(b.sendMsgParams, params)
	b.mu105.Unlock()
	msg, err := b.stubTelegramBot.SendMessage(ctx, params)
	if err == nil && msg != nil && params.EphemeralMessageParameters != nil {
		msg.ID = 0
		msg.EphemeralMessageID = 9001
	}
	return msg, err
}

func (b *stubBot105) EditEphemeralMessageText(_ context.Context, params *tgbot.EditEphemeralMessageTextParams) (bool, error) {
	b.mu105.Lock()
	b.editEphemeralCalls = append(b.editEphemeralCalls, params)
	err := b.editEphemeralErr
	b.mu105.Unlock()
	if err != nil {
		return false, err
	}
	return true, nil
}

func (b *stubBot105) SetMyCommands(ctx context.Context, params *tgbot.SetMyCommandsParams) (bool, error) {
	b.mu105.Lock()
	b.setCommandsCalls = append(b.setCommandsCalls, params)
	err := b.setCommandsErr
	b.mu105.Unlock()
	if err != nil {
		return false, err
	}
	return b.stubTelegramBot.SetMyCommands(ctx, params)
}

func (b *stubBot105) DeleteMyCommands(_ context.Context, params *tgbot.DeleteMyCommandsParams) (bool, error) {
	b.mu105.Lock()
	b.deleteCommandsCalls = append(b.deleteCommandsCalls, params)
	err := b.deleteCommandsErr
	b.mu105.Unlock()
	if err != nil {
		return false, err
	}
	return true, nil
}

func TestRichPlatform_OptionsAndCapabilities(t *testing.T) {
	// Plain telegram keeps normalizing "card" -> "compact"
	plain, err := New(map[string]any{"token": "t", "progress_style": "card"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := plain.(*Platform).ProgressStyle(); got != "compact" {
		t.Fatalf("plain ProgressStyle() = %q, want compact", got)
	}

	// telegram-rich preserves "card" and supports ProgressCardPayload
	rpAny, err := NewRich(map[string]any{
		"token":             "t",
		"progress_style":    "card",
		"rich_draft_stream": true,
		"rich_tool_details": true,
		"rich_no_details":   false,
		"rich_max_length":   5000,
		"topic_sidebar":     true,
		"mention_only":      true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	rp := rpAny.(*richPlatform)
	if rp.ProgressStyle() != "card" {
		t.Fatalf("rich ProgressStyle() = %q, want card", rp.ProgressStyle())
	}
	if !rp.SupportsProgressCardPayload() {
		t.Fatal("SupportsProgressCardPayload() = false, want true")
	}
	if rp.ProgressUpdateInterval() != 1*time.Second {
		t.Fatalf("ProgressUpdateInterval() = %v, want 1s", rp.ProgressUpdateInterval())
	}
	if !rp.draftStream || !rp.toolDetails || !rp.topicSidebar || !rp.mentionOnly || rp.maxLength != 5000 {
		t.Fatalf("options not preserved: %+v", rp)
	}

	rpOffAny, err := NewRich(map[string]any{"token": "t"})
	if err != nil {
		t.Fatalf("NewRich default: %v", err)
	}
	rpOff := rpOffAny.(*richPlatform)
	if rpOff.ProgressUpdateInterval() != 3*time.Second {
		t.Fatalf("default ProgressUpdateInterval() = %v, want 3s", rpOff.ProgressUpdateInterval())
	}
}

func TestRichPlatform_TopicSidebarSetMySettings(t *testing.T) {
	stub := newStubBot105()
	called := make(chan struct{}, 1)
	p := &Platform{
		token:        "test-token",
		topicSidebar: true,
		newBot: func(_ string, _ func(context.Context, *models.Update), _ *http.Client) (telegramBot, *models.User, func(context.Context), error) {
			return stub, &models.User{ID: 1, Username: "testbot"}, func(ctx context.Context) {
				called <- struct{}{}
				<-ctx.Done()
			}, nil
		},
		newBackoffTimer: immediateTimer,
	}
	if err := p.Start(func(core.Platform, *core.Message) {}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Stop() }()

	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for poll start")
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.setMySettingsCalls) != 1 {
		t.Fatalf("SetMySettings calls = %d, want 1", len(stub.setMySettingsCalls))
	}
	got := stub.setMySettingsCalls[0]
	if got.HasTopicsEnabled == nil || !*got.HasTopicsEnabled ||
		got.AllowsUsersToCreateTopics == nil || !*got.AllowsUsersToCreateTopics ||
		got.HasTopicSidebar == nil || !*got.HasTopicSidebar {
		t.Fatalf("unexpected SetMySettingsParams: %+v", got)
	}

	// Error from SetMySettings must be non-fatal.
	stubErr := newStubBot105()
	stubErr.setMySettingsErr = errors.New("api rejected")
	p2 := &Platform{
		token:           "test-token",
		topicSidebar:    true,
		newBackoffTimer: immediateTimer,
	}
	p2.applyBotSettings(context.Background(), stubErr) // must not panic or fail
}

func TestBuildRichDraftMessage_PayloadAndEmojis(t *testing.T) {
	r := &richPlatform{Platform: &Platform{}, draftStream: true, toolDetails: true}
	payload := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryThinking, Text: "analyzing problem"},
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "go test ./..."},
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "main.go"},
		{Kind: core.ProgressEntryToolUse, Tool: "Edit", Text: "rich.go"},
		{Kind: core.ProgressEntryToolUse, Tool: "Grep", Text: "SendRichMessage"},
		{Kind: core.ProgressEntryToolUse, Tool: "Agent", Text: "sub-research"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)

	msg := r.buildRichDraftMessage(payload, nil, 7*time.Second)
	if len(msg.Blocks) != 2 {
		t.Fatalf("blocks len = %d, want 2 (details + thinking)", len(msg.Blocks))
	}
	details := msg.Blocks[0]
	if details.Type != models.RichBlockTypeDetails || details.InputRichBlockDetails == nil {
		t.Fatalf("first block = %+v, want details", details)
	}
	if details.InputRichBlockDetails.IsOpen {
		t.Fatal("details block must be collapsed (IsOpen=false)")
	}
	if !strings.Contains(details.InputRichBlockDetails.Summary.PlainText, "4 шага") {
		t.Fatalf("details summary = %q, want '4 шага'", details.InputRichBlockDetails.Summary.PlainText)
	}
	if len(details.InputRichBlockDetails.Blocks) != 5 {
		t.Fatalf("nested blocks = %d, want 5", len(details.InputRichBlockDetails.Blocks))
	}
	// Check per-tool emojis inside earlier nested blocks
	var nestedTexts []string
	for _, nb := range details.InputRichBlockDetails.Blocks {
		nestedTexts = append(nestedTexts, nb.InputRichBlockParagraph.Text.PlainText)
	}
	joined := strings.Join(nestedTexts, "\n")
	for _, want := range []string{"💭", "⚡", "📖", "✏️", "🔍"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing emoji %q in nested blocks:\n%s", want, joined)
		}
	}

	thinking := msg.Blocks[1]
	if thinking.Type != models.RichBlockTypeThinking || thinking.InputRichBlockThinking == nil {
		t.Fatalf("second block = %+v, want thinking", thinking)
	}
	if !strings.Contains(thinking.InputRichBlockThinking.Text.PlainText, "🤖") ||
		!strings.Contains(thinking.InputRichBlockThinking.Text.PlainText, "7s") {
		t.Fatalf("thinking text = %q, want 🤖 and 7s", thinking.InputRichBlockThinking.Text.PlainText)
	}

	// Must marshal cleanly via encoding/json
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("json.Marshal(InputRichMessage): %v", err)
	}
	if !strings.Contains(string(raw), `"type":"details"`) || !strings.Contains(string(raw), `"type":"thinking"`) {
		t.Fatalf("unexpected marshaled JSON: %s", raw)
	}
}

func TestRichDraft_KeepaliveCleanupAndFinalToolDetails(t *testing.T) {
	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"progress_style":    "card",
		"rich_draft_stream": true,
		"rich_tool_details": true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub
	r.keepaliveInterval = 25 * time.Millisecond

	rc := replyContext{chatID: 777, threadID: 0, messageID: 10}
	ctx := context.Background()

	p1 := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "ls -la"},
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "go.mod"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)

	handle, err := r.SendPreviewStart(ctx, rc, p1)
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	dh, ok := handle.(*richDraftHandle)
	if !ok || dh.draftID <= 0 {
		t.Fatalf("expected *richDraftHandle with positive draftID, got %T (%+v)", handle, handle)
	}

	// Wait for at least 2 keepalive ticks
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		stub.mu105.Lock()
		n := len(stub.sendDraftCalls)
		stub.mu105.Unlock()
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	stub.mu105.Lock()
	if len(stub.sendDraftCalls) < 3 {
		stub.mu105.Unlock()
		t.Fatalf("expected >= 3 draft calls (initial + keepalives), got %d", len(stub.sendDraftCalls))
	}
	for i, c := range stub.sendDraftCalls {
		if c.DraftID != dh.draftID || !c.CanStop || c.ChatID != int64(777) {
			stub.mu105.Unlock()
			t.Fatalf("draft call %d unexpected: %+v", i, c)
		}
	}
	stub.mu105.Unlock()

	// DeletePreviewMessage must stop keepalive and NOT call DeleteMessage
	if err := r.DeletePreviewMessage(ctx, handle); err != nil {
		t.Fatalf("DeletePreviewMessage: %v", err)
	}
	stub.mu105.Lock()
	countAtDelete := len(stub.sendDraftCalls)
	delCalls := stub.deleteMessageCalls
	stub.mu105.Unlock()
	if delCalls != 0 {
		t.Fatalf("DeleteMessage calls = %d, want 0 for richDraftHandle", delCalls)
	}

	time.Sleep(80 * time.Millisecond)
	stub.mu105.Lock()
	countAfterWait := len(stub.sendDraftCalls)
	stub.mu105.Unlock()
	if countAfterWait != countAtDelete {
		t.Fatalf("keepalive kept firing after DeletePreviewMessage: %d -> %d", countAtDelete, countAfterWait)
	}

	// Final Send must prepend <details>...</details> and never include <tg-thinking> or InputRichBlockThinking
	if err := r.Send(ctx, rc, "Готовый ответ"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendRichCalls) != 1 {
		t.Fatalf("SendRichMessage calls = %d, want 1", len(stub.sendRichCalls))
	}
	finalRM := stub.sendRichCalls[0].RichMessage
	if len(finalRM.Blocks) != 0 {
		t.Fatalf("final SendRichMessage must not carry raw draft Blocks (or Thinking), got %+v", finalRM.Blocks)
	}
	md := finalRM.Markdown
	if !strings.HasPrefix(md, "<details>\n<summary>🔧 2 шага (Bash, Read)") {
		t.Fatalf("final markdown missing <details> header: %q", md)
	}
	if strings.Contains(md, "<details>  ") || strings.Contains(md, "</summary>  ") || strings.Contains(md, "</details>  ") {
		t.Fatalf("markdownHardBreaks corrupted <details>/<summary> tags: %q", md)
	}
	if strings.Contains(md, "<tg-thinking>") {
		t.Fatalf("final message must never contain <tg-thinking>: %q", md)
	}
	if !strings.Contains(md, "Готовый ответ") {
		t.Fatalf("final body missing: %q", md)
	}
}

func TestRichDraft_NoDetailsHidesToolDetails(t *testing.T) {
	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"progress_style":    "card",
		"rich_draft_stream": true,
		"rich_tool_details": true,
		"rich_no_details":   true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub

	rc := replyContext{chatID: 777, messageID: 1}
	p1 := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "echo hi"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)

	h, err := r.SendPreviewStart(context.Background(), rc, p1)
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	_ = r.DeletePreviewMessage(context.Background(), h)
	if err := r.Reply(context.Background(), rc, "Финал"); err != nil {
		t.Fatalf("Reply: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendRichCalls) != 1 {
		t.Fatalf("SendRichMessage calls = %d, want 1", len(stub.sendRichCalls))
	}
	if strings.Contains(stub.sendRichCalls[0].RichMessage.Markdown, "<details>") {
		t.Fatalf("rich_no_details=true must suppress <details>, got %q", stub.sendRichCalls[0].RichMessage.Markdown)
	}
}

func TestRichDraft_FallbackWhenDraftErrors(t *testing.T) {
	stub := newStubBot105()
	stub.sendDraftErr = errors.New("DRAFT_INVALID")

	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"progress_style":    "card",
		"rich_draft_stream": true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub

	rc := replyContext{chatID: 555}
	h, err := r.SendPreviewStart(context.Background(), rc, "Промежуточный текст")
	if err != nil {
		t.Fatalf("SendPreviewStart fallback failed: %v", err)
	}
	if _, ok := h.(*telegramPreviewHandle); !ok {
		t.Fatalf("expected fallback to *telegramPreviewHandle, got %T", h)
	}
	if err := r.UpdateMessage(context.Background(), h, "Обновление"); err != nil {
		t.Fatalf("UpdateMessage fallback failed: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendRichCalls) != 1 || len(stub.editMsgParams) != 1 {
		t.Fatalf("expected 1 SendRichMessage + 1 EditMessageText fallback, got sendRich=%d edit=%d",
			len(stub.sendRichCalls), len(stub.editMsgParams))
	}
}

func TestRichDraft_StoppedMessageGeneration(t *testing.T) {
	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"allow_from":        "12345",
		"allow_chats":       "12345",
		"progress_style":    "card",
		"rich_draft_stream": true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.newBot = func(_ string, _ func(context.Context, *models.Update), _ *http.Client) (telegramBot, *models.User, func(context.Context), error) {
		return stub, &models.User{ID: 1, Username: "testbot"}, func(ctx context.Context) { <-ctx.Done() }, nil
	}
	r.keepaliveInterval = 20 * time.Millisecond

	var received []*core.Message
	var recPlat core.Platform
	var recMu sync.Mutex
	if err := r.Start(func(p core.Platform, m *core.Message) {
		recMu.Lock()
		recPlat = p
		received = append(received, m)
		recMu.Unlock()
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = r.Stop() }()

	// Wait until bot is published
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := r.connectedBot("wait"); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h, err := r.SendPreviewStart(context.Background(), replyContext{chatID: 12345}, "Работаю…")
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	dh := h.(*richDraftHandle)

	// Unauthorized user's stop event must be dropped
	r.processUpdate(context.Background(), &models.Update{
		StoppedMessageGeneration: &models.MessageGenerationStopped{
			Chat:    models.Chat{ID: 99999, Type: models.ChatTypePrivate},
			DraftID: dh.draftID,
		},
	})
	recMu.Lock()
	if len(received) != 0 {
		recMu.Unlock()
		t.Fatalf("expected unauthorized stop event to be ignored")
	}
	recMu.Unlock()

	// Authorized user's stop event cancels keepalive and dispatches synthetic /stop
	r.processUpdate(context.Background(), &models.Update{
		StoppedMessageGeneration: &models.MessageGenerationStopped{
			Chat:    models.Chat{ID: 12345, Type: models.ChatTypePrivate, Username: "billy"},
			DraftID: dh.draftID,
		},
	})

	stub.mu105.Lock()
	countAfterStop := len(stub.sendDraftCalls)
	stub.mu105.Unlock()
	time.Sleep(60 * time.Millisecond)
	stub.mu105.Lock()
	countLater := len(stub.sendDraftCalls)
	stub.mu105.Unlock()
	if countLater != countAfterStop {
		t.Fatalf("keepalive did not stop on StoppedMessageGeneration: %d -> %d", countAfterStop, countLater)
	}

	recMu.Lock()
	defer recMu.Unlock()
	if len(received) != 1 {
		t.Fatalf("received %d messages, want 1", len(received))
	}
	if received[0].Content != "/stop" || received[0].SessionKey != "telegram:12345:12345" {
		t.Fatalf("unexpected synthetic /stop message: %+v", received[0])
	}
	if _, ok := recPlat.(*richPlatform); !ok {
		t.Fatalf("expected *richPlatform passed to handler, got %T", recPlat)
	}
}

func TestGroupPublicProgress_RendersProgressCardPayload(t *testing.T) {
	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"progress_style":    "card",
		"rich_draft_stream": true, // enabled, yet group chats must NOT use drafts
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub

	groupRC := replyContext{chatID: -100999}
	payload1 := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "uname -a"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)

	h, err := r.SendPreviewStart(context.Background(), groupRC, payload1)
	if err != nil {
		t.Fatalf("SendPreviewStart group: %v", err)
	}
	if _, ok := h.(*telegramPreviewHandle); !ok {
		t.Fatalf("group chat must use *telegramPreviewHandle, got %T", h)
	}

	// Second running update immediately after must be throttled (< 3s)
	payload2 := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "uname -a"},
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "README.md"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)
	if err := r.UpdateMessage(context.Background(), h, payload2); err != nil {
		t.Fatalf("UpdateMessage throttled: %v", err)
	}

	// Completed state bypasses throttle
	payloadDone := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Bash", Text: "uname -a"},
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "README.md"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateCompleted)
	if err := r.UpdateMessage(context.Background(), h, payloadDone); err != nil {
		t.Fatalf("UpdateMessage completed: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendDraftCalls) != 0 {
		t.Fatalf("group chat must never call SendRichMessageDraft, got %d calls", len(stub.sendDraftCalls))
	}
	if len(stub.sendRichCalls) != 1 {
		t.Fatalf("expected 1 SendRichMessage call, got %d", len(stub.sendRichCalls))
	}
	startMD := stub.sendRichCalls[0].RichMessage.Markdown
	if strings.Contains(startMD, core.ProgressCardPayloadPrefix) || strings.Contains(startMD, "<tg-thinking>") {
		t.Fatalf("group progress leaked raw JSON or <tg-thinking>: %q", startMD)
	}
	if !strings.Contains(startMD, "⚡") || !strings.Contains(startMD, "bash") {
		t.Fatalf("group progress missing rendered tool line: %q", startMD)
	}
	if len(stub.editMsgParams) != 1 {
		t.Fatalf("expected 1 EditMessageText (running throttled, completed delivered), got %d", len(stub.editMsgParams))
	}
	editMD := stub.editMsgParams[0].RichMessage.Markdown
	if strings.Contains(editMD, core.ProgressCardPayloadPrefix) || !strings.Contains(editMD, "✅") {
		t.Fatalf("group completed progress unexpected: %q", editMD)
	}
}
