package telegram

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type stubWidgetBot struct {
	*stubBot105

	muW               sync.Mutex
	sendWidgetCalls   []*tgbot.SendWidgetParams
	sendWidgetErr     error
	answerWidgetCalls []*tgbot.AnswerWidgetQueryParams
}

func newStubWidgetBot() *stubWidgetBot {
	return &stubWidgetBot{stubBot105: newStubBot105()}
}

func (b *stubWidgetBot) SendWidget(_ context.Context, params *tgbot.SendWidgetParams) (*models.Message, error) {
	b.muW.Lock()
	b.sendWidgetCalls = append(b.sendWidgetCalls, params)
	err := b.sendWidgetErr
	b.muW.Unlock()
	if err != nil {
		return nil, err
	}
	return &models.Message{ID: 777}, nil
}

func (b *stubWidgetBot) AnswerWidgetQuery(_ context.Context, params *tgbot.AnswerWidgetQueryParams) (bool, error) {
	b.muW.Lock()
	b.answerWidgetCalls = append(b.answerWidgetCalls, params)
	b.muW.Unlock()
	return true, nil
}

func TestExtractTelegramWidgets(t *testing.T) {
	input := strings.Join([]string{
		"Вот интерактивная карточка:",
		"",
		"```telegram-widget width=360 height=280 allow_queries=true caption=\"Quiz card\" chat_data='{\"step\":1}'",
		"<style>body{margin:0}</style>",
		"<button onclick=\"TelegramWidget.request('next')\">Next</button>",
		"```",
		"",
		"Обычный код не трогаем:",
		"```go",
		"fmt.Println(\"hello\")",
		"```",
		"",
		"~~~telegram-widget public_data=\"v1\"",
		"<div>Second</div>",
		"~~~",
	}, "\n")

	rem, widgets := extractTelegramWidgets(input)
	if len(widgets) != 2 {
		t.Fatalf("widgets len = %d, want 2", len(widgets))
	}
	w0 := widgets[0]
	if w0.Width != 360 || w0.Height != 280 || !w0.AllowQueries || w0.Caption != "Quiz card" || w0.ChatData != `{"step":1}` {
		t.Fatalf("unexpected w0 attrs: %+v", w0)
	}
	if !strings.Contains(w0.HTML, "TelegramWidget.request") {
		t.Fatalf("unexpected w0 HTML: %q", w0.HTML)
	}
	w1 := widgets[1]
	if w1.PublicData != "v1" || w1.HTML != "<div>Second</div>" {
		t.Fatalf("unexpected w1: %+v", w1)
	}
	if strings.Contains(rem, "telegram-widget") {
		t.Fatalf("remaining still contains telegram-widget: %q", rem)
	}
	if !strings.Contains(rem, "Вот интерактивная карточка:") || !strings.Contains(rem, "fmt.Println") {
		t.Fatalf("remaining lost prose or go block: %q", rem)
	}
}

func TestValidateTelegramWidget(t *testing.T) {
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: "<div>ok</div>"}); err != nil {
		t.Fatalf("valid widget failed: %v", err)
	}
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: ""}); err == nil {
		t.Fatal("empty HTML must fail")
	}
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: "<div>\x00</div>"}); err == nil {
		t.Fatal("NUL byte must fail")
	}
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: strings.Repeat("a", telegramWidgetMaxHTMLBytes+1)}); err == nil {
		t.Fatal(">32KB raw HTML must fail")
	}
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: "<div>ok</div>", ChatData: strings.Repeat("x", telegramWidgetMaxStateDataBytes+1)}); err == nil {
		t.Fatal(">1024B chat_data must fail")
	}

	// Random incompressible payload (~6KB base64) fits raw 32KB but exceeds 4KB zlib-9.
	rawRand := make([]byte, 5200)
	if _, err := rand.Read(rawRand); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	incompressible := "<div>" + base64.StdEncoding.EncodeToString(rawRand) + "</div>"
	if err := validateTelegramWidget(parsedTelegramWidget{HTML: incompressible}); err == nil {
		t.Fatal("incompressible >4KB zlib-9 HTML must fail")
	}
}

