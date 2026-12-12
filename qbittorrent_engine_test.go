package gextto

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/qbittorrent"
	"github.com/buzzqw/gextto/internal/utils"
)

// fakeQB is an in-memory qBittorrent-nox Web API used to exercise the adapter
// without a real daemon.
type fakeQB struct {
	mu          sync.Mutex
	token       string
	fail        bool
	failActions map[string]bool
	torrents    []qbittorrent.Torrent
	files       []qbittorrent.File
	calls       map[string]int
	forms       map[string]url.Values
	locations   map[string]string
	exports     int
}

func newFakeQB() *fakeQB {
	return &fakeQB{
		calls:       map[string]int{},
		forms:       map[string]url.Values{},
		locations:   map[string]string{},
		failActions: map[string]bool{},
	}
}

func (f *fakeQB) setTorrents(torrents []qbittorrent.Torrent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.torrents = torrents
}

func (f *fakeQB) setFiles(files []qbittorrent.File) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files = files
}

func (f *fakeQB) record(path string, form url.Values) {
	f.calls[path]++
	if form != nil {
		f.forms[path] = form
	}
}

func (f *fakeQB) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if r.URL.Path == "/api/v2/auth/login" {
		f.token = "sid-token"
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: f.token, Path: "/"})
		_, _ = w.Write([]byte("Ok."))
		return
	}
	if cookie, err := r.Cookie("SID"); err != nil || cookie.Value != f.token {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	if f.failActions[r.URL.Path] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch r.URL.Path {
	case "/api/v2/app/version":
		_, _ = w.Write([]byte("v5.0.0"))
	case "/api/v2/app/webapiVersion":
		_, _ = w.Write([]byte("2.11.2"))
	case "/api/v2/app/defaultSavePath":
		_, _ = w.Write([]byte("/data/downloads"))
	case "/api/v2/torrents/info":
		items := f.torrents
		if raw := strings.TrimSpace(r.URL.Query().Get("hashes")); raw != "" && !strings.EqualFold(raw, "all") {
			wanted := map[string]bool{}
			for _, hash := range strings.FieldsFunc(raw, func(r rune) bool { return r == '|' || r == ',' || r == ' ' }) {
				wanted[strings.ToLower(strings.TrimSpace(hash))] = true
			}
			filtered := make([]qbittorrent.Torrent, 0, len(items))
			for _, torrent := range items {
				if wanted[strings.ToLower(torrent.Hash)] {
					filtered = append(filtered, torrent)
				}
			}
			items = filtered
		}
		_ = json.NewEncoder(w).Encode(items)
	case "/api/v2/torrents/add":
		_ = r.ParseMultipartForm(1 << 20)
		if r.MultipartForm != nil {
			f.record(r.URL.Path, url.Values(r.MultipartForm.Value))
		}
		w.WriteHeader(http.StatusOK)
	case "/api/v2/torrents/stop", "/api/v2/torrents/start",
		"/api/v2/torrents/pause", "/api/v2/torrents/resume":
		f.record(r.URL.Path, r.PostForm)
		// Reflect the new state so idempotency is observable.
		hashes := strings.Split(r.PostForm.Get("hashes"), "|")
		for index := range f.torrents {
			for _, hash := range hashes {
				if strings.EqualFold(f.torrents[index].Hash, hash) {
					switch r.URL.Path {
					case "/api/v2/torrents/stop", "/api/v2/torrents/pause":
						f.torrents[index].State = "stoppedDL"
					default:
						f.torrents[index].State = "downloading"
					}
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	case "/api/v2/torrents/delete":
		f.record(r.URL.Path, r.PostForm)
		hashes := r.PostForm.Get("hashes")
		kept := f.torrents[:0]
		for _, torrent := range f.torrents {
			if !strings.Contains(strings.ToLower(hashes), strings.ToLower(torrent.Hash)) {
				kept = append(kept, torrent)
			}
		}
		f.torrents = kept
		w.WriteHeader(http.StatusOK)
	case "/api/v2/torrents/setLocation":
		f.record(r.URL.Path, r.PostForm)
		location := r.PostForm.Get("location")
		for index := range f.torrents {
			if strings.EqualFold(f.torrents[index].Hash, r.PostForm.Get("hashes")) {
				f.torrents[index].SavePath = location
				f.torrents[index].ContentPath = filepath.Join(location, "x")
				f.locations[strings.ToLower(f.torrents[index].Hash)] = location
			}
		}
		w.WriteHeader(http.StatusOK)
	case "/api/v2/torrents/files":
		files := f.files
		if files == nil {
			files = []qbittorrent.File{{Name: "movie.mkv", Size: 1000, Progress: 0.5, Priority: 1}}
		}
		_ = json.NewEncoder(w).Encode(files)
	case "/api/v2/torrents/export":
		f.exports++
		_, _ = w.Write([]byte("d4:infod4:name8:meta.bin ee"))
	case "/api/v2/torrents/trackers":
		_ = json.NewEncoder(w).Encode([]qbittorrent.Tracker{{URL: "udp://tracker", Status: 2, NumPeers: 4}})
	case "/api/v2/sync/torrentPeers":
		_, _ = w.Write([]byte(`{"peers":{"a":{"ip":"1.2.3.4","port":6881,"client":"qBit","progress":0.2,"dl_speed":10,"connection":"μTP","flags":"E I"}}}`))
	case "/api/v2/transfer/info":
		_, _ = w.Write([]byte(`{"dl_info_speed":100,"up_info_speed":50,"dl_info_data":3000,"up_info_data":1200}`))
	case "/api/v2/torrents/pieceStates":
		_, _ = w.Write([]byte(`[2,2,1,0]`))
	default:
		// Every remaining mutation is accepted and recorded.
		f.record(r.URL.Path, r.PostForm)
		w.WriteHeader(http.StatusOK)
	}
}

// listNow forces a fresh sync against the fake daemon (see the gx-torrent
// tests): the poll floor throttles back-to-back List calls.
func (e *qbittorrentEngine) listNow() []models.TorrentView {
	e.mu.Lock()
	e.lastSync = time.Time{}
	e.lastAttempt = time.Time{}
	e.mu.Unlock()
	return e.List()
}

func newFakeQBEngine(t *testing.T) (*fakeQB, *qbittorrentEngine, string) {
	t.Helper()
	fake := newFakeQB()
	server := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dir
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.DownloadDir = filepath.Join(dir, "downloads")
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfg.Settings["torrent_backend"] = BackendQbittorrent
	cfg.Settings["qbittorrent_url"] = server.URL
	cfg.Settings["qbittorrent_username"] = "admin"
	cfg.Settings["qbittorrent_password"] = "secret"

	engine, err := newQbittorrentEngine(&cfg)
	if err != nil {
		t.Fatalf("newQbittorrentEngine: %v", err)
	}
	return fake, engine, cfg.DownloadDir
}

// TestQbittorrentEngineVersionIsNamed pins the header identity: with the
// qBittorrent backend the UI must name the engine "qBittorrent-nox" and its
// real version, next to Gextto's own version.
func TestQbittorrentEngineVersionIsNamed(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	label, version := engine.EngineVersion()
	if label != "qBittorrent-nox" {
		t.Fatalf("EngineVersion label = %q, want qBittorrent-nox", label)
	}
	if version != "v5.0.0" {
		t.Fatalf("EngineVersion version = %q, want v5.0.0 (from /api/v2/app/version)", version)
	}
}

// TestQbEtaSecondsSanitizesInfinite maps qBittorrent's 8640000 ("unknown") ETA
// to the -1 the detail view expects, so no bogus 100-day estimate is shown.
func TestQbEtaSecondsSanitizesInfinite(t *testing.T) {
	for input, want := range map[int64]int64{0: -1, -5: -1, 8640000: -1, 120: 120} {
		if got := qbEtaSeconds(input); got != want {
			t.Errorf("qbEtaSeconds(%d) = %d, want %d", input, got, want)
		}
	}
}

func TestQbittorrentEngineListMapping(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{
		Hash: "ABCDEF", Name: "movie.mkv", State: "downloading", Progress: 0.42,
		Size: 1000, AmountLeft: 580, DownloadRate: 1024, UploadRate: 512,
		NumSeeds: 3, NumLeechs: 2, SavePath: downloads, RatioLimit: -2, SeedingLimit: -2,
		InfohashV1: "abcdef",
	}})
	views := engine.listNow()
	if len(views) != 1 {
		t.Fatalf("views = %d, want 1", len(views))
	}
	view := views[0]
	if view.Hash != "abcdef" || math.Abs(view.Progress-42) > 0.001 || view.State != "downloading" {
		t.Fatalf("view = %+v", view)
	}
	if view.TotalDone != 420 || view.TotalSize != 1000 {
		t.Fatalf("sizes = %d/%d, want 420/1000", view.TotalDone, view.TotalSize)
	}
	if view.SeedRatio != -1 || view.SeedDays != -1 {
		t.Fatalf("seed limits = %v/%v, want -1/-1 (global)", view.SeedRatio, view.SeedDays)
	}
	if view.SavePath != downloads {
		t.Fatalf("save path = %q, want %q", view.SavePath, downloads)
	}
}

func TestQbittorrentEngineMapsContentPath(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	engine.settings.Mappings = []PathMapping{{Gextto: "/gextto/downloads", Backend: "/data/downloads"}}
	view := engine.toView(qbittorrent.Torrent{
		Hash: "abc", Name: "x", State: "uploading", Progress: 1, Size: 100,
		SavePath: "/data/downloads", ContentPath: "/data/downloads/x",
	})
	if view.SavePath != "/gextto/downloads" || view.ContentPath != "/gextto/downloads/x" {
		t.Fatalf("mapped paths = %q / %q", view.SavePath, view.ContentPath)
	}
}

// TestQbittorrentEngineQueueManagement maps qBittorrent onto Gextto's meaning
// of AutoManaged (owned by the queue): `auto_tmm` manages save paths, not the
// queue, so it must not decide it. A force start is pinned, a stop is not managed.
func TestQbittorrentEngineQueueManagement(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{
		{Hash: "aa", Name: "queued", State: "downloading", Progress: 0.1, Size: 100, SavePath: downloads},
		{Hash: "bb", Name: "forced", State: "forcedDL", ForceStart: true, Progress: 0.1, Size: 100, SavePath: downloads},
		{Hash: "cc", Name: "stopped", State: "pausedDL", AutoManaged: true, Progress: 0.1, Size: 100, SavePath: downloads},
	})
	want := map[string]struct {
		managed, pinned bool
		label           string
	}{
		"aa": {true, false, v2SchedManaged},
		"bb": {false, true, v2SchedPinned},
		"cc": {false, false, v2SchedPaused},
	}
	views := engine.listNow()
	if len(views) != len(want) {
		t.Fatalf("views = %d, want %d", len(views), len(want))
	}
	for _, view := range views {
		w := want[view.Hash]
		if view.AutoManaged != w.managed || view.Pinned != w.pinned || v2AutoManagedLabel(view) != w.label {
			t.Fatalf("%s: managed=%v pinned=%v label=%q, want %+v", view.Hash, view.AutoManaged, view.Pinned, v2AutoManagedLabel(view), w)
		}
	}
}

