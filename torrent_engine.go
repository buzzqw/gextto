package gextto

// torrent_engine.go introduces the transfer-plane contract between Gextto and
// the torrent engine that actually moves bytes.
//
// Gextto stays the owner of the queue, the automation and the post-processing;
// the engine only provides the transfer plan. Two implementations exist:
//
//   - gxTorrentEngine   — the native gx-torrent daemon (the default engine);
//   - qbittorrentEngine — an adapter over the qBittorrent-nox Web API.
//
// The abstraction keeps the daemon able to select a different engine without
// changing the HTTP contract or the automation policy (see the backend-specific
// implementation notes).

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/qbittorrent"
)

// TorrentSession is the narrow, engine-agnostic surface the automation layer
// (queue, stalled/retry, storage moves, seed policy) needs. It is intentionally
// small so a backend only has to implement what Gextto actually automates.
//
// The slice List (and Snapshot, below) returns is read-only: backends hand
// out their cached sorted slice directly instead of copying it on every call
// (the 750 ms tick asks for the list many times), so callers must never
// sort it in place, assign elements, append into it or keep element pointers
// expecting them to stay valid. Copy first if a caller needs to mutate.
type TorrentSession interface {
	List() []models.TorrentView
	PollEvents() []models.TorrentEvent

	Pause(hash string) (bool, error)
	Resume(hash string) (bool, error)
	Restart(hash string) (bool, error)
	Remove(hash string, deleteFiles bool) (bool, error)
	ForceRecheck(hash string) (bool, error)
	Reannounce(hash string) (bool, error)
	MoveStorage(hash, destination string) (bool, error)

	MarkStalled(hash string) (bool, error)
	ClearStalled(hash string)
	RamdiskUncommittedBytes(ramdisk string, excludeHash string) uint64
}

// TorrentSessionHealth is optionally implemented by backends whose List result
// can be stale or empty while their external daemon is unavailable. Callers
// that perform destructive reconciliation must skip it until such a backend
// has a confirmed live snapshot.
type TorrentSessionHealth interface {
	SessionHealthy() bool
}

// LocalProcessReporter is optionally implemented by a backend that runs a
// process on this machine and can name it, so the header can show its CPU and
// memory. A backend reached over the network (an external qBittorrent, a
// daemon on another host) reports false.
type LocalProcessReporter interface {
	LocalProcessPID() (int, bool)
}

// TorrentEngineIdentity is optionally implemented by backends whose underlying
// software has a version worth naming in the UI: "gx-core" for the gx-torrent
// daemon, "qBittorrent-nox" for the external engine. It is separate from
// TorrentEngine so a backend that cannot answer does not have to fake one: the
// header then shows only Gextto's own version.
type TorrentEngineIdentity interface {
	// EngineVersion returns the product label (a brand name, never translated,
	// e.g. "gx-core", "qBittorrent-nox") and the running version (e.g.
	// "1.1.193", "v5.1.1"). An empty version means "not available" and hides
	// the suffix.
	EngineVersion() (label, version string)
}

// TorrentEngineSwarmProbe is optionally implemented by a backend that can ask a
// DHT how many peers an info hash has without adding the torrent: only an engine
// that runs a DHT can, so the queue uses it to replace an unknown seeder count
// with a real number instead of guessing.
type TorrentEngineSwarmProbe interface {
	ScrapeSwarm(hash string) (seeders, peers int, err error)
}

// TorrentSkippedFiles is optionally implemented by a backend that can tell
// which video files it deliberately did not download (qBittorrent's excluded
// file names or a file left at priority 0). Gextto uses it when a completed
// torrent has no importable video: the error names the skipped files instead
// of leaving a generic "file not found" in the queue.
type TorrentSkippedFiles interface {
	SkippedVideoFiles(hash string) (names []string, supported bool, err error)
}

// TorrentPieceRun is a compact run of consecutive pieces that share a state.
// Exposed by GET /api/torrents/{hash}/pieces for backends that support it.
type TorrentPieceRun struct {
	Begin int    `json:"begin"`
	End   int    `json:"end"`
	State string `json:"state"`
}

