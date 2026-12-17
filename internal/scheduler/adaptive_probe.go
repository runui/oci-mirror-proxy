package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

// Only the downstream reader schedules attempts, advances offsets and updates
// history. Workers own their responses until an unbuffered handoff succeeds.
type probeHistory struct {
	rounds, attempts int
	nextRound        time.Time
	states           map[string]probeState
}

type probeState struct {
	blocked  bool
	failures int
	next     time.Time
}

type probeRound struct {
	queue   []Candidate
	limit   int
	started bool
	rate    float64
	results chan probeResult
	stop    chan struct{}
	running map[string]context.CancelFunc
}

func (r *probeRound) ready() bool { return len(r.queue) > 0 && len(r.running) < r.limit }

type probeResult struct {
	id                 string
	source             Candidate
	offset             int64
	sample             []byte
	resp               *Result
	cancel             context.CancelFunc
	rate, originalRate float64
	status             int
	attempt            int
	reason             string
	retryAt            time.Time
	elapsed            time.Duration
}

func (r probeResult) close() { r.cancel(); discard(r.resp) }

func probeAvailable(c Candidate) bool {
	p, ok := c.(interface{ ProbeAvailable() bool })
	return !ok || p.ProbeAvailable()
}

func (b *adaptiveBody) startProbe(rate float64) {
	if b.history == nil {
		b.history = &probeHistory{}
	}
	h := b.history
	now := time.Now()
	if h.rounds >= b.policy.MaxSwitches && b.policy.MaxSwitches > 0 && (b.policy.ReprobeInterval <= 0 || now.Before(h.nextRound)) {
		return
	}
	var queue []Candidate
	for _, c := range b.candidates {
		state := h.states[c.ID()]
		if c.ID() == b.current || state.blocked || now.Before(state.next) {
			continue
		}
		if !probeAvailable(c) {
			continue
		}
		queue = append(queue, c)
	}
	if len(queue) == 0 {
		return
	}
	if h.states == nil {
		h.states = make(map[string]probeState)
	}
	b.round = &probeRound{queue: queue, limit: max(b.policy.MaxParallel, 1), rate: rate, results: make(chan probeResult), stop: make(chan struct{}), running: make(map[string]context.CancelFunc)}
	b.fill()
}

// When the service is at capacity, read continues to relay the primary. The
// select in read wakes when a permit becomes available, even for a stuck read.
func (b *adaptiveBody) fill() {
	r := b.round
	for r.ready() {
		if slots := b.policy.Slots; slots != nil {
			select {
			case slots <- struct{}{}:
			default:
				return
			}
		}
		b.launch()
	}
	if len(r.running) == 0 && len(r.queue) == 0 {
		b.endRound()
		b.report("slow", r.rate)
		if logger := b.policy.Logger; logger != nil && r.started {
			logger.Debug("blob probe round exhausted", "round", b.history.rounds, "attempts", b.history.attempts, "upstream", b.current)
		}
	}
}

func (b *adaptiveBody) launch() {
	r := b.round
	c := r.queue[0]
	r.queue = r.queue[1:]
	b.mu.Lock()
	// Other downloads may have rate-limited this mirror while we waited for a slot.
	if b.closed || b.ctx.Err() != nil || !probeAvailable(c) {
		b.mu.Unlock()
		if b.policy.Slots != nil {
			<-b.policy.Slots
		}
		return
	}
	release := retainCandidate(c)
	b.mu.Unlock()
	ctx, cancel := context.WithCancel(b.ctx)
	r.running[c.ID()] = cancel
	if !r.started {
		r.started = true
		b.history.rounds++
	}
	b.history.attempts++
	b.report("probing", r.rate)
	offset, rate, attempt := b.offset, r.rate, b.history.attempts
	if logger := b.policy.Logger; logger != nil {
		logger.Debug("blob probe started", "round", b.history.rounds, "attempt", b.history.attempts, "upstream", c.ID(), "offset", offset, "bytes_per_second", int64(rate))
	}
	if p := performance(c); p != nil {
		p.Attempts.Add(1)
	}
	go func() {
		result := b.probe(ctx, cancel, c, offset, rate)
		result.attempt = attempt
		if result.reason == "" {
			// A paused downstream can stop receiving results. Limit the lifetime
			// of a sample waiting for handoff to the original probe deadline.
			timer := time.NewTimer(b.policy.ProbeTimeout - result.elapsed)
			select {
			case r.results <- result:
			case <-r.stop:
				result.reason = "cancelled"
			case <-b.ctx.Done():
				result.reason = "cancelled"
			case <-timer.C:
				result.reason = "handoff_timeout"
			}
			timer.Stop()
		}
		if result.reason != "" {
			result.close()
			result.resp, result.sample = nil, nil
		}
		release()
		if b.policy.Slots != nil {
			<-b.policy.Slots
		}
		if result.reason == "" || result.reason == "cancelled" {
			return
		}
		// Only the reason and timing are needed when the reader resumes.
		select {
		case r.results <- result:
		case <-r.stop:
		case <-b.ctx.Done():
		}
	}()
}