func TestQbittorrentEnginePauseResumeIdempotent(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "downloading", Progress: 0.1, Size: 100, SavePath: downloads}})
	engine.listNow() // populate the cache

	if ok, err := engine.Pause("abc"); err != nil || !ok {
		t.Fatalf("Pause = %v, %v", ok, err)
	}
	if ok, err := engine.Pause("abc"); err != nil || !ok {
		t.Fatalf("second Pause = %v, %v", ok, err)
	}
	if total := fake.calls["/api/v2/torrents/stop"] + fake.calls["/api/v2/torrents/pause"]; total != 1 {
		t.Fatalf("pause commands = %d, want 1 (idempotent)", total)
	}
	if ok, err := engine.Resume("abc"); err != nil || !ok {
		t.Fatalf("Resume = %v, %v", ok, err)
	}
	if total := fake.calls["/api/v2/torrents/start"] + fake.calls["/api/v2/torrents/resume"]; total != 1 {
		t.Fatalf("resume commands = %d, want 1", total)
	}
}

func TestQbittorrentEnginePropagatesOperationalErrors(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "downloading", Progress: 0.1, Size: 100, SavePath: downloads}})
	engine.listNow()
	fake.mu.Lock()
	for _, path := range []string{
		"/api/v2/torrents/stop", "/api/v2/torrents/start", "/api/v2/torrents/recheck",
		"/api/v2/torrents/delete", "/api/v2/torrents/setLocation", "/api/v2/torrents/setShareLimits",
	} {
		fake.failActions[path] = true
	}
	fake.mu.Unlock()

	if ok, err := engine.Pause("abc"); err == nil || ok {
		t.Fatalf("Pause = %v, %v, want operational error", ok, err)
	}
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "stoppedDL", Progress: 0.1, Size: 100, SavePath: downloads}})
	engine.listNow()
	if ok, err := engine.Resume("abc"); err == nil || ok {
		t.Fatalf("Resume = %v, %v, want operational error", ok, err)
	}
	if ok, err := engine.ForceRecheck("abc"); err == nil || ok {
		t.Fatalf("ForceRecheck = %v, %v, want operational error", ok, err)
	}
	if ok, err := engine.Remove("abc", false); err == nil || ok {
		t.Fatalf("Remove = %v, %v, want operational error", ok, err)
	}
	if ok, err := engine.MoveStorage("abc", filepath.Join(filepath.Dir(downloads), "moved")); err == nil || ok {
		t.Fatalf("MoveStorage = %v, %v, want operational error", ok, err)
	}
	if ok, err := engine.SetLimits("abc", nil, nil, floatPtr(1.5), nil); err == nil || ok {
		t.Fatalf("SetLimits = %v, %v, want operational error", ok, err)
	}
}

