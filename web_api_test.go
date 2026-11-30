package gextto

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/models"
)

// newTestAppState builds a fully wired, hermetic AppState backed by temporary
// databases and a temporary data dir. It is shared by the web API tests and the
// engine cycle tests (same package).
//
// Hermeticity:
// - every SQLite file lives under t.TempDir();
// - the data/state/download/trash paths are redirected inside t.TempDir() so
// no handler can touch the repository's ./data directory;
// - DryRun is true and Active is false, so no real download starts;
// - the libtorrent client is a session-less dry-run client: the engine has no
// native session and List/Stats are pure in-memory no-ops.
//
// NOTE: the task brief suggested passing `nil` for torrents. That is not safe:
// `(*LibtorrentClient).List`/`Stats` dereference the receiver and panic on a nil
// pointer, and both `GET /api/status` and `GET /api/torrents` call them. A
// session-less client is the documented dry-run wiring (`NewLibtorrentClient`
// with `cfg.DryRun == true`) and keeps the state usable, so we use it here.
func newTestAppState(t *testing.T) *AppState {
	t.Helper()
	resetV2ClientI18nMemo()
	resetHTTPDownloadRegistry()
	// The notification log sink is process-wide: a test must put back the one
	// it found, or a later test would write into this test's closed database.
	previousAudit := notifyAudit
	t.Cleanup(func() { notifyAudit = previousAudit })
	dir := t.TempDir()

	db, err := OpenDatabase(filepath.Join(dir, "gextto.db"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	archive, err := OpenArchive(filepath.Join(dir, "archive.db"))
	if err != nil {
		t.Fatalf("OpenArchive: %v", err)
	}
	comics, err := OpenComicsDb(filepath.Join(dir, "comics.db"))
	if err != nil {
		t.Fatalf("OpenComicsDb: %v", err)
	}
	i18n, err := OpenI18nDb(filepath.Join(dir, "i18n.db"))
	if err != nil {
		t.Fatalf("OpenI18nDb: %v", err)
	}

	engine := NewEngine().WithDB(db)

	cfg := DefaultConfig()
	cfg.DataDir = dir
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.DownloadDir = filepath.Join(dir, "downloads")
	libtorrentTemp := filepath.Join(dir, "incomplete")
	cfg.DownloadTempDir = &libtorrentTemp
	trash := filepath.Join(dir, "trash")
	cfg.TrashPath = &trash
	cfg.DryRun = true
	// The automatic cycle is on by default; a test daemon starts no scheduler, so
	// this only keeps the config view agreeing with the page default.
	cfg.Active = true
	// Write a minimal configuration file pointing at the temporary directory so
	// LatestConfig reloads from an isolated config database instead of falling
	// back to `./data` (which would make the tests depend on the environment).
	configPath := filepath.Join(dir, "gextto.json")
	configJSON, err := json.Marshal(map[string]any{
		"data_dir":         dir,
		"state_dir":        filepath.Join(dir, "state"),
		"torrent_dir":      filepath.Join(dir, "downloads"),
		"torrent_temp_dir": filepath.Join(dir, "incomplete"),
		"trash_path":       filepath.Join(dir, "trash"),
		"dry_run":          true,
		"active":           true,
	})
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	if err := os.WriteFile(configPath, configJSON, 0o644); err != nil {
		t.Fatalf("write test config: %v", err)
	}

	// Use an unreachable qBittorrent backend: the tests must never depend on a
	// real gx-torrent answering on 127.0.0.1:8890 (the installation default).
	// Only the in-memory configuration is set: writing it to the config DB
	// would create gextto_config.db and confuse the maintenance widget tests.
	cfg.Settings["torrent_backend"] = BackendQbittorrent
	cfg.Settings["qbittorrent_url"] = "http://127.0.0.1:1"

	state := NewAppState(
		&cfg,
		configPath,
		i18n,
		db,
		archive,
		comics,
		engine,
		FromConfig(&cfg),
		NewTmdbClientWithLanguage(nil, "it-IT"),
	)
	if state == nil {
		t.Fatal("NewAppState returned nil")
	}
	return state
}

// pinStateConfig points the state at a configuration file of its own that
// carries exactly the configuration it has in memory.
//
// LatestConfig reloads the configuration whenever the generation changes, so a
// state without a file of its own reloads the defaults of the working directory
// plus whatever `./data` holds: on a developer machine that folder exists and
// carries real settings, in CI it does not, and the same test would then read
// two different configurations. The file keeps the test independent of both,
// and its data directory stays inside the test's temporary folder so the
// reload does not read `./data/gextto_config.db` either.
func pinStateConfig(t *testing.T, state *AppState) {
	t.Helper()
	if state.cfg == nil {
		t.Fatal("pinStateConfig: the state carries no configuration")
	}
	state.cfg.DataDir = t.TempDir()
	payload, err := json.Marshal(state.cfg)
	if err != nil {
		t.Fatalf("pinStateConfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "gextto.json")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatalf("pinStateConfig: %v", err)
	}
	state.config_path = path
}

// webGet performs a GET against the test server and returns status, headers and
// body.
func webGet(t *testing.T, server *httptest.Server, path string) (int, http.Header, []byte) {
	t.Helper()
	response, err := http.Get(server.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return response.StatusCode, response.Header, body
}

// TestRedownloadEpisodeMovesTheFileAndForcesTheGap is the specific test of the
// "Riscarica" action: it must move the archived file to the trash, delete the
// episode row and record a forced gap so the episode is fetched again even when
// a season pack covers the season.
func TestRedownloadEpisodeMovesTheFileAndForcesTheGap(t *testing.T) {
	state := newTestAppState(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "Example - S01E01 - Pilot.mkv")
	if err := os.WriteFile(file, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series(name) VALUES ('Example')"); err != nil {
		t.Fatal(err)
	}
	var sid int64
	if err := state.db.db.QueryRow("SELECT id FROM series WHERE name='Example'").Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if _, err := state.db.db.Exec("INSERT INTO episodes(series_id,season,episode,title,downloaded_at,archive_path) VALUES (?1,1,1,'Example - S01E01','2026-01-01 00:00:00',?2)", sid, file); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodPost, "/api/episodes/Example/1/1/redownload", nil)
	if code != http.StatusOK {
		t.Fatalf("redownload -> %d: %s", code, body)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the archived file must leave the library, stat err = %v", err)
	}
	var count int
	if err := state.db.db.QueryRow("SELECT COUNT(*) FROM episodes WHERE series_id=?1 AND season=1 AND episode=1", sid).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("episode row not cleared: %d", count)
	}
	if err := state.db.db.QueryRow("SELECT COUNT(*) FROM forced_gaps WHERE lower(series_name)='example' AND season=1 AND episode=1").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("forced gap not recorded: %d", count)
	}
}

func TestBrowserHandlerDownloadsUseGexttoEndpoints(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	tests := []struct {
		file string
		want []string
	}{
		{file: "gextto-magnet", want: []string{"Gextto", "/api/send-magnet"}},
		{file: "gextto-torrent", want: []string{"Gextto", "/api/send-magnet", "/api/upload-torrent"}},
		{file: "gextto-magnet.desktop", want: []string{"Name=Gextto Magnet Handler", "gextto-magnet"}},
		{file: "gextto-torrent.desktop", want: []string{"Name=Gextto Torrent Handler", "gextto-torrent"}},
		{file: "install.sh", want: []string{"Gextto - installazione handler", "/api/status", "gextto-magnet"}},
	}
	for _, test := range tests {
		code, headers, body := webGet(t, server, "/api/browser-handlers/download?file="+url.QueryEscape(test.file))
		if code != http.StatusOK {
			t.Fatalf("download %s -> %d", test.file, code)
		}
		if got := headers.Get("Content-Disposition"); !strings.Contains(got, test.file) {
			t.Fatalf("download %s content disposition = %q", test.file, got)
		}
		text := string(body)
		for _, marker := range test.want {
			if !strings.Contains(text, marker) {
				t.Errorf("download %s missing %q", test.file, marker)
			}
		}
	}
}

func TestBrowserHandlerDownloadUsesRequestHost(t *testing.T) {
	for host, want := range map[string]string{
		"nas.lan:5000":        "http://nas.lan:5000",
		"[::1]:5000":          "http://[::1]:5000",
		"evil\"; rm -rf ~; #": "http://127.0.0.1:5000",
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/browser-handlers/download?file=install.sh", nil)
		request.Host = host
		recorder := httptest.NewRecorder()
		BrowserHandlerDownload(recorder, request, nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("host %q -> %d", host, recorder.Code)
		}
		if body := recorder.Body.String(); !strings.Contains(body, want) || strings.Contains(body, "rm -rf") {
			t.Errorf("host %q: script does not use %s", host, want)
		}
		if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("host %q: X-Content-Type-Options = %q", host, got)
		}
	}
}

