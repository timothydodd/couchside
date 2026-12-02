package db

import (
	"context"
	"fmt"
	"testing"
)

func TestEpisodeOrder(t *testing.T) {
	d := openTest(t)
	bg := context.Background()
	lib, _ := d.CreateLibrary(bg, "TV", "/tv", "tv")
	show, _, _ := d.EnsureItem(bg, lib, "series", "Batman", 1992)
	// The files' (and provider's) order.
	titles := []string{"The Cat and the Claw (1)", "On Leather Wings", "Heart of Ice", "Two-Face: Part I", "Almost Got 'im", "Not Listed"}
	var meta []EpisodeMeta
	files := map[string]int64{}
	for i, title := range titles {
		ep, _ := d.EnsureEpisode(bg, show, 1, i+1, "", "")
		f, err := d.UpsertFile(bg, File{LibraryID: lib, MediaItemID: show, EpisodeID: &ep, Path: fmt.Sprintf("/tv/Batman/S01E%02d.mkv", i+1), Size: 1, Mtime: 1}, 1)
		if err != nil {
			t.Fatal(err)
		}
		files[title] = f
		meta = append(meta, EpisodeMeta{Season: 1, Episode: i + 1, Title: title})
	}
	if err := d.ApplyEpisodeMeta(bg, show, meta); err != nil {
		t.Fatal(err)
	}

	o, err := d.SetEpisodeOrder(bg, show, `s01e01 On Leather Wings
s01e02 Two-Face Part One
S01E03 - Heart of Ise

s02e01 The Cat and the Claw Part One
2x02 Almost Got 'Im
s02e03 Not in the Library
what is this`)
	if err != nil {
		t.Fatal(err)
	}
	if o.Episodes != 6 || o.Matched != 5 || len(o.Unmatched) != 1 || o.Unmatched[0].Title != "Not Listed" ||
		len(o.Missing) != 1 || o.Missing[0] != "s02e03 Not in the Library" || len(o.Bad) != 1 {
		t.Fatalf("fit = %+v", o)
	}
	eps, err := d.SeriesEpisodes(bg, show)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range eps {
		got = append(got, fmt.Sprintf("S%dE%d %s", e.Season, e.Episode, e.Title))
	}
	want := []string{"S1E1 On Leather Wings", "S1E2 Two-Face: Part I", "S1E3 Heart of Ice", "S1E6 Not Listed", "S2E1 The Cat and the Claw (1)", "S2E2 Almost Got 'im"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("episodes = %q\nwant %q", got, want)
	}

	// Playback follows the order: after "On Leather Wings" comes "Two-Face".
	p, err := d.PlayInfo(bg, files["On Leather Wings"])
	if err != nil || p.NextFileID == nil || *p.NextFileID != files["Two-Face: Part I"] || p.Subtitle != "S1 · E1 · On Leather Wings" {
		t.Fatalf("play = %+v, %v", p, err)
	}
	// The provider still finds the episode by its own number.
	if err := d.ApplyEpisodeMeta(bg, show, []EpisodeMeta{{Season: 1, Episode: 2, Title: "On Leather Wings", Plot: "Man-Bat."}}); err != nil {
		t.Fatal(err)
	}
	if seasons, _ := d.SeriesSeasons(bg, show); len(seasons) != 1 {
		t.Fatalf("seasons = %v", seasons)
	}

	// A re-match that changes a title is picked up; the text is kept.
	if err := d.ApplyEpisodeMeta(bg, show, []EpisodeMeta{{Season: 1, Episode: 6, Title: "Not in the Library"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.ReapplyEpisodeOrders(bg, lib); err != nil {
		t.Fatal(err)
	}
	o, err = d.EpisodeOrder(bg, show)
	if err != nil || o.Matched != 6 || len(o.Missing) != 0 || o.Text == "" {
		t.Fatalf("after re-match = %+v, %v", o, err)
	}

	// Clearing puts every episode back on its own number.
	if _, err := d.SetEpisodeOrder(bg, show, ""); err != nil {
		t.Fatal(err)
	}
	eps, _ = d.SeriesEpisodes(bg, show)
	for i, e := range eps {
		if e.Season != 1 || e.Episode != i+1 {
			t.Fatalf("after clearing: %+v", eps)
		}
	}
	movie, _, _ := d.EnsureItem(bg, lib, "movie", "Heat", 1995)
	if _, err := d.SetEpisodeOrder(bg, movie, "s01e01 x"); err != ErrNotFound {
		t.Fatalf("movie: %v", err)
	}
}
