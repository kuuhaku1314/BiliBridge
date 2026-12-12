package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRangeRepeatedDisconnectsAndBoundedNoProgress(t *testing.T) {
	for _, size := range []int{0, 2} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			const payload = "abcdefgh"
			var requests atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var start int
				if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &start); err != nil || start < 0 || start >= len(payload) {
					t.Errorf("unexpected Range %q", r.Header.Get("Range"))
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-7/8", start))
				w.Header().Set("Content-Length", fmt.Sprint(len(payload)-start))
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, payload[start:min(start+size, len(payload))])
			}))
			defer origin.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			r, err := NewUpstream("video", []string{origin.URL}, nil, nil).Open(ctx, 0, int64(len(payload)))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if size > 0 {
				if err != nil || string(got) != payload || requests.Load() != 4 {
					t.Fatalf("read %q, err %v, requests %d", got, err, requests.Load())
				}
			} else if err == nil || ctx.Err() != nil || requests.Load() != 2 {
				t.Fatalf("no-progress read err %v, context %v, requests %d", err, ctx.Err(), requests.Load())
			}
		})
	}
}

func TestRangeCloseInterruptsBlockedRead(t *testing.T) {
	stopped := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-7/8")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(stopped)
	}))
	defer origin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, err := NewUpstream("video", []string{origin.URL}, nil, nil).Open(ctx, 0, 8)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 8))
		done <- err
	}()
	r.Close()
	if err := <-done; !errors.Is(err, context.Canceled) || ctx.Err() != nil {
		t.Fatalf("read error %v, context %v", err, ctx.Err())
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("closing the range left the origin request running")
	}
}
