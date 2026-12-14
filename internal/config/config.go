package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"
)

type Config struct {
	Token, DatabaseURL                                string
	ReadinessAddr                                     string
	SpeechProvider, LLMProvider                       string
	OpenAIBaseURL, OpenAIModel, OpenAIKey             string
	GigaCredentials, GigaScope, GigaModel, GigaCAFile string
	DeepgramKey                                       string
	Workers                                           int
	ProviderTimeout, DBTimeout, RequestTimeout        time.Duration
}

var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

func Load(telegram bool) (Config, error) {
	c := Config{
		Token: os.Getenv("TELEGRAM_BOT_TOKEN"), DatabaseURL: os.Getenv("DATABASE_URL"),
		SpeechProvider: value("SPEECH_PROVIDER", "mock"), LLMProvider: value("LLM_PROVIDER", "mock"),
		ReadinessAddr: ReadinessAddr(),
	}
	switch c.LLMProvider {
	case "openai":
		c.OpenAIBaseURL = value("OPENAI_BASE_URL", "https://api.openai.com/v1")
		c.OpenAIModel = os.Getenv("OPENAI_MODEL")
		c.OpenAIKey = os.Getenv("OPENAI_API_KEY")
	case "gigachat":
		c.GigaCredentials = os.Getenv("GIGACHAT_CREDENTIALS")
		c.GigaScope = value("GIGACHAT_SCOPE", "GIGACHAT_API_PERS")
		c.GigaModel = value("GIGACHAT_MODEL", "GigaChat")
		c.GigaCAFile = os.Getenv("GIGACHAT_CA_FILE")
	}
	if c.SpeechProvider == "deepgram" {
		c.DeepgramKey = os.Getenv("DEEPGRAM_API_KEY")
	}
	if telegram && !tokenPattern.MatchString(c.Token) {
		return c, fmt.Errorf("укажите корректный TELEGRAM_BOT_TOKEN")
	}
	if c.DatabaseURL == "" {
		return c, fmt.Errorf("укажите DATABASE_URL")
	}
	var err error
	c.Workers, err = strconv.Atoi(value("WORKERS", "2"))
	if err != nil || c.Workers < 1 || c.Workers > 32 {
		return c, fmt.Errorf("WORKERS должен быть целым числом от 1 до 32")
	}
	for _, setting := range []struct {
		name, fallback string
		target         *time.Duration
	}{
		{"PROVIDER_TIMEOUT", "15s", &c.ProviderTimeout},
		{"DB_TIMEOUT", "5s", &c.DBTimeout},
		{"REQUEST_TIMEOUT", "40s", &c.RequestTimeout},
	} {
		duration, err := time.ParseDuration(value(setting.name, setting.fallback))
		if err != nil || duration <= 0 {
			return c, fmt.Errorf("%s должен быть положительной длительностью Go, например 5s", setting.name)
		}
		*setting.target = duration
	}
	return c, nil
}

// ReadinessAddr also lets the health probe read its address independently.
func ReadinessAddr() string {
	return os.Getenv("READINESS_ADDR")
}

func value(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
