package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/rss"
	"github.com/buzzqw/gextto/internal/tvmaze"
)

// TestSortWantedItemsPicksTheBestRelease: a healthy swarm goes first, then the
// quality, then a PROPER, then the seeders; seeders 0 (not reported) is not
// treated as dead.
func TestSortWantedItemsPicksTheBestRelease(t *testing.T) {
	items := []rss.Item{
		{Title: "Show S01E01 720p", Seeders: 50},
		{Title: "Show S01E01 2160p", Seeders: 1},
		{Title: "Show S01E01 1080p", Seeders: 40},
		{Title: "Show S01E01 1080p PROPER", Seeders: 10},
		{Title: "Show S01E01 1080p feed", Seeders: 0},
	}
	sortWantedItems(items)
	want := []string{"Show S01E01 1080p PROPER", "Show S01E01 1080p", "Show S01E01 720p", "Show S01E01 2160p", "Show S01E01 1080p feed"}
	for i, title := range want {
		if items[i].Title != title {
			got := make([]string, len(items))
			for j := range items {
				got[j] = items[j].Title
			}
			t.Fatalf("order = %q, want %q", got, want)
		}
	}
}

// TestApplyWantedTakesTheBestCopy: with three copies of one episode in a batch
// the healthy, best-quality one is taken, not the first listed.
func TestApplyWantedTakesTheBestCopy(t *testing.T) {
	d := feedDaemon(t, "")
	if err := d.saveWanted([]wantedEntry{{Name: "Show", Kind: "series", Seasons: "1+"}}); err != nil {
		t.Fatal(err)
	}
	items := []rss.Item{
		{Title: "Show S01E01 720p", GUID: "a", Seeders: 50, Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)},
		{Title: "Show S01E01 2160p", GUID: "b", Seeders: 1, Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("b", 40)},
		{Title: "Show S01E01 1080p", GUID: "c", Seeders: 40, Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("c", 40)},
	}
	if n, _ := d.applyWanted(time.Now(), "f", items); n != 1 {
		t.Fatalf("added %d, want 1", n)
	}
	d.mu.Lock()
	got := d.state.WantedRelease[strings.Repeat("c", 40)]
	d.mu.Unlock()
	if got != "Show S01E01 1080p" {
		t.Fatalf("took %q, want the 1080p with 40 seeders (releases: %v)", got, d.state.WantedRelease)
	}
}

// TestReleaseIsCinemaRecording: the cinema tags after the year mark a
// recording; a title that contains one of the words before the year does not.
func TestReleaseIsCinemaRecording(t *testing.T) {
	for title, want := range map[string]bool{
		"Movie.2024.HDCAM.x264":           true,
		"Movie 2024 HD-TS ITA":            true,
		"Movie.2024.TELESYNC.XviD":        true,
		"Movie.2024.1080p.BluRay.x264":    false,
		"Cam.Girl.2024.1080p.WEB-DL":      false,
		"Ts.And.Friends.2023.720p.WEBRip": false,
		"Movie.TC.ITA":                    true,
	} {
		if got := releaseIsCinemaRecording(title); got != want {
			t.Errorf("%q: recording=%v want %v", title, got, want)
		}
	}
}

// TestApplyWantedSkipsCinemaRecordingsAndDeadReleases: a movie is not taken
// from a cinema recording (unless the option is off), and a release refused as
// dead is not taken again.
func TestApplyWantedSkipsCinemaRecordingsAndDeadReleases(t *testing.T) {
	d := feedDaemon(t, "")
	if err := d.saveWanted([]wantedEntry{{Name: "Movie", Kind: "movie"}}); err != nil {
		t.Fatal(err)
	}
	cam := rss.Item{Title: "Movie.2024.HDCAM", GUID: "cam", Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("d", 40)}
	if n, _ := d.applyWanted(time.Now(), "f", []rss.Item{cam}); n != 0 {
		t.Fatal("a cinema recording was taken")
	}
	good := rss.Item{Title: "Movie.2024.1080p.WEB", GUID: "web", Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("e", 40)}
	d.blockWantedRelease("Movie", good.Title, "", time.Now())
	if n, _ := d.applyWanted(time.Now(), "f", []rss.Item{good}); n != 0 {
		t.Fatal("a release refused as dead was taken again")
	}
	d.opts.Settings.Set(wantedExcludeCinemaKey, "false")
	if n, _ := d.applyWanted(time.Now(), "f", []rss.Item{cam}); n != 1 {
		t.Fatal("with the option off the recording must be taken")
	}
}

