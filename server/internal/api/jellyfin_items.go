package api

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/timothydodd/couchside/internal/db"
	"github.com/timothydodd/couchside/internal/search"
	"github.com/timothydodd/couchside/internal/worker"
)

// jfRef is the {id} of a route.
func jfRef(r *http.Request) (jref, error) {
	ref, ok := jfParse(chi.URLParam(r, "id"))
	if !ok {
		return ref, db.ErrNotFound
	}
	return ref, nil
}

func (s *Server) hasLiveTV() bool {
	return s.tv != nil && s.tv.Summary()["configured"] == true
}

// --- views ----------------------------------------------------------------------

// jfViewItems are the three "libraries" the apps see. Couchside groups titles
// by kind across libraries, so there's one for movies and one for shows.
func (s *Server) jfViewItems() []jm {
	out := []jm{s.jfView(viewMovies), s.jfView(viewShows)}
	if s.hasLiveTV() {
		out = append(out, s.jfView(viewLiveTV))
	}
	return out
}

func (s *Server) jfViews(w http.ResponseWriter, r *http.Request) {
	v := s.jfViewItems()
	jfList(w, v, len(v), 0)
}

// --- lists ----------------------------------------------------------------------

// jfItems is Jellyfin's one list endpoint: every grid, row and search in its
// apps is this with different parameters.
func (s *Server) jfItems(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), jfParams(r)
	types := map[string]bool{}
	for _, t := range p.list("includeitemtypes", ",") {
		types[strings.ToLower(t)] = true
	}
	send := func(items []jm, err error) {
		if err != nil {
			writeErr(w, err)
			return
		}
		pg, start := page(items, p)
		jfList(w, pg, len(items), start)
	}
	want := func(names ...string) bool {
		return len(types) == 0 || slices.ContainsFunc(names, func(n string) bool { return types[n] })
	}

	if ids := p.list("ids", ","); len(ids) > 0 {
		out := []jm{}
		for _, id := range ids[:min(len(ids), 200)] {
			ref, ok := jfParse(id)
			if !ok {
				continue
			}
			m, err := s.jfItemOf(ctx, ref, len(ids) <= 5)
			if errors.Is(err, db.ErrNotFound) {
				continue
			} else if err != nil {
				writeErr(w, err)
				return
			}
			out = append(out, m)
		}
		jfList(w, out, len(out), 0)
		return
	}
	if q := p.get("searchterm"); q != "" {
		if len(types) == 0 && p.get("mediatypes") != "" {
			jfEmpty(w, r) // the web client's "Videos": home videos, which Couchside doesn't have
			return
		}
		send(s.jfSearch(ctx, q, types, p.int("limit", 50)))
		return
	}
	for _, id := range p.list("personids", ",") {
		ref, ok := jfParse(id)
		if !ok || ref.kind != jfPerson {
			jfEmpty(w, r)
			return
		}
		list, err := s.db.PersonItems(ctx, ref.id)
		if err != nil {
			writeErr(w, err)
			return
		}
		var titles []db.ItemSummary
		for _, it := range list {
			if want(jfTypeOf(it.ItemSummary)) {
				titles = append(titles, it.ItemSummary)
			}
		}
		send(s.jfTitles(titles), nil)
		return
	}

	recursive := p.get("recursive") == "" || strings.EqualFold(p.get("recursive"), "true")
	kinds := []string{}
	var parent jref
	if id := p.get("parentid"); id != "" {
		var ok bool
		if parent, ok = jfParse(id); !ok {
			jfEmpty(w, r)
			return
		}
	}
	if slices.Contains(lower(p.list("filters", ",")), "isresumable") || p.get("isresumable") == "true" {
		s.jfResume(w, r)
		return
	}
	switch parent.kind {
	case jfSeason:
		send(s.jfEpisodeList(ctx, parent.id, &parent.season, p))
		return
	case jfMovieSeries:
		it, err := s.db.Item(ctx, parent.id)
		if err != nil {
			writeErr(w, err)
			return
		}
		if it.Kind != "series" {
			kids, err := s.db.ChildItems(ctx, parent.id)
			var titles []db.ItemSummary
			for _, c := range kids {
				titles = append(titles, c.ItemSummary)
			}
			send(s.jfTitles(titles), err)
			return
		}
		if types["episode"] || (len(types) == 0 && p.get("recursive") != "" && recursive) {
			send(s.jfEpisodeList(ctx, parent.id, nil, p))
			return
		}
		send(s.jfSeasonList(ctx, parent.id))
		return
	case jfView:
		switch parent.id {
		case viewMovies:
			if want("movie", "video") {
				kinds = append(kinds, "movie")
			}
		case viewShows:
			if want("series", "folder") {
				kinds = append(kinds, "series")
			}
		case viewLiveTV:
			s.jfChannels(w, r)
			return
		}
	case 0, jfRoot, jfGenreKind:
		if len(types) == 0 && parent.kind != jfGenreKind && p.get("recursive") != "true" && len(p.list("genreids", ",")) == 0 && len(p.list("filters", ",")) == 0 {
			v := s.jfViewItems()
			jfList(w, v, len(v), 0)
			return
		}
		if types["livetvchannel"] || types["tvchannel"] {
			s.jfChannels(w, r)
			return
		}
		if want("movie") {
			kinds = append(kinds, "movie")
		}
		if want("series") {
			kinds = append(kinds, "series")
		}
	}

	var list []db.ItemSummary
	for _, k := range kinds {
		l, err := s.db.Items(ctx, k, false)
		if err != nil {
			writeErr(w, err)
			return
		}
		list = append(list, l...)
	}
	if parent.kind == jfGenreKind {
		p["genreids"] = append(p["genreids"], p.get("parentid"))
	}
	list = jfFilter(list, p)
	jfSort(list, p)
	pg, start := page(list, p)
	jfList(w, s.jfTitles(pg), len(list), start)
}

