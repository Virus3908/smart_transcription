package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
	"smart_transcription/internal/config"
	"smart_transcription/internal/demo"
	"smart_transcription/internal/openai"
	"smart_transcription/internal/postgres"
	"smart_transcription/internal/telegram"
	"smart_transcription/internal/worker"
)

const (
	lockCheckInterval = 2 * time.Second
	minReconnectDelay = time.Second
	maxReconnectDelay = 10 * time.Second
)

var errInstanceLockLost = errors.New("потеряно соединение с блокировкой экземпляра PostgreSQL")
var errPostgresUnavailable = errors.New("PostgreSQL временно недоступна")

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("bot stopped", "error", err.Error())
		os.Exit(1)
	}
	log.Info("bot stopped")
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	speech, llm, err := providers(cfg)
	if err != nil {
		return err
	}
	dbConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return errors.New("некорректный DATABASE_URL")
	}
	dbConfig.MaxConns = int32(cfg.Workers + 3)
	dbpool, err := pgxpool.NewWithConfig(ctx, dbConfig)
	if err != nil {
		return errors.New("не удалось инициализировать PostgreSQL")
	}
	defer dbpool.Close()

	store := postgres.New(dbpool)
	service := app.New(store, llm, log, cfg.ProviderTimeout)
	workers := worker.New(store, speech, llm, log, cfg.Workers, cfg.ProviderTimeout, cfg.DBTimeout)
	controller := commands.New(service, workers.Wake)
	bot := telegram.New(cfg.Token, controller, log, cfg.RequestTimeout)
	return superviseInstance(ctx, dbpool, cfg.DBTimeout, log, func(ctx context.Context) error {
		log.Info("bot started", "workers", cfg.Workers, "speech_provider", cfg.SpeechProvider, "llm_provider", cfg.LLMProvider)
		return serveInstance(ctx, workers.Run, bot.Run)
	})
}

func superviseInstance(ctx context.Context, pool *pgxpool.Pool, dbTimeout time.Duration, log *slog.Logger, serve func(context.Context) error) error {
	var reconnectDelay time.Duration
	first := true
	for ctx.Err() == nil {
		if reconnectDelay > 0 {
			timer := time.NewTimer(reconnectDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}

		lockConn, err := openInstance(ctx, pool, dbTimeout, log, first)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if first && !errors.Is(err, errPostgresUnavailable) {
				return err
			}
			reconnectDelay = min(max(minReconnectDelay, reconnectDelay*2), maxReconnectDelay)
			log.Warn("postgres instance recovery failed", "error", err.Error(), "retry_in", reconnectDelay.String())
			continue
		}
		first = false
		if ctx.Err() == nil {
			err = runLockSession(ctx, lockConn, dbTimeout, serve)
		}
		closeInstanceLock(lockConn, dbTimeout)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, errInstanceLockLost) {
			return err
		}
		reconnectDelay = minReconnectDelay
		log.Warn("postgres instance lock lost", "retry_in", reconnectDelay.String())
	}
	return nil
}

func openInstance(ctx context.Context, pool *pgxpool.Pool, dbTimeout time.Duration, log *slog.Logger, first bool) (*pgx.Conn, error) {
	timeout := dbTimeout
	if first {
		timeout = max(30*time.Second, timeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lock, err := pool.Acquire(ctx)
	if err != nil {
		return nil, startupDBError("не удалось подключиться к PostgreSQL", err)
	}
	lockConn := lock.Hijack()
	ready := false
	defer func() {
		if !ready {
			closeInstanceLock(lockConn, dbTimeout)
		}
	}()
	var acquired bool
	if err := lockConn.QueryRow(ctx, "SELECT pg_try_advisory_lock(179321, 2)").Scan(&acquired); err != nil {
		return nil, startupDBError("не удалось получить блокировку экземпляра в PostgreSQL", err)
	}
	if !acquired {
		return nil, errors.New("бот уже запущен с этой базой")
	}

	if first {
		if err := postgres.New(pool).Migrate(ctx); err != nil {
			logDBError(log, err)
			return nil, startupDBError("не удалось применить миграции PostgreSQL", err)
		}
	}
	if err := postgres.Recover(ctx, lockConn); err != nil {
		logDBError(log, err)
		return nil, startupDBError("не удалось восстановить очередь PostgreSQL", err)
	}
	ready = true
	return lockConn, nil
}

// Keep connection details out of logs while distinguishing outages from setup errors.
func startupDBError(operation string, err error) error {
	var serverErr *pgconn.PgError
	var netErr net.Error
	if errors.As(err, &serverErr) {
		code := serverErr.Code
		if strings.HasPrefix(code, "08") || code == "53300" || code == "57P01" || code == "57P02" || code == "57P03" {
			return fmt.Errorf("%s (SQLSTATE %s): %w", operation, code, errPostgresUnavailable)
		}
		return fmt.Errorf("%s (SQLSTATE %s)", operation, code)
	}
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || pgconn.Timeout(err) {
		return fmt.Errorf("%s: %w", operation, errPostgresUnavailable)
	}
	return errors.New(operation)
}

func closeInstanceLock(conn *pgx.Conn, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = conn.Close(ctx)
}

func serveInstance(ctx context.Context, workers func(context.Context), poll func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		workers(ctx)
	}()
	err := poll(ctx)
	cancel()
	<-done
	return err
}

func runLockSession(ctx context.Context, conn *pgx.Conn, dbTimeout time.Duration, serve func(context.Context) error) error {
	session, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	// Keep the lock connection alive while the workers finish shutdown cleanup.
	lockCtx := context.WithoutCancel(ctx)
	stopWatch := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(lockCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				if pingInstance(lockCtx, conn, dbTimeout) != nil {
					stop(errInstanceLockLost)
					return
				}
			}
		}
	}()
	err := serve(session)
	close(stopWatch)
	<-done
	if errors.Is(context.Cause(session), errInstanceLockLost) {
		return errInstanceLockLost
	}
	// Another instance can start polling and cause a Telegram conflict before the next lock check.
	if err != nil && ctx.Err() == nil && pingInstance(ctx, conn, dbTimeout) != nil {
		return errInstanceLockLost
	}
	return err
}

func pingInstance(ctx context.Context, conn *pgx.Conn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return conn.Ping(ctx)
}

func providers(cfg config.Config) (app.Speech, app.LLM, error) {
	if cfg.SpeechProvider != "mock" {
		return nil, nil, fmt.Errorf("SPEECH_PROVIDER поддерживает значение mock")
	}
	speech := demo.Speech{Delay: 2 * time.Second}
	switch cfg.LLMProvider {
	case "mock":
		return speech, demo.LLM{}, nil
	case "openai":
		llm, err := openai.New(cfg.OpenAIBaseURL, cfg.OpenAIModel, cfg.OpenAIKey)
		if err != nil {
			return nil, nil, err
		}
		return speech, llm, nil
	default:
		return nil, nil, errors.New("LLM_PROVIDER поддерживает mock и openai")
	}
}

func logDBError(log *slog.Logger, err error) {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		log.Error("postgres operation failed", "sqlstate", state.SQLState())
	}
}
