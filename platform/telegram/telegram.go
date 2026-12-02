package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

var telegramConvertAudioToOpus = core.ConvertAudioToOpus

func init() {
	core.RegisterPlatform("telegram", New)
}

type replyContext struct {
	chatID           int64
	threadID         int
	messageID        int
	ephemeral        bool
	receiverUserID   int64
	replyEphemeralID int
}

// settingsSetter abstracts Bot API 10.5 SetMySettings for testability.
// *tgbot.Bot satisfies this interface.
type settingsSetter interface {
	SetMySettings(ctx context.Context, params *tgbot.SetMySettingsParams) (bool, error)
}

var _ settingsSetter = (*tgbot.Bot)(nil)

// telegramBot abstracts the Telegram bot API methods for testability.
// *tgbot.Bot satisfies this interface.
type telegramBot interface {
	SendMessage(ctx context.Context, params *tgbot.SendMessageParams) (*models.Message, error)
	SendPhoto(ctx context.Context, params *tgbot.SendPhotoParams) (*models.Message, error)
	SendDocument(ctx context.Context, params *tgbot.SendDocumentParams) (*models.Message, error)
	SendVoice(ctx context.Context, params *tgbot.SendVoiceParams) (*models.Message, error)
	SendAudio(ctx context.Context, params *tgbot.SendAudioParams) (*models.Message, error)
	SendChatAction(ctx context.Context, params *tgbot.SendChatActionParams) (bool, error)
	EditMessageText(ctx context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error)
	DeleteMessage(ctx context.Context, params *tgbot.DeleteMessageParams) (bool, error)
	AnswerCallbackQuery(ctx context.Context, params *tgbot.AnswerCallbackQueryParams) (bool, error)
	SetMyCommands(ctx context.Context, params *tgbot.SetMyCommandsParams) (bool, error)
	GetFile(ctx context.Context, params *tgbot.GetFileParams) (*models.File, error)
	FileDownloadLink(f *models.File) string
	SetMessageReaction(ctx context.Context, params *tgbot.SetMessageReactionParams) (bool, error)
}

type backoffTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type typingTicker interface {
	C() <-chan time.Time
	Stop()
}

type retryCause int

const (
	retryCauseInitialConnectFailure retryCause = iota
	retryCauseReconnectFailure
	retryCauseConnectionLost
)

type retryLoopError struct {
	cause retryCause
	err   error
}

func (e *retryLoopError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *retryLoopError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type stdlibBackoffTimer struct {
	*time.Timer
}

func (t *stdlibBackoffTimer) C() <-chan time.Time { return t.Timer.C }

type stdlibTypingTicker struct {
	*time.Ticker
}

func (t *stdlibTypingTicker) C() <-chan time.Time { return t.Ticker.C }

// botFactory creates a bot, returns it plus self user info and a blocking poll function.
type botFactory func(token string, onUpdate func(context.Context, *models.Update), httpClient *http.Client) (telegramBot, *models.User, func(context.Context), error)

type Platform struct {
	token                 string
	allowFrom             string
	groupReplyAll         bool
	shareSessionInChannel bool
	enableReactions       bool
	progressStyle         string // "legacy" | "compact" — telegram has no rich card, so "card" is mapped to "compact"
	chatLog               *chatLog
	noCommandMenu         bool   // command_menu = false
	mentionOnly           bool   // mention_only = true: only @botname wakes the bot in groups
	commandsFrom          string // commands_from: only these user IDs may run /commands; others are dropped silently
	ephemeralCommandsFrom string // ephemeral_commands_from: restricts ephemeral_commands (falls back to commands_from)
	topicSidebar          bool   // topic_sidebar = true: enable topics + sidebar via SetMySettings (Bot API 10.5)
	ephemeralCommands     []string
	ephemeralCmdSet       map[string]bool
	preferRichEphemeral   bool
	onGenerationStopped   func(chatID int64, threadID int, draftID int)
	httpClient            *http.Client

	mu                  sync.RWMutex
	bot                 telegramBot
	selfUser            *models.User
	handler             core.MessageHandler
	lifecycleHandler    core.PlatformLifecycleHandler
	cancel              context.CancelFunc
	stopping            bool
	generation          uint64
	unavailableNotified bool
	everConnected       bool
	newBot              botFactory
	newBackoffTimer     func(time.Duration) backoffTimer
	newTypingTicker     func(time.Duration) typingTicker
}

const (
	initialReconnectBackoff = time.Second
	maxReconnectBackoff     = 30 * time.Second
	stableConnectionWindow  = 10 * time.Second
)

func New(opts map[string]any) (core.Platform, error) {
	token, _ := opts["token"].(string)
	if token == "" {
		return nil, fmt.Errorf("telegram: token is required")
	}
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom("telegram", allowFrom)

	// Build HTTP client with optional proxy support.
	// Timeout must exceed the server-side long-poll duration (pollTimeout − 1s = 59s)
	// to avoid the HTTP client racing with Telegram's response. 90s gives 30s headroom.
	httpClient := &http.Client{Timeout: 90 * time.Second}
	if proxyURL, _ := opts["proxy"].(string); proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("telegram: invalid proxy URL %q: %w", proxyURL, err)
		}
		proxyUser, _ := opts["proxy_username"].(string)
		proxyPass, _ := opts["proxy_password"].(string)
		if proxyUser != "" {
			u.User = url.UserPassword(proxyUser, proxyPass)
		}
		httpClient.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
		slog.Info("telegram: using proxy", "proxy", u.Host, "auth", proxyUser != "")
	}

	groupReplyAll, _ := opts["group_reply_all"].(bool)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	enableReactions, _ := opts["enable_reactions"].(bool)

	// Default to "compact" so streaming edits work out of the box. Telegram has
	// no rich card UI, so "card" is normalized to "compact". Users can opt out
	// via progress_style = "legacy" to restore the old "send full text once"
	// behavior.
	progressStyle := "compact"
	if v, ok := opts["progress_style"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "":
			// keep default
		case "legacy":
			progressStyle = "legacy"
		case "compact", "card":
			progressStyle = "compact"
		default:
			return nil, fmt.Errorf("telegram: invalid progress_style %q (want legacy, compact, or card)", v)
		}
	}

	chatLog, err := newChatLog(opts)
	if err != nil {
		return nil, err
	}

	noCommandMenu := false
	if v, ok := opts["command_menu"].(bool); ok {
		noCommandMenu = !v
	}

	mentionOnly, _ := opts["mention_only"].(bool)
	commandsFrom, _ := opts["commands_from"].(string)
	ephemeralCommandsFrom, _ := opts["ephemeral_commands_from"].(string)
	topicSidebar, _ := opts["topic_sidebar"].(bool)
	ephRaw, _ := opts["ephemeral_commands"].(string)
	ephemeralCommands, ephemeralCmdSet := parseEphemeralCommands(ephRaw)

	return &Platform{
		mentionOnly:           mentionOnly,
		commandsFrom:          strings.TrimSpace(commandsFrom),
		ephemeralCommandsFrom: strings.TrimSpace(ephemeralCommandsFrom),
		topicSidebar:          topicSidebar,
		ephemeralCommands:     ephemeralCommands,
		ephemeralCmdSet:       ephemeralCmdSet,
		chatLog:               chatLog,
		noCommandMenu:         noCommandMenu,
		token:                 token,
		allowFrom:             allowFrom,
		groupReplyAll:         groupReplyAll,
		shareSessionInChannel: shareSessionInChannel,
		enableReactions:       enableReactions,
		progressStyle:         progressStyle,
		httpClient:            httpClient,
	}, nil
}

func (p *Platform) Name() string { return "telegram" }

// ProgressStyle reports the streaming-progress style for this platform.
//
// Telegram supports MessageUpdater.UpdateMessage, so we default to "compact"
// to enable progressive edits of long agent responses. Without this, the
// engine falls back to legacy mode and sends the entire reply (which can be
// 30k+ characters) in one final p.Send — users perceive it as "spinner spins
// for minutes, then a wall of text appears".
//
// To restore the old single-send behavior set progress_style = "legacy" in
// the platform options.
func (p *Platform) ProgressStyle() string {
	if p == nil || p.progressStyle == "" {
		return "compact"
	}
	return p.progressStyle
}

