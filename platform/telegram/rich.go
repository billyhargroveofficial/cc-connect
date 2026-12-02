package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// The "telegram-rich" platform renders agent replies as Bot API 10.1 Rich
// Messages (June 11, 2026) instead of the simplified HTML subset.
//
// The HTML path can only express <b>, <i>, <s>, <code>, <pre>, <a> and
// <blockquote>, so headings degrade to bold, task lists stay literal "[x]"
// text, and tables are flattened into a preformatted ASCII block. Rich
// Messages carry real headings, tables, lists, task lists and mathematical
// expressions, and raise the size limit to 32768 characters.
//
// Telegram parses the markdown server-side via InputRichMessage.Markdown, so
// the agent's markdown is forwarded as-is and no block builder is needed here.
//
// All four delivery methods are overridden. Reply and Send cover one-shot
// messages, while SendPreviewStart and UpdateMessage cover the streaming
// preview — with progress_style = "compact" the final answer is delivered by
// editing that preview and never reaches Reply, so overriding only Reply
// leaves the visible result entirely on the HTML path.
//
// Every override falls back to the inherited implementation on any failure, so
// an older client, a server-side rejection or an oversized body degrades to
// HTML instead of dropping the message.
//
// This file is deliberately additive: it adds no symbol to and changes no line
// of telegram.go, so it rebases cleanly onto upstream.
func init() {
	core.RegisterPlatform("telegram-rich", NewRich)
}

// richSender is the subset of the Telegram client used for rich messages.
//
// It is asserted at runtime instead of being added to the telegramBot
// interface, which would mean editing telegram.go. Test doubles that do not
// implement it simply fall back to the HTML path.
type richSender interface {
	SendRichMessage(ctx context.Context, params *tgbot.SendRichMessageParams) (*models.Message, error)
}

// Compile-time guarantee that the real client satisfies richSender. Without
// this a signature drift in the library would turn into a silent runtime
// fallback to HTML rather than a build failure.
var _ richSender = (*tgbot.Bot)(nil)

type richPlatform struct {
	*Platform
	localMediaDirs    []string // rich_local_media_dirs: local images allowed inline (rich_media.go)
	noDetails         bool     // rich_no_details: render <details> blocks as a bold heading plus text
	maxLength         int      // rich_max_length: cut longer replies at a paragraph boundary (runes, footer kept)
	draftStream       bool     // rich_draft_stream: Bot API 10.5 SendRichMessageDraft in private chats
	toolDetails       bool     // rich_tool_details: prepend collapsed <details> of completed tools on final reply
	widgetsEnabled    bool     // rich_widgets: Bot API 10.4 SendWidget for ```telegram-widget``` blocks in private chats
	progressStyle     string   // preserves "card" when configured on telegram-rich
	keepaliveInterval time.Duration

	nextDraftID    atomic.Int64
	draftMu        sync.Mutex
	activeDrafts   map[draftKey]*richDraftState
	completedTools map[draftKey]completedToolsEntry
	groupLastEdit  map[draftKey]time.Time
}

var _ core.ProgressCardPayloadSupport = (*richPlatform)(nil)

// NewRich builds the rich-rendering Telegram platform. It accepts exactly the
// same options as the plain "telegram" platform.
func NewRich(opts map[string]any) (core.Platform, error) {
	base, err := New(opts)
	if err != nil {
		return nil, err
	}
	p, ok := base.(*Platform)
	if !ok {
		return nil, fmt.Errorf("telegram-rich: unexpected base platform type %T", base)
	}
	rp := &richPlatform{
		Platform:       p,
		localMediaDirs: parseRichLocalMediaDirs(opts),
		activeDrafts:   make(map[draftKey]*richDraftState),
		completedTools: make(map[draftKey]completedToolsEntry),
		groupLastEdit:  make(map[draftKey]time.Time),
	}
	rp.noDetails, _ = opts["rich_no_details"].(bool)
	rp.draftStream, _ = opts["rich_draft_stream"].(bool)
	rp.toolDetails, _ = opts["rich_tool_details"].(bool)
	rp.widgetsEnabled, _ = opts["rich_widgets"].(bool)
	if v, ok := opts["progress_style"].(string); ok && strings.EqualFold(strings.TrimSpace(v), "card") {
		rp.progressStyle = "card"
	}
	switch v := opts["rich_max_length"].(type) {
	case int64:
		rp.maxLength = int(v)
	case int:
		rp.maxLength = v
	case float64:
		rp.maxLength = int(v)
	}
	p.preferRichEphemeral = true
	p.onGenerationStopped = rp.cancelDraftByStop
	return rp, nil
}

