package scheduler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runui/oci-mirror-proxy/internal/ociapi"
)

func blobSource(id string, size int, body io.ReadCloser) Candidate {
	return rangeCandidate{id, func(context.Context, Request) (*Result, error) {
		return Stream(&http.Response{StatusCode: 200, ContentLength: int64(size), Body: body}), nil
	}}
}

func rangeResponse(data string, offset int) *Result {
	return Stream(&http.Response{StatusCode: 206, ContentLength: int64(len(data) - offset), Body: io.NopCloser(strings.NewReader(data[offset:])), Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data))}}})
}

func slowPolicy() Adaptive {
	return Adaptive{Base: Sequential{}, Window: time.Minute, StallTimeout: time.Second, MinBytesPerSecond: 1024, MaxSwitches: 1, ProbeTimeout: 5 * time.Second}
}

func TestAdaptiveReprobeAfterCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const data = "complete layer"
		var attempts atomic.Int32
		limited := rangeCandidate{"limited", func(_ context.Context, req Request) (*Result, error) {
			if attempts.Add(1) == 1 {
				return Stream(&http.Response{StatusCode: 429, Body: http.NoBody, Header: http.Header{"Retry-After": {"45"}}}), nil
			}
			time.Sleep(time.Millisecond)
			return rangeResponse(data, 0), nil
		}}
		var misses atomic.Int32
		miss := rangeCandidate{"missing", func(context.Context, Request) (*Result, error) {
			misses.Add(1)
			return Stream(&http.Response{StatusCode: 404, Body: http.NoBody}), nil
		}}
		policy := slowPolicy()
		policy.ReprobeInterval = 30 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		resp, err := policy.Execute(ctx, Request{Kind: ociapi.KindBlob, Method: "GET"}, []Candidate{blobSource("stuck", len(data), &stalledBody{done: make(chan struct{})}), miss, limited})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		h := resp.Body.(*adaptiveBody).history
		if err != nil || string(got) != data || time.Since(start) < 46*time.Second || h.rounds != 2 || h.attempts != 3 || misses.Load() != 1 {
			t.Fatalf("got %q after %v, probes %+v, miss count %d, err %v", got, time.Since(start), h, misses.Load(), err)
		}
	})
}

func TestAdaptiveBackoffAndRoundLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &adaptiveBody{ctx: t.Context(), current: "slow", candidates: []Candidate{answer("temporary", 503)}, policy: slowPolicy()}
		for _, seconds := range []int{15, 30, 60, 120, 120} {
			b.trySwitch(1)
			delay := time.Until(b.history.states["temporary"].next)
			minDelay := time.Duration(seconds) * time.Second
			if delay < minDelay || delay >= minDelay+minDelay/5 {
				t.Fatalf("delay %v for %v", delay, minDelay)
			}
			time.Sleep(delay)
			b.startProbe(1)
			if b.round != nil {
				t.Fatal("regular round limit exceeded")
			}
			b.policy.MaxSwitches++
		}
		b.policy.ReprobeInterval = 5 * time.Minute
		b.trySwitch(1)
		time.Sleep(3 * time.Minute)
		b.startProbe(1)
		if b.round != nil {
			t.Fatal("reprobe interval ignored")
		}
		time.Sleep(2 * time.Minute)
		b.trySwitch(1)
		if b.history.rounds != 7 {
			t.Fatal("no probe after the interval")
		}
	})
}

func TestAdaptiveNextAttemptUsesLatestOffset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const data = "abcdef0123456789"
		pipe, w := io.Pipe()
		defer w.Close()
		first := rangeCandidate{"first", func(context.Context, Request) (*Result, error) {
			time.Sleep(time.Second)
			return Stream(&http.Response{StatusCode: 403, Body: http.NoBody}), nil
		}}
		second := rangeCandidate{"second", func(_ context.Context, req Request) (*Result, error) {
			if req.Header.Get("Range") != "bytes=6-" {
				t.Errorf("stale offset: %v", req.Header)
			}
			time.Sleep(time.Millisecond)
			return rangeResponse(data, 6), nil
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		resp, err := slowPolicy().Execute(ctx, Request{Kind: ociapi.KindBlob, Method: "GET"}, []Candidate{blobSource("initial", len(data), pipe), first, second})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		go func() { time.Sleep(1500 * time.Millisecond); io.WriteString(w, data[:6]) }()
		got, err := io.ReadAll(resp.Body)
		if string(got) != data || err != nil {
			t.Fatalf("got %q, err %v", got, err)
		}
	})
}

