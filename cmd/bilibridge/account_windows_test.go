package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bilibridge/internal/bili"
)

func TestWebPlaybackUsesTabSession(t *testing.T) {
	const guest = "buvid3=guest"
	const signedIn = "SESSDATA=album; buvid3=signed-in"
	d := &desktop{ctx: t.Context(), cfg: desktopConfig{Live: true}, client: bili.NewClient(signedIn)}
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	var seen []string
	http.DefaultTransport = liveTestTransport(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("Cookie"))
		return nil, errors.New("stop after checking the metadata request")
	})
	for _, page := range []string{"https://www.bilibili.com/video/BV1nb4y1b7Gy", "https://live.bilibili.com/308543"} {
		seen = nil
		d.play(t.Context(), bridgeRequest{Ref: page, Cookie: guest})
		if len(seen) != 1 || seen[0] != guest || d.client.Cookie != signedIn {
			t.Fatalf("guest playback on %s crossed session boundaries", page)
		}
	}
	// Reopening a live stream must not silently switch to the tray account.
	room := &liveOpening{name: "308543-q250-ABCDEFGHIJKLMNOPQRSTUVWXYZ", client: d.beginWebSession(guest).client}
	d.liveOpen = room
	if c, o := d.livePlayback(room.name); c != room.client || o != room {
		t.Fatal("opening stream lost tab identity")
	}
	d.liveOpen, d.liveCurrent = nil, room
	if c, o := d.livePlayback(room.name); c != room.client || o != nil {
		t.Fatal("reconnected stream lost tab identity")
	}
	if c, _ := d.livePlayback("308543"); c != d.client {
		t.Fatal("followed live entry lost album identity")
	}
}

func TestLogoutMatchesOnlyRemovedSession(t *testing.T) {
	d := &desktop{ctx: t.Context(), cfg: desktopConfig{Key: "test-key"}, client: bili.NewClient("")}
	active := d.beginWebSession("SESSDATA=first; buvid3=A")
	if !d.hasSession() {
		t.Fatal("launching from signed-in tab did not sync albums")
	}
	send := func(session string) {
		r := httptest.NewRequest(http.MethodPost, d.cfg.baseURL()+"/bridge",
			strings.NewReader(`{"action":"logout","cookie":"SESSDATA=`+session+`"}`))
		d.ServeHTTP(httptest.NewRecorder(), r)
	}
	send("second")
	if !d.hasSession() || active.ctx.Err() != nil {
		t.Fatal("another profile logged out the active account")
	}
	send("first")
	if d.hasSession() || d.client.Cookie != "" || active.ctx.Err() == nil {
		t.Fatal("removed session retained by tray")
	}
}

func TestAlbumCancellationAndIndependentLookups(t *testing.T) {
	const slow, other = "BV1nb4y1b7Gy", "BV1wRsV6gEP4"
	started := make(chan string, 3)
	client := bili.NewClient("SESSDATA=fixture")
	client.HTTP.Transport = liveTestTransport(func(r *http.Request) (*http.Response, error) {
		started <- r.URL.Query().Get("bvid")
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	d := &desktop{ctx: t.Context(), client: client}
	begin := func(ctx context.Context, key string) <-chan error {
		result := make(chan error, 1)
		go func() {
			_, err := d.albumItem(ctx, key, true)
			result <- err
		}()
		return result
	}
	waitStart := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("requested %s, want %s", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("unrelated album resolution was blocked")
		}
	}
	waitCancel := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected resolution error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("abandoned request kept resolving")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := begin(ctx, slow)
	waitStart(slow)
	second := begin(t.Context(), other)
	waitStart(other)
	retry := begin(t.Context(), slow)
	cancel()
	waitCancel(first)
	waitStart(slow)
	d.syncAccount("SESSDATA=switched")
	waitCancel(second)
	waitCancel(retry)
	if len(d.albumLoads) != 0 || len(d.media) != 0 {
		t.Fatal("old account retained pending work or cached data")
	}
}

func TestAccountChangeCancelsCatalogAndLiveOpen(t *testing.T) {
	const cookie = "SESSDATA=old"
	client := bili.NewClient(cookie)
	started := make(chan struct{}, 2)
	client.HTTP.Transport = liveTestTransport(func(r *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	d := &desktop{ctx: t.Context(), client: client, cfg: desktopConfig{Key: "fixture", Live: true}}
	catalog := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, d.cfg.baseURL()+"/live.bbalbum", nil))
		catalog <- rec.Code
	}()
	player := make(chan bridgeReply, 1)
	go func() {
		player <- d.play(t.Context(), bridgeRequest{Ref: "https://live.bilibili.com/308543", Cookie: cookie})
	}()
	timeout := time.After(3 * time.Second)
	for range 2 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("requests did not start")
		}
	}
	d.logout(cookie)
	select {
	case code := <-catalog:
		if code != http.StatusConflict {
			t.Fatalf("old catalog returned %d", code)
		}
	case <-timeout:
		t.Fatal("old catalog still running")
	}
	select {
	case result := <-player:
		if result.OK || d.hasSession() || d.liveCurrent != nil || d.liveOpen != nil {
			t.Fatal("logged-out account was used to start a stream")
		}
	case <-timeout:
		t.Fatal("old live request still running")
	}
}
