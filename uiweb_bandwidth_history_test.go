package gextto

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
)

// TestRateHistoryRingKeepsNewest checks the bounded ring: once full it drops the
// oldest sample and keeps the order (oldest first).
func TestRateHistoryRingKeepsNewest(t *testing.T) {
	history := newRateHistory(3)
	base := time.Unix(0, 0)
	for i := 0; i < 5; i++ {
		history.add(rateSample{At: base.Add(time.Duration(i) * time.Second), Down: uint64(i), Up: uint64(i * 10)})
	}
	snapshot := history.snapshot()
	if len(snapshot) != 3 {
		t.Fatalf("snapshot length = %d, want 3", len(snapshot))
	}
	if history.len() != 3 {
		t.Fatalf("len = %d, want 3", history.len())
	}
	if snapshot[0].Down != 2 || snapshot[2].Down != 4 {
		t.Fatalf("oldest samples not dropped: %+v", snapshot)
	}
	if !snapshot[0].At.Before(snapshot[2].At) {
		t.Fatal("snapshot must be oldest first")
	}
}

// TestRateHistoryNilSafe: the AppState built by hand in some tests leaves the
// history nil; neither the add nor the readers may panic.
func TestRateHistoryNilSafe(t *testing.T) {
	var history *rateHistory
	history.add(rateSample{Down: 1})
	if got := history.snapshot(); got != nil {
		t.Fatalf("nil history snapshot = %v, want nil", got)
	}
	if history.len() != 0 {
		t.Fatalf("nil history len = %d, want 0", history.len())
	}
}

// trafficTestState builds a state whose effective config is fixed in the cache,
// so the view sees the limit set here instead of reloading defaults from an
// empty config path.
func trafficTestState(cfg *Config) *AppState {
	return &AppState{
		cfg:          cfg,
		config_cache: &ConfigCache{cfg: cfg, generation: ConfigGeneration(), valid: true},
		rate_history: newRateHistory(rateHistoryLen),
	}
}

// TestV2TrafficViewBuildsPointsAndLimit builds the chart from a few samples and
// a configured cap: the curves get coordinates and the limit line lands inside
// the canvas.
func TestV2TrafficViewBuildsPointsAndLimit(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	cfg.Transfer.DownloadLimitKib = 1024 // 1 MiB/s
	state := trafficTestState(&cfg)

	now := time.Now()
	for i := 0; i < 12; i++ {
		state.rate_history.add(rateSample{
			At:   now.Add(time.Duration(i-12) * time.Second),
			Down: uint64(i) * 1024,
			Up:   uint64(i) * 512,
		})
	}

	view := v2TrafficViewFrom(state)
	if !view.HasData {
		t.Fatal("expected HasData with 12 samples")
	}
	if view.DownLine == "" || view.UpLine == "" || view.DownArea == "" || view.UpArea == "" {
		t.Fatalf("missing coordinates: down=%q up=%q area=%q", view.DownLine, view.UpLine, view.DownArea)
	}
	if !view.HasLimit {
		t.Fatal("expected the configured limit line")
	}
	y, err := strconv.ParseFloat(view.LimitY, 64)
	if err != nil || y < 0 || y > trafficChartHeight {
		t.Fatalf("limit Y = %q (%v), want within [0,%d]", view.LimitY, err, trafficChartHeight)
	}
	if view.PeakDown == "" || view.ScaleLabel == "" || view.CurrentDown == "" {
		t.Fatal("expected formatted peak/scale/current labels")
	}
	// The chart top is the configured maximum speed, without the old extra
	// 15 % margin.
	if view.ScaleLabel != "1.0 MB/s" {
		t.Fatalf("scale = %q, want the configured 1.0 MB/s limit", view.ScaleLabel)
	}
}

// TestV2TrafficViewAreaStartsAtTheFirstSample: history that starts mid-window
// leaves the earlier part empty, instead of a ramp from the left edge; samples
// older than the window are not drawn.
func TestV2TrafficViewAreaStartsAtTheFirstSample(t *testing.T) {
	cfg := DefaultConfig()
	state := trafficTestState(&cfg)
	now := time.Now()
	state.rate_history.add(rateSample{At: now.Add(-rateHistoryWindow - time.Minute), Down: 9999})
	for i := 0; i < 6; i++ {
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i-6) * 10 * time.Second), Down: 4 << 20})
	}
	view := v2TrafficViewFrom(state)
	first := curveAnchors(t, view.DownArea)[0]
	if first.X < trafficChartWidth*0.9 {
		t.Fatalf("area starts at %v, want under the first sample near the right edge", first)
	}
	if strings.HasPrefix(view.DownLine, "M0,") {
		t.Fatalf("a sample older than the window was drawn: %q", view.DownLine)
	}
}