func (p *Platform) Start(handler core.MessageHandler) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopping {
		return fmt.Errorf("telegram: platform stopped")
	}
	if p.newBot == nil {
		p.newBot = defaultNewBot
	}
	if p.newBackoffTimer == nil {
		p.newBackoffTimer = func(d time.Duration) backoffTimer {
			return &stdlibBackoffTimer{Timer: time.NewTimer(d)}
		}
	}
	if p.newTypingTicker == nil {
		p.newTypingTicker = func(d time.Duration) typingTicker {
			return &stdlibTypingTicker{Ticker: time.NewTicker(d)}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.handler = handler
	p.cancel = cancel
	p.bot = nil
	p.selfUser = nil

	go p.connectLoop(ctx)
	return nil
}

func (p *Platform) SetLifecycleHandler(h core.PlatformLifecycleHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lifecycleHandler = h
}

func defaultNewBot(token string, onUpdate func(context.Context, *models.Update), httpClient *http.Client) (telegramBot, *models.User, func(context.Context), error) {
	handler := func(ctx context.Context, b *tgbot.Bot, update *models.Update) {
		onUpdate(ctx, update)
	}
	opts := []tgbot.Option{
		tgbot.WithDefaultHandler(handler),
		tgbot.WithNotAsyncHandlers(),
	}
	if httpClient != nil {
		opts = append(opts, tgbot.WithHTTPClient(60*time.Second, httpClient))
	}
	b, err := tgbot.New(token, opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	me, err := b.GetMeLegacy(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("getMe: %w", err)
	}

	// Start at the oldest unconfirmed update so reconnects preserve the backlog.
	return b, me, b.Start, nil
}

func (p *Platform) connectLoop(ctx context.Context) {
	backoff := initialReconnectBackoff

	for {
		if ctx.Err() != nil || p.isStopping() {
			return
		}

		startedAt := time.Now()
		err := p.runConnection(ctx)
		if ctx.Err() != nil || p.isStopping() {
			return
		}

		wait := backoff
		if time.Since(startedAt) >= stableConnectionWindow {
			wait = initialReconnectBackoff
			backoff = initialReconnectBackoff
		} else if backoff < maxReconnectBackoff {
			backoff *= 2
			if backoff > maxReconnectBackoff {
				backoff = maxReconnectBackoff
			}
		}

		if err != nil {
			cause := retryCauseReconnectFailure
			if retryErr, ok := err.(*retryLoopError); ok {
				cause = retryErr.cause
			}
			slog.Warn(retryLogMessage(cause), "error", err, "backoff", wait)
			if cause == retryCauseInitialConnectFailure || cause == retryCauseReconnectFailure {
				p.notifyUnavailable(err)
			}
		}

		timer := p.makeBackoffTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

func (p *Platform) runConnection(ctx context.Context) error {
	factory := p.getNewBot()
	b, me, startPoll, err := factory(p.token, p.processUpdate, p.httpClient)
	if err != nil {
		cause := retryCauseInitialConnectFailure
		if p.hasEverConnected() {
			cause = retryCauseReconnectFailure
		}
		return &retryLoopError{
			cause: cause,
			err:   fmt.Errorf("telegram: connect failed: %w", err),
		}
	}
	if ctx.Err() != nil || p.isStopping() {
		return nil
	}

	gen, ok := p.publishBot(b, me)
	if !ok {
		return nil
	}

	slog.Info("telegram: connected", "bot", me.Username)
	p.applyBotSettings(ctx, b)
	p.emitReady(gen)

	// Start polling — blocks until ctx is cancelled or connection drops.
	startPoll(ctx)

	p.clearBot(gen, b)
	return nil
}

func (p *Platform) applyBotSettings(ctx context.Context, b telegramBot) {
	if !p.topicSidebar {
		return
	}
	setter, ok := b.(settingsSetter)
	if !ok {
		slog.Debug("telegram: client lacks SetMySettings, skipping topic_sidebar")
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t := true
	_, err := setter.SetMySettings(reqCtx, &tgbot.SetMySettingsParams{
		HasTopicsEnabled:          &t,
		AllowsUsersToCreateTopics: &t,
		HasTopicSidebar:           &t,
	})
	if err != nil {
		slog.Warn("telegram: setMySettings failed", "error", err)
		return
	}
	slog.Info("telegram: bot topic_sidebar settings applied")
}

func (p *Platform) processUpdate(ctx context.Context, update *models.Update) {
	if update.CallbackQuery != nil {
		p.handleCallbackQuery(ctx, update.CallbackQuery)
		return
	}
	if update.WidgetQuery != nil {
		p.handleWidgetQuery(ctx, update.WidgetQuery)
		return
	}
	if update.StoppedMessageGeneration != nil {
		p.handleStoppedMessageGeneration(ctx, update.StoppedMessageGeneration)
		return
	}

	if update.Message == nil {
		return
	}
	p.handleMessage(ctx, update.Message)
}

func (p *Platform) handleWidgetQuery(ctx context.Context, q *models.WidgetQuery) {
	if q == nil {
		return
	}
	chatID := q.From.ID
	var chatType models.ChatType
	chatTitle := ""
	if q.Chat != nil && q.Chat.ID != 0 {
		chatID = q.Chat.ID
		chatType = q.Chat.Type
		chatTitle = q.Chat.Title
	}
	if !p.chatLog.chatAllowed(chatID) {
		slog.Debug("telegram: widget_query from chat outside allow_chats", "chat", chatID)
		return
	}
	userID := strconv.FormatInt(q.From.ID, 10)
	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: widget_query from unauthorized user", "user", userID)
		return
	}

	if bot, err := p.connectedBot("answer widget query"); err == nil {
		if answerer, ok := bot.(widgetQueryAnswerer); ok {
			ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if _, err := answerer.AnswerWidgetQuery(ackCtx, &tgbot.AnswerWidgetQueryParams{
				WidgetQueryID: q.ID,
				Data:          "ok",
			}); err != nil {
				slog.Debug("telegram: answerWidgetQuery failed", "error", err)
			}
			cancel()
		}
	}

	data := strings.TrimSpace(q.Data)
	if data == "" {
		return
	}
	handler := p.messageHandler()
	if handler == nil {
		return
	}
	userName := q.From.Username
	if userName == "" {
		userName = strings.TrimSpace(q.From.FirstName + " " + q.From.LastName)
	}
	if chatType == models.ChatTypeGroup || chatType == models.ChatTypeSupergroup {
		return
	}
	sessionKey := p.buildSessionKey(chatID, 0, q.From.ID)
	channelKey := buildChannelKey(chatID, 0)
	rctx := replyContext{chatID: chatID, threadID: 0, messageID: q.MessageID}

	slog.Info("telegram: widget_query received", "chat", chatID, "user", userID, "msg_id", q.MessageID, "data_len", len(data))
	handler(p, &core.Message{
		SessionKey: sessionKey,
		Platform:   "telegram",
		UserID:     userID,
		UserName:   userName,
		ChatName:   chatTitle,
		Content:    fmt.Sprintf("[telegram-widget action message_id=%d]: %s", q.MessageID, data),
		ChannelKey: channelKey,
		ReplyCtx:   rctx,
	})
}

func (p *Platform) handleStoppedMessageGeneration(_ context.Context, stopped *models.MessageGenerationStopped) {
	if stopped == nil {
		return
	}
	if !p.chatLog.chatAllowed(stopped.Chat.ID) {
		slog.Debug("telegram: stopped_message_generation from chat outside allow_chats", "chat", stopped.Chat.ID)
		return
	}
	userID := "0"
	if stopped.Chat.ID > 0 {
		userID = strconv.FormatInt(stopped.Chat.ID, 10)
	}
	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: stopped_message_generation from unauthorized user", "user", userID, "chat", stopped.Chat.ID)
		return
	}
	if p.onGenerationStopped != nil {
		p.onGenerationStopped(stopped.Chat.ID, stopped.MessageThreadID, stopped.DraftID)
	}
	isGroup := stopped.Chat.Type == models.ChatTypeGroup || stopped.Chat.Type == models.ChatTypeSupergroup
	threadID := 0
	if stopped.Chat.IsForum || !isGroup {
		threadID = stopped.MessageThreadID
	}
	userName := stopped.Chat.Username
	if userName == "" {
		userName = strings.TrimSpace(stopped.Chat.FirstName + " " + stopped.Chat.LastName)
	}
	sessionUserID := stopped.Chat.ID
	sessionKey := p.buildSessionKey(stopped.Chat.ID, threadID, sessionUserID)
	channelKey := buildChannelKey(stopped.Chat.ID, threadID)
	rctx := replyContext{chatID: stopped.Chat.ID, threadID: threadID}

	handler := p.messageHandler()
	if handler == nil {
		return
	}
	slog.Info("telegram: stopped_message_generation received, dispatching /stop", "chat", stopped.Chat.ID, "thread", threadID, "draft_id", stopped.DraftID)
	handler(p, &core.Message{
		SessionKey: sessionKey,
		Platform:   "telegram",
		UserID:     userID,
		UserName:   userName,
		ChatName:   stopped.Chat.Title,
		Content:    "/stop",
		ChannelKey: channelKey,
		ReplyCtx:   rctx,
	})
}

func (p *Platform) handleMessage(ctx context.Context, msg *models.Message) {
	// Telegram may deliver unconfirmed messages from before this process started.
	if msg.From == nil {
		return
	}

	userName := msg.From.Username
	if userName == "" {
		userName = strings.TrimSpace(msg.From.FirstName + " " + msg.From.LastName)
	}

	// Use MessageThreadID only when it meaningfully isolates a sub-session:
	//  - Forum groups (IsForum=true): Topics feature — thread ID is the topic ID.
	//  - Non-group chats (private, channel): thread ID is safe to use since
	//    there are no "reply threads" that would accidentally fragment sessions.
	// Regular groups (IsForum=false): thread replies produce a non-zero
	// MessageThreadID, but using it would split an existing session each time
	// a user replies to a specific message — so we ignore it there.
	isGroup := msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup
	threadID := 0
	if msg.Chat.IsForum || !isGroup {
		threadID = msg.MessageThreadID
	}
	sessionKey := p.buildSessionKey(msg.Chat.ID, threadID, msg.From.ID)
	channelKey := buildChannelKey(msg.Chat.ID, threadID)

	if !p.chatLog.chatAllowed(msg.Chat.ID) {
		slog.Debug("telegram: message from chat outside allow_chats", "chat", msg.Chat.ID)
		return
	}

	userID := strconv.FormatInt(msg.From.ID, 10)
	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: message from unauthorized user", "user", userID)
		return
	}

	if msg.RichMessage != nil {
		richMsg := *msg
		// Mention and command checks below read Text.
		richMsg.Text, _ = incomingRichContent(richMsg.RichMessage)
		msg = &richMsg
	}
	chatName := ""
	if isGroup {
		chatName = msg.Chat.Title
	}
	botName := p.botUsername()

	// Bot API 10.3+ ephemeral messages: never log into chatLog, bypass
	// mention_only for configured ephemeral_commands (respecting
	// ephemeral_commands_from, falling back to commands_from), isolate session
	// per user, and send an immediate ephemeral placeholder.
	if msg.EphemeralMessageID != 0 {
		if p.chatLog.ignored(msg.From.ID) {
			slog.Info("telegram: ephemeral message from ignored user dropped", "chat", msg.Chat.ID, "user", msg.From.ID)
			return
		}
		cmd, args, cmdDirected := parseBotCommand(msg.Text, botName)
		if p.isEphemeralCommand(cmd) {
			if !cmdDirected {
				return
			}
			if allow := p.effectiveEphemeralFrom(); allow != "" && !core.AllowList(allow, userID) {
				slog.Info("telegram: ephemeral command from unauthorized user dropped", "chat", msg.Chat.ID, "user", msg.From.ID, "cmd", cmd)
				return
			}
		} else {
			directed := !isGroup || p.groupReplyAll || p.isDirectedAtBot(msg)
			if !directed {
				slog.Debug("telegram: ephemeral group message not directed at bot", "chat", msg.Chat.ID)
				return
			}
			if p.commandsFrom != "" && isCommand(msg) && !core.AllowList(p.commandsFrom, userID) {
				slog.Info("telegram: ephemeral command from non-admin dropped", "chat", msg.Chat.ID, "user", msg.From.ID)
				return
			}
			if p.ephemeralCommandsFrom != "" && !core.AllowList(p.ephemeralCommandsFrom, userID) {
				slog.Info("telegram: ephemeral message from unauthorized user dropped", "chat", msg.Chat.ID, "user", msg.From.ID)
				return
			}
		}

		content := stripBotMention(msg.Text, botName)
		switch cmd {
		case "ask":
			if strings.TrimSpace(args) == "" {
				if bot, err := p.connectedBot("ephemeral ask usage"); err == nil {
					if _, err := sendEphemeralMessage(ctx, bot, p.preferRichEphemeral, msg.Chat.ID, threadID, msg.From.ID, msg.EphemeralMessageID, ephemeralAskUsageHint, ephemeralAskUsageHint, nil); err != nil {
						slog.Warn("telegram: send ephemeral usage hint failed", "error", err)
					}
				}
				return
			}
			content = strings.TrimSpace(args)
		case "tldr":
			content = ephemeralTLDRPrompt
			if strings.TrimSpace(args) != "" {
				content += "\n" + strings.TrimSpace(args)
			}
		}
		if strings.TrimSpace(content) == "" {
			return
		}

		replyEphID := 0
		if bot, err := p.connectedBot("ephemeral placeholder"); err == nil {
			if sent, err := sendEphemeralMessage(ctx, bot, p.preferRichEphemeral, msg.Chat.ID, threadID, msg.From.ID, msg.EphemeralMessageID, ephemeralPlaceholderText, ephemeralPlaceholderText, nil); err != nil {
				slog.Warn("telegram: ephemeral placeholder send failed", "error", err)
			} else if sent != nil {
				replyEphID = sent.EphemeralMessageID
				if replyEphID == 0 {
					replyEphID = sent.ID
				}
			}
		}

		ephSessionKey := buildEphemeralSessionKey(msg.Chat.ID, threadID, msg.From.ID)
		ephRctx := replyContext{
			chatID:           msg.Chat.ID,
			threadID:         threadID,
			messageID:        msg.ID,
			ephemeral:        true,
			receiverUserID:   msg.From.ID,
			replyEphemeralID: replyEphID,
		}
		p.dispatchMessage(&core.Message{
			SessionKey: ephSessionKey,
			Platform:   "telegram",
			UserID:     userID,
			UserName:   userName,
			ChatName:   chatName,
			Content:    content,
			MessageID:  strconv.Itoa(msg.EphemeralMessageID),
			ChannelKey: channelKey,
			ReplyCtx:   ephRctx,
		}, msg)
		return
	}

	directed := !isGroup || p.groupReplyAll || p.isDirectedAtBot(msg)
	p.chatLog.record(msg, userName, directed)
	if !directed {
		slog.Debug("telegram: group message not directed at bot", "chat", msg.Chat.ID)
		return
	}
	if p.commandsFrom != "" && isCommand(msg) && !core.AllowList(p.commandsFrom, userID) {
		slog.Info("telegram: command from non-admin dropped", "chat", msg.Chat.ID, "user", msg.From.ID)
		return
	}
	if p.chatLog.ignored(msg.From.ID) {
		slog.Info("telegram: message from ignored user dropped", "chat", msg.Chat.ID, "user", msg.From.ID)
		return
	}

	rctx := replyContext{chatID: msg.Chat.ID, threadID: threadID, messageID: msg.ID}
	if p.enableReactions {
		go p.reactToMessage(ctx, msg.Chat.ID, msg.ID, "⚡")
	}

	if msg.RichMessage != nil {
		text, photos := incomingRichContent(msg.RichMessage)
		richMsg := &core.Message{
			SessionKey: sessionKey, Platform: "telegram", UserID: userID, UserName: userName, ChatName: chatName,
			Content:   stripBotMention(text, botName),
			MessageID: strconv.Itoa(msg.ID), ChannelKey: channelKey, ReplyCtx: rctx,
		}
		for _, photo := range photos {
			imgData, err := p.downloadFile(photo.FileID)
			if err != nil {
				slog.Error("telegram: download rich photo failed", "error", err)
				return
			}

			richMsg.Images = append(richMsg.Images, core.ImageAttachment{MimeType: "image/jpeg", Data: imgData})
		}
		if richMsg.Content != "" || len(richMsg.Images) > 0 {
			p.dispatchMessage(richMsg, msg)
		}
		return
	}

	if len(msg.Photo) > 0 {
		best := msg.Photo[len(msg.Photo)-1]
		imgData, err := p.downloadFile(best.FileID)
		if err != nil {
			slog.Error("telegram: download photo failed", "error", err)
			return
		}
		caption := stripBotMention(msg.Caption, botName)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    caption,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Images:     []core.ImageAttachment{{MimeType: "image/jpeg", Data: imgData}},
			ReplyCtx:   rctx,
		}, msg)
		return
	}

	if msg.Voice != nil {
		slog.Debug("telegram: voice received", "user", userName, "duration", msg.Voice.Duration)
		audioData, err := p.downloadFile(msg.Voice.FileID)
		if err != nil {
			slog.Error("telegram: download voice failed", "error", err)
			return
		}
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Audio: &core.AudioAttachment{
				MimeType: msg.Voice.MimeType,
				Data:     audioData,
				Format:   "ogg",
				Duration: msg.Voice.Duration,
			},
			ReplyCtx: rctx,
		}, msg)
		return
	}

	if msg.Audio != nil {
		slog.Debug("telegram: audio file received", "user", userName)
		audioData, err := p.downloadFile(msg.Audio.FileID)
		if err != nil {
			slog.Error("telegram: download audio failed", "error", err)
			return
		}
		format := "mp3"
		if msg.Audio.MimeType != "" {
			parts := strings.SplitN(msg.Audio.MimeType, "/", 2)
			if len(parts) == 2 {
				format = parts[1]
			}
		}
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Audio: &core.AudioAttachment{
				MimeType: msg.Audio.MimeType,
				Data:     audioData,
				Format:   format,
				Duration: msg.Audio.Duration,
			},
			ReplyCtx: rctx,
		}, msg)
		return
	}

	if msg.Document != nil {
		slog.Info("telegram: document received", "user", userName, "file_name", msg.Document.FileName, "mime", msg.Document.MimeType, "file_id", msg.Document.FileID)
		fileData, err := p.downloadFile(msg.Document.FileID)
		if err != nil {
			slog.Error("telegram: download document failed", "error", err)
			return
		}
		caption := stripBotMention(msg.Caption, botName)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    caption,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Files:      []core.FileAttachment{{MimeType: msg.Document.MimeType, Data: fileData, FileName: msg.Document.FileName}},
			ReplyCtx:   rctx,
		}, msg)
		return
	}

	if msg.Location != nil {
		slog.Info("telegram: location received", "user", userName, "latitude", msg.Location.Latitude, "longitude", msg.Location.Longitude)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Location: &core.LocationAttachment{
				Latitude:             msg.Location.Latitude,
				Longitude:            msg.Location.Longitude,
				HorizontalAccuracy:   msg.Location.HorizontalAccuracy,
				LivePeriod:           msg.Location.LivePeriod,
				Heading:              msg.Location.Heading,
				ProximityAlertRadius: msg.Location.ProximityAlertRadius,
			},
			ReplyCtx: rctx,
		}, msg)
		return
	}
	if msg.Text == "" {
		return
	}

	text := stripBotMention(msg.Text, botName)
	slog.Debug("telegram: message received", "user", userName, "chat", msg.Chat.ID)
	p.dispatchMessage(&core.Message{
		SessionKey: sessionKey, Platform: "telegram",
		UserID: userID, UserName: userName, ChatName: chatName,
		Content:    text,
		MessageID:  strconv.Itoa(msg.ID),
		ChannelKey: channelKey,
		ReplyCtx:   rctx,
	}, msg)
}

