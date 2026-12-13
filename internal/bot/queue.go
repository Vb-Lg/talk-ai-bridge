package bot

import (
	"sync"
	"time"
)

// job is one message that still needs an answer.
type job struct {
	Token      string
	MessageID  string
	ActorID    string
	ActorName  string
	Text       string
	Backend    string
	RoomName   string
	ReceivedAt time.Time
}

// keyedMutex serialises work per conversation so answers inside one room keep
// their order even with several workers.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

// Lock blocks until the key is free and returns the matching unlock function.
func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*lockEntry)
	}
	entry, ok := k.locks[key]
	if !ok {
		entry = &lockEntry{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// dedupe remembers recently handled message ids. Talk retries a webhook when it
// does not get a fast answer, and a retried message must not produce a second
// reply.
type dedupe struct {
	mu      sync.Mutex
	seen    map[string]time.Time
	ttl     time.Duration
	maxSize int
}

func newDedupe(ttl time.Duration, maxSize int) *dedupe {
	return &dedupe{seen: make(map[string]time.Time), ttl: ttl, maxSize: maxSize}
}

// First reports true the first time a key is seen.
func (d *dedupe) First(key string) bool {
	if key == "" {
		return true
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if seenAt, ok := d.seen[key]; ok && now.Sub(seenAt) < d.ttl {
		return false
	}
	if len(d.seen) >= d.maxSize {
		d.pruneLocked(now)
	}
	d.seen[key] = now
	return true
}

func (d *dedupe) pruneLocked(now time.Time) {
	for key, seenAt := range d.seen {
		if now.Sub(seenAt) >= d.ttl {
			delete(d.seen, key)
		}
	}
	// Still full: drop arbitrary entries, this cache is best effort only.
	for key := range d.seen {
		if len(d.seen) < d.maxSize {
			break
		}
		delete(d.seen, key)
	}
}