// webPostJSON performs a POST with a JSON body and returns status and body.
func webPostJSON(t *testing.T, server *httptest.Server, path, payload string) (int, []byte) {
	t.Helper()
	response, err := http.Post(server.URL+path, "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("POST %s: read body: %v", path, err)
	}
	return response.StatusCode, body
}

func TestWebApiStatus(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, header, body := webGet(t, server, "/api/status")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
	if contentType := header.Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("content-type = %q", contentType)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode status: %v (%s)", err, body)
	}
	if decoded["name"] != "gextto" {
		t.Fatalf("name = %v", decoded["name"])
	}
	if decoded["dry_run"] != true {
		t.Fatalf("dry_run = %v", decoded["dry_run"])
	}
	// The status carries both the version and the full build: after the
	// rollover the version's third number is no longer the build.
	if decoded["version"] != constants.VersionLabel() {
		t.Fatalf("version = %v, want %q", decoded["version"], constants.VersionLabel())
	}
	if decoded["build"] != constants.Build {
		t.Fatalf("build = %v, want %q", decoded["build"], constants.Build)
	}
}

func TestWebApiHealth(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, body := webGet(t, server, "/api/health")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode health: %v (%s)", err, body)
	}
	if _, ok := decoded["status"]; !ok {
		t.Fatalf("health report missing status: %s", body)
	}
}