// Name reports "telegram" so that session keys, routing and stored history stay
// identical to the plain platform; rich rendering is a display variant, not a
// different account.
func (r *richPlatform) Name() string { return "telegram" }

// markdownHardBreaks makes single newlines survive Telegram's server-side
// markdown parsing. CommonMark treats a lone "\n" as a soft break and renders
// it as a space, so bridge-generated line lists (/sessions, /status, tool
// progress) and the agent's own chat-style line breaks collapse into one run.
// The HTML fallback path preserves every "\n" literally; appending a two-space
// hard break restores parity for the rich path. Fenced code blocks are left
// untouched, blank lines already separate paragraphs, and lines that end in a
// hard break (or backslash) are skipped, so the transform is idempotent.
func isHTMLDetailsTagLine(trimmed string) bool {
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "<details") ||
		strings.HasPrefix(lower, "</details") ||
		strings.HasPrefix(lower, "<summary") ||
		strings.HasPrefix(lower, "</summary")
}

func markdownHardBreaks(md string) string {
	lines := strings.Split(md, "\n")
	inFence := false
	for i := 0; i < len(lines)-1; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" {
			continue
		}
		nextTrimmed := strings.TrimSpace(lines[i+1])
		if nextTrimmed == "" {
			continue
		}
		if isHTMLDetailsTagLine(trimmed) || isHTMLDetailsTagLine(nextTrimmed) {
			continue
		}
		if strings.HasSuffix(lines[i], "  ") || strings.HasSuffix(lines[i], "\\") {
			continue
		}
		lines[i] += "  "
	}
	return strings.Join(lines, "\n")
}

// sendRich delivers content as a rich message. A nil return means the caller
// should fall back to the inherited HTML path.
func (r *richPlatform) sendRich(ctx context.Context, rc replyContext, content string, replyToMessageID int) *models.Message {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	content = prepareRichMarkdown(r.shapeRich(content))
	content, media := r.extractRichLocalMedia(content, true)
	if len(media) > 0 {
		sent, err := r.sendRichWithMedia(ctx, rc, content, media, replyToMessageID)
		if err == nil {
			return sent
		}
		slog.Warn("telegram-rich: send with local media failed, sending without images", "error", err, "images", len(media))
		content, _ = r.extractRichLocalMedia(richMediaRefsToAlt(content), false)
	}
	bot, err := r.connectedBot("rich send")
	if err != nil {
		slog.Warn("telegram-rich: no connected bot, falling back to HTML", "error", err)
		return nil
	}
	sender, ok := bot.(richSender)
	if !ok {
		slog.Warn("telegram-rich: client lacks SendRichMessage, falling back to HTML",
			"bot_type", fmt.Sprintf("%T", bot))
		return nil
	}
	params := &tgbot.SendRichMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		RichMessage:     models.InputRichMessage{Markdown: content},
	}
	if replyToMessageID != 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyToMessageID}
	}
	sent, err := sender.SendRichMessage(ctx, params)
	if err != nil {
		slog.Warn("telegram-rich: SendRichMessage failed, falling back to HTML",
			"error", err, "content_len", len(content))
		return nil
	}
	return sent
}

