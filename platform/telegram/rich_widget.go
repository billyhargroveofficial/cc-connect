package telegram

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	telegramWidgetMaxHTMLBytes     = 32768
	telegramWidgetMaxZlibBytes     = 4096
	telegramWidgetMaxStateDataBytes = 1024
)

type widgetSender interface {
	SendWidget(ctx context.Context, params *tgbot.SendWidgetParams) (*models.Message, error)
}

type widgetQueryAnswerer interface {
	AnswerWidgetQuery(ctx context.Context, params *tgbot.AnswerWidgetQueryParams) (bool, error)
}

var (
	_ widgetSender        = (*tgbot.Bot)(nil)
	_ widgetQueryAnswerer = (*tgbot.Bot)(nil)
)

type parsedTelegramWidget struct {
	HTML         string
	Width        int
	Height       int
	AllowQueries bool
	Caption      string
	PublicData   string
	ChatData     string
}

// extractTelegramWidgets extracts ```telegram-widget ... ``` (or ~~~) fenced
// blocks from content, returning the remaining markdown text and parsed widgets.
func extractTelegramWidgets(content string) (string, []parsedTelegramWidget) {
	if !strings.Contains(content, "telegram-widget") {
		return content, nil
	}
	lines := strings.Split(content, "\n")
	var remaining []string
	var widgets []parsedTelegramWidget

	i := 0
	for i < len(lines) {
		fenceChar, fenceLen, info, ok := parseFenceOpen(lines[i])
		if ok && isTelegramWidgetInfo(info) {
			attrStr := strings.TrimSpace(strings.TrimPrefix(info, "telegram-widget"))
			var body []string
			j := i + 1
			closed := false
			for j < len(lines) {
				if isFenceClose(lines[j], fenceChar, fenceLen) {
					closed = true
					break
				}
				body = append(body, lines[j])
				j++
			}
			if closed {
				var w parsedTelegramWidget
				parseWidgetFenceAttrs(attrStr, &w)
				w.HTML = strings.TrimSpace(strings.Join(body, "\n"))
				widgets = append(widgets, w)
				i = j + 1
				continue
			}
		}
		remaining = append(remaining, lines[i])
		i++
	}

	if len(widgets) == 0 {
		return content, nil
	}
	cleaned := collapseExtraBlankLines(strings.TrimSpace(strings.Join(remaining, "\n")))
	return cleaned, widgets
}