func TestRichWidgets_ProseAndWidgetOnlyAndGroupGuard(t *testing.T) {
	stub := newStubWidgetBot()
	rpAny, err := NewRich(map[string]any{
		"token":             "test-token",
		"progress_style":    "card",
		"rich_draft_stream": true,
		"rich_tool_details": true,
		"rich_widgets":      true,
	})
	if err != nil {
		t.Fatalf("NewRich: %v", err)
	}
	r := rpAny.(*richPlatform)
	r.keepaliveInterval = time.Hour
	r.bot = stub

	// 1. Prose + widget in private DM stops active draft, sends prose with tools, and sends widget.
	rc := replyContext{chatID: 342262559, messageID: 10}
	payload := core.BuildProgressCardPayloadV2([]core.ProgressCardEntry{
		{Kind: core.ProgressEntryToolUse, Tool: "Read", Text: "notes.md"},
	}, false, "Codex", core.Language("ru"), core.ProgressCardStateRunning)
	h, err := r.SendPreviewStart(context.Background(), rc, payload)
	if err != nil {
		t.Fatalf("SendPreviewStart: %v", err)
	}
	_ = r.DeletePreviewMessage(context.Background(), h)

	replyBody := "Готово, вот карточка:\n\n```telegram-widget allow_queries=true caption=\"Demo\"\n<div>Hi</div>\n```"
	if err := r.Reply(context.Background(), rc, replyBody); err != nil {
		t.Fatalf("Reply: %v", err)
	}

	stub.mu105.Lock()
	richCount := len(stub.sendRichCalls)
	var richMD string
	if richCount > 0 {
		richMD = stub.sendRichCalls[richCount-1].RichMessage.Markdown
	}
	stub.mu105.Unlock()
	if richCount != 1 {
		t.Fatalf("sendRichCalls = %d, want 1", richCount)
	}
	if strings.Contains(richMD, "<div>Hi</div>") || !strings.Contains(richMD, "<details>") || !strings.Contains(richMD, "Готово, вот карточка:") {
		t.Fatalf("unexpected prose rich markdown: %q", richMD)
	}

	stub.muW.Lock()
	wCount := len(stub.sendWidgetCalls)
	var wParams *tgbot.SendWidgetParams
	if wCount > 0 {
		wParams = stub.sendWidgetCalls[0]
	}
	stub.muW.Unlock()
	if wCount != 1 {
		t.Fatalf("sendWidgetCalls = %d, want 1", wCount)
	}
	if wParams.HTML != "<div>Hi</div>" || !wParams.AllowQueries || wParams.Caption != "Demo" || wParams.ReplyParameters != nil {
		t.Fatalf("unexpected SendWidgetParams: %+v", wParams)
	}

	// 2. Widget-only reply stops active draft and attaches ReplyParameters to SendWidget.
	h2, err := r.SendPreviewStart(context.Background(), rc, payload)
	if err != nil {
		t.Fatalf("SendPreviewStart 2: %v", err)
	}
	_ = h2
	if err := r.Reply(context.Background(), replyContext{chatID: 342262559, messageID: 22}, "```telegram-widget\n<p>Only</p>\n```"); err != nil {
		t.Fatalf("Reply widget-only: %v", err)
	}
	r.draftMu.Lock()
	activeCount := len(r.activeDrafts)
	r.draftMu.Unlock()
	if activeCount != 0 {
		t.Fatalf("activeDrafts = %d, want 0 after widget-only Reply", activeCount)
	}
	stub.muW.Lock()
	wCount2 := len(stub.sendWidgetCalls)
	stub.muW.Unlock()
	if wCount2 != 2 {
		t.Fatalf("sendWidgetCalls = %d, want 2", wCount2)
	}

	// 3. Group chat must NEVER call SendWidget.
	if err := r.Reply(context.Background(), replyContext{chatID: -1003179772905, messageID: 5}, replyBody); err != nil {
		t.Fatalf("Reply group: %v", err)
	}
	stub.muW.Lock()
	wCount3 := len(stub.sendWidgetCalls)
	stub.muW.Unlock()
	if wCount3 != 2 {
		t.Fatalf("group Reply called SendWidget (%d -> %d)", wCount2, wCount3)
	}
}

func TestHandleWidgetQuery_AuthAndDispatch(t *testing.T) {
	stub := newStubWidgetBot()
	var got []*core.Message
	p := &Platform{
		token:     "t",
		allowFrom: "342262559",
		bot:       stub,
		handler: func(_ core.Platform, msg *core.Message) {
			got = append(got, msg)
		},
	}

	// Unauthorized user must be dropped without answering or dispatching.
	p.processUpdate(context.Background(), &models.Update{
		WidgetQuery: &models.WidgetQuery{
			ID:        "wq-unauth",
			From:      models.User{ID: 999999, Username: "stranger"},
			Chat:      &models.Chat{ID: 999999, Type: models.ChatTypePrivate},
			MessageID: 44,
			Data:      "click:1",
		},
	})
	if len(got) != 0 || len(stub.answerWidgetCalls) != 0 {
		t.Fatalf("unauthorized widget query was not blocked: got=%d answers=%d", len(got), len(stub.answerWidgetCalls))
	}

	// Authorized user in private chat gets immediate AnswerWidgetQuery and agent dispatch.
	p.processUpdate(context.Background(), &models.Update{
		WidgetQuery: &models.WidgetQuery{
			ID:        "wq-ok",
			From:      models.User{ID: 342262559, Username: "billy"},
			Chat:      &models.Chat{ID: 342262559, Type: models.ChatTypePrivate},
			MessageID: 55,
			Data:      "quiz:answer_b",
		},
	})
	if len(stub.answerWidgetCalls) != 1 || stub.answerWidgetCalls[0].WidgetQueryID != "wq-ok" {
		t.Fatalf("AnswerWidgetQuery calls = %+v, want wq-ok", stub.answerWidgetCalls)
	}
	if len(got) != 1 {
		t.Fatalf("dispatched msgs = %d, want 1", len(got))
	}
	if got[0].SessionKey != "telegram:342262559:342262559" || got[0].Content != "[telegram-widget action message_id=55]: quiz:answer_b" {
		t.Fatalf("unexpected dispatched msg: %+v", got[0])
	}
}
