package api

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/timothydodd/couchside/internal/db"
)

// Couchside's titles in the shape Jellyfin's apps read (BaseItemDto). Image
// tags only have to change when the picture does; the apps ask for a picture
// only when there's a tag for it.

const ticks = 10_000_000 // Jellyfin's time unit: 100ns

func toTicks(sec float64) int64 { return int64(math.Round(sec * ticks)) }

func tag(v int64) string { return "v" + strconv.FormatInt(v, 36) }

// watchState is a title's progress for the signed-in profile.
type watchState struct {
	pos, dur float64
	played   bool
	favorite bool
	unplayed int // a folder's episodes left to watch
}

func (w watchState) dto(id string) jm {
	if w.played && w.dur > 0 && w.pos/w.dur > 0.9 {
		w.pos = 0 // finished: playing it again starts over
	}
	out := jm{"PlaybackPositionTicks": toTicks(w.pos), "PlayCount": 0, "IsFavorite": w.favorite, "Played": w.played, "Key": id, "ItemId": id}
	if w.played {
		out["PlayCount"] = 1
	}
	if w.dur > 0 && w.pos > 0 {
		out["PlayedPercentage"] = min(100, 100*w.pos/w.dur)
	}
	if w.unplayed > 0 {
		out["UnplayedItemCount"] = w.unplayed
	}
	return out
}

// jfBase is what every item has.
func (s *Server) jfBase(id, name, typ string, folder bool) jm {
	return jm{"Id": id, "Name": name, "ServerId": s.jfServerID(), "Type": typ, "IsFolder": folder, "ImageTags": jm{}, "BackdropImageTags": []string{},
		"ImageBlurHashes": jm{}, "LocationType": "FileSystem", "MediaType": "Unknown", "CanDelete": false, "CanDownload": false,
		"Genres": []string{}, "GenreItems": []jm{}, "Tags": []string{}, "Studios": []jm{}, "People": []jm{}}
}

func (s *Server) jfView(id int) jm {
	names := map[int][2]string{viewMovies: {"Movies", "movies"}, viewShows: {"TV Shows", "tvshows"}, viewLiveTV: {"Live TV", "livetv"}}
	typ := "CollectionFolder"
	if id == viewLiveTV {
		typ = "UserView"
	}
	v := s.jfBase(jfID(jfView, int64(id)), names[id][0], typ, true)
	v["CollectionType"] = names[id][1]
	v["SortName"] = names[id][0]
	v["DisplayPreferencesId"] = v["Id"]
	v["ParentId"] = jfID(jfRoot, 1)
	v["UserData"] = watchState{}.dto(v["Id"].(string))
	return v
}

func (s *Server) jfGenreItem(name string) jm {
	g := s.jfBase(jfGenreID(name), name, "Genre", true)
	g["UserData"] = watchState{}.dto(g["Id"].(string))
	return g
}