// TestReplaceDeadWanted: a wanted download that receives nothing for the set
// hours is dropped, its release refused, and the episode is missing again;
// time spent paused does not count.
func TestReplaceDeadWanted(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	d.opts.Settings.Set(wantedSettingKey, `[{"name":"Show","kind":"series","seasons":"1+"}]`)
	list := d.wantedList()
	w := list[0]
	hash := strings.Repeat("f", 40)
	d.recordWantedSeen(w, 1, 2)
	d.recordWantedGot(w, 1, 2, rss.Item{Title: "Show S01E02 1080p GRP"}, hash, false, "feed")
	view := torrentInfo{Hash: hash, Name: "Show.S01E02.1080p-GRP", State: "downloading", TotalDone: 10}
	setViews := func(v torrentInfo) {
		d.snapMu.Lock()
		d.snapshot = []torrentInfo{v}
		d.snapMu.Unlock()
	}
	setViews(view)
	t0 := time.Now()
	d.replaceDeadWanted(list, t0)
	// Paused for a day: the clock restarts when it runs again.
	view.State = "paused"
	setViews(view)
	d.replaceDeadWanted(list, t0.Add(20*time.Hour))
	view.State = "downloading"
	setViews(view)
	if n := d.replaceDeadWanted(list, t0.Add(21*time.Hour)); n != 0 {
		t.Fatal("time spent paused counted toward a dead download")
	}
	if n := d.replaceDeadWanted(list, t0.Add(21*time.Hour+wantedDeadHoursDefault*time.Hour)); n != 1 {
		t.Fatalf("replaced %d, want the download that has not moved", n)
	}
	// The test daemon has no engine: the removal is simulated on the list.
	d.snapMu.Lock()
	d.snapshot = nil
	d.snapMu.Unlock()
	if d.wantedTaken("Show", 1, 2) {
		t.Fatal("the episode must be missing again")
	}
	if missing := d.wantedMissing(w); len(missing) != 1 || missing[0].episode != 2 {
		t.Fatalf("missing = %+v", missing)
	}
	for _, title := range []string{"Show S01E02 1080p GRP", "Show.S01E02.1080p-GRP"} {
		if !d.wantedReleaseBlocked("Show", rss.Item{Title: title}) {
			t.Fatalf("%q must be refused", title)
		}
	}
	if !d.wantedReleaseBlocked("Show", rss.Item{Title: "x", Magnet: "magnet:?xt=urn:btih:" + hash}) {
		t.Fatal("the info-hash must be refused too")
	}
}