func lower(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strings.ToLower(v)
	}
	return out
}

func jfTypeOf(it db.ItemSummary) string {
	if it.Kind == "series" {
		return "series"
	}
	return "movie"
}

// jfFilter applies a list's filters.
func jfFilter(list []db.ItemSummary, p params) []db.ItemSummary {
	var fav, played *bool
	yes, no := true, false
	for _, f := range lower(p.list("filters", ",")) {
		switch f {
		case "isfavorite", "isfavoriteorlikes", "likes":
			fav = &yes
		case "isplayed":
			played = &yes
		case "isunplayed":
			played = &no
		}
	}
	if b := p.bool("isfavorite"); b != nil {
		fav = b
	}
	if b := p.bool("isplayed"); b != nil {
		played = b
	}
	genres := map[string]bool{}
	for _, g := range p.list("genres", "|") {
		genres[jfGenreID(g)] = true
	}
	for _, g := range p.list("genreids", ",") {
		for _, id := range strings.Split(g, "|") {
			genres[strings.ToLower(strings.ReplaceAll(id, "-", ""))] = true
		}
	}
	years := p.list("years", ",")
	starts, less, from := strings.ToLower(p.get("namestartswith")), strings.ToLower(p.get("namelessthan")), strings.ToLower(p.get("namestartswithorgreater"))
	// Things Couchside doesn't keep: a filter by one of them matches nothing.
	none := len(p.list("studioids", ",")) > 0 || len(p.list("artistids", ",")) > 0 || len(p.list("tags", "|")) > 0

	return slices.DeleteFunc(list, func(it db.ItemSummary) bool {
		name := strings.ToLower(it.SortTitle)
		switch {
		case none,
			fav != nil && it.InWatchlist != *fav,
			played != nil && (it.FileCount > 0 && it.WatchedCount >= it.FileCount) != *played,
			starts != "" && !strings.HasPrefix(name, starts),
			less != "" && name >= less,
			from != "" && name < from,
			len(genres) > 0 && !slices.ContainsFunc(it.Genres, func(g string) bool { return genres[jfGenreID(g)] }),
			len(years) > 0 && (it.Year == nil || !slices.Contains(years, strconv.Itoa(*it.Year))):
			return true
		}
		return false
	})
}

// jfSort orders a list by the first sort key it knows, then by title.
func jfSort(list []db.ItemSummary, p params) {
	desc := false
	if o := p.list("sortorder", ","); len(o) > 0 {
		desc = strings.HasPrefix(strings.ToLower(o[0]), "desc")
	}
	year := func(it db.ItemSummary) int {
		if it.Year == nil {
			return 0
		}
		return *it.Year
	}
	var by func(a, b db.ItemSummary) int
	for _, k := range lower(p.list("sortby", ",")) {
		switch k {
		case "sortname", "name", "seriessortname":
			by = func(a, b db.ItemSummary) int {
				return cmp.Compare(strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle))
			}
		case "datecreated":
			by = func(a, b db.ItemSummary) int { return cmp.Compare(a.AddedAt, b.AddedAt) }
		case "datelastcontentadded":
			by = func(a, b db.ItemSummary) int { return cmp.Compare(a.LastAddedAt, b.LastAddedAt) }
		case "premieredate", "productionyear":
			by = func(a, b db.ItemSummary) int { return cmp.Compare(year(a), year(b)) }
		case "communityrating", "criticrating":
			by = func(a, b db.ItemSummary) int { return cmp.Compare(deref(a.Rating), deref(b.Rating)) }
		case "runtime":
			by = func(a, b db.ItemSummary) int { return cmp.Compare(deref(a.RuntimeMin), deref(b.RuntimeMin)) }
		case "random":
			rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
			return
		}
		if by != nil {
			break
		}
	}
	byName := func(a, b db.ItemSummary) int {
		return cmp.Compare(strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle))
	}
	if by == nil {
		by = byName
	}
	slices.SortStableFunc(list, func(a, b db.ItemSummary) int {
		n := by(a, b)
		if desc {
			n = -n
		}
		return cmp.Or(n, byName(a, b))
	})
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

