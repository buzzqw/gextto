package gextto

// Targeted tests for the S1–S11 security findings (see /home/andres/ember-gextto.md):
// host allowlist, guarded torrent fetches, magnet confirmation and save_path
// validation, apikey-in-query scoping, config-import sections, comic download
// caps, symlink-resolved path validators, masked ConfigView secrets, the
// stream proxy, safe update extraction and the IP filter decompression cap.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// --- S1: Host allowlist -----------------------------------------------------

func TestHostAllowlistGuard(t *testing.T) {
	state := newTestAppState(t)
	if err := saveConfigSetting(state.cfg.DataDir, "allowed_hosts", "nas.local:5000, Media.Box"); err != nil {
		t.Fatal(err)
	}
	allowed := hostAllowlistGuard(state, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		host string
		want int
	}{
		{"127.0.0.1:5000", http.StatusOK},
		{"[::1]:5000", http.StatusOK},
		{"localhost:5000", http.StatusOK},
		{"192.168.1.9", http.StatusOK},
		{"nas.local:5000", http.StatusOK}, // listed, with port in the entry
		{"nas.local:9999", http.StatusOK}, // compared without port
		{"media.box", http.StatusOK},      // listed, case-insensitive
		{"evil.example:5000", http.StatusForbidden},
		{"example.com", http.StatusForbidden},
		{"", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.Host = tc.host
		rec := httptest.NewRecorder()
		allowed.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("Host %q: got %d, want %d", tc.host, rec.Code, tc.want)
		}
	}
}

func TestHostAllowlistRefusalLogIsBounded(t *testing.T) {
	hostRefusalLog.Lock()
	saved := hostRefusalLog.last
	hostRefusalLog.last = make(map[string]time.Time, hostRefusalLogMaxEntries)
	for i := 0; i < hostRefusalLogMaxEntries; i++ {
		hostRefusalLog.last[fmt.Sprintf("flood-%d.example", i)] = time.Now()
	}
	hostRefusalLog.Unlock()
	t.Cleanup(func() {
		hostRefusalLog.Lock()
		hostRefusalLog.last = saved
		hostRefusalLog.Unlock()
	})

	logHostRefusal("new-flood.example")

	hostRefusalLog.Lock()
	size := len(hostRefusalLog.last)
	_, kept := hostRefusalLog.last["new-flood.example"]
	hostRefusalLog.Unlock()
	if size > hostRefusalLogMaxEntries || !kept {
		t.Fatalf("refusal log after flooding: size = %d, new host kept = %v, want size <= %d with the new host recorded (map cleared, then inserted)", size, kept, hostRefusalLogMaxEntries)
	}
}

func TestValidateAllowedHostsSetting(t *testing.T) {
	cfg := &Config{Settings: map[string]string{}}
	for _, ok := range []string{"", "nas.local", "nas.local:5000, 192.168.1.5", "[::1]:9000"} {
		if err := validateSettingValue("allowed_hosts", ok, cfg); err != nil {
			t.Errorf("validateAllowedHosts(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"http://nas.local", "*.local", "nas.local:abc", "nas.local:99999", "nas/local"} {
		if err := validateSettingValue("allowed_hosts", bad, cfg); err == nil {
			t.Errorf("validateAllowedHosts(%q) accepted, want error", bad)
		}
	}
}

// --- S2: guarded FetchTorrent ----------------------------------------------

func torrentServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("d8:announce0:4:infodee"))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestFetchTorrentRefusesUntrustedPrivateAddress(t *testing.T) {
	server := torrentServer(t)
	// No configured feeds/indexers: the loopback test server is a private
	// address chosen by the "feed", so the dial guard must refuse it.
	_, _, err := NewEngine().FetchTorrent(context.Background(), server.URL+"/x.torrent")
	if err == nil || !strings.Contains(err.Error(), "private or local") {
		t.Fatalf("untrusted private fetch: err = %v, want a private-address refusal", err)
	}
	// The same server as a configured feed host (a LAN Jackett) is trusted.
	payload, magnet, err := NewEngine().FetchTorrentWithConfig(context.Background(), server.URL+"/x.torrent",
		&Config{FeedURLs: []string{server.URL}})
	if err != nil {
		t.Fatalf("configured feed fetch: %v", err)
	}
	if magnet != "" || len(payload) == 0 {
		t.Fatalf("configured feed fetch: payload %d bytes, magnet %q", len(payload), magnet)
	}
}

func TestFetchTorrentRedirectFromTrustedToPrivateIsRefused(t *testing.T) {
	target := torrentServer(t)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x.torrent", http.StatusFound)
	}))
	defer feed.Close()
	// The feed host is trusted, but the redirect leaves it for another
	// private host (different port): only hops back to the trusted host may
	// use the plain transport.
	_, _, err := NewEngine().FetchTorrentWithConfig(context.Background(), feed.URL+"/x.torrent",
		&Config{FeedURLs: []string{feed.URL}})
	if err == nil || !strings.Contains(err.Error(), "private or local") {
		t.Fatalf("redirect to another private host: err = %v, want a private-address refusal", err)
	}
}

