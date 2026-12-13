package bot

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/hanyixuanten/talk-ai-bridge/internal/config"
	"github.com/hanyixuanten/talk-ai-bridge/internal/llm"
	"github.com/hanyixuanten/talk-ai-bridge/internal/talk"
)

// worker consumes queued questions until the context is cancelled.
func (s *Server) worker(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.jobs:
			s.process(j)
		}
	}
}

// process answers one queued question and posts the result.
func (s *Server) process(j job) {
	// Answers inside one conversation are serialised so the history and the
	// message order stay consistent when several workers run in parallel.
	unlock := s.locks.Lock(j.Token)
	defer unlock()

	// The LLM call gets its own deadline: the webhook context is already gone.
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout)
	defer cancel()

	if s.cfg.AckReaction != "" && j.MessageID != "" {
		if err := s.talk.AddReaction(ctx, j.Backend, j.Token, j.MessageID, s.cfg.AckReaction); err != nil {
			s.log.Debug("failed to add acknowledgement reaction", "token", j.Token, "error", err)
		} else {
			defer s.clearReaction(j)
		}
	}

	key := s.historyKey(j)
	userTurn := llm.Message{Role: llm.RoleUser, Content: j.Text}
	messages := append(s.hist.Messages(key), userTurn)

	start := time.Now()
	reply, err := s.model.Chat(ctx, llm.Request{
		System:      s.systemPrompt(j),
		Messages:    messages,
		Temperature: s.cfg.Temperature,
		MaxTokens:   s.cfg.MaxTokens,
	})
	latency := time.Since(start)

	if err != nil {
		s.stats.LLMErrors.Add(1)
		s.stats.Failures.Add(1)
		s.log.Error("model call failed",
			"token", j.Token,
			"message", j.MessageID,
			"provider", s.model.Name(),
			"latency_ms", latency.Milliseconds(),
			"error", err)
		s.postNotice(ctx, j, failureNotice(err))
		return
	}

	s.stats.PromptTokens.Add(int64(reply.Usage.PromptTokens))
	s.stats.CompletionTokens.Add(int64(reply.Usage.CompletionTokens))
	s.stats.observeLatency(latency)

	text := strings.TrimSpace(reply.Text)
	if text == "" {
		s.stats.Failures.Add(1)
		s.log.Warn("model returned an empty answer", "token", j.Token, "message", j.MessageID)
		return
	}
	if reply.Truncated {
		text += "\n\n_(answer cut off by the token limit)_"
	}

	chunks := talk.SplitMessage(text, s.cfg.MaxReplyChars)
	if len(chunks) == 0 {
		s.log.Warn("answer split into no chunks", "token", j.Token, "message", j.MessageID)
		return
	}

	for index, chunk := range chunks {
		opts := talk.MessageOptions{}
		if index == 0 {
			opts.ReplyTo = j.MessageID
		}
		if err := s.postChunk(ctx, j, chunk, opts); err != nil {
			s.stats.PostErrors.Add(1)
			s.stats.Failures.Add(1)
			s.log.Error("failed to post answer",
				"token", j.Token,
				"message", j.MessageID,
				"chunk", index,
				"error", err)
			if index == 0 {
				return
			}
			break
		}
		s.stats.Chunks.Add(1)
	}

	s.stats.Answers.Add(1)
	s.hist.Append(key, userTurn, llm.Message{Role: llm.RoleAssistant, Content: text})
	s.log.Info("answer posted",
		"token", j.Token,
		"message", j.MessageID,
		"model", reply.Model,
		"chunks", len(chunks),
		"latency_ms", latency.Milliseconds(),
		"prompt_tokens", reply.Usage.PromptTokens,
		"completion_tokens", reply.Usage.CompletionTokens)
}

// postChunk posts one message, retrying once without replyTo when Talk rejects
// the reference (the quoted message may have been deleted meanwhile).
func (s *Server) postChunk(ctx context.Context, j job, chunk string, opts talk.MessageOptions) error {
	err := s.talk.PostMessage(ctx, j.Backend, j.Token, chunk, opts)
	if err == nil || opts.ReplyTo == "" {
		return err
	}
	if talk.StatusCode(err) != 400 {
		return err
	}
	s.log.Warn("replyTo was rejected, posting without a quote",
		"token", j.Token,
		"message", j.MessageID,
		"error", err)
	return s.talk.PostMessage(ctx, j.Backend, j.Token, chunk, talk.MessageOptions{})
}

func (s *Server) postNotice(ctx context.Context, j job, notice string) {
	if err := s.talk.PostMessage(ctx, j.Backend, j.Token, notice, talk.MessageOptions{ReplyTo: j.MessageID}); err != nil {
		s.log.Warn("failed to post failure notice", "token", j.Token, "error", err)
	}
}

func (s *Server) clearReaction(j job) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.talk.RemoveReaction(ctx, j.Backend, j.Token, j.MessageID, s.cfg.AckReaction); err != nil {
		s.log.Debug("failed to remove acknowledgement reaction", "token", j.Token, "error", err)
	}
}

// historyKey selects which messages share one conversation.
func (s *Server) historyKey(j job) string {
	if s.cfg.Scope == config.ScopeUser {
		return "user|" + j.Token + "|" + j.ActorID
	}
	return "room|" + j.Token
}

// systemPrompt adds the context the model needs to answer like a participant.
func (s *Server) systemPrompt(j job) string {
	parts := []string{strings.TrimSpace(s.cfg.SystemPrompt)}
	if j.RoomName != "" {
		parts = append(parts, fmt.Sprintf("You are answering inside the Nextcloud Talk conversation %q.", j.RoomName))
	}
	if s.cfg.Scope == config.ScopeRoom {
		parts = append(parts, "Several people may talk here; each incoming message starts with the speaker's display name.")
	}
	parts = append(parts, "Today is "+time.Now().Format("2006-01-02")+".")
	return strings.Join(parts, " ")
}

// failureNotice turns a provider error into a short, secret-free chat message.
func failureNotice(err error) string {
	reason := err.Error()
	if httpErr, ok := err.(*llm.HTTPError); ok {
		reason = fmt.Sprintf("HTTP %d: %s", httpErr.Status, httpErr.Body)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		reason = "the model did not answer in time"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "the model did not answer in time"
	}
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) > 400 {
		reason = string([]rune(reason)[:400]) + "…"
	}
	return "⚠️ The model call failed.\n\n```\n" + reason + "\n```"
}
