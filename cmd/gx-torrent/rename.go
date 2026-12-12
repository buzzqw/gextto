package main

// rename.go is the daemon side of the qBittorrent rename: it plans the rename
// with the engine, then closes the session (so the files are closed), performs
// the on-disk moves with a rollback on failure, persists the new paths and lets
// the session reopen and apply them. The engine never changes the info dict, so
// a rename does not touch the torrent's identity.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// absRename is one on-disk move with absolute paths.
type absRename struct {
	old, new string
}

// pendingRename is the rename waiting for the session restart hook.
type pendingRename struct {
	id     string
	dbPath string
	moves  []absRename
	paths  []string
	name   string
}

// renameFile renames a stored file or folder of the torrent.
func (d *Daemon) renameFile(hash, oldPath, newPath string) error {
	t, err := d.torrentHandle(hash)
	if err != nil {
		return err
	}
	plan, err := t.PlanRenameFile(oldPath, newPath)
	if err != nil {
		return err
	}
	return d.queueRename(t.ID(), plan)
}

// renameFolder renames a folder of the torrent.
func (d *Daemon) renameFolder(hash, oldPath, newPath string) error {
	t, err := d.torrentHandle(hash)
	if err != nil {
		return err
	}
	plan, err := t.PlanRenameFolder(oldPath, newPath)
	if err != nil {
		return err
	}
	return d.queueRename(t.ID(), plan)
}

// renameTorrent renames the torrent (display name and content root).
func (d *Daemon) renameTorrent(hash, newName string) error {
	t, err := d.torrentHandle(hash)
	if err != nil {
		return err
	}
	plan, err := t.PlanRename(newName)
	if err != nil {
		return err
	}
	return d.queueRename(t.ID(), plan)
}

// torrentHandle finds a live torrent by hash without holding d.mu during the
// engine call.
func (d *Daemon) torrentHandle(hash string) (*torrent.Torrent, error) {
	d.mu.Lock()
	t, _ := d.findLocked(hash)
	d.mu.Unlock()
	if t == nil {
		return nil, errNotFound
	}
	return t, nil
}

// queueRename records the rename and schedules the session restart that will
// close the storage, move the files and reopen at the new paths.
func (d *Daemon) queueRename(id string, plan torrent.RenamePlan) error {
	if len(plan.Paths) == 0 && plan.Name == "" {
		return nil // nothing to do (no metadata yet)
	}
	moves := d.absRenameMoves(id, plan.Moves)
	// Refuse a clash with a file already on disk now, so the caller (the page,
	// the API) gets the error instead of a rename that silently never happens.
	if err := checkRenameTargets(moves); err != nil {
		return err
	}
	d.mu.Lock()
	// A second rename of the same torrent cannot be planned against the
	// paths the first one will set: refuse it explicitly instead of
	// queueing a rename that would move files from a place they have
	// already left (or dropping the first one, as a single slot did).
	for _, pending := range d.pendingRenames {
		if pending.id == id {
			d.mu.Unlock()
			return fmt.Errorf("another rename of %s is already waiting to be applied, so this rename was refused: wait for the first one to finish and try again", id)
		}
	}
	d.pendingRenames = append(d.pendingRenames, &pendingRename{
		id:     id,
		dbPath: d.opts.DBPath,
		moves:  moves,
		paths:  plan.Paths,
		name:   plan.Name,
	})
	d.restartPending = true
	d.mu.Unlock()
	d.poke()
	return nil
}

// contentRoot is the top-level entry of the torrent's data under its save
// path: the first component of the stored file paths, which a rename (of the
// torrent or of its root folder) may have moved away from the original name.
// It falls back to the name while the metadata is unknown.
func contentRoot(t *torrent.Torrent) string {
	if files, err := t.Files(); err == nil && len(files) > 0 {
		root := files[0].Path()
		if idx := strings.IndexByte(root, '/'); idx >= 0 {
			root = root[:idx]
		}
		if root != "" {
			return root
		}
	}
	return t.Name()
}

