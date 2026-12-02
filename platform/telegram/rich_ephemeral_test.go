package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	"github.com/go-telegram/bot/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegisterCommands_EphemeralAllGroupChats(t *testing.T) {
	stub := newStubBot105()
	deletedMenu := false
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "deleteMyCommands") {
				deletedMenu = true
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	pAny, err := NewRich(map[string]any{
		"token":              "test-token",
		"command_menu":       false,
		"ephemeral_commands": "ask, tldr",
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := pAny.(*richPlatform)
	r.bot = stub
	r.httpClient = client

	if err := r.RegisterCommands([]core.BotCommandInfo{{Command: "help", Description: "help"}}); err != nil {
		t.Fatalf("RegisterCommands: %v", err)
	}
	if !deletedMenu {
		t.Fatal("expected deleteMyCommands to be called when command_menu=false")
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.setCommandsCalls) != 1 {
		t.Fatalf("expected 1 SetMyCommands call for ephemeral commands, got %d", len(stub.setCommandsCalls))
	}
	call := stub.setCommandsCalls[0]
	if _, ok := call.Scope.(*models.BotCommandScopeAllGroupChats); !ok {
		t.Fatalf("expected BotCommandScopeAllGroupChats, got %T", call.Scope)
	}
	if len(call.Commands) != 2 {
		t.Fatalf("ephemeral commands len = %d, want 2", len(call.Commands))
	}
	for _, c := range call.Commands {
		if !c.IsEphemeral {
			t.Fatalf("command %q must have IsEphemeral=true", c.Command)
		}
		if utf8.RuneCountInString(c.Description) > 40 {
			t.Fatalf("command %q description exceeds 40 runes: %q", c.Command, c.Description)
		}
	}
}

func TestEphemeralIncoming_AskTLDRIsolationAndFilters(t *testing.T) {
	dir := t.TempDir()
	ignorePath := filepath.Join(dir, "ignore.json")
	future := time.Now().Add(time.Hour).Format(time.RFC3339)
	if err := os.WriteFile(ignorePath, []byte(`{"777":{"until":"`+future+`"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":                   "test-token",
		"allow_chats":             "-1001",
		"allow_from":              "10,20,777",
		"mention_only":            true,
		"commands_from":           "999", // user 10 is NOT in commands_from
		"ephemeral_commands_from": "*",   // explicit open ephemeral commands alongside restricted commands_from
		"ephemeral_commands":      "ask,tldr",
		"chat_log_dir":            dir,
		"context_inject_max":      10,
		"ignore_file":             ignorePath,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub
	r.selfUser = &models.User{ID: 1, Username: "mybot"}

	var dispatched []*core.Message
	var mu sync.Mutex
	r.handler = func(_ core.Platform, m *core.Message) {
		mu.Lock()
		dispatched = append(dispatched, m)
		mu.Unlock()
	}

	groupChat := models.Chat{ID: -1001, Type: models.ChatTypeSupergroup, Title: "DevChat"}
	now := int(time.Now().Unix())

	// Seed a public group message into chatLog so /ask and /tldr can see context.
	r.handleMessage(context.Background(), &models.Message{
		ID:   50,
		Date: now,
		Chat: groupChat,
		From: &models.User{ID: 20, FirstName: "Bob", Username: "bob"},
		Text: "Релиз перенесли на пятницу",
	})

	// 1. Disallowed chat dropped
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 101,
		Date:               now,
		Chat:               models.Chat{ID: -9999, Type: models.ChatTypeSupergroup},
		From:               &models.User{ID: 10, Username: "alice"},
		Text:               "/ask вопрос",
	})

	// 2. Ignored user dropped
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 102,
		Date:               now,
		Chat:               groupChat,
		From:               &models.User{ID: 777, Username: "spammer"},
		Text:               "/ask вопрос",
	})

	// 3. Non-ephemeral command on ephemeral update still blocked by commands_from
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 103,
		Date:               now,
		Chat:               groupChat,
		From:               &models.User{ID: 10, Username: "alice"},
		Text:               "/new@mybot",
		Entities:           []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Offset: 0, Length: 10}},
	})

	// 4. Empty /ask sends immediate ephemeral usage hint and does NOT dispatch
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 104,
		Date:               now,
		Chat:               groupChat,
		From:               &models.User{ID: 10, Username: "alice"},
		Text:               "/ask",
	})

	mu.Lock()
	if len(dispatched) != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 dispatched messages so far, got %d", len(dispatched))
	}
	mu.Unlock()

	stub.mu105.Lock()
	if len(stub.sendRichCalls) != 1 ||
		stub.sendRichCalls[0].EphemeralMessageParameters == nil ||
		stub.sendRichCalls[0].EphemeralMessageParameters.ReceiverUserID != 10 ||
		stub.sendRichCalls[0].ReplyParameters == nil ||
		stub.sendRichCalls[0].ReplyParameters.EphemeralMessageID != 104 {
		stub.mu105.Unlock()
		t.Fatalf("unexpected usage hint call: %+v", stub.sendRichCalls)
	}
	stub.mu105.Unlock()

	// 5. Valid /ask bypasses mention_only & commands_from, sends placeholder, injects chat log, isolates session
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 105,
		Date:               now,
		Chat:               groupChat,
		From:               &models.User{ID: 10, Username: "alice"},
		Text:               "/ask Когда релиз?",
	})

	// 6. Valid /tldr in forum topic isolates by threadID too
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 106,
		MessageThreadID:    42,
		Date:               now,
		Chat:               models.Chat{ID: -1001, Type: models.ChatTypeSupergroup, IsForum: true, Title: "DevChat"},
		From:               &models.User{ID: 20, Username: "bob"},
		Text:               "/tldr только важное",
	})

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) != 2 {
		t.Fatalf("expected 2 dispatched ephemeral messages, got %d", len(dispatched))
	}

	mAsk := dispatched[0]
	if mAsk.SessionKey != "telegram:-1001:ephemeral:10" {
		t.Fatalf("/ask SessionKey = %q, want telegram:-1001:ephemeral:10", mAsk.SessionKey)
	}
	if mAsk.Content != "Когда релиз?" {
		t.Fatalf("/ask Content = %q", mAsk.Content)
	}
	if !strings.Contains(mAsk.ExtraContent, "Релиз перенесли на пятницу") {
		t.Fatalf("/ask missing injected chatlog context: %q", mAsk.ExtraContent)
	}
	rcAsk := mAsk.ReplyCtx.(replyContext)
	if !rcAsk.ephemeral || rcAsk.receiverUserID != 10 || rcAsk.replyEphemeralID == 0 {
		t.Fatalf("unexpected /ask replyContext: %+v", rcAsk)
	}

	mTLDR := dispatched[1]
	if mTLDR.SessionKey != "telegram:-1001:42:ephemeral:20" {
		t.Fatalf("/tldr SessionKey = %q, want telegram:-1001:42:ephemeral:20", mTLDR.SessionKey)
	}
	if !strings.Contains(mTLDR.Content, "саммари") || !strings.Contains(mTLDR.Content, "только важное") {
		t.Fatalf("/tldr Content = %q", mTLDR.Content)
	}

	// Verify NO ephemeral command leaked into chat_log_dir JSONL
	logBytes, err := os.ReadFile(filepath.Join(dir, "-1001.jsonl"))
	if err != nil {
		t.Fatalf("read chatlog: %v", err)
	}
	logText := string(logBytes)
	if strings.Contains(logText, "/ask") || strings.Contains(logText, "/tldr") || strings.Contains(logText, "Когда релиз") {
		t.Fatalf("ephemeral command leaked into chat_log_dir:\n%s", logText)
	}
	if !strings.Contains(logText, "Релиз перенесли на пятницу") {
		t.Fatalf("public message missing from chatlog:\n%s", logText)
	}

	// Verify public pending buffer was NOT drained by ephemeral queries
	if pending := r.chatLog.takePending(-1001); !strings.Contains(pending, "Релиз перенесли на пятницу") {
		t.Fatalf("ephemeral query drained public pending buffer: %q", pending)
	}
}

func TestEphemeralOutgoing_InPlaceAndNoPublicLeak(t *testing.T) {
	stub := newStubBot105()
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

	rc := replyContext{
		chatID:           -1001,
		threadID:         0,
		ephemeral:        true,
		receiverUserID:   42,
		replyEphemeralID: 888,
	}
	ctx := context.Background()

	// StartTyping on ephemeral must not broadcast chat action to group
	stop := r.StartTyping(ctx, rc)
	stop()
	stub.mu105.Lock()
	if stub.sendChatActionCalls != 0 {
		stub.mu105.Unlock()
		t.Fatalf("StartTyping must be silent for ephemeral, got %d calls", stub.sendChatActionCalls)
	}
	stub.mu105.Unlock()

	// SendPreviewStart + UpdateMessage + DeletePreviewMessage (no-op) + Send
	payload := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "doc.md"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)

	h, err := r.SendPreviewStart(ctx, rc, payload)
	if err != nil {
		t.Fatalf("SendPreviewStart ephemeral: %v", err)
	}
	if _, ok := h.(*ephemeralPreviewHandle); !ok {
		t.Fatalf("expected *ephemeralPreviewHandle, got %T", h)
	}

	// Ignore "not modified" error
	stub.mu105.Lock()
	stub.editEphemeralErr = errors.New("Bad Request: message is not modified")
	stub.mu105.Unlock()
	if err := r.UpdateMessage(ctx, h, "Промежуточно"); err != nil {
		t.Fatalf("UpdateMessage not modified should be ignored, got: %v", err)
	}
	stub.mu105.Lock()
	stub.editEphemeralErr = nil
	stub.mu105.Unlock()

	if err := r.DeletePreviewMessage(ctx, h); err != nil {
		t.Fatalf("DeletePreviewMessage ephemeral should be no-op, got: %v", err)
	}
	if err := r.Send(ctx, rc, "**Итоговый ответ**"); err != nil {
		t.Fatalf("Send ephemeral: %v", err)
	}
	if err := r.SendWithButtons(ctx, rc, "Выбери", [][]core.ButtonOption{{{Text: "OK", Data: "cmd:/ok"}}}); err != nil {
		t.Fatalf("SendWithButtons ephemeral: %v", err)
	}

	stub.mu105.Lock()
	if len(stub.sendDraftCalls) != 0 || len(stub.editMsgParams) != 0 || len(stub.sendMsgParams) != 0 || len(stub.sendRichCalls) != 0 {
		stub.mu105.Unlock()
		t.Fatalf("ephemeral delivery must never hit public send/edit/draft methods: drafts=%d edit=%d msg=%d rich=%d",
			len(stub.sendDraftCalls), len(stub.editMsgParams), len(stub.sendMsgParams), len(stub.sendRichCalls))
	}
	if len(stub.editEphemeralCalls) < 4 {
		stub.mu105.Unlock()
		t.Fatalf("expected >= 4 EditEphemeralMessageText calls, got %d", len(stub.editEphemeralCalls))
	}
	for i, c := range stub.editEphemeralCalls {
		if c.ReceiverUserID != 42 || c.EphemeralMessageID != 888 || c.RichMessage == nil {
			stub.mu105.Unlock()
			t.Fatalf("ephemeral edit %d unexpected: %+v", i, c)
		}
		if strings.Contains(c.RichMessage.Markdown, "<tg-thinking>") || strings.Contains(c.RichMessage.Markdown, core.ProgressCardPayloadPrefix) {
			stub.mu105.Unlock()
			t.Fatalf("ephemeral edit %d leaked thinking or raw JSON: %q", i, c.RichMessage.Markdown)
		}
	}
	stub.mu105.Unlock()

	// When EditEphemeralMessageText fails, fallback MUST still carry EphemeralMessageParameters (never public!)
	stub.mu105.Lock()
	stub.editEphemeralErr = errors.New("MESSAGE_ID_INVALID")
	stub.mu105.Unlock()
	if err := r.Reply(ctx, rc, "Ответ после ошибки edit"); err != nil {
		t.Fatalf("Reply ephemeral fallback: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendRichCalls) != 1 {
		t.Fatalf("expected 1 fallback SendRichMessage, got %d", len(stub.sendRichCalls))
	}
	fb := stub.sendRichCalls[0]
	if fb.EphemeralMessageParameters == nil || fb.EphemeralMessageParameters.ReceiverUserID != 42 {
		t.Fatalf("CRITICAL: ephemeral fallback missing EphemeralMessageParameters: %+v", fb)
	}
	if len(stub.sendMsgParams) != 0 {
		t.Fatalf("unexpected public SendMessage calls: %d", len(stub.sendMsgParams))
	}

	// Corrupted ephemeral context without receiverUserID must error instead of leaking publicly
	badRC := replyContext{chatID: -1001, ephemeral: true, receiverUserID: 0}
	if err := r.Send(ctx, badRC, "leak?"); err == nil {
		t.Fatal("expected error for ephemeral replyContext with receiverUserID=0")
	}
}

func TestRegisterCommands_EphemeralMemberScopedOnly(t *testing.T) {
	stub := newStubBot105()
	deletedDefault := false
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "deleteMyCommands") {
				deletedDefault = true
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	pAny, err := NewRich(map[string]any{
		"token":              "test-token",
		"command_menu":       false,
		"allow_chats":        "-1003179772905",
		"commands_from":      "342262559",
		"ephemeral_commands": "ask,tldr",
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := pAny.(*richPlatform)
	r.bot = stub
	r.httpClient = client

	if err := r.RegisterCommands([]core.BotCommandInfo{{Command: "help", Description: "help"}}); err != nil {
		t.Fatalf("RegisterCommands: %v", err)
	}
	if !deletedDefault {
		t.Fatal("expected default deleteMyCommands to be called when command_menu=false")
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.deleteCommandsCalls) != 1 {
		t.Fatalf("expected 1 DeleteMyCommands call, got %d", len(stub.deleteCommandsCalls))
	}
	if _, ok := stub.deleteCommandsCalls[0].Scope.(*models.BotCommandScopeAllGroupChats); !ok {
		t.Fatalf("expected BotCommandScopeAllGroupChats in DeleteMyCommands, got %T", stub.deleteCommandsCalls[0].Scope)
	}
	if len(stub.setCommandsCalls) != 1 {
		t.Fatalf("expected 1 SetMyCommands call, got %d", len(stub.setCommandsCalls))
	}
	scope, ok := stub.setCommandsCalls[0].Scope.(*models.BotCommandScopeChatMember)
	if !ok {
		t.Fatalf("expected BotCommandScopeChatMember, got %T", stub.setCommandsCalls[0].Scope)
	}
	if scope.ChatID != int64(-1003179772905) || scope.UserID != 342262559 {
		t.Fatalf("unexpected member scope: %+v", scope)
	}
	if len(stub.setCommandsCalls[0].Commands) != 2 {
		t.Fatalf("expected 2 ephemeral commands, got %d", len(stub.setCommandsCalls[0].Commands))
	}
	for _, c := range stub.setCommandsCalls[0].Commands {
		if !c.IsEphemeral {
			t.Fatalf("command %q must have IsEphemeral=true", c.Command)
		}
	}
}

func TestRegisterCommands_EphemeralRestrictedWithoutChatsSkipsGlobal(t *testing.T) {
	stub := newStubBot105()
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	pAny, err := NewRich(map[string]any{
		"token":              "test-token",
		"commands_from":      "342262559",
		"ephemeral_commands": "ask,tldr",
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := pAny.(*richPlatform)
	r.bot = stub
	r.httpClient = client

	if err := r.RegisterCommands(nil); err != nil {
		t.Fatalf("RegisterCommands: %v", err)
	}

	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.deleteCommandsCalls) != 1 {
		t.Fatalf("expected 1 DeleteMyCommands(all_group_chats) call, got %d", len(stub.deleteCommandsCalls))
	}
	if _, ok := stub.deleteCommandsCalls[0].Scope.(*models.BotCommandScopeAllGroupChats); !ok {
		t.Fatalf("expected BotCommandScopeAllGroupChats in DeleteMyCommands, got %T", stub.deleteCommandsCalls[0].Scope)
	}
	if len(stub.setCommandsCalls) != 0 {
		t.Fatalf("expected 0 SetMyCommands calls without numeric allow_chats, got %d", len(stub.setCommandsCalls))
	}
}

func TestEphemeralIncoming_RestrictedToAllowedUsers(t *testing.T) {
	stub := newStubBot105()
	rpAny, err := NewRich(map[string]any{
		"token":              "test-token",
		"allow_from":         "*",
		"allow_chats":        "-1001",
		"mention_only":       true,
		"commands_from":      "342262559",
		"ephemeral_commands": "ask,tldr",
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.bot = stub
	r.selfUser = &models.User{ID: 1, Username: "mybot"}

	var dispatched []*core.Message
	var mu sync.Mutex
	r.handler = func(_ core.Platform, m *core.Message) {
		mu.Lock()
		dispatched = append(dispatched, m)
		mu.Unlock()
	}

	groupChat := models.Chat{ID: -1001, Type: models.ChatTypeSupergroup, Title: "DevChat"}
	now := int(time.Now().Unix())

	// Unauthorized user 10 tries ephemeral /ask, empty /ask, /tldr, and public /ask@mybot
	for i, text := range []string{"/ask hi", "/ask", "/tldr"} {
		r.handleMessage(context.Background(), &models.Message{
			EphemeralMessageID: 200 + i,
			Date:               now,
			Chat:               groupChat,
			From:               &models.User{ID: 10, Username: "intruder"},
			Text:               text,
		})
	}
	r.handleMessage(context.Background(), &models.Message{
		ID:       300,
		Date:     now,
		Chat:     groupChat,
		From:     &models.User{ID: 10, Username: "intruder"},
		Text:     "/ask@mybot hi",
		Entities: []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Offset: 0, Length: 10}},
	})

	mu.Lock()
	if len(dispatched) != 0 {
		mu.Unlock()
		t.Fatalf("unauthorized user produced %d dispatched messages, want 0", len(dispatched))
	}
	mu.Unlock()
	stub.mu105.Lock()
	if len(stub.sendRichCalls) != 0 || len(stub.sendMsgParams) != 0 {
		stub.mu105.Unlock()
		t.Fatalf("unauthorized user triggered outgoing calls: rich=%d msg=%d", len(stub.sendRichCalls), len(stub.sendMsgParams))
	}
	stub.mu105.Unlock()

	// Allowed user 342262559 sends ephemeral /ask привет
	r.handleMessage(context.Background(), &models.Message{
		EphemeralMessageID: 400,
		Date:               now,
		Chat:               groupChat,
		From:               &models.User{ID: 342262559, Username: "billy"},
		Text:               "/ask привет",
	})

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message for allowed user, got %d", len(dispatched))
	}
	if dispatched[0].SessionKey != "telegram:-1001:ephemeral:342262559" || dispatched[0].Content != "привет" {
		t.Fatalf("unexpected dispatched message: %+v", dispatched[0])
	}
	stub.mu105.Lock()
	defer stub.mu105.Unlock()
	if len(stub.sendRichCalls) != 1 || stub.sendRichCalls[0].EphemeralMessageParameters.ReceiverUserID != 342262559 {
		t.Fatalf("expected 1 ephemeral placeholder for allowed user, got %+v", stub.sendRichCalls)
	}
}
