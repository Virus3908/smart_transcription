package providerhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"smart_transcription/internal/app"
)

func NewClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type StatusError int

func (e StatusError) Error() string { return fmt.Sprintf("provider: HTTP %d", int(e)) }

func (e StatusError) Unwrap() error {
	switch int(e) {
	case http.StatusTooManyRequests, http.StatusPaymentRequired:
		return app.ErrProviderLimit
	case http.StatusUnauthorized, http.StatusForbidden:
		return app.ErrProviderAccess
	default:
		return app.ErrUnavailable
	}
}

// StepError names the failed stage of a multi-request provider call, so logs can show it without the provider's response text.
type StepError struct {
	Step string
	Err  error
}

func (e StepError) Error() string { return e.Step + ": " + e.Err.Error() }

func (e StepError) Unwrap() error { return e.Err }

func NewPost(ctx context.Context, endpoint, contentType, authorization string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func Post(ctx context.Context, client *http.Client, limit int64, request func() (*http.Request, error)) ([]byte, error) {
	const attempts = 3
	for attempt := 0; ; attempt++ {
		req, err := request()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, requestError(ctx, err)
		}
		if resp.StatusCode == http.StatusOK {
			data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			resp.Body.Close()
			if err != nil {
				return nil, requestError(ctx, err)
			}
			if int64(len(data)) > limit {
				return nil, app.ErrUnavailable
			}
			return data, nil
		}
		resp.Body.Close()
		failure := StatusError(resp.StatusCode)
		// After a server error the original POST may already have been processed.
		if resp.StatusCode != http.StatusTooManyRequests {
			return nil, failure
		}
		delay := max((200*time.Millisecond)<<attempt, retryAfter(resp.Header.Get("Retry-After")))
		if attempt+1 == attempts || delay > 10*time.Second {
			return nil, failure
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return nil, failure
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func requestError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return app.ErrUnavailable
}

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 63); err == nil {
		// Longer delays exceed the in-process retry budget.
		return time.Duration(min(seconds, 11)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return time.Until(at)
	}
	return 0
}
