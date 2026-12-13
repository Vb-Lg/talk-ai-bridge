package bot

import (
	"sync"
	"time"

	"github.com/hanyixuanten/talk-ai-bridge/internal/llm"
)

// maxConversations bounds memory when the bridge serves many rooms for a long
// time. The least recently used conversation is dropped first.
const maxConversations = 5000

// History keeps the recent turns of each conversation in memory. Talk webhooks
// are stateless, so the bridge has to remember context itself.
type History struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxTurns int
	convs    map[string]*conversation
}

type conversation struct {
	messages []llm.Message
	updated  time.Time
}

// NewHistory returns a store that forgets a conversation after ttl of silence
// and keeps at most maxTurns message pairs.
func NewHistory(ttl time.Duration, maxTurns int) *History {
	return &History{ttl: ttl, maxTurns: maxTurns, convs: make(map[string]*conversation)}
}

// Messages returns a copy of the remembered turns, oldest first.
func (h *History) Messages(key string) []llm.Message {
	if h.maxTurns == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	conv, ok := h.convs[key]
	if !ok {
		return nil
	}
	if time.Since(conv.updated) > h.ttl {
		delete(h.convs, key)
		return nil
	}
	out := make([]llm.Message, len(conv.messages))
	copy(out, conv.messages)
	return out
}

// Append adds turns and trims the conversation to maxTurns user/assistant pairs.
func (h *History) Append(key string, messages ...llm.Message) {
	if h.maxTurns == 0 || key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	conv, ok := h.convs[key]
	if !ok || time.Since(conv.updated) > h.ttl {
		conv = &conversation{}
		h.convs[key] = conv
	}
	conv.messages = append(conv.messages, messages...)
	conv.updated = time.Now()

	if limit := h.maxTurns * 2; len(conv.messages) > limit {
		conv.messages = append([]llm.Message(nil), conv.messages[len(conv.messages)-limit:]...)
	}
	h.evictLocked()
}

// Reset forgets one conversation, used after an error so a broken turn does not
// poison the next answer.
func (h *History) Reset(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.convs, key)
}

// Len reports how many conversations are currently remembered.
func (h *History) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.convs)
}

func (h *History) evictLocked() {
	if len(h.convs) <= maxConversations {
		return
	}
	oldestKey := ""
	var oldest time.Time
	for key, conv := range h.convs {
		if oldestKey == "" || conv.updated.Before(oldest) {
			oldestKey, oldest = key, conv.updated
		}
	}
	delete(h.convs, oldestKey)
}