// Start rebinds the incoming-message handler to this wrapper.
//
// core.MessageHandler receives the platform as its first argument, and the
// embedded Platform passes its own receiver — an embedded type cannot know it
// is embedded. The engine stores that argument and replies through it, so
// without this override every reply goes to the base implementation and all
// the rich overrides below are dead code, even though the engine really does
// hold a *richPlatform.
func (r *richPlatform) Start(handler core.MessageHandler) error {
	if r.Platform != nil {
		r.Platform.preferRichEphemeral = true
		r.Platform.onGenerationStopped = r.cancelDraftByStop
	}
	return r.Platform.Start(func(_ core.Platform, msg *core.Message) {
		handler(r, msg)
	})
}

func (r *richPlatform) Stop() error {
	r.stopAllDrafts()
	return r.Platform.Stop()
}

func (r *richPlatform) ProgressStyle() string {
	if r != nil && r.progressStyle != "" {
		return r.progressStyle
	}
	return r.Platform.ProgressStyle()
}

func (r *richPlatform) SupportsProgressCardPayload() bool { return true }

func (r *richPlatform) prependDraftToolsIfNeeded(rc replyContext, content string) string {
	if r == nil || rc.ephemeral || rc.chatID <= 0 || !r.draftStream {
		return content
	}
	items, elapsed := r.consumeDraftTools(rc.chatID, rc.threadID)
	if !r.toolDetails || r.noDetails || len(items) == 0 {
		return content
	}
	if _, isPayload := core.ParseProgressCardPayload(content); isPayload {
		return content
	}
	details := formatCompletedToolsDetails(items, elapsed)
	if details == "" {
		return content
	}
	return details + "\n\n" + content
}

func (r *richPlatform) Send(ctx context.Context, rctx any, content string) error {
	if rc, ok := rctx.(replyContext); ok {
		if rc.ephemeral {
			bot, err := r.connectedBot("rich ephemeral send")
			if err != nil {
				return err
			}
			_, err = deliverEphemeral(ctx, bot, rc, true, content, r.richEditMarkdown(content), nil)
			return err
		}
		if r.deliverWithWidgets(ctx, rc, content, 0) {
			return nil
		}
		content = r.prependDraftToolsIfNeeded(rc, content)
		if r.sendRich(ctx, rc, content, 0) != nil {
			return nil
		}
	}
	return r.Platform.Send(ctx, rctx, content)
}

func (r *richPlatform) Reply(ctx context.Context, rctx any, content string) error {
	if rc, ok := rctx.(replyContext); ok {
		if rc.ephemeral {
			bot, err := r.connectedBot("rich ephemeral reply")
			if err != nil {
				return err
			}
			_, err = deliverEphemeral(ctx, bot, rc, true, content, r.richEditMarkdown(content), nil)
			return err
		}
		if r.deliverWithWidgets(ctx, rc, content, rc.messageID) {
			return nil
		}
		content = r.prependDraftToolsIfNeeded(rc, content)
		if r.sendRich(ctx, rc, content, rc.messageID) != nil {
			return nil
		}
	}
	return r.Platform.Reply(ctx, rctx, content)
}

