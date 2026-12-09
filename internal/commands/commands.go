package commands

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"smart_transcription/internal/app"
)

const Help = "Пришлите голосовое сообщение, аудиофайл (до 20 МБ) или текстовый файл .txt (UTF-8, до 1 МиБ).\n\n" +
	"/list — встречи\n/status ID — статус и ошибка\n/get ID — выжимка и полная транскрипция\n" +
	"/find фраза — поиск по встречам\n/chat вопрос — вопрос по последней готовой встрече\n" +
	"/chat #ID вопрос — вопрос по выбранной встрече\n/retry ID — повторить неуспешную обработку"

type Controller struct {
	service *app.Service
	wake    func()
}

func New(service *app.Service, wake func()) *Controller {
	return &Controller{service: service, wake: wake}
}

func (c *Controller) Upload(ctx context.Context, user, message int64, file app.File) (string, error) {
	if err := c.service.Register(ctx, user); err != nil {
		return "", err
	}
	id, err := c.service.Upload(ctx, user, message, file)
	if err != nil {
		return "", err
	}
	c.wake()
	return fmt.Sprintf("Встреча №%d принята. Проверьте /status %d.", id, id), nil
}

func split(text string) (string, string) {
	text = strings.TrimSpace(text)
	index := strings.IndexFunc(text, unicode.IsSpace)
	if index < 0 {
		return text, ""
	}
	return text[:index], strings.TrimSpace(text[index:])
}

func parseID(input string) (int64, error) {
	id, err := strconv.ParseInt(input, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("%w: укажите положительный ID встречи", app.ErrInput)
	}
	return id, nil
}

func (c *Controller) Text(ctx context.Context, user int64, text string) (string, error) {
	command, arg := split(text)
	command = strings.TrimPrefix(strings.ToLower(command), "/")
	command, _, _ = strings.Cut(command, "@")

	switch command {
	case "start":
		if err := c.service.Register(ctx, user); err != nil {
			return "", err
		}
		return "Помощник по конспектированию встреч\n\n" + Help, nil
	case "help", "load":
		return Help, nil
	case "list":
		var before int64
		if arg != "" {
			id, err := parseID(arg)
			if err != nil {
				return "", err
			}
			before = id
		}
		meetings, err := c.service.List(ctx, user, before)
		return formatList(meetings, false), err
	case "find":
		meetings, err := c.service.Find(ctx, user, arg)
		return formatList(meetings, true), err
	case "status", "get", "retry":
		id, err := parseID(arg)
		if err != nil {
			return "", err
		}
		return c.byID(ctx, user, id, command)
	case "chat":
		var id int64
		if strings.HasPrefix(arg, "#") {
			first, question := split(arg)
			var err error
			id, err = parseID(first[1:])
			if err != nil {
				return "", err
			}
			arg = question
		}
		meeting, answer, err := c.service.Chat(ctx, user, id, arg)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Встреча №%d\n\n%s", meeting, answer), nil
	default:
		return "Неизвестная команда. Команды доступны через /help.", nil
	}
}

func (c *Controller) byID(ctx context.Context, user, id int64, command string) (string, error) {
	if command == "retry" {
		if err := c.service.Retry(ctx, user, id); err != nil {
			return "", err
		}
		c.wake()
		return fmt.Sprintf("Встреча №%d снова в очереди. Проверьте /status %d.", id, id), nil
	}
	if command == "status" {
		m, err := c.service.Status(ctx, user, id)
		if err != nil {
			return "", err
		}
		response := fmt.Sprintf("Встреча №%d — %s\nСоздана %s\nСтатус изменён %s", m.ID, m.Status,
			m.CreatedAt.UTC().Format(time.RFC3339), m.UpdatedAt.UTC().Format(time.RFC3339))
		if m.Error != "" {
			response += "\nОшибка: " + m.Error
		}
		return response, nil
	}
	m, err := c.service.Get(ctx, user, id)
	if err != nil {
		return "", err
	}
	if m.Transcript == "" {
		return "", app.ErrNotReady
	}
	response := fmt.Sprintf("Встреча №%d — %s\n\n", m.ID, m.Name)
	if m.Summary != "" {
		response += "Выжимка\n" + m.Summary + "\n\n"
	}
	return response + "Транскрипция\n" + m.Transcript, nil
}

func formatList(meetings []app.Meeting, search bool) string {
	if len(meetings) == 0 {
		if search {
			return "По запросу ничего не найдено."
		}
		return "Встреч в списке нет."
	}
	var out strings.Builder
	count := min(len(meetings), app.PageSize)
	for _, m := range meetings[:count] {
		description := m.Summary
		if description == "" {
			description = m.Transcript
		}
		if description == "" {
			description = m.Name
		}
		description = strings.Join(strings.Fields(description), " ")
		if chars := []rune(description); len(chars) > 110 {
			description = string(chars[:110]) + "…"
		}
		fmt.Fprintf(&out, "№%d · %s · %s\n%s\n\n", m.ID, m.CreatedAt.UTC().Format("02.01.2006"), m.Status, description)
	}
	if len(meetings) > count {
		if search {
			out.WriteString("Показаны 20 последних совпадений. Уточните запрос для более точного поиска.")
		} else {
			fmt.Fprintf(&out, "Следующая страница /list %d", meetings[count-1].ID)
		}
	}
	return strings.TrimSpace(out.String())
}

func ErrorMessage(err error) string {
	for _, known := range []error{app.ErrNotFound, app.ErrNotReady, app.ErrNoContext, app.ErrNotFailed, app.ErrInvalidFile, app.ErrInput, app.ErrUnavailable, app.ErrTimeout, app.ErrProviderLimit, app.ErrProviderAccess} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return app.ErrTimeout.Error()
	}
	return app.ErrUnavailable.Error()
}