// absRenameMoves resolves the torrent-relative moves against the storage roots
// (the torrent's symlink root and its parts root). A file lives in one of them.
func (d *Daemon) absRenameMoves(id string, moves []torrent.FileMove) []absRename {
	bases := []string{filepath.Join(d.opts.LinkDir, id)}
	if d.opts.PartsDir != "" {
		bases = append(bases, filepath.Join(d.opts.PartsDir, id))
	}
	out := make([]absRename, 0, len(moves))
	for _, m := range moves {
		for _, base := range bases {
			oldAbs := filepath.Join(base, filepath.FromSlash(m.Old))
			if _, err := os.Stat(oldAbs); err == nil {
				out = append(out, absRename{old: oldAbs, new: filepath.Join(base, filepath.FromSlash(m.New))})
				break
			}
		}
	}
	return out
}

// applyPendingRename performs the moves (with rollback) and persists the new
// paths of every queued rename. It runs after the session has closed its
// files, with d.mu held (restartSessionLocked). A failed rename is recorded
// in the torrent's error, so it is visible instead of only in the log, and
// does not stop the other queued renames.
func (d *Daemon) applyPendingRename() {
	pending := d.pendingRenames
	d.pendingRenames = nil
	failed := false
	for _, pr := range pending {
		if err := executeRenameMoves(pr.moves); err != nil {
			d.noteRenameFailure(pr, err)
			failed = true
			continue
		}
		if err := persistRename(pr.dbPath, pr.id, pr.paths, pr.name); err != nil {
			// The files are at their new paths but the resume data still names
			// the old ones: reopening like this would recreate empty files at the
			// old paths and download again, leaving the real data orphaned. Put
			// the files back, so storage and resume data agree again.
			rollbackRename(pr.moves)
			d.noteRenameFailure(pr, fmt.Errorf("the new paths could not be saved, so the files were put back where they were: %w", err))
			failed = true
			continue
		}
		logf("renamed %s", pr.id)
	}
	if failed {
		d.saveLocked()
	}
}

// noteRenameFailure records a failed rename where the operator looks for it:
// the torrent's error and its log tab, not only the daemon log.
func (d *Daemon) noteRenameFailure(pr *pendingRename, err error) {
	logfError("the rename of %s failed: %v", pr.id, err)
	if meta, ok := d.state.Torrents[pr.id]; ok && meta != nil {
		meta.Error = "rename failed: " + err.Error()
		d.dirty = true
		d.tlog.add(meta.Hash, time.Now(), "Renaming the data failed", err.Error(), true)
	}
}

// persistRename is torrent.PersistRename; a test swaps it to make the save
// fail after the files moved.
var persistRename = torrent.PersistRename

// checkRenameTargets refuses moves whose target already exists on disk (a file
// that is not part of the torrent): it is never overwritten.
func checkRenameTargets(moves []absRename) error {
	for _, m := range moves {
		target, err := os.Lstat(m.new)
		if err != nil {
			continue
		}
		// A case-only rename on a case-insensitive filesystem finds the file
		// itself at the target: that is not a clash.
		if source, err := os.Lstat(m.old); err == nil && os.SameFile(source, target) {
			continue
		}
		return fmt.Errorf("%s already exists", m.new)
	}
	return nil
}

// executeRenameMoves renames every file, rolling back the ones already moved
// when one fails, so the storage stays consistent. The targets are checked
// again (checkRenameTargets) right before moving: the whole rename is refused
// before anything moves.
func executeRenameMoves(moves []absRename) error {
	if err := checkRenameTargets(moves); err != nil {
		return err
	}
	done := make([]absRename, 0, len(moves))
	for _, m := range moves {
		if err := os.MkdirAll(filepath.Dir(m.new), 0o755); err != nil {
			rollbackRename(done)
			return err
		}
		if err := os.Rename(m.old, m.new); err != nil {
			rollbackRename(done)
			return err
		}
		done = append(done, m)
	}
	return nil
}

func rollbackRename(done []absRename) {
	for i := len(done) - 1; i >= 0; i-- {
		_ = os.Rename(done[i].new, done[i].old)
	}
}
