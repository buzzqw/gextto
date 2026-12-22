package gextto

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/amule/amuletest"
	"github.com/buzzqw/gextto/internal/models"
)

func ed2kTestRelease() models.Release {
	link := "ed2k://|file|Rare%20Italian%20Movie%201974%20(1080p).avi|700000000|0123456789abcdef0123456789abcdef|/"
	release := ParseEd2kRelease("Rare Italian Movie 1974 (1080p).avi", link, "ed2k:kad", 700000000, 9, time.Now().UTC())
	if release == nil {
		panic("ParseEd2kRelease returned nil")
	}
	return *release
}

func TestParseEd2kRelease(t *testing.T) {
	release := ed2kTestRelease()
	if release.Network != "ed2k" {
		t.Fatalf("network = %q", release.Network)
	}
	if release.Magnet != "" {
		t.Fatalf("magnet must be empty, got %q", release.Magnet)
	}
	if !strings.HasPrefix(release.Ed2kLink, "ed2k://|file|") {
		t.Fatalf("link = %q", release.Ed2kLink)
	}
	if release.SizeBytes != 700000000 || release.Sources != 9 {
		t.Fatalf("size/sources = %d/%d", release.SizeBytes, release.Sources)
	}
	if release.Quality.Resolution != "1080p" {
		t.Fatalf("resolution = %q", release.Quality.Resolution)
	}
	if release.Seeders != -1 {
		t.Fatalf("eD2k sources must not be mapped to Seeders: %d", release.Seeders)
	}
}

func TestReleaseDedupKeyForEd2k(t *testing.T) {
	release := ed2kTestRelease()
	key, ok := releaseDedupKey(&release)
	if !ok || key != "ed2k:0123456789abcdef0123456789abcdef" {
		t.Fatalf("dedup key = %q, %v", key, ok)
	}
}

// ed2kTestCore starts a fake aMule core and returns a configuration that
// points at it, with the integration switched on.
func ed2kTestCore(t *testing.T, extra map[string]string) (*amuletest.Core, *Config) {
	t.Helper()
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	host, port, _ := net.SplitHostPort(core.Address())
	cfgValue := DefaultConfig()
	cfg := &cfgValue
	cfg.Settings = map[string]string{
		"ed2k_enabled": "true", "amule_host": host, "amule_port": port, "amule_password": "secret",
		"ed2k_search_timeout_secs": "5",
	}
	for key, value := range extra {
		cfg.Settings[key] = value
	}
	ed2kInvalidateHealth()
	ed2kForgetQueue()
	previousStable := ed2kFileStableFor
	ed2kFileStableFor = 0
	ed2kReadyMu.Lock()
	ed2kReadySince = map[string]ed2kReadyState{}
	ed2kReadyMu.Unlock()
	t.Cleanup(func() {
		ed2kFileStableFor = previousStable
		ed2kReadyMu.Lock()
		ed2kReadySince = map[string]ed2kReadyState{}
		ed2kReadyMu.Unlock()
	})
	// The fake core answers at once: poll it fast instead of waiting the
	// seconds a real network search needs.
	minWait, maxWait, poll, retry := ed2kMinSearchWait, ed2kMaxSearchWait, ed2kSearchPoll, ed2kSearchRetry
	ed2kMinSearchWait, ed2kMaxSearchWait = 100*time.Millisecond, 300*time.Millisecond
	ed2kSearchPoll, ed2kSearchRetry = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		ed2kMinSearchWait, ed2kMaxSearchWait, ed2kSearchPoll, ed2kSearchRetry = minWait, maxWait, poll, retry
	})
	return core, cfg
}

func TestSearchED2KThroughAmule(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults([]amuletest.Result{{
		Hash: "dddddddddddddddddddddddddddddddd", Name: "The Matrix 1999 1080p.mkv", Size: 7000000000, Sources: 12,
	}}, "")
	releases := SearchED2K(context.Background(), cfg, "The Matrix 1999")
	if len(releases) != 1 {
		t.Fatalf("got %d releases", len(releases))
	}
	want := "ed2k://|file|The%20Matrix%201999%201080p.mkv|7000000000|dddddddddddddddddddddddddddddddd|/"
	if releases[0].Network != "ed2k" || releases[0].Ed2kLink != want || releases[0].Sources != 12 {
		t.Fatalf("release = %+v", releases[0])
	}
	if releases[0].Quality.Resolution != "1080p" {
		t.Fatalf("quality = %+v", releases[0].Quality)
	}
	if got := core.Searches(); len(got) != 1 || got[0] != "The Matrix 1999" {
		t.Fatalf("searches = %v", got)
	}
}

