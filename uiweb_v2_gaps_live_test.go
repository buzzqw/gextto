package gextto

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestMissingSearchPublishesLocalResultsWhileTheSourcesAnswer pins the live
// panel: the archive and the feed rows are published before the indexers have
// answered, with the plan still listing the episodes to query.
func TestMissingSearchPublishesLocalResultsWhileTheSourcesAnswer(t *testing.T) {
	resetLaneState()
	state := newCycleState(t)
	cfg := *state.cfg

	series := &SeriesConfig{Name: "Test Show", Quality: "480p-1080p", Language: "ita", Seasons: "1+"}
	if _, err := state.db.db.Exec("INSERT INTO series (name, seasons, quality, language, enabled) VALUES (?,?,?,?,1)",
		series.Name, series.Seasons, series.Quality, series.Language); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series_metadata (series_name, season, episode_count, updated_at) VALUES (?,1,2,'2020-01-01')", series.Name); err != nil {
		t.Fatalf("insert metadata: %v", err)
	}
	if _, err := state.db.db.Exec(`INSERT INTO series_feed_seen
		(title,name,season,episode,resolution,codec,audio,quality_score,magnet,source,found_at)
		VALUES ('Test Show S01E01 720p iTALiAN x264',?,1,1,'720p','x264','ac3',10,?,'feed','2020-01-01')`,
		series.Name, "magnet:?xt=urn:btih:"+strings.Repeat("a", 40)); err != nil {
		t.Fatalf("insert feed row: %v", err)
	}

	fake := &fakeProwlarr{slow: 400 * time.Millisecond}
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	cfg.Indexers = []IndexerConfig{{Name: "prowlarr", URL: server.URL, APIKey: "k", Enabled: true, Manager: ManagerProwlarr}}

	updates := make(chan missingSearchUpdate, 256)
	done := make(chan missingSearchOutcome, 1)
	go func() {
		done <- searchMissingEpisodes(context.Background(), state, &cfg, series, func(update missingSearchUpdate) {
			updates <- update
		})
	}()

	// The feed row is already known: it must be published while the episode
	// steps are still pending, not only with the final answer.
	var early missingSearchUpdate
	deadline := time.After(5 * time.Second)
	for early.Revision == 0 {
		select {
		case update := <-updates:
			if len(update.Results) == 0 {
				continue
			}
			pending := 0
			for _, unit := range update.Units {
				if unit.Kind == "episode" && unit.State == "pending" {
					pending++
				}
			}
			if pending == 0 {
				continue
			}
			early = update
		case <-deadline:
			t.Fatal("the search published no local result while the episode steps were still pending")
		}
	}
	if !strings.Contains(early.Results[0].Release.Title, "720p") || early.Results[0].Origin != episodeOriginFeed {
		t.Fatalf("early results = %+v, want the feed copy of S01E01", early.Results)
	}
	localDone := false
	for _, unit := range early.Units {
		if unit.ID == "local" {
			localDone = unit.State == "done"
		}
	}
	if !localDone {
		t.Fatalf("the local step must be done in the early update: %+v", early.Units)
	}

	var outcome missingSearchOutcome
	select {
	case outcome = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the search did not finish")
	}
	if !outcome.Complete {
		t.Fatalf("search incomplete: %+v", outcome)
	}
	if len(outcome.Results) == 0 {
		t.Fatalf("result = %+v, want at least the feed copy", outcome.Results)
	}
	// The online fan-out ran for both episodes: the panel was showing the feed
	// copy while these searches were still in flight.
	if n := fake.counter(&fake.searches, "4").Load(); n == 0 {
		t.Fatal("the indexer was never searched")
	}
}

