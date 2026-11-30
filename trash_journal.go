package gextto

// trash_journal.go remembers where a trashed entry came from, so removing it
// can be undone: moving a file to the trash is reversible, and asking for a
// confirmation before a reversible action is only friction. The journal lives
// beside the entries it describes, survives a restart, and loses nothing when
// an entry is deleted (the stale line is simply never shown).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const trashJournalFile = ".gextto-trash-journal.json"

var trashJournalMu sync.Mutex

func trashJournalPath(trash string) string {
	return filepath.Join(filepath.Clean(trash), trashJournalFile)
}

func readTrashJournal(trash string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(trashJournalPath(trash))
	if err != nil || len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]string{}
	}
	return out
}

func writeTrashJournal(trash string, journal map[string]string) error {
	payload, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	tmp := trashJournalPath(trash) + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, trashJournalPath(trash))
}

// recordTrashMove remembers the original path of a trashed entry.
func recordTrashMove(trash, source, target string) {
	trashJournalMu.Lock()
	defer trashJournalMu.Unlock()
	journal := readTrashJournal(trash)
	journal[filepath.Base(target)] = source
	_ = writeTrashJournal(trash, journal)
}

// forgetTrashMove drops the journal line of an entry that was deleted or
// restored; when no line is left the file goes away, so a trash emptied one
// entry at a time does not keep a bookkeeping file nobody can use.
func forgetTrashMove(trash, name string) {
	if strings.TrimSpace(name) == "" || name == "." || name == ".." {
		return
	}
	trashJournalMu.Lock()
	defer trashJournalMu.Unlock()
	journal := readTrashJournal(trash)
	if _, ok := journal[name]; !ok {
		return
	}
	delete(journal, name)
	if len(journal) == 0 {
		removeTrashJournal(trash)
		return
	}
	_ = writeTrashJournal(trash, journal)
}

// pruneTrashJournal drops the lines of entries that are no longer in the trash
// and removes the file when nothing is left to restore: a bulk cleanup does not
// go through forgetTrashMove, and the journal must not grow with names that
// point nowhere while still describing the entries that were kept.
func pruneTrashJournal(trash string) {
	trashJournalMu.Lock()
	defer trashJournalMu.Unlock()
	journal := readTrashJournal(trash)
	if len(journal) == 0 {
		removeTrashJournal(trash)
		return
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		return
	}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		present[entry.Name()] = true
	}
	kept := map[string]string{}
	for name, source := range journal {
		if present[name] {
			kept[name] = source
		}
	}
	if len(kept) == 0 {
		removeTrashJournal(trash)
		return
	}
	if len(kept) == len(journal) {
		return
	}
	_ = writeTrashJournal(trash, kept)
}

// PruneTrashJournal drops the journal lines of entries that are no longer in
// the trash and removes the file when nothing is left to restore. The daemon
// calls it at startup, so a journal left behind by a bulk deletion or by an
// older version does not stay in an empty trash.
func PruneTrashJournal(trash string) {
	pruneTrashJournal(trash)
}

func removeTrashJournal(trash string) {
	_ = os.Remove(trashJournalPath(trash))
	_ = os.Remove(trashJournalPath(trash) + ".tmp")
}

// trashOriginalPath returns where a trashed entry came from, or "" when it was
// not recorded (an older entry, or one moved before the journal existed).
func trashOriginalPath(trash, name string) string {
	trashJournalMu.Lock()
	defer trashJournalMu.Unlock()
	return readTrashJournal(trash)[name]
}
