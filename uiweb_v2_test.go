package gextto

// uiweb_v2_test.go covers the isolated SSR+HTMX interface served at the root.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/bwschedule"
	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

// v2Request always sends HX-Request, exactly like the browser does for the HTMX
// actions (the handlers answer a redirect without it).
func v2Request(t *testing.T, server *httptest.Server, method, path string, form url.Values) (int, string) {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequest(method, server.URL+path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	request.Header.Set("HX-Request", "true")
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: read: %v", method, path, err)
	}
	return response.StatusCode, string(raw)
}

// TestV2DetailCapsFollowCapabilityMatrix locks in that the detail-tab controls
// are derived from capabilityLevels: the expected flags per engine are asserted
// explicitly, so an unintended matrix edit (or a new hand-kept map) is caught.
func TestV2DetailCapsFollowCapabilityMatrix(t *testing.T) {
	want := map[string]v2DetailCaps{
		BackendGxTorrent:   {SuperSeeding: true, WebSeeds: true, Pieces: true, RateLimits: true, Connections: true, FileLevels: true},
		BackendQbittorrent: {SuperSeeding: true, WebSeeds: false, Pieces: true, RateLimits: true, Connections: false, FileLevels: true},
	}
	for backend, expected := range want {
		got := v2DetailCapsFor(backend)
		same := got.SuperSeeding == expected.SuperSeeding && got.WebSeeds == expected.WebSeeds &&
			got.Pieces == expected.Pieces && got.RateLimits == expected.RateLimits &&
			got.Connections == expected.Connections && got.FileLevels == expected.FileLevels
		if !same {
			t.Fatalf("detail caps for %s = %+v, want flags %+v", backend, got, expected)
		}
		// And they must equal the matrix, the single source of truth.
		matrix := CapabilityMatrix(backend)
		available := func(name string) bool {
			level := matrix[name]
			return level == "full" || level == "partial"
		}
		if got.SuperSeeding != available("super_seeding") || got.WebSeeds != available("web_seeds") ||
			got.Pieces != available("piece_diagnostics") || got.RateLimits != available("limits") ||
			got.Connections != available("connections") || got.FileLevels != available("file_priorities") {
			t.Fatalf("detail caps for %s drift from capabilityLevels", backend)
		}
	}
}

func TestV2SettingsRedirectUsesOnlyKnownLocalTargets(t *testing.T) {
	for _, test := range []struct {
		tab  string
		want string
	}{
		{tab: "sources", want: "/?view=settings&tab=sources"},
		{tab: "https://evil.example/", want: "/?view=settings"},
		{tab: "//evil.example/", want: "/?view=settings"},
	} {
		t.Run(test.tab, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/settings", nil)
			response := httptest.NewRecorder()
			v2SettingsRedirect(response, request, test.tab)
			if response.Code != http.StatusSeeOther {
				t.Fatalf("redirect status = %d, want %d", response.Code, http.StatusSeeOther)
			}
			if got := response.Header().Get("Location"); got != test.want {
				t.Fatalf("Location = %q, want %q", got, test.want)
			}
		})
	}
}

