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
	prepare  chan struct{}
	active   int
	current  preparedMedia
	stopPart context.CancelFunc
	pending  map[int]*pendingPart
	switches uint64
	retiring map[int]retiredPart
}

type retiredPart struct {
	media preparedMedia
	since uint64
}

type pendingPart struct {
	media  preparedMedia
	ctx    context.Context
	cancel context.CancelFunc
	users  int
	expiry *time.Timer
	idle   time.Time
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
	p.prepare = make(chan struct{}, 1)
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
		for index, pending := range p.pending {
			p.discard(d, index, pending)
		}
		p.mu.Unlock()
		d.releaseWebMedia(mediaURL)
	})
}

func (d *desktop) serveWebPart(w http.ResponseWriter, r *http.Request, name string) {
	id, part, ok := strings.Cut(name, "/")
	text, ext, _ := strings.Cut(part, ".")
	manifest := ext == "mpd"
	page, err := strconv.Atoi(text)
	d.mu.RLock()
	playlist := d.webPlaylists[id]
	d.mu.RUnlock()
	if !ok || (!manifest && ext != "mp4" && ext != "m4a") || err != nil || playlist == nil || page < 1 || page > len(playlist.items) {
		http.NotFound(w, r)
		return
	}
	if manifest && r.Method == http.MethodHead {
		// A player can probe other rows while the current graph is still playing.
		w.Header().Set("Content-Type", "application/dash+xml")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	generation, _ := strconv.ParseUint(r.URL.Query().Get("v"), 10, 64)
	m, release, err := playlist.part(ctx, d, page-1, manifest, generation)
	if err != nil {
		log.Printf("playlist item %d: %v", page, err)
		http.Error(w, "该播放列表条目暂不可用", http.StatusBadGateway)
		return
	}
	defer release()
	if manifest {
		base := d.settings().baseURL() + "/parts/" + id + "/" + strconv.Itoa(page)
		playlist.mu.Lock()
		version := "?v=" + strconv.FormatUint(playlist.switches, 10)
		playlist.mu.Unlock()
		d.stream.ServePlaylistManifest(w, r, m.URL, base+".mp4"+version, base+".m4a"+version)
		return
	}
	track := m.URL
	if ext == "m4a" {
		track = m.AudioURL
	} else if r.Method == http.MethodGet {
		// A player can read the initialization/index range to inspect another
		// row. Adopt it only after its first video fragment reaches the player.
		indexEnd, _ := m.Video.IndexEnd()
		w = &playlistVideoWriter{ResponseWriter: w, indexEnd: indexEnd, start: func() {
			playlist.activate(d, page-1, m)
		}}
	}
	mediaRequest := r.Clone(r.Context())
	mediaRequest.URL, _ = url.Parse(track)
	d.stream.ServeHTTP(w, mediaRequest)
}

func (p *webPlaylist) matchesTitle(title string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Contains(title, playlistText.Replace(p.current.Title))
}

func (p *webPlaylist) cached(d *desktop, index int, manifest bool, generation uint64) (preparedMedia, func(), bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// An old graph and a fresh manifest for the same episode may overlap.
	// Route the old graph's remaining reads to its retiring publication.
	if old, ok := p.retiring[index]; ok && !manifest && generation < old.since {
		return old.media, func() {}, true
	}
	if p.active == index {
		return p.current, func() {}, true
	}
	if part := p.pending[index]; part != nil {
		return part.media, p.retain(d, index, part), true
	}
	return preparedMedia{}, nil, false
}

// retain pins a candidate for an HTTP request. A cached MPD can reopen the
// same stable tracks even after an unused publication was discarded.
func (p *webPlaylist) retain(d *desktop, index int, part *pendingPart) func() {
	if part.expiry != nil {
		part.expiry.Stop()
		part.expiry = nil
	}
	part.users++
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		part.users--
		if p.pending[index] != part || part.users != 0 {
			return
		}
		part.idle = time.Now()
		// A player can scan hundreds of episodes in less than the idle
		// timeout. Keep only a few unused publications; their URLs stay valid.
		const maxIdleParts = 3
		idleCount, oldest := 0, index
		for i, other := range p.pending {
			if other.users == 0 {
				idleCount++
				if other.idle.Before(p.pending[oldest].idle) {
					oldest = i
				}
			}
		}
		if idleCount > maxIdleParts {
			p.discard(d, oldest, p.pending[oldest])
			if oldest == index {
				return
			}
		}
		var expiry *time.Timer
		expiry = time.AfterFunc(20*time.Second, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.pending[index] == part && part.expiry == expiry {
				p.discard(d, index, part)
			}
		})
		part.expiry = expiry
	}
}