func TestSafeRedirectBlocksDowngradeAndStripsCredentials(t *testing.T) {
	httpsReq := httptest.NewRequest(http.MethodGet, "https://indexer.example/x", nil)
	httpReq := httptest.NewRequest(http.MethodGet, "http://indexer.example/x", nil)
	if err := safeRedirect(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("https→http downgrade accepted")
	}
	origin := httptest.NewRequest(http.MethodGet, "https://a.example/x", nil)
	cross := httptest.NewRequest(http.MethodGet, "https://b.example/y", nil)
	cross.Header.Set("Authorization", "Bearer secret")
	cross.Header.Set("X-Api-Key", "secret")
	if err := safeRedirect(cross, []*http.Request{origin}); err != nil {
		t.Fatalf("cross-origin redirect refused: %v", err)
	}
	if cross.Header.Get("Authorization") != "" || cross.Header.Get("X-Api-Key") != "" {
		t.Fatal("credentials survived a cross-origin redirect")
	}
}

func TestComicPageClientUsesPublicTransportAndKeepsCustomTransport(t *testing.T) {
	if got := NewGetComicsClient().client.Transport; got != publicHTTPTransport() {
		t.Fatalf("production page client transport = %T, want the public transport", got)
	}
	plain := comicsPageClient(&http.Client{Timeout: 3 * time.Second})
	if plain.Transport != publicHTTPTransport() {
		t.Fatalf("plain page client transport = %T, want the public transport", plain.Transport)
	}
	if plain.Timeout != 3*time.Second {
		t.Fatalf("plain page client timeout = %v, want the caller's 3s", plain.Timeout)
	}
	if plain.CheckRedirect == nil {
		t.Fatal("plain page client has no redirect policy")
	}
	if got := comicsPageClient(nil); got.Transport != publicHTTPTransport() || got.Timeout != 15*time.Second {
		t.Fatalf("nil page client = transport %T, timeout %v; want public transport and 15s", got.Transport, got.Timeout)
	}
	custom := &http.Transport{}
	if got := comicsPageClient(&http.Client{Transport: custom}); got.Transport != http.RoundTripper(custom) {
		t.Fatal("a caller-supplied transport must be kept untouched")
	}
}