func parseFenceOpen(line string) (byte, int, string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func isFenceClose(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isTelegramWidgetInfo(info string) bool {
	if info == "telegram-widget" {
		return true
	}
	if !strings.HasPrefix(info, "telegram-widget") {
		return false
	}
	next := rune(info[len("telegram-widget")])
	return unicode.IsSpace(next)
}

func parseWidgetFenceAttrs(s string, w *parsedTelegramWidget) {
	i := 0
	for i < len(s) {
		for i < len(s) && unicode.IsSpace(rune(s[i])) {
			i++
		}
		if i >= len(s) {
			break
		}
		keyStart := i
		for i < len(s) && s[i] != '=' && !unicode.IsSpace(rune(s[i])) {
			i++
		}
		key := strings.ToLower(s[keyStart:i])
		if i >= len(s) || s[i] != '=' {
			continue
		}
		i++ // skip '='
		if i >= len(s) {
			break
		}
		var val string
		if s[i] == '"' || s[i] == '\'' {
			quote := s[i]
			i++
			var sb strings.Builder
			for i < len(s) && s[i] != quote {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				sb.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == quote {
				i++
			}
			val = sb.String()
		} else {
			valStart := i
			for i < len(s) && !unicode.IsSpace(rune(s[i])) {
				i++
			}
			val = s[valStart:i]
		}

		switch key {
		case "width":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				w.Width = n
			}
		case "height":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				w.Height = n
			}
		case "allow_queries":
			if b, err := strconv.ParseBool(val); err == nil {
				w.AllowQueries = b
			}
		case "caption":
			w.Caption = val
		case "public_data":
			w.PublicData = val
		case "chat_data":
			w.ChatData = val
		}
	}
}

func collapseExtraBlankLines(s string) string {
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}

// validateTelegramWidget enforces Telegram's documented limits before sending.
func validateTelegramWidget(w parsedTelegramWidget) error {
	if w.HTML == "" {
		return fmt.Errorf("widget HTML is empty")
	}
	if !utf8.ValidString(w.HTML) || strings.ContainsRune(w.HTML, 0) {
		return fmt.Errorf("widget HTML must be valid UTF-8 without NUL bytes")
	}
	if len(w.HTML) > telegramWidgetMaxHTMLBytes {
		return fmt.Errorf("widget HTML size %d exceeds %d bytes", len(w.HTML), telegramWidgetMaxHTMLBytes)
	}
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	if err != nil {
		return fmt.Errorf("zlib init: %w", err)
	}
	if _, err := zw.Write([]byte(w.HTML)); err != nil {
		_ = zw.Close()
		return fmt.Errorf("zlib write: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("zlib close: %w", err)
	}
	if buf.Len() > telegramWidgetMaxZlibBytes {
		return fmt.Errorf("widget compressed size %d exceeds %d zlib-9 bytes (raw %d bytes)", buf.Len(), telegramWidgetMaxZlibBytes, len(w.HTML))
	}
	if w.PublicData != "" {
		if !utf8.ValidString(w.PublicData) || strings.ContainsRune(w.PublicData, 0) || len(w.PublicData) > telegramWidgetMaxStateDataBytes {
			return fmt.Errorf("widget public_data exceeds %d bytes or is invalid UTF-8", telegramWidgetMaxStateDataBytes)
		}
	}
	if w.ChatData != "" {
		if !utf8.ValidString(w.ChatData) || strings.ContainsRune(w.ChatData, 0) || len(w.ChatData) > telegramWidgetMaxStateDataBytes {
			return fmt.Errorf("widget chat_data exceeds %d bytes or is invalid UTF-8", telegramWidgetMaxStateDataBytes)
		}
	}
	return nil
}

// deliverWithWidgets extracts ```telegram-widget``` blocks and delivers prose
// and native widgets in private chats when rich_widgets is enabled. Returns true
// if widgets were found and handled.
func (r *richPlatform) deliverWithWidgets(ctx context.Context, rc replyContext, content string, replyToMessageID int) bool {
	if r == nil || !r.widgetsEnabled || rc.chatID <= 0 || rc.ephemeral {
		return false
	}
	remaining, widgets := extractTelegramWidgets(content)
	if len(widgets) == 0 {
		return false
	}

	remaining = r.prependDraftToolsIfNeeded(rc, remaining)
	sentProse := false
	if strings.TrimSpace(remaining) != "" {
		if r.sendRich(ctx, rc, remaining, replyToMessageID) != nil {
			sentProse = true
		} else {
			if replyToMessageID != 0 {
				if err := r.Platform.Reply(ctx, rc, remaining); err == nil {
					sentProse = true
				}
			} else {
				if err := r.Platform.Send(ctx, rc, remaining); err == nil {
					sentProse = true
				}
			}
		}
	}

	bot, err := r.connectedBot("send widget")
	if err != nil {
		slog.Warn("telegram-rich: no connected bot for sendWidget", "error", err)
		return sentProse
	}
	sender, ok := bot.(widgetSender)
	if !ok {
		slog.Warn("telegram-rich: client lacks SendWidget", "bot_type", fmt.Sprintf("%T", bot))
		return sentProse
	}

	for i, w := range widgets {
		if err := validateTelegramWidget(w); err != nil {
			slog.Warn("telegram-rich: invalid telegram-widget block", "error", err, "index", i)
			r.sendRich(ctx, rc, fmt.Sprintf("⚠️ Виджет не отправлен: %s", err.Error()), 0)
			continue
		}
		params := &tgbot.SendWidgetParams{
			ChatID:          rc.chatID,
			MessageThreadID: rc.threadID,
			HTML:            w.HTML,
			Width:           w.Width,
			Height:          w.Height,
			PublicData:      w.PublicData,
			ChatData:        w.ChatData,
			Caption:         w.Caption,
			AllowQueries:    w.AllowQueries,
		}
		if !sentProse && i == 0 && replyToMessageID != 0 {
			params.ReplyParameters = &models.ReplyParameters{MessageID: replyToMessageID}
		}
		if _, err := sender.SendWidget(ctx, params); err != nil {
			slog.Warn("telegram-rich: SendWidget failed", "error", err, "html_len", len(w.HTML))
			r.sendRich(ctx, rc, fmt.Sprintf("⚠️ Telegram отклонил виджет: %v", err), 0)
		}
	}
	return true
}
