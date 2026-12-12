package danmaku

import (
	"cmp"
	"context"
	"slices"
	"time"

	"bilibridge/internal/bili"
)

type segment struct {
	items   []bili.Danmaku
	ready   bool
	cancel  context.CancelFunc
	retryAt time.Time
}

type segmentResult struct {
	index   int
	segment *segment
	items   []bili.Danmaku
	err     error
}

type segmentCache map[int]*segment

func (cache segmentCache) retain(current int) {
	for index, entry := range cache {
		// Keep the previous complete segment for comments spanning the boundary.
		if index == current || index == current+1 || (index == current-1 && entry.ready) {
			continue
		}
		if entry.cancel != nil {
			entry.cancel()
		}
		delete(cache, index)
	}
}

func (cache segmentCache) load(ctx context.Context, current int, now time.Time, fetch func(context.Context, int) ([]bili.Danmaku, error), results chan<- segmentResult) {
	cache.retain(current)
	for i := current; i <= current+1; i++ {
		entry := cache[i]
		if entry == nil {
			entry = &segment{}
			cache[i] = entry
		}
		if entry.ready || entry.cancel != nil || now.Before(entry.retryAt) {
			continue
		}
		request, cancel := context.WithCancel(ctx)
		entry.cancel = cancel
		go func() {
			items, err := fetch(request, i)
			select {
			case results <- segmentResult{i, entry, items, err}:
			case <-request.Done():
			}
		}()
	}
}

func (cache segmentCache) accept(result segmentResult, now time.Time) {
	entry := cache[result.index]
	if entry != result.segment {
		return // A seek discarded this request, possibly followed by a seek back.
	}
	entry.cancel()
	entry.cancel = nil
	if result.err != nil {
		entry.retryAt = now.Add(8 * time.Second)
		return
	}
	slices.SortStableFunc(result.items, func(a, b bili.Danmaku) int { return cmp.Compare(a.At, b.At) })
	entry.items, entry.ready = result.items, true
}