// TorrentPieceInspector is implemented by backends that can expose per-piece
// diagnostics. Backends without it must answer with a capability error, never
// with fabricated data.
type TorrentPieceInspector interface {
	PieceRuns(hash string) ([]TorrentPieceRun, bool, error)
}

// TorrentPieceAvailability is how many connected peers hold the pieces still
// needed, in fixed stretches of the torrent: each cell is the fewest holders of
// a needed piece in that stretch, -1 when the stretch needs nothing. Missing is
// how many needed pieces no connected peer has; Most the highest count seen.
type TorrentPieceAvailability struct {
	Cells   []int `json:"cells"`
	Missing int   `json:"missing"`
	Most    int   `json:"most"`
}

// TorrentPieceMapper is implemented by backends that report the piece map and
// the availability in one call (gx-torrent). Availability is nil when the
// engine does not know it.
type TorrentPieceMapper interface {
	PieceMap(hash string) ([]TorrentPieceRun, *TorrentPieceAvailability, bool, error)
}

// TorrentEngine is the full surface shared by the HTTP API and the acquisition
// path. Backends that cannot implement an operation must return an explicit
// error (ErrCapabilityUnavailable) instead of pretending success.
type TorrentEngine interface {
	TorrentSession

	Name() string
	Capabilities() map[string]bool

	Stats() map[string]any
	// AdjustQueue enforces Gextto's active-download slots on the backend. The
	// engines implement the same policy with pause/start.
	AdjustQueue(cfg *Config, effectiveDownloadKib int64)

	Add(magnet string, cfg *Config) (bool, error)
	AddWithPath(magnet string, cfg *Config, preferredPath *string) (bool, error)
	AddWithOptions(magnet string, cfg *Config, preferredPath *string, options AddOptions) (bool, error)
	AddTorrentFile(torrentPath, savePath string) (*string, error)
	AddTorrentFileEx(torrentPath, savePath string, options AddOptions) (*string, error)
	AddTorrentFileWithOptions(torrentPath string, cfg *Config, preferredPath *string, options AddOptions) (*string, error)
	AddFileWithPath(torrentPath string, cfg *Config, preferredPath *string) (bool, error)

	Files(hash string) ([]models.FileView, bool, error)
	Peers(hash string) ([]models.PeerView, bool, error)
	Trackers(hash string) ([]models.TrackerView, bool, error)
	SetFilePriorities(hash string, priorities []int32) (bool, error)
	SetTrackers(hash string, trackers []TrackerEntry) (bool, error)
	WebSeeds(hash, urls string, remove bool) (bool, error)
	// SetLimits changes the per-torrent rates and seed limits. A nil argument
	// keeps the current value: an update that touches only the seed days must
	// not reset the ratio (and a rate the caller does not mention must not
	// become "unlimited"). -1 means "use the global value", 0 "no limit".
	SetLimits(hash string, downloadLimit, uploadLimit *int64, seedRatio *float64, seedDays *int64) (bool, error)
	SetGlobalSpeedLimits(downloadKib, uploadKib int64) (bool, error)
	SetMaxConnections(hash string, value int) (bool, error)
	SetMaxUploads(hash string, value int) (bool, error)
	SetPin(hash string, pinned bool) (bool, error)
	SetSequential(enabled bool) (bool, error)
	// SetFirstLastDefault turns on the first/last-piece priority for every
	// torrent added afterwards (setting `libtorrent_first_last`), on top of the
	// per-torrent AddOptions.FirstLast.
	SetFirstLastDefault(enabled bool)
	AssociateStorage(hash, destination string) (bool, error)
	TorrentFilePath(hash string) (string, bool)
}

// ErrCapabilityUnavailable is returned by a backend for an operation it does
// not support. Callers must surface it instead of simulating success.
type ErrCapabilityUnavailable struct {
	Backend    string
	Capability string
}

func (e ErrCapabilityUnavailable) Error() string {
	return fmt.Sprintf("torrent backend %q does not support %q", e.Backend, e.Capability)
}

// ErrTorrentMoving reports that the engine is relocating a torrent's payload
// and refuses to change it (file priorities, start, pause) until the move
// ends. It is a postponement, not a failure: callers retry at the next
// inspection without a warning. Backends map their own wording onto it.
var ErrTorrentMoving = errors.New("the torrent payload is being moved")

