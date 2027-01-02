package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/torrent"
	"github.com/buzzqw/gextto/internal/settings"
)

func trackerURLs(t *testing.T, d *Daemon, hash string) []string {
	t.Helper()
	d.mu.Lock()
	tor, _ := d.findLocked(hash)
	d.mu.Unlock()
	if tor == nil {
		t.Fatalf("torrent %s not found", hash)
	}
	var out []string
	for _, tr := range tor.Trackers() {
		out = append(out, tr.URL)
	}
	sort.Strings(out)
	return out
}

func TestTrackerAddRemoveEdit(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 100_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.addTrackers(hash, []string{"http://a/announce", "http://b/announce"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "trackers added", func() bool { return len(trackerURLs(t, d, hash)) == 2 })
	if err := d.removeTrackers(hash, []string{"http://a/announce"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tracker removed", func() bool {
		got := trackerURLs(t, d, hash)
		return len(got) == 1 && got[0] == "http://b/announce"
	})
	if err := d.editTracker(hash, "http://b/announce", "http://c/announce"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tracker edited", func() bool {
		got := trackerURLs(t, d, hash)
		return len(got) == 1 && got[0] == "http://c/announce"
	})
}

func TestToggleSequentialAndSuperSeeding(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 50_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	metaOf := func() torrentMeta {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, meta := d.findLocked(hash)
		if meta == nil {
			t.Fatal("meta not found")
		}
		return *meta
	}
	before := metaOf().Sequential
	if err := d.toggleSequential(hash); err != nil {
		t.Fatal(err)
	}
	if metaOf().Sequential == before {
		t.Fatal("sequential did not flip")
	}
	if err := d.setSuperSeeding(hash, true); err != nil {
		t.Fatal(err)
	}
	if !metaOf().SuperSeeding {
		t.Fatal("super-seeding not set")
	}
}