// TestV2TrafficViewAutoHasNoLimit: Auto policies lift the cap, so the chart must
// not draw a limit line (the same precedence the daemon applies).
func TestV2TrafficViewAutoHasNoLimit(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	cfg.Transfer.DownloadLimitKib = 1024
	cfg.Settings["torrent_speed_auto"] = "true"
	state := trafficTestState(&cfg)
	now := time.Now()
	for i := 0; i < 5; i++ {
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i) * time.Second), Down: 1024, Up: 512})
	}
	view := v2TrafficViewFrom(state)
	if view.HasLimit {
		t.Fatal("Auto speed must not show a limit line")
	}
	if !view.Auto {
		t.Fatal("Auto speed must be reported, not shown as no limit")
	}
}

// TestV2LiveTrafficAutoBadge checks the badge the session panel shows when the
// speed is on Auto: it says Auto instead of "Nessun limite".
func TestV2LiveTrafficAutoBadge(t *testing.T) {
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_live_traffic", v2TrafficView{
		Width:       trafficChartWidth,
		Height:      trafficChartHeight,
		Auto:        true,
		CurrentDown: "0 B/s",
		CurrentUp:   "0 B/s",
	}); err != nil {
		t.Fatalf("render v2_live_traffic: %v", err)
	}
	out := buffer.String()
	if !strings.Contains(out, `title="Auto attivo: Gextto misura la linea e adatta la velocità, senza un tetto fisso">Auto</span>`) {
		t.Fatalf("Auto badge missing in:\n%s", out)
	}
	if strings.Contains(out, "Nessun limite") {
		t.Fatalf("Auto speed shown as no limit in:\n%s", out)
	}
}

// TestV2TrafficViewNeedsTwoSamples: a single point cannot form a line, so the
// chart falls back to the "collecting" state.
func TestV2TrafficViewNeedsTwoSamples(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	state := trafficTestState(&cfg)
	state.rate_history.add(rateSample{At: time.Now(), Down: 1024, Up: 512})
	if view := v2TrafficViewFrom(state); view.HasData {
		t.Fatal("a single sample must not draw a curve")
	}
}

// TestV2TrafficViewTreatsSubKibRatesAsZero: protocol chatter under 1 KiB/s is
// idle for the session panel, so the curves sit on the baseline and the peak
// reads 0 B/s; the floor itself is kept.
func TestV2TrafficViewTreatsSubKibRatesAsZero(t *testing.T) {
	cfg := DefaultConfig()
	state := trafficTestState(&cfg)
	now := time.Now()
	for i := 0; i < 6; i++ {
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i-6) * time.Second), Down: 300, Up: 900})
	}
	view := v2TrafficViewFrom(state)
	if !view.HasData {
		t.Fatal("expected a flat chart with six samples")
	}
	if got := v2RateOrZero(rateNoiseFloor - 1); got != 0 {
		t.Fatalf("v2RateOrZero(%d) = %d, want 0", rateNoiseFloor-1, got)
	}
	if got := v2RateOrZero(rateNoiseFloor); got != rateNoiseFloor {
		t.Fatalf("v2RateOrZero(%d) = %d, want it kept", rateNoiseFloor, got)
	}
	if view.PeakDown != "0 B/s" || view.PeakUp != "0 B/s" {
		t.Fatalf("sub-floor peaks = %q/%q, want 0 B/s", view.PeakDown, view.PeakUp)
	}
	for _, point := range curveAnchors(t, view.DownLine) {
		if point.Y != trafficChartHeight {
			t.Fatalf("sub-floor point not on the baseline: %v in %q", point, view.DownLine)
		}
	}

	state.rate_history.add(rateSample{At: now, Down: rateNoiseFloor, Up: rateNoiseFloor})
	view = v2TrafficViewFrom(state)
	if view.PeakDown != "1.0 KB/s" || view.PeakUp != "1.0 KB/s" {
		t.Fatalf("rates at the floor = %q/%q, want 1.0 KB/s", view.PeakDown, view.PeakUp)
	}
}

