package resourcemanager

import (
	"testing"
	"time"
)

// TestIsolatedOverLimitRequestIsGranted is the liveness guarantee: a request
// bigger than the entire limit must still be served when nothing is
// outstanding, so a write buffer smaller than one piece cannot deadlock a
// download.
func TestIsolatedOverLimitRequestIsGranted(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	if !m.Request("t", 1, 20, make(chan int, 1), nil) {
		t.Fatal("an isolated over-limit request must be granted")
	}
}

// TestSecondRequestWaitsForBudget keeps the limit meaningful: while one request
// is outstanding, another that does not fit waits, then is served when the
// first is released.
func TestSecondRequestWaitsForBudget(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	if !m.Request("t", 1, 10, make(chan int, 1), nil) {
		t.Fatal("a request that fits must be granted")
	}
	notify := make(chan int, 1)
	if m.Request("t", 2, 6, notify, nil) {
		t.Fatal("a second request must wait while the budget is taken")
	}
	m.Release(10)
	select {
	case got := <-notify:
		if got != 2 {
			t.Fatalf("notified request = %d, want 2", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the queued request")
	}
	m.Release(6)
}

// TestOverLimitThenQueuedIsServed checks that after an overdraft is released,
// the next queued request gets its turn.
func TestOverLimitThenQueuedIsServed(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	if !m.Request("t", 1, 20, make(chan int, 1), nil) {
		t.Fatal("an isolated over-limit request must be granted")
	}
	notify := make(chan int, 1)
	if m.Request("t", 2, 5, notify, nil) {
		t.Fatal("a second request must wait while one is outstanding")
	}
	m.Release(20)
	select {
	case got := <-notify:
		if got != 2 {
			t.Fatalf("notified request = %d, want 2", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the queued request")
	}
	m.Release(5)
}

// TestCanceledQueuedRequestsDoNotAccumulate is the leak guard: a caller that
// gives up on a queued request leaves nothing behind. A webseed blocked by a
// full budget retries every 200 ms, so without prompt pruning the queue would
// grow for the lifetime of the manager.
func TestCanceledQueuedRequestsDoNotAccumulate(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	// Take the whole budget so every following request queues.
	if !m.Request("busy", 1, 10, make(chan int, 1), nil) {
		t.Fatal("the first request must take the budget")
	}
	for i := 0; i < 500; i++ {
		cancel := make(chan struct{})
		notify := make(chan int, 1)
		if m.Request("webseed", i, 5, notify, cancel) {
			t.Fatalf("request %d was granted over the budget", i)
		}
		close(cancel)
	}
	// The release wakes the loop: before granting anything it must drop the
	// whole abandoned queue.
	m.Release(10)

	stats := m.Stats()
	if stats.PendingKeys != 0 {
		t.Fatalf("%d canceled requests still queued", stats.PendingKeys)
	}
	if stats.AllocatedSize != 0 || stats.AllocatedObjects != 0 {
		t.Fatalf("budget drifted: size=%d objects=%d", stats.AllocatedSize, stats.AllocatedObjects)
	}
	// The budget is whole again: a request that fits is granted at once.
	if !m.Request("after", 2, 10, make(chan int, 1), nil) {
		t.Fatal("the freed budget did not grant a fitting request")
	}
	if got := m.Stats(); got.AllocatedSize != 10 || got.AllocatedObjects != 1 {
		t.Fatalf("after the new request: size=%d objects=%d", got.AllocatedSize, got.AllocatedObjects)
	}
	m.Release(10)
}

// TestAlreadyCanceledRequestIsNotQueuedOrGranted: a request whose cancel channel
// is closed before it reaches the manager is answered ungranted, changes no
// budget and leaves no entry behind. Request must also return, not block.
func TestAlreadyCanceledRequestIsNotQueuedOrGranted(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	notify := make(chan int, 1)
	cancel := make(chan struct{})
	close(cancel)
	done := make(chan bool, 1)
	go func() { done <- m.Request("gone", 7, 5, notify, cancel) }()
	select {
	case acquired := <-done:
		if acquired {
			t.Fatal("a canceled request was granted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Request blocked on a canceled request")
	}
	if stats := m.Stats(); stats.PendingKeys != 0 || stats.AllocatedSize != 0 {
		t.Fatalf("canceled request left state: pending=%d size=%d", stats.PendingKeys, stats.AllocatedSize)
	}
	select {
	case got := <-notify:
		t.Fatalf("canceled request was notified with %d", got)
	default:
	}
}

// TestCanceledRequestIsDroppedWhenTheBudgetFrees: a queued request canceled
// while waiting is not granted when room appears; the freed budget goes to the
// live request instead.
func TestCanceledRequestIsDroppedWhenTheBudgetFrees(t *testing.T) {
	m := New[int](10)
	defer m.Close()

	if !m.Request("busy", 1, 10, make(chan int, 1), nil) {
		t.Fatal("the first request must take the budget")
	}
	canceledNotify := make(chan int, 1)
	cancel := make(chan struct{})
	if m.Request("gone", 2, 4, canceledNotify, cancel) {
		t.Fatal("a request over the budget was granted")
	}
	close(cancel)
	liveNotify := make(chan int, 1)
	if m.Request("live", 3, 4, liveNotify, make(chan struct{})) {
		t.Fatal("the budget is still full")
	}
	m.Release(10)

	select {
	case got := <-liveNotify:
		if got != 3 {
			t.Fatalf("live request notified with %d, want 3", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the live request was not served")
	}
	select {
	case got := <-canceledNotify:
		t.Fatalf("a canceled request was granted %d", got)
	default:
	}
	stats := m.Stats()
	if stats.PendingKeys != 0 {
		t.Fatalf("pending keys = %d, want 0", stats.PendingKeys)
	}
	if stats.AllocatedSize != 4 || stats.AllocatedObjects != 1 {
		t.Fatalf("accounting after grant: size=%d objects=%d, want 4/1", stats.AllocatedSize, stats.AllocatedObjects)
	}
	m.Release(4)
}

// TestGrantableSkipsOverBudgetRequests locks the starvation case: a large
// request ahead of a smaller one must not hide the request that still fits.
func TestGrantableSkipsOverBudgetRequests(t *testing.T) {
	m := &ResourceManager[int64]{
		available: 5,
		objects:   1,
		requests: map[string][]request[int64]{
			"queued": {{key: "queued", n: 6}, {key: "queued", n: 5}},
		},
	}
	for trial := 0; trial < 100; trial++ {
		got, index := m.grantable()
		if got.n != 5 || index != 1 {
			t.Fatalf("trial %d: granted %d bytes at index %d, want the fitting 5-byte request", trial, got.n, index)
		}
	}
}