func TestQbittorrentEngineMoveEmitsEvent(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	target := filepath.Join(filepath.Dir(downloads), "moved")
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "uploading", Progress: 1, Size: 100, SavePath: downloads, ContentPath: filepath.Join(downloads, "x")}})
	engine.listNow()

	if ok, err := engine.MoveStorage("abc", target); err != nil || !ok {
		t.Fatalf("MoveStorage = %v, %v", ok, err)
	}
	engine.listNow()
	events := engine.PollEvents()
	found := false
	for _, event := range events {
		if event.Kind == "storage_moved" && event.Hash == "abc" {
			found = event.ContentPath == filepath.Join(target, "x")
		}
	}
	if !found {
		t.Fatalf("storage_moved event not emitted: %+v", events)
	}
}

func TestQbitCompletionVerifiedRequiresCompletedState(t *testing.T) {
	for _, tc := range []struct {
		name string
		view models.TorrentView
		want bool
	}{
		{"uploading", models.TorrentView{State: "seeding", Progress: 100, TotalSize: 10, CompletedAt: 1}, true},
		{"stalled upload", models.TorrentView{State: "stalled", Progress: 100, TotalSize: 10, CompletedAt: 1}, true},
		{"paused upload", models.TorrentView{State: "paused", Progress: 100, TotalSize: 10, CompletedAt: 1}, true},
		{"queued upload", models.TorrentView{State: "queued", Progress: 100, TotalSize: 10, CompletedAt: 1}, true},
		{"checking", models.TorrentView{State: "checking_files", Progress: 100, TotalSize: 10}, false},
		{"moving", models.TorrentView{State: "moving", Progress: 100, TotalSize: 10}, false},
		{"error", models.TorrentView{State: "error", Progress: 100, TotalSize: 10}, false},
		{"downloading", models.TorrentView{State: "downloading", Progress: 100, TotalSize: 10}, false},
		{"incomplete", models.TorrentView{State: "seeding", Progress: 99, TotalSize: 10}, false},
		{"empty", models.TorrentView{State: "seeding", Progress: 100}, false},
		{"reported error", models.TorrentView{State: "seeding", Progress: 100, TotalSize: 10, Error: "failed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := qbitCompletionVerified(tc.view); got != tc.want {
				t.Fatalf("qbitCompletionVerified(%+v) = %v, want %v", tc.view, got, tc.want)
			}
		})
	}
}