// TestGapSearchRunningPanelShowsPlanAndResults: while the job runs the panel
// lists what is being interrogated, what still has to be asked and the results
// found so far, each with its Download button, and polls with the revision it
// already shows.
func TestGapSearchRunningPanelShowsPlanAndResults(t *testing.T) {
	view := v2GapSearchResult{
		Running: true,
		JobID:   "job-1",
		Slot:    "3",
		Filter:  "",
		Sources: v2SourcesView{Redirect: "/?view=series&tab=gaps", ShowEpisode: true},
		Progress: v2GapSearchProgress{
			Done: 1, Total: 3,
		},
		LiveRev: 7,
		Units: []v2GapSearchUnit{
			{Kind: "local", State: "done", Found: 2},
			{Kind: "episode", Code: "S01E01", State: "running", Done: 3, Total: 5, Source: "prowlarr · LimeTorrents"},
		},
		Pending:      []v2GapSearchUnit{{Kind: "episode", Code: "S01E02", State: "pending"}},
		PendingCount: 1,
		Live: []v2SourceRow{{
			Title:   "Test Show S01E01 720p iTALiAN x264",
			Episode: "S01E01",
			Source:  "feed",
			Score:   90,
			Body:    `{"items":[{"title":"Test Show S01E01 720p iTALiAN x264"}]}`,
		}},
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_result", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buffer.String()
	for _, want := range []string{
		`id="v2-gap-live-3"`,
		`rev=7`,
		"Archivio e feed",
		"S01E01",
		"3/5",
		"prowlarr · LimeTorrents",
		"Da interrogare:",
		"S01E02",
		"Test Show S01E01 720p iTALiAN x264",
		"Scarica",
		`hx-post="/series/gaps/search/cancel"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

// TestGapSearchPollSendsResultsOnlyWhenTheyChange: the polling answer carries
// the results out of band only when the revision moved on, so a Download
// button reached with the keyboard is not rebuilt by every two-second refresh.
func TestGapSearchPollSendsResultsOnlyWhenTheyChange(t *testing.T) {
	view := v2GapSearchResult{
		Running: true, JobID: "job-1", Slot: "2",
		Progress:    v2GapSearchProgress{Done: 0, Total: 2},
		LiveRev:     4,
		Live:        []v2SourceRow{{Title: "Test Show S01E01 720p", Episode: "S01E01", Source: "feed"}},
		LiveChanged: false,
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_status", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(buffer.String(), "hx-swap-oob") {
		t.Fatalf("unchanged results sent again:\n%s", buffer.String())
	}
	if !strings.Contains(buffer.String(), `hx-swap="outerHTML"`) {
		t.Fatalf("the status fragment must replace itself:\n%s", buffer.String())
	}

	view.LiveChanged = true
	buffer.Reset()
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_status", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buffer.String()
	if !strings.Contains(body, `id="v2-gap-live-2"`) || !strings.Contains(body, `hx-swap-oob="innerHTML"`) {
		t.Fatalf("changed results must update the live block:\n%s", body)
	}
	if !strings.Contains(body, "Test Show S01E01 720p") {
		t.Fatalf("the live block must carry the new results:\n%s", body)
	}
}

// TestGapSearchStoppedKeepsTheResults: a cancelled search keeps what it had
// already found, without the bulk action it cannot justify.
func TestGapSearchStoppedKeepsTheResults(t *testing.T) {
	view := v2GapSearchResult{
		Stopped:  true,
		Episodes: 3,
		Total:    9,
		JobID:    "job-1",
		Slot:     "1",
		Sources: v2SourcesView{
			Redirect: "/?view=series&tab=gaps", ShowEpisode: true,
			Results: []v2SourceRow{{Title: "Test Show S01E01 720p", Episode: "S01E01", Source: "feed", Body: "{}"}},
		},
		Results: 1,
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_gap_search_result", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buffer.String()
	if !strings.Contains(body, "Ricerca interrotta:") || !strings.Contains(body, "Test Show S01E01 720p") {
		t.Fatalf("the stopped search must keep its results:\n%s", body)
	}
	if strings.Contains(body, "Aggiungi le migliori puntate mancanti") {
		t.Fatalf("the bulk action must not be offered on a partial result:\n%s", body)
	}
}
