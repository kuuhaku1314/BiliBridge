// Package stream serves a merged DASH video+audio file over local HTTP,
// reading each byte range on demand from the upstream CDN.
package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// stallTimeout aborts an upstream read that makes no progress, so a stuck
// CDN connection is replaced instead of freezing playback.
const stallTimeout = 15 * time.Second

var httpClient = &http.Client{Transport: &http.Transport{
	Proxy:                 nil, // the CDN must be reached directly, not through a system proxy
	ResponseHeaderTimeout: 10 * time.Second,
	IdleConnTimeout:       60 * time.Second,
	MaxIdleConnsPerHost:   4,
	ForceAttemptHTTP2:     true,
}}

// Upstream reads byte ranges of one remote file from a list of mirror URLs.
type Upstream struct {
	name    string
	header  http.Header
	refresh func(context.Context) ([]string, error)

	mu   sync.Mutex
	urls []string
}

// NewUpstream returns an upstream for the file at urls, best first. When
// every URL fails, refresh (if set) is called once for new ones, which
// covers URLs that have expired.
func NewUpstream(name string, urls []string, header http.Header, refresh func(context.Context) ([]string, error)) *Upstream {
	return &Upstream{name: name, urls: slices.Clone(urls), header: header.Clone(), refresh: refresh}
}

// Open returns the file's bytes from off up to end (exclusive), or to the
// end of the file if end is negative.
func (u *Upstream) Open(ctx context.Context, off, end int64) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	u.mu.Lock()
	r := &rangeReader{ctx: ctx, cancel: cancel, upstream: u, off: off, end: end, mirrors: u.urls}
	u.mu.Unlock()
	if err := r.connect(); err != nil {
		cancel()
		return nil, err
	}
	return r, nil
}

// Keep the remaining mirrors and exact byte position private to each range:
// concurrent requests may independently discover a different preferred CDN.
type rangeReader struct {
	ctx      context.Context
	cancel   context.CancelFunc
	upstream *Upstream
	off, end int64
	mirrors  []string
	retried  bool
	bodyErr  error
	mu       sync.Mutex
	body     io.ReadCloser
	url      string
}

func (r *rangeReader) connect() error {
	u := r.upstream
	lastErr := r.bodyErr
	for r.ctx.Err() == nil {
		if len(r.mirrors) == 0 {
			if r.retried || (u.refresh == nil && r.bodyErr == nil) {
				if lastErr == nil {
					lastErr = errors.New("no mirrors available")
				}
				return fmt.Errorf("%s: no URL works: %w", u.name, lastErr)
			}
			r.retried = true
			if u.refresh != nil {
				fresh, err := u.refresh(r.ctx)
				if err != nil {
					return fmt.Errorf("%s: refreshing URLs: %w", u.name, err)
				}
				u.mu.Lock()
				u.urls = slices.Clone(fresh)
				u.mu.Unlock()
			}
			u.mu.Lock()
			r.mirrors = u.urls
			u.mu.Unlock()
			continue
		}
		url := r.mirrors[0]
		r.mirrors = r.mirrors[1:]
		body, err := u.open(r.ctx, url, r.off, r.end)
		if err == nil {
			r.body, r.url = body, url
			return nil
		}
		lastErr = err
	}
	return r.ctx.Err()
}

func (r *rangeReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if r.end >= 0 {
		if r.off >= r.end {
			return 0, io.EOF
		}
		p = p[:min(int64(len(p)), r.end-r.off)]
	}
	for r.ctx.Err() == nil {
		if r.body == nil {
			if err := r.connect(); err != nil {
				return 0, err
			}
		}
		n, err := r.body.Read(p)
		r.off += int64(n)
		if n > 0 {
			// A long response can be interrupted several times. Exhaust the
			// retry budget only when all mirrors fail at the same offset.
			r.retried = false
		}
		if err == nil || r.off == r.end || (r.end < 0 && err == io.EOF) {
			if n > 0 && r.url != "" {
				r.upstream.prefer(r.url)
				r.url = ""
			}
			return n, err
		}
		r.body.Close()
		r.body = nil
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		r.bodyErr = err
		if n > 0 {
			return n, nil
		}
	}
	return 0, r.ctx.Err()
}

func (r *rangeReader) Close() error {
	r.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.body != nil {
		err := r.body.Close()
		r.body = nil
		return err
	}
	return nil
}

// prefer moves a working URL to the front of the list.
func (u *Upstream) prefer(rawURL string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i, x := range u.urls {
		if x == rawURL {
			if i > 0 {
				u.urls = append([]string{x}, append(u.urls[:i:i], u.urls[i+1:]...)...)
			}
			return
		}
	}
}

func (u *Upstream) open(ctx context.Context, rawURL string, off, end int64) (io.ReadCloser, error) {
	host := rawURL
	if pu, err := url.Parse(rawURL); err == nil {
		host = pu.Host
	}
	rctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if u.header != nil {
		req.Header = u.header.Clone()
	}
	if end < 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
	} else {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end-1))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s: %w", host, err)
	}
	if resp.StatusCode != http.StatusPartialContent ||
		!strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", off)) {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("%s: HTTP %s for range %d-", host, resp.Status, off)
	}
	return WithReadStallTimeout(resp.Body, cancel, stallTimeout), nil
}

// stallReader cancels its request when a Read stops making progress.
type stallReader struct {
	body    io.ReadCloser
	timer   *time.Timer
	cancel  context.CancelFunc
	timeout time.Duration
}

// WithReadStallTimeout cancels a request if a single body read stalls.
// The deadline is inactive while the downstream writer applies backpressure.
func WithReadStallTimeout(body io.ReadCloser, cancel context.CancelFunc, timeout time.Duration) io.ReadCloser {
	t := time.AfterFunc(timeout, cancel)
	t.Stop()
	return &stallReader{body: body, timer: t, cancel: cancel, timeout: timeout}
}

func (r *stallReader) Read(p []byte) (int, error) {
	r.timer.Reset(r.timeout)
	n, err := r.body.Read(p)
	r.timer.Stop()
	return n, err
}

func (r *stallReader) Close() error {
	r.timer.Stop()
	r.cancel()
	return r.body.Close()
}