// Backend identifiers accepted by `torrent_backend`.
const (
	BackendQbittorrent = "qbittorrent"
	BackendGxTorrent   = "gx-torrent"
)

// DefaultTorrentBackend is the engine a fresh installation uses when no
// `torrent_backend` has ever been saved. gx-torrent is the default since it is
// pure Go and runs in its own supervised process.
const DefaultTorrentBackend = BackendGxTorrent

// capabilityLevels is the single source of truth for the parity matrix. It is
// intentionally explicit: pretending a backend supports an operation it cannot
// apply is worse than returning a clear "unavailable".
//
// categories/tags are Gextto-level (the torrent tag set in Scarico and the
// "NAS per categoria" rules), not an engine feature: they work with every
// backend, provided the UI/API path, so all of them report "full".
var capabilityLevels = map[string]map[string]string{
	BackendQbittorrent: {
		"add": "full", "list": "full", "pause": "full", "resume": "full", "remove": "full",
		"recheck": "full", "move": "full", "limits": "full", "files": "full", "peers": "full",
		"trackers": "full", "events": "full", "stats": "full", "sequential": "full",
		"first_last": "full", "seed_policy": "partial", "ramdisk": "none", "fastresume": "none",
		"piece_diagnostics": "partial", "categories": "full", "tags": "full", "sync": "full",
		"super_seeding": "partial", "seed_mode": "full",
		"connections": "none", "file_priorities": "full",
		"ip_filter": "partial", "session_stats": "partial", "web_seeds": "none",
		"holepunch": "none", "peer_options": "none", "external_merge": "none",
	},
	BackendGxTorrent: {
		"add": "full", "list": "full", "pause": "full", "resume": "full", "remove": "full",
		"recheck": "full", "move": "full", "limits": "full", "files": "full", "peers": "full",
		"trackers": "full", "events": "full", "stats": "full", "sequential": "full",
		"first_last": "full", "seed_policy": "full", "ramdisk": "full", "fastresume": "full",
		"piece_diagnostics": "full", "categories": "full", "tags": "full", "sync": "full",
		"super_seeding": "full", "seed_mode": "full",
		"connections": "full", "file_priorities": "full",
		"ip_filter": "full", "session_stats": "full", "web_seeds": "full",
		"holepunch": "full", "peer_options": "full", "external_merge": "full",
	},
}

