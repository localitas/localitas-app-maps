package maps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// buildSource is a PMTiles archive read by byte ranges over HTTP, as
// `pmtiles extract` reads a remote build. Every range after the first is
// asked If-Range the validator of the first answer, so the bytes put
// together are all of one build; a range cut short is asked again from the
// byte it stopped at, as core's release download resumes
// (nodeinstall.Download).
type buildSource struct {
	url    string
	client *http.Client
	retry  retryPolicy
	// validator is the first answer's strong ETag, else its Last-Modified.
	validator string
	// size is the archive's length.
	size int64
	// opened is the first answer read: validator and size are its.
	opened bool
}

// retryPolicy is how a range is asked again: Attempts tries in all, the
// first wait Wait and each further one twice the last.
type retryPolicy struct {
	Attempts int
	Wait     time.Duration
}

var defaultRetry = retryPolicy{Attempts: 6, Wait: time.Second}

// errBuildChanged is the build answering bytes of another version than the
// first answer's.
var errBuildChanged = errors.New("the build changed while it was read; install the region again")

// finalError is an answer another try would get again.
type finalError struct{ err error }

func (e finalError) Error() string { return e.err.Error() }
func (e finalError) Unwrap() error { return e.err }

var sourceHTTP = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ResponseHeaderTimeout: time.Minute,
	TLSHandshakeTimeout:   30 * time.Second,
}}

func newBuildSource(url string, retry retryPolicy) *buildSource {
	if retry.Attempts <= 0 {
		retry = defaultRetry
	}
	return &buildSource{url: url, client: sourceHTTP, retry: retry}
}

// fetch writes the n bytes at off to w, asking again from where an answer
// stopped.
func (s *buildSource) fetch(ctx context.Context, off, n int64, w io.Writer) error {
	have := int64(0)
	err := s.retry.do(ctx, func() error {
		got, err := s.fetchOnce(ctx, off+have, n-have, w)
		have += got
		if err == nil && have < n {
			err = fmt.Errorf("got %d of the %d bytes at %d", have, n, off)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("bytes %d-%d of %s: %w", off, off+n-1, s.url, err)
	}
	return nil
}

// fetchOnce is one request for the n bytes at off; it returns how many it
// wrote to w.
func (s *buildSource) fetchOnce(ctx context.Context, off, n int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return 0, finalError{err}
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	if s.validator != "" {
		req.Header.Set("If-Range", s.validator)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch c := resp.StatusCode; {
	case c == http.StatusPartialContent:
	case c == http.StatusOK && s.validator != "":
		return 0, finalError{errBuildChanged}
	case c == http.StatusOK:
		return 0, finalError{fmt.Errorf("%s does not serve byte ranges: answered 200 to a Range request", s.url)}
	case c == http.StatusRequestTimeout, c == http.StatusTooManyRequests, c >= 500:
		return 0, errors.New(resp.Status)
	default:
		return 0, finalError{fmt.Errorf("%s answered %s", s.url, resp.Status)}
	}
	start, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != off || (s.size > 0 && total != s.size) {
		return 0, finalError{fmt.Errorf("asked for the bytes from %d of %s, it answered %q", off, s.url, resp.Header.Get("Content-Range"))}
	}
	if !s.opened {
		if etag := resp.Header.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
			s.validator = etag
		} else if lm := resp.Header.Get("Last-Modified"); lm != "" {
			s.validator = lm
		}
		s.size = total
		s.opened = true
	}
	return io.CopyN(w, resp.Body, min(n, total-off))
}

// open reads the archive's first pmRootSpan bytes, or all of a shorter
// one: its header and root directory. The answer's validator and length
// are the ones every later range is asked of.
func (s *buildSource) open(ctx context.Context) ([]byte, error) {
	var buf bytes.Buffer
	err := s.retry.do(ctx, func() error {
		buf.Reset()
		s.opened, s.validator, s.size = false, "", 0
		got, err := s.fetchOnce(ctx, 0, pmRootSpan, &buf)
		if err == nil && got < min(pmRootSpan, s.size) {
			err = fmt.Errorf("got %d of the archive's first %d bytes", got, min(pmRootSpan, s.size))
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.url, err)
	}
	return buf.Bytes(), nil
}

// do runs one up to the policy's attempts times, waiting between them,
// until it succeeds, fails finally or ctx ends. The error is the last
// try's.
func (p retryPolicy) do(ctx context.Context, one func() error) error {
	wait := p.Wait
	var err error
	for try := range p.Attempts {
		if try > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			wait *= 2
		}
		if err = one(); err == nil {
			return nil
		}
		var final finalError
		if errors.As(err, &final) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

// parseContentRange is a 206's "bytes <start>-<end>/<total>".
func parseContentRange(h string) (start, total int64, ok bool) {
	spec, found := strings.CutPrefix(h, "bytes ")
	if !found {
		return 0, 0, false
	}
	span, size, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, false
	}
	first, last, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(first, 10, 64)
	end, err2 := strconv.ParseInt(last, 10, 64)
	total, err3 := strconv.ParseInt(size, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || start < 0 || end < start || total <= end {
		return 0, 0, false
	}
	return start, total, true
}
