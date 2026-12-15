package torrent

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
)

// A run loop blocked in a data flush longer than the health-check timeout —
// an fdatasync on a slow network share — is slow, not deadlocked: the
// watchdog must keep waiting instead of crashing the daemon.
func TestHealthCheckWaitsOutASlowFlush(t *testing.T) {
	s := &Session{
		config: Config{HealthCheckTimeout: 10 * time.Millisecond},
		closeC: make(chan struct{}),
	}
	tr := &torrent{
		commandC: make(chan func()),
		closeC:   make(chan struct{}),
		log:      logger.New("torrent test"),
		name:     "slow",
	}
	tr.syncingSince.Store(time.Now().UnixNano())

	done := make(chan bool, 1)
	go func() { done <- s.waitRunLoop(tr) }()

	// Several timeouts pass while the flush runs, then the loop answers. The
	// flush marker is never cleared: clearing it opened a window in which the
	// watchdog could read "no flush" in the instant before the command was
	// taken and crash a loop that was alive — the test lost that race on a slow
	// machine. `waitRunLoop` returns on the answer, whatever the marker says.
	time.Sleep(50 * time.Millisecond)
	(<-tr.commandC)()
	if !<-done {
		t.Fatal("waitRunLoop = false, want true once the loop answers")
	}

	// A torrent closing during the wait ends it without a crash.
	tr.syncingSince.Store(time.Now().UnixNano())
	go func() { done <- s.waitRunLoop(tr) }()
	time.Sleep(30 * time.Millisecond)
	close(tr.closeC)
	if <-done {
		t.Fatal("waitRunLoop = true after close, want false")
	}
}

// runWaitRunLoop runs waitRunLoop in a goroutine and reports its result, or
// "crash" when the watchdog panicked.
func runWaitRunLoop(s *Session, tr *torrent) <-chan string {
	out := make(chan string, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				out <- "crash"
			}
		}()
		if s.waitRunLoop(tr) {
			out <- "answered"
		} else {
			out <- "closed"
		}
	}()
	return out
}

func silentTorrent() *torrent {
	return &torrent{
		id:       "test",
		commandC: make(chan func()),
		closeC:   make(chan struct{}),
		log:      logger.New("torrent test"),
		name:     "silent",
	}
}

// When the whole process freezes — memory exhausted, the host thrashing — the
// run loop cannot answer any more than the watchdog can tick: that is a
// starved machine, not a deadlock, and crashing would only add a restart to
// it. The watchdog must wait for the loop instead.
func TestHealthCheckWaitsOutAFrozenProcess(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	oldTick, oldGap, oldNow := hostStallTick, hostStallGap, healthNow
	t.Cleanup(func() { hostStallTick, hostStallGap, healthNow = oldTick, oldGap, oldNow })
	hostStallTick, hostStallGap = time.Millisecond, time.Second
	// Every reading of the clock is a minute after the previous one: the
	// process keeps being frozen between two ticks.
	var mu sync.Mutex
	clock := time.Now()
	healthNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(time.Minute)
		return clock
	}

	s := &Session{config: Config{HealthCheckTimeout: 10 * time.Millisecond}, closeC: make(chan struct{})}
	tr := silentTorrent()
	done := runWaitRunLoop(s, tr)
	time.Sleep(60 * time.Millisecond) // several timeouts with the loop silent
	select {
	case got := <-done:
		t.Fatalf("waitRunLoop ended with %q during a frozen process, want it still waiting", got)
	default:
	}
	(<-tr.commandC)()
	if got := <-done; got != "answered" {
		t.Fatalf("waitRunLoop = %q, want answered", got)
	}
}

// A loop that does not answer for a whole timeout while the process runs
// normally is a real deadlock: the watchdog still crashes with the dump.
func TestHealthCheckCrashesOnAStuckLoop(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	oldTick := hostStallTick
	t.Cleanup(func() { hostStallTick = oldTick })
	hostStallTick = time.Millisecond

	s := &Session{config: Config{HealthCheckTimeout: 20 * time.Millisecond}, closeC: make(chan struct{})}
	if got := <-runWaitRunLoop(s, silentTorrent()); got != "crash" {
		t.Fatalf("waitRunLoop = %q, want crash", got)
	}
}

func TestAllStacksHoldsEveryGoroutine(t *testing.T) {
	b := allStacks()
	if !bytes.Contains(b, []byte("goroutine ")) || !bytes.Contains(b, []byte("TestAllStacksHoldsEveryGoroutine")) {
		t.Fatalf("allStacks() missed the running goroutine: %d bytes", len(b))
	}
}
