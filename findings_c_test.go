package gextto

// findings_c_test.go pins the fixes for findings C1–C11 of the December 2026
// code review (see /home/andres/ember-gextto.md): stuck library moves,
// manual-archive overwrites and swallowed outcomes, interrupted eD2k adds,
// stranded eD2k completions, seed-limit probe/retry backoff, the per-pass
// watched cache, a stopped integrity decode, pack-removal backoff, pack
// staging validation and watched-folder bookkeeping.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/amule/amuletest"
	"github.com/buzzqw/gextto/internal/models"
)

// C1: a destination that validation refuses at completion time (here: inside
// the source tree) must clear the move request and schedule a retry, exactly
// like a failed engine move, instead of stranding the torrent forever.
func TestLibraryMoveValidationFailureSchedulesRetry(t *testing.T) {
	e := newBehaviourEnv(t)
	release := &models.Release{Title: "Example.Movie.1999.1080p.WEB.H264-GROUP", Kind: "movie"}
	event := models.TorrentEvent{Kind: "torrent_finished", Hash: behaviourHash, Name: e.name, SavePath: e.downloads}
	insideSource := filepath.Join(e.downloads, "library-inside-source")
	processed, err := tevRequestLibraryMove(e.cfg, e.session, e.moves, e.retries, &event, release, e.downloads, insideSource)
	if err != nil {
		t.Fatalf("validation failure must be absorbed like a failed move, got %v", err)
	}
	if processed {
		t.Fatal("a refused move must not report the download processed")
	}
	if _, ok := e.moves[behaviourHash]; ok {
		t.Fatal("the move request marker was left behind: completion recovery would skip this torrent forever")
	}
	retry, ok := e.retries[behaviourHash]
	if !ok {
		t.Fatal("no retry was scheduled for the refused move")
	}
	if retry.destination == "" || !retry.nextAttempt.After(time.Now().Add(-time.Second)) {
		t.Fatalf("retry = %+v, want a fallback destination with a future attempt", retry)
	}
	if e.session.moves != 0 {
		t.Fatalf("the engine was asked to move into a refused destination %d times", e.session.moves)
	}
}