// TestV2TrafficViewCurvesAreTheWholeTraffic: the two solid curves and the
// peaks add aMule to the torrents, so a transfer that only aMule is doing
// still reaches the chart instead of leaving it flat.
func TestV2TrafficViewCurvesAreTheWholeTraffic(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	state := trafficTestState(&cfg)
	now := time.Now()
	for i := 0; i < 6; i++ {
		state.rate_history.add(rateSample{
			At:       now.Add(time.Duration(i-6) * 10 * time.Second),
			Down:     1 << 20,
			Up:       512 << 10,
			Ed2kDown: 1 << 20,
			Ed2kUp:   512 << 10,
		})
	}
	view := v2TrafficViewFrom(state)
	if view.PeakDown != "2.0 MB/s" || view.PeakUp != "1.0 MB/s" {
		t.Fatalf("peaks = %q/%q, want the totals 2.0 MB/s and 1.0 MB/s", view.PeakDown, view.PeakUp)
	}
	wantScale := logging.HumanRate(saturatingInt64((2 << 20) + (2<<20)/5))
	if view.ScaleLabel != wantScale {
		t.Fatalf("scale = %q, want 20%% above the period peak %q", view.ScaleLabel, wantScale)
	}
	// The last point sits above the baseline proportionally to the total.
	points := curveAnchors(t, view.DownLine)
	if last := points[len(points)-1]; last.Y >= trafficChartHeight {
		t.Fatalf("last download point = %v, want it lifted off the baseline", last)
	}
	if view.CurrentEd2kDown != "" || view.CurrentEd2kUp != "" {
		t.Fatalf("eD2k breakdown = %q/%q, want none while eD2k is off", view.CurrentEd2kDown, view.CurrentEd2kUp)
	}
}

// TestHTTPDownloadsRateMeasuresTheGrowthBetweenSamples: the comics module
// reports the bytes moved, not a speed, so the chart takes the growth of those
// counters between two ticks. A new download has no baseline in its first
// interval, and one that ended is not read as a drop.
func TestHTTPDownloadsRateMeasuresTheGrowthBetweenSamples(t *testing.T) {
	id := registerHTTPDownload("Comic", "http", "https://example.test/file.cbz")
	t.Cleanup(func() { removeHTTPDownload(id) })
	updateHTTPDownload(id, func(download *ComicDownload) { download.DownloadedBytes = 1 << 20 })
	previous := map[string]uint64{}
	base := time.Now()
	if got := httpDownloadsRate(previous, base, base.Add(rateSampleInterval)); got != 0 {
		t.Fatalf("first sample = %d, want no baseline yet", got)
	}
	updateHTTPDownload(id, func(download *ComicDownload) { download.DownloadedBytes = 11 << 20 })
	if got, want := httpDownloadsRate(previous, base.Add(rateSampleInterval), base.Add(2*rateSampleInterval)), uint64(1<<20); got != want {
		t.Fatalf("rate = %d, want %d (10 MiB in one interval)", got, want)
	}
	updateHTTPDownload(id, func(download *ComicDownload) { download.Status = "completed" })
	if got := httpDownloadsRate(previous, base.Add(2*rateSampleInterval), base.Add(3*rateSampleInterval)); got != 0 {
		t.Fatalf("rate after completion = %d, want 0", got)
	}
}

// TestV2TrafficViewCountsHTTPDownloads: the direct HTTP downloads (the comics
// module) are part of the whole traffic, so a comic downloading alone lifts
// the curve and the peak and appears in the breakdown.
func TestV2TrafficViewCountsHTTPDownloads(t *testing.T) {
	cfg := DefaultConfig()
	state := trafficTestState(&cfg)
	now := time.Now()
	for i := 0; i < 6; i++ {
		state.rate_history.add(rateSample{
			At:       now.Add(time.Duration(i-6) * rateSampleInterval),
			HTTPDown: 3 << 20,
		})
	}
	view := v2TrafficViewFrom(state)
	if view.PeakDown != "3.0 MB/s" {
		t.Fatalf("peak = %q, want the HTTP download at 3.0 MB/s", view.PeakDown)
	}
	if !view.HasHTTP || view.CurrentHTTPDown != "3.0 MB/s" {
		t.Fatalf("HTTP breakdown = %v/%q, want it shown", view.HasHTTP, view.CurrentHTTPDown)
	}
}