func (p *Platform) dispatchMessage(msg *core.Message, tgMsg *models.Message) {
	p.attachImages(msg, tgMsg)
	// Enrich with platform-specific context (reply quotes, location text, etc.)
	var extras []string
	if replyText := enrichReplyContent(tgMsg); replyText != "" {
		extras = append(extras, replyText)
	}
	if t := p.chatLog.replyTranscript(tgMsg); t != "" {
		extras = append(extras, t)
	}
	if locText := enrichLocation(msg); locText != "" {
		extras = append(extras, locText)
	}
	// Inline text_link entities: rewrite "label" → "[label](url)" so the agent
	// receives the URL. Telegram drops the href when forwarding plain text (#1207).
	msg.Content = enrichTextLinks(msg.Content, tgMsg.Entities)
	if tgMsg.Caption != "" {
		msg.Content = enrichTextLinks(msg.Content, tgMsg.CaptionEntities)
	}
	if rc, ok := msg.ReplyCtx.(replyContext); ok && rc.ephemeral {
		if ephCtx := p.chatLog.ephemeralContext(tgMsg.Chat.ID); ephCtx != "" {
			extras = append([]string{ephCtx}, extras...)
		}
	} else if pending := p.chatLog.takePending(tgMsg.Chat.ID); pending != "" {
		extras = append([]string{pending}, extras...)
	}
	if len(extras) > 0 {
		msg.ExtraContent = strings.Join(extras, "\n")
	}

	handler := p.messageHandler()
	if handler == nil {
		return
	}
	handler(p, msg)
}

