package db

import "context"

// EpisodeText is what an episode list shows besides its numbers.
type EpisodeText struct {
	Plot       string
	RuntimeMin int
}

// EpisodeTexts returns the plot and runtime of a show's episodes, by episode
// id. SeriesEpisodes leaves them out, since the title page doesn't show
// them. Check the profile may see the show (Item) first.
func (d *DB) EpisodeTexts(ctx context.Context, seriesID int64) (map[int64]EpisodeText, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT id, plot, COALESCE(runtime_min, 0) FROM episodes WHERE series_id = ?`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]EpisodeText{}
	for rows.Next() {
		var id int64
		var t EpisodeText
		if err := rows.Scan(&id, &t.Plot, &t.RuntimeMin); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}

// KeepSession notes that a session is in use and moves its expiry, for a
// client that never refreshes its token.
func (d *DB) KeepSession(ctx context.Context, id string, now, expires int64, ip string) error {
	return affected(d.sql.ExecContext(ctx, `UPDATE sessions SET last_used_at = ?, expires_at = MAX(expires_at, ?), ip = ? WHERE id = ?`,
		now, expires, ip, id))
}
