package main

// Tests for the fix-round-2 verification findings: move-intent links and
// errors, destination conflicts, partial-move rollback, the transient-error
// retry actually starting, selection timeouts, the trash sweep and the
// state backup rotation after a recovery.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// D1-link: when the save path already adopted the destination, the pending
// intent is spent only once the library link really points there; a link
// that cannot be repointed keeps the intent for the next restart.
func TestReconcilePendingMoveEqualSavePathRepointsLinkOrKeepsIntent(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 100_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "seeding", func() bool { return stateOf(d, hash) == "seeding" })

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	id := tor.ID()
	meta.UserPaused = true
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "payload.bin"), filepath.Join(dst, "payload.bin")); err != nil {
		t.Fatal(err)
	}
	// A real directory where the link should be: pointLink refuses it.
	if err := os.Remove(d.linkPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d.linkPath(id), 0o755); err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	meta.SavePath = dst
	meta.PendingMoveDest = dst
	meta.Error = "move failed: cannot repoint the link"
	d.reconcileLocked()
	if meta.PendingMoveDest != dst {
		t.Fatalf("pending move = %q, want the intent kept while the link cannot be repointed", meta.PendingMoveDest)
	}
	if err := os.RemoveAll(d.linkPath(id)); err != nil {
		t.Fatal(err)
	}
	d.reconcileLocked()
	if meta.PendingMoveDest != "" || meta.Error != "" {
		t.Fatalf("pending %q, error %q: want the intent spent and the settled move's error cleared", meta.PendingMoveDest, meta.Error)
	}
	if link, ok := d.readLink(id); !ok || filepath.Clean(link) != filepath.Clean(dst) {
		t.Fatalf("link = %q (%v), want %q", link, ok, dst)
	}
	d.mu.Unlock()
}

// D1-error: an adopted move must not stay queue-blocked by the error of the
// interrupted attempt.
func TestReconcilePendingMoveAdoptionClearsPreviousError(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 100_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "seeding", func() bool { return stateOf(d, hash) == "seeding" })

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	meta.UserPaused = true
	meta.Error = "move failed: link"
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "payload.bin"), filepath.Join(dst, "payload.bin")); err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.SavePath != dst || meta.Error != "" {
		t.Fatalf("save path %q, error %q: want the destination adopted and the old move error cleared", meta.SavePath, meta.Error)
	}
}

