// Package cli provides the local command-line interface and interactive menu.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
)

const usage = "использование: bot cli -user ID КОМАНДА [аргументы], для меню выберите tui"

type session struct {
	controller *commands.Controller
	user       int64
	timeout    time.Duration
	log        *slog.Logger
}

// Run executes one command or the interactive menu. Returned errors are ready to show to the user.
func Run(ctx context.Context, args []string, controller *commands.Controller, timeout time.Duration, in io.Reader, out io.Writer, log *slog.Logger) error {
	flags := flag.NewFlagSet("cli", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	user := flags.Int64("user", 0, "локальный ID пользователя (>0)")
	if err := flags.Parse(args); err != nil || *user < 1 || flags.NArg() == 0 {
		return errors.New(usage)
	}
	// Negative IDs keep CLI users apart from Telegram users in the same table.
	s := session{controller: controller, user: -*user, timeout: timeout, log: log}
	if flags.Arg(0) == "tui" {
		return s.menu(ctx, in, out)
	}
	result, err := s.execute(ctx, flags.Args())
	if err != nil {
		return errors.New(terminalText(s.message(err)))
	}
	_, err = fmt.Fprintln(out, terminalText(result))
	return err
}

func (s session) execute(ctx context.Context, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	command := strings.TrimPrefix(strings.ToLower(args[0]), "/")
	switch command {
	case "load":
		if len(args) != 2 {
			return "", fmt.Errorf("%w: укажите путь к аудио или .txt", app.ErrInput)
		}
		file, err := load(args[1])
		if err != nil {
			return "", err
		}
		return s.controller.Upload(ctx, s.user, 0, file)
	case "export":
		if len(args) < 2 || len(args) > 3 {
			return "", fmt.Errorf("%w: использование export ID [файл]", app.ErrInput)
		}
		transcript, err := s.controller.Text(ctx, s.user, 0, "export "+args[1])
		if err != nil {
			return "", err
		}
		path := "meeting-" + args[1] + ".txt"
		if len(args) == 3 {
			path = args[2]
		}
		if err := export(path, transcript); err != nil {
			return "", err
		}
		return "Транскрипция сохранена в " + path, nil
	default:
		return s.controller.Text(ctx, s.user, 0, strings.Join(args, " "))
	}
}

func (s session) message(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "файл не найден"
	case errors.Is(err, fs.ErrExist):
		return "файл уже существует, укажите другой путь"
	case errors.Is(err, fs.ErrPermission):
		return "нет доступа к файлу"
	}
	commands.LogHidden(s.log, err)
	return commands.ErrorMessage(err)
}

func load(path string) (app.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return app.File{}, err
	}
	if !info.Mode().IsRegular() {
		return app.File{}, fmt.Errorf("%w: укажите путь к файлу, а не к каталогу", app.ErrInput)
	}
	if info.Size() == 0 || info.Size() > app.MaxFileSize {
		return app.File{}, app.ErrInvalidFile
	}
	media := "audio/*"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".txt":
		media = "text/plain"
	case ".ogg", ".oga", ".mp3", ".wav", ".m4a", ".aac", ".flac", ".opus", ".aiff", ".amr":
	default:
		return app.File{}, app.ErrFileFormat
	}
	f, err := os.Open(path)
	if err != nil {
		return app.File{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, app.MaxFileSize+1))
	return app.File{Name: filepath.Base(path), MediaType: media, Data: data}, err
}

func export(path, transcript string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(transcript)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
	}
	return err
}

var menuItems = []struct{ name, label, args string }{
	{"load", "Загрузить встречу", "путь к файлу"}, {"list", "Список встреч", ""},
	{"status", "Статус", "ID"}, {"get", "Открыть встречу", "ID"},
	{"find", "Поиск", "запрос"}, {"chat", "Задать вопрос", "[#ID] вопрос"},
	{"history", "История вопросов", "ID [курсор]"}, {"export", "Сохранить транскрипцию", "ID [путь]"},
	{"share", "Предоставить доступ", "ID получатель"}, {"unshare", "Отозвать доступ", "ID получатель"},
	{"delete", "Удалить встречу", "ID"}, {"retry", "Повторить обработку", "ID"},
	{"whoami", "Мой ID", ""}, {"metrics", "Мои метрики", ""}, {"health", "Состояние БД", ""},
}

func (s session) menu(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	for ctx.Err() == nil {
		fmt.Fprintln(out, "\nВстречи")
		for i, item := range menuItems {
			fmt.Fprintf(out, "%2d  %s\n", i+1, item.label)
		}
		fmt.Fprint(out, " 0  Выход\nВыберите действие > ")
		if !scanner.Scan() {
			return stopped(ctx, scanner.Err())
		}
		n, err := strconv.Atoi(strings.TrimSpace(scanner.Text()))
		if err != nil || n < 0 || n > len(menuItems) {
			continue
		}
		if n == 0 {
			return nil
		}
		item := menuItems[n-1]
		args := []string{item.name}
		if item.args != "" {
			fmt.Fprintf(out, "%s > ", item.args)
			if !scanner.Scan() {
				return stopped(ctx, scanner.Err())
			}
			input := strings.TrimSpace(scanner.Text())
			if item.name == "export" {
				id, path, ok := strings.Cut(input, " ")
				args = append(args, id)
				if ok {
					args = append(args, strings.TrimSpace(path))
				}
			} else {
				args = append(args, input)
			}
		}
		result, err := s.execute(ctx, args)
		if err != nil {
			result = s.message(err)
		}
		fmt.Fprintln(out, terminalText(result))
	}
	return nil
}

func terminalText(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
}

// stopped treats closed input as a normal exit, because shutdown closes stdin.
func stopped(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return nil
	}
	return errors.New("не удалось прочитать ввод")
}