func TestQbittorrentEngineCompletionAndMetadataEvents(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	contentPath := filepath.Join(downloads, "x")
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "metaDL", Progress: 0, Size: 0, SavePath: downloads}})
	engine.listNow()

	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "downloading", Progress: 0.5, Size: 100, SavePath: downloads, ContentPath: contentPath}})
	engine.listNow()
	if events := engine.PollEvents(); len(events) != 1 || events[0].Kind != "metadata_received" {
		t.Fatalf("metadata events = %+v", events)
	}

	// qBittorrent can report 100% during checkingUP. That is not a completed
	// state yet and must not reach post-processing.
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "checkingUP", Progress: 1, Size: 100, SavePath: downloads, ContentPath: contentPath}})
	engine.listNow()
	if events := engine.PollEvents(); len(events) != 0 {
		t.Fatalf("unverified completion emitted events: %+v", events)
	}

	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "uploading", Progress: 1, Size: 100, SavePath: downloads, ContentPath: contentPath, CompletedOn: 1}})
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
		t.Fatalf("events = %+v, want torrent_checked + torrent_finished", events)
	}
	if finished.ContentPath != contentPath || finished.SavePath != downloads {
		t.Fatalf("completion paths = %+v", finished)
	}
}

func TestQbittorrentEngineUnreachableKeepsCache(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "downloading", Progress: 0.5, Size: 100, SavePath: downloads}})
	if views := engine.listNow(); len(views) != 1 {
		t.Fatalf("initial views = %d", len(views))
	}
	fake.mu.Lock()
	fake.fail = true
	fake.mu.Unlock()

	views := engine.listNow()
	if len(views) != 1 || views[0].Hash != "abc" {
		t.Fatalf("stale cache lost after outage: %+v", views)
	}
	if stats := engine.SyncStats(); stats["connected"] != false {
		t.Fatalf("connected = %v, want false", stats["connected"])
	}
}

