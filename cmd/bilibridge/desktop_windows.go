package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bilibridge/internal/bili"
	"bilibridge/internal/danmaku"
	"bilibridge/internal/potplayer"
	"bilibridge/internal/stream"
	"golang.org/x/sys/windows"
)

var supportedPage = regexp.MustCompile(`^/(video/BV[0-9A-Za-z]{10}|bangumi/play/(ep|ss)[1-9][0-9]{0,18})/?$`)

type desktop struct {
	ctx    context.Context
	stream *stream.Server

	mu            sync.RWMutex
	cfg           desktopConfig
	client        *bili.Client
	loginRevision uint64
	liveOpen      *liveOpening
	liveCurrent   *liveOpening
	webSessions   map[*webSession]struct{}
	webPlaylists  map[string]*webPlaylist
	hlsKey        string
	hlsOnce       sync.Once

	webMu     sync.Mutex
	webCancel context.CancelFunc

	media      map[string]albumMedia
	albumLoads map[string]*albumLoad
	albumSlots chan struct{}
	albumCtx   context.Context
	stopAlbums context.CancelFunc
}

type webSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	client *bili.Client
}

type albumLoad struct {
	done chan struct{}
	err  error
}

type albumMedia struct {
	preparedMedia
	ctx         context.Context
	cancel      context.CancelFunc
	stopOverlay context.CancelFunc
	used        time.Time
}

func runDesktop(interactive bool) error {
	instance, err := windows.CreateMutex(nil, false, winText(`Local\BiliBridgeDesktop`))
	if instance != 0 {
		defer windows.CloseHandle(instance)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if interactive {
			showAlreadyRunning()
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法创建 BiliBridge 单实例锁: %w", err)
	}
	trayUser.NewProc("SetProcessDpiAwarenessContext").Call(^uintptr(3))
	cfg, err := loadConfig(true)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", desktopAddr)
	if err != nil {
		return fmt.Errorf("BiliBridge 托盘端口无法打开: %w", err)
	}
	defer listener.Close()
	if err := registerNativeHost(); err != nil {
		return err
	}
	s, err := stream.Listen("127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &desktop{ctx: ctx, stream: s, cfg: cfg, client: bili.NewClient(""), media: make(map[string]albumMedia)}
	server := &http.Server{Handler: d, ReadHeaderTimeout: 3 * time.Second}
	defer server.Close()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Print(err)
		}
	}()
	return runTray(d)
}

func (d *desktop) settings() desktopConfig {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg
}

func (d *desktop) setSettings(cfg desktopConfig) error {
	if err := saveConfig(cfg); err != nil {
		return err
	}
	d.mu.Lock()
	d.cfg = cfg
	d.mu.Unlock()
	return nil
}

// Register before waiting for the player lock so a logout also cancels queued opens.
func (d *desktop) beginWebSession(cookie string) *webSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	client := d.client
	if client.Cookie != cookie {
		client = bili.NewClient(cookie)
	}
	// Native messaging may start a fresh desktop on demand.
	if !hasBiliSession(d.client.Cookie) && hasBiliSession(cookie) {
		d.replaceAlbumClient(client)
	}
	ctx, cancel := context.WithCancel(d.ctx)
	session := &webSession{ctx: ctx, cancel: cancel, client: client}
	if d.webSessions == nil {
		d.webSessions = make(map[*webSession]struct{})
	}
	d.webSessions[session] = struct{}{}
	context.AfterFunc(ctx, func() {
		d.mu.Lock()
		delete(d.webSessions, session)
		d.mu.Unlock()
	})
	return session
}

// Called with d.mu held. In-flight resolutions cannot publish into the new account.
func (d *desktop) replaceAlbumClient(client *bili.Client) {
	d.loginRevision++
	d.client = client
	if d.stopAlbums != nil {
		d.stopAlbums()
		d.albumCtx, d.stopAlbums = nil, nil
	}
	clear(d.albumLoads)
	for key, item := range d.media {
		item.cancel()
		d.stream.Forget(item.URL)
		delete(d.media, key)
	}
}

