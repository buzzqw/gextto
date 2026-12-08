package gextto

import (
	"sync"
	"testing"
)

// After a change, the requests that arrive together share one reload of the
// configuration instead of each reading the database.
func TestLatestConfigReloadsOnceForConcurrentCallers(t *testing.T) {
	state := newTestAppState(t)
	if LatestConfig(state) == nil {
		t.Fatal("no config")
	}
	TouchConfigGeneration()
	before := state.config_cache.loads.Load()
	const callers = 16
	var start, done sync.WaitGroup
	start.Add(1)
	results := make([]*Config, callers)
	for i := 0; i < callers; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			results[i] = LatestConfig(state)
		}(i)
	}
	start.Done()
	done.Wait()
	if loads := state.config_cache.loads.Load() - before; loads != 1 {
		t.Fatalf("%d concurrent callers reloaded the configuration %d times, want 1", callers, loads)
	}
	for i, cfg := range results {
		if cfg != results[0] {
			t.Fatalf("caller %d got a different configuration than the shared reload", i)
		}
	}
}