func TestQbittorrentEngineUnsupportedCapabilities(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	if _, err := engine.WebSeeds("abc", "http://x", false); !isCapabilityUnavailable(err) {
		t.Fatalf("WebSeeds err = %v, want capability unavailable", err)
	}
	if _, err := engine.AssociateStorage("abc", "/x"); !isCapabilityUnavailable(err) {
		t.Fatalf("AssociateStorage err = %v, want capability unavailable", err)
	}
	if _, err := engine.SetMaxConnections("abc", 10); !isCapabilityUnavailable(err) {
		t.Fatalf("SetMaxConnections err = %v, want capability unavailable", err)
	}
}

func isCapabilityUnavailable(err error) bool {
	var target ErrCapabilityUnavailable
	return errors.As(err, &target)
}

func TestQbittorrentEngineInspection(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abc", Name: "x", State: "downloading", Progress: 0.5, Size: 100, SavePath: downloads}})
	files, ok, err := engine.Files("abc")
	if err != nil || !ok || len(files) != 1 || files[0].Path != "movie.mkv" || files[0].Downloaded != 500 {
		t.Fatalf("Files = %+v, %v, %v", files, ok, err)
	}
	peers, ok, err := engine.Peers("abc")
	if err != nil || !ok || len(peers) != 1 || peers[0].Address != "1.2.3.4:6881" {
		t.Fatalf("Peers = %+v, %v, %v", peers, ok, err)
	}
	// Percent like libtorrent, and the connection details.
	if peers[0].Progress != 20 || !peers[0].Utp || !peers[0].Encrypted || !peers[0].Incoming {
		t.Fatalf("peer mapping = %+v", peers[0])
	}
	trackers, ok, err := engine.Trackers("abc")
	if err != nil || !ok || len(trackers) != 1 || !trackers[0].Verified {
		t.Fatalf("Trackers = %+v, %v, %v", trackers, ok, err)
	}
}

func TestQbittorrentEngineAddMagnetDetectsDuplicate(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=x"
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "abcdef0123456789abcdef0123456789abcdef01", Name: "x", Size: 10}})
	if ok, err := engine.Add(magnet, nil); err != nil || ok {
		t.Fatalf("duplicate Add = %v, %v", ok, err)
	}
	if fake.calls["/api/v2/torrents/add"] != 0 {
		t.Fatal("duplicate magnet reached qBittorrent")
	}
}

