package gextto

import (
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

func TestLogTextFormatsNumbersAndDurations(t *testing.T) {
	cases := map[string]string{
		logCount(3612):                              "3,612",
		logCount(int64(-1250000)):                   "-1,250,000",
		countLabel(1, "download", "downloads"):      "1 download",
		countLabel(5, "download", "downloads"):      "5 downloads",
		logPercent(9.02559980750084):                "9%",
		logPercent(99.57):                           "99.5%",
		logDuration(4*time.Minute + 17*time.Second): "4 minutes",
		logDuration(2*time.Hour + 34*time.Minute):   "2 hours 34 minutes",
		logDuration(6 * time.Hour):                  "6 hours",
		logDuration(3 * time.Second):                "3 seconds",
		logDuration(7 * 24 * time.Hour):             "7 days",
		logDuration(36 * time.Hour):                 "36 hours",
	}
	for got, want := range cases {
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestLogTargetReadsLikeAPerson(t *testing.T) {
	series := func(name string, season, episode int64, episodes ...int64) *models.Release {
		return &models.Release{Kind: "series", Series: &name, Season: &season, Episode: &episode, EpisodeRange: episodes}
	}
	year := int64(2021)
	cases := []struct {
		release *models.Release
		want    string
	}{
		{series("Silo", 3, 4, 4), "Silo S03E04"},
		{series("From", 1, 0, 0), "From season 1"},
		{series("Slow Horses", 1, 1, 1, 2, 3, 4, 5, 6), "Slow Horses S01E01-E06"},
		{&models.Release{Kind: "movie", Title: "Dune", Year: &year}, "Dune (2021)"},
	}
	for _, tc := range cases {
		if got := logTarget(tc.release); got != tc.want {
			t.Fatalf("logTarget = %q, want %q", got, tc.want)
		}
	}
	if got := friendlyQuality(models.Quality{Resolution: "2160p", Source: "webdl", IsDV: true, Language: "ita"}); got != "2160p WEB-DL Dolby Vision ITA" {
		t.Fatalf("friendlyQuality = %q", got)
	}
}

func TestEpisodeRangeLabelCompactsConsecutiveEpisodes(t *testing.T) {
	cases := []struct {
		episodes []int64
		want     string
	}{
		{[]int64{1, 2, 3, 5}, "S01E01–S01E03, S01E05"},
		{[]int64{2, 1, 2}, "S01E01–S01E02"},
		{[]int64{7}, "S01E07"},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := episodeRangeLabel(1, tc.episodes); got != tc.want {
			t.Fatalf("episodeRangeLabel(%v) = %q, want %q", tc.episodes, got, tc.want)
		}
	}
}

func TestMissingArchiveWarningIsNotRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Show - S01E01.mkv")
	if !missingArchiveWarnDue(path) {
		t.Fatal("the first vanished file must be reported")
	}
	if missingArchiveWarnDue(path) {
		t.Fatal("the same vanished file checked again must stay silent")
	}
}

func TestMetadataWaitTextIsReadable(t *testing.T) {
	got := tevMetadataWaitText("Star Trek: Starfleet Academy S01E09", 13*time.Hour, 0, 0)
	want := "⏳ Star Trek: Starfleet Academy S01E09 — still no file list after 13 hours (no peer has answered yet); retrying."
	if got != want {
		t.Fatalf("metadata wait = %q, want %q", got, want)
	}
	got = tevMetadataWaitText("Silo S01E01", 2*time.Hour, 3, 0)
	if !strings.Contains(got, "3 peers connected, nothing received yet") {
		t.Fatalf("metadata wait with peers = %q", got)
	}
	got = tevMetadataWaitText("Silo S01E01", 90*time.Minute, 1, 2048)
	if !strings.Contains(got, "1 peer connected, 2.0 KB received so far") {
		t.Fatalf("metadata wait with data = %q", got)
	}
}

func TestSearchProgressTextIsReadable(t *testing.T) {
	if got := searchProgressText(26, 104); got != "🔎 Searching: 25% done (26 of 104 titles)" {
		t.Fatalf("progress = %q", got)
	}
	if got := searchProgressText(1200, 2000); got != "🔎 Searching: 60% done (1,200 of 2,000 titles)" {
		t.Fatalf("progress with thousands = %q", got)
	}
}

func TestUpgradeSourceTextNamesTheLibraryCopy(t *testing.T) {
	series := "Criminal Record"
	season := int64(1)
	episode := int64(0)
	release := &models.Release{
		Kind: "series", Series: &series, Season: &season, Episode: &episode,
		EpisodeRange: []int64{1, 2, 3},
	}
	old := models.Quality{Resolution: "480p", Codec: "h264", Audio: "aac", Language: "ita"}
	index := &models.ArchiveQualityIndex{Best: map[[2]int64]models.ArchiveQuality{}}
	index.Best[[2]int64{1, 1}] = models.ArchiveQuality{Quality: old, Score: 125}
	index.Best[[2]int64{1, 2}] = models.ArchiveQuality{Quality: old, Score: 125}
	want := "S01E01–S01E02 480p h264 aac ITA (score 125), S01E03 missing from the library"
	if got := upgradeSourceText(index, release); got != want {
		t.Fatalf("upgradeSourceText = %q, want %q", got, want)
	}
}

func TestCycleReportTextIsReadable(t *testing.T) {
	stats := &models.CycleStats{Scraped: 3612, Candidates: 183, DownloadsStarted: 5, GapsFilled: 1}
	want := "📊 Search finished in 5 minutes: 3,612 releases checked, 183 matched your titles, 5 downloads started (5 upgrades; 1 of them fills a missing episode)"
	if got := cycleReportText("5 minutes", stats, 5, 0, cycleSkipCounts{}); got != want {
		t.Fatalf("report =\n %q\nwant\n %q", got, want)
	}
	stats = &models.CycleStats{Scraped: 10, Candidates: 0, Errors: 2}
	want = "📊 Search finished in 3 seconds: 10 releases checked, 0 matched your titles, nothing new to download; 2 problems (see the warnings above)"
	if got := cycleReportText("3 seconds", stats, 0, 0, cycleSkipCounts{}); got != want {
		t.Fatalf("report =\n %q\nwant\n %q", got, want)
	}
	stats = &models.CycleStats{Scraped: 6406, Candidates: 183}
	want = "📊 Search finished in 1 minute: 6,406 releases checked, 183 matched your titles, nothing new to download: 170 already in the library, 13 already downloading"
	if got := cycleReportText("1 minute", stats, 0, 0, cycleSkipCounts{InLibrary: 170, Downloading: 13}); got != want {
		t.Fatalf("report =\n %q\nwant\n %q", got, want)
	}
	stats = &models.CycleStats{Scraped: 100, Candidates: 4, DownloadsStarted: 1}
	want = "📊 Search finished in 1 minute: 100 releases checked, 4 matched your titles, 1 download started (1 new); the others: 2 already in the library, 1 waiting for a better version"
	if got := cycleReportText("1 minute", stats, 0, 1, cycleSkipCounts{InLibrary: 2, Waiting: 1}); got != want {
		t.Fatalf("report =\n %q\nwant\n %q", got, want)
	}
}

// A blocklisted release is logged only at DEBUG, so the summary names it
// instead of pointing at a line that is not there.
func TestCycleReportNamesBlocklistedReleases(t *testing.T) {
	var skips cycleSkipCounts
	skips.InLibrary = 3
	for _, target := range []string{"Series A S01E01", "Series A S01E01", "Series B S02E03", "Series C S01", "Series D S04"} {
		skips.addBlocklisted(target)
	}
	stats := &models.CycleStats{Scraped: 50, Candidates: 8}
	want := "📊 Search finished in 1 minute: 50 releases checked, 8 matched your titles, nothing new to download: 3 already in the library, 5 on the blocklist (Series A S01E01, Series B S02E03, Series C S01, …)"
	if got := cycleReportText("1 minute", stats, 0, 0, skips); got != want {
		t.Fatalf("report =\n %q\nwant\n %q", got, want)
	}
	if strings.Contains(want, "see above") {
		t.Fatal("blocklisted releases must not point at a log line that is only DEBUG")
	}
}

func TestHashFailuresAlertOnceAfterThreshold(t *testing.T) {
	hash := "ABCDEF0123456789abcdef0123456789abcdef01"
	alerts := 0
	for i := 0; i < hashFailureAlertThreshold*3; i++ {
		if _, alert := recordHashFailure(hash); alert {
			alerts++
		}
	}
	if alerts != 1 {
		t.Fatalf("alerts = %d, want exactly 1", alerts)
	}
	if _, alert := recordHashFailure("another-hash"); alert {
		t.Fatal("a single damaged piece must not alert")
	}
}

func TestTorrentErrorNoticeOncePerCooldown(t *testing.T) {
	hash := "1111111111111111111111111111111111111111"
	now := time.Now()
	if !recordTorrentErrorNotice(hash, "file_error", now) {
		t.Fatal("first error must be reported")
	}
	if recordTorrentErrorNotice(hash, "file_error", now.Add(time.Second)) {
		t.Fatal("a repeated error in the same burst must not be reported again")
	}
	if !recordTorrentErrorNotice(hash, "torrent_error", now.Add(time.Second)) {
		t.Fatal("a different kind of error must be reported")
	}
	if !recordTorrentErrorNotice(hash, "file_error", now.Add(torrentErrorNoticeCooldown+time.Second)) {
		t.Fatal("the error must be reported again after the cooldown")
	}
}

func TestComicPendingNoticeOncePerPost(t *testing.T) {
	url := "https://example.invalid/comic-pending-test"
	if !firstComicPendingNotice(url) {
		t.Fatal("first sighting must notify")
	}
	if firstComicPendingNotice(url) {
		t.Fatal("the next cycles must not notify again")
	}
}

func TestMediaInfoBackfillTextNamesTheFiles(t *testing.T) {
	got := mediaInfoBackfillText([]string{"Series A S01E01", "Series A S01E02", "Series B S03E04"}, 0, 0, 2)
	want := "🔬 Read the real quality of 3 library files (Series A S01E01, Series A S01E02, Series B S03E04): 2 files say more than their release names (codec, audio, HDR), and upgrades will be compared with what is really in the file"
	if got != want {
		t.Fatalf("got %q", got)
	}
	// Nothing new read: the line says so instead of repeating the purpose only.
	got = mediaInfoBackfillText([]string{"Series B S03E04"}, 0, 0, 0)
	if !strings.Contains(got, "it matches its release name") {
		t.Fatalf("got %q", got)
	}
	got = mediaInfoBackfillText([]string{"A", "B", "C", "D", "E", "F"}, 1, 2, 3)
	if !strings.Contains(got, "A, B, C, D and 2 more") || !strings.Contains(got, "1 file could not be read, 2 files are no longer on disk") ||
		!strings.Contains(got, "3 files say more than their release names") {
		t.Fatalf("got %q", got)
	}
	if mediaInfoBackfillText(nil, 0, 0, 0) != "" {
		t.Fatal("an empty run must not log")
	}
}

func TestMediaInfoMismatchTextNamesTheRecordedRelease(t *testing.T) {
	recorded := models.Quality{Resolution: "1080p", Codec: "h265", Audio: "ac3"}
	onDisk := models.Quality{Resolution: "480p", Codec: "h264", Audio: "aac"}
	got := mediaInfoMismatchText("Criminal Record S01E01", recorded, onDisk)
	want := "🔎 Criminal Record S01E01: the file on disk is 480p h264 aac, while the release was recorded as 1080p h265 ac3; using the file on disk"
	if got != want {
		t.Fatalf("mismatch = %q, want %q", got, want)
	}
	if got := mediaInfoMismatchText("Show S01E01", recorded, recorded); got != "" {
		t.Fatalf("equal qualities logged a mismatch: %q", got)
	}
	if got := mediaInfoMismatchText("Show S01E01", models.Quality{}, onDisk); got != "" {
		t.Fatalf("a title without quality logged a mismatch: %q", got)
	}
}

func TestSeedFinishedIsAnnouncedOnce(t *testing.T) {
	reason := "seed time reached"
	if got := seedFinishedLead("FBI.S07E11.mkv", &reason); got != "«FBI.S07E11.mkv» has finished seeding (seed time reached)" {
		t.Fatalf("first lead = %q", got)
	}
	if got := seedFinishedLead("FBI.S07E11.mkv", &reason); got != "«FBI.S07E11.mkv»" {
		t.Fatalf("second lead = %q, the end of seeding must be announced once", got)
	}
}

func TestBackupLogSummaryMentionsOnlyConfiguredSteps(t *testing.T) {
	steps := backupSteps{path: "/data/backups/b.zip", sizeBytes: 186974379, ftpHost: "192.168.1.119", ftpUploaded: true}
	got := backupLogSummary(steps, true, 0, "")
	want := "💾 Scheduled backup saved (178.3 MB): /data/backups/b.zip · FTP 192.168.1.119 ✓"
	if got != want {
		t.Fatalf("summary =\n %q\nwant\n %q", got, want)
	}
	failed := "denied"
	steps.cloudError = &failed
	got = backupLogSummary(steps, false, 2, "part 3/4: HTTP 413")
	if !strings.Contains(got, "cloud copy ✗") || !strings.Contains(got, "Telegram ✗") || strings.HasPrefix(got, "💾 Scheduled") {
		t.Fatalf("summary with failures = %q", got)
	}
}

func TestHousekeepingSummaryNamesWhatWasRemoved(t *testing.T) {
	params := DefaultHousekeepingParams()
	report := HousekeepingReport{
		OldCyclesRemoved:      3,
		StaleTorrentsRemoved:  8,
		SeenRemoved:           2,
		StaleProvidersRemoved: 1,
	}
	want := "14 old entries: 3 old search cycles, 8 failed torrents older than 7 days, " +
		"2 feed entries already seen older than 30 days and 1 indexer cooldown expired more than a week ago"
	if got := housekeepingSummary(&report, params); got != want {
		t.Fatalf("summary =\n %q\nwant\n %q", got, want)
	}
	single := HousekeepingReport{StaleTorrentsRemoved: 1}
	if got, want := housekeepingSummary(&single, params), "1 old entry: 1 failed torrent older than 7 days"; got != want {
		t.Fatalf("single summary = %q, want %q", got, want)
	}
	if got := housekeepingSummary(&HousekeepingReport{}, params); got != "" {
		t.Fatalf("summary of a cleanup that removed nothing = %q, want empty", got)
	}
}

func TestHousekeepingSummaryNamesStagedTorrents(t *testing.T) {
	report := HousekeepingReport{StagedTorrentsRemoved: 2}
	want := "2 old entries: 2 staged .torrent files older than 7 days"
	if got := housekeepingSummary(&report, DefaultHousekeepingParams()); got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

func TestTorznabShortReasonDropsTheURL(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "http://192.168.1.161:9118/api?t=tvsearch&apikey=secret", Err: io.EOF}
	if got := torznabShortReason(err); got != "connection closed by the indexer (EOF)" {
		t.Fatalf("reason = %q", got)
	}
	if got := torznabShortReason(errors.New("dial tcp: connection refused")); got != "dial tcp: connection refused" {
		t.Fatalf("reason = %q", got)
	}
}

func TestRenameRepairReportText(t *testing.T) {
	got := renameRepairReportText(37, 1234, 0, 0, 0, 0)
	want := "🗂 Library check: 37 series, 1,234 episodes — all correctly named, no inferior or duplicate copies"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = renameRepairReportText(37, 1200, 3, 1, 0, 0)
	want = "🗂 Library check: 37 series · 3 episodes renamed · 1 inferior copy removed"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestDedupeReleasesByHashKeepsFirstCopy(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
	releases := []models.Release{
		{Title: "feed", Magnet: magnet, Source: "TGx"},
		{Title: "no-hash"},
		{Title: "archive", Magnet: magnet + "&dn=other.name", Source: "archive:x"},
		{Title: "no-hash-2"},
	}
	got := dedupeReleasesByHash(releases)
	if len(got) != 3 || got[0].Title != "feed" || got[1].Title != "no-hash" || got[2].Title != "no-hash-2" {
		t.Fatalf("deduped = %+v", got)
	}
}

func TestRenameItemLogTextSaysWhatChanged(t *testing.T) {
	renamed := map[string]any{"season": int64(2), "episode": int64(8), "from": "/lib/Agenzia/S02/agenzia.s02e08.1080p.mkv", "to": "/lib/Agenzia/S02/Agenzia S02E08 - Titolo.mkv", "executed": true}
	want := "✏️ Agenzia S02E08 renamed: «agenzia.s02e08.1080p.mkv» → «Agenzia S02E08 - Titolo.mkv»"
	if got := renameItemLogText("Agenzia", renamed, ""); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	discarded := map[string]any{"season": int64(1), "episode": int64(3), "from": "/lib/X/S01/x.720p.mkv", "discarded": true}
	want = "🗑️ X S01E03: «x.720p.mkv» deleted — the library already has a better copy"
	if got := renameItemLogText("X", discarded, "delete"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := renameItemLogText("X", map[string]any{"from": "a", "error": "boom"}, ""); got != "" {
		t.Fatalf("failed item must not log, got %q", got)
	}
}

// TestCycleModeLabelNamesEveryKind: a full cycle must name the kinds it scans,
// so searching the log for "movie" shows the movie scan instead of the opaque
// "all titles" (which made it look like movies were never scanned).
func TestCycleModeLabelNamesEveryKind(t *testing.T) {
	cases := map[string]string{
		"series": "series only",
		"movies": "movies only",
		"comics": "comics only",
		"full":   "series, movies and comics",
		"":       "series, movies and comics",
	}
	for mode, want := range cases {
		if got := cycleModeLabel(mode); got != want {
			t.Fatalf("cycleModeLabel(%q) = %q, want %q", mode, got, want)
		}
	}
}

func TestIndexerTestTextIsASentence(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		indexer   string
		host      string
		reachable bool
		ok        bool
		status    int
		torznab   string
		want      string
	}{
		{
			name: "indexarr", kind: "indexarr", indexer: "indexarr", host: "192.168.1.161",
			reachable: true, ok: true, status: 200,
			want: "✅ The indexer «indexarr» at 192.168.1.161 answered the test (HTTP 200)",
		},
		{
			name: "custom manager", kind: "indexarr", indexer: "my arr", host: "nas",
			reachable: true, ok: true, status: 200,
			want: "✅ The indexer «my arr» (indexarr) at nas answered the test (HTTP 200)",
		},
		{
			name: "direct torznab", kind: "torznab", indexer: "mircrew", host: "192.168.1.161",
			reachable: true, ok: false, status: 200, torznab: "Torznab 100: invalid API key",
			want: "⚠️ The indexer «mircrew» at 192.168.1.161 answered the test with a Torznab error",
		},
		{
			name: "unreachable", kind: "jackett", indexer: "jackett", host: "nas",
			reachable: false, ok: false, status: 0,
			want: "⚠️ The indexer «jackett» at nas did not answer the test: the service is unreachable",
		},
		{
			name: "http error", kind: "prowlarr", indexer: "prowlarr", host: "nas",
			reachable: true, ok: false, status: 500,
			want: "⚠️ The indexer «prowlarr» at nas answered the test with HTTP 500",
		},
		{
			name: "no host", kind: "indexarr", indexer: "indexarr",
			reachable: true, ok: true, status: 200,
			want: "✅ The indexer «indexarr» answered the test (HTTP 200)",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got := indexerTestText(test.kind, test.indexer, test.host, test.reachable, test.ok, test.status, test.torznab)
			if got != test.want {
				t.Fatalf("indexerTestText = %q, want %q", got, test.want)
			}
			if strings.Contains(got, " · ") || strings.Contains(got, "kind:") || strings.Contains(got, "error:") {
				t.Fatalf("the line still carries internal fields: %q", got)
			}
		})
	}
}

func TestGxExitTextIsASentence(t *testing.T) {
	if got, want := gxExitText("exit status 2", 1, 10*time.Minute), "❌ gx-torrent stopped unexpectedly (exit status 2): Gextto restarts it"; got != want {
		t.Errorf("first stop = %q, want %q", got, want)
	}
	if got, want := gxExitText("exit status 2", 3, 10*time.Minute), "❌ gx-torrent stopped unexpectedly (exit status 2): Gextto restarts it; it has stopped 3 times in the last 10 minutes"; got != want {
		t.Errorf("third stop = %q, want %q", got, want)
	}
}

func TestRoutineSkipReasonKeepsBlocklistedCandidatesQuiet(t *testing.T) {
	for _, reason := range []string{"duplicate", "active_episode", "blocklisted"} {
		if !routineSkipReason(reason) {
			t.Errorf("routineSkipReason(%q) = false, want true", reason)
		}
	}
	for _, reason := range []string{"dead_swarm_empty", "dead_swarm_upgrade", "upgrades_disabled", "smart_episode", ""} {
		if routineSkipReason(reason) {
			t.Errorf("routineSkipReason(%q) = true, want false", reason)
		}
	}
}

func TestDetachRecoveryTextSaysWhatIsPendingAndWhatHappensNext(t *testing.T) {
	want := "⏳ 1 finished download could not be removed from the download list because gx-torrent did not answer; I will try again when it is back"
	if got := detachRecoveryText(1); got != want {
		t.Fatalf("single = %q, want %q", got, want)
	}
	if got := detachRecoveryText(5); !strings.Contains(got, "5 finished downloads") {
		t.Fatalf("plural = %q", got)
	}
	for _, got := range []string{detachRecoveryText(1), detachRecoveryText(5)} {
		if strings.Contains(got, "connection refused") || strings.Contains(got, " · ") {
			t.Fatalf("the line still carries the engine's technical detail: %q", got)
		}
	}
}

func TestDetachNoticeIsThrottledAcrossTicks(t *testing.T) {
	now := time.Now()
	detachRetryNotice.Lock()
	detachRetryNotice.last = time.Time{}
	detachRetryNotice.Unlock()
	if !detachRetryNoticeDue(now) {
		t.Fatal("the first failure must be reported")
	}
	for _, later := range []time.Time{now.Add(time.Second), now.Add(30 * time.Second), now.Add(4 * time.Minute)} {
		if detachRetryNoticeDue(later) {
			t.Fatalf("the same burst must stay quiet at %v", later)
		}
	}
	if !detachRetryNoticeDue(now.Add(detachRetryNoticeCooldown + time.Second)) {
		t.Fatal("a failure after the cooldown must be reported again")
	}
}

func TestDetachTextsNameTheFileAndExplainTheAction(t *testing.T) {
	name := "Series S01E01.mkv"
	cases := []struct {
		got  string
		want string
	}{
		{detachArchivedText(name), "✅ «Series S01E01.mkv» was removed from the download list: its file is already in the library and the download copy is gone"},
		{detachErrorText(name), "⏳ «Series S01E01.mkv» could not be removed from the download list after the restart; I will try again"},
		{renamedTorrentRemovalText(name), "⏳ «Series S01E01.mkv» is still in the download list after being renamed in the library; I will try again"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Fatalf("got %q, want %q", tc.got, tc.want)
		}
		if strings.Contains(tc.got, " · ") || strings.Contains(tc.got, "error:") {
			t.Fatalf("the line still carries internal fields: %q", tc.got)
		}
	}
}

func TestAmuleActionTextIsASentence(t *testing.T) {
	cases := map[string]string{
		"connect":           "aMule is connecting to eD2k and Kad",
		"disconnect":        "aMule is disconnecting from eD2k and Kad",
		"kad_start":         "aMule is starting Kad",
		"kad_stop":          "aMule is stopping Kad",
		"server_connect":    "aMule is connecting to an eD2k server",
		"server_disconnect": "aMule is disconnecting from the eD2k server",
		"servers_update":    "aMule is downloading the server list",
		"nodes_update":      "aMule is downloading the Kad nodes",
	}
	for action, want := range cases {
		if got := ed2kActionText(action); got != want {
			t.Errorf("ed2kActionText(%q) = %q, want %q", action, got, want)
		}
	}
	if got := ed2kActionText("something_else"); strings.Contains(got, "_") {
		t.Fatalf("an unknown command must not leak its internal name: %q", got)
	}
}

// The import line must not name the release again: the path already contains
// the series folder and the renamed file, and a third copy of the same title
// made the line hard to read.
func TestLibraryImportNamesTheFileOnce(t *testing.T) {
	captured := captureLog(t)
	path := filepath.Join(t.TempDir(), "Series A", "Series A - S01E02 - [WEB-DL][1080p].mkv")
	logLibraryImport(nil, "hash", 1_500_000_000, path, "", "", "", nil)
	out := captured.String()
	if count := strings.Count(out, "S01E02"); count != 1 {
		t.Fatalf("the episode is named %d times in the import line, want once:\n%s", count, out)
	}
	if !strings.Contains(out, "File added to the library") {
		t.Fatalf("the import line is missing:\n%s", out)
	}
}

// At the end of seeding the move into the library and its arrival used to be
// two lines about the same file, seconds apart: the import line now carries
// why seeding ended.
func TestLibraryImportAnnouncesTheEndOfSeeding(t *testing.T) {
	captured := captureLog(t)
	path := filepath.Join(t.TempDir(), "Series A", "Series A - S01E02 - [WEB-DL][1080p].mkv")
	logLibraryImport(nil, "hash", 1_500_000_000, path, "", "", "ratio and time reached", nil)
	out := captured.String()
	if !strings.Contains(out, "Seeding finished (ratio and time reached), file added to the library") {
		t.Fatalf("the import line does not say seeding finished:\n%s", out)
	}
	if count := strings.Count(out, "S01E02"); count != 1 {
		t.Fatalf("the episode is named %d times, want once:\n%s", count, out)
	}
}

func TestCutAtRuneKeepsWholeCharacters(t *testing.T) {
	name := strings.Repeat("a", 38) + "èè"
	got := shortTorrentName(name + " altro")
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if got != strings.Repeat("a", 38)+"…" {
		t.Fatalf("shortTorrentName = %q", got)
	}
	if cutAtRune("abc", 10) != "abc" || cutAtRune("abc", 0) != "" || cutAtRune("èa", 1) != "" {
		t.Fatal("cutAtRune edge cases")
	}
}

// A forced rename pass renames every file on purpose: the info log gets the
// summary of the series, not one line per file (a new naming pattern once
// wrote more than a thousand). A discarded file is still told one by one, and
// an ordinary pass keeps its per-file lines.
func TestForcedRenamePassLogsTheSummaryNotEveryFile(t *testing.T) {
	var captured strings.Builder
	logging.SetOutput(&captured)
	logging.SetLevel("info")
	defer func() {
		logging.SetOutput(os.Stdout)
		logging.SetLevel("info")
	}()
	items := func() []any {
		return []any{
			map[string]any{"season": int64(1), "episode": int64(2), "from": "/lib/Series A/old.name.mkv", "to": "/lib/Series A/Series A - S01E02.mkv"},
			map[string]any{"season": int64(1), "episode": int64(3), "from": "/lib/Series A/worse.copy.mkv", "discarded": true},
		}
	}
	pass := &seriesRenamePass{cfg: &Config{}, series: &SeriesConfig{Name: "Series A"}, execute: true, force: true, items: items()}
	pass.report(0)
	log := captured.String()
	if strings.Contains(log, "old.name.mkv") {
		t.Fatalf("a forced pass wrote a per-file rename line at info: %q", log)
	}
	if !strings.Contains(log, "worse.copy.mkv") {
		t.Fatalf("a discarded file was not told: %q", log)
	}
	if !strings.Contains(log, "1 file renamed") {
		t.Fatalf("the series summary is missing: %q", log)
	}

	captured.Reset()
	pass = &seriesRenamePass{cfg: &Config{}, series: &SeriesConfig{Name: "Series A"}, execute: true, items: items()}
	pass.report(0)
	if !strings.Contains(captured.String(), "old.name.mkv") {
		t.Fatalf("an ordinary pass lost its per-file rename line: %q", captured.String())
	}
}

// The completion line used to name the file twice: the title at the start and
// the whole file path in the download folder field.
func TestDownloadCompleteNamesTheFileOnce(t *testing.T) {
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "gextto.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	captured := captureLog(t)
	folder := filepath.Join(t.TempDir(), "downloads")
	path := filepath.Join(folder, "Series A - S03E06 - Il Titolo 1080p H265 ITA ENG - GROUP.mkv")
	title := "Series A"
	release := &models.Release{Title: filepath.Base(path), Kind: "series", Series: &title}
	tevLogDownloadComplete(db, &models.TorrentEvent{Hash: strings.Repeat("a", 40)}, release, path, 1_000_000_000)
	out := captured.String()
	if count := strings.Count(out, "Il Titolo"); count != 1 {
		t.Fatalf("the file is named %d times in the completion line, want once:\n%s", count, out)
	}
	if !strings.Contains(out, "«"+filepath.Base(path)+"» downloaded") || !strings.Contains(out, folder) {
		t.Fatalf("the line must open with the file name and give its folder:\n%s", out)
	}
}
