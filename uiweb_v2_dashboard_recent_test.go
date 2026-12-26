package gextto

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDashboardRecentGroupsTheRealArrivals(t *testing.T) {
	state := newTestAppState(t)
	cfg := Config{Settings: map[string]string{},
		Series: []SeriesConfig{{Name: "Series A", Enabled: true}},
		Movies: []MovieConfig{{ID: 7, Name: "Film A", Year: "2026", PosterPath: "/film.jpg", Enabled: true}}}
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}
	add := func(hash, status, kind, series, title string, season, episode any, days int, path string) {
		t.Helper()
		at := sqliteTimestamp(time.Now().AddDate(0, 0, -days))
		if _, err := state.db.db.Exec("INSERT INTO torrent_meta(hash,updated_at,status,kind,series_name,title,season,episode,year,completed_at,processed_path) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,2026,?2,?9)",
			hash, at, status, kind, series, title, season, episode, path); err != nil {
			t.Fatal(err)
		}
	}
	add("a1", "completed", "movie", "", "Film A", nil, nil, 0, "/m/a.mkv")
	for episode := 1; episode <= 4; episode++ {
		add(fmt.Sprintf("s%d", episode), "completed", "series", "series a", "Release", 2, episode, 5-episode, "/s/a.mkv")
	}
	add("s4b", "completed", "series", "Series A", "Release", 2, 4, 1, "/s/a.mkv")
	add("n1", "completed", "series", "Not followed", "Release", 1, nil, 9, "/s/n.mkv")
	add("x1", "completed", "movie", "", "Never filed", nil, nil, 0, "")
	add("x2", "failed", "movie", "", "Failed film", nil, nil, 0, "/m/x.mkv")
	// A file found by a library scan is not an arrival.
	if err := state.db.SyncArchiveFileScored("Old series", 1, 1, "Old", "/s/old.mkv", 10, 100); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, page := v2Request(t, server, http.MethodGet, "/dashboard/recent", nil)
	if code != http.StatusOK {
		t.Fatalf("recent -> %d", code)
	}
	for _, want := range []string{"/?view=movies&amp;movie=7", TmdbImageBaseURL + "/w342/film.jpg", "/?view=series&amp;series=Series", "S02E04, S02E03 &#43;2", "Not followed", ">S01<"} {
		if !strings.Contains(page, want) {
			t.Errorf("the strip lacks %q", want)
		}
	}
	for _, unwanted := range []string{"Never filed", "Failed film", "Old series"} {
		if strings.Contains(page, unwanted) {
			t.Errorf("the strip must not show %q", unwanted)
		}
	}
	if count := strings.Count(page, "<li"); count != 3 {
		t.Errorf("cards = %d, want 3: one per title", count)
	}
}

func TestDaysAgoFollowsTheLocalCalendar(t *testing.T) {
	zone := time.FixedZone("test", 2*3600)
	now := time.Date(2026, 3, 10, 0, 30, 0, 0, zone)
	tr := func(text string, args ...any) string { return fmt.Sprintf(text, args...) }
	for want, at := range map[string]time.Time{
		"oggi":        time.Date(2026, 3, 9, 22, 10, 0, 0, time.UTC),
		"ieri":        time.Date(2026, 3, 9, 21, 50, 0, 0, time.UTC),
		"3 giorni fa": time.Date(2026, 3, 7, 12, 0, 0, 0, zone),
	} {
		if got := v2DaysAgo(at, now, tr); got != want {
			t.Errorf("v2DaysAgo(%s) = %q, want %q", at, got, want)
		}
	}
}

func TestLibraryScanKeepsTheDownloadDate(t *testing.T) {
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "series.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	scan := func(episode int64) {
		t.Helper()
		if err := db.SyncArchiveFileScored("Show", 1, episode, "Show", "/nas/show.mkv", 10, 900); err != nil {
			t.Fatal(err)
		}
	}
	date := func(episode int64) (value string) {
		t.Helper()
		if err := db.db.QueryRow("SELECT COALESCE(downloaded_at,'') FROM episodes WHERE episode=?1", episode).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	scan(1)
	scan(2)
	if _, err := db.db.Exec("UPDATE episodes SET downloaded_at=CASE episode WHEN 1 THEN '2020-01-02 03:04:05' END"); err != nil {
		t.Fatal(err)
	}
	scan(1)
	scan(2)
	if got := date(1); got != "2020-01-02 03:04:05" {
		t.Errorf("a scan moved the download date to %q", got)
	}
	if date(2) == "" {
		t.Error("a scan must date a file that had no date")
	}
}
