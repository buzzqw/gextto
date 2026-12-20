package gextto

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/models"
)

// stubTorrentSession is the minimal TorrentSession used by the seed/removal
// tests. It only records removals; every other operation is a no-op.
type stubTorrentSession struct {
	list        []models.TorrentView
	removed     []string
	deleteFlags []bool
	moved       map[string]string
	associated  map[string]string
}

func (s *stubTorrentSession) List() []models.TorrentView        { return s.list }
func (s *stubTorrentSession) PollEvents() []models.TorrentEvent { return nil }
func (s *stubTorrentSession) Pause(string) (bool, error)        { return true, nil }
func (s *stubTorrentSession) Resume(string) (bool, error)       { return true, nil }
func (s *stubTorrentSession) Restart(string) (bool, error)      { return true, nil }
func (s *stubTorrentSession) Remove(hash string, deleteFiles bool) (bool, error) {
	s.removed = append(s.removed, hash)
	s.deleteFlags = append(s.deleteFlags, deleteFiles)
	return true, nil
}
func (s *stubTorrentSession) ForceRecheck(string) (bool, error)             { return true, nil }
func (s *stubTorrentSession) Reannounce(string) (bool, error)               { return true, nil }
func (s *stubTorrentSession) MarkStalled(string) (bool, error)              { return true, nil }
func (s *stubTorrentSession) ClearStalled(string)                           {}
func (s *stubTorrentSession) RamdiskUncommittedBytes(string, string) uint64 { return 0 }
func (s *stubTorrentSession) MoveStorage(hash, destination string) (bool, error) {
	if s.moved == nil {
		s.moved = map[string]string{}
	}
	s.moved[hash] = destination
	return true, nil
}
func (s *stubTorrentSession) AssociateStorage(hash, destination string) (bool, error) {
	if s.associated == nil {
		s.associated = map[string]string{}
	}
	s.associated[hash] = destination
	return true, nil
}

const seedTestHash = "0123456789abcdef0123456789abcdef01234567"

