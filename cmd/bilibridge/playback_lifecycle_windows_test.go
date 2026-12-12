package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bilibridge/internal/bili"
)

func TestPlaylistHEADDoesNotSwitchEpisodes(t *testing.T) {
	client := bili.NewClient("")
	client.HTTP.Transport = liveTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("metadata probe requested %s", r.URL.Path)
		return nil, errors.New("unexpected network request")
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	playlist := &webPlaylist{
		ctx: t.Context(), client: client, stopPart: cancel,
		items: []bili.Media{{Title: "第一话", CID: 11}, {Title: "第二话", CID: 12}},
	}
	d := &desktop{cfg: desktopConfig{Key: "test-key"}, webPlaylists: map[string]*webPlaylist{"series": playlist}}
	for _, test := range []struct {
		part string
		want int
	}{{"2.mpd", http.StatusOK}, {"3.mpd", http.StatusNotFound}} {
		request := httptest.NewRequest(http.MethodHead, d.cfg.baseURL()+"/parts/series/"+test.part, nil)
		response := httptest.NewRecorder()
		d.ServeHTTP(response, request)
		if response.Code != test.want {
			t.Fatalf("probe %s returned %d", test.part, response.Code)
		}
		if test.want == http.StatusOK && (response.Body.Len() != 0 || response.Header().Get("Content-Type") != "application/dash+xml") {
			t.Fatal("expected a bodyless DASH response")
		}
	}
	if playlist.active != 0 || ctx.Err() != nil {
		t.Fatal("probing another row displaced the active episode")
	}
}

func TestAlbumCacheHitReattachesOverlay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	oldOverlay, stopOverlay := context.WithCancel(ctx)
	const bvid = "BV1nb4y1b7Gy"
	item := albumMedia{
		preparedMedia: preparedMedia{Media: bili.Media{BVID: bvid, Title: "缓存中的专辑视频"}, URL: "http://127.0.0.1/video.mp4"},
		ctx:           ctx, cancel: cancel, stopOverlay: stopOverlay,
	}
	d := &desktop{ctx: ctx, client: bili.NewClient(""), media: map[string]albumMedia{bvid: item}}
	// All network slots are busy, but the player already has this video.
	d.albumSlots = make(chan struct{}, 1)
	d.albumSlots <- struct{}{}
	request, end := context.WithTimeout(t.Context(), time.Second)
	defer end()
	got, err := d.albumItem(request, bvid, false)
	if err != nil || got.URL != item.URL || ctx.Err() != nil {
		t.Fatalf("reopening the album entry lost the cached stream: %+v, %v", got, err)
	}
	if oldOverlay.Err() == nil || d.media[bvid].stopOverlay == nil {
		t.Fatal("album cache hit did not replace the previous overlay session")
	}
}
