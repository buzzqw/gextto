package gextto

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/messages"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// fakeGxDaemon is a scripted gx-torrent API.
type fakeGxDaemon struct {
	mu       sync.Mutex
	items    []gxTorrentItem
	down     bool
	requests []string
	configs  []string
	tokens   []string
}

func (f *fakeGxDaemon) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokens = append(f.tokens, r.Header.Get("X-Gx-Token"))
		if f.down {
			http.Error(w, `{"error":"down"}`, http.StatusServiceUnavailable)
			return
		}
		_ = r.ParseForm()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.Form.Encode())
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/api/v1/torrents":
			_ = json.NewEncoder(w).Encode(f.items)
		case r.URL.Path == "/api/v1/config":
			body, _ := io.ReadAll(r.Body)
			f.configs = append(f.configs, string(body))
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.URL.Path == "/api/v1/add":
			_ = json.NewEncoder(w).Encode(map[string]any{"hash": "abc", "existing": r.Form.Get("magnet") == "magnet:?dup"})
		case strings.HasSuffix(r.URL.Path, "/torrent-file"):
			http.Error(w, `{"error":"no"}`, http.StatusNotFound)
		case strings.HasPrefix(r.URL.Path, "/api/v1/torrents/missing"):
			http.Error(w, `{"error":"torrent not found"}`, http.StatusNotFound)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		}
	})
}

func (f *fakeGxDaemon) set(items ...gxTorrentItem) {
	f.mu.Lock()
	f.items = items
	f.mu.Unlock()
}

func (f *fakeGxDaemon) seen(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, request := range f.requests {
		if strings.HasPrefix(request, prefix) {
			return true
		}
	}
	return false
}

// listNow forces a fresh sync against the fake daemon: the configured poll
// interval 0 is floored by effectivePollInterval, so tests reset the
// throttle clock instead of sleeping.
func (e *gxTorrentEngine) listNow() []models.TorrentView {
	e.mu.Lock()
	e.lastAttempt = time.Time{}
	e.mu.Unlock()
	return e.List()
}

func newTestGxEngine(t *testing.T, token string) (*gxTorrentEngine, *fakeGxDaemon) {
	t.Helper()
	fake := &fakeGxDaemon{}
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	cfg := &Config{
		DataDir:  t.TempDir(),
		StateDir: t.TempDir(),
		Settings: map[string]string{
			"gxtorrent_url":              server.URL,
			"gxtorrent_token":            token,
			"gxtorrent_poll_interval_ms": "0",
		},
	}
	engine, err := newGxTorrentEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return engine, fake
}

// TestGxSetGlobalSpeedLimitsAlwaysReasserts pins that the speed policy is not
// cached: identical limits are pushed again, so a value changed behind Gextto's
// back (the daemon's own optimizer, a manual edit, a session restart) is
// corrected at the next tick instead of staying wrong.
func TestGxSetGlobalSpeedLimitsAlwaysReasserts(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	configs := func() []string {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return append([]string(nil), fake.configs...)
	}

	if _, err := engine.SetGlobalSpeedLimits(3000, 200); err != nil {
		t.Fatal(err)
	}
	afterFirst := configs()
	if len(afterFirst) == 0 {
		t.Fatal("the first SetGlobalSpeedLimits did not push any config")
	}
	if last := afterFirst[len(afterFirst)-1]; !strings.Contains(last, `"speed_limit_download":3000`) {
		t.Fatalf("pushed config does not carry the limit: %s", last)
	}

	if _, err := engine.SetGlobalSpeedLimits(3000, 200); err != nil {
		t.Fatal(err)
	}
	if afterSecond := configs(); len(afterSecond) <= len(afterFirst) {
		t.Fatalf("the second identical SetGlobalSpeedLimits was skipped (configs %d -> %d)", len(afterFirst), len(afterSecond))
	}
}

func TestGxEngineMapsStatesAndEmitsEvents(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "AA", Name: "Show", State: "downloading_metadata", SavePath: "/dl", SeedRatio: -1, SeedDays: -1})
	views := engine.listNow()
	if len(views) != 1 || views[0].Hash != "aa" || views[0].State != "downloading_metadata" || views[0].HasMetadata {
		t.Fatalf("unexpected view %+v", views)
	}

	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading", SavePath: "/dl", ContentPath: "/dl/Show", Progress: 40,
		TotalSize: 100, TotalDone: 40, HasMetadata: true, AutoManaged: true})
	engine.listNow()
	if events := engine.PollEvents(); len(events) != 1 || events[0].Kind != "metadata_received" {
		t.Fatalf("metadata events = %+v", events)
	}

	// Every piece can be present while the completion check is still running.
	// Without CompletedAt this must not start post-processing.
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "checking_files", SavePath: "/dl", ContentPath: "/dl/Show", Progress: 100,
		TotalSize: 100, TotalDone: 100, HasMetadata: true, AutoManaged: true})
	engine.listNow()
	if events := engine.PollEvents(); len(events) != 0 {
		t.Fatalf("unverified completion emitted events: %+v", events)
	}

	completedAt := time.Now().Unix()
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/dl", ContentPath: "/dl/Show", Progress: 100,
		TotalSize: 100, TotalDone: 100, HasMetadata: true, AutoManaged: true, CompletedAt: completedAt})
	engine.listNow()
	events := engine.PollEvents()
	kinds := map[string]bool{}
	var finished *models.TorrentEvent
	for index := range events {
		kinds[events[index].Kind] = true
		if events[index].Kind == "torrent_finished" {
			finished = &events[index]
		}
	}
	if !kinds["torrent_checked"] || finished == nil {
		t.Fatalf("completion events = %+v, want torrent_checked + torrent_finished", events)
	}
	if event := *finished; event.SavePath != "/dl" || event.ContentPath != "/dl/Show" || event.Hash != "aa" {
		t.Fatalf("event without save path/content path/hash: %+v", event)
	}
	view := engine.listNow()[0]
	if !view.IsSeeding || view.Progress != 100 || view.Diagnosis != "seeding" || view.ContentPath != "/dl/Show" {
		t.Fatalf("unexpected seeding view %+v", view)
	}
}

func TestGxEngineMapsPinned(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/dl",
		SeedRatio: -1, SeedDays: -1, AutoManaged: false, Pinned: true})
	views := engine.listNow()
	if len(views) != 1 || !views[0].Pinned || views[0].AutoManaged {
		t.Fatalf("pinned flag not mapped: %+v", views)
	}
}

func TestGxEngineKeepsStaleCacheDuringOutage(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading"})
	if len(engine.listNow()) != 1 || !engine.SessionHealthy() {
		t.Fatal("expected a healthy snapshot")
	}
	fake.mu.Lock()
	fake.down = true
	fake.mu.Unlock()
	if len(engine.listNow()) != 1 {
		t.Fatal("an outage must keep the stale snapshot")
	}
	if engine.SessionHealthy() {
		t.Fatal("an outage must mark the session unhealthy")
	}
}

