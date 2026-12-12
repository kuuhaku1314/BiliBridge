package stream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bilibridge/internal/mp4"
)

func TestHLSSeekBypassesCollidingPrefetchAndCancelsIt(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=1-1" {
			t.Errorf("unexpected range %q", r.Header.Get("Range"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer origin.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const target = hlsCacheSlots + 1
	segments := make([]mp4.Segment, target+1)
	for i := range segments {
		segments[i] = mp4.Segment{Off: int64(i), Size: 1, Duration: 5}
	}
	f := &File{
		Layout: &mp4.Layout{Segments: segments, Size: target + 1, Pieces: []mp4.Piece{{Size: target + 1}}},
		tracks: [2]*Upstream{NewUpstream("video", []string{origin.URL}, nil, nil)},
	}
	h, err := newHLS(ctx, f, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h.cache[0] = hlsCacheSlot{index: 0, data: []byte("start")}
	h.cache[target%hlsCacheSlots] = hlsCacheSlot{index: target, data: []byte("end")}
	serve := func(method, path string) *httptest.ResponseRecorder {
		deadline, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		resp := httptest.NewRecorder()
		h.serve(resp, httptest.NewRequestWithContext(deadline, method, "/"+path, nil), path)
		return resp
	}
	serve(http.MethodGet, "part-0.ts")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("old prefetch did not start")
	}
	if head := serve(http.MethodHead, "part-25.ts"); head.Header().Get("Content-Length") != "3" {
		t.Fatal("probe for a cached seek target stalled behind unrelated prefetch")
	}
	if resp := serve(http.MethodGet, "part-25.ts"); resp.Body.String() != "end" {
		t.Fatalf("seek returned %q", resp.Body.String())
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("old prefetch kept running after a seek")
	}
}

func TestHLSPrefetchWindowLimits(t *testing.T) {
	segments := make([]mp4.Segment, 30)
	for i := range segments {
		segments[i] = mp4.Segment{Size: 1 << 20, Duration: 5}
	}
	h := &hlsStream{file: &File{Layout: &mp4.Layout{Segments: segments}}, prefetch: time.Minute}
	if end := h.prefetchEnd(3); end != 16 {
		t.Errorf("one-minute window ends at %d, want 16", end)
	}
	h.prefetch = time.Hour
	if end := h.prefetchEnd(3); end != 20 {
		t.Errorf("segment-limited window ends at %d, want 20", end)
	}
	for i := range segments {
		segments[i].Size = 5 << 20
	}
	if end := h.prefetchEnd(3); end != 10 {
		t.Errorf("byte-limited window ends at %d, want 10", end)
	}
	if end := h.prefetchEnd(28); end != len(segments) {
		t.Errorf("last window ends at %d, want %d", end, len(segments))
	}
}