func (p *Platform) messageHandler() core.MessageHandler {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handler
}

// reactToMessage sets an emoji reaction on a Telegram message.
// It is called asynchronously so it never blocks the message dispatch path.
func (p *Platform) reactToMessage(ctx context.Context, chatID int64, messageID int, emoji string) {
	bot, err := p.connectedBot("react")
	if err != nil {
		return
	}
	if _, err := bot.SetMessageReaction(ctx, &tgbot.SetMessageReactionParams{
		ChatID:    chatID,
		MessageID: messageID,
		Reaction: []models.ReactionType{{
			Type:              models.ReactionTypeTypeEmoji,
			ReactionTypeEmoji: &models.ReactionTypeEmoji{Emoji: emoji},
		}},
	}); err != nil {
		slog.Debug("telegram: set reaction failed", "error", err)
	}
}

func (p *Platform) buildSessionKey(chatID int64, threadID int, userID int64) string {
	if p.shareSessionInChannel {
		if threadID != 0 {
			return fmt.Sprintf("telegram:%d:%d", chatID, threadID)
		}
		return fmt.Sprintf("telegram:%d", chatID)
	}
	if threadID != 0 {
		return fmt.Sprintf("telegram:%d:%d:%d", chatID, threadID, userID)
	}
	return fmt.Sprintf("telegram:%d:%d", chatID, userID)
}

func buildChannelKey(chatID int64, threadID int) string {
	if threadID != 0 {
		return fmt.Sprintf("%d:%d", chatID, threadID)
	}
	return strconv.FormatInt(chatID, 10)
}

func stripBotMention(text, botName string) string {
	if botName == "" {
		return text
	}
	text = strings.ReplaceAll(text, "@"+botName, "")
	return strings.TrimSpace(text)
}

func (p *Platform) getNewBot() botFactory {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.newBot
}

func (p *Platform) makeBackoffTimer(d time.Duration) backoffTimer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.newBackoffTimer(d)
}

func (p *Platform) isStopping() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stopping
}

func (p *Platform) publishBot(b telegramBot, me *models.User) (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopping {
		return 0, false
	}
	p.generation++
	p.bot = b
	p.selfUser = me
	return p.generation, true
}

func (p *Platform) emitReady(gen uint64) {
	p.mu.RLock()
	if p.stopping || p.generation != gen || p.bot == nil {
		p.mu.RUnlock()
		return
	}
	handler := p.lifecycleHandler
	p.mu.RUnlock()
	p.markReady()

	if handler != nil {
		handler.OnPlatformReady(p)
	}
}

func (p *Platform) clearBot(gen uint64, b telegramBot) {
	notify := false
	p.mu.Lock()
	if p.bot == b && p.generation == gen {
		p.bot = nil
		p.selfUser = nil
		notify = !p.stopping
	}
	p.mu.Unlock()

	if notify {
		p.notifyUnavailable(fmt.Errorf("telegram: connection lost"))
	}
}

func (p *Platform) connectedBot(action string) (telegramBot, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.bot == nil {
		return nil, fmt.Errorf("telegram: %s: bot not connected", action)
	}
	return p.bot, nil
}

func (p *Platform) botUsername() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.selfUser == nil {
		return ""
	}
	return p.selfUser.Username
}

func (p *Platform) hasEverConnected() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.everConnected
}

func (p *Platform) markReady() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.everConnected = true
	p.unavailableNotified = false
}

func (p *Platform) notifyUnavailable(err error) {
	var handler core.PlatformLifecycleHandler

	p.mu.Lock()
	if p.stopping || err == nil || p.unavailableNotified {
		p.mu.Unlock()
		return
	}
	p.unavailableNotified = true
	handler = p.lifecycleHandler
	p.mu.Unlock()

	if handler != nil {
		handler.OnPlatformUnavailable(p, err)
	}
}

func retryLogMessage(cause retryCause) string {
	switch cause {
	case retryCauseInitialConnectFailure:
		return "telegram: initial connection failed, retrying"
	case retryCauseConnectionLost:
		return "telegram: connection lost, retrying"
	default:
		return "telegram: reconnect failed, retrying"
	}
}

