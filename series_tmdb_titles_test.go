package gextto

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TMDB lists everything a series was ever called: only the full localized
// title that extends the name and the official translations may match
// releases. Acronyms, shorter titles, working titles, other scripts and
// unrelated titles would take another title's releases.
func TestSeriesTmdbTitlesKeepOnlySafeTitles(t *testing.T) {
	series := &SeriesConfig{Name: "Agency Name", Language: "ita", Aliases: []string{"Englishname"}}
	alternatives := []tmdbAlternativeTitle{
		{Title: "Agency Name - Haunted Houses For Sale", Country: "IT"},
		{Title: "Agency", Country: "US"},
		{Title: "AN", Country: "US"},
		{Title: "Totally Other Words", Country: "US"},
		{Title: "Agency Name Working", Country: "US", Type: "working title"},
		{Title: "Агентство", Country: "RU"},
		{Title: "Englishname[M]", Country: "US"},
		{Title: "Agency Name Elsewhere", Country: "BR"},
		{Title: "The Englishname Story", Country: "GB"},
	}
	translations := map[string]string{"it": "Agency Name - Haunted Houses For Sale", "en": "ANX", "ru": "Агентство"}
	got := seriesTmdbTitles(series, alternatives, translations)
	want := []string{"Agency Name - Haunted Houses For Sale", "The Englishname Story"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("titles = %q, want %q", got, want)
	}
	// A two-word official translation is kept even when it shares no word.
	got = seriesTmdbTitles(series, nil, map[string]string{"en": "Murders At Somewhere"})
	if len(got) != 1 || got[0] != "Murders At Somewhere" {
		t.Fatalf("the official English name was dropped: %q", got)
	}
}

// A release published under the full localized title is recognised through
// the TMDB titles, while the hand-typed aliases stay as they are.
func TestSeriesTmdbTitlesMatchReleases(t *testing.T) {
	series := &SeriesConfig{Name: "Agency Name", Aliases: []string{"Englishname"}, Enabled: true, Seasons: "1+"}
	release := ParseRelease("Agency Name Haunted Houses For Sale S01E03 1080p WEBMux ITA ENG x264-GROUP", "magnet:?xt=urn:btih:"+strings.Repeat("a", 40), "test")
	if release == nil {
		t.Fatal("release not parsed")
	}
	if gh2ReleaseMatchesSeriesEpisode(release, series, 1, 3) {
		t.Fatal("without the TMDB title the release must not match (the case this fixes)")
	}
	series.TmdbTitles = []string{"Agency Name - Haunted Houses For Sale"}
	if !gh2ReleaseMatchesSeriesEpisode(release, series, 1, 3) {
		t.Fatal("the release under the full localized title was not recognised")
	}
	if len(series.Aliases) != 1 {
		t.Fatalf("the hand-typed aliases changed: %q", series.Aliases)
	}
	cfg := Config{Series: []SeriesConfig{*series}}
	if found := cfg.FindSeriesMatch(*release.Series, release.Season); found == nil || found.Name != series.Name {
		t.Fatalf("the cycle's series lookup does not use the TMDB titles: %+v", found)
	}
}

// Saving the TMDB titles rewrites only that field of that series and keeps
// the rest of the stored list.
func TestSaveSeriesTmdbTitlesTouchesOnlyThatSeries(t *testing.T) {
	dir := t.TempDir()
	list := []SeriesConfig{
		{Name: "Agency Name", Aliases: []string{"Englishname"}, Quality: "720p-1080p"},
		{Name: "Other Series", Aliases: []string{"Other"}},
	}
	if err := SaveSeriesLibrary(dir, list); err != nil {
		t.Fatal(err)
	}
	if err := SaveSeriesTmdbTitles(dir, "Agency Name", []string{"Agency Name - Subtitle"}); err != nil {
		t.Fatal(err)
	}
	conn, err := OpenConfigDB(filepath.Join(dir, "gextto_config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var raw string
	if err := conn.QueryRow("SELECT value FROM settings WHERE key='_migrated_series'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored []SeriesConfig
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || strings.Join(stored[0].TmdbTitles, "|") != "Agency Name - Subtitle" ||
		strings.Join(stored[0].Aliases, "|") != "Englishname" || stored[0].Quality != "720p-1080p" || len(stored[1].TmdbTitles) != 0 {
		t.Fatalf("stored list = %+v", stored)
	}
}
