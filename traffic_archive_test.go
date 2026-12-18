package gextto

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Samples fold into 10-minute averages with their peak; a restart inside the
// same 10 minutes takes the saved bucket back instead of counting it twice.
func TestTrafficArchiveFoldsSamplesAndSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), trafficArchiveFile)
	archive := newTrafficArchive(path)
	base := time.Now().Truncate(trafficBucketSpan).Add(-3 * trafficBucketSpan)
	archive.record(rateSample{At: base, Down: 2 << 20, Up: 1 << 20})
	archive.record(rateSample{At: base.Add(10 * time.Second), Down: 4 << 20, Up: 1 << 20})
	// The next bucket closes the first one and saves it.
	archive.record(rateSample{At: base.Add(trafficBucketSpan), Down: 1 << 20})
	archive.flush()

	reloaded := newTrafficArchive(path)
	got := reloaded.since(base.Add(-time.Minute))
	if len(got) != 2 {
		t.Fatalf("buckets after reload = %d, want 2: %+v", len(got), got)
	}
	if got[0].Down != 3<<20 || got[0].PeakDown != 4<<20 || got[0].Samples != 2 {
		t.Fatalf("first bucket = %+v, want average 3 MiB/s, peak 4 MiB/s, 2 samples", got[0])
	}
	// One more sample in the second bucket after the restart: averaged with
	// the saved one, not a second bucket.
	reloaded.record(rateSample{At: base.Add(trafficBucketSpan + 20*time.Second), Down: 3 << 20})
	got = reloaded.since(base.Add(-time.Minute))
	if len(got) != 2 || got[1].Samples != 2 || got[1].Down != 2<<20 {
		t.Fatalf("second bucket after restart = %+v, want 2 samples averaging 2 MiB/s", got)
	}
}

// Only the last 30 days are kept.
func TestTrafficArchiveDropsBucketsOlderThanThirtyDays(t *testing.T) {
	archive := newTrafficArchive("")
	old := time.Now().Add(-trafficArchiveRetention - time.Hour)
	archive.record(rateSample{At: old, Down: 1 << 20})
	archive.record(rateSample{At: time.Now(), Down: 1 << 20})
	if got := archive.since(old.Add(-time.Hour)); len(got) != 1 {
		t.Fatalf("buckets kept = %d, want only the recent one: %+v", len(got), got)
	}
}

// Merging slices keeps the averages weighted by samples and the highest peak.
func TestGroupTrafficBucketsWeightsAveragesAndKeepsPeaks(t *testing.T) {
	hour := time.Now().Truncate(time.Hour).Unix()
	got := groupTrafficBuckets([]trafficBucket{
		{Start: hour, Down: 100, PeakDown: 500, Samples: 1},
		{Start: hour + 600, Down: 400, PeakDown: 900, Samples: 3},
		{Start: hour + 3600, Down: 50, PeakDown: 60, Samples: 2},
	}, time.Hour)
	if len(got) != 2 {
		t.Fatalf("groups = %+v, want 2", got)
	}
	if got[0].Down != 325 || got[0].PeakDown != 900 || got[0].Samples != 4 {
		t.Fatalf("first hour = %+v, want weighted average 325 and peak 900", got[0])
	}
}

// The long periods draw the saved history and do not follow the live stream;
// the interval is the spinner, showing the chosen minutes.
func TestTrafficViewLongPeriodsDrawTheSavedHistory(t *testing.T) {
	state := &AppState{rate_history: newRateHistory(rateHistoryLen)}
	archive := newTrafficArchive("")
	state.rate_history.setArchive(archive)
	start := time.Now().Add(-5 * time.Hour)
	for at := start; at.Before(time.Now()); at = at.Add(time.Minute) {
		archive.record(rateSample{At: at, Down: 3 << 20, Up: 1 << 20})
	}
	view := v2TrafficViewFor(state, "24h")
	if view.Period != "24h" || view.Live || !view.HasData || view.Idle || view.DownLine == "" {
		t.Fatalf("24 h view = period %q live %v data %v idle %v", view.Period, view.Live, view.HasData, view.Idle)
	}
	if view.PeriodMinutes != 1440 || view.MinMinutes != trafficMinMinutes || view.MaxMinutes != trafficMaxMinutes {
		t.Fatalf("24 h spinner = %d in [%d,%d]", view.PeriodMinutes, view.MinMinutes, view.MaxMinutes)
	}
	if view.ChartLabel != "Grafico del traffico totale di download e upload, ultime 24 ore" {
		t.Fatalf("24 h chart label = %q", view.ChartLabel)
	}
	// An unknown period is the live half hour.
	if live := v2TrafficViewFor(state, "nonsense"); live.Period != "30m" || !live.Live || live.PeriodMinutes != 30 {
		t.Fatalf("unknown period = %q live %v minutes %d", live.Period, live.Live, live.PeriodMinutes)
	}
	// A custom interval is kept as minutes and gets its own phrasing.
	custom := v2TrafficViewFor(state, "120")
	if custom.Period != "120" || custom.PeriodMinutes != 120 || custom.PeriodArg != 2 || custom.Live {
		t.Fatalf("120 minute view = %+v", custom)
	}
	if got := fmt.Sprintf(custom.PeriodLabel, custom.PeriodArg); got != "Ultime 2 ore" {
		t.Fatalf("120 minute label = %q", got)
	}
	if got := fmt.Sprintf(custom.IdleText, custom.PeriodArg); got != "Nessun trasferimento nelle ultime 2 ore." {
		t.Fatalf("120 minute idle text = %q", got)
	}
	// A custom interval inside the in-memory window follows the live stream.
	near := v2TrafficViewFor(state, "20")
	if near.Period != "20" || near.PeriodMinutes != 20 || !near.Live || near.PeriodArg != 20 {
		t.Fatalf("20 minute view = %+v", near)
	}

	var out strings.Builder
	if err := v2Templates.ExecuteTemplate(&out, "v2_live_traffic", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		`data-period="24h"`, `data-live="0"`,
		`hx-get="/dashboard/traffic?period=24h"`,
		`type="number" name="period" min="5" max="43200" step="1" value="1440"`,
		`role="img"`,
		`>Ultime 24 ore</span>`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("24 h fragment misses %q:\n%s", want, out.String())
		}
	}
}
