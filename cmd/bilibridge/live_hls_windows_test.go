package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLiveHLSSegmentKeepsStreamingAcrossTimeout(t *testing.T) {
	const timeout = 250 * time.Millisecond
	const payload = "abcdefghi"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-8" {
			t.Errorf("missing upstream range: %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-8/9")
		w.WriteHeader(http.StatusPartialContent)
		for i := range len(payload) {
			io.WriteString(w, payload[i:i+1])
			w.(http.Flusher).Flush()
			if i+1 < len(payload) {
				select {
				case <-time.After(timeout / 4):
				case <-r.Context().Done():
					return
				}
			}
		}
	}))
	defer origin.Close()
	req := httptest.NewRequest(http.MethodGet, "/live", nil)
	req.Header.Set("Range", "bytes=0-8")
	resp := httptest.NewRecorder()
	(&desktop{}).proxyLiveHLS(resp, req, "", "1", "media.ts", 1, origin.URL, timeout)
	if resp.Code != http.StatusPartialContent || resp.Header().Get("Content-Range") != "bytes 0-8/9" || resp.Body.String() != payload {
		t.Fatalf("status %d, range %q, body %q", resp.Code, resp.Header().Get("Content-Range"), resp.Body.String())
	}
}

func TestLiveHLSAbortsStalledSegment(t *testing.T) {
	stopped := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first bytes")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(stopped)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(&desktop{}).proxyLiveHLS(w, r, "", "1", "media.ts", 1, origin.URL, 250*time.Millisecond)
	}))
	defer proxy.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(proxy.URL)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("proxy reported a truncated chunked segment as complete")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stalled upstream was not canceled")
	}
}
