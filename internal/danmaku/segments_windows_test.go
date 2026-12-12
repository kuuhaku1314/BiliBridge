package danmaku

import (
	"context"
	"testing"
	"time"

	"bilibridge/internal/bili"
)

func TestRapidSeeksCancelOldSegmentRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type call struct {
		index int
		ctx   context.Context
	}
	started := make(chan call, 8)
	results := make(chan segmentResult, 8)
	fetch := func(request context.Context, index int) ([]bili.Danmaku, error) {
		started <- call{index, request}
		<-request.Done()
		return nil, request.Err()
	}
	cache := make(segmentCache)
	load := func(index int) map[int]context.Context {
		t.Helper()
		cache.load(ctx, index, time.Now(), fetch, results)
		calls := make(map[int]context.Context)
		for range 2 {
			select {
			case request := <-started:
				calls[request.index] = request.ctx
			case <-ctx.Done():
				t.Fatal("the new playback window is waiting on obsolete requests")
			}
		}
		if calls[index] == nil || calls[index+1] == nil {
			t.Fatalf("wrong segment requests for index %d: %+v", index, calls)
		}
		return calls
	}

	first := load(1)
	obsolete := segmentResult{index: 1, segment: cache[1], err: context.Canceled}
	second := load(4)
	load(7)
	load(1)
	for _, batch := range []map[int]context.Context{first, second} {
		for index, request := range batch {
			if request.Err() != context.Canceled {
				t.Fatalf("obsolete request for segment %d was not canceled", index)
			}
		}
	}
	// A result can already be queued when the seek happens. It must not
	// clear a fresh request for the same index or impose an eight-second retry.
	cache.accept(obsolete, time.Now())
	if entry := cache[1]; entry.cancel == nil || !entry.retryAt.IsZero() || entry.ready {
		t.Fatal("stale cancellation corrupted the new request for segment 1")
	}
}

func TestSegmentWindowReusesAdjacentRequestsAndData(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cache := make(segmentCache)
	results := make(chan segmentResult, 4)
	first, second := make(chan struct{}), make(chan struct{})
	fetch := func(ctx context.Context, index int) ([]bili.Danmaku, error) {
		var gate chan struct{}
		switch index {
		case 1:
			gate = first
		case 2:
			gate = second
		}
		select {
		case <-gate:
			return []bili.Danmaku{{At: 2}, {At: 1}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	cache.load(ctx, 1, time.Now(), fetch, results)
	oldSecond := cache[2]
	close(first)
	acceptNext := func() {
		t.Helper()
		select {
		case result := <-results:
			cache.accept(result, time.Now())
		case <-ctx.Done():
			t.Fatal("segment did not complete")
		}
	}
	acceptNext()
	cache.load(ctx, 2, time.Now(), fetch, results)
	if cache[1] == nil || !cache[1].ready || cache[1].items[0].At != 1 || cache[2] != oldSecond {
		t.Fatal("crossing the segment boundary lost sorted comments or a pending request")
	}
	close(second)
	acceptNext()
	cache.load(ctx, 3, time.Now(), fetch, results)
	if cache[1] != nil || !cache[2].ready {
		t.Fatal("segment cache did not retain just the required completed tail")
	}
}