func seedTestSetup(t *testing.T) (*Database, *Config, models.TorrentView, string, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDatabase(filepath.Join(dir, "gextto.db"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	downloads := filepath.Join(dir, "downloads")
	library := filepath.Join(dir, "library")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(library, 0o755); err != nil {
		t.Fatal(err)
	}

	title := "Show"
	season := int64(1)
	episode := int64(1)
	release := &models.Release{
		Title:   "Show.S01E01.1080p",
		Magnet:  "magnet:?xt=urn:btih:" + seedTestHash,
		Kind:    "series",
		Series:  &title,
		Season:  &season,
		Episode: &episode,
	}
	if err := db.RegisterTorrentScored(release, 100); err != nil {
		t.Fatalf("RegisterTorrentScored: %v", err)
	}

	source := filepath.Join(downloads, "Show.S01E01.1080p.mkv")
	if err := os.WriteFile(source, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	processed := filepath.Join(library, "Show - S01E01.mkv")
	if err := os.WriteFile(processed, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkTorrentCompleted(seedTestHash, processed, 5); err != nil {
		t.Fatalf("MarkTorrentCompleted: %v", err)
	}

	cfg := DefaultConfig()
	cfg.Transfer.SeedRatio = 0.5
	// A finite time too: an infinite one would make the seed endless.
	cfg.Transfer.SeedTimeDays = 365
	cfg.Settings = map[string]string{}

	view := models.TorrentView{
		Hash:            seedTestHash,
		Name:            "Show.S01E01.1080p.mkv",
		SavePath:        downloads,
		State:           "paused",
		Progress:        100,
		TotalSize:       5,
		TotalDone:       5,
		SeedRatio:       -1,
		SeedDays:        -1,
		AllTimeDownload: 100,
		AllTimeUpload:   1000,
		SeedingSeconds:  60,
	}
	return db, &cfg, view, source, processed
}

// TestRemoveSeededCompletedHonorsAutoRemove covers the reported bug: with
// "Elimina i completati dopo il seed" off, a completed torrent that kept its
// source for seeding must stay in the session after the seed limit.
func TestRemoveSeededCompletedHonorsAutoRemove(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	cfg.Transfer.AutoRemoveCompleted = false
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 0 {
		t.Fatalf("auto_remove_completed=false removed torrents: %v", session.removed)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source must be kept when move_episodes is off: %v", err)
	}

	cfg.Transfer.AutoRemoveCompleted = true
	session = &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("auto_remove_completed=true removed=%v, want [%s]", session.removed, seedTestHash)
	}
	if _, err := os.Stat(processed); err != nil {
		t.Fatalf("library copy must stay: %v", err)
	}
}

// TestRemoveSeededCompletedKeepsSourceBeforeArchive makes sure the seed
// cleanup does not delete the download source on its own: the end-of-seed move
// (EnforceSeedPolicy) is what archives it, and with automatic removal off the
// torrent stays listed.
func TestRemoveSeededCompletedKeepsSourceBeforeArchive(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	cfg.Transfer.AutoRemoveCompleted = false
	cfg.Settings["move_episodes"] = "true"

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 0 {
		t.Fatalf("torrent must stay with auto_remove_completed=false: %v", session.removed)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("RemoveSeededCompleted must not delete the source on its own: %v", err)
	}
}

func TestSeedingCompletionAlreadyRecorded(t *testing.T) {
	db, _, _, _, _ := seedTestSetup(t)
	if tevSeedingCompletionAlreadyRecorded(db, seedTestHash) {
		t.Fatal("an archived completion must not be treated as an unarchived seeding completion")
	}
	if _, err := db.db.Exec("UPDATE torrent_meta SET processed_path='' WHERE hash=?", seedTestHash); err != nil {
		t.Fatal(err)
	}
	if !tevSeedingCompletionAlreadyRecorded(db, seedTestHash) {
		t.Fatal("expected completed torrent without an archive path to suppress duplicate completion")
	}
}

// TestBgTorrentNeedsArchiveImport pins the Marshals regression: after the
// end-of-seed relocation the row is "completed" with an empty processed path, so
// the archive import (rename, MediaInfo, completion notification) must still
// run instead of being treated as already archived.
func TestBgTorrentNeedsArchiveImport(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	library := filepath.Dir(processed)
	cfg.ArchiveRoot = &library

	// Deferred state after the post-seed move: the completion marker is set but
	// no processed path was recorded, and the payload now lives in the archive.
	if _, err := db.db.Exec("UPDATE torrent_meta SET processed_path='' WHERE hash=?", seedTestHash); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(library, filepath.Base(source))
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, data, 0o644); err != nil {
		t.Fatal(err)
	}
	view.HasMetadata = true
	view.SavePath = library
	view.TotalSize = int64(len(data))
	view.TotalDone = int64(len(data))

	if !bgTorrentNeedsArchiveImport(cfg, db, &view) {
		t.Fatal("a completed single moved to the archive must still need its import")
	}
	// Once a processed path is recorded the import has run and must not repeat.
	if err := db.MarkTorrentCompleted(seedTestHash, moved, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if bgTorrentNeedsArchiveImport(cfg, db, &view) {
		t.Fatal("a recorded archive copy must not be re-imported")
	}
}

// TestDetachCompletedArchivedSinglesHonorsAutoRemove makes sure the recovery
// pass does not remove kept completed singles behind the user's back.
func TestDetachCompletedArchivedSinglesHonorsAutoRemove(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	// The download source is gone: without the setting this recovery pass would
	// otherwise detach the torrent.
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	cfg.Transfer.AutoRemoveCompleted = false
	session := &stubTorrentSession{list: []models.TorrentView{view}}
	DetachCompletedArchivedSingles(cfg, session, db, nil)
	if len(session.removed) != 0 {
		t.Fatalf("auto_remove_completed=false detached: %v", session.removed)
	}
}

// TestDetachCompletedArchivedSinglesRechecksAfterTheInterval pins the cache of
// the recovery pass: a torrent found not to be detached is skipped until its
// recheck time, then detached once its download source is gone.
func TestDetachCompletedArchivedSinglesRechecksAfterTheInterval(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	cfg.Transfer.AutoRemoveCompleted = true
	session := &stubTorrentSession{list: []models.TorrentView{view}}
	notDetachable := map[string]time.Time{}
	DetachCompletedArchivedSingles(cfg, session, db, notDetachable)
	if len(session.removed) != 0 {
		t.Fatalf("a single whose source still exists was detached: %v", session.removed)
	}
	if _, cached := notDetachable[view.Hash]; !cached {
		t.Fatal("the verdict was not remembered")
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	DetachCompletedArchivedSingles(cfg, session, db, notDetachable)
	if len(session.removed) != 0 {
		t.Fatalf("detached before the recheck interval: %v", session.removed)
	}
	notDetachable[view.Hash] = time.Now().Add(-time.Second)
	DetachCompletedArchivedSingles(cfg, session, db, notDetachable)
	if len(session.removed) != 1 {
		t.Fatalf("not detached after the recheck interval: %v", session.removed)
	}
	if _, cached := notDetachable[view.Hash]; cached {
		t.Fatal("a detached torrent kept its cache entry")
	}
}

// TestEnforceSeedPolicyArchivesAtSeedEnd pins the deferred archive: a torrent
// that seeded from the download folder is moved into its library destination at
// the end of the seed (not at completion).
func TestEnforceSeedPolicyArchivesAtSeedEnd(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	// Deferred state: the release is marked completed at completion time but the
	// processed path is still the download source (inside the download folder).
	if err := db.MarkTorrentCompleted(seedTestHash, source, 5); err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(filepath.Dir(filepath.Dir(source)), "library")
	cfg.ArchiveRoot = &library

	view.State = "seeding" // the limit stops it now, so it has a reason to tell
	session := &stubTorrentSession{list: []models.TorrentView{view}}
	captured := captureLog(t)
	retries := map[string]StorageMoveRetry{}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, retries, map[string]time.Time{})
	if got := session.moved[seedTestHash]; got != library {
		t.Fatalf("MoveStorage destination = %q, want %q", got, library)
	}
	// The start of the move is not announced: the import line, when the files
	// reach the library, says that seeding finished and where the file went.
	if out := captured.String(); strings.Contains(out, "finished seeding") || strings.Contains(out, "moving it to the library") {
		t.Fatalf("the start of the post-seed move was logged as its own line:\n%s", out)
	}
	if got := retries[strings.ToLower(seedTestHash)].seedEnded; got == "" {
		t.Fatal("the reason seeding ended was not kept for the import line")
	}
}

// TestEnforceSeedPolicyMovesRamdiskSourceDirectlyToArchive makes sure the
// RAM-disk post-seed relocation does not first move a completed torrent back to
// the generic download directory. That directory may contain unrelated files
// and is not the release's configured archive destination.
func TestEnforceSeedPolicyMovesRamdiskSourceDirectlyToArchive(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	cfg.Settings["torrent_ramdisk_enabled"] = "yes"
	cfg.Settings["torrent_ramdisk_dir"] = filepath.Dir(source)
	cfg.DownloadDir = filepath.Join(t.TempDir(), "downloads")
	library := filepath.Dir(processed)
	cfg.ArchiveRoot = &library
	if err := db.MarkTorrentCompleted(seedTestHash, source, 5); err != nil {
		t.Fatal(err)
	}

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if got := session.moved[seedTestHash]; got != library {
		t.Fatalf("RAM-disk post-seed destination = %q, want %q", got, library)
	}
}

// TestEnforceSeedPolicyRamdiskSkipsArchiveWhenAlreadyCopied pins the season
// pack duplicate (Wolf Like Me): a pack seeded from tmp whose episodes were
// already copied into the series folder must leave tmp for the download folder,
// not be moved into the archive as a second copy in a subfolder.
func TestEnforceSeedPolicyRamdiskSkipsArchiveWhenAlreadyCopied(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	cfg.Settings["torrent_ramdisk_enabled"] = "yes"
	cfg.Settings["torrent_ramdisk_dir"] = filepath.Dir(source)
	downloads := filepath.Join(t.TempDir(), "downloads")
	cfg.DownloadDir = downloads
	library := filepath.Dir(processed)
	cfg.ArchiveRoot = &library

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if got := session.moved[seedTestHash]; got != downloads {
		t.Fatalf("post-seed destination of an already archived copy = %q, want %q", got, downloads)
	}
}

// TestEnforceSeedPolicyAssociatesExistingArchive recovers a destination that
// was populated before a restart interrupted the storage_moved event.
func TestEnforceSeedPolicyAssociatesExistingArchive(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	cfg.Settings["torrent_ramdisk_enabled"] = "yes"
	cfg.Settings["torrent_ramdisk_dir"] = filepath.Dir(source)
	cfg.DownloadDir = filepath.Join(t.TempDir(), "downloads")
	library := filepath.Dir(processed)
	cfg.ArchiveRoot = &library
	target := filepath.Join(library, filepath.Base(source))
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkTorrentCompleted(seedTestHash, source, int64(len(data))); err != nil {
		t.Fatal(err)
	}

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if got := session.associated[seedTestHash]; got != library {
		t.Fatalf("existing archive association = %q, want %q", got, library)
	}
	if got, err := db.TorrentProcessed(seedTestHash); err != nil || got == nil || *got != target {
		t.Fatalf("existing archive processed path = %v, %v; want %q", got, err, target)
	}
	if _, moved := session.moved[seedTestHash]; moved {
		t.Fatalf("existing archive should be associated, not moved: %v", session.moved)
	}
}

// TestEnforceSeedPolicySkipsAlreadyArchivedCopy makes sure the end-of-seed
// archive does not move a source whose library copy is already in place.
func TestEnforceSeedPolicySkipsAlreadyArchivedCopy(t *testing.T) {
	db, cfg, view, _, processed := seedTestSetup(t)
	library := filepath.Dir(processed)
	cfg.ArchiveRoot = &library

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if len(session.moved) != 0 {
		t.Fatalf("already archived torrent was moved: %v", session.moved)
	}
}

// TestHandleTorrentEventDefersSingleFileArchive pins the completion side of the
// deferred archive: a single episode in move mode is marked downloaded (so the
// gap filler does not refetch it) but its file stays in the download folder and
// no storage move happens before the seed limit.
func TestHandleTorrentEventDefersSingleFileArchive(t *testing.T) {
	db, cfg, _, source, _ := seedTestSetup(t)
	downloads := filepath.Dir(source)
	library := filepath.Join(filepath.Dir(downloads), "library")
	cfg.ArchiveRoot = &library
	cfg.Settings["move_episodes"] = "true"

	const hash2 = "fedcba9876543210fedcba9876543210fedcba98"
	title := "Show"
	season := int64(2)
	episode := int64(1)
	release := &models.Release{
		Title:   "Show.S02E01.1080p",
		Magnet:  "magnet:?xt=urn:btih:" + hash2,
		Kind:    "series",
		Series:  &title,
		Season:  &season,
		Episode: &episode,
	}
	if err := db.RegisterTorrentScored(release, 100); err != nil {
		t.Fatal(err)
	}
	source2 := filepath.Join(downloads, "Show.S02E01.1080p.mkv")
	if err := os.WriteFile(source2, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	notifier := FromConfig(cfg)
	tmdb := NewTmdbClientWithLanguage(nil, "it-IT")
	event := models.TorrentEvent{
		Kind:     "torrent_finished",
		Hash:     hash2,
		Name:     "Show.S02E01.1080p.mkv",
		SavePath: downloads,
	}
	session := &stubTorrentSession{}
	processed, err := HandleTorrentEvent(cfg, session, db, map[string]struct{}{}, map[string]struct{}{}, map[string]StorageMoveRetry{}, event, tmdb, notifier)
	if err != nil {
		t.Fatalf("HandleTorrentEvent: %v", err)
	}
	if processed {
		t.Fatalf("deferred completion must report not-processed (no move done yet)")
	}
	if len(session.moved) != 0 {
		t.Fatalf("deferred completion must not move storage: %v", session.moved)
	}
	status, _ := db.TorrentStatus(hash2)
	if status == nil || *status != "completed" {
		t.Fatalf("status = %v, want completed", status)
	}
	processedPath, _ := db.TorrentProcessed(hash2)
	if processedPath != nil && strings.TrimSpace(*processedPath) != "" {
		t.Fatalf("processed path must stay empty until the end of the seed, got %q", *processedPath)
	}
	if _, err := os.Stat(source2); err != nil {
		t.Fatalf("source must stay in downloads for seeding: %v", err)
	}
}

func TestRemoveSeededCompletedRecognizesArchivedNasCopy(t *testing.T) {
	db, cfg, view, _, processed := seedTestSetup(t)
	// Simulate the file having been moved to NAS, so libtorrent reports 0 progress and paused state
	view.Progress = 0.0
	view.TotalDone = 0
	view.State = "paused"

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	cfg.Transfer.AutoRemoveCompleted = true
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("archived torrent with 0 local progress must be recognized as completed and removed, got: %v", session.removed)
	}
	if _, err := os.Stat(processed); err != nil {
		t.Fatalf("library copy must stay: %v", err)
	}
}

// TestRemoveSeededCompletedToTrashExplainsWhy pins the log of an archived pack
// sent to the trash at the end of the seed: it must say which limit ended the
// seed and that the library copy stays, so the line cannot read as if the whole
// release had been thrown away.
func TestRemoveSeededCompletedToTrashExplainsWhy(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(filepath.Join(dir, "gextto.db"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	downloads := filepath.Join(dir, "downloads")
	library := filepath.Join(dir, "library", "Show")
	trash := filepath.Join(dir, "trash")
	for _, path := range []string{downloads, library, trash} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	title := "Show"
	season := int64(1)
	release := &models.Release{
		Title:  "Show.S01.1080p",
		Magnet: "magnet:?xt=urn:btih:" + seedTestHash,
		Kind:   "series",
		Series: &title,
		Season: &season,
		IsPack: true,
	}
	if err := db.RegisterTorrentScored(release, 100); err != nil {
		t.Fatalf("RegisterTorrentScored: %v", err)
	}

	source := filepath.Join(downloads, "Show.S01.1080p")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "Show.S01E01.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(library, "Show - S01E01.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkTorrentCompleted(seedTestHash, library, 5); err != nil {
		t.Fatalf("MarkTorrentCompleted: %v", err)
	}

	cfg := DefaultConfig()
	cfg.Transfer.SeedRatio = 0.5
	cfg.Transfer.SeedTimeDays = 365
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	cfg.Transfer.AutoRemoveCompleted = true
	cfg.CleanupAction = "move"
	cfg.TrashPath = &trash
	cfg.Settings = map[string]string{}

	view := models.TorrentView{
		Hash:            seedTestHash,
		Name:            "Show.S01.1080p",
		SavePath:        downloads,
		State:           "seeding",
		Progress:        100,
		TotalSize:       5,
		TotalDone:       5,
		SeedRatio:       -1,
		SeedDays:        -1,
		AllTimeDownload: 100,
		AllTimeUpload:   1000,
		SeedingSeconds:  60,
	}

	captured := captureLog(t)

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(&cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("removed = %v, want [%s]", session.removed, seedTestHash)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("download copy must leave the download folder: %v", err)
	}
	if _, err := os.Stat(library); err != nil {
		t.Fatalf("library copy must stay: %v", err)
	}

	out := captured.String()
	if !strings.Contains(out, "has finished seeding (ratio reached)") {
		t.Fatalf("log does not say why the seed ended:\n%s", out)
	}
	if !strings.Contains(out, "the library copy stays in "+library) {
		t.Fatalf("log does not say the library copy is kept:\n%s", out)
	}
}

func TestTeVeSeedsForever(t *testing.T) {
	session := &stubTorrentSession{list: []models.TorrentView{{Hash: seedTestHash, SeedRatio: 0.0, SeedDays: -1}}}
	cfg := DefaultConfig()
	if !tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("per-torrent ratio 0 must mean infinite seed")
	}
	session.list[0].SeedRatio = 2.0
	if !tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("a finite ratio with the time inherited infinite must still seed forever")
	}
	session.list[0].SeedDays = 5
	if tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("a finite per-torrent ratio and time must not be infinite")
	}
	session.list[0].SeedDays = -1
	session.list[0].SeedRatio = -1.0
	session.list[0].SeedDays = -1
	if !tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("no per-torrent and no global limit must mean infinite seed")
	}
	cfg.Transfer.SeedRatio = 1.5
	if !tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("a global ratio with the time left infinite must still seed forever")
	}
	cfg.Transfer.SeedTimeMinutes = 60
	if tevSeedsForever(&cfg, session, seedTestHash) {
		t.Fatal("a finite global ratio and time must make the policy finite")
	}
}

