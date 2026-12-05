package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// source produces an append-only draft for the committed source document.
type source interface {
	// Complete returns a non-empty suffix that may be appended to doc, or
	// ok=false when no candidate can be expressed as a pure append.
	Complete(ctx context.Context, doc string) (suffix string, ok bool, err error)
	Close()
}

type svcConfig struct {
	trigger     triggerMode
	maxBytes    int64
	maxSuffix   int
	logRequests bool
}

type service struct {
	cfg   svcConfig
	src   source
	log   *log.Logger
	stats stats

	// mu serializes draft generation: the LSP document overlay and the
	// last-draft cache are both single-document state.
	mu    sync.Mutex
	cache draftCache
}

func newService(cfg svcConfig, src source, logger *log.Logger) *service {
	return &service{cfg: cfg, src: src, log: logger}
}

func (s *service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/draft", s.handleDraft)
	mux.HandleFunc("/stats", s.handleStats)
	mux.HandleFunc("/healthz", s.handleHealth)
	return mux
}

type draftOutcome struct {
	accepted   bool
	source     string // "lsp" or "cache"
	reason     string
	err        error
	lspLatency time.Duration
}

func (s *service) handleDraft(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.stats.requests.Add(1)
	defer func() { s.stats.record(time.Since(start)) }()

	if r.Method != http.MethodPost {
		s.stats.rejected.Add(1)
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "text/plain" {
			s.stats.rejected.Add(1)
			http.Error(w, "content type must be text/plain", http.StatusUnsupportedMediaType)
			return
		}
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.maxBytes))
	if err != nil {
		s.stats.rejected.Add(1)
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "cannot read request body", http.StatusBadRequest)
		}
		return
	}
	if !utf8.Valid(body) {
		s.stats.rejected.Add(1)
		http.Error(w, "request body must be valid UTF-8", http.StatusBadRequest)
		return
	}

	suffix, out := s.draft(r.Context(), string(body))
	total := time.Since(start)

	if out.accepted {
		s.stats.accepted.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Draft-Source", out.source)
		w.Header().Set("X-Draft-Latency-Ms", fmt.Sprintf("%.3f", float64(total)/float64(time.Millisecond)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, suffix)
	} else {
		s.stats.abstained.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}

	if s.cfg.logRequests {
		s.logDraft(len(body), detectTrigger(string(body)), out, len(suffix), total)
	}
}

// logDraft emits one stable key=value line per request. It never contains the
// source text, and latencies are integer microseconds so the log can be parsed
// mechanically.
func (s *service) logDraft(bodyBytes int, trigger triggerContext, out draftOutcome, suffixLen int, total time.Duration) {
	cache := 0
	if out.source == "cache" {
		cache = 1
	}
	if out.accepted {
		s.log.Printf("draft bytes=%d trigger=%s outcome=accept source=%s cache=%d suffix_bytes=%d lsp_us=%d total_us=%d",
			bodyBytes, trigger, out.source, cache, suffixLen, out.lspLatency.Microseconds(), total.Microseconds())
		return
	}
	if out.err != nil {
		s.log.Printf("draft bytes=%d trigger=%s outcome=abstain reason=%s cache=%d lsp_us=%d total_us=%d err=%q",
			bodyBytes, trigger, out.reason, cache, out.lspLatency.Microseconds(), total.Microseconds(), out.err.Error())
		return
	}
	s.log.Printf("draft bytes=%d trigger=%s outcome=abstain reason=%s cache=%d lsp_us=%d total_us=%d",
		bodyBytes, trigger, out.reason, cache, out.lspLatency.Microseconds(), total.Microseconds())
}

// draft returns either a suffix to append or an abstention. Cached drafts are
// reused only when the new document extends the cached document by an exact
// prefix of the cached suffix, so a stale draft can never rewrite committed
// text.
func (s *service) draft(ctx context.Context, doc string) (string, draftOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if suffix, ok := s.cache.lookup(doc); ok {
		s.stats.cacheHits.Add(1)
		return suffix, draftOutcome{accepted: true, source: "cache"}
	}

	if !s.cfg.trigger.accepts(doc) {
		s.cache.reset()
		return "", draftOutcome{reason: "no-trigger"}
	}

	start := time.Now()
	suffix, ok, err := s.src.Complete(ctx, doc)
	latency := time.Since(start)
	s.stats.lspCalls.Add(1)
	s.stats.lspNanos.Add(latency.Nanoseconds())

	if err != nil {
		s.stats.lspErrors.Add(1)
		s.cache.reset()
		reason := "lsp-error"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "lsp-timeout"
		}
		return "", draftOutcome{reason: reason, err: err, lspLatency: latency}
	}
	if !ok || suffix == "" {
		s.cache.reset()
		return "", draftOutcome{reason: "no-candidate", lspLatency: latency}
	}

	if s.cfg.maxSuffix > 0 && len(suffix) > s.cfg.maxSuffix {
		suffix = truncateUTF8(suffix, s.cfg.maxSuffix)
		s.stats.truncated.Add(1)
	}
	if suffix == "" {
		s.cache.reset()
		return "", draftOutcome{reason: "no-candidate", lspLatency: latency}
	}

	s.cache.store(doc, suffix)
	return suffix, draftOutcome{accepted: true, source: "lsp", lspLatency: latency}
}

