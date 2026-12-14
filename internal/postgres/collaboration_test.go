package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
	"smart_transcription/internal/postgres"
)

func complete(t *testing.T, ctx context.Context, store *postgres.Store, owner, message int64, name, transcript, summary string) int64 {
	t.Helper()
	id, _, err := store.Create(ctx, owner, message, app.File{Name: name, MediaType: "text/plain", Data: []byte(transcript)})
	must(t, err)
	job, err := store.Claim(ctx)
	must(t, err)
	if job.ID != id {
		t.Fatalf("claimed %d, want %d", job.ID, id)
	}
	must(t, store.SaveTranscript(ctx, id, job.ClaimToken, transcript))
	must(t, store.SaveSummary(ctx, id, job.ClaimToken, summary))
	must(t, store.Complete(ctx, id, job.ClaimToken))
	return id
}

func TestSharingHistoryAndDelete(t *testing.T) {
	store, db := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner, reader, stranger = 100, -200, 300
	for _, user := range []int64{owner, reader, stranger} {
		_, err := store.Register(ctx, user)
		must(t, err)
	}
	id := complete(t, ctx, store, owner, 1, "release.txt", "Иван проверит резервное копирование.", "Релиз в пятницу.")

	expect := func(name string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("%s: got %v, want %v", name, err, want)
		}
	}
	expect("unregistered reader", store.SetReader(ctx, owner, id, 999, true), app.ErrUnknownReader)
	expect("share by non-owner", store.SetReader(ctx, reader, id, stranger, true), app.ErrNotFound)
	must(t, store.SetReader(ctx, owner, id, reader, true))
	must(t, store.SetReader(ctx, owner, id, reader, true))

	if m, err := store.Get(ctx, reader, id); err != nil || m.Summary != "Релиз в пятницу." {
		t.Fatalf("reader get: %+v, %v", m, err)
	}
	if list, err := store.List(ctx, reader, 0); err != nil || len(list) != 1 || list[0].ID != id {
		t.Fatalf("reader list: %+v, %v", list, err)
	}
	if found, err := store.Search(ctx, reader, "резервное"); err != nil || len(found) != 1 {
		t.Fatalf("reader search: %+v, %v", found, err)
	}
	_, err := store.Get(ctx, stranger, id)
	expect("stranger get", err, app.ErrNotFound)
	expect("reader delete", store.Delete(ctx, reader, id), app.ErrNotFound)
	expect("reader retry", store.Retry(ctx, reader, id), app.ErrNotFound)

	history, err := store.History(ctx, owner, id, 0)
	if err != nil || history != nil {
		t.Fatalf("empty history: %+v, %v", history, err)
	}
	_, err = store.History(ctx, stranger, id, 0)
	expect("stranger history", err, app.ErrNotFound)
	_, _, err = store.SaveAnswer(ctx, stranger, id, 0, "q", "a")
	expect("stranger answer", err, app.ErrNotFound)
	_, _, err = store.SaveAnswer(ctx, reader, id, 0, "вопрос читателя", "ответ")
	must(t, err)
	for i := range app.HistoryPageSize + 2 {
		_, _, err := store.SaveAnswer(ctx, owner, id, 0, fmt.Sprintf("вопрос %d", i), "ответ")
		must(t, err)
	}
	page, err := store.History(ctx, owner, id, 0)
	must(t, err)
	if len(page) != app.HistoryPageSize+1 || page[0].Question != fmt.Sprintf("вопрос %d", app.HistoryPageSize+1) {
		t.Fatalf("first history page: %+v", page)
	}
	rest, err := store.History(ctx, owner, id, page[app.HistoryPageSize-1].ID)
	must(t, err)
	if len(rest) != 2 || rest[1].Question != "вопрос 0" {
		t.Fatalf("second history page: %+v", rest)
	}
	if own, err := store.History(ctx, reader, id, 0); err != nil || len(own) != 1 || own[0].Question != "вопрос читателя" {
		t.Fatalf("reader sees only own questions: %+v, %v", own, err)
	}

	metrics, err := store.Metrics(ctx, owner)
	must(t, err)
	if metrics.ByStatus[app.Completed] != 1 || metrics.Failures != 0 {
		t.Fatalf("metrics: %+v", metrics)
	}
	if metrics, err := store.Metrics(ctx, reader); err != nil || len(metrics.ByStatus) != 0 {
		t.Fatalf("shared meeting counted for reader: %+v, %v", metrics, err)
	}

	must(t, store.SetReader(ctx, owner, id, reader, false))
	_, err = store.Get(ctx, reader, id)
	expect("revoked reader", err, app.ErrNotFound)

	must(t, store.SetReader(ctx, owner, id, reader, true))
	must(t, store.Delete(ctx, owner, id))
	expect("second delete", store.Delete(ctx, owner, id), app.ErrNotFound)
	var left int
	must(t, db.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM jobs WHERE meeting_id = $1) + (SELECT count(*) FROM materials WHERE meeting_id = $1) +
		(SELECT count(*) FROM questions WHERE meeting_id = $1) + (SELECT count(*) FROM meeting_readers WHERE meeting_id = $1)`,
		id).Scan(&left))
	if left != 0 {
		t.Fatalf("delete left %d related rows", left)
	}
}

type countingChatLLM struct {
	app.LLM
	calls int
}

func (l *countingChatLLM) Answer(_ context.Context, transcript, _ string) (string, error) {
	l.calls++
	return transcript, nil
}

func TestTelegramChatReplayUsesSavedAnswer(t *testing.T) {
	store, pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner, reader, messageID = 100, 200, 17
	_, err := store.Register(ctx, owner)
	must(t, err)
	_, err = store.Register(ctx, reader)
	must(t, err)
	first := complete(t, ctx, store, owner, 1, "first.txt", "Первый ответ", "Выжимка")
	must(t, store.SetReader(ctx, owner, first, reader, true))
	llm := &countingChatLLM{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	newController := func(store *postgres.Store) *commands.Controller {
		return commands.New(app.New(store, llm, log, time.Second), func() {})
	}

	asked, err := newController(store).Text(ctx, reader, messageID, "/chat вопрос")
	must(t, err)
	if !strings.Contains(asked, "Первый ответ") || llm.calls != 1 {
		t.Fatalf("first reply = %q, LLM calls = %d", asked, llm.calls)
	}
	latest := complete(t, ctx, store, owner, 2, "second.txt", "Другой ответ", "Выжимка")
	must(t, store.SetReader(ctx, owner, latest, reader, true))

	restarted := newController(postgres.New(pool))
	replayed, err := restarted.Text(ctx, reader, messageID, "/chat вопрос")
	must(t, err)
	if replayed != asked || llm.calls != 1 {
		t.Fatalf("replayed reply = %q, want %q; LLM calls = %d", replayed, asked, llm.calls)
	}
	meeting, answer, err := store.SaveAnswer(ctx, reader, latest, messageID, "вопрос", "дубликат")
	must(t, err)
	if meeting != first || answer != "Первый ответ" {
		t.Fatalf("duplicate insert returned %d %q", meeting, answer)
	}
	history, err := store.History(ctx, reader, first, 0)
	must(t, err)
	otherHistory, err := store.History(ctx, reader, latest, 0)
	must(t, err)
	if len(history) != 1 || len(otherHistory) != 0 {
		t.Fatalf("unexpected histories after replay: %+v, %+v", history, otherHistory)
	}

	other, err := restarted.Text(ctx, owner, messageID, "/chat вопрос")
	must(t, err)
	if !strings.Contains(other, "Другой ответ") || llm.calls != 2 {
		t.Fatalf("reply to another author = %q, LLM calls = %d", other, llm.calls)
	}
	must(t, store.SetReader(ctx, owner, first, reader, false))
	if _, err := restarted.Text(ctx, reader, messageID, "/chat вопрос"); !errors.Is(err, app.ErrNotFound) || llm.calls != 2 {
		t.Fatalf("reply after access revoked: err = %v, LLM calls = %d", err, llm.calls)
	}
}

func TestSearchSnippets(t *testing.T) {
	store, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner = 100
	_, err := store.Register(ctx, owner)
	must(t, err)
	complete(t, ctx, store, owner, 1, "planning.txt", "Анна подготовит инструкцию по откату.", "Релиз в пятницу.")

	for _, tc := range []struct{ query, want string }{
		{"РЕЛИЗ", "【Релиз】 в пятницу."},
		{"откату", "инструкцию по 【откату】"},
		{"инструкции", "【инструкцию】"},
		{"planning", "Файл: planning.txt"},
	} {
		found, err := store.Search(ctx, owner, tc.query)
		must(t, err)
		if len(found) != 1 || !strings.Contains(found[0].Summary, tc.want) || strings.Contains(found[0].Summary, "txt 【") {
			t.Errorf("search %q: %+v, want snippet with %q", tc.query, found, tc.want)
		}
	}
}
