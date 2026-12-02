package telegram

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
)

// chatLog keeps an append-only JSONL cache of every message the bot sees in
// allowed chats and remembers group messages that arrived since the bot was
// last addressed, so they can be prepended to the next agent prompt.
//
// Options (telegram / telegram-rich platform):
//   - allow_chats        comma-separated chat IDs; messages from other chats
//     (including private chats) are ignored entirely.
//   - chat_log_dir       directory for <chat_id>.jsonl message logs.
//   - context_inject_max max number of pending group messages prepended to a
//     directed message (0 disables injection).
//   - ignore_file        JSON {"<user_id>": {"until": RFC3339, "reason": "…"}}
//     maintained by the agent itself; messages addressed to the bot by a user
//     whose "until" is in the future are logged but not dispatched.
//   - ignore_exempt      comma-separated user IDs that can never be ignored.
//
// Telegram never delivers other bots' messages, so a transcriber bot writes
// each voice/video-note transcript to <chat_log_dir>/transcripts/<chat_id>/<msg_id>.txt;
// injected context and replies to such messages pick it up from there.
type chatLog struct {
	allowChats   map[int64]bool
	dir          string
	injectMax    int
	ignoreFile   string
	ignoreExempt map[int64]bool

	mu      sync.Mutex
	pending map[int64][]pendingMsg
}

type pendingMsg struct {
	line  string
	id    int
	date  int64
	audio bool
}

const chatLogMaxTextLen = 4000

// transcriptWait bounds how long a prompt waits for a fresh voice message's
// transcript; transcriptFresh is the age after which it is not awaited.
var (
	transcriptWait  = 20 * time.Second
	transcriptFresh = 2 * time.Minute
)

func newChatLog(opts map[string]any) (*chatLog, error) {
	cl := &chatLog{pending: map[int64][]pendingMsg{}}
	if raw, _ := opts["allow_chats"].(string); strings.TrimSpace(raw) != "" {
		cl.allowChats = map[int64]bool{}
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("telegram: invalid allow_chats entry %q: %w", part, err)
			}
			cl.allowChats[id] = true
		}
	}
	if dir, _ := opts["chat_log_dir"].(string); strings.TrimSpace(dir) != "" {
		cl.dir = strings.TrimSpace(dir)
		if err := os.MkdirAll(cl.dir, 0o755); err != nil {
			return nil, fmt.Errorf("telegram: chat_log_dir: %w", err)
		}
	}
	cl.ignoreFile = strings.TrimSpace(fmt.Sprint(opts["ignore_file"]))
	if cl.ignoreFile == "<nil>" {
		cl.ignoreFile = ""
	}
	if raw, _ := opts["ignore_exempt"].(string); strings.TrimSpace(raw) != "" {
		cl.ignoreExempt = map[int64]bool{}
		for _, part := range strings.Split(raw, ",") {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
				cl.ignoreExempt[id] = true
			}
		}
	}
	switch v := opts["context_inject_max"].(type) {
	case int64:
		cl.injectMax = int(v)
	case int:
		cl.injectMax = v
	case float64:
		cl.injectMax = int(v)
	}
	return cl, nil
}

func (cl *chatLog) chatAllowed(chatID int64) bool {
	return cl == nil || cl.allowChats == nil || cl.allowChats[chatID]
}

func (cl *chatLog) allowedChatIDs() []int64 {
	if cl == nil || len(cl.allowChats) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(cl.allowChats))
	for id := range cl.allowChats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

type chatLogEntry struct {
	ID       int    `json:"id"`
	Date     string `json:"date"`
	FromID   int64  `json:"from_id"`
	From     string `json:"from"`
	Username string `json:"username,omitempty"`
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	ReplyTo  int    `json:"reply_to,omitempty"`
	ToBot    bool   `json:"to_bot,omitempty"`
}