func TestQbittorrentEngineAddAndLimits(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	engine.settings.dataDir = downloads
	engine.settings.Category = "gextto"
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=x"
	if ok, err := engine.Add(magnet, nil); err != nil || !ok {
		t.Fatalf("Add = %v, %v", ok, err)
	}
	if got := fake.forms["/api/v2/torrents/add"].Get("savepath"); got != downloads {
		t.Fatalf("savepath = %q, want %q", got, downloads)
	}
	if got := fake.forms["/api/v2/torrents/add"].Get("category"); got != "gextto" {
		t.Fatalf("category = %q", got)
	}
	if _, err := engine.SetLimits("abc", int64Ptr(1024), int64Ptr(512), floatPtr(1.5), int64Ptr(2)); err != nil {
		t.Fatalf("SetLimits: %v", err)
	}
	if fake.forms["/api/v2/torrents/setDownloadLimit"].Get("limit") != "1024" {
		t.Fatalf("download limit = %v", fake.forms["/api/v2/torrents/setDownloadLimit"])
	}
	if fake.forms["/api/v2/torrents/setShareLimits"].Get("ratioLimit") != "1.5" {
		t.Fatalf("share limits = %v", fake.forms["/api/v2/torrents/setShareLimits"])
	}
	if fake.forms["/api/v2/torrents/setShareLimits"].Get("seedingTimeLimit") != "2880" {
		t.Fatalf("seeding time = %v", fake.forms["/api/v2/torrents/setShareLimits"])
	}
	// No inactivity rule: the limit is explicitly set back to the global one,
	// because qBittorrent requires the field in every call.
	if got := fake.forms["/api/v2/torrents/setShareLimits"].Get("inactiveSeedingTimeLimit"); got != "-2" {
		t.Fatalf("inactiveSeedingTimeLimit = %q, want -2", got)
	}
	if got := fake.forms["/api/v2/torrents/setShareLimits"].Get("shareLimitAction"); got != "Default" {
		t.Fatalf("shareLimitAction = %q, want Default", got)
	}
	if got := fake.forms["/api/v2/torrents/setShareLimits"].Get("shareLimitsMode"); got != "Default" {
		t.Fatalf("shareLimitsMode = %q, want Default", got)
	}
	engine.cfg.Transfer.SeedRatio = 1.5
	engine.cfg.Transfer.SeedTimeDays = 7
	engine.cfg.Transfer.SeedIdleMinutes = 30
	engine.cfg.Transfer.SeedTimeMinutes = 0
	if ok, err := engine.Add("magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF02&dn=y", engine.cfg); err != nil || !ok {
		t.Fatalf("Add with idle limit = %v, %v", ok, err)
	}
	if got := fake.forms["/api/v2/torrents/add"].Get("inactiveSeedingTimeLimit"); got != "30" {
		t.Fatalf("add inactiveSeedingTimeLimit = %q, want 30", got)
	}
	if _, err := engine.SetLimits("abc", int64Ptr(-1), int64Ptr(-1), floatPtr(1.5), int64Ptr(2)); err != nil {
		t.Fatalf("SetLimits with idle: %v", err)
	}
	if got := fake.forms["/api/v2/torrents/setShareLimits"].Get("inactiveSeedingTimeLimit"); got != "30" {
		t.Fatalf("set inactiveSeedingTimeLimit = %q, want 30", got)
	}
	// An empty mapping means "same namespace": the path is passed unchanged.
	if got := fake.forms["/api/v2/torrents/add"].Get("paused"); got != "" {
		t.Fatalf("unexpected paused = %q", got)
	}
}

func TestQbittorrentEngineReportsSkippedVideoFiles(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	fake.setFiles([]qbittorrent.File{
		{Name: "Show.S01E01.mkv", Size: 1000, Progress: 0, Priority: 0},
		{Name: "Show.S01E01.nfo", Size: 10, Progress: 1, Priority: 1},
	})
	names, supported, err := engine.SkippedVideoFiles("abc")
	if err != nil || !supported || len(names) != 1 || names[0] != "Show.S01E01.mkv" {
		t.Fatalf("SkippedVideoFiles = %v, %v, %v", names, supported, err)
	}
	fake.setFiles([]qbittorrent.File{
		{Name: "Show.S01E01.mkv", Size: 1000, Progress: 1, Priority: 1},
		{Name: "Show.S01E01.srt", Size: 10, Progress: 0, Priority: 0},
	})
	names, supported, err = engine.SkippedVideoFiles("abc")
	if err != nil || !supported || len(names) != 0 {
		t.Fatalf("SkippedVideoFiles with a complete video = %v, %v, %v", names, supported, err)
	}
}

