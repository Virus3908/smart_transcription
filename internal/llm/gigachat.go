package llm

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/providerhttp"
)

// Корневой сертификат НУЦ Минцифры: им подписаны TLS-сертификаты GigaChat, в системных хранилищах его нет.
//
//go:embed russian_trusted_root_ca.pem
var russianTrustedRootCA []byte

func NewGigaChat(credentials, scope, model, caFile string) (*Client, error) {
	if strings.TrimSpace(credentials) == "" || strings.ContainsAny(credentials, "\r\n") {
		return nil, errors.New("укажите GIGACHAT_CREDENTIALS")
	}
	switch scope {
	case "GIGACHAT_API_PERS", "GIGACHAT_API_B2B", "GIGACHAT_API_CORP":
	default:
		return nil, errors.New("проверьте GIGACHAT_SCOPE")
	}
	if strings.TrimSpace(model) == "" {
		return nil, errors.New("укажите GIGACHAT_MODEL")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if !roots.AppendCertsFromPEM(russianTrustedRootCA) {
		return nil, errors.New("встроенный сертификат НУЦ Минцифры повреждён")
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("не удалось прочитать GIGACHAT_CA_FILE")
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("в GIGACHAT_CA_FILE отсутствует PEM-сертификат")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	client := providerhttp.NewClient()
	client.Transport = transport
	tokens := &oauthTokens{
		endpoint:    "https://ngw.devices.sberbank.ru:9443/api/v2/oauth",
		credentials: strings.TrimSpace(credentials),
		scope:       scope,
		http:        client,
		lock:        make(chan struct{}, 1),
	}
	return &Client{endpoint: "https://gigachat.devices.sberbank.ru/api/v1/chat/completions", model: strings.TrimSpace(model), oauth: tokens, http: client}, nil
}

type oauthTokens struct {
	endpoint, credentials, scope string
	http                         *http.Client
	// A caller waiting for another worker's refresh can cancel independently.
	lock   chan struct{}
	cached string
	expiry time.Time
}

func (s *oauthTokens) token(ctx context.Context, rejected string) (string, error) {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.cached != "" && s.cached != rejected && time.Until(s.expiry) > 30*time.Second {
		return s.cached, nil
	}
	s.cached = ""
	data, err := providerhttp.Post(ctx, s.http, 64<<10, func() (*http.Request, error) { return s.request(ctx) })
	if err != nil {
		return "", providerhttp.StepError{Step: "oauth", Err: err}
	}
	var token struct {
		Access  string `json:"access_token"`
		Expires int64  `json:"expires_at"`
	}
	if json.Unmarshal(data, &token) != nil || strings.TrimSpace(token.Access) == "" || strings.ContainsAny(token.Access, " \t\r\n") {
		return "", providerhttp.StepError{Step: "oauth_response", Err: app.ErrUnavailable}
	}
	// OAuth deployments report Unix time in milliseconds or seconds.
	expiry := time.UnixMilli(token.Expires)
	if token.Expires < 1e11 {
		expiry = time.Unix(token.Expires, 0)
	}
	if !expiry.After(time.Now()) {
		return "", providerhttp.StepError{Step: "oauth_expiry", Err: app.ErrUnavailable}
	}
	s.cached, s.expiry = token.Access, expiry
	return s.cached, nil
}

func (s *oauthTokens) request(ctx context.Context) (*http.Request, error) {
	form := url.Values{"scope": {s.scope}}
	req, err := providerhttp.NewPost(ctx, s.endpoint, "application/x-www-form-urlencoded", "Basic "+s.credentials, []byte(form.Encode()))
	if err != nil {
		return nil, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	req.Header.Set("RqUID", fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]))
	return req, nil
}
