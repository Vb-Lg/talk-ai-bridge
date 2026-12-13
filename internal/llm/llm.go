// Package llm converts a chat into the wire format of an OpenAI- or
// Anthropic-compatible API and back. It has no third-party dependencies: the
// bridge stays a single static binary.
package llm

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Roles of a chat message. System prompts travel separately because Anthropic
// takes them as a top level field instead of a message.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Message is one turn of a conversation.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request is a provider independent completion request.
type Request struct {
	System      string
	Messages    []Message
	Temperature float64
	MaxTokens   int
}

// Usage reports token consumption when the provider returns it.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Reply is a provider independent completion.
type Reply struct {
	Text       string
	Model      string
	StopReason string
	Usage      Usage
	// Truncated is true when the provider stopped because of the token limit.
	Truncated bool
}

// Client talks to one LLM endpoint. Chat must be safe for concurrent use.
type Client interface {
	// Name identifies the wire format, e.g. "openai/gpt-4o-mini".
	Name() string
	Chat(ctx context.Context, req Request) (Reply, error)
}

// Config selects and configures a provider implementation.
type Config struct {
	Provider string
	Model    string
	APIKey   string
	BaseURL  string
	Timeout  time.Duration
	// HTTP lets tests inject a client. When nil a client with Timeout is used.
	HTTP *http.Client
}

// anthropicVersion is pinned deliberately: the message shape used here is
// stable since 2023-06-01.
const anthropicVersion = "2023-06-01"

// New builds the client for the configured provider.
func New(cfg Config) (Client, error) {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 90 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")

	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "openai":
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		return &openAIClient{model: model, apiKey: cfg.APIKey, baseURL: base, http: httpClient}, nil
	case "anthropic":
		if base == "" {
			base = "https://api.anthropic.com"
		}
		return &anthropicClient{model: model, apiKey: cfg.APIKey, baseURL: base, http: httpClient}, nil
	default:
		return nil, fmt.Errorf("unknown provider %q: use openai or anthropic", cfg.Provider)
	}
}

// resolveURL appends version and suffix to base without duplicating the version
// segment, so both "https://host" and "https://host/v1" work.
func resolveURL(base, version, suffix string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, version) {
		return base + suffix
	}
	return base + version + suffix
}

// normalize merges consecutive turns of the same role and drops a leading
// assistant turn. Anthropic rejects both shapes; OpenAI tolerates them, so one
// normalisation serves both.
func normalize(in []Message) []Message {
	out := make([]Message, 0, len(in))
	for _, m := range in {
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		role := RoleUser
		if m.Role == RoleAssistant {
			role = RoleAssistant
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content += "\n\n" + content
			continue
		}
		if len(out) == 0 && role == RoleAssistant {
			continue
		}
		out = append(out, Message{Role: role, Content: content})
	}
	return out
}