// TestRemoveCompletedKeepsInfiniteSeeds pins the reported bug: "Pulisci
// completati" removed a torrent the operator had set to seed forever. Ratio
// 0 or days 0 is an explicit infinite seed and must stay, like it does for
// the automatic removal; a torrent whose policy is reached still goes.
func TestRemoveCompletedKeepsInfiniteSeeds(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	for _, tc := range []struct {
		name        string
		ratio       float64
		days        int64
		wantRemoved bool
	}{
		{"ratio 0 (infinite)", 0, -1, false},
		{"days 0 (infinite)", -1, 0, false},
		{"both 0 (infinite)", 0, 0, false},
		{"global ratio reached", -1, -1, true},
	} {
		v := view
		v.SeedRatio, v.SeedDays = tc.ratio, tc.days
		engine := &mockTorrentEngine{torrents: []models.TorrentView{v}, removed: map[string]bool{}}
		s := &AppState{torrent_engine: engine, db: db, cfg: cfg}
		pinStateConfig(t, s)
		req := httptest.NewRequest(http.MethodPost, "/api/torrents/remove_completed", strings.NewReader(`{"delete_files":false}`))
		RemoveCompletedTorrents(httptest.NewRecorder(), req, s)
		if _, got := engine.removed[seedTestHash]; got != tc.wantRemoved {
			t.Errorf("%s: removed=%v, want %v", tc.name, got, tc.wantRemoved)
		}
	}
}

