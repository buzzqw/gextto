package gextto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedVerdictTestDB builds a database with one completed torrent whose
// processed path is libraryDir (outside saveDir) and exists on disk.
func seedVerdictTestDB(t *testing.T) (*Database, string, string, string) {
	t.Helper()
	db := newTestDB(t)
	saveDir := t.TempDir()
	libraryDir := t.TempDir()
	processed := filepath.Join(libraryDir, "episode.mkv")
	if err := os.WriteFile(processed, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("ab", 20)
	if _, err := db.db.Exec("INSERT INTO torrent_meta(hash,name,status,processed_path,updated_at) VALUES (?1,'Show S01E01','completed',?2,datetime('now'))", hash, processed); err != nil {
		t.Fatal(err)
	}
	// The cache is process-wide: start each case from a clean slate.
	tevSeedVerdictsCache.Lock()
	clear(tevSeedVerdictsCache.entries)
	tevSeedVerdictsCache.Unlock()
	t.Cleanup(func() {
		tevSeedVerdictsCache.Lock()
		clear(tevSeedVerdictsCache.entries)
		tevSeedVerdictsCache.Unlock()
	})
	return db, hash, saveDir, processed
}

// TestSeedVerdictCacheServesAndInvalidates pins the disposable-verdict cache:
// a hit skips the filesystem checks, a signature change (processed path,
// save path, processed-file fingerprint, progress) or TTL expiry forces a
// recomputation. In particular a deleted library copy must never keep
// answering "disposable" from cache.
func TestSeedVerdictCacheServesAndInvalidates(t *testing.T) {
	db, hash, saveDir, processed := seedVerdictTestDB(t)

	if !tevCompletedSourceDisposable(db, hash, saveDir) {
		t.Fatal("a completed torrent with a library copy outside the save path must be disposable")
	}
	// Removing the processed file changes its fingerprint: the cached
	// verdict must not be served again.
	if err := os.Remove(processed); err != nil {
		t.Fatal(err)
	}
	if tevCompletedSourceDisposable(db, hash, saveDir) {
		t.Fatal("a deleted library copy must not keep answering disposable from cache")
	}
	// Progress is part of the signature (threaded callers): a different
	// progress recomputes and finds the file gone.
	state := tevLoadSeedState(db, hash)
	if tevCompletedDisposableWithState(db, hash, saveDir, state, 42) {
		t.Fatal("a new progress signature must recompute: the file is gone")
	}
	state = tevLoadSeedState(db, hash)
	if tevCompletedDisposableWithState(db, hash, saveDir, state, 42) {
		t.Fatal("the recomputed verdict (still no file) must be false")
	}
	// TTL expiry also recomputes.
	tevSeedVerdictsCache.Lock()
	entry := tevSeedVerdictsCache.entries[hash]
	entry.until = time.Now().Add(-time.Second)
	tevSeedVerdictsCache.entries[hash] = entry
	tevSeedVerdictsCache.Unlock()
	// Recreate the file: after expiry the verdict turns positive again.
	if err := os.WriteFile(processed, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	state = tevLoadSeedState(db, hash)
	if !tevCompletedDisposableWithState(db, hash, saveDir, state, 42) {
		t.Fatal("after TTL expiry the verdict must be recomputed")
	}
	// A processed path inside the save path invalidates by signature.
	if _, err := db.db.Exec("UPDATE torrent_meta SET processed_path=?1 WHERE hash=?2", filepath.Join(saveDir, "episode.mkv"), hash); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(saveDir, "episode.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	state = tevLoadSeedState(db, hash)
	if tevCompletedDisposableWithState(db, hash, saveDir, state, 42) {
		t.Fatal("a processed path inside the save path must not be disposable")
	}
}

// TestSeedStateThreadsStatusAndMetadata pins that the threaded helpers agree
// with the legacy wrappers while reading status/processed/metadata once.
func TestSeedStateThreadsStatusAndMetadata(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(filepath.Join(dir, "series.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.db.Close()
	tevSeedVerdictsCache.Lock()
	clear(tevSeedVerdictsCache.entries)
	tevSeedVerdictsCache.Unlock()
	t.Cleanup(func() {
		tevSeedVerdictsCache.Lock()
		clear(tevSeedVerdictsCache.entries)
		tevSeedVerdictsCache.Unlock()
	})

	magnet := "magnet:?xt=urn:btih:0123456789012345678901234567890123456789"
	release := ParseRelease("Show.S01.1080p.WEB-DL.ITA", magnet, "test")
	if release == nil || !release.IsPack {
		t.Fatalf("expected a pack release: %+v", release)
	}
	hash := strings.Repeat("cd", 20)
	// RegisterTorrent stores lower(hash) from the magnet; use the stored key.
	if _, err := db.db.Exec("INSERT INTO torrent_meta(hash,name,status,processed_path,updated_at) VALUES (?1,'Show S01','completed','/nas/Show',datetime('now'))", hash); err != nil {
		t.Fatal(err)
	}
	// No metadata yet: not a pack, so not disposable either way.
	state := tevLoadSeedState(db, hash)
	if got := tevArchivedPackDisposableWithState(db, hash, "/tmp/torrents", state, 100); got {
		t.Fatal("without pack metadata the source must not be disposable")
	}
	if got := tevArchivedPackSourceDisposable(db, hash, "/tmp/torrents"); got != false {
		t.Fatalf("wrapper disagrees with threaded helper: %v", got)
	}
	// The metadata read happened once on the threaded state (it caches the
	// nil result), so a second metadata() call does not re-query: it still
	// returns the same value after a direct row write.
	meta1, _ := state.metadata(db, hash)
	if _, err := db.db.Exec("INSERT INTO torrent_meta(hash,name,status,metadata_json,updated_at) VALUES (?1,'x','completed','{}',datetime('now')) ON CONFLICT(hash) DO UPDATE SET metadata_json=excluded.metadata_json", hash); err != nil {
		t.Fatal(err)
	}
	meta2, _ := state.metadata(db, hash)
	if meta1 != meta2 {
		t.Fatal("the threaded state must read the metadata only once")
	}
}

// TestSeedVerdictSignatureCoversPackFlagAndFile pins the cache signature
// directly: the pack flag invalidates only the archived-pack verdict, a
// changed processed fingerprint invalidates the disposable verdict, and a
// store by a caller that does not know the progress does not discard the
// other verdict's flag.
func TestSeedVerdictSignatureCoversPackFlagAndFile(t *testing.T) {
	tevSeedVerdictsCache.Lock()
	clear(tevSeedVerdictsCache.entries)
	tevSeedVerdictsCache.Unlock()
	t.Cleanup(func() {
		tevSeedVerdictsCache.Lock()
		clear(tevSeedVerdictsCache.entries)
		tevSeedVerdictsCache.Unlock()
	})

	hash := strings.Repeat("ef", 20)
	base := tevSeedSignature{status: "completed", processed: "/library/episode.mkv", savePath: "/downloads", processedFP: "4:123:true", progress: 100, metaPack: 1, metaPackSet: true}
	tevSeedVerdictStore(hash, base, func(entry *tevSeedVerdict) {
		entry.archivedPack = true
		entry.archivedPackSet = true
		entry.disposable = true
		entry.disposableSet = true
	})
	if _, ok := tevSeedVerdictLookup(hash, base); !ok {
		t.Fatal("an identical signature must hit")
	}
	flipped := base
	flipped.metaPack = 0
	if _, ok := tevSeedVerdictLookup(hash, flipped); ok {
		t.Fatal("a changed pack flag must not hit the archived-pack verdict")
	}
	moved := base
	moved.processedFP = "missing"
	if _, ok := tevSeedVerdictLookup(hash, moved); ok {
		t.Fatal("a changed processed fingerprint must not hit")
	}
	// A store by a caller that does not know the progress keeps both flags.
	unknown := base
	unknown.progress = tevProgressUnknown
	tevSeedVerdictStore(hash, unknown, func(entry *tevSeedVerdict) {
		entry.disposable = false
		entry.disposableSet = true
	})
	entry, ok := tevSeedVerdictLookup(hash, base)
	if !ok || !entry.archivedPackSet || !entry.archivedPack || entry.disposable {
		t.Fatalf("merging stores must keep both verdicts: ok=%v entry=%+v", ok, entry)
	}
}