func TestAdaptiveSharedProbeLimitAndLoserCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := slowPolicy()
		policy.MaxParallel = 2
		policy.Slots = make(chan struct{}, 3)
		var active, started, cancelled atomic.Int32
		pending := func(id string) Candidate {
			return rangeCandidate{id, func(ctx context.Context, _ Request) (*Result, error) {
				active.Add(1)
				started.Add(1)
				defer active.Add(-1)
				<-ctx.Done()
				cancelled.Add(1)
				return nil, ctx.Err()
			}}
		}
		var bodies []io.ReadCloser
		for i := range 2 {
			initial := blobSource("slow", 100, &stalledBody{done: make(chan struct{})})
			resp, err := policy.Execute(t.Context(), Request{Kind: ociapi.KindBlob, Method: "GET"}, []Candidate{initial, pending("a"), pending("b"), pending("c")})
			if err != nil {
				t.Fatal(err)
			}
			bodies = append(bodies, resp.Body)
			go resp.Body.Read(make([]byte, 1))
			time.Sleep(1100 * time.Millisecond)
			synctest.Wait()
			if active.Load() != int32(i+2) {
				t.Fatalf("after layer %d, active probes = %d", i, active.Load())
			}
		}
		bodies[0].Close()
		synctest.Wait()
		if active.Load() != 2 || started.Load() != 4 {
			t.Fatalf("waiter did not take released permit: %d/%d", active.Load(), started.Load())
		}
		bodies[1].Close()
		synctest.Wait()
		if cancelled.Load() != 4 || len(policy.Slots) != 0 {
			t.Fatalf("cancelled %d, held %d", cancelled.Load(), len(policy.Slots))
		}
	})
}

type limitedCandidate struct {
	Candidate
	limited atomic.Bool
}

func (c *limitedCandidate) ProbeAvailable() bool { return !c.limited.Load() }

func TestAdaptiveAvailabilityChangesWhileWaitingForSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const data = "complete layer"
		alt := &limitedCandidate{Candidate: rangeCandidate{"alternate", func(context.Context, Request) (*Result, error) {
			return rangeResponse(data, 0), nil
		}}}
		policy := slowPolicy()
		policy.Slots = make(chan struct{}, 1)
		policy.Slots <- struct{}{}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		initial := blobSource("stuck", len(data), &stalledBody{done: make(chan struct{})})
		resp, err := policy.Execute(ctx, Request{Kind: ociapi.KindBlob, Method: "GET"}, []Candidate{initial, alt})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		done := make(chan string, 1)
		go func() {
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Error(err)
			}
			done <- string(got)
		}()
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		b := resp.Body.(*adaptiveBody)
		if b.round == nil || b.history.rounds != 0 {
			t.Fatal("a queued attempt consumed the only round")
		}
		alt.limited.Store(true)
		<-policy.Slots
		synctest.Wait()
		if b.round != nil || b.history.attempts != 0 || len(policy.Slots) != 0 {
			t.Fatal("unavailable candidate held a slot or consumed an attempt")
		}
		alt.limited.Store(false)
		if got := <-done; got != data || b.history.rounds != 1 {
			t.Fatalf("got %q after %d rounds", got, b.history.rounds)
		}
	})
}

func TestAdaptivePausedReaderReleasesSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		altBody := &trackingBody{Reader: strings.NewReader("complete")}
		alt := rangeCandidate{"fast", func(context.Context, Request) (*Result, error) {
			resp := rangeResponse("complete", 0)
			resp.Body = altBody
			return resp, nil
		}}
		policy := slowPolicy()
		policy.Slots = make(chan struct{}, 1)
		b := &adaptiveBody{ctx: ctx, cancel: cancel, policy: policy, current: "old", body: http.NoBody, total: 8, candidates: []Candidate{alt}}
		defer b.Close()
		b.startProbe(0)
		synctest.Wait()
		if len(policy.Slots) != 1 || altBody.closed.Load() {
			t.Fatal("probe was discarded before deadline")
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if len(policy.Slots) > 0 || !altBody.closed.Load() {
			t.Fatal("paused client pinned a service slot or upstream connection")
		}
		if b.receive(<-b.round.results) || b.round != nil {
			t.Fatal("adopted stale sample or left a round pending")
		}
	})
}

func TestAdaptiveHealthyStreamWithDownstreamPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		alt := rangeCandidate{"unused", func(context.Context, Request) (*Result, error) { calls.Add(1); return nil, ErrSkipped }}
		resp, err := slowPolicy().Execute(t.Context(), Request{Kind: ociapi.KindBlob, Method: "GET"}, []Candidate{blobSource("fast", 5, io.NopCloser(strings.NewReader("bytes"))), alt})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		for range 5 {
			if n, err := resp.Body.Read(make([]byte, 1)); n != 1 || err != nil {
				t.Fatalf("read %d: %v", n, err)
			}
			time.Sleep(2 * time.Minute)
		}
		if calls.Load() != 0 {
			t.Fatal("downstream pause caused a probe")
		}
	})
}
