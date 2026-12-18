package gextto

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

// TestV2KadCheckboxOnlyWhenEd2kEnabled: the dashboard, Downloads and Esplora
// search forms offer the eD2k/Kad checkbox only while the integration is on;
// with eD2k off the checkbox disappears instead of doing nothing.
func TestV2KadCheckboxOnlyWhenEd2kEnabled(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	for _, path := range []string{"/?view=dashboard", "/?view=downloads", "/?view=search"} {
		code, body := v2Request(t, server, http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("%s -> %d", path, code)
		}
		if strings.Contains(body, `name="kad"`) {
			t.Fatalf("%s offers the Kad checkbox while eD2k is off", path)
		}
	}
	state.cfg.Settings["ed2k_enabled"] = "true"
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: state.cfg, valid: true}
	for _, path := range []string{"/?view=dashboard", "/?view=downloads", "/?view=search"} {
		code, body := v2Request(t, server, http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("%s with eD2k -> %d", path, code)
		}
		if !strings.Contains(body, `name="kad"`) {
			t.Fatalf("%s misses the Kad checkbox while eD2k is on", path)
		}
	}
}

// TestV2DashboardShowsLastCycleTimeAndDuration: "Ultimo ciclo" says when it
// ran and how long it took, not only its counters.
func TestV2DashboardShowsLastCycleTimeAndDuration(t *testing.T) {
	state := newTestAppState(t)
	at := time.Date(2026, 12, 18, 12, 34, 0, 0, time.Local)
	state.last_cycle.Set(models.CycleStats{
		DownloadsStarted: 2, GapsFilled: 1, Errors: 0,
		LastStartedAt: &at, DurationSeconds: 65,
	})
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=dashboard", nil)
	if code != http.StatusOK {
		t.Fatalf("dashboard -> %d", code)
	}
	for _, want := range []string{at.Local().Format("02/01 15:04"), logging.HumanDuration(65)} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard misses last cycle %q:\n%s", want, body)
		}
	}
}

// TestV2TrafficPeriodOutOfRangeIsClampedAndExplained: an interval outside the
// accepted range is set to the nearest bound and the page says so.
func TestV2TrafficPeriodOutOfRangeIsClampedAndExplained(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	state := trafficTestState(&cfg)
	low := v2TrafficViewFor(state, "1")
	if low.PeriodMinutes != trafficMinMinutes || !low.PeriodClamped || low.Period != "5" {
		t.Fatalf("low out-of-range view = %+v", low)
	}
	high := v2TrafficViewFor(state, "999999")
	if high.PeriodMinutes != trafficMaxMinutes || !high.PeriodClamped || high.Period != "30d" {
		t.Fatalf("high out-of-range view = %+v", high)
	}
	if standard := v2TrafficViewFor(state, "24h"); standard.PeriodClamped {
		t.Fatalf("a standard interval must not be flagged as clamped: %+v", standard)
	}
	var out bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&out, "v2_live_traffic", low); err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		`class="traffic-period-clamped"`,
		"Valore fuori intervallo: impostato a 5 minuti (da 5 a 43200).",
		`value="5"`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("clamped fragment misses %q:\n%s", want, out.String())
		}
	}
}

// TestV2SeriesPostersCachedReadsTheCacheWithoutWaiting: the Dashboard's live
// "In scarico ora" takes posters already cached and never waits on metadata.
func TestV2SeriesPostersCachedReadsTheCacheWithoutWaiting(t *testing.T) {
	const key = "series_poster:cache test show"
	CachePut(key, map[string]any{"url": "https://image.example/poster.jpg"})
	cfg := DefaultConfig()
	apiKey := "test-key"
	cfg.TmdbAPIKey = &apiKey
	got := v2SeriesPostersCached(&cfg, []string{"Cache Test Show"})
	if got["cache test show"] != "https://image.example/poster.jpg" {
		t.Fatalf("cached poster = %+v", got)
	}
}