// jfTitle is a movie or a series as a list shows it.
func (s *Server) jfTitle(it db.ItemSummary) jm {
	id := jfID(jfMovieSeries, it.ID)
	series := it.Kind == "series"
	typ, view := "Movie", viewMovies
	if series {
		typ, view = "Series", viewShows
	}
	m := s.jfBase(id, it.Title, typ, series)
	m["SortName"] = it.SortTitle
	m["DateCreated"] = jfTime(it.AddedAt)
	m["ParentId"] = jfID(jfView, int64(view))
	m["PrimaryImageAspectRatio"] = 2.0 / 3
	if it.Year != nil {
		m["ProductionYear"] = *it.Year
		m["PremiereDate"] = jfTime(time.Date(*it.Year, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	}
	if it.Rating != nil {
		m["CommunityRating"] = *it.Rating
	}
	if it.RuntimeMin != nil && *it.RuntimeMin > 0 {
		m["RunTimeTicks"] = toTicks(float64(*it.RuntimeMin) * 60)
	}
	if it.Genres != nil {
		m["Genres"] = it.Genres
		gs := []jm{}
		for _, g := range it.Genres {
			gs = append(gs, jm{"Name": g, "Id": jfGenreID(g)})
		}
		m["GenreItems"] = gs
	}
	images := jm{}
	if it.HasPoster {
		images["Primary"] = tag(it.UpdatedAt)
	}
	if it.HasBackdrop {
		images["Thumb"] = tag(it.UpdatedAt)
		m["BackdropImageTags"] = []string{tag(it.UpdatedAt)}
	}
	m["ImageTags"] = images
	ws := watchState{played: it.FileCount > 0 && it.WatchedCount >= it.FileCount, favorite: it.InWatchlist}
	if series {
		m["RecursiveItemCount"] = it.FileCount
		m["ChildCount"] = it.FileCount
		ws.unplayed = max(0, it.FileCount-it.WatchedCount)
	} else {
		m["MediaType"], m["VideoType"] = "Video", "VideoFile"
	}
	m["UserData"] = ws.dto(id)
	return m
}

func (s *Server) jfTitles(list []db.ItemSummary) []jm {
	out := make([]jm, 0, len(list))
	for _, it := range list {
		out = append(out, s.jfTitle(it))
	}
	return out
}

// show is a series with what its episodes' items repeat from it.
type show struct {
	db.Item
	texts map[int64]db.EpisodeText
}

// loadShow also decides whether the profile may see the show, which
// SeriesEpisodes doesn't.
func (s *Server) loadShow(ctx context.Context, id int64) (show, error) {
	it, err := s.db.Item(ctx, id)
	if err != nil {
		return show{}, err
	}
	if it.Kind != "series" {
		return show{}, db.ErrNotFound
	}
	texts, err := s.db.EpisodeTexts(ctx, id)
	return show{it, texts}, err
}

func seasonName(n int) string {
	if n == 0 {
		return "Specials"
	}
	return "Season " + strconv.Itoa(n)
}

// ofShow adds what a season or episode says about its series.
func (sh show) ofShow(m jm) {
	m["SeriesId"], m["SeriesName"] = jfID(jfMovieSeries, sh.ID), sh.Title
	if sh.HasPoster {
		m["SeriesPrimaryImageTag"] = tag(sh.UpdatedAt)
		m["ParentPrimaryImageItemId"], m["ParentPrimaryImageTag"] = jfID(jfMovieSeries, sh.ID), tag(sh.UpdatedAt)
	}
	if sh.HasBackdrop {
		m["ParentBackdropItemId"], m["ParentBackdropImageTags"] = jfID(jfMovieSeries, sh.ID), []string{tag(sh.UpdatedAt)}
		m["ParentThumbItemId"], m["ParentThumbImageTag"] = jfID(jfMovieSeries, sh.ID), tag(sh.UpdatedAt)
		m["SeriesThumbImageTag"] = tag(sh.UpdatedAt)
	}
}

// jfEpisodeItem is an episode of sh.
func (s *Server) jfEpisodeItem(sh show, e db.EpisodeRow) jm {
	id := jfID(jfEpisode, e.ID)
	title := e.Title
	if title == "" {
		title = "Episode " + strconv.Itoa(e.Episode)
	}
	if e.AirDate != "" {
		title = db.FormatAirDate(e.AirDate)
		if e.Title != "" {
			title += " - " + e.Title
		}
	}
	m := s.jfBase(id, title, "Episode", false)
	m["MediaType"], m["VideoType"] = "Video", "VideoFile"
	m["ParentIndexNumber"] = e.Season
	if e.AirDate == "" { // a recording named by date has a made-up number
		m["IndexNumber"] = e.Episode
	}
	m["SeasonId"], m["SeasonName"], m["ParentId"] = jfSeasonID(sh.ID, e.Season), seasonName(e.Season), jfSeasonID(sh.ID, e.Season)
	if t, ok := sh.texts[e.ID]; ok {
		m["Overview"] = t.Plot
		if t.RuntimeMin > 0 {
			m["RunTimeTicks"] = toTicks(float64(t.RuntimeMin) * 60)
		}
	}
	if e.Rating != nil {
		m["CommunityRating"] = *e.Rating
	}
	if sh.Rated != "" {
		m["OfficialRating"] = sh.Rated
	}
	for _, d := range []string{e.AirDate, e.Released} {
		if t, ok := parseDay(d); ok {
			m["PremiereDate"], m["ProductionYear"] = jfTime(t.Unix()), t.Year()
			break
		}
	}
	ws := watchState{pos: e.PositionSec, played: e.Watched}
	if e.DurationSec != nil && *e.DurationSec > 0 {
		ws.dur = *e.DurationSec
		m["RunTimeTicks"] = toTicks(ws.dur)
	}
	m["UserData"] = ws.dto(id)
	if e.HasStill {
		m["ImageTags"] = jm{"Primary": tag(sh.UpdatedAt + e.FileID)}
		m["PrimaryImageAspectRatio"] = 16.0 / 9
	}
	sh.ofShow(m)
	return m
}

func parseDay(s string) (time.Time, bool) {
	for _, f := range []string{"2006-01-02 15:04", "2006-01-02", "02 Jan 2006"} {
		if t, err := time.Parse(f, strings.TrimSpace(s)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// jfSeasonItem is one season, from its episodes.
func (s *Server) jfSeasonItem(sh show, n int, eps []db.EpisodeRow) jm {
	id := jfSeasonID(sh.ID, n)
	m := s.jfBase(id, seasonName(n), "Season", true)
	m["IndexNumber"], m["ParentId"] = n, jfID(jfMovieSeries, sh.ID)
	m["PrimaryImageAspectRatio"] = 2.0 / 3
	left := 0
	for _, e := range eps {
		if !e.Watched {
			left++
		}
	}
	m["ChildCount"], m["RecursiveItemCount"] = len(eps), len(eps)
	m["UserData"] = watchState{played: len(eps) > 0 && left == 0, unplayed: left}.dto(id)
	if sh.HasPoster {
		m["ImageTags"] = jm{"Primary": tag(sh.UpdatedAt)}
	}
	sh.ofShow(m)
	return m
}

// jfFileItem is a part or an extra of a movie as an item of its own.
func (s *Server) jfFileItem(it db.Item, f db.File) jm {
	name := it.Title
	switch f.Role {
	case "extra":
		name = f.ExtraTitle
	case "part":
		name += " - Part " + strconv.Itoa(f.PartNo)
	}
	m := s.jfBase(jfID(jfFile, f.ID), name, "Video", false)
	m["MediaType"], m["VideoType"], m["ParentId"] = "Video", "VideoFile", jfID(jfMovieSeries, it.ID)
	ws := watchState{pos: f.PositionSec, played: f.Watched}
	if f.DurationSec != nil {
		ws.dur = *f.DurationSec
		m["RunTimeTicks"] = toTicks(ws.dur)
	}
	m["UserData"] = ws.dto(m["Id"].(string))
	if f.Role == "extra" {
		m["ExtraType"] = "Clip"
	}
	if f.HasStill {
		m["ImageTags"] = jm{"Primary": tag(f.Mtime)}
		m["PrimaryImageAspectRatio"] = 16.0 / 9
	}
	if it.HasBackdrop {
		m["BackdropImageTags"] = []string{tag(it.UpdatedAt)}
	}
	return m
}

func (s *Server) jfPersonItem(id int64, name string, photo bool) jm {
	m := s.jfBase(jfID(jfPerson, id), name, "Person", false)
	if photo {
		m["ImageTags"] = jm{"Primary": "p"}
	}
	m["UserData"] = watchState{}.dto(m["Id"].(string))
	return m
}

// jfPeople is a title's cast and crew.
func jfPeople(cast, crew []db.CreditRow) []jm {
	out := []jm{}
	add := func(c db.CreditRow, typ string) {
		p := jm{"Id": jfID(jfPerson, c.PersonID), "Name": c.Name, "Role": c.Role, "Type": typ}
		if c.HasPhoto {
			p["PrimaryImageTag"] = "p"
		}
		out = append(out, p)
	}
	for _, c := range cast {
		add(c, "Actor")
	}
	for _, c := range crew {
		typ := "Unknown"
		switch {
		case strings.Contains(c.Role, "Director"):
			typ = "Director"
		case strings.Contains(c.Role, "Writer"), strings.Contains(c.Role, "Screenplay"), strings.Contains(c.Role, "Story"):
			typ = "Writer"
		case strings.Contains(c.Role, "Producer"):
			typ = "Producer"
		case strings.Contains(c.Role, "Creator"):
			typ = "Creator"
		case strings.Contains(c.Role, "Composer"), strings.Contains(c.Role, "Music"):
			typ = "Composer"
		}
		add(c, typ)
	}
	return out
}