func TestGxEngineStalledFlowUsesParkAndProbe(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading", Progress: 10, TotalSize: 100})
	engine.listNow()
	if ok, err := engine.MarkStalled("AA"); err != nil || !ok {
		t.Fatalf("park: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/park") {
		t.Fatal("MarkStalled must park the torrent in the daemon")
	}
	if ok, err := engine.Restart("aa"); err != nil || !ok {
		t.Fatalf("restart: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/restart") {
		t.Fatal("Restart must start a probe")
	}
	engine.ClearStalled("aa")
	if !fake.seen("POST /api/v1/torrents/aa/unpark") {
		t.Fatal("ClearStalled must unpark")
	}
	engine.ClearStalled("missing") // a removed torrent is not an error
}

func TestGxEngineAdjustQueuePushesPolicyOnce(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	cfg := &Config{}
	cfg.Transfer.ActiveDownloads = 4
	cfg.Transfer.ActiveSeeds = 2
	cfg.Transfer.ActiveLimit = 8
	cfg.Transfer.DontCountSlowTorrents = true
	engine.AdjustQueue(cfg, 0)
	engine.AdjustQueue(cfg, 0)
	fake.mu.Lock()
	pushed := append([]string(nil), fake.configs...)
	fake.mu.Unlock()
	if len(pushed) != 1 {
		t.Fatalf("the policy must be pushed once, got %v", pushed)
	}
	var policy map[string]any
	if err := json.Unmarshal([]byte(pushed[0]), &policy); err != nil {
		t.Fatal(err)
	}
	if policy["active_downloads"] != float64(4) || policy["active_limit"] != float64(8) || policy["dont_count_slow"] != true {
		t.Fatalf("unexpected policy %v", policy)
	}
	cfg.Transfer.ActiveDownloads = 5
	engine.AdjustQueue(cfg, 0)
	if ok, err := engine.SetGlobalSpeedLimits(300, 50); err != nil || !ok {
		t.Fatalf("speed limits: %v %v", ok, err)
	}
	fake.mu.Lock()
	count := len(fake.configs)
	last := fake.configs[len(fake.configs)-1]
	fake.mu.Unlock()
	if count != 3 || !strings.Contains(last, `"speed_limit_download":300`) {
		t.Fatalf("changes must be pushed: %d %s", count, last)
	}
}

// TestGxRemoveDropsOnlyTheStateTorrentCopy pins the cleanup: when a torrent
// leaves the engine its state copy is deleted, while the operator's configured
// copy directory keeps the file.
func TestGxRemoveDropsOnlyTheStateTorrentCopy(t *testing.T) {
	engine, _ := newTestGxEngine(t, "")
	state := filepath.Join(engine.settings.stateDir, testStateInfohash+".torrent")
	if err := os.MkdirAll(engine.settings.stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	copyDir := t.TempDir()
	kept := filepath.Join(copyDir, "Show.torrent")
	if err := os.WriteFile(kept, []byte("torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine.cfg.Settings["torrent_copy_dir"] = copyDir

	if ok, err := engine.Remove(testStateInfohash, false); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("the state copy must be removed, stat = %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("the operator copy must be kept: %v", err)
	}
}

func TestGxEngineOperations(t *testing.T) {
	engine, fake := newTestGxEngine(t, "s3cret")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/dl", Progress: 100, TotalSize: 10, TotalDone: 10, HasMetadata: true})
	engine.listNow()

	if ok, err := engine.Remove("aa", true); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if !fake.seen("DELETE /api/v1/torrents/aa?delete_files=1") {
		t.Fatal("deleteFiles must reach the daemon")
	}
	if ok, _ := engine.AddWithOptions("magnet:?dup", &Config{DownloadDir: "/dl"}, nil, AddOptions{}); ok {
		t.Fatal("an existing torrent must not report a new start")
	}
	if ok, err := engine.AddWithOptions("magnet:?new", &Config{DownloadDir: "/dl"}, nil, AddOptions{QueueTop: true}); err != nil || !ok {
		t.Fatalf("add: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/add?destination=%2Fdl&magnet=magnet%3A%3Fnew&top=1") {
		t.Fatalf("add options not sent: %v", fake.requests)
	}
	if ok, err := engine.SetLimits("aa", int64Ptr(1000), int64Ptr(-1), floatPtr(2.0), int64Ptr(-1)); err != nil || !ok {
		t.Fatalf("per-torrent speed limits: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/seed-limits?download_limit=1&") {
		t.Fatalf("download limit not converted to KiB: %v", fake.requests)
	}
	if ok, err := engine.SetLimits("aa", int64Ptr(-1), int64Ptr(-1), floatPtr(2.0), int64Ptr(7)); err != nil || !ok {
		t.Fatalf("seed limits: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/seed-limits?download_limit=-1&seed_days=7&seed_ratio=2&upload_limit=-1") {
		t.Fatalf("seed limits not sent: %v", fake.requests)
	}
	if ok, err := engine.SetFilePriorities("aa", []int32{4, 0, 7}); err != nil || !ok {
		t.Fatalf("file priorities: %v %v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/file-priorities?priorities=4%2C0%2C7") {
		t.Fatal("file priorities not sent")
	}
	fake.mu.Lock()
	for _, token := range fake.tokens {
		if token != "s3cret" {
			fake.mu.Unlock()
			t.Fatalf("request without the token: %q", token)
		}
	}
	fake.mu.Unlock()
}

// TestGxEngineSetLimitsSendsOnlyTheNamedFields keeps the daemon's partial
// update: a nil argument must not travel as "global" (-1) or as "unlimited" (0).
func TestGxEngineSetLimitsSendsOnlyTheNamedFields(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/dl", Progress: 100})
	_ = engine.listNow()

	if ok, err := engine.SetLimits("aa", nil, nil, nil, int64Ptr(0)); err != nil || !ok {
		t.Fatalf("seed days only: ok=%v err=%v", ok, err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/seed-limits?seed_days=0") {
		t.Fatalf("only the seed days must travel: %v", fake.requests)
	}
	if view, ok := engine.cachedState("aa"); !ok || view.SeedDays != 0 {
		t.Fatalf("the cache must show the new value at once: %+v", view)
	}

	if _, err := engine.SetLimits("aa", nil, nil, floatPtr(2.5), nil); err != nil {
		t.Fatal(err)
	}
	if !fake.seen("POST /api/v1/torrents/aa/seed-limits?seed_ratio=2.5") {
		t.Fatalf("only the ratio must travel: %v", fake.requests)
	}
	if view, ok := engine.cachedState("aa"); !ok || view.SeedRatio != 2.5 || view.SeedDays != 0 {
		t.Fatalf("the ratio update must not touch the days: %+v", view)
	}
}

func TestGxEngineMoveEmitsStorageMoved(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/dl", ContentPath: "/dl/Show", Progress: 100, TotalSize: 10, TotalDone: 10, HasMetadata: true})
	engine.listNow()
	if ok, err := engine.MoveStorage("aa", "/library"); err != nil || !ok {
		t.Fatalf("move: %v %v", ok, err)
	}
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "moving", SavePath: "/dl", ContentPath: "/dl/Show", Progress: 100, TotalSize: 10, TotalDone: 10, HasMetadata: true})
	engine.listNow()
	if events := engine.PollEvents(); len(events) != 0 {
		t.Fatalf("no event while moving: %+v", events)
	}
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "seeding", SavePath: "/library", ContentPath: "/library/Show", Progress: 100, TotalSize: 10, TotalDone: 10, HasMetadata: true})
	engine.listNow()
	events := engine.PollEvents()
	if len(events) != 1 || events[0].Kind != "storage_moved" || events[0].SavePath != "/library" || events[0].ContentPath != "/library/Show" {
		t.Fatalf("expected storage_moved, got %+v", events)
	}
	if ok, _ := engine.MoveStorage("aa", "/library"); ok {
		t.Fatal("a move to the current path is a no-op")
	}
}

// A move onto the RAM disk that is still running must already reserve its
// space: the torrent's save path reaches the RAM disk only when the copy
// ends, so counting only the torrents already there admitted a second
// download on top of it and the copy died with "no space left on device".
func TestGxEngineRamdiskUncommittedCountsIncomingMove(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	ramdisk := t.TempDir()
	downloads := t.TempDir()
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "downloading", SavePath: downloads, ContentPath: filepath.Join(downloads, "Show"), Progress: 0, TotalSize: 1 << 30, TotalDone: 0, HasMetadata: true})
	engine.listNow()
	if ok, err := engine.MoveStorage("aa", ramdisk); err != nil || !ok {
		t.Fatalf("move: %v %v", ok, err)
	}
	if got := engine.RamdiskUncommittedBytes(ramdisk, "bb"); got != 1<<30 {
		t.Fatalf("uncommitted for another candidate = %d, want the incoming payload reserved", got)
	}
	if got := engine.RamdiskUncommittedBytes(ramdisk, "aa"); got != 0 {
		t.Fatalf("uncommitted for the moving torrent itself = %d, want 0 (excluded)", got)
	}
}

func TestTorrentBackendNameAcceptsGxTorrent(t *testing.T) {
	cfg := &Config{Settings: map[string]string{"torrent_backend": "gx-torrent"}}
	if got := TorrentBackendName(cfg); got != BackendGxTorrent {
		t.Fatalf("gx-torrent must be selectable, got %q", got)
	}
}

func TestUIEngineLabelsMatchBackend(t *testing.T) {
	// The label must follow the engine: a gx-torrent install used to be shown
	// as "libtorrent integrato" in the dashboard and in the "Non attivo con il
	// motore «…»" notes.
	cases := map[string]string{
		BackendGxTorrent:   "gx-torrent",
		BackendQbittorrent: "qBittorrent-nox",
	}
	for backend, want := range cases {
		if got := uiBackendLabel(backend); got != want {
			t.Fatalf("uiBackendLabel(%q) = %q, want %q", backend, got, want)
		}
	}
}

// TestGxEngineVersionIsNamed pins the header identity: the gx-torrent daemon
// reports its gx-core version, named "gx-core", from /api/v1/health.
func TestGxEngineVersionIsNamed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": "1.1.193"})
	}))
	defer server.Close()
	engine := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	label, version := engine.EngineVersion()
	if label != "gx-core" || version != "1.1.193" {
		t.Fatalf("EngineVersion() = %q, %q; want gx-core 1.1.193", label, version)
	}
}

