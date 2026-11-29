package main

import (
	"os"
	"runtime"
	"runtime/debug"
	"time"
)

// gcPercent is the GOGC the daemon runs with unless the environment sets one.
// The heap is dominated by bounded buffers (the write cache's piece buffers,
// the read cache), and the collector costs about 1 % of the CPU under a full
// download. With Go's default of 100 the heap may grow to twice the live data
// before a collection. 50 trims that headroom from the resident memory at a
// small CPU cost (docs/measurements.md).
const gcPercent = 50

// applyGCDefault sets gcPercent when GOGC is not in the environment, and
// reports whether it did.
func applyGCDefault() bool {
	if _, set := os.LookupEnv("GOGC"); set {
		return false
	}
	debug.SetGCPercent(gcPercent)
	return true
}

const (
	// idleBeforeRelease is how long the daemon must have no active download
	// before returning free heap to the OS.
	idleBeforeRelease = 5 * time.Minute
	// memoryReleaseEvery bounds how often the idle release runs.
	memoryReleaseEvery = 10 * time.Minute
	// memoryLogEvery bounds how often the idle release is worth a log line. The
	// release itself runs every ten minutes, but repeating "no active downloads
	// for 30h" every ten minutes floods the log: the first release after a
	// download and then one line per period are what the operator needs.
	memoryLogEvery = 6 * time.Hour
)

// memoryReleaseDue reports whether an idle daemon should return free heap to
// the OS. lastActive is when a download was last active (the daemon start when
// none has run yet).
func memoryReleaseDue(now, lastActive, lastRelease time.Time) bool {
	if lastActive.IsZero() || now.Sub(lastActive) < idleBeforeRelease {
		return false
	}
	return lastRelease.IsZero() || now.Sub(lastRelease) >= memoryReleaseEvery
}

// maybeReleaseMemory collects the heap retained by a finished transfer. Piece
// buffers live in per-torrent sync.Pools until a collection: after a burst the
// heap can stay at hundreds of MB while the daemon is idle, because nothing
// allocates enough to trigger a GC. debug.FreeOSMemory did the collection and
// the release in one stop-the-world pause; a plain runtime.GC at the same
// quiet cadence is enough, and the scavenger returns the free spans without
// freezing the daemon. Call without d.mu. downloading is true while the
// download rate is at least the queue's slow-rate threshold: a daemon that is
// only seeding does not need the buffers of the burst that filled them, so
// uploads alone must not keep the heap alive.
func (d *Daemon) maybeReleaseMemory(now time.Time, downloading bool) {
	if downloading {
		d.lastDownloadAt = now
		// A new idle period: its first release is news again, even when the
		// previous period logged a few minutes ago.
		d.lastMemoryLogAt = time.Time{}
		return
	}
	lastActive := d.lastDownloadAt
	if lastActive.IsZero() {
		lastActive = d.startedAt
	}
	if !memoryReleaseDue(now, lastActive, d.lastMemoryReleaseAt) {
		return
	}
	d.lastMemoryReleaseAt = now
	runtime.GC()
	if memoryLogDue(now, d.lastMemoryLogAt) {
		d.lastMemoryLogAt = now
		logfDebug("memory released: no active downloads for %s", now.Sub(lastActive).Round(time.Minute))
	}
}

// memoryLogDue limits the idle-release line: the memory is still returned
// every ten minutes, but the sentence is written once when the idle period
// starts and then every memoryLogEvery.
func memoryLogDue(now, lastLog time.Time) bool {
	return lastLog.IsZero() || now.Sub(lastLog) >= memoryLogEvery
}