func TestWebApiConfigIsObject(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, body := webGet(t, server, "/api/config")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("config is not a JSON object: %v (%s)", err, body)
	}
}

func TestWebApiSeriesAndMoviesHaveItemsArrays(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	for _, path := range []string{"/api/series", "/api/movies"} {
		status, _, body := webGet(t, server, path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body = %s", path, status, body)
		}
		decoded := map[string]any{}
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatalf("GET %s: decode: %v (%s)", path, err, body)
		}
		items, ok := decoded["items"].([]any)
		if !ok {
			t.Fatalf("GET %s: items is not an array: %s", path, body)
		}
		if len(items) != 0 {
			t.Fatalf("GET %s: expected an empty items array, got %d", path, len(items))
		}
	}
}

func TestWebApiTorrentsIsEmptyArray(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, body := webGet(t, server, "/api/torrents")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("torrents is not a JSON array: %v (%s)", err, body)
	}
	if len(items) != 0 {
		t.Fatalf("expected an empty array, got %d items: %s", len(items), body)
	}
}

func TestWebApiComics(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, body := webGet(t, server, "/api/comics")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("comics is not a JSON array: %v (%s)", err, body)
	}
}

func TestWebApiIndexAndUIAsset(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, header, body := webGet(t, server, "/")
	if status != http.StatusOK {
		t.Fatalf("GET /: status = %d", status)
	}
	if contentType := header.Get("Content-Type"); contentType != "text/html; charset=utf-8" {
		t.Fatalf("GET /: content-type = %q", contentType)
	}
	if !strings.Contains(string(body), "<html") {
		t.Fatalf("GET /: body does not contain <html: %s", body)
	}

	status, _, asset := webGet(t, server, "/static/v2-core.js")
	if status != http.StatusOK {
		t.Fatalf("GET /static/v2-core.js: status = %d", status)
	}
	if len(asset) == 0 {
		t.Fatal("GET /static/v2-core.js: empty body")
	}

	for _, path := range []string{"/legacy", "/ui", "/ui/", "/ui/static/gextto-ui.css", "/pkg/ui.js", "/pkg/ui_bg.wasm"} {
		status, _, _ := webGet(t, server, path)
		if status != http.StatusNotFound {
			t.Fatalf("GET %s: status = %d, want %d", path, status, http.StatusNotFound)
		}
	}
}

func TestSeriesSearchMissingRefreshesNewSeriesMetadata(t *testing.T) {
	tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/1399" {
			t.Fatalf("TMDB path = %q, want /tv/1399", r.URL.Path)
		}
		tmdbWriteJSON(t, w, `{"seasons":[{"season_number":1,"episode_count":3}]}`)
	})

	state := newTestAppState(t)
	key := "test-key"
	cfg := *state.cfg
	cfg.TmdbAPIKey = &key
	cfg.Series = []SeriesConfig{{Name: "Star Wars: The Clone Wars", Seasons: "1+", TmdbID: "1399", Enabled: true}}
	state.config_cache = &ConfigCache{
		generation: ConfigGeneration(),
		cfg:        &cfg,
		valid:      true,
	}

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	path := "/api/series/" + url.PathEscape("Star Wars: The Clone Wars") + "/search-missing"
	status, body := webPostJSON(t, server, path, `{}`)
	if status != http.StatusOK {
		t.Fatalf("POST %s: status = %d, body = %s", path, status, body)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	if decoded["searched"] != float64(3) {
		t.Fatalf("searched = %v, want 3", decoded["searched"])
	}
	if decoded["metadata_available"] != true {
		t.Fatalf("metadata_available = %v, want true", decoded["metadata_available"])
	}
}