// TestGxTorrentItemCarriesEngineStats pins the mapping of the transfer/piece
// statistics the detail general tab shows.
func TestGxTorrentItemCarriesEngineStats(t *testing.T) {
	engine := &gxTorrentEngine{}
	view := engine.toView(gxTorrentItem{
		Hash: "AB", Name: "x", State: "downloading", Progress: 50,
		ETASeconds: 120, Private: true, FileCount: 4,
		PiecesTotal: 200, PiecesHave: 100, PiecesAvailable: 150, PiecesChecked: 120, PieceLength: 1 << 20,
		Wasted: 3 << 20, Allocated: 200 << 20, AddedAt: 1700000000,
	}, time.Now())
	if view.EtaSeconds != 120 || !view.Private || view.FileCount != 4 ||
		view.PiecesTotal != 200 || view.PiecesHave != 100 || view.PiecesAvailable != 150 || view.PiecesChecked != 120 ||
		view.PieceLength != 1<<20 || view.Wasted != 3<<20 || view.Allocated != 200<<20 ||
		view.AddedAt != 1700000000 || view.CompletedAt != 0 {
		t.Fatalf("toView dropped engine stats: %+v", view)
	}
}

func TestGxNetworkArgs(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Transfer.PortMin = 6881
	cfg.Transfer.PortMax = 6891
	cfg.Transfer.ListenInterfaces = "wg0:51413"
	cfg.Transfer.OutgoingInterface = "wg0"
	cfg.Transfer.Encryption = 2
	cfg.Transfer.Dht = true
	cfg.Transfer.Pex = false
	cfg.Transfer.Utp = true
	cfg.Transfer.Holepunch = true
	cfg.Transfer.Lsd = false
	cfg.Transfer.Upnp = false
	cfg.Transfer.Natpmp = true
	cfg.Transfer.ApplyIpFilter = true
	cfg.Transfer.SeedingOutgoingConnections = true
	got := strings.Join(gxNetworkArgs(cfg), " ")
	want := "-peer-ports 51413 -listen-interface wg0 -outgoing-interface wg0 -encryption 2 -no-pex -client-filter=false -tracker-list=false -peer-country=false -no-lsd -no-upnp -ipfilter-trackers=true"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	// Seeds kept to incoming connections are forwarded to the daemon.
	cfg.Transfer.SeedingOutgoingConnections = false
	if got := strings.Join(gxNetworkArgs(cfg), " "); !strings.Contains(got, "-no-seeding-outgoing-connections") {
		t.Fatalf("seeding outgoing off not forwarded: %q", got)
	}
	cfg.Transfer.SeedingOutgoingConnections = true
	// Disabling holepunching is forwarded to the daemon.
	cfg.Transfer.Holepunch = false
	if got := strings.Join(gxNetworkArgs(cfg), " "); !strings.Contains(got, "-no-holepunch") {
		t.Fatalf("holepunch off not forwarded: %q", got)
	}
	// LAN peers stay outside the limits unless asked (no flag above).
	cfg.Transfer.LimitLanPeers = true
	if got := strings.Join(gxNetworkArgs(cfg), " "); !strings.Contains(got, "-limit-lan-peers") {
		t.Fatalf("limits for LAN peers not forwarded: %q", got)
	}
	// The peer policies reach the daemon only when set.
	cfg.Transfer.UploadTradingShare = 75
	cfg.Transfer.ClientFilter = true
	cfg.Transfer.ClientFilterList = "-XL\nThunder"
	cfg.Transfer.TrackerList = true
	cfg.Transfer.TrackerListURL = "https://lists.example/trackers.txt"
	cfg.Transfer.PeerCountry = true
	cfg.Transfer.GeoIPFile = "/data/geo.csv"
	got = strings.Join(gxNetworkArgs(cfg), " ")
	for _, part := range []string{"-upload-trading-share 75", "-client-filter=true -client-filter-list -XL,Thunder", "-tracker-list=true -tracker-list-url https://lists.example/trackers.txt", "-peer-country=true -geoip-file /data/geo.csv"} {
		if !strings.Contains(got, part) {
			t.Fatalf("%q not forwarded: %q", part, got)
		}
	}
	// The manual bans travel as one comma-separated list.
	cfg.Transfer.BannedIPs = "203.0.113.7\n192.0.2.10-192.0.2.20, 2001:db8::/32"
	if got := strings.Join(gxNetworkArgs(cfg), " "); !strings.Contains(got, "-banned-ips 203.0.113.7,192.0.2.10-192.0.2.20,2001:db8::/32") {
		t.Fatalf("manual bans not forwarded: %q", got)
	}
	cfg.Transfer.ListenInterfaces = "0.0.0.0:6881-6891"
	if host, ports := gxListenInterface(cfg.Transfer.ListenInterfaces); host != "" || ports != "6881-6891" {
		t.Fatalf("all interfaces: %q %q", host, ports)
	}
}

func TestGxManagedListen(t *testing.T) {
	// Default: the daemon listens on the loopback of gxtorrent_url.
	got, err := gxManagedListen(gxTorrentSettings{BaseURL: "http://127.0.0.1:8890"})
	if err != nil || got != "127.0.0.1:8890" {
		t.Fatalf("loopback listen = %q, %v", got, err)
	}
	// gxtorrent_listen overrides it, to expose the read-only page on the LAN.
	got, err = gxManagedListen(gxTorrentSettings{BaseURL: "http://127.0.0.1:8890", Listen: "0.0.0.0:8890"})
	if err != nil || got != "0.0.0.0:8890" {
		t.Fatalf("listen override = %q, %v", got, err)
	}
	if _, err := gxManagedListen(gxTorrentSettings{Listen: "senza-porta"}); err == nil {
		t.Fatal("a listen value without a port must be refused")
	}
	// A non-loopback URL is only allowed with an explicit listen address.
	if _, err := gxManagedListen(gxTorrentSettings{BaseURL: "http://192.168.1.10:8890"}); err == nil {
		t.Fatal("a non-loopback URL without gxtorrent_listen must be refused")
	}
	// The listen port is aligned with gxtorrent_url: Gextto reaches the daemon
	// there, so a mismatched port would make the managed daemon unreachable.
	got, err = gxManagedListen(gxTorrentSettings{BaseURL: "http://127.0.0.1:8890", Listen: "0.0.0.0:9000"})
	if err != nil || got != "0.0.0.0:8890" {
		t.Fatalf("listen port must follow the URL port, got %q, %v", got, err)
	}
	if listenIsLoopback("0.0.0.0:8890") || listenIsLoopback("192.168.1.10:8890") || listenIsLoopback(":8890") {
		t.Fatal("non-loopback addresses detected as loopback")
	}
	if !listenIsLoopback("127.0.0.1:8890") || !listenIsLoopback("localhost:8890") || !listenIsLoopback("[::1]:8890") {
		t.Fatal("loopback addresses not detected")
	}
}

func TestV2DetailCapsPerEngine(t *testing.T) {
	gx := v2DetailCapsFor(BackendGxTorrent)
	if !gx.SuperSeeding || !gx.WebSeeds || !gx.RateLimits || !gx.Connections || !gx.FileLevels || !gx.Pieces {
		t.Fatalf("gx-torrent capabilities: %+v", gx)
	}
	qb := v2DetailCapsFor(BackendQbittorrent)
	if !qb.SuperSeeding || qb.WebSeeds || !qb.RateLimits || qb.Connections || !qb.FileLevels {
		t.Fatalf("qBittorrent capabilities: %+v", qb)
	}
	if v2SwarmLabel(-1, -1) != "n/d" || v2SwarmLabel(3, 7) != "3 / 7" {
		t.Fatal("swarm label")
	}
}

func TestGxCrashBudgetFallsBackAfterTheWindowBudgetIsSpent(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	budget := gxCrashBudget{window: 10 * time.Minute, max: 3}
	if budget.register(base) {
		t.Fatal("first failure must not trigger the fallback")
	}
	if budget.register(base.Add(time.Minute)) {
		t.Fatal("second failure must not trigger the fallback")
	}
	if !budget.register(base.Add(2 * time.Minute)) {
		t.Fatal("third failure inside the window must fall back to libtorrent")
	}
	if budget.len() != 3 {
		t.Fatalf("budget = %d, want 3", budget.len())
	}
}