// Manual cleanup obeys the declared contract too: reaching the ratio alone
// cannot drop a torrent while the time limit is still running.
func TestRemoveCompletedWaitsForEveryLimit(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = true
	view.State = "seeding"

	engine := &mockTorrentEngine{torrents: []models.TorrentView{view}, removed: map[string]bool{}}
	s := &AppState{torrent_engine: engine, db: db, cfg: cfg}
	pinStateConfig(t, s)
	req := httptest.NewRequest(http.MethodPost, "/api/torrents/remove_completed", strings.NewReader(`{"delete_files":false}`))
	RemoveCompletedTorrents(httptest.NewRecorder(), req, s)
	if _, got := engine.removed[seedTestHash]; got {
		t.Fatal("manual cleanup removed a seed whose time limit was not reached")
	}

	view.SeedingSeconds = 365 * 86_400
	engine = &mockTorrentEngine{torrents: []models.TorrentView{view}, removed: map[string]bool{}}
	s = &AppState{torrent_engine: engine, db: db, cfg: cfg}
	pinStateConfig(t, s)
	req = httptest.NewRequest(http.MethodPost, "/api/torrents/remove_completed", strings.NewReader(`{"delete_files":false}`))
	RemoveCompletedTorrents(httptest.NewRecorder(), req, s)
	if _, got := engine.removed[seedTestHash]; !got {
		t.Fatal("manual cleanup did not remove a seed whose limits are all reached")
	}
}

