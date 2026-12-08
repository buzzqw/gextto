package gextto

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/models"
)

// TestGapSearchOffersOnlyLastResortCopies: when the only copies of the missing
// episodes are outside the preferred profile, the search still returns them,
// marks them as a last resort and lets the picks queue one per episode. Throwing
// them away would leave the episode unfound although a copy is there.
func TestGapSearchOffersOnlyLastResortCopies(t *testing.T) {
	state := newCycleState(t)
	cfg := state.cfg

	series := &SeriesConfig{Name: "Test Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+"}
	if _, err := state.db.db.Exec("INSERT INTO series (name, seasons, quality, language, enabled) VALUES (?,?,?,?,1)",
		series.Name, series.Seasons, series.Quality, series.Language); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series_metadata (series_name, season, episode_count, updated_at) VALUES (?,1,2,'2020-01-01')", series.Name); err != nil {
		t.Fatalf("insert metadata: %v", err)
	}
	for _, ep := range []int64{1, 2} {
		title := fmt.Sprintf("Test Show S01E%02d 480p iTALiAN", ep)
		if _, err := state.db.db.Exec(`INSERT INTO series_feed_seen
			(title,name,season,episode,resolution,codec,audio,quality_score,magnet,source,found_at)
			VALUES (?,?,1,?,?,?,?,?,?,?,'2020-01-01')`,
			title, series.Name, ep, "480p", "x264", "ac3", 10,
			"magnet:?xt=urn:btih:"+strings.Repeat(string(rune('a'+ep)), 40), "test"); err != nil {
			t.Fatalf("insert feed row: %v", err)
		}
	}

	outcome := searchMissingEpisodes(context.Background(), state, cfg, series, nil)
	if outcome.TotalMissing != 2 || outcome.Searched != 2 || len(outcome.Results) != 2 {
		t.Fatalf("want 2 episodes searched with 2 results, got %+v", outcome)
	}
	for _, r := range outcome.Results {
		if !r.Release.LastResort {
			t.Fatalf("%q was offered as a normal copy, not as a last resort", r.Release.Title)
		}
	}
	if picks, _ := v2BestGapPicks(outcome.Results, outcome.Gaps, false); len(picks) != 2 {
		t.Fatalf("want a pick for each episode, got %+v", picks)
	}
}

// TestEpisodeSearchListsCopiesThatDeclareNoLanguage: the single-episode panel
// used to end empty for an eD2k answer whose name carries no language, the same
// file «Search missing» now shows. It lists it marked «fuori profilo».
func TestEpisodeSearchListsCopiesThatDeclareNoLanguage(t *testing.T) {
	cfg := DefaultConfig()
	series := SeriesConfig{Name: "Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+"}
	link := "ed2k://|file|Show.S01E01.WEB.x264-GRP.mkv|1000000|0123456789ABCDEF0123456789ABCDEF|/"
	results := []gh7EpisodeResult{{
		Release: models.Release{
			Title:    "Show.S01E01.WEB.x264-GRP.mkv",
			Kind:     "series",
			Ed2kLink: link,
			Quality:  models.Quality{Resolution: "unknown", Language: "unknown"},
		},
		Origin: episodeOriginED2K,
	}}
	listed := displayedEpisodeResults(results, &cfg, series)
	if len(listed) != 1 || !listed[0].Release.OutsideProfile || listed[0].Release.LastResort {
		t.Fatalf("listed = %+v, want the copy marked outside the profile", listed)
	}
	declared := results[0]
	declared.Release.Title = "Show.S01E01.720p.ENG.mkv"
	declared.Release.Ed2kLink = "ed2k://|file|Show.S01E01.720p.ENG.mkv|1000000|FEDCBA9876543210FEDCBA9876543210|/"
	declared.Release.Quality = models.Quality{Resolution: "720p", Language: "eng", Languages: []string{"eng"}}
	if got := displayedEpisodeResults([]gh7EpisodeResult{declared}, &cfg, series); len(got) != 0 {
		t.Fatalf("a declared different language stays out, got %+v", got)
	}
}