// TestTrafficAxisTicks: the chart has speed ticks from the scale top down to
// zero and five evenly spaced time ticks across the chosen interval.
func TestTrafficAxisTicks(t *testing.T) {
	ticks := trafficYTicks(4<<20, trafficChartHeight)
	if len(ticks) != 5 {
		t.Fatalf("y ticks = %d, want 5", len(ticks))
	}
	if ticks[0].Label != "4.0 MB/s" || ticks[4].Label != "0 B/s" || ticks[0].Y != "0" || ticks[4].Y != "160" {
		t.Fatalf("y ticks = %+v", ticks)
	}
	if ticks[0].Grid || !ticks[1].Grid || !ticks[2].Grid || !ticks[3].Grid || ticks[4].Grid {
		t.Fatalf("grid flags = %+v, want only the three middle guides", ticks)
	}

	start := time.Date(2026, 1, 2, 10, 0, 0, 0, time.Local)
	hours := trafficXTicks(start, time.Hour)
	if len(hours) != 5 || hours[0] != "10:00" || hours[2] != "10:30" || hours[4] != "11:00" {
		t.Fatalf("hour x ticks = %v", hours)
	}
	days := trafficXTicks(start, 7*24*time.Hour)
	if len(days) != 5 || days[0] != "02/01" || days[4] != "09/01" {
		t.Fatalf("week x ticks = %v", days)
	}
	hours36 := trafficXTicks(start, 36*time.Hour)
	if len(hours36) != 5 || hours36[0] != "02/01 10:00" {
		t.Fatalf("36 h x ticks = %v", hours36)
	}
}

// TestV2LiveTrafficTemplateRendersChart renders the fragment the SSE stream
// pushes and checks the accessible SVG plus the limit line are present.
func TestV2LiveTrafficTemplateRendersChart(t *testing.T) {
	view := v2TrafficView{
		Period: "30m", ChartLabel: trafficPeriodFor("").Chart, IdleText: trafficPeriodFor("").Idle, Live: true,
		HasData:         true,
		Width:           trafficChartWidth,
		Height:          trafficChartHeight,
		DownLine:        "M0,160 C200,100 400,40 600,0",
		DownArea:        "M0,160 C200,100 400,40 600,0 L600,160 L0,160 Z",
		UpLine:          "M0,160 C200,120 400,100 600,80",
		UpArea:          "M0,160 C200,120 400,100 600,80 L600,160 L0,160 Z",
		HasLimit:        true,
		LimitY:          "20",
		LimitLabel:      "1.0 MB/s",
		CurrentDown:     "1.0 MB/s",
		CurrentUp:       "512 KB/s",
		PeakDown:        "2.0 MB/s",
		PeakUp:          "1.0 MB/s",
		ScaleLabel:      "2.0 MB/s",
		HasHTTP:         true,
		TorrentDown:     "1.0 MB/s",
		TorrentUp:       "0 B/s",
		CurrentHTTPDown: "3.0 MB/s",
		YTicks:          trafficYTicks(2<<20, trafficChartHeight),
		XTicks:          trafficXTicks(time.Now().Add(-time.Hour), time.Hour),
	}
	var buffer bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_live_traffic", view); err != nil {
		t.Fatalf("render v2_live_traffic: %v", err)
	}
	out := buffer.String()
	for _, want := range []string{
		`id="v2-live-traffic"`,
		`class="traffic-chart"`,
		`role="img"`,
		`aria-label="Grafico del traffico totale di download e upload, ultimi 30 minuti"`,
		`traffic-line down`,
		`traffic-line up`,
		`fill="url(#v2-traffic-down)"`,
		`fill="url(#v2-traffic-up)"`,
		`<linearGradient id="v2-traffic-up"`,
		`traffic-limit`,
		// The breakdown names the HTTP downloads too, so the total is
		// explained when a comic is the only thing transferring.
		`class="muted traffic-breakdown"`,
		`>HTTP</span>`,
		`3.0 MB/s`,
		// The peaks of the window name themselves: next to the current rates
		// an unlabelled 380.6 KB/s read as a second, contradictory upload
		// speed.
		`class="muted traffic-peak"`,
		`Picco download`,
		`Picco upload`,
		`2.0 MB/s`,
		`1.0 MB/s`,
		// Speed ticks on the Y axis, time ticks on the X axis, and the guide
		// lines between them.
		`class="traffic-yaxis"`,
		`class="traffic-xaxis"`,
		`class="traffic-grid"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("traffic fragment missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, `title="Picco di download nel periodo">↓`) {
		t.Fatalf("the download peak is back to an unlabelled arrow:\n%s", out)
	}

	// Without history there is no peak to label: collecting-data note only.
	empty := view
	empty.HasData = false
	buffer.Reset()
	if err := v2Templates.ExecuteTemplate(&buffer, "v2_live_traffic", empty); err != nil {
		t.Fatalf("render v2_live_traffic without data: %v", err)
	}
	if strings.Contains(buffer.String(), "Picco download") {
		t.Fatalf("a chart without samples must not show a peak:\n%s", buffer.String())
	}
}

// TestV2TrafficViewFromNilState: the view builder never panics on a partially
// built state.
func TestV2TrafficViewFromNilState(t *testing.T) {
	view := v2TrafficViewFrom(&AppState{})
	if view.HasData || view.HasLimit {
		t.Fatal("empty state must not draw a chart")
	}
	if view.Auto {
		t.Fatal("an empty state must not claim the speed is decided by Auto")
	}
	if view.CurrentDown == "" || view.CurrentUp == "" {
		t.Fatal("current rates must be formatted even without history")
	}
}

// TestSpeedPolicyWithoutAConfig: with no configuration loaded the policy
// answers "no limit, no rule". It used to dereference the nil config and panic,
// which the traffic panel reaches whenever the first load fails (a read-only
// tree, a broken settings database) — the state a page can still be rendered
// from.
func TestSpeedPolicyWithoutAConfig(t *testing.T) {
	download, upload, source := speedPolicy(nil)
	if download != 0 || upload != 0 {
		t.Fatalf("limits = %d/%d, want none", download, upload)
	}
	if source != speedSourceBase || speedSourceIsAuto(source) {
		t.Fatalf("source = %q, want %q and not Auto", source, speedSourceBase)
	}
	if _, _, ruleSource := speedRule(nil); ruleSource != speedSourceBase {
		t.Fatalf("rule source = %q, want %q", ruleSource, speedSourceBase)
	}
	if got := parseSettingInt(nil, "any-key"); got != 0 {
		t.Fatalf("gh6_parseSettingInt(nil) = %d, want 0", got)
	}
}

// TestV2DashboardHostsTrafficPanel checks the real dashboard renders the panel
// the SSE stream refreshes.
func TestV2DashboardHostsTrafficPanel(t *testing.T) {
	state := newTestAppState(t)
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/", nil)
	if code != http.StatusOK {
		t.Fatalf("GET / -> %d", code)
	}
	for _, want := range []string{"dashboard-traffic-panel", `id="v2-live-traffic"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard missing %q", want)
		}
	}
}

