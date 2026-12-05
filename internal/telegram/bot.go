package telegram

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"strings"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
)

type handler interface {
	Text(context.Context, int64, string) (string, error)
	Upload(context.Context, int64, int64, app.File) (string, error)
}

type Bot struct {
	api            *client
	handler        handler
	log            *slog.Logger
	requestTimeout time.Duration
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

func (b *Bot) Run(ctx context.Context) error {
	var offset int64
	params := struct {
		Offset  int64    `json:"offset"`
		Timeout int      `json:"timeout"`
		Allowed []string `json:"allowed_updates"`
	}{Timeout: 25, Allowed: []string{"message"}}

	for ctx.Err() == nil {
		params.Offset = offset
		var updates []update
		err := b.api.call(ctx, "getUpdates", params, &updates)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			wait := 2 * time.Second
			var apiErr *apiError
			if errors.As(err, &apiErr) {
				if apiErr.code == 401 || apiErr.code == 404 || apiErr.code == 409 {
					return err
				}
				if apiErr.retryAfter > 0 {
					wait = time.Duration(apiErr.retryAfter) * time.Second
				}
			}
			b.log.Warn("telegram polling failed", "error", err.Error())
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		for _, update := range updates {
			if ctx.Err() != nil {
				return nil
			}
			b.handle(ctx, update.Message)
			offset = update.ID + 1
		}
	}
	return nil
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
		if response == app.ErrUnavailable.Error() {
			b.log.Warn("command failed", "error_type", "operation_failed")
		}
	}
	replyCtx, cancel := context.WithTimeout(ctx, b.requestTimeout)
	defer cancel()
	if err := b.api.reply(replyCtx, m.Chat.ID, response); err != nil {
		b.log.Warn("telegram reply failed", "error", err.Error())
	}
}

func (b *Bot) dispatch(ctx context.Context, m *message) (string, error) {
	if m.Text != "" {
		return b.handler.Text(ctx, m.From.ID, m.Text)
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