func TestGxCrashBudgetForgetsFailuresOutsideTheWindow(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	budget := gxCrashBudget{window: 10 * time.Minute, max: 3}
	budget.register(base)
	budget.register(base.Add(time.Minute))
	// A long healthy run (here: a gap longer than the window) earns back the
	// previous failures instead of falling back.
	if budget.register(base.Add(20 * time.Minute)) {
		t.Fatal("failures outside the window must not count")
	}
	if budget.len() != 1 {
		t.Fatalf("budget = %d, want 1", budget.len())
	}
}

func TestGxManagedShutdownGrace(t *testing.T) {
	if managedShutdownGrace != 45*time.Second {
		t.Fatalf("managed shutdown grace = %s, want 45s", managedShutdownGrace)
	}
}

func TestGxPeerLimitsSplitConnections(t *testing.T) {
	dial, accept := gxPeerLimits(200)
	if dial != 160 || accept != 40 {
		t.Fatalf("gxPeerLimits(200) = %d/%d, want 160/40", dial, accept)
	}
	if dial, accept := gxPeerLimits(0); dial != 0 || accept != 0 {
		t.Fatalf("no limit must leave the engine's defaults, got %d/%d", dial, accept)
	}
	if dial, accept := gxPeerLimits(1); dial < 1 || accept < 1 {
		t.Fatalf("gxPeerLimits(1) = %d/%d, want at least 1 each", dial, accept)
	}
}