func TestComicPageFetchRefusesPrivateAddressButKeepsTestTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><a href="magnet:?xt=urn:btih:8fd17ab42ed591c4cda1e92a8657dd9b13981411">MAGNET</a></body></html>`)
	}))
	defer server.Close()

	plain := &GetComicsClient{client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: safeRedirect}, baseURL: server.URL}
	if _, err := plain.Links(server.URL + "/post/"); err == nil || !strings.Contains(err.Error(), "private or local") {
		t.Fatalf("plain page fetch to a loopback address: err = %v, want a private-address refusal", err)
	}

	withTransport := &GetComicsClient{client: server.Client(), baseURL: server.URL}
	links, err := withTransport.Links(server.URL + "/post/")
	if err != nil {
		t.Fatalf("custom-transport page fetch: %v", err)
	}
	if len(links.Magnets) != 1 {
		t.Fatalf("custom-transport page fetch: magnets = %v, want the one link", links.Magnets)
	}
}

// --- S3: magnet page + save_path validation ---------------------------------

func TestMagnetPageNeedsAnExplicitClick(t *testing.T) {
	rec := httptest.NewRecorder()
	MagnetHandler(rec, httptest.NewRequest(http.MethodGet, "/magnet?url=magnet:?xt=urn:btih:abc", nil), nil)
	body := rec.Body.String()
	if !strings.Contains(body, `id="add"`) || !strings.Contains(body, "Aggiungi alla sessione") {
		t.Fatal("magnet page has no confirmation button")
	}
	if !strings.Contains(body, `add.addEventListener("click"`) {
		t.Fatal("magnet page does not wait for a click before posting")
	}
	if strings.Contains(body, "</script>\n</body>") && strings.Index(body, "fetch(") < strings.Index(body, "addEventListener") {
		t.Fatal("magnet page posts before the click handler is registered")
	}
}

func TestTorrentSavePathMustBeConfigured(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	archiveRoot := filepath.Join(root, "archive")
	cfg := &Config{DownloadDir: downloadDir, ArchiveRoot: &archiveRoot}
	allowed := []string{"", downloadDir, filepath.Join(downloadDir, "Sub"), filepath.Join(archiveRoot, "Show")}
	for _, p := range allowed {
		if !torrentSavePathAllowed(cfg, p) {
			t.Errorf("save path %q must be accepted", p)
		}
	}
	refused := []string{"/etc", "/", "relative/path", filepath.Join(root, "elsewhere")}
	for _, p := range refused {
		if torrentSavePathAllowed(cfg, p) {
			t.Errorf("save path %q must be refused", p)
		}
	}
}

// --- S4: apikey in query + network warning predicate ------------------------

func TestAuthAPIKeyInQueryOnlyForCalendar(t *testing.T) {
	_, handler := authTestServer(t, map[string]string{
		"auth_enabled":      "true",
		"auth_api_key":      "key-123",
		"auth_password":     "pw",
		"auth_local_bypass": "false",
	})
	remote := "198.51.100.7:4000"
	if got := authRequest(handler, http.MethodGet, "/feed/calendar.ics?apikey=key-123", remote, nil); got.Code == http.StatusUnauthorized {
		t.Fatal("the read-only calendar subscription must accept ?apikey=")
	}
	if got := authRequest(handler, http.MethodGet, "/api/health?apikey=key-123", remote, nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("?apikey= on the API: got %d, want 401 (header only)", got.Code)
	}
	if got := authRequest(handler, http.MethodGet, "/api/health", remote, func(r *http.Request) {
		r.Header.Set("X-Api-Key", "key-123")
	}); got.Code != http.StatusOK {
		t.Fatalf("header API key: got %d, want 200", got.Code)
	}
}

func TestNonLoopbackListen(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:5000":   false,
		"[::1]:5000":       false,
		"localhost:5000":   false,
		"0.0.0.0:5000":     true,
		":5000":            true,
		"192.168.1.5:5000": true,
		"nas.local:5000":   true,
		"":                 true,
	} {
		if got := nonLoopbackListen(addr); got != want {
			t.Errorf("nonLoopbackListen(%q) = %v, want %v", addr, got, want)
		}
	}
}

// --- S5: config import sections ---------------------------------------------

func TestConfigImportExtraSectionsAreWhitelisted(t *testing.T) {
	document := configExport{
		Format: configExportFormat, SchemaVersion: configExportVersion,
		Sections: map[string]json.RawMessage{
			"settings":      json.RawMessage(`{}`),
			"event_hooks":   json.RawMessage(`[{"name":"hello","program":"/bin/echo","args":"ciao"}]`),
			"auth_enabled":  json.RawMessage(`false`),
			"bogus_section": json.RawMessage(`{"x":1}`),
		},
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := parseConfigImport(raw, &Config{Settings: map[string]string{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plan.settings["auth_enabled"]; ok {
		t.Fatal("an auth_enabled section was applied as a setting")
	}
	if _, ok := plan.settings["bogus_section"]; ok {
		t.Fatal("an unknown section was applied as a setting")
	}
	if _, ok := plan.settings["event_hooks"]; !ok {
		t.Fatal("the whitelisted event_hooks section was not kept")
	}
	joined := strings.Join(plan.warnings, "\n")
	if !strings.Contains(joined, "unknown section auth_enabled") || !strings.Contains(joined, "unknown section bogus_section") {
		t.Fatalf("warnings do not name the ignored sections: %v", plan.warnings)
	}
	if len(plan.eventHooks) != 1 || plan.eventHooks[0].Program != "/bin/echo" || plan.eventHooks[0].Args != "ciao" {
		t.Fatalf("hook preview = %+v, want the program and its args", plan.eventHooks)
	}
	found := false
	for _, name := range plan.sections {
		if name == "event_hooks" {
			found = true
		}
	}
	if !found {
		t.Fatalf("preview sections %v do not list event_hooks", plan.sections)
	}
}

// --- S6: comic download caps -------------------------------------------------

func TestComicDirectDownloadByteCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4096))
	}))
	defer server.Close()
	saved := maxComicDownloadBytes
	maxComicDownloadBytes = 1024
	t.Cleanup(func() { maxComicDownloadBytes = saved })
	_, err := DownloadHTTP(server.Client(), server.URL+"/comic.cbz", t.TempDir(), "Cap Test")
	if !errors.Is(err, errComicDownloadTooLarge) {
		t.Fatalf("oversized comic download: err = %v, want the byte-cap error", err)
	}
	if !isPermanentComicDownloadError(err) {
		t.Fatal("the byte-cap error must be permanent (no retry loop)")
	}
}

func TestDownloadTorrentFileTimesOut(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	saved := downloadTorrentFileTimeout
	downloadTorrentFileTimeout = 150 * time.Millisecond
	t.Cleanup(func() { downloadTorrentFileTimeout = saved })
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := DownloadTorrentFile(server.Client(), server.URL+"/x.torrent", t.TempDir())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a hanging torrent download must fail on timeout")
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("timeout took %s", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DownloadTorrentFile did not honour its timeout")
	}
}

// --- S7: symlink-resolved path validators ------------------------------------

func TestPathValidatorsResolveSymlinks(t *testing.T) {
	root := t.TempDir()
	downloadDir := filepath.Join(root, "downloads")
	outside := filepath.Join(root, "outside")
	dataDir := filepath.Join(root, "data")
	for _, dir := range []string{downloadDir, outside, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(downloadDir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	cfg := &Config{DataDir: dataDir, DownloadDir: downloadDir}
	escape := filepath.Join(link, "comic.cbz")
	if comicSavePathAllowed(cfg, nil, escape) {
		t.Fatal("comic save through a symlink inside the download folder must be refused")
	}
	if manualImportAllowed(cfg, escape) {
		t.Fatal("manual import through a symlink must be refused")
	}
	if !comicSavePathAllowed(cfg, nil, filepath.Join(downloadDir, "real.cbz")) {
		t.Fatal("a plain subpath of the download folder must stay allowed")
	}
	dataLink := filepath.Join(root, "datalink")
	if err := os.Symlink(dataDir, dataLink); err != nil {
		t.Skip(err)
	}
	if safeTrashRoot(cfg, dataLink) {
		t.Fatal("a trash root that is a symlink to the data folder must be refused")
	}
	if err := validatePathSetting("trash_path", dataLink, cfg); err == nil {
		t.Fatal("a trash_path that resolves over the data folder must be refused")
	}
}

// --- S8: ConfigView masking ---------------------------------------------------

func TestConfigViewMasksSecrets(t *testing.T) {
	state := newTestAppState(t)
	for key, value := range map[string]string{
		"tmdb_api_key": "secret-tmdb",
		"tvdb_api_key": "secret-tvdb",
		"indexers":     `[{"name":"j","url":"http://127.0.0.1:9117","api_key":"secret-idx","enabled":true}]`,
	} {
		if err := saveConfigSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	ConfigView(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil), state)
	body := rec.Body.String()
	for _, secret := range []string{"secret-tmdb", "secret-tvdb", "secret-idx"} {
		if strings.Contains(body, secret) {
			t.Fatalf("ConfigView leaks %q", secret)
		}
	}
	var view struct {
		TmdbConfigured bool `json:"tmdb_configured"`
		TvdbConfigured bool `json:"tvdb_configured"`
		Indexers       []struct {
			APIKeyConfigured bool `json:"api_key_configured"`
		} `json:"indexers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.TmdbConfigured || !view.TvdbConfigured || len(view.Indexers) != 1 || !view.Indexers[0].APIKeyConfigured {
		t.Fatalf("configured flags = %+v", view)
	}
	// Round-trip: saving the indexer editor with an empty key keeps the stored one.
	saved := `{"key":"indexers","value":"[{\"name\":\"j\",\"url\":\"http://127.0.0.1:9117\",\"api_key\":\"\",\"enabled\":true}]"}`
	req := httptest.NewRequest(http.MethodPost, "/api/config/settings", strings.NewReader(saved))
	req.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	SaveSettingHandler(rec2, req, state)
	if rec2.Code != http.StatusOK {
		t.Fatalf("indexer save -> %d: %s", rec2.Code, rec2.Body)
	}
	if got := latestConfig(state).Indexers; len(got) != 1 || got[0].APIKey != "secret-idx" {
		t.Fatalf("empty key on save wiped the indexer key: %+v", got)
	}
}