// Called with d.mu held. Both catalog and media requests belong to this account.
func (d *desktop) albumContext() context.Context {
	if d.albumCtx == nil {
		d.albumCtx, d.stopAlbums = context.WithCancel(d.ctx)
	}
	return d.albumCtx
}

func (d *desktop) syncAccount(cookie string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Merely visiting a page in a guest profile is not a logout.
	if d.client.Cookie != cookie && (!hasBiliSession(d.client.Cookie) || hasBiliSession(cookie)) {
		d.replaceAlbumClient(bili.NewClient(cookie))
	}
}

func (d *desktop) logout(cookie string) {
	session := biliSession(cookie)
	if session == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for playback := range d.webSessions {
		if biliSession(playback.client.Cookie) == session {
			playback.cancel()
		}
	}
	if d.liveOpen != nil && biliSession(d.liveOpen.client.Cookie) == session {
		d.liveOpen = nil
	}
	if d.liveCurrent != nil && biliSession(d.liveCurrent.client.Cookie) == session {
		d.liveCurrent = nil
	}
	if biliSession(d.client.Cookie) == session {
		d.replaceAlbumClient(bili.NewClient(""))
	} else {
		d.loginRevision++ // Invalidate any pending login verification.
	}
}

func biliSession(cookie string) string {
	request := http.Request{Header: http.Header{"Cookie": {cookie}}}
	session, err := request.Cookie("SESSDATA")
	if err != nil {
		return ""
	}
	return session.Value
}

func hasBiliSession(cookie string) bool { return biliSession(cookie) != "" }

func (d *desktop) hasSession() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return hasBiliSession(d.client.Cookie)
}

