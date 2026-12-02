package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// ephemeralEditor abstracts Bot API 10.3+ EditEphemeralMessageText for testability.
// *tgbot.Bot satisfies this interface.
type ephemeralEditor interface {
	EditEphemeralMessageText(ctx context.Context, params *tgbot.EditEphemeralMessageTextParams) (bool, error)
}

var _ ephemeralEditor = (*tgbot.Bot)(nil)

type commandDeleter interface {
	DeleteMyCommands(ctx context.Context, params *tgbot.DeleteMyCommandsParams) (bool, error)
}

var _ commandDeleter = (*tgbot.Bot)(nil)

// ephemeralPreviewHandle tracks an editable ephemeral message in a group chat.
type ephemeralPreviewHandle struct {
	chatID             int64
	threadID           int
	receiverUserID     int64
	ephemeralMessageID int
}

const (
	ephemeralPlaceholderText = "⏳ Думаю…"
	ephemeralAskUsageHint    = "Использование: /ask <вопрос>"
	ephemeralTLDRPrompt      = "Сделай краткое структурированное саммари последних сообщений в этом чате."
)

func parseEphemeralCommands(raw string) ([]string, map[string]bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var list []string
	set := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		cmd := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "/")))
		cmd = sanitizeTelegramCommand(cmd)
		if cmd == "" || set[cmd] {
			continue
		}
		set[cmd] = true
		list = append(list, cmd)
	}
	return list, set
}

func ephemeralCommandDescription(cmd string) string {
	switch cmd {
	case "ask":
		return truncateTelegramBotDescription("Спросить приватно (видишь только ты)")
	case "tldr":
		return truncateTelegramBotDescription("Саммари чата (видишь только ты)")
	default:
		return truncateTelegramBotDescription("Приватная команда /" + cmd)
	}
}

func (p *Platform) isEphemeralCommand(cmd string) bool {
	return p != nil && cmd != "" && p.ephemeralCmdSet[cmd]
}

func (p *Platform) effectiveEphemeralFrom() string {
	if p == nil {
		return ""
	}
	if p.ephemeralCommandsFrom != "" {
		return p.ephemeralCommandsFrom
	}
	return p.commandsFrom
}