func TestConfigSettingsEmptySecretKeepsExistingKey(t *testing.T) {
	state := newTestAppState(t)
	for key, value := range map[string]string{
		"tmdb_api_key":  "secret-tmdb",
		"tvdb_api_key":  "secret-tvdb",
		"allowed_hosts": "nas.local",
	} {
		if err := saveConfigSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	post := func(key, value string) {
		t.Helper()
		payload, err := json.Marshal(map[string]string{"key": key, "value": value})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/config/settings", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		SaveSettingHandler(rec, req, state)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s -> %d: %s", key, rec.Code, rec.Body)
		}
	}

	// Empty (or whitespace-only) secret values keep the saved keys.
	post("tmdb_api_key", "")
	post("tvdb_api_key", "   ")
	if got := latestConfig(state).Settings["tmdb_api_key"]; got != "secret-tmdb" {
		t.Fatalf("empty tmdb_api_key wiped the saved key: %q", got)
	}
	if got := latestConfig(state).Settings["tvdb_api_key"]; got != "secret-tvdb" {
		t.Fatalf("whitespace tvdb_api_key wiped the saved key: %q", got)
	}

	// A non-empty secret value still replaces the saved one.
	post("tmdb_api_key", "secret-new")
	if got := latestConfig(state).Settings["tmdb_api_key"]; got != "secret-new" {
		t.Fatalf("non-empty tmdb_api_key not applied: %q", got)
	}

	// Non-secret settings still apply empty values normally.
	post("allowed_hosts", "")
	if got := latestConfig(state).Settings["allowed_hosts"]; got != "" {
		t.Fatalf("empty non-secret allowed_hosts not applied: %q", got)
	}
}

