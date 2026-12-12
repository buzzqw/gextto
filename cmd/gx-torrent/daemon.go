package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/auth"
	"github.com/buzzqw/gextto/internal/gxcore/torrent"
	"github.com/buzzqw/gextto/internal/queue"
	"github.com/buzzqw/gextto/internal/settings"
	"github.com/buzzqw/gextto/internal/tvmaze"
)

// diskFree returns the free (available to the user) and total bytes of the
// filesystem holding path. Zeroes when the path cannot be queried. The platform
// detail lives in fsinfo_*.go.
func diskFree(path string) (free, total int64) {
	return diskFreeBytes(path)
}

// Options is the daemon's process configuration (flags and environment).
type Options struct {
	Listen       string
	DataDir      string
	LinkDir      string
	PartsDir     string
	DownloadDir  string
	DBPath       string
	StatePath    string
	Token        string
	AllowedRoots []string
	Network      NetworkOptions
	Debug        bool
	// Mode is how the daemon is run: managed by Gextto or standalone. Gextto's
	// flags win in managed; settings.json is authoritative in standalone.
	Mode Mode
	// Settings is the standalone settings store (nil in managed, where the
	// flags are the only source of truth).
	Settings *settings.Store
	// ClientIdentity and ClientIdentityVersion are the announced BEP 20/10
	// identity (managed mode: Gextto flags; standalone: settings.json wins).
	ClientIdentity        string
	ClientIdentityVersion string
	// AnonymousMode masks the client version from peers and public trackers
	// (managed mode: Gextto flag; standalone: settings.json wins).
	AnonymousMode bool
	// RecheckOnComplete verifies a finished download once before seeding it
	// (managed mode: Gextto flag; standalone: settings.json wins).
	RecheckOnComplete bool
	// AnnounceAllInTier contacts every tracker of a multi-tracker tier
	// (managed mode: Gextto flag; standalone: settings.json wins).
	AnnounceAllInTier bool
	// Fingerprint is reported by /api/v1/health so Gextto can adopt a daemon
	// it started earlier with the same binary and options.
	Fingerprint string
	// GexttoLog is the Gextto log shown in the web page (empty = no tab).
	GexttoLog string
	// IPFilterSource is the IP filter URL or path configured in Gextto.
	IPFilterSource string
	// Lang is the web page language (it, en, de, fr, es, pl; empty or unknown
	// means English). Gextto passes its interface language when it starts the
	// daemon; a ?lang= query overrides it per request.
	Lang string
	// NotifyURL is a webhook posted (JSON) on feed match/error. Empty disables
	// notifications.
	NotifyURL string
	// Mmap serves torrent files from a shared memory mapping (Linux), so piece
	// writes are asynchronous page-cache writes. Experimental/opt-in.
	Mmap bool
	// DLNA is the opt-in DLNA/UPnP media server (dlna.go): enabled, HTTP bind
	// and friendly name. In managed mode Gextto passes them as flags/env; in
	// standalone settings.json overrides them (dlnaEnabled and friends read it).
	DLNAEnabled bool
	DLNAListen  string
	DLNAName    string
	// DLNAFolders are library folders shown beside the torrents (the archive
	// Gextto files into); DLNAExclude are paths inside them never exposed
	// (Gextto's trash).
	DLNAFolders []string
	DLNAExclude []string
	Tick        time.Duration
	ProbeWindow time.Duration
}

