package gextto

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/models"
)

// TestGapsGroupedBySeriesAndSeason: the Missing tab shows one block per series
// (alphabetical) with its seasons in order and the episodes as codes, not one
// flat row per episode; the filter keeps the matching series and opens them.
func TestGapsGroupedBySeriesAndSeason(t *testing.T) {
	gaps := []libraryGap{
		{Series: "Walker", Season: 4, Episode: 3, AirDate: "2024-03-01"},
		{Series: "FBI", Season: 6, Episode: 2},
		{Series: "Walker", Season: 3, Episode: 9, AirDate: "2023-05-01"},
		{Series: "FBI", Season: 6, Episode: 1},
		{Series: "Walker", Season: 4, Episode: 1, AirDate: "2024-02-15"},
		{Series: "FBI: International", Season: 2, Episode: 5},
		{Series: "Dark Matter", Season: 1, Episode: 1},
		{Series: "New Tricks", Season: 1, Episode: 1},
	}
	view := v2GapsViewFrom(gaps, "")
	if view.Total != 8 || view.SeriesCount != 5 || view.Open {
		t.Fatalf("total=%d series=%d open=%v", view.Total, view.SeriesCount, view.Open)
	}
	if view.Series[0].Name != "Dark Matter" || view.Series[1].Name != "FBI" || view.Series[4].Name != "Walker" {
		t.Fatalf("order = %v", []string{view.Series[0].Name, view.Series[1].Name, view.Series[4].Name})
	}
	walker := view.Series[4]
	if walker.Count != 3 || walker.Latest != "2024-03-01" || len(walker.Seasons) != 2 {
		t.Fatalf("walker = %+v", walker)
	}
	if walker.Seasons[0].Season != 3 || walker.Seasons[1].Season != 4 ||
		walker.Seasons[1].Episodes[0].Code != "S04E01" || walker.Seasons[1].Episodes[1].Code != "S04E03" {
		t.Fatalf("walker seasons = %+v", walker.Seasons)
	}
	filtered := v2GapsViewFrom(gaps, "fbi")
	if filtered.SeriesCount != 2 || filtered.Total != 3 || !filtered.Open {
		t.Fatalf("filtered = %+v", filtered)
	}
}

// TestGapSearchRowsCarryTheEpisode: the bulk search used to report only a
// number, so the operator could not tell which episode a result belonged to.
// The row keeps the episode code next to the release.
func TestGapSearchRowsCarryTheEpisode(t *testing.T) {
	rows := v2SourceRowsFrom([]map[string]any{{
		"release": map[string]any{
			"title":  "FBI S06E03 1080p ITA",
			"magnet": "magnet:?xt=urn:btih:" + strings.Repeat("a", 40),
			"source": "indexer.one",
		},
		"origin":  "indexer",
		"season":  float64(6),
		"episode": float64(3),
	}})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].Episode != "S06E03" || rows[0].Title != "FBI S06E03 1080p ITA" || rows[0].Body == "" {
		t.Fatalf("row = %+v", rows[0])
	}
}