// --- S9: stream proxy ----------------------------------------------------------

func TestTorrentStreamProxiesWithTokenHeader(t *testing.T) {
	var sawToken atomic.Value
	var sawRange atomic.Value
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawToken.Store(r.Header.Get("X-Gx-Token"))
		sawRange.Store(r.Header.Get("Range"))
		if r.URL.Query().Get("token") != "" {
			t.Errorf("daemon token in the query string")
		}
		w.Header().Set("Content-Range", "bytes 2-5/26")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("cdef"))
	}))
	defer daemon.Close()
	state := newTestAppState(t)
	for key, value := range map[string]string{
		"gxtorrent_url":   daemon.URL,
		"gxtorrent_token": "tok123",
	} {
		if err := saveConfigSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	state.setActiveEngine(fakePieceEngine{hash: "abc"})
	req := httptest.NewRequest(http.MethodGet, "/api/torrents/abc/stream?file=0", nil)
	req.SetPathValue("hash", "abc")
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	TorrentStream(rec, req, state)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "cdef" {
		t.Fatalf("proxy -> %d %q, want 206 cdef", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("stream answered a redirect to %q", loc)
	}
	if got, _ := sawToken.Load().(string); got != "tok123" {
		t.Fatalf("daemon token header = %q", got)
	}
	if got, _ := sawRange.Load().(string); got != "bytes=2-5" {
		t.Fatalf("forwarded Range = %q", got)
	}
	if rec.Header().Get("Content-Range") != "bytes 2-5/26" {
		t.Fatalf("Content-Range not passed through: %q", rec.Header().Get("Content-Range"))
	}
}

// --- S10: safe update extraction ----------------------------------------------

type tarEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
}