// draftCache remembers the last accepted suffix. The invariant is
// doc + suffix, which lets a later request reuse the remainder when the caller
// has appended exactly a prefix of the draft.
type draftCache struct {
	valid  bool
	doc    string
	suffix string
}

func (c *draftCache) store(doc, suffix string) {
	c.valid = suffix != ""
	c.doc = doc
	c.suffix = suffix
}

func (c *draftCache) reset() {
	c.valid = false
	c.doc = ""
	c.suffix = ""
}

func (c *draftCache) lookup(doc string) (string, bool) {
	if !c.valid || c.suffix == "" {
		return "", false
	}
	if doc == c.doc {
		return c.suffix, true
	}
	if len(doc) <= len(c.doc) || !strings.HasPrefix(doc, c.doc) {
		return "", false
	}
	consumed := doc[len(c.doc):]
	if len(consumed) >= len(c.suffix) || !strings.HasPrefix(c.suffix, consumed) {
		return "", false
	}
	remaining := c.suffix[len(consumed):]
	// Advance the cached draft rather than keeping the older, longer suffix.
	c.doc, c.suffix = doc, remaining
	return remaining, true
}

type stats struct {
	requests   atomic.Uint64
	accepted   atomic.Uint64
	abstained  atomic.Uint64
	rejected   atomic.Uint64
	cacheHits  atomic.Uint64
	lspCalls   atomic.Uint64
	lspErrors  atomic.Uint64
	truncated  atomic.Uint64
	lspNanos   atomic.Int64
	totalNanos atomic.Int64
	lastNanos  atomic.Int64
	count      atomic.Uint64
}

func (s *stats) record(d time.Duration) {
	n := d.Nanoseconds()
	s.totalNanos.Add(n)
	s.lastNanos.Store(n)
	s.count.Add(1)
}

type statsSnapshot struct {
	Requests      uint64  `json:"requests"`
	Accepted      uint64  `json:"accepted"`
	Abstained     uint64  `json:"abstained"`
	Rejected      uint64  `json:"rejected"`
	CacheHits     uint64  `json:"cache_hits"`
	LSPCalls      uint64  `json:"lsp_calls"`
	LSPErrors     uint64  `json:"lsp_errors"`
	Truncated     uint64  `json:"truncated"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
	LSPTotalMS    float64 `json:"lsp_total_ms"`
	LSPAvgMS      float64 `json:"lsp_avg_ms"`
	LastLatencyMS float64 `json:"last_latency_ms"`
	AvgLatencyMS  float64 `json:"avg_latency_ms"`
}

func (s *service) snapshot() statsSnapshot {
	n := s.stats.count.Load()
	avg := 0.0
	if n > 0 {
		avg = float64(s.stats.totalNanos.Load()) / float64(n) / float64(time.Millisecond)
	}
	calls := s.stats.lspCalls.Load()
	lspAvg := 0.0
	if calls > 0 {
		lspAvg = float64(s.stats.lspNanos.Load()) / float64(calls) / float64(time.Millisecond)
	}
	requests := s.stats.requests.Load()
	cacheHits := s.stats.cacheHits.Load()
	cacheHitRate := 0.0
	if requests > 0 {
		cacheHitRate = float64(cacheHits) / float64(requests)
	}
	return statsSnapshot{
		Requests:      requests,
		Accepted:      s.stats.accepted.Load(),
		Abstained:     s.stats.abstained.Load(),
		Rejected:      s.stats.rejected.Load(),
		CacheHits:     cacheHits,
		LSPCalls:      calls,
		LSPErrors:     s.stats.lspErrors.Load(),
		Truncated:     s.stats.truncated.Load(),
		CacheHitRate:  cacheHitRate,
		LSPTotalMS:    float64(s.stats.lspNanos.Load()) / float64(time.Millisecond),
		LSPAvgMS:      lspAvg,
		LastLatencyMS: float64(s.stats.lastNanos.Load()) / float64(time.Millisecond),
		AvgLatencyMS:  avg,
	}
}

func (s *service) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(s.snapshot())
}

func (s *service) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}
