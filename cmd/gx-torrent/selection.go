package main

// selection.go: per-file download priorities. A priority of 0 skips the file;
// 1..4 is normal, 5..7 is high (downloaded before the rest). Skipped files live
// in DATA/parts/<id>, never in the save path: changing which files are skipped
// stops the torrent, moves the affected files between the two places and starts
// it again, while changing only the levels is applied to the running torrent.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// skipMask returns, per file, true when the priority means "do not download".
// nil when every file is wanted.
func skipMask(priorities []int) []bool {
	var mask []bool
	for i, priority := range priorities {
		if priority <= 0 {
			if mask == nil {
				mask = make([]bool, len(priorities))
			}
			mask[i] = true
		}
	}
	return mask
}

// normalFilePriority is the libtorrent default: a file with no explicit choice
// is downloaded with the rest.
const normalFilePriority = 4

// isAllNormal reports whether every file is normal (no skip, no high priority).
func isAllNormal(priorities []int) bool {
	return !slices.ContainsFunc(priorities, func(p int) bool { return p != normalFilePriority })
}

// setSelection stores the priorities the engine reads through prioritiesFor. A
// selection where every file is normal is the same as no selection, so the
// entry is dropped; the slice is copied so the engine never aliases the
// caller's.
func (d *Daemon) setSelection(id string, priorities []int) {
	d.selMu.Lock()
	defer d.selMu.Unlock()
	if isAllNormal(priorities) {
		delete(d.selection, id)
		return
	}
	d.selection[id] = append([]int(nil), priorities...)
}

// prioritiesFor is the engine's FilePriorities callback.
func (d *Daemon) prioritiesFor(id string) []int {
	d.selMu.RLock()
	defer d.selMu.RUnlock()
	return d.selection[id]
}

// filePriority reports the priority of one file for the API.
func filePriority(meta *torrentMeta, index int) int {
	if index < len(meta.FilePriorities) {
		if meta.FilePriorities[index] <= 0 {
			return 0
		}
		return meta.FilePriorities[index]
	}
	return 4
}

// setFilePriorities applies a new selection: one priority per file (0 = skip,
// 1..4 = normal, 5..7 = high).
func (d *Daemon) setFilePriorities(key string, priorities []int) error {
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	id := t.ID()
	if d.moving[id] {
		d.mu.Unlock()
		return errors.New("the torrent is being moved")
	}
	files, err := t.Files()
	if err != nil {
		d.mu.Unlock()
		return errors.New("metadata not available yet")
	}
	if len(priorities) != len(files) {
		d.mu.Unlock()
		return fmt.Errorf("expected %d priorities, got %d", len(files), len(priorities))
	}
	if !slices.ContainsFunc(priorities, func(p int) bool { return p > 0 }) {
		d.mu.Unlock()
		return errors.New("at least one file must be wanted")
	}
	previous := meta.FilePriorities
	oldMask := skipMask(meta.FilePriorities)
	newMask := skipMask(priorities)
	stored := priorities
	if isAllNormal(stored) {
		stored = nil
	}
	meta.FilePriorities = stored
	if slices.Equal(oldMask, newMask) {
		// The files to skip did not change: only the priority levels did (or
		// nothing did). No file moves between the save path and the parts dir
		// and the torrent keeps running; the engine picks up the new levels.
		d.setSelection(id, stored)
		d.saveLocked()
		d.mu.Unlock()
		t.RefreshSelection()
		return nil
	}
	stats := t.Stats()
	// A torrent that has not verified a single piece holds nothing but empty
	// files. Moving them between the save path and the parts folder copies
	// gigabytes of zeros when the two are on different filesystems (a NAS
	// download folder and a local disk), and the selection would only be in
	// force once the copy ended: dropping them and letting the engine recreate
	// them at their destination costs nothing. Same rule as moving a whole
	// torrent (see d.move): only a running download qualifies, its piece table
	// is authoritative.
	empty := selectionDropsEmpty(stats)
	wasRunning := isRunning(stats.Status)
	d.moving[id] = true
	if err := t.Stop(); err != nil {
		delete(d.moving, id)
		meta.FilePriorities = previous
		d.mu.Unlock()
		return err
	}
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.Path()
	}
	savePath := meta.SavePath
	d.saveLocked()
	d.mu.Unlock()

	go d.finishSelection(id, t, paths, oldMask, newMask, stored, previous, savePath, wasRunning, empty)
	return nil
}