func TestSeriesSearchMissingHasNoEpisodeCap(t *testing.T) {
	tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/1399" {
			t.Fatalf("TMDB path = %q, want /tv/1399", r.URL.Path)
		}
		tmdbWriteJSON(t, w, `{"seasons":[{"season_number":1,"episode_count":20}]}`)
	})

	state := newTestAppState(t)
	key := "test-key"
	cfg := *state.cfg
	cfg.TmdbAPIKey = &key
	cfg.Series = []SeriesConfig{{Name: "No Cap", Seasons: "1+", TmdbID: "1399", Enabled: true}}
	state.config_cache = &ConfigCache{
		generation: ConfigGeneration(),
		cfg:        &cfg,
		valid:      true,
	}

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	status, body := webPostJSON(t, server, "/api/series/No%20Cap/search-missing", `{}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	decoded := map[string]any{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	if decoded["searched"] != float64(20) || decoded["total"] != float64(20) {
		t.Fatalf("searched=%v total=%v, want 20 and 20 (%s)", decoded["searched"], decoded["total"], body)
	}
	// With no engine there is nothing to wait for: the answer is complete and
	// says so, so a partial one (the deadline) is recognisable.
	if decoded["complete"] != true {
		t.Fatalf("complete=%v, want true (%s)", decoded["complete"], body)
	}
}

// TestWebApiI18n: the language routes stay, the translation editor's write
// routes are gone.
func TestWebApiI18n(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if status, _, body := webGet(t, server, "/api/i18n/active"); status != http.StatusOK {
		t.Fatalf("active language: status code = %d, body = %s", status, body)
	}
	if status, _, body := webGet(t, server, "/api/i18n/languages"); status != http.StatusOK {
		t.Fatalf("languages: status code = %d, body = %s", status, body)
	}
	for _, path := range []string{"/api/i18n?lang=it", "/api/i18n/export/it"} {
		if status, _, _ := webGet(t, server, path); status == http.StatusOK {
			t.Errorf("GET %s still answers", path)
		}
	}
}

func TestWebApiBackup(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, body := webGet(t, server, "/api/backup")
	if status != http.StatusOK {
		t.Fatalf("status code = %d, body = %s", status, body)
	}
}

func TestWebApiBackupVerify(t *testing.T) {
	state := newTestAppState(t)
	path, err := CreateSnapshot(state.cfg.DataDir, filepath.Join(state.cfg.DataDir, "backups"), 5)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	status, body := webPostJSON(t, server, "/api/backup/verify", `{"name":"`+filepath.Base(path)+`"}`)
	if status != http.StatusOK || !strings.Contains(string(body), `"valid":true`) {
		t.Fatalf("status = %d, body = %s", status, body)
	}
}

func TestProviderGuidanceIsActionable(t *testing.T) {
	message, action := providerGuidance(models.ProviderStatus{LastError: "HTTP 401 unauthorized"})
	if message != "Il provider ha rifiutato l’accesso." {
		t.Fatalf("message = %q", message)
	}
	if !strings.Contains(action, "credenziali") || !strings.Contains(action, "Azzera") {
		t.Fatalf("action = %q", action)
	}
}

// TestWebApiSaveSettingPersists posts a setting and re-reads it straight from
// the config SQLite database.
//
// The task brief asked for the key "test_setting", but that key is NOT writable
// through this endpoint: both the Go handler and the original validate the
// key against an allow-list and answer 400 "setting is not writable through
// this endpoint". We therefore use a key with an allowed prefix ("notify_") to
// prove the persistence round-trip, and additionally pin the documented
// rejection of an arbitrary key.
func TestWebApiSaveSettingPersists(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	const key = "notify_test_setting"
	status, body := webPostJSON(t, server, "/api/config/settings", `{"key":"`+key+`","value":"1"}`)
	if status != http.StatusOK {
		t.Fatalf("POST settings: status = %d, body = %s", status, body)
	}

	configDB, err := OpenConfigDB(filepath.Join(state.cfg.DataDir, "gextto_config.db"))
	if err != nil {
		t.Fatalf("OpenConfigDB: %v", err)
	}
	defer configDB.Close()

	var value string
	if err := configDB.QueryRow("SELECT value FROM settings WHERE key=?1", key).Scan(&value); err != nil {
		t.Fatalf("setting %q not persisted: %v", key, err)
	}
	if value != "1" {
		t.Fatalf("setting %q = %q, want %q", key, value, "1")
	}

	// Arbitrary keys are rejected by design (documented contract).
	status, body = webPostJSON(t, server, "/api/config/settings", `{"key":"test_setting","value":"1"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("POST disallowed setting: status = %d, body = %s", status, body)
	}
}