// TestV2TrafficViewIdleWindow: a window of zero samples is idle (one line on
// the page instead of an empty chart); real traffic is not.
func TestV2TrafficViewIdleWindow(t *testing.T) {
	cfg := DefaultConfig()
	state := trafficTestState(&cfg)
	now := time.Now()
	for i := 0; i < 5; i++ {
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i-5) * time.Second)})
	}
	if view := v2TrafficViewFrom(state); !view.HasData || !view.Idle {
		t.Fatalf("zero samples: HasData=%v Idle=%v, want both", view.HasData, view.Idle)
	}
	state.rate_history.add(rateSample{At: now, Up: 64 * 1024})
	if view := v2TrafficViewFrom(state); view.Idle {
		t.Fatal("a window with traffic must draw the chart")
	}
}

// curveAnchors reads the points a chart path passes through: the move-to and
// the end point of each cubic segment (the control points are skipped), plus
// the line-to corners that close an area.
func curveAnchors(t *testing.T, d string) []svgXY {
	t.Helper()
	var points []svgXY
	parse := func(pair string) svgXY {
		parts := strings.SplitN(pair, ",", 2)
		if len(parts) != 2 {
			t.Fatalf("bad coordinate %q in %q", pair, d)
		}
		x, errX := strconv.ParseFloat(parts[0], 64)
		y, errY := strconv.ParseFloat(parts[1], 64)
		if errX != nil || errY != nil {
			t.Fatalf("bad coordinate %q in %q", pair, d)
		}
		return svgXY{X: x, Y: y}
	}
	fields := strings.Fields(d)
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		switch {
		case strings.HasPrefix(field, "M"), strings.HasPrefix(field, "L"):
			points = append(points, parse(field[1:]))
		case strings.HasPrefix(field, "C"):
			if index+2 >= len(fields) {
				t.Fatalf("truncated segment in %q", d)
			}
			points = append(points, parse(fields[index+2]))
			index += 2
		}
	}
	if len(points) == 0 {
		t.Fatalf("no points in %q", d)
	}
	return points
}