func messageKind(msg *models.Message) string {
	switch {
	case len(msg.Photo) > 0:
		return "photo"
	case msg.Video != nil:
		return "video"
	case msg.VideoNote != nil:
		return "video_note"
	case msg.Voice != nil:
		return "voice"
	case msg.Audio != nil:
		return "audio"
	case msg.Document != nil:
		return "document"
	case msg.Sticker != nil:
		return "sticker"
	case msg.Poll != nil:
		return "poll"
	case msg.Location != nil:
		return "location"
	}
	return "text"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// record logs msg and, when it is not addressed to the bot, queues it for
// injection into the next directed prompt.
func (cl *chatLog) record(msg *models.Message, from string, directed bool) {
	if cl == nil || (cl.dir == "" && cl.injectMax <= 0) {
		return
	}
	text := msg.Text
	if text == "" {
		text = msg.Caption
	}
	if msg.Sticker != nil && text == "" {
		text = msg.Sticker.Emoji
	}
	if msg.Poll != nil && text == "" {
		text = msg.Poll.Question
	}
	e := chatLogEntry{
		ID:     msg.ID,
		Date:   time.Unix(int64(msg.Date), 0).Format(time.RFC3339),
		FromID: msg.From.ID,
		From:   strings.TrimSpace(msg.From.FirstName + " " + msg.From.LastName),
		Kind:   messageKind(msg),
		Text:   truncateRunes(text, chatLogMaxTextLen),
		ToBot:  directed,
	}
	if msg.From.Username != "" {
		e.Username = msg.From.Username
	}
	if msg.ReplyToMessage != nil {
		e.ReplyTo = msg.ReplyToMessage.ID
	}
	if cl.dir != "" {
		cl.appendLine(msg.Chat.ID, e)
	}
	isGroup := msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup
	if directed || cl.injectMax <= 0 || !isGroup {
		return
	}
	line := fmt.Sprintf("[%s #%d] %s", time.Unix(int64(msg.Date), 0).Format("15:04"), msg.ID, from)
	if e.Username != "" {
		line += " (@" + e.Username + ")"
	}
	if e.ReplyTo != 0 {
		line += fmt.Sprintf(" ↩#%d", e.ReplyTo)
	}
	if e.Kind != "text" {
		line += " [" + e.Kind + "]"
	}
	line += ": " + strings.ReplaceAll(truncateRunes(text, 1500), "\n", " ⏎ ")
	cl.mu.Lock()
	q := append(cl.pending[msg.Chat.ID], pendingMsg{line: line, id: msg.ID, date: int64(msg.Date),
		audio: msg.Voice != nil || msg.VideoNote != nil})
	if len(q) > cl.injectMax {
		q = q[len(q)-cl.injectMax:]
	}
	cl.pending[msg.Chat.ID] = q
	cl.mu.Unlock()
}

func (cl *chatLog) appendLine(chatID int64, e chatLogEntry) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	path := filepath.Join(cl.dir, strconv.FormatInt(chatID, 10)+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		slog.Warn("telegram: chat log write failed", "error", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// takePending returns and clears the queued context block for chatID.
func (cl *chatLog) takePending(chatID int64) string {
	if cl == nil || cl.injectMax <= 0 {
		return ""
	}
	cl.mu.Lock()
	q := cl.pending[chatID]
	delete(cl.pending, chatID)
	cl.mu.Unlock()
	if len(q) == 0 {
		return ""
	}
	deadline := time.Now().Add(transcriptWait)
	lines := make([]string, len(q))
	for i, m := range q {
		lines[i] = m.line
		if m.audio {
			if t := cl.awaitTranscript(chatID, m.id, m.date, deadline); t != "" {
				lines[i] = strings.TrimRight(lines[i], " ") + " 🎙️ " + strings.ReplaceAll(truncateRunes(t, 1500), "\n", " ⏎ ")
			}
		}
	}
	return "[Сообщения в чате с прошлого обращения к боту]\n" + strings.Join(lines, "\n") + "\n[Конец; ниже — обращение к боту]"
}

// ephemeralContext returns recent group context for ephemeral commands (/ask,
// /tldr) without clearing the shared pending buffer for public turns.
func (cl *chatLog) ephemeralContext(chatID int64) string {
	if cl == nil {
		return ""
	}
	limit := cl.injectMax
	if limit <= 0 && cl.dir != "" {
		limit = 50
	}
	if cl.dir != "" && limit > 0 {
		if lines := cl.readRecentJSONL(chatID, limit); len(lines) > 0 {
			return "[Недавние сообщения в чате]\n" + strings.Join(lines, "\n") + "\n[Конец; ниже — приватный запрос пользователя]"
		}
	}
	if cl.injectMax <= 0 {
		return ""
	}
	cl.mu.Lock()
	q := append([]pendingMsg(nil), cl.pending[chatID]...)
	cl.mu.Unlock()
	if len(q) == 0 {
		return ""
	}
	lines := make([]string, len(q))
	for i, m := range q {
		lines[i] = m.line
		if m.audio {
			if t := cl.transcript(chatID, m.id); t != "" {
				lines[i] = strings.TrimRight(lines[i], " ") + " 🎙️ " + strings.ReplaceAll(truncateRunes(t, 1500), "\n", " ⏎ ")
			}
		}
	}
	return "[Недавние сообщения в чате]\n" + strings.Join(lines, "\n") + "\n[Конец; ниже — приватный запрос пользователя]"
}

func (cl *chatLog) readRecentJSONL(chatID int64, limit int) []string {
	if cl.dir == "" || limit <= 0 {
		return nil
	}
	path := filepath.Join(cl.dir, strconv.FormatInt(chatID, 10)+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	rawLines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var entries []chatLogEntry
	for _, raw := range rawLines {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var e chatLogEntry
		if json.Unmarshal([]byte(raw), &e) == nil {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		ts := e.Date
		if parsed, err := time.Parse(time.RFC3339, e.Date); err == nil {
			ts = parsed.Format("15:04")
		}
		from := e.From
		if from == "" {
			from = strconv.FormatInt(e.FromID, 10)
		}
		line := fmt.Sprintf("[%s #%d] %s", ts, e.ID, from)
		if e.Username != "" {
			line += " (@" + e.Username + ")"
		}
		if e.ReplyTo != 0 {
			line += fmt.Sprintf(" ↩#%d", e.ReplyTo)
		}
		if e.Kind != "" && e.Kind != "text" {
			line += " [" + e.Kind + "]"
		}
		line += ": " + strings.ReplaceAll(truncateRunes(e.Text, 1500), "\n", " ⏎ ")
		if e.Kind == "voice" || e.Kind == "video_note" {
			if t := cl.transcript(chatID, e.ID); t != "" {
				line = strings.TrimRight(line, " ") + " 🎙️ " + strings.ReplaceAll(truncateRunes(t, 1500), "\n", " ⏎ ")
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// replyTranscript returns the transcript of the voice message or video note
// msg replies to, waiting briefly if it was sent moments ago.
func (cl *chatLog) replyTranscript(msg *models.Message) string {
	r := msg.ReplyToMessage
	if cl == nil || r == nil || (r.Voice == nil && r.VideoNote == nil) {
		return ""
	}
	t := cl.awaitTranscript(msg.Chat.ID, r.ID, int64(r.Date), time.Now().Add(transcriptWait))
	if t == "" {
		return ""
	}
	return fmt.Sprintf("[Расшифровка голосового #%d, на которое ответили]: %s", r.ID, t)
}

func (cl *chatLog) transcript(chatID int64, msgID int) string {
	if cl.dir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(cl.dir, "transcripts", strconv.FormatInt(chatID, 10), strconv.Itoa(msgID)+".txt"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (cl *chatLog) awaitTranscript(chatID int64, msgID int, date int64, deadline time.Time) string {
	for {
		if t := cl.transcript(chatID, msgID); t != "" || cl.dir == "" {
			return t
		}
		if time.Since(time.Unix(date, 0)) > transcriptFresh || time.Now().After(deadline) {
			return ""
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ignored reports whether userID is on the agent-maintained ignore list.
// A missing or malformed file ignores nobody.
func (cl *chatLog) ignored(userID int64) bool {
	if cl == nil || cl.ignoreFile == "" || cl.ignoreExempt[userID] {
		return false
	}
	data, err := os.ReadFile(cl.ignoreFile)
	if err != nil {
		return false
	}
	var list map[string]struct {
		Until string `json:"until"`
	}
	if json.Unmarshal(data, &list) != nil {
		slog.Warn("telegram: ignore_file is not valid JSON", "path", cl.ignoreFile)
		return false
	}
	entry, ok := list[strconv.FormatInt(userID, 10)]
	if !ok {
		return false
	}
	raw := strings.TrimSpace(entry.Until)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700", "2006-01-02 15:04:05-0700"} {
		if until, err := time.Parse(layout, raw); err == nil {
			return time.Now().Before(until)
		}
	}
	return false
}