func TestQbittorrentEngineAddTorrentFileUsesMetadataHashBeforeDiff(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	torrentPath := filepath.Join(t.TempDir(), "sample.torrent")
	payload := []byte("d4:infod4:name8:meta.bin12:piece lengthi1048576e6:lengthi10ee")
	if err := os.WriteFile(torrentPath, payload, 0o644); err != nil {
		t.Fatalf("write torrent: %v", err)
	}
	want, ok := utils.TorrentInfoHash(payload)
	if !ok {
		t.Fatal("test torrent has no info hash")
	}
	// An unrelated torrent in the snapshot must not be returned as the hash of
	// the file being added.
	fake.setTorrents([]qbittorrent.Torrent{{Hash: "OTHERHASH", Name: "other", Size: 10}})
	hash, err := engine.AddTorrentFileEx(torrentPath, "/tmp", AddOptions{Sequential: true})
	if err != nil {
		t.Fatalf("AddTorrentFileEx: %v", err)
	}
	if hash == nil || *hash != want {
		t.Fatalf("hash = %v, want %q", hash, want)
	}
	if fake.calls["/api/v2/torrents/add"] != 1 {
		t.Fatalf("add calls = %d, want 1", fake.calls["/api/v2/torrents/add"])
	}

	// The same file is a duplicate: no second add, and no phantom new hash.
	fake.setTorrents([]qbittorrent.Torrent{{Hash: want, Name: "meta.bin", Size: 10}})
	duplicate, err := engine.AddTorrentFileEx(torrentPath, "/tmp", AddOptions{})
	if err != nil || duplicate != nil {
		t.Fatalf("duplicate AddTorrentFileEx = %v, %v", duplicate, err)
	}
	if fake.calls["/api/v2/torrents/add"] != 1 {
		t.Fatalf("duplicate reached qBittorrent: add calls = %d", fake.calls["/api/v2/torrents/add"])
	}
}

func TestQbittorrentEngineAddTorrentFileRejectsMissingInfoHash(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	torrentPath := filepath.Join(t.TempDir(), "invalid.torrent")
	if err := os.WriteFile(torrentPath, []byte("not a torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hash, err := engine.AddTorrentFileEx(torrentPath, "/tmp", AddOptions{}); err == nil || hash != nil {
		t.Fatalf("invalid torrent = %v, %v", hash, err)
	}
	if fake.calls["/api/v2/torrents/add"] != 0 {
		t.Fatal("invalid torrent reached qBittorrent")
	}
}

func TestQbittorrentEngineResolveSavePathMapping(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	engine.settings.Mappings = []PathMapping{{Gextto: "/gextto/downloads", Backend: "/data/downloads"}}
	engine.settings.dataDir = "/gextto"
	savePath, err := engine.resolveSavePath(nil, &Config{DownloadDir: "/gextto/downloads"})
	if err != nil || savePath != "/data/downloads" {
		t.Fatalf("resolveSavePath = %q, %v", savePath, err)
	}
	// A path outside the mapping must be refused, never silently passed on.
	if _, err := engine.resolveSavePath(strptr("/other"), nil); !errors.Is(err, ErrPathMappingMissing) {
		t.Fatalf("expected ErrPathMappingMissing, got %v", err)
	}
	_ = fake
}

func strptr(value string) *string { return &value }

// TestQbittorrentEngineContextHonoursRequestContext documents that the adapter
// always uses its own bounded context (no request cancellation leaks).
func TestQbittorrentEngineContextHonoursRequestContext(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	ctx, cancel := engine.requestContext()
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("request context already done")
	default:
	}
}

func TestQbittorrentEnginePersistsTorrentFile(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{{
		Hash: testStateInfohash, Name: "x", State: "downloading", Progress: 0.5, Size: 100, SavePath: downloads,
	}})
	engine.listNow()
	target := filepath.Join(engine.settings.stateDir, testStateInfohash+".torrent")
	if !fileExists(target) {
		t.Fatalf(".torrent not persisted at %s", target)
	}
	if fake.exports == 0 {
		t.Fatal("export endpoint was not called")
	}
	// A second sync must not re-export.
	before := fake.exports
	engine.listNow()
	if fake.exports != before {
		t.Fatalf("re-exported an existing .torrent: %d -> %d", before, fake.exports)
	}
}

