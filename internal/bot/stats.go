package bot

import (
	"encoding/json"
	"sync/atomic"
	"time"
)

// Stats counts what the bridge did. Cheap atomics only, exported as JSON at
// /stats so a sidecar can scrape it without a Prometheus dependency.
type Stats struct {
	started time.Time

	Webhooks   atomic.Int64
	Rejected   atomic.Int64
	Ignored    atomic.Int64
	Queued     atomic.Int64
	Answers    atomic.Int64
	Chunks     atomic.Int64
	Failures   atomic.Int64
	LLMErrors  atomic.Int64
	PostErrors atomic.Int64

	PromptTokens     atomic.Int64
	CompletionTokens atomic.Int64

	latencyNanos atomic.Int64
	latencyCount atomic.Int64
}

func newStats() *Stats { return &Stats{started: time.Now()} }

func (s *Stats) observeLatency(d time.Duration) {
	s.latencyNanos.Add(int64(d))
	s.latencyCount.Add(1)
}

func (s *Stats) avgLatency() time.Duration {
	n := s.latencyCount.Load()
	if n == 0 {
		return 0
	}
	return time.Duration(s.latencyNanos.Load() / n)
}

// Snapshot is the JSON shape served at /stats.
type Snapshot struct {
	UptimeSeconds    float64 `json:"uptime_seconds"`
	Webhooks         int64   `json:"webhooks"`
	Rejected         int64   `json:"rejected"`
	Ignored          int64   `json:"ignored"`
	Queued           int64   `json:"queued"`
	Answers          int64   `json:"answers"`
	Chunks           int64   `json:"chunks"`
	Failures         int64   `json:"failures"`
	LLMErrors        int64   `json:"llm_errors"`
	PostErrors       int64   `json:"post_errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	AvgLatencyMS     float64 `json:"avg_latency_ms"`
}

func (s *Stats) snapshot() Snapshot {
	return Snapshot{
		UptimeSeconds:    time.Since(s.started).Seconds(),
		Webhooks:         s.Webhooks.Load(),
		Rejected:         s.Rejected.Load(),
		Ignored:          s.Ignored.Load(),
		Queued:           s.Queued.Load(),
		Answers:          s.Answers.Load(),
		Chunks:           s.Chunks.Load(),
		Failures:         s.Failures.Load(),
		LLMErrors:        s.LLMErrors.Load(),
		PostErrors:       s.PostErrors.Load(),
		PromptTokens:     s.PromptTokens.Load(),
		CompletionTokens: s.CompletionTokens.Load(),
		AvgLatencyMS:     float64(s.avgLatency().Microseconds()) / 1000,
	}
}

func (s *Stats) WriteJSON(w interface{ Write([]byte) (int, error) }) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(s.snapshot())
}