func (p *webPlaylist) discard(d *desktop, index int, part *pendingPart) {
	delete(p.pending, index)
	if part.expiry != nil {
		part.expiry.Stop()
	}
	part.cancel()
	d.stream.Forget(part.media.URL)
}

func (p *webPlaylist) part(request context.Context, d *desktop, index int, manifest bool, generation uint64) (preparedMedia, func(), error) {
	if err := p.ctx.Err(); err != nil {
		return preparedMedia{}, nil, err
	}
	if m, release, ok := p.cached(d, index, manifest, generation); ok {
		return m, release, nil
	}
	// Serialize metadata lookups without blocking reads of the playing tracks.
	select {
	case p.prepare <- struct{}{}:
		defer func() { <-p.prepare }()
	case <-request.Done():
		return preparedMedia{}, nil, request.Err()
	case <-p.ctx.Done():
		return preparedMedia{}, nil, p.ctx.Err()
	}
	if err := request.Err(); err != nil {
		return preparedMedia{}, nil, err
	}
	if m, release, ok := p.cached(d, index, manifest, generation); ok {
		return m, release, nil
	}
	ctx, cancel := context.WithCancel(p.ctx)
	stop := context.AfterFunc(request, cancel)
	m, err := prepareMedia(ctx, d.stream, p.client, p.items[index], "", time.Minute, p.prefs, true)
	stop()
	if err == nil && request.Err() != nil {
		d.stream.Forget(m.URL)
		err = request.Err()
	}
	if err != nil {
		cancel()
		return preparedMedia{}, nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ctx.Err(); err != nil {
		cancel()
		d.stream.Forget(m.URL)
		return preparedMedia{}, nil, err
	}
	if p.pending == nil {
		p.pending = make(map[int]*pendingPart)
	}
	part := &pendingPart{media: m, ctx: ctx, cancel: cancel}
	p.pending[index] = part
	return m, p.retain(d, index, part), nil
}

func (p *webPlaylist) activate(d *desktop, index int, m preparedMedia) {
	p.mu.Lock()
	part := p.pending[index]
	if part == nil || part.media.URL != m.URL || p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	delete(p.pending, index)
	oldIndex, old := p.active, p.current
	if p.retiring == nil {
		p.retiring = make(map[int]retiredPart)
	}
	p.switches++
	p.retiring[oldIndex] = retiredPart{media: old, since: p.switches}
	p.stopPart()
	p.active, p.current, p.stopPart = index, m, part.cancel
	p.mu.Unlock()
	go func() {
		d.releaseWebMedia(old.URL)
		p.mu.Lock()
		if p.retiring[oldIndex].media.URL == old.URL {
			delete(p.retiring, oldIndex)
		}
		p.mu.Unlock()
	}()
	go func() {
		wait, stop := context.WithTimeout(part.ctx, 20*time.Second)
		defer stop()
		title := playlistText.Replace(m.Title)
		if window, err := potplayer.FindPlaybackWindow(wait, 0, title); err == nil {
			d.overlay(part.ctx, p.client, m, window, title, p.block, p.layout)
		}
	}()
}

type playlistVideoWriter struct {
	http.ResponseWriter
	indexEnd int64
	offset   int64
	start    func()
}

func (w *playlistVideoWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *playlistVideoWriter) WriteHeader(status int) {
	switch status {
	case http.StatusOK:
	case http.StatusPartialContent:
		if _, err := fmt.Sscanf(w.Header().Get("Content-Range"), "bytes %d-", &w.offset); err != nil {
			w.start = nil
		}
	default:
		w.start = nil
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *playlistVideoWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.offset += int64(n)
	if n > 0 && w.start != nil && w.offset-1 > w.indexEnd {
		w.start()
		w.start = nil
	}
	return n, err
}