// TestRemoveCompletedDropsSupersededArchive pins the reported bug: a torrent
// archived into the library whose copy was later replaced by a better release
// (sent to the trash) has neither the archived file nor its source. "Pulisci
// completati" tried to finalize it again, failed on the missing source and
// kept it forever; it must be dropped from the session instead.
func TestRemoveCompletedDropsSupersededArchive(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(processed); err != nil {
		t.Fatal(err)
	}
	engine := &mockTorrentEngine{torrents: []models.TorrentView{view}, removed: map[string]bool{}}
	s := &AppState{torrent_engine: engine, db: db, cfg: cfg}
	pinStateConfig(t, s)
	req := httptest.NewRequest(http.MethodPost, "/api/torrents/remove_completed", strings.NewReader(`{"delete_files":false}`))
	RemoveCompletedTorrents(httptest.NewRecorder(), req, s)
	if _, got := engine.removed[seedTestHash]; !got {
		t.Fatal("superseded archived torrent must be removed from the session")
	}
}

// TestRemoveCompletedRemovesCompletedComicWithoutDeletingFiles ensures
// "Pulisci completati" removes a completed comic (even at 0% after an
// interrupted recheck) without deleting its files on disk.
func TestRemoveCompletedRemovesCompletedComicWithoutDeletingFiles(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	state := newTestAppState(t)
	const comicHash = "abcdef0123456789abcdef0123456789abcdef01"
	comicDir := t.TempDir()
	pack := filepath.Join(comicDir, "2026.11.25 Weekly Pack")
	if err := os.MkdirAll(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pack, "issue.cbz"), []byte("comic"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.comics.AddTorrent(comicHash, "weekly:2026-11-25", "Weekly Pack 2026-11-25", comicDir); err != nil {
		t.Fatal(err)
	}
	if err := state.comics.CompleteTorrent(comicHash, comicDir); err != nil {
		t.Fatal(err)
	}
	v := view
	v.Hash = comicHash
	v.Name = "2026.11.25 Weekly Pack"
	v.SavePath = comicDir
	v.State = "paused"
	v.Progress = 0
	v.TotalDone = 0
	v.AllTimeDownload = 100
	v.AllTimeUpload = 100
	v.SeedingSeconds = 600
	cfg.Transfer.SeedRatio = 0.1
	cfg.Transfer.SeedTimeMinutes = 5

	engine := &mockTorrentEngine{torrents: []models.TorrentView{v}, removed: map[string]bool{}}
	s := &AppState{torrent_engine: engine, db: db, comics: state.comics, cfg: cfg}
	pinStateConfig(t, s)
	req := httptest.NewRequest(http.MethodPost, "/api/torrents/remove_completed", strings.NewReader(`{"delete_files":false}`))
	RemoveCompletedTorrents(httptest.NewRecorder(), req, s)
	if _, got := engine.removed[comicHash]; !got {
		t.Fatal("completed comic was not removed by RemoveCompletedTorrents")
	}
	if _, err := os.Stat(filepath.Join(pack, "issue.cbz")); err != nil {
		t.Fatalf("comic file missing after RemoveCompletedTorrents: %v", err)
	}
}

// pauseCountingSession records the pauses on top of the stub session.
type pauseCountingSession struct {
	stubTorrentSession
	paused []string
}

func (s *pauseCountingSession) Pause(hash string) (bool, error) {
	s.paused = append(s.paused, hash)
	return true, nil
}

// A seeding torrent past its ratio is paused by the seed policy and, with
// automatic removal on and its library copy in place, leaves the session with
// its download copy.
func TestEnforceSeedPolicyStopsASeedAtItsRatio(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = false // this test exercises the legacy OR rule
	view.State = "seeding"
	view.AutoManaged = true
	cfg.Transfer.AutoRemoveCompleted = true
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}

	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})

	if len(session.paused) != 1 || session.paused[0] != seedTestHash {
		t.Fatalf("paused %v, want the seed past its ratio", session.paused)
	}
	if len(session.removed) != 1 || !session.deleteFlags[0] {
		t.Fatalf("removed %v (delete %v), want the torrent removed with its download copy", session.removed, session.deleteFlags)
	}
}