// D1-preexisting: a destination that already holds the payload is refused
// synchronously, before the torrent is stopped and before any intent is
// persisted — for a single root (even just an empty folder) and per file.
func TestMoveRefusesDestinationThatAlreadyContainsPayload(t *testing.T) {
	d := newTestDaemon(t)

	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 30_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	dst := filepath.Join(t.TempDir(), "library")
	writeTestFile(t, filepath.Join(dst, "payload.bin"), "someone else's")
	if err := d.move(hash, dst, false); err == nil || !strings.Contains(err.Error(), "destination already contains") {
		t.Fatalf("move = %v, want a synchronous destination conflict", err)
	}
	id := torrentID(d, hash)
	d.mu.Lock()
	meta := d.state.Torrents[id]
	if meta.PendingMoveDest != "" || d.moving[meta.ID] {
		t.Fatalf("pending %q, moving %v: want no intent persisted and no move started", meta.PendingMoveDest, d.moving[meta.ID])
	}
	d.mu.Unlock()

	src2 := filepath.Join(t.TempDir(), "src2")
	data2 := makeMultiTorrent(t, src2, "Season", []int{30_000, 30_000})
	hash2, _, err := d.add(addRequest{TorrentData: data2, Destination: src2, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash2)
	dst2 := filepath.Join(t.TempDir(), "library2")
	if err := os.MkdirAll(filepath.Join(dst2, "Season"), 0o755); err != nil { // an empty folder is enough
		t.Fatal(err)
	}
	if err := d.move(hash2, dst2, false); err == nil || !strings.Contains(err.Error(), "destination already contains") {
		t.Fatalf("move to a destination with an empty payload folder = %v, want a synchronous conflict", err)
	}
}

// D1-preexisting (adoption side): a destination holding only part of a
// multi-file payload — or merely an empty root folder — is not adopted.
func TestReconcilePendingMoveDoesNotAdoptIncompleteDestination(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeMultiTorrent(t, src, "Season", []int{30_000, 40_000})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	id := torrentID(d, hash)

	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(filepath.Join(dst, "Season"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "Season", "part1.bin"), filepath.Join(dst, "Season", "part1.bin")); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	meta := d.state.Torrents[id]
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.SavePath != src {
		t.Fatalf("save path = %q, want the source: a partial destination must not be adopted", meta.SavePath)
	}
	if meta.PendingMoveDest != "" {
		t.Fatalf("pending move = %q, want the spent intent cleared", meta.PendingMoveDest)
	}
	// The file the crashed move had renamed is back at the source.
	if _, err := os.Stat(filepath.Join(src, "Season", "part1.bin")); err != nil {
		t.Fatalf("part1.bin is not back at the source: %v", err)
	}
	d.mu.Unlock()

	// An empty root folder at the destination is not the payload either.
	emptyDst := filepath.Join(t.TempDir(), "empty-library")
	if err := os.MkdirAll(filepath.Join(emptyDst, "Season"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	meta.PendingMoveDest = emptyDst
	d.reconcileLocked()
	if meta.SavePath != src {
		t.Fatalf("save path = %q, want the source: an empty folder must not be adopted as the payload", meta.SavePath)
	}
}

// D1-partial: a crash mid-move of loose files left some at the destination
// and the rest at the source; reconciliation puts the moved ones back.
func TestReconcilePendingMoveRollsBackPartialLooseFiles(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	data := makeLayoutTorrent(t, src, "Pack", []layoutFile{{"e1.bin", 20_000}, {"sub/e2.bin", 15_000}})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, ContentLayout: "NoSubfolder", Paused: true, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	meta.UserPaused = true
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "e1.bin"), filepath.Join(dst, "e1.bin")); err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.SavePath != src || meta.PendingMoveDest != "" {
		t.Fatalf("save path %q, pending %q: want the source and no intent", meta.SavePath, meta.PendingMoveDest)
	}
	if _, err := os.Stat(filepath.Join(src, "e1.bin")); err != nil {
		t.Fatalf("e1.bin is not back at the source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, "sub", "e2.bin")); err != nil {
		t.Fatalf("e2.bin left the source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "e1.bin")); err == nil {
		t.Fatal("e1.bin stayed at the destination after the rollback")
	}
}

// D1-stuck: when the files of an interrupted move cannot all be put back,
// the intent is kept (so a later restart retries the rollback) and the
// torrent is visibly blocked by the stuck-rollback error instead of silently
// resuming from the incomplete source. A new move is refused for the same
// reason rather than overwriting the kept intent; once the way back is free,
// the next reconciliation finishes the rollback and clears both.
func TestReconcilePendingMoveKeepsIntentWhenRollbackStuck(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	data := makeLayoutTorrent(t, src, "Pack", []layoutFile{{"e1.bin", 20_000}, {"sub/e2.bin", 15_000}})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, ContentLayout: "NoSubfolder", Paused: true, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	meta.UserPaused = true
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(filepath.Join(dst, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "sub", "e2.bin"), filepath.Join(dst, "sub", "e2.bin")); err != nil {
		t.Fatal(err)
	}
	// A regular file where the subfolder was: e2.bin cannot be moved back.
	if err := os.Remove(filepath.Join(src, "sub")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "sub"), "a file blocks the way back")

	d.mu.Lock()
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.PendingMoveDest != dst || meta.SavePath != src {
		t.Fatalf("pending %q, save path %q: want the intent kept at the source while the rollback is stuck", meta.PendingMoveDest, meta.SavePath)
	}
	if !strings.Contains(meta.Error, "could not be undone completely") || !strings.Contains(meta.Error, "e2.bin") {
		t.Fatalf("error %q: want the stuck rollback recorded on the torrent", meta.Error)
	}
	if _, err := os.Stat(filepath.Join(dst, "sub", "e2.bin")); err != nil {
		t.Fatalf("e2.bin left the destination although it could not be put back: %v", err)
	}
	d.mu.Unlock()

	// A move elsewhere is refused with that error, not started over the
	// kept intent (which would orphan the file left at dst).
	third := filepath.Join(t.TempDir(), "elsewhere")
	if err := d.move(hash, third, false); err == nil || !strings.Contains(err.Error(), "could not be undone completely") {
		t.Fatalf("move = %v, want the stuck rollback refused", err)
	}
	d.mu.Lock()
	if meta.PendingMoveDest != dst || d.moving[meta.ID] {
		t.Fatalf("pending %q, moving %v: want the intent kept and no move started", meta.PendingMoveDest, d.moving[meta.ID])
	}
	d.mu.Unlock()

	// The way back is free again: the next reconciliation (a later restart
	// would do the same) puts e2.bin back and spends intent and error.
	if err := os.Remove(filepath.Join(src, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.SavePath != src || meta.PendingMoveDest != "" || meta.Error != "" {
		t.Fatalf("save path %q, pending %q, error %q: want the source, no intent and no error once the rollback completes", meta.SavePath, meta.PendingMoveDest, meta.Error)
	}
	if _, err := os.Stat(filepath.Join(src, "sub", "e2.bin")); err != nil {
		t.Fatalf("e2.bin is not back at the source after the retried rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "sub", "e2.bin")); err == nil {
		t.Fatal("e2.bin stayed at the destination after the retried rollback")
	}
}

// D5: the retry decision. An error is counted when it (re)appears, the
// backoff then excludes the torrent, and at expiry the latch is cleared in
// that same tick so the queue plan includes it — without the stale reported
// error burning further attempts while it waits for its start.
func TestEngineErrorStepExpiryClearsLatchAndRetryCanStart(t *testing.T) {
	d := &Daemon{}
	rt := &runtimeInfo{}
	meta := &torrentMeta{ID: "x", Hash: "abc"}
	transient := errors.New("connection reset by peer")
	t0 := time.Unix(1_700_000_000, 0)
	waiting := func(now time.Time) bool { return !rt.errNext.IsZero() && now.Before(rt.errNext) }

	// The error appears: counted once, backoff armed, queue excluded.
	d.engineErrorStep(rt, meta, "Show", transient, false, false, t0)
	if rt.errAttempts != 1 || !rt.errCounted || !rt.errNext.Equal(t0.Add(engineErrorBackoff(1))) || meta.Error != "" {
		t.Fatalf("after appearance: attempts %d counted %v next %v meta %q", rt.errAttempts, rt.errCounted, rt.errNext, meta.Error)
	}
	// Re-reads of the same error during the backoff neither recount nor re-arm.
	d.engineErrorStep(rt, meta, "Show", transient, false, false, t0.Add(time.Second))
	if rt.errAttempts != 1 || !rt.errNext.Equal(t0.Add(engineErrorBackoff(1))) || !waiting(t0.Add(time.Second)) {
		t.Fatalf("during backoff: attempts %d next %v waiting %v", rt.errAttempts, rt.errNext, waiting(t0.Add(time.Second)))
	}
	// Expiry: the latch clears now, attempts are kept, and this tick's queue
	// plan sees an eligible torrent.
	expiry := t0.Add(engineErrorBackoff(1))
	d.engineErrorStep(rt, meta, "Show", transient, false, false, expiry)
	if !rt.errNext.IsZero() || meta.Error != "" || rt.errAttempts != 1 || waiting(expiry) {
		t.Fatalf("at expiry: next %v meta %q attempts %d waiting %v, want cleared and eligible", rt.errNext, meta.Error, rt.errAttempts, waiting(expiry))
	}
	// The stopped engine keeps reporting the error while the torrent waits
	// for a slot: still no recount, still eligible.
	d.engineErrorStep(rt, meta, "Show", transient, false, false, expiry.Add(10*time.Second))
	if rt.errAttempts != 1 || waiting(expiry.Add(10*time.Second)) {
		t.Fatalf("waiting for a slot: attempts %d waiting %v, want 1 and eligible", rt.errAttempts, waiting(expiry.Add(10*time.Second)))
	}
	// The queue starts it; the error reappearing afterwards is a new
	// failure, counted with the next backoff step.
	noteEngineErrorRetryStarted(rt)
	restart := expiry.Add(20 * time.Second)
	d.engineErrorStep(rt, meta, "Show", transient, false, false, restart)
	if rt.errAttempts != 2 || !rt.errNext.Equal(restart.Add(engineErrorBackoff(2))) {
		t.Fatalf("after the failed restart: attempts %d next %v, want 2 and the second backoff", rt.errAttempts, rt.errNext)
	}
	// A run proves the error transient: everything resets.
	d.engineErrorStep(rt, meta, "Show", nil, true, false, restart.Add(time.Second))
	if rt.errAttempts != 0 || rt.errCounted || !rt.errNext.IsZero() {
		t.Fatalf("after a run: attempts %d counted %v next %v, want a clean slate", rt.errAttempts, rt.errCounted, rt.errNext)
	}
	// Past the cap, a transient error becomes permanent...
	rt.errAttempts = engineErrorMaxAttempts
	d.engineErrorStep(rt, meta, "Show", transient, false, false, restart.Add(2*time.Second))
	if meta.Error != transient.Error() || !rt.errNext.IsZero() {
		t.Fatalf("past the cap: meta %q next %v, want permanent", meta.Error, rt.errNext)
	}
	// ...and a fatal error is permanent at once.
	meta2 := &torrentMeta{ID: "y", Hash: "def"}
	rt2 := &runtimeInfo{}
	d.engineErrorStep(rt2, meta2, "Show", errors.New("invalid torrent file"), false, false, t0)
	if meta2.Error == "" || rt2.errAttempts != 0 {
		t.Fatalf("fatal: meta %q attempts %d, want permanent with no tries spent", meta2.Error, rt2.errAttempts)
	}
}

// D5-start-failed: releasing the latch happens on the Start outcome, not on
// the queue plan. When Start fails the torrent never ran, so the stale error
// keeps being re-read without recounting or re-arming; only a successful
// start makes a reappearing error count as the next failure.
func TestEngineErrorStartOutcomeReleasesLatchOnlyOnSuccess(t *testing.T) {
	d := &Daemon{}
	rt := &runtimeInfo{}
	meta := &torrentMeta{ID: "x", Hash: "abc"}
	transient := errors.New("connection reset by peer")
	t0 := time.Unix(1_700_000_000, 0)

	d.engineErrorStep(rt, meta, "Show", transient, false, false, t0)
	if rt.errAttempts != 1 || !rt.errCounted {
		t.Fatalf("after appearance: attempts %d counted %v, want 1 and true", rt.errAttempts, rt.errCounted)
	}
	expiry := t0.Add(engineErrorBackoff(1))
	d.engineErrorStep(rt, meta, "Show", transient, false, false, expiry)
	if !rt.errNext.IsZero() || !rt.errCounted || rt.errAttempts != 1 {
		t.Fatalf("at expiry: next %v counted %v attempts %d, want the latch kept for the start", rt.errNext, rt.errCounted, rt.errAttempts)
	}

	// Start fails: the latch stays set, and the still-reported error is
	// re-read on following ticks without burning an attempt or re-arming
	// the backoff (errNext stays cleared, so the queue keeps it eligible).
	noteEngineErrorStartOutcome(rt, false)
	for i := 1; i <= 3; i++ {
		now := expiry.Add(time.Duration(i) * time.Second)
		d.engineErrorStep(rt, meta, "Show", transient, false, false, now)
		if rt.errAttempts != 1 || !rt.errCounted || !rt.errNext.IsZero() || meta.Error != "" {
			t.Fatalf("after failed start, tick %d: attempts %d counted %v next %v meta %q, want 1, true, cleared, empty", i, rt.errAttempts, rt.errCounted, rt.errNext, meta.Error)
		}
	}

	// A successful start releases the latch: the error coming back after it
	// is a new failure with the next backoff step.
	noteEngineErrorStartOutcome(rt, true)
	if rt.errCounted {
		t.Fatal("after a successful start the latch must be released")
	}
	restart := expiry.Add(10 * time.Second)
	d.engineErrorStep(rt, meta, "Show", transient, false, false, restart)
	if rt.errAttempts != 2 || !rt.errNext.Equal(restart.Add(engineErrorBackoff(2))) {
		t.Fatalf("after the failed restart: attempts %d next %v, want 2 and the second backoff", rt.errAttempts, rt.errNext)
	}
}

// D2 (a): on the selection stop-timeout path nothing was moved, so a running
// torrent is started again as it was and no error is left on it to keep it
// out of the queue.
func TestFinishSelectionStopTimeoutRestartsRunningTorrent(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeMultiTorrent(t, src, "Season", []int{50_000, 70_000, 40_000})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "seeding", func() bool { return stateOf(d, hash) == "seeding" })

	previous := stopWaitLimit
	stopWaitLimit = 0 // the running torrent is "still stopping" at once
	t.Cleanup(func() { stopWaitLimit = previous })

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	id := tor.ID()
	meta.FilePriorities = []int{4, 0, 0}
	d.moving[id] = true
	d.mu.Unlock()

	files, err := tor.Files()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path())
	}
	d.finishSelection(id, tor, paths, nil, skipMask([]int{4, 0, 0}), []int{4, 0, 0}, nil, src, true, false)

	d.mu.Lock()
	defer d.mu.Unlock()
	if meta.Error != "" {
		t.Fatalf("error %q: the torrent was restarted as it was, so no selection failure may stay on it", meta.Error)
	}
	if len(meta.FilePriorities) != 0 {
		t.Fatalf("priorities %v, want the previous selection restored", meta.FilePriorities)
	}
	if d.moving[id] {
		t.Fatal("the torrent is still marked as moving")
	}
	// Nothing moved: every file is still at the source.
	for _, rel := range paths {
		if _, err := os.Stat(filepath.Join(src, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("%s left the source although nothing was moved: %v", rel, err)
		}
	}
}

// D6-leak: the startup sweep removes the trash names an interrupted deletion
// left behind, one level deep, and touches nothing else.
func TestSweepTrashDirsRemovesOnlyTrashEntries(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "movie.bin"), "ours")
	writeTestFile(t, filepath.Join(dir, "movie.bin.gx-trash-0123abcd"), "leftover")
	writeTestFile(t, filepath.Join(dir, "show.gx-trash-4567ef", "inner.bin"), "leftover tree")
	writeTestFile(t, filepath.Join(dir, "sub", "nested.bin.gx-trash-89ab"), "one level only")

	removed := sweepTrashDirs([]string{dir, dir}, nil)
	if len(removed) != 2 {
		t.Fatalf("removed %v, want the two top-level trash entries", removed)
	}
	for _, path := range []string{
		filepath.Join(dir, "movie.bin"),
		filepath.Join(dir, "sub", "nested.bin.gx-trash-89ab"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("kept entry %s is gone: %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(dir, "movie.bin.gx-trash-0123abcd"),
		filepath.Join(dir, "show.gx-trash-4567ef"),
	} {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("trash entry %s survived the sweep", path)
		}
	}
}

func TestSweepOrphanedTrashLockedCoversSaveAndDataDirs(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 30_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	writeTestFile(t, filepath.Join(src, "payload.bin.gx-trash-deadbeef"), "leftover")
	writeTestFile(t, filepath.Join(d.opts.DataDir, "orphan.gx-trash-cafebabe"), "leftover")

	d.mu.Lock()
	d.sweepOrphanedTrashLocked()
	d.mu.Unlock()

	for _, path := range []string{
		filepath.Join(src, "payload.bin.gx-trash-deadbeef"),
		filepath.Join(d.opts.DataDir, "orphan.gx-trash-cafebabe"),
	} {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("orphaned trash %s survived the startup sweep", path)
		}
	}
	if _, err := os.Stat(filepath.Join(src, "payload.bin")); err != nil {
		t.Fatalf("the payload was touched by the sweep: %v", err)
	}
}

// D4-bak-rotation: the first write after loading from the backup must not
// rotate the damaged main file over the good backup; it repairs the main
// file, and only the write after that rotates again.
func TestWriteStateAfterBackupRecoveryKeepsGoodBackup(t *testing.T) {
	d := benchState(t.TempDir(), 2, 0)
	setCategory := func(category string) {
		d.mu.Lock()
		for _, meta := range d.state.Torrents {
			meta.Category = category
		}
		d.saveLocked()
		d.mu.Unlock()
	}
	setCategory("first")
	setCategory("second") // backup now holds "first"

	if err := os.WriteFile(d.opts.StatePath, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.loadState(); err != nil {
		t.Fatal(err)
	}
	if !d.stateRecoveredFromBackup {
		t.Fatal("loadState did not flag the recovery from the backup")
	}

	setCategory("third") // first write after the recovery
	if d.stateRecoveredFromBackup {
		t.Fatal("the recovery flag is still set after the first successful write")
	}
	bak, err := os.ReadFile(d.opts.StatePath + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bak), `"first"`) {
		t.Fatalf("the good backup was overwritten by the damaged main file:\n%s", bak)
	}
	main, err := os.ReadFile(d.opts.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(main), `"third"`) {
		t.Fatalf("the main state file was not repaired by the first write:\n%s", main)
	}

	setCategory("fourth") // now rotation resumes normally
	bak, err = os.ReadFile(d.opts.StatePath + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bak), `"third"`) {
		t.Fatalf("rotation did not resume after the repair:\n%s", bak)
	}
}
