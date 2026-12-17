package scheduler

import (
	"net/http"
	"strconv"
	"strings"
)

// ResumeRange constrains selection before a sequential or hedged attempt wins.
// A client-originated Range never carries this constraint.
type ResumeRange struct {
	Offset, Total int64
	FailedSource  string
}

func (r ResumeRange) Valid(resp *Result) bool {
	_, ok := r.ValidatedTotal(resp)
	return ok
}

// ValidatedTotal checks an open-ended range and returns the full blob size.
// A chunked initial response may only reveal its size on a later resume.
// The size remains -1 if neither response provides a total.
func (r ResumeRange) ValidatedTotal(resp *Result) (int64, bool) {
	if resp == nil || resp.Response == nil || resp.StatusCode != http.StatusPartialContent || resp.Uncompressed || r.Offset < 0 {
		return 0, false
	}
	if resp.ContentLength == 0 || len(resp.Header.Values("Content-Encoding")) != 0 || len(resp.Header.Values("Content-Range")) != 1 {
		return 0, false
	}
	if lengths := resp.Header.Values("Content-Length"); len(lengths) > 0 && (len(lengths) != 1 || resp.ContentLength < 0 || lengths[0] != strconv.FormatInt(resp.ContentLength, 10)) {
		return 0, false
	}
	spec, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(r.Offset, 10)+"-")
	if !ok {
		return 0, false
	}
	last, size, ok := strings.Cut(spec, "/")
	end, err := strconv.ParseInt(last, 10, 64)
	if !ok || err != nil || end < r.Offset || strconv.FormatInt(end, 10) != last {
		return 0, false
	}
	if resp.ContentLength != -1 && resp.ContentLength-1 != end-r.Offset {
		return 0, false
	}
	if r.Total > 0 {
		return r.Total, end == r.Total-1 && size == strconv.FormatInt(r.Total, 10) && resp.ContentLength == r.Total-r.Offset
	}
	if size == "*" {
		return -1, true
	}
	total, err := strconv.ParseInt(size, 10, 64)
	return total, err == nil && total > 0 && end == total-1 && strconv.FormatInt(total, 10) == size
}