func TestGxTorrentVersionNormalizes(t *testing.T) {
	for input, want := range map[string]string{
		"": "v1", "v1": "v1", "junk": "v1",
		"v2": "v2", "V2": "v2",
		"hybrid": "hybrid", "HYBRID": "hybrid",
	} {
		if got := gxTorrentVersion(input); got != want {
			t.Fatalf("gxTorrentVersion(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGxProxyValidation(t *testing.T) {
	for _, valid := range []string{"", "socks5://127.0.0.1:1080", "socks5h://user:pass@host:1080", "http://host:3128"} {
		if err := validateGxProxyURL(valid); err != nil {
			t.Fatalf("proxy %q must be accepted: %v", valid, err)
		}
	}
	for _, invalid := range []string{"host:1080", "ftp://host:1080", "socks5://host", "socks5://:1080"} {
		if err := validateGxProxyURL(invalid); err == nil {
			t.Fatalf("proxy %q must be refused", invalid)
		}
	}
}

func TestGxEnsureIPFilterForcesAtBoot(t *testing.T) {
	body := "001.002.003.000 - 001.002.003.255 , 000 , test\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "ipfilter.dat")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{DataDir: dir}
	cfg.Transfer.IpFilterPath = server.URL

	// Not forced: a recent file is reused instead of downloading again.
	gxEnsureIPFilter(cfg, false)
	if got, _ := os.ReadFile(path); string(got) != "old\n" {
		t.Fatalf("fresh cache must be reused, got %q", got)
	}

	// Forced (service boot): the file is replaced with the downloaded list.
	gxEnsureIPFilter(cfg, true)
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatalf("boot refresh must replace the file, got %q", got)
	}
}

func TestGxManagedListenSettingDefaultsToLAN(t *testing.T) {
	if got := gxManagedListenSetting(&Config{Settings: map[string]string{}}); got != "0.0.0.0:8890" {
		t.Fatalf("default listen = %q, want 0.0.0.0:8890", got)
	}
	if got := gxManagedListenSetting(&Config{Settings: map[string]string{"gxtorrent_listen": "127.0.0.1:8890"}}); got != "127.0.0.1:8890" {
		t.Fatalf("explicit listen = %q", got)
	}
}

func TestGxCacheMB(t *testing.T) {
	if gxCacheMB(-1) != -1 || gxCacheMB(0) != -1 {
		t.Fatal("automatic")
	}
	if gxCacheMB(65536) != 1024 { // 65536 blocks of 16 KiB = 1 GiB
		t.Fatalf("got %d", gxCacheMB(65536))
	}
	if gxCacheMB(1) != 1 {
		t.Fatal("at least 1 MiB")
	}
}

// TestGxAddFormCarriesSequential checks that the sequential add option reaches
// the daemon. This is the streaming mode gx-torrent gained with the v2 engine.
func TestGxAddFormCarriesSequential(t *testing.T) {
	form := gxAddForm("/dl", AddOptions{Sequential: true})
	if form.Get("sequential") != "1" {
		t.Fatalf("sequential not sent to the daemon: %v", form)
	}
	if got := gxAddForm("/dl", AddOptions{}).Get("sequential"); got != "" {
		t.Fatalf("sequential must be off by default, got %q", got)
	}
	if got := gxAddForm("/dl", AddOptions{FirstLast: true}).Get("first_last"); got != "1" {
		t.Fatalf("first_last not sent to the daemon, got %q", got)
	}
	if got := gxAddForm("/dl", AddOptions{SeedMode: true}).Get("seed_mode"); got != "1" {
		t.Fatalf("seed_mode not sent to the daemon, got %q", got)
	}
	if got := gxAddForm("/dl", AddOptions{}).Get("seed_mode"); got != "" {
		t.Fatalf("seed_mode must be off by default, got %q", got)
	}
}

// TestGxEngineSetSequentialPushesConfig checks that SetSequential reaches the
// daemon as a config patch, and that an unchanged value is not pushed twice.
func TestGxEngineSetSequentialPushesConfig(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	if ok, err := engine.SetSequential(true); err != nil || !ok {
		t.Fatalf("set sequential: ok=%v err=%v", ok, err)
	}
	fake.mu.Lock()
	pushed := append([]string(nil), fake.configs...)
	fake.mu.Unlock()
	if len(pushed) != 1 || !strings.Contains(pushed[0], `"sequential":true`) {
		t.Fatalf("config not pushed: %v", pushed)
	}
	if _, err := engine.SetSequential(true); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	n := len(fake.configs)
	fake.mu.Unlock()
	if n != 1 {
		t.Fatalf("unchanged sequential pushed again: %d", n)
	}
}

// TestGxAutoSettingDrivesQueueAndCache checks the dedicated self-management
// switch: on by default (dynamic queue + adaptive cache), and disabling it
// turns the dynamic queue off and tells the daemon to use static sizing.
func TestGxAutoSettingDrivesQueueAndCache(t *testing.T) {
	cfg := &Config{Settings: map[string]string{}}
	policy := gxQueuePolicy(cfg)
	if policy["auto"] != true || policy["dynamic_queue"] != true {
		t.Fatalf("self-management must default to on: %v", policy)
	}
	cfg.Settings["gxtorrent_auto"] = "false"
	policy = gxQueuePolicy(cfg)
	if policy["auto"] != false || policy["dynamic_queue"] != false {
		t.Fatalf("disabling self-management must stop the dynamic queue: %v", policy)
	}
	// With self-management off the manual «Coda dinamica» decides.
	cfg.Transfer.DynamicQueue = true // what loadConfigDB reads from torrent_dynamic_queue
	if policy = gxQueuePolicy(cfg); policy["auto"] != false || policy["dynamic_queue"] != true {
		t.Fatalf("the manual dynamic queue must apply with self-management off: %v", policy)
	}
}

// TestGxQueuePolicyCarriesPerTorrentPeerCap checks «Connessioni max per
// torrent»: -1 (the page's "unlimited") reaches the daemon as 0, a value as is.
func TestGxQueuePolicyCarriesPerTorrentPeerCap(t *testing.T) {
	cfg := &Config{Settings: map[string]string{}}
	if got := gxQueuePolicy(cfg)["max_connections_per_torrent"]; got != int64(0) {
		t.Fatalf("unset cap = %v (%T), want 0", got, got)
	}
	cfg.Settings["torrent_max_connections_per_torrent"] = "-1"
	if got := gxQueuePolicy(cfg)["max_connections_per_torrent"]; got != int64(0) {
		t.Fatalf("unlimited cap = %v, want 0", got)
	}
	cfg.Settings["torrent_max_connections_per_torrent"] = "60"
	if got := gxQueuePolicy(cfg)["max_connections_per_torrent"]; got != int64(60) {
		t.Fatalf("cap = %v, want 60", got)
	}
}

// TestGxResolveSavePathUsesIncompleteDir checks that gx-torrent stages new
// downloads in the same folder the embedded engine uses (temp/incomplete, or
// the final dir), instead of dropping them straight into the final dir. The RAM
// disk is never an implicit default: it is chosen explicitly only for a release
// whose size is known to fit.
func TestGxResolveSavePathUsesIncompleteDir(t *testing.T) {
	temp := t.TempDir()
	final := t.TempDir()
	cfg := &Config{DownloadDir: final}
	cfg.DownloadTempDir = &temp
	engine := &gxTorrentEngine{cfg: cfg}
	if got := engine.resolveSavePath(nil, cfg); got != temp {
		t.Fatalf("nil preferredPath must use the temp/incomplete dir: got %q want %q", got, temp)
	}
	if preferred := final; engine.resolveSavePath(&preferred, cfg) != final {
		t.Fatal("an explicit preferredPath must win")
	}
	noTemp := &Config{DownloadDir: final}
	if got := engine.resolveSavePath(nil, noTemp); got != final {
		t.Fatalf("without a temp dir the final dir is used: got %q", got)
	}
}

// TestGxMirrorsPreexistingTorrentCopy checks that a .torrent which already sits
// in the state dir (e.g. written by libtorrent before) is mirrored into the
// operator's configured copy directory.
func TestGxMirrorsPreexistingTorrentCopy(t *testing.T) {
	state := t.TempDir()
	copyDir := t.TempDir()
	hash := "aa11bb22cc33dd44ee55ff660011223344556677"
	content := []byte("d4:infod4:name1:xee")
	if err := os.WriteFile(filepath.Join(state, hash+".torrent"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Settings: map[string]string{"torrent_copy_dir": copyDir}}
	engine := &gxTorrentEngine{cfg: cfg}
	engine.settings.stateDir = state

	engine.ensureTorrentFile(hash)
	// The copy takes the torrent name, so the operator can recognise it.
	got, err := os.ReadFile(filepath.Join(copyDir, "x.torrent"))
	if err != nil {
		t.Fatalf("torrent not mirrored into the configured copy dir: %v", err)
	}
	if string(got) != string(content) {
		t.Fatalf("mirrored copy differs from the source")
	}
}

func TestGxFingerprintTracksBinaryAndOptions(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "gx-torrent")
	if err := os.WriteFile(binary, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	base, err := gxFingerprint(binary, []string{"-listen", "0.0.0.0:8890"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	same, _ := gxFingerprint(binary, []string{"-listen", "0.0.0.0:8890"}, "", "")
	if base != same {
		t.Fatal("same binary and options must give the same fingerprint")
	}
	for name, other := range map[string]func() string{
		"args": func() string { v, _ := gxFingerprint(binary, []string{"-listen", "127.0.0.1:8890"}, "", ""); return v },
		"token": func() string {
			v, _ := gxFingerprint(binary, []string{"-listen", "0.0.0.0:8890"}, "secret", "")
			return v
		},
		"proxy": func() string {
			v, _ := gxFingerprint(binary, []string{"-listen", "0.0.0.0:8890"}, "", "socks5://x")
			return v
		},
		"binary": func() string {
			_ = os.WriteFile(binary, []byte("v2"), 0o755)
			v, _ := gxFingerprint(binary, []string{"-listen", "0.0.0.0:8890"}, "", "")
			return v
		},
	} {
		if other() == base {
			t.Fatalf("a different %s must change the fingerprint", name)
		}
	}
	if strings.Contains(base, "secret") {
		t.Fatal("the fingerprint must not carry secrets in clear")
	}
}

func TestGxHealthOwnedOnlyBySameDataDir(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	own := gxHealth{OK: true, Fingerprint: "abc", DataDir: filepath.Join(cfg.DataDir, "gx-torrent")}
	if !own.ownedBy(cfg) {
		t.Fatal("the daemon of this data directory is Gextto's")
	}
	if (gxHealth{OK: true, Fingerprint: "abc", DataDir: "/srv/other/gx-torrent"}).ownedBy(cfg) {
		t.Fatal("a daemon of another data directory must never be adopted or stopped")
	}
	if (gxHealth{OK: true, DataDir: own.DataDir}).ownedBy(cfg) {
		t.Fatal("a daemon without fingerprint was not started by Gextto")
	}
}

func TestGxHealthManagedByOther(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	own := gxHealth{OK: true, Fingerprint: "abc", DataDir: filepath.Join(cfg.DataDir, "gx-torrent")}
	if own.managedByOther(cfg) {
		t.Fatal("this installation's daemon is not somebody else's")
	}
	if !(gxHealth{OK: true, Fingerprint: "abc", DataDir: "/srv/other/gx-torrent"}).managedByOther(cfg) {
		t.Fatal("a fingerprinted daemon of another data directory belongs to another Gextto")
	}
	if (gxHealth{OK: true, DataDir: "/srv/other/gx-torrent"}).managedByOther(cfg) {
		t.Fatal("an operator-managed daemon without fingerprint is external, not another Gextto's")
	}
}

// TestGxEngineNeverTouchesAnotherInstallationsDaemon pins that a Gextto never
// adopts (and therefore never reconfigures, restarts or stops) the gx-torrent
// of another installation: the UI end2end suite used to do it with the live
// daemon, reloading its IP filter and restarting its session on every run.
func TestGxEngineNeverTouchesAnotherInstallationsDaemon(t *testing.T) {
	var mutations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          true,
				"version":     "1.1.243",
				"pid":         12345,
				"fingerprint": "abc",
				"data_dir":    "/srv/other/gextto-data/gx-torrent",
			})
			return
		}
		if r.Method == http.MethodPost {
			mutations.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer server.Close()

	cfg := &Config{
		DataDir:  t.TempDir(),
		StateDir: t.TempDir(),
		Settings: map[string]string{"gxtorrent_url": server.URL},
	}
	if _, err := newGxTorrentEngine(cfg, nil); err == nil || !strings.Contains(err.Error(), "another Gextto") {
		t.Fatalf("expected a refusal naming the other installation, got %v", err)
	}
	if got := mutations.Load(); got != 0 {
		t.Fatalf("the engine of another installation received %d mutating requests", got)
	}
}

func TestGxListenOverride(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir(), Settings: map[string]string{}}

	t.Setenv(gxListenOverrideEnv, "127.0.0.1:18893")
	settings, err := gxTorrentSettingsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Listen != "127.0.0.1:18893" || settings.BaseURL != "http://127.0.0.1:18893" {
		t.Fatalf("override not applied: listen=%q url=%q", settings.Listen, settings.BaseURL)
	}

	t.Setenv(gxListenOverrideEnv, "0.0.0.0:18893")
	settings, err = gxTorrentSettingsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if settings.BaseURL != "http://127.0.0.1:18893" {
		t.Fatalf("a wildcard listen must be dialled on loopback, got %q", settings.BaseURL)
	}

	t.Setenv(gxListenOverrideEnv, "nonsense")
	if _, err := gxTorrentSettingsFromConfig(cfg); err == nil {
		t.Fatal("a malformed override must be refused")
	}
}

func TestGxNativeOptionFlags(t *testing.T) {
	cfg := &Config{
		DataDir: t.TempDir(),
		Settings: map[string]string{
			"gxtorrent_anonymous_mode":       "true",
			"gxtorrent_recheck_on_complete":  "true",
			"gxtorrent_announce_all_in_tier": "false",
		},
	}
	settings, err := gxTorrentSettingsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !settings.AnonymousMode || !settings.RecheckOnComplete || settings.AnnounceAllInTier {
		t.Fatalf("settings = %+v", settings)
	}

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gx-torrent"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	command, err := buildManagedGxCommand(cfg, settings)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(command.args, " ")
	for _, want := range []string{"-anonymous-mode", "-recheck-on-complete", "-announce-all-in-tier=false"} {
		if !strings.Contains(joined, want) {
			t.Errorf("managed args lack %q: %s", want, joined)
		}
	}

	defaults, err := gxTorrentSettingsFromConfig(&Config{DataDir: t.TempDir(), Settings: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if defaults.AnonymousMode || defaults.RecheckOnComplete || !defaults.AnnounceAllInTier {
		t.Fatalf("defaults = %+v", defaults)
	}
}

func TestAdoptedGxProcessDetectsExitAndStops(t *testing.T) {
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("sleep unavailable")
	}
	go func() { _ = sleeper.Wait() }()
	process := adoptGxProcess(sleeper.Process.Pid)
	if !gxPidAlive(process.pid) {
		t.Fatal("adopted process must be alive")
	}
	done := make(chan struct{})
	go func() { _ = process.wait(); close(done) }()
	if err := process.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the exit of an adopted process was not detected")
	}
	process.Detach() // no-op after Stop
}

func TestGxDeferredRestartWaitsForMoves(t *testing.T) {
	var moving atomic.Int32
	moving.Store(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"moving": moving.Load()})
	}))
	defer server.Close()
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("sleep unavailable")
	}
	go func() { _ = sleeper.Wait() }()
	defer func() { _ = sleeper.Process.Kill() }()

	previous := gxReplaceCheckEvery
	gxReplaceCheckEvery = 20 * time.Millisecond
	defer func() { gxReplaceCheckEvery = previous }()
	e := &gxTorrentEngine{
		settings:       gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:         server.Client(),
		supervisorStop: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() { e.replaceWhenIdle(sleeper.Process.Pid, "test"); close(done) }()

	time.Sleep(200 * time.Millisecond)
	if !gxPidAlive(sleeper.Process.Pid) {
		t.Fatal("the daemon was stopped while a move was in progress")
	}
	moving.Store(0)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon was not restarted after the moves finished")
	}
	e.processMu.Lock()
	replacing := e.replacing
	e.processMu.Unlock()
	if !replacing {
		t.Fatal("the deliberate stop must not count as a crash")
	}
}

