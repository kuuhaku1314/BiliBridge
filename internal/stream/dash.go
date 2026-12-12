package stream

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"bilibridge/internal/mp4"
)

func (s *Server) serveDASH(w http.ResponseWriter, r *http.Request, f *File, id, name string) {
	video := s.base + "/v/" + id + "/" + url.PathEscape(name) + ".mp4"
	serveManifest(w, r, f, name, video, s.AudioURL(video))
}

// ServePlaylistManifest uses stable playlist track URLs while keeping the index
// ranges and initialization ranges of the currently published media.
func (s *Server) ServePlaylistManifest(w http.ResponseWriter, r *http.Request, mediaURL, videoURL, audioURL string) {
	mediaPath, local := strings.CutPrefix(mediaURL, s.base+"/v/")
	id, _, ok := strings.Cut(mediaPath, "/")
	s.mu.Lock()
	f := s.files[id].file
	s.mu.Unlock()
	if !local || !ok || f == nil || f.audio == nil {
		http.NotFound(w, r)
		return
	}
	serveManifest(w, r, f, "playlist", videoURL, audioURL)
}

func serveManifest(w http.ResponseWriter, r *http.Request, f *File, name, videoURL, audioURL string) {
	var manifest bytes.Buffer
	manifest.WriteString(xml.Header)
	fmt.Fprintf(&manifest, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011" type="static" minBufferTime="PT1.5S" mediaPresentationDuration="PT%.3fS"><Period>`,
		max(f.Layout.Duration, f.audio.Layout.Duration))
	writeDASHTrack(&manifest, f.Layout, "video", videoURL)
	writeDASHTrack(&manifest, f.audio.Layout, "audio", audioURL)
	manifest.WriteString("</Period></MPD>")
	w.Header().Set("Content-Type", "application/dash+xml")
	http.ServeContent(w, r, name+".mpd", time.Time{}, bytes.NewReader(manifest.Bytes()))
}

func writeDASHTrack(manifest *bytes.Buffer, layout *mp4.Layout, kind, mediaURL string) {
	bandwidth := max(1, int64(float64(layout.Size)*8/layout.Duration))
	fmt.Fprintf(manifest, `<AdaptationSet contentType="%s" mimeType="%s/mp4"><Representation id="%s" bandwidth="%d"><BaseURL>`,
		kind, kind, kind, bandwidth)
	xml.EscapeText(manifest, []byte(mediaURL))
	fmt.Fprintf(manifest, `</BaseURL><SegmentBase indexRange="%d-%d" indexRangeExact="true"><Initialization range="0-%d"/></SegmentBase></Representation></AdaptationSet>`,
		layout.InitSize, len(layout.Header)-1, layout.InitSize-1)
}
