package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/timothydodd/couchside/internal/db"
	"github.com/timothydodd/couchside/internal/livetv"
)

// Live TV for Jellyfin apps: channels, the guide and watching. Scheduling
// recordings stays in Couchside; finished ones are in TV Shows.

func (s *Server) jfTVInfo(w http.ResponseWriter, r *http.Request) {
	on := s.hasLiveTV()
	writeJSON(w, http.StatusOK, jm{"Services": []any{}, "IsEnabled": on, "EnabledUsers": []string{jfID(jfUser, currentUser(r.Context()).ID)}})
}

func (s *Server) jfGuideInfo(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	through, _ := s.db.GuideCoverage(r.Context())
	writeJSON(w, http.StatusOK, jm{"StartDate": jfTime(now), "EndDate": jfTime(max(through, now+3600))})
}

func (s *Server) jfChannel(c db.Channel, now *db.Program) jm {
	id := jfChannelID(c.Number)
	m := s.jfBase(id, c.Name, "TvChannel", false)
	m["MediaType"], m["ChannelType"], m["Number"], m["ChannelNumber"] = "Video", "TV", c.Number, c.Number
	m["SortName"], m["ParentId"], m["IsLive"] = c.Number, jfID(jfView, viewLiveTV), true
	m["LocationType"] = "Remote"
	m["PrimaryImageAspectRatio"] = 16.0 / 9
	m["UserData"] = watchState{favorite: c.Pinned}.dto(id)
	m["PlayAccess"] = "Full"
	if c.LogoURL != "" {
		m["ImageTags"] = jm{"Primary": logoTag(string(c.LogoURL))}
	}
	if now != nil {
		m["CurrentProgram"] = s.jfProgram(*now, &c)
	}
	return m
}

func logoTag(u string) string { return jfGenreID(u)[16:] }

var reEpNum = regexp.MustCompile(`(?i)^S(\d+)E(\d+)$`)

func (s *Server) jfProgram(p db.Program, c *db.Channel) jm {
	id := jfID(jfProgram, p.ID)
	m := s.jfBase(id, p.Title, "Program", false)
	m["MediaType"], m["LocationType"] = "Video", "Remote"
	m["ChannelId"], m["ParentId"] = jfChannelID(p.Channel), jfChannelID(p.Channel)
	m["ChannelNumber"] = p.Channel
	m["StartDate"], m["EndDate"] = jfTime(p.StartAt), jfTime(p.EndAt)
	m["RunTimeTicks"] = toTicks(float64(p.EndAt - p.StartAt))
	m["Overview"], m["EpisodeTitle"] = p.Synopsis, p.EpisodeTitle
	now := time.Now().Unix()
	m["IsLive"], m["IsRepeat"] = false, !p.IsNew && p.OriginalAirdate != nil
	m["IsPremiere"] = false
	if p.StartAt <= now && now < p.EndAt {
		m["UserData"] = watchState{}.dto(id)
		m["CompletionPercentage"] = 100 * float64(now-p.StartAt) / float64(p.EndAt-p.StartAt)
	}
	cats := lower(p.Categories)
	has := func(names ...string) bool {
		return slices.ContainsFunc(cats, func(x string) bool { return slices.Contains(names, x) })
	}
	m["IsMovie"], m["IsNews"], m["IsSports"], m["IsKids"] = has("movie", "movies"), has("news"), has("sports"), has("kids", "children")
	m["IsSeries"] = p.SeriesID != "" && m["IsMovie"] == false
	m["Genres"] = append([]string{}, p.Categories...)
	if e := reEpNum.FindStringSubmatch(p.EpisodeNum); e != nil {
		m["ParentIndexNumber"], _ = strconv.Atoi(e[1])
		m["IndexNumber"], _ = strconv.Atoi(e[2])
	}
	if p.OriginalAirdate != nil {
		m["PremiereDate"] = jfTime(*p.OriginalAirdate)
	}
	if p.ImageURL != "" {
		t := logoTag(string(p.ImageURL))
		m["ImageTags"] = jm{"Primary": t, "Thumb": t}
		m["PrimaryImageAspectRatio"] = 16.0 / 9
	}
	if c != nil {
		m["ChannelName"] = c.Name
		if c.LogoURL != "" {
			m["ChannelPrimaryImageTag"] = logoTag(string(c.LogoURL))
		}
	}
	if _, ok := m["UserData"]; !ok {
		m["UserData"] = watchState{}.dto(id)
	}
	return m
}

// jfNow is what's on every channel.
func (s *Server) jfNow(ctx context.Context) (map[string]*db.Program, error) {
	now := time.Now().Unix()
	progs, err := s.db.ProgramsBetween(ctx, now, now+1)
	if err != nil {
		return nil, err
	}
	out := map[string]*db.Program{}
	for i, p := range progs {
		if p.StartAt <= now && p.EndAt > now {
			out[p.Channel] = &progs[i]
		}
	}
	return out, nil
}