// TestNotAiredYetAndUpcoming: an episode airing in more than a day is not
// taken, and the coming list holds it.
func TestNotAiredYetAndUpcoming(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	d.opts.Settings.Set(metadataEpisodesKey, "true")
	d.opts.Settings.Set(wantedSettingKey, `[{"name":"Show","kind":"series","seasons":"1+"}]`)
	w := d.wantedList()[0]
	now := time.Now()
	d.saveWantedMetadata("Show", wantedMetadata{ID: 1, Episodes: []tvmaze.Episode{
		{ID: 11, Season: 1, Number: 1, AirStamp: now.Add(-48 * time.Hour).Format(time.RFC3339)},
		{ID: 12, Season: 1, Number: 2, Name: "Second", AirStamp: now.Add(72 * time.Hour).Format(time.RFC3339)},
		{ID: 13, Season: 1, Number: 3, AirStamp: now.Add(12 * time.Hour).Format(time.RFC3339)},
	}}, nil)
	if d.wantedNotAiredYet(w, 1, 1, now) || d.wantedNotAiredYet(w, 1, 3, now) {
		t.Fatal("an aired episode, or one within the margin, must be taken")
	}
	if !d.wantedNotAiredYet(w, 1, 2, now) {
		t.Fatal("an episode three days away must not be taken")
	}
	coming := d.wantedUpcoming(now, now.Add(wantedUpcomingDays*24*time.Hour))
	if len(coming) != 2 || coming[0].Episode != 3 || coming[1].Episode != 2 {
		t.Fatalf("coming = %+v", coming)
	}
	ics := wantedICS(coming, now)
	for _, want := range []string{"BEGIN:VCALENDAR\r\n", "SUMMARY:Show S01E02 - Second\r\n", "UID:gx-12@gx-torrent\r\n", "END:VCALENDAR\r\n"} {
		if !strings.Contains(ics, want) {
			t.Fatalf("calendar misses %q:\n%s", want, ics)
		}
	}
}

// TestICSFoldAndEscape: long lines are folded at 75 octets without splitting
// a character, and the text specials are escaped.
func TestICSFoldAndEscape(t *testing.T) {
	if got := icsEscape("a,b;c\\d\ne"); got != `a\,b\;c\\d\ne` {
		t.Fatalf("escape = %q", got)
	}
	long := "SUMMARY:" + strings.Repeat("è", 60)
	for i, part := range strings.Split(icsFold(long), "\r\n") {
		if len(part) > 75 {
			t.Fatalf("line %d is %d octets", i, len(part))
		}
	}
	if strings.ReplaceAll(icsFold(long), "\r\n ", "") != long {
		t.Fatal("unfolding does not give the original line back")
	}
}

// TestUIWantedGrabBooksTheRelease: a release taken by hand from the release
// list is added and booked for the title, even one its filters turn away; a
// release with no episode number is refused for a series.
func TestUIWantedGrabBooksTheRelease(t *testing.T) {
	d := feedDaemon(t, "")
	d.opts.Settings.Set(setupCompleteKey, "true")
	if err := d.saveWanted([]wantedEntry{{Name: "Show", Kind: "series", Seasons: "1+", Language: "ita"}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	grab := func(title, source string) map[string]any {
		t.Helper()
		resp, err := http.PostForm(srv.URL+"/ui/wanted-grab", url.Values{"index": {"0"}, "title": {title}, "source": {source}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	hash := strings.Repeat("1", 40)
	// English release, the title wants Italian: taken anyway, the operator chose it.
	if out := grab("Show S01E04 1080p ENG", "magnet:?xt=urn:btih:"+hash); out["ok"] != true {
		t.Fatalf("grab = %v", out)
	}
	if !d.wantedTaken("Show", 1, 4) {
		t.Fatal("the episode must be booked as taken")
	}
	if out := grab("Show complete collection", "magnet:?xt=urn:btih:"+strings.Repeat("2", 40)); out["ok"] == true {
		t.Fatal("a release with no episode number must be refused for a series")
	}
}

// TestWantedSourceWarning: with no feed and no indexer the page warns that the
// titles cannot be found; one feed is enough to drop the warning.
func TestWantedSourceWarning(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	if !strings.Contains(d.uiWantedSourceWarnHTML("en"), `id="wanted-no-source"`) {
		t.Fatal("no source configured: the warning must be shown")
	}
	d.opts.Settings.Set(feedsSettingKey, `[{"name":"f","url":"http://example.invalid/rss"}]`)
	if got := d.uiWantedSourceWarnHTML("en"); got != "" {
		t.Fatalf("with a feed the warning must go: %s", got)
	}
}
