// Package config loads and validates the runtime configuration of the bridge.
//
// Precedence is: built-in default -> environment variable -> command line flag.
// Every flag exists so containers can be configured with environment variables
// only, while operators can still override a single value on the command line.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Provider values understood by the LLM layer.
const (
	ProviderOpenAI    = "openai"
	ProviderAnthropic = "anthropic"
)

// Trigger values decide when the bot answers.
const (
	// TriggerMention answers when the bot is mentioned with the Talk mention
	// picker (a rich object placeholder pointing at the bot) or when the
	// literal "@BotName" appears in the message.
	TriggerMention = "mention"
	// TriggerAll answers every message in conversations the bot was added to.
	TriggerAll = "all"
	// TriggerPrefix answers messages starting with Prefix (e.g. "!ai").
	TriggerPrefix = "prefix"
)

// Context scopes decide which messages share one LLM conversation.
const (
	ScopeRoom = "room"
	ScopeUser = "user"
)

// MaxMessageChars is the hard Nextcloud Talk limit for a single chat message.
// Talk answers 413 above it, so replies are split into chunks below the limit.
const MaxMessageChars = 32000

// Config is the complete runtime configuration.
type Config struct {
	Listen  string
	Secret  string
	BotName string
	BotID   string
	// TalkBaseURL pins the Nextcloud base URL. When empty the bridge uses the
	// X-Nextcloud-Talk-Backend header of each webhook, which makes one instance
	// serve several Nextcloud servers.
	TalkBaseURL string

	Provider     string
	Model        string
	APIKey       string
	BaseURL      string
	SystemPrompt string
	Temperature  float64
	MaxTokens    int

	Trigger string
	Prefix  string
	Scope   string
	Turns   int
	TTL     time.Duration

	AckReaction   string
	Greeting      string
	Workers       int
	Timeout       time.Duration
	MaxInputChars int
	MaxReplyChars int
	LogLevel      string
	LogFormat     string
}