func (b *adaptiveBody) endRound() {
	r := b.round
	close(r.stop)
	for _, cancel := range r.running {
		cancel()
	}
	b.round = nil
	if r.started {
		b.history.nextRound = time.Now().Add(b.policy.ReprobeInterval)
	}
}

func (b *adaptiveBody) receive(result probeResult) bool {
	r := b.round
	delete(r.running, result.id)
	h := b.history
	if result.reason == "" {
		old := b.current
		if b.adopt(result) {
			delete(h.states, result.id)
			h.states[old] = probeState{next: time.Now().Add(15 * time.Second)}
			b.endRound()
			return true
		}
		result.reason = "sample_overtaken"
	} else if result.resp != nil {
		result.close()
	}
	h.reject(result)
	if logger := b.policy.Logger; logger != nil {
		attrs := []any{"round", h.rounds, "attempt", result.attempt, "upstream", result.id, "offset", result.offset, "status", result.status, "reason", result.reason, "elapsed", result.elapsed, "probe_bytes_per_second", int64(result.rate)}
		if next := h.states[result.id].next; !next.IsZero() {
			attrs = append(attrs, "retry_at", next)
		}
		logger.Debug("blob probe rejected", attrs...)
	}
	b.fill()
	return false
}

func (h *probeHistory) reject(r probeResult) {
	s := h.states[r.id]
	switch r.reason {
	case "forbidden", "not_found", "invalid_range", "range_ignored":
		s.blocked = true // scoped to this blob, never a registry-wide ban
	case "sample_overtaken", "skipped":
		s = probeState{}
	default:
		delay := 15 * time.Second << min(s.failures, 3)
		s.failures++
		s.next = time.Now().Add(delay + rand.N(delay/5))
		if r.retryAt.After(s.next) {
			s.next = r.retryAt
		}
	}
	h.states[r.id] = s
}

// RetryAfter accepts either HTTP-date or delay-seconds. Saturate large delays
// rather than letting a remote header overflow a duration.
func RetryAfter(header string, now time.Time) time.Time {
	if n, err := strconv.ParseUint(header, 10, 63); err == nil {
		return now.Add(time.Duration(min(n, uint64((1<<63-1)/time.Second))) * time.Second)
	}
	t, _ := http.ParseTime(header)
	return t
}

func (b *adaptiveBody) probe(ctx context.Context, cancel context.CancelFunc, c Candidate, offset int64, rate float64) (r probeResult) {
	r = probeResult{id: c.ID(), source: c, offset: offset, cancel: cancel, originalRate: rate}
	req := b.req
	req.AllowBlobRedirect = false
	req.Header = req.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	req.Resume = &ResumeRange{Offset: offset, Total: b.total}
	start := time.Now()
	// The deadline covers auth, redirects and sampling. Stop it before a
	// successful handoff so the new stream can outlive the sample timeout.
	timer := time.AfterFunc(b.policy.ProbeTimeout, cancel)
	defer func() {
		r.elapsed = time.Since(start)
		if !timer.Stop() || ctx.Err() != nil {
			r.reason = "timeout"
		}
		if p := performance(c); p != nil {
			switch r.reason {
			case "":
				p.Successes.Add(1)
			case "range_ignored", "invalid_range":
				p.RejectedRanges.Add(1)
			}
		}
	}()
	var err error
	r.resp, err = c.Attempt(ctx, req)
	if err != nil {
		r.reason = "request_failed"
		if errors.Is(err, ErrSkipped) {
			r.reason = "skipped"
		}
		return r
	}
	r.status = r.resp.StatusCode
	if !req.Resume.Valid(r.resp) {
		switch r.status {
		case 401:
			r.reason = "unauthorized"
		case 403:
			r.reason = "forbidden"
		case 404:
			r.reason = "not_found"
		case 429:
			r.reason = "rate_limited"
			r.retryAt = RetryAfter(r.resp.Header.Get("Retry-After"), time.Now())
		case 200:
			r.reason = "range_ignored"
		case 206, 416:
			r.reason = "invalid_range"
		default:
			r.reason = "http_error"
		}
		return r
	}
	r.sample = make([]byte, min(int64(512<<10), b.total-offset))
	if _, err = io.ReadFull(r.resp.Body, r.sample); err != nil {
		r.reason = "short_sample"
		return r
	}
	r.rate = float64(len(r.sample)) / max(time.Since(start), time.Nanosecond).Seconds()
	if r.rate <= rate*1.25 {
		r.reason = "not_faster"
	}
	return r
}