// C2: a manual archive must never overwrite an existing destination file.
func TestArchiveAndRemoveTorrentRefusesToOverwriteExistingFile(t *testing.T) {
	p := newEpisodeEnv(t)
	// A same-named file already sits in the library folder.
	existing := filepath.Join(p.library, p.name)
	writeVideo(t, existing, 9000)
	engine := &mockTorrentEngine{
		torrents: p.session.list,
		removed:  map[string]bool{},
		paused:   map[string]bool{},
	}
	state := &AppState{torrent_engine: engine, db: p.db}
	ok, err := ArchiveAndRemoveTorrent(state, p.cfg, episodeHash)
	if ok || err == nil {
		t.Fatalf("archive over an existing file = %v, %v; want a refusal", ok, err)
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want the destination-already-exists refusal", err)
	}
	if got, statErr := os.Stat(existing); statErr != nil || got.Size() == 5000 {
		t.Fatalf("the existing library file was overwritten: size=%v err=%v", got, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(p.downloads, p.name)); statErr != nil {
		t.Fatalf("the source file should stay put after a refusal: %v", statErr)
	}
	if _, removed := engine.removed[episodeHash]; removed {
		t.Fatal("the torrent was removed although the archive was refused")
	}
}

// C9 (single): when the completion gates discard the release, the manual
// archive must report the discard instead of removing the torrent and
// returning success.
func TestArchiveAndRemoveTorrentDiscardedReleaseIsNotSuccess(t *testing.T) {
	p := newEpisodeEnv(t)
	better := filepath.Join(p.library, "Series.A.S01E03.2160p.BluRay.REMUX.HDR.DTS-HD.MA.5.1-GROUP.mkv")
	writeVideo(t, better, 9000)
	engine := &mockTorrentEngine{
		torrents: p.session.list,
		removed:  map[string]bool{},
		paused:   map[string]bool{},
	}
	state := &AppState{torrent_engine: engine, db: p.db}
	ok, err := ArchiveAndRemoveTorrent(state, p.cfg, episodeHash)
	if ok || err == nil {
		t.Fatalf("archive of a discarded release = %v, %v; want failure", ok, err)
	}
	if _, statErr := os.Stat(better); statErr != nil {
		t.Fatalf("the better library copy left the library: %v", statErr)
	}
	status, _ := p.db.TorrentStatus(episodeHash)
	if status == nil || *status != "error" {
		t.Fatalf("status = %v, want error for a discarded release", status)
	}
}

// C9 (pack): a manual pack archive with every episode discarded goes through
// the same rejection as the automatic path (upgrade restored / release
// rolled back, error marked) and reports failure.
func TestArchiveAndRemoveTorrentDiscardedPackRestoresUpgrade(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	archiveDir := filepath.Join(root, "archive", "TestShow")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A better copy of the only packed episode is already in the library.
	writeVideo(t, filepath.Join(archiveDir, "TestShow.S01E01.2160p.BluRay.REMUX.HDR-GROUP.mkv"), 9000)

	db, err := OpenDatabase(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sName, s1 := "TestShow", int64(1)
	hash := "9999888877776666555544443333222211110000"
	rel := models.Release{
		Kind: "series", Series: &sName, Season: &s1, IsPack: true,
		Title:     "TestShow.S01.1080p.WEB.H264-GROUP",
		Quality:   ParseQuality("TestShow.S01.1080p.WEB.H264-GROUP"),
		SizeBytes: 5000,
		Magnet:    "magnet:?xt=urn:btih:" + hash,
	}
	if err := db.RegisterTorrentScored(&rel, 1000); err != nil {
		t.Fatal(err)
	}
	name := "TestShow.S01E01.1080p.WEB.H264-GROUP.mkv"
	packDir := filepath.Join(downloadDir, "TestShow.S01.pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeVideo(t, filepath.Join(packDir, name), 5000)
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{{
			Hash: hash, Name: "TestShow.S01.pack", SavePath: downloadDir, State: "seeding",
			Progress: 100, TotalSize: 5000, TotalDone: 5000, HasMetadata: true,
		}},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	state := &AppState{torrent_engine: engine, db: db}
	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir
	// The default is relative to the working directory: the refused pack would
	// stay in the checkout.
	trash := t.TempDir()
	cfg.TrashPath = &trash
	cfg.Series = append(cfg.Series, SeriesConfig{Name: "TestShow", Enabled: true, ArchivePath: archiveDir})

	ok, err := ArchiveAndRemoveTorrent(state, &cfg, hash)
	if ok || err == nil {
		t.Fatalf("archive of a fully discarded pack = %v, %v; want failure", ok, err)
	}
	status, _ := db.TorrentStatus(hash)
	if status == nil || *status != "error" {
		t.Fatalf("status = %v, want error after the pack rejection", status)
	}
}

// C3: an interrupted eD2k add is resolved against aMule's queue.
const (
	ed2kIntentHash = "0123456789abcdef0123456789abcdef"
	ed2kIntentLink = "ed2k://|file|Example.S01E01.1080p.mkv|12345|0123456789abcdef0123456789abcdef|/"
)

func ed2kIntentRelease() models.Release {
	release := testRelease()
	release.Magnet = ""
	release.Ed2kLink = ed2kIntentLink
	return release
}

func TestRecoverInterruptedEd2kAdds(t *testing.T) {
	stubPresence := func(present, known bool) func() {
		previous := ed2kPresenceKnown
		ed2kPresenceKnown = func(*Config, string) (bool, bool) { return present, known }
		return func() { ed2kPresenceKnown = previous }
	}
	for name, tc := range map[string]struct {
		present, known bool
		committed      bool
		wantMeta       bool
		wantPlace      bool
		wantIntent     bool
	}{
		"queued and committed":           {present: true, known: true, committed: true, wantMeta: true, wantPlace: true},
		"queued, never committed":        {present: true, known: true},
		"absent known, committed":        {present: false, known: true, committed: true},
		"aMule unreachable, committed":   {present: false, known: false, committed: true, wantPlace: true, wantIntent: true},
		"aMule unreachable, uncommitted": {present: false, known: false, wantIntent: true},
	} {
		t.Run(name, func(t *testing.T) {
			defer stubPresence(tc.present, tc.known)()
			db := newTestDB(t)
			release := ed2kIntentRelease()
			score := release.Quality.Score()
			if err := db.BeginTorrentAdd(&release, score); err != nil {
				t.Fatal(err)
			}
			if tc.committed {
				if ok, reason, err := commitTestRelease(db, &release)(); err != nil || !ok {
					t.Fatalf("commit: %v %q %v", ok, reason, err)
				}
			}
			engine := &mockTorrentEngine{}
			if _, err := recoverInterruptedAdds(db, engine, nil, true, time.Now().Add(time.Second), nil); err != nil {
				t.Fatal(err)
			}
			hasMeta, err := db.hasTorrentMetaRow(ed2kIntentHash)
			if err != nil {
				t.Fatal(err)
			}
			if hasMeta != tc.wantMeta {
				t.Errorf("torrent_meta row=%v, want %v", hasMeta, tc.wantMeta)
			}
			hasPlace, err := db.hasReleasePlaceholder(ed2kIntentHash)
			if err != nil {
				t.Fatal(err)
			}
			if hasPlace != tc.wantPlace {
				t.Errorf("placeholder=%v, want %v", hasPlace, tc.wantPlace)
			}
			if got := intentCount(t, db) == 1; got != tc.wantIntent {
				t.Errorf("intent kept=%v, want %v", got, tc.wantIntent)
			}
			if len(engine.removed) != 0 {
				t.Errorf("an eD2k file must not be withdrawn from the torrent engine: %v", engine.removed)
			}
		})
	}
}

// C4: a queued eD2k completion that is still pending (its import failed
// transiently) is reported again after the retry interval, and stops being
// reported once it is no longer pending.
func TestEd2kSessionReReportsPendingQueueCompletion(t *testing.T) {
	core, cfg := ed2kTestCore(t, nil)
	incoming := t.TempDir()
	core.Incoming = incoming
	const hash = "dddddddddddddddddddddddddddddddd"
	writeFile(t, filepath.Join(incoming, "Pending Show S01E01.mkv"), make([]byte, 100))
	core.SetDownloads([]amuletest.File{{Hash: hash, Name: "Pending Show S01E01.mkv", Size: 100, Done: 100, Status: 9}})
	pending := []string{hash}
	session := ed2kSession{cfg: cfg, pending: func() ([]string, error) { return pending, nil }}
	ed2kEventsMu.Lock()
	ed2kLastStatus = map[string]bool{}
	ed2kReported = map[string]time.Time{}
	ed2kEventsKey = ""
	ed2kLastPoll = time.Time{}
	ed2kEventsMu.Unlock()
	poll := func() []models.TorrentEvent {
		ed2kEventsMu.Lock()
		ed2kLastPoll = time.Time{}
		ed2kEventsMu.Unlock()
		ed2kForgetQueue()
		return session.PollEvents()
	}
	if events := poll(); len(events) != 1 {
		t.Fatalf("first completion poll = %+v, want one event", events)
	}
	if again := poll(); len(again) != 0 {
		t.Fatalf("completion re-reported at once: %+v", again)
	}
	// The import failed transiently: the download is still pending, and
	// after the retry interval the completion is reported again.
	ed2kEventsMu.Lock()
	ed2kReported[hash] = time.Now().Add(-ed2kReportRetry - time.Minute)
	ed2kEventsMu.Unlock()
	if events := poll(); len(events) != 1 || events[0].Hash != hash {
		t.Fatalf("pending completion after the retry interval = %+v, want one event", events)
	}
	// Once imported it is no longer pending: never reported again.
	pending = nil
	ed2kEventsMu.Lock()
	ed2kReported[hash] = time.Now().Add(-ed2kReportRetry - time.Minute)
	ed2kEventsMu.Unlock()
	if again := poll(); len(again) != 0 {
		t.Fatalf("a completion no longer pending was reported: %+v", again)
	}
}

// C5 (probe): a hung destination probe is single-flight per destination.
func TestValidateDestinationProbeIsSingleFlight(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	previousProbe, previousTimeout := destinationWritable, destinationProbeTimeout
	destinationWritable = func(string) error {
		calls.Add(1)
		<-release
		return nil
	}
	destinationProbeTimeout = 20 * time.Millisecond
	t.Cleanup(func() {
		destinationWritable = previousProbe
		destinationProbeTimeout = previousTimeout
		close(release)
	})
	dest := t.TempDir()
	err := ValidateDestination(dest)
	if err == nil || !strings.Contains(err.Error(), "did not respond within") {
		t.Fatalf("a hung probe = %v, want a timeout report", err)
	}
	started := time.Now()
	err = ValidateDestination(dest)
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("a second probe against a hung destination = %v, want an in-progress report, not a timeout", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the second probe waited %s instead of failing fast", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe ran %d times, want exactly one in-flight probe", got)
	}
}

// failingMoveSession refuses every storage move.
type failingMoveSession struct {
	stubTorrentSession
	moves int
	err   error
}

func (s *failingMoveSession) MoveStorage(string, string) (bool, error) {
	s.moves++
	return false, s.err
}

// C5 (seed limit): a failed post-seed archive move schedules the shared
// backoff retry instead of being retried silently on every tick.
func TestArchiveAfterSeedFailureBacksOff(t *testing.T) {
	root := t.TempDir()
	db, err := OpenDatabase(filepath.Join(root, "gextto.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	downloads := filepath.Join(root, "downloads")
	library := filepath.Join(root, "library")
	for _, dir := range []string{downloads, library} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	show, season, episode := "Show", int64(1), int64(1)
	release := &models.Release{
		Title: "Show.S01E01.1080p", Magnet: "magnet:?xt=urn:btih:" + seedTestHash,
		Kind: "series", Series: &show, Season: &season, Episode: &episode,
	}
	if err := db.RegisterTorrentScored(release, 100); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Settings = map[string]string{}
	cfg.DownloadDir = downloads
	cfg.Series = []SeriesConfig{{Name: "Show", ArchivePath: library, Enabled: true}}
	view := &models.TorrentView{Hash: seedTestHash, Name: "Show.S01E01.1080p.mkv", SavePath: downloads, State: "paused", Progress: 100, TotalSize: 5, TotalDone: 5}
	session := &failingMoveSession{err: errors.New("destination unreachable")}
	postSeed := map[string]struct{}{}
	retries := map[string]StorageMoveRetry{}
	reason := "ratio reached"
	if !tevArchiveAfterSeed(&cfg, session, db, postSeed, retries, view, &reason) {
		t.Fatal("a failed archive move must be handled as a scheduled retry")
	}
	if session.moves != 1 {
		t.Fatalf("MoveStorage called %d times, want 1", session.moves)
	}
	retry, ok := retries[seedTestHash]
	if !ok || !retry.postSeed || !retry.nextAttempt.After(time.Now()) {
		t.Fatalf("retry = %+v ok=%v, want a future post-seed backoff entry", retry, ok)
	}
	// The next tick must wait for the backoff, not move again.
	if tevArchiveAfterSeed(&cfg, session, db, postSeed, retries, view, &reason) {
		t.Fatal("the archive was attempted again while its retry is backing off")
	}
	if session.moves != 1 {
		t.Fatalf("MoveStorage called %d times on the next tick, want still 1", session.moves)
	}
}

// C5 (relocate): a refused post-seed relocation destination schedules the
// backoff retry once instead of probing on every tick.
func TestPostSeedRelocateValidationFailureBacksOff(t *testing.T) {
	root := t.TempDir()
	db, err := OpenDatabase(filepath.Join(root, "gextto.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tempDir := filepath.Join(root, "temp")
	downloads := filepath.Join(root, "downloads")
	for _, dir := range []string{tempDir, downloads} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var probes atomic.Int32
	previousProbe := destinationWritable
	destinationWritable = func(string) error {
		probes.Add(1)
		return errors.New("destination unreachable")
	}
	t.Cleanup(func() { destinationWritable = previousProbe })

	cfg := DefaultConfig()
	cfg.Settings = map[string]string{}
	cfg.DownloadDir = downloads
	cfg.DownloadTempDir = &tempDir
	view := &models.TorrentView{Hash: seedTestHash, Name: "Show.S01E01.1080p.mkv", SavePath: tempDir, State: "paused", Progress: 100, TotalSize: 5, TotalDone: 5}
	session := &stubTorrentSession{}
	postSeed := map[string]struct{}{}
	retries := map[string]StorageMoveRetry{}
	reason := "ratio reached"
	if !tevPostSeedRelocate(&cfg, session, db, view, postSeed, retries, &reason) {
		t.Fatal("a refused relocation must be handled as a scheduled retry")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("destination probed %d times, want 1", got)
	}
	retry, ok := retries[seedTestHash]
	if !ok || !retry.postSeed || !retry.nextAttempt.After(time.Now()) {
		t.Fatalf("retry = %+v ok=%v, want a future post-seed backoff entry", retry, ok)
	}
	if !tevPostSeedRelocate(&cfg, session, db, view, postSeed, retries, &reason) {
		t.Fatal("a backing-off relocation must report itself handled")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("destination probed %d times on the next tick, want still 1", got)
	}
}

// C6: the watched set is loaded once per pass, not once per candidate.
func TestWatchedKeysLoadedOncePerPass(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Settings = map[string]string{watchedSuppressionKey: "true"}
	show, season, episode := "Example", int64(1), int64(1)
	watchedRelease := &models.Release{Kind: "series", Series: &show, Season: &season, Episode: &episode, Title: "Example.S01E01"}
	other := &models.Release{Kind: "series", Series: &show, Season: &season, Episode: int64Ptr(2), Title: "Example.S01E02"}
	calls := 0
	previous := loadWatchedKeys
	loadWatchedKeys = func(context.Context, *Config) (map[string]bool, error) {
		calls++
		return map[string]bool{watchedReleaseKey(watchedRelease): true}, nil
	}
	t.Cleanup(func() { loadWatchedKeys = previous })

	pass := &candidatePass{cfg: &cfg}
	first := &candidateRun{p: pass, ctx: context.Background()}
	second := &candidateRun{p: pass, ctx: context.Background()}
	if !first.alreadyWatched(watchedRelease) {
		t.Fatal("a watched release was not recognised")
	}
	if second.alreadyWatched(other) {
		t.Fatal("an unwatched release was recognised as watched")
	}
	if !second.alreadyWatched(watchedRelease) {
		t.Fatal("a watched release was not recognised on the second candidate")
	}
	if calls != 1 {
		t.Fatalf("media servers asked %d times in one pass, want 1", calls)
	}
	// A new pass asks again: the cache is per pass, not global.
	next := &candidatePass{cfg: &cfg}
	(&candidateRun{p: next, ctx: context.Background()}).alreadyWatched(watchedRelease)
	if calls != 2 {
		t.Fatalf("media servers asked %d times after a new pass, want 2", calls)
	}
}

// C8: removing an already-blocklisted mismatched pack backs off per hash
// instead of retrying silently every tick.
type failingRemoveSession struct {
	stubTorrentSession
	removeCalls int
}

func (s *failingRemoveSession) Remove(string, bool) (bool, error) {
	s.removeCalls++
	return false, errors.New("the engine is busy")
}

func TestBlocklistedPackRemovalFailureBacksOff(t *testing.T) {
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "gextto.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash := "0123456789abcdef0123456789abcdef01234567"
	release := ParseRelease("Slow.Horses.S06E01-06.1080p.WEB-DL.ITA", "magnet:?xt=urn:btih:"+hash, "test")
	if release == nil || !release.IsPack {
		t.Fatalf("release = %#v, want a season pack", release)
	}
	if err := db.RegisterTorrentScored(release, 0); err != nil {
		t.Fatal(err)
	}
	session := &failingRemoveSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{
		{Hash: hash, Name: "Slow Horses S05e01-06 (1080p Ita Eng Spa h265 10bit SubS)"},
	}}}
	checked := map[string]packIdentityCheck{}
	// First tick: blocklist and try to remove (fails).
	RejectActivePackIdentityMismatches(session, db, checked)
	// Second tick: already blocklisted, removal fails again and backs off.
	RejectActivePackIdentityMismatches(session, db, checked)
	if got := session.removeCalls; got != 2 {
		t.Fatalf("remove called %d times in two ticks, want 2", got)
	}
	entry, ok := checked[hash]
	if !ok || !entry.removeRetry || !entry.until.After(time.Now()) {
		t.Fatalf("backoff entry = %+v ok=%v, want a future removeRetry marker", entry, ok)
	}
	// Third tick inside the window: no further removal attempt.
	RejectActivePackIdentityMismatches(session, db, checked)
	if got := session.removeCalls; got != 2 {
		t.Fatalf("remove called %d times inside the backoff window, want still 2", got)
	}
}

// C10: an existing pack target is reused only when it is provably the same
// file (hash-identical contents); a same-size file with different content is
// no longer kept in place of the payload: the validated payload replaces it.
// The source is validated before any of this, so a broken payload touches
// nothing.
func TestStagePackFileExistingTargetMustMatchPayload(t *testing.T) {
	root := t.TempDir()
	sourceDir := filepath.Join(root, "source")
	destination := filepath.Join(root, "destination")
	for _, dir := range []string{sourceDir, destination} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "Series.A.S01E01.1080p.WEB.H264-GROUP.mkv"
	source := filepath.Join(sourceDir, name)
	writeVideo(t, source, 5000)
	target := filepath.Join(destination, name)
	targetContent := append([]byte("\x1a\x45\xdf\xa3 different "), []byte(strings.Repeat("x", 5000))...)
	// Same length as the payload but a different (still valid) file.
	payload, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	sameSize := make([]byte, len(payload))
	copy(sameSize, payload)
	copy(sameSize[10:], targetContent[10:])
	if err := os.WriteFile(target, sameSize, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	season, episode := int64(1), int64(1)
	file := PackSourceFile{Path: source, Season: season, Episode: episode}
	placed, ok, err := StagePackFile(&file, sourceDir, destination, nil, &cfg, models.Quality{})
	if err != nil || !ok || placed != target {
		t.Fatalf("stage = %q, %v, %v", placed, ok, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(payload) {
		t.Fatalf("a same-size different-content target kept its content instead of the payload (err=%v)", err)
	}
	// A different-sized namesake is not reused either: the payload is copied over it.
	// Unlink first: the stage above may have hardlinked the target to the
	// payload, and writing through the link would truncate the source too.
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	placed, ok, err = StagePackFile(&file, sourceDir, destination, nil, &cfg, models.Quality{})
	if err != nil || !ok {
		t.Fatalf("stage over a short namesake = %q, %v, %v", placed, ok, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(payload) {
		t.Fatalf("a different-sized namesake kept its content (err=%v)", err)
	}
	// Identical contents are reused without rewriting the target: its
	// modification time survives a second stage.
	oldTime := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(target, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	placed, ok, err = StagePackFile(&file, sourceDir, destination, nil, &cfg, models.Quality{})
	if err != nil || !ok || placed != target {
		t.Fatalf("stage over an identical target = %q, %v, %v", placed, ok, err)
	}
	if info, err := os.Stat(target); err != nil || info.ModTime().Unix() != oldTime.Unix() {
		t.Fatalf("an identical target was rewritten instead of reused: %v (err=%v)", info, err)
	}
	// A broken payload is refused before the target is even considered: the
	// existing library file stays exactly as it was.
	brokenSource := filepath.Join(sourceDir, "broken")
	if err := os.MkdirAll(brokenSource, 0o755); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(brokenSource, name)
	if err := os.WriteFile(broken, make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenFile := PackSourceFile{Path: broken, Season: season, Episode: episode}
	placed, ok, err = StagePackFile(&brokenFile, brokenSource, destination, nil, &cfg, models.Quality{})
	if err != nil || ok || placed != "" {
		t.Fatalf("stage of a broken payload = %q, %v, %v; want a skip", placed, ok, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(payload) {
		t.Fatalf("a broken payload touched the library target (err=%v)", err)
	}
	// No deterministic staging file is left behind.
	if _, err := os.Stat(filepath.Join(destination, name+".gextto-part")); !os.IsNotExist(err) {
		t.Fatalf("the deterministic staging name still exists: %v", err)
	}
}

// C11: the duplicate branch marks the file processed, and trimming evicts
// one entry at a time instead of clearing the whole map.
func TestWatchedDuplicateOutcomeMarksProcessed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Show.S01E01.torrent")
	if err := os.WriteFile(path, []byte("torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := WatchedFolder{Path: dir, Enabled: true}
	key := bgWatchedKey{path: path, length: 7, modified: 1}
	processed := map[bgWatchedKey]struct{}{}
	failures := map[string]bgWatchedFailure{path: {attempts: 2}}
	watchedRecordAddOutcome(folder, path, path, key, bgWatchedSignature{length: 7, modified: 1}, false, nil, time.Now(), processed, failures)
	if _, ok := processed[key]; !ok {
		t.Fatal("an already-in-session file was not marked processed: it would be re-added on every poll")
	}
	if _, ok := failures[path]; ok {
		t.Fatal("a failure entry survived a duplicate outcome")
	}
	if _, err := os.Stat(path + ".torrent.imported"); err != nil {
		if _, err := os.Stat(strings.TrimSuffix(path, ".torrent") + ".torrent.imported"); err != nil {
			t.Fatalf("the duplicate file was not consumed: %v", err)
		}
	}
	// A real failure still schedules its backoff and marks nothing.
	failures = map[string]bgWatchedFailure{}
	processed = map[bgWatchedKey]struct{}{}
	watchedRecordAddOutcome(folder, path, path, key, bgWatchedSignature{}, false, errors.New("engine down"), time.Now(), processed, failures)
	if _, ok := processed[key]; ok {
		t.Fatal("a failed add was marked processed")
	}
	if _, ok := failures[path]; !ok {
		t.Fatal("a failed add scheduled no retry")
	}
}

func TestTrimWatchedMapEvictsPerEntry(t *testing.T) {
	entries := make(map[string]int, 5000)
	for i := range 5000 {
		entries[string(rune(i))+string(rune(i*7))] = i
	}
	trimWatchedMap(entries, 4096)
	if len(entries) != 4096 {
		t.Fatalf("len = %d, want 4096 after trimming 5000 entries one at a time", len(entries))
	}
	trimWatchedMap(entries, 4096)
	if len(entries) != 4096 {
		t.Fatalf("len = %d after a no-op trim, want 4096 (kept entries must survive)", len(entries))
	}
	// A negative limit trims nothing instead of looping forever.
	trimWatchedMap(entries, -1)
	if len(entries) != 4096 {
		t.Fatalf("len = %d after a negative-limit trim, want 4096 unchanged", len(entries))
	}
}

// C2/C10 (pack): with a library snapshot, a payload that differs from an
// existing target is staged under a hidden name beside it, never over it.
// The pack gates then decide: a discarded episode leaves the library copy
// untouched and no staging file behind, and promotion (the gates having
// accepted) is what replaces the old copy.
func TestStagePackFileStagedBesideExistingTargetUntilGatesPass(t *testing.T) {
	root := t.TempDir()
	sourceDir := filepath.Join(root, "source")
	destination := filepath.Join(root, "destination")
	trash := filepath.Join(root, "trash")
	for _, dir := range []string{sourceDir, destination, trash} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "Series.A.S01E01.1080p.WEB.H264-GROUP.mkv"
	source := filepath.Join(sourceDir, name)
	writeVideo(t, source, 1000)
	target := filepath.Join(destination, name)
	writeVideo(t, target, 9000)
	existingContent, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.TrashPath = &trash
	cfg.RenameEpisodes = false
	season, episode := int64(1), int64(1)
	file := PackSourceFile{Path: source, Season: season, Episode: episode}
	// An empty (non-nil) snapshot: the destination held nothing when the
	// caller enumerated it, so the staging gates see no existing episode.
	placed, ok, err := StagePackFile(&file, sourceDir, destination, []string{}, &cfg, models.Quality{})
	if err != nil || !ok {
		t.Fatalf("stage = %q, %v, %v", placed, ok, err)
	}
	if placed == target || filepath.Dir(placed) != destination {
		t.Fatalf("placed = %q, want a staging file inside the destination, not the target %q", placed, target)
	}
	if _, isStaging := packStagingTarget(placed); !isStaging {
		t.Fatalf("placed = %q, want a hidden staging name", placed)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(existingContent) {
		t.Fatalf("staging replaced the library target before the gates ran (err=%v)", err)
	}
	payload, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(placed); err != nil || string(got) != string(payload) {
		t.Fatalf("the staging file does not hold the payload (err=%v)", err)
	}
	// The gates discard this smaller equal-quality copy: the library file
	// survives byte for byte and no staging file is left behind.
	show := "Series A"
	release := &models.Release{Kind: "series", Series: &show, Season: &season, IsPack: true,
		Title: "Series A S01", Quality: ParseQuality(name)}
	processed, err := ProcessPackFiles(context.Background(), []PackInput{{Path: placed, Source: file}}, release, &cfg, nil)
	if err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(processed) != 1 || !processed[0].Discarded {
		t.Fatalf("processed = %+v, want the episode discarded", processed)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(existingContent) {
		t.Fatalf("a discarded episode destroyed the library copy (err=%v)", err)
	}
	if _, err := os.Stat(placed); !os.IsNotExist(err) {
		t.Fatalf("the staging file was left in the library: %v", err)
	}
	// Once the gates have accepted an episode, promotion replaces the old
	// copy with the staged payload.
	staged := filepath.Join(destination, ".Series.A.S01E01.1080p.WEB.H264-GROUP.gextto-staging-deadbeef.mkv")
	if err := os.WriteFile(staged, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	promoted, err := promoteStagedPackFile(staged, target, &cfg)
	if err != nil || promoted != target {
		t.Fatalf("promote = %q, %v", promoted, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(payload) {
		t.Fatalf("the promoted payload did not replace the old copy (err=%v)", err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("the staging file survived promotion: %v", err)
	}
}

// C1 (degenerate): when the fallback destination is the folder the files
// already sit in, scheduling a retry would loop forever (the retry sweep
// deletes SamePath entries and recovery re-enters this branch). Nothing is
// scheduled.
func TestLibraryMoveDegenerateFallbackIsNotScheduled(t *testing.T) {
	e := newBehaviourEnv(t)
	e.cfg.ArchiveRoot = nil
	e.cfg.DownloadDir = e.downloads
	release := &models.Release{Title: "Example.Movie.1999.1080p.WEB.H264-GROUP", Kind: "movie"}
	event := models.TorrentEvent{Kind: "torrent_finished", Hash: behaviourHash, Name: e.name, SavePath: e.downloads}
	insideSource := filepath.Join(e.downloads, "library-inside-source")
	processed, err := tevRequestLibraryMove(e.cfg, e.session, e.moves, e.retries, &event, release, e.downloads, insideSource)
	if err != nil || processed {
		t.Fatalf("degenerate move = %v, %v; want an absorbed refusal", processed, err)
	}
	if _, ok := e.moves[behaviourHash]; ok {
		t.Fatal("the move request marker was left behind")
	}
	if len(e.retries) != 0 {
		t.Fatalf("a retry was scheduled towards the current folder: %+v", e.retries)
	}
	if e.session.moves != 0 {
		t.Fatalf("the engine was asked to move %d times", e.session.moves)
	}
}

// C8: the first failed removal of a mismatched pack logs once; the next
// tick, through the blocklisted branch, must not log the same failure again.
func TestRejectActivePackIdentityMismatchesLogsRemovalFailureOnce(t *testing.T) {
	captured := captureLog(t)
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "gextto.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash := "0123456789abcdef0123456789abcdef01234567"
	release := ParseRelease("Slow.Horses.S06E01-06.1080p.WEB-DL.ITA", "magnet:?xt=urn:btih:"+hash, "test")
	if release == nil || !release.IsPack {
		t.Fatalf("release = %#v, want a season pack", release)
	}
	if err := db.RegisterTorrentScored(release, 0); err != nil {
		t.Fatal(err)
	}
	session := &failingRemoveSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{
		{Hash: hash, Name: "Slow Horses S05e01-06 (1080p Ita Eng Spa h265 10bit SubS)"},
	}}}
	checked := map[string]packIdentityCheck{}
	RejectActivePackIdentityMismatches(session, db, checked)
	RejectActivePackIdentityMismatches(session, db, checked)
	out := captured.String()
	if count := strings.Count(out, "could not remove"); count != 1 {
		t.Fatalf("the removal failure was logged %d times, want once:\n%s", count, out)
	}
}

// C2 (foreign): a manual archive of a foreign torrent validates the payload
// before moving anything, exactly like the single-episode path.
func TestArchiveAndRemoveTorrentForeignValidatesBeforeMove(t *testing.T) {
	root := t.TempDir()
	downloads := filepath.Join(root, "downloads")
	destination := filepath.Join(root, "library")
	for _, dir := range []string{downloads, destination} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "Foreign.Movie.2024.1080p.mkv"
	if err := os.WriteFile(filepath.Join(downloads, name), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	hash := "5555666677778888999900001111222233334444"
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{{Hash: hash, Name: name, SavePath: downloads, State: "seeding",
			Progress: 100, TotalSize: 5000, TotalDone: 5000, HasMetadata: true}},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	state := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	cfg.DownloadDir = destination
	ok, err := ArchiveAndRemoveTorrent(state, &cfg, hash)
	if ok || err == nil {
		t.Fatalf("archive of a broken foreign file = %v, %v; want a refusal", ok, err)
	}
	if !strings.Contains(err.Error(), "integrity validation failed") {
		t.Fatalf("error = %v, want the integrity validation refusal", err)
	}
	if _, statErr := os.Stat(filepath.Join(destination, name)); !os.IsNotExist(statErr) {
		t.Fatalf("the broken file reached the library destination: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(downloads, name)); statErr != nil {
		t.Fatalf("the broken file should stay where it was: %v", statErr)
	}
	if _, removed := engine.removed[hash]; removed {
		t.Fatal("the torrent was removed although the archive was refused")
	}
}

// C2/C10 (manual pack): a pack episode whose same-named library file already
// exists is never staged over it; the inferior pack is discarded whole and
// the library copy survives.
func TestArchiveAndRemoveTorrentPackNeverOverwritesExistingEpisode(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	archiveDir := filepath.Join(root, "archive", "TestShow")
	for _, dir := range []string{downloadDir, archiveDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "TestShow.S01E01.1080p.WEB.H264-GROUP.mkv"
	existing := filepath.Join(archiveDir, name)
	writeVideo(t, existing, 9000)
	existingContent, err := os.ReadFile(existing)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sName, s1 := "TestShow", int64(1)
	hash := "9999888877776666555544443333222211110000"
	rel := models.Release{
		Kind: "series", Series: &sName, Season: &s1, IsPack: true,
		Title:   "TestShow.S01.1080p.WEB.H264-GROUP",
		Quality: ParseQuality("TestShow.S01.1080p.WEB.H264-GROUP"), SizeBytes: 5000,
		Magnet: "magnet:?xt=urn:btih:" + hash,
	}
	if err := db.RegisterTorrentScored(&rel, 1000); err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(downloadDir, "TestShow.S01.pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeVideo(t, filepath.Join(packDir, name), 5000)
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{{
			Hash: hash, Name: "TestShow.S01.pack", SavePath: downloadDir, State: "seeding",
			Progress: 100, TotalSize: 5000, TotalDone: 5000, HasMetadata: true,
		}},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	state := &AppState{torrent_engine: engine, db: db}
	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir
	// The default is relative to the working directory: the refused pack would
	// stay in the checkout.
	trash := t.TempDir()
	cfg.TrashPath = &trash
	cfg.Series = append(cfg.Series, SeriesConfig{Name: "TestShow", Enabled: true, ArchivePath: archiveDir})
	ok, err := ArchiveAndRemoveTorrent(state, &cfg, hash)
	if ok || err == nil {
		t.Fatalf("archive of a pack over an equal library episode = %v, %v; want failure", ok, err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != string(existingContent) {
		t.Fatalf("the existing library episode was overwritten by staging (err=%v)", err)
	}
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("library holds %d entries, want only the original episode: %v", len(entries), entries)
	}
}

// C9 residue: a discarded manual-archive candidate is taken back out of the
// library even when the discard could not remove the torrent from the
// engine, and the library keeps only the better copy.
func TestArchiveAndRemoveTorrentDiscardedCandidateLeavesLibrary(t *testing.T) {
	// Unit seam: the candidate goes back to where the manual archive took
	// it from, and a candidate already in the destination is removed.
	root := t.TempDir()
	downloads := filepath.Join(root, "downloads")
	library := filepath.Join(root, "library")
	for _, dir := range []string{downloads, library} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "Series.A.S01E03.1080p.WEB.H264-GROUP.mkv"
	video := filepath.Join(downloads, name)
	target := filepath.Join(library, name)
	writeVideo(t, target, 5000)
	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	restoreRejectedArchivedCandidate(episodeHash, video, target)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the rejected candidate is still in the library: %v", err)
	}
	if got, err := os.ReadFile(video); err != nil || string(got) != string(content) {
		t.Fatalf("the candidate was not put back where it came from (err=%v)", err)
	}
	writeVideo(t, target, 5000)
	restoreRejectedArchivedCandidate(episodeHash, target, target)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("a rejected candidate already in the destination was left there: %v", err)
	}

	// End to end at the manual seam, with an engine that refuses removals:
	// the archive reports the discard and the rejected file is not left in
	// the library next to the better copy.
	p := newEpisodeEnv(t)
	better := filepath.Join(p.library, "Series.A.S01E03.2160p.BluRay.REMUX.HDR.DTS-HD.MA.5.1-GROUP.mkv")
	writeVideo(t, better, 9000)
	engine := &failingRemoveEngine{mockTorrentEngine{torrents: p.session.list, removed: map[string]bool{}, paused: map[string]bool{}}}
	state := &AppState{torrent_engine: engine, db: p.db}
	ok, err := ArchiveAndRemoveTorrent(state, p.cfg, episodeHash)
	if ok || err == nil {
		t.Fatalf("archive of a discarded release = %v, %v; want failure", ok, err)
	}
	if _, statErr := os.Stat(better); statErr != nil {
		t.Fatalf("the better library copy left the library: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(p.library, p.name)); !os.IsNotExist(statErr) {
		t.Fatalf("the rejected candidate was left sitting in the library: %v", statErr)
	}
}