// TestQbittorrentEngineRemoveDropsStateTorrentCopy pins that removing a
// torrent also deletes Gextto's own .torrent copy.
func TestQbittorrentEngineRemoveDropsStateTorrentCopy(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	state := filepath.Join(engine.settings.stateDir, testStateInfohash+".torrent")
	if err := os.MkdirAll(engine.settings.stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("torrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := engine.Remove(testStateInfohash, false); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("the state copy must be removed, stat = %v", err)
	}
}

func TestQbittorrentEngineAdjustQueue(t *testing.T) {
	fake, engine, downloads := newFakeQBEngine(t)
	fake.setTorrents([]qbittorrent.Torrent{
		{Hash: "aaa", Name: "a", State: "downloading", Progress: 0.1, Size: 100, Priority: 1, SavePath: downloads},
		{Hash: "bbb", Name: "b", State: "downloading", Progress: 0.1, Size: 100, Priority: 2, SavePath: downloads},
		{Hash: "ccc", Name: "c", State: "downloading", Progress: 0.1, Size: 100, Priority: 3, SavePath: downloads},
	})
	cfg := DefaultConfig()
	cfg.Transfer.ActiveDownloads = 2

	engine.AdjustQueue(&cfg, 0)
	if total := fake.calls["/api/v2/torrents/stop"] + fake.calls["/api/v2/torrents/pause"]; total != 1 {
		t.Fatalf("pause commands = %d, want 1", total)
	}
	// The highest queue position (ccc) is the one paused.
	if got := fake.forms["/api/v2/torrents/stop"].Get("hashes"); got != "" && got != "ccc" {
		t.Fatalf("paused hashes = %q, want ccc", got)
	}
	// Idempotent: no further pause.
	engine.AdjustQueue(&cfg, 0)
	if total := fake.calls["/api/v2/torrents/stop"] + fake.calls["/api/v2/torrents/pause"]; total != 1 {
		t.Fatalf("pause commands after second call = %d, want 1", total)
	}
	// Free a slot: one of the active torrents becomes a seeder, so ccc must be
	// resumed.
	fake.setTorrents([]qbittorrent.Torrent{
		{Hash: "aaa", Name: "a", State: "uploading", Progress: 1, Size: 100, Priority: 1, SavePath: downloads},
		{Hash: "bbb", Name: "b", State: "downloading", Progress: 0.1, Size: 100, Priority: 2, SavePath: downloads},
		{Hash: "ccc", Name: "c", State: "stoppedDL", Progress: 0.1, Size: 100, Priority: 3, SavePath: downloads},
	})
	engine.listNow()
	engine.AdjustQueue(&cfg, 0)
	if total := fake.calls["/api/v2/torrents/start"] + fake.calls["/api/v2/torrents/resume"]; total != 1 {
		t.Fatalf("resume commands = %d, want 1", total)
	}
}

func TestQbittorrentEngineApplyOptimization(t *testing.T) {
	fake, engine, _ := newFakeQBEngine(t)
	result, err := engine.ApplyOptimization(nil)
	if err != nil {
		t.Fatalf("ApplyOptimization: %v", err)
	}
	if result["backend"] != BackendQbittorrent {
		t.Fatalf("result = %+v", result)
	}
	encoded := fake.forms["/api/v2/app/setPreferences"].Get("json")
	if !strings.Contains(encoded, "disk_cache") {
		t.Fatalf("preferences = %q", encoded)
	}
}

// testStateInfohash is a realistic infohash for the tests that go through the
// state .torrent copy: stateTorrentName accepts only a v1 (40) or v2 (64)
// hexadecimal value, because the name is built from a hash that arrives from
// the API and the engines.
const testStateInfohash = "0123456789abcdef0123456789abcdef01234567"

// The piece map and the session totals come from qBittorrent's own endpoints.
func TestQbittorrentEnginePieceRunsAndTotals(t *testing.T) {
	_, engine, _ := newFakeQBEngine(t)
	runs, found, err := engine.PieceRuns("abc")
	if err != nil || !found || len(runs) != 3 || runs[0].State != "have" || runs[1].State != "downloading" || runs[2].State != "" {
		t.Fatalf("PieceRuns = %+v found=%v err=%v", runs, found, err)
	}
	down, up, err := engine.SessionTotals()
	if err != nil || down != 3000 || up != 1200 {
		t.Fatalf("SessionTotals = %d/%d err=%v", down, up, err)
	}
}
