package postgres_test

import (
	"context"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

func TestJobFinalizationReportsChanges(t *testing.T) {
	store, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner = 100
	_, err := store.Register(ctx, owner)
	must(t, err)
	id, _, err := store.Create(ctx, owner, 1, app.File{
		Name: "meeting.txt", MediaType: "text/plain", Data: []byte("fixture"),
	})
	must(t, err)

	claim := func() app.Job {
		t.Helper()
		job, err := store.Claim(ctx)
		must(t, err)
		if job.ID != id || job.ClaimToken == "" {
			t.Fatalf("expected claim for job %d, got %+v", id, job)
		}
		return job
	}
	check := func(want, changed bool, err error) {
		t.Helper()
		must(t, err)
		if changed != want {
			t.Fatalf("changed = %t, want %t", changed, want)
		}
	}

	first := claim()
	changed, err := store.Requeue(ctx, id, first.ClaimToken)
	check(true, changed, err)
	changed, err = store.Requeue(ctx, id, first.ClaimToken)
	check(false, changed, err)

	second := claim()
	must(t, store.SaveTranscript(ctx, id, second.ClaimToken, "transcript"))
	changed, err = store.Requeue(ctx, id, first.ClaimToken)
	check(false, changed, err)
	meeting, err := store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Transcribed || meeting.Transcript != "transcript" {
		t.Fatalf("stale claim changed meeting: %+v", meeting)
	}
	changed, err = store.Requeue(ctx, id, second.ClaimToken)
	check(true, changed, err)
	meeting, err = store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Created || meeting.Transcript != "" {
		t.Fatalf("requeued meeting retained partial material: %+v", meeting)
	}

	third := claim()
	changed, err = store.Fail(ctx, id, second.ClaimToken, "stale")
	check(false, changed, err)
	changed, err = store.Fail(ctx, id, third.ClaimToken, "failed")
	check(true, changed, err)
	changed, err = store.Fail(ctx, id, third.ClaimToken, "new description")
	check(false, changed, err)
	meeting, err = store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Failed || meeting.Error != "failed" {
		t.Fatalf("unexpected failed meeting: %+v", meeting)
	}
}