func (d *Daemon) finishSelection(id string, t *torrent.Torrent, paths []string, oldMask, newMask []bool, priorities, previous []int, savePath string, wasRunning, empty bool) {
	// Same rule as a move: files of a torrent still stopping are not moved
	// between the save path and the parts folder, and the selection goes back
	// to what it was, so state and files keep agreeing.
	if !waitStopped(t, 100*time.Millisecond) {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.moving, id)
		meta, ok := d.state.Torrents[id]
		if ok {
			meta.FilePriorities = previous
		}
		// Nothing was moved, so a torrent that was running can simply be
		// started again as it was: only a failed restart justifies leaving
		// the selection failure on the torrent, where it would keep it out
		// of the queue. Mirrors the success path below.
		restarted := false
		var restartErr error
		if wasRunning {
			if restartErr = t.Start(); restartErr == nil {
				restarted = true
			}
		}
		switch {
		case restarted:
			logf("file selection of %s: %v, so nothing was changed and the torrent was started again as it was", id, errStopTimeout)
		case wasRunning:
			if ok {
				meta.Error = "file selection failed: " + errStopTimeout.Error()
			}
			logfError("the file selection of %s failed because the torrent did not stop in time, and it could not be started again afterwards either: %v", id, restartErr)
		default:
			if ok {
				meta.Error = "file selection failed: " + errStopTimeout.Error()
			}
			logf("file selection of %s: %v", id, errStopTimeout)
		}
		d.saveLocked()
		d.poke()
		return
	}
	skipped := func(mask []bool, i int) bool { return i < len(mask) && mask[i] }
	// Stop at the first failure and put the files already moved back: the
	// selection is only recorded (in the state and in the engine) once
	// every file is where the new priorities want it, so a half-moved
	// selection can never be what the torrent runs with.
	type relocated struct{ from, to string }
	var moved []relocated
	var moveErr error
	dropped := 0
	for i, rel := range paths {
		was, now := skipped(oldMask, i), skipped(newMask, i)
		if was == now {
			continue
		}
		real := filepath.Join(savePath, rel)
		part := filepath.Join(d.opts.PartsDir, id, rel)
		from, to := real, part
		if was {
			from, to = part, real
		}
		var err error
		if empty {
			// Nothing was downloaded: there is no byte to preserve, so the
			// file is dropped instead of copied.
			err = dropEmptyFile(from, to)
			if err == nil {
				dropped++
			}
		} else {
			err = relocateFile(from, to)
		}
		if err != nil {
			moveErr = err
			break
		}
		if !empty {
			moved = append(moved, relocated{from: from, to: to})
		}
	}
	if moveErr != nil {
		var notPutBack []string
		for i := len(moved) - 1; i >= 0; i-- {
			if err := relocateFile(moved[i].to, moved[i].from); err != nil {
				notPutBack = append(notPutBack, moved[i].to)
			}
		}
		if len(notPutBack) > 0 {
			// The previous selection is restored below either way, but the
			// files that could not be put back are left where the failed
			// move put them: say so at error level, naming them, instead
			// of a warning per file that then disappears into the restore.
			logfError("the file selection of %s failed and these files could not be put back where they were: %s", id, strings.Join(notPutBack, ", "))
		}
	} else {
		if dropped > 0 {
			logf("file selection of %s: %d empty files dropped instead of being copied", id, dropped)
		}
		d.setSelection(id, priorities)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.moving, id)
	if meta, ok := d.state.Torrents[id]; ok && moveErr != nil {
		// The new priorities were saved before the goroutine started:
		// restore the previous ones, in the state and (below) in the
		// engine, exactly as the stop-timeout path above does.
		meta.FilePriorities = previous
		meta.Error = "file selection failed: " + moveErr.Error()
		d.setSelection(id, previous)
		logf("file selection of %s: %v", id, moveErr)
	}
	if wasRunning && moveErr == nil {
		if err := t.Start(); err != nil {
			logf("restart after file selection of %s: %v", id, err)
		}
	}
	d.saveLocked()
	d.poke()
}

// selectionDropsEmpty reports whether a selection change can drop the files
// instead of moving them: the torrent is downloading and not one piece has been
// verified, so every file on disk is empty. A stopped torrent may hold data
// that was never checked, and a finished one must never lose it.
func selectionDropsEmpty(stats torrent.Stats) bool {
	return stats.Status == torrent.Downloading && stats.Pieces.Have == 0 && stats.Bytes.Completed == 0
}

// dropEmptyFile removes a file that holds no downloaded piece instead of
// moving it to its new place: the engine recreates it, empty and with its final
// size, where the selection wants it when the torrent starts again. A missing
// source is not an error: the file may already be at the destination.
func dropEmptyFile(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.Remove(from); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// relocateFile moves one file (rename, or copy across filesystems). A
// missing source is not an error: nothing was downloaded yet.
func relocateFile(from, to string) error {
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, err := os.Stat(to); err == nil {
		return fmt.Errorf("%s already exists", to)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.Rename(from, to); err == nil {
		return nil
	} else if !isCrossDevice(err) {
		return err
	}
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := copyFile(from, to, info.Mode().Perm()); err != nil {
		_ = os.Remove(to)
		return err
	}
	removeMovedSource(from)
	return nil
}

// selectOnlyJob carries a BEP 53 magnet "so" selection from the tick loop
// (under d.mu) to applySelectOnly (outside d.mu).
type selectOnlyJob struct {
	id     string
	wanted []int
}

// applySelectOnly turns a BEP 53 magnet "so" selection into explicit file
// priorities once metadata is available, and drops the engine-side seed so the
// recorded selection is authoritative. It runs outside d.mu (setFilePriorities
// takes it) and must not block the tick for long: setFilePriorities stops the
// torrent and returns, with the relocation done in a goroutine.
func (d *Daemon) applySelectOnly(id string, wanted []int) {
	d.mu.Lock()
	t, _ := d.findLocked(id)
	d.mu.Unlock()
	if t == nil {
		return
	}
	files, err := t.Files()
	if err != nil || len(files) == 0 {
		// Metadata not ready after all: put the request back and retry.
		d.mu.Lock()
		if meta, ok := d.state.Torrents[id]; ok && len(meta.SelectOnly) == 0 {
			meta.SelectOnly = wanted
			d.dirty = true
		}
		d.mu.Unlock()
		return
	}
	want := make(map[int]struct{}, len(wanted))
	for _, i := range wanted {
		if i >= 0 {
			want[i] = struct{}{}
		}
	}
	priorities := make([]int, len(files))
	anyWanted := false
	for i := range files {
		if _, ok := want[i]; ok {
			priorities[i] = 4
			anyWanted = true
		}
	}
	if !anyWanted {
		logf("select-only %s: no valid file index in %v", id, wanted)
		t.ClearSelectOnly()
		return
	}
	if err := d.setFilePriorities(id, priorities); err != nil {
		logf("select-only %s: %v", id, err)
		return
	}
	t.ClearSelectOnly()
}
