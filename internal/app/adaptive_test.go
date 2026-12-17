package app

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runui/oci-mirror-proxy/internal/config"
)

// Exercise the real request, timer and transport path, including a valid source
// beyond the old three-attempt limit. The primary never finishes on its own.
func TestSlowBlobReachesFifthUpstream(t *testing.T) {
	data := bytes.Repeat([]byte("a non-aligned stream"), 65536)
	const prefix = 137
	var calls [5]atomic.Int32
	var sources []config.Upstream
	for i := range calls {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls[i].Add(1)
			if i > 0 && r.Header.Get("Range") != "bytes=137-" {
				t.Errorf("upstream %d got Range %q", i, r.Header.Get("Range"))
			}
			switch i {
			case 0:
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.Write(data[:prefix])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case 1:
				w.WriteHeader(http.StatusForbidden)
			case 2:
				<-r.Context().Done()
			case 3:
				w.WriteHeader(http.StatusOK)
			case 4:
				w.Header().Set("Content-Length", fmt.Sprint(len(data)-prefix))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", prefix, len(data)-1, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[prefix:])
			}
		}))
		t.Cleanup(s.Close)
		sources = append(sources, upstreamFor("", s.URL))
	}
	cfg := baseConfig(sources...)
	reg := cfg.Registries["docker.io"]
	reg.Race.Enabled = false
	reg.Adaptive.Window = 50 * time.Millisecond
	reg.Adaptive.ProbeTimeout = 150 * time.Millisecond
	cfg.Registries["docker.io"] = reg
	svc, _ := newService(t, cfg)
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(proxyFor(t, svc) + "/v2/library/test/blobs/sha256:" + strings.Repeat("b", 64))
	if err != nil {
		t.Fatalf("blob failed after %d requests to fifth upstream: %v", calls[4].Load(), err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("received %d bytes: %v", len(got), err)
	}
	for i := range calls {
		if n := calls[i].Load(); n != 1 {
			t.Errorf("upstream %d: %d requests", i, n)
		}
	}
	stats := svc.Status().Registries[0].Upstreams
	if stats[0].SwitchesOut != 1 || stats[0].DownloadedBytes != prefix || stats[3].RangeRejections != 1 || stats[4].ProbeAttempts != 1 || stats[4].SwitchesIn != 1 || stats[4].DownloadedBytes != int64(len(data)-prefix) {
		t.Fatalf("unexpected delivery statistics: %+v", stats)
	}
}

// The first response drops, the next ignores Range, and the third starts a
// valid resume but stalls. The last source must continue at the absolute offset.
func TestAdaptiveRecoversAfterResume(t *testing.T) {
	const first, second = 8192, 16384
	data := bytes.Repeat([]byte("resumed layer"), 65536)
	var sources []config.Upstream
	for i := range 4 {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if i == 0 {
				if r.Header.Get("Range") != "" {
					w.WriteHeader(404)
					return
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				w.Write(data[:first])
				return
			}
			if i == 1 {
				w.WriteHeader(200)
				return
			}
			offset := first
			if i == 3 {
				offset = second
			}
			if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-", offset) {
				t.Errorf("source %d: %q", i, got)
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(data)-offset))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data)))
			w.WriteHeader(206)
			if i == 2 {
				w.Write(data[first:second])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			w.Write(data[second:])
		}))
		t.Cleanup(s.Close)
		sources = append(sources, upstreamFor("", s.URL))
	}
	cfg := baseConfig(sources...)
	reg := cfg.Registries["docker.io"]
	reg.Race.Enabled = false
	reg.Adaptive.StallTimeout = 100 * time.Millisecond
	reg.Adaptive.MaxParallel = 2
	cfg.Registries["docker.io"] = reg
	svc, _ := newService(t, cfg)
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(proxyFor(t, svc) + "/v2/library/test/blobs/sha256:" + strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("received %d: %v", len(got), err)
	}
	stats := svc.Status().Registries[0].Upstreams
	if stats[0].DownloadedBytes != first || stats[1].RangeRejections != 1 || stats[1].Requests != 1 || stats[2].DownloadedBytes != second-first || stats[3].SwitchesIn != 1 {
		t.Fatalf("bad attribution: %+v", stats)
	}
}