func TestNormalizeEd2kQuery(t *testing.T) {
	cases := map[string]string{
		"Amélie (2001)":         "Amelie 2001",
		"L’uomo che sussurrava": "L'uomo che sussurrava",
		"Città  (film)":         "Citta film",
		"e\u0301lite":           "elite",
		"Ajándék [Live]":        "Ajandek [Live]",
	}
	for input, want := range cases {
		if got := normalizeEd2kQuery(input); got != want {
			t.Errorf("normalizeEd2kQuery(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSearchED2KSendsTheNormalizedQuery(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults(nil, "")
	_ = SearchED2K(context.Background(), cfg, "Amélie (2001)")
	searches := core.Searches()
	if len(searches) != 1 || searches[0] != "Amelie 2001" {
		t.Fatalf("searches = %v, want the normalized query", searches)
	}
}

func TestEd2kEpisodeQueryStrings(t *testing.T) {
	forms := ed2kEpisodeQueryStrings("Show", 1, 5)
	want := []string{"Show S01E05", "Show 1x05", "Show 1x5", "Show 01x05"}
	if len(forms) != len(want) {
		t.Fatalf("forms = %v, want %v", forms, want)
	}
	for index := range want {
		if forms[index] != want[index] {
			t.Fatalf("forms = %v, want %v", forms, want)
		}
	}
}

func TestEd2kSeriesFallsBackToEpisodeForms(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults(nil, "")
	series := &SeriesConfig{Name: "Show"}
	engine := &Engine{}
	if got := engine.SearchSeriesED2K(context.Background(), cfg, series, 1, 5, true); len(got) != 0 {
		t.Fatalf("no-results search returned %+v", got)
	}
	searches := core.Searches()
	want := []string{"Show S01E05", "Show 1x05", "Show 1x5", "Show 01x05"}
	if len(searches) != len(want) {
		t.Fatalf("searches = %v, want %v", searches, want)
	}
	for index := range want {
		if searches[index] != want[index] {
			t.Fatalf("searches = %v, want %v", searches, want)
		}
	}
}

func TestEd2kFileReadyWaitsForSizeAndStability(t *testing.T) {
	previous := ed2kFileStableFor
	ed2kFileStableFor = 20 * time.Millisecond
	ed2kReadyMu.Lock()
	ed2kReadySince = map[string]ed2kReadyState{}
	ed2kReadyMu.Unlock()
	defer func() {
		ed2kFileStableFor = previous
		ed2kReadyMu.Lock()
		ed2kReadySince = map[string]ed2kReadyState{}
		ed2kReadyMu.Unlock()
	}()

	path := filepath.Join(t.TempDir(), "file.mkv")
	if err := os.WriteFile(path, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ed2kFileReady("hash", path, 10) {
		t.Fatal("a partial file must not be ready")
	}
	if err := os.WriteFile(path, make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	if ed2kFileReady("hash", path, 10) {
		t.Fatal("the first full-size sighting must not be ready yet")
	}
	time.Sleep(30 * time.Millisecond)
	if !ed2kFileReady("hash", path, 10) {
		t.Fatal("a stable full-size file must be ready")
	}
}

func TestSearchED2KRefusedByCore(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults(nil, "Kad search can't be done if Kad is not running")
	if got := SearchED2K(context.Background(), cfg, "anything"); len(got) != 0 {
		t.Fatalf("a refused search returned %d releases", len(got))
	}
}

func TestSearchED2KDisabledByDefault(t *testing.T) {
	cfgValue := DefaultConfig()
	cfg := &cfgValue
	cfg.Settings = map[string]string{}
	if got := SearchED2K(context.Background(), cfg, "anything"); len(got) != 0 {
		t.Fatalf("disabled provider returned %d releases", len(got))
	}
	if got := SearchED2KManual(context.Background(), cfg, "anything"); len(got) != 0 {
		t.Fatalf("a manual search with aMule off returned %d releases", len(got))
	}
}

func TestEd2kFallbackRequiresReachableAmule(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_fallback": "true"})
	if search, download := ed2kAvailability(cfg); !search || !download {
		t.Fatalf("availability = %v/%v", search, download)
	}
	if !ed2kFallbackEligible(cfg) {
		t.Fatal("fallback should be eligible")
	}
	cfg.Settings["ed2k_fallback"] = "false"
	if ed2kFallbackEligible(cfg) {
		t.Fatal("fallback must be off when the switch is off")
	}
	cfg.Settings["ed2k_fallback"] = "true"
	_ = core.Close()
	ed2kInvalidateHealth()
	if ed2kFallbackEligible(cfg) {
		t.Fatal("fallback must be off while aMule is unreachable")
	}
}

func TestEd2kWrongPasswordIsReported(t *testing.T) {
	_, cfg := ed2kTestCore(t, map[string]string{"amule_password": "wrong"})
	status := Ed2kRuntimeStatus(cfg)
	if status["reachable"] != false || !strings.Contains(status["last_error"].(string), "authentication") {
		t.Fatalf("status = %+v", status)
	}
}

// TestSearchSeriesED2KFiltersAutomaticCandidates tests the per-episode
// automatic fallback: the same acceptance now shared with the season query.
func TestSearchSeriesED2KFiltersAutomaticCandidates(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_min_sources": "3"})
	core.SetResults([]amuletest.Result{
		{Hash: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Name: "Rare Show S02E03 1080p.mkv", Size: 5000000000, Sources: 1},
		{Hash: "ffffffffffffffffffffffffffffffff", Name: "Rare Show S02E03 720p.mkv", Size: 900000000, Sources: 8},
		{Hash: "11111111111111111111111111111111", Name: "Rare Show S02E04 1080p.mkv", Size: 5000000000, Sources: 9},
		{Hash: "44444444444444444444444444444444", Name: "Rare Show S02E03 720p.rar", Size: 900000000, Sources: 20},
	}, "")
	series := &SeriesConfig{Name: "Rare Show"}
	engine := &Engine{}
	got := engine.SearchSeriesED2K(context.Background(), cfg, series, 2, 3, false)
	if len(got) != 1 {
		t.Fatalf("accepted %d candidates, want 1: %+v", len(got), got)
	}
	if got[0].Sources != 8 || got[0].Quality.Resolution != "720p" {
		t.Fatalf("candidate = %+v", got[0])
	}
	if *got[0].Series != "Rare Show" {
		t.Fatalf("series = %q", *got[0].Series)
	}
	// The automatic fallback asks Kad and the eD2k servers.
	if searches := core.Searches(); len(searches) != 2 {
		t.Fatalf("automatic searches = %v, want one per network", searches)
	}
}

// TestEd2kAutomaticSeasonFallbackAnswersAWholeSeasonWithOneQuery pins the fix
// for a season with many holes: one search for "Show Sxx" instead of one per
// episode, and every copy it returns is kept for its episode.
func TestEd2kAutomaticSeasonFallbackAnswersAWholeSeasonWithOneQuery(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_fallback": "true"})
	core.SetResults([]amuletest.Result{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Rare Show S02E05 1080p.mkv", Size: 5000000000, Sources: 4},
		{Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "Rare Show S02E06 720p.mkv", Size: 900000000, Sources: 5},
		{Hash: "cccccccccccccccccccccccccccccccc", Name: "Rare Show S02E07 480p.mkv", Size: 400000000, Sources: 6},
	}, "")
	series := &SeriesConfig{Name: "Rare Show"}
	engine := &Engine{}

	got := ed2kAutomaticSeasonFallback(context.Background(), engine, cfg, series, 2)
	if len(got) != 3 {
		t.Fatalf("accepted %d candidates, want the 3 episodes of the season: %+v", len(got), got)
	}
	episodes := map[int64]bool{}
	for _, release := range got {
		if release.Season == nil || release.Episode == nil || *release.Season != 2 {
			t.Fatalf("candidate outside season 2: %+v", release)
		}
		if *release.Series != "Rare Show" {
			t.Fatalf("series = %q, want the canonical name", *release.Series)
		}
		episodes[*release.Episode] = true
	}
	if !episodes[5] || !episodes[6] || !episodes[7] {
		t.Fatalf("episodes = %v, want 5, 6 and 7", episodes)
	}
	// One query for the whole season, not one per episode.
	if searches := core.Searches(); len(searches) != 1 || searches[0] != "Rare Show S02" {
		t.Fatalf("searches = %v, want a single season query", searches)
	}
}

// TestEd2kAutomaticSeasonFallbackKeepsTheAutomaticAcceptance: the season query
// is broader, but a non-video file or too few sources is still refused, as the
// per-episode fallback does. The resolution is not required: eD2k names often
// carry none, and the profile decides later.
func TestEd2kAutomaticSeasonFallbackKeepsTheAutomaticAcceptance(t *testing.T) {
	for name, result := range map[string]amuletest.Result{
		"archive file":    {Hash: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Name: "Rare Show S02E05 1080p.rar", Size: 900000000, Sources: 9},
		"too few sources": {Hash: "ffffffffffffffffffffffffffffffff", Name: "Rare Show S02E05 1080p.mkv", Size: 900000000, Sources: 1},
	} {
		t.Run(name, func(t *testing.T) {
			core, cfg := ed2kTestCore(t, map[string]string{"ed2k_min_sources": "3", "ed2k_fallback": "true"})
			core.SetResults([]amuletest.Result{result}, "")
			series := &SeriesConfig{Name: "Rare Show"}
			engine := &Engine{}
			if got := ed2kAutomaticSeasonFallback(context.Background(), engine, cfg, series, 2); len(got) != 0 {
				t.Fatalf("accepted %+v, want nothing", got)
			}
		})
	}
}

// TestEd2kAutomaticSeasonFallbackKeepsCopiesWithoutAResolution: a file named
// only "ITA DLMux x264" is exactly what a whole season has on eD2k. It must
// reach the profile decision, where it becomes a last resort, instead of being
// thrown away.
func TestEd2kAutomaticSeasonFallbackKeepsCopiesWithoutAResolution(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_fallback": "true"})
	core.SetResults([]amuletest.Result{
		{Hash: "99999999999999999999999999999999", Name: "Walker.2x05.Il.Terzo.Incomodo.ITA.DLMux.x264-WRM.mkv", Size: 350000000, Sources: 4},
	}, "")
	series := &SeriesConfig{Name: "Walker", Quality: "720p-1080p", Language: "ita"}
	engine := &Engine{}

	got := ed2kAutomaticSeasonFallback(context.Background(), engine, cfg, series, 2)
	if len(got) != 1 {
		t.Fatalf("accepted %d copies, want the one without a resolution: %+v", len(got), got)
	}
	if !cfg.SeriesLastResortAllowed(series, &got[0].Quality, got[0].Title) {
		t.Fatalf("the copy without a resolution must be a last resort: %+v", got[0])
	}
}

// TestEd2kManualSeasonFallbackSeesTheLastResortCopies: the manual search must
// show what the automatic one would refuse, or the interface would hide the only
// copy of an episode.
func TestEd2kManualSeasonFallbackSeesTheLastResortCopies(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_fallback": "true"})
	core.SetResults([]amuletest.Result{
		{Hash: "77777777777777777777777777777777", Name: "Rare Show S02E05 480p.mkv", Size: 400000000, Sources: 4},
	}, "")
	series := &SeriesConfig{Name: "Rare Show"}
	engine := &Engine{}

	automatic := ed2kAutomaticSeasonFallback(context.Background(), engine, cfg, series, 2)
	manual := ed2kManualSeasonFallback(context.Background(), engine, cfg, series, 2)
	if len(automatic) != 1 || len(manual) != 1 {
		t.Fatalf("automatic = %d manual = %d, want the 480p copy in both", len(automatic), len(manual))
	}
	if got := manual[0].Quality.Resolution; got != "480p" {
		t.Fatalf("manual resolution = %q", got)
	}
}

func TestDatabaseStoresEd2kIdentity(t *testing.T) {
	db, err := OpenDatabase(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	release := ed2kTestRelease()
	if err := db.RegisterTorrentScored(&release, 10); err != nil {
		t.Fatalf("RegisterTorrentScored: %v", err)
	}
	const hash = "0123456789abcdef0123456789abcdef"
	if got := db.TorrentNetwork(hash); got != "ed2k" {
		t.Fatalf("network = %q", got)
	}
	meta, err := db.TorrentMeta(hash)
	if err != nil || meta == nil {
		t.Fatalf("TorrentMeta: %v, %+v", err, meta)
	}
	if meta.Release.Ed2kLink == "" || meta.Release.Network != "ed2k" {
		t.Fatalf("metadata = %+v", meta.Release)
	}
}

func TestSearchSeriesED2KQueriesAliasesAndDedupes(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults([]amuletest.Result{{
		Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Murdoch Mysteries S13E12 1080p.mkv", Size: 2000000000, Sources: 4,
	}}, "")
	series := &SeriesConfig{Name: "I misteri di Murdoch", Aliases: []string{"Murdoch Mysteries"}}
	engine := &Engine{}
	got := engine.SearchSeriesED2K(context.Background(), cfg, series, 13, 12, true)
	if len(got) != 1 {
		t.Fatalf("aliases returned %d candidates, want 1 after dedup: %+v", len(got), got)
	}
	// The first title answered: the other alias is not queried, because every
	// empty eD2k search costs a whole timeout.
	if searches := core.Searches(); len(searches) != 1 || searches[0] != "I misteri di Murdoch S13E12" {
		t.Fatalf("searches = %v, want only the first title that answered", searches)
	}
}

// TestSearchSeriesED2KFallsThroughToTheAlias: when the first title finds
// nothing on eD2k, the original title is tried, and once it answers the search
// stops instead of trying further aliases.
func TestSearchSeriesED2KFallsThroughToTheAlias(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	core.SetResults(nil, "")
	core.SetResultsForQuery("Murdoch Mysteries S13E12", []amuletest.Result{{
		Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Murdoch Mysteries S13E12 1080p.mkv", Size: 2000000000, Sources: 4,
	}})
	series := &SeriesConfig{Name: "I misteri di Murdoch", Aliases: []string{"Murdoch Mysteries", "Detective Murdoch"}}
	engine := &Engine{}
	got := engine.SearchSeriesED2K(context.Background(), cfg, series, 13, 12, true)
	if len(got) != 1 {
		t.Fatalf("alias returned %d candidates, want 1: %+v", len(got), got)
	}
	searches := core.Searches()
	if len(searches) != 2 || searches[0] != "I misteri di Murdoch S13E12" || searches[1] != "Murdoch Mysteries S13E12" {
		t.Fatalf("searches = %v, want the empty title then the alias that answered", searches)
	}
}

// TestEd2kSeasonSearchUsesTheCache: a season already searched is answered from
// the database for the cache lifetime, without asking aMule again; after the
// cache expires aMule is asked once more.
func TestEd2kSeasonSearchUsesTheCache(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := NewEngine().WithDB(db)
	series := &SeriesConfig{Name: "Rare Show"}
	core.SetResults([]amuletest.Result{{
		Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Rare Show S02E05 1080p.mkv", Size: 5000000000, Sources: 4,
	}}, "")
	first := engine.SearchSeasonED2K(context.Background(), cfg, series, 2)
	if len(first) != 1 || len(core.Searches()) != 1 {
		t.Fatalf("first search = %+v, searches = %v; want one result and one query", first, core.Searches())
	}
	// Change what aMule would answer: a cache hit must not ask it and must
	// return the stored list.
	core.SetResults([]amuletest.Result{{
		Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "Rare Show S02E06 720p.mkv", Size: 900000000, Sources: 5,
	}}, "")
	second := engine.SearchSeasonED2K(context.Background(), cfg, series, 2)
	if len(second) != 1 || second[0].Title != first[0].Title {
		t.Fatalf("cached search = %+v, want the first result %+v", second, first)
	}
	if searches := core.Searches(); len(searches) != 1 {
		t.Fatalf("searches = %v, the cache hit asked aMule again", searches)
	}
	// Expire the row: the next search asks aMule and sees the new answer.
	if _, err := db.db.Exec("UPDATE ed2k_season_cache SET searched_at=datetime('now','-1 day')"); err != nil {
		t.Fatal(err)
	}
	third := engine.SearchSeasonED2K(context.Background(), cfg, series, 2)
	if len(third) != 1 || third[0].Title != secondTitleAfterRefresh() {
		t.Fatalf("refreshed search = %+v, want the new answer", third)
	}
	if searches := core.Searches(); len(searches) != 2 {
		t.Fatalf("searches after expiry = %v, want a second query", searches)
	}
}

func secondTitleAfterRefresh() string { return "Rare Show S02E06 720p.mkv" }

// TestEd2kSeasonSearchCachesAnEmptyAnswer: a season with nothing on eD2k is not
// asked again inside the cache lifetime.
func TestEd2kSeasonSearchDoesNotCacheAFailedQuery(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "cache-failure.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := NewEngine().WithDB(db)
	series := &SeriesConfig{Name: "Broken Show"}
	core.SetResults(nil, "search refused")
	if got := engine.SearchSeasonED2K(context.Background(), cfg, series, 1); len(got) != 0 {
		t.Fatalf("failed search = %+v, want nothing", got)
	}
	core.SetResults([]amuletest.Result{{
		Hash: "cccccccccccccccccccccccccccccccc", Name: "Broken Show S01E01 1080p.mkv", Size: 900000000, Sources: 4,
	}}, "")
	if got := engine.SearchSeasonED2K(context.Background(), cfg, series, 1); len(got) != 1 {
		t.Fatalf("retry after refusal = %+v, want the result", got)
	}
	if searches := core.Searches(); len(searches) != 1 {
		t.Fatalf("searches = %v, want the retry to reach aMule", searches)
	}
}

func TestEd2kSeasonSearchCachesAnEmptyAnswer(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "cache-empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := NewEngine().WithDB(db)
	series := &SeriesConfig{Name: "Empty Show"}
	core.SetResults(nil, "")
	if got := engine.SearchSeasonED2K(context.Background(), cfg, series, 3); len(got) != 0 {
		t.Fatalf("first search = %+v, want nothing", got)
	}
	if got := engine.SearchSeasonED2K(context.Background(), cfg, series, 3); len(got) != 0 {
		t.Fatalf("cached search = %+v, want nothing", got)
	}
	if searches := core.Searches(); len(searches) != 1 {
		t.Fatalf("searches = %v, an empty answer must be cached too", searches)
	}
}

func TestEd2kLinkAddAndDownloadActions(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	const link = "ed2k://|file|Rare%20Show%20S02E03.mkv|900000000|ffffffffffffffffffffffffffffffff|/"
	if err := AddEd2kLink(cfg, link); err != nil {
		t.Fatalf("add: %v", err)
	}
	if added, err := addEd2kRelease(cfg, &models.Release{Ed2kLink: link}); added || err != nil {
		t.Fatalf("a duplicate must be reported as not added: %v, %v", added, err)
	}
	rows := uiEd2kRows(Ed2kDownloads(cfg))
	if len(rows) != 1 || rows[0].Name != "Rare Show S02E03.mkv" || rows[0].Size != 900000000 {
		t.Fatalf("rows = %+v", rows)
	}
	if err := Ed2kDownloadAction(cfg, "pause", rows[0].Hash); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if rows = uiEd2kRows(Ed2kDownloads(cfg)); !rows[0].Paused {
		t.Fatalf("not paused: %+v", rows[0])
	}
	captured := captureLog(t)
	if err := Ed2kDownloadAction(cfg, "remove", rows[0].Hash); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(core.Downloads()) != 0 {
		t.Fatalf("queue after remove = %+v", core.Downloads())
	}
	out := captured.String()
	if !strings.Contains(out, "You removed «Rare Show S02E03.mkv» from the download list") ||
		!strings.Contains(out, "the partial file was deleted") {
		t.Fatalf("the removal is not logged:\n%s", out)
	}
}

// A feed that proxies the eD2k link (indexarr /dl) keeps that HTTP link as
// GrabURL: it is not the transfer, only the call that lets the indexer count
// the download. A direct ed2k:// link has no GrabURL. The note runs off the
// request path, so the test waits for it instead of reading a counter.
func TestAddEd2kReleaseNotesTheGrabToTheIndexer(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	var hits atomic.Int32
	indexer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", "ed2k://|file|x.mkv|10|aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa|/")
		w.WriteHeader(http.StatusFound)
	}))
	defer indexer.Close()
	const link = "ed2k://|file|Rare%20Show%20S03E01.mkv|900000000|bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb|/"
	release := &models.Release{Ed2kLink: link, GrabURL: indexer.URL + "/dl/7.torrent?apikey=secret"}
	started := time.Now()
	if added, err := addEd2kRelease(cfg, release); !added || err != nil {
		t.Fatalf("addEd2kRelease = %v, %v", added, err)
	}
	elapsed := time.Since(started)
	t.Logf("addEd2kRelease returned in %s with the indexer note still pending", elapsed)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("addEd2kRelease waited %s for the indexer note: it must not block", elapsed)
	}
	for deadline := time.Now().Add(2 * time.Second); hits.Load() == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("indexer grab notes = %d, want 1", got)
	}
	if len(core.Downloads()) != 1 {
		t.Fatalf("aMule queue = %+v", core.Downloads())
	}
}

func TestAddEd2kReleaseWithoutGrabURLDoesNotCallAnything(t *testing.T) {
	_, cfg := ed2kTestCore(t, nil)
	const link = "ed2k://|file|Direct%20Link.mkv|900000000|cccccccccccccccccccccccccccccccc|/"
	if added, err := addEd2kRelease(cfg, &models.Release{Ed2kLink: link}); !added || err != nil {
		t.Fatalf("addEd2kRelease = %v, %v", added, err)
	}
}

func TestEd2kSessionReportsCompletion(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	incoming := t.TempDir()
	core.Incoming = incoming
	writeFile(t, filepath.Join(incoming, "Rare Show S02E03.mkv"), make([]byte, 100))
	resetPoll := func() {
		ed2kEventsMu.Lock()
		ed2kLastPoll = time.Time{}
		ed2kEventsMu.Unlock()
		ed2kForgetQueue()
	}
	ed2kEventsMu.Lock()
	ed2kLastStatus = map[string]bool{}
	ed2kEventsKey = ""
	ed2kEventsMu.Unlock()
	resetPoll()
	core.SetDownloads([]amuletest.File{{Hash: "ffffffffffffffffffffffffffffffff", Name: "Rare Show S02E03.mkv", Size: 100, Done: 50, Status: 0}})
	session := ed2kSession{cfg: cfg}
	if events := session.PollEvents(); len(events) != 0 {
		t.Fatalf("an incomplete file produced events: %+v", events)
	}
	core.SetDownloads([]amuletest.File{{Hash: "ffffffffffffffffffffffffffffffff", Name: "Rare Show S02E03.mkv", Size: 100, Done: 100, Status: 9}})
	if early := session.PollEvents(); len(early) != 0 {
		t.Fatalf("a poll inside the interval read aMule again: %+v", early)
	}
	resetPoll()
	events := session.PollEvents()
	if len(events) != 1 || events[0].Kind != "torrent_finished" || events[0].SavePath != incoming || events[0].Name != "Rare Show S02E03.mkv" {
		t.Fatalf("events = %+v", events)
	}
	resetPoll()
	if again := session.PollEvents(); len(again) != 0 {
		t.Fatalf("completion reported twice: %+v", again)
	}
}

// TestEd2kSessionFindsFilesThatLeftTheQueue covers aMule 3.x, which drops a
// finished file from the download queue at once: the completion is found
// among the shared files, both for a file seen in the queue and for a file
// the database still lists as pending after a Gextto restart.
func TestEd2kSessionFindsFilesThatLeftTheQueue(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	reset := func() {
		ed2kEventsMu.Lock()
		ed2kLastStatus = map[string]bool{}
		ed2kReported = map[string]time.Time{}
		ed2kEventsKey = ""
		ed2kLastPoll = time.Time{}
		ed2kEventsMu.Unlock()
	}
	poll := func(session ed2kSession) []models.TorrentEvent {
		ed2kEventsMu.Lock()
		ed2kLastPoll = time.Time{}
		ed2kEventsMu.Unlock()
		ed2kForgetQueue()
		return session.PollEvents()
	}
	reset()
	const seen = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const restarted = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Seen S01E01.mkv"), make([]byte, 100))
	writeFile(t, filepath.Join(dir, "Restarted S01E02.mkv"), make([]byte, 100))
	core.SetDownloads([]amuletest.File{
		{Hash: seen, Name: "Seen S01E01.mkv", Size: 100, Done: 10},
		{Hash: restarted, Name: "Restarted S01E02.mkv", Size: 100, Done: 10},
	})
	pending := []string{seen, restarted}
	session := ed2kSession{cfg: cfg, pending: func() ([]string, error) { return pending, nil }}
	if events := poll(session); len(events) != 0 {
		t.Fatalf("events before completion: %+v", events)
	}
	core.Finish(seen, dir)
	events := poll(session)
	if len(events) != 1 || events[0].Hash != seen || events[0].SavePath != dir || events[0].Name != "Seen S01E01.mkv" {
		t.Fatalf("events = %+v", events)
	}
	if again := poll(session); len(again) != 0 {
		t.Fatalf("the completion was reported again at once: %+v", again)
	}
	// The completion handler archived it: the database no longer lists it.
	pending = []string{restarted}

	// Gextto restarts while aMule finishes the second file: only the pending
	// list from the database knows about it.
	reset()
	core.Finish(restarted, dir)
	events = poll(session)
	if len(events) != 1 || events[0].Hash != restarted {
		t.Fatalf("events after restart = %+v", events)
	}
	pending = nil
	if again := poll(session); len(again) != 0 {
		t.Fatalf("a file no longer pending was reported: %+v", again)
	}
}

// TestMonitorEd2kStalledGivesUpOnAutomaticDownloads checks the give-up rule:
// an automatically chosen download idle for longer than ed2k_stall_days is
// cancelled in aMule and blocklisted; a manual one and a recent one stay.
func TestMonitorEd2kStalledGivesUpOnAutomaticDownloads(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_stall_days": "7"})
	db, err := OpenDatabase(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	register := func(name, hash, reason string) {
		link := "ed2k://|file|" + name + "|100|" + hash + "|/"
		release := ParseEd2kRelease(name, link, "ed2k:amule", 100, 3, time.Now().UTC())
		if err := db.RegisterTorrentScored(release, 10); err != nil {
			t.Fatal(err)
		}
		_ = db.SetTorrentReason(hash, reason)
	}
	const stale = "11111111111111111111111111111111"
	const manual = "22222222222222222222222222222222"
	const recent = "33333333333333333333333333333333"
	register("Rare Show S01E01 720p.mkv", stale, "gap_filled")
	register("Rare Show S01E02 720p.mkv", manual, "manual")
	register("Rare Show S01E03 720p.mkv", recent, "gap_filled")
	old := time.Now().Add(-10 * 24 * time.Hour).Unix()
	core.SetDownloads([]amuletest.File{
		{Hash: stale, Name: "Rare Show S01E01 720p.mkv", Size: 100, Done: 20, LastRecv: old},
		{Hash: manual, Name: "Rare Show S01E02 720p.mkv", Size: 100, Done: 20, LastRecv: old},
		{Hash: recent, Name: "Rare Show S01E03 720p.mkv", Size: 100, Done: 20, LastRecv: time.Now().Unix()},
	})
	notifierCfg := DefaultConfig()
	MonitorEd2kStalled(cfg, db, FromConfig(&notifierCfg), time.Now())
	left := map[string]bool{}
	for _, file := range core.Downloads() {
		left[file.Hash] = true
	}
	if left[stale] || !left[manual] || !left[recent] {
		t.Fatalf("queue after the check = %v", left)
	}
	if status, _ := db.TorrentStatus(stale); status == nil || *status != "error" {
		t.Fatalf("stale status = %v", status)
	}
	pending, _ := db.PendingEd2kHashes()
	if len(pending) != 2 {
		t.Fatalf("pending = %v", pending)
	}
	cfg.Settings["ed2k_stall_days"] = "0"
	core.SetDownloads([]amuletest.File{{Hash: recent, Name: "x", Size: 100, LastRecv: old}})
	ed2kForgetQueue()
	MonitorEd2kStalled(cfg, db, FromConfig(&notifierCfg), time.Now())
	if len(core.Downloads()) != 1 {
		t.Fatal("0 days must never give up")
	}
}

// ed2kMonitorTestDB opens an empty database and clears the in-memory clock of
// the missing downloads, so one test cannot inherit the confirmation of
// another.
func ed2kMonitorTestDB(t *testing.T) *Database {
	t.Helper()
	db, err := OpenDatabase(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ed2kMissingSeen.Lock()
	ed2kMissingSeen.since = map[string]time.Time{}
	ed2kMissingSeen.Unlock()
	return db
}

// ed2kMonitorRegister queues an eD2k release in the database, with the reason
// the acquisition gave it, and returns it for the blocklist checks.
func ed2kMonitorRegister(t *testing.T, db *Database, name, hash, reason string) *models.Release {
	t.Helper()
	link := "ed2k://|file|" + name + "|100|" + hash + "|/"
	release := ParseEd2kRelease(name, link, "ed2k:amule", 100, 3, time.Now().UTC())
	if release == nil {
		t.Fatalf("ParseEd2kRelease(%q) = nil", name)
	}
	if err := db.RegisterTorrentScored(release, 10); err != nil {
		t.Fatal(err)
	}
	if err := db.SetTorrentReason(hash, reason); err != nil {
		t.Fatal(err)
	}
	return release
}

// ed2kMonitorBackdate makes a download older than the stall window: the row
// was queued days ago and has not moved since.
func ed2kMonitorBackdate(t *testing.T, db *Database, hash string, age time.Duration) {
	t.Helper()
	created := time.Now().Add(-age).UTC().Format("2006-01-02 15:04:05")
	if _, err := db.db.Exec("UPDATE torrent_meta SET created_at=?2 WHERE hash=?1", hash, created); err != nil {
		t.Fatal(err)
	}
}

// TestMonitorEd2kStalledGivesUpOnDownloadsGoneFromAmule covers the downloads
// aMule no longer has: they are invisible in the Download page, so nobody can
// remove them there, and while the row stays queued the episode keeps
// refusing every other copy of itself. An automatic one is given up like a
// stalled one; a manual one is only forgotten, without the blocklist or the
// failure notice; a recent one is left alone. A queue that cannot be read
// proves nothing and changes nothing.
func TestMonitorEd2kStalledGivesUpOnDownloadsGoneFromAmule(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_stall_days": "7"})
	db := ed2kMonitorTestDB(t)
	const gone = "11111111111111111111111111111111"
	const goneManual = "22222222222222222222222222222222"
	const recent = "33333333333333333333333333333333"
	goneRelease := ed2kMonitorRegister(t, db, "Rare Show S01E01 720p.mkv", gone, "gap_filled")
	manualRelease := ed2kMonitorRegister(t, db, "Rare Show S01E02 720p.mkv", goneManual, "manual")
	ed2kMonitorRegister(t, db, "Rare Show S01E03 720p.mkv", recent, "gap_filled")
	ed2kMonitorBackdate(t, db, gone, 10*24*time.Hour)
	ed2kMonitorBackdate(t, db, goneManual, 10*24*time.Hour)
	core.SetDownloads(nil)
	ed2kForgetQueue()
	notifierCfg := DefaultConfig()
	notifier := FromConfig(&notifierCfg)
	now := time.Now()

	// The first pass only sees them missing: the confirmation starts here.
	MonitorEd2kStalled(cfg, db, notifier, now)
	pending, err := db.PendingEd2kHashes()
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending after the first pass = %v (err %v)", pending, err)
	}

	ed2kForgetQueue()
	MonitorEd2kStalled(cfg, db, notifier, now.Add(2*time.Hour))
	if status, _ := db.TorrentStatus(gone); status == nil || *status != "error" {
		t.Fatalf("gone status = %v", status)
	}
	if status, _ := db.TorrentStatus(goneManual); status == nil || *status != "removed" {
		t.Fatalf("manual status = %v", status)
	}
	if status, _ := db.TorrentStatus(recent); status == nil || *status != "queued" {
		t.Fatalf("recent status = %v", status)
	}
	pending, err = db.PendingEd2kHashes()
	if err != nil || len(pending) != 1 || pending[0] != recent {
		t.Fatalf("pending after the give-up = %v (err %v)", pending, err)
	}
	identity, err := releaseIdentityHash(goneRelease)
	if err != nil {
		t.Fatal(err)
	}
	if blocked, err := db.blocklistedWith(nil, identity); err != nil || !blocked {
		t.Fatalf("the gone release is not blocklisted (blocked %v, err %v)", blocked, err)
	}
	identity, err = releaseIdentityHash(manualRelease)
	if err != nil {
		t.Fatal(err)
	}
	if blocked, err := db.blocklistedWith(nil, identity); err != nil || blocked {
		t.Fatalf("a manual download must not be blocklisted (blocked %v, err %v)", blocked, err)
	}

	// An unreadable aMule is not an empty one: a stalled pending download is
	// not given up while the queue cannot be read.
	const unreachable = "44444444444444444444444444444444"
	ed2kMonitorRegister(t, db, "Rare Show S01E04 720p.mkv", unreachable, "gap_filled")
	ed2kMonitorBackdate(t, db, unreachable, 10*24*time.Hour)
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	ed2kInvalidateHealth()
	ed2kForgetQueue()
	MonitorEd2kStalled(cfg, db, notifier, now.Add(3*time.Hour))
	if status, _ := db.TorrentStatus(unreachable); status == nil || *status != "queued" {
		t.Fatalf("a download judged while aMule was unreadable: %v", status)
	}
}

// TestMonitorEd2kStalledRestartsTheMissingClockWhenTheDownloadComesBack: a
// download that reappears in aMule's queue is not on its way out any more, so
// a later absence must wait the confirmation again. It is what protects a
// restarting aMule, which answers with an empty queue while it loads its part
// files.
func TestMonitorEd2kStalledRestartsTheMissingClockWhenTheDownloadComesBack(t *testing.T) {
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_stall_days": "7"})
	db := ed2kMonitorTestDB(t)
	const hash = "55555555555555555555555555555555"
	ed2kMonitorRegister(t, db, "Rare Show S02E01 720p.mkv", hash, "gap_filled")
	ed2kMonitorBackdate(t, db, hash, 10*24*time.Hour)
	core.SetDownloads(nil)
	ed2kForgetQueue()
	notifierCfg := DefaultConfig()
	notifier := FromConfig(&notifierCfg)
	now := time.Now()

	MonitorEd2kStalled(cfg, db, notifier, now)
	// The file answers again and moves: the clock is forgotten.
	core.SetDownloads([]amuletest.File{{Hash: hash, Name: "Rare Show S02E01 720p.mkv", Size: 100, Done: 20, LastRecv: now.Unix()}})
	ed2kForgetQueue()
	MonitorEd2kStalled(cfg, db, notifier, now.Add(30*time.Minute))
	// Gone again: the confirmation starts over instead of using the old one.
	core.SetDownloads(nil)
	ed2kForgetQueue()
	MonitorEd2kStalled(cfg, db, notifier, now.Add(2*time.Hour))
	if status, _ := db.TorrentStatus(hash); status == nil || *status != "queued" {
		t.Fatalf("the old absence was reused after the file came back: %v", status)
	}
}

// TestAddNonVideoEd2kLinkIsNotRegistered keeps a pasted non-video link out of
// the library flow: aMule downloads it, Gextto does not register a release
// that the import would reject (and quarantine).
func TestAddNonVideoEd2kLinkIsNotRegistered(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	state := newTestAppState(t)
	for key, value := range cfg.Settings {
		if err := SaveSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	link := "ed2k://|file|eMule0.70b-Installer.exe|4266968|df0064f8199c5d4aff7359ca0ede089c|/"
	release := ParseEd2kRelease("eMule0.70b-Installer.exe", link, "ed2k:link", 4266968, 0, time.Now().UTC())
	status, value := AddParsedRelease(state, *release)
	payload, _ := value.(map[string]any)
	if status != 202 || payload["registered"] != false {
		t.Fatalf("status %d, payload %+v", status, payload)
	}
	if len(core.Downloads()) != 1 {
		t.Fatalf("aMule queue = %+v", core.Downloads())
	}
	if pending, _ := state.db.PendingEd2kHashes(); len(pending) != 0 {
		t.Fatalf("a non-video link was registered: %v", pending)
	}
}

// TestAddEd2kLinkAlreadyQueuedIsAccepted: aMule refuses a link it already
// has, yet the file is in its queue, so the add (and the registration that
// follows) goes ahead.
func TestAddEd2kLinkAlreadyQueuedIsAccepted(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	const link = "ed2k://|file|Rare%20Show%20S02E03.mkv|900000000|ffffffffffffffffffffffffffffffff|/"
	if err := AddEd2kLink(cfg, link); err != nil {
		t.Fatal(err)
	}
	if err := AddEd2kLink(cfg, link); err != nil {
		t.Fatalf("a link already in aMule's queue must be accepted: %v", err)
	}
	if len(core.Downloads()) != 1 {
		t.Fatalf("queue = %+v", core.Downloads())
	}
	if err := AddEd2kLink(cfg, "ed2k://|file|other.mkv|10|eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee|/"); err != nil {
		t.Fatal(err)
	}
}

// TestEd2kReleaseCompletesInTheDatabase pins the bug found with a real
// download: the completion (and blocklist, rollback, add intents) took the
// release identity from the magnet only and failed on an eD2k release.
func TestEd2kReleaseCompletesInTheDatabase(t *testing.T) {
	db, err := OpenDatabase(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const hash = "f7003a131b7d720c48e9edcd3a11cb62"
	name := "The.Pitt.S02E14.ITA.ENG.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.mkv"
	release := ParseEd2kRelease(name, "ed2k://|file|"+name+"|2941579665|"+hash+"|/", "ed2k:link", 2941579665, 11, time.Now().UTC())
	if release == nil || release.Kind != "series" {
		t.Fatalf("release = %+v", release)
	}
	if err := db.BeginTorrentAdd(release, 10); err != nil {
		t.Fatalf("BeginTorrentAdd: %v", err)
	}
	if err := db.RegisterTorrentScored(release, 10); err != nil {
		t.Fatal(err)
	}
	if err := db.EndTorrentAdd(release); err != nil {
		t.Fatalf("EndTorrentAdd: %v", err)
	}
	if err := db.MarkReleaseCompleted(release, "/library/The Pitt/S02E14.mkv", 2941579665); err != nil {
		t.Fatalf("MarkReleaseCompleted: %v", err)
	}
	if status, _ := db.TorrentStatus(hash); status == nil || *status != "completed" {
		t.Fatalf("status = %v", status)
	}
	if err := db.Blocklist(release, "test"); err != nil {
		t.Fatalf("Blocklist: %v", err)
	}
}

func TestEd2kSearchReportsAnotherClientSearching(t *testing.T) {
	core, handler := ed2kTestRouter(t)
	core.SetResults([]amuletest.Result{{
		Hash: "dddddddddddddddddddddddddddddddd", Name: "The.Pitt.S01E01.mkv", Size: 7000000000, Sources: 12,
	}}, "")
	core.SetSearchInterference([]amuletest.Result{{
		Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Unrelated.Show.S01E01.mkv", Size: 10, Sources: 1,
	}}, 1, 1, 0)

	form := url.Values{"query": {"the pitt"}, "network": {"kad"}}
	request := httptest.NewRequest(http.MethodPost, "/ed2k/search", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	body := recorder.Body.String()
	if strings.Contains(body, "Unrelated") {
		t.Fatal("another client's results were shown as answers to the query")
	}
	if !strings.Contains(body, "sta eseguendo un") || !strings.Contains(body, "riprova tra qualche secondo") {
		t.Fatalf("the busy message is missing from the page: %s", body)
	}
}

func TestRemoveRetiredGxEd2kDataDeletesTheLeftoverFolder(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "gx-ed2k")
	if err := os.MkdirAll(filepath.Join(dir, "incoming"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nodes.dat", "known.met", "userhash"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeRetiredGxEd2kData(dataDir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("gx-ed2k folder still present: %v", err)
	}
	// A missing folder or an empty data dir is a no-op.
	removeRetiredGxEd2kData(dataDir)
	removeRetiredGxEd2kData("")
}

func TestRemoveRetiredGxEd2kDataKeepsAFolderWithIncomingFiles(t *testing.T) {
	dataDir := t.TempDir()
	partial := filepath.Join(dataDir, "gx-ed2k", "incoming", "partial.bin")
	if err := os.MkdirAll(filepath.Dir(partial), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partial, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeRetiredGxEd2kData(dataDir)
	if _, err := os.Stat(partial); err != nil {
		t.Fatalf("incoming file was removed: %v", err)
	}
}
