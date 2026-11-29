package filestorage

import (
	"errors"
	"os"
	"testing"
	"time"
)

// setDataSyncHook replaces the durability flush for one test. The package has
// no parallel tests, so swapping the hook is deterministic.
func setDataSyncHook(t *testing.T, hook func(*os.File) error) {
	t.Helper()
	old := dataSync
	dataSync = hook
	t.Cleanup(func() { dataSync = old })
}

// TestSyncExcludesWrites pins the lock order of the dirty-flag fix: Sync holds
// the write lock for the whole flush, so a concurrent WriteAt (or another Sync)
// cannot change the handle or the flag underneath it. With a shared lock here
// Sync would complete while this reader is held.
func TestSyncExcludesWrites(t *testing.T) {
	f := openTestFile(t, "data")
	f.mu.RLock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- f.Sync()
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("Sync returned while a reader held the lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	f.mu.RUnlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Sync after the reader released: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Sync did not finish after the reader released the lock")
	}
}

// TestSyncClearsDirtyOnlyAfterFlush checks the other half of the invariant:
// the flag must still be set while the flush runs and cleared only after it
// succeeds.
func TestSyncClearsDirtyOnlyAfterFlush(t *testing.T) {
	f := openTestFile(t, "data")
	var dirtyDuringFlush bool
	setDataSyncHook(t, func(*os.File) error {
		dirtyDuringFlush = f.dirty.Load()
		return nil
	})
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if !dirtyDuringFlush {
		t.Fatal("the dirty flag was cleared before the flush ran")
	}
	if f.dirty.Load() {
		t.Fatal("the dirty flag was not cleared after a successful flush")
	}
}

func TestFailedSyncKeepsFileDirty(t *testing.T) {
	f := openTestFile(t, "data")
	injected := errors.New("flush failed")
	setDataSyncHook(t, func(*os.File) error { return injected })
	if err := f.Sync(); !errors.Is(err, injected) {
		t.Fatalf("Sync error = %v, want the injected flush failure", err)
	}
	if !f.dirty.Load() {
		t.Fatal("a failed flush cleared the dirty flag")
	}
}

// TestReopenFlushesDirtyHandleBeforeSwap: the unflushed bytes belong to the
// old descriptor, so that is the one reopen must flush, and the flag can be
// cleared only after a successful flush.
func TestReopenFlushesDirtyHandleBeforeSwap(t *testing.T) {
	f := openTestFile(t, "data")
	old := f.file
	var synced *os.File
	setDataSyncHook(t, func(file *os.File) error {
		synced = file
		return nil
	})
	if err := f.reopen(); err != nil {
		t.Fatal(err)
	}
	if synced != old {
		t.Fatal("reopen flushed the fresh handle instead of the one holding the writes")
	}
	if f.dirty.Load() {
		t.Fatal("dirty was not cleared after the old handle was flushed")
	}
	if f.file == old {
		t.Fatal("reopen did not swap in the fresh handle")
	}
	buf := make([]byte, 4)
	if n, err := f.ReadAt(buf, 0); err != nil || n != 4 || string(buf) != "data" {
		t.Fatalf("ReadAt after reopen = %d, %v, %q; want the written bytes", n, err, buf)
	}
}

// TestReopenFailsWithoutSwappingWhenFlushFails: swallowing the flush error
// and closing the old descriptor was the way a reopen lost written bytes.
func TestReopenFailsWithoutSwappingWhenFlushFails(t *testing.T) {
	f := openTestFile(t, "data")
	old := f.file
	injected := errors.New("flush failed")
	setDataSyncHook(t, func(*os.File) error { return injected })
	if err := f.reopen(); !errors.Is(err, injected) {
		t.Fatalf("reopen error = %v, want the injected flush failure", err)
	}
	if f.file != old {
		t.Fatal("the handle was swapped despite a failed flush")
	}
	if !f.dirty.Load() {
		t.Fatal("the dirty flag was lost after a failed flush")
	}
}

// TestRecoverFaultReraisesOtherPanics: the fault guard must not turn an
// ordinary bug into an I/O error.
func TestRecoverFaultReraisesOtherPanics(t *testing.T) {
	var err error
	got := func() (r any) {
		defer func() { r = recover() }()
		defer recoverFault(false, &err)
		panic("ordinary panic")
	}()
	if got != "ordinary panic" {
		t.Fatalf("recovered %v, want the original panic", got)
	}
	if err != nil {
		t.Fatalf("an ordinary panic became an error: %v", err)
	}
}
