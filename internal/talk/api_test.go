package talk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const apiSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// talkStub records the last API call and verifies the bot-to-server signature
// the way BotController does: over the message text or the reaction emoji,
// never over the JSON body.
type talkStub struct {
	mu     sync.Mutex
	body   []byte
	header http.Header
	path   string
	method string
}

func (s *talkStub) last() (http.Header, []byte, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.header.Clone(), append([]byte(nil), s.body...), s.path
}

func newSignedTalk(t *testing.T, wantSigned string, status int, secret string) (*httptest.Server, *talkStub) {
	t.Helper()
	stub := &talkStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		stub.body, stub.header, stub.path, stub.method = body, r.Header.Clone(), r.URL.Path, r.Method
		stub.mu.Unlock()

		want := Sign(secret, r.Header.Get(HeaderBotRandom), []byte(wantSigned))
		if r.Header.Get(HeaderBotSignature) != want {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"ocs":{"meta":{"status":"failure","statuscode":401,"message":""},"data":null}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, `{"ocs":{"meta":{"status":"ok","statuscode":201,"message":"OK"},"data":{"id":42}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, stub
}

func TestPostMessageSignsTheMessageText(t *testing.T) {
	const text = "**hello** from the bot"
	srv, stub := newSignedTalk(t, text, http.StatusCreated, apiSecret)

	client := NewClient(srv.URL, apiSecret)
	if err := client.PostMessage(context.Background(), "", "tok1", text, MessageOptions{ReplyTo: "17"}); err != nil {
		t.Fatalf("PostMessage() error = %v", err)
	}

	_, body, path := stub.last()
	if path != APIPath+"/bot/tok1/message" {
		t.Fatalf("path = %q", path)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if payload["message"] != text {
		t.Fatalf("message field = %v", payload["message"])
	}
	if payload["replyTo"] != "17" {
		t.Fatalf("replyTo field = %v", payload["replyTo"])
	}
}

// A server that only accepts a signature over the raw body is exactly what
// Talk is not: this is the 401 that 1.0.3 and earlier produced.
func TestPostMessageRejectsBodySignature(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		nonce := r.Header.Get(HeaderBotRandom)
		if r.Header.Get(HeaderBotSignature) == Sign(apiSecret, nonce, body) {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, apiSecret)
	err := client.PostMessage(context.Background(), "", "tok1", "hello", MessageOptions{})
	if err == nil {
		t.Fatal("a body signature must not authenticate a message")
	}
	if StatusCode(err) != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", StatusCode(err))
	}
}

func TestReactSignsTheEmoji(t *testing.T) {
	srv, stub := newSignedTalk(t, "👀", http.StatusCreated, apiSecret)

	client := NewClient(srv.URL, apiSecret)
	if err := client.AddReaction(context.Background(), "", "tok1", "17", "👀"); err != nil {
		t.Fatalf("AddReaction() error = %v", err)
	}
	_, _, path := stub.last()
	if path != APIPath+"/bot/tok1/reaction/17" {
		t.Fatalf("path = %q", path)
	}
	if err := client.RemoveReaction(context.Background(), "", "tok1", "17", "👀"); err != nil {
		t.Fatalf("RemoveReaction() error = %v", err)
	}
	if stub.method != http.MethodDelete {
		t.Fatalf("method = %q, want DELETE", stub.method)
	}
}

func TestHeadersAreSent(t *testing.T) {
	srv, stub := newSignedTalk(t, "hi", http.StatusCreated, apiSecret)

	client := NewClient(srv.URL+"/", apiSecret)
	if err := client.PostMessage(context.Background(), "", "abc123", "hi", MessageOptions{}); err != nil {
		t.Fatal(err)
	}
	header, _, _ := stub.last()
	if header.Get("OCS-APIRequest") != "true" {
		t.Fatal("OCS-APIRequest header missing")
	}
	if header.Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %q", header.Get("Content-Type"))
	}
	if len(header.Get(HeaderBotRandom)) < 32 {
		t.Fatalf("random seed too short: %q", header.Get(HeaderBotRandom))
	}
}

func TestBackendFromWebhookIsUsedWhenNoBaseURL(t *testing.T) {
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	client := NewClient("", apiSecret)
	if err := client.PostMessage(context.Background(), srv.URL+"/", "tok", "hi", MessageOptions{}); err != nil {
		t.Fatal(err)
	}
	if host == "" {
		t.Fatal("backend URL from the webhook header was ignored")
	}
}

func TestAPIErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"ocs":{"meta":{"status":"failure","statuscode":404,"message":"Conversation not found"},"data":null}}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, apiSecret)
	err := client.PostMessage(context.Background(), "", "tok", "hi", MessageOptions{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if StatusCode(err) != http.StatusNotFound {
		t.Fatalf("status = %d", StatusCode(err))
	}
	if !strings.Contains(err.Error(), "Conversation not found") {
		t.Fatalf("OCS message lost: %v", err)
	}
}

func TestEmptyMessageIsRefusedLocally(t *testing.T) {
	client := NewClient("https://example.invalid", apiSecret)
	if err := client.PostMessage(context.Background(), "", "tok", "   ", MessageOptions{}); err == nil {
		t.Fatal("an empty message must not be sent")
	}
}
