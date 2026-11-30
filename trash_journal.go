package gextto

// trash_journal.go remembers where a trashed entry came from, so removing it
// can be undone: moving a file to the trash is reversible, and asking for a
// confirmation before a reversible action is only friction. The journal lives
// in the main database, beside the rest of the state, keyed by the trash folder
// it belongs to: it survives a restart, follows the folder when the path
// changes, and is emptied together with the trash it describes. An entry that
// is deleted leaves a row that is pruned, never shown.
//
// It used to be a JSON file inside the trash folder. The rows of that file are
// imported once, at startup, and the file is removed.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// trashJournalFile is the name of the old in-trash journal, imported and then
// removed; new trashes never create it.
const trashJournalFile = ".gextto-trash-journal.json"

// databaseTrashJournalSchema holds the rows of the trash journal.
const databaseTrashJournalSchema = `CREATE TABLE IF NOT EXISTS trash_journal (
	trash_path TEXT NOT NULL,
	name TEXT NOT NULL,
	original_path TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	PRIMARY KEY (trash_path, name)
);`

var (
	trashJournalMu sync.RWMutex
	trashJournalDB *Database
)

// SetTrashJournalDB points the trash journal at the main database. The daemon
// calls it once at startup; without it (tests, tools) nothing is recorded and
// nothing claims to be restorable.
func SetTrashJournalDB(db *Database) {
	trashJournalMu.Lock()
	trashJournalDB = db
	trashJournalMu.Unlock()
}

func currentTrashJournalDB() *Database {
	trashJournalMu.RLock()
	defer trashJournalMu.RUnlock()
	return trashJournalDB
}

func trashJournalPath(trash string) string {
	return filepath.Join(filepath.Clean(trash), trashJournalFile)
}

// recordTrashMove remembers the original path of a trashed entry.
func recordTrashMove(trash, source, target string) {
	db := currentTrashJournalDB()
	if db == nil || db.db == nil {
		return
	}
	_ = db.trashJournalSet(filepath.Clean(trash), filepath.Base(target), source)
}

// forgetTrashMove drops the journal row of an entry that was deleted or
// restored: the list never describes entries the trash no longer holds.
func forgetTrashMove(trash, name string) {
	if strings.TrimSpace(name) == "" || name == "." || name == ".." {
		return
	}
	db := currentTrashJournalDB()
	if db == nil || db.db == nil {
		return
	}
	_ = db.trashJournalDelete(filepath.Clean(trash), name)
}

// PruneTrashJournal imports the old in-trash JSON file when it is still there,
// then drops the rows of entries that are no longer in the trash. The daemon
// calls it at startup, so a journal left behind by a bulk deletion or by an
// older version does not keep pointing at entries that are gone.
func PruneTrashJournal(trash string) {
	trash = filepath.Clean(trash)
	importLegacyTrashJournal(trash)
	pruneTrashJournal(trash)
}

// pruneTrashJournal drops the rows of entries that are no longer in the trash.
// It does nothing when the folder cannot be listed: a NAS that is down for a
// moment must not erase the restore information of the entries on it.
func pruneTrashJournal(trash string) {
	db := currentTrashJournalDB()
	if db == nil || db.db == nil {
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
	_ = db.trashJournalPrune(trash, present)
}

// importLegacyTrashJournal moves the entries of the JSON file older versions
// kept in the trash folder into the database and removes the file.
func importLegacyTrashJournal(trash string) {
	db := currentTrashJournalDB()
	if db == nil || db.db == nil {
		return
	}
	path := trashJournalPath(trash)
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	journal := map[string]string{}
	if err := json.Unmarshal(raw, &journal); err != nil {
		journal = nil
	}
	for name, source := range journal {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(source) == "" {
			continue
		}
		_ = db.trashJournalSet(trash, name, source)
	}
	_ = os.Remove(path)
	_ = os.Remove(path + ".tmp")
}

// trashOriginalPath returns where a trashed entry came from, or "" when it was
// not recorded (an older entry, or one moved before the journal existed).
func trashOriginalPath(trash, name string) string {
	db := currentTrashJournalDB()
	if db == nil || db.db == nil {
		return ""
	}
	original, _ := db.trashJournalOriginal(filepath.Clean(trash), name)
	return original
}

func (d *Database) trashJournalSet(trash, name, original string) error {
	_, err := d.db.Exec(`INSERT INTO trash_journal(trash_path, name, original_path) VALUES(?, ?, ?)
		ON CONFLICT(trash_path, name) DO UPDATE SET original_path = excluded.original_path`, trash, name, original)
	return err
}

func (d *Database) trashJournalOriginal(trash, name string) (string, error) {
	var original string
	err := d.db.QueryRow(`SELECT original_path FROM trash_journal WHERE trash_path = ? AND name = ?`, trash, name).Scan(&original)
	if err != nil {
		return "", err
	}
	return original, nil
}

func (d *Database) trashJournalDelete(trash, name string) error {
	_, err := d.db.Exec(`DELETE FROM trash_journal WHERE trash_path = ? AND name = ?`, trash, name)
	return err
}

// trashJournalPrune keeps the rows whose entry is still in the trash.
func (d *Database) trashJournalPrune(trash string, present map[string]bool) error {
	rows, err := d.db.Query(`SELECT name FROM trash_journal WHERE trash_path = ?`, trash)
	if err != nil {
		return err
	}
	stale := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if !present[name] {
			stale = append(stale, name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, name := range stale {
		if err := d.trashJournalDelete(trash, name); err != nil {
			return err
		}
	}
	return nil
}