func (s *Server) jfLatest(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), jfParams(r)
	limit := min(max(p.int("limit", 20), 1), 100)
	kinds := []string{"movie", "series"}
	if ref, ok := jfParse(p.get("parentid")); ok && ref.kind == jfView {
		switch ref.id {
		case viewMovies:
			kinds = []string{"movie"}
		case viewShows:
			kinds = []string{"series"}
		default:
			kinds = nil
		}
	} else if t := lower(p.list("includeitemtypes", ",")); len(t) > 0 {
		kinds = nil
		if slices.Contains(t, "movie") {
			kinds = append(kinds, "movie")
		}
		if slices.Contains(t, "series") || slices.Contains(t, "episode") {
			kinds = append(kinds, "series")
		}
	}
	var list []db.ItemSummary
	for _, k := range kinds {
		l, err := s.db.RecentItems(ctx, k, limit)
		if err != nil {
			writeErr(w, err)
			return
		}
		list = append(list, l...)
	}
	if len(kinds) > 1 {
		slices.SortStableFunc(list, func(a, b db.ItemSummary) int { return cmp.Compare(b.LastAddedAt, a.LastAddedAt) })
	}
	writeJSON(w, http.StatusOK, s.jfTitles(list[:min(limit, len(list))])) // a bare array
}

// jfResume is Continue Watching without its next episodes, which the apps
// ask for separately (jfNextUp).
func (s *Server) jfResume(w http.ResponseWriter, r *http.Request) {
	p := jfParams(r)
	if t := lower(p.list("mediatypes", ",")); len(t) > 0 && !slices.Contains(t, "video") {
		jfEmpty(w, r)
		return
	}
	s.jfContinue(w, r, false)
}

func (s *Server) jfNextUp(w http.ResponseWriter, r *http.Request) { s.jfContinue(w, r, true) }

