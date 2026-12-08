package gextto

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// seasonSweepIndexer answers the season query with episodes 1 and 2 and the
// episode query with that episode only, recording every query.
func seasonSweepIndexer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	queries := []string{}
	item := func(title string, hash int) string {
		return fmt.Sprintf(`<item><title>%s</title><size>2000000000</size>`+
			`<torznab:attr name="seeders" value="50"/><torznab:attr name="category" value="5000"/>`+
			`<torznab:attr name="infohash" value="%040d"/></item>`, title, hash)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		w.Header().Set("Content-Type", "application/xml")
		if query == "" {
			_, _ = io.WriteString(w, `<?xml version="1.0"?><caps><searching>`+
				`<search available="yes" supportedParams="q"/>`+
				`<tv-search available="yes" supportedParams="q,season,ep"/></searching></caps>`)
			return
		}
		mu.Lock()
		queries = append(queries, query)
		mu.Unlock()
		items := ""
		switch query {
		case "Test Show S01":
			items = item("Test.Show.S01E01.1080p.WEB-DL.iTALiAN.x264-GRUPPO", 1) + item("Test.Show.S01E02.1080p.WEB-DL.iTALiAN.x264-GRUPPO", 2)
		case "Test Show S01E03":
			items = item("Test.Show.S01E03.1080p.WEB-DL.iTALiAN.x264-GRUPPO", 3)
		}
		_, _ = io.WriteString(w, `<?xml version="1.0"?><rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>`+items+`</channel></rss>`)
	}))
	t.Cleanup(server.Close)
	return server, &queries
}

// «Search missing» asks one season query for a season with several gaps and
// an episode query only for the gaps it left uncovered: three gaps cost two
// requests instead of three, and every gap is still found.
func TestSearchMissingSweepsTheSeasonBeforeAskingEachEpisode(t *testing.T) {
	state := newCycleState(t)
	cfg := state.cfg
	server, queries := seasonSweepIndexer(t)
	cfg.WebsearchEngines = nil
	cfg.Indexers = []IndexerConfig{{Name: "direct", URL: server.URL + "/api", APIKey: "k", Enabled: true}}
	state.engine = NewEngine()

	series := &SeriesConfig{Name: "Test Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+", Enabled: true}
	if _, err := state.db.db.Exec("INSERT INTO series (name, seasons, quality, language, enabled) VALUES (?,?,?,?,1)",
		series.Name, series.Seasons, series.Quality, series.Language); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series_metadata (series_name, season, episode_count, updated_at) VALUES (?,1,3,datetime('now'))", series.Name); err != nil {
		t.Fatalf("insert metadata: %v", err)
	}

	outcome := searchMissingEpisodes(context.Background(), state, cfg, series, nil)
	if outcome.TotalMissing != 3 || outcome.Searched != 3 {
		t.Fatalf("want 3 gaps searched, got %+v", outcome)
	}
	episodes := map[int64]bool{}
	for _, result := range outcome.Results {
		episodes[result.Episode] = true
	}
	if !episodes[1] || !episodes[2] || !episodes[3] {
		t.Fatalf("every gap must be found, got episodes %v from %+v", episodes, outcome.Results)
	}
	got := append([]string(nil), *queries...)
	sort.Strings(got)
	if strings.Join(got, " | ") != "Test Show S01 | Test Show S01E03" {
		t.Fatalf("queries = %q, want one season query and one episode query for the uncovered gap", got)
	}
}
