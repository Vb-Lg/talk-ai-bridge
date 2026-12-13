package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAIChatRequestAndResponse(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody openAIRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("provider received invalid JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"model":"gpt-test",
			"choices":[{"message":{"role":"assistant","content":" hello "},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}
		}`)
	}))
	defer srv.Close()

	client, err := New(Config{Provider: "openai", Model: "gpt-test", APIKey: "sk-test", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.Chat(context.Background(), Request{
		System:      "be brief",
		Messages:    []Message{{Role: RoleUser, Content: "hi"}, {Role: RoleAssistant, Content: "hello"}, {Role: RoleUser, Content: "again"}},
		Temperature: 0.2,
		MaxTokens:   120,
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}

	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotBody.Model != "gpt-test" || gotBody.MaxTokens != 120 || gotBody.Temperature != 0.2 {
		t.Fatalf("unexpected payload: %+v", gotBody)
	}
	if len(gotBody.Messages) != 4 {
		t.Fatalf("expected system + 3 turns, got %d", len(gotBody.Messages))
	}
	if gotBody.Messages[0].Role != "system" || gotBody.Messages[0].Content != "be brief" {
		t.Fatalf("system prompt not first: %+v", gotBody.Messages[0])
	}
	if gotBody.Stream {
		t.Fatal("streaming must stay off")
	}

	if reply.Text != "hello" {
		t.Fatalf("reply text = %q", reply.Text)
	}
	if reply.Usage.TotalTokens != 12 || reply.Model != "gpt-test" {
		t.Fatalf("unexpected reply: %+v", reply)
	}
}

func TestOpenAIBaseURLWithVersionSegment(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	client, err := New(Config{Provider: "openai", Model: "m", BaseURL: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want the version to appear once", gotPath)
	}
}

func TestOpenAIContentPartsAreJoined(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "openai", Model: "m", BaseURL: srv.URL})
	reply, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Text != "ab" {
		t.Fatalf("reply = %q", reply.Text)
	}
}

func TestOpenAIErrorsAreNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"model not found","type":"invalid_request_error"}}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "openai", Model: "m", BaseURL: srv.URL})
	_, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected an error")
	}
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) || httpErr.Status != 400 {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("400 must not be retried, calls = %d", calls)
	}
}

func TestOpenAIRetriesServerErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":{"message":"boom"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"recovered"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "openai", Model: "m", BaseURL: srv.URL})
	reply, err := client.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if reply.Text != "recovered" {
		t.Fatalf("reply = %q", reply.Text)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestOpenAITimeoutIsRespected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		io.WriteString(w, `{"choices":[{"message":{"content":"late"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	client, _ := New(Config{Provider: "openai", Model: "m", BaseURL: srv.URL, Timeout: 50 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := client.Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err == nil {
		t.Fatal("expected a timeout")
	}
}

func TestNormalizeMergesAndDropsLeadingAssistant(t *testing.T) {
	in := []Message{
		{Role: RoleAssistant, Content: "stale"},
		{Role: RoleUser, Content: "a"},
		{Role: RoleUser, Content: "b"},
		{Role: RoleAssistant, Content: "c"},
		{Role: RoleUser, Content: "  "},
	}
	out := normalize(in)
	if len(out) != 2 {
		t.Fatalf("got %d messages: %+v", len(out), out)
	}
	if out[0].Role != RoleUser || out[0].Content != "a\n\nb" {
		t.Fatalf("first message = %+v", out[0])
	}
	if out[1].Role != RoleAssistant || out[1].Content != "c" {
		t.Fatalf("second message = %+v", out[1])
	}
}

func TestUnknownProvider(t *testing.T) {
	if _, err := New(Config{Provider: "gemini", Model: "x"}); err == nil {
		t.Fatal("expected an error for an unknown provider")
	}
	if _, err := New(Config{Provider: "openai", Model: " "}); err == nil {
		t.Fatal("expected an error for a missing model")
	}
}

func TestName(t *testing.T) {
	oa, _ := New(Config{Provider: "openai", Model: "gpt-4o-mini"})
	if !strings.HasPrefix(oa.Name(), "openai/") {
		t.Fatalf("name = %q", oa.Name())
	}
	an, _ := New(Config{Provider: "anthropic", Model: "claude"})
	if !strings.HasPrefix(an.Name(), "anthropic/") {
		t.Fatalf("name = %q", an.Name())
	}
}

// asHTTPError is a tiny errors.As helper that avoids importing errors twice in
// tests that also use it for other purposes.
func asHTTPError(err error, target **HTTPError) bool {
	for err != nil {
		if e, ok := err.(*HTTPError); ok {
			*target = e
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}
