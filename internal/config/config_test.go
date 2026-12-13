package config

import (
	"strings"
	"testing"
	"time"
)

const validSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func envFrom(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaultsAndValidation(t *testing.T) {
	cfg, err := Load([]string{"-secret", validSecret, "-model", "gpt-4o-mini", "-api-key", "sk-x"}, envFrom(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Listen != ":8080" {
		t.Errorf("listen = %q", cfg.Listen)
	}
	if cfg.Provider != ProviderOpenAI {
		t.Errorf("provider = %q", cfg.Provider)
	}
	if cfg.Trigger != TriggerMention {
		t.Errorf("trigger = %q", cfg.Trigger)
	}
	if cfg.Scope != ScopeRoom {
		t.Errorf("scope = %q", cfg.Scope)
	}
	if cfg.Turns != 12 || cfg.Workers != 4 {
		t.Errorf("unexpected defaults: turns=%d workers=%d", cfg.Turns, cfg.Workers)
	}
	if cfg.TTL != time.Hour || cfg.Timeout != 90*time.Second {
		t.Errorf("unexpected durations: ttl=%s timeout=%s", cfg.TTL, cfg.Timeout)
	}
	if cfg.MaxReplyChars != 30000 {
		t.Errorf("max reply chars = %d", cfg.MaxReplyChars)
	}
	if cfg.LogFormat != "json" {
		t.Errorf("log format = %q", cfg.LogFormat)
	}
}

func TestEnvironmentThenFlagPrecedence(t *testing.T) {
	env := envFrom(map[string]string{
		"AI_MODEL":   "from-env",
		"AI_API_KEY": "env-key",
		"LISTEN":     ":9999",
	})
	cfg, err := Load([]string{"-secret", validSecret, "-model", "from-flag"}, env)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Model != "from-flag" {
		t.Errorf("flag must win over environment, got %q", cfg.Model)
	}
	if cfg.APIKey != "env-key" {
		t.Errorf("environment api key lost: %q", cfg.APIKey)
	}
	if cfg.Listen != ":9999" {
		t.Errorf("environment listen lost: %q", cfg.Listen)
	}
}

func TestValidationFailures(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing secret", []string{"-model", "m"}, "secret is required"},
		{"short secret", []string{"-secret", "tooshort", "-model", "m", "-api-key", "k"}, "40-128 characters"},
		{"missing model", []string{"-secret", validSecret, "-api-key", "k"}, "model is required"},
		{"missing key for hosted api", []string{"-secret", validSecret, "-model", "m"}, "api key is required"},
		{"bad provider", []string{"-secret", validSecret, "-model", "m", "-provider", "gemini", "-api-key", "k", "-base-url", "http://localhost:11434/v1"}, "not supported"},
		{"bad trigger", []string{"-secret", validSecret, "-model", "m", "-api-key", "k", "-trigger", "sometimes"}, "is not supported"},
		{"prefix without prefix", []string{"-secret", validSecret, "-model", "m", "-api-key", "k", "-trigger", "prefix", "-prefix", " "}, "non-empty -prefix"},
		{"bad reply budget", []string{"-secret", validSecret, "-model", "m", "-api-key", "k", "-max-reply-chars", "999999"}, "max-reply-chars"},
		{"zero workers", []string{"-secret", validSecret, "-model", "m", "-api-key", "k", "-workers", "0"}, "at least 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.args, envFrom(nil))
			if err == nil {
				t.Fatal("expected a validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLocalUpstreamNeedsNoAPIKey(t *testing.T) {
	cfg, err := Load([]string{
		"-secret", validSecret,
		"-model", "llama3",
		"-base-url", "http://127.0.0.1:11434/v1",
	}, envFrom(nil))
	if err != nil {
		t.Fatalf("a local OpenAI-compatible server must work without a key: %v", err)
	}
	if cfg.APIKey != "" {
		t.Fatalf("api key = %q", cfg.APIKey)
	}
}

func TestRedactedHidesSecrets(t *testing.T) {
	cfg := &Config{Secret: validSecret, APIKey: "sk-supersecretvalue"}
	out := cfg.Redacted()
	if strings.Contains(out.Secret, validSecret) || strings.Contains(out.APIKey, "supersecret") {
		t.Fatalf("secrets leaked: %s", out)
	}
	if !strings.Contains(out.Secret, "****") {
		t.Fatalf("secret not masked: %q", out.Secret)
	}
}

func TestUnknownFlagRejected(t *testing.T) {
	if _, err := Load([]string{"-nope"}, envFrom(nil)); err == nil {
		t.Fatal("expected an error for an unknown flag")
	}
}

func TestStrayArgumentRejected(t *testing.T) {
	if _, err := Load([]string{"-secret", validSecret, "-model", "m", "-api-key", "k", "extra"}, envFrom(nil)); err == nil {
		t.Fatal("expected an error for a positional argument")
	}
}
