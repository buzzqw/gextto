package gextto

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTrashJournalRoundTrip: a move records where the entry came from and the
// restore path can be read back; deleting a stale line is harmless.
func TestTrashJournalRoundTrip(t *testing.T) {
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

// TestTrashJournalLeavesTheEmptyTrash: the journal is bookkeeping, not trash, so
// it is not counted in the health figures, and it goes away with the last entry
// instead of leaving an emptied trash with a file inside.
func TestTrashJournalLeavesTheEmptyTrash(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "episode.mkv")
	mustWriteFile(t, entry, "video")
	recordTrashMove(dir, "/media/series/episode.mkv", entry)
	if _, err := os.Stat(trashJournalPath(dir)); err != nil {
		t.Fatalf("journal should exist after a recorded move: %v", err)
	}
	if files, bytes := treeStats(dir); files != 1 || bytes == 0 {
		t.Fatalf("treeStats = %d files, %d bytes, want only the trashed file", files, bytes)
	}
	forgetTrashMove(dir, "episode.mkv")
	if _, err := os.Stat(trashJournalPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("journal should be gone with the last entry, stat error = %v", err)
	}
}

// TestPruneTrashJournalDropsStaleLines: the journal only keeps the entries that
// are still in the trash, and it is removed when nothing is left.
func TestPruneTrashJournalDropsStaleLines(t *testing.T) {
	dir := t.TempDir()
	keptEntry := filepath.Join(dir, "keep.mkv")
	mustWriteFile(t, keptEntry, "x")
	recordTrashMove(dir, "/media/keep.mkv", keptEntry)
	recordTrashMove(dir, "/media/gone.mkv", filepath.Join(dir, "gone.mkv"))

	PruneTrashJournal(dir)
	if got := trashOriginalPath(dir, "gone.mkv"); got != "" {
		t.Fatalf("the stale line survived the prune: %q", got)
	}
	if got := trashOriginalPath(dir, "keep.mkv"); got != "/media/keep.mkv" {
		t.Fatalf("the kept entry lost its original: %q", got)
	}
	if err := os.Remove(keptEntry); err != nil {
		t.Fatalf("remove: %v", err)
	}
	PruneTrashJournal(dir)
	if _, err := os.Stat(trashJournalPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("journal should be gone with the last entry, stat error = %v", err)
	}
}

// TestRemoveTrashContentsKeepsTheJournalOfRetainedEntries: a cleanup with a
// retention keeps the journal lines of the entries it left in place, drops the
// others and removes the file once nothing is left to restore.
func TestRemoveTrashContentsKeepsTheJournalOfRetainedEntries(t *testing.T) {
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
	if _, err := os.Stat(trashJournalPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("journal should be gone with the last entry, stat error = %v", err)
	}
}