func (p *Platform) handleCallbackQuery(ctx context.Context, cb *models.CallbackQuery) {
	msg := cb.Message.Message
	if msg == nil {
		return
	}

	bot, err := p.connectedBot("callback query")
	if err != nil {
		slog.Debug("telegram: ignoring callback for disconnected bot", "error", err)
		return
	}

	data := cb.Data
	chatID := msg.Chat.ID
	msgID := msg.ID
	userID := strconv.FormatInt(cb.From.ID, 10)

	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: callback from unauthorized user", "user", userID)
		return
	}

	// Answer the callback to clear the loading indicator
	if _, err := bot.AnswerCallbackQuery(ctx, &tgbot.AnswerCallbackQueryParams{CallbackQueryID: cb.ID}); err != nil {
		slog.Debug("telegram: answer callback failed", "error", err)
	}

	userName := cb.From.Username
	if userName == "" {
		userName = strings.TrimSpace(cb.From.FirstName + " " + cb.From.LastName)
	}

	isGroupChat := msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup
	threadID := 0
	// IsForum is not reliably present in the Chat object embedded in a CallbackQuery
	// message. Use MessageThreadID directly: non-zero means we're in a forum topic,
	// zero means a regular group (no topic isolation needed).
	if !isGroupChat || msg.MessageThreadID != 0 {
		threadID = msg.MessageThreadID
	}
	sessionKey := p.buildSessionKey(chatID, threadID, cb.From.ID)
	channelKey := buildChannelKey(chatID, threadID)

	isGroup := isGroupChat
	chatName := ""
	if isGroup {
		chatName = msg.Chat.Title
	}
	rctx := replyContext{chatID: chatID, threadID: threadID, messageID: msgID}

	emptyMarkup := &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}

	// Command callbacks (cmd:/lang en, cmd:/mode yolo, etc.)
	if strings.HasPrefix(data, "cmd:") {
		command := strings.TrimPrefix(data, "cmd:")

		origText := msg.Text
		if origText == "" {
			origText = ""
		}
		if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
			ChatID:      chatID,
			MessageID:   msgID,
			Text:        origText + "\n\n> " + command,
			ReplyMarkup: emptyMarkup,
		}); err != nil {
			slog.Debug("telegram: callback edit failed", "error", err)
		}

		p.handler(p, &core.Message{
			SessionKey: sessionKey,
			Platform:   "telegram",
			UserID:     userID,
			UserName:   userName,
			ChatName:   chatName,
			Content:    command,
			MessageID:  strconv.Itoa(msgID),
			ChannelKey: channelKey,
			ReplyCtx:   rctx,
		})
		return
	}

	// AskUserQuestion callbacks (askq:qIdx:optIdx)
	if strings.HasPrefix(data, "askq:") {
		parts := strings.SplitN(data, ":", 3)
		choiceLabel := data
		if len(parts) == 3 {
			if msg.ReplyMarkup != nil {
				for _, row := range msg.ReplyMarkup.InlineKeyboard {
					for _, btn := range row {
						if btn.CallbackData == data {
							choiceLabel = "✅ " + btn.Text
						}
					}
				}
			}
		}

		origText := msg.Text
		if origText == "" {
			origText = "(question)"
		}
		if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
			ChatID:      chatID,
			MessageID:   msgID,
			Text:        origText + "\n\n" + choiceLabel,
			ReplyMarkup: emptyMarkup,
		}); err != nil {
			slog.Debug("telegram: callback edit failed", "error", err)
		}

		p.handler(p, &core.Message{
			SessionKey: sessionKey,
			Platform:   "telegram",
			UserID:     userID,
			UserName:   userName,
			ChatName:   chatName,
			Content:    data,
			MessageID:  strconv.Itoa(msgID),
			ChannelKey: channelKey,
			ReplyCtx:   rctx,
		})
		return
	}

	// Permission callbacks (perm:allow, perm:deny, perm:allow_all)
	var responseText string
	switch data {
	case "perm:allow":
		responseText = "allow"
	case "perm:deny":
		responseText = "deny"
	case "perm:allow_all":
		responseText = "allow all"
	default:
		slog.Debug("telegram: unknown callback data", "data", data)
		return
	}

	choiceLabel := responseText
	switch data {
	case "perm:allow":
		choiceLabel = "✅ Allowed"
	case "perm:deny":
		choiceLabel = "❌ Denied"
	case "perm:allow_all":
		choiceLabel = "✅ Allow All"
	}

	origText := msg.Text
	if origText == "" {
		origText = "(permission request)"
	}
	if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
		ChatID:      chatID,
		MessageID:   msgID,
		Text:        origText + "\n\n" + choiceLabel,
		ReplyMarkup: emptyMarkup,
	}); err != nil {
		slog.Debug("telegram: permission callback edit failed", "error", err)
	}

	p.handler(p, &core.Message{
		SessionKey:           sessionKey,
		Platform:             "telegram",
		UserID:               userID,
		UserName:             userName,
		ChatName:             chatName,
		Content:              responseText,
		MessageID:            strconv.Itoa(msgID),
		ChannelKey:           channelKey,
		ReplyCtx:             rctx,
		IsPermissionResponse: true,
	})
}

// isDirectedAtBot checks whether a group message is directed at this bot:
//   - Command with @thisbot suffix (e.g. /help@thisbot)
//   - Command without @suffix (broadcast to all bots — accept it)
//   - Command with @otherbot suffix → reject
//   - Non-command: accept if bot is @mentioned or message is a reply to bot
func (p *Platform) isDirectedAtBot(msg *models.Message) bool {
	p.mu.RLock()
	self := p.selfUser
	p.mu.RUnlock()
	if self == nil {
		slog.Debug("telegram: ignoring group routing, self user unknown")
		return false
	}
	botName := self.Username

	// Commands: /cmd or /cmd@botname
	if isCommand(msg) {
		atIdx := strings.Index(msg.Text, "@")
		spaceIdx := strings.Index(msg.Text, " ")
		cmdEnd := len(msg.Text)
		if spaceIdx > 0 {
			cmdEnd = spaceIdx
		}
		if atIdx > 0 && atIdx < cmdEnd {
			target := msg.Text[atIdx+1 : cmdEnd]
			slog.Debug("telegram: command with @suffix", "bot", botName, "target", target, "match", strings.EqualFold(target, botName))
			return strings.EqualFold(target, botName)
		}
		if p.mentionOnly {
			return false // mention_only: a bare /cmd may be meant for another bot
		}
		slog.Debug("telegram: command without @suffix, accepting", "bot", botName, "text", msg.Text)
		return true // /cmd without @suffix — accept
	}

	// Non-command: check @mention
	if msg.Entities != nil {
		for _, e := range msg.Entities {
			if e.Type == models.MessageEntityTypeMention {
				mention := extractEntityText(msg.Text, e.Offset, e.Length)
				slog.Debug("telegram: checking mention", "bot", botName, "mention", mention, "match", strings.EqualFold(mention, "@"+botName))
				if strings.EqualFold(mention, "@"+botName) {
					return true
				}
			}
		}
	}

	// Check if replying to a message from this bot
	if !p.mentionOnly && msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil {
		slog.Debug("telegram: checking reply", "bot_id", self.ID, "reply_from_id", msg.ReplyToMessage.From.ID)
		if msg.ReplyToMessage.From.ID == self.ID {
			return true
		}
	}

	// Also check caption entities (for photos with captions)
	if msg.CaptionEntities != nil {
		for _, e := range msg.CaptionEntities {
			if e.Type == models.MessageEntityTypeMention {
				mention := extractEntityText(msg.Caption, e.Offset, e.Length)
				if strings.EqualFold(mention, "@"+botName) {
					return true
				}
			}
		}
	}

	slog.Debug("telegram: ignoring group message not directed at bot", "chat", msg.Chat.ID, "bot", botName, "text", msg.Text, "entities", msg.Entities)
	return false
}

func isCommand(msg *models.Message) bool {
	for _, e := range msg.Entities {
		if e.Type == models.MessageEntityTypeBotCommand && e.Offset == 0 {
			return true
		}
	}
	return false
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("reply")
	if err != nil {
		return err
	}
	if rc.ephemeral {
		_, err := deliverEphemeral(ctx, bot, rc, false, content, "", nil)
		return err
	}

	html := core.MarkdownToSimpleHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
		ReplyParameters: &models.ReplyParameters{MessageID: rc.messageID},
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "Reply",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		} else if strings.Contains(errMsg, "message is too long") {
			// Handle message too long by splitting and sending as multiple messages
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "Reply",
				"html_len", len(html),
			)
			return p.sendChunked(ctx, bot, rc, html)
		}
		if err != nil {
			return fmt.Errorf("telegram: send: %w", err)
		}
	}
	return nil
}

