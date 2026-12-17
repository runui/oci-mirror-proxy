package scheduler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/runui/oci-mirror-proxy/internal/ociapi"
)

type ratedCandidate struct {
	Candidate
	stats Performance
}

func (c *ratedCandidate) Performance() *Performance { return &c.stats }

func TestDownloadRankingIsFreshStableAndOptIn(t *testing.T) {
	first := &ratedCandidate{Candidate: answer("first", 200)}
	fast := &ratedCandidate{Candidate: answer("fast", 200)}
	stale := &ratedCandidate{Candidate: answer("stale", 200)}
	now := time.Now()
	fast.stats.sample(2000, now)
	fast.stats.sample(6000, now)
	if last, avg, _ := fast.stats.Rates(); last != 6000 || avg != 3000 {
		t.Fatalf("rates = %d %d", last, avg)
	}
	first.stats.sample(10, now)
	stale.stats.sample(9000, now.Add(-11*time.Minute))
	sources := []Candidate{first, stale, answer("unknown", 200), fast}
	policy := slowPolicy()
	for _, tc := range []struct {
		method         string
		kind           ociapi.Kind
		ranged, prefer bool
		want           string
	}{
		{"GET", ociapi.KindBlob, false, true, "fast"},
		{"GET", ociapi.KindBlob, false, false, "first"},
		{"GET", ociapi.KindManifest, false, true, "first"},
		{"HEAD", ociapi.KindBlob, false, true, "first"},
		{"GET", ociapi.KindBlob, true, true, "first"},
	} {
		policy.PreferFastUpstreams = tc.prefer
		req := Request{Method: tc.method, Kind: tc.kind, Header: make(http.Header)}
		if tc.ranged {
			req.Header.Set("Range", "bytes=1-")
		}
		resp, err := policy.Execute(t.Context(), req, sources)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Source.ID() != tc.want {
			t.Fatalf("%+v selected %s", tc, resp.Source.ID())
		}
	}
	got := OrderCandidates(sources, "fast", 1024)
	if got[0] != stale || got[1].ID() != "unknown" || got[2] != first || got[3] != fast || sources[0] != first {
		t.Fatal("wrong fallback order or mutated configured order")
	}
}

func TestResumeAfterChunkedResponseRejectsEmptyRange(t *testing.T) {
	r := ResumeRange{Offset: 5, Total: -1}
	resp := rangeResponse("0123456789", 5)
	resp.ContentLength = 0
	resp.Header.Set("Content-Length", "0")
	if r.Valid(resp) {
		t.Fatal("accepted an empty response for a nonempty range")
	}
}

func TestResumeSelectionRejectsInvalidResponses(t *testing.T) {
	for name, base := range map[string]Strategy{"sequential": Sequential{}, "hedged": Hedged{Delay: time.Hour, MaxParallel: 2}} {
		t.Run(name, func(t *testing.T) {
			var sources []Candidate
			var rejected []*trackingBody
			for _, bad := range []string{"ignored", "wrong start", "wrong end", "wrong total", "missing length", "bad length", "duplicate range", "encoded", "decompressed"} {
				body := &trackingBody{Reader: strings.NewReader("bad")}
				rejected = append(rejected, body)
				sources = append(sources, rangeCandidate{bad, func(context.Context, Request) (*Result, error) {
					resp := rangeResponse("0123456789", 5)
					resp.Body = body
					switch bad {
					case "ignored":
						resp.StatusCode = 200
					case "wrong start":
						resp.Header.Set("Content-Range", "bytes 4-9/10")
					case "wrong end":
						resp.Header.Set("Content-Range", "bytes 5-8/10")
					case "wrong total":
						resp.Header.Set("Content-Range", "bytes 5-9/11")
					case "missing length":
						resp.ContentLength = -1
					case "bad length":
						resp.ContentLength = 6
					case "duplicate range":
						resp.Header.Add("Content-Range", "bytes 5-9/10")
					case "encoded":
						resp.Header.Set("Content-Encoding", "gzip")
					case "decompressed":
						resp.Uncompressed = true
					}
					return resp, nil
				}})
			}
			sources = append(sources, rangeCandidate{"good", func(context.Context, Request) (*Result, error) { return rangeResponse("0123456789", 5), nil }})
			req := Request{Method: "GET", Kind: ociapi.KindBlob, Header: http.Header{"Range": {"bytes=5-"}}, Resume: &ResumeRange{Offset: 5, Total: 10}}
			policy := slowPolicy()
			policy.Base = base
			resp, err := policy.Execute(t.Context(), req, sources)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, ok := resp.Body.(*adaptiveBody)
			if !ok || b.offset != 5 || b.total != 10 {
				t.Fatal("resumed bytes escaped adaptive monitoring")
			}
			got, err := io.ReadAll(b)
			if err != nil || string(got) != "56789" {
				t.Fatalf("got %q: %v", got, err)
			}
			for i, r := range rejected {
				if !r.closed.Load() {
					t.Errorf("%s body leaked", sources[i].ID())
				}
			}
		})
	}
}