// TestTrafficChartScalesTwentPercentAboveThePeriodAndSmoothsBursts: the top is
// 20 % above the highest point the smoothed curve draws (no fixed 256 KB/s
// floor), a lone burst is softened by its neighbours, and the curve never
// leaves the canvas.
func TestTrafficChartScalesTwentPercentAboveThePeriodAndSmoothsBursts(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	state := trafficTestState(&cfg)
	now := time.Now()
	upValues := make([]uint64, 60)
	for i := 0; i < 60; i++ {
		if i%7 == 0 {
			upValues[i] = 4710 // a chatter burst, 4.6 KB/s
		}
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i-60) * rateSampleInterval), Ed2kUp: upValues[i]})
	}
	view := v2TrafficViewFrom(state)
	if view.PeakUp != "4.6 KB/s" {
		t.Fatalf("peak = %q, want the real 4.6 KB/s in the legend", view.PeakUp)
	}
	peak := trafficSmoothedPeak(upValues)
	wantScale := logging.HumanRate(saturatingInt64(peak + peak/5))
	if view.ScaleLabel != wantScale {
		t.Fatalf("scale = %q, want 20%% above the drawn peak %q", view.ScaleLabel, wantScale)
	}
	for _, point := range curveAnchors(t, view.UpLine) {
		if point.Y < 0 || point.Y > trafficChartHeight {
			t.Fatalf("chatter point %v outside the canvas", point)
		}
	}

	// A single burst is drawn lower than it was measured, but the chart top
	// still leaves only a 20 % margin above the highest drawn point.
	state = trafficTestState(&cfg)
	downValues := make([]uint64, 60)
	for i := 0; i < 60; i++ {
		downValues[i] = 1 << 20
		if i == 30 {
			downValues[i] = 8 << 20
		}
		state.rate_history.add(rateSample{At: now.Add(time.Duration(i-60) * rateSampleInterval), Down: downValues[i]})
	}
	view = v2TrafficViewFrom(state)
	drawnPeak := trafficSmoothedPeak(downValues)
	wantScale = logging.HumanRate(saturatingInt64(drawnPeak + drawnPeak/5))
	if view.ScaleLabel != wantScale {
		t.Fatalf("scale = %q, want 20%% above the drawn peak %q", view.ScaleLabel, wantScale)
	}
	maxY := float64(trafficChartHeight)
	for _, point := range curveAnchors(t, view.DownArea) {
		if point.Y > trafficChartHeight || point.X < 0 || point.X > trafficChartWidth {
			t.Fatalf("point %v outside the canvas", point)
		}
		if point.Y < maxY && point.Y >= 0 {
			// The area closes on the baseline, so ignore the closing corners'
			// Y=height; the curve peak sits under 20% of the height.
			if point.Y < trafficChartHeight*0.15 {
				t.Fatalf("point %v: peak too close to the top", point)
			}
		}
		if point.Y < maxY {
			maxY = point.Y
		}
	}
	if maxY > trafficChartHeight*0.3 {
		t.Fatalf("drawn peak y=%.1f, want the curve to use the height (under 30%%)", maxY)
	}
}

// TestSvgCurveStaysWithinEachSegment: the Bézier control points are kept in the
// height of their own segment, so a jump from zero to a peak and back does not
// overshoot under the baseline.
func TestSvgCurveStaysWithinEachSegment(t *testing.T) {
	d := svgCurve([]svgXY{{0, 160}, {10, 160}, {20, 0}, {30, 160}, {40, 160}})
	fields := strings.Fields(d)
	for _, field := range fields {
		pair := strings.TrimLeft(field, "MC")
		parts := strings.SplitN(pair, ",", 2)
		y, err := strconv.ParseFloat(parts[1], 64)
		if err != nil || y < 0 || y > 160 {
			t.Fatalf("coordinate %q leaves the 0..160 band in %q", field, d)
		}
	}
	if svgCurve(nil) != "" || svgCurveArea(nil, 160) != "" {
		t.Fatal("an empty series must draw nothing")
	}
}
