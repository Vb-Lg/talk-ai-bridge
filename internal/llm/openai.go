package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// openAIClient speaks POST /chat/completions, which OpenAI-compatible servers
// such as vLLM, Ollama, DeepSeek, Groq or OpenRouter also implement.
type openAIClient struct {
	model   string
	apiKey  string
	baseURL string
	http    *http.Client
}

// Name identifies this client in logs.
func (c *openAIClient) Name() string { return "openai/" + c.model }

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIRequest struct {
	Model       string          `json:"model"`
	Messages    []openAIMessage `json:"messages"`
	Temperature float64         `json:"temperature"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
	Stream      bool            `json:"stream"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// Chat sends the conversation and returns the first choice.
func (c *openAIClient) Chat(ctx context.Context, req Request) (Reply, error) {
	messages := make([]openAIMessage, 0, len(req.Messages)+1)
	if system := strings.TrimSpace(req.System); system != "" {
		messages = append(messages, openAIMessage{Role: "system", Content: system})
	}
	for _, m := range normalize(req.Messages) {
		messages = append(messages, openAIMessage{Role: m.Role, Content: m.Content})
	}

	payload := openAIRequest{
		Model:       c.model,
		Messages:    messages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      false,
	}

	headers := map[string]string{}
	if c.apiKey != "" {
		headers["Authorization"] = "Bearer " + c.apiKey
	}

	url := resolveURL(c.baseURL, "/v1", "/chat/completions")
	raw, err := postJSON(ctx, c.http, url, headers, payload)
	if err != nil {
		return Reply{}, err
	}

	var resp openAIResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return Reply{}, fmt.Errorf("decode openai response: %w", err)
	}
	if len(resp.Error) > 0 && string(resp.Error) != "null" {
		return Reply{}, fmt.Errorf("provider error: %s", errorMessage(resp.Error, "message", "error"))
	}
	if len(resp.Choices) == 0 {
		return Reply{}, fmt.Errorf("provider returned no choices")
	}

	text := decodeOpenAIContent(resp.Choices[0].Message.Content)
	if strings.TrimSpace(text) == "" {
		return Reply{}, fmt.Errorf("provider returned an empty answer (finish_reason %q)", resp.Choices[0].FinishReason)
	}

	model := resp.Model
	if model == "" {
		model = c.model
	}
	return Reply{
		Text:       strings.TrimSpace(text),
		Model:      model,
		StopReason: resp.Choices[0].FinishReason,
		Truncated:  resp.Choices[0].FinishReason == "length",
		Usage: Usage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		},
	}, nil
}

// decodeOpenAIContent accepts both shapes providers use: a plain string and an
// array of content parts.
func decodeOpenAIContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, part := range parts {
			if part.Type == "text" || part.Type == "" {
				b.WriteString(part.Text)
			}
		}
		return b.String()
	}
	return ""
}
