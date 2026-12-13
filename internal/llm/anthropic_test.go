package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAnthropicChatRequestAndResponse(t *testing.T) {
	var gotPath, gotKey, gotVersion string
	var gotBody anthropicRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("provider received invalid JSON: %v", err)
		}
		io.WriteString(w, `{
			"model":"claude-test",
			"stop_reason":"end_turn",
			"content":[{"type":"text","text":"Hel"},{"type":"text","text":"lo"},{"type":"thinking","text":"ignored"}],
			"usage":{"input_tokens":7,"output_tokens":3}
		}`)
	}))
	defer srv.Close()

	client, err := New(Config{Provider: "anthropic", Model: "claude-test", APIKey: "key-123", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.Chat(context.Background(), Request{
		System:      "be nice",
		Messages:    []Message{{Role: RoleUser, Content: "hi"}},
		Temperature: 0.5,
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}

	if gotPath != "/v1/messages" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotKey != "key-123" || gotVersion != anthropicVersion {
		t.Fatalf("headers: key=%q version=%q", gotKey, gotVersion)
	}
	if gotBody.System != "be nice" {
		t.Fatalf("system = %q", gotBody.System)
	}
	if gotBody.MaxTokens != defaultAnthropicMaxTokens {
		t.Fatalf("max_tokens = %d, want the default %d", gotBody.MaxTokens, defaultAnthropicMaxTokens)
	}
	if len(gotBody.Messages) != 1 || gotBody.Messages[0].Role != "user" {
		t.Fatalf("system prompt must not be sent as a message: %+v", gotBody.Messages)
	}
	if reply.Text != "Hello" {
		t.Fatalf("reply = %q", reply.Text)
	}
	if reply.Usage.TotalTokens != 10 {
		t.Fatalf("usage = %+v", reply.Usage)
	}
	if reply.Truncated {
		t.Fatal("end_turn must not be marked truncated")
	}
}

func TestAnthropicMaxTokensTruncation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"model":"c","stop_reason":"max_tokens","content":[{"type":"text","text":"cut"}]}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "anthropic", Model: "c", BaseURL: srv.URL, APIKey: "k"})
	reply, err := client.Chat(context.Background(), Request{
		Messages:  []Message{{Role: RoleUser, Content: "hi"}},
		MaxTokens: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.Truncated {
		t.Fatal("max_tokens stop reason must be flagged")
	}
}

func TestAnthropicErrorMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "anthropic", Model: "c", BaseURL: srv.URL, APIKey: "bad"})
	_, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected an error")
	}
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) || httpErr.Status != 401 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAnthropicBaseURLWithVersionSegment(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "anthropic", Model: "c", BaseURL: srv.URL + "/v1", APIKey: "k"})
	if _, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/messages" {
		t.Fatalf("path = %q", gotPath)
	}
}
