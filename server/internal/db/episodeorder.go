package db

import (
	"context"
	"database/sql"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/timothydodd/couchside/internal/metadata"
)

// An episode order is an admin's own list of a show's episodes, one
// "s01e02 Title" per line. Each line is matched to an episode by its title
// and gives that episode the number it is listed and played under
// (episodes.custom_season / custom_episode). The real number, which the
// file name and the provider use, never changes, so the episode keeps its
// plot, still and credits. The text is kept on the show and matched again
// whenever titles may have changed (a match, a scan).

// epNums is an episode's season and number as shown: the admin's when the
// show has an order that names it, else its own. Use it wherever episodes
// are listed, ordered or stepped through for a viewer; work that follows
// the files or the provider (scans, matches, recording rules, intro
// detection) reads e.season and e.episode.
func epNums(alias string) string {
	return "COALESCE(" + alias + ".custom_season, " + alias + ".season), COALESCE(" + alias + ".custom_episode, " + alias + ".episode)"
}

// OrderLine is one line of an episode order.
type OrderLine struct {
	Season, Episode int
	Title           string
	Raw             string
}

var orderLineRe = regexp.MustCompile(`(?i)^(?:s(?:eason)?\s*(\d{1,4})\s*e(?:p(?:isode)?)?\s*(\d{1,4})|(\d{1,4})x(\d{1,4}))(?:[\s:.\-–—|)\]]+(.*))?$`)

// ParseEpisodeOrder reads the list. Blank lines and lines starting with #
// are skipped; bad holds the lines that aren't "s01e02 Title" (or
// "1x02 Title"), have no title, or repeat a number already given.
func ParseEpisodeOrder(text string) (lines []OrderLine, bad []string) {
	seen := map[[2]int]bool{}
	for _, raw := range strings.Split(text, "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		m := orderLineRe.FindStringSubmatch(raw)
		if m == nil {
			bad = append(bad, raw)
			continue
		}
		s, e := m[1], m[2]
		if s == "" {
			s, e = m[3], m[4]
		}
		l := OrderLine{Title: strings.TrimSpace(m[5]), Raw: raw}
		l.Season, _ = strconv.Atoi(s)
		l.Episode, _ = strconv.Atoi(e)
		if l.Title == "" || seen[[2]int{l.Season, l.Episode}] {
			bad = append(bad, raw)
			continue
		}
		seen[[2]int{l.Season, l.Episode}] = true
		lines = append(lines, l)
	}
	return lines, bad
}

var partNumbers = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7", "eight": "8", "nine": "9", "ten": "10",
	"i": "1", "ii": "2", "iii": "3", "iv": "4", "v": "5", "vi": "6", "vii": "7", "viii": "8", "ix": "9", "x": "10",
}

// looseTitle is a title's key for matching lists written another way:
// "Two-Face Part One", "Two-Face (1)" and "Two-Face: Part I" are all
// "twoface1". A number word or Roman numeral counts as a part number only
// after "part" or at the end.
func looseTitle(t string) string {
	f := strings.Fields(metadata.Normalize(t))
	out := make([]string, 0, len(f))
	for i, w := range f {
		if (w == "part" || w == "pt") && i > 0 && i < len(f)-1 {
			continue
		}
		if n, ok := partNumbers[w]; ok && i > 0 && (i == len(f)-1 || f[i-1] == "part" || f[i-1] == "pt") {
			w = n
		}
		out = append(out, w)
	}
	return strings.Join(out, "")
}

// similarity is 1 for equal strings, falling to 0 as they differ (edit
// distance over the longer length).
func similarity(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return 1 - float64(prev[len(rb)])/float64(max(len(ra), len(rb)))
}

// closeEnough is how alike two titles must be to pair when nothing matches
// exactly: a typo or a dropped word, not another episode.
const closeEnough = 0.82

// matchOrder pairs lines with episodes by title: the same title first, then
// the same title written another way (looseTitle), then the closest
// spelling. Episodes are in their own order, so of two with one title the
// earlier takes the earlier line. It returns each matched episode's line
// (by index into eps) and the indexes of lines left over.
func matchOrder(lines []OrderLine, eps []EpisodeRef) (byEp map[int]OrderLine, left []int) {
	byEp = map[int]OrderLine{}
	lineDone := make([]bool, len(lines))
	pass := func(key func(string) string) {
		free := map[string][]int{}
		for i, e := range eps {
			if _, done := byEp[i]; !done && e.Title != "" {
				k := key(e.Title)
				free[k] = append(free[k], i)
			}
		}
		for li, l := range lines {
			if lineDone[li] {
				continue
			}
			k := key(l.Title)
			if k == "" || len(free[k]) == 0 {
				continue
			}
			byEp[free[k][0]] = l
			free[k] = free[k][1:]
			lineDone[li] = true
		}
	}
	pass(metadata.Normalize)
	pass(looseTitle)

	type pair struct {
		line, ep int
		score    float64
	}
	var pairs []pair
	for li, l := range lines {
		if lineDone[li] {
			continue
		}
		lk := looseTitle(l.Title)
		for i, e := range eps {
			if _, done := byEp[i]; done || e.Title == "" {
				continue
			}
			if s := similarity(lk, looseTitle(e.Title)); s >= closeEnough {
				pairs = append(pairs, pair{li, i, s})
			}
		}
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].score > pairs[b].score })
	for _, p := range pairs {
		if _, done := byEp[p.ep]; done || lineDone[p.line] {
			continue
		}
		byEp[p.ep] = lines[p.line]
		lineDone[p.line] = true
	}
	for li, done := range lineDone {
		if !done {
			left = append(left, li)
		}
	}
	return byEp, left
}

