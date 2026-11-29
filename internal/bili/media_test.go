package bili

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestResolveBangumiKeepsSelectedSection(t *testing.T) {
	const fixture = `{"code":0,"result":{"title":"番剧","episodes":[
		{"id":100,"cid":1000,"show_title":"第1话","duration":720000},
		{"id":101,"cid":0},
		{"id":102,"cid":1002,"title":"3","long_title":"续篇","duration":800000}
	],"section":[{"episodes":[{"id":200,"cid":2000,"show_title":"花絮一"},{"id":201,"cid":2001,"show_title":"花絮二"}]}]}}`
	for _, test := range []struct {
		entry, query string
		first, id    int64
		start        int
	}{
		{"ss28747", "season_id=28747", 100, 100, 0},
		{"ep102", "ep_id=102", 100, 102, 1},
		{"ep201", "ep_id=201", 200, 201, 1},
	} {
		t.Run(test.entry, func(t *testing.T) {
			client := &Client{HTTP: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/pgc/view/web/season" || r.URL.RawQuery != test.query {
					t.Fatalf("unexpected request %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fixture))}, nil
			})}}
			list, err := client.ResolvePlaylist(context.Background(), "https://www.bilibili.com/bangumi/play/"+test.entry)
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 2 || list.Start != test.start || list.Items[0].EPID != test.first || list.Items[list.Start].EPID != test.id {
				t.Fatalf("wrong playlist %+v", list)
			}
			if test.first == 100 && (list.Items[0].DurationMS != 720000 || list.Items[0].Title != "番剧 第1话" || list.Items[1].Title != "番剧 3 续篇") {
				t.Fatalf("wrong episode metadata %+v", list.Items)
			}
		})
	}
}
