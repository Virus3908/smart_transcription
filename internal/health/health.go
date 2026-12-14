package health

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

const (
	ReadinessPath = "/readyz"
	LivenessPath  = "/livez"
)

func newHandler(ctx context.Context, pollingReady func() bool, ping func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+LivenessPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET "+ReadinessPath, func(w http.ResponseWriter, r *http.Request) {
		if ctx.Err() != nil || !pollingReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		dbCtx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if ping(dbCtx) != nil || ctx.Err() != nil || !pollingReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// Start serves both probes on addr and returns a function that closes the server.
func Start(ctx context.Context, addr string, log *slog.Logger, pollingReady func() bool, ping func(context.Context) error) (func(), error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("запуск HTTP-проверок: %w", err)
	}
	server := &http.Server{
		Handler:           newHandler(ctx, pollingReady, ping),
		ReadHeaderTimeout: time.Second,
		WriteTimeout:      2 * time.Second,
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health server stopped", "error", err.Error())
		}
	}()
	return func() { _ = server.Close() }, nil
}

// Check succeeds when the requested health endpoint returns HTTP 200.
func Check(addr, path string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get("http://" + addr + path)
	if err != nil {
		return fmt.Errorf("проверка %s: %w", path, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("проверка %s: HTTP %d", path, response.StatusCode)
	}
	return nil
}