func (s *Server) jfChannels(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), jfParams(r)
	chans, err := s.watchable(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	now, err := s.jfNow(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	if b := p.bool("isfavorite"); (b != nil && *b) || slices.Contains(lower(p.list("filters", ",")), "isfavorite") {
		chans = slices.DeleteFunc(chans, func(c db.Channel) bool { return !c.Pinned })
	}
	if q := strings.ToLower(p.get("namestartswith")); q != "" {
		chans = slices.DeleteFunc(chans, func(c db.Channel) bool { return !strings.HasPrefix(strings.ToLower(c.Name), q) })
	}
	pg, start := page(chans, p)
	out := []jm{}
	for _, c := range pg {
		out = append(out, s.jfChannel(c, now[c.Number]))
	}
	jfList(w, out, len(chans), start)
}

// watchable are the channels that can be watched: a copy-protected one
// would only fail.
func (s *Server) watchable(ctx context.Context) ([]db.Channel, error) {
	if s.tv == nil {
		return nil, nil
	}
	chans, err := s.db.Channels(ctx)
	return slices.DeleteFunc(chans, func(c db.Channel) bool { return c.DRM }), err
}

func (s *Server) jfChannelByNumber(ctx context.Context, number string) (jm, error) {
	c, err := s.db.Channel(ctx, number)
	if err != nil {
		return nil, err
	}
	now, err := s.db.ProgramAt(ctx, number, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	return s.jfChannel(c, now), nil
}

func (s *Server) jfProgramByID(ctx context.Context, id int64) (jm, error) {
	p, err := s.db.Program(ctx, id)
	if err != nil {
		return nil, err
	}
	c, err := s.db.Channel(ctx, p.Channel)
	if err != nil {
		return s.jfProgram(p, nil), nil
	}
	return s.jfProgram(p, &c), nil
}

// jfPrograms is the guide. The filters come in the query, or for a long list
// of channels in a POST's body.
func (s *Server) jfPrograms(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), jfParams(r)
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		var in jm
		if err := decode(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		for k, v := range in {
			k = strings.ToLower(k)
			switch t := v.(type) {
			case []any:
				for _, x := range t {
					p[k] = append(p[k], fmt.Sprint(x))
				}
			case float64:
				p[k] = []string{strconv.FormatInt(int64(t), 10)}
			case nil:
			default:
				p[k] = []string{fmt.Sprint(t)}
			}
		}
	}
	s.jfSendPrograms(w, ctx, p)
}

func (s *Server) jfProgramsNow(w http.ResponseWriter, r *http.Request) {
	s.jfSendPrograms(w, r.Context(), jfParams(r))
}

func (s *Server) jfSendPrograms(w http.ResponseWriter, ctx context.Context, p params) {
	chans, err := s.watchable(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	byNumber := map[string]*db.Channel{}
	for i := range chans {
		byNumber[chans[i].Number] = &chans[i]
	}
	only := map[string]bool{}
	for _, id := range p.list("channelids", ",") {
		if ref, ok := jfParse(id); ok && ref.kind == jfChannel {
			only[ref.channel] = true
		}
	}
	now := time.Now().Unix()
	date := func(k string) int64 {
		for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(f, p.get(k)); err == nil {
				return t.Unix()
			}
		}
		return 0
	}
	// ProgramsBetween takes what overlaps [from, to); these are the same two
	// edges in the apps' words.
	from, to := date("minenddate"), date("maxstartdate")
	minStart, maxEnd := date("minstartdate"), date("maxenddate")
	if from == 0 {
		from = max(now, minStart)
	}
	if to == 0 {
		to = from + 24*3600
	}
	airing := p.bool("isairing")
	aired := p.bool("hasaired")
	if aired != nil && *aired {
		from = min(from, now-12*3600)
	}
	to = min(to, from+8*24*3600)
	list, err := s.db.ProgramsBetween(ctx, from, to)
	if err != nil {
		writeErr(w, err)
		return
	}
	var series string
	if ref, ok := jfParse(p.get("libraryseriesid")); ok {
		series = jfID(ref.kind, ref.id) // a library title: the guide isn't tied to those
	}
	list = slices.DeleteFunc(list, func(x db.Program) bool {
		on := x.StartAt <= now && now < x.EndAt
		return byNumber[x.Channel] == nil || series != "" || (len(only) > 0 && !only[x.Channel]) || (airing != nil && *airing != on) ||
			(aired != nil && *aired != (x.EndAt <= now)) || (minStart > 0 && x.StartAt < minStart) || (maxEnd > 0 && x.EndAt > maxEnd)
	})
	out := []jm{}
	for _, x := range list {
		m := s.jfProgram(x, byNumber[x.Channel])
		keep := true
		for _, k := range []string{"IsMovie", "IsSeries", "IsNews", "IsKids", "IsSports"} {
			if b := p.bool(strings.ToLower(k)); b != nil && m[k] != *b {
				keep = false
			}
		}
		if keep {
			out = append(out, m)
		}
	}
	pg, start := page(out, p)
	jfList(w, pg, len(out), start)
}

// jfLiveInfo is jfPlaybackInfo for a channel: always HLS, with the
// broadcast passed through when the TV decodes it.
func (s *Server) jfLiveInfo(w http.ResponseWriter, r *http.Request, number string, prof *deviceProfile, limit int64) {
	ctx := r.Context()
	if s.tv == nil {
		writeErr(w, errNoTuner)
		return
	}
	c, err := s.db.Channel(ctx, number)
	if err != nil {
		writeErr(w, err)
		return
	}
	takes := prof.hls()
	o := livetv.WatchOpts{Source: true}
	// Broadcasts are often interlaced, and only a TV deinterlaces what it's
	// given; a browser would show the combing, so it gets converted video.
	if ua := r.UserAgent(); jfClientFrom(ctx).roku() || strings.Contains(ua, "Web0S") || strings.Contains(ua, "Tizen") {
		o.VideoCodecs = takes.video
	}
	o.AudioCodecs = takes.audio
	if limit > 0 && limit < 8_000_000 {
		o.Source, o.VideoCodecs, o.Height = false, nil, 720
		if limit < 3_000_000 {
			o.Height = 480
		}
	}
	p := &jellyPlay{owner: currentUser(ctx).ID, mode: "Live TV", channel: number, watch: o}
	s.addPlay(p)
	id := jfChannelID(number)
	w1, h1 := 704, 480
	if c.HD {
		w1, h1 = 1920, 1080
	}
	vc, ac := livetv.NormalizeCodec(c.VideoCodec), livetv.NormalizeCodec(c.AudioCodec)
	if vc == "" {
		vc = "h264"
	}
	if ac == "" {
		ac = "aac"
	}
	streams := []jm{
		{"Type": "Video", "Index": 0, "Codec": vc, "Width": w1, "Height": h1, "DisplayTitle": strings.ToUpper(vc), "IsDefault": true, "IsInterlaced": false,
			"IsExternal": false, "IsForced": false, "IsTextSubtitleStream": false, "VideoRange": "SDR", "VideoRangeType": "SDR"},
		{"Type": "Audio", "Index": 1, "Codec": ac, "DisplayTitle": strings.ToUpper(ac), "IsDefault": true, "IsExternal": false, "IsForced": false,
			"IsTextSubtitleStream": false},
	}
	src := jm{"Id": id, "Name": c.Name, "Path": c.Name, "Protocol": "File", "Type": "Default", "Container": "ts", "MediaStreams": streams,
		"MediaAttachments": []any{}, "Formats": []any{}, "RequiredHttpHeaders": jm{}, "IsInfiniteStream": true, "IsRemote": true,
		"SupportsDirectPlay": false, "SupportsDirectStream": false, "SupportsTranscoding": true, "RequiresOpening": false, "RequiresClosing": true,
		"SupportsProbing": false, "LiveStreamId": p.id, "DefaultAudioStreamIndex": 1, "DefaultSubtitleStreamIndex": -1, "HasSegments": false,
		"TranscodingUrl": fmt.Sprintf("/videos/%s/master.m3u8?MediaSourceId=%s&PlaySessionId=%s&LiveStreamId=%s&ApiKey=%s&TranscodeReasons=ContainerNotSupported",
			id, id, p.id, p.id, url.QueryEscape(jfClientOf(r).Token)),
		"TranscodingSubProtocol": "hls", "TranscodingContainer": "ts"}
	writeJSON(w, http.StatusOK, jm{"MediaSources": []jm{src}, "PlaySessionId": p.id})
}

// jfLivePlaying shows who's watching a channel in Settings → System.
func (s *Server) jfLivePlaying(r *http.Request, ref jref, stopped bool) {
	if stopped {
		s.presence.setPlaying(r, nil)
		return
	}
	ctx, number := r.Context(), ref.channel
	if ref.kind == jfProgram {
		p, err := s.db.Program(ctx, ref.id)
		if err != nil {
			return
		}
		number = p.Channel
	}
	c, err := s.db.Channel(ctx, number)
	if err != nil {
		return
	}
	pl := &playing{Kind: "live", Title: c.Name, Mode: "Live TV"}
	if p, _ := s.db.ProgramAt(ctx, number, time.Now().Unix()); p != nil {
		pl.Subtitle = p.Title
	}
	s.presence.setPlaying(r, pl)
}