// The declared seeding contract: with every limit on, reaching the ratio
// alone does not stop the seed or remove the torrent. Once the time is served
// too, the same pass ends the seed and removes it.
func TestEnforceSeedPolicyWaitsForEveryLimit(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = true
	cfg.Transfer.AutoRemoveCompleted = true
	view.State = "seeding"
	view.AutoManaged = true
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}

	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if len(session.paused) != 0 || len(session.removed) != 0 {
		t.Fatalf("paused %v removed %v, want the seed to continue until its time is served", session.paused, session.removed)
	}

	view.SeedingSeconds = 365 * 86_400
	session = &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if len(session.paused) != 1 || len(session.removed) != 1 {
		t.Fatalf("paused %v removed %v, want the finished seed to be stopped and removed", session.paused, session.removed)
	}
}

// The automatic removal must obey the same contract as the pause policy:
// a ratio reached in a few seconds is not enough when the time limit is on.
func TestRemoveSeededCompletedWaitsForEveryLimit(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	cfg.Transfer.SeedLimitsAll = true
	cfg.Transfer.AutoRemoveCompleted = true
	view.State = "seeding"

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 0 {
		t.Fatalf("removed %v at the ratio only, want the torrent kept", session.removed)
	}

	view.SeedingSeconds = 365 * 86_400
	session = &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("removed %v, want the torrent removed once every limit is reached", session.removed)
	}
}

// Below its limits a seed keeps seeding.
func TestEnforceSeedPolicyLeavesASeedBelowItsLimits(t *testing.T) {
	db, cfg, view, _, _ := seedTestSetup(t)
	view.State = "seeding"
	view.AutoManaged = true
	view.AllTimeUpload = 10 // ratio 0.1 against 0.5
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}

	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})

	if len(session.paused) != 0 || len(session.removed) != 0 {
		t.Fatalf("paused %v removed %v, want nothing below the limits", session.paused, session.removed)
	}
}

