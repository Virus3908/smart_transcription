package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"smart_transcription/internal/app"
)

const Help = "Пришлите голосовое сообщение, аудиофайл (до 20 МБ) или текстовый файл .txt (UTF-8, до 1 МиБ).\n\n" +
	"/list — встречи\n/status ID — статус и ошибка\n/get ID — выжимка и полная транскрипция\n" +
	"/find фраза — поиск по встречам\n/chat вопрос — вопрос по последней готовой встрече\n" +
	"/chat #ID вопрос — вопрос по выбранной встрече\n/retry ID — повторить неуспешную обработку\n" +
	"/export ID — скачать транскрипцию\n/delete ID — удалить свою встречу\n" +
	"/share ID получатель · /unshare ID получатель — выдать или отозвать доступ на чтение\n" +
	"/whoami — ваш ID для обмена\n/history ID — мои вопросы и ответы\n/health — связь с БД\n/metrics — мои задачи\n\n" +
	"ID можно писать через подчёркивание: /status_2 — так команды в ответах бота открываются одним нажатием."

// MenuCommand is an entry of the bot menu that Telegram shows next to the input field.
type MenuCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

var Menu = []MenuCommand{
	{"list", "Мои встречи"},
	{"find", "Поиск по встречам"},
	{"chat", "Вопрос по последней встрече"},
	{"status", "Статус встречи"},
	{"get", "Выжимка и транскрипция"},
	{"export", "Скачать транскрипцию"},
	{"retry", "Повторить обработку"},
	{"history", "Мои вопросы по встрече"},
	{"whoami", "Мой ID для обмена"},
	{"metrics", "Статистика задач"},
	{"help", "Справка"},
}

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
	return fmt.Sprintf("Встреча №%d принята. Статус: /status_%d", id, id), nil
}

// link formats a command with arguments so that Telegram renders it as one tappable command.
func link(command string, args ...int64) string {
	for _, arg := range args {
		command += "_" + strconv.FormatInt(arg, 10)
	}
	return "/" + command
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

func Parse(text string) (string, string) {
	command, arg := split(text)
	command = strings.TrimPrefix(strings.ToLower(command), "/")
	command, _, _ = strings.Cut(command, "@")
	// "/status_2" is the tappable form of "/status 2".
	if name, ids, ok := strings.Cut(command, "_"); ok && ids != "" {
		parts := strings.Split(ids, "_")
		if !slices.ContainsFunc(parts, func(part string) bool { _, err := strconv.ParseUint(part, 10, 63); return err != nil }) {
			command = name
			arg = strings.TrimSpace(strings.Join(parts, " ") + " " + arg)
		}
	}
	return command, arg
}

func (c *Controller) Text(ctx context.Context, user, messageID int64, text string) (string, error) {
	command, arg := Parse(text)
	if err := c.service.Register(ctx, user); err != nil {
		return "", err
	}
	switch command {
	case "whoami":
		if user < 0 {
			return fmt.Sprintf("cli:%d", -user), nil
		}
		return fmt.Sprintf("tg:%d", user), nil
	case "metrics":
		m, err := c.service.Metrics(ctx, user)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		for _, status := range []app.Status{app.Created, app.Processing, app.Transcribed, app.Summarized, app.Completed, app.Failed} {
			fmt.Fprintf(&b, "%s — %d\n", status, m.ByStatus[status])
		}
		fmt.Fprintf(&b, "Неудачных попыток — %d\nСреднее время обработки завершённой встречи — %.3f с", m.Failures, m.MeanSeconds)
		return b.String(), nil
	case "health":
		if err := c.service.Health(ctx); err != nil {
			return "", err
		}
		return "PostgreSQL доступна.", nil
	case "share", "unshare":
		meeting, target := split(arg)
		id, err := parseID(meeting)
		if err != nil {
			return "", err
		}
		prefix, number, ok := strings.Cut(target, ":")
		if !ok || (prefix != "cli" && prefix != "tg") {
			return "", app.ErrInput
		}
		reader, err := parseID(number)
		if err != nil {
			return "", err
		}
		if prefix == "cli" {
			reader = -reader
		}
		if err = c.service.SetReader(ctx, user, id, reader, command == "share"); err != nil {
			return "", err
		}
		if command == "share" {
			return "Доступ на чтение предоставлен.", nil
		}
		return "Доступ отозван.", nil
	case "history":
		if arg == "" {
			return c.pick(ctx, user, command)
		}
		return c.history(ctx, user, arg)
	case "start":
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
		return formatList(meetings, false, ""), err
	case "find":
		if arg == "" {
			return "Напишите фразу после команды, например: /find релиз", nil
		}
		meetings, err := c.service.Find(ctx, user, arg)
		return formatList(meetings, true, ""), err
	case "status", "get", "retry", "delete", "export":
		if arg == "" {
			return c.pick(ctx, user, command)
		}
		id, err := parseID(arg)
		if err != nil {
			return "", err
		}
		return c.byID(ctx, user, id, command)
	case "chat":
		if arg == "" {
			return "Задайте вопрос после команды: /chat Когда релиз?\nДля конкретной встречи: /chat #2 Когда релиз?", nil
		}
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
		meeting, answer, err := c.service.Chat(ctx, user, id, messageID, arg)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Встреча №%d\n\n%s", meeting, answer), nil
	default:
		return "Неизвестная команда. Команды доступны через /help.", nil
	}
}

func (c *Controller) byID(ctx context.Context, user, id int64, command string) (string, error) {
	if command == "delete" {
		if err := c.service.Delete(ctx, user, id); err != nil {
			return "", err
		}
		return fmt.Sprintf("Встреча №%d удалена.", id), nil
	}
	if command == "retry" {
		if err := c.service.Retry(ctx, user, id); err != nil {
			return "", err
		}
		c.wake()
		return fmt.Sprintf("Встреча №%d снова в очереди. Статус: %s", id, link("status", id)), nil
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
		return response + "\n\n" + actions(m), nil
	}
	m, err := c.service.Get(ctx, user, id)
	if err != nil {
		return "", err
	}
	if m.Transcript == "" {
		return "", app.ErrNotReady
	}
	if command == "export" {
		return m.Transcript, nil
	}
	response := fmt.Sprintf("Встреча №%d — %s\n%s\n\n", m.ID, m.Name, actions(m))
	if m.Summary != "" {
		response += "Выжимка\n" + m.Summary + "\n\n"
	}
	return response + "Транскрипция\n" + m.Transcript, nil
}

func (c *Controller) history(ctx context.Context, user int64, arg string) (string, error) {
	meeting, cursor := split(arg)
	id, err := parseID(meeting)
	if err != nil {
		return "", err
	}
	var before int64
	if cursor != "" {
		before, err = parseID(cursor)
		if err != nil {
			return "", err
		}
	}
	items, err := c.service.History(ctx, user, id, before)
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "Вы ещё не задавали вопросов по этой встрече.", nil
	}
	var b strings.Builder
	for _, item := range items[:min(len(items), app.HistoryPageSize)] {
		fmt.Fprintf(&b, "Вопрос: %s\nОтвет: %s\n\n", item.Question, item.Answer)
	}
	if len(items) > app.HistoryPageSize {
		fmt.Fprintf(&b, "Следующая страница %s", link("history", id, items[app.HistoryPageSize-1].ID))
	}
	return strings.TrimSpace(b.String()), nil
}