func TestQbitSyncTorrentPeersShape(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v2/sync/torrentPeers?hash=deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var payload struct {
		Peers map[string]any `json:"peers"`
		Rid   int            `json:"rid"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Peers == nil {
		t.Fatal("peers must be an (empty) object, not null")
	}
}

func TestQbitExportTorrentAndFilePrio(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeMultiTorrent(t, src, "Season", []int{30_000, 20_000})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	// export returns the .torrent bytes (a bencoded dictionary).
	resp, err := http.Get(srv.URL + "/api/v2/torrents/export?hash=" + hash)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(body) == 0 || body[0] != 'd' {
		t.Fatalf("export is not a bencoded torrent: %q", body)
	}

	// filePrio skips file 0 and keeps file 1 wanted: the daemon records [0, 4].
	form := url.Values{"hash": {hash}, "id": {"0"}, "priority": {"0"}}
	if _, err := http.PostForm(srv.URL+"/api/v2/torrents/filePrio", form); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file priority applied", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, meta := d.findLocked(hash)
		return meta != nil && len(meta.FilePriorities) == 2 && meta.FilePriorities[0] == 0 && meta.FilePriorities[1] == 4
	})
}

func TestQbitForceStartAndTorrentLimit(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 30_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	post := func(path string, form url.Values) {
		t.Helper()
		resp, err := http.PostForm(srv.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
	}
	post("/api/v2/torrents/setForceStart", url.Values{"hashes": {hash}, "value": {"true"}})
	post("/api/v2/torrents/setDownloadLimit", url.Values{"hashes": {hash}, "limit": {strconv.Itoa(2 << 20)}})

	waitFor(t, "pin and limit applied", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, meta := d.findLocked(hash)
		return meta != nil && meta.Pinned &&
			meta.DownloadLimitKib != nil && *meta.DownloadLimitKib == (2<<20)/1024
	})
}

func TestQbitSetPreferences(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	body := `{"dl_limit":2097152,"up_limit":1048576,"alt_dl_limit":524288,"alt_up_limit":500,"queueing_enabled":false,"disk_cache":512,"max_active_downloads":7}`
	resp, err := http.PostForm(srv.URL+"/api/v2/app/setPreferences", url.Values{"json": {body}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	d.mu.Lock()
	dl, up := d.state.Config.SpeedLimitDownload, d.state.Config.SpeedLimitUpload
	active := d.state.Config.ActiveDownloads
	d.mu.Unlock()
	if dl != 2048 || up != 1024 {
		t.Fatalf("global limits = %d/%d KiB, want 2048/1024", dl, up)
	}
	if active != 7 {
		t.Fatalf("max_active_downloads = %d, want 7", active)
	}

	// The preferences carry bytes/s, as in qBittorrent, in both directions; a
	// limit under 1 KiB/s does not become "unlimited".
	resp1, err := http.Get(srv.URL + "/api/v2/app/preferences")
	if err != nil {
		t.Fatal(err)
	}
	var prefs map[string]any
	err = json.NewDecoder(resp1.Body).Decode(&prefs)
	resp1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{
		"dl_limit": 2097152, "up_limit": 1048576, "alt_dl_limit": 524288, "alt_up_limit": 1024,
	} {
		if prefs[key] != want {
			t.Errorf("%s = %v, want %v bytes/s", key, prefs[key], want)
		}
	}

	// -1 means "no limit": the daemon stores 0 (unlimited).
	resp2, err := http.PostForm(srv.URL+"/api/v2/app/setPreferences", url.Values{"json": {`{"dl_limit":-1}`}})
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	d.mu.Lock()
	small := d.state.Config.SpeedLimitDownload
	d.mu.Unlock()
	if small != 0 {
		t.Fatalf("unlimited global limit = %d KiB, want 0", small)
	}
}

func TestQbitTorrentsInfoFilterAndAddTrackers(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 100_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	// /torrents/info reads the published snapshot: wait for the torrent to be in
	// it before asking, otherwise the response can still be empty.
	waitListed(t, d, hash)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	// /torrents/info?hashes=<hash> returns only that torrent.
	resp, err := http.Get(srv.URL + "/api/v2/torrents/info?hashes=" + hash)
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 1 {
		t.Fatalf("info filter returned %d items, want 1", len(list))
	}
	if got, _ := list[0]["hash"].(string); !strings.EqualFold(got, hash) {
		t.Fatalf("info filter returned %q, want %q", got, hash)
	}

	// addTrackers addresses the torrent with the singular "hash" field.
	r2, err := http.PostForm(srv.URL+"/api/v2/torrents/addTrackers", url.Values{"hash": {hash}, "urls": {"http://x/announce"}})
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	waitFor(t, "tracker added via the singular hash", func() bool {
		return len(trackerURLs(t, d, hash)) == 1
	})
}

func TestQbitSetShareLimits(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 10_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	resp, err := http.PostForm(srv.URL+"/api/v2/torrents/setShareLimits",
		url.Values{
			"hash":                     {hash},
			"ratioLimit":               {"1.5"},
			"seedingTimeLimit":         {"30"},
			"inactiveSeedingTimeLimit": {"15"},
		})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var view qbitTorrent
	if err := d.withTorrent(hash, func(t *torrent.Torrent, meta *torrentMeta) error {
		minutes, inactive := meta.SeedMinutes, meta.InactiveMinutes
		view = qbitView(torrentInfo{
			SeedRatio: meta.SeedRatio, SeedDays: meta.SeedDays,
			seedMinutes: minutes, inactiveMinutes: inactive,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if view.RatioLimit != 1.5 || view.SeedingTimeLimit != 30 || view.InactiveTimeLimit != 15 {
		t.Fatalf("share limits = %v/%d/%d, want 1.5/30/15",
			view.RatioLimit, view.SeedingTimeLimit, view.InactiveTimeLimit)
	}

	// -1 means infinite/disabled; -2 restores the global setting.
	resp2, err := http.PostForm(srv.URL+"/api/v2/torrents/setShareLimits",
		url.Values{
			"hash":                     {hash},
			"ratioLimit":               {"-1"},
			"seedingTimeLimit":         {"-1"},
			"inactiveSeedingTimeLimit": {"-2"},
		})
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	var view2 qbitTorrent
	if err := d.withTorrent(hash, func(t *torrent.Torrent, meta *torrentMeta) error {
		view2 = qbitView(torrentInfo{
			SeedRatio: meta.SeedRatio, SeedDays: meta.SeedDays,
			seedMinutes: meta.SeedMinutes, inactiveMinutes: meta.InactiveMinutes,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if view2.RatioLimit != -1 || view2.SeedingTimeLimit != -1 || view2.InactiveTimeLimit != -2 {
		t.Fatalf("infinite share limits = %v/%d/%d, want -1/-1/-2",
			view2.RatioLimit, view2.SeedingTimeLimit, view2.InactiveTimeLimit)
	}
}

func TestQbitCrossOriginPostRejected(t *testing.T) {
	d := standaloneTestDaemon(t, "", true)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/app/setPreferences", strings.NewReader("json=%7B%7D"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST status = %d, want 403", resp.StatusCode)
	}

	// A same-origin/none POST (a client) is allowed.
	r2, err := http.PostForm(srv.URL+"/api/v2/app/setPreferences", url.Values{"json": {"{}"}})
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("same-origin POST status = %d, want 200", r2.StatusCode)
	}
}

// TestQbitContentPathAndRID locks M-09/M-10: torrents/info carries content_path
// (the path Sonarr and Radarr read) and sync/maindata advances rid every call.
func TestQbitContentPathAndRID(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 10_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v2/torrents/info?hashes=" + hash)
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 1 {
		t.Fatalf("info returned %d items, want 1", len(list))
	}
	want := filepath.Join(src, "movie.bin")
	if got, _ := list[0]["content_path"].(string); got != want {
		t.Fatalf("content_path = %q, want %q", got, want)
	}

	rid := func() float64 {
		r, err := http.Get(srv.URL + "/api/v2/sync/maindata")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out struct {
			RID float64 `json:"rid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.RID
	}
	first, second := rid(), rid()
	if second <= first {
		t.Fatalf("rid did not advance: %v then %v", first, second)
	}
}