func buildTarGz(t *testing.T, entries []tarEntry) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		header := &tar.Header{Name: entry.name, Mode: 0o777, Size: int64(len(entry.body)), Typeflag: typeflag, Linkname: entry.linkname}
		if typeflag == tar.TypeDir {
			header.Size = 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "release.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUpdateExtractAcceptsTheReleaseLayout(t *testing.T) {
	archive := buildTarGz(t, []tarEntry{
		{name: "./", typeflag: tar.TypeDir},
		{name: "./gexttod", body: "binary"},
		{name: "./gx-torrent", body: "engine"},
		{name: "./run.sh", body: "launcher"},
		{name: "./VERSION", body: "1.2.1\n"},
		{name: "./ui/index.html", body: "<html>"},
	})
	dest := t.TempDir()
	if err := updateExtract(archive, dest); err != nil {
		t.Fatalf("extract: %v", err)
	}
	for name, want := range map[string]string{
		"gexttod": "binary", "VERSION": "1.2.1\n", filepath.Join("ui", "index.html"): "<html>",
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	info, err := os.Stat(filepath.Join(dest, "gexttod"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("gexttod mode = %o, want 0755 (fixed, not the archive's 0777)", info.Mode().Perm())
	}
	vinfo, err := os.Stat(filepath.Join(dest, "VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	if vinfo.Mode().Perm() != 0o644 {
		t.Errorf("VERSION mode = %o, want 0644", vinfo.Mode().Perm())
	}
}

func TestUpdateExtractRefusesUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
	}{
		{"parent escape", []tarEntry{{name: "../evil", body: "x"}}},
		{"absolute", []tarEntry{{name: "/etc/evil", body: "x"}}},
		{"unexpected file", []tarEntry{{name: "./evil.txt", body: "x"}}},
		{"symlink", []tarEntry{{name: "./gexttod", typeflag: tar.TypeSymlink, linkname: "/bin/sh"}}},
		{"nested escape", []tarEntry{{name: "./ui/../../evil", body: "x"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := buildTarGz(t, tc.entries)
			dest := t.TempDir()
			if err := updateExtract(archive, dest); err == nil {
				t.Fatalf("archive with %s extracted without error", tc.name)
			}
			if _, err := os.Stat(filepath.Join(dest, "evil")); err == nil {
				t.Fatal("an entry escaped the extraction folder")
			}
		})
	}
}

// --- S11: IP filter decompression cap -------------------------------------------

func TestDecodeIPFilterCapsDecompressedSize(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(make([]byte, ipFilterMaxDecompressedBytes+1)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{Body: io.NopCloser(bytes.NewReader(compressed.Bytes()))}
	if _, errMessage := decodeIpfilterBody(resp, "http://example.test/list.gz"); errMessage == "" {
		t.Fatal("a gzip expanding past the cap must be refused")
	}
	// A small valid list still passes.
	var small bytes.Buffer
	gz = gzip.NewWriter(&small)
	_, _ = gz.Write([]byte("1.2.3.4-1.2.3.9\n"))
	_ = gz.Close()
	resp = &http.Response{Body: io.NopCloser(bytes.NewReader(small.Bytes()))}
	data, errMessage := decodeIpfilterBody(resp, "http://example.test/list.gz")
	if errMessage != "" || string(data) != "1.2.3.4-1.2.3.9\n" {
		t.Fatalf("small list: data %q, err %q", data, errMessage)
	}
}
