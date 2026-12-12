package main

// state_save.go keeps the state file off the hot tick path.
//
// Writing the whole state — a json.MarshalIndent of every torrent and every feed
// item, measured at ~4.5 ms and 1.2 MB with a thousand torrents — while holding
// d.mu made every dirty queue tick a pause for the API, the pages and the
// qBittorrent clients polling them. Swarm counts, rotations and the 5% progress
// steps dirty the state on a large share of ticks, so that was not rare.
//
// Now a dirty tick only marks the state and wakes one saver goroutine
// (scheduleSaveLocked). The saver collects the signals of a short window, then
// marshals one snapshot under d.mu (the state cannot be read outside it) and
// writes the file outside the lock. Handlers that answer "saved" still call
// saveLocked, which writes synchronously: the change is on disk when it
// returns.
//
// Both paths take saveMu, so the temporary file has exactly one writer at a
// time, and every snapshot carries a sequence number taken under d.mu: a
// coalesced write that lost the race with a later synchronous save is dropped
// instead of putting older state on disk. close stops the saver and writes the
// final state, so the last change before a shutdown is always persisted; a
// crash can lose at most one debounce window of tick bookkeeping.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
)

// syncDir flushes a directory entry to disk, so a rename inside it survives a
// power loss. Opening a directory is not possible everywhere (Windows): there
// the file Sync alone is what can be had, and a failed directory sync is not
// worth failing the write over.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// syncDirQuiet is syncDir for callers that must not fail a completed write
// over it (the state save keeps the file Sync mandatory and the directory one
// best-effort on platforms that refuse it).
func syncDirQuiet(dir string) {
	if err := syncDir(dir); err != nil {
		logfWarn("the folder %s could not be flushed to disk, so a power loss might lose the last rename: %v", dir, err)
	}
}

const (
	// stateSaveDebounce is how long the saver collects dirty signals before it
	// writes. A crash can lose at most this much tick bookkeeping (swarm
	// counts, rotations, progress steps), far less than the 60 s lifetime
	// flush, and a graceful close always writes the last state. It must stay
	// longer than the queue tick: a 300 ms window made the saver marshal the
	// whole state several times a second at 1000 torrents, more CPU than the
	// 3 s tick save it replaced. ten seconds keeps the marshal well under one
	// per tick and the crash window small.
	stateSaveDebounce = 10 * time.Second
	// stateSaveRetry is the pause before a failed write is tried again.
	stateSaveRetry = 5 * time.Second
)

// startStateSaver starts the coalescing writer. newDaemon calls it once, after
// every error path that must not leave a goroutine behind; it runs until
// stopStateSaver. A daemon with no state path (a bare test Daemon) has nothing
// to write and gets no goroutine.
func (d *Daemon) startStateSaver() {
	if d.stateWake != nil || d.opts.StatePath == "" {
		return
	}
	if d.stateDelay <= 0 {
		d.stateDelay = stateSaveDebounce
	}
	d.stateWake = make(chan struct{}, 1)
	d.stateQuit = make(chan struct{})
	d.stateDone = make(chan struct{})
	go d.runStateSaver()
}

// stopStateSaver ends the writer and waits for it to exit. close calls it
// before the final save: a snapshot taken before the last change must not reach
// the disk after it.
func (d *Daemon) stopStateSaver() {
	d.stateStopOnce.Do(func() {
		if d.stateQuit == nil {
			return
		}
		close(d.stateQuit)
		<-d.stateDone
	})
}

// scheduleSaveLocked marks the state dirty and asks the saver for a write. It
// never blocks and never touches the disk: the tick holds d.mu and must not
// wait on a file write. A bare Daemon with no saver (a test) falls back to the
// synchronous save.
func (d *Daemon) scheduleSaveLocked() {
	if d.opts.StatePath == "" {
		return
	}
	d.dirty = true
	if d.stateWake == nil {
		d.saveLocked()
		return
	}
	d.signalStateSaver()
}

// signalStateSaver wakes the saver without blocking. One pending signal is
// enough: the saver writes the whole state and coalesces everything queued
// behind it. It is a no-op on a bare Daemon that has no saver.
func (d *Daemon) signalStateSaver() {
	if d.stateWake == nil {
		return
	}
	select {
	case d.stateWake <- struct{}{}:
	default:
	}
}

