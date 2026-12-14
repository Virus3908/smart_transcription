package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadinessRequiresPollingAndPostgres(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var polling bool
	var dbErr error
	handler := newHandler(ctx, func() bool { return polling }, func(context.Context) error { return dbErr })
	check := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, ReadinessPath, nil))
		if response.Code != want {
			t.Fatalf("readiness status = %d, want %d", response.Code, want)
		}
	}

	check(http.StatusServiceUnavailable)
	polling = true
	check(http.StatusOK)
	dbErr = errors.New("database unreachable")
	check(http.StatusServiceUnavailable)
	polling = false
	dbErr = nil
	check(http.StatusServiceUnavailable)
	polling = true
	check(http.StatusOK)
	stop()
	check(http.StatusServiceUnavailable)
}

func TestLivenessDoesNotCheckDependencies(t *testing.T) {
	handler := newHandler(context.Background(), func() bool {
		t.Fatal("liveness accessed polling state")
		return false
	}, func(context.Context) error {
		t.Fatal("liveness pinged PostgreSQL")
		return nil
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, LivenessPath, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("liveness status = %d, want %d", response.Code, http.StatusOK)
	}
}
