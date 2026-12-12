package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bilibridge/internal/bili"
	"bilibridge/internal/mp4"
	"bilibridge/internal/stream"
)

// The publisher reads a single track's init boxes and sidx before serving
// ranges. One synthetic fragment is enough to distinguish probes from playback.
func playlistTrackFixture() (track []byte, indexEnd int) {
	box := func(name string, payload ...[]byte) []byte {
		head := make([]byte, 8)
		copy(head[4:], name)
		b := append(head, bytes.Join(payload, nil)...)
		binary.BigEndian.PutUint32(b, uint32(len(b)))
		return b
	}
	stsd := make([]byte, 16)
	copy(stsd[12:], "avc1")
	mdia := box("mdia", box("minf", box("stbl", box("stsd", stsd))))
	moov := box("moov", box("mvhd", make([]byte, 100)), box("trak", box("tkhd", make([]byte, 84)), mdia))
	fragment := []byte("video fragment")
	sidx := (&mp4.Sidx{Timescale: 1000, Refs: []mp4.SidxRef{{Size: uint32(len(fragment)), Duration: 1000}}}).Marshal()
	head := slices.Concat(box("ftyp"), moov, sidx)
	return append(head, fragment...), len(head) - 1
}

func TestPlaylistProbesLeaveCurrentPartPlaying(t *testing.T) {
	track, indexEnd := playlistTrackFixture()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "fixture", time.Time{}, bytes.NewReader(track))
	}))
	defer cdn.Close()
	client := bili.NewClient("")
	var lookups atomic.Int32
	client.HTTP.Transport = liveTestTransport(func(r *http.Request) (*http.Response, error) {
		lookups.Add(1)
		data := fmt.Sprintf(`{"code":0,"result":{"dash":{"video":[{"id":32,"codecid":7,"baseUrl":%q,"SegmentBase":{"indexRange":"0-%d"}}],"audio":[{"id":30216,"baseUrl":%q,"SegmentBase":{"indexRange":"0-%d"}}]}}}`,
			cdn.URL, indexEnd, cdn.URL, indexEnd)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	srv, err := stream.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstCtx, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	var items []bili.Media
	for i := 1; i <= 7; i++ {
		items = append(items, bili.Media{Title: fmt.Sprintf("BiliBridge test part %d", i), EPID: int64(i)})
	}
	first, err := prepareMedia(firstCtx, srv, client, items[0], "", 0, bili.Prefs{}, true)
	if err != nil {
		t.Fatal(err)
	}
	p := &webPlaylist{ctx: ctx, client: client, items: items, current: first, stopPart: stopFirst}
	d := &desktop{ctx: ctx, stream: srv, cfg: desktopConfig{Key: "test-key"}}
	d.registerWebPlaylist("show", p)
	base := d.cfg.baseURL() + "/parts/show/"
	get := func(method, part, byteRange string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, base+part, nil)
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s %s %s: got %d, want %d", method, part, byteRange, rec.Code, want)
		}
		return rec.Body.String()
	}
	var probes sync.WaitGroup
	for range 4 {
		probes.Go(func() {
			if body := get("GET", "2.mpd", "", 200); !strings.Contains(body, base+"2.mp4") || !strings.Contains(body, base+"2.m4a") {
				t.Errorf("manifest does not contain stable tracks: %s", body)
			}
		})
	}
	probes.Wait()
	if n := lookups.Load(); n != 2 {
		t.Fatalf("concurrent probes prepared the part more than once: %d total lookups", n)
	}
	fragmentRange := fmt.Sprintf("bytes=%d-", indexEnd+1)
	get("HEAD", "2.mp4", "", 200)
	get("GET", "2.m4a", fragmentRange, 206)
	get("GET", "2.mp4", fmt.Sprintf("bytes=0-%d", indexEnd), 206)
	get("GET", "2.mp4", "bytes=100000-", 416)
	get("GET", "3.mpd", "", 200)
	if firstCtx.Err() != nil || !p.matchesTitle(items[0].Title) {
		t.Fatal("metadata, audio or a header probe retired the playing part")
	}
	// Scanning later rows evicts older speculative publications.
	p.mu.Lock()
	expired := p.pending[1].media.URL
	p.mu.Unlock()
	for i := 4; i <= 7; i++ {
		get("GET", fmt.Sprintf("%d.mpd", i), "", 200)
	}
	p.mu.Lock()
	unused := len(p.pending)
	p.mu.Unlock()
	if unused > 3 {
		t.Fatalf("retained %d unused publications while scanning a season", unused)
	}
	if body := get("GET", "2.mp4", fragmentRange, 206); body != "video fragment" {
		t.Fatalf("saved manifest returned %q after candidate expiry", body)
	}
	if firstCtx.Err() == nil || !p.matchesTitle(items[1].Title) {
		t.Fatal("reading the second part's first fragment did not activate it")
	}
	p.mu.Lock()
	reopened, pending := p.current.URL, p.pending[6].media.URL
	p.mu.Unlock()
	if reopened == expired {
		t.Fatal("test did not reopen the expired track")
	}
	// A fresh MPD can switch back immediately, even as the original graph
	// continues issuing range requests for that very same episode.
	if body := get("GET", "1.mpd", "", 200); !strings.Contains(body, "1.mp4?v=1") {
		t.Fatal("new manifest did not distinguish the retiring playback")
	}
	get("GET", "1.mp4?v=0", fragmentRange, 206)
	if !p.matchesTitle(items[1].Title) {
		t.Fatal("late read from the retiring graph displaced the new part")
	}
	get("GET", "1.mp4?v=1", fragmentRange, 206)
	if !p.matchesTitle(items[0].Title) {
		t.Fatal("immediate switch back failed")
	}
	cancel()
	for _, u := range []string{expired, first.URL, reopened, pending} {
		deadline := time.Now().Add(2 * time.Second)
		for {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest("HEAD", u, nil))
			if rec.Code == 404 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("playlist closure leaked publication %s", u)
			}
			time.Sleep(time.Millisecond)
		}
	}
}