func (s *Server) jfContinue(w http.ResponseWriter, r *http.Request, next bool) {
	ctx, p := r.Context(), jfParams(r)
	list, err := s.db.ContinueWatching(ctx, 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	only, hasOnly := jfParse(p.get("seriesid"))
	parent, hasParent := jfParse(p.get("parentid"))
	types := lower(p.list("includeitemtypes", ","))
	list = slices.DeleteFunc(list, func(x db.PlayInfo) bool {
		typ := "movie"
		if x.Kind == "series" {
			typ = "episode"
		}
		return (hasOnly && x.ItemID != only.id) || (!next && x.NextUp) || (next && !x.NextUp && !hasOnly) ||
			(hasParent && parent.kind == jfView && (parent.id == viewMovies) != (typ == "movie")) ||
			(len(types) > 0 && !slices.Contains(types, typ))
	})
	if next && hasOnly && len(list) == 0 {
		// Nothing watched yet, so the first episode is next.
		eps, err := s.jfEpisodeList(ctx, only.id, nil, params{})
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(eps) > 0 && !slices.ContainsFunc(eps, func(m jm) bool { return m["UserData"].(jm)["Played"] == true }) {
			jfList(w, eps[:1], 1, 0)
			return
		}
	}
	total := len(list)
	pg, start := page(list, p)
	out := make([]jm, 0, len(pg))
	shows := map[int64]show{}
	for _, x := range pg {
		m, err := s.jfPlayInfoItem(ctx, x, shows)
		if errors.Is(err, db.ErrNotFound) {
			continue
		} else if err != nil {
			writeErr(w, err)
			return
		}
		out = append(out, m)
	}
	jfList(w, out, total, start)
}

// jfPlayInfoItem is the movie or episode a file belongs to, with the
// profile's place in that file.
func (s *Server) jfPlayInfoItem(ctx context.Context, x db.PlayInfo, shows map[int64]show) (jm, error) {
	if x.Kind != "series" {
		it, err := s.db.Item(ctx, x.ItemID)
		if err != nil {
			return nil, err
		}
		m := s.jfTitle(it.ItemSummary)
		m["Overview"] = it.Plot
		if x.Role == "extra" || x.Role == "part" {
			f, err := s.db.File(ctx, x.FileID)
			if err != nil {
				return nil, err
			}
			if x.Role == "extra" || f.PartNo > 1 { // the first part is the film's own item
				return s.jfFileItem(it, f), nil
			}
		}
		ws := watchState{pos: x.PositionSec, dur: deref(x.DurationSec), played: x.Watched, favorite: it.InWatchlist}
		if ws.dur > 0 {
			m["RunTimeTicks"] = toTicks(ws.dur)
		}
		m["UserData"] = ws.dto(m["Id"].(string))
		return m, nil
	}
	f, err := s.db.File(ctx, x.FileID)
	if err != nil {
		return nil, err
	}
	if f.EpisodeID == nil {
		return nil, db.ErrNotFound
	}
	return s.jfEpisodeByID(ctx, *f.EpisodeID, shows)
}

func (s *Server) jfEpisodeByID(ctx context.Context, id int64, shows map[int64]show) (jm, error) {
	e, err := s.db.Episode(ctx, id)
	if err != nil {
		return nil, err
	}
	sh, ok := shows[e.SeriesID]
	if !ok {
		if sh, err = s.loadShow(ctx, e.SeriesID); err != nil {
			return nil, err
		}
		if shows != nil {
			shows[e.SeriesID] = sh
		}
	}
	return s.jfEpisodeItem(sh, e.EpisodeRow), nil
}

func (s *Server) jfSuggestions(w http.ResponseWriter, r *http.Request) {
	list, err := s.db.Items(r.Context(), "movie", false)
	if err != nil {
		writeErr(w, err)
		return
	}
	p := jfParams(r)
	p["sortby"] = []string{"Random"}
	jfSort(list, p)
	pg, start := page(list, p)
	jfList(w, s.jfTitles(pg), len(list), start)
}

// --- seasons and episodes ---------------------------------------------------------

func (s *Server) jfSeasonList(ctx context.Context, series int64) ([]jm, error) {
	sh, err := s.loadShow(ctx, series)
	if err != nil {
		return nil, err
	}
	eps, err := s.db.SeriesEpisodes(ctx, series)
	if err != nil {
		return nil, err
	}
	bySeason := map[int][]db.EpisodeRow{}
	for _, e := range eps {
		bySeason[e.Season] = append(bySeason[e.Season], e)
	}
	nums := []int{}
	for n := range bySeason {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	if len(nums) > 1 && nums[0] == 0 {
		nums = append(nums[1:], 0) // specials last
	}
	out := []jm{}
	for _, n := range nums {
		out = append(out, s.jfSeasonItem(sh, n, bySeason[n]))
	}
	return out, nil
}

func (s *Server) jfSeasons(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	list, err := s.jfSeasonList(r.Context(), ref.id)
	if err != nil {
		writeErr(w, err)
		return
	}
	jfList(w, list, len(list), 0)
}

// jfEpisodeList is a show's episodes, or one season's. startItemId begins
// the list at an episode and adjacentTo keeps it and its neighbours.
func (s *Server) jfEpisodeList(ctx context.Context, series int64, season *int, p params) ([]jm, error) {
	if p.get("ismissing") == "true" {
		return []jm{}, nil // every episode here has a file
	}
	sh, err := s.loadShow(ctx, series)
	if err != nil {
		return nil, err
	}
	eps, err := s.db.SeriesEpisodes(ctx, series)
	if err != nil {
		return nil, err
	}
	eps = slices.DeleteFunc(eps, func(e db.EpisodeRow) bool {
		played := p.bool("isplayed")
		return (season != nil && e.Season != *season) || (played != nil && e.Watched != *played) ||
			(played == nil && slices.Contains(lower(p.list("filters", ",")), "isunplayed") && e.Watched)
	})
	if slices.Contains(lower(p.list("sortby", ",")), "random") {
		rand.Shuffle(len(eps), func(i, j int) { eps[i], eps[j] = eps[j], eps[i] })
	}
	at := func(key string) int {
		ref, ok := jfParse(p.get(key))
		if !ok {
			return -1
		}
		return slices.IndexFunc(eps, func(e db.EpisodeRow) bool { return e.ID == ref.id })
	}
	if i := at("startitemid"); i > 0 {
		eps = eps[i:]
	}
	if i := at("adjacentto"); i >= 0 {
		eps = eps[max(0, i-1):min(len(eps), i+2)]
	}
	out := make([]jm, 0, len(eps))
	for _, e := range eps {
		out = append(out, s.jfEpisodeItem(sh, e))
	}
	return out, nil
}

func (s *Server) jfEpisodes(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	p := jfParams(r)
	var season *int
	if ref.kind == jfSeason { // some ask with the season's id in the show's place
		season = &ref.season
	}
	if sr, ok := jfParse(p.get("seasonid")); ok && sr.kind == jfSeason {
		season = &sr.season
	} else if n, err := strconv.Atoi(p.get("season")); err == nil {
		season = &n
	}
	list, err := s.jfEpisodeList(r.Context(), ref.id, season, p)
	if err != nil {
		writeErr(w, err)
		return
	}
	pg, start := page(list, p)
	jfList(w, pg, len(list), start)
}

// --- one item -----------------------------------------------------------------------

func (s *Server) jfItem(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	m, err := s.jfItemOf(r.Context(), ref, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// jfItemOf is any item by id. With full, one that plays has its media
// sources (which reads the file's tracks), chapters and thumbnails.
func (s *Server) jfItemOf(ctx context.Context, ref jref, full bool) (jm, error) {
	switch ref.kind {
	case jfView:
		if ref.id < viewMovies || ref.id > viewLiveTV {
			return nil, db.ErrNotFound
		}
		return s.jfView(int(ref.id)), nil
	case jfPerson:
		p, err := s.db.Person(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		return s.jfPersonItem(p.ID, p.Name, p.HasPhoto), nil
	case jfGenreKind:
		names, err := s.genreNames(ctx, "")
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			if jfGenreID(n) == jfID(jfGenreKind, ref.id) {
				return s.jfGenreItem(n), nil
			}
		}
		return nil, db.ErrNotFound
	case jfChannel:
		return s.jfChannelByNumber(ctx, ref.channel)
	case jfProgram:
		return s.jfProgramByID(ctx, ref.id)
	case jfSeason:
		list, err := s.jfSeasonList(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		for _, m := range list {
			if m["IndexNumber"] == ref.season {
				return m, nil
			}
		}
		return nil, db.ErrNotFound
	case jfEpisode:
		m, err := s.jfEpisodeByID(ctx, ref.id, nil)
		if err != nil {
			return nil, err
		}
		cast, crew, err := s.db.EpisodeCredits(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		m["People"] = jfPeople(cast, crew)
		if full {
			err = s.jfAddMedia(ctx, m, ref)
		}
		return m, err
	case jfFile:
		f, err := s.db.File(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		if f.EpisodeID != nil {
			return s.jfItemOf(ctx, jref{kind: jfEpisode, id: *f.EpisodeID}, full)
		}
		it, err := s.db.Item(ctx, f.MediaItemID)
		if err != nil {
			return nil, err
		}
		m := s.jfFileItem(it, f)
		if full {
			err = s.jfAddMedia(ctx, m, ref)
		}
		return m, err
	case jfMovieSeries:
		it, err := s.db.Item(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		m := s.jfTitle(it.ItemSummary)
		m["Overview"], m["OriginalTitle"] = it.Plot, it.Title
		if it.Rated != "" {
			m["OfficialRating"] = it.Rated
		}
		ids := jm{}
		if strings.HasPrefix(it.ImdbID, "tt") {
			ids["Imdb"] = it.ImdbID
		}
		m["ProviderIds"] = ids
		cast, crew, err := s.db.ItemCredits(ctx, it.ID)
		if err != nil {
			return nil, err
		}
		m["People"] = jfPeople(cast, crew)
		if it.Kind == "series" {
			if it.TotalSeasons != nil {
				m["ChildCount"] = *it.TotalSeasons
			}
			return m, nil
		}
		if full && it.FileCount > 0 {
			err = s.jfAddMedia(ctx, m, ref)
		}
		return m, err
	}
	return nil, db.ErrNotFound
}

// jfAddMedia adds what's known from an item's files: versions and their
// tracks, the profile's place, chapters and seek-bar thumbnails.
func (s *Server) jfAddMedia(ctx context.Context, m jm, ref jref) error {
	files, err := s.jfVersions(ctx, ref)
	if err != nil {
		return err
	}
	sources := []jm{}
	for i, f := range files {
		src, err := s.jfSource(ctx, ref, f, i == 0)
		if err != nil {
			return err
		}
		sources = append(sources, src.dto)
	}
	if len(files) == 0 { // nothing here plays
		m["MediaSources"], m["MediaStreams"] = sources, []jm{}
		return nil
	}
	main := files[0]
	m["MediaSources"], m["MediaStreams"] = sources, sources[0]["MediaStreams"]
	m["MediaSourceCount"] = len(sources)
	m["Container"], m["HasSubtitles"] = sources[0]["Container"], main.SubtitleTracks > 0
	m["EnableMediaSourceDisplay"] = true
	m["PlayAccess"] = "Full"
	if main.Width != nil && main.Height != nil {
		m["Width"], m["Height"], m["IsHD"] = *main.Width, *main.Height, *main.Width >= 1260
	}
	fav := m["UserData"].(jm)["IsFavorite"] == true
	ws := watchState{pos: main.PositionSec, dur: deref(main.DurationSec), played: main.Watched, favorite: fav}
	if ws.dur > 0 {
		m["RunTimeTicks"] = toTicks(ws.dur)
	}
	m["UserData"] = ws.dto(m["Id"].(string))
	m["Chapters"] = s.jfChapters(ctx, main)
	if t := s.jfTrickplay(main); t != nil {
		m["Trickplay"] = jm{sources[0]["Id"].(string): t}
	}
	parts, err := s.jfPartFiles(ctx, ref)
	if err != nil {
		return err
	}
	if len(parts) > 1 {
		m["PartCount"] = len(parts)
	}
	return nil
}

func (s *Server) jfChapters(ctx context.Context, f db.File) []jm {
	out := []jm{}
	for i, c := range s.jfMedia(ctx, f).Chapters {
		name := c.Title
		if name == "" {
			name = "Chapter " + strconv.Itoa(i+1)
		}
		out = append(out, jm{"Name": name, "StartPositionTicks": toTicks(c.Start)})
	}
	return out
}

func (s *Server) jfSimilar(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if ref.kind != jfMovieSeries {
		jfEmpty(w, r)
		return
	}
	it, err := s.db.Item(r.Context(), ref.id)
	if err != nil {
		writeErr(w, err)
		return
	}
	list, err := s.db.Items(r.Context(), it.Kind, false)
	if err != nil {
		writeErr(w, err)
		return
	}
	shared := func(x db.ItemSummary) int {
		n := 0
		for _, g := range x.Genres {
			if slices.Contains(it.Genres, g) {
				n++
			}
		}
		return n
	}
	list = slices.DeleteFunc(list, func(x db.ItemSummary) bool { return x.ID == it.ID || shared(x) == 0 })
	slices.SortStableFunc(list, func(a, b db.ItemSummary) int {
		return cmp.Or(cmp.Compare(shared(b), shared(a)), cmp.Compare(deref(b.Rating), deref(a.Rating)))
	})
	list = list[:min(len(list), min(max(jfParams(r).int("limit", 12), 1), 50))]
	jfList(w, s.jfTitles(list), len(list), 0)
}

func (s *Server) jfExtras(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	out := []jm{}
	if err == nil && ref.kind == jfMovieSeries {
		var it db.Item
		if it, err = s.db.Item(r.Context(), ref.id); err == nil && it.Kind == "movie" {
			var files []db.File
			files, err = s.db.ItemFiles(r.Context(), ref.id)
			for _, f := range files {
				if f.Role == "extra" && f.Problem == "" {
					out = append(out, s.jfFileItem(it, f))
				}
			}
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) jfAncestors(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []jm{}
	if ref.kind == jfMovieSeries {
		if it, err := s.db.Item(r.Context(), ref.id); err == nil {
			v := viewMovies
			if it.Kind == "series" {
				v = viewShows
			}
			out = append(out, s.jfView(v))
		}
	} else if ref.kind == jfEpisode || ref.kind == jfSeason {
		out = append(out, s.jfView(viewShows))
	}
	writeJSON(w, http.StatusOK, out)
}

// --- genres, people, search -----------------------------------------------------------

// genreNames lists the genres of titles the profile may see; kind "" is both.
func (s *Server) genreNames(ctx context.Context, kind string) ([]string, error) {
	seen := map[string]bool{}
	names := []string{}
	for _, k := range []string{"movie", "series"} {
		if kind != "" && k != kind {
			continue
		}
		list, err := s.db.Items(ctx, k, false)
		if err != nil {
			return nil, err
		}
		for _, it := range list {
			for _, g := range it.Genres {
				if !seen[g] {
					seen[g] = true
					names = append(names, g)
				}
			}
		}
	}
	slices.Sort(names)
	return names, nil
}

func jfKindParam(p params) string {
	if ref, ok := jfParse(p.get("parentid")); ok && ref.kind == jfView {
		if ref.id == viewShows {
			return "series"
		}
		return "movie"
	}
	t := lower(p.list("includeitemtypes", ","))
	switch {
	case len(t) == 1 && t[0] == "movie":
		return "movie"
	case len(t) == 1 && t[0] == "series":
		return "series"
	}
	return ""
}

func (s *Server) jfGenres(w http.ResponseWriter, r *http.Request) {
	p := jfParams(r)
	names, err := s.genreNames(r.Context(), jfKindParam(p))
	if err != nil {
		writeErr(w, err)
		return
	}
	pg, start := page(names, p)
	out := []jm{}
	for _, n := range pg {
		out = append(out, s.jfGenreItem(n))
	}
	jfList(w, out, len(names), start)
}

func (s *Server) jfGenre(w http.ResponseWriter, r *http.Request) {
	names, err := s.genreNames(r.Context(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, n := range names {
		if strings.EqualFold(n, chi.URLParam(r, "name")) {
			writeJSON(w, http.StatusOK, s.jfGenreItem(n))
			return
		}
	}
	writeErr(w, db.ErrNotFound)
}

func (s *Server) jfFilters(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), jfParams(r)
	kind := jfKindParam(p)
	names, err := s.genreNames(ctx, kind)
	if err != nil {
		writeErr(w, err)
		return
	}
	years := map[int]bool{}
	for _, k := range []string{"movie", "series"} {
		if kind != "" && k != kind {
			continue
		}
		list, err := s.db.Items(ctx, k, false)
		if err != nil {
			writeErr(w, err)
			return
		}
		for _, it := range list {
			if it.Year != nil {
				years[*it.Year] = true
			}
		}
	}
	ys := []int{}
	for y := range years {
		ys = append(ys, y)
	}
	slices.Sort(ys)
	writeJSON(w, http.StatusOK, jm{"Genres": names, "Tags": []any{}, "OfficialRatings": []any{}, "Years": ys})
}

func (s *Server) jfPersons(w http.ResponseWriter, r *http.Request) {
	p := jfParams(r)
	q := p.get("searchterm")
	if q == "" { // favourites and the like: people can't be one here
		jfEmpty(w, r)
		return
	}
	list, err := s.jfSearch(r.Context(), q, map[string]bool{"person": true}, p.int("limit", 50))
	if err != nil {
		writeErr(w, err)
		return
	}
	jfList(w, list, len(list), 0)
}

// jfSearch finds titles with Couchside's own search, so the apps get its
// ranking. types are Jellyfin's, in lower case; none means all but people
// and guide programs.
func (s *Server) jfSearch(ctx context.Context, text string, types map[string]bool, limit int) ([]jm, error) {
	if rs := []rune(text); len(rs) > maxSearchQuery {
		text = string(rs[:maxSearchQuery])
	}
	out := []jm{}
	q := search.NewQuery(text)
	if q.Empty() {
		return out, nil
	}
	docs, err := s.index.get(ctx, s.db, s.tv != nil)
	if err != nil {
		return nil, err
	}
	hits := search.Find(docs, q, min(max(limit, 1), 50), time.Now().Unix())
	ids := func(kind string, names ...string) []int64 {
		ok := len(types) == 0 && kind != "person" && kind != "program"
		for _, n := range names {
			ok = ok || types[n]
		}
		var list []int64
		for _, h := range hits[kind] {
			if ok {
				list = append(list, h.ID)
			}
		}
		return list
	}
	for _, k := range []string{"movie", "series"} {
		list, err := s.db.ItemsByID(ctx, ids(k, k))
		if err != nil {
			return nil, err
		}
		out = append(out, s.jfTitles(list)...)
	}
	shows := map[int64]show{}
	for _, id := range ids("episode", "episode") {
		m, err := s.jfEpisodeByID(ctx, id, shows)
		if errors.Is(err, db.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	people, err := s.db.PeopleByID(ctx, ids("person", "person"))
	if err != nil {
		return nil, err
	}
	for _, p := range people {
		out = append(out, s.jfPersonItem(p.ID, p.Name, p.HasPhoto))
	}
	if s.tv == nil {
		return out, nil
	}
	if len(types) == 0 || types["livetvchannel"] || types["tvchannel"] {
		for _, h := range hits["channel"] {
			if m, err := s.jfChannelByNumber(ctx, h.Ref); err == nil {
				out = append(out, m)
			}
		}
	}
	for _, id := range ids("program", "livetvprogram", "program") {
		if m, err := s.jfProgramByID(ctx, id); err == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *Server) jfSearchHints(w http.ResponseWriter, r *http.Request) {
	p := jfParams(r)
	types := map[string]bool{}
	for _, t := range p.list("includeitemtypes", ",") {
		types[strings.ToLower(t)] = true
	}
	list, err := s.jfSearch(r.Context(), p.get("searchterm"), types, p.int("limit", 20))
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, m := range list {
		m["ItemId"] = m["Id"]
		if t, ok := m["ImageTags"].(jm)["Primary"]; ok {
			m["PrimaryImageTag"] = t
		}
	}
	writeJSON(w, http.StatusOK, jm{"SearchHints": list, "TotalRecordCount": len(list)})
}

// --- watched and favourites ---------------------------------------------------------------

// jfFilesOf are the files that marking an item watched covers.
func (s *Server) jfFilesOf(ctx context.Context, ref jref) ([]db.File, error) {
	switch ref.kind {
	case jfMovieSeries:
		if _, err := s.db.Item(ctx, ref.id); err != nil {
			return nil, err
		}
		return s.db.FeatureFiles(ctx, ref.id)
	case jfSeason:
		if _, err := s.loadShow(ctx, ref.id); err != nil {
			return nil, err
		}
		eps, err := s.db.SeriesEpisodes(ctx, ref.id)
		if err != nil {
			return nil, err
		}
		in := map[int64]bool{}
		for _, e := range eps {
			in[e.ID] = e.Season == ref.season
		}
		files, err := s.db.FeatureFiles(ctx, ref.id)
		return slices.DeleteFunc(files, func(f db.File) bool { return f.EpisodeID == nil || !in[*f.EpisodeID] }), err
	case jfEpisode:
		return s.db.EpisodeCopies(ctx, ref.id)
	case jfFile:
		f, err := s.db.File(ctx, ref.id)
		return []db.File{f}, err
	}
	return nil, db.ErrNotFound
}

func (s *Server) jfPlayed(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	files, err := s.jfFilesOf(r.Context(), ref)
	if err != nil {
		writeErr(w, err)
		return
	}
	ids := []int64{}
	for _, f := range files {
		ids = append(ids, f.ID)
	}
	if err := s.db.SetWatched(r.Context(), ids, r.Method == http.MethodPost); err != nil {
		writeErr(w, err)
		return
	}
	s.jfUserDataOf(w, r)
}

// jfFavorite is "My list" for a title and a favourite for a channel.
func (s *Server) jfFavorite(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, on := r.Context(), r.Method == http.MethodPost
	switch ref.kind {
	case jfMovieSeries:
		if _, err = s.db.Item(ctx, ref.id); err == nil {
			err = s.db.SetWatchlist(ctx, ref.id, on)
		}
	case jfChannel:
		err = s.db.SetChannelPinned(ctx, ref.channel, on)
	case jfProgram:
		var p db.Program
		if p, err = s.db.Program(ctx, ref.id); err == nil {
			err = s.db.SetChannelPinned(ctx, p.Channel, on)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.jfUserDataOf(w, r)
}

func (s *Server) jfUserDataOf(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	m, err := s.jfItemOf(r.Context(), ref, false)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m["UserData"])
}

// --- pictures ---------------------------------------------------------------------------------

var reLocalArt = regexp.MustCompile(`^/api/artwork/(items|files)/(\d+)/([a-z-]+)`)

// jfImage serves an item's picture from Couchside's artwork. It's open and
// shows no more than /api/artwork does.
func (s *Server) jfImage(w http.ResponseWriter, r *http.Request) {
	ref, err := jfRef(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, p := r.Context(), jfParams(r)
	typ := strings.ToLower(chi.URLParam(r, "type"))
	art := func(id int64, kind string) {
		serveImage(w, r, filepath.Join(worker.ItemArtDir(s.cfg.CacheDir, id), artKinds[kind]))
	}
	wide := typ == "backdrop" || typ == "thumb"
	remote := func(u string) {
		// A library channel's programs have a title's own artwork.
		if m := reLocalArt.FindStringSubmatch(u); m != nil {
			id, _ := strconv.ParseInt(m[2], 10, 64)
			if m[1] == "files" {
				serveImage(w, r, worker.FileStillPath(s.cfg.CacheDir, id))
			} else if artKinds[m[3]] != "" {
				art(id, m[3])
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if u == "" || u[0] == '/' {
			http.NotFound(w, r)
			return
		}
		r2 := r.Clone(ctx)
		q := r2.URL.Query()
		clear(q)
		q.Set("u", u)
		r2.URL.RawQuery = q.Encode()
		s.remoteImage(w, r2)
	}
	switch {
	case typ != "primary" && !wide:
		http.NotFound(w, r)
	case ref.kind == jfMovieSeries || ref.kind == jfSeason:
		small := 0
		for _, k := range []string{"maxwidth", "width", "fillwidth"} {
			small = max(small, p.int(k, 0))
		}
		switch {
		case wide:
			art(ref.id, "backdrop")
		case small > 0 && small <= 360:
			art(ref.id, "poster-thumb")
		default:
			art(ref.id, "poster")
		}
	case ref.kind == jfEpisode:
		// With no profile in ctx every copy counts, and one of them has the still.
		files, err := s.db.EpisodeCopies(ctx, ref.id)
		for _, f := range files {
			if err == nil && f.HasStill {
				serveImage(w, r, worker.FileStillPath(s.cfg.CacheDir, f.ID))
				return
			}
		}
		http.NotFound(w, r)
	case ref.kind == jfFile:
		serveImage(w, r, worker.FileStillPath(s.cfg.CacheDir, ref.id))
	case ref.kind == jfPerson:
		chi.RouteContext(ctx).URLParams.Add("id", strconv.FormatInt(ref.id, 10))
		s.personPhoto(w, r)
	case ref.kind == jfChannel:
		c, err := s.db.Channel(ctx, ref.channel)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		remote(string(c.LogoURL))
	case ref.kind == jfProgram:
		pr, err := s.db.Program(ctx, ref.id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		remote(string(pr.ImageURL))
	default:
		http.NotFound(w, r)
	}
}
