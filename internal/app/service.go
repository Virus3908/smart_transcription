package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/trace"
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

	MaxFileSize     = 20_000_000
	PageSize        = 20
	HistoryPageSize = 5
)

var (
	ErrUnknownReader  = errors.New("получатель должен сначала зарегистрироваться")
	ErrNotFound       = errors.New("встреча не найдена")
	ErrNotReady       = errors.New("материалы ещё не готовы")
	ErrNoContext      = errors.New("нет завершённых встреч")
	ErrNotFailed      = errors.New("повторить можно только задачу со статусом failed")
	ErrInvalidFile    = errors.New("файл пустой или превышает 20 МБ")
	ErrFileFormat     = errors.New("формат файла не поддерживается: нужен аудиофайл или .txt")
	ErrInput          = errors.New("проверьте аргументы команды")
	ErrUnavailable    = errors.New("сервис временно недоступен")
	ErrProviderLimit  = errors.New("достигнут лимит запросов или квота внешнего сервиса")
	ErrProviderAccess = errors.New("внешний сервис отклонил доступ")

	ErrTranscriptTooLong = errors.New("транскрипция слишком длинная для обработки моделью. Разделите запись или текст на части и загрузите их отдельно")
	ErrTimeout           = errors.New("операция не завершилась вовремя")
	ErrCanceled          = errors.New("операция отменена")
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

type Exchange struct {
	ID               int64
	Question, Answer string
}
type Metrics struct {
	ByStatus    map[Status]int64
	Failures    int64
	MeanSeconds float64
}

type Repository interface {
	Delete(ctx context.Context, ownerID, meetingID int64) error
	SetReader(ctx context.Context, ownerID, meetingID, readerID int64, grant bool) error
	// AnswerByMessage returns a zero meeting ID when there is no saved answer.
	AnswerByMessage(ctx context.Context, userID, messageID int64) (meetingID int64, answer string, err error)
	SaveAnswer(ctx context.Context, userID, meetingID, messageID int64, question, answer string) (savedMeetingID int64, savedAnswer string, err error)
	History(ctx context.Context, userID, meetingID, beforeExchangeID int64) ([]Exchange, error)
	Metrics(ctx context.Context, ownerID int64) (Metrics, error)
	Ping(ctx context.Context) error
	Register(ctx context.Context, userID int64) (bool, error)
	Create(ctx context.Context, ownerID, messageID int64, file File) (id int64, created bool, err error)
	List(ctx context.Context, userID, beforeMeetingID int64) ([]Meeting, error)
	Get(ctx context.Context, userID, meetingID int64) (Meeting, error)
	Status(ctx context.Context, userID, meetingID int64) (Meeting, error)
	Search(ctx context.Context, userID int64, query string) ([]Meeting, error)
	LatestCompleted(ctx context.Context, userID int64) (Meeting, error)
	Retry(ctx context.Context, ownerID, meetingID int64) error
}

type JobStore interface {
	Retryable(err error) bool
	Claim(context.Context) (Job, error)
	// ClaimedStatus returns an empty status if the job is missing or belongs to a different claim.
	// Completed jobs have no claim token and are returned as Completed.
	ClaimedStatus(ctx context.Context, meetingID int64, claimToken string) (Status, error)
	ClaimedTranscript(ctx context.Context, meetingID int64, claimToken string) (string, error)
	SaveTranscript(context.Context, int64, string, string) error
	SaveSummary(context.Context, int64, string, string) error
	Complete(context.Context, int64, string) error
	Fail(ctx context.Context, meetingID int64, claimToken string, from Status, description string) (changed bool, err error)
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
		s.log.Info("user registered", "user_id", user)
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
		s.log.Info("job created", "meeting_id", id, "status", Created, "bytes", len(file.Data), "user_id", user)
	} else {
		s.log.Info("duplicate upload", "meeting_id", id, "user_id", user)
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
	s.log.Info("job status updated", "meeting_id", id, "previous_status", Failed, "status", Created, "reason", "retry", "user_id", user)
	return nil
}

func (s *Service) Chat(ctx context.Context, user, id, messageID int64, question string) (int64, string, error) {
	if !ValidQuery(question) {
		return 0, "", ErrInput
	}
	if messageID > 0 {
		meetingID, answer, err := s.repo.AnswerByMessage(ctx, user, messageID)
		if err != nil || meetingID != 0 {
			return meetingID, answer, err
		}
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
	s.log.Info("llm answer requested", "meeting_id", meeting.ID, "user_id", user)
	started := time.Now()
	region := trace.StartRegion(callCtx, "llm.answer")
	answer, err := s.llm.Answer(callCtx, meeting.Transcript, question)
	region.End()
	elapsed := time.Since(started).Milliseconds()
	if err != nil || callCtx.Err() != nil || !ValidText(answer) {
		s.log.Warn("llm answer failed", "meeting_id", meeting.ID, "user_id", user, "duration_ms", elapsed)
		if errors.Is(err, ErrProviderLimit) || errors.Is(err, ErrProviderAccess) || errors.Is(err, ErrTranscriptTooLong) {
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
	s.log.Info("llm answer completed", "meeting_id", meeting.ID, "user_id", user, "duration_ms", elapsed)
	return s.repo.SaveAnswer(ctx, user, meeting.ID, messageID, question, answer)
}

func (s *Service) Delete(ctx context.Context, user, id int64) error {
	return s.repo.Delete(ctx, user, id)
}

func (s *Service) SetReader(ctx context.Context, user, id, reader int64, grant bool) error {
	if user == reader || reader == 0 {
		return ErrInput
	}
	return s.repo.SetReader(ctx, user, id, reader, grant)
}

func (s *Service) History(ctx context.Context, user, id, before int64) ([]Exchange, error) {
	return s.repo.History(ctx, user, id, before)
}

func (s *Service) Metrics(ctx context.Context, user int64) (Metrics, error) {
	return s.repo.Metrics(ctx, user)
}

func (s *Service) Health(ctx context.Context) error { return s.repo.Ping(ctx) }

func ValidText(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func ValidQuery(value string) bool {
	return ValidText(value) && utf8.RuneCountInString(value) <= 4000
}