func TestWebApiUnknownRoute404(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	status, _, _ := webGet(t, server, "/api/nonexistent-route")
	if status != http.StatusNotFound {
		t.Fatalf("unknown route status = %d, want 404", status)
	}
}

func TestTempLimitsReportTheSpeedPolicyInForce(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	read := func() map[string]any {
		t.Helper()
		code, _, body := webGet(t, server, "/api/torrents/temp-limits")
		if code != http.StatusOK {
			t.Fatalf("GET temp-limits -> %d: %s", code, body)
		}
		var policy map[string]any
		if err := json.Unmarshal(body, &policy); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return policy
	}
	if policy := read(); policy["source"] != "base" || policy["temp_active"] != false {
		t.Fatalf("initial policy = %v", policy)
	}

	if code, body := webPostJSON(t, server, "/api/torrents/temp-limits", `{"download_kib":500,"upload_kib":100,"minutes":30}`); code != http.StatusOK {
		t.Fatalf("POST temp-limits -> %d: %s", code, body)
	}
	policy := read()
	if policy["source"] != "temp" || policy["temp_active"] != true || policy["download_kib"] != 500.0 || policy["upload_kib"] != 100.0 {
		t.Fatalf("temporary policy = %v", policy)
	}
	if remaining := policy["temp_remaining_sec"].(float64); remaining <= 1700 || remaining > 1800 {
		t.Fatalf("temp_remaining_sec = %v", remaining)
	}

	if code, body := webPostJSON(t, server, "/api/torrents/temp-limits", `{"clear":true}`); code != http.StatusOK {
		t.Fatalf("POST clear -> %d: %s", code, body)
	}
	if policy := read(); policy["source"] != "base" || policy["temp_active"] != false {
		t.Fatalf("cleared policy = %v", policy)
	}
}

// The exception set in Downloads wins over the rule, the schedule included,
// whether it has an expiry or is kept until removed; an expired one is gone.
func TestSpeedPolicyExceptionBeatsTheSchedule(t *testing.T) {
	cfg := &Config{Settings: map[string]string{
		"torrent_sched_enabled":      "true",
		"torrent_sched_days":         "0,1,2,3,4,5,6",
		"torrent_sched_start":        "00:00",
		"torrent_sched_end":          "23:59",
		"torrent_sched_dl_limit":     "8000",
		"torrent_sched_ul_limit":     "1000",
		"torrent_temp_limit_enabled": "1",
		"torrent_temp_limit_until":   "0",
		"torrent_temp_dl_limit":      "3000",
		"torrent_temp_ul_limit":      "200",
	}}
	cfg.Transfer.DownloadLimitKib = 500
	cfg.Transfer.UploadLimitKib = 50
	if dl, ul, source := speedPolicy(cfg); dl != 3000 || ul != 200 || source != speedSourceTempKeep {
		t.Fatalf("exception until removed in a schedule window = %d/%d %s", dl, ul, source)
	}

	cfg.Settings["torrent_temp_limit_until"] = strconv.FormatInt(time.Now().Unix()+600, 10)
	if dl, ul, source := speedPolicy(cfg); dl != 3000 || ul != 200 || source != speedSourceTemp {
		t.Fatalf("exception with expiry in a schedule window = %d/%d %s", dl, ul, source)
	}

	cfg.Settings["torrent_temp_limit_until"] = strconv.FormatInt(time.Now().Unix()-1, 10)
	if dl, ul, source := speedPolicy(cfg); dl != 8000 || ul != 1000 || source != speedSourceSchedule {
		t.Fatalf("expired exception = %d/%d %s", dl, ul, source)
	}

	// The Auto exception with a duration, then expired.
	cfg.Settings["torrent_temp_limit_enabled"] = "0"
	cfg.Settings["torrent_temp_auto"] = "1"
	cfg.Settings["torrent_temp_limit_until"] = strconv.FormatInt(time.Now().Unix()+600, 10)
	if _, _, source := speedPolicy(cfg); source != speedSourceTempAuto {
		t.Fatalf("Auto exception = %s", source)
	}
	cfg.Settings["torrent_temp_limit_until"] = strconv.FormatInt(time.Now().Unix()-1, 10)
	if _, _, source := speedPolicy(cfg); source != speedSourceSchedule {
		t.Fatalf("expired Auto exception = %s", source)
	}

	cfg.Settings["torrent_temp_auto"] = "0"
	cfg.Settings["torrent_sched_enabled"] = "false"
	if dl, ul, source := speedPolicy(cfg); dl != 500 || ul != 50 || source != speedSourceBase {
		t.Fatalf("fixed limits = %d/%d %s", dl, ul, source)
	}
	// Auto outside the windows of the schedule.
	cfg.Settings["torrent_speed_auto"] = "true"
	if _, _, source := speedPolicy(cfg); source != speedSourceAuto {
		t.Fatalf("Auto rule = %s", source)
	}
}

