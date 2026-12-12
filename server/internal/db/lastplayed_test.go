package db

import (
	"context"
	"fmt"
	"testing"
)

// A show's page opens where the profile left it, which it works out from when
// each episode was last played; another profile's viewing doesn't count.
func TestSeriesEpisodesLastPlayed(t *testing.T) {
	d := openTest(t)
	bg := context.Background()
	lib, _ := d.CreateLibrary(bg, "TV", "/tv", "tv")
	show, _, _ := d.EnsureItem(bg, lib, "series", "Show", 2010)
	var files []int64
	for i := 1; i <= 3; i++ {
		ep, _ := d.EnsureEpisode(bg, show, 1, i, "", "")
		f, err := d.UpsertFile(bg, File{LibraryID: lib, MediaItemID: show, EpisodeID: &ep, Path: fmt.Sprintf("/tv/Show/S01E%02d.mkv", i), Size: 1, Mtime: 1}, 1)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	other, err := d.sql.Exec(`INSERT INTO profiles (name) VALUES ('Other')`)
	if err != nil {
		t.Fatal(err)
	}
	otherID, _ := other.LastInsertId()
	for _, w := range []struct{ profile, file, at int64 }{{1, files[1], 500}, {otherID, files[2], 900}} {
		if _, err := d.sql.Exec(`INSERT INTO watch_state (profile_id, file_id, position_sec, watched, updated_at) VALUES (?, ?, 60, 0, ?)`, w.profile, w.file, w.at); err != nil {
			t.Fatal(err)
		}
	}
	eps, err := d.SeriesEpisodes(WithProfile(bg, 1), show)
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 3 || eps[0].LastPlayedAt != 0 || eps[1].LastPlayedAt != 500 || eps[2].LastPlayedAt != 0 {
		t.Fatalf("episodes = %+v", eps)
	}
}
