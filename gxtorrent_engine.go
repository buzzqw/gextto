package gextto

// gxtorrent_engine.go adapts the gx-torrent daemon (cmd/gx-torrent, built on
// the engine) to the TorrentEngine contract.
//
// Unlike qBittorrent, gx-torrent owns its queue: Gextto pushes the slot policy
// (active downloads/seeds, hard cap, slow-torrent handling, dynamic queue,
// global limits) and the daemon starts and stops torrents itself. Gextto keeps
// the stall monitor (park with MarkStalled, probe with Restart, give up), the
// seed policy and the post-processing.
//
// As with qBittorrent:
//   - polling is the source of truth: every List() refreshes the snapshot and
//     diffs the previous one to emit lifecycle events;
//   - an unreachable daemon yields the stale cache and SessionHealthy=false,
//     never an empty list that could be mistaken for removed torrents;
//   - unsupported operations return ErrCapabilityUnavailable.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// minPollInterval floors the sync throttle of both backend adapters. A
// configured poll_interval of 0 means "refresh eagerly", not "never
// throttle": without a floor every List() becomes a full HTTP fetch (the
// 750 ms tick alone would issue well over one request per second per
// monitor). Validation still accepts 0; the effective throttle never drops
// below this floor.
const minPollInterval = 250 * time.Millisecond

// effectivePollInterval returns the throttle a sync path must honour for the
// configured poll interval.
func effectivePollInterval(configured time.Duration) time.Duration {
	if configured < minPollInterval {
		return minPollInterval
	}
	return configured
}

// gxTorrentSettings is the resolved adapter configuration.
type gxTorrentSettings struct {
	BaseURL      string
	Token        string
	Listen       string
	Timeout      time.Duration
	PollInterval time.Duration
	// AnonymousMode, RecheckOnComplete and AnnounceAllInTier are the engine
	// options Gextto passes to the managed daemon. The daemon reads its own
	// settings.json only in standalone, so in managed these flags are the only
	// source.
	AnonymousMode     bool
	RecheckOnComplete bool
	AnnounceAllInTier bool
	Managed           bool
	// SafeMode starts the managed daemon without uTP and holepunching. The
	// supervisor sets it when gx-torrent keeps crashing and no other engine can
	// take over the transfers.
	SafeMode bool
	stateDir string
	dataDir  string
}

func gxTorrentSettingsFromConfig(cfg *Config) (gxTorrentSettings, error) {
	if cfg == nil {
		return gxTorrentSettings{}, fmt.Errorf("gx-torrent configuration is unavailable")
	}
	timeout := 15 * time.Second
	if raw := strings.TrimSpace(cfg.Settings[settingGxtorrentRequestTimeoutSecs]); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 300 {
			return gxTorrentSettings{}, fmt.Errorf("gxtorrent_request_timeout_secs must be between 1 and 300")
		}
		timeout = time.Duration(parsed) * time.Second
	}
	poll := 1500 * time.Millisecond
	if raw := strings.TrimSpace(cfg.Settings[settingGxtorrentPollIntervalMs]); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || (parsed != 0 && (parsed < 250 || parsed > 60000)) {
			return gxTorrentSettings{}, fmt.Errorf("gxtorrent_poll_interval_ms must be between 250 and 60000")
		}
		poll = time.Duration(parsed) * time.Millisecond
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.Settings[settingGxtorrentUrl]), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8890"
	}
	if parsed, err := url.Parse(baseURL); err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return gxTorrentSettings{}, fmt.Errorf("gxtorrent_url must be a complete http(s) URL")
	}
	listen := gxManagedListenSetting(cfg)
	if overrideListen, overrideURL, ok, err := gxListenOverride(); err != nil {
		return gxTorrentSettings{}, err
	} else if ok {
		listen, baseURL = overrideListen, overrideURL
	}
	return gxTorrentSettings{
		BaseURL:           baseURL,
		Token:             strings.TrimSpace(cfg.Settings[settingGxtorrentToken]),
		Listen:            listen,
		Timeout:           timeout,
		PollInterval:      poll,
		AnonymousMode:     settingsBool(cfg, settingGxtorrentAnonymousMode, false),
		RecheckOnComplete: settingsBool(cfg, settingGxtorrentRecheckOnComplete, false),
		AnnounceAllInTier: settingsBool(cfg, settingGxtorrentAnnounceAllInTier, true),
		// Gextto always starts and supervises its own gx-torrent daemon. An
		// external daemon already answering on the URL is used as-is.
		Managed:  true,
		stateDir: cfg.StateDir,
		dataDir:  cfg.DataDir,
	}, nil
}

// gxManagedListenSetting returns the configured listen address for the managed
// daemon. The gx-torrent web page and API are meant to be reachable on the
// whole LAN, so the default is 0.0.0.0:8890; set an explicit loopback address
// to keep the page on this host only.
func gxManagedListenSetting(cfg *Config) string {
	if cfg == nil {
		return "0.0.0.0:8890"
	}
	if listen := strings.TrimSpace(cfg.Settings[settingGxtorrentListen]); listen != "" {
		return listen
	}
	return "0.0.0.0:8890"
}

// gxListenOverrideEnv names a listen address that replaces the managed daemon
// address — both where it listens and the URL used to reach it — for a
// throw-away instance. The UI end2end suite sets it so it starts (and drives)
// its own gx-torrent instead of adopting the daemon of a live installation
// that happens to answer on the default port. It is not a setting: a real
// installation keeps using the settings page.
const gxListenOverrideEnv = "GEXTTO_GXTORRENT_LISTEN"

// gxListenOverride reads the override, when set. Wildcard addresses cannot be
// dialled, so the URL maps them to loopback.
func gxListenOverride() (listen, baseURL string, ok bool, err error) {
	raw := strings.TrimSpace(os.Getenv(gxListenOverrideEnv))
	if raw == "" {
		return "", "", false, nil
	}
	host, port, splitErr := net.SplitHostPort(raw)
	if splitErr != nil || port == "" {
		return "", "", false, fmt.Errorf("%s must be a host:port address", gxListenOverrideEnv)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return raw, "http://" + net.JoinHostPort(host, port), true, nil
}

// gxTorrentEngine is a TorrentEngine backed by the gx-torrent daemon.
type gxTorrentEngine struct {
	settings gxTorrentSettings
	// firstLastDefault adds first_last to every new torrent.
	firstLastDefault atomic.Bool
	client           *http.Client
	cfg              *Config
	// notifier delivers lifecycle notifications (crash, restart, fallback).
	// Optional: nil disables them.
	notifier *Notifier

	processMu      sync.Mutex
	process        *gxManagedProcess
	supervisorStop chan struct{}
	closed         bool
	// replacing: the adopted daemon is being stopped on purpose to start the
	// updated one, so its exit is not a crash.
	replacing bool

	// versionMu guards the daemon version cached for the UI header.
	versionMu sync.Mutex
	version   string
	versionAt time.Time

	// startupMu guards startupNote: what the daemon did at start-up (kept
	// running, replaced), written into the single start line instead of a
	// separate one just before it.
	startupMu   sync.Mutex
	startupNote string

	mu       sync.Mutex
	syncMu   sync.Mutex
	cache    map[string]models.TorrentView
	previous map[string]models.TorrentView
	// sorted is the cache ordered by hash, rebuilt only when cacheVersion moves:
	// every reader used to copy and sort the whole table.
	sorted           []models.TorrentView
	sortedFor        uint64
	cacheVersion     uint64
	events           []models.TorrentEvent
	pendingMoves     map[string]string
	lastSync         time.Time
	lastAttempt      time.Time
	lastErr          string
	connected        bool
	queuePushed      string
	sequentialPushed string
	// torrentFilesOK remembers, per hash, when both `.torrent` copies were
	// last seen on disk, so the poll does not stat them on every tick.
	torrentFilesOK map[string]gxTorrentFilesCheck
}

// gxTorrentFilesCheck is one verified pair of `.torrent` copies: the copy dir
// and torrent name it was checked against and when.
type gxTorrentFilesCheck struct {
	copyDir string
	name    string
	at      time.Time
}

// gxTorrentFilesRecheck is how long a verified pair of `.torrent` copies is
// trusted before the poll looks at the disk again. A copy removed by hand is
// re-exported within this window instead of within one poll.
const gxTorrentFilesRecheck = 5 * time.Minute

var (
	_ TorrentEngine         = (*gxTorrentEngine)(nil)
	_ TorrentEngineIdentity = (*gxTorrentEngine)(nil)
)

// gxEngineTransport carries every request of the adapter to the daemon. The
// default transport keeps only two idle connections per host: the event
// worker, the pages and the API talk to gx-torrent at the same time, so the
// extra connections were closed after each answer and opened again at the
// next one (a new TCP handshake, sockets piling up in TIME_WAIT).
var gxEngineTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 16
	transport.MaxIdleConns = 32
	return transport
}()

