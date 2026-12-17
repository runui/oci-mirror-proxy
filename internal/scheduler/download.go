package scheduler

import (
	"cmp"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Performance lives with an endpoint across configuration reloads. Only reads
// delivered to a client contribute to the rate used for future selection.
type Performance struct {
	Active, Bytes, Slow, Attempts, Successes, RejectedRanges, In, Out atomic.Int64
	mu                                                                sync.Mutex
	last, average                                                     int64
	at                                                                time.Time
}

func performance(c Candidate) *Performance {
	if p, ok := c.(interface{ Performance() *Performance }); ok {
		return p.Performance()
	}
	return nil
}

func (p *Performance) sample(rate int64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at.IsZero() || now.Sub(p.at) >= 10*time.Minute {
		p.average = rate
	} else {
		p.average += (rate - p.average) / 4
	}
	p.last, p.at = rate, now
}

func (p *Performance) Rates() (last, average int64, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last, p.average, p.at
}

// OrderCandidates ranks a snapshot once. Concurrent samples must not change
// the ordering relation during the sort. Unmeasured sources keep their order.
func OrderCandidates(cands []Candidate, failed string, threshold int64) []Candidate {
	if len(cands) < 2 || (threshold <= 0 && failed == "") {
		return cands
	}
	now := time.Now()
	scores := make(map[string]int64, len(cands))
	for _, c := range cands {
		if c.ID() == failed && failed != "" {
			scores[c.ID()] = -2
		} else if p := performance(c); p != nil && threshold > 0 {
			_, rate, at := p.Rates()
			if now.Sub(at) < 10*time.Minute {
				if rate < threshold {
					rate = -1
				}
				scores[c.ID()] = rate
			}
		}
	}
	out := slices.Clone(cands)
	slices.SortStableFunc(out, func(a, b Candidate) int { return cmp.Compare(scores[b.ID()], scores[a.ID()]) })
	return out
}

type DownloadInfo struct {
	ID          uint64  `json:"request_id"`
	Registry    string  `json:"registry"`
	Repository  string  `json:"repository"`
	Digest      string  `json:"digest"`
	Upstream    string  `json:"upstream"`
	Total       int64   `json:"total_bytes"`
	Transferred int64   `json:"transferred_bytes"`
	Rate        int64   `json:"bytes_per_second"`
	Elapsed     float64 `json:"elapsed_seconds"`
	Rounds      int     `json:"probe_rounds"`
	Attempts    int     `json:"probe_attempts"`
	Switches    int     `json:"switches"`
	State       string  `json:"state"`
}

// Downloads tracks only relayed whole-blob requests. A single entry spans all
// resumes of that request and is removed when the outermost body closes.
type Downloads struct {
	mu     sync.Mutex
	active map[uint64]*Download
}

type Download struct {
	mu       sync.Mutex
	info     DownloadInfo
	source   Candidate
	start    time.Time
	selected time.Time
	active   time.Duration
	bytes    int64
	closed   bool
	// The reader alone owns scheduling state, including across a resume.
	probes probeHistory
}

func NewDownload(id uint64, req Request) *Download {
	_, digest, _ := strings.Cut(req.Path, "/blobs/")
	digest, _, _ = strings.Cut(digest, "?")
	return &Download{start: time.Now(), info: DownloadInfo{ID: id, Registry: req.Registry, Repository: req.Repo, Digest: digest}}
}

func (ds *Downloads) Track(d *Download, resp *Result) {
	d.selectSource(resp.Source, resp.ContentLength, false)
	ds.mu.Lock()
	if ds.active == nil {
		ds.active = make(map[uint64]*Download)
	}
	ds.active[d.info.ID] = d
	ds.mu.Unlock()
	resp.Body = &measuredBody{body: resp.Body, d: d, owner: ds}
}

func (ds *Downloads) Snapshot() []DownloadInfo {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	out := make([]DownloadInfo, 0, len(ds.active))
	for _, id := range slices.Sorted(maps.Keys(ds.active)) {
		d := ds.active[id]
		d.mu.Lock()
		info := d.info
		info.Elapsed = time.Since(d.start).Seconds()
		d.mu.Unlock()
		out = append(out, info)
	}
	return out
}

func (d *Download) SourceID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.source == nil {
		return ""
	}
	return d.source.ID()
}

// ResumeCandidates excludes sources that cannot serve this particular layer.
// A dropped connection can still be reopened on the same source as a last resort.
func (d *Download) ResumeCandidates(cands []Candidate, failed string) []Candidate {
	if d != nil && len(d.probes.states) > 0 {
		cands = slices.DeleteFunc(slices.Clone(cands), func(c Candidate) bool { return d.probes.states[c.ID()].blocked })
	}
	return OrderCandidates(cands, failed, 0)
}

func (d *Download) Resumed(c Candidate, total int64) { d.selectSource(c, total, false) }

func (d *Download) selectSource(c Candidate, total int64, switched bool) {
	if d == nil || c == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if p := performance(d.source); p != nil {
		p.Active.Add(-1)
		if switched {
			p.Out.Add(1)
		}
	}
	if p := performance(c); p != nil {
		p.Active.Add(1)
		if switched {
			p.In.Add(1)
		}
	}
	if switched {
		d.info.Switches++
	}
	d.source, d.info.Upstream, d.info.Total = c, c.ID(), total
	if u, ok := c.(interface{ URL() string }); ok {
		d.info.Upstream = u.URL()
	}
	d.info.State = "downloading"
	d.selected = time.Now()
	d.active, d.bytes, d.info.Rate = 0, 0, 0
}

func (d *Download) progress(state string, rate int64, rounds, attempts int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info.State, d.info.Rate = state, rate
	d.info.Rounds, d.info.Attempts = rounds, attempts
}

type measuredBody struct {
	body  io.ReadCloser
	d     *Download
	owner *Downloads
}

func (b *measuredBody) Read(buf []byte) (int, error) {
	start := time.Now()
	n, err := b.body.Read(buf)
	now := time.Now()
	d := b.d
	d.mu.Lock()
	defer d.mu.Unlock()
	d.info.Transferred += int64(n)
	if d.selected.After(start) {
		start = d.selected
	}
	d.bytes += int64(n)
	d.active += now.Sub(start)
	p := performance(d.source)
	if p != nil {
		p.Bytes.Add(int64(n))
	}
	if d.active >= time.Second || (d.info.Transferred == d.info.Total && d.active >= 100*time.Millisecond && d.bytes >= 128<<10) {
		d.info.Rate = int64(float64(d.bytes) / d.active.Seconds())
		if p != nil {
			p.sample(d.info.Rate, now)
		}
		d.active, d.bytes = 0, 0
	}
	return n, err
}

func (b *measuredBody) Close() error {
	b.owner.mu.Lock()
	delete(b.owner.active, b.d.info.ID)
	b.owner.mu.Unlock()
	b.d.mu.Lock()
	if !b.d.closed {
		b.d.closed = true
		if p := performance(b.d.source); p != nil {
			p.Active.Add(-1)
		}
	}
	b.d.mu.Unlock()
	return b.body.Close()
}