// Send sends a new message (not a reply)
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send")
	if err != nil {
		return err
	}
	if rc.ephemeral {
		_, err := deliverEphemeral(ctx, bot, rc, false, content, "", nil)
		return err
	}

	html := core.MarkdownToSimpleHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "Send",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		} else if strings.Contains(errMsg, "message is too long") {
			// Handle message too long by splitting and sending as multiple messages
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "Send",
				"html_len", len(html),
			)
			return p.sendChunked(ctx, bot, rc, html)
		}
		if err != nil {
			return fmt.Errorf("telegram: send: %w", err)
		}
	}
	return nil
}

func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send image")
	if err != nil {
		return err
	}

	name := img.FileName
	if name == "" {
		name = "image"
	}
	slog.Debug("telegram: sending image", "chat_id", rc.chatID, "name", name, "size", len(img.Data))
	params := &tgbot.SendPhotoParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Photo:           &models.InputFileUpload{Filename: name, Data: bytes.NewReader(img.Data)},
	}
	if rc.ephemeral {
		if rc.receiverUserID == 0 {
			return fmt.Errorf("telegram: ephemeral send image requires non-zero receiverUserID")
		}
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: rc.receiverUserID}
	}
	if _, err := bot.SendPhoto(ctx, params); err != nil {
		return fmt.Errorf("telegram: send image: %w", err)
	}
	return nil
}

func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send file")
	if err != nil {
		return err
	}

	name := file.FileName
	if name == "" {
		name = "attachment"
	}
	params := &tgbot.SendDocumentParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Document:        &models.InputFileUpload{Filename: name, Data: bytes.NewReader(file.Data)},
	}
	if rc.ephemeral {
		if rc.receiverUserID == 0 {
			return fmt.Errorf("telegram: ephemeral send file requires non-zero receiverUserID")
		}
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: rc.receiverUserID}
	}
	if _, err := bot.SendDocument(ctx, params); err != nil {
		return fmt.Errorf("telegram: send file: %w", err)
	}
	return nil
}

// SendAudio sends synthesized audio back to Telegram.
// It prefers voice messages and falls back to audio files for mp3/m4a on sendVoice failure.
func (p *Platform) SendAudio(ctx context.Context, rctx any, audio []byte, format string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: SendAudio: invalid reply context type %T", rctx)
	}

	sendData := audio
	sendFormat := strings.ToLower(strings.TrimSpace(format))
	if sendFormat == "" {
		sendFormat = "ogg"
	}

	switch sendFormat {
	case "ogg", "opus", "mp3", "m4a":
		// Attempt these formats directly with sendVoice first.
	default:
		converted, err := telegramConvertAudioToOpus(ctx, audio, sendFormat)
		if err != nil {
			return fmt.Errorf("telegram: SendAudio: convert %s to opus: %w", sendFormat, err)
		}
		sendData = converted
		sendFormat = "opus"
	}

	if err := p.sendVoice(ctx, rc, sendData, sendFormat); err != nil {
		if sendFormat == "mp3" || sendFormat == "m4a" {
			if fallbackErr := p.sendAudio(ctx, rc, sendData, sendFormat); fallbackErr == nil {
				return nil
			} else {
				return fmt.Errorf(
					"telegram: SendAudio: %w",
					errors.Join(
						fmt.Errorf("sendVoice failed: %w", err),
						fmt.Errorf("sendAudio fallback failed: %w", fallbackErr),
					),
				)
			}
		}
		return fmt.Errorf("telegram: SendAudio: sendVoice: %w", err)
	}
	return nil
}

func (p *Platform) sendVoice(ctx context.Context, rc replyContext, audio []byte, format string) error {
	bot, err := p.connectedBot("send voice")
	if err != nil {
		return err
	}
	params := &tgbot.SendVoiceParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Voice:           &models.InputFileUpload{Filename: "tts_audio." + telegramAudioFileExt(format), Data: bytes.NewReader(audio)},
	}
	if rc.ephemeral {
		if rc.receiverUserID == 0 {
			return fmt.Errorf("telegram: ephemeral send voice requires non-zero receiverUserID")
		}
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: rc.receiverUserID}
	}
	if _, err := bot.SendVoice(ctx, params); err != nil {
		return err
	}
	return nil
}

func (p *Platform) sendAudio(ctx context.Context, rc replyContext, audio []byte, format string) error {
	bot, err := p.connectedBot("send audio")
	if err != nil {
		return err
	}
	params := &tgbot.SendAudioParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Audio:           &models.InputFileUpload{Filename: "tts_audio." + telegramAudioFileExt(format), Data: bytes.NewReader(audio)},
	}
	if rc.ephemeral {
		if rc.receiverUserID == 0 {
			return fmt.Errorf("telegram: ephemeral send audio requires non-zero receiverUserID")
		}
		params.EphemeralMessageParameters = &models.EphemeralMessageParameters{ReceiverUserID: rc.receiverUserID}
	}
	if _, err := bot.SendAudio(ctx, params); err != nil {
		return err
	}
	return nil
}

func telegramAudioFileExt(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "oga":
		return "ogg"
	case "":
		return "bin"
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

// SendWithButtons sends a message with an inline keyboard.
func (p *Platform) SendWithButtons(ctx context.Context, rctx any, content string, buttons [][]core.ButtonOption) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send with buttons")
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

	if rc.ephemeral {
		markup := &models.InlineKeyboardMarkup{InlineKeyboard: rows}
		_, err := deliverEphemeral(ctx, bot, rc, false, content, "", markup)
		return err
	}

	html := core.MarkdownToSimpleHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
		ReplyMarkup:     &models.InlineKeyboardMarkup{InlineKeyboard: rows},
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "SendWithButtons",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		} else if strings.Contains(errMsg, "message is too long") {
			// Handle message too long: first chunk with buttons, rest without
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "SendWithButtons",
				"html_len", len(html),
			)
			return p.sendChunkedWithButtons(ctx, bot, rc, html, rows)
		}
		if err != nil {
			return fmt.Errorf("telegram: sendWithButtons: %w", err)
		}
	}
	return nil
}

// DeletePreviewMessage deletes a stale preview message so the caller can send a fresh one.
func (p *Platform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	if _, ok := previewHandle.(*ephemeralPreviewHandle); ok {
		return nil
	}
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}
	bot, err := p.connectedBot("delete preview")
	if err != nil {
		return err
	}
	_, err = bot.DeleteMessage(ctx, &tgbot.DeleteMessageParams{ChatID: h.chatID, MessageID: h.messageID})
	if err != nil {
		slog.Debug("telegram: delete preview message failed", "error", err)
	}
	return err
}

func (p *Platform) downloadFile(fileID string) ([]byte, error) {
	bot, err := p.connectedBot("download file")
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	f, err := bot.GetFile(ctx, &tgbot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, fmt.Errorf("get file: %w", err)
	}
	if f.FilePath == "" {
		return nil, fmt.Errorf("get file: empty file_path returned for file_id %s", fileID)
	}
	link := bot.FileDownloadLink(f)

	resp, err := p.httpClient.Get(link)
	if err != nil {
		return nil, fmt.Errorf("download file %s: %w", fileID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download file %s: status %d", fileID, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// Formats:
	//   telegram:{chatID}                                - shared session, no topic
	//   telegram:{chatID}:{threadID}                     - shared session, with topic
	//   telegram:{chatID}:{userID}                       - per-user session, no topic
	//   telegram:{chatID}:{threadID}:{userID}            - per-user session, with topic
	//   telegram:{chatID}:ephemeral:{userID}             - per-user ephemeral, no topic
	//   telegram:{chatID}:{threadID}:ephemeral:{userID}  - per-user ephemeral, with topic
	parts := strings.SplitN(sessionKey, ":", 6)
	if len(parts) < 2 || parts[0] != "telegram" {
		return nil, fmt.Errorf("telegram: invalid session key %q", sessionKey)
	}
	chatID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("telegram: invalid chat ID in %q", sessionKey)
	}

	threadID := 0
	switch len(parts) {
	case 2:
		// telegram:{chatID}
	case 3:
		if p.shareSessionInChannel {
			// telegram:{chatID}:{threadID}
			threadID, err = strconv.Atoi(parts[2])
			if err != nil {
				slog.Warn("telegram: invalid thread ID", "raw", parts[2], "error", err)
			}
		}
		// else: telegram:{chatID}:{userID} — no threadID
	case 4:
		if parts[2] == "ephemeral" {
			uid, uidErr := strconv.ParseInt(parts[3], 10, 64)
			if uidErr == nil && uid != 0 {
				return replyContext{chatID: chatID, ephemeral: true, receiverUserID: uid}, nil
			}
		}
		// telegram:{chatID}:{threadID}:{userID}
		threadID, err = strconv.Atoi(parts[2])
		if err != nil {
			slog.Warn("telegram: invalid thread ID", "raw", parts[2], "error", err)
		}
	case 5:
		if parts[3] == "ephemeral" {
			if tid, tidErr := strconv.Atoi(parts[2]); tidErr == nil {
				threadID = tid
			}
			if uid, uidErr := strconv.ParseInt(parts[4], 10, 64); uidErr == nil && uid != 0 {
				return replyContext{chatID: chatID, threadID: threadID, ephemeral: true, receiverUserID: uid}, nil
			}
		}
	}

	return replyContext{chatID: chatID, threadID: threadID}, nil
}

// telegramPreviewHandle stores the chat, thread, and message IDs for an editable preview message.
type telegramPreviewHandle struct {
	chatID    int64
	threadID  int
	messageID int
}

// SendPreviewStart sends a new message and returns a handle for subsequent edits.
func (p *Platform) SendPreviewStart(ctx context.Context, rctx any, content string) (any, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send preview")
	if err != nil {
		return nil, err
	}
	if rc.ephemeral {
		sent, err := deliverEphemeral(ctx, bot, rc, false, content, "", nil)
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

	html := core.MarkdownToSimpleHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
	}

	sent, err := bot.SendMessage(ctx, params)
	if err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending preview as plain text",
				"method", "SendPreviewStart",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			sent, err = bot.SendMessage(ctx, params)
		} else if strings.Contains(errMsg, "message is too long") {
			// Preview messages shouldn't be chunked; fall back to plain text
			slog.Warn("telegram: preview too long, sending as plain text",
				"method", "SendPreviewStart",
				"html_len", len(html),
				"content_len", len(content),
			)
			params.Text = content
			params.ParseMode = ""
			sent, err = bot.SendMessage(ctx, params)
		}
		if err != nil {
			return nil, fmt.Errorf("telegram: send preview: %w", err)
		}
	}
	return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: sent.ID}, nil
}

