package bili

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFollowedLiveListsOnlyOnAirRooms(t *testing.T) {
	client := NewClient("SESSDATA=fixture")
	client.HTTP.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.live.bilibili.com" || r.URL.Query().Get("hit_ab") != "true" ||
			r.Header.Get("Cookie") != "SESSDATA=fixture" {
			t.Error("unexpected followed live request")
		}
		body := `{"code":0,"data":{"rooms":[{"room_id":8,"live_status":0},
			{"room_id":9,"live_status":1,"uname":"主播","cover_from_user":0,"face":"https://i0.hdslb.com/avatar.jpg"},
			{"room_id":10,"live_status":2}],"list":[{"room_id":9,"live_status":1},
			{"room_id":11,"live_status":1,"cover_from_user":1,"user_cover":"//i0.hdslb.com/room.jpg",
			"keyframe":"https://i0.hdslb.com/keyframe.jpg","face":"https://i0.hdslb.com/avatar.jpg"}]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	rooms, err := client.FollowedLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rooms) != 2 || rooms[0].ID != 9 || rooms[0].Author != "主播" ||
		rooms[0].Thumbnail() != "https://i0.hdslb.com/avatar.jpg" ||
		rooms[1].ID != 11 || rooms[1].Thumbnail() != "https://i0.hdslb.com/room.jpg" {
		t.Fatalf("unexpected followed rooms: %+v", rooms)
	}
}

func TestMixedLiveRoomFallsBackAfterInvalidFLVMirrors(t *testing.T) {
	const flv = "FLV\x01\x05\x00\x00\x00\x09\x00\x00\x00\x00"
	for _, tc := range []struct {
		name, hls string
		validFLV  bool
		stall     bool
		request   int
		stallHLS  bool
	}{
		{name: "FLV preferred", hls: "/index.m3u8", validFLV: true},
		{name: "HLS fallback", hls: "/index.m3u8"},
		{name: "stalled FLV leaves time for HLS", hls: "/index.m3u8", stall: true},
		{name: "FLV only", validFLV: true},
		{name: "requested HLS quality beats different FLV quality", hls: "/index.m3u8", validFLV: true, request: 250},
		{name: "stalled preferred HLS leaves time for fallback FLV", hls: "/index.m3u8", validFLV: true, request: 250, stallHLS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var flvReads, hlsReads atomic.Int32
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/bad.flv":
					flvReads.Add(1)
					if tc.stall {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
						return
					}
					io.WriteString(w, "<html>mirror unavailable</html>")
				case "/second.flv":
					flvReads.Add(1)
					if tc.validFLV {
						io.WriteString(w, flv)
					} else {
						http.Error(w, "offline", http.StatusBadGateway)
					}
				case "/index.m3u8":
					hlsReads.Add(1)
					if tc.stallHLS {
						<-r.Context().Done()
						return
					}
					io.WriteString(w, "#EXTM3U\n")
				}
			}))
			defer cdn.Close()
			streams := fmt.Sprintf(`{"protocol_name":"http_stream","format":[{"format_name":"flv","codec":[{"base_url":"/bad.flv","url_info":[{"host":%q}]},{"base_url":"/second.flv","current_qn":400,"url_info":[{"host":%q}]}]}]}`, cdn.URL, cdn.URL)
			if tc.hls != "" {
				streams += fmt.Sprintf(`,{"protocol_name":"http_hls","format":[{"format_name":"ts","codec":[{"base_url":%q,"current_qn":250,"url_info":[{"host":%q}]}]}]}`, tc.hls, cdn.URL)
			}
			client := NewClient("")
			client.HTTP.Transport = testTransport(func(*http.Request) (*http.Response, error) {
				body := `{"code":0,"data":{"live_status":1,"playurl_info":{"playurl":{"stream":[` + streams + `]}}}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			p, err := client.ResolveLive(ctx, 42, tc.request)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.validFLV || tc.request == 250 && !tc.stallHLS {
				if p.HLSURL != cdn.URL+tc.hls || p.Quality != 250 {
					t.Fatalf("expected HLS fallback, got %+v", p)
				}
				if tc.request == 250 && flvReads.Load() != 0 {
					t.Fatal("probed other qualities before the requested HLS source")
				}
				return
			}
			if p.HLSURL != "" || (hlsReads.Load() > 0) != tc.stallHLS || (tc.hls == "" && flvReads.Load() != 0) {
				t.Fatalf("unexpected playback %+v; probed FLV=%d HLS=%d", p, flvReads.Load(), hlsReads.Load())
			}
			source, err := client.OpenLive(t.Context(), 42, tc.request)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			body, err := io.ReadAll(source)
			if err != nil || string(body) != flv || source.Quality != 400 {
				t.Fatalf("expected complete FLV, got quality=%d body=%q err=%v", source.Quality, body, err)
			}
		})
	}
}

func TestLiveSourcesPreferRequestedQualityAndReportFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested int
		query     string
		want      int
		label     string
	}{
		{name: "web quality", requested: 250, query: "250", want: 250, label: "超清"},
		{name: "album defaults to source", query: "10000", want: 400, label: "蓝光"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("")
			client.HTTP.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				if got := r.URL.Query().Get("qn"); got != tc.query {
					t.Errorf("requested qn=%s, want %s", got, tc.query)
				}
				body := `{"code":0,"data":{"live_status":1,"playurl_info":{"playurl":{
					"g_qn_desc":[{"qn":250,"desc":"超清"},{"qn":400,"desc":"蓝光"}],
					"stream":[{"format":[{"format_name":"flv","codec":[
						{"current_qn":400,"base_url":"/blue.flv","url_info":[{"host":"https://cdn.example"}]},
						{"current_qn":250,"base_url":"/super.flv","url_info":[{"host":"https://cdn.example"}]}
					]}]}]
				}}}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			sources, err := client.liveSources(t.Context(), 42, tc.requested)
			if err != nil {
				t.Fatal(err)
			}
			if len(sources) != 2 || sources[0].quality != tc.want || sources[0].label != tc.label {
				t.Fatalf("unexpected live sources: %+v", sources)
			}
		})
	}
}

func TestResolveLiveHLSOnlyRoom(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://live.bilibili.com/308543" {
			t.Error("missing live room referer")
		}
		if r.URL.Path == "/available/index.m3u8" {
			io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:7\n")
			return
		}
		io.WriteString(w, "<html>line unavailable</html>")
	}))
	defer cdn.Close()

	client := NewClient("")
	client.HTTP.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		query := r.URL.Query()
		if query.Get("protocol") != "0,1" || query.Get("format") != "0,1,2" || query.Get("qn") != "10000" {
			t.Errorf("unexpected format query: %s", r.URL.RawQuery)
		}
		body := `{"code":0,"data":{"live_status":1,"playurl_info":{"playurl":{
			"g_qn_desc":[{"qn":250,"desc":"超清"}],
			"stream":[{"protocol_name":"http_hls","format":[{"format_name":"fmp4","codec":[
				{"base_url":"/index.m3u8","current_qn":250,
				"url_info":[{"host":"` + cdn.URL + `/unavailable"},{"host":"` + cdn.URL + `/available"}]}
			]}]}]
		}}}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	playback, err := client.ResolveLive(t.Context(), 308543, 10000)
	if err != nil {
		t.Fatal(err)
	}
	if playback.HLSURL != cdn.URL+"/available/index.m3u8" || playback.Quality != 250 || playback.QualityLabel != "超清" {
		t.Fatalf("unexpected HLS playback: %+v", playback)
	}
}