// runStateSaver is the coalescing writer loop.
func (d *Daemon) runStateSaver() {
	defer close(d.stateDone)
	// retry is set after a failed write: the state was already taken off the
	// dirty flag, so the loop must snapshot again without a new signal.
	retry := false
	for {
		if retry {
			select {
			case <-d.stateQuit:
				return
			case <-time.After(stateSaveRetry):
			}
		} else {
			select {
			case <-d.stateQuit:
				return
			case <-d.stateWake:
			}
			// Coalesce: the dirty ticks that arrive during this window join the
			// write below instead of starting one each.
			timer := time.NewTimer(d.stateDelay)
			select {
			case <-d.stateQuit:
				timer.Stop()
				return
			case <-timer.C:
			}
			// A signal that arrived while waiting is already covered by the
			// snapshot below: leaving it would only cause a second identical
			// write.
			select {
			case <-d.stateWake:
			default:
			}
		}

		d.mu.Lock()
		if !d.dirty && !retry {
			d.mu.Unlock()
			continue
		}
		seq, snapshot := d.prepareSnapshotLocked()
		d.mu.Unlock()
		data, err := encodeSnapshot(snapshot)
		if err != nil {
			d.mu.Lock()
			d.dirty = true // the failed encoding must be retried
			d.mu.Unlock()
		} else {
			err = d.writeState(seq, data)
		}
		retry = err != nil
	}
}

// prepareSnapshotLocked takes a deep, consistent copy of the state and numbers
// the snapshot. The caller holds d.mu only for the copy: the expensive JSON
// encoding runs on encodeSnapshot outside the lock.
func (d *Daemon) prepareSnapshotLocked() (uint64, *persistedState) {
	d.state.BadTrackers = d.trackers.disabledSnapshot()
	snapshot := cloneState(&d.state)
	d.stateSeq++
	d.dirty = false
	return d.stateSeq, snapshot
}

// encodeSnapshot marshals a snapshot taken under the daemon lock. The state
// can keep changing while this runs without the handlers waiting for it.
func encodeSnapshot(snapshot *persistedState) ([]byte, error) {
	dropNonFiniteRatios(snapshot)
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		logfError("cannot encode state: %v", err)
		return nil, err
	}
	return data, nil
}

// writeState writes one snapshot atomically and durably. saveMu is what keeps
// the temporary file to a single writer; a snapshot older than the one already
// on disk is dropped, so a slow coalesced write can never undo a handler's
// synchronous save.
//
// Durability: the temporary file is synced before it replaces the state, the
// previous state is kept as StatePath+".bak" (rotated on every successful
// write, so the backup is always the last good state before this one), and the
// folder is synced after the rename. A power loss can therefore leave at most
// the old state or its backup, never a truncated file with no way back:
// loadState falls back to the backup.
func (d *Daemon) writeState(seq uint64, data []byte) error {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	if seq <= d.stateWritten {
		return nil
	}
	tmp := d.opts.StatePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		logfError("cannot write state: %v", err)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		logfError("cannot write state: %v", err)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		logfError("cannot write state: %v", err)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		logfError("cannot write state: %v", err)
		return err
	}
	bak := d.opts.StatePath + ".bak"
	// After a load that recovered from the backup, the main file is known to
	// be damaged (or missing): rotating it over the backup would replace the
	// last good state with the bad one. This first successful write repairs
	// the main file instead and leaves the good backup alone; the flag is
	// cleared only once that repair is on disk, so a failed write retries
	// the same way.
	recovered := d.stateRecoveredFromBackup
	rotated := false
	if !recovered {
		if _, err := os.Lstat(d.opts.StatePath); err == nil {
			if err := os.Rename(d.opts.StatePath, bak); err != nil {
				_ = os.Remove(tmp)
				logfError("cannot replace state: %v", err)
				return err
			}
			rotated = true
		}
	}
	if err := os.Rename(tmp, d.opts.StatePath); err != nil {
		// Never leave the temporary behind when the replace fails, and put
		// the previous state back where it was.
		_ = os.Remove(tmp)
		if rotated {
			_ = os.Rename(bak, d.opts.StatePath)
		}
		logfError("cannot replace state: %v", err)
		return err
	}
	if recovered {
		d.stateRecoveredFromBackup = false
	}
	if err := syncDir(filepath.Dir(d.opts.StatePath)); err != nil {
		logfError("the folder %s could not be flushed to disk, so a power loss might lose the last rename: %v", filepath.Dir(d.opts.StatePath), err)
	}
	d.stateWritten = seq
	d.stateWrites.Add(1)
	return nil
}

// readStateFile loads and validates one state file.
func readStateFile(path string) (*persistedState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var loaded persistedState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return nil, fmt.Errorf("corrupted state file %s: %w", path, err)
	}
	return &loaded, nil
}

// dropNonFiniteRatios resets a NaN or infinite seed ratio to "inherit the
// global one" in a snapshot about to be written. The API refuses such values
// now, but a state that already holds one would otherwise fail every save
// from here on (JSON cannot encode it). The snapshot is a clone, so the live
// state is left to the next accepted change.
func dropNonFiniteRatios(snapshot *persistedState) {
	if snapshot == nil {
		return
	}
	for _, meta := range snapshot.Torrents {
		if meta != nil && (math.IsNaN(meta.SeedRatio) || math.IsInf(meta.SeedRatio, 0)) {
			meta.SeedRatio = -1
		}
	}
}
