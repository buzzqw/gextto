package gextto

// web_torrent_events.go holds the torrent lifecycle machinery: the
// metadata/stall monitors, the storage-move retry loop, the RAM-disk reconciliation, the seed/cleanup policy, the
// background detachment sweeps and the actual torrent-event handler.
//
// Exported entry points keep the CamelCase names the sibling group files call
// them by; every private helper carries the unique `tev_` prefix.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// ---------------------------------------------------------------------------
// helper structs
// ---------------------------------------------------------------------------

// StallWatch tracks one download's progress timer (implementation of `StallWatch`).
type StallWatch struct {
	// lastProgressAt is the last time the completed byte count increased. A
	// connected leecher is not proof of progress: it can stay online forever
	// while owning no piece that is still needed.
	lastProgressAt time.Time
	lastDone       int64
	// firstSeen is when the monitor first saw this download. A new download
	// that has received no byte after tev_freshProbeWindow is abandoned
	// instead of occupying a slot until the stall give-up window.
	firstSeen time.Time
	// stalledSince, once set, means the torrent is stalled but retained in the
	// session; it is periodically reannounced instead of occupying an active
	// download slot.
	stalledSince *time.Time
	nextRetryAt  time.Time
	// retryStep counts the retries scheduled so far: each one waits longer
	// than the previous (see tev_stallRetryIntervals), so a dead swarm is not
	// probed, and logged, every hour forever.
	retryStep uint8
	// probeUntil is set while a parked torrent is resumed for a retry; when it
	// passes without byte progress the torrent is parked again. It is not
	// persisted: after a restart a parked torrent is simply parked again.
	probeUntil time.Time
	// persisted reports whether the entry has a database row: parked torrents
	// always do, downloads only once idle for tev_stallPersistAfter, so a
	// restart does not reset the clock of a download that is already stuck.
	persisted bool
	// savedState is what the database row holds (see stallPersistedState):
	// the row is rewritten only when it changes, not at every worker tick.
	savedState string
}

// stallPersistedState is the part of a StallWatch stored in its row.
func stallPersistedState(entry StallWatch) string {
	since := ""
	if entry.stalledSince != nil {
		since = entry.stalledSince.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%d|%d|%s|%d|%d", entry.lastProgressAt.UnixNano(), entry.lastDone, since, entry.nextRetryAt.UnixNano(), entry.retryStep)
}

// StorageMoveRetry is one pending/ongoing asynchronous storage move (implementation of
// `StorageMoveRetry`).
type StorageMoveRetry struct {
	destination string
	postSeed    bool
	attempts    uint8
	nextAttempt time.Time
	inFlight    bool
	// seedEnded is why seeding ended, for a post-seed move that has not landed
	// yet: the import line announces it when the files reach the library, so
	// the start of the move and its arrival are one line, not two.
	seedEnded string
}

// tevTakeSeedEnded consumes the reason seeding ended (see seedFinishedLead):
// it returns it and clears it, so the end of seeding is announced once.
func tevTakeSeedEnded(reason *string) string {
	if reason == nil {
		return ""
	}
	value := *reason
	*reason = ""
	return value
}

const tevMaxStorageMoveRetries uint8 = 5

// ramdiskAdmitMaxProgress is the completion (percent) below which a torrent
// whose metadata just arrived is still worth moving onto the RAM disk. Beyond
// it the payload has really started and stays where it is.
const ramdiskAdmitMaxProgress = 1.0

const (
	// Keep the existing metadata recovery cadence separate from the stalled
	// download state machine below.
	tevMetadataRetryInterval = 10 * time.Minute
	// Report a continuing metadata problem periodically, not on every retry.
	// The first warning still comes with the first retry (about ten minutes);
	// after that, every six hours is enough to follow a wait that may last a
	// day.
	tevMetadataWarnInterval = 6 * time.Hour
)

// ---------------------------------------------------------------------------
// small scalar helpers
// ---------------------------------------------------------------------------

func tevOptionalInt64Equal(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func tevSaturatingMulInt64(value, factor int64) int64 {
	if value == 0 || factor == 0 {
		return 0
	}
	if factor > 0 {
		if value > 0 {
			if value > math.MaxInt64/factor {
				return math.MaxInt64
			}
			return value * factor
		}
		if value < math.MinInt64/factor {
			return math.MinInt64
		}
		return value * factor
	}
	// factor < 0 is not used by the implemented call sites; fall back to a plain
	// multiplication guarded against the simple overflow cases.
	if value > 0 {
		if factor < math.MinInt64/value {
			return math.MinInt64
		}
		return value * factor
	}
	if value < math.MaxInt64/factor {
		return math.MaxInt64
	}
	return value * factor
}

func tevSaturatingAddU8(value uint8, delta uint8) uint8 {
	if value > 255-delta {
		return 255
	}
	return value + delta
}

func tevSettingFloatOr(cfg *Config, key string, fallback float64) float64 {
	if value, ok := cfg.Settings[key]; ok {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			return parsed
		}
	}
	return fallback
}

// ---------------------------------------------------------------------------
// torrent_display_name / remove_failed_torrent
// ---------------------------------------------------------------------------

// tev_torrentDisplayName implements `torrent_display_name`.
func tevTorrentDisplayName(torrents TorrentSession, hash string) string {
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, hash) {
			if strings.TrimSpace(torrent.Name) != "" {
				return torrent.Name
			}
			break
		}
	}
	return "unnamed torrent"
}

// tev_metadataWaitText is the periodic note about a torrent whose file list
// has not arrived: what it is, how long it has waited, and the one detail that
// tells a dead link from a slow swarm.
func tevMetadataWaitText(label string, waited time.Duration, peers int, received int64) string {
	detail := "no peer has answered yet"
	if peers > 0 {
		if received > 0 {
			detail = fmt.Sprintf("%s connected, %s received so far",
				countLabel(peers, "peer", "peers"), logging.HumanBytesI64(received))
		} else {
			detail = fmt.Sprintf("%s connected, nothing received yet",
				countLabel(peers, "peer", "peers"))
		}
	}
	return fmt.Sprintf("⏳ %s — still no file list after %s (%s); retrying.",
		label, logDuration(waited), detail)
}

// tev_userLabel names a torrent the way the user knows it: the title and
// episode from its release when available, else a trimmed display name.
func tevUserLabel(db *Database, torrent models.TorrentView) string {
	if db != nil {
		if metadata, err := db.TorrentMeta(torrent.Hash); err == nil && metadata != nil {
			if label := strings.TrimSpace(logTarget(&metadata.Release)); label != "" {
				return label
			}
		}
	}
	if name := strings.TrimSpace(torrent.Name); name != "" {
		return shortTorrentName(name)
	}
	return "unnamed torrent"
}

// tev_packFileNames renders a compact, bounded list of the outcomes of a season
// pack so the log names what was kept and what was discarded without flooding.
func tevPackFileNames(items []PackFileResult) string {
	if len(items) == 0 {
		return "none"
	}
	const limit = 8
	names := make([]string, 0, len(items))
	for index, item := range items {
		if index >= limit {
			names = append(names, fmt.Sprintf("… and %d more", len(items)-limit))
			break
		}
		names = append(names, filepath.Base(item.Path))
	}
	return strings.Join(names, ", ")
}

// tev_archivedFileNames renders the names currently present in an archived
// season-pack destination. The list is deliberately bounded because a library
// folder can contain more files than the pack being reported.
func tevArchivedFileNames(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	const limit = 8
	names := make([]string, 0, len(paths))
	for index, path := range paths {
		if index >= limit {
			names = append(names, fmt.Sprintf("… and %d more", len(paths)-limit))
			break
		}
		names = append(names, filepath.Base(path))
	}
	return strings.Join(names, ", ")
}

// tev_removeFailedTorrent implements `remove_failed_torrent`: partial files are
// deleted only when the download was incomplete; a completed/seeding torrent's
// library is left untouched.
func tevRemoveFailedTorrent(torrents TorrentSession, hash string) bool {
	name := tevTorrentDisplayName(torrents, hash)
	incomplete := false
	reason := ""
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, hash) {
			incomplete = torrent.Progress < 99.99 && torrent.State != "seeding" && torrent.State != "finished"
			reason = strings.TrimSpace(torrent.Error)
			break
		}
	}
	removed, err := torrents.Remove(hash, incomplete)
	if err != nil {
		logging.Warn("Could not remove the failed download «"+shortTorrentName(name)+"»", "hash", hash, "error", err.Error())
		return false
	}
	if removed {
		message := fmt.Sprintf("🧹 Removed the failed download «%s»", shortTorrentName(name))
		if incomplete {
			message += " and deleted its partial files"
		}
		if reason != "" {
			message += ". The engine reported: " + sourceFailureReason(reason)
		}
		logging.Info(message, "hash", hash)
	} else {
		logging.Debug("failed torrent already removed", "hash", hash, "name", name)
	}
	return true
}

// ---------------------------------------------------------------------------
// mismatched season packs
// ---------------------------------------------------------------------------

// tev_mismatchedPackRelease implements `mismatched_pack_release`.
func tevMismatchedPackRelease(torrents TorrentSession, db *Database, hash string) *models.Release {
	meta, err := db.TorrentMeta(hash)
	if err != nil || meta == nil {
		return nil
	}
	release := meta.Release
	if release.Kind != "series" || !release.IsPack {
		return nil
	}
	name := tevTorrentDisplayName(torrents, hash)
	corrected := ReconcilePackIdentity(&release, name)
	if corrected == nil {
		return nil
	}
	if tevOptionalInt64Equal(corrected.Season, release.Season) && corrected.SeasonEnd == release.SeasonEnd {
		return nil
	}
	result := release
	return &result
}

// packIdentityCheck is a torrent whose pack identity was found consistent:
// the name it was checked against and until when the verdict is reused.
type packIdentityCheck struct {
	name  string
	until time.Time
	// removeRetry marks an entry that is not a consistent verdict but a
	// backoff after a failed removal of an already blocklisted pack: until
	// it expires the torrent is skipped instead of retrying every tick, and
	// the failure is logged only on the first attempt.
	removeRetry bool
}

// packIdentityRecheckInterval is how long a consistent verdict is reused. A new
// torrent name (the metadata arriving) ends the reuse at once.
const packIdentityRecheckInterval = 60 * time.Second

// RejectActivePackIdentityMismatches implements `reject_active_pack_identity_mismatches`.
// checked, when not nil, remembers the torrents found consistent so the 750 ms
// tick does not read and decode every torrent's metadata again.
func RejectActivePackIdentityMismatches(torrents TorrentSession, db *Database, checked map[string]packIdentityCheck) {
	now := time.Now()
	list := torrents.List()
	if checked != nil {
		live := make(map[string]struct{}, len(list))
		for _, torrent := range list {
			live[torrent.Hash] = struct{}{}
		}
		for hash := range checked {
			if _, ok := live[hash]; !ok {
				delete(checked, hash)
			}
		}
	}
	for _, torrent := range list {
		if seen, ok := checked[torrent.Hash]; ok && seen.name == torrent.Name && now.Before(seen.until) {
			continue
		}
		release := tevMismatchedPackRelease(torrents, db, torrent.Hash)
		if release == nil {
			if checked != nil {
				checked[torrent.Hash] = packIdentityCheck{name: torrent.Name, until: now.Add(packIdentityRecheckInterval)}
			}
			continue
		}
		prior, hadPrior := checked[torrent.Hash]
		delete(checked, torrent.Hash)
		alreadyBlocked, _ := db.IsBlocklisted(torrent.Hash)
		if alreadyBlocked {
			removed, err := torrents.Remove(torrent.Hash, true)
			if err != nil || !removed {
				// The engine keeps refusing: back off instead of retrying
				// silently on every tick, and say so only the first time.
				if checked != nil {
					checked[torrent.Hash] = packIdentityCheck{name: torrent.Name, until: now.Add(packIdentityRecheckInterval), removeRetry: true}
				}
				if !hadPrior || !prior.removeRetry {
					reason := "the torrent engine refused"
					if err != nil {
						reason = err.Error()
					}
					logging.Warn("could not remove blocklisted mismatched season pack; will retry", "hash", torrent.Hash, "name", torrent.Name, "error", reason)
				}
			}
			continue
		}
		errorMessage := "torrent metadata season does not match declared season"
		_ = db.MarkTorrentError(torrent.Hash, errorMessage)
		_ = db.Blocklist(release, "season_pack_identity_mismatch")
		_ = db.ForgetRemovedTorrent(torrent.Hash)
		removed, err := torrents.Remove(torrent.Hash, true)
		if err != nil {
			logging.Warn("could not remove mismatched season pack", "hash", torrent.Hash, "error", err.Error())
			// Record that this failure was already logged: on the next
			// tick the torrent is blocklisted, and its branch must not
			// log the same failure again before its backoff marker
			// suppresses it. The check stays due (until is now) so that
			// branch still retries the removal at once.
			if checked != nil {
				checked[torrent.Hash] = packIdentityCheck{name: torrent.Name, until: now, removeRetry: true}
			}
		} else if removed {
			logging.Warn("mismatched season pack removed before completion", "hash", torrent.Hash, "name", torrent.Name)
		}
	}
}

// ---------------------------------------------------------------------------
// storage-move retry machinery
// ---------------------------------------------------------------------------

// tev_storageMoveBackoff implements `storage_move_backoff`.
func tevStorageMoveBackoff(attempt uint8) time.Duration {
	switch attempt {
	case 0, 1:
		return 5 * time.Second
	case 2:
		return 15 * time.Second
	case 3:
		return 60 * time.Second
	case 4:
		return 300 * time.Second
	default:
		return 3600 * time.Second
	}
}

// tev_scheduleStorageMoveRetry implements `schedule_storage_move_retry`.
func tevScheduleStorageMoveRetry(retries map[string]StorageMoveRetry, hash, destination string, postSeed bool, now time.Time) {
	key := strings.ToLower(hash)
	entry, ok := retries[key]
	if !ok {
		entry = StorageMoveRetry{
			destination: destination,
			postSeed:    postSeed,
			nextAttempt: now,
		}
	}
	entry.destination = destination
	entry.postSeed = postSeed
	entry.inFlight = false
	entry.attempts = tevSaturatingAddU8(entry.attempts, 1)
	entry.nextAttempt = now.Add(tevStorageMoveBackoff(entry.attempts))
	retries[key] = entry
}

// storageMoveReporter is implemented by engines that can say which torrents
// are still moving their files.
type storageMoveReporter interface {
	MovingStorage() (map[string]string, bool)
}

// RetryStorageMoves implements `retry_storage_moves`.
func RetryStorageMoves(torrents TorrentSession, moveRequests map[string]struct{}, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry) {
	now := time.Now()
	// Asked once per tick, and only when an in-flight move reached its check.
	var moving map[string]string
	movingKnown := false
	stillMoving := func(hash string) bool {
		if !movingKnown {
			movingKnown = true
			if reporter, ok := torrents.(storageMoveReporter); ok {
				if current, ok := reporter.MovingStorage(); ok {
					moving = current
				}
			}
		}
		_, found := moving[strings.ToLower(hash)]
		return found
	}
	hashes := make([]string, 0, len(retries))
	for hash := range retries {
		hashes = append(hashes, hash)
	}
	for _, hash := range hashes {
		retry, ok := retries[hash]
		if !ok {
			continue
		}
		// Both an in-flight move and a failed one wait for nextAttempt: without
		// the second check a move that keeps failing (destination already
		// occupied) was re-issued on every worker tick, several times a second.
		if now.Before(retry.nextAttempt) {
			continue
		}
		name := tevTorrentDisplayName(torrents, hash)
		// A big move to a NAS can take longer than the in-flight wait. While
		// libtorrent is still copying, re-issuing the move would only fail
		// ("destination exists") and be reported as an error: check again later.
		if retry.inFlight && stillMoving(hash) {
			if entry, ok := retries[hash]; ok {
				entry.nextAttempt = now.Add(time.Minute)
				retries[hash] = entry
			}
			logging.Debug("storage move still copying; waiting for it to finish",
				"hash", hash, "name", name, "destination", retry.destination)
			continue
		}
		if retry.inFlight {
			logging.Debug("storage move still in flight after wait; checking the move again",
				"hash", hash, "name", name, "destination", retry.destination)
			if entry, ok := retries[hash]; ok {
				entry.inFlight = false
				entry.attempts = tevSaturatingAddU8(entry.attempts, 1)
				entry.nextAttempt = now
				retries[hash] = entry
			}
			delete(moveRequests, hash)
		}
		if retry.attempts >= tevMaxStorageMoveRetries {
			if entry, ok := retries[hash]; ok {
				entry.attempts = 0
				entry.nextAttempt = now.Add(tevStorageMoveBackoff(tevMaxStorageMoveRetries))
				retries[hash] = entry
			}
			logging.Warn(fmt.Sprintf("⚠️ «%s» still cannot be moved to %s after several attempts; trying again later", name, retry.destination), "hash", hash)
			continue
		}
		var torrent models.TorrentView
		found := false
		for _, candidate := range torrents.List() {
			if strings.EqualFold(candidate.Hash, hash) {
				torrent = candidate
				found = true
				break
			}
		}
		if !found {
			delete(retries, hash)
			delete(postSeedMoves, hash)
			delete(moveRequests, hash)
			continue
		}
		if SamePath(torrent.SavePath, retry.destination) {
			delete(retries, hash)
			delete(postSeedMoves, hash)
			delete(moveRequests, hash)
			continue
		}
		tevClearEmptyDestination(retry.destination, torrent.Name)
		if err := ValidateDestinationFrom(torrent.SavePath, retry.destination); err != nil {
			tevScheduleStorageMoveRetry(retries, hash, retry.destination, retry.postSeed, now)
			continue
		}
		if _, exists := moveRequests[hash]; exists {
			continue
		}
		moveRequests[hash] = struct{}{}
		destination := retry.destination
		postSeed := retry.postSeed
		moved, err := torrents.MoveStorage(hash, destination)
		if err != nil && tevMoveAlreadyRunning(err) {
			// Restored after a Gextto restart while the engine was still
			// copying: the move is running, wait for it like any in-flight one.
			if entry, ok := retries[hash]; ok {
				entry.inFlight = true
				entry.nextAttempt = now.Add(time.Minute)
				retries[hash] = entry
			}
			if postSeed {
				postSeedMoves[hash] = struct{}{}
			}
			logging.Debug("storage move already running in the engine; waiting for it", "name", torrent.Name, "destination", destination)
		} else if err != nil {
			delete(moveRequests, hash)
			logging.Warn(fmt.Sprintf("⚠️ Could not move «%s» to %s: it will be retried", torrent.Name, destination), "hash", hash, "error", err)
			tevScheduleStorageMoveRetry(retries, hash, destination, postSeed, now)
		} else if moved {
			if entry, ok := retries[hash]; ok {
				entry.inFlight = true
				entry.nextAttempt = now.Add(600 * time.Second)
				retries[hash] = entry
			}
			if postSeed {
				postSeedMoves[hash] = struct{}{}
			}
		} else {
			delete(moveRequests, hash)
			tevScheduleStorageMoveRetry(retries, hash, destination, postSeed, now)
		}
	}
}

// tevSeedCopyWarningDue reports whether the unverified-copy warning for this
// torrent has not been logged yet while it remains in the session.
func tevSeedCopyWarningDue(warnings map[string]time.Time, hash string) bool {
	if warnings == nil {
		return true
	}
	key := strings.ToLower(hash)
	if _, warned := warnings[key]; warned {
		return false
	}
	warnings[key] = time.Now()
	return true
}

// tevSweepSeedCopyWarnings drops warning markers for torrents that have left
// the session so the map stays bounded and a re-added torrent can warn again.
func tevSweepSeedCopyWarnings(warnings map[string]time.Time, list []models.TorrentView) {
	if len(warnings) == 0 {
		return
	}
	present := make(map[string]struct{}, len(list))
	for _, torrent := range list {
		present[strings.ToLower(torrent.Hash)] = struct{}{}
	}
	for key := range warnings {
		if _, ok := present[key]; !ok {
			delete(warnings, key)
		}
	}
}

// ---------------------------------------------------------------------------
// detach sweeps
// ---------------------------------------------------------------------------

// notErrorRecheckInterval is how long DetachErrorTorrents trusts that a
// torrent is not in error before reading its status again.
const notErrorRecheckInterval = 30 * time.Second

// DetachErrorTorrents implements `detach_error_torrents`: it removes torrents
// that were already in the session when the daemon started and are persisted as
// `error` (a leftover from a previous run; files are kept). Torrents added later
// are never detached this way, so re-adding a previously failed torrent works.
// notError, when not nil, remembers until when a torrent was found not in
// error, so the 750 ms tick does not query every torrent kept from the startup.
func DetachErrorTorrents(torrents TorrentSession, db *Database, startupHashes map[string]struct{}, notError map[string]time.Time) {
	now := time.Now()
	for _, torrent := range torrents.List() {
		if _, known := startupHashes[strings.ToLower(torrent.Hash)]; !known {
			continue
		}
		if until, ok := notError[torrent.Hash]; ok && now.Before(until) {
			continue
		}
		status, err := db.TorrentStatus(torrent.Hash)
		isError := err == nil && status != nil && *status == "error"
		if !isError {
			if notError != nil {
				notError[torrent.Hash] = now.Add(notErrorRecheckInterval)
			}
			continue
		}
		delete(notError, torrent.Hash)
		// A torrent with a removed_at that is back in the session was refused
		// earlier and then re-added by the operator: keep it and clear the old
		// refusal instead of detaching it again after every restart.
		reactivated, err := db.ReactivateReAddedTorrent(torrent.Hash)
		if err != nil {
			logging.Warn(fmt.Sprintf("⏳ I could not clear the old refusal of «%s», which was added again; I will try again",
				shortTorrentName(torrent.Name)), "hash", torrent.Hash)
			logging.Debug("could not clear the old refusal of a re-added torrent", "hash", torrent.Hash, "error", err.Error())
		} else if reactivated {
			logging.Info(fmt.Sprintf("♻️ «%s» was added again after a refusal: it is kept and checked as a new download", torrent.Name), "hash", torrent.Hash)
			continue
		}
		_, removeErr := torrents.Remove(torrent.Hash, false)
		if removeErr != nil {
			logging.Warn(detachErrorText(torrent.Name), "hash", torrent.Hash)
			logging.Debug("could not clear a failed download from the session", "hash", torrent.Hash, "error", removeErr.Error())
			continue
		}
		_ = db.MarkTorrentRemovedAt(torrent.Hash)
		logging.Info(fmt.Sprintf("🧹 Failed download «%s» removed from the list after the restart (its files are kept)", torrent.Name), "hash", torrent.Hash)
	}
}

// notDetachableRecheckInterval is how long DetachCompletedArchivedSingles
// trusts that a torrent is not to be detached before checking it again.
const notDetachableRecheckInterval = 30 * time.Second

