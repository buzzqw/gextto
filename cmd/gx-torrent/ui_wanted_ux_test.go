package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestUIWantedPauseAllResumeAll: the toolbar actions pause or resume every
// title in one request, so a list of many series does not need one click each.
func TestUIWantedPauseAllResumeAll(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	d.opts.Settings.Set(setupCompleteKey, "true")
	d.opts.Settings.Set(wantedSettingKey, `[{"name":"Show","kind":"series","seasons":"1+"},{"name":"Film","kind":"movie"}]`)
	srv := httptest.NewServer(d.routes())
	defer srv.Close()

	post := func(values url.Values) {
		t.Helper()
		resp, err := http.PostForm(srv.URL+"/ui/wanted", values)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	post(url.Values{"op": {"pause-all"}})
	for _, w := range d.wantedList() {
		if !w.Paused {
			t.Fatalf("pause-all left %q active", w.Name)
		}
	}
	post(url.Values{"op": {"resume-all"}})
	for _, w := range d.wantedList() {
		if w.Paused {
			t.Fatalf("resume-all left %q paused", w.Name)
		}
	}
}

// TestUIWantedSeasonMissing: the episode grid's per-season action marks the
// whole season missing (every episode is searched again) without touching the
// files; the backend accepts episode 0 from the JSON call it makes.
func TestUIWantedSeasonMissing(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	d.opts.Settings.Set(setupCompleteKey, "true")
	d.opts.Settings.Set(wantedSettingKey, `[{"name":"Show","kind":"series","seasons":"1+"}]`)
	w := d.wantedList()[0]
	for ep := 1; ep <= 3; ep++ {
		d.recordWantedSeen(w, 1, ep)
		d.recordWantedTaken(w, 1, ep)
	}
	if stats := d.wantedStatsFor(w); stats.Downloaded != 3 {
		t.Fatalf("setup downloaded = %d, want 3", stats.Downloaded)
	}
	srv := httptest.NewServer(d.routes())
	defer srv.Close()
	resp, err := http.PostForm(srv.URL+"/ui/wanted-episodes", url.Values{
		"op": {"missing"}, "index": {"0"}, "season": {"1"}, "episode": {"0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		OK       bool                `json:"ok"`
		Episodes []wantedEpisodeView `json:"episodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || len(out.Episodes) != 3 {
		t.Fatalf("out = %+v", out)
	}
	for _, ep := range out.Episodes {
		if ep.State != wantedEpisodeMissing {
			t.Fatalf("episode %+v state = %q, want missing", ep, ep.State)
		}
	}
}

// TestUIWantedPageHasBulkAndSeasonActions keeps the visible controls wired to
// the page: the bulk pause/resume forms and the season action in the grid
// renderer.
func TestUIWantedPageHasBulkAndSeasonActions(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	d.opts.Settings.Set(setupCompleteKey, "true")
	d.opts.Settings.Set(wantedSettingKey, `[{"name":"Show","kind":"series","seasons":"1+"}]`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8890/ui/wanted", nil)
	d.handleUIWantedGet(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`name="op" value="pause-all"`, `name="op" value="resume-all"`, `t('Season missing')`} {
		if !strings.Contains(body, want) {
			t.Errorf("wanted page missing %q", want)
		}
	}
}
