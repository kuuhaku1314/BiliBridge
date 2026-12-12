package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bilibridge/internal/mp4"
)

func TestNewFileRejectsInvalidIndexSizeBeforeFetching(t *testing.T) {
	for _, end := range []int64{-1, maxTrackHeadBytes} {
		if _, err := NewFile(t.Context(), nil, nil, 100, end, true); err == nil {
			t.Fatalf("accepted invalid audio index end %d", end)
		}
	}
}

func TestNewFileAndMediaResumeShortCDNResponses(t *testing.T) {
	box := func(kind string, parts ...[]byte) []byte {
		b := append(make([]byte, 4), kind...)
		b = append(b, bytes.Join(parts, nil)...)
		binary.BigEndian.PutUint32(b, uint32(len(b)))
		return b
	}
	stsd := box("stsd", make([]byte, 12), []byte("avc1"))
	trak := box("trak", box("tkhd", make([]byte, 24)), box("mdia", box("minf", box("stbl", stsd))))
	sidx := &mp4.Sidx{Timescale: 1, Refs: []mp4.SidxRef{{Size: 8, Duration: 1}}}
	head := bytes.Join([][]byte{box("ftyp"), box("moov", box("mvhd", make([]byte, 100)), trak), sidx.Marshal()}, nil)
	source := append(bytes.Clone(head), []byte("abcdefgh")...)
	size := len(head)

	var primary, backup atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primary.Add(1)
		var start, end int
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || end >= len(source) || start+3 > end {
			t.Errorf("unexpected primary range %q", r.Header.Get("Range"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(source)))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(source[start : start+3])
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backup.Add(1)
		want := fmt.Sprintf("bytes=3-%d", size-1)
		if strings.HasSuffix(r.URL.Path, "/media") {
			want = fmt.Sprintf("bytes=%d-%d", size+3, len(source)-1)
		}
		if got := r.Header.Get("Range"); got != want {
			t.Errorf("backup range %q, want %q", got, want)
		}
		http.ServeContent(w, r, "source.mp4", time.Time{}, bytes.NewReader(source))
	}))
	defer second.Close()
	upstream := func(name string) *Upstream {
		return NewUpstream(name, []string{first.URL + "/" + name, second.URL + "/" + name}, nil, nil)
	}
	f, err := NewFile(t.Context(), upstream("video"), upstream("audio"), int64(size-1), int64(size-1), true)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.Layout.Header, head) || !bytes.Equal(f.audio.Layout.Header, head) {
		t.Fatal("initial indexes differed after resuming")
	}
	f.tracks[0] = upstream("media")
	var out bytes.Buffer
	if err := f.WriteRange(t.Context(), &out, int64(size), int64(len(source))); err != nil || out.String() != "abcdefgh" {
		t.Fatalf("media %q, error %v", out.String(), err)
	}
	if primary.Load() != 3 || backup.Load() != 3 {
		t.Fatalf("requests: primary %d, backup %d", primary.Load(), backup.Load())
	}
}

func TestNewFileCancelsOtherIndexOnFailure(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			select {
			case <-started:
				w.WriteHeader(http.StatusGone)
			case <-r.Context().Done():
			}
			return
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer origin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	slow := NewUpstream("video", []string{origin.URL + "/slow"}, nil, nil)
	bad := NewUpstream("audio", []string{origin.URL + "/bad"}, nil, nil)
	if _, err := NewFile(ctx, slow, bad, 16, 16, true); err == nil || ctx.Err() != nil {
		t.Fatalf("expected immediate failure from bad index, got %v (context %v)", err, ctx.Err())
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("other index download was left running")
	}
}

func TestWriteRangeLimitsAndReusesUpstreamRead(t *testing.T) {
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("Range"); got != "bytes=1-4" {
			t.Errorf("upstream Range = %q, want bytes=1-4", got)
		}
		http.ServeContent(w, r, "source.mp4", time.Time{}, bytes.NewReader([]byte("abcdef")))
	}))
	defer origin.Close()

	f := &File{
		Layout: &mp4.Layout{
			Size: 6,
			Pieces: []mp4.Piece{
				{Track: mp4.TrackVideo, Off: 0, Src: 0, Size: 3},
				{Track: mp4.TrackVideo, Off: 3, Src: 3, Size: 3},
			},
		},
		tracks: [2]*Upstream{NewUpstream("video", []string{origin.URL}, make(http.Header), nil)},
	}
	var out bytes.Buffer
	if err := f.WriteRange(t.Context(), &out, 1, 5); err != nil {
		t.Fatal(err)
	}
	if out.String() != "bcde" || requests.Load() != 1 {
		t.Fatalf("wrote %q using %d requests, want bcde in one request", out.String(), requests.Load())
	}
}

func TestPublishedAudioSupportsByteRanges(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4a", time.Time{}, bytes.NewReader([]byte("abcdef")))
	}))
	defer origin.Close()
	s := &Server{base: "http://127.0.0.1:1", files: make(map[string]publication)}
	f := &File{
		Layout: &mp4.Layout{Size: 99},
		audio: &File{
			Layout: &mp4.Layout{Size: 6, Pieces: []mp4.Piece{{Track: mp4.TrackAudio, Size: 6}}},
			tracks: [2]*Upstream{mp4.TrackAudio: NewUpstream("audio", []string{origin.URL}, make(http.Header), nil)},
		},
	}
	media := s.AddMP4(t.Context(), f, "Two tracks", 0)
	audio := s.AudioURL(media)
	req := httptest.NewRequest(http.MethodGet, audio, nil)
	req.Header.Set("Range", "bytes=2-4")
	response := httptest.NewRecorder()
	s.ServeHTTP(response, req)
	result := response.Result()
	defer result.Body.Close()
	data, err := io.ReadAll(result.Body)
	if err != nil || result.StatusCode != http.StatusPartialContent || result.Header.Get("Content-Range") != "bytes 2-4/6" || string(data) != "cde" {
		t.Fatalf("audio response %d %q %q, err %v", result.StatusCode, result.Header.Get("Content-Range"), data, err)
	}
}