func (r *richPlatform) SendWithButtons(ctx context.Context, rctx any, content string, buttons [][]core.ButtonOption) error {
	if rc, ok := rctx.(replyContext); ok && rc.ephemeral {
		bot, err := r.connectedBot("rich ephemeral buttons")
		if err != nil {
			return err
		}
		var rows [][]models.InlineKeyboardButton
		for _, row := range buttons {
			var btns []models.InlineKeyboardButton
			for _, b := range row {
				btns = append(btns, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
			}
			rows = append(rows, btns)
		}
		_, err = deliverEphemeral(ctx, bot, rc, true, content, r.richEditMarkdown(content), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
		return err
	}
	return r.Platform.SendWithButtons(ctx, rctx, content, buttons)
}

// SendPreviewStart opens the streaming preview as a rich draft (in private chats
// with rich_draft_stream) or a rich message, so a reply short enough to arrive
// in a single frame is still rendered richly.
func (r *richPlatform) SendPreviewStart(ctx context.Context, rctx any, content string) (any, error) {
	if rc, ok := rctx.(replyContext); ok {
		if rc.ephemeral {
			rawText := content
			if payload, isPayload := core.ParseProgressCardPayload(content); isPayload {
				rawText = renderProgressCardRichMarkdown(payload)
			}
			bot, err := r.connectedBot("rich ephemeral preview")
			if err != nil {
				return nil, err
			}
			sent, err := deliverEphemeral(ctx, bot, rc, true, rawText, r.richEditMarkdown(rawText), nil)
			if err != nil {
				return nil, err
			}
			ephID := rc.replyEphemeralID
			if sent != nil && sent.EphemeralMessageID != 0 {
				ephID = sent.EphemeralMessageID
			} else if sent != nil && sent.ID != 0 && ephID == 0 {
				ephID = sent.ID
			}
			return &ephemeralPreviewHandle{
				chatID:             rc.chatID,
				threadID:           rc.threadID,
				receiverUserID:     rc.receiverUserID,
				ephemeralMessageID: ephID,
			}, nil
		}

		if rc.chatID > 0 && r.draftStream {
			if handle, err := r.startOrUpdateDraft(ctx, rc, content); err == nil {
				return handle, nil
			} else {
				slog.Warn("telegram-rich: SendRichMessageDraft failed, falling back to message preview", "error", err)
			}
		}

		if payload, isPayload := core.ParseProgressCardPayload(content); isPayload {
			content = renderProgressCardRichMarkdown(payload)
			r.markGroupProgressSent(rc.chatID, rc.threadID)
		}
		if sent := r.sendRich(ctx, rc, content, 0); sent != nil {
			return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: sent.ID}, nil
		}
		return r.Platform.SendPreviewStart(ctx, rctx, content)
	}
	return r.Platform.SendPreviewStart(ctx, rctx, content)
}

// UpdateMessage edits the streaming preview in place.
func (r *richPlatform) UpdateMessage(ctx context.Context, previewHandle any, content string) error {
	if dh, ok := previewHandle.(*richDraftHandle); ok {
		return r.updateDraft(ctx, dh, content)
	}
	if eh, ok := previewHandle.(*ephemeralPreviewHandle); ok {
		rawText := content
		if payload, isPayload := core.ParseProgressCardPayload(content); isPayload {
			rawText = renderProgressCardRichMarkdown(payload)
		}
		bot, err := r.connectedBot("rich ephemeral update")
		if err != nil {
			return err
		}
		rc := replyContext{
			chatID:           eh.chatID,
			threadID:         eh.threadID,
			ephemeral:        true,
			receiverUserID:   eh.receiverUserID,
			replyEphemeralID: eh.ephemeralMessageID,
		}
		_, err = deliverEphemeral(ctx, bot, rc, true, rawText, r.richEditMarkdown(rawText), nil)
		return err
	}
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok || strings.TrimSpace(content) == "" {
		return r.Platform.UpdateMessage(ctx, previewHandle, content)
	}
	if payload, isPayload := core.ParseProgressCardPayload(content); isPayload {
		if r.shouldThrottleGroupProgress(h.chatID, h.threadID, payload) {
			return nil
		}
		content = renderProgressCardRichMarkdown(payload)
	}
	bot, err := r.connectedBot("rich update")
	if err != nil {
		return r.Platform.UpdateMessage(ctx, previewHandle, content)
	}
	if _, ok := bot.(richSender); !ok {
		return r.Platform.UpdateMessage(ctx, previewHandle, content)
	}
	_, err = bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
		ChatID:      h.chatID,
		MessageID:   h.messageID,
		RichMessage: &models.InputRichMessage{Markdown: r.richEditMarkdown(content)},
	})
	if err == nil {
		return nil
	}
	// An unchanged body is not an error; the base implementation swallows it too.
	if strings.Contains(err.Error(), "not modified") {
		return nil
	}
	slog.Warn("telegram-rich: rich edit failed, falling back to HTML",
		"error", err, "content_len", len(content))
	return r.Platform.UpdateMessage(ctx, previewHandle, content)
}

