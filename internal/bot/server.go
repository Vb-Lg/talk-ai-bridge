// Package bot glues the Nextcloud Talk bot protocol to an LLM: it verifies
// webhooks, decides whether a message is addressed to the bot, keeps a small
// conversation memory and posts the answer back.
package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hanyixuanten/talk-ai-bridge/internal/config"
	"github.com/hanyixuanten/talk-ai-bridge/internal/llm"
	"github.com/hanyixuanten/talk-ai-bridge/internal/talk"
)

// maxBodyBytes is far above the largest legal Talk message (32k characters)
// but small enough to reject abuse early.
const maxBodyBytes = 2 << 20

// queueDepth is how many unanswered messages may wait before new webhooks are
// rejected with 429 so Talk can retry later.
const queueDepth = 128

var errBodyTooLarge = errors.New("request body too large")

// Server is the HTTP entry point of the bridge.
type Server struct {
	cfg    *config.Config
	model  llm.Client
	talk   *talk.Client
	log    *slog.Logger
	hist   *History
	stats  *Stats
	locks  *keyedMutex
	dedupe *dedupe
	jobs   chan job
	wg     sync.WaitGroup
}

// New wires a server. model may be nil in tests that only exercise webhooks.
func New(cfg *config.Config, model llm.Client, talkClient *talk.Client, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	if talkClient == nil {
		talkClient = talk.NewClient(cfg.TalkBaseURL, cfg.Secret)
	}
	return &Server{
		cfg:    cfg,
		model:  model,
		talk:   talkClient,
		log:    log,
		hist:   NewHistory(cfg.TTL, cfg.Turns),
		stats:  newStats(),
		locks:  &keyedMutex{},
		dedupe: newDedupe(10*time.Minute, 10000),
		jobs:   make(chan job, queueDepth),
	}
}

// Stats exposes counters for tests and status endpoints.
func (s *Server) Stats() Snapshot { return s.stats.snapshot() }

// Start runs the worker pool until ctx is cancelled.
func (s *Server) Start(ctx context.Context) {
	for i := 0; i < s.cfg.Workers; i++ {
		s.wg.Add(1)
		go s.worker(ctx)
	}
	s.log.Info("worker pool started", "workers", s.cfg.Workers, "provider", s.model.Name())
	<-ctx.Done()
	s.wg.Wait()
	s.log.Info("worker pool stopped")
}

// Handler returns the HTTP router of the bridge.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.handleWebhook)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/readyz", s.handleReady)
	mux.HandleFunc("/stats", s.handleStats)
	mux.HandleFunc("/", s.handleRoot)
	return s.withRecovery(mux)
}

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic while handling request", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ok")
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Secret == "" || s.model == nil {
		http.Error(w, "not ready: secret or model client missing", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "ready")
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := s.stats.WriteJSON(w); err != nil {
		s.log.Warn("failed to write stats", "error", err)
	}
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleWebhook(w, r)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "talk-ai-bridge\n\n")
	fmt.Fprintf(w, "webhook endpoint: POST /webhook\n")
	fmt.Fprintf(w, "health:  GET /healthz\n")
	fmt.Fprintf(w, "ready:   GET /readyz\n")
	fmt.Fprintf(w, "stats:   GET /stats\n")
}