func TestGxDeferredRestartTreatsUnknownMovesAsInProgress(t *testing.T) {
	var failing atomic.Bool
	failing.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"moving": 0})
	}))
	defer server.Close()
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("sleep unavailable")
	}
	go func() { _ = sleeper.Wait() }()
	defer func() { _ = sleeper.Process.Kill() }()

	previousEvery, previousLimit := gxReplaceCheckEvery, gxReplaceUnknownLimit
	gxReplaceCheckEvery, gxReplaceUnknownLimit = 20*time.Millisecond, time.Hour
	defer func() { gxReplaceCheckEvery, gxReplaceUnknownLimit = previousEvery, previousLimit }()
	e := &gxTorrentEngine{
		settings:       gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:         server.Client(),
		supervisorStop: make(chan struct{}),
	}
	if _, err := e.movesInProgress(); err == nil {
		t.Fatal("a failing stats call must be reported, not read as zero moves")
	}
	done := make(chan struct{})
	go func() { e.replaceWhenIdle(sleeper.Process.Pid, "test"); close(done) }()

	time.Sleep(200 * time.Millisecond)
	if !gxPidAlive(sleeper.Process.Pid) {
		t.Fatal("the daemon was stopped while it could not report its moves")
	}
	failing.Store(false)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon was not restarted once it reported no moves")
	}
}

func TestGxDeferredRestartGivesUpOnASilentDaemon(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("sleep unavailable")
	}
	go func() { _ = sleeper.Wait() }()
	defer func() { _ = sleeper.Process.Kill() }()

	previousEvery, previousLimit := gxReplaceCheckEvery, gxReplaceUnknownLimit
	gxReplaceCheckEvery, gxReplaceUnknownLimit = 20*time.Millisecond, 100*time.Millisecond
	defer func() { gxReplaceCheckEvery, gxReplaceUnknownLimit = previousEvery, previousLimit }()
	e := &gxTorrentEngine{
		settings:       gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:         server.Client(),
		supervisorStop: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() { e.replaceWhenIdle(sleeper.Process.Pid, "test"); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a daemon that never reports its moves must be replaced after the limit")
	}
}

