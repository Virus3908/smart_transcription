package config

import (
	"strings"
	"testing"
	"time"
)

var variables = []string{
	"TELEGRAM_BOT_TOKEN", "DATABASE_URL", "SPEECH_PROVIDER", "LLM_PROVIDER", "DEEPGRAM_API_KEY",
	"OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_API_KEY",
	"GIGACHAT_CREDENTIALS", "GIGACHAT_SCOPE", "GIGACHAT_MODEL", "GIGACHAT_CA_FILE",
	"WORKERS", "PROVIDER_TIMEOUT", "DB_TIMEOUT", "REQUEST_TIMEOUT", "READINESS_ADDR",
}

func env(t *testing.T, values map[string]string) {
	t.Helper()
	for _, name := range variables {
		t.Setenv(name, values[name])
	}
}

func TestDefaults(t *testing.T) {
	env(t, map[string]string{"DATABASE_URL": "postgres://db"})
	c, err := Load(false)
	if err != nil {
		t.Fatal(err)
	}
	if c.SpeechProvider != "mock" || c.LLMProvider != "mock" || c.Workers != 2 ||
		c.ProviderTimeout != 15*time.Second || c.DBTimeout != 5*time.Second || c.RequestTimeout != 40*time.Second ||
		c.ReadinessAddr != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestReadinessAddr(t *testing.T) {
	const addr = "127.0.0.1:8081"
	env(t, map[string]string{"READINESS_ADDR": addr})
	if got := ReadinessAddr(); got != addr {
		t.Fatalf("probe address = %q, want %q", got, addr)
	}

	t.Setenv("DATABASE_URL", "postgres://db")
	t.Setenv("TELEGRAM_BOT_TOKEN", "1:fixture")
	c, err := Load(true)
	if err != nil {
		t.Fatal(err)
	}
	if c.ReadinessAddr != addr {
		t.Fatalf("server address = %q, want %q", c.ReadinessAddr, addr)
	}
}

func TestProviders(t *testing.T) {
	env(t, map[string]string{
		"DATABASE_URL": "postgres://db", "LLM_PROVIDER": "openai", "OPENAI_MODEL": "m", "OPENAI_API_KEY": "k",
		"SPEECH_PROVIDER": "deepgram", "DEEPGRAM_API_KEY": "d",
	})
	c, err := Load(false)
	if err != nil {
		t.Fatal(err)
	}
	if c.OpenAIBaseURL != "https://api.openai.com/v1" || c.OpenAIModel != "m" || c.OpenAIKey != "k" || c.DeepgramKey != "d" {
		t.Fatalf("unexpected provider settings: %+v", c)
	}

	env(t, map[string]string{"DATABASE_URL": "postgres://db", "LLM_PROVIDER": "gigachat", "GIGACHAT_CREDENTIALS": "g"})
	c, err = Load(false)
	if err != nil {
		t.Fatal(err)
	}
	if c.GigaCredentials != "g" || c.GigaScope != "GIGACHAT_API_PERS" || c.GigaModel != "GigaChat" {
		t.Fatalf("unexpected GigaChat settings: %+v", c)
	}
}

func TestInvalid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   map[string]string
		telegram bool
		want     string
	}{
		{"database", map[string]string{}, false, "DATABASE_URL"},
		{"token", map[string]string{"DATABASE_URL": "postgres://db", "TELEGRAM_BOT_TOKEN": "bad token"}, true, "TELEGRAM_BOT_TOKEN"},
		{"workers zero", map[string]string{"DATABASE_URL": "postgres://db", "WORKERS": "0"}, false, "WORKERS"},
		{"workers text", map[string]string{"DATABASE_URL": "postgres://db", "WORKERS": "many"}, false, "WORKERS"},
		{"workers limit", map[string]string{"DATABASE_URL": "postgres://db", "WORKERS": "33"}, false, "WORKERS"},
		{"timeout format", map[string]string{"DATABASE_URL": "postgres://db", "PROVIDER_TIMEOUT": "15"}, false, "PROVIDER_TIMEOUT"},
		{"timeout negative", map[string]string{"DATABASE_URL": "postgres://db", "DB_TIMEOUT": "-1s"}, false, "DB_TIMEOUT"},
	} {
		env(t, tc.values)
		if _, err := Load(tc.telegram); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want mention of %s", tc.name, err, tc.want)
		}
	}

	env(t, map[string]string{"DATABASE_URL": "postgres://db"})
	if _, err := Load(false); err != nil {
		t.Fatalf("CLI and worker modes must not require a Telegram token: %v", err)
	}
}
