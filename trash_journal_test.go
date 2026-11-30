package gextto

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openTrashJournalDB points the trash journal at a database of its own, as the
// daemon does at startup, and puts the previous one back afterwards.
func openTrashJournalDB(t *testing.T) *Database {
	t.Helper()
	db, err := OpenDatabase(filepath.Join(t.TempDir(), "gextto.db"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	previous := currentTrashJournalDB()
	SetTrashJournalDB(db)
	t.Cleanup(func() {
		SetTrashJournalDB(previous)
		_ = db.Close()
	})
	return db
}

// TestTrashJournalRoundTrip: a move records where the entry came from and the
// restore path can be read back; deleting a stale row is harmless.
func TestTrashJournalRoundTrip(t *testing.T) {
	openTrashJournalDB(t)
	dir := t.TempDir()
	recordTrashMove(dir, "/media/series/episode.mkv", filepath.Join(dir, "episode.mkv"))
	if got := trashOriginalPath(dir, "episode.mkv"); got != "/media/series/episode.mkv" {
		t.Fatalf("original = %q, want the recorded path", got)
	}
	recordTrashMove(dir, "/media/other.mkv", filepath.Join(dir, "other.mkv"))
	forgetTrashMove(dir, "episode.mkv")
	if got := trashOriginalPath(dir, "episode.mkv"); got != "" {
		t.Fatalf("forgotten entry still has an original: %q", got)
	}
	if got := trashOriginalPath(dir, "other.mkv"); got != "/media/other.mkv" {
		t.Fatalf("the other entry was lost: %q", got)
	}
	forgetTrashMove(dir, "..") // traversal attempts must not touch the journal
}

// TestTrashJournalLivesOutsideTheTrash: nothing is written into the trash
// folder, so an emptied trash has no bookkeeping file inside it and the health
// figures see only real entries.
func TestTrashJournalLivesOutsideTheTrash(t *testing.T) {
	openTrashJournalDB(t)
	dir := t.TempDir()
	entry := filepath.Join(dir, "episode.mkv")
	mustWriteFile(t, entry, "video")
	recordTrashMove(dir, "/media/series/episode.mkv", entry)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "episode.mkv" {
		t.Fatalf("the trash should hold only the trashed entry, got %#v", entries)
	}
	if files, bytes := treeStats(dir); files != 1 || bytes == 0 {
		t.Fatalf("treeStats = %d files, %d bytes, want only the trashed file", files, bytes)
	}
}

// TestPruneTrashJournalDropsStaleRows: the journal only keeps the entries that
// are still in the trash.
func TestPruneTrashJournalDropsStaleRows(t *testing.T) {
	openTrashJournalDB(t)
	dir := t.TempDir()
	keptEntry := filepath.Join(dir, "keep.mkv")
	mustWriteFile(t, keptEntry, "x")
	recordTrashMove(dir, "/media/keep.mkv", keptEntry)
	recordTrashMove(dir, "/media/gone.mkv", filepath.Join(dir, "gone.mkv"))

	PruneTrashJournal(dir)
	if got := trashOriginalPath(dir, "gone.mkv"); got != "" {
		t.Fatalf("the stale row survived the prune: %q", got)
	}
	if got := trashOriginalPath(dir, "keep.mkv"); got != "/media/keep.mkv" {
		t.Fatalf("the kept entry lost its original: %q", got)
	}
	if err := os.Remove(keptEntry); err != nil {
		t.Fatalf("remove: %v", err)
	}
	PruneTrashJournal(dir)
	if got := trashOriginalPath(dir, "keep.mkv"); got != "" {
		t.Fatalf("the journal still describes an entry that is gone: %q", got)
	}
}

// TestPruneTrashJournalKeepsTheRowsWhenTheTrashIsNotReadable: a NAS that is
// momentarily down must not erase the restore information of its entries.
func TestPruneTrashJournalKeepsTheRowsWhenTheTrashIsNotReadable(t *testing.T) {
	openTrashJournalDB(t)
	dir := filepath.Join(t.TempDir(), "trash")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	entry := filepath.Join(dir, "episode.mkv")
	mustWriteFile(t, entry, "video")
	recordTrashMove(dir, "/media/series/episode.mkv", entry)
	if err := os.RemoveAll(dir); err != nil { // the share is unmounted
		t.Fatalf("remove: %v", err)
	}
	PruneTrashJournal(dir)
	if got := trashOriginalPath(dir, "episode.mkv"); got != "/media/series/episode.mkv" {
		t.Fatalf("a missing trash folder erased the journal: %q", got)
	}
}

// TestRemoveTrashContentsEmptiesTheJournalOfTheTrash: a cleanup with a
// retention keeps the rows of the entries it left in place; emptying the trash
// removes the rest, so the journal is emptied with it.
func TestRemoveTrashContentsEmptiesTheJournalOfTheTrash(t *testing.T) {
	openTrashJournalDB(t)
	dir := t.TempDir()
	oldEntry := filepath.Join(dir, "old.mkv")
	newEntry := filepath.Join(dir, "new.mkv")
	mustWriteFile(t, oldEntry, "old")
	mustWriteFile(t, newEntry, "new")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldEntry, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	recordTrashMove(dir, "/media/old.mkv", oldEntry)
	recordTrashMove(dir, "/media/new.mkv", newEntry)

	if _, _, err := RemoveTrashContents(dir, 1); err != nil {
		t.Fatalf("RemoveTrashContents: %v", err)
	}
	if _, err := os.Stat(oldEntry); !os.IsNotExist(err) {
		t.Fatalf("the old entry should be gone, stat error = %v", err)
	}
	if got := trashOriginalPath(dir, "new.mkv"); got != "/media/new.mkv" {
		t.Fatalf("the retained entry cannot be restored any more: %q", got)
	}
	if got := trashOriginalPath(dir, "old.mkv"); got != "" {
		t.Fatalf("the deleted entry is still in the journal: %q", got)
	}

	if _, _, err := RemoveTrashContents(dir, 0); err != nil {
		t.Fatalf("RemoveTrashContents: %v", err)
	}
	if got := trashOriginalPath(dir, "new.mkv"); got != "" {
		t.Fatalf("the journal still describes an entry of an emptied trash: %q", got)
	}
}

// TestPruneTrashJournalImportsTheOldFile: the JSON file of older versions is
// read once, its rows go to the database and the file disappears from the trash.
func TestPruneTrashJournalImportsTheOldFile(t *testing.T) {
	openTrashJournalDB(t)
	dir := t.TempDir()
	entry := filepath.Join(dir, "episode.mkv")
	mustWriteFile(t, entry, "video")
	mustWriteFile(t, trashJournalPath(dir), `{"episode.mkv": "/media/series/episode.mkv", "gone.mkv": "/media/gone.mkv"}`)

	PruneTrashJournal(dir)
	if got := trashOriginalPath(dir, "episode.mkv"); got != "/media/series/episode.mkv" {
		t.Fatalf("the old journal was not imported: %q", got)
	}
	if _, err := os.Stat(trashJournalPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("the old journal file should be gone, stat error = %v", err)
	}
}
