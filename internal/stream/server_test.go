package stream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bilibridge/internal/mp4"
)

func TestParseRangeClampsEndWithoutOverflow(t *testing.T) {
	const size = 180566708
	start, end, ok := parseRange("bytes=10-9223372036854775807", size)
	if !ok || start != 10 || end != size {
		t.Fatalf("parseRange returned (%d, %d, %t), want (10, %d, true)", start, end, ok, size)
	}
}

func TestWaitForVideoReadStartsOnlyAfterGet(t *testing.T) {
	s := &Server{base: "http://127.0.0.1:1", files: make(map[string]publication)}
	f := &File{Layout: &mp4.Layout{Header: []byte("video"), Size: 5}, audio: &File{Layout: &mp4.Layout{Header: []byte("audio"), Size: 5}}}
	u := s.AddMP4(t.Context(), f, "movie", 0)
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, u, nil))
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, s.AudioURL(u), nil))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.WaitForVideoRead(canceled, u); !errors.Is(err, context.Canceled) {
		t.Fatalf("a probe or the audio track was counted as video playback: %v", err)
	}
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, u, nil))
	ready, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := s.WaitForVideoRead(ready, u); err != nil {
		t.Fatalf("video read did not signal readiness: %v", err)
	}
}

func TestForgetStopsInFlightPlaybackAndPrefetch(t *testing.T) {
	const segmentBytes = 64 << 10
	started, stopped := make(chan string, 2), make(chan string, 2)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		part := r.Header.Get("Range")
		started <- part
		<-r.Context().Done()
		stopped <- part
	}))
	defer origin.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Server{base: "http://127.0.0.1:1", files: make(map[string]publication)}
	f := &File{
		Layout: &mp4.Layout{
			Size: 2 * segmentBytes, Pieces: []mp4.Piece{{Size: 2 * segmentBytes}},
			Segments: []mp4.Segment{{Size: segmentBytes, Duration: 5}, {Off: segmentBytes, Size: segmentBytes, Duration: 5}},
		},
		tracks: [2]*Upstream{NewUpstream("video", []string{origin.URL}, make(http.Header), nil)},
	}
	media := s.AddMP4(ctx, f, "movie", time.Minute)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, media, nil)
	req.Header.Set("Range", "bytes=0-65535")
	done := make(chan struct{})
	go func() {
		s.ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()
	expectRanges := func(ch <-chan string) {
		t.Helper()
		ranges := make(map[string]bool)
		for range 2 {
			select {
			case part := <-ch:
				ranges[part] = true
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for the two CDN requests: %v", ranges)
			}
		}
		if !ranges["bytes=0-65535"] || !ranges["bytes=65536-131071"] {
			t.Fatalf("unexpected CDN ranges %v", ranges)
		}
	}
	expectRanges(started)
	s.Forget(media)
	expectRanges(stopped)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("retired playback handler did not return")
	}
	again := httptest.NewRecorder()
	s.ServeHTTP(again, req)
	if again.Code != http.StatusNotFound {
		t.Fatalf("retired URL returned %d", again.Code)
	}
}
