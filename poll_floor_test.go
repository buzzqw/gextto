package gextto

import (
	"testing"
	"time"
)

// TestEffectivePollInterval pins the throttle floor: a configured interval of
// 0 (eager) still throttles at 250 ms in the sync paths, so back-to-back
// List() calls cannot turn into an HTTP fetch per call.
func TestEffectivePollInterval(t *testing.T) {
	cases := map[time.Duration]time.Duration{
		0:                       250 * time.Millisecond,
		-1:                      250 * time.Millisecond,
		100 * time.Millisecond:  250 * time.Millisecond,
		250 * time.Millisecond:  250 * time.Millisecond,
		1500 * time.Millisecond: 1500 * time.Millisecond,
	}
	for configured, want := range cases {
		if got := effectivePollInterval(configured); got != want {
			t.Errorf("effectivePollInterval(%v) = %v, want %v", configured, got, want)
		}
	}
}

// TestGxEnginePollZeroIsFloored drives the real sync path with poll_interval
// 0: the second immediate List serves the cache, and only after the throttle
// clock is reset (listNow) does the daemon state change appear.
func TestGxEnginePollZeroIsFloored(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading", SavePath: "/dl", Progress: 10, TotalSize: 100, TotalDone: 10, HasMetadata: true})
	views := engine.List()
	if len(views) != 1 || views[0].Progress != 10 {
		t.Fatalf("first List = %+v", views)
	}
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading", SavePath: "/dl", Progress: 20, TotalSize: 100, TotalDone: 20, HasMetadata: true})
	views = engine.List()
	if len(views) != 1 || views[0].Progress != 10 {
		t.Fatalf("second immediate List must serve the throttled cache, got %+v", views)
	}
	views = engine.listNow()
	if len(views) != 1 || views[0].Progress != 20 {
		t.Fatalf("forced sync = %+v, want the new progress", views)
	}
}