// TestQbitAddNumericBooleans locks M-13: paused=1 (not just true) pauses the
// added torrent, like qBittorrent clients that send numeric flags.
func TestQbitAddNumericBooleans(t *testing.T) {
	d := newTestDaemon(t)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	const hash = "0123456789abcdef0123456789abcdef01234567"
	resp, err := http.PostForm(srv.URL+"/api/v2/torrents/add", url.Values{
		"urls":   {"magnet:?xt=urn:btih:" + hash},
		"paused": {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add status = %d", resp.StatusCode)
	}
	waitFor(t, "magnet added paused", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, meta := d.findLocked(hash)
		return meta != nil && meta.UserPaused
	})
}

// TestQbitAddStoppedFlag covers the qBittorrent 5.x name of the "add without
// starting" flag: 4.x clients send paused, 5.x send stopped.
func TestQbitAddStoppedFlag(t *testing.T) {
	d := newTestDaemon(t)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	const hash = "1123456789abcdef0123456789abcdef01234567"
	resp, err := http.PostForm(srv.URL+"/api/v2/torrents/add", url.Values{
		"urls":    {"magnet:?xt=urn:btih:" + hash},
		"stopped": {"true"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add status = %d", resp.StatusCode)
	}
	waitFor(t, "magnet added stopped", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, meta := d.findLocked(hash)
		return meta != nil && meta.UserPaused
	})
}

// TestQbitLimitLANPeers covers qBittorrent's limit_lan_peers: off by default
// (LAN peers at full speed), set through setPreferences, read back from
// preferences and switched on the running session at once.
func TestQbitLimitLANPeers(t *testing.T) {
	store, err := settings.Load(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	d := newTestDaemonFull(t, NetworkOptions{PortBegin: 42000, PortEnd: 42100, Encryption: 1, PEX: true}, store)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	readPref := func() bool {
		var prefs map[string]any
		getJSONInto(t, srv.URL+"/api/v2/app/preferences", &prefs)
		on, ok := prefs["limit_lan_peers"].(bool)
		if !ok {
			t.Fatalf("preferences lack a boolean limit_lan_peers: %v", prefs["limit_lan_peers"])
		}
		return on
	}
	sessionOn := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.session.LimitLocalPeers()
	}
	if readPref() || sessionOn() {
		t.Fatal("LAN peers must be outside the limits by default")
	}
	set := func(on bool) {
		resp, err := http.PostForm(srv.URL+"/api/v2/app/setPreferences", url.Values{"json": {fmt.Sprintf(`{"limit_lan_peers":%t}`, on)}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	set(true)
	if !readPref() || !sessionOn() {
		t.Fatal("limit_lan_peers=true must be saved and applied to the session")
	}
	set(false)
	if readPref() || sessionOn() {
		t.Fatal("limit_lan_peers=false must be saved and applied to the session")
	}
}

// TestQbitAddRejectsAnOversizedBody: the add endpoint bounds its body like the
// other uploads instead of spooling any size to disk.
func TestQbitAddRejectsAnOversizedBody(t *testing.T) {
	saved := qbitAddMaxBody
	qbitAddMaxBody = 64 << 10
	t.Cleanup(func() { qbitAddMaxBody = saved })
	d := newTestDaemon(t)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("torrents", "big.torrent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("a"), int(qbitAddMaxBody)+1)); err != nil {
		t.Fatal(err)
	}
	form.Close()
	resp, err := http.Post(srv.URL+"/api/v2/torrents/add", form.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized add status = %d, want 413", resp.StatusCode)
	}
}

// A qBittorrent-compatible client writes and then reads back in the same
// breath: Sonarr sets the share limits and immediately asks for the list. The
// published snapshot used to carry the change only after the next queue tick,
// so the answer was the previous state.
func TestQbitWriteIsVisibleToTheNextRead(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	hash, _, err := d.add(addRequest{TorrentData: makeTorrent(t, src, "movie.bin", 10_000), Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	published := func() (torrentInfo, bool) {
		for _, view := range d.snapshotViews() {
			if strings.EqualFold(view.Hash, hash) {
				return view, true
			}
		}
		return torrentInfo{}, false
	}
	if _, ok := published(); !ok {
		t.Fatalf("torrent %s missing from the list read right after the add", hash)
	}
	for i := range int64(50) {
		limit := 10 + i
		if err := d.setQbitShareLimits(hash, nil, &limit, nil, false); err != nil {
			t.Fatal(err)
		}
		view, ok := published()
		if !ok {
			t.Fatalf("torrent %s missing from the published list", hash)
		}
		if got := qbitSeedingTimeLimitOut(view.SeedDays, view.seedMinutes); got != limit {
			t.Fatalf("read back %d minutes right after writing %d", got, limit)
		}
	}
	if err := d.remove(hash, false); err != nil {
		t.Fatal(err)
	}
	if view, ok := published(); ok {
		t.Fatalf("torrent %s still in the list read right after the removal: %+v", hash, view)
	}
}
