package gextto

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Polls that arrive together share one health report, and every one of them
// gets it.
func TestHealthApiSharesOneReportAcrossConcurrentPolls(t *testing.T) {
	state := newTestAppState(t)
	responseCacheMu.Lock()
	delete(responseCache, "health")
	responseCacheMu.Unlock()
	const polls = 8
	var wg sync.WaitGroup
	codes := make([]int, polls)
	for i := 0; i < polls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			HealthApi(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil), state)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("poll %d answered %d", i, code)
		}
	}
}

// A poll whose client has gone does not wait for the report.
func TestHealthApiReturnsWhenTheClientLeaves(t *testing.T) {
	state := newTestAppState(t)
	responseCacheMu.Lock()
	delete(responseCache, "health")
	responseCacheMu.Unlock()
	// Hold the shared check so the poll below can only wait for it.
	release := make(chan struct{})
	started := make(chan struct{})
	go healthChecks.Do("health", func() (any, error) {
		close(started)
		<-release
		return map[string]any{}, nil
	})
	<-started
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		HealthApi(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/health", nil).WithContext(ctx), state)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the poll kept waiting for the health report after its client left")
	}
}
