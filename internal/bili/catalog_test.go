package bili

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestFavoritesAcrossFoldersKeepsNewest200(t *testing.T) {
	client := NewClient("")
	client.HTTP.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		var data any
		switch r.URL.Path {
		case "/x/web-interface/nav":
			data = map[string]any{"isLogin": true, "mid": 1}
		case "/x/v3/fav/folder/created/list-all":
			data = map[string]any{"list": []map[string]int{{"id": 1}, {"id": 2}, {"id": 3}}}
		case "/x/v3/fav/resource/list":
			folder, _ := strconv.Atoi(r.URL.Query().Get("media_id"))
			page, _ := strconv.Atoi(r.URL.Query().Get("pn"))
			total := map[int]int{1: 205, 2: 100, 3: 1}[folder]
			first := (page - 1) * 20
			if total == 0 || first >= total {
				t.Fatalf("requested page %d after end of folder %d", page, folder)
			}
			var items []CatalogItem
			for i := first; i < min(page*20, total); i++ {
				items = append(items, CatalogItem{
					BVID: fmt.Sprintf("BV%010d", folder*1000+i), Title: "video",
					Added: int64(10000 - folder*1000 - i),
				})
			}
			data = map[string]any{"medias": items, "has_more": page*20 < total}
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		raw, err := json.Marshal(map[string]any{"code": 0, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	videos, err := client.Favorites(t.Context())
	if err != nil || len(videos) != 200 {
		t.Fatalf("received %d videos, err %v", len(videos), err)
	}
	for i, video := range videos {
		if want := fmt.Sprintf("BV%010d", 1000+i); video.BVID != want {
			t.Fatalf("item %d: got %s, want %s", i, video.BVID, want)
		}
	}
}
