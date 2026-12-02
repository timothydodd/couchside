-- An admin's own episode order for a show (the title page's "⋯" → Episode
-- order): a pasted list of "s01e02 Title" lines, kept as typed on the show.
-- Each line is matched to an episode by title and gives it the number it is
-- listed and played under. The episode's real number (what the file and the
-- provider say) is untouched, so scans and matches work as before.
ALTER TABLE media_items ADD COLUMN episode_order TEXT NOT NULL DEFAULT '';
ALTER TABLE episodes ADD COLUMN custom_season INTEGER;
ALTER TABLE episodes ADD COLUMN custom_episode INTEGER;
