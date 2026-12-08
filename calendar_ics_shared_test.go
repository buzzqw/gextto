package gextto

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A calendar app that hangs up while the calendar is being built does not
// leave a partial calendar in the cache: the build goes on for the next
// request, which is served the complete calendar without asking TMDB again.
func TestCalendarICSBuildSurvivesAClientThatHangsUp(t *testing.T) {
	gate := make(chan struct{})
	var hits atomic.Int64
	soon := time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/42":
			_ = json.NewEncoder(w).Encode(map[string]any{"next_episode_to_air": map[string]any{"season_number": 1, "episode_number": 2, "air_date": soon}})
		case "/tv/42/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"episodes": []map[string]any{{"season_number": 1, "episode_number": 2, "air_date": soon, "name": "Soon"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	previous := tmdbAPIBaseURL
	tmdbAPIBaseURL = server.URL
	defer func() { tmdbAPIBaseURL = previous }()
	icsCache.Lock()
	icsCache.body = nil
	icsCache.Unlock()

	state := newTestAppState(t)
	cfg := *latestConfig(state)
	key := "test-key"
	cfg.TmdbAPIKey = &key
	cfg.Series = []SeriesConfig{{Name: "Show", TmdbID: "42", Enabled: true}}
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		CalendarICS(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/feed/calendar.ics", nil).WithContext(ctx), state)
		close(done)
	}()
	for hits.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the request whose client left kept waiting for the calendar")
	}
	close(gate)
	// The shared build finishes and is cached complete.
	deadline := time.Now().Add(5 * time.Second)
	for {
		icsCache.Lock()
		cached := string(icsCache.body)
		icsCache.Unlock()
		if strings.Contains(cached, "Show S01E02") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the complete calendar was not cached: %q", cached)
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := hits.Load()
	rec := httptest.NewRecorder()
	CalendarICS(rec, httptest.NewRequest(http.MethodGet, "/feed/calendar.ics", nil), state)
	if !strings.Contains(rec.Body.String(), "Show S01E02") || hits.Load() != before {
		t.Fatalf("the next request was not served from the cache: hits %d→%d, body %q", before, hits.Load(), rec.Body.String())
	}
}
