// Package speech implements the Deepgram pre-recorded audio API.
package speech

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"smart_transcription/internal/app"
	"smart_transcription/internal/demo"
	"smart_transcription/internal/providerhttp"
	"strings"
)

type Deepgram struct {
	key, endpoint string
	client        *http.Client
}

func NewDeepgram(key string) (*Deepgram, error) {
	key = strings.TrimSpace(key)
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return nil, errors.New("укажите корректный DEEPGRAM_API_KEY")
	}
	return &Deepgram{key: key, endpoint: "https://api.deepgram.com/v1/listen?model=nova-3&language=ru&smart_format=true", client: providerhttp.NewClient()}, nil
}

func (d *Deepgram) Transcribe(ctx context.Context, file app.File) (string, error) {
	if file.MediaType == "text/plain" {
		return (demo.Speech{}).Transcribe(ctx, file)
	}
	contentType := file.MediaType
	if contentType == "" || contentType == "audio/*" {
		contentType = "application/octet-stream"
	}
	data, err := providerhttp.Post(ctx, d.client, 32<<20, func() (*http.Request, error) {
		return providerhttp.NewPost(ctx, d.endpoint, contentType, "Token "+d.key, file.Data)
	})
	if err != nil {
		return "", err
	}
	var response struct {
		Results struct {
			Channels []struct{ Alternatives []struct{ Transcript string } }
		}
	}
	if json.Unmarshal(data, &response) != nil || len(response.Results.Channels) == 0 || len(response.Results.Channels[0].Alternatives) == 0 {
		return "", app.ErrUnavailable
	}
	transcript := response.Results.Channels[0].Alternatives[0].Transcript
	if !app.ValidText(transcript) {
		return "", app.ErrUnavailable
	}
	return transcript, nil
}
