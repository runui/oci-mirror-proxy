package scheduler

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/runui/oci-mirror-proxy/internal/ociapi"
)

// Adaptive owns whole blob transfers and their internal resumes. Client ranges
// and metadata follow the base strategy without any sampling or reordering.
type Adaptive struct {
	Base                Strategy
	Window              time.Duration
	MinBytesPerSecond   int64
	ProbeTimeout        time.Duration
	MaxSwitches         int // regular probe rounds per download, retained for compatibility
	MaxParallel         int
	ReprobeInterval     time.Duration
	StallTimeout        time.Duration
	PreferFastUpstreams bool
	Slots               chan struct{} // shared by every registry and generation of a service
	Logger              *slog.Logger
}

func (a Adaptive) Execute(ctx context.Context, req Request, cands []Candidate) (*Result, error) {
	if req.Kind != ociapi.KindBlob || req.Method != http.MethodGet || (req.Header.Get("Range") != "" && req.Resume == nil) || len(cands) < 2 {
		return a.Base.Execute(ctx, req, cands)
	}
	if a.PreferFastUpstreams {
		var failed string
		if req.Resume != nil {
			failed = req.Resume.FailedSource
		}
		cands = OrderCandidates(cands, failed, a.MinBytesPerSecond)
	}
	req.AllowBlobRedirect = false
	DebugDelivery(ctx, "relay", "adaptive_ownership")
	resp, err := a.Base.Execute(ctx, req, cands)
	if err != nil || resp.Source == nil || resp.RedirectLocation() != "" || resp.Uncompressed || len(resp.Header.Values("Content-Encoding")) != 0 {
		return resp, err
	}
	offset, total := int64(0), resp.ContentLength
	if req.Resume != nil {
		var ok bool
		total, ok = req.Resume.ValidatedTotal(resp)
		if !ok || total <= 0 {
			return resp, nil
		}
		offset = req.Resume.Offset
	} else if resp.StatusCode != http.StatusOK || total <= 0 {
		return resp, nil
	}
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		a.Logger = logger
	}
	streamCtx, cancel := context.WithCancel(ctx)
	b := &adaptiveBody{ctx: streamCtx, cancel: cancel, req: req, candidates: cands, policy: a, body: resp.Body, total: total, offset: offset, current: resp.Source.ID(), source: resp.Source}
	if req.Download != nil {
		b.history = &req.Download.probes
	}
	resp.Body = b
	return resp, nil
}

type adaptiveBody struct {
	ctx                        context.Context
	cancel                     context.CancelFunc
	req                        Request
	candidates                 []Candidate
	policy                     Adaptive
	body                       io.ReadCloser
	total, offset, windowBytes int64
	active                     time.Duration // only time spent waiting in Read counts towards a window
	current                    string
	source                     Candidate
	history                    *probeHistory
	round                      *probeRound
	slowSince, lastWarning     time.Time
	mu                         sync.Mutex // protects the borrowed buffer and launch against Close
	closed                     bool
	pump                       *bodyPump
	timer                      *time.Timer
}

type readResult struct {
	n   int
	err error
}

// The pump borrows the caller's buffer only on demand. Close and adoption must
// join done before allowing another stream or the caller to reuse that buffer.
type bodyPump struct {
	requests chan []byte
	results  chan readResult
	done     chan struct{}
}

func newBodyPump(body io.Reader) *bodyPump {
	// One outstanding read at most. Its result must fit even when the reader
	// has chosen a replacement and is waiting for this pump to exit.
	p := &bodyPump{make(chan []byte), make(chan readResult, 1), make(chan struct{})}
	go func() {
		defer close(p.done)
		for buf := range p.requests {
			n, err := body.Read(buf)
			p.results <- readResult{n, err}
		}
	}()
	return p
}

func (b *adaptiveBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		n, err, switched := b.read(p)
		if !switched {
			return n, err
		}
	}
}