// newGxTorrentEngine builds the adapter and, in managed mode, starts the
// daemon. It does not require the daemon to answer: an outage degrades to a
// stale view and the adapter keeps retrying.
func newGxTorrentEngine(cfg *Config, notifier *Notifier) (*gxTorrentEngine, error) {
	settings, err := gxTorrentSettingsFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	engine := &gxTorrentEngine{
		settings:       settings,
		client:         &http.Client{Timeout: settings.Timeout, Transport: gxEngineTransport},
		cfg:            cfg,
		notifier:       notifier,
		supervisorStop: make(chan struct{}),
		cache:          map[string]models.TorrentView{},
		previous:       map[string]models.TorrentView{},
		pendingMoves:   map[string]string{},
	}
	if dir := engine.torrentCopyDir(); dir != "" {
		if renamed := renameHashTorrentCopies(dir); renamed > 0 {
			logging.Info(fmt.Sprintf("🏷️ Renamed %d .torrent copies in %s from their hash to the torrent name", renamed, dir))
		}
	}
	health, alreadyRunning := engine.health()
	if alreadyRunning && health.managedByOther(cfg) {
		// A daemon that carries a fingerprint was started by a Gextto, but not
		// by this one. Adopting it would let this instance reconfigure, restart
		// or stop another installation's engine (the UI end2end suite used to
		// do exactly that with the live daemon). It is not an operator-managed
		// external daemon, which has no fingerprint.
		return nil, fmt.Errorf("gx-torrent %s on %s belongs to another Gextto installation (data %s): not touching it; set gxtorrent_url and gxtorrent_listen to a free address", health.Version, settings.BaseURL, health.DataDir)
	}
	if settings.Managed && (!alreadyRunning || health.ownedBy(cfg)) {
		if alreadyRunning {
			engine.adoptOrReplace(cfg, health)
			engine.processMu.Lock()
			adopted := engine.process != nil
			engine.processMu.Unlock()
			alreadyRunning = adopted
			if adopted {
				go engine.superviseManagedProcess()
			}
		}
		if !alreadyRunning {
			// Fresh start: make sure the IP filter is on disk before the daemon
			// starts. It is refreshed only when the cached file is older than
			// 24h, so a plain restart keeps the list already downloaded.
			gxEnsureIPFilter(cfg, false)
			process, err := startManagedGxTorrent(cfg, settings)
			if err != nil {
				return nil, err
			}
			engine.process = process
			go engine.superviseManagedProcess()
			engine.waitReady(15 * time.Second)
		}
		return engine, nil
	}
	if alreadyRunning {
		// A gx-torrent already runs (e.g. an operator-managed service): make
		// sure the IP filter is on disk and reload it for it too. It is
		// refreshed only when the cached file is older than 24h.
		gxEnsureIPFilter(cfg, false)
		if path := gxIPFilterPath(cfg); path != "" {
			if _, err := engine.LoadIPFilter(path); err != nil {
				logging.Debug("gx-torrent IP filter reload skipped", "error", err.Error())
			}
		}
	}
	return engine, nil
}

// LocalProcessPID reports the managed gx-torrent process, for the header
// metrics. An external daemon (configured by URL) has no local pid.
func (e *gxTorrentEngine) LocalProcessPID() (int, bool) {
	e.processMu.Lock()
	defer e.processMu.Unlock()
	if e.process != nil && e.process.pid > 0 {
		return e.process.pid, true
	}
	return 0, false
}

func (e *gxTorrentEngine) Name() string { return BackendGxTorrent }