func TestV2ContentFilterArchiveCleanupSearchAndBulkDelete(t *testing.T) {
	state := newTestAppState(t)
	if _, err := state.archive.db.Exec(`INSERT INTO archive(title,magnet,magnet_key,source,added_at) VALUES
		('Adult Porno Release 1','magnet:cleanup-1',gextto_magnet_key('magnet:cleanup-1'),'feed','2026-01-01'),
		('Adult Porno Release 2','magnet:cleanup-2',gextto_magnet_key('magnet:cleanup-2'),'feed','2026-01-02'),
		('Family Movie','magnet:keep',gextto_magnet_key('magnet:keep'),'feed','2026-01-03')`); err != nil {
		t.Fatalf("insert archive fixtures: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/settings/body?tab=sources", nil)
	if code != http.StatusOK || !strings.Contains(body, "Filtra e Cancella") || !strings.Contains(body, "Pulisci i risultati già archiviati") || !strings.Contains(body, "v2-content-filter-tools") || !strings.Contains(body, "v2-content-filter-section") || !strings.Contains(body, "v2-content-archive-cleanup") {
		t.Fatalf("content archive cleanup panel missing -> %d: %s", code, body)
	}
	if strings.Count(body, `class="panel settings-panel v2-content-filter-tools"`) != 1 || strings.Contains(body, `class="panel settings-panel v2-checkbox-panel-content_filters"`) {
		t.Fatalf("content filters and archive cleanup should share one frame: %s", body)
	}
	if strings.Count(body, `name="value" value="[non-latino]"`) != 1 || strings.Contains(body, "v2-content-archive-prefilters") {
		t.Fatalf("content filter options should appear only once in the shared panel: %s", body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/checkbox", url.Values{"key": {"content_filters"}, "value": {"non_latin"}})
	if code != http.StatusOK || !strings.Contains(body, `id="v2-content-filter-section"`) || strings.Contains(body, "Pulisci i risultati già archiviati") {
		t.Fatalf("saving content filters should update only the inner section -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodGet, "/settings/body?tab=sources", nil)
	if code != http.StatusOK || !strings.Contains(body, `name="filter" value="non_latin"`) {
		t.Fatalf("saved content filters should be preselected for archive cleanup -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodGet, "/settings/content-archive?q=porno", nil)
	if code != http.StatusOK || !strings.Contains(body, "Adult Porno Release 1") || !strings.Contains(body, "Adult Porno Release 2") {
		t.Fatalf("content archive search -> %d: %s", code, body)
	}
	if !strings.Contains(body, `data-v2-toast-message="Avvio eliminazione dei risultati selezionati."`) || !strings.Contains(body, `data-v2-toast-message="Avvio eliminazione di tutti i 2 risultati corrispondenti."`) {
		t.Fatalf("archive deletion buttons should announce operation start -> %s", body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/content-archive/delete", url.Values{
		"q":          {"porno"},
		"delete_all": {"1"},
	})
	if code != http.StatusOK || !strings.Contains(body, "2 voci eliminate") || !strings.Contains(body, "Nessun risultato") || !strings.Contains(body, `id="v2-toast-region" hx-swap-oob="innerHTML"`) {
		t.Fatalf("bulk content archive delete -> %d: %s", code, body)
	}
	remaining, err := state.archive.Count()
	if err != nil || remaining != 1 {
		t.Fatalf("archive count after cleanup = (%d, %v), want (1, nil)", remaining, err)
	}
}

func TestV2ShellRendersNavigationAndOfficialCss(t *testing.T) {
	state := newTestAppState(t)
	// A fresh state opens the setup wizard; this test is about the dashboard.
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/", nil)
	if code != http.StatusOK {
		t.Fatalf("GET / -> %d", code)
	}
	for _, want := range []string{`id="v2-page"`, "/static/gextto-ui.css", "/static/htmx.min.js", ">Scarico<", ">Configurazione<"} {
		if !strings.Contains(body, want) {
			t.Fatalf("v2 shell missing %q", want)
		}
	}
	if strings.Contains(body, `class="crumb v2-product-crumb"`) {
		t.Fatalf("v2 topbar should not duplicate the product name above the page title")
	}
	// The Dashboard opens with its own strip of live figures; the top bar
	// leaves the per-process badges out there, and every other page keeps them.
	if !strings.Contains(body, `id="v2-dash-stats"`) {
		t.Fatalf("dashboard should open with the strip of live figures")
	}
	if strings.Contains(body, `id="v2-live-top-metrics"`) {
		t.Fatalf("the dashboard top bar should not repeat the live figures of its strip")
	}
	code, css := v2Request(t, server, http.MethodGet, "/static/v2.css", nil)
	if code != http.StatusOK || !strings.Contains(css, ".dash-stats") || !strings.Contains(css, ".v3-topbar") {
		t.Fatalf("dashboard strip and top bar layout missing -> %d", code)
	}
	code, other := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK || !strings.Contains(other, `id="v2-live-top-metrics"`) || strings.Contains(other, `id="v2-dash-stats"`) {
		t.Fatalf("other pages keep the live figures in the top bar -> %d", code)
	}
	if strings.Contains(body, `src="/ui/static/gextto-ui.js"`) {
		t.Fatal("v2 page must not load the classic UI script")
	}
	code, body = v2Request(t, server, http.MethodGet, "/partial/chrome", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-live-top-metrics"`) {
		t.Fatalf("live chrome partial -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/partial/chrome?mobile=1", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-live-mobile-metrics"`) {
		t.Fatalf("live mobile chrome partial -> %d", code)
	}
	// The Scarico badge is refreshed from the live partials.
	if !strings.Contains(body, `data-active-downloads="`) {
		t.Fatal("mobile chrome partial must carry the active downloads count")
	}
}

func TestV2IsTheDefaultRootUI(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-page"`) {
		t.Fatalf("GET / should render the official v2 shell -> %d", code)
	}
	if strings.Contains(body, `src="/ui/static/gextto-ui.js"`) {
		t.Fatal("official root UI must not load the classic script")
	}
}

func TestV2LegacyPrefixRedirectsToRoot(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	cases := map[string]string{
		"/v2":                "/",
		"/v2/":               "/",
		"/v2/partial/logs":   "/partial/logs",
		"/v2/settings/save":  "/settings/save",
		"/v2/static/v2.css":  "/static/v2.css",
		"/v2?view=dashboard": "/?view=dashboard",
	}
	for from, want := range cases {
		request, err := http.NewRequest(http.MethodGet, server.URL+from, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("GET %s: %v", from, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusMovedPermanently {
			t.Fatalf("GET %s -> status %d, want 301", from, response.StatusCode)
		}
		if got := response.Header.Get("Location"); got != want {
			t.Fatalf("GET %s -> Location %q, want %q", from, got, want)
		}
	}
}

func TestV2CoversEveryClassicMenuScreen(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	for _, view := range []string{"dashboard", "downloads", "series", "movies", "gaps", "search", "archive", "comics", "settings", "integrations", "maintenance", "health", "logs", "blocklist", "license"} {
		code, body := v2Request(t, server, http.MethodGet, "/?view="+view, nil)
		if code != http.StatusOK {
			t.Fatalf("%s -> %d", view, code)
		}
		if strings.Contains(body, "non è ancora migrata nella UI v2") {
			t.Fatalf("%s still renders the unavailable placeholder", view)
		}
	}
}

func TestV2ManualRedirectsToTheOnlineManual(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Get(server.URL + "/?view=manual")
	if err != nil {
		t.Fatalf("GET manual: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("manual -> %d, want %d", response.StatusCode, http.StatusSeeOther)
	}
	if got, want := response.Header.Get("Location"), manualOnlineHref(state); got != want {
		t.Fatalf("manual redirect = %q, want %q", got, want)
	}
}

func TestV2NavigationLinksDocumentationOnline(t *testing.T) {
	manual, changelog := uiNavItem{}, uiNavItem{}
	for _, item := range v2NavDocs(nil, "dashboard") {
		switch item.ID {
		case "manual":
			manual = item
		case "changelog":
			changelog = item
		}
	}
	if manual.Href != "https://github.com/buzzqw/gextto/blob/main/docs/MANUAL.it.md" || !manual.External {
		t.Fatalf("manual nav = %+v, want the online Italian manual", manual)
	}
	if changelog.Href != "https://github.com/buzzqw/gextto/blob/main/changelog.md" || !changelog.External {
		t.Fatalf("changelog nav = %+v, want the online changelog", changelog)
	}
	if got := v2NavExternalHref(nil, "license"); got != "" {
		t.Fatalf("license is not an external link: %q", got)
	}

	state := newTestAppState(t)
	if err := state.i18n.SetLanguage("en"); err != nil {
		t.Fatalf("set language: %v", err)
	}
	if got, want := changelogOnlineHref(state), "https://github.com/buzzqw/gextto/blob/main/changelog.en.md"; got != want {
		t.Fatalf("English changelog = %q, want %q", got, want)
	}
	if got, want := manualOnlineHref(state), "https://github.com/buzzqw/gextto/blob/main/docs/MANUAL.en.md"; got != want {
		t.Fatalf("English manual = %q, want %q", got, want)
	}
}

func TestV2MovieHistoryIsAvailableFromLibrary(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=movies&tab=downloaded", nil)
	if code != http.StatusOK {
		t.Fatalf("movie history -> %d", code)
	}
	for _, marker := range []string{"Film monitorati", "Film scaricati", "Nessun film scaricato.", `href="/?view=movies&amp;tab=downloaded"`} {
		if !strings.Contains(body, marker) {
			t.Fatalf("movie history missing %q", marker)
		}
	}
}

func TestV2DashboardAndDownloadControlsMatchClassic(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=dashboard", nil)
	if code != http.StatusOK {
		t.Fatalf("dashboard -> %d", code)
	}
	for _, marker := range []string{"Backup", "Ricerca automatica", "Prossima esecuzione", "Intervallo", "Ultimo ciclo", "In scarico ora", "Apri Scarico", "dashboard-traffic-panel", "Cerca in archivio", "dashboard-feed", "Carica risultati", "dashboard-cycle-panel", "dash-week-panel", "Questa settimana", `id="v2-dash-health"`, "Apri Salute"} {
		if !strings.Contains(body, marker) {
			t.Fatalf("dashboard missing %q", marker)
		}
	}
	if !strings.Contains(body, "data-v2-dashboard-search") {
		t.Fatalf("dashboard search form missing")
	}
	code, script := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	if code != http.StatusOK || !strings.Contains(script, "/api/search/archive") || !strings.Contains(script, "/api/search/dashboard") || !strings.Contains(script, "data-v2-dashboard-search-filter") {
		t.Fatalf("dashboard two-phase search missing -> %d", code)
	}
	if strings.Index(body, `id="v2-dash-stats"`) > strings.Index(body, "dash-now-panel") || strings.Index(body, "dash-now-panel") > strings.Index(body, "dashboard-traffic-panel") || strings.Index(body, "dashboard-traffic-panel") > strings.Index(body, "dashboard-cycle-panel") || strings.Index(body, "dashboard-cycle-panel") > strings.Index(body, "dashboard-search-panel") {
		t.Fatalf("dashboard panel order is incorrect")
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK {
		t.Fatalf("downloads -> %d", code)
	}
	for _, marker := range []string{"Pulisci completati", "Strumenti", "Aggiorna ogni 5 s", "Rimozione a fine seed", "Eccezione per adesso", "Nuovo tag", "Prealloca spazio", `title="Incolla un link magnet`, `title="Avvia il download subito`, `title="Ricarica l&#39;elenco dei torrent`, `title="Applica l&#39;eccezione con questi valori`, `title="Metti in pausa i torrent selezionati`, "Cerca una release", `name="kad"`, `id="v2-downloads-search-results"`, `name="view" value="downloads"`} {
		if !strings.Contains(body, marker) {
			t.Fatalf("downloads missing %q", marker)
		}
	}
	if strings.Index(body, ">Rimuovi tag<") > strings.Index(body, `placeholder="Nuovo tag"`) {
		t.Fatal("new tag field should appear to the right of the remove-tag action")
	}
}

func TestV2RunCycleShowsDashboardConfirmation(t *testing.T) {
	state := newTestAppState(t)
	state.cfg.Active = true
	config, err := json.Marshal(state.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state.config_path, config, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CompleteSetup(state.cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodPost, "/run-cycle", url.Values{"domain": {"series"}})
	if code != http.StatusOK || !strings.Contains(body, `class="v2-toast`) || !strings.Contains(body, "Monitoraggio Serie TV avviato.") {
		t.Fatalf("cycle confirmation missing: status=%d body=%q", code, body)
	}
	// V2RunCycle deliberately returns before the monitoring goroutine completes.
	// The state writes in t.TempDir(), so do not let t.TempDir cleanup race that
	// goroutine on slower CI runners.
	deadline := time.Now().Add(10 * time.Second)
	for state.manualCyclePending.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if state.manualCyclePending.Load() {
		t.Fatal("manual cycle did not finish before test cleanup")
	}
}

func TestV2TmdbMovieAddKeepsMovieKind(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	form := url.Values{
		"kind":     {"movie"},
		"name":     {"The Rush - Corsa contro il tempo"},
		"year":     {"2026"},
		"tmdb_id":  {"1377237"},
		"language": {"ita"},
		"redirect": {"/?view=search"},
	}
	code, _ := v2Request(t, server, http.MethodPost, "/tmdb/add", form)
	if code != http.StatusNoContent {
		t.Fatalf("movie add -> %d, want %d", code, http.StatusNoContent)
	}
	cfg, err := LoadConfig(state.config_path)
	if err != nil {
		t.Fatal(err)
	}
	foundMovie := false
	for _, movie := range cfg.Movies {
		if movie.Name == "The Rush - Corsa contro il tempo" {
			foundMovie = true
		}
	}
	for _, series := range cfg.Series {
		if series.Name == "The Rush - Corsa contro il tempo" {
			t.Fatal("movie was added to the series library")
		}
	}
	if !foundMovie {
		t.Fatal("movie was not added to the movie library")
	}
}

func TestV2TmdbSeriesAddKeepsSubtitle(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	form := url.Values{
		"kind":     {"series"},
		"name":     {"Subtitle Test Series"},
		"tmdb_id":  {"987654"},
		"language": {"ita"},
		"subtitle": {"ita,eng"},
		"seasons":  {"1+"},
	}
	code, _ := v2Request(t, server, http.MethodPost, "/tmdb/add", form)
	if code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("series add -> %d", code)
	}
	cfg, err := LoadConfig(state.config_path)
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range cfg.Series {
		if series.Name == "Subtitle Test Series" {
			if series.Subtitle != "ita,eng" {
				t.Fatalf("subtitle = %q, want ita,eng", series.Subtitle)
			}
			return
		}
	}
	t.Fatal("series was not added")
}

// TestV2TmdbSeriesAddCreatesFolderAndSeasonSubfolders covers the add modal's
// "Crea cartella" and "Sottocartelle per stagione": the archive folder is
// created from the submitted path and the per-season flag reaches the config.
func TestV2TmdbSeriesAddCreatesFolderAndSeasonSubfolders(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	// The modal offers both checks and the "Crea cartella" label.
	code, body := v2Request(t, server, http.MethodGet, "/tmdb/manual?kind=series&name=Mamma+Mia", nil)
	if code != http.StatusOK || !strings.Contains(body, `name="create_folder"`) || !strings.Contains(body, `name="season_subfolders"`) || !strings.Contains(body, "Crea cartella") {
		t.Fatalf("manual modal -> %d: %s", code, body)
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "Mamma Mia")
	form := url.Values{
		"kind":              {"series"},
		"name":              {"Mamma Mia"},
		"tmdb_id":           {"111"},
		"create_folder":     {"1"},
		"archive_path":      {archive},
		"season_subfolders": {"1"},
	}
	code, _ = v2Request(t, server, http.MethodPost, "/tmdb/add", form)
	if code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("series add -> %d", code)
	}
	if info, err := os.Stat(archive); err != nil || !info.IsDir() {
		t.Fatalf("archive folder not created: %v", err)
	}
	cfg, err := LoadConfig(state.config_path)
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range cfg.Series {
		if series.Name == "Mamma Mia" {
			if series.ArchivePath != archive {
				t.Fatalf("archive_path = %q, want %q", series.ArchivePath, archive)
			}
			if !series.SeasonSubfolders {
				t.Fatal("season_subfolders was not set")
			}
			return
		}
	}
	t.Fatal("series was not added")
}

// TestProposedArchivePath covers the default path offered by the add modal: the
// most common parent of the configured series, then archive_root, then nothing.
func TestProposedArchivePath(t *testing.T) {
	cfg := &Config{Series: []SeriesConfig{
		{Name: "A", ArchivePath: "/media/serie/A"},
		{Name: "B", ArchivePath: "/media/serie/B"},
		{Name: "C", ArchivePath: "/other/place/C"},
	}}
	if got := proposedArchivePath(cfg, "  Mamma Mia  "); got != "/media/serie/Mamma Mia" {
		t.Fatalf("inferred = %q, want /media/serie/Mamma Mia", got)
	}
	root := "/media/libreria"
	if got := proposedArchivePath(&Config{ArchiveRoot: &root}, "Mamma Mia"); got != "/media/libreria/Mamma Mia" {
		t.Fatalf("fallback = %q, want /media/libreria/Mamma Mia", got)
	}
	if got := proposedArchivePath(&Config{}, "Mamma Mia"); got != "" {
		t.Fatalf("no root -> %q, want empty", got)
	}
	if got := proposedArchivePath(&Config{ArchiveRoot: &root}, ""); got != "" {
		t.Fatalf("no name -> %q, want empty", got)
	}
	// A title with a colon (or any other character a Windows, exFAT or SMB
	// destination refuses) becomes a folder name that exists everywhere, the
	// same spelling the episode files already use.
	if got := proposedArchivePath(cfg, "Example: Show"); got != "/media/serie/Example Show" {
		t.Fatalf("colon = %q, want the colon dropped", got)
	}
	if got := proposedArchivePath(cfg, "Example: Show. "); got != "/media/serie/Example Show" {
		t.Fatalf("trailing dot and space = %q, want them dropped", got)
	}
	if got := proposedArchivePath(cfg, "::"); got != "" {
		t.Fatalf("a name with nothing usable left -> %q, want empty", got)
	}
}

// TestV2AddTorrentIsOpenedFromTheTopBar: the button and the form it opens are
// both in the chrome, so clicking it on any page drops the frame over the page
// you are reading instead of navigating to Scarico. The panel starts closed so
// it costs no vertical space, and every page carries the ARIA wiring.
func TestV2AddTorrentIsOpenedFromTheTopBar(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	for _, view := range []string{"downloads", "logs", "dashboard"} {
		code, body := v2Request(t, server, http.MethodGet, "/?view="+view, nil)
		if code != http.StatusOK {
			t.Fatalf("%s -> %d", view, code)
		}
		for _, marker := range []string{
			`id="v2-add-torrent"`,
			`data-add-torrent-toggle`,
			`aria-controls="v2-add-torrent"`,
			`class="torrent-add-form"`,
		} {
			if !strings.Contains(body, marker) {
				t.Fatalf("%s page missing %q", view, marker)
			}
		}
		if strings.Contains(body, `class="panel add-torrent-panel" open`) {
			t.Fatalf("%s: the form must start closed", view)
		}
	}

	// A shared link pre-fills the form in the chrome, on whichever page it
	// arrives, not only on Scarico.
	_, body := v2Request(t, server, http.MethodGet, "/?view=logs&add=magnet%3A%3Fxt%3Durn%3Abtih%3Aabc", nil)
	if !strings.Contains(body, `value="magnet:?xt=urn:btih:abc"`) {
		t.Fatalf("a shared link must pre-fill the add-torrent form on every page")
	}
}

func TestV2DownloadsPageAndActions(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-torrents-wrap"`) || !strings.Contains(body, "Download in sessione") || strings.Contains(body, "Download session") || !strings.Contains(body, `aria-pressed="true"`) || !strings.Contains(body, `every 5s`) {
		t.Fatalf("downloads page -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"auto_state": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, `name="auto_state" value="1"`) || !strings.Contains(body, `every 5s`) {
		t.Fatalf("automatic refresh state -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodPost, "/downloads/settings", url.Values{"op": {"clear_completed"}})
	if code != http.StatusOK || !strings.Contains(body, `id="v2-toast-region" hx-swap-oob="innerHTML"`) || !strings.Contains(body, "Nessun download completato da rimuovere") {
		t.Fatalf("clear completed toast -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"refresh": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, `id="v2-torrents-wrap"`) {
		t.Fatalf("refresh -> %d", code)
	}
	code, _ = v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"row_action": {"pause:deadbeef"}})
	if code != http.StatusOK {
		t.Fatalf("row action -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"sort": {"name"}, "sort_click": {"ratio"}})
	if code != http.StatusOK || !strings.Contains(body, `value="ratio"`) {
		t.Fatalf("sort click -> %d", code)
	}
}

// TestV2DownloadsScheduleAutoBadge: an active "Auto" schedule window (stored as
// the AutoLimit sentinel) must show as an "Auto" badge in the downloads toolbar,
// never as the raw "-1/-1" KiB/s the sentinel would print.
func TestV2DownloadsScheduleAutoBadge(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	// A window one hour wide around the current time, on every weekday, that
	// hands the line to the auto-tune (AutoLimit): it is active right now.
	now := time.Now()
	minute := now.Hour()*60 + now.Minute()
	week := bwschedule.Week{}
	for day := range week {
		week[day] = bwschedule.Day{
			On:       true,
			Start:    (minute - 30 + 1440) % 1440,
			End:      (minute + 30) % 1440,
			Download: bwschedule.AutoLimit,
			Upload:   bwschedule.AutoLimit,
		}
	}
	for _, pair := range [][2]string{
		{"torrent_sched_enabled", "true"},
		{"torrent_sched_week", week.String()},
	} {
		if err := saveConfigSetting(state.cfg.DataDir, pair[0], pair[1]); err != nil {
			t.Fatalf("save %s: %v", pair[0], err)
		}
	}

	page := uiDownloadsPageFor(state)
	if !page.Speed.InWindow() || !page.Speed.RuleAuto() || page.Speed.Window == "" {
		t.Fatalf("Auto window not detected: %+v", page.Speed)
	}

	code, body := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK {
		t.Fatalf("downloads page -> %d", code)
	}
	if !strings.Contains(body, "icons.svg#i-clock") || !strings.Contains(body, "<span>Auto</span>") || !strings.Contains(body, "<span>Programmazione oraria</span> ("+page.Speed.Window+")") {
		t.Fatalf("Auto schedule badge missing: %s", body)
	}
	if strings.Contains(body, "-1/-1") {
		t.Fatal("the AutoLimit sentinel leaked into the badge as -1/-1")
	}
}

func TestV2TorrentColumnsMatchRenderedRowCells(t *testing.T) {
	// A torrent row has selection + every sortable column + actions. Keeping
	// Stato in this list prevents the header from drifting one cell left.
	if len(v2TorrentColumns) != 8 || v2TorrentColumns[1] != (v2Column{Key: "state", Label: "Stato"}) {
		t.Fatalf("torrent columns = %#v, want Stato after Nome", v2TorrentColumns)
	}
	if !v2ValidSort("state") {
		t.Fatal("state must be a valid torrent sort key")
	}
}

func TestV2DownloadsSortCoversEveryKind(t *testing.T) {
	torrents := []uiTorrentRow{
		{Hash: "t1", Name: "Bravo.Torrent", DownloadRate: 5, Progress: 10},
		{Hash: "t2", Name: "Delta.Torrent", DownloadRate: 7, Progress: 90},
	}
	http := []ComicDownload{{ID: "h1", Title: "Alfa HTTP", Progress: 50, SpeedBytes: 3}}
	ed2k := []uiEd2kRow{{Hash: "e1", Name: "Charlie eD2k", Speed: 9, Progress: 20}}

	entries := v2DownloadEntries(torrents, http, ed2k)
	names := func() []string {
		out := make([]string, len(entries))
		for index, entry := range entries {
			out[index] = entry.name()
		}
		return out
	}
	// The default order is the whole page, not torrents first: eD2k files and
	// HTTP downloads used to sit below them in the engine's own order.
	v2SortDownloadEntries(entries, "name", "asc")
	if got := strings.Join(names(), "|"); got != "Alfa HTTP|Bravo.Torrent|Charlie eD2k|Delta.Torrent" {
		t.Fatalf("name asc = %s", got)
	}
	v2SortDownloadEntries(entries, "name", "desc")
	if got := strings.Join(names(), "|"); got != "Delta.Torrent|Charlie eD2k|Bravo.Torrent|Alfa HTTP" {
		t.Fatalf("name desc = %s", got)
	}
	// A numeric key mixes the kinds too: the eD2k speed counts like a torrent's.
	v2SortDownloadEntries(entries, "dl", "desc")
	if got := firstEntryName(entries); got != "Charlie eD2k" {
		t.Fatalf("fastest = %q, want the eD2k file", got)
	}
	v2SortDownloadEntries(entries, "progress", "asc")
	if got := firstEntryName(entries); got != "Bravo.Torrent" {
		t.Fatalf("least advanced = %q", got)
	}
}

// A removal must not wait for the engine, aMule or a running HTTP download to
// drop the item: the answer leaves it out, so the row cannot come back for a
// tick and the list stays as the user left it.
func TestDownloadsViewDropsJustRemovedItems(t *testing.T) {
	data := uiTorrentsData{
		Rows:          []uiTorrentRow{{Hash: "aa", Name: "Series A S01E01"}, {Hash: "bb", Name: "Series B S01E01"}},
		HTTPDownloads: []ComicDownload{{ID: "comic-11", Title: "Comic A"}, {ID: "comic-22", Title: "Comic B"}},
		Ed2kDownloads: []uiEd2kRow{{Hash: "ee", Name: "eD2k A"}, {Hash: "ff", Name: "eD2k B"}},
		Count:         2,
	}
	gone := v2Removals{
		Torrents: v2RemovedKeys("AA"),
		HTTP:     v2RemovedKeys("comic-11"),
		Ed2k:     v2RemovedKeys("ee"),
	}
	got := dataWithoutRemoved(data, gone)
	if len(got.Rows) != 1 || got.Rows[0].Hash != "bb" || got.Count != 1 {
		t.Fatalf("torrents = %+v, count = %d: the removed one is still there", got.Rows, got.Count)
	}
	if len(got.HTTPDownloads) != 1 || got.HTTPDownloads[0].ID != "comic-22" {
		t.Fatalf("HTTP downloads = %+v: the removed one is still there", got.HTTPDownloads)
	}
	if len(got.Ed2kDownloads) != 1 || got.Ed2kDownloads[0].Hash != "ff" {
		t.Fatalf("eD2k downloads = %+v: the removed one is still there", got.Ed2kDownloads)
	}
	// Nothing removed: the snapshot is handed over untouched.
	same := dataWithoutRemoved(data, v2Removals{})
	if len(same.Rows) != 2 || same.Count != 2 || len(same.HTTPDownloads) != 2 || len(same.Ed2kDownloads) != 2 {
		t.Fatalf("an empty removal changed the list: %+v", same)
	}
}

// The "Scarico" counter follows a removal at once, even while the engine still
// lists the torrent for one tick.
func TestNavCountsSkipTheDownloadsJustRemoved(t *testing.T) {
	engine := &mockTorrentEngine{torrents: []models.TorrentView{
		{Hash: "aa", Progress: 40},
		{Hash: "bb", Progress: 100},
	}}
	state := &AppState{torrent_engine: engine}
	cfg := DefaultConfig()
	before := uiNavCounts(state, &cfg)["downloads"]
	after := uiNavCountsAfterRemoval(state, &cfg, v2Removals{Torrents: v2RemovedKeys("aa")})["downloads"]
	beforeActive, beforeTotal := splitNavCount(t, before)
	afterActive, afterTotal := splitNavCount(t, after)
	if afterTotal != beforeTotal-1 || afterActive != beforeActive-1 {
		t.Fatalf("counters %q -> %q: the removed download is still counted", before, after)
	}
}

func splitNavCount(t *testing.T, value string) (active, total int) {
	t.Helper()
	parts := strings.SplitN(value, "/", 2)
	if len(parts) != 2 {
		t.Fatalf("counter = %q, want active/total", value)
	}
	active, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("counter = %q: %v", value, err)
	}
	total, err = strconv.Atoi(parts[1])
	if err != nil {
		t.Fatalf("counter = %q: %v", value, err)
	}
	return active, total
}

// Removing torrents in bulk writes one line for the whole selection, not one
// line per torrent, and it goes through the same path as the trash dialog.
func TestBulkRemoveTorrentsIsLogged(t *testing.T) {
	var captured bytes.Buffer
	logging.SetOutput(&captured)
	defer logging.SetOutput(os.Stdout)

	engine := &mockTorrentEngine{torrents: []models.TorrentView{
		{Hash: "aa", Name: "Series A S01E01", State: "downloading"},
		{Hash: "bb", Name: "Series B S01E01", State: "downloading"},
	}}
	cfg := DefaultConfig()
	state := &AppState{torrent_engine: engine, cfg: &cfg}

	form := url.Values{}
	form.Add("hash", "aa")
	form.Add("hash", "bb")
	request := httptest.NewRequest(http.MethodPost, "/downloads/table", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := request.ParseForm(); err != nil {
		t.Fatal(err)
	}

	message, isErr, removed := v2TorrentBulkAction(state, request, "remove")
	if isErr || len(removed) != 2 {
		t.Fatalf("bulk remove: %q err=%v removed=%v", message, isErr, removed)
	}
	if len(engine.removed) != 2 {
		t.Fatalf("engine removed %v, want both torrents", engine.removed)
	}
	out := captured.String()
	if strings.Count(out, "from the download list") != 1 {
		t.Fatalf("want one line for the whole batch:\n%s", out)
	}
	for _, want := range []string{"2 torrents", "Series A S01E01", "Series B S01E01"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the line must carry %q:\n%s", want, out)
		}
	}
}

// The sidebar counter is swapped out of band with the answer, so the number
// next to "Scarico" is already right while the engine still reports the torrent.
func TestDownloadsBadgeIsSwappedOutOfBand(t *testing.T) {
	engine := &mockTorrentEngine{torrents: []models.TorrentView{
		{Hash: "aa", Progress: 40},
		{Hash: "bb", Progress: 100},
	}}
	cfg := DefaultConfig()
	state := &AppState{torrent_engine: engine, cfg: &cfg}
	badge := v2NavDownloadsBadgeOOB(state, v2Removals{Torrents: v2RemovedKeys("aa")})
	want := uiNavCountsAfterRemoval(state, &cfg, v2Removals{Torrents: v2RemovedKeys("aa")})["downloads"]
	for _, fragment := range []string{`id="v2-nav-downloads-count"`, `class="nav-count"`, `hx-swap-oob="true"`, ">" + want + "<"} {
		if !strings.Contains(badge, fragment) {
			t.Fatalf("badge misses %q:\n%s", fragment, badge)
		}
	}
	if got := v2NavDownloadsBadgeOOB(state, v2Removals{}); got != "" {
		t.Fatalf("nothing removed, nothing to swap: %q", got)
	}
}

func firstEntryName(entries []v2DownloadEntry) string {
	if len(entries) == 0 {
		return ""
	}
	return entries[0].name()
}

func TestV2DownloadsRenderEveryKindInTheChosenOrder(t *testing.T) {
	torrents := []uiTorrentRow{{Hash: "t1", Name: "Bravo.Torrent", SwarmSeeds: 28, SwarmLeechers: 0}}
	http := []ComicDownload{{ID: "h1", Title: "Alfa HTTP", Status: "downloading"}}
	ed2k := []uiEd2kRow{{Hash: "e1", Name: "Charlie eD2k"}}
	entries := v2DownloadEntries(torrents, http, ed2k)
	v2SortDownloadEntries(entries, "name", "asc")
	view := v2TorrentsView{
		Rows: torrents, HTTPDownloads: http, Ed2kDownloads: ed2k, Entries: entries,
		Count: 3, Columns: v2TorrentColumns, Sort: "name", Dir: "asc",
	}
	var out bytes.Buffer
	if err := v2Templates.ExecuteTemplate(&out, "v2_torrents_wrap", view); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := out.String()
	httpAt := strings.Index(body, "v2-http-download-h1")
	torrentAt := strings.Index(body, "v2-torrent-t1")
	ed2kAt := strings.Index(body, "v2-ed2k-download-e1")
	if httpAt < 0 || torrentAt < 0 || ed2kAt < 0 {
		t.Fatalf("a row is missing (http=%d torrent=%d ed2k=%d)", httpAt, torrentAt, ed2kAt)
	}
	if !(httpAt < torrentAt && torrentAt < ed2kAt) {
		t.Fatalf("rows not in the alphabetical order: http=%d torrent=%d ed2k=%d", httpAt, torrentAt, ed2kAt)
	}
	if !strings.Contains(body, "In scarico") {
		t.Fatal("the HTTP row lost its state label")
	}
	// The swarm counts from the tracker are shown next to the connected peers:
	// a seeder in a swarm with no leechers has nobody to upload to.
	if !strings.Contains(body, "Sciame: seeder / leecher") || !strings.Contains(body, "> 28 / 0<") {
		t.Fatal("the torrent row does not show the tracker swarm")
	}
}

func TestV2DetailAndRemoveFragmentsRender(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/downloads/detail?hash=deadbeef&tab=general", nil)
	if code != http.StatusOK || !strings.Contains(body, "v2-detail-panel") || !strings.Contains(body, `title="Mostra la sezione`) {
		t.Fatalf("detail modal -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/downloads/remove?hash=deadbeef", nil)
	if code != http.StatusOK || !strings.Contains(body, "Sposta in trasferimento") || !strings.Contains(body, `"mode":"move"`) || !strings.Contains(body, "Solo torrent") || !strings.Contains(body, "Sposta su NAS / Archivia") || !strings.Contains(body, `data-v2-toast-message="Archiviazione e spostamento su NAS in corso..."`) || !strings.Contains(body, `title="Rimuove il torrent dalla sessione`) || !strings.Contains(body, `hx-disabled-elt="this"`) || !strings.Contains(body, "event.detail.successful") || strings.Contains(body, "hx-on::before-request") {
		t.Fatalf("remove modal -> %d", code)
	}
}

func TestV2TorrentOnRamdisk(t *testing.T) {
	ramdisk := t.TempDir()
	cfg := &Config{Settings: map[string]string{"torrent_ramdisk_dir": ramdisk}}
	if !v2TorrentOnRamdisk(filepath.Join(ramdisk, "payload"), cfg) {
		t.Fatal("RAM disk payload not detected")
	}
	if v2TorrentOnRamdisk(ramdisk+"-other", cfg) {
		t.Fatal("path sharing a RAM disk prefix must not match")
	}
}

func TestV2SettingsPagesAndSave(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=daemon", nil)
	if code != http.StatusOK || !strings.Contains(body, "v2-settings-body") {
		t.Fatalf("settings page -> %d", code)
	}
	if nav := strings.Index(body, `class="settings-nav"`); nav < 0 || strings.Index(body, "Cerca una impostazione per nome o chiave.") > nav {
		t.Fatalf("settings search hint must precede the settings navigation")
	}
	if !strings.Contains(body, `class="settings-search-row"`) {
		t.Fatalf("settings search row missing")
	}
	code, css := v2Request(t, server, http.MethodGet, "/static/v2.css", nil)
	if code != http.StatusOK || !strings.Contains(css, "white-space: nowrap") {
		t.Fatalf("settings search hint nowrap style missing -> %d", code)
	}
	if !strings.Contains(css, ".v2-topbar-sticky .top-actions") || !strings.Contains(css, "flex-wrap: wrap") {
		t.Fatalf("topbar compact layout missing")
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=settings&tab=network", nil)
	if code != http.StatusOK || !strings.Contains(body, "Auto (interfaccia predefinita)") || !strings.Contains(body, `name="value"`) {
		t.Fatalf("outgoing interface select -> %d", code)
	}
	if !strings.Contains(body, "v2-ipfilter-panel") || !strings.Contains(body, "Carica / aggiorna ora") {
		t.Fatalf("IP filter panel missing from the Libtorrent tab")
	}
	if code, status := v2Request(t, server, http.MethodGet, "/settings/ipfilter", nil); code != http.StatusOK || status == "" {
		t.Fatalf("IP filter status -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=settings&tab=paths", nil)
	if code != http.StatusOK || !strings.Contains(body, `data-v2-browse-for="torrent_dir"`) {
		t.Fatalf("path folder browser -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=settings&tab=rename", nil)
	if code != http.StatusOK || !strings.Contains(body, "Italiano") || !strings.Contains(body, `value="it-IT"`) || !strings.Contains(body, `value="ita"`) {
		t.Fatalf("language selects -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/settings/body?tab=seeding", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-settings-body"`) {
		t.Fatalf("settings body -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/settings/search?q=seed", nil)
	if code != http.StatusOK || !strings.Contains(body, "data-table") {
		t.Fatalf("settings search -> %d", code)
	}
	// A search result must deep-link to the setting and the body must scroll to
	// and flash it (the bug was: it opened the page but not the setting).
	code, body = v2Request(t, server, http.MethodGet, "/settings/search?q=gxtorrent_auto", nil)
	if code != http.StatusOK || !strings.Contains(body, "#v2-setting-gxtorrent_auto") {
		t.Fatalf("search result must deep-link to the setting -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodGet, "/settings/body?tab=backend&highlight=gxtorrent_auto", nil)
	if code != http.StatusOK || !strings.Contains(body, `id="v2-setting-gxtorrent_auto"`) {
		t.Fatalf("highlighted setting not rendered -> %d", code)
	}
	// The row is brought into view and flashed by the client (v2-core.js):
	// the page's part is to name the setting, so the swap of a later refresh
	// carries the same instruction. The browser behaviour is covered by the
	// Playwright suite.
	if !strings.Contains(body, `data-highlight="gxtorrent_auto"`) {
		t.Fatalf("the settings body must name the setting to reveal")
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/save", url.Values{"key": {"refresh_interval"}, "value": {"3600"}})
	if code != http.StatusOK || !strings.Contains(body, "salvata") {
		t.Fatalf("settings save -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/save", url.Values{"key": {"_internal"}, "value": {"x"}})
	if code != http.StatusOK || !strings.Contains(body, "non modificabile") {
		t.Fatalf("settings save denied -> %d: %s", code, body)
	}
}

func TestV2ScoreGroupsCanBeAddedEditedAndRemoved(t *testing.T) {
	state := newTestAppState(t)
	if err := saveConfigSetting(state.cfg.DataDir, "score_bonus_ita", "100"); err != nil {
		t.Fatalf("seed score bonus setting: %v", err)
	}
	if err := saveConfigSetting(state.cfg.DataDir, "score_res_1080p", "1000"); err != nil {
		t.Fatalf("seed score resolution setting: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=scores", nil)
	if code != http.StatusOK || !strings.Contains(body, "Gruppi custom") || !strings.Contains(body, `name="name"`) {
		t.Fatalf("score groups editor -> %d: %s", code, body)
	}
	if !strings.Contains(body, `name="value" id="input-score_res_2160p" value="2000"`) || !strings.Contains(body, `type="number"`) {
		t.Fatalf("canonical score controls missing on fresh configuration: %s", body)
	}
	if strings.Index(body, "Gruppi custom") < strings.Index(body, "Risoluzione") {
		t.Fatalf("custom score groups should appear after the score sections: %s", body)
	}
	if strings.Contains(body, "score_bonus_ita") {
		t.Fatalf("unsupported Italian-language score bonus should not be exposed: %s", body)
	}

	code, body = v2Request(t, server, http.MethodPost, "/settings/score-groups", url.Values{"op": {"add"}, "name": {"TBK"}, "score": {"125"}})
	if code != http.StatusOK || !strings.Contains(body, "tbk") || !strings.Contains(body, `value="125"`) {
		t.Fatalf("add score group -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/score-groups", url.Values{"op": {"save"}, "name": {"tbk"}, "score": {"-25"}})
	if code != http.StatusOK || !strings.Contains(body, `value="-25"`) {
		t.Fatalf("edit score group -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/score-groups", url.Values{"op": {"delete"}, "name": {"tbk"}})
	if code != http.StatusOK || !strings.Contains(body, "Gruppo rimosso") || strings.Contains(body, `value="-25"`) {
		t.Fatalf("delete score group -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/score-groups", url.Values{"op": {"add"}, "name": {"../../other"}, "score": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, "Nome gruppo non valido") {
		t.Fatalf("reject invalid score group -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/score-groups", url.Values{"op": {"add"}, "name": {"unknown"}, "score": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, "Nome gruppo non valido") {
		t.Fatalf("reject reserved unknown score group -> %d: %s", code, body)
	}
}

func TestV2LogsAndStaticAndNoJSFallback(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, body := v2Request(t, server, http.MethodGet, "/?view=logs", nil); code != http.StatusOK || !strings.Contains(body, "v2-logs-view") || !strings.Contains(body, `tabindex="0"`) || !strings.Contains(body, `role="region"`) {
		t.Fatalf("logs page -> %d", code)
	}
	if code, css := v2Request(t, server, http.MethodGet, "/static/v2.css", nil); code != http.StatusOK || !strings.Contains(css, ".logs-toolbar") {
		t.Fatalf("logs toolbar layout missing -> %d", code)
	}
	if code, body := v2Request(t, server, http.MethodGet, "/static/htmx.min.js", nil); code != http.StatusOK || !strings.Contains(body, "htmx") {
		t.Fatalf("htmx asset -> %d", code)
	}
	code, body := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	if code != http.StatusOK || !strings.Contains(body, "htmx:afterRequest") {
		t.Fatalf("settings tab sync script -> %d", code)
	}
	if !strings.Contains(body, "ensureTooltips") {
		t.Fatalf("global tooltip coverage script -> %d", code)
	}
	// Unknown views render a safe placeholder without exposing a legacy UI.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=view-inesistente", nil); code != http.StatusOK || !strings.Contains(body, "Questa sezione non è disponibile.") || strings.Contains(body, "UI classica") {
		t.Fatalf("unavailable placeholder -> %d", code)
	}
	// Migrated list pages render server-side rows.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=series", nil); code != http.StatusOK || !strings.Contains(body, "Serie monitorate") {
		t.Fatalf("series table page -> %d", code)
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.PostForm(server.URL+"/downloads/table", url.Values{"refresh": {"1"}})
	if err != nil {
		t.Fatalf("no-js post: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("no-js post -> %d, want 303", response.StatusCode)
	}
}

func TestV2GenericTableFragmentAndActions(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	for _, view := range []string{"series", "movies", "gaps", "archive", "blocklist", "comics"} {
		code, body := v2Request(t, server, http.MethodGet, "/table?view="+view, nil)
		if code != http.StatusOK || !strings.Contains(body, "v2-table-body-"+view) {
			t.Fatalf("table fragment %s -> %d", view, code)
		}
	}
	if code, body := v2Request(t, server, http.MethodGet, "/table?view=archive&q=Minions&web=1", nil); code != http.StatusOK || !strings.Contains(body, "v2-table-body-archive") {
		t.Fatalf("archive table with web search -> %d", code)
	}
	// Library toggle/remove reuses the same read-modify-write as the classic UI.
	if code, _ := v2Request(t, server, http.MethodPost, "/table/library", url.Values{"view": {"series"}, "scope": {"series"}, "name": {"NonEsiste"}, "mode": {"toggle"}}); code != http.StatusOK {
		t.Fatalf("library toggle -> %d", code)
	}
	// Generic API action is forwarded and the table re-rendered.
	if code, body := v2Request(t, server, http.MethodPost, "/table/action", url.Values{"view": {"blocklist"}, "path": {"/api/blocklist/deadbeef/remove"}, "method": {"POST"}, "body": {"{}"}}); code != http.StatusOK || !strings.Contains(body, "v2-table-body-blocklist") {
		t.Fatalf("table action -> %d", code)
	}
	// A forged path outside /api must not be forwarded.
	if code, _ := v2Request(t, server, http.MethodPost, "/table/action", url.Values{"view": {"blocklist"}, "path": {"http://evil.example/x"}, "method": {"POST"}, "body": {"{}"}}); code != http.StatusOK {
		t.Fatalf("table action forged path -> %d", code)
	}
	// A Weekly Pack force action has a dedicated endpoint, so the user receives
	// an explicit queued/already-queued result instead of a silently refreshed
	// generic table.
	weeklyAction := v2RenderAction("comics-t1", map[string]any{
		"pack_date": "2026-09-23", "magnet": "magnet:?xt=urn:btih:0123456789012345678901234567890123456789",
	}, uiAction{Label: "Forza", Kind: "comic-weekly-force"}, uiTableSpec{})
	if !strings.Contains(weeklyAction, `hx-post="/comics/weekly/force"`) || strings.Contains(weeklyAction, "/table/action") {
		t.Fatalf("weekly force action = %q", weeklyAction)
	}
	if code, body := v2Request(t, server, http.MethodPost, "/comics/weekly/force", url.Values{"date": {"2026-09-23"}}); code != http.StatusOK || !strings.Contains(body, "link del Weekly Pack non disponibile") {
		t.Fatalf("weekly force unavailable-link response -> %d: %s", code, body)
	}

	// Archive row action properly substitutes JSON placeholders and includes toolbar filters.
	archiveAction := v2RenderAction("archive", map[string]any{
		"title":  "Minions 2026",
		"magnet": "magnet:?xt=urn:btih:0123456789012345678901234567890123456789",
		"source": "CYBER",
	}, uiAction{
		Label:  "Scarica",
		Method: "POST",
		Path:   "/api/archive/batch-download",
		Body:   `{"items":[{"title":"{title}","magnet":"{magnet}","source":"{source}"}]}`,
	}, uiTableSpec{})
	if !strings.Contains(archiveAction, `hx-include="#v2-table-panel-archive form.toolbar"`) {
		t.Fatalf("archiveAction missing toolbar hx-include: %s", archiveAction)
	}
	if !strings.Contains(archiveAction, `\"title\":\"Minions 2026\"`) {
		t.Fatalf("archiveAction missing substituted title: %s", archiveAction)
	}
	// An action with an Icon shows the icon and keeps the label as tooltip; the
	// label stays the visible text when no icon is set.
	iconAction := v2RenderAction("archive", map[string]any{"magnet": "magnet:?xt=x"}, uiAction{
		Label: "Copia magnet", Icon: "i-magnet", Kind: "copy-magnet",
	}, uiTableSpec{})
	if !strings.Contains(iconAction, "icons.svg#i-magnet") || !strings.Contains(iconAction, `title="Copia magnet"`) || strings.Contains(iconAction, ">Copia magnet<") {
		t.Fatalf("icon action = %q", iconAction)
	}
	textAction := v2RenderAction("archive", map[string]any{"magnet": "magnet:?xt=x"}, uiAction{
		Label: "Copia magnet", Kind: "copy-magnet",
	}, uiTableSpec{})
	if !strings.Contains(textAction, ">Copia magnet</button>") {
		t.Fatalf("text action = %q", textAction)
	}

	// Action execution preserves filter query 'q' and returns an out-of-band toast notice.
	code, body := v2Request(t, server, http.MethodPost, "/table/action", url.Values{
		"view":   {"archive"},
		"path":   {"/api/archive/batch-download"},
		"method": {"POST"},
		"body":   {`{"items":[{"title":"Minions 2026","magnet":"magnet:?xt=urn:btih:0123456789012345678901234567890123456789","source":"CYBER"}]}`},
		"q":      {"minions"},
	})
	if code != http.StatusOK {
		t.Fatalf("archive action -> %d", code)
	}
	if !strings.Contains(body, `hx-swap-oob="innerHTML"`) || !strings.Contains(body, `id="v2-toast-region"`) {
		t.Fatalf("archive action response missing OOB toast notice: %s", body)
	}
}

func TestV2LibraryPagesKeepTheirPanelFlows(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	wants := map[string][]string{
		"series": {"Aggiungi una serie", "Serie monitorate"},
		"movies": {"Aggiungi un film", "Film monitorati"},
		// The old Missing page leads to the Missing tab of the Series page.
		"gaps":    {"Puntate mancanti", "Filtra per serie", `aria-selected="true" href="/?view=series&amp;tab=gaps"`},
		"archive": {"Aggiungi all&#39;archivio", "Cerca anche nel web", "archive-search-input", "gexttoArchiveLiveAllowed"},
	}
	for view, markers := range wants {
		code, body := v2Request(t, server, http.MethodGet, "/?view="+view, nil)
		if code != http.StatusOK {
			t.Fatalf("%s page -> %d", view, code)
		}
		for _, marker := range markers {
			if !strings.Contains(body, marker) {
				t.Fatalf("%s page missing %q", view, marker)
			}
		}
	}
}

func TestV2LibraryLinksUseCanonicalRoot(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Test Show"}}, []MovieConfig{{ID: 7, Name: "Test Movie"}}); err != nil {
		t.Fatalf("SaveLibrary: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	for view, marker := range map[string]string{
		"series": `/?view=series&amp;series=Test+Show`,
		"movies": `/?view=movies&amp;movie=7`,
	} {
		code, body := v2Request(t, server, http.MethodGet, "/?view="+view, nil)
		if code != http.StatusOK || !strings.Contains(body, marker) {
			t.Fatalf("%s detail link missing: status=%d", view, code)
		}
	}
}

func TestV2NavigationUsesCanonicalRootURLs(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=dashboard", nil)
	if code != http.StatusOK {
		t.Fatalf("root dashboard -> %d", code)
	}
	if strings.Contains(body, `href="/v2`) {
		t.Fatal("visible navigation must not use the legacy /v2 prefix")
	}
	if !strings.Contains(body, `href="/?view=dashboard"`) {
		t.Fatal("dashboard link must use canonical root URL")
	}
}

func TestV2PanelsPagesRender(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=maintenance", nil)
	if code != http.StatusOK || !strings.Contains(body, "Backup disponibili") || !strings.Contains(body, "Pulizia database") || !strings.Contains(body, "Test FTP") {
		t.Fatalf("maintenance page -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=integrations", nil)
	if code != http.StatusOK || !strings.Contains(body, "FlareSolverr") {
		t.Fatalf("integrations page -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=search", nil)
	if code != http.StatusOK || !strings.Contains(body, "Ricerca release") {
		t.Fatalf("search page -> %d", code)
	}
	// The results container must survive the swap: with outerHTML the first
	// search removed #v2-search-results and the next one had no target.
	if !strings.Contains(body, `hx-post="/search" hx-target="#v2-search-results" hx-swap="innerHTML"`) {
		t.Fatal("the release search must swap inside #v2-search-results")
	}
	// An empty query renders the prompt, not an error.
	if code, body := v2Request(t, server, http.MethodPost, "/search", url.Values{"q": {""}}); code != http.StatusOK || !strings.Contains(body, "Inserisci una ricerca") {
		t.Fatalf("empty search -> %d", code)
	}

	// Generic action endpoint answers with HX-Redirect and never forwards a
	// non-/api path.
	response, err := http.PostForm(server.URL+"/section/action", url.Values{"view": {"maintenance"}, "path": {"http://evil.example/x"}, "method": {"POST"}, "body": {"{}"}})
	if err != nil {
		t.Fatalf("section action: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("section action -> %d, want 204", response.StatusCode)
	}
}

func TestV2DetailPagesRender(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Test Show", Seasons: "*", Quality: "1080p", Language: "ita"}}, []MovieConfig{
		{ID: 7, Name: "Test Movie", Year: "2020", Enabled: true, LanguageRequirements: `[{"language":"ita","required":true}]`, Aliases: []string{"Foreign Title", "Titolo Estero"}},
		// A film added by hand: TMDB was never asked, so the page says so
		// instead of dropping the row.
		{ID: 8, Name: "Pending Movie", Year: "2021", Enabled: true},
		// A film TMDB was asked about and had no other titles for.
		{ID: 9, Name: "No Aliases Movie", Year: "2022", Enabled: true, Aliases: []string{}},
	}); err != nil {
		t.Fatalf("SaveLibrary: %v", err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Test%20Show", nil)
	if code != http.StatusOK || !strings.Contains(body, "Test Show") || !strings.Contains(body, "Episodi") || !strings.Contains(body, `data-v2-browse-for="archive_path"`) {
		t.Fatalf("series detail -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=series&series=Test%20Show", nil)
	if code != http.StatusOK || !strings.Contains(body, "Test Show") || !strings.Contains(body, `data-v2-browse-for="archive_path"`) {
		t.Fatalf("root series detail -> %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=movies&movie=7", nil)
	// One «Lingua» (the legacy requirement decides, so it is what the form
	// shows) and no separate requirement fields. The alternative titles TMDB
	// supplied are listed on the page, so the reader sees the names the film is
	// followed under.
	if code != http.StatusOK || !strings.Contains(body, "Test Movie") || !strings.Contains(body, `name="quality_profile_id"`) || !strings.Contains(body, `<input type="hidden" name="language" value="ita" />`) ||
		strings.Contains(body, `name="language_requirements"`) || strings.Contains(body, `name="subtitle_requirements"`) || !strings.Contains(body, `name="subtitle_required"`) {
		t.Fatalf("movie detail -> %d", code)
	}
	if !strings.Contains(body, "Titoli alternativi (TMDB)") || !strings.Contains(body, "Foreign Title") || !strings.Contains(body, "Titolo Estero") {
		t.Fatalf("movie detail does not list the alternative titles: %d", code)
	}
	// The row exists even when there is nothing to list: a film never asked to
	// TMDB says how to get them, one TMDB answered for says there are none.
	code, body = v2Request(t, server, http.MethodGet, "/?view=movies&movie=8", nil)
	if code != http.StatusOK || !strings.Contains(body, "Titoli alternativi (TMDB)") || !strings.Contains(body, "non ancora letti") {
		t.Fatalf("movie detail without a TMDB lookup: %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=movies&movie=9", nil)
	if code != http.StatusOK || !strings.Contains(body, "Titoli alternativi (TMDB)") || !strings.Contains(body, "nessuno (TMDB non ne indica)") {
		t.Fatalf("movie detail with no titles from TMDB: %d", code)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=movies&movie=7", nil)
	if code != http.StatusOK || !strings.Contains(body, "Test Movie") {
		t.Fatalf("root movie detail -> %d", code)
	}
	// Saving a series answers HX-Redirect with 204 for an HTMX request.
	saveRequest, err := http.NewRequest(http.MethodPost, server.URL+"/series/save", strings.NewReader(url.Values{"name": {"Test Show"}, "seasons": {"1-3"}, "quality": {"720p"}}.Encode()))
	if err != nil {
		t.Fatalf("series save request: %v", err)
	}
	saveRequest.Header.Set("HX-Request", "true")
	saveRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveResponse, err := http.DefaultClient.Do(saveRequest)
	if err != nil {
		t.Fatalf("series save: %v", err)
	}
	saveResponse.Body.Close()
	if saveResponse.StatusCode != http.StatusNoContent || saveResponse.Header.Get("HX-Redirect") == "" {
		t.Fatalf("series save -> %d redirect=%q", saveResponse.StatusCode, saveResponse.Header.Get("HX-Redirect"))
	}
	// Sources modal renders even without results.
	if code, body := v2Request(t, server, http.MethodGet, "/series/sources?series=Test%20Show&season=1&episode=1", nil); code != http.StatusOK || !strings.Contains(body, "v2-sources-title") {
		t.Fatalf("sources modal -> %d", code)
	}
}

// TestV2SeriesPageRenamesTheSeries: the editor carries the series the page was
// opened on (`original_name`) and the title to save (`name`), so the form can
// rename the series instead of only changing its other fields.
func TestV2SeriesPageRenamesTheSeries(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Old Show", Seasons: "1+", Quality: "1080p", Language: "ita", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Old%20Show", nil)
	if code != http.StatusOK || !strings.Contains(body, `name="original_name" value="Old Show"`) || !strings.Contains(body, `name="name" value="Old Show"`) {
		t.Fatalf("series editor without the name field: %d", code)
	}
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{
		"original_name": {"Old Show"},
		"name":          {"New Show"},
		"seasons":       {"1+"},
		"quality":       {"1080p"},
		"language":      {"ita"},
	}); code != http.StatusNoContent {
		t.Fatalf("rename -> %d: %s", code, body)
	}
	if got := latestConfig(state).Series[0].Name; got != "New Show" {
		t.Fatalf("series name after save = %q", got)
	}
	if code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=New%20Show", nil); code != http.StatusOK || !strings.Contains(body, "New Show") {
		t.Fatalf("renamed series page -> %d", code)
	}
}

// TestV2SeriesPageDeletesTheSeries: the series page carries the same delete
// action as the library list, so a series can be removed from the page opened
// on it instead of going back to the whole list. The files already archived
// stay; only the library entry and its state are removed.
func TestV2SeriesPageDeletesTheSeries(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Delete Me", Seasons: "*", Quality: "1080p", Language: "ita", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Delete%20Me", nil)
	if code != http.StatusOK {
		t.Fatalf("series page -> %d", code)
	}
	// The toolbar offers the delete action, pointed at the series itself.
	if !strings.Contains(body, `value="/api/series/Delete%20Me"`) || !strings.Contains(body, `name="method" value="DELETE"`) ||
		!strings.Contains(body, "Eliminare questa serie dalla libreria?") || !strings.Contains(body, "Eliminare la serie") {
		t.Fatal("the series page has no delete action for the series")
	}

	code, body = v2Request(t, server, http.MethodPost, "/section/action", url.Values{
		"view":     {"series"},
		"path":     {"/api/series/Delete%20Me"},
		"method":   {"DELETE"},
		"body":     {"{}"},
		"redirect": {"/?view=series"},
	})
	if code != http.StatusNoContent {
		t.Fatalf("delete action -> %d: %s", code, body)
	}
	if series := latestConfig(state).Series; len(series) != 0 {
		t.Fatalf("series still in the library after the delete: %+v", series)
	}
	// The page opened on it is gone: the view falls back to the list.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Delete%20Me", nil); code != http.StatusOK || !strings.Contains(body, "Serie monitorate") {
		t.Fatalf("deleted series page -> %d", code)
	}
}

func TestV2SettingsStructuredEditors(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=sources", nil); code != http.StatusOK || !strings.Contains(body, "Feed RSS") {
		t.Fatalf("sources tab -> %d", code)
	}
	if code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=sources", nil); code != http.StatusOK || !strings.Contains(body, "Filtri per sorgente") || !strings.Contains(body, "Cartelle osservate") {
		t.Fatalf("source editors -> %d", code)
	}
	// The former Avanzate tab is an alias of Diagnostica e aggiornamenti.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=advanced", nil); code != http.StatusOK || !strings.Contains(body, `id="v2-setting-debug_enabled"`) {
		t.Fatalf("advanced alias -> %d", code)
	}
	if code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=rename", nil); code != http.StatusOK || !strings.Contains(body, "Composizione del nome") || !strings.Contains(body, "v2-rename-form") {
		t.Fatalf("rename tab -> %d", code)
	}
	// The translation editor is gone: its old tab link lands on the system tab,
	// and its routes no longer exist.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=i18n", nil); code != http.StatusOK || strings.Contains(body, "v2-i18n-table") || !strings.Contains(body, `id="v2-setting-debug_enabled"`) {
		t.Fatalf("i18n tab -> %d", code)
	}
	for _, path := range []string{"/settings/i18n/set", "/settings/i18n/import", "/settings/i18n/delete"} {
		if code, _ := v2Request(t, server, http.MethodPost, path, url.Values{"lang": {"en"}}); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
			t.Errorf("%s -> %d, want the route gone", path, code)
		}
	}
	// Add-row fragment for a structured editor.
	if code, body := v2Request(t, server, http.MethodGet, "/settings/editor-row?editor=indexers&index=0&view=settings&tab=advanced", nil); code != http.StatusOK || !strings.Contains(body, "list-row") || !strings.Contains(body, "Testa") {
		t.Fatalf("editor row -> %d", code)
	}
	// The unified filter/cleanup block saves only its filter section.
	if code, body := v2Request(t, server, http.MethodPost, "/settings/checkbox", url.Values{"key": {"content_filters"}, "value": {"[porno]"}}); code != http.StatusOK || !strings.Contains(body, `id="v2-content-filter-section"`) {
		t.Fatalf("checkbox save -> %d", code)
	}
	// Comics page shows the main table and the download queue.
	if code, body := v2Request(t, server, http.MethodGet, "/?view=comics", nil); code != http.StatusOK || !strings.Contains(body, "Download fumetti") {
		t.Fatalf("comics page -> %d", code)
	}
	// Trash widget renders (empty state in the hermetic state).
	if code, body := v2Request(t, server, http.MethodGet, "/partial/trash", nil); code != http.StatusOK || !strings.Contains(body, "Cestino") {
		t.Fatalf("trash partial -> %d", code)
	}
}

func TestV2ComicsPageIncludesAllClassicFlows(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=comics", nil)
	if code != http.StatusOK {
		t.Fatalf("comics page -> %d", code)
	}
	for _, marker := range []string{
		"Esplora GetComics", "Pianificazione settimanale", "Cerca un Weekly Pack",
		"Storico fumetti", "Storico Weekly Pack", "Scarica da GetComics", "v2-modal",
	} {
		if !strings.Contains(body, marker) {
			t.Fatalf("comics page missing %q", marker)
		}
	}
}

func TestV2TorrentDetailExposesEditableTabs(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/downloads/detail?hash=deadbeef&tab=limits", nil)
	if code != http.StatusOK {
		t.Fatalf("detail drawer -> %d", code)
	}
	for _, marker := range []string{"torrent-drawer-body", "data-v2-detail-tab=\"limits\"", "aria-selected=\"true\"", "Limiti", "Storage", "/downloads/detail/panel"} {
		if !strings.Contains(body, marker) {
			t.Fatalf("detail drawer missing %q", marker)
		}
	}
}

// fakeDetailEngine is a minimal engine used to exercise the detail view-model
// with a torrent that carries the engine statistics.
type fakeDetailEngine struct {
	nullEngine
	torrent  models.TorrentView
	trackers []models.TrackerView
}

func (f fakeDetailEngine) Name() string               { return BackendGxTorrent }
func (f fakeDetailEngine) List() []models.TorrentView { return []models.TorrentView{f.torrent} }
func (f fakeDetailEngine) Trackers(string) ([]models.TrackerView, bool, error) {
	if len(f.trackers) == 0 {
		return nil, false, nil
	}
	return f.trackers, true, nil
}

// TestV2DetailMagnetIsRebuiltWhenTheReleaseHasNone: a torrent added from a
// .torrent file, or restored after a migration, carries no stored release, so
// the detail used to leave the magnet empty and the "copy magnet" button
// disabled. The magnet is now rebuilt from the hash, the name and the engine's
// trackers, and the same link is served as plain text for the "Magnet" anchor.
func TestV2DetailMagnetIsRebuiltWhenTheReleaseHasNone(t *testing.T) {
	state := newTestAppState(t)
	state.setActiveEngine(fakeDetailEngine{
		torrent:  models.TorrentView{Hash: "abc123", Name: "Avventure & co", State: "seeding", Progress: 100},
		trackers: []models.TrackerView{{URL: "udp://tracker.example:80/announce"}},
	})

	view := v2DetailViewFrom(state, "abc123", "general")
	want := "magnet:?xt=urn:btih:abc123&dn=Avventure+%26+co&tr=udp%3A%2F%2Ftracker.example%3A80%2Fannounce"
	if view.Magnet != want {
		t.Fatalf("magnet = %q, want %q", view.Magnet, want)
	}

	rec := httptest.NewRecorder()
	v2Render(rec, http.StatusOK, "v2_detail_panel", view, state)
	body := rec.Body.String()
	if !strings.Contains(body, `data-v2-copy="magnet:?xt=urn:btih:abc123`) {
		t.Fatalf("the detail panel does not offer the rebuilt magnet:\n%s", body)
	}
	if strings.Contains(body, `data-v2-copy=""`) {
		t.Fatal("the copy magnet button is still empty")
	}
	if !strings.Contains(body, `/api/torrents/abc123/magnet?raw=1`) {
		t.Fatal("the magnet anchor does not ask for the plain text form")
	}
	// The magnet row wraps on the whole width (not cut to one line with the
	// label squeezed) and points to the button that copies the whole link.
	if !strings.Contains(body, `class="row kv-wrap"`) || !strings.Contains(body, `<strong>magnet:?xt=urn:btih:abc123`) {
		t.Fatalf("the magnet row is not the wrapped one:\n%s", body)
	}
	if !strings.Contains(body, "Copia magnet» qui sotto") {
		t.Fatal("the magnet row does not point to the copy button")
	}

	api := httptest.NewServer(Router(state))
	defer api.Close()
	code, header, raw := webGet(t, api, "/api/torrents/abc123/magnet?raw=1")
	if code != http.StatusOK || string(raw) != want {
		t.Fatalf("raw magnet -> %d %q", code, raw)
	}
	if got := header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("raw magnet content type = %q", got)
	}
}

// TestV2TorrentDetailGeneralShowsEngineStats: the general tab surfaces the
// transfer/piece statistics gx-core reports, not only the orchestration fields.
func TestV2TorrentDetailGeneralShowsEngineStats(t *testing.T) {
	state := newTestAppState(t)
	state.setActiveEngine(fakeDetailEngine{torrent: models.TorrentView{
		Hash: "abc123", Name: "Example.mkv", State: "downloading", Progress: 40,
		EtaSeconds: 90, Private: true, FileCount: 3,
		PiecesTotal: 100, PiecesHave: 40, PiecesAvailable: 80, PieceLength: 1 << 20,
		Wasted: 2 << 20, Allocated: 100 << 20, AddedAt: 1700000000,
	}})
	view := v2DetailViewFrom(state, "abc123", "general")
	rows := map[string]string{}
	for _, kv := range view.General {
		rows[kv.Label] = kv.Value
	}
	for _, label := range []string{
		"Tempo rimanente", "Privato", "Numero file", "Pezzi disponibili",
		"Pezzi completati", "Dimensione pezzo", "Sprecato", "Allocato su disco", "Aggiunto",
	} {
		if _, ok := rows[label]; !ok {
			t.Errorf("general tab is missing the %q row", label)
		}
	}
	if rows["Privato"] != "sì" {
		t.Errorf("Privato = %q, want sì", rows["Privato"])
	}
	if !strings.Contains(rows["Pezzi disponibili"], "80 / 100") {
		t.Errorf("Pezzi disponibili = %q, want 80 / 100", rows["Pezzi disponibili"])
	}
	if rows["Numero file"] != "3" {
		t.Errorf("Numero file = %q, want 3", rows["Numero file"])
	}
	// A completed torrent that reports nothing else still exposes no invented
	// date: the row is only added when the engine reports one.
	if _, ok := rows["Completato"]; ok {
		t.Errorf("Completato must be hidden when CompletedAt is 0, got %q", rows["Completato"])
	}
}

// TestV2TorrentDetailGeneralRowsExplainThemselves: every row of the general
// tab carries a tooltip that says what the value means, and the action buttons
// explain what they do instead of repeating their label.
func TestV2TorrentDetailGeneralRowsExplainThemselves(t *testing.T) {
	state := newTestAppState(t)
	state.setActiveEngine(fakeDetailEngine{torrent: models.TorrentView{
		Hash: "abc123", Name: "Example.mkv", State: "downloading", Progress: 40,
		EtaSeconds: 90, Private: true, FileCount: 3,
		PiecesTotal: 100, PiecesHave: 40, PiecesAvailable: 80, PieceLength: 1 << 20,
		Wasted: 2 << 20, Allocated: 100 << 20, AddedAt: 1700000000, CompletedAt: 1700000100,
		Error: "boom", Collections: []string{"Example"}, Similar: []string{"other"},
	}})
	view := v2DetailViewFrom(state, "abc123", "general")
	if len(view.General) == 0 {
		t.Fatal("general tab is empty")
	}
	for _, kv := range view.General {
		if strings.TrimSpace(kv.Hint) == "" {
			t.Errorf("general row %q has no tooltip", kv.Label)
		}
	}
	rec := httptest.NewRecorder()
	v2Render(rec, http.StatusOK, "v2_detail_panel", view, state)
	body := rec.Body.String()
	for _, want := range []string{
		"Stato del torrent nella sessione: in download",
		"Invia subito un annuncio ai tracker per cercare nuovi peer.",
		"Modalità super seeding: distribuisce i pezzi",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("detail panel is missing the tooltip %q", want)
		}
	}
}

// TestV2DownloadsHasDedicatedDetailFrame: the torrent detail renders in its own
// framed container placed above the download history, not in the centered
// #v2-modal and not as a fixed overlay.
func TestV2DownloadsHasDedicatedDetailFrame(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK {
		t.Fatalf("downloads -> %d", code)
	}
	if !strings.Contains(body, `id="v2-detail-drawer"`) || !strings.Contains(body, `class="torrent-drawer"`) {
		t.Fatalf("downloads page is missing the torrent detail frame")
	}
	// The frame must come before the download history, so it opens above it.
	drawerAt := strings.Index(body, `id="v2-detail-drawer"`)
	historyAt := strings.Index(body, `id="v2-table-panel-downloads-history"`)
	if drawerAt == -1 || historyAt == -1 || drawerAt > historyAt {
		t.Fatalf("the detail frame must be above the download history (frame=%d history=%d)", drawerAt, historyAt)
	}
}

// TestV2TorrentRowOpensDetailsFromTheName: a torrent row carries no separate
// info button; the torrent name is the control that opens the details drawer
// (by mouse and by keyboard), and clicking anywhere else on the row does the
// same. The name button targets the drawer frame, so the action strip keeps its
// space and the list loses nothing.
func TestV2TorrentRowOpensDetailsFromTheName(t *testing.T) {
	state := newTestAppState(t)
	state.setActiveEngine(fakeDetailEngine{torrent: models.TorrentView{
		Hash: "abc123", Name: "Example.mkv", State: "downloading", Progress: 40,
	}})
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"refresh": {"1"}})
	if code != http.StatusOK {
		t.Fatalf("downloads table -> %d", code)
	}
	if !strings.Contains(body, `class="torrent-open"`) ||
		!strings.Contains(body, `hx-get="/downloads/detail?hash=abc123&tab=general"`) ||
		!strings.Contains(body, `hx-target="#v2-detail-drawer"`) {
		t.Fatalf("the torrent name must open the detail drawer:\n%s", body)
	}
	if strings.Contains(body, `title="Dettagli"`) || strings.Contains(body, `aria-label="Dettagli"`) {
		t.Fatalf("the redundant per-row info button must be gone:\n%s", body)
	}
}

func TestV2LanguageSwitch(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.PostForm(server.URL+"/language", url.Values{"lang": {"en"}})
	if err != nil {
		t.Fatalf("language switch: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("language switch -> %d, want 303", response.StatusCode)
	}
	if lang, _ := state.i18n.Language(); lang != "en" {
		t.Fatalf("language not persisted: %q", lang)
	}
}

// TestV2TranslateHTMLMirrorsClientBehaviour locks the server-side translation
// mechanism: text and translatable attributes are translated, script content is
// not, and Italian (no dictionary) is returned byte-for-byte.
func TestV2TranslateHTMLMirrorsClientBehaviour(t *testing.T) {
	raw := `<div><span>Percorsi</span><a title="Percorsi">x</a><script>var Percorsi = 1;</script></div>`
	got := v2TranslateHTML(raw, map[string]string{"Percorsi": "Paths"}, nil)
	if !strings.Contains(got, "<span>Paths</span>") {
		t.Fatalf("text node not translated: %s", got)
	}
	if !strings.Contains(got, `title="Paths"`) {
		t.Fatalf("attribute not translated: %s", got)
	}
	if !strings.Contains(got, `data-v2-title-translated="true"`) {
		t.Fatalf("translated title marker missing: %s", got)
	}
	if !strings.Contains(got, "var Percorsi = 1;") {
		t.Fatalf("script content must not be translated: %s", got)
	}
	if got := v2TranslateHTML(`<optgroup label="Percorsi"></optgroup>`, map[string]string{"Percorsi": "Paths"}, nil); !strings.Contains(got, `label="Paths"`) {
		t.Fatalf("optgroup label not translated: %s", got)
	}
	if italian := v2TranslateHTML(raw, nil, nil); italian != raw {
		t.Fatalf("Italian must be untouched: %s", italian)
	}
}

// TestV2HealthRicerchePanel checks the Salute "Ricerche" panel shows the stored
// cycle history: duration and the sources that failed, with their last error.
func TestV2HealthRicerchePanel(t *testing.T) {
	state := newTestAppState(t)
	if err := state.db.SaveCycle(&models.CycleStats{
		Scraped: 10, DownloadsStarted: 2, Errors: 1, DurationSeconds: 125,
		Sources: []models.CycleSourceStat{{Kind: "feed", Name: "TGx", Fail: 1, LastError: "timeout"}},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /?view=health -> %d", code)
	}
	for _, want := range []string{"Ricerche", "2m 05s", `title="TGx: timeout"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("health page missing %q", want)
		}
	}
}

// TestV2ClientI18nDictionaryRendered checks the shell injects the client
// dictionary (window.__v2i18n) with the active-language translations, so the
// strings v2-core.js renders at runtime are localized too.
func TestV2ClientI18nDictionaryRendered(t *testing.T) {
	state := newTestAppState(t)
	if _, err := state.i18n.SeedDefaultTranslations(); err != nil {
		t.Fatal(err)
	}
	if err := state.i18n.SetLanguage("en"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=dashboard", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /?view=dashboard -> %d", code)
	}
	if !strings.Contains(body, "window.__v2i18n=") {
		t.Fatal("client i18n dictionary not injected")
	}
	// Italian key -> English value, from the catalogs.
	for _, want := range []string{`"Copiato":"Copied"`, `"selezionati":"selected"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("client dictionary missing %q", want)
		}
	}
}

// TestV2HealthTilesRefreshInOneRequest checks the quick Salute tiles travel
// together: Stato, Memoria and Uptime share one 5 s request, Disco dati keeps
// its hourly one, and the single tile addresses still answer.
func TestV2HealthTilesRefreshInOneRequest(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /?view=health -> %d", code)
	}
	for _, want := range []string{
		`id="v2-health-fast-tiles" class="v2-health-fast-tiles" hx-get="/partial/health/tiles" hx-trigger="every 5s [window.gexttoCanPoll()]"`,
		`id="v2-health-tile-status"`,
		`id="v2-health-tile-memory"`,
		`id="v2-health-tile-uptime"`,
		`id="v2-health-tile-disk" hx-get="/partial/health/tile?name=disk" hx-trigger="every 3600s [window.gexttoCanPoll()]"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("health page missing %q", want)
		}
	}
	// One request, not three: none of the three quick tiles polls on its own.
	for _, slow := range []string{"status", "memory", "uptime"} {
		if strings.Contains(body, "/partial/health/tile?name="+slow) {
			t.Fatalf("tile %s still polls on its own", slow)
		}
	}

	code, body = v2Request(t, server, http.MethodGet, "/partial/health/tiles", nil)
	if code != http.StatusOK {
		t.Fatalf("tiles partial -> %d", code)
	}
	for _, name := range []string{"status", "memory", "uptime"} {
		if !strings.Contains(body, `id="v2-health-tile-`+name+`"`) {
			t.Fatalf("the tiles partial is missing %s: %s", name, body)
		}
	}

	for _, name := range []string{"status", "memory", "disk", "uptime"} {
		code, body = v2Request(t, server, http.MethodGet, "/partial/health/tile?name="+name, nil)
		if code != http.StatusOK {
			t.Fatalf("tile %s -> %d", name, code)
		}
		if !strings.Contains(body, `id="v2-health-tile-`+name+`"`) {
			t.Fatalf("tile %s body missing its id: %s", name, body)
		}
	}

	if code, _ := v2Request(t, server, http.MethodGet, "/partial/health/tile?name=bogus", nil); code != http.StatusNotFound {
		t.Fatalf("unknown tile -> %d, want 404", code)
	}
}

// TestV2ActionFlash covers the toast text derived from a forwarded action.
func TestV2ActionFlash(t *testing.T) {
	message, isErr := v2ActionFlash("/api/maintenance/clean-trash", []byte(`{"ok":true,"files":3}`), http.StatusOK)
	if isErr || !strings.Contains(message, "3") {
		t.Fatalf("clean trash success -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/maintenance/clean-trash", []byte(`{"ok":true,"files":0}`), http.StatusOK)
	if isErr || !strings.Contains(message, "già vuoto") {
		t.Fatalf("clean trash empty -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/backup", []byte(`{"ok":false,"error":"disco pieno"}`), http.StatusInternalServerError)
	if !isErr || !strings.Contains(message, "disco pieno") {
		t.Fatalf("error flash -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/scan-all-archives", []byte(`{"ok":true}`), http.StatusOK)
	if isErr || message == "" {
		t.Fatalf("generic success -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/backup", []byte(`{"ok":true,"path":"/data/backups/x.zip"}`), http.StatusOK)
	if isErr || message != "Backup creato" {
		t.Fatalf("backup success -> %q err=%v", message, isErr)
	}
	// A batch download must never report a wrong reason: a duplicate and an
	// invalid link read differently, and only the duplicate means "already
	// downloading".
	message, isErr = v2ActionFlash("/api/archive/batch-download", []byte(`{"ok":true,"accepted":1,"rejected":[]}`), http.StatusOK)
	if isErr || !strings.Contains(message, "aggiunto") {
		t.Fatalf("batch accepted -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/archive/batch-download", []byte(`{"ok":true,"accepted":0,"rejected":[{"title":"x","status":409,"error":"torrent duplicate"}]}`), http.StatusOK)
	if !isErr || !strings.Contains(message, "Già presenti") {
		t.Fatalf("batch duplicate -> %q err=%v", message, isErr)
	}
	message, isErr = v2ActionFlash("/api/archive/batch-download", []byte(`{"ok":true,"accepted":0,"rejected":[{"title":"x","status":400,"error":"invalid magnet link"}]}`), http.StatusOK)
	if !isErr || !strings.Contains(message, "invalid magnet link") || strings.Contains(message, "Già presenti") {
		t.Fatalf("batch refused -> %q err=%v", message, isErr)
	}
}

// TestV2BackupButtonsAnnounceWork guards the Maintenance → Backup controls:
// they say they are working before the slow request finishes, and the one in
// the table footer reloads the Maintenance page instead of its internal table
// id (which used to end up in the page title).
func TestV2BackupButtonsAnnounceWork(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=maintenance", nil)
	if code != http.StatusOK {
		t.Fatalf("maintenance page -> %d", code)
	}
	for _, want := range []string{
		`data-v2-toast-title="Backup"`,
		`data-v2-toast-message="Backup in corso..."`,
		`hx-disabled-elt="this"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("maintenance page missing %q", want)
		}
	}
	if strings.Contains(body, `name="view" value="maintenance-t0"`) {
		t.Fatal("the backup table footer must reload the Maintenance view, not maintenance-t0")
	}
	if !strings.Contains(body, `name="view" value="maintenance"`) {
		t.Fatal("the backup table footer button must carry the Maintenance view")
	}

	// The Verify action lives in the rows, so it is rendered by v2RenderAction
	// and only appears when backups exist.
	verify := v2RenderAction("maintenance-t0", map[string]any{"name": "x.zip"}, uiAction{
		Label: "Verifica", Method: "POST", Path: "/api/backup/verify", Body: `{"name":"{name}"}`,
		ToastTitle: "Backup", ToastMessage: "Verifica dell'archivio di backup in corso...",
	}, uiTableSpec{})
	for _, want := range []string{
		`data-v2-toast-title="Backup"`,
		`data-v2-toast-message="Verifica dell&#39;archivio di backup in corso..."`,
		`hx-disabled-elt="this"`,
	} {
		if !strings.Contains(verify, want) {
			t.Fatalf("verify action missing %q: %s", want, verify)
		}
	}
}

// TestV2MaintenanceTrashActionAndFlash checks the Pulisci trash action empties
// the whole trash and that a redirect flash is rendered as a global toast.
func TestV2MaintenanceTrashActionAndFlash(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=maintenance", nil)
	if code != http.StatusOK {
		t.Fatalf("maintenance page -> %d", code)
	}
	if !strings.Contains(body, `path" value="/api/maintenance/clean-trash"`) {
		t.Fatal("maintenance page is missing the clean-trash action")
	}
	if !strings.Contains(body, `force&#34;:true`) {
		t.Fatal("clean-trash action must force-empty the whole trash")
	}
	if !strings.Contains(body, `id="v2-toast-region"`) {
		t.Fatal("global toast region missing from the shell")
	}

	// A flash arriving from a redirect is rendered and clears itself.
	code, body = v2Request(t, server, http.MethodGet, "/?view=maintenance&toast=Cestino+svuotato%3A+3+elementi&toast_err=0", nil)
	if code != http.StatusOK {
		t.Fatalf("maintenance with flash -> %d", code)
	}
	if !strings.Contains(body, `Cestino svuotato: 3 elementi`) || !strings.Contains(body, `class="v2-toast"`) {
		t.Fatalf("flash toast not rendered: %s", body)
	}

	// The action endpoint reports its outcome through the redirect URL. The test
	// state runs in dry-run, so clean-trash fails and the toast is an error.
	response, err := http.PostForm(server.URL+"/section/action", url.Values{
		"view":   {"maintenance"},
		"path":   {"/api/maintenance/clean-trash"},
		"method": {"POST"},
		"body":   {`{"force":true}`},
	})
	if err != nil {
		t.Fatalf("section action: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("section action -> %d, want 204", response.StatusCode)
	}
	if redirect := response.Header.Get("HX-Redirect"); !strings.Contains(redirect, "toast_err=1") || !strings.Contains(redirect, "view=maintenance") {
		t.Fatalf("action redirect missing toast: %q", redirect)
	}
}

// TestV2TrashDeleteRedirectsWithToastFlash pins the feedback after "Svuota
// cestino": the shell renders the global toast from `toast`/`toast_err`, so the
// trash delete must forward its summary there — not to the setup-only `msg`,
// which the maintenance page ignores and would show nothing at all.
func TestV2TrashDeleteRedirectsWithToastFlash(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	request, err := http.NewRequest(http.MethodPost, server.URL+"/trash/delete", strings.NewReader(url.Values{"all": {"1"}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("HX-Request", "true")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("trash delete: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("trash delete -> %d, want 204", response.StatusCode)
	}
	redirect := response.Header.Get("HX-Redirect")
	if !strings.Contains(redirect, "view=maintenance") {
		t.Fatalf("redirect = %q, want view=maintenance", redirect)
	}
	if !strings.Contains(redirect, "toast=") || strings.Contains(redirect, "msg=") {
		t.Fatalf("redirect must carry a toast flash, got %q", redirect)
	}
}

// TestV2LogsSelectorReadsChosenFile checks the Log page offers the available
// gextto log files (current first) and reads the one the user selects.
func TestV2LogsSelectorReadsChosenFile(t *testing.T) {
	state := newTestAppState(t)
	dir := state.cfg.DataDir
	if err := os.WriteFile(filepath.Join(dir, "gextto.log"), []byte("CURRENT-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gextto.log.1"), []byte("BACKUP-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, page := v2Request(t, server, http.MethodGet, "/?view=logs", nil)
	if code != http.StatusOK {
		t.Fatalf("logs page -> %d", code)
	}
	for _, want := range []string{
		`name="log"`,
		`value="gextto.log" selected`,
		`gextto.log (<span>attivo</span>)`,
		`value="gextto.log.1"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("logs page missing %q", want)
		}
	}

	code, body := v2Request(t, server, http.MethodGet, "/partial/logs?log=gextto.log.1", nil)
	if code != http.StatusOK || !strings.Contains(body, "BACKUP-MARKER") || strings.Contains(body, "CURRENT-MARKER") {
		t.Fatalf("partial did not read the selected backup -> %d: %s", code, body)
	}
}

// TestV2MaintenanceGxTorrentLog covers the gx-torrent log panel in Maintenance:
// it shows the daemon log, reads a chosen rotated file and filters lines.
func TestV2MaintenanceGxTorrentLog(t *testing.T) {
	state := newTestAppState(t)
	gxDir := filepath.Join(state.cfg.DataDir, "gx-torrent")
	if err := os.MkdirAll(gxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gxDir, "gx-torrent.log"), []byte("2026-10-09 05:00:00  INFO GX-ACTIVE-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gxDir, "gx-torrent.log.1"), []byte("GX-OLD-MARKER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, page := v2Request(t, server, http.MethodGet, "/?view=maintenance", nil)
	if code != http.StatusOK {
		t.Fatalf("maintenance page -> %d", code)
	}
	for _, want := range []string{
		"Log gx-torrent",
		"GX-ACTIVE-MARKER",
		`value="gx-torrent.log" selected`,
		"gx-torrent.log (<span>attivo</span>)",
		`hx-get="/maintenance/gx-torrent/log"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("maintenance page missing %q", want)
		}
	}

	code, body := v2Request(t, server, http.MethodGet, "/maintenance/gx-torrent/log?log=gx-torrent.log.1", nil)
	if code != http.StatusOK || !strings.Contains(body, "GX-OLD-MARKER") || strings.Contains(body, "GX-ACTIVE-MARKER") {
		t.Fatalf("gx partial did not read the selected file -> %d: %s", code, body)
	}

	code, body = v2Request(t, server, http.MethodGet, "/maintenance/gx-torrent/log?filter=ACTIVE", nil)
	if code != http.StatusOK || !strings.Contains(body, "GX-ACTIVE-MARKER") {
		t.Fatalf("gx partial filter -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodGet, "/maintenance/gx-torrent/log?filter=NOTHING-MATCHES-HERE", nil)
	if code != http.StatusOK || strings.Contains(body, "GX-ACTIVE-MARKER") {
		t.Fatalf("gx partial filter should drop lines -> %d: %s", code, body)
	}
}

func TestSafeInternalRedirect(t *testing.T) {
	fallback := "/?view=settings"
	tests := []struct {
		input string
		want  string
	}{
		{"/settings?tab=advanced", "/settings?tab=advanced"},
		{"/?view=search", "/?view=search"},
		{"/v2", "/v2"},
		{"https://evil.com/v2", fallback},
		{"//evil.com", fallback},
		{"/\\evil.com", fallback},
		{"/..//evil.com", fallback},
		{"/settings/../secret", fallback},
		{"javascript:alert(1)", fallback},
		{"", fallback},
	}
	for _, tc := range tests {
		got := safeInternalRedirect(tc.input, fallback)
		if got != tc.want {
			t.Errorf("safeInternalRedirect(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// TestUITorrentRatioFallsBackToDownloadedBytes guards the ratio shown in the
// downloads table and detail: libtorrent reports all_time_download as 0 for
// torrents restored from resume data, so the ratio falls back to the bytes
// actually downloaded, then to the total size.
func TestUITorrentRatioFallsBackToDownloadedBytes(t *testing.T) {
	if got := uiTorrentRatio(400, 0, 200, 1000); got != 2 {
		t.Fatalf("ratio with missing all-time download = %v, want 2", got)
	}
	if got := uiTorrentRatio(400, 0, 0, 1000); got != 0.4 {
		t.Fatalf("ratio with only total size available = %v, want 0.4", got)
	}
	if got := uiTorrentRatio(400, 100, 0, 1000); got != 4 {
		t.Fatalf("ratio with all-time download = %v, want 4", got)
	}
}

// TestV2TableRowActionHxValsStaysParseable guards the attribute escaping: a
// title containing an apostrophe must not truncate the single-quoted hx-vals
// attribute (which would drop view/path/body and break the row action).
func TestV2TableRowActionHxValsStaysParseable(t *testing.T) {
	item := map[string]any{
		"title":  "Udemy - l'Agente & Co <test>",
		"magnet": "magnet:?xt=urn:btih:" + strings.Repeat("a", 40),
	}
	action := uiAction{Label: "Scarica", Method: "POST", Path: "/api/archive/batch-download", Body: `{"items":[{"title":"{title}","magnet":"{magnet}"}]}`}
	rendered := string(v2RenderActions("archive-t0", item, []uiAction{action}, uiTableSpec{}))

	const attr = "hx-vals='"
	start := strings.Index(rendered, attr)
	if start < 0 {
		t.Fatalf("hx-vals attribute missing: %s", rendered)
	}
	rest := rendered[start+len(attr):]
	end := strings.IndexByte(rest, '\'')
	if end < 0 {
		t.Fatalf("hx-vals attribute is not closed: %s", rendered)
	}
	value := rest[:end]
	if !strings.Contains(value, "&#39;") {
		t.Fatalf("apostrophe must be an HTML entity, not a raw quote: %s", value)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(value), &payload); err != nil {
		t.Fatalf("hx-vals is not valid JSON: %v\n%s", err, value)
	}
	if payload["path"] != "/api/archive/batch-download" {
		t.Fatalf("hx-vals path = %v, want the action path", payload["path"])
	}
}

// TestV2TableRowActionsPreserveToolbarSearch locks the row actions to include
// the table toolbar form. Without it a row action (e.g. "Scarica" in the
// archive) re-renders the table without the current query and the user's search
// disappears. "closest .panel form.toolbar" does not work: closest() cannot
// match a descendant selector when the form is not an ancestor of the button.
func TestV2TableRowActionsPreserveToolbarSearch(t *testing.T) {
	const view = "archive-t0"
	want := `hx-include="#v2-table-panel-` + view + ` form.toolbar"`
	cases := []struct {
		name   string
		item   map[string]any
		action uiAction
	}{
		{"generic", map[string]any{"title": "Example", "magnet": "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)}, uiAction{Label: "Scarica", Method: "POST", Path: "/api/archive/batch-download", Body: `{"items":[{"title":"{title}"}]}`}},
		{"library", map[string]any{"name": "Example", "enabled": true}, uiAction{Label: "Pausa", Kind: "library-toggle", Method: "POST"}},
		{"gap", map[string]any{"series": "Show", "season": 1, "episode": 2}, uiAction{Label: "Cerca", Kind: "gap-search", Method: "POST"}},
	}
	for _, tc := range cases {
		rendered := string(v2RenderActions(view, tc.item, []uiAction{tc.action}, uiTableSpec{}))
		if !strings.Contains(rendered, want) {
			t.Errorf("%s action is missing %q: %s", tc.name, want, rendered)
		}
		if strings.Contains(rendered, "closest .panel form.toolbar") {
			t.Errorf("%s action still uses the broken closest selector: %s", tc.name, rendered)
		}
	}
}

// TestV2LibraryEditsKeepFieldsOutsideTheListView guards against rewriting the
// library from /api/config/library, which does not carry tvdb_id or
// disable_upgrades and reports computed ignored seasons.
// The series form exposes both ids: TMDB is the metadata source by default,
// TVDB is the fallback. Saving one must keep the other.
func TestV2SeriesPageShowsAndSavesBothMetadataIDs(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir,
		[]SeriesConfig{{Name: "Show", Seasons: "1+", Quality: "1080p", Language: "ita", TmdbID: "11", TvdbID: "77", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Show", nil)
	if code != http.StatusOK {
		t.Fatalf("series page -> %d", code)
	}
	tmdb := strings.Index(body, `<span>TMDB ID</span><input class="input" name="tmdb_id" value="11"`)
	tvdb := strings.Index(body, `<span>TVDB ID</span><input class="input" name="tvdb_id" value="77"`)
	if tmdb < 0 || tvdb < 0 || tmdb > tvdb {
		t.Fatalf("both ids must be on the page, TMDB first: tmdb=%d tvdb=%d", tmdb, tvdb)
	}

	form := url.Values{"name": {"Show"}, "seasons": {"1+"}, "tmdb_id": {"22"}, "tvdb_id": {"77"},
		"flags": {"1"}, "anime": {"false"}}
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", form); code >= 400 {
		t.Fatalf("save -> %d %s", code, body)
	}
	got := latestConfig(state).Series[0]
	if got.TmdbID != "22" || got.TvdbID != "77" {
		t.Fatalf("ids after save = TMDB %q, TVDB %q", got.TmdbID, got.TvdbID)
	}

	// An old page without the TMDB field must not clear the stored id.
	form = url.Values{"name": {"Show"}, "seasons": {"1+"}, "tvdb_id": {"77"}, "flags": {"1"}, "anime": {"false"}}
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", form); code >= 400 {
		t.Fatalf("save without tmdb field -> %d %s", code, body)
	}
	if got := latestConfig(state).Series[0]; got.TmdbID != "22" || got.TvdbID != "77" {
		t.Fatalf("a page without the TMDB field cleared the id: %+v", got)
	}
}

func TestV2LibraryEditsKeepFieldsOutsideTheListView(t *testing.T) {
	state := newTestAppState(t)
	series := SeriesConfig{Name: "Test Show", Seasons: "2+", Quality: "1080p", Language: "ita", TvdbID: "77", DisableUpgrades: true, Enabled: true}
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{series}, []MovieConfig{{ID: 7, Name: "Test Movie", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	if err := state.db.SaveSeriesMetadata("Test Show", [][2]int64{{1, 10}, {2, 10}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	check := func(step string, enabled bool) {
		t.Helper()
		got := latestConfig(state).Series[0]
		if got.TvdbID != "77" || !got.DisableUpgrades || len(got.IgnoredSeasons) != 0 || got.Enabled != enabled {
			t.Fatalf("%s: series = %+v", step, got)
		}
	}
	v2Request(t, server, http.MethodPost, "/table/library", url.Values{"view": {"series"}, "scope": {"series"}, "name": {"Test Show"}, "mode": {"toggle"}})
	check("series toggle", false)
	v2Request(t, server, http.MethodPost, "/table/library", url.Values{"view": {"movies"}, "scope": {"movies"}, "name": {"Test Movie"}, "mode": {"toggle"}})
	check("movie toggle", false)
	if movie := latestConfig(state).Movies[0]; movie.Enabled {
		t.Fatalf("movie toggle not applied: %+v", movie)
	}
	v2Request(t, server, http.MethodPost, "/series/save", url.Values{"name": {"Test Show"}, "seasons": {"2+"}, "quality": {"720p"}, "language": {"ita"}, "tvdb_id": {"77"}})
	check("series save", false)
	if got := latestConfig(state).Series[0].Quality; got != "720p" {
		t.Fatalf("series save quality = %q", got)
	}
}

func TestV2SeriesSaveAnimeAndUpgradeToggles(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "One Piece", Seasons: "1+", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	form := func(extra url.Values) url.Values {
		values := url.Values{"name": {"One Piece"}, "seasons": {"1+"}, "flags": {"1"}}
		for key, value := range extra {
			values[key] = value
		}
		return values
	}
	v2Request(t, server, http.MethodPost, "/series/save", form(url.Values{"anime": {"true"}, "disable_upgrades": {"true"}}))
	if got := latestConfig(state).Series[0]; !got.Anime || !got.DisableUpgrades {
		t.Fatalf("checked boxes not saved: %+v", got)
	}
	// Anime is a Sì/No choice on the page; «Permetti upgrade» is not on the
	// page, so a save without it keeps the stored value.
	v2Request(t, server, http.MethodPost, "/series/save", form(url.Values{"anime": {"false"}}))
	if got := latestConfig(state).Series[0]; got.Anime || !got.DisableUpgrades {
		t.Fatalf("anime must turn off and the upgrade switch stay: %+v", got)
	}
	v2Request(t, server, http.MethodPost, "/series/save", form(url.Values{"disable_upgrades": {"false"}}))
	if got := latestConfig(state).Series[0]; got.DisableUpgrades {
		t.Fatalf("an explicit disable_upgrades=false must still apply: %+v", got)
	}
}

// TestGxAutoMarksCacheAndQueueManaged checks that with gx-torrent active and
// self-management on (the default), the cache and queue settings render as
// "Auto" (managed) instead of editable values.
func TestGxAutoMarksCacheAndQueueManaged(t *testing.T) {
	state := newTestAppState(t)
	page := uiSettingsPageFrom(state, "performance", v2SettingsModeExpert)
	managed := map[string]bool{}
	for _, g := range page.Groups {
		for _, f := range g.Fields {
			managed[f.Key] = f.Managed
		}
	}
	for _, key := range []string{"torrent_cache_size", "torrent_active_downloads", "torrent_dynamic_queue"} {
		if !managed[key] {
			t.Fatalf("setting %q must be managed (Auto) with gx-torrent self-management on", key)
		}
	}
}

// fakePieceEngine implements just enough of TorrentEngine for the piece
// diagnostics view; the embedded nil interface panics on any other method.
type fakePieceEngine struct {
	TorrentEngine
	hash string
}

func (fakePieceEngine) Name() string { return BackendGxTorrent }

func (f fakePieceEngine) List() []models.TorrentView {
	return []models.TorrentView{{Hash: f.hash, Name: "movie", State: "downloading", TotalSize: 700}}
}

func (fakePieceEngine) Trackers(string) ([]models.TrackerView, bool, error) {
	return nil, false, nil
}

func (fakePieceEngine) PieceRuns(string) ([]TorrentPieceRun, bool, error) {
	return []TorrentPieceRun{
		{Begin: 0, End: 3, State: "have"},
		{Begin: 4, End: 6, State: "downloading"},
	}, true, nil
}

func TestV2DetailPiecesTab(t *testing.T) {
	state := newTestAppState(t)
	fake := fakePieceEngine{hash: strings.Repeat("a", 40)}
	state.setActiveEngine(fake)

	view := v2DetailViewFrom(state, fake.hash, "pieces")
	hasTab := false
	for _, tab := range view.Tabs {
		if tab.ID == "pieces" {
			hasTab = true
		}
	}
	if !hasTab {
		t.Fatalf("the pieces tab is missing: %+v", view.Tabs)
	}
	if view.PieceCount != 7 || view.PiecesDone != 4 {
		t.Fatalf("pieces = %d/%d, want 4/7", view.PiecesDone, view.PieceCount)
	}
	if len(view.Pieces) != 2 || view.Pieces[0].State != "have" || view.Pieces[1].Pct == "0" {
		t.Fatalf("piece runs = %+v", view.Pieces)
	}

	// The API endpoint serves the same runs.
	api := httptest.NewServer(Router(state))
	defer api.Close()
	code, _, raw := webGet(t, api, "/api/torrents/"+fake.hash+"/pieces")
	body := string(raw)
	if code != http.StatusOK || !strings.Contains(body, `"runs"`) || !strings.Contains(body, "have") {
		t.Fatalf("pieces API -> %d: %s", code, body)
	}
}

// fakeBEP38Engine returns one torrent view carrying the BEP 38 hints.
type fakeBEP38Engine struct {
	TorrentEngine
	hash string
}

func (fakeBEP38Engine) Name() string { return BackendGxTorrent }

func (fakeBEP38Engine) Trackers(string) ([]models.TrackerView, bool, error) {
	return nil, false, nil
}

func (f fakeBEP38Engine) List() []models.TorrentView {
	return []models.TorrentView{{
		Hash: f.hash, Name: "movie", State: "downloading",
		Collections: []string{"com.example.s1", "com.example.s2"},
		Similar:     []string{strings.Repeat("a", 40), strings.Repeat("b", 40)},
	}}
}

// TestV2DetailShowsBEP38 checks the general tab lists the BEP 38 hint rows.
func TestV2DetailShowsBEP38(t *testing.T) {
	state := newTestAppState(t)
	hash := strings.Repeat("b", 40)
	state.setActiveEngine(fakeBEP38Engine{hash: hash})

	view := v2DetailViewFrom(state, hash, "general")
	rows := map[string]string{}
	for _, kv := range view.General {
		rows[kv.Label] = kv.Value
	}
	if got := rows["Collezioni BEP 38"]; got != "com.example.s1, com.example.s2" {
		t.Fatalf("collections row = %q", got)
	}
	if got := rows["Torrent simili BEP 38"]; got != "2" {
		t.Fatalf("similar row = %q", got)
	}
}

// TestV2AutoManagedLabel checks the detail tab names the entity that controls a
// torrent's scheduling instead of a bare yes/no.
func TestV2AutoManagedLabel(t *testing.T) {
	cases := []struct {
		name string
		in   models.TorrentView
		want string
	}{
		{"queue", models.TorrentView{AutoManaged: true}, v2SchedManaged},
		{"user pause", models.TorrentView{State: "paused"}, v2SchedPaused},
		{"queued", models.TorrentView{State: "queued"}, v2SchedPaused},
		{"parked", models.TorrentView{State: "stalled", Stalled: true}, v2SchedParked},
		{"pinned", models.TorrentView{Pinned: true}, v2SchedPinned},
		{"forced running", models.TorrentView{State: "downloading"}, v2SchedPinned},
		{"error outside the queue", models.TorrentView{State: "error"}, v2SchedPaused},
		{"checking outside the queue", models.TorrentView{State: "checking_files"}, v2SchedPaused},
		{"forced seeding", models.TorrentView{State: "seeding"}, v2SchedPinned},
	}
	for _, tc := range cases {
		if got := v2AutoManagedLabel(tc.in); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// Label and values are Italian catalog keys: each one must be translated
	// in every language, so the row never stays in Italian or English.
	for _, file := range bundledCatalogs() {
		_, entries := parseCatalog(t, file)
		for _, key := range []string{"Auto-gestito", v2SchedManaged, v2SchedPaused, v2SchedParked, v2SchedPinned} {
			if entries[key] == "" {
				t.Errorf("%s: %q has no translation", file.name, key)
			}
		}
	}
}

// TestV2CreamTheme pins the third theme so the toggle cannot silently drop it:
// the palette, the ink on its accent fill and the client cycle.
func TestV2CreamTheme(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, css := v2Request(t, server, http.MethodGet, "/static/gextto-ui.css", nil); code != http.StatusOK || !strings.Contains(css, `[data-theme="cream"]`) {
		t.Fatalf("cream palette missing from gextto-ui.css -> %d", code)
	}
	// The cream accent is a dark green: whatever is filled with it (active
	// chips, tabs, toggles) takes the white ink the palette declares.
	if code, css := v2Request(t, server, http.MethodGet, "/static/gextto-ui.css", nil); code != http.StatusOK ||
		!strings.Contains(css[strings.Index(css, `[data-theme="cream"] {`):], "--on-accent-fill: #fff;") {
		t.Fatalf("cream ink on the accent fill missing -> %d", code)
	}
	if code, js := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil); code != http.StatusOK || !strings.Contains(js, `["auto", "dark", "light", "cream", "custom"]`) {
		t.Fatalf("theme modes missing cream -> %d", code)
	}
	if _, modal := v2Request(t, server, http.MethodGet, "/theme", nil); !strings.Contains(modal, `value="cream" data-theme-mode="cream"`) {
		t.Fatal("cream theme missing from the theme picker")
	}
}

// TestV2AutoThemeFollowsTheSystem pins the "Automatico" theme: it is a choice
// stored as such (not a palette), it paints light or dark from the operating
// system before the first frame, and it follows a change of the system theme.
func TestV2AutoThemeFollowsTheSystem(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	_, modal := v2Request(t, server, http.MethodGet, "/theme", nil)
	if !strings.Contains(modal, `value="auto" data-theme-mode="auto"`) {
		t.Fatal("the Automatico theme is missing from the picker")
	}
	if !strings.Contains(modal, `theme-swatch-auto`) {
		t.Fatal("the Automatico card must show both halves, dark and light")
	}
	_, page := v2Request(t, server, http.MethodGet, "/", nil)
	if !strings.Contains(page, `matchMedia("(prefers-color-scheme: light)")`) {
		t.Fatal("the bootstrap must resolve Automatico before the first paint")
	}
	if strings.Contains(page, `data-theme="auto"`) {
		t.Fatal("data-theme must never be \"auto\": it is the light or dark palette")
	}
	_, js := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	if !strings.Contains(js, `(prefers-color-scheme: light)`) || !strings.Contains(js, `addEventListener("change", onSystemTheme)`) {
		t.Fatal("the client must follow a change of the system theme while the page is open")
	}
}

// TestV2ThemePicker pins the single "Tema" dialog: one button in the top bar
// and one in the phone menu, the built-in and editor themes as labelled
// radios, the four labelled colour inputs and saving/deleting a named theme on
// the server.
func TestV2ThemePicker(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, modal := v2Request(t, server, http.MethodGet, "/theme", nil)
	if code != http.StatusOK || !strings.Contains(modal, `role="dialog"`) || !strings.Contains(modal, `aria-labelledby="v2-theme-title"`) {
		t.Fatalf("theme dialog -> %d %s", code, modal)
	}
	if n := strings.Count(modal, `name="v2-theme"`); n != len(v2BuiltinThemes)+len(v2PresetThemes) {
		t.Fatalf("theme cards = %d, want %d", n, len(v2BuiltinThemes)+len(v2PresetThemes))
	}
	for _, want := range []string{`value="dark" data-theme-mode="dark"`, `value="cream" data-theme-mode="cream"`, `value="nord" data-theme-mode="custom"`, "<legend>"} {
		if !strings.Contains(modal, want) {
			t.Fatalf("theme dialog missing %q", want)
		}
	}
	for _, id := range []string{"v2-color-bg", "v2-color-surface", "v2-color-text", "v2-color-accent"} {
		// Each input sits inside its <label>, so it has an accessible name.
		if !regexp.MustCompile(`<label class="field"><span>[^<]+</span><input class="input" type="color" id="` + id + `"`).MatchString(modal) {
			t.Fatalf("colour input %s is missing or unlabelled", id)
		}
	}
	if code, old := v2Request(t, server, http.MethodGet, "/colors", nil); code != http.StatusOK || !strings.Contains(old, "v2-theme-title") {
		t.Fatal("the old /colors address must open the theme picker")
	}

	_, page := v2Request(t, server, http.MethodGet, "/", nil)
	// One place: the "Aspetto" menu carries the four quick themes and the link
	// to the full dialog, and the phone menu no longer repeats the controls.
	if n := strings.Count(page, `hx-get="/theme"`); n != 1 {
		t.Fatalf("theme button found %d times, want 1 (the Aspetto menu)", n)
	}
	for _, want := range []string{
		`class="v2-menu appearance-menu"`,
		`name="v2-theme-quick" value="auto" data-theme-mode="auto"`,
		`name="v2-theme-quick" value="cream" data-theme-mode="cream"`,
		`name="lang"`,
		`data-font="-5"`,
		`data-font-open`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("the Aspetto menu is missing %q", want)
		}
	}
	// The language selector and the text-size buttons left the phone menu: they
	// are inside the Aspetto panel now. (The setup panel of the dashboard keeps
	// its own selector, which is a different thing.)
	if strings.Contains(page, `nav-prefs-lang`) || strings.Contains(page, `data-font-open title="Scegli il tipo`) {
		t.Fatal("the phone menu still repeats the appearance controls")
	}
	if !regexp.MustCompile(`appearance-panel[\s\S]*name="lang"`).MatchString(page) {
		t.Fatal("the Aspetto panel has no language selector")
	}
	if strings.Contains(page, "data-theme-toggle") || strings.Contains(page, `hx-get="/colors"`) {
		t.Fatal("the separate theme toggle and colours button must be gone")
	}
	if !strings.Contains(page, `"--c-on-accent", colors.onAccent`) || !strings.Contains(page, `colors.tone === "light"`) {
		t.Fatal("bootstrap must paint the accent text colour and tone before the client runs")
	}
	_, css := v2Request(t, server, http.MethodGet, "/static/gextto-ui.css", nil)
	if !strings.Contains(css, `[data-theme="custom"]`) || !strings.Contains(css, `[data-tone="light"]`) || !strings.Contains(css, ".theme-card:has(input:focus-visible)") {
		t.Fatal("custom palette, light tone or theme card focus ring missing from gextto-ui.css")
	}
	_, js := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	for _, want := range []string{"function initThemeModal", "gextto_theme_id", "onAccent: accentOnColor"} {
		if !strings.Contains(js, want) {
			t.Fatalf("v2-core.js missing %q", want)
		}
	}

	// Save, replace by name (case-insensitive) and delete a theme.
	save := url.Values{"name": {"  Mio   tema "}, "bg": {"#101010"}, "surface": {"#202020"}, "text": {"#F0F0F0"}, "accent": {"#33aa77"}}
	_, saved := v2Request(t, server, http.MethodPost, "/theme/save", save)
	if !strings.Contains(saved, `data-theme-selected="saved:Mio tema"`) || !strings.Contains(saved, `value="saved:Mio tema" data-theme-mode="custom" data-bg="#101010"`) {
		t.Fatalf("saved theme not listed or not selected: %s", saved)
	}
	save.Set("name", "MIO TEMA")
	save.Set("bg", "#000000")
	v2Request(t, server, http.MethodPost, "/theme/save", save)
	if themes := v2SavedThemes(state); len(themes) != 1 || themes[0].Name != "MIO TEMA" || themes[0].Bg != "#000000" || themes[0].Text != "#f0f0f0" {
		t.Fatalf("theme not replaced by name: %+v", themes)
	}
	for _, bad := range []url.Values{
		{"name": {""}, "bg": {"#000000"}, "surface": {"#000000"}, "text": {"#ffffff"}, "accent": {"#ffffff"}},
		{"name": {"x"}, "bg": {"red"}, "surface": {"#000000"}, "text": {"#ffffff"}, "accent": {"#ffffff"}},
		{"name": {strings.Repeat("a", v2ThemeNameMax+1)}, "bg": {"#000000"}, "surface": {"#000000"}, "text": {"#ffffff"}, "accent": {"#ffffff"}},
	} {
		if _, body := v2Request(t, server, http.MethodPost, "/theme/save", bad); !strings.Contains(body, `role="alert"`) {
			t.Fatalf("invalid theme %v accepted", bad)
		}
	}
	if themes := v2SavedThemes(state); len(themes) != 1 {
		t.Fatalf("invalid themes were stored: %+v", themes)
	}
	_, deleted := v2Request(t, server, http.MethodPost, "/theme/delete", url.Values{"name": {"mio tema"}})
	if strings.Contains(deleted, "saved:") || len(v2SavedThemes(state)) != 0 {
		t.Fatal("theme not deleted")
	}
}

// TestV2ThemePresetsContrast keeps every bundled four-colour theme readable
// with the tokens gextto-ui.css derives from it: text on background and
// panels, the secondary text (75% text over the background) and the accent
// used for links and filled buttons.
func TestV2ThemePresetsContrast(t *testing.T) {
	ratio := func(a, b float64) float64 { return (math.Max(a, b) + 0.05) / (math.Min(a, b) + 0.05) }
	parse := func(hex string) [3]float64 {
		var c [3]float64
		for i := 0; i < 3; i++ {
			v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
			c[i] = float64(v)
		}
		return c
	}
	mix := func(a, b string, p float64) string {
		x, y := parse(a), parse(b)
		out := "#"
		for i := 0; i < 3; i++ {
			out += fmt.Sprintf("%02x", int(math.Round(x[i]*p+y[i]*(1-p))))
		}
		return out
	}
	seen := map[string]bool{}
	for _, theme := range v2PresetThemes {
		if seen[theme.ID] {
			t.Fatalf("duplicate theme id %s", theme.ID)
		}
		seen[theme.ID] = true
		bg, surface := v2ThemeLuminance(theme.Bg), v2ThemeLuminance(theme.Surface)
		text, accent := v2ThemeLuminance(theme.Text), v2ThemeLuminance(theme.Accent)
		muted := v2ThemeLuminance(mix(theme.Text, theme.Bg, 0.75))
		onAccent := math.Max(ratio(accent, v2ThemeLuminance("#04121f")), ratio(accent, 1))
		checks := map[string]float64{
			"text/background": ratio(text, bg), "text/panels": ratio(text, surface),
			"muted/panels": ratio(muted, surface), "accent/background": ratio(accent, bg),
			"accent/panels": ratio(accent, surface), "button text/accent": onAccent,
		}
		for name, value := range checks {
			min := 4.5
			if strings.HasPrefix(name, "text/") {
				min = 7
			}
			if value < min {
				t.Errorf("%s: %s contrast %.2f < %.1f", theme.Name, name, value, min)
			}
		}
	}
}

// TestV2ClientI18nCacheInvalidates checks the memoized client dictionary is
// rebuilt after a translation changes.
func TestV2ClientI18nCacheInvalidates(t *testing.T) {
	state := newTestAppState(t)
	if _, err := state.i18n.SeedDefaultTranslations(); err != nil {
		t.Fatal(err)
	}
	if err := state.i18n.SetLanguage("en"); err != nil {
		t.Fatal(err)
	}
	if first := string(v2ClientI18nJSON(state)); !strings.Contains(first, `"Copiato":"Copied"`) {
		t.Fatalf("first dictionary missing translation: %s", first)
	}
	if err := state.i18n.Set("en", "Copiato", "Copied!"); err != nil {
		t.Fatal(err)
	}
	if second := string(v2ClientI18nJSON(state)); !strings.Contains(second, "Copied!") {
		t.Fatalf("cache not invalidated after a translation change: %s", second)
	}
}

// The automatic removal at the end of seeding is a setting, not a toolbar
// switch: the Strumenti menu shows its state and links to the setting.
func TestV2AutoRemoveLivesInTheSettings(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	link := `href="/?view=settings&amp;tab=seeding&amp;highlight=auto_remove_completed#v2-setting-auto_remove_completed"`
	code, body := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK || !strings.Contains(body, link) {
		t.Fatalf("downloads -> %d: no link to the auto-remove setting", code)
	}
	if strings.Contains(body, `op:"auto_remove"`) {
		t.Fatal("the toolbar still carries the auto-remove switch")
	}
	if code, body := v2Request(t, server, http.MethodPost, "/downloads/settings", url.Values{"op": {"auto_remove"}, "value": {"true"}}); code != http.StatusBadRequest {
		t.Fatalf("auto_remove op -> %d: %s", code, body)
	}
}

// The tag menu sends the tag inside the bulk value; "tag:__new__" takes the
// name from the new-tag field and refuses an empty one.
func TestV2BulkTagFromTheMenu(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	tagOf := func(hash string) string {
		pairs, _ := state.db.TorrentTags()
		for _, pair := range pairs {
			if pair[0] == hash {
				return pair[1]
			}
		}
		return ""
	}
	if code, _ := v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"bulk": {"tag:serie"}, "hash": {"aaa", "bbb"}}); code != http.StatusOK {
		t.Fatalf("bulk tag -> %d", code)
	}
	if tagOf("aaa") != "serie" || tagOf("bbb") != "serie" {
		t.Fatalf("tag not assigned: %q %q", tagOf("aaa"), tagOf("bbb"))
	}
	_, body := v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"bulk": {"tag:__new__"}, "new_tag": {""}, "hash": {"aaa"}})
	if !strings.Contains(body, "scrivi il nome del nuovo tag") || tagOf("aaa") != "serie" {
		t.Fatalf("empty new tag must be refused: %q", tagOf("aaa"))
	}
	v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"bulk": {"tag:__new__"}, "new_tag": {"film"}, "hash": {"aaa"}})
	if tagOf("aaa") != "film" {
		t.Fatalf("new tag not assigned: %q", tagOf("aaa"))
	}
	v2Request(t, server, http.MethodPost, "/downloads/table", url.Values{"bulk": {"untag"}, "hash": {"aaa"}})
	if tagOf("aaa") != "" {
		t.Fatalf("untag left %q", tagOf("aaa"))
	}
}

// The theme button in the header targets #v2-modal; the shell must carry it on
// every page, including the logs page that has no page-level modal.
func TestV2LogsPageCarriesTheGlobalModal(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=logs", nil)
	if code != http.StatusOK {
		t.Fatalf("logs page -> %d", code)
	}
	if !strings.Contains(body, `id="v2-modal"`) {
		t.Fatal("the logs page has no #v2-modal target for the theme button")
	}
}

// TestV2DownloadsSpeedMenuFollowsTheSettings: the bandwidth menu marks the
// mode in force and describes what "Come da configurazione" means now.
func TestV2DownloadsSpeedMenuFollowsTheSettings(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	downloads := func() string {
		code, body := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
		if code != http.StatusOK {
			t.Fatalf("downloads -> %d: %s", code, body)
		}
		return body
	}
	set := func(key, value string) {
		if err := saveConfigSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatalf("save %s: %v", key, err)
		}
	}

	body := downloads()
	if !strings.Contains(body, "<span>Limiti fissi</span>") || strings.Count(body, `id="v2-speed-panel"`) != 1 || strings.Contains(body, "Togli l&#39;eccezione") {
		t.Fatal("by default the menu must show the fixed limits as the rule, once, with no exception")
	}
	set(speedModeSetting, speedModeAuto)
	body = downloads()
	if !strings.Contains(body, "È già la regola") || !strings.Contains(body, `data-speed-choice="auto" disabled`) {
		t.Fatal("with the Auto rule the Auto exception must be greyed out")
	}
	set("torrent_temp_auto", "1")
	body = downloads()
	if !strings.Contains(body, `aria-pressed="true" data-speed-choice="auto"`) || !strings.Contains(body, "Togli l&#39;eccezione") || !strings.Contains(body, "Poi torna la regola") {
		t.Fatal("the Auto exception must be marked, with a way back to the rule")
	}
}

// TestV2DownloadsQuickLimits: each quick choice changes one value of the
// temporary limit and keeps the others; it also turns the temporary Auto off.
func TestV2DownloadsQuickLimits(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	if err := saveConfigSetting(state.cfg.DataDir, "torrent_temp_auto", "1"); err != nil {
		t.Fatal(err)
	}
	post := func(values url.Values) string {
		values.Set("op", "temp_set")
		code, body := v2Request(t, server, http.MethodPost, "/downloads/settings", values)
		if code != http.StatusOK {
			t.Fatalf("temp_set %v -> %d: %s", values, code, body)
		}
		return body
	}
	setting := func(key string) string { return latestConfig(state).Settings[key] }

	body := post(url.Values{"dl": {"1024"}})
	if setting("torrent_temp_auto") != "0" || setting("torrent_temp_limit_enabled") != "1" || setting("torrent_temp_dl_limit") != "1024" {
		t.Fatalf("download preset: auto=%s enabled=%s dl=%s", setting("torrent_temp_auto"), setting("torrent_temp_limit_enabled"), setting("torrent_temp_dl_limit"))
	}
	if !strings.Contains(body, `id="v2-speed-panel" hx-swap-oob="innerHTML"`) || !strings.Contains(body, "<span>Eccezione</span>") {
		t.Fatal("the answer must refresh the bandwidth menu")
	}
	post(url.Values{"ul": {"256"}})
	if setting("torrent_temp_dl_limit") != "1024" || setting("torrent_temp_ul_limit") != "256" || setting("torrent_temp_limit_until") != "0" {
		t.Fatalf("upload preset lost a value: dl=%s ul=%s until=%s", setting("torrent_temp_dl_limit"), setting("torrent_temp_ul_limit"), setting("torrent_temp_limit_until"))
	}
	post(url.Values{"minutes": {"60"}})
	if setting("torrent_temp_dl_limit") != "1024" || setting("torrent_temp_ul_limit") != "256" || setting("torrent_temp_limit_until") == "0" {
		t.Fatalf("duration preset: dl=%s ul=%s until=%s", setting("torrent_temp_dl_limit"), setting("torrent_temp_ul_limit"), setting("torrent_temp_limit_until"))
	}
}

// TestV2BuildInfoOnMaintenance pins the line at the bottom of Maintenance: it
// must show the full build and the short commit (full hash in the tooltip), so
// the exact binary is identifiable after the version's third number rolls over.
func TestV2BuildInfoOnMaintenance(t *testing.T) {
	info := v2BuildInfoFor("1.2.0", "2000", "0123456789abcdef0123456789abcdef01234567")
	if info.Version != "1.2.0" || info.Build != "2000" {
		t.Fatalf("build info = %+v", info)
	}
	if info.Commit != "01234567" || info.CommitFull != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("commit = %q, full = %q", info.Commit, info.CommitFull)
	}
	// A binary built outside the scripts has no commit: the line still renders.
	empty := v2BuildInfoFor("1.2.0", "2000", "")
	if empty.Commit != "—" {
		t.Fatalf("empty commit = %q", empty.Commit)
	}

	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=maintenance", nil)
	if code != http.StatusOK {
		t.Fatalf("maintenance -> %d: %s", code, body)
	}
	if !strings.Contains(body, `class="v2-build-info"`) {
		t.Fatal("Maintenance must end with the build identity line")
	}
}

// TestOtherPanelsHaveNoBuildInfo: the footer belongs to Maintenance only.
func TestOtherPanelsHaveNoBuildInfo(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=integrations", nil)
	if code != http.StatusOK {
		t.Fatalf("integrations -> %d: %s", code, body)
	}
	if strings.Contains(body, `class="v2-build-info"`) {
		t.Fatal("Integrations must not show Maintenance's build footer")
	}
}

func TestV2TmdbAddStoresAudioMinimum(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	form := url.Values{
		"kind":     {"series"},
		"name":     {"Audio Preference Show"},
		"tmdb_id":  {"424242"},
		"language": {"ita"},
		"seasons":  {"1+"},
		"audio":    {"lossless-5.1"},
	}
	if code, body := v2Request(t, server, http.MethodPost, "/tmdb/add", form); code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("series add -> %d: %s", code, body)
	}
	cfg, err := LoadConfig(state.config_path)
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range cfg.Series {
		if series.Name != "Audio Preference Show" {
			continue
		}
		if series.Audio != "lossless-5.1" {
			t.Fatalf("audio = %q, want lossless-5.1", series.Audio)
		}
		return
	}
	t.Fatal("series was not added")
}

func TestV2SeriesSaveStoresAudioMinimum(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Audio Save Show", Quality: "1080p", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{
		"name":    {"Audio Save Show"},
		"seasons": {"1+"},
		"quality": {"1080p"},
		"audio":   {"high-7.1"},
	})
	if code != http.StatusNoContent {
		t.Fatalf("series save -> %d: %s", code, body)
	}
	cfg, err := LoadConfig(state.config_path)
	if err != nil {
		t.Fatal(err)
	}
	for _, series := range cfg.Series {
		if series.Name == "Audio Save Show" {
			if series.Audio != "high-7.1" {
				t.Fatalf("audio = %q, want high-7.1", series.Audio)
			}
			return
		}
	}
	t.Fatal("series not found")
}

func TestV2ScoreTestScoresAReleaseAndComparesTheLibrary(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	// The page leads with the upgrade rules, then the release test and the
	// quality profiles, then the weight cards.
	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=scores", nil)
	if code != http.StatusOK {
		t.Fatalf("scores tab -> %d", code)
	}
	rules := strings.Index(body, "id=\"input-upgrade_min_score_diff\"")
	test := strings.Index(body, "id=\"v2-score-test\"")
	profiles := strings.Index(body, "Profili di qualità")
	weights := strings.Index(body, "id=\"input-score_res_2160p\"")
	if rules < 0 || test < 0 || profiles < 0 || weights < 0 || !(rules < test && test < profiles && profiles < weights) {
		t.Fatalf("scores tab order: rules=%d test=%d profiles=%d weights=%d", rules, test, profiles, weights)
	}

	code, body = v2Request(t, server, http.MethodPost, "/settings/score-test", url.Values{"title": {"Show.S01E01.1080p.WEB-DL.H264-GRP"}})
	if code != http.StatusOK || !strings.Contains(body, "Punteggio qualità") || !strings.Contains(body, "1250") {
		t.Fatalf("score test -> %d: %s", code, body)
	}
	if !strings.Contains(body, "Nessuna copia in libreria") {
		t.Fatalf("an unknown release has no library copy: %s", body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/upgrade-impact", nil)
	if code != http.StatusOK || !strings.Contains(body, "Nessun episodio archiviato verrebbe sostituito") {
		t.Fatalf("upgrade impact on an empty library -> %d: %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodPost, "/settings/score-test", url.Values{"title": {""}})
	if code != http.StatusOK || !strings.Contains(body, "role=\"alert\"") {
		t.Fatalf("empty title must be reported: %d %s", code, body)
	}
}

func TestV2AddFormOffersProfilesAndStoresNoUpgrades(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Default","language":"ita"},{"id":2,"name":"Archivio 4K","quality":"2160p","audio":"lossless-5.1","language":"eng","subtitle":"ita","exclude":"cam, ts","disable_upgrades":true}]`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	// The add form asks only for the profile: no second quality or language
	// that could disagree with it.
	code, body := v2Request(t, server, http.MethodGet, "/tmdb/manual?kind=movie&name=Film", nil)
	if code != http.StatusOK || !strings.Contains(body, `name="quality_profile_id"`) || !strings.Contains(body, "Archivio 4K") {
		t.Fatalf("add form must offer the quality profiles: %d %s", code, body)
	}
	// The options carry the name only; the summary of the chosen one is shown
	// under the list (here the preselected Default).
	if !strings.Contains(body, `>Archivio 4K</option>`) || !strings.Contains(body, `id="v2-profile-summary" aria-live="polite">qualsiasi qualità · lingua ita</small>`) {
		t.Fatalf("profile options or summary not rendered as expected: %s", body)
	}
	for _, field := range []string{`name="quality"`, `name="language"`, `name="subtitle"`, `name="audio"`, `name="disable_upgrades"`} {
		if strings.Contains(body, field) {
			t.Fatalf("the add form still has %s next to the profile", field)
		}
	}
	form := url.Values{"kind": {"movie"}, "name": {"Film Senza Upgrade"}, "year": {"2020"}, "tmdb_id": {"77"},
		"quality_profile_id": {"2"}, "exclude": {"Accidental Partners, CAM"}}
	if code, body := v2Request(t, server, http.MethodPost, "/tmdb/add", form); code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("movie add -> %d: %s", code, body)
	}
	var movieID int64
	for _, movie := range latestConfig(state).Movies {
		if movie.Name != "Film Senza Upgrade" {
			continue
		}
		movieID = movie.ID
		if movie.Quality != "2160p" || movie.Audio != "lossless-5.1" || movie.Language != "eng" || movie.Subtitle != "ita" || !movie.DisableUpgrades {
			t.Fatalf("the profile did not decide the new movie: %+v", movie)
		}
		if movie.Exclude != "cam, ts, Accidental Partners" {
			t.Fatalf("exclusions = %q, want the profile's plus the title's", movie.Exclude)
		}
	}
	if movieID == 0 {
		t.Fatal("movie was not added")
	}
	// The movie form turns it off again (the unchecked box sends the hidden false).
	form = url.Values{"view": {"movies"}, "path": {"/api/movies/" + strconv.FormatInt(movieID, 10)}, "name": {"Film Senza Upgrade"}, "year": {"2020"},
		"disable_upgrades": {"false"}, "_v2_kind_disable_upgrades": {"select"}}
	if code, body := v2Request(t, server, http.MethodPost, "/section/form", form); code >= 400 {
		t.Fatalf("movie save -> %d: %s", code, body)
	}
	for _, movie := range latestConfig(state).Movies {
		if movie.ID == movieID && movie.DisableUpgrades {
			t.Fatal("the movie form did not turn «Niente upgrade» off")
		}
	}
}

func TestV2QualityProfileEditorOffersTheResolutions(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Default","quality":"1080p+","language":"ita"},{"id":2,"name":"Vecchio","quality":"<1080p","language":"ita"}]`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=scores", nil)
	if code != http.StatusOK || !strings.Contains(body, `name="qualities__0"`) {
		t.Fatalf("the profile must offer the accepted resolutions: %d", code)
	}
	if !strings.Contains(body, `value="1080p,2160p"`) {
		t.Fatal("a stored minimum was not expanded into the accepted resolutions")
	}
	// A maximum saved before the list existed is migrated to the same set of
	// resolutions the release filter already accepted.
	if !strings.Contains(body, `value="360p,480p,576p,720p,1080p"`) {
		t.Fatal("a stored free-text quality was not migrated")
	}
	if !strings.Contains(body, `name="upgrade__0"`) || !strings.Contains(body, `>Non sostituire mai</option>`) {
		t.Fatal("the profile must offer the single upgrade choice")
	}
	for _, tooltip := range []string{
		`title="Scrivi le risoluzioni accettate`,
		`title="Con «Migliora» una copia migliore`,
		`title="Lingua dell&#39;audio richiesta`,
	} {
		// Once on the label, once on the control: hovering the field must show
		// the explanation, not the bare label text the JS would put there.
		if count := strings.Count(body, tooltip); count < 2 {
			t.Fatalf("tooltip on the field control is missing (%d): %s", count, tooltip)
		}
	}
}

func TestV2QualityProfileLanguagesAreChooseOrType(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Default","language":"ita,fre","subtitle":"eng"}]`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=scores", nil)
	if code != http.StatusOK {
		t.Fatalf("scores tab -> %d", code)
	}
	for _, want := range []string{
		`name="language__0" value="ita,fre"`, `list="v2-combo-language-0"`, `<datalist id="v2-combo-language-0"><option value="ita">`,
		`name="subtitle__0" value="eng"`, `list="v2-combo-subtitle-0"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s", want)
		}
	}
}

func TestV2SeriesSaveWithoutAudioKeepsTheMinimum(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Keep Audio", Quality: "1080p", Audio: "high-5.1", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Keep%20Audio", nil)
	if code != http.StatusOK || strings.Contains(body, `name="audio"`) {
		t.Fatalf("the series page must not offer the minimum audio: %d", code)
	}
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{"name": {"Keep Audio"}, "seasons": {"*"}, "quality": {"720p"}, "flags": {"1"}, "disable_upgrades": {"false"}, "anime": {"false"}}); code >= 400 {
		t.Fatalf("save -> %d %s", code, body)
	}
	for _, series := range latestConfig(state).Series {
		if series.Name == "Keep Audio" && (series.Audio != "high-5.1" || series.Quality != "720p") {
			t.Fatalf("series after save = %+v", series)
		}
	}
}

func TestV2TitlePagesApplyAQualityProfile(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Default","language":"ita"},{"id":7,"name":"Full HD eng","quality":"1080p+","qualities":"1080p,2160p","cutoff":"1080p","audio":"high-5.1","language":"eng","subtitle":"ita","exclude":"cam","disable_upgrades":true}]`); err != nil {
		t.Fatal(err)
	}
	if err := SaveLibrary(state.cfg.DataDir,
		[]SeriesConfig{{Name: "Show", Seasons: "1+", Quality: "720p+", Language: "ita", Exclude: "spinoff", Enabled: true}},
		[]MovieConfig{{ID: 3, Name: "Film", Year: "2020", Quality: "", Language: "ita", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	// No profile has 720p+ · ita: the page offers «Valori attuali»; the movie
	// matches Default, which is preselected.
	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Show", nil)
	if code != http.StatusOK || !strings.Contains(body, `<option value="0" data-summary="720p&#43; · lingua ita · escludi spinoff" selected>Valori attuali</option>`) || strings.Contains(body, `name="quality"`) {
		t.Fatalf("series page profile choice: %d %s", code, body)
	}
	code, body = v2Request(t, server, http.MethodGet, "/?view=movies&movie=3", nil)
	if code != http.StatusOK || !strings.Contains(body, `data-summary="qualsiasi qualità · lingua ita" selected>Default</option>`) || strings.Contains(body, "Valori attuali") {
		i := strings.Index(body, "quality_profile_id")
		t.Fatalf("movie page profile choice: %d %s", code, body[i:min(len(body), i+900)])
	}

	// «Valori attuali» keeps everything.
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{"name": {"Show"}, "seasons": {"1+"}, "exclude": {"spinoff"}, "quality_profile_id": {"0"}, "flags": {"1"}, "anime": {"false"}}); code >= 400 {
		t.Fatalf("keep -> %d %s", code, body)
	}
	if got := latestConfig(state).Series[0]; got.Quality != "720p+" || got.Language != "ita" {
		t.Fatalf("keep changed the series: %+v", got)
	}
	// A profile copies its values and adds its exclusions to the title's.
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{"name": {"Show"}, "seasons": {"1+"}, "exclude": {"spinoff"}, "quality_profile_id": {"7"}, "flags": {"1"}, "anime": {"false"}}); code >= 400 {
		t.Fatalf("apply -> %d %s", code, body)
	}
	if got := latestConfig(state).Series[0]; got.Quality != "1080p+" || got.Audio != "high-5.1" || got.Language != "eng" || got.Subtitle != "ita" || !got.DisableUpgrades || got.Exclude != "cam, spinoff" ||
		strings.Join(got.Qualities, ",") != "1080p,2160p" || got.Cutoff != "" {
		t.Fatalf("series after profile = %+v", got)
	}
	form := url.Values{"view": {"movies"}, "path": {"/api/movies/3"}, "name": {"Film"}, "year": {"2020"}, "quality": {""}, "language": {"ita"}, "subtitle": {""},
		"quality_profile_id": {"7"}, "_v2_kind_quality_profile_id": {"number"}}
	if code, body := v2Request(t, server, http.MethodPost, "/section/form", form); code >= 400 {
		t.Fatalf("movie apply -> %d %s", code, body)
	}
	if got := latestConfig(state).Movies[0]; got.Quality != "1080p+" || got.Language != "eng" || got.Subtitle != "ita" || !got.DisableUpgrades || got.Exclude != "cam" ||
		strings.Join(got.Qualities, ",") != "1080p,2160p" || got.Cutoff != "" {
		t.Fatalf("movie after profile = %+v", got)
	}
}

// A title whose values match a profile but whose exclusions differ must not
// preselect that profile: saving an unrelated field would add the profile's
// exclusions without the operator asking for it.
func TestV2TitlePageKeepsExclusionsWhenNoProfileMatchesExactly(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Senza cam","quality":"1080p","language":"ita","exclude":"cam"}]`); err != nil {
		t.Fatal(err)
	}
	if err := SaveLibrary(state.cfg.DataDir,
		[]SeriesConfig{{Name: "Show", Seasons: "1+", Quality: "1080p", Language: "ita", Exclude: "spinoff", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, body := v2Request(t, server, http.MethodGet, "/?view=series&series=Show", nil)
	if code != http.StatusOK || !strings.Contains(body, `selected>Valori attuali</option>`) {
		t.Fatalf("the page must offer the current values: %d %s", code, body)
	}
	if code, body := v2Request(t, server, http.MethodPost, "/series/save", url.Values{"name": {"Show"}, "seasons": {"1+"},
		"exclude": {"spinoff"}, "quality_profile_id": {"0"}, "flags": {"1"}, "anime": {"false"}}); code >= 400 {
		t.Fatalf("save -> %d %s", code, body)
	}
	if got := latestConfig(state).Series[0]; got.Exclude != "spinoff" || got.Quality != "1080p" {
		t.Fatalf("an unrelated save changed the title: %+v", got)
	}
}

func TestV2QualityProfileRenameKeepsItsID(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey, `[{"id":1,"name":"Default","language":"ita"},{"id":11,"name":"720p-1080p · ita","quality":"720p-1080p","language":"ita"}]`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=settings&tab=scores", nil)
	if code != http.StatusOK || !strings.Contains(body, `<input type="hidden" name="id__1" value="11" />`) {
		t.Fatalf("the row must carry the profile id: %d", code)
	}
	form := url.Values{"editor": {"quality_profiles"}, "tab": {"scores"},
		"id__0": {"1"}, "name__0": {"Default"}, "language__0": {"ita"},
		"id__1": {"11"}, "name__1": {"HD o Full HD · ita"}, "quality__1": {"720p-1080p"}, "language__1": {"ita"},
		"id__2": {""}, "name__2": {"Nuovo"}, "quality__2": {"1080p+"}, "language__2": {"eng"}}
	if code, body := v2Request(t, server, http.MethodPost, "/settings/editor-save", form); code >= 400 {
		t.Fatalf("save -> %d %s", code, body)
	}
	profiles := ensureQualityProfiles(state)
	if len(profiles) != 3 || profiles[1].ID != 11 || profiles[1].Name != "HD o Full HD · ita" || profiles[2].ID != 12 {
		t.Fatalf("profiles = %+v", profiles)
	}
}

// A rejected save must not look like a success: a repeated profile name comes
// back to the editor as a message and the stored list stays untouched.
func TestV2QualityProfileDuplicateNameIsReported(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey,
		`[{"id":1,"name":"Default","language":"ita"}]`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	form := url.Values{"editor": {"quality_profiles"}, "tab": {"scores"},
		"id__0": {"1"}, "name__0": {"Default"}, "language__0": {"ita"},
		"id__1": {""}, "name__1": {"default"}, "quality__1": {"2160p"}, "language__1": {"ita"}}
	request, err := http.NewRequest(http.MethodPost, server.URL+"/settings/editor-save", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("HX-Request", "true")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	target := response.Header.Get("HX-Redirect")
	if !strings.Contains(target, "flash_err=1") || !strings.Contains(target, "tab=scores") {
		t.Fatalf("a rejected save must come back with the reason: %d %q", response.StatusCode, target)
	}
	// Following the redirect shows the message on the section.
	code, body := v2Request(t, server, http.MethodGet, target, nil)
	if code != http.StatusOK || !strings.Contains(body, `role="alert"`) ||
		!strings.Contains(body, "Nome del profilo già usato: default") {
		t.Fatalf("the reason is not on the page: %d", code)
	}
	// Nothing was stored: the rejected list did not replace the saved one.
	if profiles := ensureQualityProfiles(state); len(profiles) != 1 || profiles[0].Quality != "" {
		t.Fatalf("profiles = %+v", profiles)
	}
}

// TestV2ReasonLabelNeverShowsRawCodes: the "Perché:" line of Scarico shows the
// human label of the reason saved with the download, and every label is a
// catalog key so it is translated in all six languages.
func TestV2ReasonLabelNeverShowsRawCodes(t *testing.T) {
	keys := i18nCatalogKeys(t)
	for _, code := range []string{
		"approved", "upgrade", "gap_fill", "gap_filled",
		"last_resort", "restored", "stall_alternative", "manual",
		" APPROVED ", "Manual",
	} {
		label := v2ReasonLabel(code)
		if label == "" || strings.Contains(label, "_") {
			t.Fatalf("reason %q = %q, want a readable label", code, label)
		}
		if !keys[label] {
			t.Fatalf("reason %q = %q is not a catalog key, so it stays Italian", code, label)
		}
	}
	// A code nobody knows is left as it is: better than hiding it.
	if got := v2ReasonLabel("sconosciuto"); got != "sconosciuto" {
		t.Fatalf("unknown reason = %q", got)
	}
}

// TestV2DownloadsRowShowsTheReasonInPlainWords renders the real row template:
// the origin line must carry the human reason, never the saved code.
func TestV2DownloadsRowShowsTheReasonInPlainWords(t *testing.T) {
	set := v2TemplatesFor(nil)
	entry := v2DownloadEntry{
		Kind: "torrent",
		Torrent: &uiTorrentRow{
			Hash: "abc123", Name: "Example Movie 1999", Reason: "approved",
			State: "In download", ProgressPct: "0.0",
		},
	}
	var out bytes.Buffer
	if err := set.ExecuteTemplate(&out, "v2_download_row", entry); err != nil {
		t.Fatalf("render the downloads row: %v", err)
	}
	rendered := out.String()
	if !strings.Contains(rendered, "approvato") {
		t.Fatalf("the row does not show the reason in plain words: %s", rendered)
	}
	if strings.Contains(rendered, "approved") {
		t.Fatalf("the row still shows the raw reason code: %s", rendered)
	}
}

// TestV2DownloadsRowsRefreshInPlace pins that the automatic tick redraws the
// rows only: the filter, the sort menu and the tools above keep their state and
// the focus, while the counters that live outside follow out of band. The whole
// table used to be replaced every 5 s, toolbar included.
func TestV2DownloadsRowsRefreshInPlace(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, page := v2Request(t, server, http.MethodGet, "/?view=downloads", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /?view=downloads -> %d", code)
	}
	if !strings.Contains(page, `id="v2-download-rows" data-v2-poll hx-post="/partial/downloads/rows"`) {
		t.Fatal("the rows are not the element that refreshes")
	}
	if strings.Contains(page, "change from:#v2-tag-filter, every 5s") {
		t.Fatal("the whole table form must not poll any more")
	}
	if n := strings.Count(page, `id="v2-download-rows"`); n != 1 {
		t.Fatalf("the rows fragment appears %d times on the page", n)
	}
	if n := strings.Count(page, `id="v2-state-chips"`); n != 1 {
		t.Fatalf("the state chips appear %d times on the page, want 1", n)
	}

	code, rows := v2Request(t, server, http.MethodPost, "/partial/downloads/rows", nil)
	if code != http.StatusOK {
		t.Fatalf("rows partial -> %d", code)
	}
	if !strings.Contains(rows, `id="v2-download-rows"`) {
		t.Fatalf("the answer is not the rows fragment: %s", rows)
	}
	if strings.Contains(rows, `id="v2-torrent-form"`) || strings.Contains(rows, `id="v2-filter"`) {
		t.Fatal("the answer must not redraw the toolbar")
	}
	for _, want := range []string{
		`id="v2-session-count" hx-swap-oob`, `id="v2-temp-badge" hx-swap-oob`,
		`id="v2-state-chips" role="group"`, `hx-swap-oob="outerHTML"`,
	} {
		if !strings.Contains(rows, want) {
			t.Fatalf("the rows answer is missing the out-of-band update %q", want)
		}
	}

	code, rows = v2Request(t, server, http.MethodPost, "/partial/downloads/rows", url.Values{"auto_state": {"0"}})
	if code != http.StatusOK {
		t.Fatalf("rows partial with the refresh off -> %d", code)
	}
	if strings.Contains(rows, `data-v2-poll`) {
		t.Fatal("with the automatic refresh off the fragment must not start polling again")
	}
}

// TestV2DownloadsRowsPartialNeedsHtmx keeps the endpoint out of a plain browser
// navigation: without the htmx header it answers with the page.
func TestV2DownloadsRowsPartialNeedsHtmx(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.PostForm(server.URL+"/partial/downloads/rows", url.Values{})
	if err != nil {
		t.Fatalf("POST /partial/downloads/rows: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("without the htmx header -> %d, want 303", response.StatusCode)
	}
	if location := response.Header.Get("Location"); location != "/?view=downloads" {
		t.Fatalf("a plain POST must go back to the page, got %q", location)
	}
}

// TestV2ToastsAreReadableInEveryTheme pins the fix of the toast colours: the
// background comes from the theme surface, never from an undefined variable, an
// error is announced as an alert and waits for the person to close it.
func TestV2ToastsAreReadableInEveryTheme(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	_, css := v2Request(t, server, http.MethodGet, "/static/v2.css", nil)
	if strings.Contains(css, "var(--panel,") || strings.Contains(css, "var(--panel-bg") {
		t.Fatal("a stylesheet still reads a variable nobody defines")
	}
	if !strings.Contains(css, "background: var(--surface);") {
		t.Fatal("the toast background must be the theme surface")
	}

	_, page := v2Request(t, server, http.MethodGet, "/?view=dashboard&toast=Prova+non+riuscita&toast_err=1", nil)
	if !strings.Contains(page, `<div class="v2-toast error" role="alert" data-v2-toast-sticky="1">`) {
		t.Fatal("an error toast must be an alert that stays")
	}
	if !strings.Contains(page, `data-v2-toast-close`) {
		t.Fatal("the toast has no way to be closed")
	}

	_, js := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	for _, want := range []string{"data-v2-toast-sticky", "data-v2-toast-close", `isError ? "alert" : "status"`} {
		if !strings.Contains(js, want) {
			t.Fatalf("v2-core.js missing %q", want)
		}
	}
}

// TestV2MissingListFiltersWhileTyping pins the live filter of the Missing tab:
// the search box refreshes only the list, so the focus stays in the field.
func TestV2MissingListFiltersWhileTyping(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, page := v2Request(t, server, http.MethodGet, "/?view=series&tab=gaps", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /?view=series&tab=gaps -> %d", code)
	}
	for _, want := range []string{
		`hx-get="/partial/series/gaps" hx-target="#v2-gaps-list" hx-swap="outerHTML"`,
		`input changed delay:400ms`,
		`id="v2-gaps-list"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("the Missing filter is missing %q", want)
		}
	}

	code, list := v2Request(t, server, http.MethodGet, "/partial/series/gaps?f=zzzznonesiste", nil)
	if code != http.StatusOK {
		t.Fatalf("gaps partial -> %d", code)
	}
	if !strings.Contains(list, `id="v2-gaps-list"`) {
		t.Fatalf("the answer is not the list fragment: %s", list)
	}
	if !strings.Contains(list, "Nessuna serie con puntate mancanti corrisponde al filtro.") {
		t.Fatalf("a filter that matches nothing must say so: %s", list)
	}
}

// TestV2LiveUpdatesPauseWhenHidden pins the rule that nothing polls and no
// stream stays open while the tab is in the background: the daemon must not be
// woken for a page nobody is looking at, and the stream sends only the
// fragments the open page hosts.
func TestV2LiveUpdatesPauseWhenHidden(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	_, js := v2Request(t, server, http.MethodGet, "/static/v2-core.js", nil)
	for _, want := range []string{
		"function canPoll() { return !document.hidden; }",
		"window.gexttoCanPoll = canPoll;",
		`document.addEventListener("visibilitychange"`,
		`stream.close();`,
		`"/partial/chrome/sse?parts="`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("v2-core.js missing %q", want)
		}
	}

	// The stream answers at once, and only with what the page asked for.
	response, err := http.Get(server.URL + "/partial/chrome/sse?parts=status")
	if err != nil {
		t.Fatalf("GET the stream: %v", err)
	}
	defer response.Body.Close()
	buffer := make([]byte, 4096)
	n, _ := response.Body.Read(buffer)
	frame := string(buffer[:n])
	if !strings.Contains(frame, "event: chrome-status") {
		t.Fatalf("the first frame must carry the wanted fragment: %q", frame)
	}
	if strings.Contains(frame, "event: chrome-traffic") || strings.Contains(frame, "event: chrome-top") {
		t.Fatalf("the stream sent fragments the page did not ask for: %q", frame)
	}
}

// TestTooltipsExplainAndNeverRepeatTheLabel: a tooltip that repeats the visible
// label says nothing, and the interface is read by people who look at a control
// wondering what it will do. The templates must not fall back to the label as a
// title: either there is an explanation, or there is no tooltip.
func TestTooltipsExplainAndNeverRepeatTheLabel(t *testing.T) {
	paths, err := filepath.Glob("uiweb/v2/templates/*.html")
	if err != nil {
		t.Fatalf("glob templates: %v", err)
	}
	mute := regexp.MustCompile(`(?:trTitle|ed2kTitle) \.Label`)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if loc := mute.FindIndex(raw); loc != nil {
			t.Fatalf("%s: %q is a tooltip that only repeats the label; explain the control or drop the tooltip", path, "trTitle .Label")
		}
	}
}