// handleWebhook verifies, decodes and acknowledges one Talk activity.
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	s.stats.Webhooks.Add(1)

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := readLimited(r, maxBodyBytes)
	if err != nil {
		s.stats.Rejected.Add(1)
		status := http.StatusBadRequest
		if errors.Is(err, errBodyTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		s.log.Warn("rejected webhook body", "error", err)
		http.Error(w, "bad request", status)
		return
	}

	if err := talk.Verify(s.cfg.Secret, body, r.Header); err != nil {
		s.stats.Rejected.Add(1)
		s.log.Warn("rejected webhook signature", "error", err, "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	payload, err := talk.Parse(body)
	if err != nil {
		s.stats.Rejected.Add(1)
		s.log.Warn("rejected webhook payload", "error", err)
		http.Error(w, "invalid activity", http.StatusBadRequest)
		return
	}

	backend := talk.BackendURL(r.Header)
	status := http.StatusOK
	switch payload.Type {
	case talk.TypeCreate:
		status = s.handleCreate(payload, backend)
	case talk.TypeJoin:
		s.handleJoin(payload, backend)
	default:
		// Reactions, joins, leaves and anything unknown: not a question.
		s.stats.filter(&s.stats.FilteredEvents)
		s.log.Debug("ignoring activity", "type", payload.Type, "token", payload.ConversationToken())
	}

	// Acknowledge quickly: the answer is posted through the API, never as the
	// webhook response, so Talk does not need to wait for the model.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
}

func (s *Server) handleCreate(payload *talk.Payload, backend string) int {
	// The bridge's own answers come back as activities too. Answering them
	// would loop, so they are counted separately from "not addressed" skips.
	if payload.IsFromBot() || (s.cfg.BotID != "" && talk.SameActor(payload.Actor.ID, s.cfg.BotID)) {
		s.stats.filter(&s.stats.FilteredSelf)
		s.log.Info("message filtered", "reason", "self", "message", payload.Object.ID, "actor", payload.Actor.ID)
		return http.StatusOK
	}

	token := payload.ConversationToken()
	if token == "" {
		s.stats.skip(&s.stats.IgnoredMalformed)
		s.log.Warn("ignoring message without conversation token", "actor", payload.Actor.ID)
		return http.StatusOK
	}

	// object.name is "message" for chat messages and a system identifier for
	// everything else (call started, user joined, ...). Those carry no prompt
	// and used to be counted as ignored messages.
	if payload.IsSystemMessage() {
		s.stats.filter(&s.stats.FilteredSystem)
		s.log.Info("message filtered", "reason", "system", "token", token, "message", payload.Object.ID, "name", payload.Object.Name, "object", payload.Object.Type)
		return http.StatusOK
	}

	message := payload.DecodeMessage()
	text := message.Text()
	if !s.addressed(message, text) {
		s.stats.skip(&s.stats.IgnoredNotAddressed)
		s.log.Debug("message skipped", "reason", "not_addressed", "token", token, "message", payload.Object.ID, "trigger", s.cfg.Trigger)
		return http.StatusOK
	}

	prompt := s.cleanPrompt(text)
	if prompt == "" {
		s.stats.skip(&s.stats.IgnoredEmpty)
		s.log.Info("message skipped", "reason", "empty", "token", token, "message", payload.Object.ID, "actor", payload.Actor.ID, "raw", preview(text))
		return http.StatusOK
	}

	if s.cfg.MaxInputChars > 0 {
		prompt = truncateRunes(prompt, s.cfg.MaxInputChars)
	}

	// A missing message id used to key every message of a room onto the same
	// entry, so only the first one was ever answered. Without an id there is
	// nothing to dedupe on: answer, and accept the small risk of a duplicate
	// answer if Talk retries.
	if payload.Object.ID == "" {
		s.log.Warn("webhook without a message id, duplicate protection is off for it",
			"token", token, "actor", payload.Actor.ID)
	} else if !s.dedupe.First(token + "/" + payload.Object.ID) {
		s.stats.skip(&s.stats.IgnoredDuplicate)
		s.log.Info("message skipped", "reason", "duplicate", "token", token, "message", payload.Object.ID, "actor", payload.Actor.ID)
		return http.StatusOK
	}

	j := job{
		Token:      token,
		MessageID:  payload.Object.ID,
		ActorID:    payload.Actor.ID,
		ActorName:  payload.Actor.Name,
		Text:       s.attribute(payload, prompt),
		Backend:    backend,
		RoomName:   payload.Target.Name,
		ReceivedAt: time.Now(),
	}

	select {
	case s.jobs <- j:
	default:
		s.stats.Rejected.Add(1)
		s.log.Warn("answer queue is full", "token", token, "depth", queueDepth)
		s.postBusyNotice(j)
		return http.StatusTooManyRequests
	}

	s.stats.Queued.Add(1)
	s.log.Info("question queued",
		"token", token,
		"message", payload.Object.ID,
		"actor", payload.Actor.Name,
		"chars", utf8.RuneCountInString(prompt))
	return http.StatusOK
}

// postBusyNotice tells the room that the bridge is saturated. Best effort only.
func (s *Server) postBusyNotice(j job) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		notice := "⚠️ I am handling too many questions right now. Please ask again in a moment."
		if err := s.talk.PostMessage(ctx, j.Backend, j.Token, notice, talk.MessageOptions{ReplyTo: j.MessageID}); err != nil {
			s.log.Warn("failed to post busy notice", "token", j.Token, "error", err)
		}
	}()
}

func (s *Server) handleJoin(payload *talk.Payload, backend string) {
	token := payload.ConversationToken()
	s.log.Info("bot added to conversation", "token", token, "name", payload.Target.Name)
	if s.cfg.Greeting == "" || token == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		opts := talk.MessageOptions{Silent: true}
		if err := s.talk.PostMessage(ctx, backend, token, s.cfg.Greeting, opts); err != nil {
			s.log.Warn("failed to post greeting", "token", token, "error", err)
		}
	}()
}

// addressed decides whether the trigger rules match this message.
func (s *Server) addressed(message talk.Message, text string) bool {
	switch s.cfg.Trigger {
	case config.TriggerAll:
		return true
	case config.TriggerPrefix:
		withoutMention := talk.StripMentions(text, s.cfg.BotName)
		_, ok := talk.StripPrefix(withoutMention, s.cfg.Prefix)
		return ok
	default:
		for _, param := range message.Parameters {
			// The exact actor id is decisive; the display name is a fallback
			// for clients that send a mention without a matching id.
			if s.cfg.BotID != "" && talk.SameActor(param.ID, s.cfg.BotID) {
				return true
			}
			if s.cfg.BotName != "" && strings.EqualFold(strings.TrimSpace(param.Name), s.cfg.BotName) {
				return true
			}
		}
		return s.cfg.BotName != "" && talk.MentionsName(text, s.cfg.BotName)
	}
}

// cleanPrompt removes the addressing noise so the model sees only the question.
func (s *Server) cleanPrompt(text string) string {
	out := talk.StripMentions(text, s.cfg.BotName)
	if s.cfg.Trigger == config.TriggerPrefix {
		if rest, ok := talk.StripPrefix(out, s.cfg.Prefix); ok {
			out = rest
		}
	}
	return strings.TrimSpace(out)
}

// attribute prefixes the speaker name in shared rooms, which keeps multi-user
// history readable for the model.
func (s *Server) attribute(payload *talk.Payload, prompt string) string {
	if s.cfg.Scope != config.ScopeRoom || payload.Actor.Name == "" {
		return prompt
	}
	return payload.Actor.Name + ": " + prompt
}

func readLimited(r *http.Request, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errBodyTooLarge
	}
	return body, nil
}

// preview shortens a message for a log line.
func preview(s string) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= 80 {
		return s
	}
	return string(runes[:80]) + "…"
}

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "\n\n[truncated]"
}