func (r *richPlatform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	if dh, ok := previewHandle.(*richDraftHandle); ok {
		r.cancelDraft(draftKey{chatID: dh.chatID, threadID: dh.threadID}, true)
		return nil
	}
	return r.Platform.DeletePreviewMessage(ctx, previewHandle)
}

// richMaxMessageLength keeps a reply in one Rich Message (limit 32768) with
// headroom for the reply footer, instead of the engine's default 4000-char
// split that breaks long answers into several messages.
const richMaxMessageLength = 30000

// MaxMessageLength implements core.MessageLengthLimiter.
func (r *richPlatform) MaxMessageLength() int { return richMaxMessageLength }

// ProgressUpdateInterval implements core.ProgressUpdateThrottler: 1s when
// streaming via native drafts in private chats, 3s otherwise (and group edits
// are additionally throttled to 3s in UpdateMessage).
func (r *richPlatform) ProgressUpdateInterval() time.Duration {
	if r != nil && r.draftStream {
		return 1 * time.Second
	}
	return 3 * time.Second
}

// richEditMarkdown prepares an edit body: edits cannot carry uploads, so local
// images degrade to their alt text.
func (r *richPlatform) richEditMarkdown(content string) string {
	md, _ := r.extractRichLocalMedia(prepareRichMarkdown(r.shapeRich(content)), false)
	return md
}

var richMediaRefRe = regexp.MustCompile(`!\[([^\]]*)\]\(tg://photo\?id=m\d+\)`)

// richMediaRefsToAlt turns already-rewritten tg://photo refs back into alt text.
func richMediaRefsToAlt(md string) string { return richMediaRefRe.ReplaceAllString(md, "_${1}_") }

var (
	richDetailsOpenRe = regexp.MustCompile(`(?is)<details[^>]*>\s*<summary[^>]*>(.*?)</summary>`)
	richDetailsTagRe  = regexp.MustCompile(`(?i)</?(details|summary)[^>]*>`)
)

// shapeRich applies the per-chat output policy (rich_no_details, rich_max_length).
func (r *richPlatform) shapeRich(content string) string {
	if r.noDetails {
		content = flattenRichDetails(content)
	}
	if r.maxLength > 0 {
		content = capRichLength(content, r.maxLength)
	}
	return content
}

// flattenRichDetails turns collapsible <details><summary>T</summary>…</details>
// blocks into a bold "T" heading followed by the block text.
func flattenRichDetails(s string) string {
	s = richDetailsOpenRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := richDetailsOpenRe.FindStringSubmatch(m)
		title := strings.TrimSpace(sub[1])
		if title == "" {
			return ""
		}
		return "**" + title + "**\n"
	})
	return richDetailsTagRe.ReplaceAllString(s, "")
}

// capRichLength cuts s to at most max runes at a paragraph (or line, or word)
// boundary and appends an ellipsis. A trailing footer paragraph wrapped in
// backticks (the reply statusline) is kept intact.
func capRichLength(s string, max int) string {
	if len([]rune(s)) <= max {
		return s
	}
	body, footer := s, ""
	if i := strings.LastIndex(s, "\n\n"); i >= 0 {
		tail := strings.TrimSpace(s[i:])
		if len([]rune(tail)) < 200 && strings.HasPrefix(tail, "`") && strings.HasSuffix(tail, "`") {
			body, footer = s[:i], "\n\n"+tail
		}
	}
	limit := max - len([]rune(footer)) - 3
	if limit < 1 {
		limit = 1
	}
	rs := []rune(body)
	if len(rs) <= limit {
		return body + footer
	}
	cut := string(rs[:limit])
	for _, sep := range []string{"\n\n", "\n", " "} {
		if i := strings.LastIndex(cut, sep); i > len(cut)*6/10 {
			cut = cut[:i]
			break
		}
	}
	return strings.TrimRight(cut, " \n") + "\n\n…" + footer
}
