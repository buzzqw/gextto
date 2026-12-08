package gextto

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/models"
)

type mockTorrentEngine struct {
	TorrentEngine
	torrents []models.TorrentView
	removed  map[string]bool
	paused   map[string]bool
}

// failingRemoveEngine refuses every removal, for the error path.
type failingRemoveEngine struct{ mockTorrentEngine }

func (f *failingRemoveEngine) Remove(hash string, deleteFiles bool) (bool, error) {
	return false, errors.New("the engine is busy")
}

func (m *mockTorrentEngine) List() []models.TorrentView {
	return m.torrents
}

func (m *mockTorrentEngine) Remove(hash string, deleteFiles bool) (bool, error) {
	if m.removed == nil {
		m.removed = map[string]bool{}
	}
	m.removed[hash] = deleteFiles
	return true, nil
}

func (m *mockTorrentEngine) Pause(hash string) (bool, error) {
	if m.paused == nil {
		m.paused = map[string]bool{}
	}
	m.paused[hash] = true
	return true, nil
}

func (m *mockTorrentEngine) Resume(hash string) (bool, error) {
	delete(m.paused, hash)
	return true, nil
}

// A removal the engine refuses says so in the log: the interface shows a short
// notice, the reason has to stay somewhere.
func TestFailedRemovalIsLogged(t *testing.T) {
	captured := captureLog(t)

	engine := &failingRemoveEngine{mockTorrentEngine{torrents: []models.TorrentView{
		{Hash: "aa", Name: "Series A S01E01", State: "downloading"},
	}}}
	state := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	removed, err := SafeRemoveTorrent(state, &cfg, "aa", false)
	if removed || err == nil {
		t.Fatalf("removed = %v, err = %v: the engine refused", removed, err)
	}
	out := captured.String()
	if !strings.Contains(out, "Could not remove «Series A S01E01» from the download list") || !strings.Contains(out, "the engine is busy") {
		t.Fatalf("the failed removal is not logged:\n%s", out)
	}
}

func TestSafeRemoveTorrentMovesToTrash(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	trashDir := filepath.Join(root, "trash")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		t.Fatal(err)
	}

	testFile := filepath.Join(downloadDir, "TestShow.S01E01.mkv")
	if err := os.WriteFile(testFile, []byte("video payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	hash := "1111222233334444555566667777888899990000"
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{
			{
				Hash:      hash,
				Name:      "TestShow.S01E01.mkv",
				SavePath:  downloadDir,
				State:     "seeding",
				TotalSize: 13,
			},
		},
		removed: map[string]bool{},
	}

	s := &AppState{
		torrent_engine: engine,
	}

	cfg := DefaultConfig()
	cfg.TrashPath = &trashDir
	cfg.CleanupAction = "move"

	// Removal with deleteFiles = true should move to trash, and pass deleteFiles = false to engine
	ok, err := SafeRemoveTorrent(s, &cfg, hash, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected torrent to be removed")
	}

	// Verify original file is gone from downloads
	if _, err := os.Stat(testFile); !os.IsNotExist(err) {
		t.Errorf("file %s should have been moved out of download dir", testFile)
	}

	// Verify engine was told false (so it doesn't double-unlink)
	if engine.removed[hash] {
		t.Errorf("engine should have received deleteFiles=false, got true")
	}

	// Verify file is in trash
	entries, _ := os.ReadDir(trashDir)
	visible := 0
	for _, entry := range entries {
		if entry.Name() != trashJournalFile {
			visible++
		}
	}
	if visible != 1 {
		t.Fatalf("expected 1 file in trash, got %d", visible)
	}
}

func TestRemoveTorrentToDownloadMovesFileAndRemoves(t *testing.T) {
	root := t.TempDir()
	tempDir := filepath.Join(root, "transmission-temp")
	downloadDir := filepath.Join(root, "downloads")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "TestShow.S01E01.mkv"
	payload := []byte("video payload")
	source := filepath.Join(tempDir, name)
	if err := os.WriteFile(source, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	hash := "1111222233334444555566667777888899990000"
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{{
			Hash:      hash,
			Name:      name,
			SavePath:  tempDir,
			State:     "seeding",
			Progress:  100,
			TotalSize: int64(len(payload)),
			TotalDone: int64(len(payload)),
		}},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	s := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir
	cfg.DownloadTempDir = &tempDir

	captured := captureLog(t)
	ok, err := RemoveTorrentToDownload(s, &cfg, hash)
	if err != nil || !ok {
		t.Fatalf("RemoveTorrentToDownload = %v, %v", ok, err)
	}

	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Errorf("source %s should have been moved out of the temporary folder", source)
	}
	target := filepath.Join(downloadDir, name)
	if got, err := os.ReadFile(target); err != nil || string(got) != string(payload) {
		t.Errorf("target %s = %q, %v", target, got, err)
	}
	if val, removed := engine.removed[hash]; !removed || val {
		t.Errorf("engine.Remove = removed %v, deleteFiles %v; want removed true, deleteFiles false", removed, val)
	}
	if !engine.paused[hash] {
		t.Error("the torrent should have been paused before moving its files")
	}
	if out := captured.String(); !strings.Contains(out, "its files were moved to "+downloadDir) {
		t.Fatalf("the move is not logged:\n%s", out)
	}
}

