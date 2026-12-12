package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/timothydodd/couchside/internal/config"
	"github.com/timothydodd/couchside/internal/db"
	"github.com/timothydodd/couchside/internal/probe"
	"github.com/timothydodd/couchside/internal/transcode"
)

// jellyServer is a passwordless server with the Jellyfin mode on, one film
// in each of two libraries and a show, and the files on disk (empty ones:
// what the scan stored is used when ffprobe can't read them).
func jellyServer(t *testing.T, on bool) (*Server, *httptest.Server) {
	t.Helper()
	ctx, dir := context.Background(), t.TempDir()
	d, err := db.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	web := filepath.Join(dir, "jf")
	_ = os.Mkdir(web, 0o755)
	for _, f := range []string{"index.html", "manifest.json", "config.json"} {
		_ = os.WriteFile(filepath.Join(web, f), []byte("<html>jellyfin web"), 0o644)
	}
	s, err := New(d, config.Config{DataDir: dir, CacheDir: dir, Jellyfin: on, JellyfinWeb: web, FFprobe: "no-such-ffprobe"}, nil, nil, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	dur := 1000.0
	add := func(lib, item int64, ep *int64, name, vc, ac string) int64 {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte("0123456789"), 0o644)
		id, err := d.UpsertFile(ctx, db.File{LibraryID: lib, MediaItemID: item, EpisodeID: ep, Path: p, Size: 10, Mtime: 1, DurationSec: &dur,
			Container: strings.TrimPrefix(filepath.Ext(name), "."), VideoCodec: vc, AudioCodec: ac}, 1)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, _ := d.CreateLibrary(ctx, "Kids", dir, "movies")
	b, _ := d.CreateLibrary(ctx, "Films", dir+"/b", "movies")
	tv, _ := d.CreateLibrary(ctx, "TV", dir+"/tv", "tv")
	m1, _, _ := d.EnsureItem(ctx, a, "movie", "Cartoon", 2001)
	add(a, m1, nil, "cartoon.mp4", "h264", "aac")
	m2, _, _ := d.EnsureItem(ctx, b, "movie", "Thriller", 1999)
	add(b, m2, nil, "thriller.mkv", "hevc", "dts")
	show, _, _ := d.EnsureItem(ctx, tv, "series", "Show", 2010)
	for _, n := range []int{1, 2} {
		ep, _ := d.EnsureEpisode(ctx, show, 1, n, "", "")
		add(tv, show, &ep, "show"+string(rune('0'+n))+".mp4", "h264", "aac")
	}
	return s, ts
}

const jfHeader = `MediaBrowser Client="Jellyfin Roku", Device="Den, TV", Version="3.2.6", DeviceId="abc", Token="`

type jfResult struct {
	Items            []jm
	TotalRecordCount int
}

func (l jfResult) names() string {
	var out []string
	for _, m := range l.Items {
		out = append(out, m["Name"].(string))
	}
	return strings.Join(out, ",")
}

func jfSignIn(t *testing.T, base, name string) (*testClient, string) {
	t.Helper()
	c := newClient(t, base)
	c.header = map[string]string{"Authorization": jfHeader + `"`}
	var in struct {
		AccessToken string
		User        struct{ Id string }
	}
	if code := c.do("POST", "/Users/AuthenticateByName?format=json", map[string]string{"Username": name, "Pw": ""}, &in); code != 200 || in.AccessToken == "" {
		t.Fatalf("sign in as %s = %d %+v", name, code, in)
	}
	c.header["Authorization"] = jfHeader + in.AccessToken + `"`
	return c, in.AccessToken
}

func adminName(t *testing.T, s *Server) string {
	t.Helper()
	p, err := s.db.Profile(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return p.Name
}

func TestJellyfinOff(t *testing.T) {
	_, ts := jellyServer(t, false)
	res, err := http.Get(ts.URL + "/System/Info/Public")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") == "application/json" {
		t.Fatal("Jellyfin routes answer with the setting off")
	}
}

func TestJellyfinBrowseAndPlay(t *testing.T) {
	s, ts := jellyServer(t, true)
	anon := newClient(t, ts.URL)
	var info jm
	if code := anon.do("GET", "/System/Info/Public", nil, &info); code != 200 || info["ProductName"] != "Jellyfin Server" {
		t.Fatalf("public info = %d %v", code, info)
	}
	for _, p := range []string{"/UserViews", "/Items?recursive=true", "/Videos/" + jfID(jfMovieSeries, 1) + "/stream"} {
		if code := anon.do("GET", p, nil, nil); code != 401 {
			t.Errorf("%s without a token = %d", p, code)
		}
	}
	c, token := jfSignIn(t, ts.URL, adminName(t, s))

	// A cookie session of Couchside's own must not open these routes.
	web := newClient(t, ts.URL)
	if code := web.do("POST", "/api/auth/pick", map[string]any{"profileId": 1}, nil); code != 200 {
		t.Fatalf("pick = %d", code)
	}
	if code := web.do("GET", "/UserViews", nil, nil); code != 401 {
		t.Errorf("cookie on a Jellyfin route = %d", code)
	}

	var views, list jfResult
	c.do("GET", "/UserViews", nil, &views)
	if views.names() != "Movies,TV Shows" {
		t.Fatalf("views = %s", views.names())
	}
	movies := views.Items[0]["Id"].(string)
	c.do("GET", "/Users/x/Items?ParentId="+movies+"&SortBy=SortName&SortOrder=Descending", nil, &list)
	if list.names() != "Thriller,Cartoon" {
		t.Errorf("movies, descending = %s", list.names())
	}
	c.do("GET", "/emby/Items?parentId="+movies+"&limit=1&startIndex=1", nil, &list)
	if list.names() != "Thriller" || list.TotalRecordCount != 2 {
		t.Errorf("page 2 = %s of %d", list.names(), list.TotalRecordCount)
	}
	c.do("GET", "/Items?parentId="+views.Items[1]["Id"].(string), nil, &list)
	show := list.Items[0]["Id"].(string)
	c.do("GET", "/Shows/"+show+"/Seasons", nil, &list)
	if list.names() != "Season 1" {
		t.Fatalf("seasons = %s", list.names())
	}
	c.do("GET", "/Shows/"+show+"/Episodes?seasonId="+list.Items[0]["Id"].(string), nil, &list)
	if len(list.Items) != 2 || list.Items[1]["IndexNumber"] != 2.0 || list.Items[1]["SeriesId"] != show {
		t.Fatalf("episodes = %v", list.Items)
	}
	ep1 := list.Items[0]["Id"].(string)

	profile := func(v string) jm {
		return jm{"DeviceProfile": jm{"MaxStreamingBitrate": "100000000",
			"DirectPlayProfiles":  []jm{{"Type": "Video", "Container": "mp4,mkv", "VideoCodec": v, "AudioCodec": "aac"}},
			"TranscodingProfiles": []jm{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "MaxAudioChannels": 2}}},
			"AudioStreamIndex": "1", "SubtitleStreamIndex": -1}
	}
	var pi struct {
		MediaSources  []jm
		PlaySessionId string
	}
	if code := c.do("POST", "/Items/"+ep1+"/PlaybackInfo", profile("h264"), &pi); code != 200 || pi.MediaSources[0]["SupportsDirectPlay"] != true {
		t.Fatalf("playback info = %d %+v", code, pi)
	}
	if p := pi.MediaSources[0]["Path"].(string); strings.ContainsAny(p, `/\`) {
		t.Errorf("a server path leaked: %s", p)
	}
	// The file itself, with the token in the address as a TV's player sends it.
	res, err := http.Get(ts.URL + "/videos/" + ep1 + "/stream.mp4?static=true&ApiKey=" + token)
	if err != nil || res.StatusCode != 200 || res.ContentLength != 10 {
		t.Fatalf("stream = %v %v", res, err)
	}
	res.Body.Close()

	// A film the TV can't play gets HLS, with the reasons.
	var film jfResult
	c.do("GET", "/Items?searchTerm=thriller&includeItemTypes=Movie", nil, &film)
	if film.names() != "Thriller" {
		t.Fatalf("search = %s", film.names())
	}
	id := film.Items[0]["Id"].(string)
	c.do("POST", "/Items/"+id+"/PlaybackInfo", profile("h264"), &pi)
	u, _ := pi.MediaSources[0]["TranscodingUrl"].(string)
	if pi.MediaSources[0]["SupportsDirectPlay"] != false || !strings.Contains(u, "VideoCodecNotSupported,AudioCodecNotSupported") {
		t.Fatalf("HEVC film: %v", pi.MediaSources[0])
	}

	// After a failed stream the web client asks for one with nothing copied.
	plan := func(extra jm) transcode.Request {
		t.Helper()
		body := profile("h264")
		for k, v := range extra {
			body[k] = v
		}
		if code := c.do("POST", "/Items/"+ep1+"/PlaybackInfo", body, &pi); code != 200 {
			t.Fatalf("playback info = %d", code)
		}
		s.jelly.mu.Lock()
		defer s.jelly.mu.Unlock()
		return s.jelly.plays[pi.PlaySessionId].req
	}
	if r := plan(jm{"EnableDirectPlay": false}); !r.AllowCopyVideo || !r.AllowCopyAudio || r.EvenSegments || r.MaxSegmentBytes == 0 {
		t.Errorf("a copy wasn't offered: %+v", r)
	}
	if r := plan(jm{"EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false, "AllowAudioStreamCopy": nil}); r.AllowCopyVideo || r.AllowCopyAudio {
		t.Errorf("a retry was given the same copy: %+v", r)
	}
	roku := c.header["Authorization"]
	c.header["Authorization"] = strings.Replace(roku, "Jellyfin Roku", "Jellyfin Web", 1)
	if r := plan(jm{"EnableDirectPlay": false}); !r.AllowCopyVideo || !r.EvenSegments || r.MaxSegmentBytes != 0 {
		t.Errorf("the web client's copy isn't checked for even segments: %+v", r)
	}
	c.header["Authorization"] = roku
	c.do("POST", "/Items/"+id+"/PlaybackInfo", profile("h264"), &pi)

	// Starting doesn't touch the place; stopping saves it, and Resume has it.
	c.do("POST", "/Sessions/Playing", jm{"ItemId": id, "PositionTicks": 0}, nil)
	if code := c.do("POST", "/Sessions/Playing/Stopped", jm{"ItemId": id, "PositionTicks": 300 * ticks, "PlaySessionId": pi.PlaySessionId}, nil); code != 204 {
		t.Fatalf("stopped = %d", code)
	}
	c.do("GET", "/UserItems/Resume?mediaTypes=Video", nil, &list)
	if list.names() != "Thriller" || list.Items[0]["UserData"].(map[string]any)["PlaybackPositionTicks"] != float64(300*ticks) {
		t.Fatalf("resume = %v", list.Items)
	}
	c.do("POST", "/Sessions/Playing", jm{"ItemId": id}, nil)
	c.do("GET", "/UserItems/Resume", nil, &list)
	if len(list.Items) != 1 {
		t.Error("starting wiped the place")
	}

	// Watched moves Next Up on.
	c.do("POST", "/UserPlayedItems/"+ep1, nil, nil)
	c.do("GET", "/Shows/NextUp", nil, &list)
	if len(list.Items) != 1 || list.Items[0]["IndexNumber"] != 2.0 {
		t.Errorf("next up = %v", list.Items)
	}
	c.do("POST", "/UserFavoriteItems/"+show, nil, nil)
	c.do("GET", "/Items?filters=IsFavorite&recursive=true", nil, &list)
	if list.names() != "Show" {
		t.Errorf("favourites = %s", list.names())
	}

	// Signing out ends the token.
	c.do("POST", "/Sessions/Logout", nil, nil)
	if code := c.do("GET", "/UserViews", nil, nil); code != 401 {
		t.Errorf("after signing out = %d", code)
	}
}

// A profile limited to a library sees, plays and marks only what's in it.
func TestJellyfinRespectsLimits(t *testing.T) {
	_, ts := jellyServer(t, true)
	admin := newClient(t, ts.URL)
	admin.do("POST", "/api/auth/pick", map[string]any{"profileId": 1}, nil)
	var kid db.Profile
	if code := admin.do("POST", "/api/accounts", map[string]any{"name": "Kid", "libraries": []int64{1}}, &kid); code != 201 {
		t.Fatalf("create = %d", code)
	}
	c, _ := jfSignIn(t, ts.URL, "Kid")
	var list jfResult
	c.do("GET", "/Items?recursive=true&includeItemTypes=Movie,Series", nil, &list)
	if list.names() != "Cartoon" {
		t.Fatalf("the kid sees %s", list.names())
	}
	film, show := jfID(jfMovieSeries, 2), jfID(jfMovieSeries, 3)
	for _, x := range [][2]string{
		{"GET", "/Items/" + film}, {"POST", "/Items/" + film + "/PlaybackInfo"}, {"GET", "/Videos/" + film + "/stream"},
		{"GET", "/Videos/" + jfID(jfFile, 2) + "/stream"}, {"GET", "/Items/" + show}, {"GET", "/Shows/" + show + "/Seasons"},
		{"GET", "/Shows/" + show + "/Episodes"}, {"GET", "/Items/" + jfSeasonID(3, 1)}, {"GET", "/Items/" + jfID(jfEpisode, 1)},
		{"GET", "/Videos/" + jfID(jfEpisode, 1) + "/stream"}, {"GET", "/MediaSegments/" + film},
		{"POST", "/UserPlayedItems/" + film}, {"POST", "/UserPlayedItems/" + jfSeasonID(3, 1)}, {"POST", "/UserFavoriteItems/" + film},
	} {
		if code := c.do(x[0], x[1], nil, nil); code < 400 || code >= 500 {
			t.Errorf("%s %s for a limited profile = %d", x[0], x[1], code)
		}
	}
}

// A playback belongs to the profile that started it.
func TestJellyfinPlayIsOwned(t *testing.T) {
	s, _ := jellyServer(t, true)
	p := &jellyPlay{owner: 1}
	s.addPlay(p)
	as := func(id int64) context.Context {
		return context.WithValue(context.Background(), userKey{}, user{ID: id})
	}
	if s.play(as(2), p.id) != nil || s.play(as(1), p.id) != p {
		t.Error("another profile got the playback")
	}
}

func TestJellyfinQuickConnect(t *testing.T) {
	_, ts := jellyServer(t, true)
	tv := newClient(t, ts.URL)
	tv.header = map[string]string{"Authorization": jfHeader + `"`}
	var q struct {
		Secret, Code  string
		Authenticated bool
	}
	tv.do("POST", "/QuickConnect/Initiate", nil, &q)
	if q.Code == "" || tv.do("POST", "/Users/AuthenticateWithQuickConnect", jm{"Secret": q.Secret}, nil) == 200 {
		t.Fatalf("a code nobody approved signs in: %+v", q)
	}
	web := newClient(t, ts.URL)
	web.do("POST", "/api/auth/pick", map[string]any{"profileId": 1}, nil)
	if code := web.do("POST", "/api/auth/device/approve", map[string]string{"userCode": q.Code}, nil); code >= 300 {
		t.Fatalf("approve = %d", code)
	}
	tv.do("GET", "/QuickConnect/Connect?secret="+q.Secret, nil, &q)
	if !q.Authenticated || tv.do("POST", "/Users/AuthenticateWithQuickConnect", jm{"Secret": q.Secret}, nil) != 200 {
		t.Error("an approved code doesn't sign in")
	}
}

// Couchside's own pages keep working at addresses Jellyfin also uses.
func TestJellyfinWebAndPages(t *testing.T) {
	s, ts := jellyServer(t, true)
	get := func(path string, h map[string]string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b := make([]byte, 100)
		n, _ := res.Body.Read(b)
		return res, string(b[:n])
	}
	if res, body := get("/web/index.html", nil); !strings.Contains(body, "jellyfin web") || res.Header.Get("X-Frame-Options") != "" {
		t.Errorf("web client: %q, X-Frame-Options %q (the LG app shows it in a frame)", body, res.Header.Get("X-Frame-Options"))
	}
	// Nor does a link in the folder lead out of it.
	if err := os.Symlink(filepath.Join(s.cfg.DataDir, "t.db"), filepath.Join(s.cfg.JellyfinWeb, "out.js")); err == nil {
		if res, _ := get("/web/out.js", nil); res.StatusCode != 404 {
			t.Errorf("a link out of the web client's folder = %d", res.StatusCode)
		}
	}
	if res, _ := get("/web/../t.db", nil); res.StatusCode == 200 && res.ContentLength > 100 {
		t.Error("the web client's folder can be left")
	}
	if res, _ := get("/livetv/channels", map[string]string{"Sec-Fetch-Dest": "document", "Accept": "text/html"}); res.StatusCode == 401 {
		t.Error("a page of Couchside's answered as a Jellyfin route")
	}
}

// Over plain HTTP on a LAN, browsers send no Sec-Fetch headers, so a page
// load and the web client's requests differ only in their Accept header.
func TestJellyfinTellsPagesFromRequests(t *testing.T) {
	const (
		page   = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
		client = "application/json,application/json; profile=CamelCase,application/json; profile=PascalCase,text/html"
	)
	for _, c := range []struct {
		method, dest, accept, authorization string
		want                                bool
	}{
		{"GET", "", page, "", true},
		{"GET", "document", page, "", true},
		{"GET", "", client, "", false},
		{"GET", "", client, jfHeader + `"`, false},
		{"GET", "", page, jfHeader + `"`, false},
		{"GET", "empty", client, "", false},
		{"GET", "", "*/*", "", false},
		{"GET", "", "", "", false},
		{"POST", "", page, "", false},
	} {
		r := httptest.NewRequest(c.method, "/livetv/channels", nil)
		for k, v := range map[string]string{"Sec-Fetch-Dest": c.dest, "Accept": c.accept, "Authorization": c.authorization} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		if got := opensPage(r); got != c.want {
			t.Errorf("%+v: opensPage = %v", c, got)
		}
	}

	s, ts := jellyServer(t, true)
	c, _ := jfSignIn(t, ts.URL, adminName(t, s))
	c.header["Accept"] = client
	var views jfResult
	if c.do("GET", "/UserViews", nil, &views); len(views.Items) == 0 {
		t.Error("the web client's request got a page instead of its data")
	}
}

func TestJellyfinIDs(t *testing.T) {
	for _, id := range []string{jfID(jfMovieSeries, 7), jfID(jfEpisode, 1<<40), jfSeasonID(9, 2024), jfChannelID("5.1"), jfChannelID("900")} {
		ref, ok := jfParse(id)
		if !ok || len(id) != 32 {
			t.Fatalf("%s doesn't parse", id)
		}
		dashed := id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + strings.ToUpper(id[20:])
		if again, ok := jfParse(dashed); !ok || again != ref {
			t.Errorf("%s != %s: %+v %+v", id, dashed, ref, again)
		}
	}
	if r, _ := jfParse(jfSeasonID(9, 2024)); r.id != 9 || r.season != 2024 {
		t.Errorf("season = %+v", r)
	}
	if r, _ := jfParse(jfChannelID("5.1")); r.channel != "5.1" {
		t.Errorf("channel = %+v", r)
	}
	for _, bad := range []string{"", "null", "undefined", "zz", strings.Repeat("f", 32)} {
		if _, ok := jfParse(bad); ok {
			t.Errorf("%q parses", bad)
		}
	}
}

func TestDeviceProfile(t *testing.T) {
	var d deviceProfile
	if err := json.Unmarshal([]byte(`{
		"DirectPlayProfiles": [{"Type":"Video","Container":"mp4,m4v,mkv","VideoCodec":"h264,hevc","AudioCodec":"aac,ac3"}],
		"CodecProfiles": [
			{"Type":"Video","Codec":"h264","Conditions":[{"Condition":"LessThanEqual","Property":"VideoLevel","Value":42}]},
			{"Type":"Video","Codec":"hevc","Conditions":[{"Condition":"EqualsAny","Property":"VideoRangeType","Value":"SDR|HDR10","IsRequired":true}]},
			{"Type":"VideoAudio","Codec":"ac3","Conditions":[{"Condition":"LessThanEqual","Property":"AudioChannels","Value":"2"}]}
		]}`), &d); err != nil {
		t.Fatal(err)
	}
	v := func(codec string, level int, transfer string, dv int) track {
		return track{MediaStream: probe.MediaStream{Type: "video", Codec: codec, Level: level, ColorTransfer: transfer, DVProfile: dv}}
	}
	a := func(codec string, ch int) track {
		return track{MediaStream: probe.MediaStream{Type: "audio", Codec: codec, Channels: ch}}
	}
	for _, c := range []struct {
		name, container string
		v, a            track
		want            []string
	}{
		{"plays", "matroska", v("h264", 41, "", 0), a("aac", 2), nil},
		{"unknown level passes", "mp4", v("h264", 0, "", 0), a("aac", 2), nil},
		{"level", "mp4", v("h264", 51, "", 0), a("aac", 2), []string{"VideoLevelNotSupported"}},
		{"HDR10", "mkv", v("hevc", 150, "smpte2084", 0), a("aac", 6), nil},
		{"Dolby Vision 5", "mkv", v("hevc", 150, "", 5), a("aac", 6), []string{"VideoRangeTypeNotSupported"}},
		{"surround", "mkv", v("h264", 40, "", 0), a("ac3", 6), []string{"AudioChannelsNotSupported"}},
		{"audio codec", "mkv", v("h264", 40, "", 0), a("truehd", 8), []string{"AudioCodecNotSupported"}},
		{"container", "avi", v("h264", 40, "", 0), a("aac", 2), []string{"ContainerNotSupported"}},
	} {
		if got := d.directPlay(c.container, &c.v, &c.a, []track{c.v, c.a}); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestVTTCues(t *testing.T) {
	got := vttCues(strings.NewReader("WEBVTT\n\n1\n00:02.000 --> 00:03.500 align:start\nHi\nthere\n\n01:00:00.000 --> 01:00:01.000\nLate\n"))
	if len(got) != 2 || got[0]["Text"] != "Hi\nthere" || got[0]["EndPositionTicks"] != int64(35_000_000) || got[1]["StartPositionTicks"] != int64(3600*ticks) {
		t.Errorf("cues = %v", got)
	}
}
