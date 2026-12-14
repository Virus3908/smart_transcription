package telegram

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
)

type handler interface {
	Text(ctx context.Context, userID, messageID int64, text string) (string, error)
	Upload(context.Context, int64, int64, app.File) (string, error)
}

type Bot struct {
	api            *client
	handler        handler
	log            *slog.Logger
	requestTimeout time.Duration
	pollingReady   atomic.Bool
}

// PollingReady reports whether polling has succeeded since startup or the last polling error.
func (b *Bot) PollingReady() bool {
	return b.pollingReady.Load()
}

type update struct {
	ID      int64 `json:"update_id"`
	Message *message
}

type message struct {
	ID   int64 `json:"message_id"`
	From struct {
		ID    int64
		IsBot bool `json:"is_bot"`
	}
	Chat struct {
		ID   int64
		Type string
	}
	Text                   string
	Voice, Audio, Document *attachment
}

type attachment struct {
	ID   string `json:"file_id"`
	Name string `json:"file_name"`
	Size int64  `json:"file_size"`
}

func New(token string, h handler, log *slog.Logger, timeout time.Duration) *Bot {
	return &Bot{api: newClient(token), handler: h, log: log, requestTimeout: timeout}
}

// SetMenu publishes the command list that Telegram shows in the menu button.
// The bot keeps working without it, so a failure is only logged.
func (b *Bot) SetMenu(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, b.requestTimeout)
	defer cancel()
	if err := b.api.call(ctx, "setMyCommands", map[string]any{"commands": commands.Menu}, nil); err != nil {
		b.log.Warn("telegram menu not updated", "error", err.Error())
	}
}

func (b *Bot) handle(ctx context.Context, m *message) {
	if m == nil || m.Chat.Type != "private" || m.From.ID <= 0 || m.From.IsBot {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, b.requestTimeout)
	response, err := b.dispatch(requestCtx, m)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		response = commands.ErrorMessage(err)
		commands.LogHidden(b.log, err)
	}
	command, _ := commands.Parse(m.Text)
	b.sendReply(ctx, m.Chat.ID, response, err == nil && command == "export")
}

func (b *Bot) sendReply(ctx context.Context, chatID int64, response string, asDocument bool) {
	const maxAttempts = 3
	sendCtx, cancel := context.WithTimeout(ctx, b.requestTimeout)
	defer cancel()
	deadline, _ := sendCtx.Deadline()
	for attempt := 0; attempt < maxAttempts && sendCtx.Err() == nil; attempt++ {
		err := b.api.reply(sendCtx, chatID, response, asDocument)
		if err == nil || ctx.Err() != nil {
			return
		}
		delay, retry := replyRetryDelay(err, attempt, time.Until(deadline))
		if !retry || attempt+1 == maxAttempts {
			b.log.Warn("telegram reply failed", "error", err.Error())
			return
		}
		b.log.Warn("telegram reply delayed", "error", err.Error(), "retry_in", delay.String())
		timer := time.NewTimer(delay)
		select {
		case <-sendCtx.Done():
			timer.Stop()
			if ctx.Err() == nil {
				b.log.Warn("telegram reply failed", "error", sendCtx.Err().Error())
			}
			return
		case <-timer.C:
		}
	}
}

func replyRetryDelay(err error, attempt int, remaining time.Duration) (time.Duration, bool) {
	delay := (200 * time.Millisecond) << attempt
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		switch apiErr.code {
		case http.StatusTooManyRequests:
			seconds := max(1, apiErr.retryAfter)
			if int64(seconds) > int64(remaining/time.Second) {
				return 0, false
			}
			delay = time.Duration(seconds) * time.Second
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		default:
			return 0, false
		}
	} else if !errors.Is(err, errTelegramTransport) {
		return 0, false
	}
	return delay, delay < remaining
}

func (b *Bot) dispatch(ctx context.Context, m *message) (string, error) {
	if m.Text != "" {
		return b.handler.Text(ctx, m.From.ID, m.ID, m.Text)
	}
	file, name, mediaType := selectFile(m)
	if file == nil {
		return "Пришлите голосовое сообщение, аудиофайл или файл .txt.", nil
	}
	if file.Size > app.MaxFileSize {
		return "", app.ErrInvalidFile
	}
	data, err := b.api.download(ctx, file.ID)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && (apiErr.code == 400 || apiErr.code == 404) {
			return "Не удалось получить файл из Telegram. Проверьте размер и отправьте файл ещё раз.", nil
		}
		return "", err
	}
	return b.handler.Upload(ctx, m.From.ID, m.ID, app.File{Name: name, MediaType: mediaType, Data: data})
}

func selectFile(m *message) (*attachment, string, string) {
	if m.Voice != nil {
		return m.Voice, "voice.ogg", "audio/ogg"
	}
	if m.Audio != nil {
		name := m.Audio.Name
		if name == "" {
			name = "Аудиозапись"
		}
		return m.Audio, name, "audio/*"
	}
	if m.Document == nil {
		return nil, "", ""
	}
	name := m.Document.Name
	ext := strings.ToLower(path.Ext(name))
	if ext == ".txt" {
		return m.Document, name, "text/plain"
	}
	switch ext {
	case ".mp3", ".ogg", ".oga", ".wav", ".m4a", ".aac", ".flac", ".opus", ".aiff", ".amr":
		return m.Document, name, "audio/*"
	}
	return nil, "", ""
}