func parseNumericAllowIDs(raw string) (ids []int64, wildcard bool) {
	seen := make(map[int64]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "*" {
			return nil, true
		}
		if id, err := strconv.ParseInt(part, 10, 64); err == nil && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, false
}

// parseBotCommand extracts a leading /command[@bot] and its arguments.
// If the command explicitly targets a different @botname, directed is false.
func parseBotCommand(text, botName string) (cmd, args string, directed bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	token := trimmed
	rest := ""
	if idx := strings.IndexAny(trimmed, " \t\r\n"); idx >= 0 {
		token = trimmed[:idx]
		rest = strings.TrimSpace(trimmed[idx+1:])
	}
	rawCmd := strings.TrimPrefix(token, "/")
	if at := strings.IndexByte(rawCmd, '@'); at >= 0 {
		target := rawCmd[at+1:]
		rawCmd = rawCmd[:at]
		if botName != "" && target != "" && !strings.EqualFold(target, botName) {
			return "", "", false
		}
	}
	cmd = strings.ToLower(strings.TrimSpace(rawCmd))
	if cmd == "" {
		return "", "", false
	}
	return cmd, rest, true
}

func buildEphemeralSessionKey(chatID int64, threadID int, userID int64) string {
	if threadID != 0 {
		return fmt.Sprintf("telegram:%d:%d:ephemeral:%d", chatID, threadID, userID)
	}
	return fmt.Sprintf("telegram:%d:ephemeral:%d", chatID, userID)
}

// sendEphemeralMessage sends a new ephemeral message visible only to receiverUserID.
// It never sends a public (non-ephemeral) fallback.
func sendEphemeralMessage(ctx context.Context, bot telegramBot, useRich bool, chatID int64, threadID int, receiverUserID int64, replyToEphemeralID int, rawText, richMD string, markup *models.InlineKeyboardMarkup) (*models.Message, error) {
	if receiverUserID == 0 {
		return nil, fmt.Errorf("telegram: ephemeral send requires non-zero receiverUserID")
	}
	ephParams := &models.EphemeralMessageParameters{ReceiverUserID: receiverUserID}
	var replyParams *models.ReplyParameters
	if replyToEphemeralID != 0 {
		replyParams = &models.ReplyParameters{EphemeralMessageID: replyToEphemeralID}
	}

	if useRich {
		if sender, ok := bot.(richSender); ok {
			md := richMD
			if strings.TrimSpace(md) == "" {
				md = rawText
			}
			var rm models.ReplyMarkup
			if markup != nil {
				rm = markup
			}
			sent, err := sender.SendRichMessage(ctx, &tgbot.SendRichMessageParams{
				ChatID:                     chatID,
				MessageThreadID:            threadID,
				EphemeralMessageParameters: ephParams,
				RichMessage:                models.InputRichMessage{Markdown: md},
				ReplyParameters:            replyParams,
				ReplyMarkup:                rm,
			})
			if err == nil {
				return sent, nil
			}
			slog.Warn("telegram: ephemeral SendRichMessage failed, falling back to ephemeral HTML", "error", err)
		}
	}

	html := core.MarkdownToSimpleHTML(rawText)
	var rm models.ReplyMarkup
	if markup != nil {
		rm = markup
	}
	params := &tgbot.SendMessageParams{
		ChatID:                     chatID,
		MessageThreadID:            threadID,
		EphemeralMessageParameters: ephParams,
		Text:                       html,
		ParseMode:                  models.ParseModeHTML,
		ReplyParameters:            replyParams,
		ReplyMarkup:                rm,
	}
	sent, err := bot.SendMessage(ctx, params)
	if err != nil && strings.Contains(err.Error(), "can't parse") {
		params.Text = rawText
		params.ParseMode = ""
		sent, err = bot.SendMessage(ctx, params)
	}
	if err != nil {
		return nil, fmt.Errorf("telegram: ephemeral send: %w", err)
	}
	return sent, nil
}

// deliverEphemeral edits rc.replyEphemeralID in place via EditEphemeralMessageText
// or sends a new ephemeral message with EphemeralMessageParameters.
// CRITICAL INVARIANT: never falls back to a public non-ephemeral message.
func deliverEphemeral(ctx context.Context, bot telegramBot, rc replyContext, useRich bool, rawText, richMD string, markup *models.InlineKeyboardMarkup) (*models.Message, error) {
	if !rc.ephemeral || rc.receiverUserID == 0 {
		return nil, fmt.Errorf("telegram: invalid ephemeral reply context")
	}
	if rc.replyEphemeralID != 0 {
		if editor, ok := bot.(ephemeralEditor); ok {
			if useRich {
				md := richMD
				if strings.TrimSpace(md) == "" {
					md = rawText
				}
				_, err := editor.EditEphemeralMessageText(ctx, &tgbot.EditEphemeralMessageTextParams{
					ChatID:             rc.chatID,
					ReceiverUserID:     rc.receiverUserID,
					EphemeralMessageID: rc.replyEphemeralID,
					RichMessage:        &models.InputRichMessage{Markdown: md},
					ReplyMarkup:        markup,
				})
				if err == nil || strings.Contains(err.Error(), "not modified") {
					return &models.Message{EphemeralMessageID: rc.replyEphemeralID}, nil
				}
				slog.Warn("telegram: ephemeral rich edit failed, trying ephemeral HTML edit", "error", err)
			}

			html := core.MarkdownToSimpleHTML(rawText)
			params := &tgbot.EditEphemeralMessageTextParams{
				ChatID:             rc.chatID,
				ReceiverUserID:     rc.receiverUserID,
				EphemeralMessageID: rc.replyEphemeralID,
				Text:               html,
				ParseMode:          models.ParseModeHTML,
				ReplyMarkup:        markup,
			}
			_, err := editor.EditEphemeralMessageText(ctx, params)
			if err == nil || strings.Contains(err.Error(), "not modified") {
				return &models.Message{EphemeralMessageID: rc.replyEphemeralID}, nil
			}
			if strings.Contains(err.Error(), "can't parse") {
				params.Text = rawText
				params.ParseMode = ""
				_, err2 := editor.EditEphemeralMessageText(ctx, params)
				if err2 == nil || strings.Contains(err2.Error(), "not modified") {
					return &models.Message{EphemeralMessageID: rc.replyEphemeralID}, nil
				}
				err = err2
			}
			slog.Warn("telegram: EditEphemeralMessageText failed, falling back to new ephemeral message", "error", err)
		}
	}

	return sendEphemeralMessage(ctx, bot, useRich, rc.chatID, rc.threadID, rc.receiverUserID, 0, rawText, richMD, markup)
}