// TestGapSearchResultListsTheReleases: the panel after "Cerca mancanti" must
// show the releases with their Download button, not only a count with a hint
// to click an episode, and it must say that nothing was downloaded.
func TestGapSearchResultListsTheReleases(t *testing.T) {
	view := v2GapSearchResult{
		Results:  1,
		Episodes: 15,
		Total:    40,
		Sources: v2SourcesView{
			Redirect:    "/?view=series&tab=gaps",
			ShowEpisode: true,
			Results: []v2SourceRow{{
				Title:   "FBI S06E03 1080p ITA",
				Episode: "S06E03",
				Source:  "indexer.one",
				Score:   90,
				Body:    `{"items":[{"title":"FBI S06E03 1080p ITA","magnet":"magnet:?xt=urn:btih:` + strings.Repeat("a", 40) + `"}]}`,
			}},
		},
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_result", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buffer.String()
	for _, want := range []string{
		"Risultati:", "Puntate cercate:", "S06E03", "FBI S06E03 1080p ITA",
		"Scarica", "Nessun download automatico",
		`name="path" value="/api/archive/batch-download"`,
		`name="stay" value="1"`,
		`name="stay_title" value="Download"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "clicca una puntata") {
		t.Fatalf("old hint still in:\n%s", body)
	}
}

// TestGapDownloadKeepsTheResultsList: the Download button of a result must not
// navigate away. A whole-series search returns a long list and the operator
// queues several releases one after the other: a page reload emptied the list
// and hid the results after the first click. The answer is a toast instead.
func TestGapDownloadKeepsTheResultsList(t *testing.T) {
	state := newTestAppState(t)
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	release := `{"items":[{"title":"FBI S06E03 1080p ITA","magnet":"magnet:?xt=urn:btih:` + strings.Repeat("a", 40) + `"}]}`
	form := url.Values{
		"path":       {"/api/archive/batch-download"},
		"method":     {"POST"},
		"body":       {release},
		"stay":       {"1"},
		"stay_title": {"Download"},
		"redirect":   {"/?view=series&tab=gaps"},
	}
	request, err := http.NewRequest(http.MethodPost, server.URL+"/section/action", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("HX-Request", "true")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("section action: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stay action -> %d, want 200", response.StatusCode)
	}
	if redirect := response.Header.Get("HX-Redirect"); redirect != "" {
		t.Fatalf("stay action must not reload the page, got HX-Redirect %q", redirect)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`id="v2-toast-region" hx-swap-oob="innerHTML"`,
		`class="v2-toast"`,
		"Download",
		"Torrent aggiunto ai download con successo.",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

// TestGapSearchRunningShowsProgressAndCancel: the whole-series search runs as a
// background job, so the panel must say how far it is and offer a way to stop it
// instead of holding an HTTP request open.
func TestGapSearchRunningShowsProgressAndCancel(t *testing.T) {
	view := v2GapSearchResult{
		Running:  true,
		JobID:    "job-1",
		Filter:   "fbi",
		Slot:     "3",
		Progress: v2GapSearchProgress{Done: 3, Total: 52, Phase: "episodes"},
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_result", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buffer.String()
	for _, want := range []string{
		"Ricerca in corso:", "3/52", "puntate…", "Annulla",
		"/series/gaps/search/status?job=job-1", "/series/gaps/search/cancel",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

// TestGapSearchRowsCarryTheLastResortMark: the panel lists the outside-profile
// copy the cycle would take, so it must say what it is instead of showing a
// 480p download as a normal result.
func TestGapSearchRowsCarryTheLastResortMark(t *testing.T) {
	rows := v2SourceRowsFrom([]map[string]any{{
		"release": map[string]any{
			"title":       "FBI S06E03 480p ITA",
			"magnet":      "magnet:?xt=urn:btih:" + strings.Repeat("a", 40),
			"source":      "indexer.one",
			"last_resort": true,
		},
		"origin": "indexer",
	}})
	if len(rows) != 1 || !rows[0].LastResort {
		t.Fatalf("rows = %+v", rows)
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_sources_rows", v2SourcesView{ShowEpisode: true, Results: rows}); err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(buffer.String(), "ultima risorsa") {
		t.Fatalf("badge missing:\n%s", buffer.String())
	}
}

// TestSeriesDetailStartsTheBackgroundSearch: the detail page used to call the
// synchronous /api/series/{name}/search-missing, which has no episode cap any
// more: with a series full of gaps it held the request open for minutes. It
// must use the same background job as the Missing tab.
func TestSeriesDetailStartsTheBackgroundSearch(t *testing.T) {
	raw, err := os.ReadFile("uiweb/v2/templates/titles.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Contains(body, "/api/series/%s/search-missing") {
		t.Fatal("the series detail page still calls the synchronous missing search")
	}
	if !strings.Contains(body, `hx-post="/series/gaps/search"`) {
		t.Fatal("the series detail page does not start the background missing search")
	}
	if !strings.Contains(body, `id="v2-gap-result-series"`) {
		t.Fatal("the series detail page has no target for the search job")
	}
}

// gapTestRelease builds one search result of a missing episode.
func gapTestRelease(title, hash string, season, episode int64, score, seeders int64, lastResort bool) models.Release {
	s := season
	e := episode
	return models.Release{
		Title:      title,
		Magnet:     "magnet:?xt=urn:btih:" + hash,
		Season:     &s,
		Episode:    &e,
		Kind:       "series",
		Score:      score,
		Seeders:    seeders,
		LastResort: lastResort,
	}
}

// TestGapBestPicksChooseScoreThenSeeders: the bulk button queues one copy per
// missing episode, inside the profile first, then the highest score, then the
// most seeders.
func TestGapBestPicksChooseScoreThenSeeders(t *testing.T) {
	results := []gh2EpisodeResult{
		{Release: gapTestRelease("ep1 high seed", strings.Repeat("1", 40), 4, 1, 100, 90, false), Origin: episodeOriginIndexer, Season: 4, Episode: 1},
		{Release: gapTestRelease("ep1 high score", strings.Repeat("2", 40), 4, 1, 300, 2, false), Origin: episodeOriginIndexer, Season: 4, Episode: 1},
		{Release: gapTestRelease("ep1 last resort", strings.Repeat("3", 40), 4, 1, 900, 100, true), Origin: episodeOriginIndexer, Season: 4, Episode: 1},
		{Release: gapTestRelease("ep2 few seeds", strings.Repeat("4", 40), 4, 2, 150, 3, false), Origin: episodeOriginIndexer, Season: 4, Episode: 2},
		{Release: gapTestRelease("ep2 many seeds", strings.Repeat("5", 40), 4, 2, 150, 40, false), Origin: episodeOriginIndexer, Season: 4, Episode: 2},
	}
	picks, _ := v2BestGapPicks(results, [][2]int64{{4, 1}, {4, 2}}, false)
	if len(picks) != 2 {
		t.Fatalf("picks = %d, want one per episode: %+v", len(picks), picks)
	}
	chosen := map[int64]string{}
	for _, pick := range picks {
		for _, gap := range pick.Gaps {
			chosen[gap[1]] = pick.Result.Release.Title
		}
	}
	if chosen[1] != "ep1 high score" {
		t.Fatalf("episode 1 pick = %q, want the highest score inside the profile", chosen[1])
	}
	if chosen[2] != "ep2 many seeds" {
		t.Fatalf("episode 2 pick = %q, want the most seeders at equal score", chosen[2])
	}
}

// TestGapBestPicksQueueAPackOnce: a release covering two episodes reaches the
// engine once, and a higher-scored single episode is still preferred for its
// own episode.
func TestGapBestPicksQueueAPackOnce(t *testing.T) {
	pack := gapTestRelease("pack 01-02", strings.Repeat("a", 40), 4, 1, 200, 10, false)
	pack.IsPack = true
	pack.EpisodeRange = []int64{1, 2}
	packB := pack
	packB.Episode = int64Ptr(2)
	single := gapTestRelease("ep2 single", strings.Repeat("b", 40), 4, 2, 500, 5, false)
	picks, _ := v2BestGapPicks([]gh2EpisodeResult{
		{Release: pack, Origin: episodeOriginIndexer, Season: 4, Episode: 1},
		{Release: packB, Origin: episodeOriginIndexer, Season: 4, Episode: 2},
		{Release: single, Origin: episodeOriginIndexer, Season: 4, Episode: 2},
	}, [][2]int64{{4, 1}, {4, 2}}, false)
	if len(picks) != 2 {
		t.Fatalf("picks = %d, want the single episode and the pack once: %+v", len(picks), picks)
	}
	titles := []string{picks[0].Result.Release.Title, picks[1].Result.Release.Title}
	if titles[0] != "ep2 single" || titles[1] != "pack 01-02" {
		t.Fatalf("pick order = %v, want the highest score first", titles)
	}
	if got := picks[1].Gaps; len(got) != 1 || got[0] != [2]int64{4, 1} {
		t.Fatalf("pack episodes = %v, want only the one it still fills after the single", got)
	}
}

// TestGapBestPicksFillTheGapsAPackCovers is the case the bulk action was
// reported for: the search asks each missing episode on its own, so a season
// pack comes back for S02E01 only, while E02, E06, E08 and E10 have no result
// of their own (the last-resort packs answer only the episode that found them).
// The pack is queued once and fills every gap it covers, and the log names them
// all instead of the four the search happened to answer.
func TestGapBestPicksFillTheGapsAPackCovers(t *testing.T) {
	pack := gapTestRelease("pack S02E01-10", strings.Repeat("1", 40), 2, 1, 1150, 5, false)
	pack.IsPack = true
	pack.EpisodeRange = []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	lastResort := func(title, hash string, first, last int64) models.Release {
		release := gapTestRelease(title, hash, 2, first, 300, 0, true)
		release.IsPack = true
		release.EpisodeRange = []int64{first, last}
		return release
	}
	results := []gh2EpisodeResult{
		{Release: pack, Origin: episodeOriginIndexer, Season: 2, Episode: 1},
		{Release: lastResort("S02E05-06", "a", 5, 6), Origin: episodeOriginIndexer, Season: 2, Episode: 5},
		{Release: lastResort("S02E07-08", "b", 7, 8), Origin: episodeOriginIndexer, Season: 2, Episode: 7},
		{Release: lastResort("S02E09-10", "c", 9, 10), Origin: episodeOriginIndexer, Season: 2, Episode: 9},
		{Release: gapTestRelease("S03E06 1080p", strings.Repeat("9", 40), 3, 6, 1200, 3, false), Origin: episodeOriginIndexer, Season: 3, Episode: 6},
	}
	gaps := [][2]int64{{2, 1}, {2, 2}, {2, 5}, {2, 6}, {2, 7}, {2, 8}, {2, 9}, {2, 10}, {3, 6}}
	picks, _ := v2BestGapPicks(results, gaps, false)
	if len(picks) != 2 {
		t.Fatalf("picks = %d, want the pack and the episode of season 3: %+v", len(picks), picks)
	}
	if got := v2GapAddedEpisodesText(picks); got != "S02E01–S02E02, S02E05–S02E10, S03E06" {
		t.Fatalf("episodes = %q, want every gap the pack fills", got)
	}
}

// TestGapAddedEpisodesTextNamesEveryEpisode: the log after the bulk action says
// which episodes were queued, season by season and with consecutive ones in one
// range.
func TestGapAddedEpisodesTextNamesEveryEpisode(t *testing.T) {
	got := v2GapAddedEpisodesText([]v2GapPick{
		{Gaps: [][2]int64{{2, 4}}},
		{Gaps: [][2]int64{{1, 1}, {1, 2}, {1, 3}}},
		{Gaps: [][2]int64{{1, 5}}},
	})
	if want := "S01E01–S01E03, S01E05, S02E04"; got != want {
		t.Fatalf("episodes = %q, want %q", got, want)
	}
}

// TestGapDownloadBestRoute: a completed search exposes the bulk button, and
// its action queues the chosen releases as a background job.
func TestGapDownloadBestRoute(t *testing.T) {
	state := newCycleState(t)
	t.Cleanup(state.jobs.Close)
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	release := gapTestRelease("Show S01E01 1080p", strings.Repeat("c", 40), 1, 1, 500, 12, false)
	search, created := state.jobs.Create("missing-search", "missing-search:show")
	if !created {
		t.Fatal("search job not created")
	}
	if err := state.jobs.Start(search.ID, func(ctx context.Context, id string) {
		state.jobs.SetResult(id, v2GapSearchResult{
			Series: "Show", Episodes: 1, Total: 1, Results: 1,
			Sources: v2SourcesView{Results: []v2SourceRow{{Title: release.Title, Episode: "S01E01", Key: "k"}}},
			picks:   []v2GapPick{{Result: gh2EpisodeResult{Release: release, Origin: episodeOriginIndexer, Season: 1, Episode: 1}, Gaps: [][2]int64{{1, 1}}}},
			Picks:   1,
		})
	}); err != nil {
		t.Fatalf("start search: %v", err)
	}
	waitJobState(t, state.jobs, search.ID, JobSucceeded)

	code, body := v2Request(t, server, http.MethodGet, "/series/gaps/search/status?job="+url.QueryEscape(search.ID), nil)
	if code != http.StatusOK || !strings.Contains(body, "Aggiungi le migliori puntate mancanti") {
		t.Fatalf("result fragment has no bulk button -> %d: %s", code, body)
	}

	captured := captureLog(t)

	response, err := http.PostForm(server.URL+"/series/gaps/download-best", url.Values{"job": {search.ID}})
	if err != nil {
		t.Fatalf("post bulk action: %v", err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(answer), "1 download") {
		t.Fatalf("bulk action -> %d: %s", response.StatusCode, answer)
	}
	bulk := state.jobs.List("missing-download", "")
	if len(bulk) != 1 {
		t.Fatalf("bulk jobs = %d, want 1", len(bulk))
	}
	waitJobState(t, state.jobs, bulk[0].ID, JobSucceeded)
	meta, err := state.db.TorrentMeta(strings.Repeat("c", 40))
	if err != nil || meta == nil {
		t.Fatalf("chosen release not queued: %v %+v", err, meta)
	}
	if out := captured.String(); !strings.Contains(out, "to the downloads: S01E01") {
		t.Fatalf("the log does not name the episode it queued:\n%s", out)
	}
}

// TestGapBestPicksSkipCopiesNobodyShares: a copy the indexer reports with no
// seeders and no peers is never queued, a leechers-only copy loses to one that
// is seeded even at a higher score, and a better version is never taken from a
// swarm without seeders. An unknown count (-1) is not held against a release.
func TestGapBestPicksSkipCopiesNobodyShares(t *testing.T) {
	dead := gapTestRelease("ep1 dead 1080p", strings.Repeat("1", 40), 1, 1, 900, 0, false)
	seeded := gapTestRelease("ep1 seeded 720p", strings.Repeat("2", 40), 1, 1, 400, 7, false)
	leechers := gapTestRelease("ep2 leechers 1080p", strings.Repeat("3", 40), 1, 2, 900, 0, false)
	leechers.Peers = 2
	unknown := gapTestRelease("ep2 unknown 720p", strings.Repeat("4", 40), 1, 2, 400, -1, false)
	lonely := gapTestRelease("ep3 dead only", strings.Repeat("5", 40), 1, 3, 900, 0, false)
	onlyLeechers := gapTestRelease("ep4 leechers only", strings.Repeat("6", 40), 1, 4, 900, 0, false)
	onlyLeechers.Peers = 1
	results := []gh2EpisodeResult{
		{Release: dead, Origin: episodeOriginIndexer, Season: 1, Episode: 1},
		{Release: seeded, Origin: episodeOriginIndexer, Season: 1, Episode: 1},
		{Release: leechers, Origin: episodeOriginIndexer, Season: 1, Episode: 2},
		{Release: unknown, Origin: episodeOriginIndexer, Season: 1, Episode: 2},
		{Release: lonely, Origin: episodeOriginIndexer, Season: 1, Episode: 3},
		{Release: onlyLeechers, Origin: episodeOriginIndexer, Season: 1, Episode: 4},
	}
	gaps := [][2]int64{{1, 1}, {1, 2}, {1, 3}, {1, 4}}
	chosen := func(picks []v2GapPick) map[int64]string {
		out := map[int64]string{}
		for _, pick := range picks {
			for _, gap := range pick.Gaps {
				out[gap[1]] = pick.Result.Release.Title
			}
		}
		return out
	}

	picks, unshared := v2BestGapPicks(results, gaps, false)
	got := chosen(picks)
	if got[1] != "ep1 seeded 720p" || got[2] != "ep2 unknown 720p" || got[3] != "" || got[4] != "ep4 leechers only" {
		t.Fatalf("missing-episode picks = %v", got)
	}
	if unshared != 2 {
		t.Fatalf("unshared = %d, want the two empty swarms", unshared)
	}

	picks, unshared = v2BestGapPicks(results, gaps, true)
	got = chosen(picks)
	if got[1] != "ep1 seeded 720p" || got[2] != "ep2 unknown 720p" || got[3] != "" || got[4] != "" {
		t.Fatalf("better-version picks = %v", got)
	}
	if unshared != 4 {
		t.Fatalf("unshared = %d, want every copy without seeders", unshared)
	}
}

// TestGapBestPicksNeverTakeAnOutsideProfileCopy: a copy whose name declares no
// language is outside the profile, and the bulk action leaves it to the
// operator: it is listed among the extras and downloaded one by one, even when
// the episode has nothing else. The last resort in the requested language is
// still queued.
func TestGapBestPicksNeverTakeAnOutsideProfileCopy(t *testing.T) {
	outside := gapTestRelease("ep1 outside", strings.Repeat("7", 40), 4, 1, 900, 100, false)
	outside.OutsideProfile = true
	lastResort := gapTestRelease("ep1 last resort", strings.Repeat("8", 40), 4, 1, 100, 5, true)
	inProfile := gapTestRelease("ep1 in profile", strings.Repeat("9", 40), 4, 1, 100, 5, false)

	for _, test := range []struct {
		name    string
		results []gh2EpisodeResult
		want    string
	}{
		{"outside loses to the last resort", []gh2EpisodeResult{
			{Release: outside, Origin: episodeOriginED2K, Season: 4, Episode: 1},
			{Release: lastResort, Origin: episodeOriginED2K, Season: 4, Episode: 1},
		}, "ep1 last resort"},
		{"outside loses to the profile", []gh2EpisodeResult{
			{Release: outside, Origin: episodeOriginED2K, Season: 4, Episode: 1},
			{Release: inProfile, Origin: episodeOriginED2K, Season: 4, Episode: 1},
		}, "ep1 in profile"},
		{"outside is never queued even when it is the only copy", []gh2EpisodeResult{
			{Release: outside, Origin: episodeOriginED2K, Season: 4, Episode: 1},
		}, ""},
	} {
		picks, _ := v2BestGapPicks(test.results, [][2]int64{{4, 1}}, false)
		if test.want == "" {
			if len(picks) != 0 {
				t.Fatalf("%s: picks = %+v, want none", test.name, picks)
			}
			continue
		}
		if len(picks) != 1 || picks[0].Result.Release.Title != test.want {
			t.Fatalf("%s: picks = %+v, want %q", test.name, picks, test.want)
		}
	}
}

// TestSourceGroupsOneRowPerEpisode: a season query can answer with dozens of
// copies per episode. The table shows the best copy of each episode, in season
// and episode order, and keeps the others under it.
func TestSourceGroupsOneRowPerEpisode(t *testing.T) {
	row := func(title, episode string, season, number, score int64, outside bool) v2SourceRow {
		return v2SourceRow{Title: title, Episode: episode, Season: season, EpisodeNumber: number,
			Score: score, OutsideProfile: outside}
	}
	groups := v2SourceGroups([]v2SourceRow{
		row("S02E01 best", "S02E01", 2, 1, 900, false),
		row("S01E02 only", "S01E02", 1, 2, 500, true),
		row("S01E01 best", "S01E01", 1, 1, 800, true),
		row("S01E01 second", "S01E01", 1, 1, 700, true),
		row("S02E01 second", "S02E01", 2, 1, 400, true),
	})
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want one per episode: %+v", len(groups), groups)
	}
	labels := []string{groups[0].Label, groups[1].Label, groups[2].Label}
	if labels[0] != "S01E01" || labels[1] != "S01E02" || labels[2] != "S02E01" {
		t.Fatalf("order = %v, want the episodes in season order", labels)
	}
	if groups[0].Best.Title != "S01E01 best" || len(groups[0].Others) != 1 || groups[0].Outside != 1 {
		t.Fatalf("first group = %+v, want its best copy, one other, and the other counted outside the profile", groups[0])
	}
	if len(groups[1].Others) != 0 || groups[1].Outside != 0 {
		t.Fatalf("second group = %+v, want a single copy and nothing hidden", groups[1])
	}
	if got := v2SourceGroups([]v2SourceRow{{Title: "no episode", Score: 1}}); got != nil {
		t.Fatalf("rows without an episode stay in the flat table, got %+v", got)
	}
}

// TestGapCopiesRouteOpensTheOtherCopies is the answer of the «N altre copie»
// disclosure: it lists the copies of that episode only, without its best one.
func TestGapCopiesRouteOpensTheOtherCopies(t *testing.T) {
	state := newCycleState(t)
	t.Cleanup(state.jobs.Close)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	search, created := state.jobs.Create("missing-search", "missing-search:show")
	if !created {
		t.Fatal("search job not created")
	}
	rows := []v2SourceRow{
		{Title: "S02E03 best", Episode: "S02E03", Season: 2, EpisodeNumber: 3, Score: 900},
		{Title: "S02E03 other", Episode: "S02E03", Season: 2, EpisodeNumber: 3, Score: 500},
		{Title: "S02E04 best", Episode: "S02E04", Season: 2, EpisodeNumber: 4, Score: 800},
		{Title: "S02E03 extra one", Episode: "S02E03", Season: 2, EpisodeNumber: 3, Score: 300, OutsideProfile: true},
		{Title: "S02E03 extra two", Episode: "S02E03", Season: 2, EpisodeNumber: 3, Score: 200, OutsideProfile: true},
	}
	if err := state.jobs.Start(search.ID, func(ctx context.Context, id string) {
		state.jobs.SetResult(id, v2GapSearchProgress{Results: rows})
	}); err != nil {
		t.Fatalf("start search: %v", err)
	}
	waitJobState(t, state.jobs, search.ID, JobSucceeded)

	code, body := v2Request(t, server, http.MethodGet, "/series/gaps/search/copies?job="+url.QueryEscape(search.ID)+
		"&season=2&episode=3&redirect="+url.QueryEscape("/?view=series&series=Show"), nil)
	if code != http.StatusOK {
		t.Fatalf("copies -> %d: %s", code, body)
	}
	if !strings.Contains(body, "S02E03 other") || strings.Contains(body, "S02E03 best") || strings.Contains(body, "S02E04") {
		t.Fatalf("the list must carry the other copies of that episode only:\n%s", body)
	}
	if !strings.Contains(body, `class="v2-sources-alt-list"`) {
		t.Fatalf("the copies are not the expected list:\n%s", body)
	}

	code, body = v2Request(t, server, http.MethodGet, "/series/gaps/search/copies?job="+url.QueryEscape(search.ID)+
		"&season=2&episode=3&outside=1", nil)
	if code != http.StatusOK || !strings.Contains(body, "S02E03 extra two") ||
		strings.Contains(body, "S02E03 extra one") || strings.Contains(body, "S02E03 best") ||
		strings.Contains(body, "S02E03 other") {
		t.Fatalf("the extras list must carry the hidden extras only -> %d: %s", code, body)
	}

	code, body = v2Request(t, server, http.MethodGet, "/series/gaps/search/copies?job=missing&season=2&episode=3", nil)
	if code != http.StatusOK || !strings.Contains(body, "Copie non più disponibili") {
		t.Fatalf("an expired search must say so -> %d: %s", code, body)
	}
}

// TestGapSearchFinalTableAsksForTheOtherCopies: once the job is done the table
// still groups by episode, and the other copies are read from the stored job
// only when the operator opens them.
func TestGapSearchFinalTableAsksForTheOtherCopies(t *testing.T) {
	state := newCycleState(t)
	t.Cleanup(state.jobs.Close)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	search, created := state.jobs.Create("missing-search", "missing-search:show-final")
	if !created {
		t.Fatal("search job not created")
	}
	rows := []v2SourceRow{
		{Title: "S01E01 best", Episode: "S01E01", Season: 1, EpisodeNumber: 1, Score: 900},
		{Title: "S01E01 other", Episode: "S01E01", Season: 1, EpisodeNumber: 1, Score: 500, OutsideProfile: true},
	}
	if err := state.jobs.Start(search.ID, func(ctx context.Context, id string) {
		state.jobs.SetResult(id, v2GapSearchResult{
			Series: "Show", Results: len(rows), Episodes: 1,
			Sources: v2SourcesView{ShowEpisode: true, Results: rows, Groups: v2SourceGroups(rows)},
		})
	}); err != nil {
		t.Fatalf("start search: %v", err)
	}
	waitJobState(t, state.jobs, search.ID, JobSucceeded)

	code, body := v2Request(t, server, http.MethodGet, "/series/gaps/search/status?job="+url.QueryEscape(search.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("status -> %d: %s", code, body)
	}
	for _, want := range []string{
		"S01E01 best",
		`class="v2-sources-details"`,
		"/series/gaps/search/copies?",
		"season=1&amp;episode=1",
		"1 altra copia",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "S01E01 other") {
		t.Fatalf("the other copy must not be in the page:\n%s", body)
	}
}

// TestGapDownloadBestLogCountsEpisodesFilled: a pack is one download for
// several episodes, and the log says how many episodes were filled instead of
// counting the release once.
func TestGapDownloadBestLogCountsEpisodesFilled(t *testing.T) {
	state := newCycleState(t)
	t.Cleanup(state.jobs.Close)
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	release := gapTestRelease("Show S01E01-E02 1080p", strings.Repeat("d", 40), 1, 1, 500, 12, false)
	release.IsPack = true
	release.EpisodeRange = []int64{1, 2}
	search, created := state.jobs.Create("missing-search", "missing-search:show-pack")
	if !created {
		t.Fatal("search job not created")
	}
	if err := state.jobs.Start(search.ID, func(ctx context.Context, id string) {
		state.jobs.SetResult(id, v2GapSearchResult{
			Series: "Show", Episodes: 2, Total: 2, Results: 1,
			Sources: v2SourcesView{Results: []v2SourceRow{{Title: release.Title, Episode: "S01E01", Key: "k"}}},
			picks:   []v2GapPick{{Result: gh2EpisodeResult{Release: release, Origin: episodeOriginIndexer, Season: 1, Episode: 1}, Gaps: [][2]int64{{1, 1}, {1, 2}}}},
			Picks:   1,
		})
	}); err != nil {
		t.Fatalf("start search: %v", err)
	}
	waitJobState(t, state.jobs, search.ID, JobSucceeded)

	captured := captureLog(t)
	response, err := http.PostForm(server.URL+"/series/gaps/download-best", url.Values{"job": {search.ID}})
	if err != nil {
		t.Fatalf("post bulk action: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	bulk := state.jobs.List("missing-download", "")
	if len(bulk) != 1 {
		t.Fatalf("bulk jobs = %d, want 1", len(bulk))
	}
	waitJobState(t, state.jobs, bulk[0].ID, JobSucceeded)
	if out := captured.String(); !strings.Contains(out, "2 best missing episodes") {
		t.Fatalf("the log does not count the episodes filled:\n%s", out)
	}
	if out := captured.String(); !strings.Contains(out, "S01E01–S01E02") {
		t.Fatalf("the log does not name both episodes:\n%s", out)
	}
}

// TestGapSearchSplitsTheSlowTab: the fast job finishes with the copies the
// profile can confirm (or take as a last resort) and the bulk action, and links
// the separate slow job that carries the outside-profile copies and the eD2k
// search. The fast panel never waits for the slow job and never mixes its rows
// into the results.
func TestGapSearchSplitsTheSlowTab(t *testing.T) {
	state := newCycleState(t)
	t.Cleanup(state.jobs.Close)
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatalf("complete setup: %v", err)
	}
	cfg := *state.cfg
	cfg.Series = []SeriesConfig{{Name: "Test Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+"}}
	cfg.Settings["ed2k_fallback"] = "false"
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}

	if _, err := state.db.db.Exec("INSERT INTO series (name, seasons, quality, language, enabled) VALUES ('Test Show','1+','720p-1080p','ita',1)"); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series_metadata (series_name, season, episode_count, updated_at) VALUES ('Test Show',1,2,'2020-01-01')"); err != nil {
		t.Fatalf("insert metadata: %v", err)
	}
	rows := []struct {
		title string
		hash  string
	}{
		{"Test Show S01E01 720p WEB x264-GRP", strings.Repeat("a", 40)},
		{"Test Show S01E02 720p iTALiAN x264", strings.Repeat("b", 40)},
	}
	for _, row := range rows {
		if _, err := state.db.db.Exec(`INSERT INTO series_feed_seen
			(title,name,season,episode,resolution,codec,audio,quality_score,magnet,source,found_at)
			VALUES (?, 'Test Show',1,1,'720p','x264','ac3',10,?,'test','2020-01-01')`,
			row.title, "magnet:?xt=urn:btih:"+row.hash); err != nil {
			t.Fatalf("insert feed row: %v", err)
		}
	}
	// The second row is episode 2 with the same metadata.
	if _, err := state.db.db.Exec("UPDATE series_feed_seen SET episode=2, title=? WHERE magnet=?",
		rows[1].title, "magnet:?xt=urn:btih:"+rows[1].hash); err != nil {
		t.Fatalf("update episode: %v", err)
	}

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	resp, err := http.PostForm(server.URL+"/series/gaps/search", url.Values{"series": {"Test Show"}, "slot": {"0"}})
	if err != nil {
		t.Fatalf("post search: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search answered %s", resp.Status)
	}
	fastJobs := state.jobs.List("missing-search", "")
	if len(fastJobs) != 1 {
		t.Fatalf("fast jobs = %d, want one", len(fastJobs))
	}
	waitJobState(t, state.jobs, fastJobs[0].ID, JobSucceeded)
	fastJob, _ := state.jobs.Get(fastJobs[0].ID)
	fast, ok := fastJob.Result.(v2GapSearchResult)
	if !ok {
		t.Fatalf("fast result type = %T", fastJob.Result)
	}
	if fast.SlowJobID == "" {
		t.Fatal("the fast search did not link the slow job")
	}
	if len(fast.Sources.Results) != 1 || fast.Sources.Results[0].Episode != "S01E02" {
		t.Fatalf("fast results = %+v, want the in-profile S01E02 only", fast.Sources.Results)
	}
	if fast.ExtrasCount != 0 || fast.Picks != 1 {
		t.Fatalf("fast extras=%d picks=%d, want 0 and 1", fast.ExtrasCount, fast.Picks)
	}

	waitJobState(t, state.jobs, fast.SlowJobID, JobSucceeded)
	slowJob, _ := state.jobs.Get(fast.SlowJobID)
	slow, ok := slowJob.Result.(v2GapSearchResult)
	if !ok {
		t.Fatalf("slow result type = %T", slowJob.Result)
	}
	if len(slow.Sources.Results) != 0 || slow.Results != 0 {
		t.Fatalf("slow results = %+v, want none out of the profile", slow.Sources.Results)
	}
	if slow.ExtrasCount != 1 || len(slow.Sources.Extras) != 1 || slow.Picks != 0 {
		t.Fatalf("slow extras=%d groups=%d picks=%d, want the S01E01 outside copy and no bulk pick",
			slow.ExtrasCount, len(slow.Sources.Extras), slow.Picks)
	}
	if !strings.Contains(slow.Sources.Extras[0].Best.Title, "S01E01") {
		t.Fatalf("slow extras = %+v, want S01E01", slow.Sources.Extras)
	}

	// The slow status endpoint renders its own tab, with the outside copy and
	// without a bulk action.
	code, body := v2Request(t, server, http.MethodGet,
		"/series/gaps/search/status?job="+url.QueryEscape(fast.SlowJobID)+"&slot=0&slow=1&initial=1", nil)
	if code != http.StatusOK || !strings.Contains(body, "Test Show S01E01 720p WEB x264-GRP") ||
		!strings.Contains(body, "Extra fuori profilo") {
		t.Fatalf("slow status -> %d: %s", code, body)
	}
	if strings.Contains(body, "Aggiungi le migliori puntate mancanti") {
		t.Fatalf("the slow tab must not offer the bulk action for an outside copy:\n%s", body)
	}

	// The fast final fragment links the slow tab and does not contain its rows.
	code, body = v2Request(t, server, http.MethodGet,
		"/series/gaps/search/status?job="+url.QueryEscape(fastJobs[0].ID)+"&slot=0", nil)
	if code != http.StatusOK || !strings.Contains(body, fast.SlowJobID) ||
		!strings.Contains(body, "Ricerca eD2k e copie fuori profilo") {
		t.Fatalf("fast status -> %d: %s", code, body)
	}
	if strings.Contains(body, "Test Show S01E01 720p WEB x264-GRP") {
		t.Fatalf("the outside copy must not be in the fast panel:\n%s", body)
	}
}

// TestSlowSourcesClassifyLastResortAndOutside: the slow plane reads the eD2k
// candidates with the same rules as the search: a copy in the requested
// language is a last resort (eligible for the bulk action), a copy whose name
// declares no language stays outside the profile and is downloaded one by one.
func TestSlowSourcesClassifyLastResortAndOutside(t *testing.T) {
	cfg := DefaultConfig()
	series := &SeriesConfig{Name: "Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+"}
	seasonOne, episodeOne := int64(1), int64(1)
	ita := models.Release{
		Title:    "Show.S01E01.ITA.WEBRip.x264-GRP.mkv",
		Kind:     "series",
		Ed2kLink: "ed2k://|file|Show.S01E01.ITA.WEBRip.x264-GRP.mkv|1000000|0123456789ABCDEF0123456789ABCDEF|/",
		Quality:  models.Quality{Resolution: "unknown", Language: "ita", Languages: []string{"ita"}},
		Season:   &seasonOne,
		Episode:  &episodeOne,
		Seeders:  10,
		Peers:    12,
	}
	outside := models.Release{
		Title:    "Show.S01E01.WEB.x264-OTHER.mkv",
		Kind:     "series",
		Ed2kLink: "ed2k://|file|Show.S01E01.WEB.x264-OTHER.mkv|1000000|FEDCBA9876543210FEDCBA9876543210|/",
		Quality:  models.Quality{Resolution: "unknown", Language: "unknown"},
		Season:   &seasonOne,
		Episode:  &episodeOne,
	}
	listed := slowDisplayedSources([]episodeSource{
		{Release: ita, Origin: episodeOriginED2K},
		{Release: outside, Origin: episodeOriginED2K},
	}, &cfg, series)
	if len(listed) != 2 {
		t.Fatalf("listed = %+v, want both copies", listed)
	}
	byTitle := map[string]episodeSource{}
	for _, result := range listed {
		byTitle[result.Release.Title] = result
	}
	if !byTitle[ita.Title].Release.LastResort || byTitle[ita.Title].Release.OutsideProfile {
		t.Fatalf("the Italian copy = %+v, want the last resort", byTitle[ita.Title].Release)
	}
	if !byTitle[outside.Title].Release.OutsideProfile || byTitle[outside.Title].Release.LastResort {
		t.Fatalf("the undeclared copy = %+v, want outside the profile", byTitle[outside.Title].Release)
	}
	rows := []gh2EpisodeResult{}
	for _, result := range listed {
		rows = append(rows, gh2EpisodeResult{Release: result.Release, Origin: result.Origin, Season: 1, Episode: 1})
	}
	picks, _ := v2BestGapPicks(rows, [][2]int64{{1, 1}}, false)
	if len(picks) != 1 || picks[0].Result.Release.Title != ita.Title {
		t.Fatalf("picks = %+v, want only the last resort in the requested language", picks)
	}
}

// TestSlowSearchGateKeepsOnlyTheFinalGaps: a slow job started while the fast
// search is still running keeps its rows private; when the fast search releases
// the gate it drops the gaps the indexers filled and adds the outside-profile
// rows the fast phase collected.
func TestSlowSearchGateKeepsOnlyTheFinalGaps(t *testing.T) {
	state := newCycleState(t)
	cfg := *state.cfg
	cfg.Settings["ed2k_fallback"] = "false"
	series := &SeriesConfig{Name: "Test Show", Quality: "720p-1080p", Language: "ita", Seasons: "1+"}
	gate := newGapSlowGate()
	extra := gapTestRelease("Test Show S01E02 720p WEB x264-GRP", strings.Repeat("c", 40), 1, 2, 500, 10, false)
	extra.OutsideProfile = true
	go func() {
		time.Sleep(20 * time.Millisecond)
		gate.release([][2]int64{{1, 2}}, []gh2EpisodeResult{{
			Release: extra, Origin: episodeOriginFeed, Season: 1, Episode: 2,
		}})
	}()
	outcome := searchSeriesSlowEpisodesGated(context.Background(), state, &cfg, series, 0,
		[][2]int64{{1, 1}, {1, 2}}, nil, gate, nil)
	if len(outcome.Gaps) != 1 || outcome.Gaps[0] != [2]int64{1, 2} || outcome.TotalMissing != 1 {
		t.Fatalf("gaps = %v total = %d, want only S01E02", outcome.Gaps, outcome.TotalMissing)
	}
	if len(outcome.Results) != 1 || outcome.Results[0].Episode != 2 ||
		!outcome.Results[0].Release.OutsideProfile || outcome.Results[0].Release.Title != extra.Title {
		t.Fatalf("results = %+v, want the outside-profile copy of S01E02 only", outcome.Results)
	}
}