// actions lists the next steps for a meeting in its current status.
func actions(m app.Meeting) string {
	switch m.Status {
	case app.Completed:
		return fmt.Sprintf("Выжимка %s · Файл %s · История %s\nВопрос: /chat #%d текст вопроса",
			link("get", m.ID), link("export", m.ID), link("history", m.ID), m.ID)
	case app.Failed:
		return fmt.Sprintf("Повторить %s · Статус %s", link("retry", m.ID), link("status", m.ID))
	default:
		return "Обновить статус " + link("status", m.ID)
	}
}

// pick answers a menu command sent without an ID with the user's meetings to choose from.
func (c *Controller) pick(ctx context.Context, user int64, command string) (string, error) {
	meetings, err := c.service.List(ctx, user, 0)
	if err != nil {
		return "", err
	}
	if command == "retry" {
		meetings = slices.DeleteFunc(meetings, func(m app.Meeting) bool { return m.Status != app.Failed })
		if len(meetings) == 0 {
			return "Среди последних встреч нет неудачных обработок.", nil
		}
	}
	if len(meetings) == 0 {
		return formatList(meetings, false, command), nil
	}
	return "Выберите встречу:\n\n" + formatList(meetings, false, command), nil
}

// formatList renders meetings with tappable commands. A non-empty action replaces
// the per-status command; deletion stays untappable so it cannot happen by accident.
func formatList(meetings []app.Meeting, search bool, action string) string {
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
		var next string
		switch {
		case action == "delete":
			next = fmt.Sprintf("Удалить: /delete %d", m.ID)
		case action != "":
			next = link(action, m.ID)
		case m.Status == app.Completed:
			next = link("get", m.ID)
		case m.Status == app.Failed:
			next = link("retry", m.ID) + " · " + link("status", m.ID)
		default:
			next = link("status", m.ID)
		}
		fmt.Fprintf(&out, "№%d · %s · %s\n%s\n%s\n\n", m.ID, m.CreatedAt.UTC().Format("02.01.2006"), m.Status, description, next)
	}
	if len(meetings) > count {
		switch {
		case search:
			out.WriteString("Показаны 20 наиболее подходящих совпадений. Уточните запрос для более точного поиска.")
		case action == "":
			fmt.Fprintf(&out, "Следующая страница %s", link("list", meetings[count-1].ID))
		default:
			fmt.Fprintf(&out, "Более ранние встречи: %s", link("list", meetings[count-1].ID))
		}
	}
	return strings.TrimSpace(out.String())
}

// ErrorMessage returns text that is safe to show to the user. Only ErrInput keeps
// its wrapped details, because those are always written by this application.
func ErrorMessage(err error) string {
	if errors.Is(err, app.ErrInput) {
		return err.Error()
	}
	for _, known := range []error{app.ErrUnknownReader, app.ErrNotFound, app.ErrNotReady, app.ErrNoContext, app.ErrNotFailed, app.ErrInvalidFile, app.ErrFileFormat, app.ErrUnavailable, app.ErrTimeout, app.ErrCanceled, app.ErrProviderLimit, app.ErrProviderAccess, app.ErrTranscriptTooLong} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return app.ErrTimeout.Error()
	case errors.Is(err, context.Canceled):
		return app.ErrCanceled.Error()
	}
	return app.ErrUnavailable.Error()
}

// LogHidden logs an error whose cause ErrorMessage hides from the user. The error
// text is omitted because it can contain user data.
func LogHidden(log *slog.Logger, err error) {
	if ErrorMessage(err) != app.ErrUnavailable.Error() {
		return
	}
	attrs := []any{"error_type", "operation_failed"}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		attrs = append(attrs, "sqlstate", state.SQLState())
	}
	log.Warn("command failed", attrs...)
}