func (d *desktop) verifyLogin(ctx context.Context, cookie string) bridgeReply {
	if !hasBiliSession(cookie) {
		return bridgeReply{Error: "请先在浏览器中登录 B 站"}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	d.mu.RLock()
	revision := d.loginRevision
	d.mu.RUnlock()
	client := bili.NewClient(cookie)
	if _, err := client.AccountID(ctx); err != nil {
		return bridgeReply{Error: "暂未确认 B 站登录状态，请在网页确认已登录后重试"}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client.Cookie != cookie {
		if revision != d.loginRevision {
			return bridgeReply{Error: "登录状态已变化，请重新连接"}
		}
		d.replaceAlbumClient(client)
	}
	return bridgeReply{OK: true}
}

func localhostProof(key, challenge string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(challenge))
	return hex.EncodeToString(mac.Sum(nil))
}

func (d *desktop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != desktopAddr {
		http.NotFound(w, r)
		return
	}
	cfg := d.settings()
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet && r.URL.Path == "/ready" {
		challenge := r.Header.Get("X-BiliBridge-Challenge")
		if len(challenge) != 26 {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, localhostProof(cfg.Key, challenge))
		return
	}
	route, ok := strings.CutPrefix(r.URL.Path, "/"+cfg.Key+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.Method == http.MethodPost && route == "bridge":
		d.serveBridge(w, r)
	case r.Method == http.MethodGet && (route == "home.bbalbum" && cfg.Home ||
		route == "favorites.bbalbum" && cfg.Favorite || route == "live.bbalbum" && cfg.Live):
		d.serveCatalog(w, r, route, cfg.baseURL())
	case r.Method == http.MethodGet && strings.HasPrefix(route, "item/"):
		d.serveAlbumMedia(w, r, strings.TrimPrefix(route, "item/"), cfg)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(route, "parts/"):
		d.serveWebPart(w, r, strings.TrimPrefix(route, "parts/"))
	case cfg.Live && (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(route, "live-stream/"):
		d.serveLive(w, r, strings.TrimPrefix(route, "live-stream/"))
	case cfg.Live && (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(route, "live-hls/"):
		d.serveLiveHLS(w, r, strings.TrimPrefix(route, "live-hls/"), cfg.baseURL())
	default:
		http.NotFound(w, r)
	}
}

func (d *desktop) serveBridge(w http.ResponseWriter, r *http.Request) {
	var request bridgeRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	reply := bridgeReply{Error: "无效的浏览器请求"}
	if r.Header.Get("Origin") == "" && decoder.Decode(&request) == nil && len(request.Cookie) <= 16000 &&
		!strings.ContainsAny(request.Cookie, "\r\n") {
		switch request.Action {
		case "sync":
			d.syncAccount(request.Cookie)
			reply = bridgeReply{OK: true}
		case "logout":
			d.logout(request.Cookie)
			reply = bridgeReply{OK: true}
		case "login":
			reply = d.verifyLogin(r.Context(), request.Cookie)
		case "play":
			reply = d.play(r.Context(), request)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(reply)
}

func desktopPrefs(quality, codec int) bili.Prefs {
	prefs := bili.Prefs{
		Codecs:   []int{bili.CodecAVC, bili.CodecHEVC, bili.CodecAV1},
		AllowHDR: quality == 0 || quality == 125 || quality == 126 || quality == 127,
	}
	if _, known := bili.QualityNames[quality]; known {
		prefs.MaxQuality = quality
	}
	switch codec {
	case bili.CodecHEVC:
		prefs.Codecs = []int{bili.CodecHEVC, bili.CodecAVC, bili.CodecAV1}
	case bili.CodecAV1:
		prefs.Codecs = []int{bili.CodecAV1, bili.CodecAVC, bili.CodecHEVC}
	}
	return prefs
}

func (d *desktop) play(requestCtx context.Context, request bridgeRequest) bridgeReply {
	u, err := url.Parse(request.Ref)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return bridgeReply{Error: "无效的 B 站链接"}
	}
	var roomID int64
	if u.Host == "live.bilibili.com" && liveRoomPage.MatchString(u.Path) {
		roomID, err = strconv.ParseInt(strings.Trim(u.Path, "/"), 10, 64)
		if err != nil {
			return bridgeReply{Error: "无效的直播间编号"}
		}
	} else if u.Host != "www.bilibili.com" || !supportedPage.MatchString(u.Path) {
		return bridgeReply{Error: "当前页面不是支持的 B 站视频或剧集"}
	}
	session := d.beginWebSession(request.Cookie)
	ctx, cancel, client := session.ctx, session.cancel, session.client
	stop := context.AfterFunc(requestCtx, cancel)
	defer stop()
	d.webMu.Lock()
	defer d.webMu.Unlock()
	if ctx.Err() != nil || requestCtx.Err() != nil {
		cancel()
		return bridgeReply{Error: "播放请求已取消"}
	}
	if roomID != 0 {
		defer cancel()
		return d.playLive(ctx, client, roomID, request.Quality)
	}
	list, err := client.ResolvePlaylist(ctx, u.String())
	if err != nil {
		cancel()
		return bridgeReply{Error: err.Error()}
	}
	prefs := desktopPrefs(request.Quality, request.Codec)
	partCtx, stopPart := context.WithCancel(ctx)
	m, err := prepareMedia(partCtx, d.stream, client, list.Items[list.Start], "", time.Minute, prefs, true)
	if err != nil || !stop() || ctx.Err() != nil {
		stopPart()
		cancel()
		if err == nil {
			d.stream.Forget(m.URL)
			err = context.Canceled
		}
		return bridgeReply{Error: err.Error()}
	}
	var requested, adopted bool
	var playlistPath string
	var playlist *webPlaylist
	defer func() {
		if !adopted {
			stopPart()
			cancel()
			if playlistPath != "" {
				return // The registered playlist releases its active part on cancellation.
			}
			if requested {
				go d.releaseWebMedia(m.URL)
			} else {
				d.stream.Forget(m.URL)
			}
		}
	}()
	exe, err := d.settings().playerExe()
	if err != nil {
		return bridgeReply{Error: err.Error()}
	}
	at := time.Duration(max(0, min(request.At, max(0, m.Duration.Seconds()-1))) * float64(time.Second))
	mediaURL, _ := url.Parse(m.URL)
	name := path.Base(mediaURL.Path)
	if len(list.Items) > 1 {
		playlist = &webPlaylist{
			ctx: ctx, client: client, items: list.Items, prefs: prefs, block: request.DanmakuBlock,
			layout: request.DanmakuLayout,
			active: list.Start, current: m, stopPart: stopPart,
		}
		id := rand.Text()
		playlistPath, err = playlist.writeFile(d.settings().baseURL() + "/parts/" + id)
		if err != nil {
			return bridgeReply{Error: "无法写入 PotPlayer 播放列表"}
		}
		defer os.Remove(playlistPath)
		d.registerWebPlaylist(id, playlist)
		name = playlistText.Replace(m.Title)
	}
	old, err := pauseCurrentPlayer(requestCtx, ctx)
	defer func() {
		if !adopted {
			old.resume()
		}
	}()
	if err != nil {
		return bridgeReply{Error: err.Error()}
	}
	if ctx.Err() != nil {
		return bridgeReply{Error: "播放请求已取消"}
	}
	if playlistPath != "" {
		err = potplayer.OpenMedia(exe, playlistPath)
	} else {
		err = potplayer.OpenTracks(exe, m.URL, m.AudioURL)
	}
	if err != nil {
		return bridgeReply{Error: err.Error()}
	}
	requested = true
	ready, stopReady := context.WithTimeout(ctx, 16*time.Second)
	defer stopReady()
	if err := d.stream.WaitForVideoRead(ready, m.URL); err != nil {
		return bridgeReply{Error: "PotPlayer 未读取新视频"}
	}
	window, err := potplayer.FindPlaybackWindow(ready, 0, name)
	if err != nil {
		return bridgeReply{Error: "PotPlayer 窗口尚未就绪"}
	}
	if d.webCancel != nil {
		d.webCancel()
	}
	d.webCancel, adopted = cancel, true
	d.mu.Lock()
	d.liveCurrent = nil
	d.mu.Unlock()
	if playlist != nil {
		go watchWebPlayback(ctx, window, playlist.matchesTitle, 15*time.Second, cancel)
	} else {
		context.AfterFunc(ctx, func() { d.releaseWebMedia(m.URL) })
		go watchWebPlayback(ctx, window, func(title string) bool { return strings.Contains(title, name) }, 2*time.Second, cancel)
	}
	// Let PotPlayer finish opening both inputs before seeking.
	waitForPlayback := old.paused && old.window == window && strings.Contains(old.title, name)
	var initial time.Duration
	for {
		status, statusErr := window.Status()
		pos, positionErr := window.Position()
		playing := status == potplayer.Playing || (status == potplayer.Paused && !waitForPlayback)
		if statusErr == nil && positionErr == nil && playing &&
			(at == 0 || pos >= 250*time.Millisecond || status == potplayer.Paused) {
			initial = pos
			break
		}
		select {
		case <-ready.Done():
			return bridgeReply{Error: "PotPlayer 未能及时起播"}
		case <-time.After(120 * time.Millisecond):
		}
	}
	go d.overlay(partCtx, client, m, window, name, request.DanmakuBlock, request.DanmakuLayout)
	if at > initial+200*time.Millisecond || at < initial-2*time.Second {
		// A seek can be processed even if the window message times out while
		// the player buffers. Check the resulting position before reporting it.
		_ = window.Seek(at)
		for {
			if pos, err := window.Position(); err == nil && pos >= at-time.Second && pos <= at+2*time.Second {
				break
			}
			select {
			case <-ready.Done():
				return bridgeReply{Error: "PotPlayer 已起播，但未确认网页续播位置"}
			case <-time.After(120 * time.Millisecond):
			}
		}
	}
	return bridgeReply{
		OK: true, Height: m.Video.Height, Quality: m.Video.ID,
		QualityLabel: bili.QualityNames[m.Video.ID], Codec: m.Video.CodecID,
	}
}

func watchWebPlayback(ctx context.Context, window potplayer.Window, matches func(string) bool, grace time.Duration, cancel context.CancelFunc) {
	defer cancel()
	pid := window.PID()
	lastMatch := time.Now()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if pid == 0 || window.PID() != pid {
				return
			}
			if matches(window.Title()) {
				lastMatch = now
			} else if now.Sub(lastMatch) >= grace {
				return
			}
		}
	}
}

func (d *desktop) releaseWebMedia(mediaURL string) {
	// Keep serving the previous URL briefly while the old graph is being torn down.
	select {
	case <-time.After(2 * time.Second):
	case <-d.ctx.Done():
	}
	d.stream.Forget(mediaURL)
}

func (d *desktop) serveCatalog(w http.ResponseWriter, r *http.Request, route, prefix string) {
	d.mu.Lock()
	client, account := d.client, d.albumContext()
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	stop := context.AfterFunc(account, cancel)
	defer stop()
	var rows []catalogRow
	var err error
	if route == "live.bbalbum" {
		var rooms []bili.LiveRoom
		rooms, err = client.FollowedLive(ctx)
		rows = make([]catalogRow, 0, len(rooms))
		for _, room := range rooms {
			rows = append(rows, catalogRow{
				URL:   prefix + "/item/" + strconv.FormatInt(room.ID, 10) + ".bblive",
				Title: liveTitle(room), Author: room.Author, Thumbnail: room.Thumbnail(),
			})
		}
	} else {
		var items []bili.CatalogItem
		if route == "favorites.bbalbum" {
			items, err = client.Favorites(ctx)
		} else {
			items, err = client.Home(ctx)
		}
		rows = catalogRows(prefix, items)
	}
	if account.Err() != nil {
		http.Error(w, "账号已变化，请刷新列表", http.StatusConflict)
		return
	}
	if err != nil {
		log.Printf("catalog: %v", err)
		http.Error(w, "B站列表暂不可用", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}

type catalogRow struct {
	URL       string `json:"url"`
	Title     string `json:"title"`
	Author    string `json:"author"`
	Thumbnail string `json:"thumbnail"`
	Duration  int64  `json:"duration"`
}

func catalogRows(prefix string, items []bili.CatalogItem) []catalogRow {
	rows := make([]catalogRow, 0, len(items))
	for _, item := range items {
		author := item.Owner.Name
		if author == "" {
			author = item.Upper.Name
		}
		cover := item.Picture
		if cover == "" {
			cover = item.Cover
		}
		if strings.HasPrefix(cover, "//") {
			cover = "https:" + cover
		}
		rows = append(rows, catalogRow{URL: prefix + "/item/" + item.BVID + ".bbvideo",
			Title: item.Title, Author: author, Thumbnail: cover, Duration: int64(item.Duration) * 1000})
	}
	return rows
}

func (d *desktop) serveAlbumMedia(w http.ResponseWriter, r *http.Request, name string, cfg desktopConfig) {
	if stem, live := strings.CutSuffix(name, ".bblive"); live && cfg.Live {
		d.serveLiveItem(w, r, stem, cfg.baseURL())
		return
	}
	id, ok := strings.CutSuffix(name, ".bbvideo")
	if !ok || len(id) != 12 || !supportedPage.MatchString("/video/"+id) {
		http.Error(w, "无效的视频入口", http.StatusNotFound)
		return
	}
	separateAudio := r.URL.Query().Get("tracks") == "1"
	m, err := d.albumItem(r.Context(), id, separateAudio)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		log.Printf("album media: %v", err)
		http.Error(w, "B站流暂不可用", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	u := m.URL
	if separateAudio {
		u = d.stream.DASHURL(u)
	}
	json.NewEncoder(w).Encode(map[string]string{"url": u, "title": m.Title})
}

func (d *desktop) albumItem(request context.Context, bvid string, separateAudio bool) (preparedMedia, error) {
	key := bvid
	if separateAudio {
		key += ":tracks"
	}
	d.mu.Lock()
	client := d.client
	// Only callers resolving the same item wait for each other. If the
	// original caller disconnects, a remaining caller can take over.
	for {
		if request.Err() != nil || client != d.client || d.ctx.Err() != nil {
			d.mu.Unlock()
			return preparedMedia{}, context.Canceled
		}
		if item, cached := d.media[key]; cached {
			item.stopOverlay()
			d.activateAlbum(key, item)
			d.mu.Unlock()
			return item.preparedMedia, nil
		}
		pending := d.albumLoads[key]
		if pending == nil {
			break
		}
		d.mu.Unlock()
		select {
		case <-request.Done():
			return preparedMedia{}, request.Err()
		case <-d.ctx.Done():
			return preparedMedia{}, d.ctx.Err()
		case <-pending.done:
			if pending.err != nil && !errors.Is(pending.err, context.Canceled) {
				return preparedMedia{}, pending.err
			}
		}
		d.mu.Lock()
	}
	ctx, cancel := context.WithCancel(d.albumContext())
	load := &albumLoad{done: make(chan struct{})}
	if d.albumLoads == nil {
		d.albumLoads = make(map[string]*albumLoad)
	}
	if d.albumSlots == nil {
		d.albumSlots = make(chan struct{}, 4)
	}
	d.albumLoads[key] = load
	d.mu.Unlock()

	// The HTTP request owns preparation only. The stream must survive
	// PotPlayer closing the JSON response and then requesting the tracks.
	stop := context.AfterFunc(request, cancel)
	var m preparedMedia
	var err error
	// A scan of the whole album must not start hundreds of simultaneous
	// metadata and track downloads. Cache hits never enter this queue.
	select {
	case d.albumSlots <- struct{}{}:
		m, err = prepare(ctx, d.stream, client, bvid, "", time.Minute, desktopPrefs(0, 0), separateAudio)
		<-d.albumSlots
	case <-ctx.Done():
		err = ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer close(load.done)
	if d.albumLoads[key] == load {
		delete(d.albumLoads, key)
	}
	if !stop() || request.Err() != nil || ctx.Err() != nil || client != d.client {
		err = context.Canceled
	}
	if err != nil {
		cancel()
		if m.URL != "" {
			d.stream.Forget(m.URL)
		}
		load.err = err
		return preparedMedia{}, err
	}
	d.activateAlbum(key, albumMedia{preparedMedia: m, ctx: ctx, cancel: cancel})
	return m, nil
}

// activateAlbum updates the cache with d.mu held.
func (d *desktop) activateAlbum(key string, item albumMedia) {
	if d.media == nil {
		d.media = make(map[string]albumMedia)
	}
	if _, cached := d.media[key]; !cached && len(d.media) >= 8 {
		var oldest string
		for k, entry := range d.media {
			if oldest == "" || entry.used.Before(d.media[oldest].used) {
				oldest = k
			}
		}
		entry := d.media[oldest]
		entry.cancel()
		d.stream.Forget(entry.URL)
		delete(d.media, oldest)
	}
	client := d.client
	// The published stream can outlive its PotPlayer window. Each new open
	// needs an overlay attached to that playback, including album cache hits.
	overlayCtx, stopOverlay := context.WithCancel(item.ctx)
	item.used, item.stopOverlay = time.Now(), stopOverlay
	d.media[key] = item
	go func() {
		defer stopOverlay()
		wait, stop := context.WithTimeout(overlayCtx, 20*time.Second)
		defer stop()
		window, err := potplayer.FindPlaybackWindow(wait, 0, item.Title)
		if err == nil {
			d.overlay(overlayCtx, client, item.preparedMedia, window, item.Title, danmakuBlock{}, danmaku.Layout{})
		}
	}()
}

func (b danmakuBlock) excludes(item bili.Danmaku) bool {
	switch item.Mode {
	case 1, 2, 3:
		return b.Scroll
	case 4:
		return b.Bottom
	case 5:
		return b.Top
	default:
		return false
	}
}

func (d *desktop) overlay(ctx context.Context, client *bili.Client, m preparedMedia, w potplayer.Window, title string, block danmakuBlock, layout danmaku.Layout) {
	danmaku.Show(ctx, w, title, m.Video.Width, m.Video.Height, layout,
		func() (bool, int) {
			cfg := d.settings()
			return cfg.Danmaku, cfg.DanmakuOpacity
		},
		func(ctx context.Context, segment int) ([]bili.Danmaku, error) {
			if time.Duration(segment-1)*6*time.Minute > m.Duration {
				return nil, nil
			}
			items, err := client.DanmakuSegment(ctx, m.CID, m.AID, segment)
			if block != (danmakuBlock{}) {
				items = slices.DeleteFunc(items, block.excludes)
			}
			return items, err
		})
}
