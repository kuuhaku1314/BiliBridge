package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"bilibridge/internal/bili"
	"bilibridge/internal/danmaku"
	"bilibridge/internal/potplayer"
)

type webPlaylist struct {
	ctx    context.Context
	client *bili.Client
	items  []bili.Media
	prefs  bili.Prefs
	block  danmakuBlock
	layout danmaku.Layout

	mu       sync.Mutex
	active   int
	current  preparedMedia
	stopPart context.CancelFunc
}

var playlistText = strings.NewReplacer("\r", " ", "\n", " ", "\x00", " ")

func (p *webPlaylist) writeFile(base string) (string, error) {
	partURL := func(index int) string { return base + "/" + strconv.Itoa(index+1) + ".mpd" }
	var entries strings.Builder
	for index, item := range p.items {
		row := index + 1
		fmt.Fprintf(&entries, "%d*file*%s\r\n%d*title*%s\r\n%d*duration2*%d\r\n",
			row, partURL(index), row, playlistText.Replace(item.Title), row, item.DurationMS)
	}
	f, err := os.CreateTemp("", "BiliBridge-*.dpl")
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "\ufeffDAUMPLAYLIST\r\nplayname=%s\r\ntopindex=%d\r\nsaveplaypos=0\r\n%s",
		partURL(p.active), p.active, entries.String())
	if err := errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (d *desktop) registerWebPlaylist(id string, p *webPlaylist) {
	d.mu.Lock()
	if d.webPlaylists == nil {
		d.webPlaylists = make(map[string]*webPlaylist)
	}
	d.webPlaylists[id] = p
	d.mu.Unlock()
	context.AfterFunc(p.ctx, func() {
		d.mu.Lock()
		delete(d.webPlaylists, id)
		d.mu.Unlock()
		p.mu.Lock()
		mediaURL := p.current.URL
		p.mu.Unlock()
		d.releaseWebMedia(mediaURL)
	})
}

func (d *desktop) serveWebPart(w http.ResponseWriter, r *http.Request, name string) {
	id, part, ok := strings.Cut(name, "/")
	text, manifest := strings.CutSuffix(part, ".mpd")
	page, err := strconv.Atoi(text)
	d.mu.RLock()
	playlist := d.webPlaylists[id]
	d.mu.RUnlock()
	if !ok || !manifest || err != nil || playlist == nil || page < 1 || page > len(playlist.items) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		// A player can probe other rows while the current graph is still playing.
		w.Header().Set("Content-Type", "application/dash+xml")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	m, err := playlist.part(ctx, d, page-1)
	if err != nil {
		log.Printf("playlist item %d: %v", page, err)
		http.Error(w, "该播放列表条目暂不可用", http.StatusBadGateway)
		return
	}
	// Serve the manifest at the probed URL. Its track URLs are absolute.
	manifestURL, err := url.Parse(d.stream.DASHURL(m.URL))
	if err != nil {
		http.Error(w, "无效的本地播放地址", http.StatusInternalServerError)
		return
	}
	mediaRequest := r.Clone(r.Context())
	mediaRequest.URL = manifestURL
	d.stream.ServeHTTP(w, mediaRequest)
}

func (p *webPlaylist) matchesTitle(title string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Contains(title, playlistText.Replace(p.current.Title))
}

func (p *webPlaylist) part(request context.Context, d *desktop, index int) (preparedMedia, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return preparedMedia{}, err
	}
	if p.active == index {
		return p.current, nil
	}
	ctx, cancel := context.WithCancel(p.ctx)
	stop := context.AfterFunc(request, cancel)
	m, err := prepareMedia(ctx, d.stream, p.client, p.items[index], "", time.Minute, p.prefs, true)
	if !stop() && err == nil {
		d.stream.Forget(m.URL)
		err = request.Err()
	}
	if err != nil {
		cancel()
		return preparedMedia{}, err
	}
	old := p.current.URL
	p.stopPart()
	p.active, p.current, p.stopPart = index, m, cancel
	go d.releaseWebMedia(old)
	go func() {
		wait, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		if d.stream.WaitForVideoRead(wait, m.URL) != nil {
			return
		}
		title := playlistText.Replace(m.Title)
		if window, err := potplayer.FindPlaybackWindow(wait, 0, title); err == nil {
			d.overlay(ctx, p.client, m, window, title, p.block, p.layout)
		}
	}()
	return m, nil
}
