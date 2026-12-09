// Package demo implements deterministic, offline speech and LLM adapters.
package demo

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"smart_transcription/internal/app"
)

const Transcript = "Анна: релиз запланирован на пятницу.\nИван: до четверга проверю резервное копирование.\nАнна: подготовлю инструкцию по откату."

type Speech struct {
	Delay time.Duration
}

func (s Speech) Transcribe(ctx context.Context, file app.File) (string, error) {
	timer := time.NewTimer(s.Delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
	}
	if file.MediaType != "text/plain" {
		return Transcript, nil
	}
	content := strings.TrimSpace(strings.TrimPrefix(string(file.Data), "\uFEFF"))
	if !app.ValidText(content) || len(content) > 1<<20 || content == "DEMO_FAIL" {
		return "", errors.New("invalid demo transcript")
	}
	return content, nil
}

type LLM struct{}

func (LLM) Summarize(ctx context.Context, transcript string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if transcript == Transcript {
		return "Релиз в пятницу. Иван проверяет резервное копирование до четверга. Анна готовит инструкцию по откату.", nil
	}
	runes := []rune(transcript)
	if len(runes) > 360 {
		return string(runes[:360]) + "…", nil
	}
	return transcript, nil
}

func (LLM) Answer(ctx context.Context, transcript, question string) (string, error) {
	words := strings.FieldsFunc(strings.ToLower(question), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if transcript == Transcript {
		for _, word := range words {
			switch {
			case strings.HasPrefix(word, "релиз"):
				return "Релиз запланирован на пятницу.", nil
			case strings.HasPrefix(word, "резерв") || strings.HasPrefix(word, "копиров"):
				return "Иван проверит резервное копирование до четверга.", nil
			case strings.HasPrefix(word, "откат") || strings.HasPrefix(word, "инструкц"):
				return "Анна подготовит инструкцию по откату.", nil
			}
		}
		return "В демонстрационной встрече нет готового ответа на этот вопрос.", nil
	}
	best, bestScore := "", 0
	for _, line := range strings.FieldsFunc(transcript, func(r rune) bool { return r == '\n' || r == '.' || r == '!' || r == '?' }) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		lower := strings.ToLower(line)
		score := 0
		for _, word := range words {
			if len([]rune(word)) >= 3 && strings.Contains(lower, word) {
				score++
			}
		}
		if score > bestScore {
			best, bestScore = strings.TrimSpace(line), score
		}
	}
	if bestScore == 0 {
		return "В материалах встречи не найден подходящий фрагмент.", nil
	}
	return "Фрагмент встречи\n" + best, nil
}