// UpdateMessage edits an existing message identified by previewHandle.
func (p *Platform) UpdateMessage(ctx context.Context, previewHandle any, content string) error {
	if eh, ok := previewHandle.(*ephemeralPreviewHandle); ok {
		bot, err := p.connectedBot("update ephemeral message")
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
		_, err = deliverEphemeral(ctx, bot, rc, false, content, "", nil)
		return err
	}
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}
	bot, err := p.connectedBot("update message")
	if err != nil {
		return err
	}

	html := core.MarkdownToSimpleHTML(content)
	slog.Debug("telegram: UpdateMessage",
		"content_len", len(content), "html_len", len(html),
		"content_prefix", truncateForLog(content, 80),
		"html_prefix", truncateForLog(html, 80))

	params := &tgbot.EditMessageTextParams{
		ChatID:    h.chatID,
		MessageID: h.messageID,
		Text:      html,
		ParseMode: models.ParseModeHTML,
	}

	if _, err := bot.EditMessageText(ctx, params); err != nil {
		errMsg := err.Error()
		slog.Debug("telegram: UpdateMessage HTML failed", "error", errMsg)
		if strings.Contains(errMsg, "not modified") {
			return nil
		}
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, editing as plain text",
				"method", "UpdateMessage",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			if _, err2 := bot.EditMessageText(ctx, params); err2 != nil {
				if strings.Contains(err2.Error(), "not modified") {
					return nil
				}
				return fmt.Errorf("telegram: edit message: %w", err2)
			}
			return nil
		}
		return fmt.Errorf("telegram: edit message: %w", err)
	}
	slog.Debug("telegram: UpdateMessage HTML success")
	return nil
}

// telegramMaxMessageLen is the maximum message length for Telegram.
// Telegram's limit is 4096 characters for text messages.
const telegramMaxMessageLen = 4096

// sendChunked splits a message that's too long and sends it as multiple messages.
// It uses SplitMessageCodeFenceAware to respect code block boundaries.
func (p *Platform) sendChunked(ctx context.Context, bot telegramBot, rc replyContext, html string) error {
	chunks := core.SplitMessageCodeFenceAware(html, telegramMaxMessageLen)
	for i, chunk := range chunks {
		params := &tgbot.SendMessageParams{
			ChatID:          rc.chatID,
			MessageThreadID: rc.threadID,
			Text:            chunk,
			ParseMode:       models.ParseModeHTML,
		}
		if i == 0 && rc.messageID != 0 {
			params.ReplyParameters = &models.ReplyParameters{MessageID: rc.messageID}
		}
		if _, err := bot.SendMessage(ctx, params); err != nil {
			// If HTML fails, try plain text
			if strings.Contains(err.Error(), "can't parse") {
				params.Text = chunk
				params.ParseMode = ""
				if _, err2 := bot.SendMessage(ctx, params); err2 != nil {
					return fmt.Errorf("telegram: send chunk %d: %w", i, err2)
				}
			} else {
				return fmt.Errorf("telegram: send chunk %d: %w", i, err)
			}
		}
	}
	return nil
}

// sendChunkedWithButtons splits a message that's too long and sends it as multiple messages.
// The first chunk includes the inline keyboard buttons.
func (p *Platform) sendChunkedWithButtons(ctx context.Context, bot telegramBot, rc replyContext, html string, rows [][]models.InlineKeyboardButton) error {
	chunks := core.SplitMessageCodeFenceAware(html, telegramMaxMessageLen)
	for i, chunk := range chunks {
		params := &tgbot.SendMessageParams{
			ChatID:          rc.chatID,
			MessageThreadID: rc.threadID,
			Text:            chunk,
			ParseMode:       models.ParseModeHTML,
		}
		// Only first chunk gets the buttons
		if i == 0 {
			params.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: rows}
		}
		if _, err := bot.SendMessage(ctx, params); err != nil {
			// If HTML fails, try plain text
			if strings.Contains(err.Error(), "can't parse") {
				params.Text = chunk
				params.ParseMode = ""
				if _, err2 := bot.SendMessage(ctx, params); err2 != nil {
					return fmt.Errorf("telegram: send chunk %d: %w", i, err2)
				}
			} else {
				return fmt.Errorf("telegram: send chunk %d: %w", i, err)
			}
		}
	}
	return nil
}

// StartTyping sends a "typing…" chat action and repeats every 5 seconds
// until the returned stop function is called.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok || rc.ephemeral {
		return func() {}
	}

	params := &tgbot.SendChatActionParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Action:          models.ChatActionTyping,
	}

	if bot, err := p.connectedBot("typing"); err == nil {
		if _, err := bot.SendChatAction(ctx, params); err != nil {
			slog.Debug("telegram: initial typing send failed", "error", err)
		}
	} else {
		return func() {}
	}

	done := make(chan struct{})
	go func() {
		ticker := p.newTypingTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C():
				bot, err := p.connectedBot("typing")
				if err != nil {
					slog.Debug("telegram: typing stopped", "error", err)
					return
				}
				if _, err := bot.SendChatAction(ctx, params); err != nil {
					slog.Debug("telegram: typing send failed", "error", err)
				}
			}
		}
	}()

	return func() { close(done) }
}

func truncateForLog(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "..."
}

const telegramBotCommandDescriptionLimit = 40

// truncateTelegramBotDescription keeps Telegram command descriptions within a
// conservative safety budget. Telegram documents a larger per-field limit, but
// shorter descriptions avoid command menu registration failures when many
// commands are installed. Byte slicing breaks UTF-8 for CJK text and triggers
// "text must be encoded in UTF-8" from the API (#119).
func truncateTelegramBotDescription(s string) string {
	const max = telegramBotCommandDescriptionLimit
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-3]) + "..."
}

func (p *Platform) Stop() error {
	p.mu.Lock()
	if p.stopping {
		p.mu.Unlock()
		return nil
	}
	p.stopping = true
	cancel := p.cancel
	p.cancel = nil
	p.bot = nil
	p.selfUser = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

// RegisterCommands registers bot commands with Telegram for the command menu.
func (p *Platform) RegisterCommands(commands []core.BotCommandInfo) error {
	bot, err := p.connectedBot("register commands")
	if err != nil {
		return err
	}
	ctx := context.Background()
	if p.noCommandMenu {
		if err := p.deleteCommandMenu(); err != nil {
			return err
		}
		return p.registerEphemeralCommands(ctx, bot)
	}

	// Telegram limits: max 100 commands; keep descriptions conservatively short
	// to avoid menu registration failures with larger command sets.
	var tgCommands []models.BotCommand
	seen := make(map[string]bool)
	for _, c := range commands {
		cmd := sanitizeTelegramCommand(c.Command)
		if cmd == "" || seen[cmd] {
			continue
		}
		seen[cmd] = true
		desc := truncateTelegramBotDescription(c.Description)
		tgCommands = append(tgCommands, models.BotCommand{
			Command:     cmd,
			Description: desc,
		})
	}

	// Limit to 100 commands
	if len(tgCommands) > 100 {
		tgCommands = tgCommands[:100]
	}

	if len(tgCommands) == 0 {
		slog.Debug("telegram: no commands to register")
		return p.registerEphemeralCommands(ctx, bot)
	}

	if _, err := bot.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{Commands: tgCommands}); err != nil {
		return fmt.Errorf("telegram: setMyCommands failed: %w", err)
	}

	slog.Info("telegram: registered bot commands", "count", len(tgCommands))
	return p.registerEphemeralCommands(ctx, bot)
}