func (e *gxTorrentEngine) Capabilities() map[string]bool {
	return capabilitiesFor(BackendGxTorrent)
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

// gxAPIError is a non-2xx answer from the daemon.
type gxAPIError struct {
	Status  int
	Message string
}

func (e gxAPIError) Error() string {
	if e.Status == http.StatusNotFound {
		return "gx-torrent: torrent not found"
	}
	if e.Message != "" {
		return "gx-torrent: " + e.Message
	}
	return fmt.Sprintf("gx-torrent: HTTP %d", e.Status)
}

// Is maps the daemon's sentences onto the named errors of the engine contract,
// so callers test errors.Is instead of matching the wording of one backend.
func (e gxAPIError) Is(target error) bool {
	if target == ErrTorrentMoving {
		return strings.Contains(e.Message, "is being moved")
	}
	return false
}

func (e *gxTorrentEngine) do(method, path string, body io.Reader, contentType string, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), e.settings.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.settings.BaseURL+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if e.settings.Token != "" {
		req.Header.Set("X-Gx-Token", e.settings.Token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var payload struct {
			Error string `json:"error"`
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = json.Unmarshal(data, &payload)
		return gxAPIError{Status: resp.StatusCode, Message: payload.Error}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if raw, ok := out.(*[]byte); ok {
		*raw, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (e *gxTorrentEngine) postForm(path string, form url.Values) error {
	return e.do(http.MethodPost, path, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil)
}

// PortCheck asks the daemon whether its peer port is reachable: it is listening
// and the router forwards it. Only gx-torrent exposes this.
func (e *gxTorrentEngine) PortCheck() (map[string]any, error) {
	var out map[string]any
	if err := e.do(http.MethodGet, "/api/v1/portcheck", nil, "", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ScrapeSwarm asks the daemon's DHT how many peers an info hash has. The
// timeout is its own and short: the answer only refines a decision the queue is
// about to take, so a slow DHT must not hold the cycle. It must outlast the
// daemon's scrape window (3 s): the 2 s it used to wait always gave up before
// the answer came.
// gxScrapeTimeout is how long Gextto waits for one scrape of the daemon.
const gxScrapeTimeout = 4 * time.Second

func (e *gxTorrentEngine) ScrapeSwarm(hash string) (int, int, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if len(hash) != 40 {
		return 0, 0, fmt.Errorf("not an info hash: %q", hash)
	}
	ctx, cancel := context.WithTimeout(context.Background(), gxScrapeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.settings.BaseURL+"/api/v1/scrape?hash="+url.QueryEscape(hash), nil)
	if err != nil {
		return 0, 0, err
	}
	if e.settings.Token != "" {
		req.Header.Set("X-Gx-Token", e.settings.Token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, 0, gxAPIError{Status: resp.StatusCode, Message: "scrape refused"}
	}
	var out struct {
		Seeders int `json:"seeders"`
		Peers   int `json:"peers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, 0, err
	}
	return out.Seeders, out.Peers, nil
}

func (e *gxTorrentEngine) action(hash, action string, form url.Values) error {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return fmt.Errorf("gx-torrent: missing hash")
	}
	if form == nil {
		form = url.Values{}
	}
	return e.postForm("/api/v1/torrents/"+url.PathEscape(hash)+"/"+action, form)
}

// gxHealth is the daemon's /api/v1/health answer.
type gxHealth struct {
	OK          bool   `json:"ok"`
	Version     string `json:"version"`
	Pid         int    `json:"pid"`
	Fingerprint string `json:"fingerprint"`
	DataDir     string `json:"data_dir"`
}

// ownedBy reports whether this daemon is the one Gextto manages for cfg: it
// carries a fingerprint and uses Gextto's own state directory. Any other
// daemon answering on the URL is never adopted or stopped.
func (h gxHealth) ownedBy(cfg *Config) bool {
	if h.Fingerprint == "" || h.DataDir == "" || cfg == nil {
		return false
	}
	return SamePath(h.DataDir, filepath.Join(cfg.DataDir, "gx-torrent"))
}

// managedByOther reports a managed daemon (it carries a fingerprint) that
// belongs to a different data directory: another Gextto installation started
// it. It must never be adopted, stopped or reconfigured by this one.
func (h gxHealth) managedByOther(cfg *Config) bool {
	return h.Fingerprint != "" && h.DataDir != "" && !h.ownedBy(cfg)
}

func (e *gxTorrentEngine) health() (gxHealth, bool) {
	var health gxHealth
	if err := e.do(http.MethodGet, "/api/v1/health", nil, "", &health); err != nil {
		return health, false
	}
	if health.OK && health.Version != "" {
		e.versionMu.Lock()
		e.version, e.versionAt = health.Version, time.Now()
		e.versionMu.Unlock()
	}
	return health, health.OK
}

// gxVersionTTL bounds how long the daemon version shown in the UI header is
// reused before /api/v1/health is asked again (it changes only on restart).
const gxVersionTTL = time.Minute

// DaemonVersion is the gx-core version (1.1.<gx-torrent build>) of the daemon
// in use, as /api/v1/health reports it, cached for gxVersionTTL. Empty while
// the daemon does not answer and nothing was cached yet.
func (e *gxTorrentEngine) DaemonVersion() string {
	e.versionMu.Lock()
	version, fresh := e.version, time.Since(e.versionAt) < gxVersionTTL
	e.versionMu.Unlock()
	if fresh {
		return version
	}
	if health, ok := e.health(); ok && health.Version != "" {
		return health.Version
	}
	e.versionMu.Lock()
	// Retry at most once per TTL while the daemon is down.
	e.versionAt = time.Now()
	e.versionMu.Unlock()
	return version
}

// EngineVersion names the gx-core engine of the gx-torrent daemon for the UI
// header, next to Gextto's own version.
func (e *gxTorrentEngine) EngineVersion() (string, string) {
	return "gx-core", e.DaemonVersion()
}

// adoptOrReplace handles a managed daemon left running by a previous Gextto
// run. Started with the same binary and options, it is adopted as it is: its
// peers, queue and transfers carry on. Otherwise (Gextto or gx-torrent was
// updated, a network option changed) it is stopped so a fresh one starts.
func (e *gxTorrentEngine) adoptOrReplace(cfg *Config, health gxHealth) {
	spec, err := buildManagedGxCommand(cfg, e.settings)
	if err != nil {
		logging.Debug("gx-torrent fingerprint unavailable", "error", err.Error())
		return
	}
	if health.Fingerprint == spec.fingerprint && gxPidAlive(health.Pid) {
		e.process = adoptGxProcess(health.Pid)
		// The start line says it: a separate line before the divider made a
		// restart read as three messages.
		e.setStartupNote(fmt.Sprintf("%s (transfers were not interrupted)", health.Version))
		if gxEnsureIPFilter(cfg, false) {
			if path := gxIPFilterPath(cfg); path != "" {
				if _, err := e.LoadIPFilter(path); err != nil {
					logging.Debug("gx-torrent IP filter reload skipped", "error", err.Error())
				}
			}
		}
		return
	}
	if moving, err := e.movesInProgress(); (moving > 0 || err != nil) && gxPidAlive(health.Pid) {
		// Stopping it now would cut a copy to the library in half: keep the
		// old daemon until its moves are done, then replace it. A daemon that
		// cannot say whether it is moving counts as moving: guessing "no"
		// is the one answer that can break a copy.
		e.process = adoptGxProcess(health.Pid)
		e.setStartupNote(fmt.Sprintf("%s (restarts once its moves in progress finish)", health.Version))
		if err != nil {
			logging.Info(fmt.Sprintf("⏳ gx-torrent %s will restart with its new program or settings once it confirms that no move to the library is in progress", health.Version))
		} else {
			logging.Info(fmt.Sprintf("⏳ gx-torrent %s will restart with its new program or settings once %s to the library %s", health.Version, countLabel(moving, "move", "moves"), pluralWord(moving, "finishes", "finish")))
		}
		go e.replaceWhenIdle(health.Pid, health.Version)
		return
	}
	// The start line says it ("restarted with its new program or settings"):
	// a line of its own before the divider showed the old version and made a
	// restart read as one more message.
	e.setStartupNote("(restarted with its new program or settings)")
	logging.Debug("gx-torrent replaced", "previous version", health.Version)
	gxStopPid(health.Pid)
}

// setStartupNote records what the daemon did at start-up for the start line.
func (e *gxTorrentEngine) setStartupNote(note string) {
	e.startupMu.Lock()
	e.startupNote = note
	e.startupMu.Unlock()
}

// StartupNote reports what the daemon did at start-up, for the start line.
// Empty when this is not the managed gx-torrent engine.
func (e *gxTorrentEngine) StartupNote() string {
	e.startupMu.Lock()
	defer e.startupMu.Unlock()
	return e.startupNote
}

// movesInProgress returns how many storage moves the daemon is running. An
// error means the number is unknown: the caller must not read it as zero.
func (e *gxTorrentEngine) movesInProgress() (int, error) {
	var stats struct {
		Moving int `json:"moving"`
	}
	if err := e.do(http.MethodGet, "/api/v1/stats", nil, "", &stats); err != nil {
		return 0, err
	}
	return stats.Moving, nil
}

// gxReplaceCheckEvery is how often a deferred daemon restart checks the moves.
var gxReplaceCheckEvery = 15 * time.Second

// gxReplaceUnknownLimit bounds how long a deferred restart waits on a daemon
// that keeps failing to report its moves: such a daemon is not answering, and
// waiting for ever would keep an outdated program running indefinitely.
var gxReplaceUnknownLimit = 10 * time.Minute

// replaceWhenIdle stops an outdated adopted daemon once it has no move in
// progress; the supervisor then starts the current one.
func (e *gxTorrentEngine) replaceWhenIdle(pid int, version string) {
	defer recoverGoroutine("gx-torrent deferred restart")
	ticker := time.NewTicker(gxReplaceCheckEvery)
	defer ticker.Stop()
	var unknownSince time.Time
	for {
		select {
		case <-e.supervisorStop:
			return
		case <-ticker.C:
		}
		if !gxPidAlive(pid) {
			return
		}
		moving, err := e.movesInProgress()
		if err != nil {
			if unknownSince.IsZero() {
				unknownSince = time.Now()
			}
			if time.Since(unknownSince) < gxReplaceUnknownLimit {
				continue
			}
			logging.Warn(fmt.Sprintf("gx-torrent %s has not reported its moves for %s: restarting it anyway", version, gxReplaceUnknownLimit), "error", err.Error())
		} else if moving > 0 {
			unknownSince = time.Time{}
			continue
		}
		e.processMu.Lock()
		e.replacing = true
		e.processMu.Unlock()
		logging.Info(fmt.Sprintf("🔄 Moves finished: restarting gx-torrent %s with its new program or settings", version))
		gxStopPid(pid)
		return
	}
}

func (e *gxTorrentEngine) ping() bool {
	var health struct {
		OK bool `json:"ok"`
	}
	return e.do(http.MethodGet, "/api/v1/health", nil, "", &health) == nil && health.OK
}

func (e *gxTorrentEngine) waitReady(limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if e.ping() {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

// ---------------------------------------------------------------------------
// state normalization
// ---------------------------------------------------------------------------

// gxTorrentItem mirrors cmd/gx-torrent torrentInfo.
type gxTorrentItem struct {
	Hash           string  `json:"hash"`
	Name           string  `json:"name"`
	State          string  `json:"state"`
	SavePath       string  `json:"save_path"`
	ContentPath    string  `json:"content_path"`
	Progress       float64 `json:"progress"`
	TotalSize      int64   `json:"total_size"`
	TotalDone      int64   `json:"total_done"`
	DownloadRate   int64   `json:"download_rate"`
	UploadRate     int64   `json:"upload_rate"`
	Downloaded     int64   `json:"downloaded"`
	Uploaded       int64   `json:"uploaded"`
	SeedingSeconds int64   `json:"seeding_seconds"`
	ActiveSeconds  int64   `json:"active_seconds"`
	QueuePosition  int     `json:"queue_position"`
	NumPeers       int     `json:"num_peers"`
	NumSeeds       int     `json:"num_seeds"`
	NumComplete    int     `json:"num_complete"`
	NumIncomplete  int     `json:"num_incomplete"`
	SeedRatio      float64 `json:"seed_ratio"`
	SeedDays       int64   `json:"seed_days"`
	// Per-torrent speed limits in KiB/s (-1 global, 0 unlimited).
	DownloadLimitKib int64 `json:"download_limit_kib"`
	UploadLimitKib   int64 `json:"upload_limit_kib"`
	HasMetadata      bool  `json:"has_metadata"`
	AutoManaged      bool  `json:"auto_managed"`
	Parked           bool  `json:"parked"`
	Pinned           bool  `json:"pinned"`
	// DiskWait is set while the daemon's disk guard holds the download: the
	// folder it writes to has no free space, and it resumes by itself.
	DiskWait       bool   `json:"disk_wait"`
	Error          string `json:"error"`
	CompletedAt    int64  `json:"completed_at"`
	AddedAt        int64  `json:"added_at"`
	CurrentTracker string `json:"current_tracker"`
	TorrentVersion string `json:"torrent_version"`
	// MagnetXTH is the xt topic that names the torrent in a magnet (btmh for a
	// v2-only torrent).
	MagnetXTH string `json:"magnet_xth"`
	// SuperSeeding is BEP 16 super-seeding, a seeding strategy.
	SuperSeeding bool `json:"super_seeding"`
	// Per-torrent peer options (a daemon without them omits the fields).
	BandwidthWeight *int `json:"bandwidth_weight"`
	DHT             bool `json:"dht"`
	PEX             bool `json:"pex"`
	LSD             bool `json:"lsd"`
	// Addresses found per peer source.
	AddrTracker int `json:"addr_tracker"`
	AddrDHT     int `json:"addr_dht"`
	AddrPEX     int `json:"addr_pex"`
	AddrLSD     int `json:"addr_lsd"`
	// Engine statistics shown in the detail general tab.
	ETASeconds      int64 `json:"eta_seconds"`
	Private         bool  `json:"private"`
	FileCount       int   `json:"file_count"`
	PiecesTotal     int   `json:"pieces_total"`
	PiecesHave      int   `json:"pieces_have"`
	PiecesAvailable int   `json:"pieces_available"`
	PiecesChecked   int   `json:"pieces_checked"`
	PieceLength     int64 `json:"piece_length"`
	Wasted          int64 `json:"wasted"`
	Allocated       int64 `json:"allocated"`
	// BEP 38 hints.
	Collections []string `json:"collections,omitempty"`
	Similar     []string `json:"similar,omitempty"`
}

func (e *gxTorrentEngine) toView(item gxTorrentItem, now time.Time) models.TorrentView {
	progress := math.Max(0, math.Min(100, item.Progress))
	view := models.TorrentView{
		Hash:              strings.ToLower(item.Hash),
		Name:              item.Name,
		SavePath:          item.SavePath,
		ContentPath:       item.ContentPath,
		Progress:          progress,
		State:             item.State,
		DownloadRate:      uint64(maxInt64(0, item.DownloadRate)),
		UploadRate:        uint64(maxInt64(0, item.UploadRate)),
		DownloadRateTotal: uint64(maxInt64(0, item.DownloadRate)),
		UploadRateTotal:   uint64(maxInt64(0, item.UploadRate)),
		DownloadLimit:     kibToBytes(item.DownloadLimitKib),
		UploadLimit:       kibToBytes(item.UploadLimitKib),
		AllTimeUpload:     item.Uploaded,
		AllTimeDownload:   item.Downloaded,
		SeedingSeconds:    item.SeedingSeconds,
		ActiveSeconds:     item.ActiveSeconds,
		QueuePosition:     item.QueuePosition,
		NumPeers:          item.NumPeers,
		NumSeeds:          item.NumSeeds,
		AddrTracker:       item.AddrTracker,
		AddrDHT:           item.AddrDHT,
		AddrPEX:           item.AddrPEX,
		AddrLSD:           item.AddrLSD,
		NumConnections:    item.NumPeers,
		NumComplete:       item.NumComplete,
		NumIncomplete:     item.NumIncomplete,
		SeedRatio:         item.SeedRatio,
		SeedDays:          item.SeedDays,
		HasMetadata:       item.HasMetadata,
		AutoManaged:       item.AutoManaged,
		Pinned:            item.Pinned,
		TorrentVersion:    gxTorrentVersion(item.TorrentVersion),
		MagnetXTH:         item.MagnetXTH,
		TotalSize:         item.TotalSize,
		TotalDone:         item.TotalDone,
		IsSeeding:         item.State == "seeding",
		CurrentTracker:    item.CurrentTracker,
		Error:             strings.TrimSpace(item.Error),
		Stalled:           item.State == "stalled",
		DiskWait:          item.DiskWait,
		SuperSeeding:      item.SuperSeeding,
		Collections:       item.Collections,
		Similar:           item.Similar,
		EtaSeconds:        item.ETASeconds,
		Private:           item.Private,
		FileCount:         item.FileCount,
		PiecesTotal:       item.PiecesTotal,
		PiecesHave:        item.PiecesHave,
		PiecesAvailable:   item.PiecesAvailable,
		PiecesChecked:     item.PiecesChecked,
		PieceLength:       item.PieceLength,
		Wasted:            item.Wasted,
		Allocated:         item.Allocated,
		AddedAt:           item.AddedAt,
		CompletedAt:       item.CompletedAt,
	}
	if item.BandwidthWeight != nil {
		view.PeerOptions = true
		view.BandwidthWeight = *item.BandwidthWeight
		view.DHTOn, view.PEXOn, view.LSDOn = item.DHT, item.PEX, item.LSD
	}
	if item.CompletedAt > 0 {
		view.FinishedSeconds = int64(now.Sub(time.Unix(item.CompletedAt, 0)).Seconds())
	}
	view.Diagnosis, _, _ = DiagnoseTorrent(&view)
	return view
}

// gxTorrentVersion normalizes the daemon's torrent version, which reports v1,
// v2 (BEP 52, v2-only) and hybrid (v1+v2). An unknown report falls back to v1.
func gxTorrentVersion(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "v2":
		return "v2"
	case "hybrid":
		return "hybrid"
	default:
		return "v1"
	}
}

// gxHealthCheck probes the daemon health endpoint once. It is used by the
// Health page, so showing whether gx-torrent is up does not depend on the
// adapter's poll state.
func gxHealthCheck(settings gxTorrentSettings) bool {
	timeout := settings.Timeout
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, settings.BaseURL+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	if settings.Token != "" {
		req.Header.Set("X-Gx-Token", settings.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ---------------------------------------------------------------------------
// polling / reconciliation
// ---------------------------------------------------------------------------

// sync refreshes the snapshot (throttled by the poll interval) and emits
// lifecycle events for the transitions since the previous one.
func (e *gxTorrentEngine) sync() error {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	now := time.Now()
	e.mu.Lock()
	if !e.lastAttempt.IsZero() && now.Sub(e.lastAttempt) < effectivePollInterval(e.settings.PollInterval) {
		e.mu.Unlock()
		return nil
	}
	e.lastAttempt = now
	e.mu.Unlock()

	var items []gxTorrentItem
	err := e.do(http.MethodGet, "/api/v1/torrents", nil, "", &items)

	e.mu.Lock()
	if err != nil {
		wasConnected := e.connected
		e.connected = false
		e.lastErr = err.Error()
		e.mu.Unlock()
		if wasConnected {
			logging.Warn("⚠️ gx-torrent stopped answering; Gextto will reconnect as soon as it is available again")
			logging.Debug("gx-torrent sync failed", "url", e.settings.BaseURL, "error", err.Error())
		}
		return err
	}
	reconnected := !e.connected
	e.connected = true
	e.lastErr = ""
	e.lastSync = now

	next := make(map[string]models.TorrentView, len(items))
	for _, item := range items {
		view := e.toView(item, now)
		if view.Hash != "" {
			next[view.Hash] = view
		}
	}
	for hash, view := range next {
		if previous, known := e.previous[hash]; known {
			e.diffLocked(previous, view)
		}
	}
	// A move completes when the reported save path reaches the destination;
	// it fails when the daemon reports the move error.
	for hash, destination := range e.pendingMoves {
		view, ok := next[hash]
		switch {
		case !ok:
			delete(e.pendingMoves, hash)
		case view.State == "moving":
		case SamePath(view.SavePath, destination):
			e.events = append(e.events, models.TorrentEvent{
				Kind: "storage_moved", Hash: hash, Name: view.Name, SavePath: view.SavePath, ContentPath: view.ContentPath,
			})
			delete(e.pendingMoves, hash)
		case strings.HasPrefix(view.Error, "move failed"):
			e.events = append(e.events, models.TorrentEvent{
				Kind: "storage_move_failed", Hash: hash, Name: view.Name, SavePath: view.SavePath, ContentPath: view.ContentPath, Message: view.Error,
			})
			delete(e.pendingMoves, hash)
		}
	}
	e.previous = next
	e.cache = next
	e.cacheVersion++
	var export []string
	if e.settings.stateDir != "" {
		export = e.missingTorrentFilesLocked(next, now)
	}
	e.mu.Unlock()
	if reconnected {
		logging.Debug("gx-torrent reconnected", "url", e.settings.BaseURL)
		e.mu.Lock()
		// Re-push the queue policy: a restarted daemon must not run with a
		// stale value. The speed limits are re-asserted every minute by the
		// policy, which never caches them.
		e.queuePushed = ""
		e.mu.Unlock()
	}
	for _, hash := range export {
		e.ensureTorrentFile(hash)
	}
	return nil
}

// missingTorrentFilesLocked returns the hashes whose Gextto-owned `.torrent`
// or operator copy is missing. A pair already found on disk is trusted for
// gxTorrentFilesRecheck (or until the name or the copy dir changes), so the
// poll costs no file system access per torrent on most ticks.
func (e *gxTorrentEngine) missingTorrentFilesLocked(next map[string]models.TorrentView, now time.Time) []string {
	if e.torrentFilesOK == nil {
		e.torrentFilesOK = map[string]gxTorrentFilesCheck{}
	}
	for hash := range e.torrentFilesOK {
		if _, ok := next[hash]; !ok {
			delete(e.torrentFilesOK, hash)
		}
	}
	copyDir := e.torrentCopyDir()
	var export []string
	for hash, view := range next {
		if !view.HasMetadata {
			continue
		}
		if seen, ok := e.torrentFilesOK[hash]; ok && seen.copyDir == copyDir && seen.name == view.Name && now.Sub(seen.at) < gxTorrentFilesRecheck {
			continue
		}
		stateMissing := !fileExists(filepath.Join(e.settings.stateDir, hash+".torrent"))
		// Also re-export when only the operator's configured copy is
		// missing (e.g. a .torrent left by libtorrent in the state dir).
		copyMissing := copyDir != "" && !fileExists(filepath.Join(copyDir, safeTorrentCopyName(view.Name, hash)+".torrent"))
		if stateMissing || copyMissing {
			delete(e.torrentFilesOK, hash)
			export = append(export, hash)
			continue
		}
		e.torrentFilesOK[hash] = gxTorrentFilesCheck{copyDir: copyDir, name: view.Name, at: now}
	}
	return export
}

// diffLocked turns snapshot transitions into Gextto's lifecycle events.
func (e *gxTorrentEngine) diffLocked(previous, current models.TorrentView) {
	if !previous.HasMetadata && current.HasMetadata {
		e.events = append(e.events, models.TorrentEvent{
			Kind: "metadata_received", Hash: current.Hash, Name: current.Name, SavePath: current.SavePath, ContentPath: current.ContentPath,
		})
	}
	// The daemon stamps CompletedAt only after the completion check. Progress
	// alone can reach 100 while pieces are still being verified.
	if previous.CompletedAt <= 0 && current.CompletedAt > 0 {
		e.events = append(e.events, models.TorrentEvent{
			Kind: "torrent_finished", Hash: current.Hash, Name: current.Name, SavePath: current.SavePath, ContentPath: current.ContentPath,
		})
	}
	if previous.State == "checking_files" && current.State != "checking_files" {
		e.events = append(e.events, models.TorrentEvent{
			Kind: "torrent_checked", Hash: current.Hash, Name: current.Name, SavePath: current.SavePath, ContentPath: current.ContentPath,
		})
	}
	if previous.State != "error" && current.State == "error" {
		e.events = append(e.events, models.TorrentEvent{
			Kind: "torrent_error", Hash: current.Hash, Name: current.Name,
			SavePath: current.SavePath, ContentPath: current.ContentPath, Message: current.Error,
		})
	}
}

// ensureTorrentFile keeps a Gextto-owned .torrent for export and migration.
func (e *gxTorrentEngine) ensureTorrentFile(hash string) {
	target := filepath.Join(e.settings.stateDir, hash+".torrent")
	if fileExists(target) {
		// The Gextto-owned copy already exists (it may predate this engine, e.g.
		// from libtorrent). Still mirror it into the operator's configured copy
		// directory if that one is missing: Gextto's setting must hold for the
		// active engine too.
		e.copyTorrentToConfiguredDir(hash, target)
		return
	}
	var data []byte
	if err := e.do(http.MethodGet, "/api/v1/torrents/"+hash+"/torrent-file", nil, "", &data); err != nil || len(data) == 0 {
		return
	}
	if err := os.MkdirAll(e.settings.stateDir, 0o755); err != nil {
		return
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, target)
	e.copyTorrentToConfiguredDir(hash, target)
}

// torrentCopyDir is the optional folder Gextto keeps the `.torrent` copies in
// (torrent_copy_dir); empty means none.
func (e *gxTorrentEngine) torrentCopyDir() string {
	if e.cfg == nil {
		return ""
	}
	if dir := e.cfg.TorrentCopyDir(); dir != nil {
		return strings.TrimSpace(*dir)
	}
	return ""
}

// copyTorrentToConfiguredDir mirrors a `.torrent` copy into the operator's
// configured folder.
func (e *gxTorrentEngine) copyTorrentToConfiguredDir(hash, source string) {
	dir := e.torrentCopyDir()
	if dir == "" || !fileExists(source) {
		return
	}
	target := filepath.Join(dir, gxTorrentCopyName(source, e.cachedName(hash), hash)+".torrent")
	if fileExists(target) {
		return
	}
	if err := copyFileAtomically(source, target); err != nil {
		logging.Debug("cannot copy gx-torrent .torrent to the configured directory", "error", err.Error())
	}
}

func (e *gxTorrentEngine) cachedName(hash string) string {
	view, ok := e.cachedState(hash)
	if !ok {
		return ""
	}
	return view.Name
}

// gxTorrentCopyName is the recognisable name of a .torrent copy in the
// operator's folder: the torrent name, read from the file when the session does
// not know it yet, the hash as a last resort.
func gxTorrentCopyName(source, name, hash string) string {
	if strings.TrimSpace(name) == "" || strings.EqualFold(strings.TrimSpace(name), hash) {
		if data, err := os.ReadFile(source); err == nil {
			if fromFile, ok := utils.TorrentName(data); ok {
				name = fromFile
			}
		}
	}
	return safeTorrentCopyName(name, hash)
}

// renameHashTorrentCopies gives the copies an older gx-torrent adapter left as
// <hash>.torrent in the operator's folder their torrent name. A copy whose
// named file already exists is a duplicate and is removed.
func renameHashTorrentCopies(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	renamed := 0
	for _, entry := range entries {
		base := strings.TrimSuffix(entry.Name(), ".torrent")
		if entry.IsDir() || base == entry.Name() || !isHexHash(base) {
			continue
		}
		source := filepath.Join(dir, entry.Name())
		named := gxTorrentCopyName(source, "", base)
		if strings.EqualFold(named, base) {
			continue
		}
		target := filepath.Join(dir, named+".torrent")
		if fileExists(target) {
			if sameFileContent(source, target) {
				_ = os.Remove(source)
			}
			continue
		}
		if err := os.Rename(source, target); err == nil {
			renamed++
		}
	}
	return renamed
}

func isHexHash(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, r := range strings.ToLower(value) {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func sameFileContent(a, b string) bool {
	left, errA := os.ReadFile(a)
	right, errB := os.ReadFile(b)
	return errA == nil && errB == nil && bytes.Equal(left, right)
}

// List returns the last snapshot, refreshing it first.
func (e *gxTorrentEngine) List() []models.TorrentView {
	_ = e.sync()
	// sync returns with e.mu released; the snapshot reads the cache and
	// rebuilds the sorted slice when it changed, so it needs the lock like
	// Snapshot does.
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked()
}

// Snapshot returns the last snapshot without asking the daemon: the UI, the
// latency guard and the problems panel read the torrents several times per
// second and must never wait for a poll that is already in flight.
func (e *gxTorrentEngine) Snapshot() []models.TorrentView {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked()
}

// snapshotLocked returns the cached snapshot, already sorted by hash. The
// order is kept in `sorted` and rebuilt only when the cache changes; a
// rebuild publishes a fresh slice and never writes into a published one, so
// it is returned directly (the read-only contract on TorrentSession.List).
// Copying it per call made every 750 ms tick allocate the whole table
// several times over.
func (e *gxTorrentEngine) snapshotLocked() []models.TorrentView {
	if e.sorted == nil || e.sortedFor != e.cacheVersion {
		sorted := make([]models.TorrentView, 0, len(e.cache))
		for _, view := range e.cache {
			sorted = append(sorted, view)
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Hash < sorted[j].Hash })
		e.sorted = sorted
		e.sortedFor = e.cacheVersion
	}
	return e.sorted
}

// PollEvents drains the lifecycle events accumulated by the diffs.
func (e *gxTorrentEngine) PollEvents() []models.TorrentEvent {
	_ = e.sync()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		return nil
	}
	out := e.events
	e.events = nil
	return out
}

// refresh forces the next List to hit the daemon (after a mutation).
func (e *gxTorrentEngine) refresh() {
	e.mu.Lock()
	e.lastAttempt = time.Time{}
	e.mu.Unlock()
}

// SessionHealthy reports whether List is backed by a live snapshot.
func (e *gxTorrentEngine) SessionHealthy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.connected
}

// SyncStats exposes adapter health for the UI/API.
func (e *gxTorrentEngine) SyncStats() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	stats := map[string]any{
		"backend":      BackendGxTorrent,
		"connected":    e.connected,
		"torrents":     len(e.cache),
		"poll_ms":      e.settings.PollInterval.Milliseconds(),
		"pending_move": len(e.pendingMoves),
	}
	if !e.lastSync.IsZero() {
		stats["last_sync"] = e.lastSync.UTC().Format(time.RFC3339)
	}
	if e.lastErr != "" {
		stats["last_error"] = e.lastErr
	}
	e.processMu.Lock()
	stats["managed"] = e.process != nil
	e.processMu.Unlock()
	return stats
}

// Stats returns the daemon's transfer and queue counters.
func (e *gxTorrentEngine) Stats() map[string]any {
	stats := map[string]any{
		"backend":  BackendGxTorrent,
		"dry_run":  false,
		"torrents": len(e.Snapshot()),
	}
	var daemon map[string]any
	if err := e.do(http.MethodGet, "/api/v1/stats", nil, "", &daemon); err != nil {
		stats["session_loaded"] = false
		stats["error"] = err.Error()
		return stats
	}
	stats["session_loaded"] = true
	for key, value := range daemon {
		stats[key] = value
	}
	return stats
}

// ---------------------------------------------------------------------------
// queue and limits
// ---------------------------------------------------------------------------

// gxQueuePolicy translates Gextto's libtorrent queue settings for the daemon.
func gxQueuePolicy(cfg *Config) map[string]any {
	clamp := func(value int64) int {
		if value < 1 {
			return 1
		}
		if value > 10000 {
			return 10000
		}
		return int(value)
	}
	lt := cfg.Transfer
	// gx-torrent's own self-management: dynamic queue and adaptive cache, on by
	// default. Disabling it makes the daemon use static sizing and the manual
	// per-value settings, «Coda dinamica» (torrent_dynamic_queue) included: it
	// used to be ignored, so the dynamic queue could not be kept on by hand.
	auto := settingsBool(cfg, settingGxtorrentAuto, true)
	policy := map[string]any{
		"active_downloads": clamp(lt.ActiveDownloads),
		"active_seeds":     clamp(lt.ActiveSeeds),
		"active_limit":     clamp(lt.ActiveLimit),
		// 0 keeps the magnets on the download slots, as before.
		"active_metadata": max(lt.ActiveMetadata, 0),
		// A LAN peer is asked first, above BEP 40.
		"prefer_local_peers": settingsBool(cfg, settingTorrentPreferLocalPeers, false),
		"dont_count_slow":    lt.DontCountSlowTorrents,
		"dynamic_queue":      auto || lt.DynamicQueue,
		"auto":               auto,
		"dynamic_min":        clamp(lt.DynamicQueueMin),
		"dynamic_max":        clamp(lt.DynamicQueueMax),
		"cache_mb":           gxCacheMB(lt.CacheSize),
		"cache_ttl_secs":     max(lt.CacheExpiry, 10),
		"preallocate":        cfg.TorrentPreallocate(),
		// Default peer cap of every torrent without one of its own (-1 in the
		// settings page = no cap, 0 for the daemon). With conn_auto the daemon
		// sizes the cap from the machine and this value is only the ceiling.
		"max_connections_per_torrent": max(numberSettingInt(cfg.Settings, "torrent_max_connections_per_torrent", -1), 0),
		"conn_auto":                   settingsBool(cfg, settingTorrentConnectionsAuto, true),
	}
	// Disk guard: Gextto's minimum free space also pauses the daemon's running
	// downloads below it. Not set (0) keeps the daemon's own default, so the
	// running downloads stay protected even when the cycle check is off.
	if gib, err := strconv.ParseFloat(strings.TrimSpace(cfg.Settings[settingMinFreeSpaceGb]), 64); err == nil && gib > 0 {
		policy["min_free_mb"] = int64(math.Ceil(gib * 1024))
	}
	// The engine has no single "connections limit": map the global libtorrent limit
	// onto its outgoing dial and incoming accept budgets, keeping the engine's own
	// 4:1 ratio so the total matches what the user configured.
	if dial, accept := gxPeerLimits(lt.ConnectionsLimit); dial > 0 {
		policy["max_peer_dial"] = dial
		policy["max_peer_accept"] = accept
	}
	return policy
}

// gxPeerLimits splits a global connections limit into the engine's outgoing dial and
// incoming accept budgets (the engine defaults are 80 and 20). Zero means unlimited
// and leaves the engine's defaults in place.
func gxPeerLimits(connectionsLimit int64) (dial, accept int) {
	if connectionsLimit <= 0 {
		return 0, 0
	}
	limit := clampPeerLimit(connectionsLimit)
	dial = limit * 4 / 5
	if dial < 1 {
		dial = 1
	}
	accept = limit - dial
	if accept < 1 {
		accept = 1
	}
	return dial, accept
}

// clampPeerLimit bounds a connections limit before narrowing it to int: an
// explicit upper-bound return keeps the conversion from truncating (CodeQL
// go/incorrect-integer-conversion), and MaxInt32*4/5 cannot overflow.
func clampPeerLimit(value int64) int {
	if value > math.MaxInt32 {
		return math.MaxInt32
	}
	if value < 1 {
		return 1
	}
	return int(value)
}

// gxCacheMB converts libtorrent_cache_size (16 KiB blocks, -1 automatic)
// into the daemon's MiB value (-1 automatic: sized from the RAM).
func gxCacheMB(blocks int64) int64 {
	if blocks <= 0 {
		return -1
	}
	return max((blocks*16+1023)/1024, 1)
}

func (e *gxTorrentEngine) pushConfig(values map[string]any, last *string) error {
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	e.mu.Lock()
	unchanged := *last == string(encoded)
	e.mu.Unlock()
	if unchanged {
		return nil
	}
	if err := e.do(http.MethodPost, "/api/v1/config", bytes.NewReader(encoded), "application/json", nil); err != nil {
		return err
	}
	e.mu.Lock()
	*last = string(encoded)
	e.mu.Unlock()
	return nil
}

// pushConfigAlways posts a config patch unconditionally. The speed policy uses
// it: it must re-assert the limits every minute so a value changed behind
// Gextto's back (the daemon's own optimizer, a manual change on its page, a
// session restart that reloaded a stale value) is corrected, and the
// "unchanged" cache would wrongly skip the re-assertion.
func (e *gxTorrentEngine) pushConfigAlways(values map[string]any) error {
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return e.do(http.MethodPost, "/api/v1/config", bytes.NewReader(encoded), "application/json", nil)
}

// AdjustQueue pushes Gextto's queue policy to the daemon, which applies it
// by itself every few seconds (slots, slow torrents, stall rotation, dynamic
// queue). The push is skipped when nothing changed.
func (e *gxTorrentEngine) AdjustQueue(cfg *Config, effectiveDownloadKib int64) {
	if cfg == nil {
		return
	}
	policy := gxQueuePolicy(cfg)
	if err := e.pushConfig(policy, &e.queuePushed); err != nil {
		logging.Debug("gx-torrent queue policy push failed", "error", err.Error())
	}
	_ = effectiveDownloadKib // the daemon reads the global limit pushed by SetGlobalSpeedLimits
}

// SetGlobalSpeedLimits applies the global limits (KiB/s; 0 = unlimited). It
// pushes every time and never relies on a cache: the caller (the speed policy)
// re-asserts the effective limits every minute, so a value changed behind
// Gextto's back — by the daemon's own optimizer, a manual edit on its page or a
// session restart that reloaded a stale value — is corrected within a minute.
func (e *gxTorrentEngine) SetGlobalSpeedLimits(downloadKib, uploadKib int64) (bool, error) {
	values := map[string]any{}
	if downloadKib >= 0 {
		values["speed_limit_download"] = downloadKib
	}
	if uploadKib >= 0 {
		values["speed_limit_upload"] = uploadKib
	}
	if len(values) == 0 {
		return true, nil
	}
	if err := e.pushConfigAlways(values); err != nil {
		return false, err
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// control operations
// ---------------------------------------------------------------------------

func (e *gxTorrentEngine) cachedState(hash string) (models.TorrentView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	view, ok := e.cache[strings.ToLower(strings.TrimSpace(hash))]
	return view, ok
}

func (e *gxTorrentEngine) updateCached(hash string, update func(*models.TorrentView)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	hash = strings.ToLower(strings.TrimSpace(hash))
	if view, ok := e.cache[hash]; ok {
		update(&view)
		e.cache[hash] = view
		// The sorted copy is rebuilt from cacheVersion: without this bump the
		// next read (the panel that just saved, the API) would still answer
		// with the values from before the change.
		e.cacheVersion++
	}
}

func (e *gxTorrentEngine) Pause(hash string) (bool, error) {
	if view, ok := e.cachedState(hash); ok && view.State == "paused" && !view.AutoManaged {
		return true, nil
	}
	if err := e.action(hash, "pause", nil); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) {
		view.State = "paused"
		view.AutoManaged = false
	})
	e.refresh()
	return true, nil
}

// Resume hands the torrent back to the daemon's queue: it starts at once
// when a slot is free, otherwise it waits its turn.
func (e *gxTorrentEngine) Resume(hash string) (bool, error) {
	if err := e.action(hash, "resume", nil); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) {
		view.AutoManaged = true
		view.Stalled = false
		if view.State == "stalled" {
			view.State = "paused"
		}
	})
	e.refresh()
	return true, nil
}

// Restart is the stall probe: the daemon runs the torrent outside the queue
// for a probe window and announces it again.
func (e *gxTorrentEngine) Restart(hash string) (bool, error) {
	if err := e.action(hash, "restart", nil); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) {
		view.Stalled = false
		if view.Progress >= 100 {
			view.State = "seeding"
		} else {
			view.State = "downloading"
		}
	})
	e.refresh()
	return true, nil
}

func (e *gxTorrentEngine) Reannounce(hash string) (bool, error) {
	if err := e.action(hash, "reannounce", nil); err != nil {
		return false, err
	}
	return true, nil
}

func (e *gxTorrentEngine) ForceRecheck(hash string) (bool, error) {
	if err := e.action(hash, "verify", nil); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) { view.State = "checking_files" })
	e.refresh()
	return true, nil
}

// MarkStalled parks the torrent in the daemon: stopped, out of the queue, and
// reported as "stalled" until Gextto probes or clears it.
func (e *gxTorrentEngine) MarkStalled(hash string) (bool, error) {
	if err := e.action(hash, "park", nil); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) {
		view.State = "stalled"
		view.Stalled = true
	})
	e.refresh()
	return true, nil
}

// ClearStalled returns a parked torrent to the queue.
func (e *gxTorrentEngine) ClearStalled(hash string) {
	if err := e.action(hash, "unpark", nil); err != nil && !torrentNotFoundError(err) {
		logging.Debug("gx-torrent unpark failed", "hash", hash, "error", err.Error())
		return
	}
	e.refresh()
}

// Remove drops the torrent. The daemon never deletes the payload unless
// deleteFiles is set, and then only the torrent's own file or folder.
func (e *gxTorrentEngine) Remove(hash string, deleteFiles bool) (bool, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return false, nil
	}
	path := "/api/v1/torrents/" + url.PathEscape(hash)
	if deleteFiles {
		path += "?delete_files=1"
	}
	if err := e.do(http.MethodDelete, path, nil, "", nil); err != nil {
		return false, err
	}
	e.mu.Lock()
	delete(e.cache, hash)
	delete(e.previous, hash)
	delete(e.pendingMoves, hash)
	e.mu.Unlock()
	e.refresh()
	// After the refresh, so a daemon that still lists the torrent for one tick
	// cannot make the re-export put the copy back.
	dropStateTorrentFile(e.settings.stateDir, hash)
	return true, nil
}

// MoveStorage asks the daemon to relocate the payload. The move runs in the
// background; storage_moved is emitted once the reported path matches.
func (e *gxTorrentEngine) MoveStorage(hash, destination string) (bool, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" || strings.TrimSpace(destination) == "" {
		return false, nil
	}
	if view, ok := e.cachedState(hash); ok && SamePath(view.SavePath, destination) {
		return false, nil
	}
	e.mu.Lock()
	pending, moving := e.pendingMoves[hash]
	e.mu.Unlock()
	if moving && SamePath(pending, destination) {
		// The same move is already running (the metadata handler and the RAM
		// disk reconciliation can both ask for it): same answer as the daemon.
		return false, errors.New("gx-torrent: the torrent is already being moved")
	}
	if err := e.action(hash, "move", url.Values{"destination": {destination}}); err != nil {
		return false, err
	}
	e.mu.Lock()
	e.pendingMoves[hash] = destination
	e.mu.Unlock()
	e.refresh()
	return true, nil
}

// AssociateStorage points the torrent at data already in destination and
// verifies it there, without moving files.
func (e *gxTorrentEngine) AssociateStorage(hash, destination string) (bool, error) {
	if strings.TrimSpace(destination) == "" {
		return false, nil
	}
	if err := e.action(hash, "associate", url.Values{"destination": {destination}}); err != nil {
		return false, err
	}
	e.refresh()
	return true, nil
}

// MovingStorage returns the torrents the daemon is moving right now, as hash
// -> name; ok is false when the daemon cannot be reached. Gextto uses it to
// wait for a long copy to the NAS instead of re-issuing the move.
func (e *gxTorrentEngine) MovingStorage() (map[string]string, bool) {
	if e.sync() != nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	moving := map[string]string{}
	for hash, view := range e.cache {
		if view.State == "moving" {
			moving[strings.ToLower(hash)] = view.Name
		}
	}
	return moving, true
}

func (e *gxTorrentEngine) RamdiskUncommittedBytes(ramdisk string, excludeHash string) uint64 {
	var total uint64
	views := e.List()
	e.mu.Lock()
	leaving := map[string]bool{}
	incoming := map[string]bool{}
	for hash, destination := range e.pendingMoves {
		if PathOnRamdisk(destination, ramdisk) {
			incoming[strings.ToLower(hash)] = true
		} else {
			leaving[strings.ToLower(hash)] = true
		}
	}
	e.mu.Unlock()
	for _, view := range views {
		if strings.EqualFold(view.Hash, excludeHash) {
			continue
		}
		if PathOnRamdisk(view.SavePath, ramdisk) {
			// A torrent already being moved off the RAM disk reserves nothing
			// there: counting it would push other downloads off as well.
			if view.State == "moving" || leaving[strings.ToLower(view.Hash)] {
				continue
			}
			total += RamdiskPendingBytes(view)
			continue
		}
		// A move onto the RAM disk still in flight: the save path reaches
		// the RAM disk only when the copy ends, but the whole payload is
		// already reserved there. Not counting it admitted a second
		// download on top and the copy died with "no space left".
		if incoming[strings.ToLower(view.Hash)] && view.TotalSize > 0 {
			total += uint64(view.TotalSize)
		}
	}
	return total
}

// ---------------------------------------------------------------------------
// inspection
// ---------------------------------------------------------------------------

func (e *gxTorrentEngine) Files(hash string) ([]models.FileView, bool, error) {
	var files []struct {
		Path       string `json:"path"`
		Size       int64  `json:"size"`
		Downloaded int64  `json:"downloaded"`
		Priority   int    `json:"priority"`
	}
	if err := e.do(http.MethodGet, "/api/v1/torrents/"+url.PathEscape(strings.ToLower(hash))+"/files", nil, "", &files); err != nil {
		return nil, false, err
	}
	out := make([]models.FileView, 0, len(files))
	for _, file := range files {
		out = append(out, models.FileView{Path: file.Path, Size: file.Size, Downloaded: file.Downloaded, Priority: file.Priority})
	}
	return out, true, nil
}

func (e *gxTorrentEngine) Peers(hash string) ([]models.PeerView, bool, error) {
	var peers []struct {
		Address      string  `json:"address"`
		Client       string  `json:"client"`
		DownloadRate int64   `json:"download_rate"`
		UploadRate   int64   `json:"upload_rate"`
		Incoming     bool    `json:"incoming"`
		Encrypted    bool    `json:"encrypted"`
		UTP          bool    `json:"utp"`
		Progress     float64 `json:"progress"`
		Seed         bool    `json:"seed"`
		Country      string  `json:"country"`
		Downloaded   int64   `json:"downloaded"`
		Uploaded     int64   `json:"uploaded"`
	}
	if err := e.do(http.MethodGet, "/api/v1/torrents/"+url.PathEscape(strings.ToLower(hash))+"/peers", nil, "", &peers); err != nil {
		return nil, false, err
	}
	out := make([]models.PeerView, 0, len(peers))
	for _, peer := range peers {
		out = append(out, models.PeerView{
			Address:       peer.Address,
			Client:        peer.Client,
			DownloadRate:  uint64(maxInt64(0, peer.DownloadRate)),
			UploadRate:    uint64(maxInt64(0, peer.UploadRate)),
			Incoming:      peer.Incoming,
			Encrypted:     peer.Encrypted,
			Utp:           peer.UTP,
			Progress:      peer.Progress,
			Seed:          peer.Seed,
			Country:       peer.Country,
			TotalDownload: peer.Downloaded,
			TotalUpload:   peer.Uploaded,
		})
	}
	return out, true, nil
}

func (e *gxTorrentEngine) Trackers(hash string) ([]models.TrackerView, bool, error) {
	var trackers []struct {
		URL          string `json:"url"`
		Status       string `json:"status"`
		Seeders      int    `json:"seeders"`
		Leechers     int    `json:"leechers"`
		Message      string `json:"message"`
		NextAnnounce int    `json:"next_announce"`
		Waiting      bool   `json:"waiting"`
		LastMs       int64  `json:"last_ms"`
		MedianMs     int64  `json:"median_ms"`
	}
	if err := e.do(http.MethodGet, "/api/v1/torrents/"+url.PathEscape(strings.ToLower(hash))+"/trackers", nil, "", &trackers); err != nil {
		return nil, false, err
	}
	out := make([]models.TrackerView, 0, len(trackers))
	for _, tracker := range trackers {
		view := models.TrackerView{
			URL:              tracker.URL,
			Message:          tracker.Message,
			NextAnnounce:     tracker.NextAnnounce,
			Verified:         tracker.Status == "working",
			ScrapeComplete:   tracker.Seeders,
			ScrapeIncomplete: tracker.Leechers,
			Waiting:          tracker.Waiting,
			LastAnnounceMs:   tracker.LastMs,
			MedianAnnounceMs: tracker.MedianMs,
		}
		if tracker.Status == "not_working" {
			view.Fails = 1
		}
		out = append(out, view)
	}
	return out, true, nil
}

// PieceRuns returns the piece states of a torrent as compact runs, for the
// Gextto piece-diagnostics view. Run End is inclusive (the
// daemon side).
func (e *gxTorrentEngine) PieceRuns(hash string) ([]TorrentPieceRun, bool, error) {
	runs, _, found, err := e.PieceMap(hash)
	return runs, found, err
}

// PieceMap returns the piece runs and, when the daemon knows the connected
// peers' pieces, how many of them hold the pieces still needed.
func (e *gxTorrentEngine) PieceMap(hash string) ([]TorrentPieceRun, *TorrentPieceAvailability, bool, error) {
	var payload struct {
		Runs []struct {
			Begin int    `json:"begin"`
			End   int    `json:"end"`
			State string `json:"state"`
		} `json:"runs"`
		Availability []int `json:"availability"`
		Missing      int   `json:"availability_missing"`
		Most         int   `json:"availability_most"`
	}
	if err := e.do(http.MethodGet, "/api/v1/torrents/"+url.PathEscape(strings.ToLower(hash))+"/pieces", nil, "", &payload); err != nil {
		var apiErr gxAPIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	runs := make([]TorrentPieceRun, 0, len(payload.Runs))
	for _, run := range payload.Runs {
		runs = append(runs, TorrentPieceRun{Begin: run.Begin, End: run.End, State: run.State})
	}
	var avail *TorrentPieceAvailability
	if len(payload.Availability) > 0 {
		avail = &TorrentPieceAvailability{Cells: payload.Availability, Missing: payload.Missing, Most: payload.Most}
	}
	return runs, avail, true, nil
}

// SetFilePriorities applies one priority per file on the libtorrent/qBittorrent
// 0..7 scale: 0 = skip, 1..4 = normal, 5..7 = high (downloaded before the
// rest). Skipped files stay out of the save path; changing which files are
// skipped briefly restarts the torrent, while changing only the levels is
// applied to the running torrent.
func (e *gxTorrentEngine) SetFilePriorities(hash string, priorities []int32) (bool, error) {
	if len(priorities) == 0 {
		return false, nil
	}
	values := make([]string, len(priorities))
	for i, priority := range priorities {
		values[i] = strconv.Itoa(int(priority))
	}
	if err := e.action(hash, "file-priorities", url.Values{"priorities": {strings.Join(values, ",")}}); err != nil {
		return false, err
	}
	e.refresh()
	return true, nil
}

// SetTrackers replaces the torrent's tracker list (an empty list removes every
// tracker).
func (e *gxTorrentEngine) SetTrackers(hash string, trackers []TrackerEntry) (bool, error) {
	var urls []string
	seen := map[string]struct{}{}
	for _, tracker := range trackers {
		value := strings.TrimSpace(tracker.URL)
		if value == "" {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		urls = append(urls, value)
	}
	if err := e.action(hash, "set-trackers", url.Values{"urls": {strings.Join(urls, "\n")}}); err != nil {
		return false, err
	}
	return true, nil
}

// WebSeeds adds or removes web seed URLs (one per line) at runtime.
func (e *gxTorrentEngine) WebSeeds(hash, urls string, remove bool) (bool, error) {
	form := url.Values{"urls": {urls}}
	if remove {
		form.Set("remove", "1")
	}
	if err := e.action(hash, "webseeds", form); err != nil {
		return false, err
	}
	return true, nil
}

// SetLimits stores the per-torrent seed policy and speed limits. The engine's limits
// are in KiB/s: -1 inherits the global, 0 is unlimited.
func (e *gxTorrentEngine) SetLimits(hash string, downloadLimit, uploadLimit *int64, seedRatio *float64, seedDays *int64) (bool, error) {
	// Only what the caller names travels to the daemon: an omitted field keeps
	// its stored value instead of falling back to the global one.
	form := url.Values{}
	if downloadLimit != nil {
		form.Set("download_limit", strconv.FormatInt(bytesToKib(*downloadLimit), 10))
	}
	if uploadLimit != nil {
		form.Set("upload_limit", strconv.FormatInt(bytesToKib(*uploadLimit), 10))
	}
	if seedRatio != nil {
		form.Set("seed_ratio", strconv.FormatFloat(*seedRatio, 'f', -1, 64))
	}
	if seedDays != nil {
		form.Set("seed_days", strconv.FormatInt(*seedDays, 10))
	}
	if err := e.action(hash, "seed-limits", form); err != nil {
		return false, err
	}
	e.updateCached(hash, func(view *models.TorrentView) {
		if downloadLimit != nil {
			view.DownloadLimit = *downloadLimit
		}
		if uploadLimit != nil {
			view.UploadLimit = *uploadLimit
		}
		if seedRatio != nil {
			view.SeedRatio = *seedRatio
		}
		if seedDays != nil {
			view.SeedDays = *seedDays
		}
	})
	e.refresh()
	return true, nil
}

// bytesToKib maps a Gextto per-torrent limit in bytes to the engine's KiB/s:
// negative inherits the global, zero is unlimited, a positive value is
// rounded up to at least 1 KiB.
func bytesToKib(value int64) int64 {
	switch {
	case value < 0:
		return -1
	case value == 0:
		return 0
	default:
		kib := value / 1024
		if kib < 1 {
			kib = 1
		}
		return kib
	}
}

// kibToBytes is the reverse of bytesToKib for the list view.
func kibToBytes(kib int64) int64 {
	if kib <= 0 {
		return kib
	}
	return kib * 1024
}

// SetMaxConnections caps the established peers of this torrent:
// 0 unlimited, -1 restores the session default.
func (e *gxTorrentEngine) SetMaxConnections(hash string, value int) (bool, error) {
	return e.setConnLimit(hash, "max_connections", value)
}

// SetMaxUploads sets the upload slots of this torrent: 0 unchokes
// every interested peer, -1 restores the session default.
func (e *gxTorrentEngine) SetMaxUploads(hash string, value int) (bool, error) {
	return e.setConnLimit(hash, "max_uploads", value)
}

func (e *gxTorrentEngine) setConnLimit(hash, field string, value int) (bool, error) {
	if err := e.action(hash, "conn-limits", url.Values{field: {strconv.Itoa(value)}}); err != nil {
		return false, err
	}
	return true, nil
}

// MergeExternal asks gx-torrent to adopt, from a file outside its session,
// the verified pieces of file fileIndex of the torrent (the same file
// downloaded by aMule, for one).
func (e *gxTorrentEngine) MergeExternal(hash string, fileIndex int, path string) (bool, error) {
	values := url.Values{"file_index": {strconv.Itoa(fileIndex)}, "path": {path}}
	if err := e.action(hash, "external-merge", values); err != nil {
		return false, err
	}
	return true, nil
}

// SetPeerOptions sets the torrent's share of a limited line (percent, 100 =
// normal, 10..1000) and turns DHT, PEX and LSD on or off for it alone.
func (e *gxTorrentEngine) SetPeerOptions(hash string, weight int, dht, pex, lsd bool) (bool, error) {
	flag := func(on bool) string {
		if on {
			return "1"
		}
		return "0"
	}
	values := url.Values{
		"bandwidth_weight": {strconv.Itoa(weight)},
		"dht":              {flag(dht)},
		"pex":              {flag(pex)},
		"lsd":              {flag(lsd)},
	}
	if err := e.action(hash, "peer-options", values); err != nil {
		return false, err
	}
	return true, nil
}

// SetSuperSeeding toggles BEP 16 super-seeding on this torrent:
// while seeding it advertises one piece at a time so the swarm spreads the data.
// It is a seeding strategy: it does not touch the queue, the seed policy or the
// bandwidth limits.
func (e *gxTorrentEngine) SetSuperSeeding(hash string, enabled bool) (bool, error) {
	value := "0"
	if enabled {
		value = "1"
	}
	if err := e.action(hash, "super-seeding", url.Values{"enabled": {value}}); err != nil {
		return false, err
	}
	return true, nil
}

// SetPin forces a torrent to run outside the queue; an empty hash unpins all.
func (e *gxTorrentEngine) SetPin(hash string, pinned bool) (bool, error) {
	if strings.TrimSpace(hash) == "" {
		if pinned {
			return false, nil
		}
		if err := e.postForm("/api/v1/pins/clear", url.Values{}); err != nil {
			return false, err
		}
		return true, nil
	}
	value := "0"
	if pinned {
		value = "1"
	}
	if err := e.action(hash, "pin", url.Values{"pinned": {value}}); err != nil {
		return false, err
	}
	e.refresh()
	return true, nil
}

// SetSequential enables or disables sequential download for torrents added
// afterwards. The engine fixes the piece order when a torrent is added, so already
// running torrents are not changed.
func (e *gxTorrentEngine) SetSequential(enabled bool) (bool, error) {
	if err := e.pushConfig(map[string]any{"sequential": enabled}, &e.sequentialPushed); err != nil {
		return false, err
	}
	return true, nil
}

// SetFirstLastDefault implements TorrentEngine.
func (e *gxTorrentEngine) SetFirstLastDefault(enabled bool) {
	e.firstLastDefault.Store(enabled)
}

// TorrentFilePath returns the .torrent copy Gextto keeps for the hash.
func (e *gxTorrentEngine) TorrentFilePath(hash string) (string, bool) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return "", false
	}
	for _, dir := range []string{e.settings.stateDir, e.settings.dataDir, e.torrentCopyDir()} {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, hash+".torrent")
		if fileExists(path) {
			return path, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// add
// ---------------------------------------------------------------------------

func (e *gxTorrentEngine) resolveSavePath(preferredPath *string, cfg *Config) string {
	// Delegate to the shared helper so gx-torrent stages downloads the same way
	// as the other engines: an explicit valid path wins, otherwise the configured
	// temp/incomplete dir, then the final download dir. The RAM disk is never an
	// implicit default (an unknown-size add must not start on the tmpfs).
	use := cfg
	if use == nil {
		use = e.cfg
	}
	if use == nil {
		return ""
	}
	return resolveSavePath(preferredPath, use)
}

func gxAddForm(savePath string, options AddOptions) url.Values {
	form := url.Values{}
	if savePath != "" {
		if absolute, err := filepath.Abs(savePath); err == nil {
			savePath = absolute
		}
		form.Set("destination", savePath)
	}
	if options.Paused || options.StopWhenReady {
		form.Set("paused", "1")
	}
	if options.QueueTop {
		form.Set("top", "1")
	}
	if options.Sequential {
		form.Set("sequential", "1")
	}
	if options.FirstLast {
		form.Set("first_last", "1")
	}
	if options.StopAtMetadata {
		form.Set("stop_at_metadata", "1")
	}
	if options.SeedMode {
		// Seed mode: gx-torrent trusts the data and checks each piece the
		// first time it is uploaded.
		form.Set("seed_mode", "1")
	}
	return form
}

func (e *gxTorrentEngine) Add(magnet string, cfg *Config) (bool, error) {
	return e.AddWithOptions(magnet, cfg, nil, AddOptions{})
}

func (e *gxTorrentEngine) AddWithPath(magnet string, cfg *Config, preferredPath *string) (bool, error) {
	return e.AddWithOptions(magnet, cfg, preferredPath, AddOptions{})
}

// AddWithOptions adds a magnet. It returns false when the torrent is already in
// the session.
func (e *gxTorrentEngine) AddWithOptions(magnet string, cfg *Config, preferredPath *string, options AddOptions) (bool, error) {
	if strings.TrimSpace(magnet) == "" {
		return false, nil
	}
	options.FirstLast = options.FirstLast || e.firstLastDefault.Load()
	form := gxAddForm(e.resolveSavePath(preferredPath, cfg), options)
	form.Set("magnet", magnet)
	var result struct {
		Hash     string `json:"hash"`
		Existing bool   `json:"existing"`
	}
	if err := e.do(http.MethodPost, "/api/v1/add", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", &result); err != nil {
		return false, err
	}
	e.refresh()
	return !result.Existing, nil
}

func (e *gxTorrentEngine) AddFileWithPath(torrentPath string, cfg *Config, preferredPath *string) (bool, error) {
	hash, err := e.AddTorrentFileWithOptions(torrentPath, cfg, preferredPath, AddOptions{})
	if err != nil {
		return false, err
	}
	return hash != nil, nil
}

func (e *gxTorrentEngine) AddTorrentFile(torrentPath, savePath string) (*string, error) {
	return e.AddTorrentFileWithOptions(torrentPath, nil, &savePath, AddOptions{})
}

func (e *gxTorrentEngine) AddTorrentFileEx(torrentPath, savePath string, options AddOptions) (*string, error) {
	return e.AddTorrentFileWithOptions(torrentPath, nil, &savePath, options)
}

func (e *gxTorrentEngine) AddTorrentFileWithOptions(torrentPath string, cfg *Config, preferredPath *string, options AddOptions) (*string, error) {
	data, err := os.ReadFile(torrentPath)
	if err != nil {
		return nil, fmt.Errorf("torrent file not readable: %w", err)
	}
	options.FirstLast = options.FirstLast || e.firstLastDefault.Load()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	for key, values := range gxAddForm(e.resolveSavePath(preferredPath, cfg), options) {
		for _, value := range values {
			if err := writer.WriteField(key, value); err != nil {
				return nil, err
			}
		}
	}
	part, err := writer.CreateFormFile("torrent", filepath.Base(torrentPath))
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	var result struct {
		Hash string `json:"hash"`
	}
	if err := e.do(http.MethodPost, "/api/v1/add-file", body, writer.FormDataContentType(), &result); err != nil {
		return nil, err
	}
	hash := strings.ToLower(strings.TrimSpace(result.Hash))
	if hash == "" {
		if fromFile, ok := utils.TorrentInfoHash(data); ok {
			hash = strings.ToLower(fromFile)
		}
	}
	if hash == "" {
		return nil, errors.New("gx-torrent did not return the info hash")
	}
	e.persistTorrentCopy(hash, torrentPath)
	e.refresh()
	return &hash, nil
}

// persistTorrentCopy keeps a Gextto-owned copy of the .torrent for export,
// migration and the configured copy directory.
func (e *gxTorrentEngine) persistTorrentCopy(hash, source string) {
	dir := e.settings.stateDir
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			logging.Debug("cannot create gx-torrent state directory", "error", err.Error())
		} else {
			target := filepath.Join(dir, hash+".torrent")
			if err := copyFileAtomically(source, target); err != nil {
				logging.Debug("cannot persist gx-torrent .torrent copy", "hash", hash, "error", err.Error())
			} else {
				e.copyTorrentToConfiguredDir(hash, target)
			}
		}
	}
	if copyDir := e.torrentCopyDir(); copyDir != "" && dir == "" {
		_ = copyFileAtomically(source, filepath.Join(copyDir, hash+".torrent"))
	}
}

// ---------------------------------------------------------------------------
// lifecycle
// ---------------------------------------------------------------------------

// Close stops the managed daemon (if Gextto started it).
func (e *gxTorrentEngine) Close() error {
	e.processMu.Lock()
	if !e.closed {
		e.closed = true
		close(e.supervisorStop)
	}
	process := e.process
	e.processMu.Unlock()
	// The daemon outlives Gextto: the next start adopts it when nothing
	// changed, and it stops by itself if Gextto does not come back.
	process.Detach()
	return nil
}

// LoadIPFilter makes the daemon reload a local IP filter file.
func (e *gxTorrentEngine) LoadIPFilter(path string) (int, error) {
	var result struct {
		Rules int `json:"rules"`
	}
	form := url.Values{"path": {path}}
	if err := e.do(http.MethodPost, "/api/v1/ipfilter", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", &result); err != nil {
		return 0, err
	}
	logging.Info(fmt.Sprintf("🛡️ IP filter loaded into gx-torrent: %s from %s", countLabel(result.Rules, "rule", "rules"), path))
	return result.Rules, nil
}

// SessionStats returns the daemon's session counters (GET
// /api/torrents/session-stats). The engine has fewer counters than libtorrent.
func (e *gxTorrentEngine) SessionStats() (map[string]int64, error) {
	var stats struct {
		Session map[string]int64 `json:"session"`
	}
	if err := e.do(http.MethodGet, "/api/v1/stats", nil, "", &stats); err != nil {
		return nil, err
	}
	return gxSessionStats(stats.Session), nil
}

// SessionTotals returns the payload bytes downloaded and uploaded since the
// daemon started, for the head of the Downloads panel.
func (e *gxTorrentEngine) SessionTotals() (int64, int64, error) {
	stats, err := e.SessionStats()
	if err != nil {
		return 0, 0, err
	}
	return stats["net.recv_payload_bytes"], stats["net.sent_payload_bytes"], nil
}

// gxSessionStats maps the daemon's session counters to libtorrent's counter
// names, so /api/torrents/session-stats reads the same whichever engine is
// active, and keeps the gx-torrent-specific counters alongside. Pure, so it is
// easy to test.
func gxSessionStats(session map[string]int64) map[string]int64 {
	out := map[string]int64{
		"net.recv_payload_bytes":       session["bytes_downloaded"],
		"net.sent_payload_bytes":       session["bytes_uploaded"],
		"net.has_incoming_connections": boolToInt(session["peers_incoming_tcp"]+session["peers_incoming_utp"] > 0),
		"peer.num_tcp_peers":           session["peers_tcp"],
		"peer.num_utp_peers":           session["peers_utp"],
		"dht.dht_nodes":                session["dht_nodes"],
		"disk.queued_disk_jobs":        session["disk_queue_depth"],
		"disk.num_read_ops":            session["read_ops_total"],
		"disk.num_write_ops":           session["write_ops_total"],
	}
	for key, value := range session {
		if _, exists := out[key]; !exists {
			out[key] = value
		}
	}
	return out
}

// ApplyOptimization pushes the automatic disk cache and returns the sizes the
// daemon computed from the RAM.
func (e *gxTorrentEngine) ApplyOptimization(cfg *Config) (map[string]any, error) {
	if cfg == nil {
		return nil, fmt.Errorf("configuration unavailable")
	}
	if err := e.pushConfig(gxQueuePolicy(cfg), &e.queuePushed); err != nil {
		return nil, err
	}
	var stats map[string]any
	if err := e.do(http.MethodGet, "/api/v1/stats", nil, "", &stats); err != nil {
		return nil, err
	}
	return map[string]any{
		"backend":        BackendGxTorrent,
		"cache_auto":     stats["cache_auto"],
		"cache_read_mb":  stats["cache_read_mb"],
		"cache_write_mb": stats["cache_write_mb"],
		"preallocate":    stats["preallocate"],
	}, nil
}