func (b *adaptiveBody) read(p []byte) (int, error, bool) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe, false
	}
	if b.pump == nil {
		b.pump = newBodyPump(b.body)
	}
	if b.timer == nil {
		delay := b.policy.Window
		if b.policy.StallTimeout > 0 {
			delay = min(delay, b.policy.StallTimeout)
		}
		b.timer = time.NewTimer(delay)
	}
	pump, timer := b.pump, b.timer
	// The previous read completed before this call. Sending under mu keeps
	// Close from closing requests between admission and the handoff.
	pump.requests <- p
	b.mu.Unlock()
	start := time.Now()
	segment := start
	for {
		var results <-chan probeResult
		var slot chan struct{}
		if r := b.round; r != nil {
			results = r.results
			if r.ready() {
				slot = b.policy.Slots
			}
		}
		select {
		case r := <-pump.results:
			b.active += time.Since(segment)
			b.offset += int64(r.n)
			b.windowBytes += int64(r.n)
			return r.n, r.err, false
		case <-timer.C:
			now := time.Now()
			elapsed := b.active + now.Sub(segment)
			stall := b.policy.StallTimeout
			stalled := stall > 0 && now.Sub(start) >= stall
			if elapsed >= b.policy.Window || stalled {
				rate := float64(b.windowBytes) / elapsed.Seconds()
				if stalled {
					rate = 0
				}
				b.observe(now, rate, stalled)
				b.active, b.windowBytes, segment, elapsed = 0, 0, now, 0
			}
			delay := b.policy.Window - elapsed
			if stall > 0 && !stalled {
				delay = min(delay, stall-now.Sub(start))
			}
			if stalled {
				delay = min(delay, stall)
			}
			timer.Reset(delay)
		case slot <- struct{}{}:
			b.launch()
			b.fill()
		case result := <-results:
			// The primary can recover while another source is sampling.
			// Compare against the latest measured window and partial window.
			if result.reason == "" {
				current := b.round.rate
				if b.windowBytes > 0 {
					current = max(current, float64(b.windowBytes)/(b.active+time.Since(segment)).Seconds())
				}
				result.originalRate = current
				if result.rate <= 1.25*current {
					result.reason = "not_faster"
				}
			}
			if b.receive(result) {
				b.active, b.windowBytes = 0, 0
				return 0, nil, true
			}
		case <-b.ctx.Done():
			_ = b.Close()
			return 0, b.ctx.Err(), false
		}
	}
}

func (b *adaptiveBody) observe(now time.Time, rate float64, stalled bool) {
	if b.offset >= b.total {
		return
	}
	if rate >= float64(b.policy.MinBytesPerSecond) {
		b.slowSince = time.Time{}
		if b.round != nil {
			b.endRound()
		}
		b.report("downloading", rate)
		return
	}
	if b.slowSince.IsZero() {
		b.slowSince = now
	}
	if p := performance(b.source); p != nil {
		p.Slow.Add(1)
		if stalled || b.windowBytes == 0 {
			p.sample(0, now)
		}
	}
	if logger := b.policy.Logger; logger != nil {
		logger.Debug("slow blob detected", "upstream", b.current, "offset", b.offset, "bytes_per_second", int64(rate), "stalled", stalled)
		if now.Sub(b.slowSince) >= 2*time.Minute && now.Sub(b.lastWarning) >= 2*time.Minute {
			logger.Warn("blob download remains slow", "upstream", b.current, "bytes_per_second", int64(rate), "duration", now.Sub(b.slowSince))
			b.lastWarning = now
		}
	}
	if b.round == nil {
		b.startProbe(rate)
	}
	if b.round != nil {
		b.round.rate = rate
		b.report("probing", rate)
	} else if stalled {
		b.report("stalled", rate)
	} else {
		b.report("slow", rate)
	}
}

func (b *adaptiveBody) report(state string, rate float64) {
	if b.history != nil {
		b.req.Download.progress(state, int64(rate), b.history.rounds, b.history.attempts)
	}
}

func (b *adaptiveBody) stopStream() error {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if b.pump != nil {
		close(b.pump.requests)
	}
	err := b.body.Close()
	if b.pump != nil {
		<-b.pump.done
		b.pump = nil
	}
	return err
}

func (b *adaptiveBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	if b.cancel != nil {
		b.cancel()
	}
	return b.stopStream()
}

func (b *adaptiveBody) adopt(r probeResult) bool {
	if r.resp == nil {
		return false
	}
	skipped := b.offset - r.offset
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || skipped < 0 || skipped >= int64(len(r.sample)) {
		r.close()
		return false
	}
	_ = b.stopStream()
	b.body = &sampleBody{Reader: io.MultiReader(bytes.NewReader(r.sample[skipped:]), r.resp.Body), closer: r.resp.Body, cancel: r.cancel}
	if b.policy.Logger != nil {
		b.policy.Logger.Info("slow blob upstream switched", "from", b.current, "to", r.id, "offset", b.offset, "probe_offset", r.offset, "bytes_per_second", int64(r.originalRate), "probe_bytes_per_second", int64(r.rate))
	}
	b.req.Download.selectSource(r.source, b.total, true)
	b.current, b.source = r.id, r.source
	b.slowSince = time.Time{}
	return true
}

type sampleBody struct {
	io.Reader
	closer io.Closer
	cancel context.CancelFunc
}

func (b *sampleBody) Close() error { b.cancel(); return b.closer.Close() }