// torrentMeta is what gx-torrent knows about a torrent beyond the engine.
type torrentMeta struct {
	ID       string `json:"id"`
	Hash     string `json:"hash"`
	SavePath string `json:"save_path"`
	// PendingMoveDest is the destination of a move that has been asked for
	// but not yet completed: it is persisted before any data moves, so a
	// crash between moving the data and repointing the link can be
	// reconciled at startup (reconcilePendingMoveLocked) instead of leaving
	// the data at the destination with the state still pointing at the
	// source, where a retry would refuse "destination already contains".
	PendingMoveDest string    `json:"pending_move_dest,omitempty"`
	AddedAt         time.Time `json:"added_at"`
	CompletedAt     time.Time `json:"completed_at,omitzero"`
	Pos             int64     `json:"pos"`
	UserPaused      bool      `json:"user_paused,omitempty"`
	Parked          bool      `json:"parked,omitempty"`
	Pinned          bool      `json:"pinned,omitempty"`
	ProbeUntil      time.Time `json:"probe_until,omitzero"`
	// StopAtMetadata pauses a magnet as soon as its metadata arrives.
	StopAtMetadata bool `json:"stop_at_metadata,omitempty"`
	// PayloadChecked is set once the pre-download check has read the file
	// list. Torrents restored from a previous run are trusted as they are: the
	// check is for what arrives from now on.
	PayloadChecked bool `json:"payload_checked,omitempty"`
	// Suspicious lists what the pre-download check found in the file names.
	// A strong sign was added paused, and the person decides whether to go on;
	// a weak one is only shown.
	Suspicious []string `json:"suspicious,omitempty"`
	// Sequential downloads pieces in order (streaming) instead of rarest-first.
	Sequential bool `json:"sequential,omitempty"`
	FirstLast  bool `json:"first_last,omitempty"`
	// SuperSeeding is BEP 16 super-seeding, a seeding strategy.
	SuperSeeding bool `json:"super_seeding,omitempty"`
	// ContentLayout is the qBittorrent content layout chosen at add time
	// (empty = Original): with NoSubfolder the files have no folder of their
	// own in the save path (payload.go).
	ContentLayout string    `json:"content_layout,omitempty"`
	RotatedAt     time.Time `json:"rotated_at,omitzero"`
	SeedRatio     float64   `json:"seed_ratio"`
	SeedDays      int64     `json:"seed_days"`
	// SeedMinutes is the qBittorrent-compatible seeding limit in minutes.
	// A nil value means "use SeedDays" (the frozen v1 contract and the
	// Gextto adapter); 0 is infinite, a positive value is exact minutes.
	SeedMinutes *int64 `json:"seed_minutes,omitempty"`
	// InactiveMinutes is the qBittorrent-compatible per-torrent inactive
	// seeding limit. Nil = use the global setting, -1 = disabled, >0 minutes.
	InactiveMinutes *int64 `json:"inactive_minutes,omitempty"`
	// Per-torrent speed limits in KiB/s: nil = inherit the global
	// limit, 0 = unlimited, >0 = explicit. Pointers so a state file written
	// before these existed still means "inherit".
	DownloadLimitKib *int64 `json:"download_limit_kib,omitempty"`
	UploadLimitKib   *int64 `json:"upload_limit_kib,omitempty"`
	// Per-torrent connection and upload-slot caps: nil = session
	// default, 0 = unlimited, >0 = explicit.
	MaxConnections *int64 `json:"max_connections,omitempty"`
	MaxUploads     *int64 `json:"max_uploads,omitempty"`
	SwarmSeeds     int    `json:"swarm_seeds"`
	SwarmPeers     int    `json:"swarm_peers"`
	// DoneBytes is the last verified amount, reported while the engine cannot
	// compute it (a stopped torrent has no piece table).
	DoneBytes int64 `json:"done_bytes,omitempty"`
	// FilePriorities: one entry per file, 0 = skip (empty = all wanted).
	FilePriorities []int `json:"file_priorities,omitempty"`
	// SelectOnly is a pending BEP 53 magnet "so" selection (non-padding file
	// indices) to apply once metadata arrives, then turn into FilePriorities.
	SelectOnly []int  `json:"select_only,omitempty"`
	Version    string `json:"version,omitempty"`
	Error      string `json:"error,omitempty"`
	// Comment is the qBittorrent torrent comment (setComment).
	Comment string `json:"comment,omitempty"`
	// Category and Tags are the qBittorrent-style labels a client assigns
	// (standalone mode). They do not affect the transfer.
	Category string   `json:"category,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	// TrackerListPending: the tracker list is still to be appended, once the
	// metadata shows the torrent is public.
	TrackerListPending bool `json:"tracker_list_pending,omitempty"`
	// TrackerOff are the announce URLs switched off by hand: they keep their
	// place in this list, receive no announce, and are not re-added by the
	// public tracker list or a restart. Removing the tracker forgets the URL.
	TrackerOff []string `json:"tracker_off,omitempty"`
	// NoLSD keeps this torrent out of Local Service Discovery.
	NoLSD bool `json:"no_lsd,omitempty"`
	// AutoTMM: the category decides the save path (qBittorrent automatic torrent
	// management). When on, assigning a category relocates the torrent.
	AutoTMM bool `json:"auto_tmm,omitempty"`
	// ExportedTorrent/ExportedFin mark the export_dir/export_dir_fin copies, so
	// the tick does not repeat them.
	ExportedTorrent bool `json:"exported_torrent,omitempty"`
	ExportedFin     bool `json:"exported_fin,omitempty"`
	// SeedLimitNotice is set once a seed limit has been announced, so the
	// pause is news once instead of a line per tick (and per resume).
	SeedLimitNotice bool `json:"seed_limit_notice,omitempty"`
	// PostProcessed is set when the completion action (move and/or command) has
	// been launched, so a restart does not run it twice.
	PostProcessed bool `json:"post_processed,omitempty"`
	// RecheckedOnComplete records the integrity check run once when the torrent
	// completed, so the tick does not start it again on every pass.
	RecheckedOnComplete bool `json:"rechecked_on_complete,omitempty"`
}

type persistedState struct {
	Version  int                     `json:"version"`
	Config   queue.Config            `json:"config"`
	NextPos  int64                   `json:"next_pos"`
	Torrents map[string]*torrentMeta `json:"torrents"`
	// BadTrackers maps a tracker URL to the Unix time until which it stays
	// disabled after failing continuously (see tracker_health.go).
	BadTrackers map[string]int64 `json:"bad_trackers,omitempty"`
	// Categories maps a category name to its save path (qBittorrent-style).
	Categories map[string]string `json:"categories,omitempty"`
	// Tags is the set of known tag names (a tag can exist before it is used).
	Tags []string `json:"tags,omitempty"`
	// FeedSeen records the feed items already added, so a restart does not add
	// them again (key: feed name + item guid).
	FeedSeen map[string]int64 `json:"feed_seen,omitempty"`
	// FeedSmart is the set of episodes already taken per series+season (smart
	// episode), each with the time it was added.
	FeedSmart map[string]smartEpisodes `json:"feed_smart,omitempty"`
	// RuleLastMatch records, per rule name, the published time of the last item
	// a rule accepted (Unix seconds), for the ignore-days window.
	RuleLastMatch map[string]int64 `json:"rule_last_match,omitempty"`
	// RuleEpisodes records, per rule with the smart filter, the episodes the rule
	// already took as qBittorrent's "season x episode" strings ("1x5",
	// "1x5-REPACK"), exposed as previouslyMatchedEpisodes in the API.
	RuleEpisodes map[string]smartEpisodes `json:"rule_episodes,omitempty"`
	// WantedSeen/WantedTaken are the episode ledger of the "wanted" titles: what
	// appeared in the feeds/indexers and what was downloaded, per title+season.
	// The difference is what gx-torrent still has to find (gap search).
	WantedSeen         map[string]smartEpisodes     `json:"wanted_seen,omitempty"`
	WantedTaken        map[string]smartEpisodes     `json:"wanted_taken,omitempty"`
	WantedTakenQuality map[string]smartEpisodes     `json:"wanted_taken_quality,omitempty"`
	WantedTakenTorrent map[string]map[string]string `json:"wanted_taken_torrent,omitempty"`
	WantedMeta         map[string]wantedMetadata    `json:"wanted_meta,omitempty"`
	// WantedGapLast throttles the missing-episode gap search per wanted title.
	WantedGapLast map[string]int64 `json:"wanted_gap_last,omitempty"`
	// WantedSearchLast throttles the per-title indexer search: the archive is fed
	// by the feeds, so a monitored title is searched on the indexers every so
	// often, not at every cycle.
	WantedSearchLast map[string]int64 `json:"wanted_search_last,omitempty"`
	// WantedBlocked holds, per wanted title, the releases found dead (by
	// folded name and "btih:"+hash) with the Unix time they were refused, so
	// the next search takes another one (wanted_dead.go).
	WantedBlocked map[string]map[string]int64 `json:"wanted_blocked,omitempty"`
	// WantedRelease is the release name each wanted download was taken from,
	// by info-hash, so a dead one can be refused by the name the indexers use.
	WantedRelease map[string]string `json:"wanted_release,omitempty"`
	// WantedStall tracks the wanted downloads that have not moved: the bytes
	// done and since when, by info-hash.
	WantedStall map[string]wantedStall `json:"wanted_stall,omitempty"`
	// WantedMissingSince is when each missing episode was first found missing
	// ("name\x00season-episode"), and WantedMissingNotified the ones already
	// notified, for the "missing for N days" notification.
	WantedMissingSince    map[string]int64 `json:"wanted_missing_since,omitempty"`
	WantedMissingNotified map[string]int64 `json:"wanted_missing_notified,omitempty"`
}

// smartEpisodes is the set of episodes already taken for one series+season, each
// with the Unix time it was added. The token is the episode number, possibly
// suffixed with "-REPACK"/"-PROPER" so a repack or proper of an episode already
// taken is accepted once (like qBittorrent's smart episode filter). A set is
// needed (not just the highest number) because a feed can list a newer episode
// before an older one: keeping only the maximum loses the older episode forever.
type smartEpisodes map[string]int64

// UnmarshalJSON accepts both the current form (a JSON object of
// "episode": addedAt) and the older one (a single integer, the highest episode
// seen), so a state file written before the set existed still loads.
func (s *smartEpisodes) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil
	}
	if data[0] != '{' {
		var highest int
		if err := json.Unmarshal(data, &highest); err != nil {
			return err
		}
		legacy := smartEpisodes{}
		for ep := 0; ep <= highest; ep++ {
			legacy[strconv.Itoa(ep)] = 0
		}
		*s = legacy
		return nil
	}
	raw := map[string]int64{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := smartEpisodes{}
	for key, at := range raw {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = at
	}
	*s = out
	return nil
}

// runtimeInfo is volatile per-torrent bookkeeping.
type runtimeInfo struct {
	startedAt   time.Time
	lastActive  time.Time
	lastTracker time.Time
	slow        bool
	numSeeds    int
	tracker     string
	// diskWait is set while the disk guard keeps this download paused.
	diskWait bool
	// seedUpload and seedIdleSince time the seeding inactivity
	// (seedIdleReached): the uploaded bytes last seen and since when they
	// have not grown.
	seedUpload    int64
	seedIdleSince time.Time
	// errAttempts, errNext and errCounted drive the bounded retry of a
	// torrent that stopped with a transient engine error (see tick):
	// attempts counts the failures so far, errNext is when the next try is
	// allowed, and errCounted remembers that the error currently reported
	// has already been counted — it is set when the error (re)appears and
	// cleared only when the queue actually starts the torrent again or
	// the torrent runs, so ticks that merely re-read the same stale error
	// neither burn attempts nor re-arm the backoff. They are runtime-only
	// on purpose: a session restart rebuilds the runtime map, which simply
	// grants the torrent a fresh set of tries, and persisting a backoff
	// across restarts would need state fields for a window that is minutes
	// long.
	errAttempts int
	errNext     time.Time
	errCounted  bool
}

// Daemon owns the engine session and the queue.
type Daemon struct {
	// tlog is the per-torrent history shown in the detail drawer's Log tab.
	tlog torrentLog
	opts Options
	// updater is the in-app update of the standalone daemon (update.go).
	updater gxUpdater

	mu      sync.Mutex
	session *torrent.Session
	// sessionDone is closed when that session is replaced or the daemon closes:
	// the event streams subscribe to one session and must end, not stay attached
	// to a session that will never emit again (sse.go).
	sessionDone chan struct{}
	state       persistedState
	runtime     map[string]*runtimeInfo
	moving      map[string]bool
	// disk pauses downloads on a storage folder low on space (diskguard.go).
	disk           diskGuard
	dyn            queue.Dynamic
	limits         queue.Limits
	restartPending bool
	// pendingRenames are applied between closing and reopening the session:
	// the on-disk moves and the persisted new paths of each rename. A list,
	// not a single slot, so a rename of one torrent cannot silently replace
	// a rename of another still waiting for the restart.
	pendingRenames []*pendingRename
	// dirty marks state changes not yet on disk. saveLocked writes them
	// synchronously, for a handler that must have the change saved before it
	// replies; scheduleSaveLocked only records them and wakes the saver
	// goroutine, which coalesces the dirty ticks and writes outside d.mu
	// (state_save.go).
	dirty bool
	// stateSeq numbers the snapshots taken under d.mu; stateWritten (guarded by
	// saveMu) is the newest sequence already on disk, so a snapshot taken
	// before a later change can never overwrite the later one.
	stateSeq     uint64
	stateWritten uint64
	// stateRecoveredFromBackup is set by loadState when the state had to be
	// loaded from the .bak copy because the main file was missing or
	// damaged. The first successful writeState afterwards must not rotate
	// the (known-bad) main file over the good backup; it repairs the main
	// file instead and clears the flag. Guarded by saveMu where writeState
	// reads it; loadState sets it before any writer runs.
	stateRecoveredFromBackup bool
	// saveMu is held while state.json (or its .tmp) is written: the temp file
	// must never have two writers, synchronous or coalesced.
	saveMu sync.Mutex
	// stateWrites counts the completed writes (state_save_test.go).
	stateWrites atomic.Int64
	// stateWake asks the saver for a write, stateQuit ends it and stateDone
	// closes when it has exited (state_save.go). stateWake is nil on a bare
	// Daemon, where scheduling falls back to the synchronous save.
	stateWake     chan struct{}
	stateQuit     chan struct{}
	stateDone     chan struct{}
	stateStopOnce sync.Once
	// stateDelay is the coalescing window (stateSaveDebounce unless a test
	// shortens it).
	stateDelay time.Duration
	startedAt  time.Time
	// lifetime are the persisted all-time transfer totals (lifetime.go) and
	// rateHist the in-memory speed history (ratehistory.go), both for the
	// Statistics page.
	lifetime       lifetimeTotals
	lifetimeSaveAt time.Time
	rateHist       rateHistory
	// lastPeerNoiseReport rate-limits the periodic peer/tracker error summary.
	lastPeerNoiseReport time.Time
	// rotateReportAt and rotatePending drive the summary of the torrents the
	// queue set aside (rotate_report.go): when it was last written and the ones
	// rotated since.
	rotateReportAt time.Time
	rotatePending  map[string]string
	// connAutoAt/connAutoState drive the automatic per-torrent peer cap
	// (connauto.go): the last pass and what each torrent has delivered since.
	// connAutoLimits are the last machine limits logged, so a stable cap is
	// not repeated in the log every pass.
	connAutoAt time.Time
	// connAutoTorrents is the torrent count of the last pass: a new torrent
	// makes the next pass due at once.
	connAutoTorrents int
	connAutoLimits   connAutoLimits
	connAutoState    map[string]*connAutoProgress
	// trackers drops trackers that never work (see tracker_health.go).
	trackers *trackerHealth
	// sessions holds the standalone login sessions (nil in managed).
	sessions *auth.Sessions
	// loginFails counts the failed logins per address for the rate limit.
	loginMu    sync.Mutex
	loginFails map[string]loginAttempt
	// qbitRID is the qBittorrent /sync/maindata response id: it only has to move
	// forward so third-party WebUIs (VueTorrent, Shift) see a fresh snapshot.
	qbitRID atomic.Int64
	// qbitSync carries the state needed to answer sync/maindata incrementally:
	// the snapshots recently sent, by rid, so every polling client (two WebUI
	// tabs, an *arr app) diffs against its own last reply instead of the last
	// reply sent to anyone.
	qbitSyncMu      sync.Mutex
	qbitSyncHistory map[int64]*qbitSyncState
	qbitSyncOrder   []int64
	// qbitSearch holds the in-memory qBittorrent search jobs (search/start etc.).
	// A fixed pool of workers runs them: a client that starts searches in a loop
	// cannot spawn one goroutine each, and the finished jobs are capped and
	// evicted (see qbitSearchMaxJobs).
	qbitSearchMu          sync.Mutex
	qbitSearchSeq         int
	qbitSearch            map[int]*qbitSearchJob
	qbitSearchQueue       chan int
	qbitSearchWorkersOnce sync.Once
	// qbitCreate holds the qBittorrent torrent-creator tasks. Also bounded: a
	// small worker pool builds them and the tasks kept in memory have a cap.
	qbitCreateMu          sync.Mutex
	qbitCreateSeq         int
	qbitCreate            map[string]*qbitCreateTask
	qbitCreateQueue       chan string
	qbitCreateWorkersOnce sync.Once
	// metadata is the TVmaze client for the real episode list (standalone).
	metadata *tvmaze.Client
	// watchLast/watchRunning drive the standalone watch-folders scan (off when
	// no folder is configured); watchLast is touched only by the serial tick.
	watchLast    time.Time
	watchRunning atomic.Bool
	// watchWarn remembers the last reason a watch folder was skipped, so a
	// broken folder is reported once instead of every scan.
	watchWarnMu sync.Mutex
	watchWarn   map[string]string
	// secMu caches the parsed security lists (trusted-proxies, allowed-hosts).
	// They are read on every request but only change when settings.json is
	// rewritten, so the raw setting string is the cache key.
	secMu      sync.Mutex
	proxiesRaw string
	proxies    []*net.IPNet
	hostsRaw   string
	hosts      []string
	// feedMu guards feedStatuses (the RSS feeds' last outcome).
	feedMu       sync.Mutex
	feedStatuses map[string]feedStatus
	feedNextPoll time.Time
	// feedWake asks runFeeds for an immediate poll when the feeds are edited.
	feedWake chan struct{}
	// feedPollMu serialises polls: the loop and the manual button must not run
	// two polls against the same feed at once.
	feedPollMu sync.Mutex
	// feedPace spaces the requests to one site and cools down the hosts that
	// answer 429 (see feed_pace.go).
	feedPace *feedPacer
	// feedSeenPruned is when FeedSeen was last scanned for expired entries.
	// The scan is linear in the map size and runs under d.mu, so a poll that
	// adds many items amortises it instead of rescanning on every insert
	// (see feedSeenPruneEvery).
	feedSeenPruned time.Time
	// dhtFeedMu serialises the DHT feed publications: the sequence must grow
	// and one publish at a time keeps it monotonic.
	dhtFeedMu sync.Mutex
	// streamMu guards activeStreams: how many streams (the UI player and the
	// DLNA server) are reading a file right now, keyed by info hash and file
	// index (the engine windows are per file), so closing one stream does not
	// clear the window another still needs.
	streamMu      sync.Mutex
	activeStreams map[string]int
	// dlnaStatus is the base URL of the running DLNA media server ("" when
	// off), shown on the settings page.
	dlnaStatusMu sync.Mutex
	dlnaStatus   string
	// archiveOnlyLogged remembers the feeds whose "archive only" notice was
	// already printed: a feed with no rule and no filter is a valid, intentional
	// configuration that only grows the archive, so the notice must not repeat at
	// every poll.
	archiveOnlyMu     sync.Mutex
	archiveOnlyLogged map[string]bool
	// adding holds the ids being added (d.add runs the engine call without
	// d.mu): the queue loop leaves them alone until their state is recorded.
	adding map[string]bool
	// feedArchive keeps every item the feeds returned (feed_archive.go),
	// opened on first use by archive().
	archiveOnce sync.Once
	feedArchive *feedArchive
	// appliedTradingShare and appliedClientFilter are the peer policies last
	// pushed to the session (applyPeerPoliciesLocked).
	appliedTradingShare int
	appliedClientFilter string
	clientFilterApplied bool
	// trackerList is the last tracker list read from TrackerListURL.
	trackerList trackerListState
	// geo is the offline country database of the peers (GeoIPFile).
	geo geoState
	// appliedDL/appliedUL are the global limits currently on the session.
	appliedDL int64
	appliedUL int64
	// The limits last written to the log and when the current values last
	// changed: the autotune controller steps the cap every few seconds, and
	// logging every step would bury the rest of the log.
	loggedDL        int64
	loggedUL        int64
	loggedReason    string
	loggedAt        time.Time
	limitsChangedAt time.Time
	// autoSpeed is the latency auto-speed controller (see autospeed.go).
	autoSpeed *autoSpeed

	// procSample is the last process CPU sample, so the status bar can show the
	// gx-torrent process load as a percent since the previous render.
	procSampleMu sync.Mutex
	procLastCPU  time.Duration
	procLastAt   time.Time
	procLastPct  float64
	procHavePct  bool

	// snapshot is the last published torrent view list. The REST list and the
	// web page read it without d.mu, so a slow per-torrent call — a torrent run
	// loop blocked on a network mount, say — can never make the daemon look
	// unreachable.
	snapMu   sync.RWMutex
	snapshot []torrentInfo

	// index is the findLocked lookup (info hash and ID to torrent). indexSession
	// is the session it was built from: when the session is reopened the index
	// is rebuilt on the next lookup.
	indexSession *torrent.Session
	index        map[string]*torrent.Torrent

	listenHost    string
	peerPort      int
	mapper        *portMapper
	lsd           *lsdService
	lsdError      string
	ipFilterPath  string
	ipFilterRules int
	// ipFilterSet caches the parsed filter rules so a session reopen (peer
	// limits, cache TTL, preallocation) does not re-read and re-parse a
	// multi-megabyte file. The parsed ranges take a fraction of the raw file,
	// which is not kept. ipFilterStamp is path|size|mtime and is empty when
	// not cached.
	ipFilterSet   torrent.BlocklistRules
	ipFilterStamp string
	// ipFilterStatus is the last load outcome and the next refresh
	// (ipfilter_refresh.go), for the settings page.
	ipFilterStatus ipFilterState
	// peakDown/peakUp are the highest total rates (bytes/s) seen since start,
	// shown by the bandwidth optimization.
	peakDown int64
	peakUp   int64
	// rateDown/rateUp are the latest session rates (bytes/s), sampled by the
	// queue tick for the automatic speed controller (autospeed.go).
	rateDown int64
	rateUp   int64

	// Adaptive disk cache (see cache.go). The engine reads the cache sizes when the
	// session is created, so a retune reopens the session on a coarse cadence.
	cacheRead      int64
	cacheWrite     int64
	cacheReason    string
	cacheClass     string
	cacheCheckedAt time.Time
	cacheAppliedAt time.Time

	// Idle memory release (gc.go): lastDownloadAt is the last tick with an
	// active download, lastMemoryReleaseAt the last debug.FreeOSMemory call,
	// lastMemoryLogAt the last time the idle release was written to the log.
	lastDownloadAt      time.Time
	lastMemoryReleaseAt time.Time
	lastMemoryLogAt     time.Time

	// classCached is the storage class of the download dir, refreshed without
	// holding d.mu: statfs on an unresponsive network mount can block for a
	// long time and must never stall the daemon lock.
	classMu        sync.Mutex
	classCached    string
	classCheckedAt time.Time

	// selection holds the per-file priorities the engine reads from torrent
	// goroutines (0 = skip, 1..4 = normal, 5..7 = high): it has its own lock
	// and must never wait for d.mu.
	selMu     sync.RWMutex
	selection map[string][]int

	wake chan struct{}
	// autoSpeedWake asks the latency probe for a round now (autospeed.go).
	autoSpeedWake chan struct{}
	// samples holds the tick's last read of each torrent handle (sample.go).
	samplesMu sync.Mutex
	samples   map[*torrent.Torrent]sampledTorrent
}

func newDaemon(opts Options) (*Daemon, error) {
	if opts.Mode == "" {
		// Conservative default: never turn on standalone behaviour implicitly.
		opts.Mode = ModeManaged
	}
	for _, dir := range []string{opts.DataDir, opts.LinkDir, opts.DownloadDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if opts.PartsDir == "" {
		opts.PartsDir = filepath.Join(opts.DataDir, "parts")
	}
	if opts.StatePath == "" && opts.DataDir != "" {
		// A daemon always has a state file under its data dir, so a caller that
		// forgets the path cannot silently skip persistence.
		opts.StatePath = filepath.Join(opts.DataDir, "state.json")
	}
	d := &Daemon{
		opts:           opts,
		selection:      map[string][]int{},
		runtime:        map[string]*runtimeInfo{},
		moving:         map[string]bool{},
		startedAt:      time.Now(),
		lastDownloadAt: time.Now(),
		wake:           make(chan struct{}, 1),
		autoSpeedWake:  make(chan struct{}, 1),
		feedWake:       make(chan struct{}, 1),
		feedPace:       newFeedPacer(feedHostGap, feedHostCooldown),
		trackers:       newTrackerHealth(),
		appliedDL:      -1,
		appliedUL:      -1,
		autoSpeed:      &autoSpeed{},
		metadata:       tvmaze.New(),
	}
	if opts.Mode == ModeStandalone {
		d.sessions = auth.NewSessions(30 * 24 * time.Hour)
	}
	if err := d.loadState(); err != nil {
		return nil, err
	}
	d.loadLifetime()
	d.rateHist = newRateHistory()
	for id, meta := range d.state.Torrents {
		d.setSelection(id, meta.FilePriorities)
	}
	if err := d.prepareNetwork(); err != nil {
		return nil, err
	}
	// Classify the download storage before taking the lock: statfs on a network
	// mount must never run under d.mu.
	d.refreshStorageClass(time.Now())
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.openSessionLocked(); err != nil {
		return nil, err
	}
	d.reconcileLocked()
	// No torrent is running yet, so the trash names an interrupted deletion
	// left next to the payloads can be swept safely now (see payload.go).
	d.sweepOrphanedTrashLocked()
	d.saveLocked()
	d.publishViewsLocked(d.buildViewsLocked())
	if d.peerPort > 0 {
		d.mapper = newPortMapper(d.peerPort, opts.Network.UPnP, opts.Network.NATPMP)
		if d.opts.Mode != ModeStandalone || d.setupComplete() {
			d.mapper.start()
		}
	}
	n := opts.Network
	if n.LSD && d.peerPort > 0 && n.Proxy == "" && n.OutgoingInterface == "" {
		// LSD takes d.mu itself: start it after this function returns.
		go func() {
			lsd, err := newLSD(d, d.peerPort)
			d.mu.Lock()
			defer d.mu.Unlock()
			if err != nil {
				d.lsdError = err.Error()
				logfError("local peer discovery (LSD) unavailable: %v", err)
				return
			}
			d.lsd = lsd
		}()
	}
	// The coalescing state writer starts last: every error path above must leave
	// no goroutine behind, and the start-up save is synchronous anyway.
	d.startStateSaver()
	return d, nil
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// persistence
// ---------------------------------------------------------------------------

func (d *Daemon) loadState() error {
	d.state = persistedState{Version: 1, Config: queue.DefaultConfig(), Torrents: map[string]*torrentMeta{}}
	d.stateRecoveredFromBackup = false
	loaded, err := readStateFile(d.opts.StatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A crash between rotating the backup and installing the new
			// state can leave only the backup: it is the last good state.
			if bak, bakErr := readStateFile(d.opts.StatePath + ".bak"); bakErr == nil {
				logfWarn("the state file is missing, so the previous copy was loaded instead and no torrent will be lost")
				loaded = bak
				d.stateRecoveredFromBackup = true
			} else {
				return nil
			}
		} else if bak, bakErr := readStateFile(d.opts.StatePath + ".bak"); bakErr == nil {
			// A truncated state file (a power loss during the write) must
			// not make the daemon unbootable: the backup written before it
			// is the last good state.
			logfWarn("the state file is damaged, so the previous copy was loaded instead and no torrent will be lost: %v", err)
			loaded = bak
			d.stateRecoveredFromBackup = true
		} else {
			return err
		}
	}
	if loaded.Torrents == nil {
		loaded.Torrents = map[string]*torrentMeta{}
	}
	loaded.Config = loaded.Config.Normalized()
	// The pre-download check is for new arrivals: a torrent that was already in
	// the list (added by an older version included) is never held by it. One
	// that was held keeps its reasons and stays paused.
	for _, meta := range loaded.Torrents {
		meta.PayloadChecked = true
	}
	d.state = *loaded
	d.trackers.loadDisabled(loaded.BadTrackers)
	return nil
}

// saveLocked writes the state synchronously, atomically, and clears dirty.
// Failures are logged: the session keeps working and the next change retries.
//
// The caller holds d.mu and the change is on disk when this returns, which is
// what a handler that answers "saved" needs. It is not the path for the queue
// tick or a view rebuild: those call scheduleSaveLocked, and the saver goroutine
// coalesces them and writes outside d.mu (state_save.go).
func (d *Daemon) saveLocked() {
	// Without a state path there is nothing to persist (a bare Daemon built by a
	// test). Writing would otherwise create a relative ".tmp" in the current
	// working directory and leave it behind, because the rename target is empty.
	if d.opts.StatePath == "" {
		return
	}
	seq, snapshot := d.prepareSnapshotLocked()
	data, err := encodeSnapshot(snapshot)
	if err != nil {
		d.dirty = true // saveLocked is called with d.mu held
		return
	}
	if err := d.writeState(seq, data); err != nil {
		// Keep dirty set and ask the saver to retry: a handler's save must not
		// be the only attempt at reaching the disk.
		d.dirty = true
		d.signalStateSaver()
	}
}

func (d *Daemon) nextPosLocked() int64 {
	d.state.NextPos++
	return d.state.NextPos
}

// ---------------------------------------------------------------------------
// session
// ---------------------------------------------------------------------------

// applyClientIdentity sets the BEP 20/10 and tracker identity. The default is
// gx-core with the real gx-torrent version; a preset or a version override
// changes only what peers and trackers see.
func (d *Daemon) applyClientIdentity(cfg *torrent.Config) {
	name, version := d.opts.ClientIdentity, d.opts.ClientIdentityVersion
	if d.opts.Settings != nil {
		if v := strings.TrimSpace(d.opts.Settings.Get(clientIdentityKey, "")); v != "" {
			name = v
		}
		if v := strings.TrimSpace(d.opts.Settings.Get(clientIdentityVersionKey, "")); v != "" {
			version = v
		}
	}
	identity := resolveClientIdentity(name, version)
	cfg.PublicPeerIDPrefix = identity.PeerID
	cfg.PrivatePeerIDPrefix = identity.PeerID
	cfg.PublicExtensionHandshakeClientVersion = identity.Client
	cfg.PrivateExtensionHandshakeClientVersion = identity.Client
	cfg.PublicTrackerHTTPUserAgent = identity.UserAgent
	cfg.TrackerHTTPPrivateUserAgent = identity.UserAgent
	torrent.SetCreator(identity.Client)
	logfDebug("client identity: %s %s (peer id %s)", identity.Name, identity.Version, identity.PeerID)
}

// recheckOnCompleteEnabled reports the option: standalone settings.json wins
// over the flag, managed has only the flag Gextto passes.
func (d *Daemon) recheckOnCompleteEnabled() bool {
	if d.opts.Settings != nil {
		return d.settingBool(recheckOnCompleteKey, d.opts.RecheckOnComplete)
	}
	return d.opts.RecheckOnComplete
}

func (d *Daemon) sessionConfig() torrent.Config {
	cfg := torrent.DefaultConfig
	cfg.Database = d.opts.DBPath
	cfg.DataDir = d.opts.LinkDir
	cfg.DataDirIncludesTorrentID = true
	// Torrents are loaded stopped and started by gx-torrent's own queue on the
	// first tick. If the engine resumed them itself (ResumeOnStartup), it would start a
	// torrent that must stay parked/paused before reconcileLocked can stop it,
	// and starting a torrent creates its destination files: a parked torrent
	// whose payload was moved or removed would get zero-filled placeholders
	// written at the old path. The queue is the single owner of start/stop.
	cfg.ResumeOnStartup = false
	cfg.RPCEnabled = false
	// The engine rewrites every torrent's stats and bitfield in one fsync'd bolt
	// transaction per interval: 30 s by default, about 300 MB a day on the
	// state disk. Two minutes cuts that by four; the bitfield is also saved on
	// completion and stop, so a crash only re-downloads the last pieces.
	cfg.ResumeWriteInterval = 2 * time.Minute
	d.applyNetwork(&cfg)
	d.applyCache(&cfg)
	// qBittorrent's "announce to all trackers in a tier" (default on). Tiers
	// are already announced in parallel; this is the per-tier policy. In
	// standalone settings.json wins over the flag; in managed the flag Gextto
	// passes is the only source.
	announceAll := d.opts.AnnounceAllInTier
	anonymous := d.opts.AnonymousMode
	if d.opts.Settings != nil {
		announceAll = d.settingBool("announce-all-in-tier", announceAll)
		anonymous = d.settingBool("anonymous-mode", anonymous)
	}
	cfg.AnnounceAllInTier = announceAll
	cfg.AnonymousMode = anonymous
	cfg.FilePriorities = d.prioritiesFor
	cfg.PartsDir = d.opts.PartsDir
	cfg.SpeedLimitDownload = d.state.Config.SpeedLimitDownload
	cfg.SpeedLimitUpload = d.state.Config.SpeedLimitUpload
	if d.state.Config.MaxPeerDial > 0 {
		cfg.MaxPeerDial = d.state.Config.MaxPeerDial
	}
	if d.state.Config.MaxPeerAccept > 0 {
		cfg.MaxPeerAccept = d.state.Config.MaxPeerAccept
	}
	cfg.PreferLocalPeers = d.state.Config.PreferLocalPeers
	d.applyClientIdentity(&cfg)
	cfg.CustomLogHandler = engineLogHandler(d.opts.Debug)
	// The user-managed cookies (qBittorrent API) are supplied to the .torrent
	// and metadata HTTP fetches.
	cfg.CookieJar = d.cookieJar()
	if sessionConfigOverride != nil {
		sessionConfigOverride(&cfg)
	}
	return cfg
}

// sessionConfigOverride lets a measurement try an engine option the daemon
// does not expose (the real-swarm A/B of a candidate default). Nil outside
// tests.
var sessionConfigOverride func(*torrent.Config)

func (d *Daemon) openSessionLocked() error {
	session, err := torrent.NewSession(d.sessionConfig())
	if err != nil {
		return err
	}
	d.session = session
	d.sessionDone = make(chan struct{})
	if path := d.ipFilterPath; path != "" || d.opts.Network.IPFilter != "" {
		if path == "" {
			path = d.opts.Network.IPFilter
		}
		if isIPFilterURL(path) {
			// The session reads files only: use the copy downloaded last time
			// at once; runIPFilterRefresh downloads a fresh one.
			path = filepath.Join(d.opts.DataDir, "ipfilter.dat")
			if _, err := os.Stat(path); err != nil {
				path = ""
			}
		}
		// An empty path means nothing was downloaded yet: runIPFilterRefresh
		// loads the list shortly.
		if path != "" {
			if rules, err := d.loadIPFilterLocked(path); err != nil {
				logfError("IP filter %s not loaded: %v", path, err)
			} else {
				logf("IP filter loaded: %d rules from %s", rules, path)
			}
		}
	}
	d.applyManualBansTo(session)
	now := time.Now()
	for id := range d.runtime {
		delete(d.runtime, id)
	}
	for _, t := range session.ListTorrents() {
		d.runtime[t.ID()] = &runtimeInfo{startedAt: now}
	}
	return nil
}

// closeSessionDoneLocked ends the event streams subscribed to the current
// session. A replaced session never emits again, so a stream that kept it would
// look connected and deliver nothing: the client reconnects (EventSource does
// it on its own) and subscribes to the new session.
func (d *Daemon) closeSessionDoneLocked() {
	if d.sessionDone != nil {
		close(d.sessionDone)
		d.sessionDone = nil
	}
}

// restartSessionLocked applies settings the engine reads only at session creation
// (peer limits, cache TTL, preallocation). Torrents resume exactly as they were: the engine
// restores the started flag and gx-torrent keeps its own state.
func (d *Daemon) restartSessionLocked() {
	d.restartPending = false
	d.closeSessionDoneLocked()
	if d.session != nil {
		if err := d.session.Close(); err != nil {
			logfError("cannot close the engine session: %v", err)
		}
		d.session = nil
	}
	// A pending rename runs now, with every storage file closed: the moves are
	// rolled back on failure and the new paths persisted only when they succeed.
	d.applyPendingRename()
	if err := d.openSessionLocked(); err != nil {
		logfError("cannot reopen the session: %v", err)
		d.restartPending = true
		return
	}
	// The engine does not persist the per-torrent speed limits: reapply them (and the
	// paused/parked state) to the reloaded torrents.
	d.reconcileLocked()
	logf("session restarted to apply new settings")
}

// stuckRollbackErrorPrefix marks meta.Error when an interrupted move could
// not be undone completely and its intent is kept for a later retry.
const stuckRollbackErrorPrefix = "move failed: an interrupted move could not be undone completely"

// reconcilePendingMoveLocked settles a move that a crash interrupted after
// its intent (PendingMoveDest) was persisted but before the link and the
// state caught up. Where the data really is decides: a complete payload at
// the destination is adopted there (the link is repointed and the state
// follows), a payload still at the source just loses the intent. The caller
// holds d.mu.
func (d *Daemon) reconcilePendingMoveLocked(t *torrent.Torrent, meta *torrentMeta) {
	dest := meta.PendingMoveDest
	if dest == "" {
		return
	}
	from := meta.SavePath
	if filepath.Clean(from) == filepath.Clean(dest) {
		// The state already adopted the destination (a finishMove whose
		// link repoint failed kept the intent for exactly this), so the
		// link may still point at the old folder while the state claims
		// the new one. Repoint it first and spend the intent only once
		// the link agrees; on failure the intent stays for the next start.
		if link, ok := d.readLink(t.ID()); ok && filepath.Clean(link) == filepath.Clean(dest) {
			meta.PendingMoveDest = ""
			meta.Error = ""
			d.dirty = true
			return
		}
		if err := d.pointLink(t.ID(), dest); err != nil {
			logfError("the move of %s to %s was interrupted and its link could not be repointed yet, so it will be tried again at the next restart: %v", meta.Hash, dest, err)
			return // keep the intent: the next restart retries
		}
		meta.PendingMoveDest = ""
		meta.Error = ""
		d.dirty = true
		logf("the interrupted move of %s to %s was completed: its data was already there, so the torrent now points at the new folder", meta.Hash, dest)
		return
	}
	p := payloadOf(t, meta, t.Stats().Name)
	if p.completeAt(dest) {
		if err := d.pointLink(t.ID(), dest); err != nil {
			logfError("the move of %s to %s was interrupted and its link could not be repointed yet, so it will be tried again at the next restart: %v", meta.Hash, dest, err)
			return // keep the intent: the next restart retries
		}
		meta.SavePath = dest
		meta.PendingMoveDest = ""
		// The adopted move succeeded: the error of the interrupted attempt
		// must not keep the torrent out of the queue with its files in place.
		meta.Error = ""
		d.dirty = true
		logf("the interrupted move of %s to %s was completed: its data was already there, so the torrent now points at the new folder", meta.Hash, dest)
		return
	}
	if !p.completeAt(from) {
		// The payload is neither whole at the destination nor whole at the
		// source: the crash caught the move half way. Put back exactly the
		// files that reached the destination and are missing at the source,
		// so the payload is whole where the state points again.
		moved, stuck := p.rollbackPartial(dest, from)
		switch {
		case len(stuck) > 0:
			// Some files could not be put back: the payload is incomplete
			// at the source, so the torrent must not silently resume from
			// it. Keep the intent (like the link-failure paths above) so a
			// later restart — or the reconcile at the start of a retried
			// move — retries the rollback; keeping it cannot loop within
			// this boot because reconciliation runs once at startup/session
			// restart and once per move attempt, never per tick. The error
			// keeps the torrent visibly blocked meanwhile.
			meta.Error = fmt.Sprintf("%s: %s was left in %s instead of being put back in %s", stuckRollbackErrorPrefix, strings.Join(stuck, ", "), dest, from)
			meta.PendingMoveDest = dest
			d.dirty = true
			logfError("an interrupted move of %s could not be undone completely: these files were left in %s instead of being put back in %s: %s", meta.Hash, dest, from, strings.Join(stuck, ", "))
			return
		case len(moved) > 0:
			logfWarn("an interrupted move of %s was undone: its files were put back in %s from %s", meta.Hash, from, dest)
			// The rollback a previous attempt could not finish is done now:
			// its blocking error is spent with the intent below.
			if strings.HasPrefix(meta.Error, stuckRollbackErrorPrefix) {
				meta.Error = ""
			}
		}
	} else if !p.gone(dest) {
		logfWarn("an interrupted move of %s left a partial copy in %s, which was left where it is; the torrent stays in %s", meta.Hash, dest, from)
	}
	// The data never reached the destination (or is back at the source):
	// the intent is spent and the state already points at the right place.
	// A stuck-rollback error from an earlier attempt is spent with it: the
	// payload is whole at the source in this branch, so nothing is stuck.
	if strings.HasPrefix(meta.Error, stuckRollbackErrorPrefix) {
		meta.Error = ""
	}
	meta.PendingMoveDest = ""
	d.dirty = true
	if link, ok := d.readLink(t.ID()); ok && filepath.Clean(link) != filepath.Clean(from) && p.completeAt(from) {
		if err := d.pointLink(t.ID(), from); err != nil {
			logfError("the link of %s could not be pointed back at %s after its interrupted move was undone, so it points at the wrong folder until the next restart: %v", meta.Hash, from, err)
		}
	}
}

// sweepOrphanedTrashLocked removes the ".gx-trash-" entries an interrupted
// deletion (or the remove path below) left next to a payload: the daemon was
// stopped, so nothing can be using them. It scans the save folder of every
// torrent in the state, each loose file's own folder, and the daemon's data
// folder, one level deep. The caller holds d.mu (startup only).
func (d *Daemon) sweepOrphanedTrashLocked() {
	var dirs []string
	if d.opts.DataDir != "" {
		dirs = append(dirs, d.opts.DataDir)
	}
	for id, meta := range d.state.Torrents {
		if meta == nil {
			continue
		}
		if meta.SavePath != "" {
			dirs = append(dirs, meta.SavePath)
			if t, _ := d.findLocked(id); t != nil {
				dirs = append(dirs, payloadOf(t, meta, t.Stats().Name).trashDirs(meta.SavePath)...)
			}
		}
	}
	for _, path := range sweepTrashDirs(dirs, d.protectedTarget) {
		logfWarn("an orphaned file left behind by an interrupted deletion was removed from %s", path)
	}
}

// reconcileLocked aligns gx-torrent's state with the torrents the engine loaded.
func (d *Daemon) reconcileLocked() {
	live := map[string]bool{}
	for _, t := range d.session.ListTorrents() {
		id := t.ID()
		live[id] = true
		meta, ok := d.state.Torrents[id]
		if !ok {
			savePath, found := d.readLink(id)
			if !found {
				savePath = d.opts.DownloadDir
			}
			meta = &torrentMeta{
				ID: id, SavePath: savePath, AddedAt: t.AddedAt(), Pos: d.nextPosLocked(),
				SeedRatio: -1, SeedDays: -1, SwarmSeeds: -1, SwarmPeers: -1,
			}
			d.state.Torrents[id] = meta
			d.dirty = true
		}
		hash := t.InfoHash().String()
		if meta.Hash != hash {
			meta.Hash = hash
			d.dirty = true
		}
		// A move a crash interrupted is settled against where its data
		// really is, before anything else reads the save path.
		d.reconcilePendingMoveLocked(t, meta)
		// Re-apply the per-torrent speed limits stored across restarts.
		if meta.DownloadLimitKib != nil || meta.UploadLimitKib != nil {
			t.SetSpeedLimits(kibOrInherit(meta.DownloadLimitKib), kibOrInherit(meta.UploadLimitKib))
		}
		// The engine starts every torrent without a cap: apply its own one or
		// the session default.
		if limit := d.maxConnectionsLocked(meta); limit > 0 {
			t.SetMaxConnections(limit)
		}
		if meta.MaxUploads != nil {
			t.SetMaxUploads(int(*meta.MaxUploads))
		}
		// Super-seeding is a per-torrent seeding strategy; keep it in sync with
		// the daemon state (the engine persists it too).
		_ = t.SetSuperSeeding(meta.SuperSeeding)
		// A tracker switched off by hand is removed again when an older resume
		// still carries it: the engine stores only the trackers that announce.
		if len(meta.TrackerOff) > 0 {
			off := make(map[string]bool, len(meta.TrackerOff))
			for _, url := range meta.TrackerOff {
				off[strings.TrimSpace(url)] = true
			}
			listed := t.Trackers()
			keep := make([]string, 0, len(listed))
			for _, tr := range listed {
				if !off[strings.TrimSpace(tr.URL)] {
					keep = append(keep, tr.URL)
				}
			}
			if len(keep) != len(listed) {
				if err := t.SetTrackers(keep); err != nil {
					logfError("cannot keep the switched-off trackers off for %s: %v", meta.Hash, err)
				}
			}
		}
		// Torrents parked or paused must not run, whatever the engine restored.
		if meta.UserPaused || meta.Parked {
			_ = t.Stop()
		}
	}
	for id := range d.state.Torrents {
		if !live[id] {
			delete(d.state.Torrents, id)
			d.dirty = true
		}
	}
}

func (d *Daemon) close() {
	d.mapper.close()
	d.mu.Lock()
	lsd := d.lsd
	d.lsd = nil
	d.mu.Unlock()
	lsd.close()
	// The saver stops before the last save: it may be holding a snapshot taken
	// before the last change, and the write below is the authoritative one. It
	// takes no lock of ours while stopping, so this cannot deadlock with a
	// handler's synchronous save.
	d.stopStateSaver()
	d.mu.Lock()
	defer d.mu.Unlock()
	// Unconditional: the last state must reach the disk even when nothing
	// marked it dirty (and even if the last coalesced write failed).
	d.saveLocked()
	d.closeSessionDoneLocked()
	if d.session != nil {
		if err := d.session.Close(); err != nil {
			logfError("cannot close the engine session: %v", err)
		}
		d.session = nil
	}
	if d.feedArchive != nil {
		if err := d.feedArchive.close(); err != nil {
			logfError("cannot close the feed archive: %v", err)
		}
	}
}

// findLocked looks a torrent up by info hash (case-insensitive) or the engine ID.
func (d *Daemon) findLocked(key string) (*torrent.Torrent, *torrentMeta) {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" || d.session == nil {
		return nil, nil
	}
	if d.indexSession != d.session {
		d.rebuildIndexLocked()
	}
	if t, ok := d.index[key]; ok {
		return t, d.metaLocked(t)
	}
	// Self-healing fallback: index the hit, so a torrent added by a path that
	// did not update the index is only scanned once. A hybrid answers to both
	// of its hashes, and the second one becomes known only when its metadata
	// arrives after the add.
	for _, t := range d.session.ListTorrents() {
		if torrentAnswersTo(t, key) || t.ID() == key {
			d.indexTorrentLocked(t)
			return t, d.metaLocked(t)
		}
	}
	return nil, nil
}

// torrentAnswersTo reports whether the torrent is the one a hash names: its own
// info hash, or the other half of a hybrid's identity.
func torrentAnswersTo(t *torrent.Torrent, hash string) bool {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" || t == nil {
		return false
	}
	if strings.ToLower(t.InfoHash().String()) == hash {
		return true
	}
	if alt, ok := t.AltHash(); ok {
		return strings.ToLower(alt.String()) == hash
	}
	return false
}

// indexTorrentLocked adds a torrent to the lookup index under its info hash
// (lowercase), its ID and, for a hybrid, the other half of its identity. The
// caller holds d.mu.
func (d *Daemon) indexTorrentLocked(t *torrent.Torrent) {
	if d.index == nil {
		d.index = map[string]*torrent.Torrent{}
	}
	d.index[strings.ToLower(t.InfoHash().String())] = t
	d.index[t.ID()] = t
	if alt, ok := t.AltHash(); ok {
		d.index[strings.ToLower(alt.String())] = t
	}
}

// unindexTorrentLocked removes a torrent from the lookup index. The caller holds
// d.mu.
func (d *Daemon) unindexTorrentLocked(t *torrent.Torrent) {
	delete(d.index, strings.ToLower(t.InfoHash().String()))
	delete(d.index, t.ID())
	if alt, ok := t.AltHash(); ok {
		key := strings.ToLower(alt.String())
		if d.index[key] == t {
			delete(d.index, key)
		}
	}
}

// rebuildIndexLocked rebuilds the lookup index from the current session. The
// caller holds d.mu.
func (d *Daemon) rebuildIndexLocked() {
	d.index = map[string]*torrent.Torrent{}
	if d.session != nil {
		for _, t := range d.session.ListTorrents() {
			d.indexTorrentLocked(t)
		}
	}
	d.indexSession = d.session
}

func (d *Daemon) metaLocked(t *torrent.Torrent) *torrentMeta {
	meta, ok := d.state.Torrents[t.ID()]
	if !ok {
		meta = &torrentMeta{
			ID: t.ID(), Hash: t.InfoHash().String(), SavePath: d.opts.DownloadDir, AddedAt: t.AddedAt(),
			Pos: d.nextPosLocked(), SeedRatio: -1, SeedDays: -1, SwarmSeeds: -1, SwarmPeers: -1,
		}
		if savePath, found := d.readLink(t.ID()); found {
			meta.SavePath = savePath
		}
		d.state.Torrents[t.ID()] = meta
		d.dirty = true
	}
	return meta
}

func (d *Daemon) runtimeLocked(id string) *runtimeInfo {
	rt, ok := d.runtime[id]
	if !ok {
		rt = &runtimeInfo{}
		d.runtime[id] = rt
	}
	return rt
}

// poke asks the queue loop for an immediate round.
func (d *Daemon) poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// ---------------------------------------------------------------------------
// queue loop
// ---------------------------------------------------------------------------

func (d *Daemon) run(stop <-chan struct{}) {
	// The RSS engine runs beside the queue loop, only in standalone mode.
	go d.runFeeds(stop)
	// The latency probe runs beside the queue loop while auto-speed is enabled.
	go d.runAutoSpeed(stop)
	// The IP filter refresh (standalone): a URL is downloaded and kept current.
	go d.runIPFilterRefresh(stop)
	// The DLNA media server follows its settings (off by default).
	go d.runDLNA(stop)
	// A torrent that stops is a queue decision to take now, not at the next tick.
	go d.runStopWatch(stop)
	// The tracker list (when a URL is set) is downloaded and kept current.
	go d.runTrackerList(stop)
	// The country database is fetched monthly and dropped from memory when idle.
	go d.runGeoIP(stop)
	ticker := time.NewTicker(d.opts.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			// Keep the all-time totals as fresh as possible across a restart
			// that is not a crash.
			d.saveLifetime()
			return
		case <-ticker.C:
		case <-d.wake:
		}
		d.tick(time.Now())
	}
}

// runStopWatch asks for a queue round whenever a torrent stops. A recheck ends
// stopped and the queue restarts it: waiting for the tick left a checked torrent
// idle for up to Tick, and kept a freed slot empty just as long. A dropped event
// only falls back to the tick.
func (d *Daemon) runStopWatch(stop <-chan struct{}) {
	for {
		d.mu.Lock()
		session, done := d.session, d.sessionDone
		d.mu.Unlock()
		if session == nil {
			// restartSessionLocked clears the session for a moment while it
			// swaps in a new one. Returning here used to kill the watch for
			// good, leaving stops to the next queue tick. Wait for the change
			// instead and resubscribe.
			if done != nil {
				select {
				case <-done:
				case <-stop:
					return
				}
			} else {
				select {
				case <-time.After(time.Second):
				case <-stop:
					return
				}
			}
			continue
		}
		events, cancel := session.Subscribe()
		replaced := d.pokeOnStops(events, done, stop)
		cancel()
		if !replaced {
			return
		}
	}
}

// pokeOnStops serves one session's events; true means the session was replaced
// and the watch moves on to the new one.
func (d *Daemon) pokeOnStops(events <-chan torrent.Event, done, stop <-chan struct{}) bool {
	for {
		select {
		case <-stop:
			return false
		case <-done:
			return true
		case ev, ok := <-events:
			if !ok {
				return false
			}
			d.tlog.record(ev)
			if ev.Type == torrent.EventTorrentStopped || ev.Type == torrent.EventTorrentError {
				d.poke()
			}
		}
	}
}

func isRunning(status torrent.Status) bool {
	return status != torrent.Stopped && status != torrent.Stopping
}

// statsLocked returns the engine's stats with the completed bytes fixed: the engine
// reports 0 for a stopped torrent (its piece table exists only while it
// runs), which would make a finished, paused torrent look empty.
func (d *Daemon) statsLocked(t *torrent.Torrent) torrent.Stats {
	return d.adjustStatsLocked(t, t.Stats())
}

// adjustStatsLocked applies the meta-driven fixes to a sample already taken
// from the torrent run loop. The tick passes a sample collected outside d.mu,
// so the per-torrent call itself never runs under the lock.
func (d *Daemon) adjustStatsLocked(t *torrent.Torrent, stats torrent.Stats) torrent.Stats {
	total := stats.Bytes.Total
	if total <= 0 {
		return stats
	}
	meta := d.metaLocked(t)
	running := isRunning(stats.Status)
	done := stats.Bytes.Completed
	// The engine counts verified bytes from the piece layout, also while
	// stopped; the estimate is only for when it knows nothing yet. Taking the
	// larger of the two, as before, let "pieces × piece length" — wrong for
	// the short per-file tails of a v2 torrent — report a stopped download
	// with a missing tail as complete.
	if done == 0 {
		estimate := int64(stats.Pieces.Have) * int64(stats.PieceLength)
		if stats.Pieces.Total > 0 && stats.Pieces.Have >= stats.Pieces.Total {
			estimate = total
		}
		done = max(done, min(estimate, total))
		if done == 0 && !running && meta.DoneBytes > 0 {
			done = min(meta.DoneBytes, total)
		}
	}
	if delta := done - meta.DoneBytes; delta != 0 && (done == total || delta*20 >= total || -delta*20 >= total) {
		meta.DoneBytes = done
		d.dirty = true
	}
	stats.Bytes.Completed = done
	stats.Bytes.Incomplete = total - done
	// With a file selection, sizes and progress refer to the wanted files.
	if stats.Bytes.Selected > 0 && stats.Bytes.Selected < total {
		stats.Bytes.Total = stats.Bytes.Selected
		stats.Bytes.Completed = stats.Bytes.SelectedCompleted
		stats.Bytes.Incomplete = stats.Bytes.Selected - stats.Bytes.SelectedCompleted
	}
	return stats
}

func isComplete(stats torrent.Stats) bool {
	return stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0 && stats.Bytes.Incomplete == 0
}

// collectedTorrent is one torrent sampled from its run loop. The sample is
// taken before d.mu is held: the engine's per-torrent calls can block on storage I/O
// (a slow or unresponsive network mount), and holding the daemon lock through
// them would freeze every API request.
type collectedTorrent struct {
	stats    torrent.Stats
	trackers []torrent.Tracker
	maxConns int
}

// peerNoiseReportEvery is how often the demoted peer/tracker errors are
// summarised. They are not printed one by one (see swarmNoiseFilter), so an
// idle log does not hide a growing connectivity problem.
const peerNoiseReportEvery = 30 * time.Minute

// reportEngineNoise logs what the engine's log kept out of the way since the
// last report: the demoted peer/tracker errors, and the identical copies the
// engine repeated (see repeatedRecordFilter). It normally runs on the single
// queue-loop goroutine; the timestamp is taken under d.mu so a test (or a
// future caller) ticking concurrently cannot race it.
func (d *Daemon) reportEngineNoise(now time.Time) {
	d.mu.Lock()
	if !d.lastPeerNoiseReport.IsZero() && now.Sub(d.lastPeerNoiseReport) < peerNoiseReportEvery {
		d.mu.Unlock()
		return
	}
	d.lastPeerNoiseReport = now
	d.mu.Unlock()
	if line := formatPeerNoise(peerNoiseCounters.drain()); line != "" {
		logfDebug("peer noise: %s", line)
	}
	if line := formatRepeatedRecords(drainRepeatedRecords(), peerNoiseReportEvery); line != "" {
		logfWarn("%s", line)
	}
}

// engineErrorMaxAttempts bounds the automatic retries of a torrent stopped
// by a transient engine error; past it the error becomes permanent and the
// torrent waits for a hand resume, as it always did.
const engineErrorMaxAttempts = 5

// engineErrorBackoff spaces those retries:
// 5s, 15s, 45s, 2m, 5m (attempt is 1-based).
func engineErrorBackoff(attempt int) time.Duration {
	delays := []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute, 5 * time.Minute}
	if attempt < 1 {
		attempt = 1
	}
	if attempt > len(delays) {
		attempt = len(delays)
	}
	return delays[attempt-1]
}

// isFatalEngineError reports whether an engine error will not fix itself by
// retrying (a malformed torrent, an unsupported piece size): those keep the
// old behaviour of a permanent meta.Error. Everything else — a disk
// unmounted for a moment, a network error, a timeout — is treated as
// transient and retried with backoff, because blocking the torrent forever
// for a hiccup cost more than a bounded retry ever did.
func isFatalEngineError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"invalid torrent", "corrupt torrent", "bad info", "unsupported piece",
		"info hash mismatch", "not a torrent", "malformed",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// resetEngineErrorRetry forgets a torrent's transient-error tries: it is
// running again, so the error proved transient.
func resetEngineErrorRetry(rt *runtimeInfo) {
	rt.errAttempts = 0
	rt.errNext = time.Time{}
	rt.errCounted = false
}

// noteEngineErrorRetryStarted records that the queue successfully started a
// torrent waiting out a transient-error backoff: the reported error has been
// acted on, so if it (re)appears afterwards it counts as a new failure. The
// attempt count itself is kept until a run succeeds (resetEngineErrorRetry),
// so an instantly failing restart keeps climbing the backoff schedule.
func noteEngineErrorRetryStarted(rt *runtimeInfo) {
	rt.errCounted = false
}

// noteEngineErrorStartOutcome releases the errCounted latch only when the
// start the queue planned actually succeeded. A failed Start keeps the latch
// set: the torrent never ran, so the error it still reports is the same stale
// one and must not be counted as a fresh failure on the next tick — with
// errNext already cleared, engineErrorStep then simply keeps it eligible
// (awaiting its start) without recounting or re-arming the backoff. The
// caller holds d.mu.
func noteEngineErrorStartOutcome(rt *runtimeInfo, started bool) {
	if started {
		noteEngineErrorRetryStarted(rt)
	}
}

// engineErrorStep advances the bounded retry of a torrent stopped with an
// engine error, for one tick. It is the whole decision in one place so it can
// be unit tested without a tick:
//
//   - a fatal error becomes permanent (meta.Error) at once;
//   - a transient error is counted when it (re)appears — errCounted goes
//     from false to true — and arms the growing backoff; past the attempt
//     cap it becomes permanent;
//   - while the backoff runs, tick calls keep returning with errNext set, so
//     the queue plan excludes the torrent;
//   - when errNext expires, the latch is cleared (errNext, and any error
//     recorded on the torrent) in this same tick, so the queue plan built
//     right after includes the torrent and the queue actually starts it.
//     errCounted deliberately stays set until that start actually succeeds
//     (noteEngineErrorStartOutcome on the Start outcome; a failed Start
//     keeps the latch, so the stale error is not recounted): the stopped
//     engine keeps reporting the
//     same error while the torrent waits for a free slot, and counting
//     those re-reads would burn the attempts on a stale error and re-arm
//     the backoff in front of the queue forever — the retry would never
//     start.
//
// The caller holds d.mu.
func (d *Daemon) engineErrorStep(rt *runtimeInfo, meta *torrentMeta, name string, statsErr error, running, moving bool, now time.Time) {
	if running {
		resetEngineErrorRetry(rt)
		return
	}
	if statsErr == nil || moving {
		// No error reported (any more): the episode is over without a run.
		// Forget that it was counted, but keep the attempt count — only a
		// run proves the error transient.
		if statsErr == nil {
			rt.errCounted = false
			rt.errNext = time.Time{}
		}
		return
	}
	if meta.Error != "" {
		return // already permanent (or blocked by an unrelated error)
	}
	if isFatalEngineError(statsErr) {
		meta.Error = statsErr.Error()
		rt.errNext = time.Time{}
		rt.errCounted = false
		d.dirty = true
		logfError("%s stopped with an error: %s", name, meta.Error)
		return
	}
	if rt.errCounted {
		if !rt.errNext.IsZero() && now.Before(rt.errNext) {
			return // backoff still running: the queue must not start it yet
		}
		// The backoff expired (or was already cleared while this torrent
		// waits for the queue to start it): clear the latch now so this
		// very tick's queue plan includes it.
		rt.errNext = time.Time{}
		meta.Error = ""
		return
	}
	// The error (re)appeared after a run (or a start): count this failure.
	rt.errAttempts++
	rt.errCounted = true
	if rt.errAttempts > engineErrorMaxAttempts {
		meta.Error = statsErr.Error()
		rt.errNext = time.Time{}
		rt.errCounted = false
		d.dirty = true
		logfError("%s stopped with an error and was tried %d times, so it stays stopped until it is resumed by hand: %s", name, engineErrorMaxAttempts, meta.Error)
		return
	}
	rt.errNext = now.Add(engineErrorBackoff(rt.errAttempts))
	logfWarn("%s stopped with an error and will be tried again in %s: %s", name, rt.errNext.Sub(now).Round(time.Second), statsErr.Error())
}

func (d *Daemon) tick(now time.Time) {
	d.reportEngineNoise(now)
	// Phase 1: sample the run loops without d.mu.
	d.mu.Lock()
	session := d.session
	d.mu.Unlock()
	if session == nil {
		return
	}
	// The engine's session counters feed the lifetime totals and the speed
	// history; sampled here, outside d.mu, like the per-torrent calls.
	engineStats := session.Stats()
	torrents := session.ListTorrents()
	collected := d.sampleTorrents(torrents)
	// statfs on the download dir can block on a network mount: classify it
	// outside d.mu.
	d.refreshStorageClass(now)
	// The automatic peer cap depends on the machine (cores, memory) and is
	// recomputed on its own slower clock; do its reads before taking d.mu.
	autoLimits := d.autoConnectionsBase(now, len(torrents))
	// The disk guard reads the free space of the storage folders, also with
	// statfs: outside d.mu too. The folder set is built only when the 15-second
	// pass is due; on the other ticks it was a full state scan for nothing.
	guardMin := d.disk.threshold()
	if d.disk.due(now) {
		guardPaths, minFree := d.diskGuardPaths()
		guardMin = minFree
		d.disk.refresh(now, guardPaths, minFree, false)
	}
	// Drop trackers that have been failing for too long. It takes d.mu through
	// setTrackers, so it must run outside the section below.
	d.updateTrackerHealth(collected, now)

	// Phase 2: apply the samples under d.mu.
	d.mu.Lock()
	if d.session != session {
		d.mu.Unlock()
		return
	}
	if d.restartPending && len(d.moving) == 0 {
		// The session is rebuilt: the samples belong to the old handles. The
		// next tick (the config change pokes the queue) samples the new ones.
		d.restartSessionLocked()
		d.mu.Unlock()
		return
	}
	cfg := d.state.Config
	slowAfter := time.Duration(cfg.SlowAfterSecs) * time.Second

	torrents = d.session.ListTorrents()
	statsOf := make(map[string]torrent.Stats, len(torrents))
	capsOf := make(map[string]int, len(torrents))
	for _, t := range torrents {
		if sample, ok := collected[t.ID()]; ok {
			statsOf[t.ID()] = d.adjustStatsLocked(t, sample.stats)
			capsOf[t.ID()] = sample.maxConns
		}
	}
	if autoLimits.perTorrent > 0 {
		d.applyAutoConnectionsLocked(now, torrents, statsOf, capsOf, autoLimits)
	}
	var totalDown, totalUp int64
	for _, stats := range statsOf {
		totalDown += int64(stats.Speed.Download)
		totalUp += int64(stats.Speed.Upload)
	}
	d.peakDown = max(d.peakDown, totalDown)
	d.peakUp = max(d.peakUp, totalUp)
	// The controller needs the current rates, not the all-time peaks.
	wasLoading := autoSpeedLoading(d.rateDown, d.rateUp)
	d.rateDown = int64(engineStats.SpeedDownload)
	d.rateUp = int64(engineStats.SpeedUpload)
	if !wasLoading && autoSpeedLoading(d.rateDown, d.rateUp) {
		// The line starts loading: the resting probe must not wait for its
		// half-minute round to see the queue grow.
		d.wakeAutoSpeed()
	}
	positions := d.queuePositionsLocked(torrents, statsOf)

	handles := make(map[string]*torrent.Torrent, len(torrents))
	items := make([]queue.Item, 0, len(torrents))
	var aggregate int64
	queued := 0
	activeDownloads, activeSeeds := 0, 0
	var pendingStops []*torrent.Torrent
	var pendingSelectOnly []selectOnlyJob
	var pendingRemovals []string
	var pendingPostProcess []string
	var pendingRechecks []string
	for _, t := range torrents {
		id := t.ID()
		stats, ok := statsOf[id]
		if !ok || d.adding[id] {
			// Added between the two phases, or still being added by d.add:
			// handled on the next tick.
			continue
		}
		handles[id] = t
		meta := d.metaLocked(t)
		rt := d.runtimeLocked(id)
		running := isRunning(stats.Status)
		complete := isComplete(stats)
		if running {
			if complete {
				activeSeeds++
			} else {
				activeDownloads++
			}
		}

		if complete && meta.CompletedAt.IsZero() && stats.Status != torrent.Verifying {
			// With the recheck on, completion is announced only after the
			// data has been verified: Gextto's completion actions (archive,
			// rename, move) must not start on data a bad disk still has to
			// prove. The flag is set first, so the next ticks do not start the
			// check again; the torrent completes for good once it passes.
			if !meta.RecheckedOnComplete && d.recheckOnCompleteEnabled() {
				meta.RecheckedOnComplete = true
				d.dirty = true
				pendingRechecks = append(pendingRechecks, id)
			} else {
				meta.CompletedAt = now
				d.dirty = true
				// Only a download that moved data now is news; a torrent added
				// over files already on disk completes at its first check.
				if stats.Bytes.Downloaded > 0 {
					d.notify("download_complete", map[string]any{"name": stats.Name, "hash": id})
				}
				if !meta.PostProcessed && d.postProcessEnabled() {
					meta.PostProcessed = true
					d.dirty = true
					pendingPostProcess = append(pendingPostProcess, id)
				}
			}
		}
		// export_dir / export_dir_fin: copy the .torrent once the metadata is
		// known and again on completion.
		d.maybeExport(t, meta, stats, complete)
		// Global seeding limits: pause (or remove) a seeding torrent that
		// reached the configured share ratio, seeding time or inactivity.
		// Only in standalone: in managed mode Gextto owns the whole seed policy
		// (per-torrent limits, seed rules, archives at end of seed) and a
		// second enforcer here fought it — a torrent paused by one side was
		// resumed by the other every few seconds.
		if complete && running && d.opts.Mode == ModeStandalone {
			remove, idle, reached := d.seedLimitStop(rt, meta, stats, now)
			if reached {
				if !meta.SeedLimitNotice {
					meta.SeedLimitNotice = true
					d.dirty = true
					if idle {
						logf("%s uploaded nothing for the inactive seeding time", stats.Name)
					} else {
						logf("%s reached the seeding limit", stats.Name)
					}
				}
				if remove {
					pendingRemovals = append(pendingRemovals, id)
				} else {
					meta.UserPaused = true
					d.dirty = true
					pendingStops = append(pendingStops, t)
					running = false
				}
			}
		}
		if !running && !d.moving[id] {
			// A transient engine error (a disk unmounted for a moment, a
			// network hiccup) must not block the torrent for good, and a
			// fatal one stays permanent: engineErrorStep counts a failure
			// when the error (re)appears, arms the backoff, and — the part
			// that makes the retry actually happen — clears the latch in
			// the tick where the backoff expires, so the queue plan below
			// starts the torrent in that same tick instead of re-arming
			// the backoff in front of it forever.
			d.engineErrorStep(rt, meta, stats.Name, stats.Error, false, false, now)
		}
		if meta.StopAtMetadata && stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0 {
			meta.StopAtMetadata = false
			meta.UserPaused = true
			d.dirty = true
			if running {
				pendingStops = append(pendingStops, t)
				running = false
			}
		}
		// A magnet's file list arrives after the add: the pre-download check
		// runs here once, and a strong sign stops the torrent before the data.
		if !meta.PayloadChecked && stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0 {
			d.inspectPayloadLocked(t, meta)
			if meta.UserPaused && len(meta.Suspicious) > 0 && running {
				pendingStops = append(pendingStops, t)
				running = false
			}
		}
		// BEP 53: once metadata is available, turn the magnet "so" selection
		// into explicit file priorities (recording it in the state and the UI).
		if len(meta.SelectOnly) > 0 && stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0 {
			pendingSelectOnly = append(pendingSelectOnly, selectOnlyJob{id: id, wanted: meta.SelectOnly})
			meta.SelectOnly = nil
			d.dirty = true
		}
		if !meta.ProbeUntil.IsZero() && now.After(meta.ProbeUntil) {
			meta.ProbeUntil = time.Time{}
			d.dirty = true
		}

		if running {
			// Running again proves the error transient: forget its tries.
			resetEngineErrorRetry(rt)
			if rt.startedAt.IsZero() {
				rt.startedAt = now
			}
			rate := int64(stats.Speed.Download)
			if complete {
				rate = int64(stats.Speed.Upload)
			}
			if rate >= cfg.SlowRate || stats.Status == torrent.Verifying || stats.Status == torrent.Allocating {
				rt.lastActive = now
			}
			base := rt.startedAt
			if rt.lastActive.After(base) {
				base = rt.lastActive
			}
			rt.slow = now.Sub(base) >= slowAfter
			if !complete {
				aggregate += int64(stats.Speed.Download)
			}
			sample := collected[id]
			d.applySwarmLocked(meta, rt, now, sample.stats.Peers.Seeds, sample.trackers)
		} else {
			rt.startedAt = time.Time{}
			rt.lastActive = time.Time{}
			rt.slow = false
			rt.numSeeds = 0
		}

		probing := !meta.ProbeUntil.IsZero()
		// While a transient-error backoff runs out, the queue must not
		// restart the torrent early: it stays out of the plan below.
		retryWait := !rt.errNext.IsZero() && now.Before(rt.errNext)
		blocked := meta.UserPaused || meta.Parked || meta.Error != "" || d.moving[id] || retryWait
		item := queue.Item{
			ID:        id,
			Complete:  complete,
			Running:   running,
			Managed:   !blocked && !meta.Pinned && !probing,
			Forced:    !blocked && (meta.Pinned || probing),
			Slow:      rt.slow,
			RotatedAt: meta.RotatedAt,
			Pos:       meta.Pos,
			// A magnet resolving its info dict has a budget of its own.
			Metadata: !complete && stats.Status == torrent.DownloadingMetadata,
		}
		if d.moving[id] || (meta.UserPaused && stats.Verifying && meta.Error == "") {
			// The mover or an explicit recheck of a paused torrent owns this
			// entry: the queue neither starts nor stops it.
			continue
		}
		if retryWait {
			// The backoff after a transient error has not run out: the
			// queue neither starts nor stops this torrent yet.
			continue
		}
		// Disk guard: an unfinished download on a folder low on space waits,
		// outside the queue, until space returns (then the queue resumes it).
		rt.diskWait = !complete && !meta.UserPaused && guardMin > 0 && d.disk.isLow(d.savePathOf(meta))
		if rt.diskWait {
			if running {
				pendingStops = append(pendingStops, t)
			}
			continue
		}
		if item.Managed && !complete && !running {
			queued++
		}
		items = append(items, item)
	}

	d.limits = d.dyn.Limits(cfg, aggregate, queued, now)
	d.adaptCacheLocked(now, activeDownloads, activeSeeds, aggregate)
	d.applyEffectiveSpeedLimitsLocked(now)
	d.applyTrackerListLocked(statsOf)
	plan := queue.PlanQueue(items, d.limits, cfg, now)
	for _, id := range plan.Rotate {
		if meta, ok := d.state.Torrents[id]; ok {
			meta.RotatedAt = now
			meta.Pos = d.nextPosLocked()
			d.dirty = true
			// The same torrents are rotated again at every pass: one line per
			// torrent per pass said nothing new (rotate_report.go).
			if line := d.noteRotationLocked(now, id, statsOf[id].Name); line != "" {
				logf("%s", line)
			}
		}
	}
	for _, id := range plan.Stop {
		if t := handles[id]; t != nil {
			pendingStops = append(pendingStops, t)
		}
	}
	// Start and stop are issued outside d.mu: the engine's sendCommand waits on the
	// torrent run loop, which can be busy on storage I/O. The queue retries on
	// the next tick, so a delayed action is not lost.
	var pendingStarts []*torrent.Torrent
	for _, id := range plan.Start {
		t := handles[id]
		if t == nil {
			continue
		}
		pendingStarts = append(pendingStarts, t)
		rt := d.runtimeLocked(id)
		// The transient-error latch is released in phase 3 only if this
		// start actually succeeds (noteEngineErrorStartOutcome): releasing
		// it here, on the plan alone, would recount the same stale error
		// on the next tick when Start fails and the torrent never ran.
		rt.startedAt = now
		rt.lastActive = time.Time{}
		if meta, ok := d.state.Torrents[id]; ok {
			if !meta.RotatedAt.IsZero() {
				meta.RotatedAt = time.Time{}
				d.dirty = true
			}
			// A torrent the queue starts again can reach the limit again: the
			// pause is news each time, not just the first.
			meta.SeedLimitNotice = false
		}
	}
	// The tick only asks the saver for a write: the whole state is marshaled
	// and written by the saver goroutine, outside the lock, at most once per
	// debounce window (state_save.go). A tick must never wait on the state file.
	if d.dirty {
		d.scheduleSaveLocked()
	}
	// Publish the snapshot for the lock-free read path.
	views := make([]torrentInfo, 0, len(handles))
	for _, t := range torrents {
		id := t.ID()
		stats, ok := statsOf[id]
		if !ok {
			continue
		}
		views = append(views, d.infoLocked(t, stats, len(collected[id].trackers), d.runtimeLocked(id), d.moving[id], positions))
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Hash < views[j].Hash })
	saveLifetime := d.accumulateLifetimeLocked(now, engineStats.BytesDownloaded, engineStats.BytesUploaded)
	d.rateHist.add(now, int64(engineStats.SpeedDownload), int64(engineStats.SpeedUpload))
	d.publishViewsLocked(views)
	d.mu.Unlock()

	// Return the heap of a finished burst when no download is running (gc.go).
	// Uploads do not hold it: a seeding torrent would otherwise keep the whole
	// download burst resident forever.
	downloading := aggregate >= cfg.SlowRate
	d.maybeReleaseMemory(now, downloading)

	// The lifetime flush does file I/O: outside d.mu, and only on its cadence.
	if saveLifetime {
		d.saveLifetime()
	}

	// Phase 3: act on the run loops without holding d.mu.
	for _, t := range pendingStops {
		if err := t.Stop(); err != nil {
			logfError("cannot stop «%s»: %v", t.ID(), err)
		}
	}
	for _, t := range pendingStarts {
		if err := t.Start(); err != nil {
			// The torrent never ran: keep the errCounted latch set so the
			// stale error it still reports is not recounted next tick.
			logfError("cannot start «%s»: %v", t.ID(), err)
			continue
		}
		d.mu.Lock()
		noteEngineErrorStartOutcome(d.runtimeLocked(t.ID()), true)
		d.mu.Unlock()
	}
	for _, job := range pendingSelectOnly {
		d.applySelectOnly(job.id, job.wanted)
	}
	for _, id := range pendingRemovals {
		if err := d.remove(id, false); err != nil {
			logfError("cannot remove «%s» after its seed limit: %v", id, err)
		}
	}
	// Completion actions run outside d.mu: the move stops the torrent and the
	// command may take minutes.
	for _, id := range pendingPostProcess {
		go d.runPostProcess(id)
	}
	// Rechecks run outside d.mu, verify() takes it again: the torrent stops,
	// verifies and the queue resumes it on a later tick.
	for _, id := range pendingRechecks {
		logf("checking the data of «%s» before seeding it", statsOf[id].Name)
		if err := d.verify(id); err != nil {
			logfError("cannot check the data of «%s»: %v", statsOf[id].Name, err)
		}
	}
	// Watch folders (standalone): scan and add dropped .torrent files.
	d.maybeScanWatchFolders(now)
}

// applySwarmLocked records the peer count sampled this tick and, once a minute,
// the tracker scrape. The peers and trackers are collected outside d.mu (see
// tick); the swarm size survives a stop so a parked torrent keeps its
// diagnosis.
func (d *Daemon) applySwarmLocked(meta *torrentMeta, rt *runtimeInfo, now time.Time, seeds int, trackers []torrent.Tracker) {
	rt.numSeeds = seeds
	if now.Sub(rt.lastTracker) < time.Minute {
		return
	}
	rt.lastTracker = now
	swarmSeeds, swarmPeers, working := -1, -1, false
	rt.tracker = ""
	for _, tracker := range trackers {
		if tracker.Status != torrent.Working {
			continue
		}
		if !working {
			rt.tracker = tracker.URL
		}
		working = true
		if tracker.Seeders > swarmSeeds {
			swarmSeeds = tracker.Seeders
		}
		if tracker.Leechers > swarmPeers {
			swarmPeers = tracker.Leechers
		}
	}
	if working && (meta.SwarmSeeds != swarmSeeds || meta.SwarmPeers != swarmPeers) {
		meta.SwarmSeeds = swarmSeeds
		meta.SwarmPeers = swarmPeers
		d.dirty = true
	}
}

// ---------------------------------------------------------------------------
// views
// ---------------------------------------------------------------------------

type torrentInfo struct {
	Hash     string `json:"hash"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	SavePath string `json:"save_path"`
	// ContentPath is where the content is: the content root under the save
	// path, or the save path itself for a NoSubfolder multi-file torrent.
	ContentPath    string  `json:"content_path,omitempty"`
	Progress       float64 `json:"progress"`
	TotalSize      int64   `json:"total_size"`
	TotalDone      int64   `json:"total_done"`
	DownloadRate   int64   `json:"download_rate"`
	UploadRate     int64   `json:"upload_rate"`
	Downloaded     int64   `json:"downloaded"`
	Uploaded       int64   `json:"uploaded"`
	SeedingSeconds int64   `json:"seeding_seconds"`
	ActiveSeconds  int64   `json:"active_seconds"`
	// LastActive is the Unix time of the last data movement (0 = never/unknown).
	LastActive     int64  `json:"last_active"`
	ETASeconds     int64  `json:"eta_seconds"`
	CurrentTracker string `json:"current_tracker,omitempty"`
	QueuePosition  int    `json:"queue_position"`
	TrackersCount  int    `json:"trackers_count"`
	NumPeers       int    `json:"num_peers"`
	NumSeeds       int    `json:"num_seeds"`
	// Addresses found per peer source, so a page can say which source works
	// for the torrent instead of only whether it is switched on.
	AddrTracker int `json:"addr_tracker"`
	AddrDHT     int `json:"addr_dht"`
	AddrPEX     int `json:"addr_pex"`
	AddrLSD     int `json:"addr_lsd"`
	// Suspicious lists what the pre-download check found; PayloadHeld says it
	// stopped the torrent until the person decides.
	Suspicious    []string `json:"suspicious,omitempty"`
	PayloadHeld   bool     `json:"payload_held,omitempty"`
	NumComplete   int      `json:"num_complete"`
	NumIncomplete int      `json:"num_incomplete"`
	SeedRatio     float64  `json:"seed_ratio"`
	SeedDays      int64    `json:"seed_days"`
	// Unexported on purpose: these keep the qBittorrent minute precision out
	// of the frozen /api/v1 shape while qbitView still sees them.
	seedMinutes     *int64
	inactiveMinutes *int64
	// Per-torrent speed limits in KiB/s: -1 global, 0 unlimited.
	DownloadLimitKib int64 `json:"download_limit_kib"`
	UploadLimitKib   int64 `json:"upload_limit_kib"`
	HasMetadata      bool  `json:"has_metadata"`
	AutoManaged      bool  `json:"auto_managed"`
	Sequential       bool  `json:"sequential"`
	FirstLast        bool  `json:"first_last"`
	SuperSeeding     bool  `json:"super_seeding"`
	// SeedMode: added without the initial check; pieces are checked as they
	// are first uploaded (qBittorrent skip_checking).
	SeedMode bool `json:"seed_mode,omitempty"`
	// Per-torrent peer options: the share of a limited line in percent (100
	// = normal) and the DHT, PEX and LSD switches (true = on).
	BandwidthWeight int  `json:"bandwidth_weight"`
	DHT             bool `json:"dht"`
	PEX             bool `json:"pex"`
	LSD             bool `json:"lsd"`
	// noLSD keeps the torrent out of Local Service Discovery (the zero value
	// of a view built elsewhere means "announce").
	noLSD  bool
	Pinned bool `json:"pinned"`
	Parked bool `json:"parked"`
	// DiskWait: paused by the disk guard until the folder has space again.
	DiskWait       bool   `json:"disk_wait,omitempty"`
	Probing        bool   `json:"probing"`
	Slow           bool   `json:"slow"`
	Private        bool   `json:"private"`
	TorrentVersion string `json:"torrent_version"`
	// MagnetXTH is the xt topic of the magnet that names this torrent: btih for
	// a v1 torrent or a hybrid, btmh with the full SHA-256 for a v2-only one.
	MagnetXTH string `json:"magnet_xth"`
	// BEP 38 hints (see bep38.go): the collections the torrent belongs to and
	// the info hashes of torrents that might share files, both read-only.
	Collections     []string `json:"collections,omitempty"`
	Similar         []string `json:"similar,omitempty"`
	PiecesTotal     uint32   `json:"pieces_total"`
	PiecesHave      uint32   `json:"pieces_have"`
	PiecesAvailable uint32   `json:"pieces_available"`
	PiecesChecked   uint32   `json:"pieces_checked"`
	PieceLength     uint32   `json:"piece_length"`
	Wasted          int64    `json:"wasted"`
	Allocated       int64    `json:"allocated"`
	FileCount       int      `json:"file_count"`
	Error           string   `json:"error,omitempty"`
	AddedAt         int64    `json:"added_at"`
	CompletedAt     int64    `json:"completed_at,omitempty"`
	// Category and Tags are the qBittorrent-style labels (standalone mode).
	Category string   `json:"category,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	AutoTMM  bool     `json:"auto_tmm"`
}

// stateFor maps the engine's status and gx-torrent's flags onto Gextto's states.
func stateFor(meta *torrentMeta, stats torrent.Stats, moving bool) string {
	switch {
	case moving:
		return "moving"
	case meta.Error != "":
		return "error"
	case meta.Parked:
		return "stalled"
	}
	switch stats.Status {
	case torrent.Verifying:
		return "checking_files"
	case torrent.DownloadingMetadata:
		return "downloading_metadata"
	case torrent.Downloading, torrent.Allocating:
		return "downloading"
	case torrent.Seeding:
		return "seeding"
	}
	// Stopped or stopping. A download the queue set aside for moving no data
	// stays "stalled" until it runs again, so Gextto's stall clock keeps going.
	if !meta.RotatedAt.IsZero() && !isComplete(stats) {
		return "stalled"
	}
	return "paused"
}

// trackers is the tracker count, read with the stats: asking the run loop here
// would call it under d.mu, and once more per torrent per tick.
func (d *Daemon) infoLocked(t *torrent.Torrent, stats torrent.Stats, trackers int, rt *runtimeInfo, moving bool, queuePos map[string]int) torrentInfo {
	meta := d.metaLocked(t)
	if meta.Version == "" && stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0 {
		if data, err := t.Torrent(); err == nil && len(data) > 0 {
			// The engine handles v1 and the v1 side of hybrid torrents; the raw
			// metainfo carries "meta version" only when a v2 layer is present.
			if bytes.Contains(data, []byte("12:meta versioni2e")) {
				if bytes.Contains(data, []byte("6:pieces")) {
					meta.Version = "hybrid"
				} else {
					meta.Version = "v2"
				}
			} else {
				meta.Version = "v1"
			}
			d.dirty = true
		}
	}
	torrentVersion := meta.Version
	if torrentVersion == "" {
		torrentVersion = "v1"
	}
	progress := 0.0
	if stats.Bytes.Total > 0 {
		progress = float64(stats.Bytes.Completed) * 100 / float64(stats.Bytes.Total)
	}
	eta := int64(-1)
	if stats.ETA != nil {
		eta = int64(stats.ETA.Seconds())
	}
	pos, ok := queuePos[t.ID()]
	if !ok {
		pos = -1
	}
	info := torrentInfo{
		Hash:             t.InfoHash().String(),
		ID:               t.ID(),
		Name:             stats.Name,
		State:            stateFor(meta, stats, moving),
		SavePath:         meta.SavePath,
		ContentPath:      payloadContentPath(t, meta, stats.Name),
		Progress:         progress,
		TotalSize:        stats.Bytes.Total,
		TotalDone:        stats.Bytes.Completed,
		DownloadRate:     int64(stats.Speed.Download),
		UploadRate:       int64(stats.Speed.Upload),
		Downloaded:       stats.Bytes.Downloaded,
		Uploaded:         stats.Bytes.Uploaded,
		SeedingSeconds:   int64(stats.SeededFor.Seconds()),
		ETASeconds:       eta,
		QueuePosition:    pos,
		NumPeers:         stats.Peers.Total,
		Suspicious:       meta.Suspicious,
		PayloadHeld:      meta.UserPaused && len(meta.Suspicious) > 0,
		AddrTracker:      stats.Addresses.Tracker,
		AddrDHT:          stats.Addresses.DHT,
		AddrPEX:          stats.Addresses.PEX,
		AddrLSD:          stats.Addresses.LSD,
		BandwidthWeight:  stats.BandwidthWeight,
		DHT:              !stats.NoDHT && !stats.Private,
		PEX:              !stats.NoPEX && !stats.Private,
		LSD:              !meta.NoLSD && !stats.Private,
		noLSD:            meta.NoLSD,
		NumSeeds:         rt.numSeeds,
		CurrentTracker:   rt.tracker,
		TrackersCount:    trackers,
		NumComplete:      meta.SwarmSeeds,
		NumIncomplete:    meta.SwarmPeers,
		SeedRatio:        meta.SeedRatio,
		SeedDays:         meta.SeedDays,
		seedMinutes:      meta.SeedMinutes,
		inactiveMinutes:  meta.InactiveMinutes,
		DownloadLimitKib: kibOrInherit(meta.DownloadLimitKib),
		UploadLimitKib:   kibOrInherit(meta.UploadLimitKib),
		HasMetadata:      stats.Status != torrent.DownloadingMetadata && stats.Bytes.Total > 0,
		AutoManaged:      !meta.UserPaused && !meta.Parked && !meta.Pinned,
		AutoTMM:          meta.AutoTMM,
		Sequential:       meta.Sequential,
		FirstLast:        meta.FirstLast,
		SuperSeeding:     meta.SuperSeeding,
		SeedMode:         stats.SeedMode,
		Pinned:           meta.Pinned,
		Parked:           meta.Parked,
		DiskWait:         rt != nil && rt.diskWait,
		Probing:          !meta.ProbeUntil.IsZero(),
		Slow:             rt.slow,
		Private:          stats.Private,
		TorrentVersion:   torrentVersion,
		MagnetXTH:        t.MagnetXTH(),
		Collections:      t.Collections(),
		Similar:          similarHex(t.SimilarTorrents()),
		PiecesTotal:      stats.Pieces.Total,
		PiecesHave:       stats.Pieces.Have,
		PiecesAvailable:  stats.Pieces.Available,
		PiecesChecked:    stats.Pieces.Checked,
		PieceLength:      stats.PieceLength,
		Wasted:           stats.Bytes.Wasted,
		Allocated:        stats.Bytes.Allocated,
		FileCount:        stats.FileCount,
		Error:            meta.Error,
		AddedAt:          meta.AddedAt.Unix(),
		Category:         meta.Category,
		Tags:             meta.Tags,
	}
	if info.Error == "" && stats.Error != nil {
		info.Error = stats.Error.Error()
	}
	if !rt.startedAt.IsZero() {
		info.ActiveSeconds = int64(time.Since(rt.startedAt).Seconds())
	}
	if !rt.lastActive.IsZero() {
		info.LastActive = rt.lastActive.Unix()
	}
	if !meta.CompletedAt.IsZero() {
		info.CompletedAt = meta.CompletedAt.Unix()
	}
	return info
}

// queuePositionsLocked numbers the queue-managed downloads (0 = next to run).
// statsOf holds the already-adjusted per-torrent stats, so this never queries
// a torrent run loop.
func (d *Daemon) queuePositionsLocked(torrents []*torrent.Torrent, statsOf map[string]torrent.Stats) map[string]int {
	type entry struct {
		id  string
		pos int64
	}
	var list []entry
	for _, t := range torrents {
		stats, ok := statsOf[t.ID()]
		if !ok {
			continue
		}
		meta := d.metaLocked(t)
		if meta.UserPaused || meta.Parked || meta.Pinned || meta.Error != "" {
			continue
		}
		if isComplete(stats) {
			continue
		}
		list = append(list, entry{t.ID(), meta.Pos})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].pos != list[j].pos {
			return list[i].pos < list[j].pos
		}
		return list[i].id < list[j].id
	})
	out := make(map[string]int, len(list))
	for index, item := range list {
		out[item.id] = index
	}
	return out
}

// buildViewsLocked rebuilds the torrent view list. Callers hold d.mu. It
// queries the torrent run loops (statsLocked); the tick path passes samples
// collected outside the lock through the same helpers, so a slow run loop
// cannot stall the read path.
func (d *Daemon) buildViewsLocked() []torrentInfo {
	if d.session == nil {
		return []torrentInfo{}
	}
	torrents := d.session.ListTorrents()
	statsOf := make(map[string]torrent.Stats, len(torrents))
	trackersOf := make(map[string]int, len(torrents))
	for _, t := range torrents {
		statsOf[t.ID()] = d.statsLocked(t)
		trackersOf[t.ID()] = len(t.Trackers())
	}
	return d.assembleViewsLocked(torrents, statsOf, trackersOf)
}

// buildViews is the same list as buildViewsLocked, but takes the run-loop
// round trips before holding d.mu. A handler that mutates state and publishes
// it before answering must not keep every API read and every qBittorrent poll
// waiting on a torrent busy with storage I/O.
func (d *Daemon) buildViews() []torrentInfo {
	d.mu.Lock()
	session := d.session
	d.mu.Unlock()
	if session == nil {
		return []torrentInfo{}
	}
	torrents := session.ListTorrents()
	statsOf := make(map[string]torrent.Stats, len(torrents))
	trackersOf := make(map[string]int, len(torrents))
	for _, t := range torrents {
		statsOf[t.ID()] = t.Stats()
		trackersOf[t.ID()] = len(t.Trackers())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session != session {
		// A session restart replaced the handles while the samples were being
		// read: the fresh session is rare, so rebuild under the lock here.
		return d.buildViewsLocked()
	}
	for _, t := range torrents {
		statsOf[t.ID()] = d.adjustStatsLocked(t, statsOf[t.ID()])
	}
	return d.assembleViewsLocked(torrents, statsOf, trackersOf)
}

// assembleViewsLocked builds the list from samples already taken from the run
// loops. The caller holds d.mu; nothing in here queries a torrent.
func (d *Daemon) assembleViewsLocked(torrents []*torrent.Torrent, statsOf map[string]torrent.Stats, trackersOf map[string]int) []torrentInfo {
	var totalDown, totalUp int64
	for _, stats := range statsOf {
		totalDown += int64(stats.Speed.Download)
		totalUp += int64(stats.Speed.Upload)
	}
	d.peakDown = max(d.peakDown, totalDown)
	d.peakUp = max(d.peakUp, totalUp)
	positions := d.queuePositionsLocked(torrents, statsOf)
	out := make([]torrentInfo, 0, len(torrents))
	for _, t := range torrents {
		stats, ok := statsOf[t.ID()]
		if !ok {
			continue
		}
		out = append(out, d.infoLocked(t, stats, trackersOf[t.ID()], d.runtimeLocked(t.ID()), d.moving[t.ID()], positions))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out
}

// publishViewsLocked stores the view list for the lock-free readers.
func (d *Daemon) publishViewsLocked(views []torrentInfo) {
	d.snapMu.Lock()
	d.snapshot = views
	d.snapMu.Unlock()
}

// snapshotViews returns a copy of the last published view list. It never takes
// d.mu nor touches a torrent run loop, so the REST list and the web page keep
// answering even while the queue is blocked on storage I/O.
func (d *Daemon) snapshotViews() []torrentInfo {
	d.snapMu.RLock()
	defer d.snapMu.RUnlock()
	out := make([]torrentInfo, len(d.snapshot))
	copy(out, d.snapshot)
	return out
}

// list builds a fresh view list, publishes it and returns it. Internal callers
// and tests use it; the hot read path uses snapshotViews.
func (d *Daemon) list() []torrentInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	views := d.buildViewsLocked()
	if d.dirty {
		// Building the list is a read path: it asks the saver instead of
		// holding d.mu through a full state write (state_save.go).
		d.scheduleSaveLocked()
	}
	d.publishViewsLocked(views)
	return views
}

// ---------------------------------------------------------------------------
// operations
// ---------------------------------------------------------------------------

var errNotFound = errors.New("torrent not found")

type addRequest struct {
	Magnet      string
	TorrentData []byte
	Destination string
	Paused      bool
	QueueTop    bool
	// Pinned bypasses the queue (qBittorrent "force start"): the torrent runs
	// as soon as it is added, whatever the active-download limit says.
	Pinned bool
	// StopAtMetadata pauses the torrent as soon as its metadata arrives.
	StopAtMetadata bool
	// Sequential downloads pieces in order (streaming) instead of rarest-first.
	Sequential bool
	// FirstLast downloads the ends of every file first.
	FirstLast bool
	// SuperSeeding enables BEP 16 super-seeding, a seeding strategy.
	SuperSeeding bool
	// SeedMode skips the initial check (qBittorrent skip_checking): the data
	// on disk is trusted and each piece is checked when first uploaded.
	SeedMode bool
	// ContentLayout is the qBittorrent content layout (torrent.ContentLayout*);
	// empty = Original.
	ContentLayout string
	SeedRatio     float64
	SeedDays      int64
	// SeedMinutes/InactiveMinutes carry the qBittorrent minute precision.
	// They are pointers because nil means "use SeedDays"/"use global".
	SeedMinutes     *int64
	InactiveMinutes *int64
	// DownloadLimitKib/UploadLimitKib are per-torrent speed limits in KiB/s
	// for a new torrent: nil = inherit the global limit, 0 = unlimited.
	DownloadLimitKib *int64
	UploadLimitKib   *int64
	// Category and Tags are the qBittorrent-style labels (standalone mode).
	Category string
	Tags     []string
	// FilePriorities chooses which files to download (0 = skip, 1..4 normal,
	// 5..7 high), one entry per non-padding file in metadata order. Empty
	// means every file.
	FilePriorities []int
	// AutoTMM: the category decides the save path (qBittorrent autoTMM).
	AutoTMM bool
	// AutoTMMSet marks AutoTMM as explicitly given by the caller: when it is
	// false the add follows the global auto-tmm-enabled default.
	AutoTMMSet bool
}

// autoTMMForAdd resolves the automatic-torrent-management flag of a new torrent:
// an explicit value wins, otherwise the global default (off by default).
func autoTMMForAdd(req addRequest, globalDefault bool) bool {
	if req.AutoTMMSet {
		return req.AutoTMM
	}
	return globalDefault
}

// add registers a torrent stopped and lets the queue start it. A torrent
// already in the session is reported with existing=true and left untouched.
func (d *Daemon) add(req addRequest) (string, bool, error) {
	if len(req.FilePriorities) > 0 {
		wanted := false
		for _, priority := range req.FilePriorities {
			if priority > 0 {
				wanted = true
				break
			}
		}
		if !wanted {
			return "", false, errors.New("select at least one file to download")
		}
	}
	if req.Magnet != "" {
		// The engine reads only the first xt: keep the v1 hash in front so a hybrid
		// magnet whose btmh comes first is still downloadable.
		req.Magnet = normalizeMagnet(req.Magnet)
	}
	dest, err := d.validateDestination(req.Destination)
	if err != nil {
		return "", false, err
	}
	if req.Magnet != "" {
		if hash, ok := magnetInfoHash(req.Magnet); ok {
			d.mu.Lock()
			t, _ := d.findLocked(hash)
			existing := ""
			if t != nil {
				existing = t.InfoHash().String()
			}
			d.mu.Unlock()
			if t != nil {
				// The hash of the torrent already present, which may be the other
				// half of a hybrid's identity: it is what a later lookup finds.
				return existing, true, nil
			}
		}
	}
	id, err := randomID()
	if err != nil {
		return "", false, err
	}
	if err := d.pointLink(id, dest); err != nil {
		return "", false, err
	}

	// The engine call runs without d.mu: a magnet may first resolve a BEP 46
	// DHT item or download its .torrent from an xs=/as= source, seconds during
	// which the API, the page and the queue loop must keep working. The id is
	// marked as being added so the queue loop does not start it before its
	// state (paused, position, …) is recorded below.
	d.mu.Lock()
	session := d.session
	sequential := req.Sequential || d.state.Config.Sequential
	if session != nil {
		if d.adding == nil {
			d.adding = map[string]bool{}
		}
		d.adding[id] = true
	}
	d.mu.Unlock()
	if session == nil {
		_ = os.Remove(d.linkPath(id))
		return "", false, errors.New("session not available")
	}
	layout, ok := torrent.ParseContentLayout(req.ContentLayout)
	if !ok {
		d.mu.Lock()
		delete(d.adding, id)
		d.mu.Unlock()
		_ = os.Remove(d.linkPath(id))
		return "", false, fmt.Errorf("unknown content layout %q", req.ContentLayout)
	}
	opt := &torrent.AddTorrentOptions{ID: id, Stopped: true, Sequential: sequential, FirstLast: req.FirstLast, SuperSeeding: req.SuperSeeding, SeedMode: req.SeedMode, ContentLayout: layout}
	var t *torrent.Torrent
	if req.Magnet != "" {
		t, err = session.AddURI(req.Magnet, opt)
	} else {
		t, err = session.AddTorrent(strings.NewReader(string(req.TorrentData)), opt)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.adding, id)
	if err == nil && d.session != session {
		// The session was rebuilt meanwhile (a network/port change): the torrent
		// went with the old one.
		err = errors.New("the session restarted while adding the torrent: add it again")
	}
	if err != nil {
		_ = os.Remove(d.linkPath(id))
		return "", false, err
	}
	hash := t.InfoHash().String()
	// The engine accepts the same files twice: keep the first one, also when the
	// two adds used the different halves of a hybrid's identity. Removing the
	// duplicate only unlinks its symlink, never the payload.
	for _, other := range d.session.ListTorrents() {
		if other.ID() == id {
			continue
		}
		otherHash := other.InfoHash().String()
		if torrentAnswersTo(other, hash) || torrentAnswersTo(t, otherHash) {
			if err := d.session.RemoveTorrent(id, false); err != nil {
				logfError("cannot drop duplicate %s: %v", id, err)
			}
			// The duplicate's link must not stay behind in LinkDir: every
			// other error path of add removes it, and an orphaned link per
			// duplicate add would accumulate there.
			_ = os.Remove(d.linkPath(id))
			return otherHash, true, nil
		}
	}
	pos := d.nextPosLocked()
	if req.QueueTop {
		for _, other := range d.state.Torrents {
			if other.Pos <= pos {
				pos = other.Pos - 1
			}
		}
	}
	d.state.Torrents[id] = &torrentMeta{
		ID: id, Hash: hash, SavePath: dest, AddedAt: time.Now(), Pos: pos,
		UserPaused: req.Paused, Pinned: req.Pinned,
		StopAtMetadata: req.StopAtMetadata && !isComplete(d.statsLocked(t)),
		Sequential:     req.Sequential || d.state.Config.Sequential,
		FirstLast:      req.FirstLast,
		// SuperSeeding is a per-torrent seeding strategy, not a queue default.
		SuperSeeding:  req.SuperSeeding,
		ContentLayout: contentLayoutMeta(layout),
		// BEP 53 "so": keep the magnet's file selection to apply when metadata
		// arrives (the engine already uses it as a seed meanwhile).
		SelectOnly: t.SelectOnly(),
		// Files chosen in the add dialog: recorded before the queue starts the
		// torrent, so the engine reads the selection on its first run.
		FilePriorities: append([]int(nil), req.FilePriorities...),
		SeedRatio:      req.SeedRatio, SeedDays: req.SeedDays, SwarmSeeds: -1, SwarmPeers: -1,
		SeedMinutes:     req.SeedMinutes,
		InactiveMinutes: req.InactiveMinutes,
		// Per-torrent limits chosen in the add dialog (nil = global).
		DownloadLimitKib: req.DownloadLimitKib, UploadLimitKib: req.UploadLimitKib,
		Category: req.Category,
		Tags:     req.Tags,
		// AutoTMM off by default: an add that does not say otherwise follows the
		// global auto-tmm-enabled default (false unless the operator turns it on).
		AutoTMM: autoTMMForAdd(req, d.settingBool(autoTMMEnabledKey, false)),
		// The tracker list is appended once the metadata says the torrent is
		// public (applyTrackerListLocked), never to a private one.
		TrackerListPending: d.trackerListURL() != "",
	}
	if limit := d.state.Config.MaxConnectionsPerTorrent; limit > 0 {
		t.SetMaxConnections(limit)
	}
	// The limits chosen in the add dialog (or the qBittorrent add's
	// dlLimit/upLimit) hold from the first byte, not only after a restart
	// reapplies the stored ones.
	if req.DownloadLimitKib != nil || req.UploadLimitKib != nil {
		t.SetSpeedLimits(kibOrInherit(req.DownloadLimitKib), kibOrInherit(req.UploadLimitKib))
	}
	if len(req.FilePriorities) > 0 {
		d.setSelection(id, req.FilePriorities)
	}
	d.state.Tags = mergeTagNames(d.state.Tags, req.Tags)
	d.indexTorrentLocked(t)
	// Read the file list before anything is downloaded: a strong sign leaves
	// the torrent paused, a weak one only marks it.
	d.inspectPayloadLocked(t, d.state.Torrents[id])
	d.saveLocked()
	// Publish the list right away: the client that just added the torrent asks
	// for it in the same breath, and the queue loop's poke below is
	// asynchronous.
	d.publishViewsLocked(d.buildViewsLocked())
	d.poke()
	return hash, false, nil
}

// remove drops a torrent. The payload is deleted only when asked.
func (d *Daemon) remove(key string, deleteFiles bool) error {
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	if d.moving[t.ID()] {
		d.mu.Unlock()
		return errors.New("the torrent is being moved")
	}
	id := t.ID()
	data := payloadOf(t, meta, t.Stats().Name)
	savePath := meta.SavePath
	if deleteFiles {
		// Refuse a protected target while the torrent is still there to
		// refuse with, instead of after it has been taken out.
		if err := data.guardTargets(savePath, d.protectedTarget); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	d.tlog.forget(t.InfoHash().String())
	d.protectLegacyDir(id)
	err := d.session.RemoveTorrent(id, false)
	d.unindexTorrentLocked(t)
	delete(d.state.Torrents, id)
	delete(d.runtime, id)
	d.setSelection(id, nil)
	_ = os.RemoveAll(filepath.Join(d.opts.PartsDir, id))
	// Set the payload aside under a unique trash name while still holding
	// the lock: the deletion below runs after unlocking, and a torrent
	// re-added for the same content in between recreates its files at the
	// original paths. Deleting the trash names cannot touch those.
	var trash []string
	if deleteFiles && (err == nil || errors.Is(err, os.ErrNotExist)) {
		var trashErr error
		trash, trashErr = data.moveToTrash(savePath, d.protectedTarget)
		if trashErr != nil {
			logfError("the files of %s could not all be set aside for deletion, so some of them were left in place: %v", id, trashErr)
		}
	}
	d.saveLocked()
	// A client that deletes and then lists must not see the torrent again: the
	// list is republished here, not only on the next tick.
	d.publishViewsLocked(d.buildViewsLocked())
	d.mu.Unlock()
	d.poke()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, path := range trash {
		if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Loose files leave their folders behind; removing an empty one is
	// harmless even if a re-added torrent has since filled it again.
	pruneEmptyDirs(savePath, data.files)
	return nil
}

// withTorrent runs fn on a torrent under the lock, then saves, publishes the
// new views and pokes. The state mutation stays under d.mu; the disk write and
// the run-loop round trips of the view rebuild happen outside it, so a torrent
// busy on storage I/O cannot hold up every API read while a handler answers.
// Both are still finished before this function returns: a client that writes
// and then reads — Sonarr sets the share limits and asks for the list — sees
// the change it just made, not the snapshot of the previous tick.
func (d *Daemon) withTorrent(key string, fn func(t *torrent.Torrent, meta *torrentMeta) error) error {
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	if d.moving[t.ID()] {
		d.mu.Unlock()
		return errors.New("the torrent is being moved")
	}
	if err := fn(t, meta); err != nil {
		d.mu.Unlock()
		return err
	}
	var seq uint64
	var snapshot *persistedState
	if d.opts.StatePath != "" {
		d.dirty = true
		seq, snapshot = d.prepareSnapshotLocked()
	}
	d.mu.Unlock()

	if snapshot != nil {
		// encodeSnapshot and writeState do JSON work and file I/O; neither can
		// run while d.mu is held. A failed write leaves the change dirty so the
		// coalescing saver retries it.
		data, err := encodeSnapshot(snapshot)
		if err == nil {
			err = d.writeState(seq, data)
		}
		if err != nil {
			d.mu.Lock()
			d.dirty = true
			d.signalStateSaver()
			d.mu.Unlock()
		}
	}
	d.publishViewsLocked(d.buildViews())
	d.poke()
	return nil
}

// pause is a user pause: the queue never resumes it.
func (d *Daemon) pause(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.UserPaused = true
		meta.ProbeUntil = time.Time{}
		return t.Stop()
	})
}

// errPayloadGone refuses to start or verify a finished torrent whose data is no
// longer at its save path (archived and renamed, or deleted): the engine would
// re-create every file empty there, in the middle of the library.
func errPayloadGone(t *torrent.Torrent, meta *torrentMeta) error {
	if meta.CompletedAt.IsZero() || contentRoot(t) == "" {
		return nil
	}
	data := payloadOf(t, meta, "")
	if data.gone(meta.SavePath) {
		return fmt.Errorf("the downloaded data is no longer in %s", data.contentPath(meta.SavePath))
	}
	return nil
}

// resume hands the torrent back to the queue (it starts at once if a slot is
// free) and clears a previous error.
func (d *Daemon) resume(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		if err := errPayloadGone(t, meta); err != nil {
			return err
		}
		meta.UserPaused = false
		meta.Parked = false
		meta.RotatedAt = time.Time{}
		meta.Error = ""
		// A new run is news again: if it reaches a seed limit once more, the
		// log says so once.
		meta.SeedLimitNotice = false
		return nil
	})
}

// park sets a stalled torrent aside until Gextto probes it again.
func (d *Daemon) park(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.Parked = true
		meta.ProbeUntil = time.Time{}
		return t.Stop()
	})
}

// unpark returns a parked torrent to the queue.
func (d *Daemon) unpark(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.Parked = false
		meta.RotatedAt = time.Time{}
		return nil
	})
}

// restart is Gextto's stall probe: the torrent runs outside the queue for
// the probe window and is announced again to trackers and DHT.
func (d *Daemon) restart(key string, window time.Duration) error {
	if window <= 0 {
		window = d.opts.ProbeWindow
	}
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.Parked = false
		meta.UserPaused = false
		meta.Error = ""
		meta.RotatedAt = time.Time{}
		meta.SeedLimitNotice = false
		meta.ProbeUntil = time.Now().Add(window)
		if err := t.Start(); err != nil {
			return err
		}
		rt := d.runtimeLocked(t.ID())
		rt.startedAt = time.Now()
		rt.lastActive = time.Time{}
		t.Announce()
		return nil
	})
}

func (d *Daemon) reannounce(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, _ *torrentMeta) error {
		t.Announce()
		return nil
	})
}

func (d *Daemon) verify(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		if err := errPayloadGone(t, meta); err != nil {
			return err
		}
		meta.Error = ""
		if err := t.Verify(); err != nil {
			return err
		}
		d.tlog.add(t.InfoHash().String(), time.Now(), "Recheck requested", "", false)
		return nil
	})
}

// setPin pins or unpins one torrent; an empty key unpins all.
func (d *Daemon) setPin(key string, pinned bool) error {
	if strings.TrimSpace(key) == "" {
		d.mu.Lock()
		for _, meta := range d.state.Torrents {
			meta.Pinned = false
		}
		d.saveLocked()
		d.mu.Unlock()
		d.poke()
		return nil
	}
	return d.withTorrent(key, func(_ *torrent.Torrent, meta *torrentMeta) error {
		meta.Pinned = pinned
		if pinned {
			meta.UserPaused = false
			meta.SeedLimitNotice = false
		}
		return nil
	})
}

// setSeedLimits stores the per-torrent seed policy (-1 = global, 0 =
// unlimited). Gextto enforces it.
// kibOrInherit maps a stored per-torrent limit to the engine convention: nil means
// inherit the global limit (-1).
func kibOrInherit(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

// setLimits stores the per-torrent seed policy and, when given, the speed
// limits (KiB/s), applying the latter to the running torrent at once.
func (d *Daemon) setLimits(key string, download, upload *int64, ratio *float64, days *int64) error {
	if ratio != nil && (math.IsNaN(*ratio) || math.IsInf(*ratio, 0)) {
		return errors.New("seed ratio must be a finite number")
	}
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		if download != nil {
			value := *download
			meta.DownloadLimitKib = &value
		}
		if upload != nil {
			value := *upload
			meta.UploadLimitKib = &value
		}
		if ratio != nil {
			meta.SeedRatio = *ratio
		}
		if days != nil {
			meta.SeedDays = *days
		}
		if download != nil || upload != nil {
			t.SetSpeedLimits(kibOrInherit(meta.DownloadLimitKib), kibOrInherit(meta.UploadLimitKib))
		}
		return nil
	})
}

// maxPerTorrentPeerCap bounds the per-torrent connection and upload-slot caps
// the API and the page accept: above it the value is a typo, and the bound keeps
// the conversion to int exact on every platform.
const maxPerTorrentPeerCap = 10000

// errBandwidthWeightRange refuses a bandwidth weight outside 10–1000 percent.
var errBandwidthWeightRange = errors.New("the bandwidth weight must be between 10 and 1000 percent")

// setConnLimits stores and applies the per-torrent connection and upload-slot
// caps. A nil limit is left unchanged; a negative one clears it.
func (d *Daemon) setConnLimits(key string, maxConnections, maxUploads *int64) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		if maxConnections != nil {
			if *maxConnections < 0 {
				// Back to the session default, not to "no cap".
				meta.MaxConnections = nil
				t.SetMaxConnections(d.state.Config.MaxConnectionsPerTorrent)
			} else {
				value := *maxConnections
				if value > maxPerTorrentPeerCap {
					return fmt.Errorf("the connection cap must be at most %d", maxPerTorrentPeerCap)
				}
				meta.MaxConnections = &value
				t.SetMaxConnections(int(value))
			}
		}
		if maxUploads != nil {
			if *maxUploads < 0 {
				meta.MaxUploads = nil
				t.SetMaxUploads(-1)
			} else {
				value := *maxUploads
				if value > maxPerTorrentPeerCap {
					return fmt.Errorf("the upload slot cap must be at most %d", maxPerTorrentPeerCap)
				}
				meta.MaxUploads = &value
				t.SetMaxUploads(int(value))
			}
		}
		return nil
	})
}

// mergeExternal asks a downloading torrent to adopt the verified pieces of
// one of its files from a file outside the session (another program's copy
// of the same file, such as aMule's .part file). The bytes are checked
// against the torrent's own hashes, so a wrong file adds nothing.
func (d *Daemon) mergeExternal(key string, fileIndex int, path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("the external file must be an absolute path")
	}
	return d.withTorrent(key, func(t *torrent.Torrent, _ *torrentMeta) error {
		return t.MergeExternal([]torrent.ExternalSource{{FileIndex: fileIndex, Path: filepath.Clean(path)}})
	})
}

// setPeerOptions changes a torrent's bandwidth weight and its DHT, PEX and
// LSD switches; a nil field keeps the current value. The engine keeps the
// weight, DHT and PEX in its own record, the daemon state keeps LSD.
func (d *Daemon) setPeerOptions(key string, weight *int64, dht, pex, lsd *bool) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		curWeight, curDHT, curPEX := t.PeerOptions()
		if weight != nil {
			value := *weight
			// Two checks, one per bound: the conversion below happens only on a
			// value that is already inside int's range.
			if value < 10 {
				return errBandwidthWeightRange
			}
			if value > 1000 {
				return errBandwidthWeightRange
			}
			curWeight = int(value)
		}
		if dht != nil {
			curDHT = *dht
		}
		if pex != nil {
			curPEX = *pex
		}
		if lsd != nil {
			meta.NoLSD = !*lsd
		}
		return t.SetPeerOptions(curWeight, curDHT, curPEX)
	})
}

// setSuperSeeding toggles BEP 16 super-seeding on a torrent. It
// is a seeding strategy: it does not touch the queue, the seed policy or the
// bandwidth limits.
func (d *Daemon) setSuperSeeding(key string, enabled bool) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.SuperSeeding = enabled
		return t.SetSuperSeeding(enabled)
	})
}

// toggleSequential flips sequential download on a running torrent.
func (d *Daemon) toggleSequential(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.Sequential = !meta.Sequential
		return t.SetSequential(meta.Sequential)
	})
}

// removeTrackers drops the given tracker URLs from a torrent, keeping the rest.
func (d *Daemon) removeTrackers(key string, urls []string) error {
	drop := make(map[string]bool, len(urls))
	for _, u := range urls {
		drop[strings.TrimSpace(u)] = true
	}
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		var keep []string
		for _, tr := range t.Trackers() {
			if !drop[strings.TrimSpace(tr.URL)] {
				keep = append(keep, tr.URL)
			}
		}
		if err := t.SetTrackers(keep); err != nil {
			return err
		}
		// Removing a tracker forgets it: it is not left in the switched-off
		// list waiting to be re-enabled.
		meta.TrackerOff = withoutStrings(meta.TrackerOff, urls)
		return nil
	})
}

// editTracker replaces one tracker URL with another.
func (d *Daemon) editTracker(key, origURL, newURL string) error {
	origURL = strings.TrimSpace(origURL)
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		var list []string
		for _, tr := range t.Trackers() {
			if strings.TrimSpace(tr.URL) == origURL {
				list = append(list, newURL)
			} else {
				list = append(list, tr.URL)
			}
		}
		if err := t.SetTrackers(list); err != nil {
			return err
		}
		meta.TrackerOff = replaceString(meta.TrackerOff, origURL, newURL)
		return nil
	})
}

// setTrackerEnabled switches one tracker off or back on without losing its
// URL: a switched-off tracker is removed from the engine (no announce is sent)
// and remembered in the torrent's state, so it survives a restart and comes
// back when the operator asks. The order of the other trackers is untouched;
// one switched back on is appended, as when it is added again.
func (d *Daemon) setTrackerEnabled(key, rawURL string, enabled bool) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("the tracker URL is required")
	}
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		present := false
		var keep []string
		for _, tr := range t.Trackers() {
			if strings.TrimSpace(tr.URL) == rawURL {
				present = true
				continue
			}
			keep = append(keep, tr.URL)
		}
		if enabled {
			if present {
				return nil
			}
			if err := t.AddTracker(rawURL); err != nil {
				return err
			}
			meta.TrackerOff = withoutStrings(meta.TrackerOff, []string{rawURL})
			return nil
		}
		if !present {
			// Already off: remember it anyway, so a restart does not bring it
			// back from a resume written by an older version. A URL the torrent
			// never had is a mistake, not a tracker to hide.
			if !slices.Contains(meta.TrackerOff, rawURL) {
				return fmt.Errorf("tracker %q is not in this torrent", rawURL)
			}
			meta.TrackerOff = withStrings(meta.TrackerOff, []string{rawURL})
			return nil
		}
		if err := t.SetTrackers(keep); err != nil {
			return err
		}
		meta.TrackerOff = withStrings(meta.TrackerOff, []string{rawURL})
		return nil
	})
}

// withStrings adds values to a URL list, trimmed and without duplicates.
func withStrings(list []string, values []string) []string {
	seen := make(map[string]bool, len(list)+len(values))
	out := make([]string, 0, len(list)+len(values))
	for _, value := range append(append([]string(nil), list...), values...) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// withoutStrings removes values from a URL list.
func withoutStrings(list []string, values []string) []string {
	drop := make(map[string]bool, len(values))
	for _, value := range values {
		drop[strings.TrimSpace(value)] = true
	}
	out := make([]string, 0, len(list))
	for _, value := range list {
		if !drop[strings.TrimSpace(value)] {
			out = append(out, value)
		}
	}
	return out
}

// replaceString renames one value in a URL list, keeping its position.
func replaceString(list []string, old, new string) []string {
	out := make([]string, 0, len(list))
	for _, value := range list {
		if strings.TrimSpace(value) == strings.TrimSpace(old) {
			value = strings.TrimSpace(new)
		}
		out = append(out, value)
	}
	return out
}

// moveToTop puts a queued download at the head of the queue.
func (d *Daemon) moveToTop(key string) error {
	return d.withTorrent(key, func(_ *torrent.Torrent, meta *torrentMeta) error {
		lowest := meta.Pos
		for _, other := range d.state.Torrents {
			if other.Pos < lowest {
				lowest = other.Pos
			}
		}
		meta.Pos = lowest - 1
		meta.RotatedAt = time.Time{}
		return nil
	})
}

// moveToBottom puts a torrent at the end of the queue.
func (d *Daemon) moveToBottom(key string) error {
	return d.withTorrent(key, func(_ *torrent.Torrent, meta *torrentMeta) error {
		highest := meta.Pos
		for _, other := range d.state.Torrents {
			if other.Pos > highest {
				highest = other.Pos
			}
		}
		meta.Pos = highest + 1
		meta.RotatedAt = time.Time{}
		return nil
	})
}

// shiftPriority swaps a torrent's queue position with its nearest neighbour
// (up = earlier). Used by the qBittorrent increasePrio/decreasePrio.
func (d *Daemon) shiftPriority(key string, up bool) error {
	return d.withTorrent(key, func(_ *torrent.Torrent, meta *torrentMeta) error {
		var neighbour *torrentMeta
		for _, other := range d.state.Torrents {
			if other == meta {
				continue
			}
			if up {
				if other.Pos < meta.Pos && (neighbour == nil || other.Pos > neighbour.Pos) {
					neighbour = other
				}
			} else if other.Pos > meta.Pos && (neighbour == nil || other.Pos < neighbour.Pos) {
				neighbour = other
			}
		}
		if neighbour == nil {
			return nil
		}
		meta.Pos, neighbour.Pos = neighbour.Pos, meta.Pos
		meta.RotatedAt = time.Time{}
		return nil
	})
}

// toggleFirstLast flips "download the first and last part of each file first"
// on the running torrent.
func (d *Daemon) toggleFirstLast(key string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		meta.FirstLast = !meta.FirstLast
		return t.SetFirstLast(meta.FirstLast)
	})
}

func (d *Daemon) addTrackers(key string, urls []string) error {
	// The add is not atomic: a bad URL among several must not leave a tracker
	// that did join still marked as switched off in the state. Save what did
	// succeed, then report the first failure.
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	if d.moving[t.ID()] {
		d.mu.Unlock()
		return errors.New("the torrent is being moved")
	}
	var firstErr error
	changed := false
	for _, url := range urls {
		url = strings.TrimSpace(url)
		if url == "" {
			continue
		}
		if err := t.AddTracker(url); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// Adding a URL by hand is also asking for it back on.
		meta.TrackerOff = withoutStrings(meta.TrackerOff, []string{url})
		changed = true
	}
	if changed || firstErr != nil {
		d.saveLocked()
		d.poke()
	}
	d.mu.Unlock()
	return firstErr
}

// setTrackers replaces the torrent's tracker list; an empty list removes every
// tracker. Unlike addTrackers it is not additive, and the new list is the whole
// truth: a tracker switched off before and still named here is on again.
func (d *Daemon) setTrackers(key string, urls []string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, meta *torrentMeta) error {
		if err := t.SetTrackers(urls); err != nil {
			return err
		}
		meta.TrackerOff = nil
		return nil
	})
}

// addWebseeds and removeWebseeds change the per-torrent web seed list at runtime.
func (d *Daemon) addWebseeds(key string, urls []string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, _ *torrentMeta) error {
		return t.AddWebseeds(urls)
	})
}

func (d *Daemon) removeWebseeds(key string, urls []string) error {
	return d.withTorrent(key, func(t *torrent.Torrent, _ *torrentMeta) error {
		return t.RemoveWebseeds(urls)
	})
}

// move relocates the payload and repoints the link. It runs in the
// background; the new save_path appears in the list when it is done, and a
// failure is reported in the torrent's error.
func (d *Daemon) move(key, destination string, associate bool) error {
	dest, err := d.validateDestination(destination)
	if err != nil {
		return err
	}
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	if d.moving[t.ID()] {
		d.mu.Unlock()
		return errors.New("the torrent is already being moved")
	}
	// A move interrupted by a crash left its intent behind: settle it first,
	// so this call either finds the torrent already at the destination or
	// starts from the place its data really is.
	if meta.PendingMoveDest != "" {
		d.reconcilePendingMoveLocked(t, meta)
	}
	if filepath.Clean(meta.SavePath) == dest {
		d.mu.Unlock()
		return nil
	}
	if meta.PendingMoveDest != "" && strings.HasPrefix(meta.Error, stuckRollbackErrorPrefix) {
		// The reconcile above still could not put every file back: the
		// payload is split between the source and the interrupted move's
		// destination. Starting a new move now would overwrite
		// PendingMoveDest with the new destination and orphan the files
		// left behind — and moving from an incomplete source would be
		// wrong too. Refuse with the blocking error itself: once the cause
		// is fixed, retrying this move re-runs the reconcile first and
		// proceeds only once the rollback has settled.
		d.mu.Unlock()
		return errors.New(meta.Error)
	}
	// A destination inside the torrent's own data (or holding the data
	// inside it) would move the payload into itself: the copy would chase
	// its own output until the paths stop fitting. Refuse it now, where the
	// operator still sees the reason.
	if destOverlapsPayload(dest, meta.SavePath, payloadOf(t, meta, t.Stats().Name)) {
		d.mu.Unlock()
		return fmt.Errorf("destination %q is inside the torrent's own data or contains it: choose a folder outside the data being moved", dest)
	}
	id := t.ID()
	stats := t.Stats()
	wasRunning := isRunning(stats.Status)
	from := meta.SavePath
	name := stats.Name
	data := payloadOf(t, meta, name)
	// A torrent that is downloading but has no verified piece yet holds only
	// empty (sparse or preallocated) files: copying them to another disk
	// writes gigabytes of zeros and makes the engine re-check them all at the
	// destination. They are dropped and the engine recreates them there. Only a
	// running download qualifies: its piece table is authoritative, while a
	// stopped or verifying torrent may sit on data not checked yet.
	empty := !associate && stats.Status == torrent.Downloading && stats.Pieces.Have == 0 && stats.Bytes.Completed == 0
	// Refuse here, before stopping the torrent and before persisting the
	// intent, a destination that already holds (part of) this payload: the
	// move itself would refuse it half way, and recording the intent first
	// would let a crash in that window adopt whatever was already there —
	// even an empty folder — as the completed move, orphaning the source.
	// An associate move takes the destination's data as it is, and an empty
	// move drops its files instead of putting them there, so neither has
	// anything to conflict with.
	if !associate && !empty {
		if err := data.destinationConflict(from, dest); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	d.moving[id] = true
	if err := t.Stop(); err != nil {
		delete(d.moving, id)
		d.mu.Unlock()
		return err
	}
	// Persist the intent before any data moves: if the daemon dies between
	// moving the data and repointing the link, the startup reconciliation
	// finds the destination here and settles the torrent there instead of
	// leaving the state pointing at a source that no longer holds the data.
	meta.PendingMoveDest = dest
	d.saveLocked()
	d.mu.Unlock()
	// Publish the "moving" state promptly: the read snapshot is refreshed by
	// the tick, which may otherwise be up to Tick seconds away.
	d.poke()

	go d.finishMove(id, t, from, dest, name, data, wasRunning, associate, empty)
	return nil
}

// stopWaitLimit is how long a move or a selection change waits for the engine
// to close the torrent's files.
var stopWaitLimit = 30 * time.Second

// errStopTimeout is the move that did not start because the torrent was
// still stopping: its files could still be written.
var errStopTimeout = errors.New("the torrent did not stop in time, its files may still be in use: nothing was moved, try again")

// waitStopped waits until the engine reports the torrent stopped, polling
// every step, for at most stopWaitLimit. The status query has its own deadline:
// a run loop blocked on storage must not make this wait unbounded.
func waitStopped(t *torrent.Torrent, step time.Duration) bool {
	deadline := time.Now().Add(stopWaitLimit)
	for {
		status, ok := t.StatusWithin(step)
		if ok && status == torrent.Stopped {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(step)
	}
}

func (d *Daemon) finishMove(id string, t *torrent.Torrent, from, dest, name string, data payload, wasRunning, associate, empty bool) {
	// The engine stops asynchronously: wait until the files are closed. A
	// torrent still stopping after the wait may still be writing (a slow or
	// stuck disk): copying or removing its files now would move data that is
	// still changing, so the move fails instead and can be retried.
	var err error
	if !waitStopped(t, 200*time.Millisecond) {
		err = errStopTimeout
	}
	switch {
	case err != nil:
	case associate:
	case empty:
		err = data.discard(from, dest, d.protectedTarget)
	default:
		err = data.move(from, dest)
	}
	// The data is at the destination now; the link and the state must
	// follow. If repointing the link fails, the data goes back where it
	// came from while that is still possible — otherwise the state adopts
	// the destination (where the data is) and keeps the pending intent, so
	// the startup reconciliation retries the link instead of a retry
	// refusing "destination already contains" forever. An associate move
	// never moved anything itself and an empty move dropped only empty
	// files, so for those the destination is adopted directly.
	adoptDest := err == nil
	if err == nil {
		if linkErr := d.pointLink(id, dest); linkErr != nil {
			err = linkErr
			if associate || empty {
				// Nothing of ours to put back.
			} else if rbErr := data.move(dest, from); rbErr == nil {
				adoptDest = false
				_ = d.pointLink(id, from)
			} else {
				err = fmt.Errorf("%w, and the data could not be put back: %v", linkErr, rbErr)
			}
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.moving, id)
	meta, ok := d.state.Torrents[id]
	if !ok {
		return
	}
	hash := t.InfoHash().String()
	if err != nil && !adoptDest {
		meta.PendingMoveDest = ""
		meta.Error = "move failed: " + err.Error()
		logfError("moving «%s» to %s failed: %v", name, dest, err)
		d.tlog.add(hash, time.Now(), "Moving the data failed", dest+": "+err.Error(), true)
	} else if err != nil {
		// The data is at the destination but the link is not: adopt the
		// destination in the state and keep the intent, so the startup
		// reconciliation repoints the link instead of the torrent staying
		// blocked with its data stranded.
		meta.SavePath = dest
		meta.PendingMoveDest = dest
		meta.Error = "move failed: " + err.Error()
		logfError("moving «%s» to %s failed: %v", name, dest, err)
		d.tlog.add(hash, time.Now(), "Moving the data failed", dest+": "+err.Error(), true)
	} else {
		// A move that finally succeeded supersedes an earlier failure: its
		// error must not keep the torrent in the error state (and out of
		// the queue) with its files in place.
		meta.Error = ""
		meta.PendingMoveDest = ""
		meta.SavePath = dest
		d.tlog.add(hash, time.Now(), "Data moved", dest, false)
		if empty {
			logf("«%s» moved to %s (nothing downloaded yet: its empty files are recreated there)", name, dest)
		} else {
			logf("«%s» moved to %s", name, dest)
		}
		if associate {
			if verifyErr := t.Verify(); verifyErr != nil {
				logfError("cannot verify «%s» after moving it: %v", name, verifyErr)
			}
		} else if wasRunning {
			// The queue restarts it if it still deserves a slot.
			if startErr := t.Start(); startErr != nil {
				logfError("cannot restart «%s» after moving it: %v", name, startErr)
			}
		}
	}
	d.saveLocked()
	d.poke()
}

// setConfig merges a partial configuration. Limits the engine reads only at start
// schedule a session restart, applied by the queue loop between moves.
func (d *Daemon) setConfig(patch map[string]json.RawMessage) (queue.Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	current, err := json.Marshal(d.state.Config)
	if err != nil {
		return d.state.Config, err
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal(current, &merged); err != nil {
		return d.state.Config, err
	}
	for key, value := range patch {
		if _, known := merged[key]; !known {
			return d.state.Config, fmt.Errorf("unknown setting %q", key)
		}
		merged[key] = value
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return d.state.Config, err
	}
	var next queue.Config
	if err := json.Unmarshal(encoded, &next); err != nil {
		return d.state.Config, err
	}
	next = next.Normalized()
	previous := d.state.Config
	d.state.Config = next
	// Speed limits and the cache size change in place: reopening the session
	// would drop every peer and stall the transfers for seconds.
	if previous.SpeedLimitDownload != next.SpeedLimitDownload || previous.SpeedLimitUpload != next.SpeedLimitUpload {
		d.applyEffectiveSpeedLimitsLocked(time.Now())
	}
	if previous.CacheMB != next.CacheMB || !queue.SameBoolPtr(previous.Auto, next.Auto) {
		d.cacheCheckedAt = time.Time{}
		d.cacheAppliedAt = time.Time{}
	}
	// Sequential is a session-wide order, like libtorrent's: applying it must
	// reach the torrents already running, not only the next ones.
	if previous.Sequential != next.Sequential {
		d.applySequentialLocked(next.Sequential)
	}
	if previous.MaxConnectionsPerTorrent != next.MaxConnectionsPerTorrent ||
		!queue.SameBoolPtr(previous.ConnAuto, next.ConnAuto) {
		d.applyDefaultMaxConnectionsLocked()
		if !queue.SameBoolPtr(previous.ConnAuto, next.ConnAuto) {
			// Recompute on the next tick: turning the automatic policy on must
			// not wait for the old clock, turning it off has just restored the
			// configured value.
			d.connAutoAt = time.Time{}
			d.connAutoLimits = connAutoLimits{}
		}
	}
	// Peer limits, the cache TTL and preallocation are read by the engine only when
	// the session opens.
	if previous.MaxPeerDial != next.MaxPeerDial || previous.MaxPeerAccept != next.MaxPeerAccept ||
		previous.CacheTTLSecs != next.CacheTTLSecs || previous.Preallocate != next.Preallocate ||
		previous.PreferLocalPeers != next.PreferLocalPeers {
		d.restartPending = true
	}
	d.saveLocked()
	d.poke()
	return next, nil
}

// maxConnectionsLocked is the peer cap a torrent runs with: its own one when
// set, otherwise the session default (0 = no cap).
func (d *Daemon) maxConnectionsLocked(meta *torrentMeta) int {
	if meta != nil && meta.MaxConnections != nil {
		return int(*meta.MaxConnections)
	}
	return d.state.Config.MaxConnectionsPerTorrent
}

// applyDefaultMaxConnectionsLocked applies a changed session default to the
// running torrents that have no cap of their own.
func (d *Daemon) applyDefaultMaxConnectionsLocked() {
	if d.session == nil {
		return
	}
	for _, t := range d.session.ListTorrents() {
		if meta := d.state.Torrents[t.ID()]; meta == nil || meta.MaxConnections == nil {
			t.SetMaxConnections(d.state.Config.MaxConnectionsPerTorrent)
		}
	}
}

// applySequentialLocked pushes the session-wide sequential flag onto every
// running torrent and records it in their metadata (Gextto's view).
func (d *Daemon) applySequentialLocked(sequential bool) {
	if d.session == nil {
		return
	}
	for _, t := range d.session.ListTorrents() {
		if err := t.SetSequential(sequential); err != nil {
			logfError("cannot set sequential on %s: %v", t.ID(), err)
			continue
		}
		if meta, ok := d.state.Torrents[t.ID()]; ok {
			meta.Sequential = sequential
		}
	}
	d.dirty = true
}

func (d *Daemon) config() (queue.Config, queue.Limits, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.Config, d.limits, d.restartPending
}

type daemonStats struct {
	Version         string        `json:"version"`
	UptimeSeconds   int64         `json:"uptime_seconds"`
	Torrents        int           `json:"torrents"`
	Downloading     int           `json:"downloading"`
	Seeding         int           `json:"seeding"`
	Queued          int           `json:"queued"`
	Stalled         int           `json:"stalled"`
	Paused          int           `json:"paused"`
	Slow            int           `json:"slow"`
	Moving          int           `json:"moving"`
	DownloadRate    int64         `json:"download_rate"`
	UploadRate      int64         `json:"upload_rate"`
	Peers           int           `json:"peers"`
	PortsAvailable  int           `json:"ports_available"`
	ActiveDownloads int           `json:"active_downloads"`
	ActiveSeeds     int           `json:"active_seeds"`
	ActiveLimit     int           `json:"active_limit"`
	RestartPending  bool          `json:"restart_pending"`
	Ratio           float64       `json:"ratio"`
	PeerPort        int           `json:"peer_port"`
	ListenAddress   string        `json:"listen_address"`
	PortMapping     portMapStatus `json:"port_mapping"`
	IPFilterRules   int           `json:"ip_filter_rules"`
	IPFilterPath    string        `json:"ip_filter_path,omitempty"`
	Encryption      int           `json:"encryption"`
	Proxy           bool          `json:"proxy"`
	DHT             bool          `json:"dht"`
	UTP             bool          `json:"utp"`
	CacheReadMB     int64         `json:"cache_read_mb"`
	CacheWriteMB    int64         `json:"cache_write_mb"`
	CacheAuto       bool          `json:"cache_auto"`
	CacheReason     string        `json:"cache_reason,omitempty"`
	CacheStorage    string        `json:"cache_storage,omitempty"`
	MemAvailableMB  int64         `json:"mem_available_mb,omitempty"`
	Preallocate     bool          `json:"preallocate"`
	LSD             lsdStatus     `json:"lsd"`
	DiskFreeBytes   int64         `json:"disk_free_bytes"`
	DiskTotalBytes  int64         `json:"disk_total_bytes"`
	// Lifetime holds the all-time transfer totals, persisted across restarts
	// (lifetime.go).
	Lifetime lifetimeStats `json:"lifetime"`
	// Session holds the engine's session counters (cache, disk, transfer).
	Session map[string]int64 `json:"session"`
	// PeerErrors counts the peer/tracker errors demoted by the log filter since
	// start-up, by category. Useful to tell a chatty swarm from a real problem
	// without flooding the log.
	PeerErrors map[string]int64 `json:"peer_errors,omitempty"`
}

func (d *Daemon) stats() daemonStats {
	views := d.snapshotViews()
	// statfs on the download dir can block on a network mount: compute it
	// outside d.mu.
	diskFreeBytes, diskTotalBytes := diskFree(d.opts.DownloadDir)
	if diskTotalBytes == 0 {
		diskFreeBytes, diskTotalBytes = diskFree(d.opts.DataDir)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := daemonStats{
		Version:         displayVersion(),
		UptimeSeconds:   int64(time.Since(d.startedAt).Seconds()),
		Torrents:        len(views),
		ActiveDownloads: d.limits.Downloads,
		ActiveSeeds:     d.limits.Seeds,
		ActiveLimit:     d.limits.Limit,
		RestartPending:  d.restartPending,
		PeerPort:        d.peerPort,
		ListenAddress:   d.listenHost,
		PortMapping:     d.mapper.status(),
		IPFilterRules:   d.ipFilterRules,
		IPFilterPath:    d.ipFilterPath,
		Encryption:      d.opts.Network.Encryption,
		Proxy:           d.opts.Network.Proxy != "",
		DHT:             d.opts.Network.DHT && d.opts.Network.Proxy == "",
		LSD:             d.lsd.status(),
		Preallocate:     d.state.Config.Preallocate,
	}
	if peerErrors := peerNoiseCounters.totals(); len(peerErrors) > 0 {
		out.PeerErrors = peerErrors
	}
	read, write, auto := cacheSizes(d.state.Config, memoryTotal())
	if d.cacheRead > 0 {
		read, write = d.cacheRead, d.cacheWrite
	}
	out.CacheReadMB, out.CacheWriteMB, out.CacheAuto = read/mib, write/mib, auto
	out.CacheReason, out.CacheStorage, out.MemAvailableMB = d.cacheReason, d.cacheClass, memoryAvailable()/mib
	out.DiskFreeBytes, out.DiskTotalBytes = diskFreeBytes, diskTotalBytes
	if out.LSD.Error == "" && d.lsdError != "" {
		out.LSD.Error = d.lsdError
	}
	var downloaded, uploaded int64
	for _, view := range views {
		switch view.State {
		case "downloading", "downloading_metadata":
			out.Downloading++
		case "seeding":
			out.Seeding++
		case "stalled":
			out.Stalled++
		case "moving":
			// Counted from d.moving below: the published views can be a
			// tick old, and a move that just started must already count.
		case "paused":
			if view.AutoManaged {
				out.Queued++
			} else {
				out.Paused++
			}
		}
		if view.Slow {
			out.Slow++
		}
		out.DownloadRate += view.DownloadRate
		out.UploadRate += view.UploadRate
		downloaded += view.Downloaded
		uploaded += view.Uploaded
	}
	if downloaded > 0 {
		out.Ratio = float64(uploaded) / float64(downloaded)
	}
	if d.session != nil {
		s := d.session.Stats()
		out.Peers = s.Peers
		out.PortsAvailable = s.PortsAvailable
		out.UTP = s.UTP
		out.DHT = s.DHT
		out.Session = map[string]int64{
			"uptime_seconds":           int64(s.Uptime.Seconds()),
			"torrents":                 int64(s.Torrents),
			"peers":                    int64(s.Peers),
			"blocklist_rules":          int64(s.BlockListRules),
			"blocked_connections":      s.BlockedConnections,
			"queued_announces":         int64(s.QueuedAnnounces),
			"request_latency_ms":       s.RequestLatency.Milliseconds(),
			"read_cache_objects":       int64(s.ReadCacheObjects),
			"read_cache_bytes":         s.ReadCacheSize,
			"read_cache_hit_percent":   int64(s.ReadCacheUtilization),
			"reads_per_second":         int64(s.ReadsPerSecond),
			"reads_active":             int64(s.ReadsActive),
			"reads_pending":            int64(s.ReadsPending),
			"write_cache_objects":      int64(s.WriteCacheObjects),
			"write_cache_bytes":        s.WriteCacheSize,
			"write_cache_pending_keys": int64(s.WriteCachePendingKeys),
			"writes_per_second":        int64(s.WritesPerSecond),
			"writes_active":            int64(s.WritesActive),
			"writes_pending":           int64(s.WritesPending),
			"download_rate":            int64(s.SpeedDownload),
			"upload_rate":              int64(s.SpeedUpload),
			"disk_read_rate":           int64(s.SpeedRead),
			"disk_write_rate":          int64(s.SpeedWrite),
			"bytes_downloaded":         s.BytesDownloaded,
			"bytes_uploaded":           s.BytesUploaded,
			"bytes_read":               s.BytesRead,
			"bytes_written":            s.BytesWritten,
			"peers_outgoing_utp":       s.OutgoingUTP,
			"peers_outgoing_tcp":       s.OutgoingTCP,
			"peers_incoming_utp":       s.IncomingUTP,
			"peers_incoming_tcp":       s.IncomingTCP,
			"peers_tcp":                int64(s.TCPPeers),
			"peers_utp":                int64(s.UTPPeers),
			"utp_dials":                s.UTPDials,
			"utp_accepts":              s.UTPAccepts,
			"utp_dial_errors":          s.UTPDialErrors,
			"utp_accept_errors":        s.UTPAcceptErrors,
			"utp_resends_timeout":      s.UTPResendsTimeout,
			"utp_resends_fast":         s.UTPResendsFast,
			"utp_syn_drops":            s.UTPSynDrops,
			"read_ops_total":           s.ReadOpsTotal,
			"write_ops_total":          s.WriteOpsTotal,
			"storage_errors":           s.StorageErrors,
			"merged_pieces":            s.MergedPieces,
			"merged_bytes":             s.MergedBytes,
			"merged_partial_pieces":    s.MergedPartialPieces,
			"disk_queue_depth":         int64(s.ReadsActive + s.ReadsPending + s.WritesActive + s.WritesPending),
			"peer_wire_downloaded":     s.PeerWireDownloaded,
			"peer_wire_uploaded":       s.PeerWireUploaded,
		}
		// Wire counters and payload meters are both session-scoped, so the
		// difference is the protocol overhead of this session.
		if overhead := (s.PeerWireDownloaded - s.BytesDownloaded) + (s.PeerWireUploaded - s.BytesUploaded); overhead > 0 {
			out.Session["protocol_overhead_bytes"] = overhead
		}
		for key, value := range s.DHTStats {
			out.Session["dht_"+key] = value
		}
		// The routing-table view: good nodes, lookups in flight and whether a
		// remote node queried us in the last hour (1) or not (0).
		if view := d.session.DHTView(); view != nil {
			out.Session["dht_good_nodes"] = int64(view.Good)
			out.Session["dht_lookups"] = int64(len(view.Searches))
			// Unknown during the first hour: no key, so no warning.
			switch {
			case view.LastQuery != nil && time.Since(*view.LastQuery) < incomingWindow:
				out.Session["dht_incoming_recent"] = 1
			case time.Since(d.startedAt) >= incomingWindow:
				out.Session["dht_incoming_recent"] = 0
			}
		}
		out.Session["client_filter_refused"] = d.session.ClientFilterRefused()
		out.Session["external_merged_pieces"] = s.ExternalPieces
		if _, list, _, _ := d.trackerList.snapshot(); d.trackerListURL() != "" {
			out.Session["tracker_list_trackers"] = int64(len(list))
		}
		out.Session["lsd_peers_found"] = out.LSD.PeersFound
	}
	out.Lifetime = d.lifetimeLocked()
	// The live set, not the views: Gextto reads this number before stopping
	// the daemon, and a stale zero would let it cut a copy to the library.
	out.Moving = len(d.moving)
	return out
}

// ---------------------------------------------------------------------------
// Categories and tags (standalone, qBittorrent-style)
// ---------------------------------------------------------------------------

// mergeTagNames appends new tag names, dropping empties and duplicates.
func mergeTagNames(existing, add []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(existing)+len(add))
	for _, list := range [][]string{existing, add} {
		for _, tag := range list {
			tag = strings.TrimSpace(tag)
			if tag == "" || seen[tag] {
				continue
			}
			seen[tag] = true
			out = append(out, tag)
		}
	}
	return out
}

// dropTagNames removes the given tag names.
func dropTagNames(existing, remove []string) []string {
	drop := map[string]bool{}
	for _, tag := range remove {
		drop[strings.TrimSpace(tag)] = true
	}
	out := make([]string, 0, len(existing))
	for _, tag := range existing {
		if !drop[tag] {
			out = append(out, tag)
		}
	}
	return out
}

// setCategory assigns (or, with "", clears) the category of a torrent. An
// auto-managed torrent is relocated to the new category's save path.
func (d *Daemon) setCategory(key, category string) error {
	d.mu.Lock()
	_, meta := d.findLocked(key)
	if meta == nil {
		d.mu.Unlock()
		return errNotFound
	}
	meta.Category = strings.TrimSpace(category)
	auto := meta.AutoTMM
	d.dirty = true
	d.saveLocked()
	d.poke()
	d.mu.Unlock()
	if auto {
		d.relocateForCategory(key)
	}
	return nil
}

// setAutoManagement turns qBittorrent automatic torrent management on or off for
// a torrent; turning it on relocates the torrent to its category's save path.
func (d *Daemon) setAutoManagement(key string, on bool) error {
	d.mu.Lock()
	_, meta := d.findLocked(key)
	if meta == nil {
		d.mu.Unlock()
		return errNotFound
	}
	if meta.AutoTMM == on {
		d.mu.Unlock()
		return nil
	}
	meta.AutoTMM = on
	d.dirty = true
	d.saveLocked()
	d.poke()
	d.mu.Unlock()
	if on {
		d.relocateForCategory(key)
	}
	return nil
}

// relocateForCategory moves an auto-managed torrent to its category's save path
// (or the default download folder); a no-op when the path is unchanged.
func (d *Daemon) relocateForCategory(key string) {
	d.mu.Lock()
	_, meta := d.findLocked(key)
	if meta == nil || !meta.AutoTMM {
		d.mu.Unlock()
		return
	}
	category, current := meta.Category, meta.SavePath
	d.mu.Unlock()
	dest := d.categorySavePath(category)
	if dest == "" {
		dest = d.downloadDir()
	}
	if dest == "" || dest == current {
		return
	}
	if err := d.move(key, dest, false); err != nil {
		logfError("autoTMM %s: cannot move to %s: %v", key, dest, err)
	}
}

func (d *Daemon) addTags(key string, tags []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, meta := d.findLocked(key)
	if meta == nil {
		return errNotFound
	}
	meta.Tags = mergeTagNames(meta.Tags, tags)
	d.state.Tags = mergeTagNames(d.state.Tags, tags)
	d.dirty = true
	d.saveLocked()
	d.poke()
	return nil
}

func (d *Daemon) removeTags(key string, tags []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, meta := d.findLocked(key)
	if meta == nil {
		return errNotFound
	}
	meta.Tags = dropTagNames(meta.Tags, tags)
	d.dirty = true
	d.saveLocked()
	d.poke()
	return nil
}

func (d *Daemon) createCategory(name, savePath string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.Categories == nil {
		d.state.Categories = map[string]string{}
	}
	d.state.Categories[name] = strings.TrimSpace(savePath)
	d.dirty = true
	d.saveLocked()
	d.poke()
}

// editCategory sets the save path of an existing category (qBittorrent
// editCategory), creating it when missing.
func (d *Daemon) editCategory(name, savePath string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	d.mu.Lock()
	if d.state.Categories == nil {
		d.state.Categories = map[string]string{}
	}
	d.state.Categories[name] = strings.TrimSpace(savePath)
	// Relocate the auto-managed torrents of this category to the new path.
	var managed []string
	for _, meta := range d.state.Torrents {
		if meta.AutoTMM && meta.Category == name {
			managed = append(managed, meta.Hash)
		}
	}
	d.dirty = true
	d.saveLocked()
	d.poke()
	d.mu.Unlock()
	for _, hash := range managed {
		d.relocateForCategory(hash)
	}
}

// removeCategories deletes categories and clears them on the torrents that
// used them.
func (d *Daemon) removeCategories(names []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, name := range names {
		name = strings.TrimSpace(name)
		delete(d.state.Categories, name)
		for _, meta := range d.state.Torrents {
			if meta.Category == name {
				meta.Category = ""
			}
		}
	}
	d.dirty = true
	d.saveLocked()
	d.poke()
}

func (d *Daemon) createTags(tags []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.Tags = mergeTagNames(d.state.Tags, tags)
	d.dirty = true
	d.saveLocked()
	d.poke()
}

// deleteTags forgets tags everywhere: the known set and every torrent.
func (d *Daemon) deleteTags(tags []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.Tags = dropTagNames(d.state.Tags, tags)
	for _, meta := range d.state.Torrents {
		meta.Tags = dropTagNames(meta.Tags, tags)
	}
	d.dirty = true
	d.saveLocked()
	d.poke()
}

func (d *Daemon) categoriesSnapshot() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(d.state.Categories))
	for name, path := range d.state.Categories {
		out[name] = path
	}
	return out
}

func (d *Daemon) tagsSnapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := append([]string(nil), d.state.Tags...)
	sort.Strings(out)
	return out
}

// categorySavePath is the configured save path of a category, if any.
func (d *Daemon) categorySavePath(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.Categories[strings.TrimSpace(name)]
}

// setTags replaces a torrent's tags and keeps the known-tag set in sync.
func (d *Daemon) setTags(key string, tags []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, meta := d.findLocked(key)
	if meta == nil {
		return errNotFound
	}
	meta.Tags = mergeTagNames(nil, tags)
	d.state.Tags = mergeTagNames(d.state.Tags, tags)
	d.dirty = true
	d.saveLocked()
	d.poke()
	return nil
}

// contentLayoutMeta is the layout recorded in the state: empty for Original,
// so the state of every torrent added without a layout stays as it was.
func contentLayoutMeta(layout string) string {
	if layout == torrent.ContentLayoutOriginal {
		return ""
	}
	return layout
}

// payloadContentPath is qBittorrent's content_path without listing the files:
// the save path for loose files, the content root under it otherwise.
func payloadContentPath(t *torrent.Torrent, meta *torrentMeta, name string) string {
	if meta.ContentLayout == torrent.ContentLayoutNoSubfolder && t.FileCount() > 1 {
		return meta.SavePath
	}
	root := t.ContentRoot()
	if root == "" {
		root = name
	}
	return filepath.Join(meta.SavePath, root)
}