// The single choice of the rule reads and writes the two switches.
func TestSpeedModeReadsAndWritesTheSwitches(t *testing.T) {
	state := newTestAppState(t)
	mode := func() string { return speedModeOf(latestConfig(state)) }
	if mode() != speedModeFixed {
		t.Fatalf("default mode = %s", mode())
	}
	for _, step := range []struct{ mode, auto, sched string }{
		{speedModeAuto, "true", "false"},
		{speedModeSchedule, "true", "true"}, // Auto stays Auto outside the windows
		{speedModeFixed, "false", "false"},
		{speedModeSchedule, "false", "true"},
	} {
		if err := saveConfigSetting(state.cfg.DataDir, speedModeSetting, step.mode); err != nil {
			t.Fatal(err)
		}
		cfg := latestConfig(state)
		if mode() != step.mode || cfg.Settings["torrent_speed_auto"] != step.auto || cfg.Settings["torrent_sched_enabled"] != step.sched {
			t.Fatalf("%s: mode=%s auto=%s sched=%s", step.mode, mode(), cfg.Settings["torrent_speed_auto"], cfg.Settings["torrent_sched_enabled"])
		}
		if _, stored := cfg.Settings[speedModeSetting]; stored {
			t.Fatal("the mode must not be stored on its own")
		}
	}
	if err := validateSettingValue(speedModeSetting, "turbo", latestConfig(state)); err == nil {
		t.Fatal("an unknown mode must be refused")
	}
}

