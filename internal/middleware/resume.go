package middleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/runui/oci-mirror-proxy/internal/ociapi"
	"github.com/runui/oci-mirror-proxy/internal/route"
	"github.com/runui/oci-mirror-proxy/internal/scheduler"
)

// ErrRangeIgnored means a resumed request was answered with the whole blob
// instead of the requested range. Continuing would corrupt the stream, so the
// resume is abandoned.
var ErrRangeIgnored = errors.New("upstream ignored the Range request")

// Resume makes blob downloads survive a transient mid-stream failure. When the
// body of a whole-blob response breaks, the download continues from the current
// offset through the dispatcher below this middleware. That dispatcher may pick a
// different upstream.
//
// This is safe because a blob is addressed by its digest, so every upstream must
// return identical bytes. The daemon verifies the digest at the end, so a faulty
// upstream can only cause a failed pull, never a corrupted image.
func Resume(maxResumes int) route.Middleware {
	return func(next route.Dispatcher) route.Dispatcher {
		return route.DispatcherFunc(func(ctx context.Context, req scheduler.Request) (*scheduler.Result, error) {
			resp, err := next.Dispatch(ctx, req)
			if err != nil || !resumable(req, resp) {
				return resp, err
			}
			ctx, cancel := context.WithCancel(ctx)
			resp.Body = &resumeBody{
				ctx:         ctx,
				cancel:      cancel,
				next:        next,
				req:         req,
				body:        resp.Body,
				total:       resp.ContentLength,
				source:      resp.Source,
				resumesLeft: maxResumes,
			}
			return resp, nil
		})
	}
}

// resumable reports whether a response is a whole-blob download that can be
// continued. Client range requests are passed through untouched.
func resumable(req scheduler.Request, resp *scheduler.Result) bool {
	return req.Kind == ociapi.KindBlob &&
		req.Method == http.MethodGet &&
		req.Header.Get("Range") == "" &&
		len(resp.Header.Values("Content-Encoding")) == 0 && !resp.Uncompressed &&
		resp.StatusCode == http.StatusOK && resp.ContentLength != 0
}

// resumeBody reads a blob and transparently reopens it after a failure.
type resumeBody struct {
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex       // serialize closing and replacing the stream, never held during Read or Dispatch
	next        route.Dispatcher // the layer below Resume, so reopening does not nest wrappers
	req         scheduler.Request
	body        io.ReadCloser
	total       int64
	source      scheduler.Candidate
	offset      int64 // bytes already delivered to the caller
	resumesLeft int
	pending     error // return a partial read before changing the source of subsequent bytes
}

func (b *resumeBody) Read(p []byte) (int, error) {
	if b.pending != nil {
		err := b.pending
		b.pending = nil
		if b.ctx.Err() != nil || b.reopen() != nil {
			return 0, err
		}
	}
	n, err := b.body.Read(p)
	b.offset += int64(n)
	if b.total > 0 && b.offset < b.total && errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err == nil || errors.Is(err, io.EOF) {
		return n, err
	}
	if b.resumesLeft == 0 || b.ctx.Err() != nil || (b.total > 0 && b.offset >= b.total) {
		return n, err
	}
	b.resumesLeft--
	if n > 0 {
		b.pending = err
		return n, nil
	}
	if rerr := b.reopen(); rerr != nil {
		return n, err // report the original failure, which is the root cause
	}
	return n, nil
}

func (b *resumeBody) Close() error {
	b.cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.body.Close()
}

// reopen continues the download at b.offset, possibly from a different upstream.
func (b *resumeBody) reopen() error {
	b.mu.Lock()
	if err := b.ctx.Err(); err != nil {
		b.mu.Unlock()
		return err
	}
	_ = b.body.Close()
	b.body = http.NoBody
	b.mu.Unlock()

	req := b.req
	// The original response is already committed. A resumed request must return
	// bytes even when its upstream offers a perfectly valid download redirect.
	req.AllowBlobRedirect = false
	req.Header = b.req.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", b.offset))
	req.Resume = &scheduler.ResumeRange{Offset: b.offset, Total: b.total}
	if b.source != nil {
		req.Resume.FailedSource = b.source.ID()
	}
	if req.Download != nil {
		req.Resume.FailedSource = req.Download.SourceID()
	}

	resp, err := b.next.Dispatch(b.ctx, req)
	if err != nil {
		return err
	}
	// Accept only a genuine partial response that starts exactly where we stopped.
	total, ok := req.Resume.ValidatedTotal(resp)
	if !ok {
		_ = resp.Body.Close()
		return ErrRangeIgnored
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ctx.Err(); err != nil {
		_ = resp.Body.Close()
		return err
	}
	b.body = resp.Body
	b.source = resp.Source
	b.total = total
	req.Download.Resumed(resp.Source, total)
	return nil
}
