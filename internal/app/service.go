package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

type Status string

const (
	Created     Status = "created"
	Processing  Status = "processing"
	Transcribed Status = "transcribed"
	Summarized  Status = "summarized"
	Completed   Status = "completed"
	Failed      Status = "failed"

	MaxFileSize = 20_000_000
	PageSize    = 20
)

var (
	ErrNotFound       = errors.New("встреча не найдена")
	ErrNotReady       = errors.New("материалы ещё не готовы")
	ErrNoContext      = errors.New("нет завершённых встреч")
	ErrNotFailed      = errors.New("повторить можно только задачу со статусом failed")
	ErrInvalidFile    = errors.New("файл пустой или превышает 20 МБ")
	ErrInput          = errors.New("проверьте аргументы команды")
	ErrUnavailable    = errors.New("сервис временно недоступен")
	ErrProviderLimit  = errors.New("достигнут лимит запросов или квота LLM-сервиса")
	ErrProviderAccess = errors.New("LLM-сервис отклонил доступ")
	ErrTimeout        = errors.New("операция не завершилась вовремя")
)

type File struct {
	Name      string
	MediaType string
	Data      []byte
}

type Meeting struct {
	ID                         int64
	Name                       string
	Status                     Status
	CreatedAt, UpdatedAt       time.Time
	Transcript, Summary, Error string
}

type Job struct {
	ID         int64
	ClaimToken string
	File       File
}

type Repository interface {
	Register(context.Context, int64) (bool, error)
	Create(context.Context, int64, int64, File) (id int64, created bool, err error)
	List(context.Context, int64, int64) ([]Meeting, error)
	Get(context.Context, int64, int64) (Meeting, error)
	Status(context.Context, int64, int64) (Meeting, error)
	Search(context.Context, int64, string) ([]Meeting, error)
	LatestCompleted(context.Context, int64) (Meeting, error)
	Retry(context.Context, int64, int64) error
}

type JobStore interface {
	Claim(context.Context) (Job, error)
	SaveTranscript(context.Context, int64, string, string) error
	SaveSummary(context.Context, int64, string, string) error
	Complete(context.Context, int64, string) error
	Fail(context.Context, int64, string, string) (changed bool, err error)
	Requeue(context.Context, int64, string) (changed bool, err error)
}

type Speech interface {
	Transcribe(context.Context, File) (string, error)
}

type LLM interface {
	Summarize(context.Context, string) (string, error)
	Answer(context.Context, string, string) (string, error)
}

type Service struct {
	repo    Repository
	llm     LLM
	log     *slog.Logger
	timeout time.Duration
}

func New(repo Repository, llm LLM, log *slog.Logger, timeout time.Duration) *Service {
	return &Service{repo: repo, llm: llm, log: log, timeout: timeout}
}

func (s *Service) Register(ctx context.Context, user int64) error {
	created, err := s.repo.Register(ctx, user)
	if created && err == nil {
		s.log.Info("user registered")
	}
	return err
}

func (s *Service) Upload(ctx context.Context, user, message int64, file File) (int64, error) {
	if len(file.Data) == 0 || len(file.Data) > MaxFileSize {
		return 0, ErrInvalidFile
	}
	id, created, err := s.repo.Create(ctx, user, message, file)
	if err != nil {
		return 0, err
	}
	if created {
		s.log.Info("job created", "meeting_id", id, "status", Created, "bytes", len(file.Data))
	} else {
		s.log.Info("duplicate upload", "meeting_id", id)
	}
	return id, nil
}

func (s *Service) List(ctx context.Context, user, before int64) ([]Meeting, error) {
	return s.repo.List(ctx, user, before)
}

func (s *Service) Get(ctx context.Context, user, id int64) (Meeting, error) {
	return s.repo.Get(ctx, user, id)
}

func (s *Service) Status(ctx context.Context, user, id int64) (Meeting, error) {
	return s.repo.Status(ctx, user, id)
}

func (s *Service) Find(ctx context.Context, user int64, query string) ([]Meeting, error) {
	if !ValidQuery(query) {
		return nil, ErrInput
	}
	return s.repo.Search(ctx, user, query)
}

func (s *Service) Retry(ctx context.Context, user, id int64) error {
	if err := s.repo.Retry(ctx, user, id); err != nil {
		return err
	}
	s.log.Info("job status updated", "meeting_id", id, "previous_status", Failed, "status", Created, "reason", "retry")
	return nil
}

func (s *Service) Chat(ctx context.Context, user, id int64, question string) (int64, string, error) {
	if !ValidQuery(question) {
		return 0, "", ErrInput
	}
	var meeting Meeting
	var err error
	if id == 0 {
		meeting, err = s.repo.LatestCompleted(ctx, user)
	} else {
		meeting, err = s.repo.Get(ctx, user, id)
	}
	if err != nil {
		return 0, "", err
	}
	if meeting.Status != Completed {
		return 0, "", ErrNotReady
	}
	callCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	s.log.Info("llm answer requested", "meeting_id", meeting.ID)
	answer, err := s.llm.Answer(callCtx, meeting.Transcript, question)
	if err != nil || callCtx.Err() != nil || !ValidText(answer) {
		s.log.Warn("llm answer failed", "meeting_id", meeting.ID)
		if errors.Is(err, ErrProviderLimit) || errors.Is(err, ErrProviderAccess) {
			return 0, "", err
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return 0, "", ErrTimeout
		}
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", fmt.Errorf("llm: %w", ErrUnavailable)
	}
	return meeting.ID, answer, nil
}

func ValidText(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func ValidQuery(value string) bool {
	return ValidText(value) && utf8.RuneCountInString(value) <= 4000
}