// A comic torrent staged in a temp directory moves to its Comic final folder at
// seed end, then leaves the session with deleteFiles=false so its archived
// files stay intact and no "library copy is not verified" warning is logged.
func TestEnforceSeedPolicyRemovesCompletedComicWithoutDeletingFiles(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(filepath.Join(dir, "gextto.db"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tempDir := filepath.Join(dir, "temp")
	comicDir := filepath.Join(dir, "comics")
	otherDownloads := filepath.Join(dir, "downloads")
	for _, p := range []string{tempDir, comicDir, otherDownloads} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SetTorrentTag(seedTestHash, "Comic"); err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(tempDir, "2026.11.25 Weekly Pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "issue.cbz"), []byte("comic"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.DownloadDir = otherDownloads
	cfg.DownloadTempDir = &tempDir
	cfg.Transfer.SeedRatio = 0.1
	cfg.Transfer.SeedTimeMinutes = 5
	cfg.Transfer.SeedLimitsAll = true
	cfg.Transfer.AutoRemoveCompleted = true
	cfg.Settings = map[string]string{
		"tag_dir_rules": `[{"tag":"Comic","temp_dir":"","final_dir":"` + comicDir + `"}]`,
	}

	view := models.TorrentView{
		Hash:            seedTestHash,
		Name:            "2026.11.25 Weekly Pack",
		SavePath:        tempDir,
		State:           "seeding",
		AutoManaged:     true,
		Progress:        100,
		TotalSize:       5,
		TotalDone:       5,
		SeedRatio:       -1,
		SeedDays:        -1,
		AllTimeDownload: 100,
		AllTimeUpload:   100,
		SeedingSeconds:  600,
	}

	captured := captureLog(t)
	warnings := map[string]time.Time{}

	// Step 1: still in DownloadTempDir -> relocated to Comic final_dir, not removed.
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	EnforceSeedPolicy(&cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, warnings)
	if got := session.moved[seedTestHash]; got != comicDir {
		t.Fatalf("moved to %q, want Comic final_dir %q", got, comicDir)
	}
	if len(session.removed) != 0 {
		t.Fatalf("removed while still in temp dir: %v", session.removed)
	}

	// Step 2: move completed into comicDir -> removed from session with deleteFiles=false.
	finalPack := filepath.Join(comicDir, "2026.11.25 Weekly Pack")
	if err := os.Rename(packDir, finalPack); err != nil {
		t.Fatal(err)
	}
	view.SavePath = comicDir
	view.State = "paused"
	view.AutoManaged = false

	session = &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	EnforceSeedPolicy(&cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, warnings)
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("EnforceSeedPolicy removed = %v, want [%s]", session.removed, seedTestHash)
	}
	if session.deleteFlags[0] {
		t.Fatal("comic payload must not be deleted on removal")
	}
	if _, err := os.Stat(filepath.Join(finalPack, "issue.cbz")); err != nil {
		t.Fatalf("comic file missing after removal: %v", err)
	}

	// RemoveSeededCompleted must follow the exact same rule.
	session = &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	RemoveSeededCompleted(&cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.deleteFlags[0] {
		t.Fatalf("RemoveSeededCompleted removed=%v deleteFlags=%v, want [hash] false", session.removed, session.deleteFlags)
	}

	// Completed HTTP comic downloads have no seed and are cleared at once when
	// AutoRemoveCompleted is on, while errored HTTP entries stay visible.
	doneHTTP := registerHTTPDownload("Done HTTP Comic", "http", "https://example.test/done.cbz")
	errHTTP := registerHTTPDownload("Err HTTP Comic", "http", "https://example.test/err.cbz")
	t.Cleanup(func() {
		removeHTTPDownload(doneHTTP)
		removeHTTPDownload(errHTTP)
	})
	updateHTTPDownload(doneHTTP, func(d *ComicDownload) { d.Status = "completed" })
	updateHTTPDownload(errHTTP, func(d *ComicDownload) { d.Status = "error" })
	RemoveSeededCompleted(&cfg, &stubTorrentSession{}, db, map[string]struct{}{})
	for _, item := range HTTPDownloads() {
		if item.ID == doneHTTP {
			t.Fatal("completed HTTP download was not removed when AutoRemoveCompleted is enabled")
		}
	}
	foundErr := false
	for _, item := range HTTPDownloads() {
		if item.ID == errHTTP {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatal("errored HTTP download should remain visible on automatic cleanup")
	}

	if strings.Contains(captured.String(), "library copy is not verified") {
		t.Fatalf("unexpected unverified library copy warning for comic:\n%s", captured.String())
	}
}

// A free-search download kept in the download folder is removed from the session
// with deleteFiles=false when AutoRemoveCompleted is enabled, without warning.
func TestEnforceSeedPolicyRemovesManualTransferWithoutDeletingFiles(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	if err := db.SetTorrentReason(seedTestHash, manualTransferReason); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("UPDATE torrent_meta SET processed_path='' WHERE hash=?", seedTestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MarkTorrentCompletedUnarchived(seedTestHash, view.Name); err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(filepath.Dir(filepath.Dir(source)), "library")
	cfg.ArchiveRoot = &library
	cfg.Transfer.SeedLimitsAll = false
	cfg.Transfer.AutoRemoveCompleted = true
	view.AutoManaged = false

	captured := captureLog(t)
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, map[string]time.Time{})
	if len(session.removed) != 1 || session.deleteFlags[0] {
		t.Fatalf("removed=%v deleteFlags=%v, want [hash] false", session.removed, session.deleteFlags)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("manual transfer file must stay on disk: %v", err)
	}
	if strings.Contains(captured.String(), "library copy is not verified") {
		t.Fatalf("unexpected unverified library copy warning:\n%s", captured.String())
	}
}

// A tracked release whose library copy is genuinely unverified keeps both the
// torrent and its files and logs the warning once while it remains in the session.
func TestEnforceSeedPolicyWarnsOnceWhenLibraryCopyUnverified(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	if _, err := db.db.Exec("UPDATE torrent_meta SET status='queued', processed_path='' WHERE hash=?", seedTestHash); err != nil {
		t.Fatal(err)
	}
	// Point ArchiveRoot at downloads itself so tevArchiveAfterSeed sees SamePath
	// and does not start a storage move, leaving the library copy unverified.
	downloads := filepath.Dir(source)
	cfg.ArchiveRoot = &downloads
	cfg.Transfer.SeedLimitsAll = false
	cfg.Transfer.AutoRemoveCompleted = true
	view.AutoManaged = false

	captured := captureLog(t)
	warnings := map[string]time.Time{}
	session := &pauseCountingSession{stubTorrentSession: stubTorrentSession{list: []models.TorrentView{view}}}
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, warnings)
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, warnings)

	if len(session.removed) != 0 {
		t.Fatalf("unverified tracked release was removed: %v", session.removed)
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source must stay on disk: %v", err)
	}
	count := strings.Count(captured.String(), "reached its seeding limit, but its library copy is not verified")
	if count != 1 {
		t.Fatalf("warning count = %d, want 1\n%s", count, captured.String())
	}

	// Once the torrent leaves the session its warning marker is swept.
	session.list = nil
	EnforceSeedPolicy(cfg, session, db, map[string]struct{}{}, map[string]StorageMoveRetry{}, warnings)
	if len(warnings) != 0 {
		t.Fatalf("stale warning entries left after torrent removed: %v", warnings)
	}
}

// archivePackSetup turns the seed-test release into an in-progress pack (the
// shape that routes the end of seeding through the trash of the download copy)
// and configures a trash folder.
func archivePackSetup(t *testing.T, db *Database, cfg *Config) {
	t.Helper()
	title := "Show"
	season := int64(1)
	episode := int64(1)
	pack := &models.Release{
		Title:        "Show.S01.IN.CORSO.1080p",
		Magnet:       "magnet:?xt=urn:btih:" + seedTestHash,
		Kind:         "series",
		Series:       &title,
		Season:       &season,
		Episode:      &episode,
		IsPack:       true,
		EpisodeRange: []int64{1, 2},
	}
	if err := db.RegisterTorrentScored(pack, 100); err != nil {
		t.Fatal(err)
	}
	trash := filepath.Join(t.TempDir(), "trash")
	cfg.TrashPath = &trash
	cfg.CleanupAction = "move"
	cfg.Transfer.AutoRemoveCompleted = true
}

func TestTrashAfterSeedingMovesTheDownloadCopy(t *testing.T) {
	db, cfg, view, source, processed := seedTestSetup(t)
	archivePackSetup(t, db, cfg)

	session := &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 {
		t.Fatalf("removed = %v, want the torrent to leave the session", session.removed)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("the download copy should have moved to the trash: %v", err)
	}
	if _, err := os.Stat(filepath.Join(*cfg.TrashPath, filepath.Base(source))); err != nil {
		t.Fatalf("trash copy missing: %v", err)
	}
	if _, err := os.Stat(processed); err != nil {
		t.Fatalf("library copy must stay: %v", err)
	}
}

// TestTrashAfterSeedingSkipsAnAlreadyGoneSource: the download copy can already
// be in the trash (an earlier pass moved it): the seed cleanup must not report a
// failed rename as an error for a file that is simply not there any more.
func TestTrashAfterSeedingSkipsAnAlreadyGoneSource(t *testing.T) {
	db, cfg, view, source, _ := seedTestSetup(t)
	archivePackSetup(t, db, cfg)
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}

	captured := captureLog(t)
	session := &stubTorrentSession{list: []models.TorrentView{view}}
	RemoveSeededCompleted(cfg, session, db, map[string]struct{}{})
	if len(session.removed) != 1 || session.removed[0] != seedTestHash {
		t.Fatalf("torrent was not removed from the session: %v", session.removed)
	}
	logged := captured.String()
	if strings.Contains(logged, "Could not move the download copy") {
		t.Fatalf("an already-gone source was logged as an error:\n%s", logged)
	}
}