// capabilityNames is the stable, sorted list used by the API and the tests.
func capabilityNames() []string {
	seen := map[string]struct{}{}
	for _, levels := range capabilityLevels {
		for name := range levels {
			seen[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// capabilitiesFor reports boolean capabilities for a backend: a capability is
// "available" (true) when its level is `full` or `partial`, and unavailable
// (false) when it is `none`. The boolean is only a gate ("can the operation be
// attempted at all"); the nuance of a `partial` lives in CapabilityMatrix and
// must be read there by any caller that needs it.
func capabilitiesFor(backend string) map[string]bool {
	levels := capabilityLevels[backend]
	out := map[string]bool{}
	for _, name := range capabilityNames() {
		out[name] = levels[name] == "full" || levels[name] == "partial"
	}
	return out
}

// CapabilityMatrix returns the explicit capability/level map for a backend.
func CapabilityMatrix(backend string) map[string]string {
	levels := capabilityLevels[backend]
	if levels == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(levels))
	for name, level := range levels {
		out[name] = level
	}
	return out
}

// CapabilityParity returns, for every capability, the level of each backend.
// It backs the parity test and the UI capability table.
func CapabilityParity() map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, name := range capabilityNames() {
		row := map[string]string{}
		for backend := range capabilityLevels {
			level := capabilityLevels[backend][name]
			if level == "" {
				level = "none"
			}
			row[backend] = level
		}
		out[name] = row
	}
	return out
}

// activeEngine returns the engine currently driving the daemon. When no backend
// could be activated it returns the placeholder engine, so the UI and the
// automation keep working while the transfers are stopped.
func (s *AppState) activeEngine() TorrentEngine {
	if s == nil {
		return nullEngine{}
	}
	s.engine_mu.RLock()
	engine := s.torrent_engine
	s.engine_mu.RUnlock()
	if engine == nil {
		return nullEngine{}
	}
	return engine
}

// setActiveEngine installs the engine selected from the settings.
func (s *AppState) setActiveEngine(engine TorrentEngine) {
	s.engine_mu.Lock()
	s.torrent_engine = engine
	s.engine_mu.Unlock()
}

// hasTorrentEngine reports whether an engine is wired. It guards handlers that
// must not dereference a nil engine in a partially constructed AppState (route
// smoke tests).
func (s *AppState) hasTorrentEngine() bool {
	if s == nil {
		return false
	}
	s.engine_mu.RLock()
	defer s.engine_mu.RUnlock()
	return s.torrent_engine != nil
}

// ---------------------------------------------------------------------------
// path mapping (Gextto paths <-> backend paths)
// ---------------------------------------------------------------------------

// PathMapping translates between the path as Gextto sees it and the path as the
// backend process sees it. Empty/equal pairs are allowed and mean "identical".
type PathMapping struct {
	Gextto  string `json:"gextto"`
	Backend string `json:"backend"`
}

// ParsePathMappings decodes the `backend_path_mappings` setting, which is a
// newline-separated list of `gextto_path=backend_path` pairs. Lines starting
// with `#` and blank lines are ignored. Invalid lines are reported.
func ParsePathMappings(raw string) ([]PathMapping, error) {
	var mappings []PathMapping
	for index, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		left, right, found := strings.Cut(line, "=")
		if !found {
			return nil, fmt.Errorf("path mapping line %d: expected 'gextto_path=backend_path'", index+1)
		}
		left = filepath.Clean(strings.TrimSpace(left))
		right = filepath.Clean(strings.TrimSpace(right))
		if left == "." || right == "." || left == "" || right == "" {
			return nil, fmt.Errorf("path mapping line %d: empty path", index+1)
		}
		mappings = append(mappings, PathMapping{Gextto: left, Backend: right})
	}
	return mappings, nil
}

// pathWithin reports whether path is inside root (component-wise).
func pathWithin(path, root string) bool {
	if path == root {
		return true
	}
	return strings.HasPrefix(path, strings.TrimRight(root, string(os.PathSeparator))+string(os.PathSeparator))
}

// translatePath maps a path from one root to another using the first matching
// mapping, choosing the best (longest root) match. It returns the original path
// and false when no mapping applies.
func translatePath(path string, mappings []PathMapping, from, to func(PathMapping) string) (string, bool) {
	cleaned := filepath.Clean(path)
	best := -1
	for index, mapping := range mappings {
		root := from(mapping)
		if !pathWithin(cleaned, root) {
			continue
		}
		if best == -1 || len(from(mappings[best])) < len(root) {
			best = index
		}
	}
	if best == -1 {
		return path, false
	}
	mapping := mappings[best]
	base := from(mapping)
	rest := strings.TrimPrefix(cleaned, base)
	rest = strings.TrimPrefix(rest, string(os.PathSeparator))
	translated := filepath.Join(to(mapping), rest)
	return translated, true
}

// TranslateGexttoToBackend maps a Gextto path into the active backend's view.
func TranslateGexttoToBackend(path string, mappings []PathMapping) (string, bool) {
	return translatePath(path, mappings,
		func(m PathMapping) string { return m.Gextto },
		func(m PathMapping) string { return m.Backend })
}

// TranslateBackendToGextto maps a backend-reported path into the Gextto view.
func TranslateBackendToGextto(path string, mappings []PathMapping) (string, bool) {
	return translatePath(path, mappings,
		func(m PathMapping) string { return m.Backend },
		func(m PathMapping) string { return m.Gextto })
}

// ValidatePathMappings is the mandatory preflight: when a backend runs with a
// different filesystem namespace (Docker, separate mount), every Gextto path
// that can be handed to it must be covered by an explicit mapping. It also
// refuses overlapping mappings that would make translation ambiguous.
func ValidatePathMappings(mappings []PathMapping, required []string) error {
	// Overlapping roots (one contained in the other) make translation
	// order-dependent; reject them outright.
	for index, mapping := range mappings {
		for other, candidate := range mappings {
			if index >= other {
				continue
			}
			// Identical root on both sides is a valid identity mapping and must
			// not be flagged as overlapping with itself.
			if mapping.Gextto == candidate.Gextto && mapping.Backend == candidate.Backend {
				continue
			}
			if pathWithin(mapping.Gextto, candidate.Gextto) || pathWithin(candidate.Gextto, mapping.Gextto) {
				return fmt.Errorf("overlapping path mappings: %q and %q", mapping.Gextto, candidate.Gextto)
			}
		}
	}
	for _, path := range required {
		if strings.TrimSpace(path) == "" {
			continue
		}
		cleaned := filepath.Clean(path)
		if _, ok := TranslateGexttoToBackend(cleaned, mappings); ok {
			continue
		}
		// An identity mapping is acceptable only when the backend is known to
		// share the same filesystem, which cannot be assumed. Require coverage.
		return fmt.Errorf("path %q is not covered by backend_path_mappings", cleaned)
	}
	return nil
}

// backendCapabilityError builds the canonical explicit "unsupported" error.
func backendCapabilityError(backend, capability string) error {
	return ErrCapabilityUnavailable{Backend: backend, Capability: capability}
}

// torrentNotFoundError reports whether an operation failed because the torrent
// is no longer in the backend session. That is a benign race (the torrent was
// removed between a listing and a command) and must not be logged as a warning.
func torrentNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, qbittorrent.ErrNotFound) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "torrent not found")
}

