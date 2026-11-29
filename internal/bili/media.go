package bili

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var bangumiPath = regexp.MustCompile(`^/bangumi/play/(ep|ss)([1-9][0-9]{0,18})/?$`)

type Media struct {
	Title      string
	BVID       string
	CID        int64
	AID        int64
	EPID       int64
	DurationMS int64
}

// Playlist contains the media in playback order and the selected zero-based index.
type Playlist struct {
	Items []Media
	Start int
}

func (c *Client) Resolve(ctx context.Context, ref string) (Media, error) {
	list, err := c.ResolvePlaylist(ctx, ref)
	if err != nil {
		return Media{}, err
	}
	return list.Items[list.Start], nil
}

func (c *Client) ResolvePlaylist(ctx context.Context, ref string) (Playlist, error) {
	if u, err := url.Parse(ref); err == nil && u.Scheme == "https" && u.Host == "www.bilibili.com" {
		if match := bangumiPath.FindStringSubmatch(u.Path); match != nil {
			return c.resolveBangumi(ctx, match[1], match[2])
		}
	}
	bvid, page, err := ParseVideoRef(ref)
	if err != nil {
		return Playlist{}, err
	}
	view, err := c.View(ctx, bvid)
	if err != nil {
		return Playlist{}, err
	}
	if page < 1 || page > len(view.Pages) {
		if view.CID <= 0 {
			return Playlist{}, errors.New("B站没有返回可用的分 P")
		}
		return Playlist{Items: []Media{{Title: view.Title, BVID: bvid, CID: view.CID, AID: view.AID}}}, nil
	}
	if view.Pages[page-1].CID <= 0 {
		return Playlist{}, errors.New("B站没有返回可用的分 P")
	}
	var list Playlist
	for i, part := range view.Pages {
		if part.CID <= 0 {
			continue
		}
		if i+1 == page {
			list.Start = len(list.Items)
		}
		list.Items = append(list.Items, Media{
			Title: view.PageTitle(i + 1), BVID: bvid, CID: part.CID, AID: view.AID,
			DurationMS: int64(part.Duration) * 1000,
		})
	}
	return list, nil
}

type episode struct {
	ID         int64  `json:"id"`
	AID        int64  `json:"aid"`
	CID        int64  `json:"cid"`
	BVID       string `json:"bvid"`
	Title      string `json:"title"`
	LongTitle  string `json:"long_title"`
	ShowTitle  string `json:"show_title"`
	DurationMS int64  `json:"duration"`
}

func (c *Client) resolveBangumi(ctx context.Context, kind, id string) (Playlist, error) {
	var selected int64
	key := "season_id"
	if kind == "ep" {
		key = "ep_id"
		var err error
		selected, err = strconv.ParseInt(id, 10, 64)
		if err != nil {
			return Playlist{}, errors.New("无效的 B 站剧集编号")
		}
	}
	var season struct {
		Title    string    `json:"title"`
		Episodes []episode `json:"episodes"`
		Section  []struct {
			Episodes []episode `json:"episodes"`
		} `json:"section"`
	}
	if err := c.get(ctx, "https://api.bilibili.com/pgc/view/web/season?"+key+"="+id, &season); err != nil {
		return Playlist{}, err
	}
	if list, ok := episodePlaylist(season.Title, season.Episodes, selected); ok {
		return list, nil
	}
	for _, section := range season.Section {
		if list, ok := episodePlaylist(season.Title, section.Episodes, selected); ok {
			return list, nil
		}
	}
	return Playlist{}, errors.New("B站没有返回可用的剧集播放信息")
}

func episodePlaylist(title string, episodes []episode, selected int64) (Playlist, bool) {
	list := Playlist{Start: -1}
	for _, ep := range episodes {
		if ep.ID <= 0 || ep.CID <= 0 {
			continue
		}
		if ep.ID == selected || (selected == 0 && list.Start == -1) {
			list.Start = len(list.Items)
		}
		label := ep.ShowTitle
		if label == "" {
			label = strings.TrimSpace(ep.Title + " " + ep.LongTitle)
		}
		list.Items = append(list.Items, Media{
			Title: strings.TrimSpace(title + " " + label), BVID: ep.BVID, CID: ep.CID, AID: ep.AID,
			EPID: ep.ID, DurationMS: ep.DurationMS,
		})
	}
	return list, list.Start >= 0
}

func (c *Client) MediaPlayURL(ctx context.Context, m Media) (*PlayInfo, error) {
	if m.EPID == 0 {
		return c.PlayURL(ctx, m.BVID, m.CID)
	}
	query := url.Values{
		"ep_id": {strconv.FormatInt(m.EPID, 10)}, "avid": {strconv.FormatInt(m.AID, 10)},
		"cid": {strconv.FormatInt(m.CID, 10)}, "qn": {"127"}, "fnval": {"4048"}, "fourk": {"1"},
	}
	var result struct {
		PlayInfo
		Preview int `json:"is_preview"`
	}
	if err := c.get(ctx, "https://api.bilibili.com/pgc/player/web/playurl?"+query.Encode(), &result); err != nil {
		return nil, err
	}
	if result.Preview != 0 || result.Dash == nil || len(result.Dash.Video) == 0 {
		return nil, errors.New("B站未向当前账号返回本集的完整 DASH 流")
	}
	return &result.PlayInfo, nil
}
