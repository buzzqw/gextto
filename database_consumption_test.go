package gextto

import (
	"testing"
	"time"
)

// TestCompletedTorrentsTotalBeyondLastPage pins the COUNT(*) OVER() total:
// a page past the end has no row to carry it, so the count must still be the
// full filtered total, and a query with no match reports zero.
func TestCompletedTorrentsTotalBeyondLastPage(t *testing.T) {
	db := newTestDB(t)
	for _, hash := range []string{"aaaa", "bbbb"} {
		if _, err := db.db.Exec("INSERT INTO torrent_meta(hash,name,status,removed_at,progress,updated_at) VALUES (?1,'Silo download','completed',datetime('now'),1,datetime('now'))", hash); err != nil {
			t.Fatal(err)
		}
	}
	page, total, err := db.CompletedTorrents(5, 10, "silo")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 || total != 2 {
		t.Fatalf("offset past the end: page=%d total=%d, want 0 and 2", len(page), total)
	}
	page, total, err = db.CompletedTorrents(0, 10, "nomatch")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 || total != 0 {
		t.Fatalf("no match: page=%d total=%d, want 0 and 0", len(page), total)
	}
}

// TestArchiveGapsCacheAndAirDates pins the cached wrapper: it returns the
// air-date map the calculation already read, a write through the Database
// methods invalidates the cache, and so does a raw SQL write on the same
// connection (total_changes()).
func TestArchiveGapsCacheAndAirDates(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.db.Exec("INSERT INTO series(id,name) VALUES (1,'Example')"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSeriesMetadata("Example", [][2]int64{{1, 2}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveEpisodeAirDates("Example", []EpisodeAirDate{
		{Season: 1, Episode: 1, AirDate: "2020-01-01"},
		{Season: 1, Episode: 2, AirDate: "2999-01-01"},
	}); err != nil {
		t.Fatal(err)
	}
	gaps, airDates, err := db.ArchiveGapsWithAirDates()
	if err != nil {
		t.Fatal(err)
	}
	if airDates[airDateKey{Series: "Example", Season: 1, Episode: 1}] != "2020-01-01" {
		t.Fatalf("air dates = %v, want the stored map", airDates)
	}
	// Episode 2 has not aired yet: only episode 1 is a gap.
	if len(gaps) != 1 || gaps[0].Episode != 1 {
		t.Fatalf("gaps = %v, want only S01E01", gaps)
	}
	// A raw write on the connection must invalidate the cache.
	if _, err := db.db.Exec("INSERT INTO episodes(series_id,season,episode,downloaded_at) VALUES (1,1,1,datetime('now'))"); err != nil {
		t.Fatal(err)
	}
	gaps, err = db.ArchiveGaps()
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 0 {
		t.Fatalf("after inserting the episode, gaps = %v, want none", gaps)
	}
}

// TestConsumptionStatsWindowBoundaries pins which downloaded_at values fall
// inside the 7-day and 30-day windows (and the all-time total): today and
// 6 days ago are inside the week, 8 days ago is inside the month but not the
// week, 29 days is inside the month, 31 days is outside both. Removed movies
// and rows without a download date never count.
func TestConsumptionStatsWindowBoundaries(t *testing.T) {
	db := newTestDB(t)
	now := time.Now().UTC()
	at := func(daysAgo int) string {
		return sqliteTimestamp(now.AddDate(0, 0, -daysAgo))
	}
	if _, err := db.db.Exec("INSERT INTO series(id,name) VALUES (1,'Example')"); err != nil {
		t.Fatal(err)
	}
	episodes := []struct {
		episode  int64
		daysAgo  int
		size     int64
		explicit *string
	}{
		{episode: 1, daysAgo: 0, size: 100},
		{episode: 2, daysAgo: 6, size: 1000},
		{episode: 3, daysAgo: 8, size: 10000},
		{episode: 4, daysAgo: 31, size: 1000000},
	}
	for _, row := range episodes {
		if _, err := db.db.Exec("INSERT INTO episodes(series_id,season,episode,size_bytes,downloaded_at) VALUES (1,1,?, ?,?)", row.episode, row.size, at(row.daysAgo)); err != nil {
			t.Fatal(err)
		}
	}
	// A row with no download date contributes nothing, whatever its size.
	if _, err := db.db.Exec("INSERT INTO episodes(series_id,season,episode,size_bytes,downloaded_at) VALUES (1,1,9,555,NULL)"); err != nil {
		t.Fatal(err)
	}
	movies := []struct {
		name    string
		daysAgo int
		size    int64
		removed bool
	}{
		{name: "Recent Movie", daysAgo: 29, size: 100000},
		{name: "Old Movie", daysAgo: 31, size: 2000000},
		{name: "Removed Movie", daysAgo: 0, size: 777, removed: true},
	}
	for _, row := range movies {
		var removedAt any
		if row.removed {
			removedAt = at(0)
		}
		if _, err := db.db.Exec("INSERT INTO movies(name,size_bytes,downloaded_at,removed_at) VALUES (?,?,?,?)", row.name, row.size, at(row.daysAgo), removedAt); err != nil {
			t.Fatal(err)
		}
	}

	stats, err := db.ConsumptionStats()
	if err != nil {
		t.Fatal(err)
	}
	wantTotal := int64(100 + 1000 + 10000 + 1000000 + 100000 + 2000000)
	want30 := int64(100 + 1000 + 10000 + 100000)
	want7 := int64(100 + 1000)
	if stats.TotalBytes != wantTotal {
		t.Errorf("TotalBytes = %d, want %d", stats.TotalBytes, wantTotal)
	}
	if stats.Last30DaysBytes != want30 {
		t.Errorf("Last30DaysBytes = %d, want %d", stats.Last30DaysBytes, want30)
	}
	if stats.Last7DaysBytes != want7 {
		t.Errorf("Last7DaysBytes = %d, want %d", stats.Last7DaysBytes, want7)
	}
	daily := map[string]int64{}
	for _, day := range stats.Daily7d {
		daily[day.Date] += day.Bytes
	}
	wantDaily := map[string]int64{
		now.Format("2006-01-02"):                   100,
		now.AddDate(0, 0, -6).Format("2006-01-02"): 1000,
	}
	if len(daily) != len(wantDaily) {
		t.Fatalf("Daily7d = %v, want %v", daily, wantDaily)
	}
	for date, want := range wantDaily {
		if daily[date] != want {
			t.Errorf("Daily7d[%q] = %d, want %d (all: %v)", date, daily[date], want, daily)
		}
	}
}
