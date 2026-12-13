package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanyixuanten/talk-ai-bridge/internal/config"
	"github.com/hanyixuanten/talk-ai-bridge/internal/llm"
	"github.com/hanyixuanten/talk-ai-bridge/internal/talk"
)

const testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeTalkRecords is an in-memory Nextcloud Talk that verifies bot signatures.
type fakeTalkRecords struct {
	mu        sync.Mutex
	secret    string
	posts     []postedMessage
	reactions []string
	server    *httptest.Server
}

type postedMessage struct {
	Token   string
	Message string
	ReplyTo string
	Silent  bool
	Signed  bool
}

func newFakeTalk(t *testing.T) *fakeTalkRecords {
	t.Helper()
	f := &fakeTalkRecords{secret: testSecret}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		signed := talk.Sign(f.secret, r.Header.Get(talk.HeaderBotRandom), body) == r.Header.Get(talk.HeaderBotSignature)
		if r.Header.Get("OCS-APIRequest") != "true" {
			signed = false
		}

		f.mu.Lock()
		switch {
		case strings.Contains(r.URL.Path, "/reaction/"):
			f.reactions = append(f.reactions, r.Method+" "+string(body))
		case strings.HasSuffix(r.URL.Path, "/message"):
			var payload struct {
				Message string `json:"message"`
				ReplyTo string `json:"replyTo"`
				Silent  bool   `json:"silent"`
			}
			_ = json.Unmarshal(body, &payload)
			f.posts = append(f.posts, postedMessage{
				Token:   tokenFromPath(r.URL.Path),
				Message: payload.Message,
				ReplyTo: payload.ReplyTo,
				Silent:  payload.Silent,
				Signed:  signed,
			})
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"ocs":{"meta":{"status":"ok","statuscode":201,"message":"OK"},"data":{}}}`)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func tokenFromPath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "bot" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func (f *fakeTalkRecords) messages() []postedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]postedMessage, len(f.posts))
	copy(out, f.posts)
	return out
}

func (f *fakeTalkRecords) waitForPosts(t *testing.T, count int) []postedMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if posts := f.messages(); len(posts) >= count {
			return posts
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d messages, got %d: %+v", count, len(f.messages()), f.messages())
	return nil
}

// fakeModel records requests and returns a canned answer.
type fakeModel struct {
	mu       sync.Mutex
	requests []llm.Request
	answer   string
	err      error
}

func (f *fakeModel) Name() string { return "fake/model" }

func (f *fakeModel) Chat(_ context.Context, req llm.Request) (llm.Reply, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	if f.err != nil {
		return llm.Reply{}, f.err
	}
	return llm.Reply{Text: f.answer, Model: "fake", Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7}}, nil
}

func (f *fakeModel) lastRequest() (llm.Request, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return llm.Request{}, false
	}
	return f.requests[len(f.requests)-1], true
}

type fixture struct {
	server *httptest.Server
	cfg    *config.Config
	model  *fakeModel
	talk   *fakeTalkRecords
	srv    *Server
}

func newFixture(t *testing.T, model *fakeModel, tweak func(*config.Config)) *fixture {
	t.Helper()
	fake := newFakeTalk(t)

	cfg := &config.Config{
		Listen:        ":0",
		Secret:        testSecret,
		BotName:       "AI",
		BotID:         "bots/bot-test",
		TalkBaseURL:   fake.server.URL,
		Provider:      "openai",
		Model:         "test-model",
		APIKey:        "test-key",
		Temperature:   0.7,
		MaxTokens:     100,
		Trigger:       config.TriggerMention,
		Prefix:        "!ai",
		Scope:         config.ScopeRoom,
		Turns:         4,
		TTL:           time.Minute,
		Workers:       1,
		Timeout:       3 * time.Second,
		MaxInputChars: 1000,
		MaxReplyChars: 30000,
		LogLevel:      "error",
		LogFormat:     "json",
	}
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid test configuration: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := New(cfg, model, talk.NewClient(fake.server.URL, testSecret), logger)

	ctx, cancel := context.WithCancel(context.Background())
	go srv.Start(ctx)
	t.Cleanup(cancel)

	httpServer := httptest.NewServer(srv.Handler())
	t.Cleanup(httpServer.Close)

	return &fixture{server: httpServer, cfg: cfg, model: model, talk: fake, srv: srv}
}

// waitFor polls the live counters; the answer counter is incremented after the
// last chunk is posted, so reading it right after a post is racy.
func (f *fixture) waitFor(t *testing.T, what string, cond func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snapshot := f.srv.Stats(); cond(snapshot) {
			return snapshot
		}
		time.Sleep(5 * time.Millisecond)
	}
	snapshot := f.srv.Stats()
	t.Fatalf("timed out waiting for %s: %+v", what, snapshot)
	return snapshot
}

// deliver posts a signed webhook and returns the HTTP status.
func (f *fixture) deliver(t *testing.T, body []byte) int {
	t.Helper()
	return f.deliverWith(t, body, func(h http.Header) {})
}

func (f *fixture) deliverWith(t *testing.T, body []byte, tweak func(http.Header)) int {
	t.Helper()
	nonce, err := talk.NewRandom()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, f.server.URL+"/webhook", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(talk.HeaderRandom, nonce)
	req.Header.Set(talk.HeaderSignature, talk.Sign(testSecret, nonce, body))
	req.Header.Set(talk.HeaderBackend, f.talk.server.URL)
	if tweak != nil {
		tweak(req.Header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func messagePayload(token, messageID, actorID, actorName, text string, mentioned bool) []byte {
	content := map[string]any{"message": text}
	if mentioned {
		content["parameters"] = map[string]any{
			"mention-bot1": map[string]any{"type": "bot", "id": "bots/bot-test", "name": "AI"},
		}
	}
	encoded, _ := json.Marshal(content)
	payload := map[string]any{
		"type":   "Create",
		"actor":  map[string]any{"type": "Person", "id": actorID, "name": actorName},
		"object": map[string]any{"type": "Note", "id": messageID, "name": "message", "content": string(encoded), "mediaType": "text/markdown"},
		"target": map[string]any{"type": "Collection", "id": token, "name": "Test room"},
	}
	body, _ := json.Marshal(payload)
	return body
}

func TestMentionTriggersAnswer(t *testing.T) {
	model := &fakeModel{answer: "**hello** from the model"}
	f := newFixture(t, model, nil)

	status := f.deliver(t, messagePayload("tok1", "1567", "users/ada", "Ada Lovelace", "{mention-bot1} what is Go?", true))
	if status != http.StatusOK {
		t.Fatalf("webhook status = %d", status)
	}

	posts := f.talk.waitForPosts(t, 1)
	post := posts[0]
	if post.Message != "**hello** from the model" {
		t.Fatalf("posted %q", post.Message)
	}
	if post.Token != "tok1" {
		t.Fatalf("token = %q", post.Token)
	}
	if post.ReplyTo != "1567" {
		t.Fatalf("replyTo = %q, want the triggering message", post.ReplyTo)
	}
	if !post.Signed {
		t.Fatal("answer was not signed correctly")
	}

	request, ok := model.lastRequest()
	if !ok {
		t.Fatal("the model was not called")
	}
	if len(request.Messages) != 1 {
		t.Fatalf("expected one user turn, got %d", len(request.Messages))
	}
	if got := request.Messages[0].Content; got != "Ada Lovelace: what is Go?" {
		t.Fatalf("prompt = %q", got)
	}
	if !strings.Contains(request.System, "Test room") {
		t.Fatalf("system prompt lacks the room name: %q", request.System)
	}
}

// mentionPayload lets a test control the mention parameter Talk would send.
func mentionPayload(token, messageID, paramType, paramName, paramID, text string) []byte {
	content := map[string]any{
		"message": text,
		"parameters": map[string]any{
			"mention-bot1": map[string]any{"type": paramType, "id": paramID, "name": paramName},
		},
	}
	encoded, _ := json.Marshal(content)
	payload := map[string]any{
		"type":   "Create",
		"actor":  map[string]any{"type": "Person", "id": "users/ada", "name": "Ada"},
		"object": map[string]any{"type": "Note", "id": messageID, "name": "message", "content": string(encoded), "mediaType": "text/markdown"},
		"target": map[string]any{"type": "Collection", "id": token, "name": "Test room"},
	}
	body, _ := json.Marshal(payload)
	return body
}

// A bridge started without a name or id must still answer bot mentions,
// instead of silently ignoring every message.
func TestMentionFallbackWithoutConfiguredIdentity(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "answered anyway"}, func(c *config.Config) {
		c.BotName = ""
		c.BotID = ""
		c.Trigger = config.TriggerMention
	})

	f.deliver(t, mentionPayload("tok1", "1", "bot", "DeepSeek Flash", "bots/bot-unknown", "{mention-bot1} hi"))
	posts := f.talk.waitForPosts(t, 1)
	if posts[0].Message != "answered anyway" {
		t.Fatalf("answer = %q", posts[0].Message)
	}
	if snapshot := f.srv.Stats(); snapshot.Ignored != 0 {
		t.Fatalf("ignored = %d, want 0", snapshot.Ignored)
	}
}

// The display name configured by an administrator rarely matches the spelling
// a client uses in the mention parameter.
func TestMentionMatchesNameWithDifferentSpelling(t *testing.T) {
	model := &fakeModel{answer: "matched"}
	f := newFixture(t, model, func(c *config.Config) {
		c.BotName = "DeepSeek Flash"
		c.BotID = ""
		c.Trigger = config.TriggerMention
	})

	f.deliver(t, mentionPayload("tok1", "1", "user", "deepseek-flash", "", "{mention-bot1} hi"))
	f.talk.waitForPosts(t, 1)

	request, _ := model.lastRequest()
	if request.Messages[0].Content != "Ada: hi" {
		t.Fatalf("prompt = %q, mention was not stripped", request.Messages[0].Content)
	}
}

// Talk sends the bot's own name in the Join activity; with no configured name
// the bridge adopts it so later mentions match exactly.
func TestJoinTeachesTheBotItsName(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "after join"}, func(c *config.Config) {
		c.BotName = ""
		c.BotID = ""
		c.Greeting = ""
	})

	join := []byte(`{"type":"Join","actor":{"type":"Application","id":"bots/bot-xyz","name":"DeepSeek Flash"},"object":{"type":"Collection","id":"tok1","name":"Room"}}`)
	f.deliver(t, join)
	time.Sleep(50 * time.Millisecond)

	if name := f.srv.displayName(); name != "DeepSeek Flash" {
		t.Fatalf("display name = %q, want the name from the join activity", name)
	}

	f.deliver(t, mentionPayload("tok1", "2", "user", "DeepSeek Flash", "", "{mention-bot1} hi"))
	f.talk.waitForPosts(t, 1)
}

func TestUnmentionedMessageIsIgnored(t *testing.T) {
	model := &fakeModel{answer: "should not appear"}
	f := newFixture(t, model, nil)

	if status := f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "just chatting", false)); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	time.Sleep(100 * time.Millisecond)

	if posts := f.talk.messages(); len(posts) != 0 {
		t.Fatalf("unexpected answer: %+v", posts)
	}
	if snapshot := f.srv.Stats(); snapshot.IgnoredNotAddressed != 1 || snapshot.Ignored != 1 || snapshot.Queued != 0 {
		t.Fatalf("unexpected stats: %+v", snapshot)
	}
}

func TestMessageFromBotIsIgnored(t *testing.T) {
	model := &fakeModel{answer: "loop"}
	f := newFixture(t, model, nil)

	body := messagePayload("tok1", "1", "bots/bot-other", "Other bot", "{mention-bot1} ping", true)
	if status := f.deliver(t, body); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	time.Sleep(100 * time.Millisecond)
	if posts := f.talk.messages(); len(posts) != 0 {
		t.Fatalf("bot-to-bot answer: %+v", posts)
	}
}

func TestInvalidSignatureIsRejected(t *testing.T) {
	model := &fakeModel{answer: "nope"}
	f := newFixture(t, model, nil)

	body := messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} hi", true)
	status := f.deliverWith(t, body, func(h http.Header) {
		h.Set(talk.HeaderSignature, strings.Repeat("a", 64))
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
	if len(f.talk.messages()) != 0 {
		t.Fatal("an unsigned request must not produce a message")
	}
}

func TestDuplicateWebhookAnswersOnce(t *testing.T) {
	model := &fakeModel{answer: "once"}
	f := newFixture(t, model, nil)

	body := messagePayload("tok1", "42", "users/ada", "Ada", "{mention-bot1} hi", true)
	f.deliver(t, body)
	f.talk.waitForPosts(t, 1)
	f.deliver(t, body)
	time.Sleep(150 * time.Millisecond)

	if posts := f.talk.messages(); len(posts) != 1 {
		t.Fatalf("duplicate produced %d answers", len(posts))
	}
}

func TestHistoryIsReusedForFollowUps(t *testing.T) {
	model := &fakeModel{answer: "first"}
	f := newFixture(t, model, nil)

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} my name is Ada", true))
	f.talk.waitForPosts(t, 1)

	model.mu.Lock()
	model.answer = "second"
	model.mu.Unlock()

	f.deliver(t, messagePayload("tok1", "2", "users/ada", "Ada", "{mention-bot1} what is my name?", true))
	f.talk.waitForPosts(t, 2)

	request, _ := model.lastRequest()
	if len(request.Messages) < 3 {
		t.Fatalf("history was not replayed, got %d messages", len(request.Messages))
	}
	if request.Messages[0].Role != llm.RoleUser || request.Messages[1].Role != llm.RoleAssistant {
		t.Fatalf("unexpected history roles: %+v", request.Messages)
	}
	if !strings.Contains(request.Messages[2].Content, "what is my name") {
		t.Fatalf("last turn = %q", request.Messages[2].Content)
	}
}

func TestUserScopeKeepsSeparateHistories(t *testing.T) {
	model := &fakeModel{answer: "ok"}
	f := newFixture(t, model, func(c *config.Config) { c.Scope = config.ScopeUser })

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} one", true))
	f.talk.waitForPosts(t, 1)
	f.deliver(t, messagePayload("tok1", "2", "users/bob", "Bob", "{mention-bot1} two", true))
	f.talk.waitForPosts(t, 2)

	request, _ := model.lastRequest()
	if len(request.Messages) != 1 {
		t.Fatalf("a different speaker must start a fresh conversation, got %d turns", len(request.Messages))
	}
	if request.Messages[0].Content != "two" {
		t.Fatalf("user scope must not attribute speakers: %q", request.Messages[0].Content)
	}
}

func TestPrefixTrigger(t *testing.T) {
	model := &fakeModel{answer: "prefixed"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerPrefix })

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "hello everyone", false))
	time.Sleep(100 * time.Millisecond)
	if len(f.talk.messages()) != 0 {
		t.Fatal("a message without the prefix must be ignored")
	}

	f.deliver(t, messagePayload("tok1", "2", "users/ada", "Ada", "!ai summarise this", false))
	f.talk.waitForPosts(t, 1)

	request, _ := model.lastRequest()
	if request.Messages[0].Content != "Ada: summarise this" {
		t.Fatalf("prefix was not stripped: %q", request.Messages[0].Content)
	}
}

func TestAllTriggerAnswersEverything(t *testing.T) {
	model := &fakeModel{answer: "always"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerAll })

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "no mention at all", false))
	f.talk.waitForPosts(t, 1)
}

// activity builds a Create payload with an arbitrary object name, which is how
// Talk distinguishes chat messages ("message") from system messages.
func activity(token, messageID, objectName, actorID, actorType, text string) []byte {
	content, _ := json.Marshal(map[string]any{"message": text})
	payload := map[string]any{
		"type":   "Create",
		"actor":  map[string]any{"type": actorType, "id": actorID, "name": "Ada"},
		"object": map[string]any{"type": "Note", "id": messageID, "name": objectName, "content": string(content), "mediaType": "text/markdown"},
		"target": map[string]any{"type": "Collection", "id": token, "name": "Test room"},
	}
	body, _ := json.Marshal(payload)
	return body
}

// With -trigger all every activity reaches the pipeline, so the ones that must
// not be answered have to be filtered there: the bridge's own answer echoed
// back, and Talk system messages such as "call started".
func TestAllTriggerSkipsSystemAndSelfMessages(t *testing.T) {
	model := &fakeModel{answer: "the only answer"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerAll })

	f.deliver(t, activity("tok1", "1", "message", "users/ada", "Person", "hello there"))
	f.talk.waitForPosts(t, 1)

	// The posted answer comes back as an activity from an Application actor.
	if status := f.deliver(t, activity("tok1", "2", "message", "bots/bot-test", "Application", "the only answer")); status != http.StatusOK {
		t.Fatalf("self echo status = %d", status)
	}
	// System messages carry a name other than "message" and a text body.
	if status := f.deliver(t, activity("tok1", "3", "call_started", "users/ada", "Person", "Call started")); status != http.StatusOK {
		t.Fatalf("system message status = %d", status)
	}

	time.Sleep(200 * time.Millisecond)

	if posts := f.talk.messages(); len(posts) != 1 {
		t.Fatalf("expected exactly one answer, got %d: %+v", len(posts), posts)
	}
	model.mu.Lock()
	calls := len(model.requests)
	model.mu.Unlock()
	if calls != 1 {
		t.Fatalf("model was called %d times, system or self message leaked through", calls)
	}

	snapshot := f.srv.Stats()
	if snapshot.Answers != 1 {
		t.Fatalf("answers = %d", snapshot.Answers)
	}
	if snapshot.Ignored != 0 {
		t.Fatalf("ignored = %d: an answered message must not be counted as ignored", snapshot.Ignored)
	}
	if snapshot.FilteredSelf != 1 || snapshot.FilteredSystem != 1 {
		t.Fatalf("filtered = self:%d system:%d events:%d",
			snapshot.FilteredSelf, snapshot.FilteredSystem, snapshot.FilteredEvents)
	}
}

// Webhooks without object.id used to share the dedupe key "token/", so every
// message after the first in a room was dropped as a duplicate.
func TestMessagesWithoutIDAreStillAnswered(t *testing.T) {
	model := &fakeModel{answer: "answered"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerAll })

	f.deliver(t, activity("tok1", "", "message", "users/ada", "Person", "first question"))
	f.talk.waitForPosts(t, 1)
	f.deliver(t, activity("tok1", "", "message", "users/ada", "Person", "second question"))
	f.talk.waitForPosts(t, 2)

	snapshot := f.waitFor(t, "two answers", func(s Snapshot) bool { return s.Answers == 2 })
	if snapshot.Ignored != 0 || snapshot.IgnoredDuplicate != 0 {
		t.Fatalf("messages without an id must not be deduped: ignored=%d duplicate=%d",
			snapshot.Ignored, snapshot.IgnoredDuplicate)
	}
}

// A Create activity about a conversation (object is a Collection, not a Note)
// is not a question, whatever the trigger mode is.
func TestConversationLevelCreateIsFiltered(t *testing.T) {
	model := &fakeModel{answer: "unused"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerAll })

	body := []byte(`{"type":"Create","actor":{"type":"Person","id":"users/ada","name":"Ada"},"object":{"type":"Collection","id":"tok1","name":"Room"},"target":{"type":"Collection","id":"tok1","name":"Room"}}`)
	f.deliver(t, body)
	time.Sleep(150 * time.Millisecond)

	if posts := f.talk.messages(); len(posts) != 0 {
		t.Fatalf("unexpected answer to a conversation event: %+v", posts)
	}
	if snapshot := f.srv.Stats(); snapshot.FilteredSystem != 1 || snapshot.Ignored != 0 {
		t.Fatalf("filtered_system = %d, ignored = %d", snapshot.FilteredSystem, snapshot.Ignored)
	}
}

func TestAttachmentOnlyMessageCountsAsEmpty(t *testing.T) {
	model := &fakeModel{answer: "unused"}
	f := newFixture(t, model, func(c *config.Config) { c.Trigger = config.TriggerAll })

	// An attachment-only message has an empty text body; Talk may send an empty
	// object.name for those on older servers.
	f.deliver(t, activity("tok1", "1", "", "users/ada", "Person", ""))
	time.Sleep(150 * time.Millisecond)

	if posts := f.talk.messages(); len(posts) != 0 {
		t.Fatalf("unexpected answer to an empty message: %+v", posts)
	}
	snapshot := f.srv.Stats()
	if snapshot.IgnoredEmpty != 1 || snapshot.Ignored != 1 || snapshot.FilteredSystem != 0 {
		t.Fatalf("ignored=%d empty=%d system=%d", snapshot.Ignored, snapshot.IgnoredEmpty, snapshot.FilteredSystem)
	}
}

func TestLongAnswerIsSplit(t *testing.T) {
	f := newFixture(t, &fakeModel{}, func(c *config.Config) { c.MaxReplyChars = 50 })
	long := strings.Repeat("word ", 40)
	f.model.mu.Lock()
	f.model.answer = long
	f.model.mu.Unlock()

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} talk a lot", true))
	posts := f.talk.waitForPosts(t, 2)

	if posts[0].ReplyTo != "1" {
		t.Fatalf("only the first chunk should be a reply, got %q", posts[0].ReplyTo)
	}
	if posts[1].ReplyTo != "" {
		t.Fatalf("follow-up chunk must not be a reply, got %q", posts[1].ReplyTo)
	}
	for _, post := range posts {
		if len([]rune(post.Message)) > 50 {
			t.Fatalf("chunk too long: %d", len([]rune(post.Message)))
		}
	}
}

func TestModelFailureIsReportedInChat(t *testing.T) {
	model := &fakeModel{err: fmt.Errorf("provider answered 500: upstream down")}
	f := newFixture(t, model, nil)

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} hi", true))
	posts := f.talk.waitForPosts(t, 1)

	if !strings.Contains(posts[0].Message, "upstream down") {
		t.Fatalf("failure notice = %q", posts[0].Message)
	}
	if snapshot := f.srv.Stats(); snapshot.LLMErrors != 1 || snapshot.Answers != 0 {
		t.Fatalf("unexpected stats: %+v", snapshot)
	}
	// A failed turn must not be remembered.
	if request, ok := model.lastRequest(); !ok || len(request.Messages) != 1 {
		t.Fatalf("unexpected follow-up state: %+v", request)
	}
}

func TestGreetingOnJoin(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "x"}, func(c *config.Config) { c.Greeting = "Hello, I am the AI bot." })

	body := []byte(`{"type":"Join","actor":{"type":"Application","id":"bots/bot-test","name":"AI"},"object":{"type":"Collection","id":"tok9","name":"Room"}}`)
	if status := f.deliver(t, body); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	posts := f.talk.waitForPosts(t, 1)
	if posts[0].Message != "Hello, I am the AI bot." || posts[0].Token != "tok9" {
		t.Fatalf("greeting = %+v", posts[0])
	}
	if !posts[0].Silent {
		t.Fatal("greeting should not notify the room")
	}
}

func TestAckReactionIsAddedAndRemoved(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "done"}, func(c *config.Config) { c.AckReaction = "👀" })

	f.deliver(t, messagePayload("tok1", "1", "users/ada", "Ada", "{mention-bot1} hi", true))
	f.talk.waitForPosts(t, 1)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.talk.mu.Lock()
		got := len(f.talk.reactions)
		f.talk.mu.Unlock()
		if got >= 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.talk.mu.Lock()
	defer f.talk.mu.Unlock()
	t.Fatalf("expected add and remove reaction, got %v", f.talk.reactions)
}

func TestInvalidJSONIsRejected(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "x"}, nil)
	if status := f.deliver(t, []byte(`{"type":`)); status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}
}

func TestHealthEndpoints(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "x"}, nil)
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(f.server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
	}

	resp, err := http.Get(f.server.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var snapshot Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snapshot); err != nil {
		t.Fatalf("stats are not valid JSON: %v", err)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, &fakeModel{answer: "x"}, nil)
	resp, err := http.Post(f.server.URL+"/healthz", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz should accept any method, got %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, f.server.URL+"/webhook", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /webhook status = %d, want 405", resp.StatusCode)
	}
}