// DetachCompletedArchivedSingles implements `detach_completed_archived_singles`.
// notDetachable, when not nil, remembers until when a torrent was found not to
// be detached, so the 750 ms tick does not query the database and stat the
// archive for every seeding torrent.
func DetachCompletedArchivedSingles(cfg *Config, torrents TorrentSession, db *Database, notDetachable map[string]time.Time) {
	// Completed singles stay in the session (shown as completed) unless the
	// user asked for automatic removal; this recovery pass must not remove
	// them behind the user's back.
	if cfg != nil && !cfg.Transfer.AutoRemoveCompleted {
		return
	}
	now := time.Now()
	list := torrents.List()
	if notDetachable != nil && len(notDetachable) > 2*len(list)+16 {
		for hash, until := range notDetachable {
			if !now.Before(until) {
				delete(notDetachable, hash)
			}
		}
	}
	keep := func(hash string) {
		if notDetachable != nil {
			notDetachable[hash] = now.Add(notDetachableRecheckInterval)
		}
	}
	failed := 0
	var firstErr error
	for _, torrent := range list {
		if until, ok := notDetachable[torrent.Hash]; ok && now.Before(until) {
			continue
		}
		// The cheap row first: the metadata (a JSON decode) is read only for
		// a completed and archived torrent.
		status, processed, _ := db.TorrentStatusProcessed(torrent.Hash)
		completed := status != nil && *status == "completed"
		if !completed || processed == nil || strings.TrimSpace(*processed) == "" {
			keep(torrent.Hash)
			continue
		}
		meta, _ := db.TorrentMeta(torrent.Hash)
		if meta != nil && meta.Release.IsPack {
			keep(torrent.Hash)
			continue
		}
		processedPath := *processed
		source := CompletionPath(&models.TorrentEvent{
			Kind:     "torrent_finished",
			Hash:     torrent.Hash,
			Name:     torrent.Name,
			SavePath: torrent.SavePath,
		})
		_, processedErr := os.Stat(processedPath)
		_, sourceErr := os.Stat(source)
		if processedErr != nil || sourceErr == nil {
			keep(torrent.Hash)
			continue
		}
		delete(notDetachable, torrent.Hash)
		_, err := torrents.Remove(torrent.Hash, false)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_ = db.MarkTorrentRemovedAt(torrent.Hash)
		logging.Info(detachArchivedText(torrent.Name), "hash", torrent.Hash)
	}
	if failed > 0 {
		if firstErr != nil {
			logging.Debug("gx-torrent did not remove a finished download", "error", firstErr.Error())
		}
		if detachRetryNoticeDue(now) {
			logging.Warn(detachRecoveryText(failed))
		}
	}
}

// ---------------------------------------------------------------------------
// monitor_stalled
// ---------------------------------------------------------------------------

// tev_configuredStallGiveupMinutes implements `configured_stall_giveup_minutes`.
func tevConfiguredStallGiveupMinutes(cfg *Config) float64 {
	if value, ok := cfg.Settings[settingTorrentStallGiveupMin]; ok {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			return parsed
		}
	}
	if value, ok := cfg.Settings["torrent_stall_timeout_min"]; ok {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			if parsed > 0 {
				if parsed > 10080 {
					return parsed
				}
				return 10080
			}
			return 0
		}
	}
	return 20160.0
}

// tev_stallExpired updates a download's progress timer and reports whether it
// has stalled (implementation of `stall_expired`). Peer presence and the instantaneous
// rate are deliberately ignored.
func tevStallExpired(lastProgressAt *time.Time, lastDone *int64, now time.Time, done int64, timeout time.Duration) bool {
	if done > *lastDone {
		*lastProgressAt = now
		*lastDone = done
	}
	return now.Sub(*lastProgressAt) >= timeout
}

// tev_stallProbeWindow is how long a parked torrent stays resumed after each
// retry, waiting for a seeder to answer the reannounce.
const tevStallProbeWindow = 10 * time.Minute

// tev_freshProbeWindow is how long a brand-new download may stay at zero bytes
// with nobody answering before it is abandoned. A dead magnet must not occupy
// a slot until the stall give-up window.
const tevFreshProbeWindow = 15 * time.Minute

// tev_metadataProbeWindow gives a magnet without a single peer a little longer
// than a data download: some trackers answer the file list late, but waiting
// the full metadata give-up window (hours) is not worth it.
const tevMetadataProbeWindow = 30 * time.Minute

// tev_stallPersistAfter is how long a download must go without a byte before
// its progress clock is saved, so it survives a restart.
const tevStallPersistAfter = 5 * time.Minute

// tev_stallRetryIntervals is the wait before each retry of a parked torrent:
// one hour, then three, six, twelve, and every 24 hours thereafter.
var tevStallRetryIntervals = [...]time.Duration{
	time.Hour,
	3 * time.Hour,
	6 * time.Hour,
	12 * time.Hour,
	24 * time.Hour,
}

// tev_stallRetryDelay is the wait before retry number step (0-based). The
// first one honours the configured retry interval (libtorrent_stall_retry_min);
// the later ones follow the backoff, never shorter than that setting.
func tevStallRetryDelay(step uint8, base time.Duration) time.Duration {
	if step == 0 {
		return base
	}
	if step >= uint8(len(tevStallRetryIntervals)) {
		step = uint8(len(tevStallRetryIntervals) - 1)
	}
	if delay := tevStallRetryIntervals[step]; delay > base {
		return delay
	}
	return base
}

// tev_scheduleStallRetry sets when a parked torrent is retried next and
// advances the backoff.
func tevScheduleStallRetry(entry *StallWatch, now time.Time, base time.Duration) time.Duration {
	delay := tevStallRetryDelay(entry.retryStep, base)
	entry.nextRetryAt = now.Add(delay)
	if entry.retryStep < uint8(len(tevStallRetryIntervals)-1) {
		entry.retryStep++
	}
	return delay
}

// tev_stallGiveupWindow is how long a parked torrent is kept before it is
// abandoned, also in minutes; false means never. A dead swarm (zero seeders)
// is very unlikely to revive, so it gets its own shorter window; when it
// expires the gap is retried immediately.
func tevStallGiveupWindow(cfg *Config, torrent *models.TorrentView) (time.Duration, float64, bool) {
	minutes := tevConfiguredStallGiveupMinutes(cfg)
	if deadSwarm := tevSettingFloatOr(cfg, settingTorrentDeadSwarmGiveupMin, 30.0); deadSwarm > 0 {
		if tevIsDeadSwarm(torrent) {
			minutes = deadSwarm
		}
	}
	if minutes <= 0 {
		return 0, 0, false
	}
	return time.Duration(minutes * 60.0 * float64(time.Second)), minutes, true
}

// tev_isDeadSwarm reports whether no connected peer has the complete file and
// the tracker knows of none either. The engine may still call such a torrent
// "downloading" while a probe runs, but waiting cannot complete it.
func tevIsDeadSwarm(torrent *models.TorrentView) bool {
	if torrent == nil {
		return false
	}
	code, _, _ := DiagnoseTorrent(torrent)
	if code == "dead_swarm" {
		return true
	}
	return code == "no_peers" && torrent.NumSeeds == 0 && torrent.NumComplete <= 0
}

// tev_freshProbeDead reports whether the diagnosis says that waiting longer
// cannot help a download that has received no byte.
func tevFreshProbeDead(code string, torrent *models.TorrentView) bool {
	switch code {
	case "dead_swarm", "no_peers":
		return true
	case "metadata":
		// No piece has arrived and nobody is even connected: the magnet is
		// not going to produce a file list.
		return torrent != nil && torrent.NumConnections == 0 && torrent.NumPeers == 0 && torrent.NumComplete <= 0
	}
	return false
}

// tev_freshProbeExpired reports whether a new download has spent its probe
// window at zero bytes without a peer or seeder answering.
func tevFreshProbeExpired(firstSeen, now time.Time, torrent *models.TorrentView) bool {
	if firstSeen.IsZero() || torrent == nil || now.Sub(firstSeen) < tevFreshProbeWindow {
		return false
	}
	if torrent.TotalDone != 0 || torrent.Progress != 0 {
		return false
	}
	code, _, _ := DiagnoseTorrent(torrent)
	return tevFreshProbeDead(code, torrent)
}

