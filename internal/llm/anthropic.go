package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// anthropicClient speaks POST /v1/messages, the Claude Messages API.
type anthropicClient struct {
	model   string
	apiKey  string
	baseURL string
	http    *http.Client
}

// Name identifies this client in logs.
func (c *anthropicClient) Name() string { return "anthropic/" + c.model }

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	System      string             `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	Temperature float64            `json:"temperature"`
}

type anthropicResponse struct {
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// defaultAnthropicMaxTokens is used when the configuration leaves the limit at
// zero, because the field is mandatory on this API.
const defaultAnthropicMaxTokens = 1024

// Chat sends the conversation and concatenates the returned text blocks.
func (c *anthropicClient) Chat(ctx context.Context, req Request) (Reply, error) {
	messages := make([]anthropicMessage, 0, len(req.Messages))
	for _, m := range normalize(req.Messages) {
		messages = append(messages, anthropicMessage{Role: m.Role, Content: m.Content})
	}
	if len(messages) == 0 {
		return Reply{}, fmt.Errorf("no user message to send")
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}

	payload := anthropicRequest{
		Model:       c.model,
		MaxTokens:   maxTokens,
		System:      strings.TrimSpace(req.System),
		Messages:    messages,
		Temperature: req.Temperature,
	}

	headers := map[string]string{"anthropic-version": anthropicVersion}
	if c.apiKey != "" {
		headers["x-api-key"] = c.apiKey
	}

	url := resolveURL(c.baseURL, "/v1", "/messages")
	raw, err := postJSON(ctx, c.http, url, headers, payload)
	if err != nil {
		return Reply{}, err
	}

	var resp anthropicResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return Reply{}, fmt.Errorf("decode anthropic response: %w", err)
	}
	if resp.Error != nil {
		return Reply{}, fmt.Errorf("provider error: %s", resp.Error.Message)
	}

	var text strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return Reply{}, fmt.Errorf("provider returned an empty answer (stop_reason %q)", resp.StopReason)
	}

	model := resp.Model
	if model == "" {
		model = c.model
	}
	return Reply{
		Text:       strings.TrimSpace(text.String()),
		Model:      model,
		StopReason: resp.StopReason,
		Truncated:  resp.StopReason == "max_tokens",
		Usage: Usage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
			TotalTokens:      resp.Usage.InputTokens + resp.Usage.OutputTokens,
		},
	}, nil
}
