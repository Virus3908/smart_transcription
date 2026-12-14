package speech

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"smart_transcription/internal/app"
)

func TestDeepgram(t *testing.T) {
	if _, err := NewDeepgram(" "); err == nil {
		t.Fatal("accepted an empty key")
	}
	status, body := http.StatusOK, `{"results":{"channels":[{"alternatives":[{"transcript":"Релиз в пятницу"}]}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Token key" || r.Header.Get("Content-Type") != "audio/ogg" || string(data) != "audio" {
			t.Errorf("unexpected request: %v %q", r.Header, data)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	defer server.Close()
	d, err := NewDeepgram("key")
	if err != nil {
		t.Fatal(err)
	}
	d.endpoint = server.URL
	ctx := context.Background()
	audio := app.File{MediaType: "audio/ogg", Data: []byte("audio")}

	if text, err := d.Transcribe(ctx, audio); err != nil || text != "Релиз в пятницу" {
		t.Fatalf("transcribe: %q, %v", text, err)
	}
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusUnauthorized, "{}", app.ErrProviderAccess},
		{http.StatusPaymentRequired, "{}", app.ErrProviderLimit},
		{http.StatusBadRequest, "{}", app.ErrUnavailable},
		{http.StatusOK, `{"results":{"channels":[]}}`, app.ErrUnavailable},
		{http.StatusOK, `{"results":{"channels":[{"alternatives":[{"transcript":" "}]}]}}`, app.ErrUnavailable},
	} {
		status, body = tc.status, tc.body
		if _, err := d.Transcribe(ctx, audio); !errors.Is(err, tc.want) {
			t.Errorf("HTTP %d %s: got %v, want %v", tc.status, tc.body, err, tc.want)
		}
	}

	server.Close()
	text, err := d.Transcribe(ctx, app.File{MediaType: "text/plain", Data: []byte("Готовая расшифровка")})
	if err != nil || text != "Готовая расшифровка" {
		t.Fatalf("text fixture must not call the API: %q, %v", text, err)
	}
}