func TestUpdateAndDeleteSeriesChangeOnlyTheGivenFields(t *testing.T) {
	state := newTestAppState(t)
	original := SeriesConfig{Name: "Show", Seasons: "1+", Quality: "1080p", Language: "ita", TvdbID: "77", TmdbID: "11", DisableUpgrades: true, Enabled: true, IgnoredSeasons: []int64{2}}
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{original, {Name: "Other", Seasons: "1+", Enabled: true}}, []MovieConfig{{ID: 7, Name: "Film"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, body := webPostJSON(t, server, "/api/series/Show", `{"enabled":false,"quality":" 720p ","aliases":["Lo Show",""]}`); code != http.StatusOK {
		t.Fatalf("POST series -> %d: %s", code, body)
	}
	cfg := latestConfig(state)
	got := cfg.Series[0]
	if got.Enabled || got.Quality != "720p" || len(got.Aliases) != 1 || got.Aliases[0] != "Lo Show" {
		t.Fatalf("changed fields not applied: %+v", got)
	}
	if got.TvdbID != "77" || got.TmdbID != "11" || !got.DisableUpgrades || got.Language != "ita" || len(got.IgnoredSeasons) != 1 || got.IgnoredSeasons[0] != 2 {
		t.Fatalf("untouched fields were lost: %+v", got)
	}
	if len(cfg.Movies) != 1 {
		t.Fatalf("movies must be kept: %+v", cfg.Movies)
	}
	if code, _ := webPostJSON(t, server, "/api/series/Show", `{"seasons":"  "}`); code != http.StatusBadRequest {
		t.Fatalf("empty seasons -> %d, want 400", code)
	}
	if code, _ := webPostJSON(t, server, "/api/series/Missing", `{"enabled":true}`); code != http.StatusNotFound {
		t.Fatalf("unknown series -> %d, want 404", code)
	}

	request, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/series/Lo%20Show", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("DELETE by alias -> %d", response.StatusCode)
	}
	if cfg := latestConfig(state); len(cfg.Series) != 1 || cfg.Series[0].Name != "Other" {
		t.Fatalf("series after delete: %+v", cfg.Series)
	}
}

// TestRenameSeriesMovesStoredState: changing the name in the series editor is
// a rename of the library row, not a delete and re-add. Episodes, metadata,
// history and every name-keyed table must follow it, so the series page still
// shows the archived files and the search does not start from scratch.
func TestRenameSeriesMovesStoredState(t *testing.T) {
	state := newTestAppState(t)
	original := SeriesConfig{Name: "Old Show", Seasons: "1+", Quality: "1080p", Language: "ita", Enabled: true}
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{original}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := state.db.db.Exec("INSERT INTO series(name) VALUES('Old Show')"); err != nil {
		t.Fatal(err)
	}
	var seriesID int64
	if err := state.db.db.QueryRow("SELECT id FROM series WHERE name='Old Show'").Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := state.db.db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec("INSERT INTO episodes(series_id,season,episode,title,archive_path,downloaded_at) VALUES(?1,1,1,'Pilot','/library/Old Show/S01E01.mkv',datetime('now'))", seriesID)
	exec("INSERT INTO series_metadata(series_name,season,episode_count,updated_at) VALUES('Old Show',1,10,datetime('now'))")
	exec("INSERT INTO episode_metadata(series_name,season,episode,air_date,updated_at) VALUES('Old Show',1,1,'2020-01-01',datetime('now'))")
	exec("INSERT INTO ignored_episodes(series_name,season,episode,created_at) VALUES('Old Show',1,2,datetime('now'))")
	exec("INSERT INTO gap_search_log(series_name,season,episode,last_searched_at) VALUES('Old Show',1,3,datetime('now'))")
	exec("INSERT INTO series_status(series_name,status,last_air_date,updated_at) VALUES('Old Show','Ended','',datetime('now'))")
	exec("INSERT INTO torrent_meta(hash,series_name,status,created_at,updated_at) VALUES('hash-old','Old Show','completed',datetime('now'),datetime('now'))")
	exec("INSERT INTO blocklist(magnet_hash,title,reason,created_at,series_name,season,episode) VALUES('magnet-old','release','',datetime('now'),'Old Show',1,4)")
	exec("INSERT INTO media_integrity(kind,series_name,season,episode,path,status,checked_at) VALUES('episode','Old Show',1,1,'/library/Old Show/S01E01.mkv','ok',datetime('now'))")
	exec("INSERT INTO acquisition_events(hash,first_at,at,level,message,series_name,season,episode) VALUES('hash-old',datetime('now'),datetime('now'),'INFO','downloaded','Old Show',1,1)")
	exec("INSERT INTO series_feed_seen(title,name,season,episode,found_at) VALUES('Old Show S01E01','Old Show',1,1,datetime('now'))")

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, body := webPostJSON(t, server, "/api/series/Old%20Show", `{"name":"New Show"}`); code != http.StatusOK {
		t.Fatalf("rename -> %d: %s", code, body)
	}
	cfg := latestConfig(state)
	if len(cfg.Series) != 1 || cfg.Series[0].Name != "New Show" || cfg.Series[0].Quality != "1080p" || cfg.Series[0].Seasons != "1+" {
		t.Fatalf("series after rename: %+v", cfg.Series)
	}
	episodes, err := state.db.EpisodesForSeries("New Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	archived := false
	for _, episode := range episodes {
		if episode.Season == 1 && episode.Episode == 1 && episode.ArchivePath != nil && *episode.ArchivePath == "/library/Old Show/S01E01.mkv" {
			archived = true
		}
	}
	if !archived {
		t.Fatalf("the archived episode did not follow the rename: %+v", episodes)
	}
	if old, err := state.db.EpisodesForSeries("Old Show", nil); err != nil || len(old) != 0 {
		t.Fatalf("the old name must have no episodes left: %+v (%v)", old, err)
	}
	count := func(query string) int {
		t.Helper()
		var total int
		if err := state.db.db.QueryRow(query).Scan(&total); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return total
	}
	if count("SELECT COUNT(*) FROM series WHERE name='New Show'") != 1 || count("SELECT COUNT(*) FROM series WHERE name='Old Show'") != 0 {
		t.Fatal("the series row did not follow the rename")
	}
	for _, table := range []string{"series_metadata", "episode_metadata", "ignored_episodes", "gap_search_log", "series_status", "torrent_meta", "blocklist", "media_integrity", "acquisition_events"} {
		if left := count("SELECT COUNT(*) FROM " + table + " WHERE series_name='Old Show'"); left != 0 {
			t.Errorf("%s still has %d rows under the old name", table, left)
		}
		if moved := count("SELECT COUNT(*) FROM " + table + " WHERE series_name='New Show'"); moved == 0 {
			t.Errorf("%s lost its rows", table)
		}
	}
	if count("SELECT COUNT(*) FROM series_feed_seen WHERE name='New Show'") != 1 {
		t.Error("the seen-in-feed row did not follow the rename")
	}
}

// TestRenameSeriesRefusesBadNames: the rename goes through the same editor as
// the other fields, so an empty name, a path separator or another series'
// title (or alias) is refused before anything is saved.
func TestRenameSeriesRefusesBadNames(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{
		{Name: "Show", Seasons: "1+", Enabled: true},
		{Name: "Other", Seasons: "1+", Enabled: true, Aliases: []string{"Other Alias"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	for _, step := range []struct {
		name string
		body string
		want int
	}{
		{"empty", `{"name":"  "}`, http.StatusBadRequest},
		{"slash", `{"name":"Show/Season"}`, http.StatusBadRequest},
		{"another title", `{"name":"Other"}`, http.StatusConflict},
		{"another alias", `{"name":"Other Alias"}`, http.StatusConflict},
	} {
		if code, body := webPostJSON(t, server, "/api/series/Show", step.body); code != step.want {
			t.Fatalf("%s -> %d, want %d: %s", step.name, code, step.want, body)
		}
	}
	cfg := latestConfig(state)
	if cfg.Series[0].Name != "Show" || cfg.Series[1].Name != "Other" {
		t.Fatalf("a refused rename changed the library: %+v", cfg.Series)
	}
}

// TestRenameSeriesKeepsAutoDetectedArchiveFolder: when the folder was found by
// name and not typed into the editor, the rename stores that folder as the
// series path. Otherwise the new name would no longer match it and the next
// episodes would fall back to the archive root.
func TestRenameSeriesKeepsAutoDetectedArchiveFolder(t *testing.T) {
	state := newTestAppState(t)
	root := t.TempDir()
	folder := filepath.Join(root, "Old Show")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveConfigSetting(state.cfg.DataDir, "archive_root", root); err != nil {
		t.Fatal(err)
	}
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Old Show", Seasons: "1+", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	if code, body := webPostJSON(t, server, "/api/series/Old%20Show", `{"name":"New Show"}`); code != http.StatusOK {
		t.Fatalf("rename -> %d: %s", code, body)
	}
	if got := latestConfig(state).Series[0].ArchivePath; got != folder {
		t.Fatalf("archive path after rename = %q, want %q", got, folder)
	}
}

// The Storico "Oggi" switch must return only the downloads completed today,
// comparing in the same local timezone the table displays.
func TestTorrentHistoryTodayFilter(t *testing.T) {
	state := newTestAppState(t)
	now := time.Now().UTC()
	insert := func(hash, name, at string) {
		if _, err := state.db.db.Exec(`INSERT INTO torrent_meta(hash,name,status,created_at,updated_at,completed_at,removed_at,processed_path)
			VALUES(?1,?2,'completed',?3,?3,?3,?3,'/library')`, hash, name, at); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
	}
	insert("hash-today", "Today Show", now.Format("2006-01-02 15:04:05"))
	insert("hash-old", "Old Show", now.Add(-24*time.Hour).Format("2006-01-02 15:04:05"))

	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)

	code, _, body := webGet(t, server, "/api/torrents/history?limit=10&day=today")
	if code != http.StatusOK {
		t.Fatalf("history today -> %d: %s", code, body)
	}
	var todayReply struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(body, &todayReply); err != nil {
		t.Fatalf("decode today: %v", err)
	}
	if len(todayReply.Items) != 1 || fmt.Sprint(todayReply.Items[0]["name"]) != "Today Show" {
		t.Fatalf("today filter returned %+v", todayReply.Items)
	}

	code, _, body = webGet(t, server, "/api/torrents/history?limit=10")
	if code != http.StatusOK {
		t.Fatalf("history all -> %d: %s", code, body)
	}
	var allReply struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &allReply); err != nil {
		t.Fatalf("decode all: %v", err)
	}
	if len(allReply.Items) != 2 {
		t.Fatalf("unfiltered history returned %d items, want 2", len(allReply.Items))
	}
}