func TestRemoveTorrentToDownloadLeavesAFileAlreadyInTheDownloadFolder(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "TestShow.S01E01.mkv"
	source := filepath.Join(downloadDir, name)
	if err := os.WriteFile(source, []byte("video payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	hash := "2222333344445555666677778888999900001111"
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{{
			Hash:      hash,
			Name:      name,
			SavePath:  downloadDir,
			State:     "seeding",
			Progress:  100,
			TotalSize: 13,
			TotalDone: 13,
		}},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	s := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir

	ok, err := RemoveTorrentToDownload(s, &cfg, hash)
	if err != nil || !ok {
		t.Fatalf("RemoveTorrentToDownload = %v, %v", ok, err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("the file already in the download folder should stay there: %v", err)
	}
	if engine.paused[hash] {
		t.Error("a file already in the download folder should not pause the torrent for a move")
	}
}

func TestRemoveTorrentToDownloadRollsBackWhenRemovalFails(t *testing.T) {
	root := t.TempDir()
	tempDir := filepath.Join(root, "transmission-temp")
	downloadDir := filepath.Join(root, "downloads")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "TestShow.S01E01.mkv"
	source := filepath.Join(tempDir, name)
	if err := os.WriteFile(source, []byte("video payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	hash := "3333444455556666777788889999000011112222"
	engine := &failingRemoveEngine{mockTorrentEngine{
		torrents: []models.TorrentView{{
			Hash:      hash,
			Name:      name,
			SavePath:  tempDir,
			State:     "seeding",
			Progress:  100,
			TotalSize: 13,
			TotalDone: 13,
		}},
		paused: map[string]bool{},
	}}
	s := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir
	cfg.DownloadTempDir = &tempDir

	ok, err := RemoveTorrentToDownload(s, &cfg, hash)
	if ok || err == nil {
		t.Fatalf("RemoveTorrentToDownload = %v, %v; the engine refused", ok, err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("the payload should be back in the temporary folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(downloadDir, name)); !os.IsNotExist(err) {
		t.Errorf("the payload should not stay in the download folder after a failed removal")
	}
	if engine.paused[hash] {
		t.Error("the torrent should be resumed after the failed removal")
	}
}

func TestSingleEpisodeBlockedWhenSeasonPackActive(t *testing.T) {
	dbFile := filepath.Join(t.TempDir(), "test.db")
	db, err := OpenDatabase(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	seriesName := "ActiveSeries"
	packHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	s1 := int64(1)
	packRelease := models.Release{
		Kind:      "series",
		Series:    &seriesName,
		Season:    &s1,
		IsPack:    true,
		Title:     "ActiveSeries.S01.1080p",
		Quality:   ParseQuality("ActiveSeries.S01.1080p"),
		SizeBytes: 10_000_000,
		Magnet:    "magnet:?xt=urn:btih:" + packHash,
	}
	if err := db.RegisterTorrentScored(&packRelease, 1000); err != nil {
		t.Fatal(err)
	}

	// Verify single episode of the same season is rejected because the pack is active
	e1 := int64(1)
	singleRelease := models.Release{
		Kind:      "series",
		Series:    &seriesName,
		Season:    &s1,
		Episode:   &e1,
		Title:     "ActiveSeries.S01E01.1080p",
		Quality:   ParseQuality("ActiveSeries.S01E01.1080p"),
		SizeBytes: 1_000_000,
		Magnet:    "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}

	approved, reason, err := db.CheckSeriesScored(&singleRelease, 1000, DefaultUpgradeMinScoreDiff, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if approved {
		t.Errorf("single episode should have been rejected while pack is active")
	}
	if reason != "active_episode" {
		t.Errorf("expected reason 'active_episode', got %q", reason)
	}

	// Verify another season pack of the same season is also rejected because a pack is active
	anotherPack := models.Release{
		Kind:      "series",
		Series:    &seriesName,
		Season:    &s1,
		IsPack:    true,
		Title:     "ActiveSeries.S01.720p",
		Quality:   ParseQuality("ActiveSeries.S01.720p"),
		SizeBytes: 8_000_000,
		Magnet:    "magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc",
	}
	packApproved, packReason, packErr := db.CheckSeriesScored(&anotherPack, 800, DefaultUpgradeMinScoreDiff, nil)
	if packErr != nil {
		t.Fatalf("unexpected error checking pack: %v", packErr)
	}
	if packApproved {
		t.Errorf("second pack should have been rejected while first pack is active")
	}
	if packReason != "active_pack" {
		t.Errorf("expected reason 'active_pack', got %q", packReason)
	}
}

func TestArchiveAndRemoveTorrentEpisodeMovesAndRenames(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	archiveDir := filepath.Join(root, "archive", "TestShow")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Matroska container magic header + padding
	mkvHeader := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81, 0x01, 0x42, 0xF2, 0x81}
	testFile := filepath.Join(downloadDir, "TestShow.S01E01.1080p.mkv")
	if err := os.WriteFile(testFile, mkvHeader, 0o644); err != nil {
		t.Fatal(err)
	}

	dbFile := filepath.Join(root, "test.db")
	db, err := OpenDatabase(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sName := "TestShow"
	s1 := int64(1)
	e1 := int64(1)
	hash := "1111222233334444555566667777888899990000"
	rel := models.Release{
		Kind:      "series",
		Series:    &sName,
		Season:    &s1,
		Episode:   &e1,
		Title:     "TestShow.S01E01.1080p",
		Quality:   ParseQuality("TestShow.S01E01.1080p"),
		SizeBytes: int64(len(mkvHeader)),
		Magnet:    "magnet:?xt=urn:btih:" + hash,
	}
	if err := db.RegisterTorrentScored(&rel, 1000); err != nil {
		t.Fatal(err)
	}

	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{
			{
				Hash:      hash,
				Name:      "TestShow.S01E01.1080p.mkv",
				SavePath:  downloadDir,
				State:     "seeding",
				Progress:  100.0,
				TotalSize: int64(len(mkvHeader)),
				TotalDone: int64(len(mkvHeader)),
			},
		},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}

	s := &AppState{
		torrent_engine: engine,
		db:             db,
	}

	cfg := DefaultConfig()
	cfg.DownloadDir = downloadDir
	cfg.Series = append(cfg.Series, SeriesConfig{
		Name:        "TestShow",
		Enabled:     true,
		ArchivePath: archiveDir,
	})

	ok, err := ArchiveAndRemoveTorrent(s, &cfg, hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected ArchiveAndRemoveTorrent to succeed")
	}

	// Verify original file is gone from downloadDir
	if _, err := os.Stat(testFile); !os.IsNotExist(err) {
		t.Errorf("original file %s should have been moved from downloads", testFile)
	}

	// Verify file now exists in archiveDir
	entries, err := os.ReadDir(archiveDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 file in archiveDir %s, got %v (err: %v)", archiveDir, entries, err)
	}

	// Verify engine was instructed to pause and remove (deleteFiles = false)
	if !engine.paused[hash] {
		t.Errorf("torrent should have been paused before removal")
	}
	if val, removed := engine.removed[hash]; !removed || val {
		t.Errorf("expected engine.Remove(hash, false), got removed=%v, deleteFiles=%v", removed, val)
	}
}

// TestArchiveAndRemoveTorrentFinalizesUnrenamedArchivedCopy reproduces a
// post-seed relocation whose import step never ran: the file already sits in
// the archive folder under its original torrent name and the DB records that
// path as processed. ArchiveAndRemoveTorrent must not treat it as fully
// archived: it has to run the rename (and quality checks) on the file in place.
func TestArchiveAndRemoveTorrentFinalizesUnrenamedArchivedCopy(t *testing.T) {
	root := t.TempDir()
	archiveDir := filepath.Join(root, "archive", "TestShow")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mkvHeader := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81, 0x01, 0x42, 0xF2, 0x81}
	torrentName := "TestShow.S01E01.1080p.mkv"
	archived := filepath.Join(archiveDir, torrentName)
	if err := os.WriteFile(archived, mkvHeader, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := OpenDatabase(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sName := "TestShow"
	s1 := int64(1)
	e1 := int64(1)
	hash := "aaaabbbbccccddddeeeeffff0000111122223333"
	rel := models.Release{
		Kind:      "series",
		Series:    &sName,
		Season:    &s1,
		Episode:   &e1,
		Title:     "TestShow.S01E01.1080p",
		Quality:   ParseQuality("TestShow.S01E01.1080p"),
		SizeBytes: int64(len(mkvHeader)),
		Magnet:    "magnet:?xt=urn:btih:" + hash,
	}
	if err := db.RegisterTorrentScored(&rel, 1000); err != nil {
		t.Fatal(err)
	}
	// The relocation recorded the un-renamed file as the processed copy.
	if _, err := db.db.Exec("UPDATE torrent_meta SET processed_path=?1 WHERE hash=?2", archived, hash); err != nil {
		t.Fatal(err)
	}

	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{
			{
				Hash:      hash,
				Name:      torrentName,
				SavePath:  archiveDir,
				State:     "paused",
				Progress:  100.0,
				TotalSize: int64(len(mkvHeader)),
				TotalDone: int64(len(mkvHeader)),
			},
		},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}
	s := &AppState{torrent_engine: engine, db: db}

	cfg := DefaultConfig()
	cfg.DownloadDir = archiveDir
	cfg.RenameEpisodes = true
	cfg.Series = append(cfg.Series, SeriesConfig{Name: "TestShow", Enabled: true, ArchivePath: archiveDir})

	if finalized := archivedCopyFinalized(s.db, torrentName, hash); finalized {
		t.Fatal("an un-renamed archived copy must not be considered finalized")
	}

	ok, err := ArchiveAndRemoveTorrent(s, &cfg, hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected ArchiveAndRemoveTorrent to succeed")
	}

	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in archiveDir, got %v", entries)
	}
	if entries[0].Name() == torrentName {
		t.Errorf("file was not renamed: still %q", entries[0].Name())
	}
	processed, err := db.TorrentProcessed(hash)
	if err != nil || processed == nil || *processed == archived {
		t.Errorf("processed path not updated to the renamed file: %v (err %v)", processed, err)
	}
}

func TestArchiveAndRemoveTorrentIncompleteFails(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")

	hash := "2222333344445555666677778888999900001111"
	engine := &mockTorrentEngine{
		torrents: []models.TorrentView{
			{
				Hash:      hash,
				Name:      "IncompleteShow.mkv",
				SavePath:  downloadDir,
				State:     "downloading",
				Progress:  45.0,
				TotalSize: 10000,
				TotalDone: 4500,
			},
		},
		removed: map[string]bool{},
		paused:  map[string]bool{},
	}

	s := &AppState{
		torrent_engine: engine,
	}
	cfg := DefaultConfig()

	ok, err := ArchiveAndRemoveTorrent(s, &cfg, hash)
	if ok || err == nil {
		t.Fatalf("expected failure archiving incomplete torrent, got ok=%v, err=%v", ok, err)
	}
}

// TestForeignTorrentAlreadyAnnouncedComics covers a weekly pack queued by the
// comics module: it has no release metadata, but the comics module announces
// its completion, so archiving it must not send a second "added manually"
// notification.
func TestForeignTorrentAlreadyAnnouncedComics(t *testing.T) {
	comics := openTestComicsDb(t)
	defer comics.Close()
	comicHash := "aaaabbbbccccddddeeeeffff0000111122223333"
	if err := comics.AddTorrent(comicHash, "weekly:2026-09-30", "Weekly Pack 2026-09-30", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := &AppState{comics: comics}
	if !foreignTorrentAlreadyAnnounced(s, comicHash) {
		t.Error("comics torrent should count as already announced")
	}
	if foreignTorrentAlreadyAnnounced(s, "9999888877776666555544443333222211110000") {
		t.Error("unknown foreign torrent should not count as already announced")
	}
}

// A download stuck at 0% holds only placeholder files: "remove with data" lets
// the engine delete them instead of copying gigabytes of zeros to the trash.
func TestSafeRemoveTorrentNothingDownloadedSkipsTrash(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	trashDir := filepath.Join(root, "trash")
	if err := os.MkdirAll(filepath.Join(downloadDir, "Show.S01E01-08"), 0o755); err != nil {
		t.Fatal(err)
	}
	hash := "aaaa222233334444555566667777888899990000"
	engine := &mockTorrentEngine{torrents: []models.TorrentView{{
		Hash: hash, Name: "Show.S01E01-08", SavePath: downloadDir, State: "stalled", TotalSize: 1 << 30,
	}}}
	cfg := DefaultConfig()
	cfg.TrashPath = &trashDir
	cfg.CleanupAction = "move"
	ok, err := SafeRemoveTorrent(&AppState{torrent_engine: engine}, &cfg, hash, true)
	if err != nil || !ok {
		t.Fatalf("remove = %v, %v", ok, err)
	}
	if !engine.removed[hash] {
		t.Fatal("engine should delete the placeholder files itself (deleteFiles=true)")
	}
	if entries, _ := os.ReadDir(trashDir); len(entries) != 0 {
		t.Fatalf("trash should stay empty, got %d entries", len(entries))
	}
}
