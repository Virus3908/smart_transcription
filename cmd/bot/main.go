package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
	"smart_transcription/internal/config"
	"smart_transcription/internal/demo"
	"smart_transcription/internal/postgres"
	"smart_transcription/internal/telegram"
	"smart_transcription/internal/worker"
)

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

func run(parent context.Context, log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	speech, llm, err := providers(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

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

	startup, stopStartup := context.WithTimeout(ctx, max(30*time.Second, cfg.DBTimeout))
	defer stopStartup()
	lock, err := dbpool.Acquire(startup)
	if err != nil {
		return errors.New("не удалось подключиться к PostgreSQL")
	}
	lockConn := lock.Hijack()
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), cfg.DBTimeout)
		defer cancel()
		_ = lockConn.Close(closeCtx)
	}()
	var acquired bool
	if err := lockConn.QueryRow(startup, "SELECT pg_try_advisory_lock(179321, 2)").Scan(&acquired); err != nil {
		return errors.New("не удалось получить блокировку экземпляра в PostgreSQL")
	}
	if !acquired {
		return errors.New("бот уже запущен с этой базой")
	}

	store := postgres.New(dbpool)
	if err := store.Migrate(startup); err != nil {
		logDBError(log, err)
		return errors.New("не удалось применить миграции PostgreSQL")
	}
	if err := store.Recover(startup); err != nil {
		logDBError(log, err)
		return errors.New("не удалось восстановить очередь PostgreSQL")
	}
	stopStartup()

	service := app.New(store, llm, log, cfg.ProviderTimeout)
	workers := worker.New(store, speech, llm, log, cfg.Workers, cfg.ProviderTimeout, cfg.DBTimeout)
	controller := commands.New(service, workers.Wake)
	bot := telegram.New(cfg.Token, controller, log, cfg.RequestTimeout)

	done := make(chan struct{})
	go func() {
		defer close(done)
		workers.Run(ctx)
	}()
	lockDone := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				lockDone <- nil
				return
			case <-ticker.C:
				check, cancelCheck := context.WithTimeout(ctx, cfg.DBTimeout)
				err := lockConn.Ping(check)
				cancelCheck()
				if err != nil && ctx.Err() == nil {
					lockDone <- errors.New("потеряно соединение с блокировкой экземпляра PostgreSQL")
					cancel()
					return
				}
			}
		}
	}()

	log.Info("bot started", "workers", cfg.Workers, "speech_provider", cfg.SpeechProvider, "llm_provider", cfg.LLMProvider)
	err = bot.Run(ctx)
	cancel()
	<-done
	lockErr := <-lockDone
	return errors.Join(err, lockErr)
}

func providers(cfg config.Config) (app.Speech, app.LLM, error) {
	if cfg.SpeechProvider != "mock" {
		return nil, nil, fmt.Errorf("SPEECH_PROVIDER поддерживает значение mock")
	}
	if cfg.LLMProvider != "mock" {
		return nil, nil, fmt.Errorf("LLM_PROVIDER поддерживает значение mock")
	}
	return demo.Speech{Delay: 2 * time.Second}, demo.LLM{}, nil
}

func logDBError(log *slog.Logger, err error) {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		log.Error("postgres operation failed", "sqlstate", state.SQLState())
	}
}