// tev_upgradeHasLibraryCopy reports whether the previous version an upgrade
// would replace is a real file, not just a database row left behind by an
// earlier attempt.
func tevUpgradeHasLibraryCopy(db *Database, hash string) bool {
	backups, err := db.UpgradeBackupsFor(hash)
	if err != nil {
		return false
	}
	for _, backup := range backups {
		if backup.ArchivePath == nil {
			continue
		}
		path := strings.TrimSpace(*backup.ArchivePath)
		if path == "" {
			continue
		}
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// tev_deadSwarmBlocklistTTL is how long a release abandoned for a dead swarm
// stays blocklisted. A swarm can revive, so the release returns among the
// candidates after this window and can still be picked up as an upgrade; zero
// keeps it blocked forever.
func tevDeadSwarmBlocklistTTL(cfg *Config) time.Duration {
	days := numberSettingInt(cfg.Settings, settingTorrentDeadSwarmBlocklistDays, 7)
	if days <= 0 {
		return 0
	}
	// A century is already forever for a swarm; the cap keeps an absurd value
	// from overflowing the duration and turning into a negative date.
	if days > 36500 {
		days = 36500
	}
	return time.Duration(days) * 24 * time.Hour
}

// tev_abandonTorrent removes a download that cannot complete, restores the
// previous library copy when it was an upgrade, blocklists the release and
// clears the gap so the next search can look for another version.
func tevAbandonTorrent(cfg *Config, db *Database, torrents TorrentSession, notifier *Notifier, torrent models.TorrentView, watch map[string]StallWatch, why, code string) {
	var metadata *models.TorrentMeta
	if value, err := db.TorrentMeta(torrent.Hash); err == nil && value != nil {
		metadata = value
	}
	hasLibraryCopy := tevUpgradeHasLibraryCopy(db, torrent.Hash)
	salvaged, salvageRestored := tevSalvagePackEpisodes(cfg, torrents, db, torrent, metadata)
	restored, _ := db.RestoreUpgrade(torrent.Hash)
	restored = restored || salvageRestored
	_ = db.MarkTorrentError(torrent.Hash, code)
	var period time.Duration
	if metadata != nil {
		period, _ = db.BlocklistDeadSwarm(&metadata.Release, tevDeadSwarmBlocklistTTL(cfg))
	}
	nextStep := "the next search will look for another version"
	if hasLibraryCopy {
		nextStep = "the copy in the library stays"
	}
	if salvaged > 0 {
		nextStep = "the next search will look for the episodes still missing"
	}
	revival := ""
	if period > 0 {
		revival = fmt.Sprintf(" It can be tried again in %s.", countLabel(int64(period/(24*time.Hour)), "day", "days"))
	}
	logging.Warn(fmt.Sprintf("❌ Gave up on %s: %s. It is removed; %s.%s",
		tevUserLabel(db, torrent), why, nextStep, revival), "hash", torrent.Hash)
	if tevRemoveFailedTorrent(torrents, torrent.Hash) {
		_ = db.MarkTorrentRemovedAt(torrent.Hash)
	}
	if metadata != nil && metadata.Release.Series != nil && metadata.Release.Season != nil {
		episodes := metadata.Release.EpisodeRange
		if len(episodes) == 0 && metadata.Release.Episode != nil {
			episodes = []int64{*metadata.Release.Episode}
		}
		for _, episode := range episodes {
			if episode > 0 {
				_ = db.ClearGapSearched(*metadata.Release.Series, *metadata.Release.Season, episode)
			}
		}
	}
	if notifier != nil {
		_ = notifier.NotifyEvent("download_failed", map[string]any{
			"hash":              torrent.Hash,
			"title":             torrent.Name,
			"error":             code,
			"upgrade_restored":  restored,
			"salvaged_episodes": salvaged,
		})
	}
	delete(watch, torrent.Hash)
	torrents.ClearStalled(torrent.Hash)
	_ = db.DeleteStallWatch(torrent.Hash)
}

// MonitorStalled implements `monitor_stalled`.
func MonitorStalled(cfg *Config, torrents TorrentSession, db *Database, notifier *Notifier, watch map[string]StallWatch) {
	stallAfterMinutes := tevSettingFloatOr(cfg, settingTorrentStallAfterMin, 60.0)
	retryMinutes := tevSettingFloatOr(cfg, settingTorrentStallRetryMin, 60.0)
	if stallAfterMinutes <= 0 {
		clear(watch)
		return
	}
	stallTimeout := time.Duration(stallAfterMinutes * 60.0 * float64(time.Second))
	retryValue := retryMinutes
	if retryValue < 1.0 {
		retryValue = 1.0
	}
	retryTimeout := time.Duration(retryValue * 60.0 * float64(time.Second))
	probeTimeout := tevStallProbeWindow
	if probeTimeout > retryTimeout/2 {
		probeTimeout = retryTimeout / 2
	}
	m := &stallMonitor{cfg: cfg, torrents: torrents, db: db, notifier: notifier, watch: watch, now: time.Now(),
		stallAfterMinutes: stallAfterMinutes, stallTimeout: stallTimeout, retryTimeout: retryTimeout, probeTimeout: probeTimeout}
	live := map[string]struct{}{}
	for _, torrent := range torrents.List() {
		live[torrent.Hash] = struct{}{}
		m.check(torrent)
	}
	for hash, entry := range watch {
		if _, ok := live[hash]; !ok {
			delete(watch, hash)
			if stallWatchPersisted(entry) {
				_ = db.DeleteStallWatch(hash)
			}
		}
	}
}

// stallMonitor is one pass of MonitorStalled: the timeouts of the settings and
// the clocks of the watched torrents.
type stallMonitor struct {
	cfg               *Config
	torrents          TorrentSession
	db                *Database
	notifier          *Notifier
	watch             map[string]StallWatch
	now               time.Time
	stallAfterMinutes float64
	stallTimeout      time.Duration
	retryTimeout      time.Duration
	probeTimeout      time.Duration
}

// check times one torrent: a finished or user-paused one leaves the watch, a
// downloading one is timed and parked when it stops, a parked one is retried
// or given up.
func (m *stallMonitor) check(torrent models.TorrentView) {
	entry, watched := m.watch[torrent.Hash]
	parked := watched && entry.stalledSince != nil
	finished := torrent.Progress >= 100.0 || torrent.State == "finished" || torrent.State == "seeding"
	// A data check or metadata fetch (typically right after a restart) is
	// not a verdict: keep the clock as it is until the torrent settles.
	transient := !finished && torrent.State != "downloading" && torrent.State != "stalled" && torrent.State != "paused"
	if transient {
		return
	}
	// A parked torrent shows up as stalled, paused or downloading (during a
	// probe): none of these ends the stall, so its clock and give-up
	// deadline survive. A torrent that is not parked is timed only while it
	// is really downloading; user-paused torrents never enter watch.
	if finished || (!parked && torrent.State == "paused") {
		if watched {
			m.torrents.ClearStalled(torrent.Hash)
			// Only idle or stalled entries were persisted: do not issue a DELETE
			// for every seeding/paused torrent at every tick.
			if entry.persisted {
				_ = m.db.DeleteStallWatch(torrent.Hash)
			}
			delete(m.watch, torrent.Hash)
		}
		return
	}
	if !parked {
		m.timeActive(torrent, entry, watched)
		return
	}
	m.followParked(torrent, entry)
}

// timeActive times a downloading torrent and parks it once it made no progress
// for the stall window; a fresh torrent nobody answers is abandoned.
func (m *stallMonitor) timeActive(torrent models.TorrentView, entry StallWatch, watched bool) {
	if !watched {
		entry = StallWatch{lastProgressAt: m.now, lastDone: torrent.TotalDone, firstSeen: m.now}
	} else if entry.firstSeen.IsZero() {
		entry.firstSeen = m.now
	}
	if tevFreshProbeExpired(entry.firstSeen, m.now, &torrent) {
		tevAbandonTorrent(m.cfg, m.db, m.torrents, m.notifier, torrent, m.watch,
			"no peer or seeder answered in "+logDuration(tevFreshProbeWindow), "probe timeout")
		return
	}
	progressAt := entry.lastProgressAt
	lastDone := entry.lastDone
	expired := tevStallExpired(&progressAt, &lastDone, m.now, torrent.TotalDone, m.stallTimeout)
	entry.lastProgressAt = progressAt
	entry.lastDone = lastDone
	if !expired {
		idle := m.now.Sub(entry.lastProgressAt) >= tevStallPersistAfter
		switch {
		case idle && !entry.persisted:
			if err := m.db.SaveStallWatch(torrent.Hash, entry); err == nil {
				entry.persisted = true
				entry.savedState = stallPersistedState(entry)
			}
		case !idle && entry.persisted:
			_ = m.db.DeleteStallWatch(torrent.Hash)
			entry.persisted = false
		}
		m.watch[torrent.Hash] = entry
		return
	}
	if _, err := m.torrents.MarkStalled(torrent.Hash); err != nil {
		logging.Debug("could not park stalled torrent",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		m.watch[torrent.Hash] = entry
		return
	}
	stamp := m.now
	entry.stalledSince = &stamp
	code, reason, hint := DiagnoseTorrent(&torrent)
	logging.Warn(fmt.Sprintf("⏸️ «%s» is stuck at %s: %s. It is set aside so other downloads can proceed, and retried in %s, then less and less often (up to once a day)",
		torrent.Name, logPercent(torrent.Progress), stallReasonForLog(code, &torrent),
		logDuration(tevStallRetryDelay(0, m.retryTimeout))), "hash", torrent.Hash)
	logging.Debug("download stalled",
		"hash", torrent.Hash,
		"name", torrent.Name,
		"progress", torrent.Progress,
		"num_peers", torrent.NumPeers,
		"num_seeds", torrent.NumSeeds,
		"swarm_seeds", torrent.NumComplete,
		"swarm_peers", torrent.NumIncomplete,
		"reason", code,
		"detail", reason,
		"hint", hint,
		"stall_after_minutes", m.stallAfterMinutes,
	)
	tevScheduleStallRetry(&entry, m.now, m.retryTimeout)
	if err := m.db.SaveStallWatch(torrent.Hash, entry); err != nil {
		logging.Debug("could not persist stalled torrent retry state", "hash", torrent.Hash, "error", err.Error())
	} else {
		entry.persisted = true
		entry.savedState = stallPersistedState(entry)
	}
	m.watch[torrent.Hash] = entry
	return
}

// followParked retries a parked torrent on its schedule, resumes it when a
// probe brings bytes, and abandons it after the give-up window.
func (m *stallMonitor) followParked(torrent models.TorrentView, entry StallWatch) {
	probing := !entry.probeUntil.IsZero()
	if torrent.TotalDone > entry.lastDone {
		// Only bytes received during a probe prove the swarm is back: while
		// parked the torrent is paused, so a higher count there comes from a
		// data check and merely moves the baseline.
		if probing {
			logging.Info(fmt.Sprintf("▶️ «%s» is downloading again (%s)", torrent.Name, logPercent(torrent.Progress)), "hash", torrent.Hash)
			logging.Debug("stalled torrent made byte progress",
				"hash", torrent.Hash, "recovered_bytes", torrent.TotalDone-entry.lastDone, "progress", torrent.Progress)
			m.torrents.ClearStalled(torrent.Hash)
			_ = m.db.DeleteStallWatch(torrent.Hash)
			m.watch[torrent.Hash] = StallWatch{lastProgressAt: m.now, lastDone: torrent.TotalDone, firstSeen: m.now}
			return
		}
		entry.lastDone = torrent.TotalDone
	}
	stalledSince := *entry.stalledSince
	entryGiveup, entryGiveupMinutes, hasEntryGiveup := tevStallGiveupWindow(m.cfg, &torrent)
	if hasEntryGiveup && m.now.Sub(stalledSince) >= entryGiveup {
		why := fmt.Sprintf("stuck at %s for %s", logPercent(torrent.Progress),
			logDuration(time.Duration(entryGiveupMinutes*float64(time.Minute))))
		tevAbandonTorrent(m.cfg, m.db, m.torrents, m.notifier, torrent, m.watch, why, "stalled download")
		return
	}
	switch {
	case probing && !m.now.Before(entry.probeUntil):
		// The probe brought no bytes: park it again until the next retry.
		if _, err := m.torrents.MarkStalled(torrent.Hash); err != nil {
			logging.Debug("could not park stalled torrent after its retry",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		} else {
			entry.probeUntil = time.Time{}
		}
	case probing:
		// Still probing: give the swarm time to answer the reannounce.
	case !m.now.Before(entry.nextRetryAt):
		value, err := m.torrents.Restart(torrent.Hash)
		if err != nil {
			logging.Debug("stalled torrent restart failed",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
			entry.nextRetryAt = m.now.Add(15 * time.Second)
		} else if value {
			next := tevScheduleStallRetry(&entry, m.now, m.retryTimeout)
			logging.Info(fmt.Sprintf("🔁 «%s» is still stuck; looking for other users to download from again (next attempt in %s)",
				torrent.Name, logDuration(next)), "hash", torrent.Hash)
			entry.probeUntil = m.now.Add(m.probeTimeout)
		} else {
			logging.Debug("stalled torrent restart unavailable in current mode",
				"hash", torrent.Hash, "name", torrent.Name)
			entry.nextRetryAt = m.now.Add(15 * time.Second)
		}
	case torrent.State != "stalled":
		// After a daemon restart a parked torrent comes back merely paused, or
		// running if it was probing: park it again.
		if _, err := m.torrents.MarkStalled(torrent.Hash); err != nil {
			logging.Debug("could not park stalled torrent",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		}
	}
	if state := stallPersistedState(entry); !entry.persisted || state != entry.savedState {
		if err := m.db.SaveStallWatch(torrent.Hash, entry); err != nil {
			logging.Debug("could not persist stalled torrent retry state", "hash", torrent.Hash, "error", err.Error())
		} else {
			entry.persisted = true
			entry.savedState = state
		}
	}
	m.watch[torrent.Hash] = entry
}

// stallWatchPersisted reports whether a monitor entry has a database row.
func stallWatchPersisted(entry StallWatch) bool {
	return entry.persisted
}

// ---------------------------------------------------------------------------
// monitor_metadata
// ---------------------------------------------------------------------------

func tevMetadataRetryWarningDue(lastWarning, now time.Time) bool {
	return lastWarning.IsZero() || now.Sub(lastWarning) >= tevMetadataWarnInterval
}

// tev_forgetMetadataWait ends the metadata wait of a torrent and drops its
// persisted clock. The wait is saved only while it is running, so the give-up
// does not start over at every restart.
func tevForgetMetadataWait(db *Database, hash string, waitStart, firstSeen, lastWarning map[string]time.Time) {
	_, waited := firstSeen[hash]
	delete(waitStart, hash)
	delete(firstSeen, hash)
	delete(lastWarning, hash)
	if !waited {
		return
	}
	if err := db.ClearMetadataWait(hash); err != nil {
		logging.Debug("could not clear the metadata wait state", "hash", hash, "error", err.Error())
	}
}

// MonitorMetadata implements `monitor_metadata`. The retry cadence and give-up
// policy are unchanged; the repeated warning is rate-limited, and the wait
// start is kept in the database so a restart does not restart the give-up
// clock.
func MonitorMetadata(cfg *Config, torrents TorrentSession, db *Database, notifier *Notifier, waitStart, firstSeen, lastWarning map[string]time.Time) {
	giveupMinutes := tevSettingFloatOr(cfg, "torrent_metadata_giveup_min", 180.0)
	if giveupMinutes <= 0 {
		for hash := range firstSeen {
			_ = db.ClearMetadataWait(hash)
		}
		clear(waitStart)
		clear(firstSeen)
		clear(lastWarning)
		return
	}
	giveup := time.Duration(giveupMinutes * 60.0 * float64(time.Second))
	now := time.Now()
	live := map[string]struct{}{}
	for _, torrent := range torrents.List() {
		live[torrent.Hash] = struct{}{}
		if torrent.HasMetadata {
			if started, ok := firstSeen[torrent.Hash]; ok {
				if waited := now.Sub(started); waited >= time.Minute {
					logging.Info(fmt.Sprintf("✅ %s — the file list arrived after %s; the download can start.",
						tevUserLabel(db, torrent), logDuration(waited)), "hash", torrent.Hash)
				}
			}
			tevForgetMetadataWait(db, torrent.Hash, waitStart, firstSeen, lastWarning)
			continue
		}
		// A paused magnet is waiting for a download slot and must not age out.
		if torrent.State == "paused" {
			tevForgetMetadataWait(db, torrent.Hash, waitStart, firstSeen, lastWarning)
			continue
		}
		if torrent.State != "downloading_metadata" {
			// The wait restarts whenever the torrent leaves the metadata state.
			// Saying so avoids a log that looks like the same ten minutes
			// repeating forever after a state flap.
			if started, ok := firstSeen[torrent.Hash]; ok {
				if waited := now.Sub(started); waited >= 5*time.Minute {
					logging.Info(fmt.Sprintf("⏳ %s — the wait for the file list started again after %s, because the download changed state.",
						tevUserLabel(db, torrent), logDuration(waited)), "hash", torrent.Hash)
				}
			}
			tevForgetMetadataWait(db, torrent.Hash, waitStart, firstSeen, lastWarning)
			continue
		}
		started, ok := firstSeen[torrent.Hash]
		if !ok {
			started = now
			firstSeen[torrent.Hash] = now
			if err := db.SaveMetadataWait(torrent.Hash, now); err != nil {
				logging.Debug("could not save the metadata wait state", "hash", torrent.Hash, "error", err.Error())
			}
		}
		retryAt, ok := waitStart[torrent.Hash]
		if !ok {
			retryAt = now
			waitStart[torrent.Hash] = now
		}
		// A magnet that has not met a single peer after the probe window is not
		// going to produce a file list: do not keep it for the full metadata
		// give-up window.
		if now.Sub(started) >= tevMetadataProbeWindow &&
			torrent.NumConnections == 0 && torrent.NumPeers == 0 && torrent.NumComplete <= 0 {
			tevAbandonTorrent(cfg, db, torrents, notifier, torrent, nil,
				"no peer answered in "+logDuration(tevMetadataProbeWindow)+" while waiting for the file list", "metadata timeout")
			tevForgetMetadataWait(db, torrent.Hash, waitStart, firstSeen, lastWarning)
			continue
		}
		if now.Sub(started) >= giveup {
			metadata, _ := db.TorrentMeta(torrent.Hash)
			if metadata != nil {
				_ = db.Blocklist(&metadata.Release, "dead_magnet")
			}
			restored, _ := db.RestoreUpgrade(torrent.Hash)
			_ = db.MarkTorrentError(torrent.Hash, "metadata timeout")
			logging.Warn(fmt.Sprintf("❌ Giving up on %s: nobody provided the file list in %s, so the link is probably dead. The download is removed.",
				tevUserLabel(db, torrent), logDuration(time.Duration(giveupMinutes*float64(time.Minute)))), "hash", torrent.Hash)
			if tevRemoveFailedTorrent(torrents, torrent.Hash) {
				_ = db.MarkTorrentRemovedAt(torrent.Hash)
			}
			_ = notifier.NotifyEvent("torrent_error", map[string]any{
				"hash":             torrent.Hash,
				"name":             torrent.Name,
				"title":            torrent.Name,
				"error":            "metadata timeout",
				"upgrade_restored": restored,
			})
			tevForgetMetadataWait(db, torrent.Hash, waitStart, firstSeen, lastWarning)
		} else if now.Sub(retryAt) >= tevMetadataRetryInterval {
			value, err := torrents.Reannounce(torrent.Hash)
			if err != nil {
				logging.Debug("metadata reannounce failed",
					"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
			} else if value {
				previousWarning := lastWarning[torrent.Hash]
				if tevMetadataRetryWarningDue(previousWarning, now) {
					logging.Warn(tevMetadataWaitText(tevUserLabel(db, torrent), now.Sub(started),
						torrent.NumConnections, torrent.TotalDone), "hash", torrent.Hash)
					lastWarning[torrent.Hash] = now
				} else {
					logging.Debug("torrent metadata retry still pending",
						"hash", torrent.Hash,
						"name", torrent.Name,
						"elapsed_minutes", int(now.Sub(started).Minutes()))
				}
			} else {
				logging.Debug("metadata reannounce unavailable in current mode",
					"hash", torrent.Hash, "name", torrent.Name)
			}
			waitStart[torrent.Hash] = now
		}
	}
	for hash := range waitStart {
		if _, ok := live[hash]; !ok {
			delete(waitStart, hash)
			delete(lastWarning, hash)
		}
	}
	for hash := range firstSeen {
		if _, ok := live[hash]; !ok {
			tevForgetMetadataWait(db, hash, waitStart, firstSeen, lastWarning)
		}
	}
}

// ---------------------------------------------------------------------------
// seed-limit helpers
// ---------------------------------------------------------------------------

// tev_needsInfiniteSeedResume implements `needs_infinite_seed_resume`: a
// completed torrent that must seed without limits, left paused (by a previous
// seed limit or by hand), is resumed.
//
// "Without limits" is answered by the seed policy itself, not by the raw
// per-torrent values: a seed rule or the global limits can still apply to a
// torrent whose own ratio/days are zero, and reading only those values here
// made Gextto resume a torrent its own policy had just paused, every few
// seconds, for as long as the two disagreed.
func tevNeedsInfiniteSeedResume(policy *seedPolicy, torrent *models.TorrentView) bool {
	if torrent.Progress < 100.0 || torrent.State != "paused" || torrent.AutoManaged {
		return false
	}
	return policy.limitsFor(seedViewForPolicy(*torrent)).none()
}

// tev_seedsForever reports whether a torrent's seed policy never ends: an
// explicit per-torrent zero, or the absence of any global limit. A move that is
// deferred until "end of seed" would then never happen, so the caller should
// import the file immediately instead.
func tevSeedsForever(cfg *Config, torrents TorrentSession, hash string) bool {
	view := models.TorrentView{Hash: hash, SeedRatio: -1, SeedDays: -1}
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, hash) {
			view = torrent
			break
		}
	}
	view = *seedViewForPolicy(view)
	return resolveSeedLimits(cfg, nil, view.SeedRatio, view.SeedDays).none()
}

// tev_seedsForeverByPolicy is tev_seedsForever with the seed rules: a torrent
// whose origin matches a rule with a limit does not seed forever even when no
// global limit is set.
func tevSeedsForeverByPolicy(cfg *Config, db *Database, torrents TorrentSession, hash string) bool {
	view := models.TorrentView{Hash: hash, SeedRatio: -1, SeedDays: -1}
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, hash) {
			view = torrent
			break
		}
	}
	return newSeedPolicy(cfg, db).limitsFor(seedViewForPolicy(view)).none()
}

// seedViewForPolicy is the view the seed policy reads. An eD2k download has no
// limits of its own (aMule reports zeros, which would read as an explicit
// "seed forever"): it inherits the seed rules and the global limits, so an
// eD2k file is kept sharing exactly when the configured seed is unlimited.
func seedViewForPolicy(view models.TorrentView) *models.TorrentView {
	if view.Network == networkEd2k {
		view.SeedRatio, view.SeedDays = -1, -1
	}
	return &view
}

// tev_effectiveDownloadForRatio implements `effective_download_for_ratio`.
func tevEffectiveDownloadForRatio(torrent *models.TorrentView) float64 {
	if torrent.AllTimeDownload > 0 {
		return float64(torrent.AllTimeDownload)
	}
	totalSize := torrent.TotalSize
	if totalSize < 0 {
		totalSize = 0
	}
	return float64(totalSize)
}

// seedLimitsForTorrent returns the seed ratio and time limit that apply to a
// torrent: its own when positive, the global ones when negative (inherit), none
// when zero (unlimited). A nil pointer means no such limit (seed forever).
func seedLimitsForTorrent(cfg *Config, seedRatio float64, seedDays int64) (ratio *float64, timeLimit *int64) {
	if seedRatio > 0 {
		value := seedRatio
		ratio = &value
	} else if seedRatio < 0 && cfg != nil && cfg.Transfer.SeedRatio > 0 {
		value := cfg.Transfer.SeedRatio
		ratio = &value
	}
	if seedDays > 0 {
		value := seedDays * 86_400
		timeLimit = &value
	} else if seedDays < 0 && cfg != nil {
		switch {
		case cfg.Transfer.SeedTimeDays > 0:
			value := cfg.Transfer.SeedTimeDays * 86_400
			timeLimit = &value
		case cfg.Transfer.SeedTimeMinutes > 0:
			value := cfg.Transfer.SeedTimeMinutes * 60
			timeLimit = &value
		}
	}
	return ratio, timeLimit
}

// tev_seedLimitsReached implements `seed_limits_reached`.
func tevSeedLimitsReached(cfg *Config, torrent *models.TorrentView) (bool, bool) {
	globalRatio := 0.0
	globalRatioSet := false
	if cfg.Transfer.SeedRatio > 0.0 {
		globalRatio = cfg.Transfer.SeedRatio
		globalRatioSet = true
	}
	globalTime := int64(0)
	globalTimeSet := false
	if cfg.Transfer.SeedTimeDays > 0 {
		globalTime = tevSaturatingMulInt64(cfg.Transfer.SeedTimeDays, 86_400)
		globalTimeSet = true
	} else if cfg.Transfer.SeedTimeMinutes > 0 {
		globalTime = tevSaturatingMulInt64(cfg.Transfer.SeedTimeMinutes, 60)
		globalTimeSet = true
	}
	ratioLimit := 0.0
	ratioLimitSet := false
	if torrent.SeedRatio > 0.0 {
		ratioLimit = torrent.SeedRatio
		ratioLimitSet = true
	} else if torrent.SeedRatio < 0.0 {
		ratioLimit = globalRatio
		ratioLimitSet = globalRatioSet
	}
	timeLimit := int64(0)
	timeLimitSet := false
	if torrent.SeedDays > 0 {
		timeLimit = tevSaturatingMulInt64(torrent.SeedDays, 86_400)
		timeLimitSet = true
	} else if torrent.SeedDays < 0 {
		timeLimit = globalTime
		timeLimitSet = globalTimeSet
	}
	ratioReached := false
	if ratioLimitSet {
		download := tevEffectiveDownloadForRatio(torrent)
		ratioReached = download > 0.0 && (float64(torrent.AllTimeUpload)/download) >= ratioLimit
	}
	timeReached := timeLimitSet && torrent.SeedingSeconds >= timeLimit
	return ratioReached, timeReached
}

// ---------------------------------------------------------------------------
// seed-policy verdicts (per-torrent state read once, verdicts cached)
// ---------------------------------------------------------------------------

// tevSeedVerdictTTL bounds how long a cached disposable verdict is trusted:
// a paused torrent below its seed limits used to re-run several SQLite
// queries encumbered by EvalSymlinks/Stat at every 750 ms tick, forever.
// The signature (status, processed path, save path, a fingerprint of the
// processed file, and for the pack verdict the release's pack flag)
// invalidates a verdict ahead of the TTL expiry whenever an input moves —
// in particular a deleted library copy must never keep answering
// "disposable" from cache.
const tevSeedVerdictTTL = 30 * time.Second

// tevProgressUnknown marks a verdict computed by a caller that does not know
// the torrent progress (the legacy wrappers below); progress is then not
// part of the signature check for that lookup.
const tevProgressUnknown = -1.0

// tevSeedState is the database state the seed-policy helpers need for one
// torrent, read once per pass (status and processed path from one row, the
// metadata lazily and at most once) instead of once per helper.
type tevSeedState struct {
	status     *string
	processed  *string
	meta       *models.TorrentMeta
	metaErr    error
	metaLoaded bool
}

func tevLoadSeedState(db *Database, hash string) *tevSeedState {
	state := &tevSeedState{}
	if db != nil {
		state.status, state.processed, _ = db.TorrentStatusProcessed(hash)
	}
	return state
}

// metadata reads the torrent metadata at most once per state.
func (s *tevSeedState) metadata(db *Database, hash string) (*models.TorrentMeta, error) {
	if !s.metaLoaded {
		s.metaLoaded = true
		if db != nil {
			s.meta, s.metaErr = db.TorrentMeta(hash)
		}
	}
	return s.meta, s.metaErr
}

func (s *tevSeedState) completed() bool {
	return s.status != nil && *s.status == "completed"
}

func (s *tevSeedState) processedPath() string {
	if s.processed == nil {
		return ""
	}
	return *s.processed
}

// tevSeedVerdict is one hash's cached seed-policy verdicts.
type tevSeedVerdict struct {
	status      string
	processed   string
	savePath    string
	processedFP string
	progress    float64 // tevProgressUnknown when the writer did not know it
	metaPack    int8    // release IsPack flag the archived-pack verdict was computed with
	metaPackSet bool

	disposable      bool
	disposableSet   bool
	archivedPack    bool
	archivedPackSet bool

	until time.Time
}

// tevSeedSignature is what a cached verdict is keyed by. The disposable
// verdict also depends on the processed file still existing (its fingerprint
// covers existence, size and mtime), and the archived-pack verdict on the
// release's pack flag; both computations ignore progress, so an unknown
// progress on either side is compatible rather than a miss.
type tevSeedSignature struct {
	status      string
	processed   string
	savePath    string
	processedFP string
	progress    float64
	metaPack    int8
	metaPackSet bool
}

func tevProcessedFingerprint(processed string) string {
	if strings.TrimSpace(processed) == "" {
		return ""
	}
	info, err := os.Stat(processed)
	if err != nil {
		return "missing"
	}
	return strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatBool(info.IsDir())
}

func (v tevSeedVerdict) matchesBase(sig tevSeedSignature) bool {
	return v.status == sig.status && v.processed == sig.processed && v.savePath == sig.savePath && v.processedFP == sig.processedFP
}

func tevSeedProgressCompatible(stored, wanted float64) bool {
	return stored == wanted || stored == tevProgressUnknown || wanted == tevProgressUnknown
}

// tevSeedVerdictsCache memoises the disposable verdicts above, keyed by hash
// and guarded by their signature. It is process-wide like seedIdle: the
// verdicts are a pure function of (database row, paths, filesystem), and the
// signature plus TTL bound any staleness.
var tevSeedVerdictsCache = struct {
	sync.Mutex
	entries map[string]tevSeedVerdict
}{entries: map[string]tevSeedVerdict{}}

const tevSeedVerdictMaxEntries = 4096

func tevSeedVerdictLookup(hash string, sig tevSeedSignature) (tevSeedVerdict, bool) {
	tevSeedVerdictsCache.Lock()
	defer tevSeedVerdictsCache.Unlock()
	entry, ok := tevSeedVerdictsCache.entries[strings.ToLower(hash)]
	if !ok || !entry.matchesBase(sig) || !tevSeedProgressCompatible(entry.progress, sig.progress) {
		return tevSeedVerdict{}, false
	}
	if sig.metaPackSet && (!entry.metaPackSet || entry.metaPack != sig.metaPack) {
		return tevSeedVerdict{}, false
	}
	if time.Now().After(entry.until) {
		return tevSeedVerdict{}, false
	}
	return entry, true
}

func tevSeedVerdictStore(hash string, sig tevSeedSignature, update func(*tevSeedVerdict)) {
	tevSeedVerdictsCache.Lock()
	defer tevSeedVerdictsCache.Unlock()
	key := strings.ToLower(hash)
	entry, ok := tevSeedVerdictsCache.entries[key]
	if !ok || !entry.matchesBase(sig) {
		entry = tevSeedVerdict{status: sig.status, processed: sig.processed, savePath: sig.savePath, processedFP: sig.processedFP, progress: sig.progress}
	} else if sig.progress != tevProgressUnknown {
		entry.progress = sig.progress
	}
	if sig.metaPackSet {
		entry.metaPack = sig.metaPack
		entry.metaPackSet = true
	}
	update(&entry)
	entry.until = time.Now().Add(tevSeedVerdictTTL)
	tevSeedVerdictsCache.entries[key] = entry
	if len(tevSeedVerdictsCache.entries) > tevSeedVerdictMaxEntries {
		now := time.Now()
		for k, candidate := range tevSeedVerdictsCache.entries {
			if now.After(candidate.until) {
				delete(tevSeedVerdictsCache.entries, k)
			}
		}
		if len(tevSeedVerdictsCache.entries) > tevSeedVerdictMaxEntries {
			clear(tevSeedVerdictsCache.entries)
		}
	}
}

// tevArchivedPackDisposableWithState is the state-threaded form of
// tevArchivedPackSourceDisposable.
func tevArchivedPackDisposableWithState(db *Database, hash, savePath string, state *tevSeedState, progress float64) bool {
	status := ""
	if state != nil {
		status = state.statusValue()
	}
	processed := ""
	if state != nil {
		processed = state.processedPath()
	}
	// The verdict depends on the release being a pack: load that one flag
	// (once per pass, through the threaded state) so a metadata change
	// cannot keep serving the old verdict.
	sig := tevSeedSignature{status: status, processed: processed, savePath: savePath, processedFP: tevProcessedFingerprint(processed), progress: progress}
	if state != nil {
		if meta, _ := state.metadata(db, hash); meta != nil {
			sig.metaPackSet = true
			if meta.Release.IsPack {
				sig.metaPack = 1
			}
		}
	}
	if entry, ok := tevSeedVerdictLookup(hash, sig); ok && entry.archivedPackSet {
		return entry.archivedPack
	}
	verdict := tevComputeArchivedPackDisposable(db, hash, savePath, state)
	tevSeedVerdictStore(hash, sig, func(entry *tevSeedVerdict) {
		entry.archivedPack = verdict
		entry.archivedPackSet = true
	})
	return verdict
}

func tevComputeArchivedPackDisposable(db *Database, hash, savePath string, state *tevSeedState) bool {
	if state == nil || !state.completed() {
		return false
	}
	processed := state.processedPath()
	if strings.TrimSpace(processed) == "" {
		return false
	}
	if meta, _ := state.metadata(db, hash); meta == nil || !meta.Release.IsPack {
		return false
	}
	return !pathStartsWith(processed, savePath)
}

func (s *tevSeedState) statusValue() string {
	if s.status == nil {
		return ""
	}
	return *s.status
}

// tev_archivedPackSourceDisposable implements `archived_pack_source_disposable`.
func tevArchivedPackSourceDisposable(db *Database, hash, savePath string) bool {
	state := tevLoadSeedState(db, hash)
	return tevArchivedPackDisposableWithState(db, hash, savePath, state, tevProgressUnknown)
}

// tevIsComicTorrent reports whether the torrent is tagged as a comic.
func tevIsComicTorrent(db *Database, hash string) bool {
	if db == nil {
		return false
	}
	origins, err := db.TorrentOrigins()
	if err != nil {
		return false
	}
	origin, ok := origins[strings.ToLower(hash)]
	return ok && origin.Category == "comic"
}

// tevComicTempDir returns the configured temporary folder for comics, if any.
func tevComicTempDir(cfg *Config) *string {
	if temp, _ := comicCategoryDirs(cfg, "Comic"); temp != nil {
		return temp
	}
	temp, _ := comicCategoryDirs(cfg, "Fumetto")
	return temp
}

// tevTorrentInTempOrRamdisk reports whether savePath is still a temporary or
// RAM-disk staging folder that post-seed relocation should move out of.
func tevTorrentInTempOrRamdisk(cfg *Config, db *Database, hash, savePath string) bool {
	if cfg == nil || strings.TrimSpace(savePath) == "" {
		return false
	}
	if ramdisk := cfg.RamdiskDir(); ramdisk != nil && PathOnRamdisk(savePath, *ramdisk) {
		return true
	}
	if cfg.DownloadTempDir != nil && SamePath(savePath, *cfg.DownloadTempDir) {
		return true
	}
	if tevIsComicTorrent(db, hash) {
		if temp := tevComicTempDir(cfg); temp != nil && SamePath(savePath, *temp) {
			return true
		}
	}
	return false
}

// tevCompletedSourceKeptInPlace reports whether a completed torrent has no
// separate library copy outside its download folder (a comic, a free-search
// download, a foreign torrent, or a release with no configured library) and
// has already left any temporary or RAM-disk staging folder. Removing it at
// seed end must drop only the session entry and keep its files intact.
func tevCompletedSourceKeptInPlace(cfg *Config, db *Database, torrent models.TorrentView) bool {
	return tevCompletedSourceKeptInPlaceWithState(cfg, db, torrent, tevLoadSeedState(db, torrent.Hash))
}

// tevCompletedSourceKeptInPlaceWithState is tevCompletedSourceKeptInPlace
// with the per-torrent state already read: the status and metadata queries
// that used to run here (up to three per call) reuse the threaded values.
func tevCompletedSourceKeptInPlaceWithState(cfg *Config, db *Database, torrent models.TorrentView, state *tevSeedState) bool {
	if cfg == nil || db == nil {
		return false
	}
	if tevTorrentInTempOrRamdisk(cfg, db, torrent.Hash, torrent.SavePath) {
		return false
	}
	payloadComplete := torrent.Progress >= 99.99 && torrent.TotalSize > 0 && torrent.TotalDone >= torrent.TotalSize
	if tevIsComicTorrent(db, torrent.Hash) {
		if payloadComplete {
			return true
		}
		return state != nil && state.completed()
	}
	if tevStaysInTransfer(db, torrent.Hash) {
		if payloadComplete {
			return true
		}
		return state != nil && state.completed()
	}
	meta, err := state.metadata(db, torrent.Hash)
	if err != nil {
		return false
	}
	if meta != nil && strings.TrimSpace(meta.Release.Kind) != "" {
		if _, hasDest := ConfiguredDestinationFor(&meta.Release, cfg); hasDest {
			return false
		}
		return state != nil && state.completed()
	}
	return state != nil && state.completed()
}

// tevRemoveInPlaceSeededTorrent removes a seeded torrent whose files stay in
// their current folder (never deleting or trashing the payload).
func tevRemoveInPlaceSeededTorrent(cfg *Config, torrents TorrentSession, db *Database, torrent models.TorrentView, reason string) bool {
	removed, err := torrents.Remove(torrent.Hash, false)
	if err != nil {
		logging.Warn("failed to remove seeded torrent from the session",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		return false
	}
	if !removed {
		return false
	}
	if db != nil {
		_, _ = db.MarkTorrentCompletedUnarchived(torrent.Hash, torrent.Name)
		captureTorrentTransferFinal(cfg, db, &torrent, reason, "policy")
		_ = db.MarkTorrentRemovedAt(torrent.Hash)
	}
	logging.Info(fmt.Sprintf("🗑️ Seeding finished for «%s»: removed from the download list (files kept in %s)", torrent.Name, torrent.SavePath),
		"hash", torrent.Hash)
	return true
}

// tev_completedSourceDisposable implements `completed_source_disposable`.
func tevCompletedSourceDisposable(db *Database, hash, savePath string) bool {
	state := tevLoadSeedState(db, hash)
	return tevCompletedDisposableWithState(db, hash, savePath, state, tevProgressUnknown)
}

// tevCompletedDisposableWithState is the state-threaded form of
// tevCompletedSourceDisposable: it reuses the status/processed pair the
// caller already read and, on a signature hit, skips the canonicalisation
// and Stat of the processed path entirely.
func tevCompletedDisposableWithState(db *Database, hash, savePath string, state *tevSeedState, progress float64) bool {
	status := ""
	processed := ""
	if state != nil {
		status = state.statusValue()
		processed = state.processedPath()
	}
	sig := tevSeedSignature{status: status, processed: processed, savePath: savePath, processedFP: tevProcessedFingerprint(processed), progress: progress}
	if entry, ok := tevSeedVerdictLookup(hash, sig); ok && entry.disposableSet {
		return entry.disposable
	}
	verdict := tevComputeCompletedDisposable(savePath, state)
	tevSeedVerdictStore(hash, sig, func(entry *tevSeedVerdict) {
		entry.disposable = verdict
		entry.disposableSet = true
	})
	return verdict
}

func tevComputeCompletedDisposable(savePath string, state *tevSeedState) bool {
	if state == nil {
		return false
	}
	processedPath := state.processedPath()
	if strings.TrimSpace(processedPath) == "" {
		return false
	}
	outside := false
	if processedRoot, err := canonicalizePath(processedPath); err == nil {
		if saveRoot, err := canonicalizePath(savePath); err == nil {
			outside = !pathStartsWith(processedRoot, saveRoot)
		}
	}
	_, statErr := os.Stat(processedPath)
	return statErr == nil && outside && state.completed()
}

// ---------------------------------------------------------------------------
// remove_seeded_completed
// ---------------------------------------------------------------------------

// RemoveSeededCompleted implements `remove_seeded_completed`.
func RemoveSeededCompleted(cfg *Config, torrents TorrentSession, db *Database, postSeedMoves map[string]struct{}) {
	if !cfg.Transfer.AutoRemoveCompleted {
		// The user wants completed torrents to stay listed (shown as
		// completed) and to clear them manually with "Pulisci completati".
		// Nothing below would be removed: skip the per-torrent queries and
		// the disk checks at every tick.
		return
	}
	ClearCompletedHTTPDownloads()
	list := torrents.List()
	policy := newSeedPolicyFor(cfg, db, seedPolicyHashes(list))
	for _, torrent := range list {
		tevRemoveIfSeeded(cfg, torrents, db, policy, postSeedMoves, torrent)
	}
}

// tevRemoveIfSeeded removes one completed torrent whose seed is over and whose
// library copy is in place: a folder goes to the trash, a single file with the
// session entry.
func tevRemoveIfSeeded(cfg *Config, torrents TorrentSession, db *Database, policy *seedPolicy, postSeedMoves map[string]struct{}, torrent models.TorrentView) {
	if _, ok := postSeedMoves[torrent.Hash]; ok {
		return
	}
	// Explicit infinite seeding: the torrent must remain seeding. The
	// answer comes from the seed policy, the same one that decides the
	// pause: reading the raw values here let a torrent the policy had
	// stopped be handled as "seeds forever".
	if policy.limitsFor(seedViewForPolicy(torrent)).none() {
		return
	}
	// The seed limits come from the session view alone: a torrent that has
	// reached none of them and is not paused is skipped by the check below
	// whatever the database says, so it costs no query at every tick.
	limits := policy.limitsFor(&torrent)
	ratioReached, timeLimitReached := limits.ratioReached(&torrent), limits.timeReached(&torrent)
	// A seed stopped for inactivity ended its seed like one that reached
	// its time limit.
	idleReached := limits.IdleSeconds != nil && seedIdle.reached(torrent.Hash)
	timeReached := timeLimitReached || idleReached
	reached := ratioReached || timeReached
	if cfg != nil && cfg.Transfer.SeedLimitsAll {
		// The same contract as the pause policy: with every limit on, the
		// torrent leaves the session only when all configured limits are
		// satisfied, not at the first one that fired.
		reached = limits.allReached(&torrent, idleReached)
	}
	if !reached && torrent.State != "paused" {
		return
	}
	// Real completeness, not just a momentary libtorrent state: a torrent
	// that was relocated mid-download can briefly report "finished" while
	// its file is still incomplete. Also recognize torrents already completed
	// and archived in the database whose download files were moved to NAS.
	// One read of status+processed feeds every verdict below (the helpers
	// used to re-read both, plus the metadata, up to three times per pass).
	seedState := tevLoadSeedState(db, torrent.Hash)
	processed := seedState.processed
	isArchived := processed != nil && strings.TrimSpace(*processed) != ""
	isCompletedDB := seedState.completed()
	completed := (torrent.Progress >= 99.99 && torrent.TotalSize > 0 && torrent.TotalDone >= torrent.TotalSize) || isArchived || isCompletedDB
	if !completed {
		return
	}
	if !ratioReached && !timeReached && !isArchived {
		return
	}
	archivedPack := tevArchivedPackDisposableWithState(db, torrent.Hash, torrent.SavePath, seedState, torrent.Progress)
	archivedCopy := tevCompletedDisposableWithState(db, torrent.Hash, torrent.SavePath, seedState, torrent.Progress)
	source := CompletionPath(&models.TorrentEvent{
		Kind:     "torrent_finished",
		Hash:     torrent.Hash,
		Name:     torrent.Name,
		SavePath: torrent.SavePath,
	})
	sourceIsFolder := false
	if info, statErr := os.Stat(source); statErr == nil {
		sourceIsFolder = info.IsDir()
	}
	archiveFolder := archivedPack || (archivedCopy && sourceIsFolder)
	if !archivedCopy {
		if tevCompletedSourceKeptInPlaceWithState(cfg, db, torrent, seedState) {
			tevRemoveInPlaceSeededTorrent(cfg, torrents, db, torrent, "seed limit reached")
		}
		return
	}
	trashConfigured := cfg.TrashPath != nil && strings.TrimSpace(*cfg.TrashPath) != "" && cfg.CleanupAction != "delete"
	if archiveFolder && trashConfigured {
		tevTrashSeededFolder(cfg, torrents, db, torrent, source, processed, seedRemovalReason(ratioReached, timeLimitReached, idleReached))
		return
	}
	deleteFiles := archivedCopy
	if !archiveFolder && !settingsBool(cfg, settingMoveEpisodes, false) {
		// Copy mode keeps the download source; move mode already moved it
		// into the library at the end of the seed.
		deleteFiles = false
	}
	if archiveFolder && cfg.CleanupAction != "delete" {
		// The library copy is in place but no usable trash destination is
		// configured: never delete the only other copy. Remove the torrent
		// from the session and keep the files.
		deleteFiles = false
		logging.Warn("seeded archived folder has no trash destination; keeping the source files",
			"hash", torrent.Hash, "name", torrent.Name, "source", source)
	}
	removed, err := torrents.Remove(torrent.Hash, deleteFiles)
	if err != nil {
		logging.Warn("seeded torrent removal failed",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		return
	}
	if !removed {
		return
	}
	_ = db.MarkTorrentRemovedAt(torrent.Hash)
	if archivedPack {
		archivePath := "path unavailable"
		archiveName := "name unavailable"
		archiveFiles := "unavailable"
		if processed, processedErr := db.TorrentProcessed(torrent.Hash); processedErr == nil && processed != nil && strings.TrimSpace(*processed) != "" {
			archivePath = *processed
			archiveName = filepath.Base(filepath.Clean(archivePath))
			if files, filesErr := VideoFiles(archivePath); filesErr == nil {
				archiveFiles = tevArchivedFileNames(files)
			}
		}
		logging.Info(fmt.Sprintf("🗑️ Seeding finished for «%s»: download copy removed, the library copy stays in %s", torrent.Name, archivePath), "hash", torrent.Hash)
		logging.Debug("season pack seeded", "folder", archiveName, "files", archiveFiles)
	} else {
		logging.Info(fmt.Sprintf("🗑️ Seeding finished for «%s»: removed from the download list", torrent.Name), "hash", torrent.Hash)
	}
}

// tevTrashSeededFolder takes a seeded torrent whose folder is archived out of
// the session and moves its download copy to the trash.
func tevTrashSeededFolder(cfg *Config, torrents TorrentSession, db *Database, torrent models.TorrentView, source string, processed *string, reason string) {
	removed, err := torrents.Remove(torrent.Hash, false)
	if err != nil {
		logging.Warn("seeded archived folder removal failed",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		return
	}
	if removed {
		_ = db.MarkTorrentRemovedAt(torrent.Hash)
	}
	libraryNote := "the library copy is kept"
	if processed != nil && strings.TrimSpace(*processed) != "" {
		libraryNote = "the library copy stays in " + *processed
	}
	// The source can already be gone (moved to the trash by an earlier pass,
	// or cleaned up by hand): nothing to move, and not an error.
	if _, statErr := os.Lstat(source); errors.Is(statErr, os.ErrNotExist) {
		logging.Debug("the download copy is already gone; nothing to move to the trash",
			"hash", torrent.Hash, "name", torrent.Name, "source", source)
		return
	}
	if target, moveErr := MoveToTrash(source, *cfg.TrashPath); moveErr != nil {
		if errors.Is(moveErr, os.ErrNotExist) {
			logging.Debug("the download copy is already gone; nothing to move to the trash",
				"hash", torrent.Hash, "name", torrent.Name, "source", source)
			return
		}
		logging.Error(fmt.Sprintf("❌ Could not move the download copy of «%s» to the trash after seeding (%s); %s", torrent.Name, source, libraryNote), "hash", torrent.Hash, "error", moveErr)
	} else {
		logging.Info(fmt.Sprintf("🗑️ «%s» has finished seeding (%s): the download copy moved to %s, %s", torrent.Name, reason, target, libraryNote), "hash", torrent.Hash)
	}
}

// ---------------------------------------------------------------------------
// post-seeding relocation / RAM-disk helpers
// ---------------------------------------------------------------------------

// tev_clearEmptyDestination implements `clear_empty_destination`.
func tevClearEmptyDestination(destination, name string) {
	if strings.TrimSpace(name) == "" {
		return
	}
	target := filepath.Join(destination, name)
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		return
	}
	if err := os.Remove(target); err != nil {
		logging.Warn("cannot remove empty destination directory", "target", target, "error", err.Error())
	} else {
		logging.Info("removed empty destination directory before storage move", "target", target)
	}
}

// tev_postSeedRelocate implements `post_seed_relocate`.
// seedReason, when not empty, is why seeding just ended: the relocation line
// then also announces it (one line instead of two) and clears it.
func tevPostSeedRelocate(cfg *Config, torrents TorrentSession, db *Database, torrent *models.TorrentView, postSeedMoves map[string]struct{}, storageMoveRetries map[string]StorageMoveRetry, seedReason *string) bool {
	if retry, ok := storageMoveRetries[strings.ToLower(torrent.Hash)]; ok && retry.postSeed {
		return true
	}
	current := torrent.SavePath
	if !tevTorrentInTempOrRamdisk(cfg, db, torrent.Hash, current) {
		return false
	}
	// A torrent that seeded from RAM/tmp must be moved directly to its
	// configured archive destination when one exists. DownloadDir is only the
	// work/download directory and is the fallback for releases without an
	// archive destination. Moving to DownloadDir first makes the completion
	// handler scan the whole work tree (including unrelated backups) and leaves
	// the completed file outside its library.
	// A release whose library copy is already in place (a season pack or copy
	// mode import) only has to leave RAM/tmp: moving its torrent tree into the
	// archive would add a second copy as a subfolder of the series.
	destination := cfg.DownloadDir
	if db != nil && !tevCompletedSourceDisposable(db, torrent.Hash, current) {
		if meta, err := db.TorrentMeta(torrent.Hash); err == nil && meta != nil {
			if configured, ok := ConfiguredDestinationFor(&meta.Release, cfg); ok && strings.TrimSpace(configured) != "" {
				destination = configured
			}
		} else if tevIsComicTorrent(db, torrent.Hash) {
			if comicDir := comicDownloadDir(cfg); comicDir != nil && strings.TrimSpace(*comicDir) != "" {
				destination = *comicDir
			}
		}
	}
	if SamePath(current, destination) {
		return false
	}
	if err := ValidateDestinationFrom(current, destination); err != nil {
		// Schedule a backoff retry instead of probing again on the next tick:
		// a hung destination would otherwise spawn a blocked probe goroutine
		// every 750 ms. The retry entry makes the top of this function wait,
		// and RetryStorageMoves re-validates only when the backoff expires.
		// This warning is logged once, when the retry is first scheduled.
		logging.Warn("post-seeding relocation refused; it will be retried",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		tevScheduleStorageMoveRetry(storageMoveRetries, torrent.Hash, destination, true, time.Now())
		if entry, ok := storageMoveRetries[strings.ToLower(torrent.Hash)]; ok {
			entry.seedEnded = tevTakeSeedEnded(seedReason)
			storageMoveRetries[strings.ToLower(torrent.Hash)] = entry
		}
		return true
	}
	tevClearEmptyDestination(destination, torrent.Name)
	if associated, err := tevAssociateExistingPostSeedStorage(torrents, db, torrent, destination); associated || err != nil {
		if err != nil {
			logging.Warn("existing post-seed archive could not be associated",
				"hash", torrent.Hash, "name", torrent.Name, "destination", destination, "error", err.Error())
			return false
		}
		logging.Info(fmt.Sprintf("📁 %s: its library copy is already in %s", seedFinishedLead(torrent.Name, seedReason), destination), "hash", torrent.Hash)
		postSeedMoves[torrent.Hash] = struct{}{}
		storageMoveRetries[strings.ToLower(torrent.Hash)] = StorageMoveRetry{
			destination: destination,
			postSeed:    true,
			attempts:    0,
			nextAttempt: time.Now().Add(600 * time.Second),
			inFlight:    true,
		}
		return true
	}
	moved, err := torrents.MoveStorage(torrent.Hash, destination)
	if err != nil {
		logging.Warn("post-seeding relocation failed",
			"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		tevScheduleStorageMoveRetry(storageMoveRetries, torrent.Hash, destination, true, time.Now())
		return false
	}
	if !moved {
		logging.Debug("post-seeding relocation was not applied", "hash", torrent.Hash, "name", torrent.Name)
		return false
	}
	// The arrival in the library is the line the user reads (import or
	// relocation done): the start of the move stays in DEBUG.
	logging.Debug("post-seeding relocation started", "hash", torrent.Hash, "name", torrent.Name,
		"from", current, "to", destination, "size", logging.HumanBytesI64(torrent.TotalSize))
	postSeedMoves[torrent.Hash] = struct{}{}
	storageMoveRetries[strings.ToLower(torrent.Hash)] = StorageMoveRetry{
		destination: destination,
		postSeed:    true,
		attempts:    0,
		nextAttempt: time.Now().Add(600 * time.Second),
		inFlight:    true,
		seedEnded:   tevTakeSeedEnded(seedReason),
	}
	return true
}

// tev_associateExistingPostSeedStorage recovers a post-seed move interrupted
// after the destination was populated but before the storage_moved event was
// persisted. The normal move must not be retried in that case: libtorrent
// correctly refuses to overwrite the already existing archive copy.
func tevAssociateExistingPostSeedStorage(torrents TorrentSession, db *Database, torrent *models.TorrentView, destination string) (bool, error) {
	associator, ok := torrents.(interface {
		AssociateStorage(hash, destination string) (bool, error)
	})
	if !ok || torrent == nil || torrent.TotalSize <= 0 {
		return false, nil
	}
	target := CompletionPath(&models.TorrentEvent{
		Hash:     torrent.Hash,
		Name:     torrent.Name,
		SavePath: destination,
	})
	if _, err := os.Stat(target); err != nil {
		return false, nil
	}
	size, err := SizeOfPath(target)
	if err != nil || size < torrent.TotalSize {
		return false, nil
	}
	associated, err := associator.AssociateStorage(torrent.Hash, destination)
	if err != nil {
		return false, err
	}
	if !associated {
		return false, nil
	}
	// reset_save_path deliberately does not emit libtorrent's
	// storage_moved alert. Persist the already archived payload immediately so
	// the completion history and "Pulisci completati" can see it, rather than
	// leaving the torrent forever in the unarchived state.
	if err := db.MarkTorrentCompleted(torrent.Hash, target, size); err != nil {
		return false, err
	}
	return true, nil
}

// tev_storageMoveAlreadySatisfied reports whether a reported storage-move
// failure is moot because the payload already sits in `destination`. It is true
// when libtorrent already updated the save path, or when the complete payload
// is present there (the archive import won the race). In the second case it
// also re-associates the storage, because a move that libtorrent reports as
// failed must not be retried onto the existing copy.
func tevStorageMoveAlreadySatisfied(torrents TorrentSession, db *Database, hash, destination string) bool {
	for _, item := range torrents.List() {
		if !strings.EqualFold(item.Hash, hash) {
			continue
		}
		torrent := item
		if SamePath(torrent.SavePath, destination) {
			return true
		}
		associated, err := tevAssociateExistingPostSeedStorage(torrents, db, &torrent, destination)
		return err == nil && associated
	}
	return false
}

// bg_torrentNeedsArchiveImport reports whether a completed single has already
// been moved into its archive destination but the import phase (rename,
// MediaInfo probe and completion notification) never ran. That happens when the
// end-of-seed storage move reached the archive after its `storage_moved` alert
// was lost (restart) or before the event was consumed. Such a torrent must be
// finalized through the normal storage_moved path instead of being marked
// complete with the raw archive path: the latter used to skip the rename and the
// completion notification (Marshals regression).
func bgTorrentNeedsArchiveImport(cfg *Config, db *Database, torrent *models.TorrentView) bool {
	if cfg == nil || db == nil || torrent == nil {
		return false
	}
	if !torrent.HasMetadata || torrent.TotalSize <= 0 {
		return false
	}
	status, err := db.TorrentStatus(torrent.Hash)
	if err != nil || status == nil || *status != "completed" {
		return false
	}
	processed, err := db.TorrentProcessed(torrent.Hash)
	if err != nil || (processed != nil && strings.TrimSpace(*processed) != "") {
		return false
	}
	meta, err := db.TorrentMeta(torrent.Hash)
	if err != nil || meta == nil {
		return false
	}
	destination, ok := ConfiguredDestinationFor(&meta.Release, cfg)
	if !ok || strings.TrimSpace(destination) == "" || !SamePath(torrent.SavePath, destination) {
		return false
	}
	target := CompletionPath(&models.TorrentEvent{
		Kind:     "storage_moved",
		Hash:     torrent.Hash,
		Name:     torrent.Name,
		SavePath: torrent.SavePath,
	})
	info, statErr := os.Stat(target)
	if statErr != nil {
		return false
	}
	if info.IsDir() {
		if !tevDirectoryHasRegularFile(target) {
			return false
		}
	} else if info.Size() <= 0 {
		return false
	}
	return true
}

// tev_moveAlreadyRunning recognises the engine refusing a move because the
// same torrent is already being moved: the relocation is under way, not failed.
func tevMoveAlreadyRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already being moved")
}

// tev_ramdiskRelocation implements `ramdisk_relocation`. It returns the reason and
// destination when a torrent currently on the RAM disk should move to disk.
func tevRamdiskRelocation(cfg *Config, torrents TorrentSession, hash, savePath string) (string, string, bool) {
	if !cfg.RamdiskEnabled() {
		return "", "", false
	}
	ramdisk := cfg.RamdiskDir()
	if ramdisk == nil {
		return "", "", false
	}
	if !PathOnRamdisk(savePath, *ramdisk) {
		return "", "", false
	}
	var torrent models.TorrentView
	found := false
	for _, candidate := range torrents.List() {
		if strings.EqualFold(candidate.Hash, hash) {
			torrent = candidate
			found = true
			break
		}
	}
	if !found {
		return "", "", false
	}
	free := ramdiskEffectiveFreeBytes(*ramdisk)
	if free == nil {
		return "", "", false
	}
	uncommitted := torrents.RamdiskUncommittedBytes(*ramdisk, hash)
	totalSize := torrent.TotalSize
	if totalSize < 0 {
		totalSize = 0
	}
	// Space is required for what is still to be written, not for the whole
	// torrent: a nearly complete download must not be relocated mid-transfer.
	// Bytes already allocated (preallocation) are counted as written: the free
	// space has already dropped by them.
	remaining := RamdiskPendingBytes(torrent)
	if err := RamdiskFitsRemaining(cfg.RamdiskThresholdBytes(), cfg.RamdiskMarginBytes(), *free, uncommitted, uint64(totalSize), remaining); err == nil {
		return "", "", false
	} else {
		reason := err.Error()
		destination := cfg.DownloadDir
		if cfg.DownloadTempDir != nil {
			destination = *cfg.DownloadTempDir
		}
		if SamePath(savePath, destination) {
			return "", "", false
		}
		tevClearEmptyDestination(destination, torrent.Name)
		return reason, destination, true
	}
}

// tev_ramdiskAdmission decides whether a torrent staged off the RAM disk because
// its size was unknown should now be moved onto it: the metadata handler calls
// it once the real size is known. It is the inverse of tev_ramdiskRelocation
// and, like it, depends only on the configuration and the engine-agnostic
// TorrentSession — never on the download daemon.
func tevRamdiskAdmission(cfg *Config, torrents TorrentSession, event *models.TorrentEvent) (string, bool) {
	if !engineSupportsRamdisk(torrents) || !cfg.RamdiskEnabled() {
		return "", false
	}
	ramdisk := cfg.RamdiskDir()
	if ramdisk == nil {
		return "", false
	}
	var torrent models.TorrentView
	found := false
	for _, candidate := range torrents.List() {
		if strings.EqualFold(candidate.Hash, event.Hash) {
			torrent = candidate
			found = true
			break
		}
	}
	if !found || torrent.TotalSize <= 0 {
		return "", false
	}
	if PathOnRamdisk(torrent.SavePath, *ramdisk) {
		// Already there: tev_ramdiskRelocation owns the other direction.
		return "", false
	}
	// This is the metadata decision point, before the payload is written. If a
	// few pieces slipped in, moving is still cheap; a transfer that has really
	// started is left where it is.
	if torrent.TotalDone > 0 && torrent.Progress >= ramdiskAdmitMaxProgress {
		return "", false
	}
	free := ramdiskEffectiveFreeBytes(*ramdisk)
	if free == nil {
		return "", false
	}
	uncommitted := torrents.RamdiskUncommittedBytes(*ramdisk, event.Hash)
	// The whole payload ends up on the RAM disk, so require room for all of it
	// (not just the bytes still missing): the already-written part is copied.
	if err := RamdiskFits(cfg.RamdiskThresholdBytes(), cfg.RamdiskMarginBytes(), *free, uncommitted, uint64(torrent.TotalSize)); err != nil {
		return "", false
	}
	return *ramdisk, true
}

// tev_admitToRamdisk moves a torrent onto the RAM disk once its metadata shows
// that it fits.
func tevAdmitToRamdisk(cfg *Config, torrents TorrentSession, event *models.TorrentEvent) {
	destination, ok := tevRamdiskAdmission(cfg, torrents, event)
	if !ok {
		return
	}
	moved, err := torrents.MoveStorage(event.Hash, destination)
	if err != nil && tevMoveAlreadyRunning(err) {
		logging.Debug("RAM disk admission: move already in progress", "name", event.Name)
	} else if err != nil {
		logging.Warn("RAM disk admission failed",
			"hash", event.Hash, "name", event.Name, "error", err.Error())
	} else if moved {
		logging.Info(fmt.Sprintf("💾 «%s» moved onto the RAM disk", event.Name), "hash", event.Hash)
	} else {
		logging.Debug("RAM disk admission was not applied", "hash", event.Hash, "name", event.Name)
	}
}

// tev_enforceRamdiskCapacity implements `enforce_ramdisk_capacity`.
func tevEnforceRamdiskCapacity(cfg *Config, torrents TorrentSession, event *models.TorrentEvent) {
	reason, destination, ok := tevRamdiskRelocation(cfg, torrents, event.Hash, event.SavePath)
	if !ok {
		return
	}
	moved, err := torrents.MoveStorage(event.Hash, destination)
	if err != nil && tevMoveAlreadyRunning(err) {
		logging.Debug("RAM disk relocation: move already in progress", "name", event.Name)
	} else if err != nil {
		logging.Warn("RAM disk relocation failed",
			"hash", event.Hash, "name", event.Name, "error", err.Error())
	} else if moved {
		logging.Info(fmt.Sprintf("💾 «%s» moved from the RAM disk to %s: %s", event.Name, destination, reason), "hash", event.Hash)
	} else {
		logging.Warn("RAM disk relocation was not applied",
			"hash", event.Hash, "name", event.Name, "reason", reason)
	}
}

// tevPromoteEpisodeRange reads the completed files of a release that the title
// read as one episode. An indexer that rewrites "S06E01-11" as "S06E01 11"
// loses the dash, so the release becomes its first episode while the torrent
// holds the whole run. When the files are a contiguous run of the declared
// season that starts at that episode, the release is that run: the download is
// filed as a pack instead of failing on a folder of episodes.
func tevPromoteEpisodeRange(release *models.Release, source string) *models.Release {
	if release == nil || release.Kind != "series" || release.IsPack ||
		release.Series == nil || release.Season == nil || release.Episode == nil {
		return nil
	}
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return nil
	}
	files, err := VideoFiles(source)
	if err != nil {
		return nil
	}
	first := *release.Episode
	episodes := make([]int64, 0, len(files))
	seen := make(map[int64]struct{}, len(files))
	for _, file := range files {
		if isSampleVideo(file) {
			continue
		}
		parsed := parseReleaseTitle(filepath.Base(file))
		if parsed.series == nil || parsed.season == nil || parsed.episode == nil ||
			parsed.seasonPack || *parsed.season != *release.Season || *parsed.episode < first {
			continue
		}
		if !SeriesNamesMatch(*release.Series, *parsed.series) {
			continue
		}
		if _, repeated := seen[*parsed.episode]; repeated {
			continue
		}
		seen[*parsed.episode] = struct{}{}
		episodes = append(episodes, *parsed.episode)
	}
	if len(episodes) < 2 {
		return nil
	}
	sort.Slice(episodes, func(i, j int) bool { return episodes[i] < episodes[j] })
	if episodes[0] != first {
		return nil
	}
	for index := 1; index < len(episodes); index++ {
		if episodes[index] != episodes[index-1]+1 {
			return nil
		}
	}
	promoted := *release
	promoted.IsPack = true
	promoted.EpisodeRange = episodes
	return &promoted
}

// tev_reconcilePackIdentityFromFiles implements `reconcile_pack_identity_from_files`.
func tevReconcilePackIdentityFromFiles(release *models.Release, source string) *models.Release {
	if release.Kind != "series" || !release.IsPack {
		return nil
	}
	// A pack spanning several seasons is judged by its title: its files belong
	// to every season of the range and cannot correct the range itself.
	if release.MultiSeason() {
		return nil
	}
	files, err := VideoFiles(source)
	if err != nil {
		return nil
	}
	seasons := map[int64][]int64{}
	for _, file := range files {
		if isSampleVideo(file) {
			continue
		}
		name := filepath.Base(file)
		parsed := ParseRelease(name, release.Magnet, release.Source)
		if parsed == nil || parsed.Kind != "series" {
			continue
		}
		releaseSeries := ""
		if release.Series != nil {
			releaseSeries = *release.Series
		}
		parsedSeries := ""
		if parsed.Series != nil {
			parsedSeries = *parsed.Series
		}
		if !SeriesNamesMatch(releaseSeries, parsedSeries) {
			continue
		}
		if parsed.Season == nil || parsed.Episode == nil {
			continue
		}
		if *parsed.Episode > 0 {
			seasons[*parsed.Season] = append(seasons[*parsed.Season], *parsed.Episode)
		}
	}
	if len(seasons) == 0 {
		return nil
	}
	season := int64(0)
	episodes := []int64{}
	for candidateSeason, candidateEpisodes := range seasons {
		if len(candidateEpisodes) > len(episodes) {
			season = candidateSeason
			episodes = candidateEpisodes
		}
	}
	if release.Season != nil && *release.Season == season {
		return nil
	}
	if len(episodes) == 0 {
		return nil
	}
	sort.Slice(episodes, func(i, j int) bool { return episodes[i] < episodes[j] })
	deduped := episodes[:0]
	for index, episode := range episodes {
		if index == 0 || episode != episodes[index-1] {
			deduped = append(deduped, episode)
		}
	}
	episodes = deduped
	corrected := *release
	corrected.Season = &season
	if len(episodes) > 0 {
		first := episodes[0]
		corrected.Episode = &first
	}
	corrected.EpisodeRange = episodes
	corrected.IsPack = true
	return &corrected
}

// ramdiskOrphanStaleAfter is how long an unreferenced RAM-disk entry must be
// idle before the sweep may delete it.
const ramdiskOrphanStaleAfter = time.Hour

// ramdiskOrphanIsStale reports whether an unreferenced RAM-disk entry is old
// enough to be considered an orphan.
func ramdiskOrphanIsStale(modTime, now time.Time) bool {
	return now.Sub(modTime) >= ramdiskOrphanStaleAfter
}

// tev_cleanupOrphanedRamdisk implements `cleanup_orphaned_ramdisk`, hardened: it must
// never delete data that belongs to a torrent whose metadata (and therefore
// file name) is not loaded yet, and it only removes entries that have been idle
// for a while. Without these guards a restart could wipe valid in-progress
// downloads from the tmpfs and force a full re-download.
func tevCleanupOrphanedRamdisk(ramdisk string, torrents TorrentSession) {
	resolved, err := canonicalizePath(ramdisk)
	if err != nil {
		logging.Debug("RAM disk orphan sweep skipped", "path", ramdisk, "error", err.Error())
		return
	}
	list := torrents.List()
	// A torrent without metadata has an unknown file name: its in-progress data
	// would look orphaned. Skip the whole sweep until every torrent is known.
	for _, torrent := range list {
		if !torrent.HasMetadata {
			logging.Debug("RAM disk orphan sweep skipped: a torrent is still fetching metadata")
			return
		}
	}
	protected := []string{}
	for _, torrent := range list {
		savePath := torrent.SavePath
		if !PathOnRamdisk(savePath, resolved) {
			continue
		}
		canonical := savePath
		if value, err := canonicalizePath(savePath); err == nil {
			canonical = value
		}
		if canonical != resolved {
			protected = append(protected, canonical)
		}
		if strings.TrimSpace(torrent.Name) != "" {
			protected = append(protected, filepath.Join(canonical, torrent.Name))
		}
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		path := filepath.Join(resolved, entry.Name())
		isProtected := false
		for _, root := range protected {
			if pathStartsWith(path, root) {
				isProtected = true
				break
			}
		}
		if isProtected {
			continue
		}
		// Only remove entries that have been idle for a long time. A freshly
		// written partial file (or one just placed by libtorrent) must never be
		// deleted as an "orphan".
		if info, err := entry.Info(); err != nil || !ramdiskOrphanIsStale(info.ModTime(), now) {
			continue
		}
		var result error
		if entry.IsDir() {
			result = os.RemoveAll(path)
		} else {
			result = os.Remove(path)
		}
		if result != nil {
			logging.Warn(fmt.Sprintf("⚠️ Could not remove %s from the RAM disk, which no download uses any more", path), "error", result)
		} else {
			logging.Info(fmt.Sprintf("🧹 Removed %s from the RAM disk: no download uses it any more", path))
		}
	}
}

// ReconcileRamdisk implements `reconcile_ramdisk`.
func ReconcileRamdisk(cfg *Config, torrents TorrentSession, attempts map[string]time.Time) {
	ramdisk := cfg.RamdiskDir()
	if ramdisk == nil {
		clear(attempts)
		return
	}
	tevCleanupOrphanedRamdisk(*ramdisk, torrents)
	if !cfg.RamdiskEnabled() {
		clear(attempts)
		return
	}
	now := time.Now()
	moved := 0
	for _, torrent := range torrents.List() {
		if moved >= 3 {
			break
		}
		hash := strings.ToLower(torrent.Hash)
		if torrent.TotalSize <= 0 || torrent.State == "seeding" || torrent.State == "finished" || !PathOnRamdisk(torrent.SavePath, *ramdisk) {
			continue
		}
		if at, ok := attempts[hash]; ok && now.Sub(at) < 600*time.Second {
			continue
		}
		reason, destination, ok := tevRamdiskRelocation(cfg, torrents, hash, torrent.SavePath)
		if !ok {
			delete(attempts, hash)
			continue
		}
		attempts[hash] = now
		moved++
		value, err := torrents.MoveStorage(hash, destination)
		if err != nil && tevMoveAlreadyRunning(err) {
			logging.Debug("RAM disk reconciliation: move already in progress", "name", torrent.Name)
		} else if err != nil {
			logging.Warn("RAM disk reconciliation failed",
				"hash", hash, "name", torrent.Name, "error", err.Error())
		} else if value {
			logging.Info(fmt.Sprintf("💾 «%s» moved from the RAM disk to %s: %s", torrent.Name, destination, reason), "hash", torrent.Hash)
		} else {
			logging.Warn("RAM disk reconciliation: relocation not applied",
				"hash", hash, "name", torrent.Name, "reason", reason)
		}
	}
}

// ---------------------------------------------------------------------------
// enforce_seed_policy
// ---------------------------------------------------------------------------

// EnforceSeedPolicy implements `enforce_seed_policy`.
func EnforceSeedPolicy(cfg *Config, torrents TorrentSession, db *Database, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, seedCopyWarnings map[string]time.Time) {
	now := time.Now()
	defer seedIdle.sweep()
	list := torrents.List()
	policy := newSeedPolicyFor(cfg, db, seedPolicyHashes(list))
	tevResumeInfiniteSeeds(torrents, policy, list)
	defer tevSweepSeedCopyWarnings(seedCopyWarnings, list)
	for _, torrent := range list {
		tevApplySeedLimit(cfg, torrents, db, policy, now, postSeedMoves, retries, seedCopyWarnings, torrent)
	}
}

// seedPolicyHashes collects the session hashes a seed-policy pass works on,
// for the targeted TorrentOriginsFor lookup.
func seedPolicyHashes(list []models.TorrentView) []string {
	hashes := make([]string, 0, len(list))
	for _, torrent := range list {
		hashes = append(hashes, torrent.Hash)
	}
	return hashes
}

// tevResumeInfiniteSeeds resumes the torrents an infinite-seed override wants
// seeding that a previous seed limit left paused after completion.
func tevResumeInfiniteSeeds(torrents TorrentSession, policy *seedPolicy, list []models.TorrentView) {
	for _, torrent := range list {
		if !tevNeedsInfiniteSeedResume(policy, &torrent) {
			continue
		}
		value, err := torrents.Resume(torrent.Hash)
		if err != nil {
			logging.Debug("resume for infinite seeding failed",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		} else if value {
			logging.Info(fmt.Sprintf("🔁 «%s» is sharing again (set to seed without limits)", torrent.Name), "hash", torrent.Hash)
		}
	}
}

// tevApplySeedLimit stops one completed torrent that reached a seed limit,
// then moves it into the library or, with automatic removal, takes it out of
// the session once its library copy is verified.
func tevApplySeedLimit(cfg *Config, torrents TorrentSession, db *Database, policy *seedPolicy, now time.Time, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, seedCopyWarnings map[string]time.Time, torrent models.TorrentView) {
	// Never apply the seed policy to an incomplete torrent: relocating and
	// pausing a still-downloading file corrupts its state.
	if torrent.Progress < 99.99 || torrent.TotalSize <= 0 {
		return
	}
	eligible := torrent.State == "seeding" || torrent.State == "finished" ||
		(torrent.State == "paused" && torrent.Progress >= 99.99 && !torrent.AutoManaged)
	if !eligible {
		return
	}
	limits := policy.limitsFor(&torrent)
	if limits.none() {
		return
	}
	ratioReached := limits.ratioReached(&torrent)
	timeReached := limits.timeReached(&torrent)
	idleReached := policy.idleReached(&torrent, limits, now)
	if cfg != nil && cfg.Transfer.SeedLimitsAll {
		// «All of them»: the seed ends only when every configured limit has
		// been reached, not at the first one.
		if !limits.allReached(&torrent, idleReached) {
			return
		}
	} else if !ratioReached && !timeReached && !idleReached {
		return
	}
	stopped, seedReason := tevStopAtSeedLimit(torrents, policy, limits, &torrent, ratioReached, timeReached, idleReached)
	if !stopped {
		return
	}
	if tevPostSeedRelocate(cfg, torrents, db, &torrent, postSeedMoves, retries, &seedReason) {
		if seedReason != "" {
			logging.Info(fmt.Sprintf("⏸️ %s", seedFinishedLead(torrent.Name, &seedReason)), "hash", torrent.Hash)
		}
		return
	}
	if tevArchiveAfterSeed(cfg, torrents, db, postSeedMoves, retries, &torrent, &seedReason) {
		return
	}
	if seedReason != "" {
		logging.Info(fmt.Sprintf("⏸️ %s", seedFinishedLead(torrent.Name, &seedReason)), "hash", torrent.Hash)
	}
	if cfg.Transfer.AutoRemoveCompleted {
		// One state read feeds the disposable verdict and the kept-in-place
		// check (each used to re-read status/processed/metadata here).
		seedState := tevLoadSeedState(db, torrent.Hash)
		if !tevCompletedDisposableWithState(db, torrent.Hash, torrent.SavePath, seedState, torrent.Progress) {
			if tevCompletedSourceKeptInPlaceWithState(cfg, db, torrent, seedState) {
				tevRemoveInPlaceSeededTorrent(cfg, torrents, db, torrent, "seed limit reached")
				return
			}
			if tevSeedCopyWarningDue(seedCopyWarnings, torrent.Hash) {
				logging.Warn(fmt.Sprintf("⏸️ «%s» reached its seeding limit, but its library copy is not verified: the torrent and its files are kept", torrent.Name),
					"hash", torrent.Hash)
			}
			return
		}
		removed, err := torrents.Remove(torrent.Hash, true)
		if err != nil {
			logging.Warn("failed to remove torrent at seed limit",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		} else if removed {
			captureTorrentTransferFinal(cfg, db, &torrent, "seed limit reached", "policy")
			_ = db.MarkTorrentRemovedAt(torrent.Hash)
		}
	}
}

// tevStopAtSeedLimit pauses a torrent that reached its seed limit, unless it
// is already stopped. seedReason says why, for the line announced with what
// follows (empty when the torrent was already stopped).
func tevStopAtSeedLimit(torrents TorrentSession, policy *seedPolicy, limits seedLimits, torrent *models.TorrentView, ratioReached, timeReached, idleReached bool) (stopped bool, seedReason string) {
	stopped = torrent.State == "paused" && !torrent.AutoManaged
	if stopped {
		return true, ""
	}
	value, err := torrents.Pause(torrent.Hash)
	if err != nil {
		if torrentNotFoundError(err) {
			// The torrent vanished between the listing and the pause
			// (already removed elsewhere): nothing to stop, not a warning.
			logging.Debug("seed-limit pause skipped: torrent already removed from the session",
				"hash", torrent.Hash, "name", torrent.Name)
		} else {
			logging.Warn("failed to stop torrent at seed limit",
				"hash", torrent.Hash, "name", torrent.Name, "error", err.Error())
		}
		return false, ""
	}
	if !value {
		logging.Warn("torrent seed limit could not be applied in current mode",
			"hash", torrent.Hash, "name", torrent.Name)
		return false, ""
	}
	reason := seedEndReason(ratioReached, timeReached, idleReached)
	if !timeReached && idleReached {
		policy.markIdleStop(torrent.Hash)
	}
	if limits.Rule != "" {
		reason += " (rule «" + limits.Rule + "»)"
	}
	return true, reason
}

// tevArchiveAfterSeed moves a completed torrent that kept its source for
// seeding into its library destination, where storage_moved renames it.
// Removal happens after the move, so the file is never deleted before it is
// archived. postSeedMoves protects the source while the engine copies it, and
// the guard on the disposable source skips torrents whose library copy is
// already in place (copy mode, folder and pack import). It reports whether
// the move started.
func tevArchiveAfterSeed(cfg *Config, torrents TorrentSession, db *Database, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, torrent *models.TorrentView, seedReason *string) bool {
	if _, archiving := postSeedMoves[torrent.Hash]; archiving {
		return false
	}
	// Added by hand from a free search: it stays in the download folder.
	if tevStaysInTransfer(db, torrent.Hash) {
		return false
	}
	if _, retrying := retries[strings.ToLower(torrent.Hash)]; retrying {
		return false
	}
	if tevCompletedSourceDisposable(db, torrent.Hash, torrent.SavePath) {
		return false
	}
	meta, metaErr := db.TorrentMeta(torrent.Hash)
	if metaErr != nil || meta == nil {
		return false
	}
	release := meta.Release
	dest, ok := ConfiguredDestinationFor(&release, cfg)
	if !ok || SamePath(torrent.SavePath, dest) {
		return false
	}
	moved, moveErr := torrents.MoveStorage(torrent.Hash, dest)
	if moveErr != nil || !moved {
		// Back off instead of retrying the move on every tick: schedule the
		// shared storage-move retry (which also makes the checks above wait)
		// and log the failure once, when the retry is first scheduled.
		// Returning true means "handled, waiting for the retry", so the
		// seed-limit caller does not fall through to removal.
		tevScheduleStorageMoveRetry(retries, torrent.Hash, dest, true, time.Now())
		if entry, ok := retries[strings.ToLower(torrent.Hash)]; ok {
			entry.seedEnded = tevTakeSeedEnded(seedReason)
			retries[strings.ToLower(torrent.Hash)] = entry
		}
		if moveErr != nil {
			logging.Warn("post-seed archive move failed; it will be retried",
				"hash", torrent.Hash, "name", torrent.Name, "error", moveErr.Error())
		} else {
			logging.Debug("post-seed archive move was not applied; it will be retried",
				"hash", torrent.Hash, "name", torrent.Name)
		}
		return true
	}
	postSeedMoves[torrent.Hash] = struct{}{}
	retries[strings.ToLower(torrent.Hash)] = StorageMoveRetry{
		destination: dest,
		postSeed:    true,
		attempts:    0,
		nextAttempt: time.Now().Add(600 * time.Second),
		inFlight:    true,
		seedEnded:   tevTakeSeedEnded(seedReason),
	}
	logging.Debug("post-seed archive move started", "hash", torrent.Hash, "name", torrent.Name,
		"from", torrent.SavePath, "to", dest, "size", logging.HumanBytesI64(torrent.TotalSize))
	return true
}

// ---------------------------------------------------------------------------
// discard_completed_source
// ---------------------------------------------------------------------------

// tev_writeRejectionMarker implements `write_rejection_marker`.
func tevWriteRejectionMarker(source, reason string) {
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return
	}
	content := fmt.Sprintf(
		"Rifiutato per minore qualità.\nMotivo: %s\nData: %s\n",
		reason,
		time.Now().Format("2006-01-02 15:04"),
	)
	if err := os.WriteFile(filepath.Join(source, "RIFIUTATO.txt"), []byte(content), 0o644); err != nil {
		logging.Warn("could not write rejection marker", "error", err.Error(), "source", source)
	}
}

// tev_discardCompletedSource implements `discard_completed_source`.
func tevDiscardCompletedSource(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, reason string) {
	source := CompletionPath(event)
	removed, err := torrents.Remove(event.Hash, false)
	if err != nil {
		logging.Warn("rejected torrent removal failed",
			"hash", event.Hash, "name", event.Name, "error", err.Error())
		// Never move/delete files while libtorrent may still be writing them.
		return
	}
	if removed {
		logging.Debug("rejected completed torrent removed from the session",
			"hash", event.Hash, "name", event.Name)
	} else {
		logging.Debug("rejected torrent was already removed",
			"hash", event.Hash, "name", event.Name)
	}
	_ = db.MarkTorrentRemovedAt(event.Hash)
	if _, statErr := os.Stat(source); statErr != nil {
		return
	}
	tevWriteRejectionMarker(source, reason)
	if cfg.TrashPath != nil && cfg.CleanupAction != "delete" {
		target, err := MoveToTrash(source, *cfg.TrashPath)
		if err != nil {
			logging.Error(fmt.Sprintf("❌ Could not move the rejected download «%s» to the trash (%s)", event.Name, source), "hash", event.Hash, "error", err)
		} else {
			logging.Debug(fmt.Sprintf("rejected completed download moved to trash — «%s» · %s → %s", event.Name, source, target), "hash", event.Hash)
		}
		return
	}
	info, statErr := os.Stat(source)
	var result error
	if statErr == nil && info.IsDir() {
		result = os.RemoveAll(source)
	} else {
		result = os.Remove(source)
	}
	if result != nil {
		logging.Error("could not remove rejected completed download",
			"hash", event.Hash, "name", event.Name, "source", source, "error", result.Error())
	} else {
		logging.Debug(fmt.Sprintf("rejected completed download removed — «%s» · %s", event.Name, source), "hash", event.Hash)
	}
}

// ---------------------------------------------------------------------------
// complete_torrent
// ---------------------------------------------------------------------------

// tev_completeTorrent implements `complete_torrent`.
// normalizeReleaseSeries rewrites a series release's name to the configured
// series it matches. Without it a release parsed as e.g. "CIA 2026" is recorded
// under a phantom series, while the monitored "CIA" still looks empty and keeps
// re-downloading the episode.
func normalizeReleaseSeries(cfg *Config, release *models.Release) {
	if release == nil || release.Kind != "series" || release.Series == nil {
		return
	}
	if series := cfg.FindSeriesMatch(*release.Series, release.Season); series != nil {
		canonical := series.Name
		release.Series = &canonical
	}
}

// tev_resolveEpisodeCompletedFile resolves a single episode stored below a
// torrent directory. It is intentionally strict when there are several video
// files: the wrong file must never be moved into the series archive.
func tevResolveEpisodeCompletedFile(path string, release *models.Release) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat completed episode path %s: %w", path, err)
	}
	if !info.IsDir() {
		return path, nil
	}
	files, err := VideoFiles(path)
	if err != nil {
		return "", fmt.Errorf("scan completed episode folder %s: %w", path, err)
	}
	// Samples are auxiliary clips, not the episode: a release that bundles
	// Sample/episode-sample.mkv would otherwise look like two copies of the
	// same episode and stop the import.
	mainFiles := make([]string, 0, len(files))
	for _, file := range files {
		if !isSampleVideo(file) {
			mainFiles = append(mainFiles, file)
		}
	}
	files = mainFiles
	if len(files) == 1 {
		return files[0], nil
	}
	if len(files) == 0 {
		return "", fmt.Errorf("the download folder holds only sample videos: Gextto cannot find the episode")
	}
	if release.Season != nil && release.Episode != nil {
		matches := make([]string, 0, len(files))
		for _, file := range files {
			if filenameMatchesEpisode(filepath.Base(file), *release.Season, *release.Episode) {
				matches = append(matches, file)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		episode := fmt.Sprintf("S%02dE%02d", *release.Season, *release.Episode)
		if len(matches) > 1 {
			return "", fmt.Errorf("the download folder holds %d video files and %d of them are %s: Gextto cannot tell which copy to file",
				len(files), len(matches), episode)
		}
		return "", fmt.Errorf("the download folder holds %d video files and none of them is %s", len(files), episode)
	}
	return "", fmt.Errorf("the download folder holds %d video files and Gextto cannot tell which one is the episode", len(files))
}

// tev_completeEpisodeFolderWithArchive imports the episode video into the
// configured series archive, for both a single episode file and a folder that
// contains it. With moveSource false the source stays in the download folder
// while the torrent seeds (copy/hardlink); with moveSource true it is moved and
// the source disappears, which is what eD2k does when move mode is selected.
func tevCompleteEpisodeFolderWithArchive(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release, destination string, tmdb *TmdbClient, moveSource bool) (bool, error) {
	source := CompletionPath(event)
	video, err := tevResolveEpisodeCompletedFile(source, release)
	if err != nil {
		return false, err
	}
	sidecarSource := video
	if err := ValidateDestinationFrom(video, destination); err != nil {
		return false, err
	}
	target := filepath.Join(destination, filepath.Base(video))
	sourcePreserved := false
	linked := false
	seriesName := ""
	if release.Series != nil {
		seriesName = *release.Series
	}
	if reason := mediaInfoUpgradeRejection(cfg, db, event.Hash, video, release); reason != "" {
		return false, tevRejectUnconfirmedUpgrade(cfg, db, torrents, event, release, reason)
	}
	// An import stopped by a restart (or a shutdown) leaves the video in the
	// library under its own name. The next attempt must resume from it: without
	// this the download was compared with its own copy, judged "not better" and
	// its source moved to the trash, leaving an untracked file in the library.
	resuming := interruptedImportCopy(video, target)
	if resuming {
		video = target
		sourcePreserved = true
	}
	resolved := false
	if !resuming {
		value, resolveErr := ResolveExistingTarget(video, target, cfg.ReleaseScore(release), cfg, "series", seriesName, &release.Quality)
		if resolveErr != nil {
			return false, resolveErr
		}
		resolved = value
	}
	if resolved {
		restored, err := db.RestoreUpgrade(event.Hash)
		if err != nil {
			return false, err
		}
		if !restored {
			if err := db.RollbackRelease(release); err != nil {
				return false, err
			}
		}
		if err := db.MarkTorrentError(event.Hash, "release inferior to existing file"); err != nil {
			return false, err
		}
		tevDiscardCompletedSource(cfg, db, torrents, event, "release inferior to existing file")
		logging.Warn(fmt.Sprintf("🗑️ %s discarded: the file is not better than the copy already in the library.",
			shortTorrentName(event.Name)), "hash", event.Hash)
		return false, nil
	} else if !resuming {
		if moveSource {
			if err := moveIntoLibrary(video, target); err != nil {
				return false, err
			}
		} else {
			endCopy := beginLibraryCopy(event.Hash, target)
			value, err := linkOrCopyFile(cfg, video, target)
			endCopy()
			if err != nil {
				return false, err
			}
			linked = value
			sourcePreserved = true
		}
	}
	if sourcePreserved {
		ApplyCopySidecarsTo(sidecarSource, target, cfg)
	} else {
		ApplySidecarsTo(sidecarSource, target, cfg)
	}
	processedEvent := *event
	processedEvent.SavePath = destination
	processedEvent.Name = filepath.Base(target)
	processed, err := tevCompleteTorrentOptions(cfg, db, torrents, &processedEvent, release, tmdb, tevImportSource{
		preserveSource: sourcePreserved,
		note:           tevSourceNote(resuming, moveSource, linked),
	})
	if err != nil {
		return false, err
	}
	return processed, nil
}

// tev_sourceNote closes the import line with what happened to the downloaded
// source. The import itself is already reported by logLibraryImport: saying it
// again in a second line made one eD2k import look like two events.
func tevSourceNote(resuming, moveSource, linked bool) string {
	switch {
	case resuming:
		return "resumed an import that had been interrupted"
	case moveSource:
		return "the source leaves aMule's incoming folder"
	case linked:
		return "hardlink, no extra space; the download stays to keep sharing it"
	default:
		return "the download stays to keep sharing it"
	}
}

// tev_rejectUnconfirmedUpgrade discards a completed upgrade that MediaInfo
// does not confirm, before it reaches the library: the archived copy and its
// database row are restored, and the release is blocklisted so the next cycle
// does not download it again on the strength of its name.
func tevRejectUnconfirmedUpgrade(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release, reason string) error {
	if _, err := db.RestoreUpgrade(event.Hash); err != nil {
		return err
	}
	if err := db.Blocklist(release, reason); err != nil {
		logging.Warn("could not blocklist the unconfirmed upgrade", "hash", event.Hash, "error", err)
	}
	if err := db.MarkTorrentError(event.Hash, reason); err != nil {
		return err
	}
	tevDiscardCompletedSource(cfg, db, torrents, event, reason)
	logging.Warn(fmt.Sprintf("🔍 %s discarded: %s. The copy in the library stays.",
		shortTorrentName(event.Name), reason), "hash", event.Hash)
	return nil
}

// tev_importsByCopy reports whether the active session cannot relocate storage
// itself, so a completed file must be imported by link or copy while the
// download stays where the backend saved it. aMule's eD2k session is the only
// one today: it has no storage move.
func tevImportsByCopy(torrents TorrentSession) bool {
	importer, ok := torrents.(interface{ ImportCompletedByCopy() bool })
	return ok && importer.ImportCompletedByCopy()
}

// tev_movesCompletedImmediately reports a backend that cannot defer the move
// to the end of a seed. aMule is the case today: its eD2k sharing is outside
// Gextto's seed policy, so move mode moves at completion.
func tevMovesCompletedImmediately(torrents TorrentSession) bool {
	mover, ok := torrents.(interface{ MoveCompletedImmediately() bool })
	return ok && mover.MoveCompletedImmediately()
}

// moveIntoLibrary moves a completed file into the library, creating the
// destination folders and falling back to copy + remove across filesystems.
func moveIntoLibrary(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return moveAcrossDevices(source, target)
}

// interruptedImportCopy reports whether the destination already holds this
// download: the same file name in the library folder, with the same size. It
// recognises the import stopped by a restart while a big file was being copied
// (the copy is atomic, so a file carrying the final name is complete): the next
// attempt must resume from it instead of comparing the download with its own
// copy, which is never "better", and throwing the source away.
func interruptedImportCopy(video, target string) bool {
	if SamePath(video, target) || filepath.Base(video) != filepath.Base(target) {
		return false
	}
	sourceInfo, err := os.Stat(video)
	if err != nil || sourceInfo.IsDir() || sourceInfo.Size() <= 0 {
		return false
	}
	targetInfo, err := os.Stat(target)
	if err != nil || targetInfo.IsDir() {
		return false
	}
	return targetInfo.Size() == sourceInfo.Size()
}

// tev_completeMovieWithArchive imports a completed movie by link/copy or move:
// the same quality gate as an episode runs before the file reaches the library.
// With moveSource false the source stays in the backend's folder so it keeps
// being shared; with moveSource true it is moved out (eD2k move mode).
func tevCompleteMovieWithArchive(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release, destination string, tmdb *TmdbClient, moveSource bool) (bool, error) {
	source := CompletionPath(event)
	video, err := resolveMovieCompletedFile(source)
	if err != nil {
		return false, err
	}
	sidecarSource := video
	if err := ValidateDestinationFrom(video, destination); err != nil {
		return false, err
	}
	target := filepath.Join(destination, filepath.Base(video))
	if reason := mediaInfoUpgradeRejection(cfg, db, event.Hash, video, release); reason != "" {
		return false, tevRejectUnconfirmedUpgrade(cfg, db, torrents, event, release, reason)
	}
	// Same resume rule as the episode import: a copy left in the library by an
	// interrupted import is this download, not another version of it.
	resuming := interruptedImportCopy(video, target)
	if resuming {
		video = target
	}
	resolved := false
	if !resuming {
		value, resolveErr := ResolveExistingTarget(video, target, cfg.ReleaseScore(release), cfg, "movie", release.Title, &release.Quality)
		if resolveErr != nil {
			return false, resolveErr
		}
		resolved = value
	}
	if resolved {
		restored, err := db.RestoreUpgrade(event.Hash)
		if err != nil {
			return false, err
		}
		if !restored {
			if err := db.RollbackRelease(release); err != nil {
				return false, err
			}
		}
		if err := db.MarkTorrentError(event.Hash, "release inferior to existing file"); err != nil {
			return false, err
		}
		tevDiscardCompletedSource(cfg, db, torrents, event, "release inferior to existing file")
		logging.Warn(fmt.Sprintf("🗑️ %s discarded: the file is not better than the copy already in the library.",
			shortTorrentName(event.Name)), "hash", event.Hash)
		return false, nil
	}
	linked := false
	if resuming {
		// The library already holds this download: nothing to copy or move.
	} else if moveSource {
		if err := moveIntoLibrary(video, target); err != nil {
			return false, err
		}
	} else {
		endCopy := beginLibraryCopy(event.Hash, target)
		value, err := linkOrCopyFile(cfg, video, target)
		endCopy()
		if err != nil {
			return false, err
		}
		linked = value
	}
	if moveSource {
		ApplySidecarsTo(sidecarSource, target, cfg)
	} else {
		ApplyCopySidecarsTo(sidecarSource, target, cfg)
	}
	processedEvent := *event
	processedEvent.SavePath = destination
	processedEvent.Name = filepath.Base(target)
	processed, err := tevCompleteTorrentOptions(cfg, db, torrents, &processedEvent, release, tmdb, tevImportSource{
		preserveSource: !moveSource,
		note:           tevSourceNote(resuming, moveSource, linked),
	})
	if err != nil {
		return false, err
	}
	return processed, nil
}

func tevCompleteTorrent(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release, tmdb *TmdbClient) (bool, error) {
	return tevCompleteTorrentOptions(cfg, db, torrents, event, release, tmdb, tevImportSource{})
}

// tevSeedingCompletionAlreadyRecorded suppresses duplicate finished alerts for
// a single episode deliberately retained in its download directory while it
// seeds. It does not apply to storage_moved, which is the later event that
// imports the file into the archive at the end of seeding.
func tevSeedingCompletionAlreadyRecorded(db *Database, hash string) bool {
	status, err := db.TorrentStatus(hash)
	if err != nil || status == nil || *status != "completed" {
		return false
	}
	processed, err := db.TorrentProcessed(hash)
	return err == nil && (processed == nil || strings.TrimSpace(*processed) == "")
}

// tev_notifySeeding announces a completed download that is now seeding from the
// download folder and will be moved into the library at the end of the seed.
// The same `torrent_completed` event is used, flagged with `seeding` so the
// message differs from the final "archived" notification.
func tevNotifySeeding(db *Database, notifier *Notifier, event *models.TorrentEvent, release *models.Release, path string, sizeBytes int64) {
	if notifier == nil || event == nil {
		return
	}
	var durationSeconds *int64
	var averageSpeedBps *int64
	if times, err := db.TorrentTimes(event.Hash); err == nil && times != nil {
		if created, ok := utils.ParseTimestamp(times.CreatedAt); ok {
			completed := time.Now().UTC()
			if times.CompletedAt != nil {
				if parsed, ok := utils.ParseTimestamp(*times.CompletedAt); ok {
					completed = parsed
				}
			}
			seconds := int64(completed.Sub(created).Seconds())
			if seconds < 1 {
				seconds = 1
			}
			speed := int64(float64(sizeBytes) / float64(seconds))
			durationSeconds = &seconds
			averageSpeedBps = &speed
		}
	}
	var kindValue, seriesValue, seasonValue, episodeValue any
	title := event.Name
	if release != nil {
		kindValue = release.Kind
		title = release.Title
		if release.Series != nil {
			seriesValue = *release.Series
		}
		if release.Season != nil {
			seasonValue = *release.Season
		}
		if release.Episode != nil {
			episodeValue = *release.Episode
		}
	}
	if err := notifier.NotifyEvent("torrent_completed", map[string]any{
		"hash":              event.Hash,
		"name":              event.Name,
		"title":             title,
		"kind":              kindValue,
		"series":            seriesValue,
		"season":            seasonValue,
		"episode":           episodeValue,
		"path":              path,
		"size_bytes":        sizeBytes,
		"duration_seconds":  durationSeconds,
		"average_speed_bps": averageSpeedBps,
		"seeding":           true,
	}); err != nil {
		logging.Warn("seeding notification failed", "hash", event.Hash, "event", "torrent_completed", "title", title, "error", err)
	} else {
		logging.Debug("seeding notification sent", "hash", event.Hash, "title", title)
	}
}

// tev_markReleaseCompleted records a completed release. A season pack is
// recorded file by file: MarkReleaseCompleted would give every episode of the
// season the pack folder as its archive path.
func tevMarkReleaseCompleted(cfg *Config, db *Database, release *models.Release, path string, size int64) error {
	if release.Kind != "series" || !release.IsPack {
		return db.MarkReleaseCompleted(release, path, size)
	}
	matching, err := MatchingPackFiles(path, release)
	if err != nil {
		return err
	}
	entries := make([]PackEpisode, 0, len(matching))
	for _, file := range matching {
		fileSize, err := SizeOfPath(file.Path)
		if err != nil {
			return err
		}
		entries = append(entries, PackEpisode{
			Season:    file.Season,
			Episode:   file.Episode,
			Path:      file.Path,
			SizeBytes: fileSize,
			Score:     cfg.ReleaseScore(release),
		})
	}
	return db.MarkPackCompleted(release, entries, path, size)
}

// tev_importSource says how the completed source is being handled, so the single
// import line can state it. Without it the caller has to log a second line about
// the same file, which reads like a duplicate of the import itself.
type tevImportSource struct {
	// preserveSource keeps the download in place (copy or hardlink) while it
	// seeds; false means it was moved into the library.
	preserveSource bool
	// note closes the import line with the fate of the source, in the user's
	// words; empty leaves the line as it is.
	note string
	// seedEnded, when it points at a reason, is why seeding just ended: the
	// import line opens with it and clears it.
	seedEnded *string
}

// logLibraryImport records the archive/import phase of a completed release. When
// the release superseded existing files it emits a single "updated" line that
// also names the replaced file(s), instead of the import line plus one
// "replaced" line per removed file. note is appended when the caller has
// something to add about the source (hardlink, eD2k incoming folder, resume).
// The name of the release is not repeated here: the path already names the file
// and the folder, so a third copy of the title only makes the line harder to read.
//
// seedEnded, when not empty, is why seeding ended just before this import: the
// line opens with it, so the end of seeding and the arrival in the library are
// one line.
func logLibraryImport(cfg *Config, hash string, size int64, path, suffix, note, seedEnded string, replaced []string) {
	extra := ""
	if note != "" {
		extra = " · " + note
	}
	added, updated := "File added to the library", "File updated"
	if seedEnded != "" {
		added = "Seeding finished (" + seedEnded + "), file added to the library"
		updated = "Seeding finished (" + seedEnded + "), file updated"
	}
	if len(replaced) == 0 {
		logging.Info(fmt.Sprintf("📁 %s (%s): %s%s%s",
			added, logging.HumanBytesI64(size), path, suffix, extra), "hash", hash)
		return
	}
	action := "moved to the trash"
	if cfg.CleanupAction == "delete" {
		action = "deleted"
	}
	names := make([]string, len(replaced))
	for i, file := range replaced {
		names[i] = "«" + filepath.Base(file) + "»"
	}
	logging.Info(fmt.Sprintf("♻️ %s (%s): %s · %s %s %s%s",
		updated, logging.HumanBytesI64(size), path,
		plural(len(replaced), "previous version", "previous versions"),
		strings.Join(names, ", "), action, extra), "hash", hash)
}

// tev_skippedVideoError explains a completion whose payload has no importable
// video because the backend deliberately skipped it (qBittorrent's excluded
// file names or a priority-0 file). It returns nil for backends that cannot
// answer and for a normal completion.
func tevSkippedVideoError(torrents TorrentSession, hash string) error {
	reporter, ok := torrents.(TorrentSkippedFiles)
	if !ok {
		return nil
	}
	names, supported, err := reporter.SkippedVideoFiles(hash)
	if err != nil {
		logging.Debug("could not inspect skipped torrent files", "hash", hash, "error", err.Error())
		return nil
	}
	if !supported || len(names) == 0 {
		return nil
	}
	shown := names
	if len(shown) > 5 {
		shown = shown[:5]
	}
	message := strings.Join(shown, ", ")
	if len(names) > len(shown) {
		message += fmt.Sprintf(" (+%d)", len(names)-len(shown))
	}
	return fmt.Errorf("no video file was downloaded; qBittorrent skipped: %s", message)
}

func tevCompleteTorrentOptions(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release, tmdb *TmdbClient, source tevImportSource) (bool, error) {
	// Record the episode under the configured series, not the raw parsed name.
	normalizeReleaseSeries(cfg, release)
	guard := AcquireArchiveImport(release.Series)
	defer guard.Release()

	path, recoveredExisting, err := tevResolveCompletedPath(cfg, torrents, event, release)
	if err != nil {
		return false, err
	}
	// Refuse to archive a broken download: a zero-filled (preallocated but
	// never written) or unrecognised video file must not replace a good copy.
	validPath, validationErr := validCompletedVideoBeside(path)
	if validationErr != nil {
		quarantined := quarantineCorruptFile(path, cfg)
		// The caller writes the single ERROR for this acquisition, with the
		// same reason and the acquisition id: logging it here too made one
		// failure look like two.
		logging.Debug("completed file failed integrity validation; not archiving",
			"name", event.Name, "path", path, "error", validationErr.Error(), "quarantined", quarantined)
		return false, fmt.Errorf("integrity validation failed: %w", validationErr)
	}
	if validPath != path {
		logging.Info(fmt.Sprintf("🧹 «%s» named a file that failed integrity validation; Gextto archives the valid copy %s beside it instead",
			event.Name, filepath.Base(validPath)), "hash", event.Hash)
		path = validPath
	}
	logging.Debug("completed file passed integrity check", "name", event.Name, "path", path)
	if !release.IsPack && !recoveredExisting {
		if reason := mediaInfoUpgradeRejection(cfg, db, event.Hash, path, release); reason != "" {
			return false, tevRejectUnconfirmedUpgrade(cfg, db, torrents, event, release, reason)
		}
	}
	// The file's own metadata says whether it is the film: a payload whose
	// duration is not the film's is another film, whatever its name promised.
	if release.Kind == "movie" && !recoveredExisting {
		if reason := movieRuntimeMismatch(context.Background(), cfg, release, path, tmdb); reason != "" {
			return false, tevRejectWrongMovie(cfg, db, torrents, event, release, reason)
		}
	}
	size, err := SizeOfPath(path)
	if err != nil {
		return false, err
	}
	renamed, renamedSet, discarded, err := tevRenameIntoLibrary(cfg, db, event, release, path, tmdb)
	if err != nil {
		return false, err
	}
	processedPath := path
	if renamedSet {
		processedPath = renamed
	}
	// Files the new release supersedes, to log a single upgrade line.
	var replaced []string
	if !discarded {
		inferior, superseded, err := tevSupersededFiles(cfg, release, path, renamed, renamedSet)
		if err != nil {
			return false, err
		}
		discarded, replaced = inferior, superseded
	}
	// A movie that arrived inside a torrent folder is moved up into the archive
	// root as a flat file (with its subtitles and artwork) unless the operator
	// disabled `movies_flat_files`.
	if release.Kind == "movie" && !discarded {
		flat, flatErr := flattenMovieFolder(cfg, release, processedPath)
		if flatErr != nil {
			logging.Warn("movie folder flatten failed",
				"name", event.Name, "path", processedPath, "error", flatErr.Error())
		} else if !SamePath(flat, processedPath) {
			processedPath = flat
			renamedSet = true
		}
	}
	if discarded {
		return tevDiscardInferiorRelease(cfg, db, torrents, event, release)
	}
	if err := tevMarkReleaseCompleted(cfg, db, release, processedPath, size); err != nil {
		return false, err
	}
	suffix := " (kept original name)"
	if renamedSet {
		suffix = ""
	}
	// Download completion is logged when the payload first reaches 100%. This
	// later handler records the separate archive/import phase (often after a
	// seed period), so the two lifecycle messages retain their real order. When
	// the release replaced existing files, one combined "updated" line is
	// emitted instead of the import line plus one line per removed file.
	logLibraryImport(cfg, event.Hash, size, processedPath, suffix, source.note, tevTakeSeedEnded(source.seedEnded), replaced)
	// If this release answers a "Riscarica" from the file integrity check, say
	// which damaged copy it replaced.
	logMediaIntegrityReplacementAfterRelease(db, event.Hash, release, processedPath)
	// The file is in its final place: queue the optional audio cleanup. It runs
	// in its own worker and never blocks the torrent event loop.
	scheduleAudioCleanup(cfg, db, processedPath, event.Hash, release.Series)
	if !source.preserveSource && cfg.Transfer.AutoRemoveCompleted && (recoveredExisting || (renamedSet && !SamePath(processedPath, path))) {
		tevRemoveRenamedTorrent(db, torrents, event)
	}
	return true, nil
}

// tevResolveCompletedPath finds the completed file: where the engine says, or,
// when it is gone, the copy already in the library (recovered); a movie folder
// resolves to its video.
func tevResolveCompletedPath(cfg *Config, torrents TorrentSession, event *models.TorrentEvent, release *models.Release) (path string, recoveredExisting bool, err error) {
	path = CompletionPath(event)
	if _, statErr := os.Stat(path); statErr != nil {
		resolved := ""
		found := false
		if release.Kind == "series" {
			if release.Series != nil {
				if series := cfg.FindSeriesByName(*release.Series); series != nil {
					if dir := cfg.ResolveArchivePath(series); dir != nil && release.Season != nil && release.Episode != nil {
						if value, ok := FindEpisodeFile(*dir, *release.Season, *release.Episode); ok {
							resolved = value
							found = true
						} else if value, ok := BestEpisodeFile(*dir, *release.Season, *release.Episode); ok {
							resolved = value
							found = true
						}
					}
				}
			}
		} else if release.Kind == "movie" {
			files, _ := VideoFiles(event.SavePath)
			if len(files) == 1 {
				resolved = files[0]
				found = true
			}
		}
		if !found {
			if skippedErr := tevSkippedVideoError(torrents, event.Hash); skippedErr != nil {
				logging.Warn("completed torrent has no importable video because the backend skipped it",
					"hash", event.Hash, "name", event.Name, "path", path, "error", skippedErr.Error())
				return "", false, skippedErr
			}
			logging.Warn("completed torrent file not found (already moved or renamed); marking completion as failed",
				"hash", event.Hash, "name", event.Name, "path", path)
			return "", false, fmt.Errorf("completed torrent file not found: %s", path)
		}
		logging.Debug("completed file already renamed — using the archived file",
			"name", event.Name, "title", release.Title, "path", resolved)
		path = resolved
		recoveredExisting = true
	}
	if release.Kind == "movie" {
		resolved, resolveErr := resolveMovieCompletedFile(path)
		if resolveErr != nil {
			return "", false, resolveErr
		}
		if !SamePath(resolved, path) {
			logging.Debug("completed movie folder resolved to its video file",
				"hash", event.Hash,
				"folder", path,
				"video", resolved,
			)
			path = resolved
		}
	}
	return path, recoveredExisting, nil
}

// tevRenameIntoLibrary renames the file to its library name, unless the
// torrent is marked no-rename. discarded is true when the library already
// holds a copy at least as good under that name.
func tevRenameIntoLibrary(cfg *Config, db *Database, event *models.TorrentEvent, release *models.Release, path string, tmdb *TmdbClient) (renamed string, renamedSet, discarded bool, err error) {
	noRename, _ := db.TorrentNoRename(event.Hash)
	if noRename {
		logging.Info(fmt.Sprintf("rename skipped — torrent marked no-rename: «%s»", event.Name),
			"name", event.Name, "title", release.Title, "hash", event.Hash)
	} else if release.Kind == "movie" {
		value, err := RenameMovie(context.Background(), path, release, cfg, tmdb)
		if errors.Is(err, ErrInferiorDuplicate) {
			discarded = true
		} else if err != nil {
			return "", false, false, err
		} else if value != "" {
			renamed = value
			renamedSet = true
		}
	} else {
		value, err := RenameEpisode(context.Background(), path, release, cfg, tmdb)
		if errors.Is(err, ErrInferiorDuplicate) {
			discarded = true
		} else if err != nil {
			return "", false, false, err
		} else if value != "" {
			renamed = value
			renamedSet = true
		}
	}
	return renamed, renamedSet, discarded, nil
}

// tevImportedFile is the file a completion placed in the library and the
// folder it sits in.
func tevImportedFile(path, renamed string, renamedSet bool) (newFile, archive string, ok bool) {
	newFile, ok = renamed, renamedSet
	if !ok {
		if files, _ := VideoFiles(path); len(files) == 1 {
			newFile, ok = files[0], true
		}
	}
	archive = path
	if info, statErr := os.Stat(path); statErr != nil || !info.IsDir() {
		archive = filepath.Dir(path)
	}
	return newFile, archive, ok
}

// tevSupersededFiles compares the imported episode or movie with the copies
// already in the library: inferior when one of them is better, otherwise the
// worse ones are cleaned up and listed.
func tevSupersededFiles(cfg *Config, release *models.Release, path, renamed string, renamedSet bool) (inferior bool, replaced []string, err error) {
	newFile, archive, ok := tevImportedFile(path, renamed, renamedSet)
	if !ok {
		return false, nil, nil
	}
	score := cfg.ReleaseScore(release)
	switch {
	case release.Kind == "series" && !release.IsPack:
		if release.Series == nil || release.Season == nil || release.Episode == nil {
			return false, nil, nil
		}
		if inferior, err = DiscardIfInferiorWithQuality(cfg, *release.Series, *release.Season, *release.Episode, score, newFile, archive, &release.Quality); err != nil || inferior {
			return inferior, nil, err
		}
		replaced, err = cleanupOldEpisode(cfg, *release.Series, *release.Season, *release.Episode, score, newFile, archive, &release.Quality)
		return false, replaced, err
	case release.Kind == "movie":
		if inferior, err = DiscardIfInferiorMovie(cfg, release.Title, release.Year, score, newFile, archive, &release.Quality); err != nil || inferior {
			return inferior, nil, err
		}
		replaced, err = cleanupOldMovie(cfg, release.Title, release.Year, score, newFile, archive, &release.Quality)
		return false, replaced, err
	}
	return false, nil, nil
}

// tevDiscardInferiorRelease undoes a release no better than the library's
// copy: the upgrade it replaced comes back, and its source goes.
func tevDiscardInferiorRelease(cfg *Config, db *Database, torrents TorrentSession, event *models.TorrentEvent, release *models.Release) (bool, error) {
	restored, err := db.RestoreUpgrade(event.Hash)
	if err != nil {
		return false, err
	}
	if !restored {
		if err := db.RollbackRelease(release); err != nil {
			return false, err
		}
	}
	if err := db.MarkTorrentError(event.Hash, "release inferior to existing file"); err != nil {
		return false, err
	}
	tevDiscardCompletedSource(cfg, db, torrents, event, "release inferior to existing file")
	logging.Warn(fmt.Sprintf("🗑️ %s discarded: the file is not better than the copy already in the library.",
		shortTorrentName(event.Name)), "hash", event.Hash)
	return false, nil
}

// tevRemoveRenamedTorrent takes out of the session a torrent whose file now
// lives under another name in the library: it could not seed it.
func tevRemoveRenamedTorrent(db *Database, torrents TorrentSession, event *models.TorrentEvent) {
	removed, err := torrents.Remove(event.Hash, false)
	if err != nil {
		logging.Warn(renamedTorrentRemovalText(event.Name), "hash", event.Hash)
		logging.Debug("renamed torrent could not be removed from the session", "hash", event.Hash, "error", err.Error())
	} else if removed {
		_ = db.MarkTorrentRemovedAt(event.Hash)
		logging.Debug("torrent removed after rename: archived under a different path",
			"hash", event.Hash, "name", event.Name)
	} else {
		logging.Debug("renamed torrent already removed", "hash", event.Hash, "name", event.Name)
	}
}

// tev_logDownloadComplete logs the moment the torrent payload becomes complete,
// before a deferred seeding relocation can start. In move mode the final
// library path does not exist yet, so it deliberately reports the seeding path
// rather than claiming that the archive import already happened.
func tevLogDownloadComplete(db *Database, event *models.TorrentEvent, release *models.Release, path string, size int64) {
	durationSeconds := int64(0)
	averageSpeed := int64(0)
	if times, err := db.TorrentTimes(event.Hash); err == nil && times != nil {
		if created, ok := utils.ParseTimestamp(times.CreatedAt); ok {
			completed := time.Now().UTC()
			if times.CompletedAt != nil {
				if parsed, ok := utils.ParseTimestamp(*times.CompletedAt); ok {
					completed = parsed
				}
			}
			seconds := int64(completed.Sub(created).Seconds())
			if seconds < 1 {
				seconds = 1
			}
			dividend := size
			if dividend < 1 {
				dividend = 1
			}
			durationSeconds = seconds
			averageSpeed = dividend / seconds
		}
	}
	// The file is named once, at the start; the folder field is only the
	// folder, not the same name again after it.
	logging.Info(fmt.Sprintf("🎉 «%s» downloaded (%s in %s, %s on average). It stays in the download folder while it is shared, then moves to the library",
		filepath.Base(path),
		logging.HumanBytesI64(size),
		logDuration(time.Duration(durationSeconds)*time.Second),
		logging.HumanRate(averageSpeed),
	), "download folder", filepath.Dir(path), "hash", event.Hash)
}

// ---------------------------------------------------------------------------
// handle_torrent_event
// ---------------------------------------------------------------------------

// HandleTorrentEvent implements `handle_torrent_event`: one engine event of a
// download, dispatched by phase. Engine alerts are handled before the release
// lookup; a torrent Gextto did not choose is only marked completed; the rest
// follow the download from its metadata to the library.
func HandleTorrentEvent(cfg *Config, torrents TorrentSession, db *Database, moveRequests map[string]struct{}, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, event models.TorrentEvent, tmdb *TmdbClient, notifier *Notifier) (bool, error) {
	logging.Debug("torrent completion processing started",
		"hash", event.Hash, "kind", event.Kind, "name", event.Name, "save_path", event.SavePath)
	if tevEngineAlert(event, notifier) {
		return false, nil
	}
	metadata, err := db.TorrentMeta(event.Hash)
	if err != nil {
		return false, err
	}
	// A torrent added by hand — a pasted magnet, an uploaded .torrent, the
	// qBittorrent-compatible add — carries no release, and without one a
	// finished download could only stay in the download folder. Its own name
	// says what it is; the identification happens at the end, when the payload
	// is really there (a torrent added for its file list alone never gets one).
	if event.Kind == "torrent_finished" && tevNeedsManualIdentity(metadata) {
		if identified := tevRegisterManualRelease(cfg, torrents, db, event); identified != nil {
			metadata = identified
		}
	}
	if metadata == nil {
		return tevUnregisteredEvent(db, notifier, event)
	}
	if event.Kind == "torrent_finished" && tevStaysInTransfer(db, event.Hash) {
		return tevCompleteInTransfer(db, notifier, event, metadata)
	}
	switch event.Kind {
	case "metadata_received":
		return tevMetadataReceived(cfg, torrents, db, metadata, event)
	case "torrent_finished":
		return tevTorrentFinished(cfg, torrents, db, moveRequests, retries, metadata, event, tmdb, notifier)
	case "storage_move_failed":
		return tevStorageMoveFailed(cfg, torrents, db, moveRequests, postSeedMoves, retries, event)
	case "storage_moved":
		return tevStorageMoved(torrents, db, moveRequests, postSeedMoves, retries, metadata, event, cfg, tmdb, notifier)
	default:
		return false, nil
	}
}

// tevEngineAlert handles the engine's error alerts and reports whether the
// event was one.
//
// The error alerts are handled before the metadata lookup: some of
// them (tracker/file errors) can arrive before a release row exists, and
// session-level errors have no hash at all.
//
// Tracker errors are routine (dead or unreachable trackers are common and
// libtorrent retries them) so they stay at DEBUG and never change a
// torrent's state. A torrent/file error is a real problem: WARN + a
// notification, but the state is left to the normal completion handling so
// a transient error cannot silently stop an acquisition.
func tevEngineAlert(event models.TorrentEvent, notifier *Notifier) bool {
	switch event.Kind {
	case "tracker_error":
		logging.Debug("torrent tracker error",
			"hash", event.Hash, "name", event.Name, "message", event.Message)
		return true
	case "hash_failed":
		// A damaged piece is discarded and downloaded again automatically:
		// routine, and alarming if reported one by one. Only a torrent that
		// keeps receiving damaged data is worth a warning in the log; it is
		// self-healing, so it never sends a Telegram/e-mail notification.
		failures, alert := recordHashFailure(event.Hash)
		logging.Debug("piece failed its hash check; it will be downloaded again",
			"name", event.Name, "failures", failures, "message", event.Message)
		if alert {
			logging.Warn(fmt.Sprintf("⚠️ «%s» keeps receiving damaged data (%d pieces so far). Gextto downloads them again automatically, but if it never finishes, remove it and choose another version",
				event.Name, failures), "hash", event.Hash)
		}
		return true
	case "resume_save_failed":
		// The progress is saved again at the next periodic save and on a
		// clean shutdown (which reports its own failure): not worth a warning.
		logging.Debug("torrent resume data could not be saved", "name", event.Name, "message", event.Message)
		return true
	case "torrent_error", "file_error", "metadata_failed":
		if !recordTorrentErrorNotice(event.Hash, event.Kind, time.Now()) {
			logging.Debug("repeated torrent error; already reported",
				"name", event.Name, "kind", event.Kind, "message", event.Message)
			return true
		}
		logging.Warn(fmt.Sprintf("⚠️ Problem with «%s»: %s", event.Name, torrentErrorText(event.Kind, event.Message)), "hash", event.Hash)
		_ = notifier.NotifyEvent("torrent_error", map[string]any{
			"hash":    event.Hash,
			"kind":    event.Kind,
			"name":    event.Name,
			"error":   event.Message,
			"message": event.Message,
		})
		return true
	case "portmap_error", "session_error":
		if event.Kind == "portmap_error" {
			logging.Warn("⚠️ The router did not open the listening port automatically (UPnP/NAT-PMP); downloads work but may find fewer users",
				"detail", event.Message)
		} else {
			logging.Warn("⚠️ Torrent engine problem: " + event.Message)
		}
		return true
	}
	return false
}

// tevStaysInTransfer reports whether a download was added by hand from a free
// search: it stays in the download folder, outside the library.
func tevStaysInTransfer(db *Database, hash string) bool {
	reason, err := db.TorrentReason(hash)
	return err == nil && reason != nil && *reason == manualTransferReason
}

// tevCompleteInTransfer completes a download added by hand from a free
// search where it was downloaded: no rename, no library import, no episode or
// movie recorded as present. It is announced once.
func tevCompleteInTransfer(db *Database, notifier *Notifier, event models.TorrentEvent, metadata *models.TorrentMeta) (bool, error) {
	first, err := db.MarkTorrentCompletedUnarchived(event.Hash, event.Name)
	if err != nil {
		return false, err
	}
	if !first {
		return false, nil
	}
	path := CompletionPath(&event)
	size, _ := SizeOfPath(path)
	logging.Info(fmt.Sprintf("🎉 %s downloaded; added by hand, it stays in %s", logTarget(&metadata.Release), path), "hash", event.Hash)
	if err := notifier.NotifyEvent("torrent_completed", map[string]any{
		"hash":       event.Hash,
		"name":       event.Name,
		"title":      metadata.Release.Title,
		"path":       path,
		"size_bytes": size,
		"manual":     true,
	}); err != nil {
		logging.Warn("manual torrent completion notification failed", "hash", event.Hash, "title", metadata.Release.Title, "error", err)
	}
	return false, nil
}

// tevUnregisteredEvent handles an event of a torrent with no release behind
// it: added by hand or by another program.
func tevUnregisteredEvent(db *Database, notifier *Notifier, event models.TorrentEvent) (bool, error) {
	// Expected for manually added or foreign torrents: not an error. Still
	// mark the row completed so it does not stay "downloading" forever, but
	// without an archive path (the files are not moved).
	if event.Kind == "torrent_finished" {
		firstCompletion, err := db.MarkTorrentCompletedUnarchived(event.Hash, event.Name)
		if err != nil {
			logging.Debug("cannot mark foreign torrent completed",
				"hash", event.Hash, "error", err.Error())
			return false, err
		}
		if firstCompletion {
			path := CompletionPath(&event)
			sizeBytes, _ := SizeOfPath(path)
			if err := notifier.NotifyEvent("torrent_completed", map[string]any{
				"hash":       event.Hash,
				"name":       event.Name,
				"title":      event.Name,
				"path":       path,
				"size_bytes": sizeBytes,
				"manual":     true,
			}); err != nil {
				logging.Warn("manual torrent completion notification failed",
					"hash", event.Hash, "title", event.Name, "error", err)
			} else {
				logging.Debug("manual torrent completion notification sent",
					"hash", event.Hash, "title", event.Name)
			}
		}
		// A foreign torrent can emit this lifecycle alert again after a
		// session refresh/restart. Completion is not an actionable change for
		// the user; the INFO log is reserved for the later removal from the
		// sharing session.
		logging.Debug(fmt.Sprintf("torrent completed (no release metadata, kept in place) — «%s»", event.Name))
	}
	logging.Debug("torrent alert has no registered release metadata",
		"hash", event.Hash, "kind", event.Kind, "name", event.Name)
	return false, nil
}

// A release whose size is unknown at `add()` is staged off the RAM disk;
// once metadata arrives the real size decides: it is moved onto the RAM
// disk when it fits, and out of it when it no longer does.
func tevMetadataReceived(cfg *Config, torrents TorrentSession, db *Database, metadata *models.TorrentMeta, event models.TorrentEvent) (bool, error) {
	// The indexer title can disagree with the torrent's real name (for
	// example S06 in Jackett while the payload is S05). Reject this before
	// pieces are downloaded; completion-time validation is still kept as a
	// second line of defence.
	if metadata.Release.IsPack {
		corrected := ReconcilePackIdentity(&metadata.Release, event.Name)
		if corrected != nil && (!tevOptionalInt64Equal(corrected.Season, metadata.Release.Season) ||
			corrected.SeasonEnd != metadata.Release.SeasonEnd) {
			errorMessage := "torrent metadata season does not match declared season"
			logging.Warn("rejecting season pack before download: metadata identity mismatch",
				"hash", event.Hash,
				"declared_season", metadata.Release.Season,
				"torrent_season", corrected.Season,
				"name", event.Name,
			)
			if err := db.MarkTorrentError(event.Hash, errorMessage); err != nil {
				return false, err
			}
			if err := db.Blocklist(&metadata.Release, "season_pack_identity_mismatch"); err != nil {
				return false, err
			}
			if _, err := torrents.Remove(event.Hash, true); err != nil {
				logging.Warn("failed to remove mismatched season pack",
					"hash", event.Hash, "error", err.Error())
			}
			return false, nil
		}
	}
	// A film is checked the same way, on the name the torrent really carries:
	// an indexer can list one film under the name of another, and the payload
	// is refused before a piece of it is downloaded.
	if metadata.Release.Kind == "movie" {
		if reason := movieIdentityMismatch(cfg, &metadata.Release, event.Name); reason != "" {
			logging.Warn(fmt.Sprintf("🗑️ %s: «%s» discarded before the download, %s",
				logTarget(&metadata.Release), shortTorrentName(event.Name), reason), "hash", event.Hash)
			if err := db.MarkTorrentError(event.Hash, reason); err != nil {
				return false, err
			}
			if err := db.Blocklist(&metadata.Release, movieIdentityBlockReason); err != nil {
				// A `.torrent`-only release has no magnet to key the block on:
				// the refusal still stands, the release is simply not remembered.
				logging.Warn("could not blocklist the torrent that is not the film", "hash", event.Hash, "error", err)
			}
			if _, err := torrents.Remove(event.Hash, true); err != nil {
				logging.Warn("failed to remove the torrent that is not the film",
					"hash", event.Hash, "error", err.Error())
			}
			return false, nil
		}
	}
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, event.Hash) {
			logging.Debug(fmt.Sprintf("📦 Download metadata received — «%s» · %s (torrent: %s)",
				metadata.Release.Title, logging.HumanBytesI64(torrent.TotalSize), torrent.Name))
			break
		}
	}
	tevEnforceRamdiskCapacity(cfg, torrents, &event)
	tevAdmitToRamdisk(cfg, torrents, &event)
	return false, nil
}

// tevTorrentFinished handles the end of a download: an episode kept for its
// seed or imported, a season pack, a film, or the move into the library.
func tevTorrentFinished(cfg *Config, torrents TorrentSession, db *Database, moveRequests map[string]struct{}, retries map[string]StorageMoveRetry, metadata *models.TorrentMeta, event models.TorrentEvent, tmdb *TmdbClient, notifier *Notifier) (bool, error) {
	// Completion can be triggered twice (a recovered event after a
	// restart, or storage_moved): never post-process an already archived
	// release again. A "completed" row whose file is missing is re-processed
	// instead of being skipped forever.
	if tevIgnoreRepeatedCompletion(db, event.Hash) {
		return false, nil
	}
	if tevSeedingCompletionAlreadyRecorded(db, event.Hash) {
		logging.Debug("ignoring duplicate completion while single episode is seeding", "name", event.Name)
		return false, nil
	}
	release := metadata.Release
	// A download queued by hand from an eD2k result was registered without
	// its identity (only the file name): parse it now, or an episode would
	// miss its series branch and the library import.
	identifyRelease(&release)
	source := CompletionPath(&event)
	// A release packed in stored RAR volumes is extracted first, so the
	// import below finds its video; the reason a set cannot be extracted is
	// logged there, and the import then reports the missing video as usual.
	_, _ = extractReleaseArchives(source, "«"+event.Name+"»")
	corrected := ReconcilePackIdentity(&release, event.Name)
	if corrected == nil {
		corrected = tevReconcilePackIdentityFromFiles(&release, source)
	}
	if corrected != nil {
		logging.Warn("correcting season-pack identity from the actual torrent name",
			"hash", event.Hash,
			"title", release.Title,
			"torrent_name", event.Name,
			"declared_season", release.Season,
			"torrent_season", corrected.Season,
		)
		if err := db.ReconcilePackRelease(event.Hash, corrected, cfg); err != nil {
			return false, err
		}
		release = *corrected
	}
	if promoted := tevPromoteEpisodeRange(&release, source); promoted != nil {
		logging.Info(fmt.Sprintf("The download holds %s, not a single episode: Gextto files it as a pack — «%s»",
			episodeRangeLabel(*promoted.Season, promoted.EpisodeRange), event.Name), "hash", event.Hash)
		if err := db.PromoteEpisodeRange(event.Hash, promoted, cfg); err != nil {
			return false, err
		}
		release = *promoted
	}
	normalizeReleaseSeries(cfg, &release)
	archiveDestination, hasArchiveDestination := ConfiguredDestinationFor(&release, cfg)
	destination, _ := DestinationFor(&release, cfg)
	current := event.SavePath
	if release.Kind == "series" && !release.IsPack {
		if handled, processed, err := tevFinishedEpisode(cfg, torrents, db, &event, &release, source, archiveDestination, hasArchiveDestination, tmdb, notifier); handled {
			return processed, err
		}
	}
	if release.IsPack {
		return tevFinishedPack(cfg, torrents, db, &event, &release, source, destination, hasArchiveDestination, tmdb, notifier)
	}
	if SamePath(current, destination) {
		return tevCompleteTorrent(cfg, db, torrents, &event, &release, tmdb)
	}
	// A session that cannot relocate storage (aMule's eD2k queue) imports the
	// movie by link or copy, like an episode in copy mode: the quality gate
	// below still runs before anything reaches the library, and the download
	// stays in aMule's incoming folder so it keeps being shared.
	if release.Kind == "movie" && tevImportsByCopy(torrents) {
		if hasArchiveDestination {
			return tevCompleteMovieWithArchive(cfg, db, torrents, &event, &release, archiveDestination, tmdb, false)
		}
		size, sizeErr := SizeOfPath(source)
		if sizeErr != nil {
			return false, sizeErr
		}
		if err := db.MarkReleaseCompleted(&release, source, size); err != nil {
			return false, err
		}
		logging.Info(fmt.Sprintf("🎉 «%s» downloaded; no library folder is set for it, so it stays in %s", event.Name, filepath.Dir(source)), "hash", event.Hash)
		return true, nil
	}
	// aMule has no seed policy in Gextto: in move mode its completed movie
	// is moved now, either to the library or, without a library folder, it
	// is left in the incoming folder and marked complete.
	if release.Kind == "movie" && tevMovesCompletedImmediately(torrents) {
		if hasArchiveDestination {
			// An unlimited seed keeps the movie in aMule's incoming folder,
			// shared, and imports a copy, as for its episodes.
			move := settingsBool(cfg, settingMoveEpisodes, false) && !tevSeedsForeverByPolicy(cfg, db, torrents, event.Hash)
			return tevCompleteMovieWithArchive(cfg, db, torrents, &event, &release, archiveDestination, tmdb, move)
		}
		size, sizeErr := SizeOfPath(source)
		if sizeErr != nil {
			return false, sizeErr
		}
		if err := db.MarkReleaseCompleted(&release, source, size); err != nil {
			return false, err
		}
		logging.Info(fmt.Sprintf("🎉 «%s» downloaded; no library folder is set for it, so it stays in %s", event.Name, filepath.Dir(source)), "hash", event.Hash)
		return true, nil
	}
	// Movies are always relocated to the configured destination (or to the
	// default download volume when no archive is set); unlike episodes they
	// do not have a separate copy-mode deferral.
	if release.Kind == "movie" && hasArchiveDestination && settingsBool(cfg, settingMoveEpisodes, false) {
		// Move mode: keep the movie in the download folder so the torrent can
		// seed; the move and rename into the library happen at the end of the
		// seed (see EnforceSeedPolicy). The release is marked downloaded now
		// (without an archive path) so the gap filler does not fetch it again.
		size, sizeErr := SizeOfPath(source)
		if sizeErr != nil {
			return false, sizeErr
		}
		if err := db.MarkReleaseCompleted(&release, "", size); err != nil {
			return false, err
		}
		tevNotifySeeding(db, notifier, &event, &release, source, size)
		logging.Info(fmt.Sprintf("🎉 «%s» downloaded. It stays in the download folder while it is shared, then moves to the library", filepath.Base(source)),
			"download folder", filepath.Dir(source), "hash", event.Hash)
		return false, nil
	}
	// aMule cannot relocate a download: a file that reaches this point (no
	// series or film Gextto recognises) stays in its incoming folder, still
	// shared, and the download is closed instead of retrying a move that
	// can never succeed.
	if tevMovesCompletedImmediately(torrents) {
		size, sizeErr := SizeOfPath(source)
		if sizeErr != nil {
			return false, sizeErr
		}
		if err := db.MarkReleaseCompleted(&release, source, size); err != nil {
			return false, err
		}
		logging.Info(fmt.Sprintf("🎉 «%s» downloaded; Gextto does not recognise it as an episode or a film of your library, so it stays in %s", event.Name, source), "hash", event.Hash)
		return true, nil
	}
	return tevRequestLibraryMove(cfg, torrents, moveRequests, retries, &event, &release, current, destination)
}

// tevHandled marks a completion result as final for tevFinishedEpisode.
func tevHandled(processed bool, err error) (bool, bool, error) {
	return true, processed, err
}

// tevFinishedEpisode completes a single episode whose file is on disk. handled
// is false when the episode goes on like any other download (the rename in
// place, or the move into the library).
func tevFinishedEpisode(cfg *Config, torrents TorrentSession, db *Database, event *models.TorrentEvent, release *models.Release, source, archiveDestination string, hasArchiveDestination bool, tmdb *TmdbClient, notifier *Notifier) (handled bool, processed bool, err error) {
	if sourceInfo, sourceErr := os.Stat(source); sourceErr == nil {
		if !hasArchiveDestination {
			size, sizeErr := SizeOfPath(source)
			if sizeErr != nil {
				return true, false, sizeErr
			}
			if err := db.MarkReleaseCompleted(release, source, size); err != nil {
				return true, false, err
			}
			logging.Info(fmt.Sprintf("🎉 «%s» downloaded; no library folder is set for it, so it stays in %s", event.Name, filepath.Dir(source)), "hash", event.Hash)
			return true, true, nil
		}
		// For eD2k the seed policy is the configured one (seed rules and
		// global limits): with an unlimited seed the episode is copied and
		// aMule keeps sharing it, as a torrent seeding forever.
		if sourceInfo.IsDir() || !settingsBool(cfg, settingMoveEpisodes, false) || tevSeedsForeverByPolicy(cfg, db, torrents, event.Hash) {
			// Folder episodes, single files in copy mode, and any torrent
			// configured to seed forever are imported by copying the video
			// while the source stays in the download folder for seeding.
			return tevHandled(tevCompleteEpisodeFolderWithArchive(cfg, db, torrents, event, release, archiveDestination, tmdb, false))
		}
		// aMule has no seed policy in Gextto: with move mode on, the eD2k
		// source is moved at completion instead of being kept for a seed
		// that Gextto cannot end.
		if tevMovesCompletedImmediately(torrents) {
			return tevHandled(tevCompleteEpisodeFolderWithArchive(cfg, db, torrents, event, release, archiveDestination, tmdb, true))
		}
		// Move mode: keep the source in the download folder so the torrent
		// can actually seed; the move and rename into the library happen at
		// the end of the seed (see EnforceSeedPolicy). The episode is marked
		// downloaded now (without an archive path, so the library still looks
		// empty) so the gap filler does not fetch it again while it seeds.
		// When the archive destination IS the download folder there is
		// nothing to move: fall through to the in-place rename below.
		if !SamePath(filepath.Dir(source), archiveDestination) {
			size, sizeErr := SizeOfPath(source)
			if sizeErr != nil {
				return true, false, sizeErr
			}
			if err := db.MarkReleaseCompleted(release, "", size); err != nil {
				return true, false, err
			}
			tevLogDownloadComplete(db, event, release, source, size)
			tevNotifySeeding(db, notifier, event, release, source, size)
			return true, false, nil
		}
	}
	return false, false, nil
}

// tevFinishedPack imports a completed season pack: the files matching the
// declared season are copied into the library, the torrent keeps its tree to
// seed.
func tevFinishedPack(cfg *Config, torrents TorrentSession, db *Database, event *models.TorrentEvent, release *models.Release, source, destination string, hasArchiveDestination bool, tmdb *TmdbClient, notifier *Notifier) (bool, error) {
	size, err := SizeOfPath(source)
	if err != nil {
		return false, err
	}
	matching, err := MatchingPackFiles(source, release)
	if err != nil {
		return false, err
	}
	if len(matching) == 0 {
		errorMessage := "season pack filenames do not match the declared season"
		if release.MultiSeason() {
			errorMessage = "season pack filenames do not match the declared seasons"
		}
		declaredSeason := "unknown"
		if release.Season != nil {
			declaredSeason = strconv.FormatInt(*release.Season, 10)
			if release.MultiSeason() {
				declaredSeason = fmt.Sprintf("%d-%d", *release.Season, release.SeasonLast())
			}
		}
		logging.Warn("season pack rejected: files do not match the declared season",
			"hash", event.Hash,
			"name", event.Name,
			"title", release.Title,
			"declared_season", declaredSeason,
			"source", source,
		)
		if err := db.MarkTorrentError(event.Hash, errorMessage); err != nil {
			return false, err
		}
		// A completed pack whose files contradict its declared season
		// is a bad indexer identity, not a transient download failure.
		if err := db.Blocklist(release, "season_pack_identity_mismatch"); err != nil {
			return false, err
		}
		tevDiscardCompletedSource(cfg, db, torrents, event, errorMessage)
		return false, nil
	}
	if !hasArchiveDestination {
		entries := make([]PackEpisode, 0, len(matching))
		for _, file := range matching {
			fileSize, sizeErr := SizeOfPath(file.Path)
			if sizeErr != nil {
				return false, sizeErr
			}
			entries = append(entries, PackEpisode{
				Season:    file.Season,
				Episode:   file.Episode,
				Path:      file.Path,
				SizeBytes: fileSize,
				Score:     cfg.ReleaseScore(release),
			})
		}
		if err := db.MarkPackCompleted(release, entries, source, size); err != nil {
			return false, err
		}
		logging.Info(fmt.Sprintf("🎉 «%s» downloaded (%s); no library folder is set for it, so it stays in %s",
			event.Name, countLabel(len(entries), "episode", "episodes"), filepath.Dir(source)), "hash", event.Hash)
		return true, nil
	}
	// Serialize against the periodic/manual rename repair for this
	// series: it scans the archive and would otherwise rename/trash
	// files while they are still being copied.
	guard := AcquireArchiveImport(release.Series)
	defer guard.Release()
	processed, err := tevStagePackFiles(cfg, event.Hash, release, matching, source, destination, tmdb)
	if err != nil {
		return false, err
	}
	if tevAllPackFilesDiscarded(processed) {
		return tevRejectInferiorPack(cfg, torrents, db, event, release, processed)
	}
	entries, newEpisodes, upgradedList := tevPackEntries(release, processed)
	if err := db.MarkPackCompleted(release, entries, PackArchivePath(release, cfg, destination), size); err != nil {
		return false, err
	}
	tevReportPack(cfg, db, notifier, event, release, processed, entries, newEpisodes, upgradedList, destination, size)
	return true, nil
}

// tevStagePackFiles places each matching file of a pack in the library, or
// discards it when the library already holds a better copy, and post-processes
// the placed ones.
func tevStagePackFiles(cfg *Config, hash string, release *models.Release, matching []PackSourceFile, source, destination string, tmdb *TmdbClient) ([]PackFileResult, error) {
	processed := []PackFileResult{}
	// Enumerate each destination once and reuse it for every episode: each
	// episode's "is there a better existing file?" check walks the directory,
	// and a full-season pack would otherwise re-walk it N times on the
	// (possibly slow) archive mount. A pack spanning several seasons has one
	// destination per season.
	destinationFiles := map[string][]string{}
	filesIn := func(dir string) []string {
		if files, ok := destinationFiles[dir]; ok {
			return files
		}
		files, _ := VideoFiles(dir)
		destinationFiles[dir] = files
		return files
	}
	for index := range matching {
		file := matching[index]
		fileDestination := destination
		if release.MultiSeason() {
			if seasonDestination, ok := ConfiguredDestinationForSeason(release, file.Season, cfg); ok {
				fileDestination = seasonDestination
			}
		}
		endCopy := beginLibraryCopy(hash, filepath.Join(fileDestination, filepath.Base(file.Path)))
		placed, ok, err := StagePackFile(&file, source, fileDestination, filesIn(fileDestination), cfg, release.Quality)
		endCopy()
		if err != nil {
			return nil, err
		}
		if !ok {
			processed = append(processed, PackFileResult{
				Season:    file.Season,
				Episode:   file.Episode,
				Path:      file.Path,
				Discarded: true,
			})
			continue
		}
		partial, err := ProcessPackFiles(context.Background(), []PackInput{{Path: placed, Source: file}}, release, cfg, tmdb)
		if err != nil {
			return nil, err
		}
		processed = append(processed, partial...)
	}
	return processed, nil
}

// tevRejectInferiorPack rejects a pack none of whose episodes beat the
// library: the upgrade it replaced is restored, the release rolled back, and
// the torrent leaves the session with its source in the trash.
func tevRejectInferiorPack(cfg *Config, torrents TorrentSession, db *Database, event *models.TorrentEvent, release *models.Release, processed []PackFileResult) (bool, error) {
	restored, err := db.RestoreUpgrade(event.Hash)
	if err != nil {
		return false, err
	}
	if !restored {
		if err := db.RollbackRelease(release); err != nil {
			return false, err
		}
	}
	if err := db.MarkTorrentError(event.Hash, "season pack inferior to existing files"); err != nil {
		return false, err
	}
	logging.Warn(fmt.Sprintf("🗑️ Season pack rejected — «%s» · no episodes kept · discarded %d: %s",
		release.Title, len(processed), tevPackFileNames(processed)), "hash", event.Hash)
	// Esito definitivo: il pack è stato scartato per intero. Esce
	// dalla sessione e la sorgente va nel cestino.
	tevDiscardCompletedSource(cfg, db, torrents, event, "season pack inferior to existing files")
	return false, nil
}

// tevPackEntries lists the episodes a pack keeps, and splits them into the
// new ones and those that replace a lower-quality copy.
func tevPackEntries(release *models.Release, processed []PackFileResult) ([]PackEpisode, []any, []any) {
	entries := []PackEpisode{}
	// Separate the episodes the pack adds from those it upgrades: a
	// pack often arrives right after a single episode was downloaded
	// and replaces that lower-quality copy. Telling them apart is what
	// makes the notification honest ("still new" vs "replaced").
	newEpisodes := []any{}
	upgradedList := []any{}
	for _, item := range processed {
		if item.Discarded {
			continue
		}
		entries = append(entries, PackEpisode{
			Season:    item.Season,
			Episode:   item.Episode,
			Path:      item.Path,
			SizeBytes: item.SizeBytes,
			Score:     item.QualityScore,
		})
		entry := map[string]any{
			"series":  release.Series,
			"season":  item.Season,
			"episode": item.Episode,
			"path":    item.Path,
		}
		if item.Upgrade {
			upgradedList = append(upgradedList, entry)
			continue
		}
		newEpisodes = append(newEpisodes, entry)
	}
	return entries, newEpisodes, upgradedList
}

// tevReportPack logs a completed pack, kept and discarded episodes apart, and
// sends the season_pack_completed notification.
func tevReportPack(cfg *Config, db *Database, notifier *Notifier, event *models.TorrentEvent, release *models.Release, processed []PackFileResult, entries []PackEpisode, newEpisodes, upgradedList []any, destination string, size int64) {
	archivePath := PackArchivePath(release, cfg, destination)
	logging.Info(fmt.Sprintf("🎉 %s complete: %s (%s) added to the library in %s",
		logTarget(release), countLabel(len(entries), "episode", "episodes"), logging.HumanBytesI64(size), archivePath), "hash", event.Hash)
	if release.Series != nil && release.Season != nil {
		for _, item := range processed {
			if item.Discarded {
				continue
			}
			season := item.Season
			if season == 0 {
				season = *release.Season
			}
			logMediaIntegrityReplacement(db, event.Hash, "episode", *release.Series, season, item.Episode, "", 0, release.Title, item.Path)
		}
	}
	// Detail per file: which episodes were kept and which were discarded.
	// The Python original logged this per file; the Rust port only kept
	// the counts, which made a rejected episode impossible to trace.
	keptDetail := []PackFileResult{}
	discardedDetail := []PackFileResult{}
	upgradedDetail := []PackFileResult{}
	trashCount := 0
	for _, item := range processed {
		if item.Discarded {
			discardedDetail = append(discardedDetail, item)
		} else {
			keptDetail = append(keptDetail, item)
			if item.Upgrade {
				upgradedDetail = append(upgradedDetail, item)
			}
			trashCount += item.TrashCount
		}
	}
	cleanupLabel := "moved to trash"
	if cfg.CleanupAction == "delete" {
		cleanupLabel = "deleted"
	}
	logging.Debug(fmt.Sprintf("season pack detail — kept %d: %s · upgrades %d: %s · %s: %d file(s) · discarded %d: %s",
		len(keptDetail), tevPackFileNames(keptDetail),
		len(upgradedDetail), tevPackFileNames(upgradedDetail), cleanupLabel, trashCount,
		len(discardedDetail), tevPackFileNames(discardedDetail)))
	discardedCount := len(discardedDetail)
	discardedList := []any{}
	for _, item := range discardedDetail {
		discardedList = append(discardedList, map[string]any{
			"episode": item.Episode,
			"path":    item.Path,
			"name":    filepath.Base(item.Path),
		})
	}
	notificationErr := notifier.NotifyEvent("season_pack_completed", map[string]any{
		"series":          release.Series,
		"season":          release.Season,
		"season_end":      release.SeasonEnd,
		"title":           release.Title,
		"path":            archivePath,
		"size_bytes":      size,
		"new_count":       len(newEpisodes),
		"upgraded_count":  len(upgradedList),
		"discarded_count": discardedCount,
		"episodes":        newEpisodes,
		"upgraded":        upgradedList,
		"discarded":       discardedList,
	})
	if notificationErr != nil {
		logging.Warn("completion notification failed",
			"hash", event.Hash, "name", event.Name, "event", "season_pack_completed", "error", notificationErr.Error())
	} else {
		logging.Debug("completion notification sent",
			"hash", event.Hash, "name", event.Name, "event", "season_pack_completed")
	}
	// A pack is copied into the library, never moved out of its torrent
	// storage here: libtorrent must retain the exact original tree to
	// seed and verify it.
	logging.Debug(fmt.Sprintf("season pack copied to NAS, source kept for seeding · %s · %s",
		logging.HumanBytesI64(size), archivePath))
}

// tevRequestLibraryMove asks the engine to move a completed download into the
// library, once: the import runs on storage_moved, a failure is retried.
func tevRequestLibraryMove(cfg *Config, torrents TorrentSession, moveRequests map[string]struct{}, retries map[string]StorageMoveRetry, event *models.TorrentEvent, release *models.Release, current, destination string) (bool, error) {
	if _, exists := moveRequests[event.Hash]; exists {
		return false, nil
	}
	moveRequests[event.Hash] = struct{}{}
	if err := ValidateDestinationFrom(current, destination); err != nil {
		// The destination may be unavailable for a while (a NAS that is down
		// at completion time): leaving the request marker in place would make
		// completion recovery skip this torrent for the life of the process.
		// Clear it and schedule the same backoff retry as a failed engine
		// move, so the move runs again once the destination answers. The
		// error is absorbed here, exactly like the MoveStorage branch below:
		// returning it would make dispatch treat a transient destination
		// outage as a terminal completion failure and detach the torrent.
		delete(moveRequests, event.Hash)
		fallbackDestination := cfg.DownloadDir
		if alternative, ok := DestinationFor(release, cfg); ok {
			fallbackDestination = alternative
		}
		if SamePath(current, fallbackDestination) {
			// The fallback is where the files already are: a scheduled
			// retry would be deleted again by the SamePath check in
			// RetryStorageMoves, and completion recovery would walk
			// into this same branch on every cycle. That is a static
			// misconfiguration, not a move to retry, so say it quietly.
			logging.Debug(fmt.Sprintf("completed «%s» stays where it is: the fallback folder is its current folder", event.Name),
				"hash", event.Hash, "error", err)
			return false, nil
		}
		tevScheduleStorageMoveRetry(retries, event.Hash, fallbackDestination, false, time.Now())
		logging.Warn(fmt.Sprintf("⚠️ Could not move the completed «%s»: it will be retried", event.Name), "hash", event.Hash, "error", err)
		return false, nil
	}
	logging.Debug("📁 MOVING TO NAS — completed download leaves the work folder",
		"hash", event.Hash,
		"name", event.Name,
		"title", release.Title,
		"from", current,
		"to", destination,
	)
	moved, err := torrents.MoveStorage(event.Hash, destination)
	if err != nil {
		delete(moveRequests, event.Hash)
		fallbackDestination := cfg.DownloadDir
		if alternative, ok := DestinationFor(release, cfg); ok {
			fallbackDestination = alternative
		}
		tevScheduleStorageMoveRetry(retries, event.Hash, fallbackDestination, false, time.Now())
		logging.Warn(fmt.Sprintf("⚠️ Could not move the completed «%s»: it will be retried", event.Name), "hash", event.Hash, "error", err)
	} else if moved {
		retries[strings.ToLower(event.Hash)] = StorageMoveRetry{
			destination: destination,
			postSeed:    false,
			attempts:    0,
			nextAttempt: time.Now().Add(600 * time.Second),
			inFlight:    true,
		}
	} else {
		delete(moveRequests, event.Hash)
	}
	return false, nil
}

// tevStorageMoveFailed schedules a failed move again, unless the files already
// reached the destination.
func tevStorageMoveFailed(cfg *Config, torrents TorrentSession, db *Database, moveRequests map[string]struct{}, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, event models.TorrentEvent) (bool, error) {
	delete(moveRequests, event.Hash)
	existing, hasExisting := retries[strings.ToLower(event.Hash)]
	statusAtFailure, _ := db.TorrentStatus(event.Hash)
	wasPostSeedMove := false
	if hasExisting && existing.postSeed {
		wasPostSeedMove = true
	}
	if !wasPostSeedMove {
		if _, ok := postSeedMoves[event.Hash]; ok {
			delete(postSeedMoves, event.Hash)
			wasPostSeedMove = true
		}
	}
	if !wasPostSeedMove {
		wasPostSeedMove = statusAtFailure != nil && *statusAtFailure == "completed"
	}
	// Unknown move failures belong to RAM-disk/manual relocation, not to
	// completion import. Never guess the archive destination for a
	// still-downloading torrent.
	var destination *string
	if hasExisting {
		value := existing.destination
		destination = &value
	} else {
		statusNow, _ := db.TorrentStatus(event.Hash)
		if wasPostSeedMove || (statusNow != nil && *statusNow == "completed") {
			value := cfg.DownloadDir
			destination = &value
		}
	}
	// A move that fails once the payload is already in the destination is
	// not a real failure: the post-seed relocation and the archive import
	// race, so libtorrent refuses to overwrite the archived copy. Treat it
	// as done instead of warning and scheduling a retry that can only fail
	// again. The rename itself already ran on storage_moved.
	if destination != nil && tevStorageMoveAlreadySatisfied(torrents, db, event.Hash, *destination) {
		logging.Debug("storage move already satisfied; not retrying",
			"hash", event.Hash, "name", event.Name, "save_path", event.SavePath)
		delete(retries, strings.ToLower(event.Hash))
		delete(postSeedMoves, event.Hash)
		return false, nil
	}
	if destination == nil {
		// A RAM-disk or manual relocation of a still-downloading torrent:
		// there is no destination to retry towards, and none must be
		// guessed. The RAM disk is only a staging optimisation, so the
		// failure is not fatal — resume the torrent where it is (which
		// also clears the engine's move error) and let the download carry
		// on on the disk that already holds its files.
		logging.Warn(fmt.Sprintf("⚠️ Could not move «%s»: the download carries on where it is", event.Name),
			"folder", event.SavePath, "error", strings.TrimSpace(event.Message), "hash", event.Hash)
		if resumed, err := torrents.Resume(event.Hash); err != nil {
			logging.Warn(fmt.Sprintf("⚠️ «%s» is still stopped after its files could not be moved: resume it from the downloads page", event.Name),
				"hash", event.Hash, "error", err)
		} else if !resumed {
			logging.Debug("torrent not resumed after a failed move", "hash", event.Hash, "name", event.Name)
		}
		return false, nil
	}
	logging.Warn(fmt.Sprintf("⚠️ Could not move «%s» to the library; it stays where it is and will be retried", event.Name),
		"folder", event.SavePath, "error", strings.TrimSpace(event.Message), "hash", event.Hash)
	tevScheduleStorageMoveRetry(retries, event.Hash, *destination, wasPostSeedMove, time.Now())
	if wasPostSeedMove {
		postSeedMoves[event.Hash] = struct{}{}
	}
	return false, nil
}

// tevStorageMoved imports a download whose files reached their new folder, or
// resumes one the RAM-disk policy moved before it finished.
func tevStorageMoved(torrents TorrentSession, db *Database, moveRequests map[string]struct{}, postSeedMoves map[string]struct{}, retries map[string]StorageMoveRetry, metadata *models.TorrentMeta, event models.TorrentEvent, cfg *Config, tmdb *TmdbClient, notifier *Notifier) (bool, error) {
	logging.Debug("torrent storage move completed",
		"hash", event.Hash, "name", event.Name, "save_path", event.SavePath)
	// Save the new location now instead of at the next periodic save: if
	// Gextto stopped uncleanly in between, libtorrent would restore the
	// torrent at its old path, recreate empty files there and download
	// again what is already in the library.
	if saver, ok := torrents.(interface{ RequestResumeSave() int }); ok {
		saver.RequestResumeSave()
	}
	delete(postSeedMoves, event.Hash)
	seedEnded := retries[strings.ToLower(event.Hash)].seedEnded
	delete(retries, strings.ToLower(event.Hash))
	// The end of seeding was held back when the move started: say it now,
	// once, whichever way the move ends. The import line takes it when it
	// runs; otherwise this line does.
	defer func() {
		if seedEnded != "" {
			logging.Info(fmt.Sprintf("📁 «%s» has finished seeding (%s) and is now in the library in %s", event.Name, seedEnded, event.SavePath), "hash", event.Hash)
		}
	}()
	// A post-seeding relocation happens after the release was already
	// committed. Do not run rename/copy/pack processing a second time, but
	// do re-process a "completed" torrent whose archived copy is missing.
	if tevIgnoreRepeatedCompletion(db, event.Hash) {
		delete(moveRequests, event.Hash)
		return false, nil
	}
	var current *models.TorrentView
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, event.Hash) {
			candidate := torrent
			current = &candidate
			break
		}
	}
	isCompletedDB := false
	if st, _ := db.TorrentStatus(event.Hash); st != nil && *st == "completed" {
		isCompletedDB = true
	}
	// A live transfer answers for itself: while the engine still has the torrent
	// and its payload is not complete, the move is a relocation, not the end of
	// the download. The row of a previous attempt can still say "completed" —
	// the same infohash added again through an add path that registers no new
	// attempt (the qBittorrent-compatible API, a magnet added by hand, the watch
	// folder) — and the RAM-disk admission moves the freshly preallocated,
	// all-zero files seconds after the metadata arrives: trusting that row
	// archived nothing over a good copy, quarantined the empty file and threw
	// the new download away.
	done := isCompletedDB
	if current != nil && current.TotalSize > 0 {
		done = current.Progress >= 99.99
	}
	if !done {
		delete(moveRequests, event.Hash)
		// libtorrent pauses a torrent while it moves its data and does not
		// always resume it; a relocation forced by the RAM-disk policy must
		// not leave an incomplete download stopped forever.
		if current != nil && current.State == "paused" && current.AutoManaged && current.Progress < 99.99 {
			if resumed, rerr := torrents.Resume(event.Hash); rerr == nil && resumed {
				logging.Info(fmt.Sprintf("▶️ «%s» resumed after its files were moved (%s done)", event.Name, logPercent(current.Progress)), "hash", event.Hash)
			}
			_, _ = torrents.Reannounce(event.Hash)
		}
		logging.Debug("ignoring storage move before torrent completion",
			"hash", event.Hash, "name", event.Name)
		return false, nil
	}
	delete(moveRequests, event.Hash)
	// Added by hand from a free search: a move of the finished download (the
	// RAM disk emptied, for instance) completes it where it is, never in the
	// library. A move before the end is handled above like any other.
	if tevStaysInTransfer(db, event.Hash) {
		return tevCompleteInTransfer(db, notifier, event, metadata)
	}
	return tevCompleteTorrentOptions(cfg, db, torrents, &event, &metadata.Release, tmdb, tevImportSource{seedEnded: &seedEnded})
}

// tev_allPackFilesDiscarded is true when staging/post-processing retained no
// importable episode. An empty result is discarded too: marking such a pack
// completed would suppress its gaps even though no library file was kept.
func tevAllPackFilesDiscarded(processed []PackFileResult) bool {
	for _, item := range processed {
		if !item.Discarded {
			return false
		}
	}
	return true
}