// dropStateTorrentFile removes Gextto's own .torrent copy once a torrent
// leaves the engine. The copy only serves export and migration while the
// torrent is in the session; the operator's torrent_copy_dir is a separate
// library and is deliberately left untouched. A missing or unremovable copy is
// never fatal: the transfer already succeeded.
func dropStateTorrentFile(stateDir, hash string) {
	stateDir = strings.TrimSpace(stateDir)
	name := stateTorrentName(hash)
	if stateDir == "" || name == "" {
		return
	}
	removeTorrentFile(filepath.Join(stateDir, name))
}

// stateTorrentName returns the file name of the .torrent copy Gextto keeps in
// its state folder for one infohash: "<hash>.torrent". The hash arrives from
// the API and from the engines, and a value carrying a separator or ".." would
// make the join leave that folder (the copy would be written or removed
// elsewhere), so anything that is not a v1 (40) or v2 (64) hexadecimal
// infohash yields "" and the caller touches nothing.
func stateTorrentName(hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	switch len(hash) {
	case 40, 64:
	default:
		return ""
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return hash + ".torrent"
}

// removeTorrentFile deletes one Gextto-owned .torrent copy. An already missing
// file is not an error, and a real failure is only debug: it must never break
// the transfer or the cycle that called it.
func removeTorrentFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logging.Debug("cannot remove a .torrent copy", "path", path, "error", err.Error())
	}
}

// TorrentTransferring reports whether a torrent is really moving data right
// now (downloading or uploading). Only these count as "active": a torrent in
// the downloading state at 0 B/s both ways is waiting, not working.
func TorrentTransferring(torrent models.TorrentView) bool {
	return torrent.DownloadRate > 0 || torrent.UploadRate > 0
}

// TorrentIdle reports whether an unfinished, not paused torrent is stuck at
// 0 B/s both ways (no peer has the missing pieces, a recheck, a stall).
func TorrentIdle(torrent models.TorrentView) bool {
	if TorrentTransferring(torrent) || torrent.Progress >= 100 {
		return false
	}
	switch torrent.State {
	case "downloading", "downloading_metadata", "stalled", "checking_files", "checking_resume_data":
		return true
	}
	return false
}

// TorrentSnapshotter is implemented by the backends that can answer from their
// last snapshot without polling the daemon.
type TorrentSnapshotter interface {
	Snapshot() []models.TorrentView
}

// SessionSnapshot reads the torrents for a path that only displays them: it uses
// the cached snapshot when the backend has one, and falls back to List (which
// refreshes first) for any other backend. The UI, the latency guard and the
// problems panel call it several times per second and must not queue behind a
// poll to the daemon that is already in flight.
func SessionSnapshot(torrents TorrentSession) []models.TorrentView {
	if snapshotter, ok := torrents.(TorrentSnapshotter); ok {
		return snapshotter.Snapshot()
	}
	return torrents.List()
}