func TestGxTorrentCopiesUseTheTorrentName(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("d8:announce3:url4:infod6:lengthi1e4:name14:Show.S01E01.mk12:piece lengthi16384e6:pieces0:ee")
	hash, ok := utils.TorrentInfoHash(payload)
	if !ok {
		t.Fatal("test torrent not parsed")
	}
	if name, ok := utils.TorrentName(payload); !ok || name != "Show.S01E01.mk" {
		t.Fatalf("TorrentName = %q %v", name, ok)
	}
	source := filepath.Join(dir, hash+".torrent")
	if err := os.WriteFile(source, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := gxTorrentCopyName(source, "", hash); got != "Show.S01E01.mk" {
		t.Fatalf("copy name = %q, want the torrent name", got)
	}
	if got := gxTorrentCopyName(source, "Live Name", hash); got != "Live Name" {
		t.Fatalf("copy name = %q, want the session name", got)
	}

	// An old <hash>.torrent copy is renamed; a duplicate of a named copy goes.
	if renamed := renameHashTorrentCopies(dir); renamed != 1 {
		t.Fatalf("renamed %d copies, want 1", renamed)
	}
	if !fileExists(filepath.Join(dir, "Show.S01E01.mk.torrent")) || fileExists(source) {
		t.Fatal("the hash-named copy was not renamed")
	}
	_ = os.WriteFile(source, payload, 0o644)
	renameHashTorrentCopies(dir)
	if fileExists(source) {
		t.Fatal("an identical hash-named duplicate must be removed")
	}
	other := filepath.Join(dir, strings.Repeat("a", 40)+".torrent")
	_ = os.WriteFile(other, []byte("not a torrent"), 0o644)
	renameHashTorrentCopies(dir)
	if !fileExists(other) {
		t.Fatal("an unreadable file must be left alone")
	}
}

func TestGxReportsTheMovesInProgress(t *testing.T) {
	e := &gxTorrentEngine{cache: map[string]models.TorrentView{
		"aa": {Hash: "aa", Name: "Moving.Pack", State: "moving"},
		"bb": {Hash: "bb", Name: "Seeding", State: "seeding"},
	}}
	e.settings.PollInterval = time.Hour
	e.lastAttempt = time.Now() // no daemon round-trip
	var reporter storageMoveReporter = e
	moving, ok := reporter.MovingStorage()
	if !ok || len(moving) != 1 || moving["aa"] != "Moving.Pack" {
		t.Fatalf("moving = %v, %v", moving, ok)
	}
}

// TestGxSetTrackersPostsAReplacement checks that SetTrackers posts set-trackers
// with the deduplicated list, and posts an empty list to clear it, instead of
// the old add-only "trackers" action.
func TestGxSetTrackersPostsAReplacement(t *testing.T) {
	var action, urls string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action = r.URL.Path
		_ = r.ParseForm()
		urls = r.FormValue("urls")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	ok, err := e.SetTrackers("ABC", []TrackerEntry{
		{URL: "http://a/announce"}, {URL: "  http://a/announce  "}, {URL: "udp://b:1"},
	})
	if err != nil || !ok {
		t.Fatalf("SetTrackers: ok=%v err=%v", ok, err)
	}
	if !strings.HasSuffix(action, "/set-trackers") {
		t.Fatalf("action = %q, want .../set-trackers", action)
	}
	if urls != "http://a/announce\nudp://b:1" {
		t.Fatalf("urls = %q", urls)
	}

	// An empty list is a valid "remove every tracker".
	if _, err := e.SetTrackers("ABC", nil); err != nil {
		t.Fatal(err)
	}
	if urls != "" {
		t.Fatalf("clearing sent urls = %q, want empty", urls)
	}
}

// TestGxWebSeedsPostsAddAndRemove checks that WebSeeds posts the webseeds
// action with the URLs and the remove flag, instead of a capability error.
func TestGxWebSeedsPostsAddAndRemove(t *testing.T) {
	var action, urls, remove string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action = r.URL.Path
		_ = r.ParseForm()
		urls = r.FormValue("urls")
		remove = r.FormValue("remove")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	if ok, err := e.WebSeeds("ABC", "http://x/a\nhttp://x/b", false); err != nil || !ok {
		t.Fatalf("add: ok=%v err=%v", ok, err)
	}
	if !strings.HasSuffix(action, "/webseeds") || urls != "http://x/a\nhttp://x/b" || remove != "" {
		t.Fatalf("add posted action=%q urls=%q remove=%q", action, urls, remove)
	}
	if ok, err := e.WebSeeds("ABC", "http://x/a", true); err != nil || !ok {
		t.Fatalf("remove: ok=%v err=%v", ok, err)
	}
	if remove != "1" {
		t.Fatalf("remove flag not sent: %q", remove)
	}
}

// TestGxPieceRuns checks the adapter maps the daemon's piece runs, and turns a
// 404 into found=false instead of an error.
func TestGxPieceRuns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pieces") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"piece_count": 5,
				"runs": []map[string]any{
					{"begin": 0, "end": 3, "state": "have"},
					{"begin": 4, "end": 4, "state": ""},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	runs, found, err := e.PieceRuns("ABC")
	if err != nil || !found {
		t.Fatalf("PieceRuns: found=%v err=%v", found, err)
	}
	want := []TorrentPieceRun{{Begin: 0, End: 3, State: "have"}, {Begin: 4, End: 4, State: ""}}
	if len(runs) != len(want) {
		t.Fatalf("runs = %+v, want %+v", runs, want)
	}
	for i := range want {
		if runs[i] != want[i] {
			t.Fatalf("run[%d] = %+v, want %+v", i, runs[i], want[i])
		}
	}

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"torrent not found"}`, http.StatusNotFound)
	}))
	defer notFound.Close()
	e2 := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: notFound.URL, Timeout: time.Second},
		client:   notFound.Client(),
	}
	runs, found, err = e2.PieceRuns("ABC")
	if err != nil || found || runs != nil {
		t.Fatalf("not found: runs=%v found=%v err=%v", runs, found, err)
	}
}

// TestGxSetLimitsPostsKibAndMapsThemBack checks the per-torrent speed limit
// conversion (bytes <-> KiB) and the form the daemon receives.
func TestGxSetLimitsPostsKibAndMapsThemBack(t *testing.T) {
	var action, download, upload, ratio, days string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action = r.URL.Path
		_ = r.ParseForm()
		download = r.FormValue("download_limit")
		upload = r.FormValue("upload_limit")
		ratio = r.FormValue("seed_ratio")
		days = r.FormValue("seed_days")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	if ok, err := e.SetLimits("ABC", int64Ptr(2*1024*1024), int64Ptr(0), floatPtr(1.5), int64Ptr(7)); err != nil || !ok {
		t.Fatalf("SetLimits: ok=%v err=%v", ok, err)
	}
	if !strings.HasSuffix(action, "/seed-limits") || download != "2048" || upload != "0" || ratio != "1.5" || days != "7" {
		t.Fatalf("posted action=%q dl=%q ul=%q ratio=%q days=%q", action, download, upload, ratio, days)
	}
	if _, err := e.SetLimits("ABC", int64Ptr(-1), int64Ptr(0), floatPtr(-1), int64Ptr(-1)); err != nil {
		t.Fatal(err)
	}
	if download != "-1" || upload != "0" {
		t.Fatalf("inherit: dl=%q ul=%q", download, upload)
	}

	view := e.toView(gxTorrentItem{
		Hash: "abc", DownloadLimitKib: 512, UploadLimitKib: -1, SuperSeeding: true,
		Collections: []string{"com.example.s1"}, Similar: []string{strings.Repeat("ab", 20)},
	}, time.Now())
	if view.DownloadLimit != 512*1024 || view.UploadLimit != -1 {
		t.Fatalf("view limits = %d/%d, want %d/-1", view.DownloadLimit, view.UploadLimit, 512*1024)
	}
	if !view.SuperSeeding {
		t.Fatal("super-seeding flag not mapped to the view")
	}
	if len(view.Collections) != 1 || view.Collections[0] != "com.example.s1" || len(view.Similar) != 1 {
		t.Fatalf("BEP 38 hints not mapped to the view: %v / %v", view.Collections, view.Similar)
	}
}

// TestGxSetConnLimitsPosts checks that SetMaxConnections and SetMaxUploads post
// the conn-limits action instead of a capability error.
func TestGxSetConnLimitsPosts(t *testing.T) {
	var path, form string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = r.ParseForm()
		form = r.Form.Encode()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	if ok, err := e.SetMaxConnections("ABC", 50); err != nil || !ok {
		t.Fatalf("SetMaxConnections: ok=%v err=%v", ok, err)
	}
	if !strings.HasSuffix(path, "/conn-limits") || form != "max_connections=50" {
		t.Fatalf("connections posted path=%q form=%q", path, form)
	}
	if ok, err := e.SetMaxUploads("ABC", 3); err != nil || !ok {
		t.Fatalf("SetMaxUploads: ok=%v err=%v", ok, err)
	}
	if form != "max_uploads=3" {
		t.Fatalf("uploads posted form=%q", form)
	}
}

// TestGxSetSuperSeedingPosts checks that SetSuperSeeding posts the
// super-seeding action instead of a capability error.
func TestGxSetSuperSeedingPosts(t *testing.T) {
	var path, form string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = r.ParseForm()
		form = r.Form.Encode()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	e := &gxTorrentEngine{
		settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second},
		client:   server.Client(),
	}
	if ok, err := e.SetSuperSeeding("ABC", true); err != nil || !ok {
		t.Fatalf("SetSuperSeeding: ok=%v err=%v", ok, err)
	}
	if !strings.HasSuffix(path, "/super-seeding") || form != "enabled=1" {
		t.Fatalf("super-seeding posted path=%q form=%q", path, form)
	}
	if ok, err := e.SetSuperSeeding("ABC", false); err != nil || !ok {
		t.Fatalf("SetSuperSeeding off: ok=%v err=%v", ok, err)
	}
	if form != "enabled=0" {
		t.Fatalf("super-seeding off posted form=%q", form)
	}
}

// TestGxSessionStatsMapping pins the libtorrent-style counter names exposed by
// gx-torrent, so /api/torrents/session-stats reads the same whichever engine
// is active.
func TestGxSessionStatsMapping(t *testing.T) {
	in := map[string]int64{
		"bytes_downloaded":       1000,
		"bytes_uploaded":         200,
		"peers_incoming_tcp":     2,
		"peers_incoming_utp":     1,
		"peers_tcp":              3,
		"peers_utp":              4,
		"dht_nodes":              55,
		"disk_queue_depth":       6,
		"read_ops_total":         7,
		"write_ops_total":        8,
		"read_cache_hit_percent": 42,
		"merged_pieces":          12,
		"merged_bytes":           4096,
		"merged_partial_pieces":  1,
	}
	got := gxSessionStats(in)
	want := map[string]int64{
		"net.recv_payload_bytes":       1000,
		"net.sent_payload_bytes":       200,
		"net.has_incoming_connections": 1,
		"peer.num_tcp_peers":           3,
		"peer.num_utp_peers":           4,
		"dht.dht_nodes":                55,
		"disk.queued_disk_jobs":        6,
		"disk.num_read_ops":            7,
		"disk.num_write_ops":           8,
		"read_cache_hit_percent":       42,
		"merged_pieces":                12,
		"merged_bytes":                 4096,
		"merged_partial_pieces":        1,
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("gxSessionStats[%q] = %d, want %d", key, got[key], value)
		}
	}
	none := gxSessionStats(map[string]int64{"peers_incoming_tcp": 0, "peers_incoming_utp": 0})
	if none["net.has_incoming_connections"] != 0 {
		t.Fatalf("no incoming connections -> has_incoming = %d, want 0", none["net.has_incoming_connections"])
	}
}

// TestGxUnstablePauseGrows pins the waits used on a build without libtorrent
// when gx-torrent keeps crashing: they grow and then repeat the longest.
func TestGxUnstablePauseGrows(t *testing.T) {
	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour}
	for n, expected := range want {
		if got := gxUnstablePause(n); got != expected {
			t.Errorf("gxUnstablePause(%d) = %v, want %v", n, got, expected)
		}
	}
}

// TestBuildManagedGxCommandSafeMode makes sure safe mode starts the daemon
// without uTP and holepunching, and changes the fingerprint so a daemon
// started in safe mode is not mistaken for a normal one.
func TestBuildManagedGxCommandSafeMode(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gx-torrent"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	settings := gxTorrentSettings{BaseURL: "http://127.0.0.1:8890"}

	normal, err := buildManagedGxCommand(&cfg, settings)
	if err != nil {
		t.Fatal(err)
	}
	settings.SafeMode = true
	safe, err := buildManagedGxCommand(&cfg, settings)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(safe.args, " ")
	if !strings.Contains(joined, "-no-utp") || !strings.Contains(joined, "-no-holepunch") {
		t.Fatalf("safe mode args = %q, want -no-utp and -no-holepunch", joined)
	}
	if strings.Contains(strings.Join(normal.args, " "), "-no-holepunch") {
		t.Fatalf("normal start must not disable holepunching: %q", normal.args)
	}
	if normal.fingerprint == safe.fingerprint {
		t.Fatal("safe mode must change the daemon fingerprint")
	}
}

// TestGxFingerprintIgnoresInterfaceLanguage: switching the interface language
// must not change the fingerprint, otherwise the next Gextto start would
// restart gx-torrent and cut every transfer for a page label.
func TestGxFingerprintIgnoresInterfaceLanguage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gx-torrent"), []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	defer messages.SetLanguage(messages.Language())

	messages.SetLanguage("it")
	italian, err := buildManagedGxCommand(&cfg, gxTorrentSettings{BaseURL: "http://127.0.0.1:8890"})
	if err != nil {
		t.Fatal(err)
	}
	messages.SetLanguage("de")
	german, err := buildManagedGxCommand(&cfg, gxTorrentSettings{BaseURL: "http://127.0.0.1:8890"})
	if err != nil {
		t.Fatal(err)
	}
	if italian.fingerprint != german.fingerprint {
		t.Fatalf("the interface language changed the fingerprint: %s vs %s", italian.fingerprint, german.fingerprint)
	}
	if !strings.Contains(strings.Join(german.args, " "), "-lang de") {
		t.Fatalf("the daemon is not started with the interface language: %v", german.args)
	}
}

// TestGxQueuePolicyPushesMinFreeSpace: Gextto's minimum free space reaches the
// daemon's disk guard in MiB; unset or 0 leaves the daemon on its own default.
func TestGxQueuePolicyPushesMinFreeSpace(t *testing.T) {
	cfg := &Config{Settings: map[string]string{}}
	if _, ok := gxQueuePolicy(cfg)["min_free_mb"]; ok {
		t.Fatal("unset minimum free space must keep the daemon default")
	}
	cfg.Settings["min_free_space_gb"] = "0"
	if _, ok := gxQueuePolicy(cfg)["min_free_mb"]; ok {
		t.Fatal("0 must keep the daemon default")
	}
	cfg.Settings["min_free_space_gb"] = "2.5"
	if got := gxQueuePolicy(cfg)["min_free_mb"]; got != int64(2560) {
		t.Fatalf("min_free_mb = %v, want 2560", got)
	}
}

// TestGxTorrentFilesCheckIsCached pins that a pair of `.torrent` copies found on
// disk is not stat'ed again on every poll, and that a copy removed by hand is
// still re-exported once the recheck window passes (or the name changes).
func TestGxTorrentFilesCheckIsCached(t *testing.T) {
	state := t.TempDir()
	copyDir := t.TempDir()
	hash := "aa11bb22cc33dd44ee55ff660011223344556677"
	engine := &gxTorrentEngine{cfg: &Config{Settings: map[string]string{"torrent_copy_dir": copyDir}}}
	engine.settings.stateDir = state
	next := map[string]models.TorrentView{hash: {Hash: hash, Name: "x", HasMetadata: true}}
	now := time.Now()

	if got := engine.missingTorrentFilesLocked(next, now); len(got) != 1 {
		t.Fatalf("missing copies must be exported: got %v", got)
	}
	for _, path := range []string{filepath.Join(state, hash+".torrent"), filepath.Join(copyDir, "x.torrent")} {
		if err := os.WriteFile(path, []byte("d4:infod4:name1:xee"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := engine.missingTorrentFilesLocked(next, now); len(got) != 0 {
		t.Fatalf("present copies must not be exported: got %v", got)
	}
	// Removed by hand: trusted within the window, re-exported after it.
	if err := os.Remove(filepath.Join(copyDir, "x.torrent")); err != nil {
		t.Fatal(err)
	}
	if got := engine.missingTorrentFilesLocked(next, now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("a verified pair is trusted within the recheck window: got %v", got)
	}
	if got := engine.missingTorrentFilesLocked(next, now.Add(gxTorrentFilesRecheck+time.Second)); len(got) != 1 {
		t.Fatalf("after the window the missing copy must be re-exported: got %v", got)
	}
	// A rename invalidates the cached check at once.
	if err := os.WriteFile(filepath.Join(copyDir, "x.torrent"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := now.Add(gxTorrentFilesRecheck + 2*time.Second)
	if got := engine.missingTorrentFilesLocked(next, later); len(got) != 0 {
		t.Fatalf("restored copy: got %v", got)
	}
	renamed := map[string]models.TorrentView{hash: {Hash: hash, Name: "y", HasMetadata: true}}
	if got := engine.missingTorrentFilesLocked(renamed, later); len(got) != 1 {
		t.Fatalf("a new name must be checked again: got %v", got)
	}
	// A torrent that leaves the session is forgotten.
	engine.missingTorrentFilesLocked(map[string]models.TorrentView{}, later)
	if len(engine.torrentFilesOK) != 0 {
		t.Fatalf("removed torrents must be dropped from the cache")
	}
}

// TestGxAPIErrorNamesTheMovingTorrent: the automation postpones file priorities
// while the daemon relocates the payload; it must test errors.Is on the contract
// error, not the wording of one backend.
func TestGxAPIErrorNamesTheMovingTorrent(t *testing.T) {
	moving := gxAPIError{Status: http.StatusConflict, Message: "the torrent is being moved"}
	if !errors.Is(moving, ErrTorrentMoving) {
		t.Fatal("a moving torrent is not reported as ErrTorrentMoving")
	}
	other := gxAPIError{Status: http.StatusBadRequest, Message: "invalid hash"}
	if errors.Is(other, ErrTorrentMoving) {
		t.Fatal("an unrelated rejection matched ErrTorrentMoving")
	}
}

// TestGxSnapshotDoesNotPollTheDaemon guards the read-only path: the UI calls it
// several times per second and must never wait for (or start) a poll.
func TestGxSnapshotDoesNotPollTheDaemon(t *testing.T) {
	e := &gxTorrentEngine{
		cache: map[string]models.TorrentView{
			"aa": {Hash: "aa", Name: "One"},
			"bb": {Hash: "bb", Name: "Two"},
		},
		settings: gxTorrentSettings{BaseURL: "http://127.0.0.1:1", Timeout: time.Second},
	}
	before := e.lastAttempt
	views := e.Snapshot()
	if len(views) != 2 {
		t.Fatalf("Snapshot() = %d views, want 2", len(views))
	}
	if !e.lastAttempt.Equal(before) {
		t.Fatal("Snapshot started a poll: the read-only path must use the cached snapshot")
	}
	// The order is by hash and stable across calls.
	if views[0].Hash != "aa" || views[1].Hash != "bb" {
		t.Fatalf("Snapshot() order = %q, %q", views[0].Hash, views[1].Hash)
	}
	// Zero-copy contract (see TorrentSession.List): successive calls return
	// the same cached slice, never a per-call copy, and the engine never
	// writes into a published slice — a cache rebuild publishes a fresh one,
	// so a slice handed out earlier stays stable.
	again := e.Snapshot()
	if len(again) != 2 || &again[0] != &views[0] {
		t.Fatal("Snapshot must return the cached slice directly, not a copy")
	}
	e.mu.Lock()
	e.cache["aa"] = models.TorrentView{Hash: "aa", Name: "Changed"}
	e.cacheVersion++
	e.mu.Unlock()
	if got := e.Snapshot()[0].Name; got != "Changed" {
		t.Fatalf("after a cache rebuild Snapshot = %q, want Changed", got)
	}
	if views[0].Name != "One" {
		t.Fatalf("the previously returned slice was rewritten in place: %q", views[0].Name)
	}
}

// TestGxEngineListAndSnapshotRunConcurrently: List rebuilds the sorted
// snapshot, so it must hold the lock like Snapshot (go test -race).
func TestGxEngineListAndSnapshotRunConcurrently(t *testing.T) {
	engine, _ := newTestGxEngine(t, "")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = engine.listNow()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				engine.mu.Lock()
				engine.cacheVersion++
				engine.mu.Unlock()
				_ = engine.Snapshot()
			}
		}()
	}
	wg.Wait()
}

// TestGxPieceMapReadsAvailability: the daemon's availability cells reach the
// detail view; a daemon without them gives a nil availability.
func TestGxPieceMapReadsAvailability(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"piece_count":          4,
			"runs":                 []map[string]any{{"begin": 0, "end": 3, "state": ""}},
			"availability":         []int{0, 2, -1},
			"availability_missing": 1,
			"availability_most":    2,
		})
	}))
	defer server.Close()
	e := &gxTorrentEngine{settings: gxTorrentSettings{BaseURL: server.URL, Timeout: time.Second}, client: server.Client()}
	runs, avail, found, err := e.PieceMap("ABC")
	if err != nil || !found || len(runs) != 1 || avail == nil {
		t.Fatalf("PieceMap: runs=%v avail=%v found=%v err=%v", runs, avail, found, err)
	}
	if avail.Missing != 1 || avail.Most != 2 || len(avail.Cells) != 3 || avail.Cells[2] != -1 {
		t.Fatalf("availability %+v", avail)
	}
}

// A download the daemon's disk guard is holding reports the reason, so the list
// can say "waiting for disk space" instead of a plain pause.
func TestGxEngineMapsTheDiskGuardPause(t *testing.T) {
	engine, fake := newTestGxEngine(t, "")
	fake.set(gxTorrentItem{Hash: "aa", Name: "Show", State: "paused", SavePath: "/dl",
		Progress: 40, TotalSize: 100, TotalDone: 40, DiskWait: true})
	views := engine.listNow()
	if len(views) != 1 || !views[0].DiskWait {
		t.Fatalf("disk guard reason not mapped: %+v", views)
	}
}
