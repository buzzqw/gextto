package gextto

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestSeasonUpgradeSearchListsOnlyBetterCopies: the search for better versions
// of a season searches the episodes already in the library too, and keeps for
// each one only the copies that would replace it. A season archived at 480p
// gets the 1080p copy of an episode, not a 480p copy of another one, and a
// season with nothing missing still has something to search.
func TestSeasonUpgradeSearchListsOnlyBetterCopies(t *testing.T) {
	state := newCycleState(t)
	cfg := state.cfg

	series := &SeriesConfig{Name: "Test Show", Quality: "480p-1080p", Language: "ita", Seasons: "1+"}
	if _, err := state.db.db.Exec("INSERT INTO series (name, seasons, quality, language, enabled) VALUES (?,?,?,?,1)",
		series.Name, series.Seasons, series.Quality, series.Language); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series_metadata (series_name, season, episode_count, updated_at) VALUES (?,1,2,'2020-01-01')", series.Name); err != nil {
		t.Fatalf("insert metadata: %v", err)
	}
	library := t.TempDir()
	for _, ep := range []int64{1, 2} {
		path := filepath.Join(library, fmt.Sprintf("Test Show - S01E%02d - [DVDRip][480p][x264][ITA].mkv", ep))
		if _, err := state.db.db.Exec(`INSERT INTO episodes(series_id,season,episode,title,downloaded_at,archive_path,quality_score)
			SELECT id,1,?,'',datetime('now'),?,10 FROM series WHERE name=?`, ep, path, series.Name); err != nil {
			t.Fatalf("insert episode: %v", err)
		}
	}
	feed := []struct {
		episode    int64
		title      string
		resolution string
	}{
		{1, "Test Show S01E01 1080p WEB-DL iTALiAN x264", "1080p"},
		{2, "Test Show S01E02 480p DVDRip iTALiAN x264", "480p"},
	}
	for index, row := range feed {
		if _, err := state.db.db.Exec(`INSERT INTO series_feed_seen
			(title,name,season,episode,resolution,codec,audio,quality_score,magnet,source,found_at)
			VALUES (?,?,1,?,?,?,?,?,?,?,'2020-01-01')`,
			row.title, series.Name, row.episode, row.resolution, "x264", "ac3", 10,
			"magnet:?xt=urn:btih:"+strings.Repeat(string(rune('a'+index)), 40), "test"); err != nil {
			t.Fatalf("insert feed row: %v", err)
		}
	}

	if missing := searchMissingEpisodes(context.Background(), state, cfg, series, nil); missing.TotalMissing != 0 {
		t.Fatalf("the season is complete, the missing search must find no gap: %+v", missing)
	}
	outcome := searchSeriesEpisodes(context.Background(), state, cfg, series, 1, nil)
	if outcome.TotalMissing != 2 || outcome.Searched != 2 {
		t.Fatalf("want both episodes of the season searched, got %+v", outcome)
	}
	if len(outcome.Results) != 1 || outcome.Results[0].Episode != 1 || !strings.Contains(outcome.Results[0].Release.Title, "1080p") {
		t.Fatalf("want only the 1080p copy of episode 1, got %+v", outcome.Results)
	}
	if picks, _ := v2BestGapPicks(outcome.Results, outcome.Gaps, true); len(picks) != 1 {
		t.Fatalf("want one pick, got %+v", picks)
	}
	if view := v2GapSearchResultFromOutcome(outcome, "/", series.Name); view.Season != 1 {
		t.Fatalf("the result must say it is a search for better versions: %+v", view)
	}
}
