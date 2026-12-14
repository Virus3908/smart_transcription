package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"smart_transcription/internal/app"
)

type client struct {
	api, files string
	http       *http.Client
}

func newClient(token string) *client {
	return &client{
		api:   "https://api.telegram.org/bot" + token + "/",
		files: "https://api.telegram.org/file/bot" + token + "/",
		http: &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

type apiError struct {
	code       int
	retryAfter int
}

var errTelegramTransport = errors.New("Telegram request failed")

func (e *apiError) Error() string {
	return fmt.Sprintf("Telegram API error %d", e.code)
}

func (c *client) call(ctx context.Context, method string, params any, result any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.post(ctx, method, "application/json", bytes.NewReader(body), result)
}

func (c *client) post(ctx context.Context, method, contentType string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api+method, body)
	if err != nil {
		return errors.New("invalid Telegram request")
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errTelegramTransport
	}
	defer resp.Body.Close()
	var envelope struct {
		OK         bool
		ErrorCode  int `json:"error_code"`
		Result     json.RawMessage
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		}
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&envelope)
	if resp.StatusCode != http.StatusOK {
		return &apiError{code: resp.StatusCode, retryAfter: envelope.Parameters.RetryAfter}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var netErr net.Error
		if errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) {
			return errTelegramTransport
		}
		return errors.New("invalid Telegram response")
	}
	if !envelope.OK {
		code := envelope.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return &apiError{code: code, retryAfter: envelope.Parameters.RetryAfter}
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return errors.New("invalid Telegram response result")
	}
	return nil
}

func (c *client) download(ctx context.Context, id string) ([]byte, error) {
	var file struct {
		Path string `json:"file_path"`
	}
	if err := c.call(ctx, "getFile", map[string]string{"file_id": id}, &file); err != nil {
		return nil, err
	}
	if file.Path == "." || !fs.ValidPath(file.Path) {
		return nil, errors.New("invalid Telegram file path")
	}
	escaped := (&url.URL{Path: file.Path}).EscapedPath()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.files+escaped, nil)
	if err != nil {
		return nil, errors.New("invalid Telegram download request")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Telegram download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &apiError{code: resp.StatusCode}
	}
	if resp.ContentLength > app.MaxFileSize {
		return nil, app.ErrInvalidFile
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, app.MaxFileSize+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Telegram download interrupted")
	}
	if len(data) == 0 || len(data) > app.MaxFileSize {
		return nil, app.ErrInvalidFile
	}
	return data, nil
}

func fitsMessage(text string) bool {
	if len(text) <= 4096 {
		return true
	}
	units := 0
	for _, r := range text {
		units++
		if r >= 0x10000 {
			units++
		}
		if units > 4096 {
			return false
		}
	}
	return true
}

func (c *client) reply(ctx context.Context, chatID int64, text string, asDocument bool) error {
	if !asDocument && fitsMessage(text) {
		return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text}, nil)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
		return err
	}
	if err := form.WriteField("caption", "Полный ответ в текстовом файле."); err != nil {
		return err
	}
	file, err := form.CreateFormFile("document", "meeting.txt")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(file, text); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	return c.post(ctx, "sendDocument", form.FormDataContentType(), &body, nil)
}