// Load parses args (without the program name) and validates the result.
func Load(args []string, getenv func(string) string) (*Config, error) {
	fs := flag.NewFlagSet("ntbot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	cfg := &Config{}
	fs.StringVar(&cfg.Listen, "listen", env(getenv, "LISTEN", ":8080"), "HTTP listen address of the webhook server")
	fs.StringVar(&cfg.Secret, "secret", env(getenv, "NC_TALK_BOT_SECRET", ""), "shared bot secret from occ talk:bot:install (40-128 chars)")
	fs.StringVar(&cfg.BotName, "bot-name", env(getenv, "NC_TALK_BOT_NAME", ""), "bot display name as registered in Talk, used for mention detection")
	fs.StringVar(&cfg.BotID, "bot-id", env(getenv, "NC_TALK_BOT_ID", ""), "optional bot actor id (bots/bot-<sha1>) for exact mention matching")
	fs.StringVar(&cfg.TalkBaseURL, "talk-url", env(getenv, "NC_TALK_BASE_URL", ""), "Nextcloud base URL; empty means take it from the webhook request")

	fs.StringVar(&cfg.Provider, "provider", env(getenv, "AI_PROVIDER", ProviderOpenAI), "LLM wire format: openai or anthropic")
	fs.StringVar(&cfg.Model, "model", env(getenv, "AI_MODEL", ""), "model name, e.g. gpt-4o-mini or claude-sonnet-4-5")
	fs.StringVar(&cfg.APIKey, "api-key", env(getenv, "AI_API_KEY", ""), "API key of the LLM provider")
	fs.StringVar(&cfg.BaseURL, "base-url", env(getenv, "AI_BASE_URL", ""), "optional LLM base URL override, e.g. a local vLLM or proxy")
	fs.StringVar(&cfg.SystemPrompt, "system-prompt", env(getenv, "AI_SYSTEM_PROMPT", DefaultSystemPrompt), "system prompt sent with every conversation")
	fs.Float64Var(&cfg.Temperature, "temperature", envFloat(getenv, "AI_TEMPERATURE", 0.7), "sampling temperature (0-2)")
	fs.IntVar(&cfg.MaxTokens, "max-tokens", envInt(getenv, "AI_MAX_TOKENS", 1024), "maximum tokens per answer (0 means provider default)")

	fs.StringVar(&cfg.Trigger, "trigger", env(getenv, "BOT_TRIGGER", TriggerMention), "when to answer: mention, all or prefix")
	fs.StringVar(&cfg.Prefix, "prefix", env(getenv, "BOT_PREFIX", "!ai"), "message prefix for -trigger prefix")
	fs.StringVar(&cfg.Scope, "context-scope", env(getenv, "BOT_CONTEXT_SCOPE", ScopeRoom), "conversation memory scope: room or user")
	fs.IntVar(&cfg.Turns, "context-turns", envInt(getenv, "BOT_CONTEXT_TURNS", 12), "remembered message pairs per conversation (0 disables memory)")
	fs.DurationVar(&cfg.TTL, "context-ttl", envDuration(getenv, "BOT_CONTEXT_TTL", time.Hour), "how long an idle conversation is remembered")

	fs.StringVar(&cfg.AckReaction, "ack-reaction", env(getenv, "BOT_ACK_REACTION", ""), "emoji added while the model is thinking (requires the reaction feature)")
	fs.StringVar(&cfg.Greeting, "greeting", env(getenv, "BOT_GREETING", ""), "optional message posted when the bot is added to a conversation")
	fs.IntVar(&cfg.Workers, "workers", envInt(getenv, "BOT_WORKERS", 4), "number of answers generated in parallel")
	fs.DurationVar(&cfg.Timeout, "timeout", envDuration(getenv, "AI_TIMEOUT", 90*time.Second), "per-request LLM timeout")
	fs.IntVar(&cfg.MaxInputChars, "max-input-chars", envInt(getenv, "BOT_MAX_INPUT_CHARS", 12000), "incoming prompt budget in characters (0 means unlimited)")
	fs.IntVar(&cfg.MaxReplyChars, "max-reply-chars", envInt(getenv, "BOT_MAX_REPLY_CHARS", 30000), "reply budget in characters before splitting into several messages")
	fs.StringVar(&cfg.LogLevel, "log-level", env(getenv, "LOG_LEVEL", "info"), "log level: debug, info, warn or error")
	fs.StringVar(&cfg.LogFormat, "log-format", env(getenv, "LOG_FORMAT", "json"), "log format: json or text")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DefaultSystemPrompt keeps the model in the register of a chat participant.
const DefaultSystemPrompt = "You are a helpful assistant in a Nextcloud Talk chat. " +
	"Answer in the language the user writes in. Keep answers concise and use Markdown when it helps readability."

// Validate checks the configuration and normalises the enumerated fields.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	switch c.Provider {
	case ProviderOpenAI, ProviderAnthropic:
	case "":
		c.Provider = ProviderOpenAI
	default:
		add("provider %q is not supported (use %q or %q)", c.Provider, ProviderOpenAI, ProviderAnthropic)
	}

	c.Trigger = strings.ToLower(strings.TrimSpace(c.Trigger))
	switch c.Trigger {
	case TriggerMention, TriggerAll, TriggerPrefix:
	case "":
		c.Trigger = TriggerMention
	default:
		add("trigger %q is not supported (use %q, %q or %q)", c.Trigger, TriggerMention, TriggerAll, TriggerPrefix)
	}

	c.Scope = strings.ToLower(strings.TrimSpace(c.Scope))
	switch c.Scope {
	case ScopeRoom, ScopeUser:
	case "":
		c.Scope = ScopeRoom
	default:
		add("context scope %q is not supported (use %q or %q)", c.Scope, ScopeRoom, ScopeUser)
	}

	c.Listen = strings.TrimSpace(c.Listen)
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.TalkBaseURL = strings.TrimRight(strings.TrimSpace(c.TalkBaseURL), "/")
	c.Prefix = strings.TrimSpace(c.Prefix)

	if c.Secret == "" {
		add("secret is required: pass NC_TALK_BOT_SECRET or -secret with the value used in occ talk:bot:install")
	} else if len(c.Secret) < 40 || len(c.Secret) > 128 {
		add("secret must be 40-128 characters, got %d (Talk enforces this range)", len(c.Secret))
	}
	if c.Model == "" {
		add("model is required: pass AI_MODEL or -model")
	}
	if c.APIKey == "" && IsHostedUpstream(c.BaseURL) {
		add("api key is required for the hosted %s API: pass AI_API_KEY or -api-key", c.Provider)
	}
	if c.Trigger == TriggerPrefix && c.Prefix == "" {
		add("prefix trigger needs a non-empty -prefix")
	}
	if c.Temperature < 0 || c.Temperature > 2 {
		add("temperature must be between 0 and 2, got %v", c.Temperature)
	}
	if c.MaxTokens < 0 {
		add("max-tokens must not be negative")
	}
	if c.Turns < 0 {
		add("context-turns must not be negative")
	}
	if c.Workers < 1 {
		add("workers must be at least 1")
	}
	if c.Timeout <= 0 {
		add("timeout must be positive")
	}
	if c.TTL <= 0 {
		add("context-ttl must be positive")
	}
	if c.MaxReplyChars < 1 || c.MaxReplyChars > MaxMessageChars {
		add("max-reply-chars must be between 1 and %d, got %d", MaxMessageChars, c.MaxReplyChars)
	}
	if len([]rune(c.AckReaction)) > 2 {
		add("ack-reaction must be a single emoji")
	}

	c.LogFormat = strings.ToLower(strings.TrimSpace(c.LogFormat))
	switch c.LogFormat {
	case "", "json":
		c.LogFormat = "json"
	case "text":
	default:
		add("log format %q is not supported (use json or text)", c.LogFormat)
	}

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// IsHostedUpstream reports whether the base URL points at a paid vendor API,
// where running without an API key is always a configuration mistake.
func IsHostedUpstream(baseURL string) bool {
	if baseURL == "" {
		return true
	}
	for _, host := range []string{"api.openai.com", "api.anthropic.com"} {
		if strings.Contains(baseURL, host) {
			return true
		}
	}
	return false
}

// Redacted returns a copy safe to log or print.
func (c *Config) Redacted() *Config {
	out := *c
	if out.Secret != "" {
		out.Secret = mask(out.Secret)
	}
	if out.APIKey != "" {
		out.APIKey = mask(out.APIKey)
	}
	return &out
}

// String renders the effective configuration for `ntbot check`.
func (c *Config) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "listen            %s\n", c.Listen)
	fmt.Fprintf(&b, "secret            %s\n", mask(c.Secret))
	fmt.Fprintf(&b, "bot-name          %s\n", c.BotName)
	fmt.Fprintf(&b, "bot-id            %s\n", c.BotID)
	fmt.Fprintf(&b, "talk-url          %s\n", orAuto(c.TalkBaseURL, "from webhook header"))
	fmt.Fprintf(&b, "provider          %s\n", c.Provider)
	fmt.Fprintf(&b, "model             %s\n", c.Model)
	fmt.Fprintf(&b, "api-key           %s\n", mask(c.APIKey))
	fmt.Fprintf(&b, "base-url          %s\n", orAuto(c.BaseURL, "provider default"))
	fmt.Fprintf(&b, "temperature       %v\n", c.Temperature)
	fmt.Fprintf(&b, "max-tokens        %d\n", c.MaxTokens)
	fmt.Fprintf(&b, "trigger           %s\n", strings.TrimSpace(c.Trigger+" "+prefixHint(c)))
	fmt.Fprintf(&b, "context-scope     %s\n", c.Scope)
	fmt.Fprintf(&b, "context-turns     %d\n", c.Turns)
	fmt.Fprintf(&b, "context-ttl       %s\n", c.TTL)
	fmt.Fprintf(&b, "ack-reaction      %s\n", orAuto(c.AckReaction, "disabled"))
	fmt.Fprintf(&b, "greeting          %s\n", orAuto(c.Greeting, "disabled"))
	fmt.Fprintf(&b, "workers           %d\n", c.Workers)
	fmt.Fprintf(&b, "timeout           %s\n", c.Timeout)
	fmt.Fprintf(&b, "max-input-chars   %d\n", c.MaxInputChars)
	fmt.Fprintf(&b, "max-reply-chars   %d\n", c.MaxReplyChars)
	fmt.Fprintf(&b, "log-level         %s\n", c.LogLevel)
	fmt.Fprintf(&b, "log-format        %s\n", c.LogFormat)
	return b.String()
}

func prefixHint(c *Config) string {
	if c.Trigger == TriggerPrefix {
		return "(" + c.Prefix + ")"
	}
	return ""
}

func mask(s string) string {
	if s == "" {
		return "(unset)"
	}
	if len(s) <= 8 {
		return strings.Repeat("*", len(s))
	}
	return s[:4] + strings.Repeat("*", 8) + s[len(s)-4:]
}

func orAuto(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func env(getenv func(string) string, key, fallback string) string {
	if getenv == nil {
		return fallback
	}
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(getenv func(string) string, key string, fallback int) int {
	v := env(getenv, key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return n
}

func envFloat(getenv func(string) string, key string, fallback float64) float64 {
	v := env(getenv, key, "")
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return fallback
	}
	return f
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) time.Duration {
	v := env(getenv, key, "")
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		if secs, err2 := strconv.Atoi(strings.TrimSpace(v)); err2 == nil {
			return time.Duration(secs) * time.Second
		}
		return fallback
	}
	return d
}