func (p *Platform) registerEphemeralCommands(ctx context.Context, bot telegramBot) error {
	if len(p.ephemeralCommands) == 0 {
		return nil
	}
	ephCmds := make([]models.BotCommand, 0, len(p.ephemeralCommands))
	for _, cmd := range p.ephemeralCommands {
		ephCmds = append(ephCmds, models.BotCommand{
			Command:     cmd,
			Description: ephemeralCommandDescription(cmd),
			IsEphemeral: true,
		})
	}
	allow := p.effectiveEphemeralFrom()
	userIDs, wildcard := parseNumericAllowIDs(allow)
	if allow != "" && !wildcard {
		if deleter, ok := bot.(commandDeleter); ok {
			if _, err := deleter.DeleteMyCommands(ctx, &tgbot.DeleteMyCommandsParams{
				Scope: &models.BotCommandScopeAllGroupChats{},
			}); err != nil {
				return fmt.Errorf("telegram: deleteMyCommands (all_group_chats) failed: %w", err)
			}
		}
		var groupChatIDs []int64
		for _, id := range p.chatLog.allowedChatIDs() {
			if id < 0 {
				groupChatIDs = append(groupChatIDs, id)
			}
		}
		if len(userIDs) == 0 || len(groupChatIDs) == 0 {
			slog.Warn("telegram: ephemeral_commands restricted by allow-list without numeric group chats/users; skipping group menu registration", "allow", allow)
			return nil
		}
		for _, chatID := range groupChatIDs {
			for _, userID := range userIDs {
				if _, err := bot.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{
					Commands: ephCmds,
					Scope:    &models.BotCommandScopeChatMember{ChatID: chatID, UserID: userID},
				}); err != nil {
					return fmt.Errorf("telegram: setMyCommands (ephemeral chat=%d user=%d) failed: %w", chatID, userID, err)
				}
			}
		}
		slog.Info("telegram: registered member-scoped ephemeral commands", "count", len(ephCmds), "chats", len(groupChatIDs), "users", len(userIDs))
		return nil
	}
	if _, err := bot.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{
		Commands: ephCmds,
		Scope:    &models.BotCommandScopeAllGroupChats{},
	}); err != nil {
		return fmt.Errorf("telegram: setMyCommands (ephemeral) failed: %w", err)
	}
	slog.Info("telegram: registered ephemeral group commands", "count", len(ephCmds))
	return nil
}

// deleteCommandMenu clears the bot's default-scope command menu
// (command_menu = false). Commands typed by hand are still parsed.
func (p *Platform) deleteCommandMenu() error {
	client := p.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+p.token+"/deleteMyCommands", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: deleteMyCommands failed: %s", core.RedactToken(err.Error(), p.token))
	}
	resp.Body.Close()
	slog.Info("telegram: command menu disabled, commands deleted", "status", resp.StatusCode)
	return nil
}

// extractEntityText extracts a substring from text using Telegram's UTF-16 code unit
// offset and length. Telegram Bot API entity offsets are measured in UTF-16 code units,
// not bytes or Unicode code points, so direct byte slicing produces wrong results
// when the text contains non-ASCII characters (e.g. Chinese, emoji).
func extractEntityText(text string, offsetUTF16, lengthUTF16 int) string {
	encoded := utf16.Encode([]rune(text))
	endUTF16 := offsetUTF16 + lengthUTF16
	if offsetUTF16 < 0 || lengthUTF16 < 0 || endUTF16 > len(encoded) {
		return ""
	}
	return string(utf16.Decode(encoded[offsetUTF16:endUTF16]))
}

// enrichTextLinks rewrites text_link entities in-place: each entity that carries
// a URL (type "text_link") is rewritten from "label" to "[label](url)" so the
// agent receives the full hyperlink. Plain "url" entities (bare URLs in the
// text) are left unchanged — they are already visible. (#1207)
func enrichTextLinks(text string, entities []models.MessageEntity) string {
	if len(entities) == 0 || text == "" {
		return text
	}
	// Work in UTF-16 code units (Telegram's coordinate system).
	runes := []rune(text)
	utf16Encoded := utf16.Encode(runes)

	// Collect text_link replacements sorted by descending offset so we can
	// safely apply them right-to-left without shifting earlier offsets.
	type replacement struct {
		start, end int // UTF-16 code unit offsets
		url        string
	}
	var repls []replacement
	for _, e := range entities {
		if e.Type != models.MessageEntityTypeTextLink || e.URL == "" {
			continue
		}
		end := e.Offset + e.Length
		if e.Offset < 0 || e.Length <= 0 || end > len(utf16Encoded) {
			continue
		}
		repls = append(repls, replacement{e.Offset, end, e.URL})
	}
	if len(repls) == 0 {
		return text
	}
	// Sort descending by start offset for right-to-left substitution.
	for i := 0; i < len(repls)-1; i++ {
		for j := i + 1; j < len(repls); j++ {
			if repls[j].start > repls[i].start {
				repls[i], repls[j] = repls[j], repls[i]
			}
		}
	}
	// Apply substitutions on the UTF-16 slice and rebuild.
	for _, r := range repls {
		label := string(utf16.Decode(utf16Encoded[r.start:r.end]))
		markdown := fmt.Sprintf("[%s](%s)", label, r.url)
		replacement16 := utf16.Encode([]rune(markdown))
		utf16Encoded = append(utf16Encoded[:r.start], append(replacement16, utf16Encoded[r.end:]...)...)
	}
	return string(utf16.Decode(utf16Encoded))
}

// sanitizeTelegramCommand converts a command name to Telegram-compatible format.
// Telegram rules: 1-32 chars, lowercase letters/digits/underscores, must start with a letter.
// Returns "" if the command cannot be sanitized (e.g. empty or no letter to start with).
func sanitizeTelegramCommand(cmd string) string {
	cmd = strings.ToLower(cmd)
	var b strings.Builder
	for _, c := range cmd {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	result := b.String()
	// Collapse consecutive underscores
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}
	result = strings.Trim(result, "_")
	// Must start with a letter
	if len(result) == 0 || result[0] < 'a' || result[0] > 'z' {
		return ""
	}
	if len(result) > 32 {
		result = result[:32]
	}
	return result
}

var _ core.AudioSender = (*Platform)(nil)

// isImageMime reports image types agents can view (png, jpeg, webp, gif).
func isImageMime(m string) bool {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/png", "image/jpeg", "image/jpg", "image/webp", "image/gif":
		return true
	}
	return false
}

// attachImages makes pictures visible to the agent however they arrived:
// image files sent as documents become images, and when the bot is addressed in
// a reply to a photo (or image document), that photo is attached as well.
func (p *Platform) attachImages(msg *core.Message, tgMsg *models.Message) {
	if len(msg.Files) > 0 {
		kept := msg.Files[:0]
		for _, f := range msg.Files {
			if isImageMime(f.MimeType) {
				msg.Images = append(msg.Images, core.ImageAttachment{MimeType: f.MimeType, Data: f.Data})
				continue
			}
			kept = append(kept, f)
		}
		msg.Files = kept
	}
	r := tgMsg.ReplyToMessage
	if r == nil {
		return
	}
	var fileID, mime string
	switch {
	case len(r.Photo) > 0:
		fileID, mime = r.Photo[len(r.Photo)-1].FileID, "image/jpeg"
	case r.Document != nil && isImageMime(r.Document.MimeType):
		fileID, mime = r.Document.FileID, r.Document.MimeType
	default:
		return
	}
	data, err := p.downloadFile(fileID)
	if err != nil {
		slog.Warn("telegram: download replied image failed", "error", err)
		return
	}
	msg.Images = append(msg.Images, core.ImageAttachment{MimeType: mime, Data: data})
	slog.Info("telegram: attached image from replied message", "reply_to", r.ID, "mime", mime, "bytes", len(data))
}