// EpisodeOrder is a show's saved order and how it fits the episodes here.
type EpisodeOrder struct {
	Text     string `json:"text"`
	Episodes int    `json:"episodes"` // episodes the show has here
	Matched  int    `json:"matched"`  // of those, how many a line names
	// Unmatched are episodes no line names, with their own numbers; they
	// keep them. Empty when there's no order.
	Unmatched []EpisodeRef `json:"unmatched"`
	// Missing are lines whose episode isn't here (not in the library, or
	// under a title too different to recognise).
	Missing []string `json:"missing"`
	// Bad are lines that couldn't be read.
	Bad []string `json:"bad"`
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// fitOrder matches text against the series' episodes.
func fitOrder(ctx context.Context, q querier, seriesID int64, text string) (EpisodeOrder, map[int64]OrderLine, error) {
	o := EpisodeOrder{Text: text, Unmatched: []EpisodeRef{}, Missing: []string{}, Bad: []string{}}
	rows, err := q.QueryContext(ctx, `SELECT e.id, e.season, e.episode, e.title FROM episodes e
		WHERE e.series_id = ? AND EXISTS (SELECT 1 FROM files f WHERE f.episode_id = e.id) ORDER BY e.season, e.episode`, seriesID)
	if err != nil {
		return o, nil, err
	}
	defer rows.Close()
	var eps []EpisodeRef
	for rows.Next() {
		var e EpisodeRef
		if err := rows.Scan(&e.ID, &e.Season, &e.Episode, &e.Title); err != nil {
			return o, nil, err
		}
		eps = append(eps, e)
	}
	if err := rows.Err(); err != nil {
		return o, nil, err
	}
	o.Episodes = len(eps)
	lines, bad := ParseEpisodeOrder(text)
	if bad != nil {
		o.Bad = bad
	}
	set := map[int64]OrderLine{}
	if len(lines) == 0 {
		return o, set, nil
	}
	byEp, left := matchOrder(lines, eps)
	for i, e := range eps {
		if l, ok := byEp[i]; ok {
			set[e.ID] = l
		} else {
			o.Unmatched = append(o.Unmatched, e)
		}
	}
	for _, li := range left {
		o.Missing = append(o.Missing, lines[li].Raw)
	}
	o.Matched = len(set)
	return o, set, nil
}

// EpisodeOrder returns a series' saved order (Text is "" when it has none)
// and how it fits; ErrNotFound when id isn't a series.
func (d *DB) EpisodeOrder(ctx context.Context, seriesID int64) (EpisodeOrder, error) {
	var text string
	if err := d.sql.QueryRowContext(ctx, `SELECT episode_order FROM media_items WHERE id = ? AND kind = 'series'`, seriesID).Scan(&text); err != nil {
		return EpisodeOrder{}, notFound(err)
	}
	o, _, err := fitOrder(ctx, d.sql, seriesID, text)
	return o, err
}

// SetEpisodeOrder saves a series' order and renumbers its episodes to it;
// an empty text puts every episode back on its own number.
func (d *DB) SetEpisodeOrder(ctx context.Context, seriesID int64, text string) (EpisodeOrder, error) {
	return d.applyOrder(ctx, seriesID, &text)
}

// ReapplyEpisodeOrder matches a series' saved order again, after its
// episodes or their titles changed. A series without one is left alone.
func (d *DB) ReapplyEpisodeOrder(ctx context.Context, seriesID int64) error {
	_, err := d.applyOrder(ctx, seriesID, nil)
	return notFoundOK(err)
}

// ReapplyEpisodeOrders does that for every series with an order that has a
// file in the library.
func (d *DB) ReapplyEpisodeOrders(ctx context.Context, libraryID int64) error {
	rows, err := d.sql.QueryContext(ctx, `SELECT m.id FROM media_items m WHERE m.episode_order <> ''
		AND EXISTS (SELECT 1 FROM files f WHERE f.media_item_id = m.id AND f.library_id = ?)`, libraryID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := d.ReapplyEpisodeOrder(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) applyOrder(ctx context.Context, seriesID int64, text *string) (EpisodeOrder, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return EpisodeOrder{}, err
	}
	defer tx.Rollback()
	var saved string
	if err := tx.QueryRowContext(ctx, `SELECT episode_order FROM media_items WHERE id = ? AND kind = 'series'`, seriesID).Scan(&saved); err != nil {
		return EpisodeOrder{}, notFound(err)
	}
	if text == nil {
		if saved == "" {
			return EpisodeOrder{}, tx.Commit()
		}
		text = &saved
	} else if *text != saved {
		if _, err := tx.ExecContext(ctx, `UPDATE media_items SET episode_order = ?, updated_at = unixepoch() WHERE id = ?`, *text, seriesID); err != nil {
			return EpisodeOrder{}, err
		}
	}
	o, set, err := fitOrder(ctx, tx, seriesID, *text)
	if err != nil {
		return o, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, custom_season, custom_episode FROM episodes WHERE series_id = ?`, seriesID)
	if err != nil {
		return o, err
	}
	type change struct {
		id   int64
		s, e *int
	}
	var changes []change
	for rows.Next() {
		var id int64
		var s, e *int
		if err := rows.Scan(&id, &s, &e); err != nil {
			rows.Close()
			return o, err
		}
		l, ok := set[id]
		switch {
		case ok && (s == nil || e == nil || *s != l.Season || *e != l.Episode):
			changes = append(changes, change{id, &l.Season, &l.Episode})
		case !ok && (s != nil || e != nil):
			changes = append(changes, change{id, nil, nil})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return o, err
	}
	for _, c := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET custom_season = ?, custom_episode = ? WHERE id = ?`, c.s, c.e, c.id); err != nil {
			return o, err
		}
	}
	return o, tx.Commit()
}
