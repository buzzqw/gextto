package gextto

// web_background.go holds the long-lived background workers and the shared
// series rename helper.
//
// The worker entry points are launched by `startBackgroundWorkers` in
// web_serve.go. Private helpers defined here carry the unique `bg_` prefix so
// sibling group files can be generated independently.
//
// The torrent-event machinery the worker depends on (metadata/stall monitors,
// the seed policy, ramdisk reconciliation and the actual event handler) lives in
// its own port; those shared entry points are referenced by their CamelCase Go
// names.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// ---------------------------------------------------------------------------
// small shared helpers
// ---------------------------------------------------------------------------

// bg_archiveEpisodePattern is the series-archive episode matcher copied verbatim
// from `series_rename_apply`.
var bgArchiveEpisodePattern = regexp.MustCompile(`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})`)

func bgDerefStr(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func bgCopyStrPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func bgStrPtrEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func bgJsonString(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(data)
}

func bgCountKey(values map[string]any, key string) int64 {
	switch typed := values[key].(type) {
	case int:
		return int64(typed)
	case int64:
		return typed
	case float64:
		return int64(typed)
	}
	return 0
}

func bgLinkArchiveFile(db *Database, series string, season, episode int64, cfg *Config, path string) {
	base := filepath.Base(path)
	title := strings.TrimSuffix(base, filepath.Ext(base))
	if strings.TrimSpace(title) == "" {
		return
	}
	var size int64
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	qualityScore := cfg.FileScore(path, "series", series)
	if err := db.SyncArchiveFileScored(series, season, episode, title, path, size, qualityScore); err != nil {
		logging.Warn("archive file linking failed", "error", err, "series", series, "season", season, "episode", episode)
	}
}

func bgProtectedTorrentPaths(torrents TorrentEngine) map[string]struct{} {
	protected := map[string]struct{}{}
	if torrents == nil {
		return protected
	}
	for _, torrent := range torrents.List() {
		files, ok, err := torrents.Files(torrent.Hash)
		if err != nil || !ok {
			continue
		}
		for _, file := range files {
			protected[filepath.Join(torrent.SavePath, file.Path)] = struct{}{}
		}
	}
	return protected
}

// ---------------------------------------------------------------------------
// series_rename_apply
// ---------------------------------------------------------------------------

// seriesRenameApply is the full faithful implementation of `series_rename_apply`: it
// previews (execute=false) or performs (execute=true) the archive rename of one
// series and also repairs files the DB does not track yet. The operation is
// registered before it starts, so shutdown cannot tear down the databases while
// a handler or rename job is still using them.
func seriesRenameApply(s *AppState, name string, execute, force, sourceOnly bool) (int, any) {
	ctx, cancel := s.BackgroundContext()
	defer cancel()
	done := s.trackOperation("renaming of " + name)
	defer done()
	return seriesRenameApplyContext(ctx, s, name, execute, force, sourceOnly)
}

// seriesRenameApplyContext is seriesRenameApply with an explicit root context.
// HTTP handlers can pass r.Context(); background callers use the registered
// daemon context. Cancellation is observed between files and by TMDB requests.
func seriesRenameApplyContext(ctx context.Context, s *AppState, name string, execute, force, sourceOnly bool) (int, any) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "shutdown in progress"}
	}
	if s == nil || s.stopping() {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "shutdown in progress"}
	}
	cfg := latestConfig(s)
	series := cfg.FindSeriesByName(name)
	if series == nil {
		return 404, map[string]any{"ok": false, "error": "series not found"}
	}
	if !cfg.RenameEpisodes {
		return 409, map[string]any{"ok": false, "error": "rename is disabled"}
	}
	// Never rename a series whose archive is currently being written by a
	// torrent import: the repair would move files that are still being copied.
	// An executing rename also reserves the series, so an import that starts
	// meanwhile waits for it and two renames of the same series never overlap
	// (the periodic repair runs outside the cycle lock).
	if execute {
		release, reason, ok := TryAcquireArchiveRename(series.Name)
		if !ok {
			logging.Info(fmt.Sprintf("✏️ The files of %s were not renamed now: %s; they will be renamed at the next library check",
				series.Name, archiveRenameBusyText(reason)))
			return 200, map[string]any{
				"ok":      true,
				"skipped": true,
				"reason":  reason,
			}
		}
		defer release()
	} else if reason := archiveHoldReason(series.Name); reason != "" {
		logging.Debug("rename skipped: the series archive is busy", "series", series.Name, "reason", reason)
		return 200, map[string]any{
			"ok":      true,
			"skipped": true,
			"reason":  reason,
		}
	}
	episodes, err := s.db.EpisodesForSeries(series.Name, series.IgnoredSeasons)
	if err != nil {
		episodes = nil
	}
	tmdb := NewTmdbClientWithLanguage(cfg.TmdbAPIKey, cfg.TmdbLanguage())

	r := &seriesRenamePass{s: s, cfg: cfg, series: series, ctx: ctx, tmdb: tmdb, execute: execute, force: force,
		sourceOnly: sourceOnly, episodes: episodes, items: []any{}, alreadyOk: []string{}, trackedPaths: map[string]bool{}}
	r.trackKnownFiles()
	for _, episode := range episodes {
		if r.ctx.Err() != nil {
			break
		}
		r.renameTracked(episode)
	}

	// Effective archive folder: a per-series `archive_path` when set, otherwise
	// the auto-detected subfolder of the global `archive_root`. Using the raw
	// `series.ArchivePath` here made scanning and cleanup silently no-op for
	// every series configured only through `archive_root`.
	resolvedArchive := ""
	if resolved := cfg.ResolveArchivePath(series); resolved != nil {
		resolvedArchive = *resolved
	}

	// The database may not know about files copied manually or by an older
	// post-processing run. Scan the series archive as well, so those files are
	// renamed and, when an existing episode is better, moved to trash.
	// Source-restore mode does not scan untracked files: the source is recovered
	// only from the original title in the DB.
	if !sourceOnly {
		if files, err := VideoFiles(resolvedArchive); err == nil {
			for _, file := range files {
				if r.ctx.Err() != nil {
					break
				}
				r.renameUntracked(file, resolvedArchive)
			}
		}
	}
	// Clean up clearly inferior (lower resolution) duplicates in the series
	// folder. Covers inherited libraries where the old 480p/720p stayed next to
	// the 1080p. Execute only.
	duplicatesRemoved := 0
	if execute && cfg.CleanupUpgrades && !sourceOnly && r.ctx.Err() == nil {
		duplicatesRemoved = r.cleanupDuplicates(resolvedArchive)
	}
	return r.report(duplicatesRemoved)
}

// seriesRenamePass is one rename pass over a series: what it was asked, the
// files it already knows, and what it found and did.
type seriesRenamePass struct {
	s          *AppState
	cfg        *Config
	series     *SeriesConfig
	ctx        context.Context
	tmdb       *TmdbClient
	execute    bool
	force      bool
	sourceOnly bool
	episodes   []EpisodeView

	items     []any
	alreadyOk []string
	// considered counts the episodes of the series, withPath those whose file
	// is on disk.
	considered int
	withPath   int
	// Files known to the database. It is built before the renames, then kept up
	// to date with every new target: building it afterwards from the stale
	// episode paths left a file renamed in this pass looking untracked, so the
	// archive scan below processed it a second time (and renamed it again).
	trackedPaths map[string]bool
}

// trackKnownFiles records the files the database knows, before any rename.
func (r *seriesRenamePass) trackKnownFiles() {
	for _, episode := range r.episodes {
		if r.ctx.Err() != nil {
			return
		}
		if episode.ArchivePath == nil {
			continue
		}
		candidate := *episode.ArchivePath
		if _, err := os.Stat(candidate); err == nil {
			r.trackedPaths[filepath.Clean(candidate)] = true
		}
	}
}

// renameTracked renames one episode the database knows, or counts it as
// already right.
func (r *seriesRenamePass) renameTracked(episode EpisodeView) {
	if r.ctx.Err() != nil {
		return
	}
	r.considered++
	if episode.ArchivePath == nil || strings.TrimSpace(*episode.ArchivePath) == "" {
		return
	}
	archivePath := *episode.ArchivePath
	configuredPath := archivePath
	info, statErr := os.Stat(configuredPath)
	if statErr != nil {
		return
	}
	// Older imports may store the series directory instead of the actual
	// episode file. Resolve it before checking the naming convention;
	// otherwise a correctly named S06E01 is treated as a file named after
	// the directory and gets an unnecessary rename.
	path := configuredPath
	if info.IsDir() {
		files, err := VideoFiles(configuredPath)
		if err != nil {
			return
		}
		marker := fmt.Sprintf("s%02de%02d", episode.Season, episode.Episode)
		matches := []string{}
		for _, file := range files {
			if strings.Contains(strings.ToLower(filepath.Base(file)), marker) {
				matches = append(matches, file)
			}
		}
		if len(matches) != 1 {
			return
		}
		path = matches[0]
	}
	r.withPath++
	// A directory stored as the archive path is resolved to the real file
	// above: mark that file as tracked, not just the directory.
	r.trackedPaths[filepath.Clean(path)] = true

	// The source (which MediaInfo does not provide) is recovered from the
	// ORIGINAL release title, not from the current file name: if an earlier
	// rename lost it, this restores it instead of leaving `unknown` forever.
	// Fields missing from the original title fall back to the file name.
	fallbackQuality := MergeQuality(ParseQuality(episode.Title), ParseQuality(filepath.Base(path)))
	release := models.Release{
		Title:        episode.Title,
		Magnet:       "",
		Source:       "archive",
		Quality:      fallbackQuality,
		Kind:         "series",
		Series:       bgCopyStrPtr(&r.series.Name),
		Season:       bgI64PtrValue(episode.Season),
		Episode:      bgI64PtrValue(episode.Episode),
		IsPack:       false,
		EpisodeRange: []int64{episode.Episode},
		SizeBytes:    0,
		Seeders:      -1,
		Peers:        -1,
		DiscoveredAt: time.Now().UTC(),
	}
	// "Restore source" mode: rename only files whose name lost the source
	// that the original DB title knows about.
	dbSource := ParseQuality(episode.Title).Source
	fileSource := ParseQuality(filepath.Base(path)).Source
	needsSource := dbSource != "unknown" && strings.TrimSpace(dbSource) != "" && fileSource == "unknown"
	if r.sourceOnly {
		if !needsSource {
			r.alreadyOk = append(r.alreadyOk, archivePath)
			return
		}
	} else if !r.force && EpisodeNameConforms(path, &release, r.cfg) {
		// The video is already correct: on execute still clean up spurious
		// sidecars (cheap, no TMDB/MediaInfo), then realign score/size to the
		// real file so an upgraded episode is not re-downloaded.
		if r.execute {
			ApplySidecars(path, path, r.cfg)
			_ = r.s.db.RefreshEpisodeFileStats(r.cfg, r.series.Name, episode.Season, episode.Episode, path)
		}
		r.alreadyOk = append(r.alreadyOk, archivePath)
		return
	}

	var target string
	var renameErr error
	if r.ctx.Err() != nil {
		return
	}
	if r.execute {
		target, renameErr = RenameEpisode(r.ctx, path, &release, r.cfg, r.tmdb)
	} else {
		target, renameErr = PreviewEpisodeRename(r.ctx, path, &release, r.cfg, r.tmdb)
	}
	if errors.Is(renameErr, ErrInferiorDuplicate) {
		// The library already holds a copy at least as good: the file went
		// to the trash. That is a discarded duplicate, not a failure.
		_, _ = DiscardSidecars(path, r.cfg)
		r.items = append(r.items, map[string]any{
			"season":    episode.Season,
			"episode":   episode.Episode,
			"from":      archivePath,
			"discarded": true,
		})
		return
	}
	if renameErr != nil {
		logging.Warn("rename file failed", "series", r.series.Name, "season", episode.Season, "episode", episode.Episode, "error", renameErr)
		r.items = append(r.items, map[string]any{
			"season":  episode.Season,
			"episode": episode.Episode,
			"from":    archivePath,
			"error":   renameErr.Error(),
		})
		return
	}
	if target == "" {
		return
	}
	if SamePath(path, target) {
		// No-op: the file already carries the target name (the cheap conform
		// check can miss it). Never log or count this as a rename, but still
		// realign the stored score/size to the file.
		if r.execute {
			_ = r.s.db.RefreshEpisodeFileStats(r.cfg, r.series.Name, episode.Season, episode.Episode, target)
		}
		r.alreadyOk = append(r.alreadyOk, archivePath)
		return
	}
	logging.Debug("rename file", "series", r.series.Name, "season", episode.Season, "episode", episode.Episode, "from", path, "to", target, "execute", r.execute)
	// The file now lives at target: the scan must not mistake it for an
	// untracked copy of the same episode.
	r.trackedPaths[filepath.Clean(target)] = true
	if r.execute {
		// The renamed file has a new path: update the DB, otherwise the next
		// preview no longer finds the file.
		if err := r.s.db.SetEpisodeArchivePath(r.cfg, r.series.Name, episode.Season, episode.Episode, target); err != nil {
			logging.Warn("rename: failed to update DB path", "error", err)
		}
	}
	r.items = append(r.items, map[string]any{
		"season":   episode.Season,
		"episode":  episode.Episode,
		"from":     path,
		"to":       target,
		"executed": r.execute,
	})
}

// renameUntracked renames, links or discards a video of the series folder the
// database does not know: a file copied by hand or by an older import.
func (r *seriesRenamePass) renameUntracked(file, resolvedArchive string) {
	if r.ctx.Err() != nil {
		return
	}
	nameIndex := bgArchiveEpisodePattern.SubexpIndex("name")
	seasonIndex := bgArchiveEpisodePattern.SubexpIndex("s")
	nsIndex := bgArchiveEpisodePattern.SubexpIndex("ns")
	episodeIndex := bgArchiveEpisodePattern.SubexpIndex("e")
	if r.trackedPaths[filepath.Clean(file)] {
		return
	}
	base := filepath.Base(file)
	captures := bgArchiveEpisodePattern.FindStringSubmatch(base)
	if captures == nil {
		return
	}
	fileSeries := ""
	if nameIndex >= 0 && nameIndex < len(captures) {
		fileSeries = captures[nameIndex]
	}
	if fileSeries == "" || !seriesNameMatchesAny(r.series.Name, r.series.MatchAliases(), fileSeries) {
		return
	}
	seasonValue := ""
	if seasonIndex >= 0 && seasonIndex < len(captures) && captures[seasonIndex] != "" {
		seasonValue = captures[seasonIndex]
	} else if nsIndex >= 0 && nsIndex < len(captures) {
		seasonValue = captures[nsIndex]
	}
	season, err := strconv.ParseInt(seasonValue, 10, 64)
	if err != nil {
		return
	}
	episodeNumber, err := strconv.ParseInt(captures[episodeIndex], 10, 64)
	if err != nil {
		return
	}
	knownTitle := fmt.Sprintf("Episodio %d", episodeNumber)
	for i := range r.episodes {
		if r.episodes[i].Season == season && r.episodes[i].Episode == episodeNumber {
			knownTitle = r.episodes[i].Title
			break
		}
	}
	release := models.Release{
		Title:        knownTitle,
		Magnet:       "",
		Source:       "archive-scan",
		Quality:      ParseQuality(base),
		Kind:         "series",
		Series:       bgCopyStrPtr(&r.series.Name),
		Season:       bgI64PtrValue(season),
		Episode:      bgI64PtrValue(episodeNumber),
		IsPack:       false,
		EpisodeRange: []int64{episodeNumber},
		SizeBytes:    0,
		Seeders:      -1,
		Peers:        -1,
		DiscoveredAt: time.Now().UTC(),
	}
	if !r.force && EpisodeNameConforms(file, &release, r.cfg) {
		// Already conforming but untracked: link the file to the DB so
		// the next cycle knows the episode exists.
		if r.execute {
			bgLinkArchiveFile(r.s.db, r.series.Name, season, episodeNumber, r.cfg, file)
		}
		return
	}
	score := r.cfg.ReleaseScore(&release)
	// The library's copy of this episode is in the database with the score of
	// the release it came from. Its renamed name may not say that quality (the
	// default "base" format carries none), and compared by name alone it read
	// as unknown: a worse stray copy then took its name and the good file went
	// to the trash. A copy that does not beat the recorded score is the one
	// discarded.
	if known, ok := r.trackedEpisodeScore(season, episodeNumber, file); ok && score <= known {
		if r.execute {
			if err := handleDuplicate(file, r.cfg); err != nil {
				logging.Warn("archive duplicate discard failed", "file", file, "error", err)
				return
			}
			_, _ = DiscardSidecars(file, r.cfg)
			r.items = append(r.items, map[string]any{
				"season":    season,
				"episode":   episodeNumber,
				"from":      file,
				"discarded": true,
			})
		}
		return
	}
	if r.execute {
		discarded, err := DiscardIfInferiorWithQuality(r.cfg, r.series.Name, season, episodeNumber, score, file, resolvedArchive, &release.Quality)
		if err != nil {
			logging.Warn("archive duplicate check failed", "file", file, "error", err)
			return
		}
		if discarded {
			_, _ = DiscardSidecars(file, r.cfg)
			r.items = append(r.items, map[string]any{
				"season":    season,
				"episode":   episodeNumber,
				"from":      file,
				"discarded": true,
			})
			return
		}
	}
	if !r.execute {
		if target, err := PreviewEpisodeRename(r.ctx, file, &release, r.cfg, r.tmdb); err == nil && target != "" {
			r.items = append(r.items, map[string]any{
				"season":   season,
				"episode":  episodeNumber,
				"from":     file,
				"to":       target,
				"executed": false,
			})
		}
		return
	}
	if r.ctx.Err() != nil {
		return
	}
	target, err := RenameEpisode(r.ctx, file, &release, r.cfg, r.tmdb)
	if errors.Is(err, ErrInferiorDuplicate) {
		_, _ = DiscardSidecars(file, r.cfg)
		r.items = append(r.items, map[string]any{
			"season":    season,
			"episode":   episodeNumber,
			"from":      file,
			"discarded": true,
		})
		return
	}
	if err != nil {
		// Never surface API keys embedded in URLs (e.g. TMDB) in logs.
		redacted := utils.RedactURLSecrets(err.Error())
		// A TMDB 404 (e.g. a missing special episode) is expected: keep it
		// at debug so it does not pollute the log.
		if strings.Contains(redacted, "404") {
			logging.Debug("archive file rename failed (not found)", "file", file, "error", redacted)
		} else {
			logging.Warn("archive file rename failed", "file", file, "error", redacted)
		}
		return
	}
	if target == "" || SamePath(file, target) {
		// No rename needed: link the existing file. RenameEpisode
		// returns the target even when the name already matches (it
		// still applies the sidecars), so without this guard the scan
		// logged and counted a no-op rename every cycle.
		bgLinkArchiveFile(r.s.db, r.series.Name, season, episodeNumber, r.cfg, file)
		return
	}
	_, _ = CleanupOldEpisodeWithQuality(r.cfg, r.series.Name, season, episodeNumber, score, target, filepath.Dir(target), release.Quality)
	bgLinkArchiveFile(r.s.db, r.series.Name, season, episodeNumber, r.cfg, target)
	r.items = append(r.items, map[string]any{
		"season":   season,
		"episode":  episodeNumber,
		"from":     file,
		"to":       target,
		"executed": true,
	})
}

// trackedEpisodeScore is the recorded quality score of the episode's copy the
// database knows, when that copy is still on disk and is not file itself.
func (r *seriesRenamePass) trackedEpisodeScore(season, episode int64, file string) (int64, bool) {
	for _, known := range r.episodes {
		if known.Season != season || known.Episode != episode || known.ArchivePath == nil || known.QualityScore <= 0 {
			continue
		}
		path := strings.TrimSpace(*known.ArchivePath)
		if path == "" || SamePath(path, file) {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		return known.QualityScore, true
	}
	return 0, false
}

// cleanupDuplicates removes clearly inferior (lower resolution) duplicates and
// the thumbnails left without their video.
func (r *seriesRenamePass) cleanupDuplicates(resolvedArchive string) int {
	duplicatesRemoved := 0
	protected := bgProtectedTorrentPaths(r.s.activeEngine())
	if removed, err := CleanupInferiorDuplicatesInDir(r.cfg, r.series.Name, resolvedArchive, protected); err == nil {
		duplicatesRemoved = removed
	} else {
		logging.Warn("duplicate cleanup failed", "series", r.series.Name, "error", err)
	}
	// Thumbnails left behind by files renamed or discarded above.
	if removed, err := CleanupOrphanThumbs(r.cfg, resolvedArchive); err != nil {
		logging.Warn("orphan thumbnail cleanup failed", "series", r.series.Name, "error", err)
	} else if removed > 0 {
		logging.Info(fmt.Sprintf("🗑️ %s: %s without their video removed", r.series.Name, countLabel(removed, "thumbnail", "thumbnails")))
	}
	return duplicatesRemoved
}

// report logs the pass and builds the API answer.
func (r *seriesRenamePass) report(duplicatesRemoved int) (int, any) {
	alreadyOkCount := len(r.alreadyOk)
	discardedCount := 0
	errorCount := 0
	for _, item := range r.items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if value, ok := entry["discarded"].(bool); ok && value {
			discardedCount++
		}
		if _, ok := entry["error"]; ok {
			errorCount++
		}
	}
	renamedCount := len(r.items) - discardedCount - errorCount
	if r.execute {
		// Say what changed, file by file: a bare count does not let the user
		// find the episode afterwards. Failures already have their own WARN.
		// A forced pass renames every file on purpose (a new naming pattern):
		// there the per-file lines would bury the log under hundreds of
		// expected renames, so they go to debug and the summary below speaks;
		// a discarded file is still told, it is the one that left the library.
		for _, item := range r.items {
			if entry, ok := item.(map[string]any); ok {
				if text := renameItemLogText(r.series.Name, entry, r.cfg.CleanupAction); text != "" {
					if discarded, _ := entry["discarded"].(bool); r.force && !discarded {
						logging.Debug(text)
					} else {
						logging.Info(text)
					}
				}
			}
		}
	}
	note := ""
	if r.force {
		note = ", every file renamed again even if its name was already right"
	} else if r.sourceOnly {
		note = ", only to put back the source (WEB-DL, BluRay…) the name had lost"
	}
	if r.execute {
		// An execution that changes nothing (everything already correct) does not
		// deserve an INFO line every cycle: keep it at debug level.
		changed := renamedCount > 0 || discardedCount > 0 || duplicatesRemoved > 0 || errorCount > 0
		if changed {
			parts := []string{countLabel(renamedCount, "file renamed", "files renamed")}
			if duplicatesRemoved > 0 {
				parts = append(parts, countLabel(duplicatesRemoved, "duplicate removed", "duplicates removed"))
			}
			if discardedCount > 0 {
				parts = append(parts, countLabel(discardedCount, "file discarded", "files discarded"))
			}
			if errorCount > 0 {
				parts = append(parts, countLabel(errorCount, "file could not be renamed", "files could not be renamed"))
			}
			logging.Info(fmt.Sprintf("🗂 %s: %s; %s already had the right name%s",
				r.series.Name, joinWithAnd(parts), countLabel(alreadyOkCount, "file", "files"), renameFilesPresentText(r.withPath, r.considered)+note))
		} else {
			logging.Debug(fmt.Sprintf("🗂 %s: nothing to rename (%d already correct, %d/%d files present)%s",
				r.series.Name, alreadyOkCount, r.withPath, r.considered, note))
		}
	} else if len(r.items) == 0 {
		logging.Info(fmt.Sprintf("🗂 Rename preview of %s: nothing to rename, %s already %s the right name%s",
			r.series.Name, countLabel(alreadyOkCount, "file", "files"), pluralWord(alreadyOkCount, "has", "have"), renameFilesPresentText(r.withPath, r.considered)+note))
	} else {
		logging.Info(fmt.Sprintf("🗂 Rename preview of %s: %s would be renamed, %s already %s the right name%s",
			r.series.Name, countLabel(len(r.items), "file", "files"), countLabel(alreadyOkCount, "file", "files"), pluralWord(alreadyOkCount, "has", "have"), renameFilesPresentText(r.withPath, r.considered)+note))
	}

	return 200, map[string]any{
		"ok":                 true,
		"series":             r.series.Name,
		"execute":            r.execute,
		"force":              r.force,
		"episodes":           r.considered,
		"with_path":          r.withPath,
		"items":              r.items,
		"already_ok":         r.alreadyOk,
		"already_ok_count":   alreadyOkCount,
		"renamed_count":      renamedCount,
		"discarded_count":    discardedCount,
		"duplicates_removed": duplicatesRemoved,
		"error_count":        errorCount,
	}
}

func bgI64PtrValue(value int64) *int64 {
	return &value
}

// bg_completedArchivePresent distinguishes a real integrity discrepancy from
// libtorrent's transient paused/zero-progress state immediately after a
// storage relocation. The database path and on-disk size are the authoritative
// evidence that the archived payload is already present.
func bgCompletedArchivePresent(db *Database, hash string, totalSize int64) (string, bool) {
	if db == nil || totalSize <= 0 {
		return "", false
	}
	processed, err := db.TorrentProcessed(hash)
	if err != nil || processed == nil || strings.TrimSpace(*processed) == "" {
		return "", false
	}
	path := *processed
	size, err := SizeOfPath(path)
	if err != nil || size < totalSize {
		return path, false
	}
	return path, true
}

// ---------------------------------------------------------------------------
// torrent_event_worker
// shouldLogQueueCounts reports whether the "📊 Downloads" line must be logged:
// never on the first dynamic tick after start (its snapshot is not yet synced,
// so the counts are transient) and only when the transferring/stuck/waiting
// triple changed. Without the first-tick guard every restart printed two
// near-identical lines with different counts.
func shouldLogQueueCounts(tick int, counts, last string) bool {
	return tick > 1 && counts != last
}

// bg_restoredTorrentNames resolves the display names of the torrents whose
// saved state was restored at start, so the startup line says which torrents
// are involved instead of only how many. The live engine name wins, then the
// release title recorded in the database, then the hash.
func bgRestoredTorrentNames(torrents TorrentSession, db *Database, hashes []string) []string {
	live := map[string]string{}
	if torrents != nil {
		for _, view := range torrents.List() {
			hash := strings.ToLower(strings.TrimSpace(view.Hash))
			if name := strings.TrimSpace(view.Name); hash != "" && name != "" {
				live[hash] = name
			}
		}
	}
	names := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		key := strings.ToLower(strings.TrimSpace(hash))
		name := ""
		if db != nil {
			if meta, err := db.TorrentMeta(key); err == nil && meta != nil {
				name = strings.TrimSpace(logTarget(&meta.Release))
			}
		}
		if name == "" {
			name = live[key]
		}
		if name == "" {
			name = key
		}
		names = append(names, shortTorrentName(name))
	}
	sort.Strings(names)
	return names
}

// bg_torrentHashes lists the keys of a persisted state map.
func bgTorrentHashes[T any](states map[string]T) []string {
	hashes := make([]string, 0, len(states))
	for hash := range states {
		hashes = append(hashes, hash)
	}
	return hashes
}

// bg_restoredTorrentNamesLine formats the names for one log field, capping the
// list so a large restore does not flood the line.
func bgRestoredTorrentNamesLine(names []string, limit int) string {
	if limit <= 0 || len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:limit], ", ") + fmt.Sprintf(" (+%d)", len(names)-limit)
}

// ---------------------------------------------------------------------------

// eventWorker is the state of the torrent event worker across its ticks: what
// it is waiting for, what it already did and when each timed phase last ran.
type eventWorker struct {
	configPath string
	state      *AppState
	db         *Database
	comics     *ComicsDb
	eventLog   *EventLog
	torrents   TorrentEngine
	cfg        *Config
	notifier   *Notifier
	tmdb       *TmdbClient

	moveRequests             map[string]struct{}
	completionNotified       map[string]struct{}
	completionRetries        map[string]completionRetry
	settledTorrents          map[string]settledTorrent
	packIdentityChecked      map[string]packIdentityCheck
	packInspectionChecked    map[string]packInspectionCheck
	contentInspectionChecked map[string]contentInspectionCheck
	notErrorChecked          map[string]time.Time
	notDetachable            map[string]time.Time
	storageMoveRetries       map[string]StorageMoveRetry
	seedCopyWarnings         map[string]time.Time
	postSeedMoves            map[string]struct{}
	persistedMoves           map[string]persistedMove
	metadataWaitStart        map[string]time.Time
	metadataFirstSeen        map[string]time.Time
	metadataLastWarning      map[string]time.Time
	stallWaitStart           map[string]StallWatch
	ramdiskAttempts          map[string]time.Time
	checking                 map[string]eventWorkerDataCheck
	startupHashes            map[string]struct{}

	lastRecoveryScan   time.Time
	lastRamdiskCheck   time.Time
	lastEd2kStallCheck time.Time
	// lastCrossnet paces the torrent/eD2k cooperation (crossnet.go).
	lastCrossnet          time.Time
	lastDynamicAdjustment time.Time
	lastQueueCounts       string
	queueTicks            int
	lastSpeedPolicy       time.Time
	lastSpeed             *bgSpeedPair
	lastAutotuneLog       time.Time
	lastAutotuneDown      int64
	lastAutotuneUp        int64
	haveAutotuneLog       bool
	autotuneDigest        bgAutotuneDigest
	lastDebugLog          time.Time
	lastPin               *string
	lastSequential        *bool
	lastConfigReload      time.Time
	lastConfigForce       time.Time
	lastConfigMod         time.Time
	lastConfigGen         uint64
	lastFingerprint       string
}

// eventWorkerDataCheck is a torrent being re-checked: when the check started
// and when its progress was last logged (at DEBUG; INFO gets only the start
// and a summary).
type eventWorkerDataCheck struct{ started, lastLog time.Time }

// torrentEventWorker implements `torrent_event_worker`: it drives the
// torrent session policy (config reload, metadata promotion, queue/speed
// policy, pin/sequential flags), processes lifecycle events and then applies the
// seed/cleanup policy once per tick.
func torrentEventWorker(configPath string, fallback *Config, state *AppState, db *Database, comics *ComicsDb, eventLog *EventLog) {
	w := newEventWorker(configPath, fallback, state, db, comics, eventLog)
	for {
		if !state.SleepBackground(750 * time.Millisecond) {
			return
		}
		w.tick(time.Now())
	}
}

// newEventWorker builds the worker's state, restores what a restart must not
// lose (storage moves, metadata and stall clocks) and re-checks the torrents
// that read as complete but never reached the library.
func newEventWorker(configPath string, fallback *Config, state *AppState, db *Database, comics *ComicsDb, eventLog *EventLog) *eventWorker {
	torrents := state.activeEngine()
	moveRequests := map[string]struct{}{}
	// Hashes whose final "completed" notification was already sent by this
	// worker: a later storage_moved/torrent_finished for the same torrent must not
	// announce it again.
	completionNotified := map[string]struct{}{}
	// Completion attempts that failed with a transient error (NAS unavailable,
	// I/O timeout, disk momentarily full, database busy) and wait for a retry.
	completionRetries := map[string]completionRetry{}
	// Completed torrents whose last recovery check found nothing to do: they are
	// not queried again for settledRecheckInterval (each check costs several
	// SQLite queries, at every 750 ms tick, for every seeding torrent).
	settledTorrents := map[string]settledTorrent{}
	// Torrents whose pack identity was found consistent, skipped for
	// packIdentityRecheckInterval instead of decoding their metadata every tick.
	packIdentityChecked := map[string]packIdentityCheck{}
	// Packs already inspected while downloading (see pack_inspector.go): the
	// metadata never changes, so one verdict per torrent is enough.
	packInspectionChecked := map[string]packInspectionCheck{}
	// Torrents whose payload was already checked once the engine reported its
	// file list (see content_inspector.go): one verdict per torrent.
	contentInspectionChecked := map[string]contentInspectionCheck{}
	// Startup torrents found not in error, skipped for notErrorRecheckInterval.
	notErrorChecked := map[string]time.Time{}
	// Torrents found not to be detached, skipped for notDetachableRecheckInterval.
	notDetachable := map[string]time.Time{}
	storageMoveRetries := map[string]StorageMoveRetry{}
	seedCopyWarnings := map[string]time.Time{}
	// Storage moves are asynchronous. Keep post-seeding moves protected until
	// their success/failure alert arrives, otherwise the seed cleanup can remove
	// the source while libtorrent is still copying it.
	postSeedMoves := map[string]struct{}{}
	// Storage moves survive a restart: the retry schedule and the post-seed
	// protection are saved in the database and restored here.
	persistedMoves := restoreTorrentMoves(torrents, db, storageMoveRetries, postSeedMoves, time.Now())
	// Zero time: the first tick runs the completion recovery scan at once.
	var lastRecoveryScan time.Time
	metadataWaitStart := map[string]time.Time{}
	metadataFirstSeen := map[string]time.Time{}
	metadataLastWarning := map[string]time.Time{}
	// The metadata give-up clock lives in the database: without it a restart
	// would hand a dead magnet a full new window every time.
	if restored, err := db.LoadMetadataWaits(); err != nil {
		logging.Warn("Could not restore the downloads waiting for their file list", "error", err)
	} else if len(restored) > 0 {
		metadataFirstSeen = restored
		names := bgRestoredTorrentNames(torrents, db, bgTorrentHashes(restored))
		logging.Info(fmt.Sprintf("♻️ Restored the wait for the file list of %s: %s",
			countLabel(len(restored), "download", "downloads"), bgRestoredTorrentNamesLine(names, 8)))
	}
	stallWaitStart := map[string]StallWatch{}
	if restored, err := db.LoadStallWatches(); err != nil {
		logging.Warn("Could not restore the state of the stalled downloads", "error", err)
	} else if len(restored) > 0 {
		stallWaitStart = restored
		names := bgRestoredTorrentNames(torrents, db, bgTorrentHashes(restored))
		logging.Info(fmt.Sprintf("♻️ Restored the retry state of %s: %s",
			countLabel(len(restored), "stalled download", "stalled downloads"), bgRestoredTorrentNamesLine(names, 8)))
	}
	// Periodic RAM-disk reconciliation: the metadata event fires once, so a
	// missed event (restart/race) used to leave an oversized torrent on the
	// tmpfs forever. `ramdiskAttempts` rate-limits retries per hash.
	ramdiskAttempts := map[string]time.Time{}
	lastRamdiskCheck := time.Now().Add(-120 * time.Second)
	lastEd2kStallCheck := time.Time{}
	lastDynamicAdjustment := time.Now().Add(-90 * time.Second)
	// lastQueueCounts is the last logged "transferring/stuck/waiting" triple.
	lastQueueCounts := ""
	// queueTicks counts the dynamic ticks: the first runs right after start on
	// an unsynced snapshot and its counts are transient, so its log is skipped.
	queueTicks := 0
	lastSpeedPolicy := time.Now().Add(-60 * time.Second)
	var lastSpeed *bgSpeedPair
	// The autotune line is throttled: at most once a minute, and only when the
	// cap moved by more than 10 % since the last line. The small 3-second steps
	// of the controller stay in gx-torrent's debug log, not in the main log.
	lastAutotuneLog := time.Time{}
	lastAutotuneDown, lastAutotuneUp := int64(0), int64(0)
	haveAutotuneLog := false
	var autotuneDigest bgAutotuneDigest
	lastDebugLog := time.Now().Add(-300 * time.Second)
	var lastPin *string
	var lastSequential *bool
	// The worker writes into its configuration (the recorded speed peaks):
	// it works on its own copy, never on the startup configuration that the
	// web handlers read, or a write would race their reads of the same map.
	cfg := cloneConfigWithSettings(fallback)
	notifier := FromConfig(cfg).Async()
	tmdb := NewTmdbClientWithLanguage(cfg.TmdbAPIKey, cfg.TmdbLanguage())
	lastConfigReload := time.Now().Add(-5 * time.Second)
	lastConfigForce := time.Now()
	var lastConfigMod time.Time
	var lastConfigGen uint64
	lastFingerprint := ""
	// Visibility for long integrity checks (multi-gigabyte packs on the NAS).
	// Torrents being re-checked: when the check started and when its progress
	// was last logged (at DEBUG; INFO gets only the start and a summary).
	checking := map[string]eventWorkerDataCheck{}
	// One-time startup reconciliation. libtorrent's save_resume_data can record
	// a bitfield ahead of the bytes actually flushed to disk (its disk cache is
	// not drained on every shutdown). A torrent that reads as complete but was
	// never archived is therefore re-checked once, so the real progress is
	// established before any storage move, rename or archive step. Without this
	// a hard restart could trust a "100%" that is not on disk and re-download
	// the whole file.
	for _, torrent := range torrents.List() {
		if comics != nil {
			if comic, comicErr := comics.Torrent(torrent.Hash); comicErr == nil && comic != nil &&
				comic.CompletedAt != nil && strings.TrimSpace(*comic.CompletedAt) != "" {
				_ = db.SetTorrentTag(torrent.Hash, "Comic")
				_, _ = db.MarkTorrentCompletedUnarchived(torrent.Hash, torrent.Name)
				continue
			}
		}
		if torrent.Progress < 99.99 {
			continue
		}
		// A torrent that is actively seeding has already verified its data.
		if torrent.State == "seeding" {
			continue
		}
		status, statusErr := db.TorrentStatus(torrent.Hash)
		if statusErr == nil && status != nil && *status == "completed" {
			continue
		}
		if ok, err := torrents.ForceRecheck(torrent.Hash); err == nil && ok {
			logging.Info(fmt.Sprintf("🔍 «%s» finished downloading but never reached the library: checking its files again", torrent.Name), "hash", torrent.Hash)
		}
	}
	// Only torrents restored at startup can be considered "leftover failures".
	// Captured here, before the event loop, so a torrent the user re-adds later
	// is never detached because of a stale error row.
	startupHashes := map[string]struct{}{}
	for _, torrent := range torrents.List() {
		startupHashes[strings.ToLower(torrent.Hash)] = struct{}{}
	}
	return &eventWorker{
		configPath: configPath, state: state, db: db, comics: comics, eventLog: eventLog,
		torrents: torrents, cfg: cfg, notifier: notifier, tmdb: tmdb,
		moveRequests: moveRequests, completionNotified: completionNotified, completionRetries: completionRetries,
		settledTorrents: settledTorrents, packIdentityChecked: packIdentityChecked, packInspectionChecked: packInspectionChecked,
		contentInspectionChecked: contentInspectionChecked,
		notErrorChecked:          notErrorChecked, notDetachable: notDetachable, storageMoveRetries: storageMoveRetries,
		seedCopyWarnings: seedCopyWarnings, postSeedMoves: postSeedMoves, persistedMoves: persistedMoves,
		metadataWaitStart: metadataWaitStart, metadataFirstSeen: metadataFirstSeen, metadataLastWarning: metadataLastWarning,
		stallWaitStart: stallWaitStart, ramdiskAttempts: ramdiskAttempts, checking: checking, startupHashes: startupHashes,
		lastRecoveryScan: lastRecoveryScan, lastRamdiskCheck: lastRamdiskCheck, lastEd2kStallCheck: lastEd2kStallCheck,
		lastDynamicAdjustment: lastDynamicAdjustment, lastQueueCounts: lastQueueCounts, queueTicks: queueTicks,
		lastSpeedPolicy: lastSpeedPolicy, lastSpeed: lastSpeed, lastAutotuneLog: lastAutotuneLog,
		lastAutotuneDown: lastAutotuneDown, lastAutotuneUp: lastAutotuneUp, haveAutotuneLog: haveAutotuneLog,
		autotuneDigest: autotuneDigest, lastDebugLog: lastDebugLog, lastPin: lastPin, lastSequential: lastSequential,
		lastConfigReload: lastConfigReload, lastConfigForce: lastConfigForce, lastConfigMod: lastConfigMod,
		lastConfigGen: lastConfigGen, lastFingerprint: lastFingerprint,
	}
}

// tick is one pass of the worker: the timed phases, the event dispatch and
// the seed and cleanup policy, in that order.
func (w *eventWorker) tick(now time.Time) {
	// The backend can be switched at runtime from the settings/API: pick
	// up the new engine on the next tick so handlers and automation never
	// diverge on which transfer plane they drive.
	if active := w.state.activeEngine(); active != w.torrents {
		w.torrents = active
		logging.Info("torrent event worker switched backend", "backend", w.torrents.Name())
	}
	w.logDataChecks(now)
	if now.Sub(w.lastConfigReload) >= 5*time.Second {
		w.reloadConfig(now)
	}
	if now.Sub(w.lastDynamicAdjustment) >= 90*time.Second {
		w.adjustQueue(now)
	}
	if now.Sub(w.lastSpeedPolicy) >= 60*time.Second {
		w.applySpeedPolicy(now)
	}
	w.applyFlags(now)
	MonitorMetadata(w.cfg, w.torrents, w.db, w.notifier, w.metadataWaitStart, w.metadataFirstSeen, w.metadataLastWarning)
	MonitorStalled(w.cfg, w.torrents, w.db, w.notifier, w.stallWaitStart)
	if now.Sub(w.lastCrossnet) >= time.Minute {
		w.lastCrossnet = now
		// Searches outlive this tick. Give them the registered daemon root,
		// not a child cancelled when tick returns, and track the goroutine in
		// bgWG until the search has stopped using the engine and databases.
		crossnetTickContext(w.state.backgroundRootContext(), w.state, w.cfg, w.db, w.torrents, w.state.engine, now)
		emuleqtManagedTick(w.cfg, now)
	}
	if ed2kEnabled(w.cfg) && now.Sub(w.lastEd2kStallCheck) >= 10*time.Minute {
		w.lastEd2kStallCheck = now
		MonitorEd2kStalled(w.cfg, w.db, w.notifier, now)
	}
	if now.Sub(w.lastRamdiskCheck) >= 30*time.Second {
		ReconcileRamdisk(w.cfg, w.torrents, w.ramdiskAttempts)
		w.lastRamdiskCheck = now
	}
	RetryStorageMoves(w.torrents, w.moveRequests, w.postSeedMoves, w.storageMoveRetries)
	torrentEvents := w.torrents.PollEvents()
	eventHashes := map[string]struct{}{}
	for _, event := range torrentEvents {
		eventHashes[strings.ToLower(event.Hash)] = struct{}{}
		delete(w.settledTorrents, strings.ToLower(event.Hash))
	}
	// Forget torrents that left the session.
	if len(w.settledTorrents) > 0 {
		present := map[string]struct{}{}
		for _, torrent := range w.torrents.List() {
			present[strings.ToLower(torrent.Hash)] = struct{}{}
		}
		for hash := range w.settledTorrents {
			if _, ok := present[hash]; !ok {
				delete(w.settledTorrents, hash)
			}
		}
	}
	// A torrent may reach 100% while Gextto is restarting or while its
	// completion event is already gone from libtorrent's alert queue.
	// Recreate the event from the persisted torrent status so postprocess and
	// notifications are not silently skipped. Events are the primary signal:
	// this scan is only a safety net, so it runs at start-up and then every
	// completionRecoveryInterval instead of at every tick.
	if now.Sub(w.lastRecoveryScan) >= completionRecoveryInterval {
		torrentEvents = w.recoverCompletions(now, torrentEvents, eventHashes)
	}
	w.dispatchEvents(now, torrentEvents)
	DetachErrorTorrents(w.torrents, w.db, w.startupHashes, w.notErrorChecked)
	DetachCompletedArchivedSingles(w.cfg, w.torrents, w.db, w.notDetachable)
	RejectActivePackIdentityMismatches(w.torrents, w.db, w.packIdentityChecked)
	InspectActiveContent(w.cfg, w.torrents, w.db, w.notifier, w.contentInspectionChecked)
	InspectActivePacks(w.cfg, w.torrents, w.db, w.notifier, w.packInspectionChecked)
	// Remove completed torrents that have finished seeding before the seed
	// policy moves them to disk only to delete them. With automatic removal
	// off, completed torrents stay listed as completed until the user runs
	// "Pulisci completati".
	RemoveSeededCompleted(w.cfg, w.torrents, w.db, w.postSeedMoves)
	// Enforce the seed policy only after handling this tick's events: with a
	// very low seed limit a just-finished torrent could otherwise be removed
	// before its `torrent_finished` event is post-processed and archived.
	EnforceSeedPolicy(w.cfg, w.torrents, w.db, w.postSeedMoves, w.storageMoveRetries, w.seedCopyWarnings)
	syncTorrentMoves(w.db, w.persistedMoves, w.storageMoveRetries, w.postSeedMoves)
}

// logDataChecks gives a long re-check (a large pack on the NAS) one line when
// it starts and one summary when it ends; the per-minute progress is DEBUG.
func (w *eventWorker) logDataChecks(now time.Time) {
	present := map[string]struct{}{}
	for _, torrent := range w.torrents.List() {
		key := strings.ToLower(torrent.Hash)
		present[key] = struct{}{}
		check, wasChecking := w.checking[key]
		if torrent.State == "checking_files" {
			if !wasChecking {
				w.checking[key] = eventWorkerDataCheck{started: now, lastLog: now}
				logging.Info(fmt.Sprintf("🔎 Checking the data already downloaded for «%s»…", torrent.Name))
			} else if now.Sub(check.lastLog) >= 60*time.Second {
				check.lastLog = now
				w.checking[key] = check
				logging.Debug("data check in progress", "name", torrent.Name, "progress", logPercent(torrent.Progress))
			}
			continue
		}
		if wasChecking {
			delete(w.checking, key)
			result := "the data is complete"
			if torrent.Progress < 99.99 {
				result = logPercent(torrent.Progress) + " was already downloaded, the rest will be downloaded"
			}
			logging.Info(fmt.Sprintf("✅ «%s» checked in %s: %s", torrent.Name, logDuration(now.Sub(check.started)), result))
		}
	}
	for key := range w.checking {
		if _, ok := present[key]; !ok {
			delete(w.checking, key)
		}
	}
}

// reloadConfig reloads the configuration when it changed, and rebuilds the
// notifier and the TMDB client when their settings did.
func (w *eventWorker) reloadConfig(now time.Time) {
	// Reload only when something actually changed (API writes bump the
	// config generation, file edits bump the mtime) instead of opening
	// the config database every 5 seconds. A forced reload every minute
	// still catches out-of-band database edits.
	reload := now.Sub(w.lastConfigForce) >= 60*time.Second
	if !reload {
		if info, err := os.Stat(w.configPath); err == nil && info.ModTime().After(w.lastConfigMod) {
			reload = true
		}
	}
	if !reload && ConfigGeneration() != w.lastConfigGen {
		reload = true
	}
	if reload {
		w.lastConfigForce = now
		if info, err := os.Stat(w.configPath); err == nil {
			w.lastConfigMod = info.ModTime()
		}
		w.lastConfigGen = ConfigGeneration()
		if loaded, err := LoadConfig(w.configPath); err == nil {
			if w.state.dryRunForced {
				loaded.DryRun = true
			}
			w.cfg = &loaded
		} else {
			// Keep the last valid configuration: falling back to the startup
			// one would silently revert paths, seed policy and limits.
			logging.Warn("configuration reload failed; keeping the last valid configuration", "error", err)
		}
		// Rebuild the notifier/TMDB client only when the relevant config
		// changed: they used to be rebuilt (with new HTTP clients) every 5s.
		fingerprint := fmt.Sprintf("%s|%s|%s",
			bgDerefStr(w.cfg.TmdbAPIKey),
			w.cfg.TmdbLanguage(),
			bgJsonString(w.cfg.Settings),
		)
		if fingerprint != w.lastFingerprint {
			w.notifier = FromConfig(w.cfg).Async()
			w.tmdb = NewTmdbClientWithLanguage(w.cfg.TmdbAPIKey, w.cfg.TmdbLanguage())
			w.lastFingerprint = fingerprint
		}
	}
	w.lastConfigReload = now
}

// adjustQueue runs the queue policy and logs the queue counts when they
// change.
func (w *eventWorker) adjustQueue(now time.Time) {
	w.queueTicks++
	effectiveDownloadKib, _ := bgCurrentSpeedLimits(w.cfg)
	w.torrents.AdjustQueue(w.cfg, effectiveDownloadKib)
	// Queue visibility: log when the counts shown in the line change, not
	// on every tick. Comparing the engine "downloading" state instead
	// re-logged the same counts twice per stall probe (resumed, then
	// parked again ten minutes later).
	snapshot := w.torrents.List()
	queued := 0
	transferring := 0
	idle := 0
	var rateKib uint64
	var uploadBytes uint64
	stuck := []string{}
	for _, torrent := range snapshot {
		// A torrent parked by the stall monitor is stuck whatever its
		// engine state: after a restart it comes back merely paused
		// until the monitor parks it again, and must not be reported
		// as waiting in between.
		if entry, ok := w.stallWaitStart[torrent.Hash]; ok && entry.stalledSince != nil && !TorrentTransferring(torrent) && torrent.Progress < 100 {
			idle++
			rateKib += torrent.DownloadRate
			stuck = append(stuck, fmt.Sprintf("%s %s", shortTorrentName(torrent.Name), logPercent(torrent.Progress)))
			continue
		}
		if torrent.State == "paused" {
			queued++
		}
		switch {
		case TorrentTransferring(torrent):
			transferring++
		case TorrentIdle(torrent):
			idle++
			stuck = append(stuck, fmt.Sprintf("%s %s", shortTorrentName(torrent.Name), logPercent(torrent.Progress)))
		}
		rateKib += torrent.DownloadRate
		uploadBytes += torrent.UploadRate
	}
	// Record the line's observed peak for the guided tuning (never shown,
	// only raises). The sample is the sum of the torrent rates in bytes/s.
	// A direction under a speed limit is not the line, so it is skipped
	// (and any earlier peak forgotten): only an uncapped rate counts.
	peakDownKib, peakUpKib, _ := speedPolicy(w.cfg)
	// A direction the latency guard is capping is neither the line nor
	// a user limit: it is not learned from, and its peak is kept.
	observedDown, observedUp := rateKib, uploadBytes
	if guardDown, guardUp := w.state.latency_guard.caps(); guardDown > 0 || guardUp > 0 {
		if guardDown > 0 {
			observedDown = 0
		}
		if guardUp > 0 {
			observedUp = 0
		}
	}
	observeSpeedPeak(w.cfg, saturatingInt64(observedDown), saturatingInt64(observedUp), peakDownKib > 0, peakUpKib > 0)
	counts := fmt.Sprintf("%d/%d/%d", transferring, idle, queued)
	// Skip the first tick after start: the engine has not finished syncing
	// and resumed torrents read as paused, so that triple is transient
	// (e.g. "4 waiting" then "2"). Logging it made every restart print two
	// near-identical lines with different counts.
	if shouldLogQueueCounts(w.queueTicks, counts, w.lastQueueCounts) {
		rateKib /= 1024
		speed := fmt.Sprintf("speed %d KB/s", rateKib)
		// "Active" means really transferring: a download stuck at 0 B/s
		// is counted apart, not as active. Naming the stuck ones (with
		// their real progress) tells a partially downloaded torrent
		// apart from a dead one.
		line := fmt.Sprintf("📊 Downloads: %d transferring, %d stuck at 0 B/s, %d waiting or paused · %s", transferring, idle, queued, speed)
		if len(stuck) > 0 {
			shown := stuck
			extra := ""
			if len(shown) > 3 {
				extra = fmt.Sprintf(" +%d", len(shown)-3)
				shown = shown[:3]
			}
			line += " · stuck: " + strings.Join(shown, ", ") + extra
		}
		logging.Debug(line)
		w.lastQueueCounts = counts
	}
	w.lastDynamicAdjustment = now
}

// applySpeedPolicy re-asserts the effective speed limits on the engine and on
// aMule, and logs them when they or their source change.
func (w *eventWorker) applySpeedPolicy(now time.Time) {
	downloadKib, uploadKib, source := effectiveSpeedLimits(w.cfg, w.state.latency_guard)
	// Always re-assert, not just on change: "Apply now" and the optimizer
	// set the session limit to the unscheduled value (e.g. 3000 by day)
	// and the policy must correct it on its own within a minute. The log
	// stays only on real changes, of the values or of their source (the
	// schedule starting or ending is logged even with equal values).
	sourceChanged := w.lastSpeed == nil || w.lastSpeed.source != source
	// With aMule active the limit is one line shared by the two engines
	// (linesplit.go); otherwise aMule follows the torrents' limits.
	gxDown, gxUp := applyLineLimits(w.cfg, w.torrents, downloadKib, uploadKib, now)
	if _, err := w.torrents.SetGlobalSpeedLimits(gxDown, gxUp); err != nil {
		logging.Debug("speed policy apply failed", "error", err)
	} else {
		// The speed and autotune lines explain the speed of something
		// that is downloading: with nothing downloading (only seeding,
		// or an idle session) they are noise and are not written. The
		// state that decides the next line is left as it is, so the
		// first download after a quiet spell says at what speed it
		// starts.
		logSpeed := bgDownloading(w.torrents)
		st := w.state.latency_guard.status()
		ping := bgPingText(st)
		maxText := bgSpeedMaxText(w.cfg)
		if (sourceChanged || !w.haveAutotuneLog) && logSpeed {
			label := map[string]string{
				speedSourceTemp:         "exception, with expiry",
				speedSourceTempKeep:     "exception, until removed",
				speedSourceSchedule:     "scheduled limit",
				speedSourceScheduleAuto: "schedule window on Auto",
				speedSourceTempAuto:     "exception: Auto",
				speedSourceAuto:         "Auto",
				speedSourceBase:         "fixed limits",
			}[source]
			inSchedule := source == speedSourceSchedule || source == speedSourceScheduleAuto
			wasScheduled := w.lastSpeed != nil && (w.lastSpeed.source == speedSourceSchedule || w.lastSpeed.source == speedSourceScheduleAuto)
			switch {
			case source == speedSourceScheduleAuto && !wasScheduled:
				label = "schedule window on Auto started"
			case source == speedSourceSchedule && !wasScheduled:
				label = "schedule started"
			case !inSchedule && wasScheduled:
				label += ", schedule ended"
			}
			// An Auto window is not necessarily unlimited: while the latency
			// guard is capping, the numbers are the guard's and the label must
			// say so (the old "(unlimited)" read as a contradiction).
			if speedSourceIsAuto(source) {
				if d, u := w.state.latency_guard.caps(); d > 0 || u > 0 {
					label += " · latency guard"
				}
			}
			logging.Info(bgSpeedStatusText(downloadKib, uploadKib, label, maxText, ping))
			w.lastAutotuneLog = now
			w.lastAutotuneDown, w.lastAutotuneUp = downloadKib, uploadKib
			w.haveAutotuneLog = true
		} else if logSpeed && now.Sub(w.lastAutotuneLog) >= 60*time.Second {
			guardAt, guardDown, guardUp := w.state.latency_guard.firstCapLog()
			if at, ok := bgAdoptFirstCap(w.lastAutotuneLog, guardAt); ok {
				// The guard printed this cap itself, at once: adopt
				// that line as the last one logged instead of
				// repeating the same numbers (and "from unlimited")
				// a few seconds later.
				w.lastAutotuneLog = at
				w.lastAutotuneDown, w.lastAutotuneUp = guardDown, guardUp
			} else {
				prevDown, prevUp := int64(0), int64(0)
				if w.lastSpeed != nil {
					prevDown, prevUp = w.lastSpeed.download, w.lastSpeed.upload
				}
				if bgSpeedWorthLogging(w.lastAutotuneDown, downloadKib, prevDown) || bgSpeedWorthLogging(w.lastAutotuneUp, uploadKib, prevUp) {
					changes := make([]string, 0, 2)
					if downloadKib != w.lastAutotuneDown {
						changes = append(changes, "download "+bgSpeedDeltaText(w.lastAutotuneDown, downloadKib))
					}
					if uploadKib != w.lastAutotuneUp {
						changes = append(changes, "upload "+bgSpeedDeltaText(w.lastAutotuneUp, uploadKib))
					}
					// The control loop moves the cap every minute: each
					// step goes to the debug log, the info log gets the
					// first step of a mode and a digest every 15 minutes.
					step := bgAutotuneStepText(downloadKib, uploadKib, changes, maxText, ping)
					if w.autotuneDigest.add(now, downloadKib, uploadKib, st.Mode) {
						logging.Info(step)
					} else {
						logging.Debug(step)
					}
					w.lastAutotuneLog = now
					w.lastAutotuneDown, w.lastAutotuneUp = downloadKib, uploadKib
				}
			}
		}
		if logSpeed {
			if line, ok := w.autotuneDigest.summary(now, downloadKib, uploadKib); ok {
				logging.Info(line)
			}
		}
		w.lastSpeed = &bgSpeedPair{download: downloadKib, upload: uploadKib, source: source}
	}
	w.lastSpeedPolicy = now
}

// applyFlags logs the periodic diagnostics and applies the pin, sequential
// and first-and-last-piece flags when they changed.
func (w *eventWorker) applyFlags(now time.Time) {
	// `debug_enabled`: periodic diagnostics for crashes/RAM/loops.
	if w.cfg.DebugEnabled() && now.Sub(w.lastDebugLog) >= 300*time.Second {
		w.lastDebugLog = now
		logging.Debug("debug diagnostics", "resident_kb", bgResidentKB(), "torrents", len(w.torrents.List()))
	}
	var pinned *string
	if value, ok := w.cfg.Settings["torrent_pinned_hash"]; ok {
		trimmed := strings.ToLower(strings.TrimSpace(value))
		if trimmed != "" {
			pinned = &trimmed
		}
	}
	if !bgStrPtrEqual(w.lastPin, pinned) {
		applied := false
		if pinned != nil {
			if _, err := w.torrents.SetPin(*pinned, true); err != nil {
				logging.Debug("pin apply failed; will retry", "error", err)
			} else {
				applied = true
			}
		} else {
			if _, err := w.torrents.SetPin("", false); err != nil {
				logging.Debug("unpin apply failed; will retry", "error", err)
			} else {
				applied = true
			}
		}
		if applied {
			w.lastPin = bgCopyStrPtr(pinned)
		}
	}
	sequential := false
	if value, ok := w.cfg.Settings[settingTorrentSequential]; ok {
		sequential = settingTruthy(value)
	}
	if w.lastSequential == nil || *w.lastSequential != sequential {
		if _, err := w.torrents.SetSequential(sequential); err != nil {
			logging.Debug("sequential apply failed; will retry", "error", err)
		} else {
			w.lastSequential = &sequential
		}
	}
	// A plain flag on the engine: re-applying it each pass also covers a
	// switch of the active engine.
	w.torrents.SetFirstLastDefault(settingTruthy(w.cfg.Settings[settingTorrentFirstLast]))
}

// recoverCompletions recreates the completion events lost while Gextto was
// down or dropped from the engine's alert queue.
func (w *eventWorker) recoverCompletions(now time.Time, torrentEvents []models.TorrentEvent, eventHashes map[string]struct{}) []models.TorrentEvent {
	w.lastRecoveryScan = now
	for _, torrent := range w.torrents.List() {
		if !torrent.HasMetadata {
			continue
		}
		hash := strings.ToLower(torrent.Hash)
		if _, ok := eventHashes[hash]; ok {
			continue
		}
		if settled, ok := w.settledTorrents[hash]; ok {
			if now.Before(settled.until) && settled.savePath == torrent.SavePath {
				continue
			}
			delete(w.settledTorrents, hash)
		}
		// A completion that failed transiently is retried on its own backoff,
		// not at every tick.
		if retry, waiting := w.completionRetries[hash]; waiting && now.Before(retry.next) {
			continue
		}
		_, inMoves := w.moveRequests[hash]
		_, inRetries := w.storageMoveRetries[hash]
		_, inPostSeed := w.postSeedMoves[hash]
		if inMoves || inRetries || inPostSeed {
			if meta, metaErr := w.db.TorrentMeta(hash); metaErr == nil && meta != nil {
				if dest, ok := ConfiguredDestinationFor(&meta.Release, w.cfg); ok && SamePath(torrent.SavePath, dest) {
					delete(w.moveRequests, hash)
					delete(w.storageMoveRetries, hash)
					delete(w.postSeedMoves, hash)
					inMoves, inRetries, inPostSeed = false, false, false
				}
			}
			if inMoves || inRetries || inPostSeed {
				continue
			}
		}
		// In-progress downloads that are actively downloading (<99.99% and State "downloading" or "queued")
		// cannot possibly need completion recovery; skip immediately to avoid redundant SQLite queries.
		if torrent.Progress < 99.99 && (torrent.State == "downloading" || torrent.State == "queued") {
			continue
		}
		// A completed single whose end-of-seed move already reached the
		// archive but whose import never ran (lost storage_moved alert, or a
		// restart) is finalized through the normal storage_moved path. Marking
		// the raw archive path complete here would skip the rename, the
		// MediaInfo probe and the completion notification.
		if bgTorrentNeedsArchiveImport(w.cfg, w.db, &torrent) {
			status, _ := w.db.TorrentStatus(hash)
			isCompletedDB := status != nil && *status == "completed"
			if !isCompletedDB && torrent.Progress < 99.99 {
				if checked, checkErr := w.torrents.ForceRecheck(hash); checkErr != nil || !checked {
					logging.Debug("existing archive recheck could not be started", "error", checkErr)
				}
				continue
			}
			logging.Debug("recovering completed torrent without completion event",
				"hash", hash, "name", torrent.Name, "save_path", torrent.SavePath,
				"progress", torrent.Progress, "kind", "storage_moved")
			torrentEvents = append(torrentEvents, models.TorrentEvent{
				Kind:     "storage_moved",
				Hash:     hash,
				Name:     torrent.Name,
				SavePath: torrent.SavePath,
			})
			eventHashes[hash] = struct{}{}
			continue
		}
		if torrent.Progress < 99.99 {
			continue
		}
		pending := false
		if meta, err := w.db.TorrentMeta(hash); err == nil && meta != nil {
			if status, err := w.db.TorrentStatus(hash); err == nil && status != nil {
				if *status != "completed" && *status != "error" && *status != "removed" {
					pending = true
				}
			}
		}
		if !pending {
			w.settledTorrents[hash] = settledTorrent{savePath: torrent.SavePath, until: now.Add(settledRecheckInterval)}
		}
		if pending {
			logging.Debug("recovering completed torrent without completion event",
				"hash", hash, "name", torrent.Name, "save_path", torrent.SavePath, "progress", torrent.Progress)
			torrentEvents = append(torrentEvents, models.TorrentEvent{
				Kind:     "torrent_finished",
				Hash:     hash,
				Name:     torrent.Name,
				SavePath: torrent.SavePath,
			})
			eventHashes[hash] = struct{}{}
		}
	}
	return torrentEvents
}

// dispatchEvents handles this tick's events, the engine's and aMule's: comics
// apart, every event goes through HandleTorrentEvent, then the completion
// follow-ups (retry, error, library refresh, removal, notification).
func (w *eventWorker) dispatchEvents(now time.Time, torrentEvents []models.TorrentEvent) {
	// aMule's completed files join the same completion flow: each event is
	// handled by its own session, and eD2k episodes are imported by link or
	// copy so aMule keeps sharing them.
	ed2kHashes := map[string]struct{}{}
	var ed2kFiles TorrentEngine
	if ed2kEnabled(w.cfg) {
		ed2kFiles = ed2kSession{cfg: w.cfg, pending: w.db.PendingEd2kHashes}
		for _, event := range ed2kFiles.PollEvents() {
			// The same file downloading as a torrent takes it and imports it
			// once (crossnet.go): the eD2k completion is not imported again.
			if crossnetAbsorbs(w.cfg, w.db, w.torrents, event) {
				continue
			}
			ed2kHashes[strings.ToLower(event.Hash)] = struct{}{}
			torrentEvents = append(torrentEvents, event)
		}
	}
	completionSeen := false
	for _, event := range torrentEvents {
		torrents := w.torrents
		if _, isEd2k := ed2kHashes[strings.ToLower(event.Hash)]; isEd2k {
			torrents = ed2kFiles
		}
		if event.Kind == "torrent_finished" || event.Kind == "storage_moved" {
			completionSeen = true
		}
		w.dispatchEvent(now, event, torrents, ed2kHashes)
	}
	if completionSeen {
		// A finished transfer can leave libtorrent's peak arena resident;
		// release it now instead of waiting for the next allocation burst.
		TrimMemory()
	}
}

// dispatchEvent handles one event: an integrity check is logged, a comic goes
// to its own pipeline, everything else through HandleTorrentEvent and, for a
// completion, its follow-ups. Every event handled reaches the event log.
func (w *eventWorker) dispatchEvent(now time.Time, event models.TorrentEvent, torrents TorrentEngine, ed2kHashes map[string]struct{}) {
	publicEvent := event
	hash := event.Hash
	cfg := w.cfg
	if event.Kind == "torrent_checked" && w.logIntegrityCheck(torrents, event) {
		return
	}
	if comic, err := w.comics.Torrent(hash); err == nil && comic != nil {
		w.completeComic(event, comic)
		w.eventLog.Push(publicEvent)
		return
	}
	// A torrent already archived (completed with a recorded archive copy)
	// has been announced before: a repeated completion event, or a
	// re-process of a missing copy, must not notify a second time.
	alreadyAnnounced := false
	if event.Kind == "torrent_finished" || event.Kind == "storage_moved" {
		if _, sent := w.completionNotified[strings.ToLower(hash)]; sent {
			alreadyAnnounced = true
		} else if status, archived, err := w.db.TorrentStatusProcessed(hash); err == nil && status != nil && *status == "completed" &&
			archived != nil && strings.TrimSpace(*archived) != "" {
			alreadyAnnounced = true
		}
	}
	processed, handleErr := HandleTorrentEvent(cfg, torrents, w.db, w.moveRequests, w.postSeedMoves, w.storageMoveRetries, event, w.tmdb, w.notifier)
	isCompletion := event.Kind == "torrent_finished" || event.Kind == "storage_moved"
	if handleErr != nil && isCompletion && isTransientCompletionError(handleErr) {
		key := strings.ToLower(hash)
		retry := w.completionRetries[key]
		if retry.attempts < completionRetryMaxAttempts {
			retry.attempts++
			retry.next = now.Add(completionRetryDelay(retry.attempts))
			w.completionRetries[key] = retry
			logging.Warn("torrent completion failed with a transient error; will retry",
				"hash", hash, "name", event.Name, "attempt", retry.attempts,
				"max_attempts", completionRetryMaxAttempts,
				"retry_in", completionRetryDelay(retry.attempts).String(), "error", handleErr)
			w.eventLog.Push(publicEvent)
			return
		}
		logging.Warn("torrent completion still failing after retries; giving up",
			"hash", hash, "name", event.Name, "attempts", retry.attempts)
	}
	if isCompletion {
		delete(w.completionRetries, strings.ToLower(hash))
	}
	if handleErr != nil {
		restored, _ := w.db.RestoreUpgrade(hash)
		_ = w.db.MarkTorrentError(hash, handleErr.Error())
		// Completion errors are terminal for the persisted state; detach
		// the torrent so it cannot remain active forever. Keep its source
		// files in place for manual inspection.
		if isCompletion {
			if removed, err := torrents.Remove(hash, false); err != nil {
				logging.Warn("failed to detach torrent after completion error",
					"hash", hash, "name", event.Name, "error", err)
			} else if removed {
				_ = w.db.MarkTorrentRemovedAt(hash)
			}
		}
		_ = w.notifier.NotifyEvent("torrent_error", map[string]any{
			"hash":             hash,
			"name":             event.Name,
			"title":            event.Name,
			"error":            handleErr.Error(),
			"upgrade_restored": restored,
		})
		logging.Error(fmt.Sprintf("❌ «%s» finished downloading but could not be processed", event.Name), "hash", hash, "error", handleErr)
		processed = false
	}
	if processed && isCompletion {
		w.afterCompletion(cfg, torrents, event, ed2kHashes, alreadyAnnounced)
	}
	w.eventLog.Push(publicEvent)
}

// afterCompletion runs what follows a processed completion: the media library
// refresh, the eD2k history, the removal of a renamed single, the
// notification, the MediaInfo probe and the indexarr report.
func (w *eventWorker) afterCompletion(cfg *Config, torrents TorrentEngine, event models.TorrentEvent, ed2kHashes map[string]struct{}, alreadyAnnounced bool) {
	hash := event.Hash
	requestMediaLibraryRefresh(cfg, mediaRefreshFolder(w.db, hash))
	// A completed eD2k download has no seeding session to stay in: aMule
	// drops it from its queue (3.x) or keeps it only to share the file
	// (2.3). Record it as removed at once so it reaches the download
	// history, instead of waiting for the next reconciliation.
	if _, isEd2k := ed2kHashes[strings.ToLower(event.Hash)]; isEd2k {
		recordEd2kCompletion(w.db, event.Hash, event.Name)
	}
	// A completed single episode/movie is moved into the archive and
	// renamed, so the file is no longer at the path libtorrent tracks. It
	// can no longer seed and would re-download the release on the next
	// check (seen as a duplicate). Drop those torrents, but keep
	// no-rename/in-place completions seeding as before.
	//
	// Only when the user asked for automatic removal: with the setting
	// off the torrent is paused and stays listed as completed, and the
	// user clears it with "Pulisci completati".
	if cfg.Transfer.AutoRemoveCompleted {
		isPack := false
		if meta, err := w.db.TorrentMeta(event.Hash); err == nil && meta != nil {
			isPack = meta.Release.IsPack
		}
		_, isEd2k := ed2kHashes[strings.ToLower(event.Hash)]
		if isEd2k {
			// aMule keeps sharing the file from its incoming folder: only
			// the entry in its download list goes.
			if removed, err := torrents.Remove(event.Hash, false); err == nil && removed {
				logging.Debug("completed eD2k file taken off aMule's download list", "name", event.Name)
			}
		} else if !isPack {
			if _, err := os.Stat(CompletionPath(&event)); err != nil {
				if removed, err := torrents.Remove(event.Hash, false); err == nil && removed {
					_ = w.db.MarkTorrentRemovedAt(event.Hash)
					logging.Info(fmt.Sprintf("completed torrent removed: file renamed into the archive — «%s»", event.Name))
				}
			}
		}
	}
	completionMeta, _ := w.db.TorrentMeta(event.Hash)
	isPack := completionMeta != nil && completionMeta.Release.IsPack
	if !isPack {
		processed := bgAnnounceCompletion(w.db, w.notifier, event, completionMeta, alreadyAnnounced, w.completionNotified)
		// Ground-truth media inspection of the placed file. A missing
		// ffprobe just leaves the filename-derived quality in place.
		if completionMeta != nil {
			probePath := processed
			release := completionMeta.Release
			if info, probeErr := ProbeResult(probePath); probeErr != nil {
				logging.Warn("MediaInfo probe failed for completed file", "title", release.Title, "path", probePath, "error", probeErr)
			} else if err := w.db.SetMediaInfo(&release, &info); err != nil {
				logging.Warn("could not save MediaInfo for completed file", "title", release.Title, "path", probePath, "error", err)
			} else {
				logging.Debug("saved media details for completed file",
					"title", release.Title, "path", probePath, "resolution", info.Resolution(), "hdr", info.HDR, "bit_depth", info.BitDepth)
			}
		}
	}
	// The file is complete: tell every configured indexarr which
	// release arrived, so its Download tab can tell this grab from
	// one that was only handed over. Off the request path and
	// idempotent on both sides.
	network := ""
	title := event.Name
	if completionMeta != nil {
		network = completionMeta.Release.Network
		title = completionMeta.Release.Title
	}
	notifyIndexarrCompletion(cfg, event.Hash, indexarrProtocol(network, event.Hash), title, 0, time.Now())
}

// logIntegrityCheck logs the end of a re-check, as a warning only when it
// reveals a discrepancy. It reports true for the transient state that follows
// a move into the archive, which is not processed further.
func (w *eventWorker) logIntegrityCheck(torrents TorrentEngine, event models.TorrentEvent) bool {
	var found *models.TorrentView
	for _, torrent := range torrents.List() {
		if strings.EqualFold(torrent.Hash, event.Hash) {
			candidate := torrent
			found = &candidate
			break
		}
	}
	if found != nil {
		// A routine re-check of an in-progress download is normal and
		// must not spam the log. Surface it only when it reveals a
		// discrepancy: a torrent error, or data that the database
		// already considers completed but that is not actually
		// complete on disk.
		discrepancy := strings.TrimSpace(found.Error) != ""
		if status, statusErr := w.db.TorrentStatus(event.Hash); statusErr == nil && status != nil &&
			*status == "completed" && found.Progress < 99.99 {
			if archivePath, present := bgCompletedArchivePresent(w.db, event.Hash, found.TotalSize); present && strings.TrimSpace(found.Error) == "" {
				// After MoveStorage, libtorrent may emit torrent_checked while
				// its resumed session still reports paused/0%. The verified
				// archived payload is present, so this is not corruption.
				logging.Debug("integrity check reported a transient state after archive relocation",
					"name", event.Name, "path", archivePath, "state", found.State)
				return true
			}
			discrepancy = true
		}
		if discrepancy {
			logging.Warn("completed torrent needs integrity verification",
				"hash", event.Hash, "name", event.Name, "state", found.State,
				"progress", found.Progress, "checked_bytes", found.TotalDone, "total_bytes", found.TotalSize,
				"error", found.Error)
		} else {
			logging.Debug("torrent integrity check completed",
				"hash", event.Hash, "name", event.Name, "state", found.State,
				"progress", found.Progress, "checked_bytes", found.TotalDone, "total_bytes", found.TotalSize)
		}
	} else {
		logging.Debug("torrent integrity check completed; torrent is no longer in the session",
			"hash", event.Hash, "name", event.Name)
	}
	return false
}

// torrentPayloadComplete reports whether the engine currently sees the
// torrent at 100%, or has already dropped it from the active list.
func (w *eventWorker) torrentPayloadComplete(hash string) bool {
	if w.torrents == nil {
		return true
	}
	for _, torrent := range w.torrents.List() {
		if strings.EqualFold(torrent.Hash, hash) {
			return torrent.TotalSize <= 0 || torrent.Progress >= 99.99
		}
	}
	return true
}

// completeComic archives a finished comic torrent and notifies it.
func (w *eventWorker) completeComic(event models.TorrentEvent, comic *ComicTorrent) {
	hash := event.Hash
	// A comic torrent always carries the "Comic" tag, so it can be
	// filtered with the other downloads and routed by category.
	_ = w.db.SetTorrentTag(hash, "Comic")
	if event.Kind != "torrent_finished" && event.Kind != "storage_moved" {
		return
	}
	wasCompleted := comic.CompletedAt != nil && strings.TrimSpace(*comic.CompletedAt) != ""
	if event.Kind == "storage_moved" && !wasCompleted && !w.torrentPayloadComplete(hash) {
		return
	}
	if err := w.comics.CompleteTorrent(hash, event.SavePath); err != nil {
		_ = w.notifier.NotifyEvent("comic_error", map[string]any{
			"hash":  hash,
			"title": comic.Title,
			"error": err.Error(),
		})
		logging.Error(fmt.Sprintf("Could not save the completed comic «%s»", comic.Title), "error", err)
		return
	}
	_, _ = w.db.MarkTorrentCompletedUnarchived(hash, event.Name)
	if tevTorrentInTempOrRamdisk(w.cfg, w.db, hash, event.SavePath) {
		if !wasCompleted {
			logging.Info(fmt.Sprintf("🎉 Comic «%s» downloaded in %s (stays there while seeding)", comic.Title, event.SavePath))
		}
		return
	}
	wasArchived := comic.ProcessedPath != nil && strings.TrimSpace(*comic.ProcessedPath) != "" &&
		!tevTorrentInTempOrRamdisk(w.cfg, w.db, hash, *comic.ProcessedPath)
	if wasArchived {
		return
	}
	comicSize, _ := SizeOfPath(CompletionPath(&event))
	if err := w.notifier.NotifyEvent("comic_completed", map[string]any{
		"hash":       hash,
		"title":      comic.Title,
		"post_url":   comic.PostURL,
		"path":       event.SavePath,
		"size_bytes": comicSize,
		"method":     "torrent",
	}); err != nil {
		logging.Warn(fmt.Sprintf("Could not send the notification for the comic «%s»", comic.Title), "error", err)
	} else {
		logging.Debug("completion notification sent", "hash", hash, "title", comic.Title)
	}
	logging.Info(fmt.Sprintf("🎉 Comic «%s» downloaded and archived in %s", comic.Title, event.SavePath))
}

// completionRecoveryInterval is how often the worker looks for completed
// torrents whose completion event was lost. Transient completion retries
// (completionRetries, first backoff one minute) also go through this scan.
const completionRecoveryInterval = 30 * time.Second

// torrentMoveRestoreGrace is how long a restored storage move waits before it
// is checked again: the engine may still be loading its torrents right after a
// start, and a move whose torrent is not listed yet would be dropped.
const torrentMoveRestoreGrace = 60 * time.Second

// persistedMove is the saved part of a torrent's storage-move state, used to
// write only what changed since the last tick.
type persistedMove struct {
	hasRetry    bool
	destination string
	postSeed    bool
	attempts    uint8
	guard       bool
}

// bg_announceCompletion sends the torrent_completed notification for a
// finished single episode or movie, torrent or eD2k alike, and returns the
// path the file was placed at. A completion already announced is not sent
// again.
func bgAnnounceCompletion(db *Database, notifier *Notifier, event models.TorrentEvent, completionMeta *models.TorrentMeta, alreadyAnnounced bool, completionNotified map[string]struct{}) string {
	processedPath, err := db.TorrentProcessed(event.Hash)
	processed := event.SavePath
	if err == nil && processedPath != nil {
		processed = *processedPath
	}
	sizeBytes, _ := SizeOfPath(processed)
	title := event.Name
	if completionMeta != nil {
		title = completionMeta.Release.Title
	}
	// Download duration and average speed for the notification.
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
	var kindValue any
	var seriesValue any
	var seasonValue any
	var episodeValue any
	if completionMeta != nil {
		kindValue = completionMeta.Release.Kind
		if completionMeta.Release.Series != nil {
			seriesValue = *completionMeta.Release.Series
		}
		if completionMeta.Release.Season != nil {
			seasonValue = *completionMeta.Release.Season
		}
		if completionMeta.Release.Episode != nil {
			episodeValue = *completionMeta.Release.Episode
		}
	}
	var replacedTitleValue any
	if replacedName, ok := db.UpgradeReplacedInfo(event.Hash); ok {
		replacedTitleValue = replacedName
	}
	if alreadyAnnounced {
		logging.Debug("completion already announced; notification skipped", "hash", event.Hash, "kind", event.Kind)
	} else {
		completionNotified[strings.ToLower(event.Hash)] = struct{}{}
		if err := notifier.NotifyEvent("torrent_completed", map[string]any{
			"hash":              event.Hash,
			"name":              event.Name,
			"title":             title,
			"kind":              kindValue,
			"series":            seriesValue,
			"season":            seasonValue,
			"episode":           episodeValue,
			"path":              processed,
			"size_bytes":        sizeBytes,
			"duration_seconds":  durationSeconds,
			"average_speed_bps": averageSpeedBps,
			"replaced_title":    replacedTitleValue,
		}); err != nil {
			logging.Warn("completion notification failed", "hash", event.Hash, "event", "torrent_completed", "title", title, "error", err)
		} else {
			logging.Debug("completion notification sent", "hash", event.Hash, "event", "torrent_completed", "title", title)
		}
	}
	return processed
}

// recordEd2kCompletion marks a completed eD2k download as removed from the
// transfer queue. aMule has no seeding session to keep it in, and the download
// history lists rows with removed_at set: without this the completion only
// reached the history at the next reconciliation.
func recordEd2kCompletion(db *Database, hash, name string) {
	if db == nil || strings.TrimSpace(hash) == "" {
		return
	}
	if err := db.MarkTorrentRemovedAt(hash); err != nil {
		logging.Warn("cannot record the completed eD2k download as removed",
			"hash", hash, "name", name, "error", err.Error())
	}
}

// restoreTorrentMoves loads the saved storage moves into the worker maps and
// returns what is persisted. No move is running after a restart, so every
// restored retry is marked in flight with a short grace: RetryStorageMoves then
// clears it if the torrent already sits in its destination, or issues the move
// again. A post-seed protection without its retry is stale and is dropped.
func restoreTorrentMoves(torrents TorrentSession, db *Database, retries map[string]StorageMoveRetry, postSeedMoves map[string]struct{}, now time.Time) map[string]persistedMove {
	persisted := map[string]persistedMove{}
	saved, err := db.LoadTorrentMoves()
	if err != nil {
		logging.Warn("could not restore pending storage moves", "error", err)
		return persisted
	}
	for hash, state := range saved {
		entry := persistedMove{guard: state.PostSeedGuard}
		if state.Retry != nil {
			entry.hasRetry = true
			entry.destination = state.Retry.destination
			entry.postSeed = state.Retry.postSeed
			entry.attempts = state.Retry.attempts
		}
		persisted[hash] = entry
		if state.Retry == nil {
			continue
		}
		retry := *state.Retry
		retry.inFlight = true
		retry.nextAttempt = now.Add(torrentMoveRestoreGrace)
		retries[hash] = retry
		if state.PostSeedGuard {
			postSeedMoves[hash] = struct{}{}
		}
	}
	// A relocation that failed while Gextto was stopped produced no event
	// and no retry entry: its torrent sits in the engine's error state,
	// stopped by the failed move. Resume it in place, like a failed move
	// handled live; a torrent with a restored retry is left to that.
	if torrents != nil {
		resumed := 0
		for _, view := range torrents.List() {
			if view.State != "error" || !strings.HasPrefix(view.Error, "move failed") {
				continue
			}
			if _, hasRetry := retries[strings.ToLower(view.Hash)]; hasRetry {
				continue
			}
			ok, err := torrents.Resume(view.Hash)
			if err != nil {
				logging.Debug("could not resume a torrent whose move failed before the restart",
					"hash", view.Hash, "name", view.Name, "error", err)
				continue
			}
			if ok {
				resumed++
			}
		}
		if resumed > 0 {
			logging.Info(fmt.Sprintf("▶️ %s resumed where it is: moving the files failed before the restart",
				countLabel(resumed, "download is", "downloads are")))
		}
	}
	if len(saved) > 0 {
		names := bgRestoredTorrentNames(torrents, db, bgTorrentHashes(saved))
		logging.Info(fmt.Sprintf("📦 %s still to be moved after the restart: %s",
			countLabel(len(saved), "download is", "downloads are"), bgRestoredTorrentNamesLine(names, 8)))
	}
	return persisted
}

// syncTorrentMoves writes the storage-move state that changed since the last
// call. The worker maps stay the working copy; the database only mirrors them.
func syncTorrentMoves(db *Database, persisted map[string]persistedMove, retries map[string]StorageMoveRetry, postSeedMoves map[string]struct{}) {
	current := make(map[string]persistedMove, len(retries)+len(postSeedMoves))
	for hash, retry := range retries {
		key := strings.ToLower(hash)
		entry := current[key]
		entry.hasRetry = true
		entry.destination = retry.destination
		entry.postSeed = retry.postSeed
		entry.attempts = retry.attempts
		current[key] = entry
	}
	for hash := range postSeedMoves {
		key := strings.ToLower(hash)
		entry := current[key]
		entry.guard = true
		current[key] = entry
	}
	save := func(hash string, entry persistedMove) bool {
		state := TorrentMoveState{PostSeedGuard: entry.guard}
		if entry.hasRetry {
			state.Retry = &StorageMoveRetry{destination: entry.destination, postSeed: entry.postSeed, attempts: entry.attempts}
		}
		if err := db.SaveTorrentMove(hash, state); err != nil {
			logging.Warn("could not save storage move state", "hash", hash, "error", err)
			return false
		}
		return true
	}
	for hash, entry := range current {
		if previous, ok := persisted[hash]; ok && previous == entry {
			continue
		}
		if save(hash, entry) {
			persisted[hash] = entry
		}
	}
	for hash := range persisted {
		if _, ok := current[hash]; ok {
			continue
		}
		if save(hash, persistedMove{}) {
			delete(persisted, hash)
		}
	}
}

// ---------------------------------------------------------------------------
// speed-limit policy helpers (current_speed_limits / scheduled_speed_limits)
// ---------------------------------------------------------------------------

type bgSpeedPair struct {
	download int64
	upload   int64
	source   string
}

func bgCurrentSpeedLimits(cfg *Config) (int64, int64) {
	return currentSpeedLimits(cfg)
}

// bg_speedJumped reports a change of at least 10 % of the previous value. A
// move from or to "unlimited" (0) is always worth a line: it is a policy
// change, not a small step of the controller.
func bgSpeedJumped(prev, next int64) bool {
	if prev == next {
		return false
	}
	if prev <= 0 || next <= 0 {
		return true
	}
	diff := next - prev
	if diff < 0 {
		diff = -diff
	}
	return diff*10 >= prev
}

// bg_speedPct is the absolute change in percent, rounded down.
func bgSpeedPct(prev, next int64) int64 {
	if prev <= 0 {
		return 100
	}
	diff := next - prev
	if diff < 0 {
		diff = -diff
	}
	return diff * 100 / prev
}

// bg_adoptFirstCap reports whether the guard wrote the session's first-cap
// line after the last line the periodic speed logger printed. Adopting it as
// the last line avoids printing the same numbers twice: the guard logs the cap
// at once, with the ping, and the periodic line used to repeat it (reading
// "from unlimited") at its next tick.
func bgAdoptFirstCap(lastLog, guardLog time.Time) (time.Time, bool) {
	if guardLog.IsZero() || !guardLog.After(lastLog) {
		return lastLog, false
	}
	return guardLog, true
}

// bg_speedWorthLogging also considers the trend: a move of at least 10 % is
// logged when it continues the previous direction, but a reversal is logged
// only if it is large (20 %). Otherwise a controller oscillating around a
// value would print a line every minute.
func bgSpeedWorthLogging(prevLogged, current, prevApplied int64) bool {
	if !bgSpeedJumped(prevLogged, current) {
		return false
	}
	if prevLogged <= 0 || current <= 0 || prevApplied <= 0 {
		return true
	}
	dir := func(from, to int64) int {
		switch {
		case to > from:
			return 1
		case to < from:
			return -1
		default:
			return 0
		}
	}
	currentDir := dir(prevApplied, current)
	previousDir := dir(prevLogged, prevApplied)
	if currentDir == 0 || previousDir == 0 || currentDir == previousDir {
		return true
	}
	return bgSpeedPct(prevLogged, current) >= 20
}

// renameFilesPresentText notes the episodes whose file is not on disk, which a
// rename cannot touch; nothing when every file is there.
func renameFilesPresentText(present, considered int) string {
	if missing := considered - present; missing > 0 {
		return fmt.Sprintf(" (%s without a file on disk)", countLabel(missing, "episode", "episodes"))
	}
	return ""
}

// archiveRenameBusyText puts the reason a rename waits into a sentence.
func archiveRenameBusyText(reason string) string {
	switch reason {
	case archiveHoldCopy:
		return "a download of this series is being copied into the library"
	case archiveHoldAudioCleanup:
		return "the audio cleanup of the library is working on a file of this series"
	case "rename already in progress":
		return "another rename of this series is already running"
	default:
		return reason
	}
}

// bg_autotuneDigestEvery is how often the Autotune steps are summed up in the
// info log.
const bgAutotuneDigestEvery = 15 * time.Minute

// bg_autotuneDigest gathers the Autotune steps between two info lines: the
// range of the caps and how many steps there were. A mode change is reported at
// once unless an Autotune line was written less than bg_autotuneDigestEvery
// ago (the guard flips between free and control every few minutes on a busy
// line); everything else becomes one line every bg_autotuneDigestEvery.
type bgAutotuneDigest struct {
	mode             string
	since            time.Time
	lastInfo         time.Time
	steps            int
	minDown, maxDown int64
	minUp, maxUp     int64
}

// add records one step and reports whether it must be logged at info level
// (the first step, or a new mode after a quiet window).
func (g *bgAutotuneDigest) add(now time.Time, down, up int64, mode string) bool {
	if g.since.IsZero() || (mode != g.mode && now.Sub(g.lastInfo) >= bgAutotuneDigestEvery) {
		g.mode = mode
		g.since, g.lastInfo, g.steps = now, now, 0
		g.minDown, g.maxDown, g.minUp, g.maxUp = down, down, up, up
		return true
	}
	g.mode = mode
	if g.steps == 0 {
		g.minDown, g.maxDown, g.minUp, g.maxUp = down, down, up, up
	}
	g.steps++
	g.minDown, g.maxDown = bgLimitMin(g.minDown, down), bgLimitMax(g.maxDown, down)
	g.minUp, g.maxUp = bgLimitMin(g.minUp, up), bgLimitMax(g.maxUp, up)
	return false
}

// summary returns the digest line when it is due and there were steps since
// the last one, and starts a new window.
func (g *bgAutotuneDigest) summary(now time.Time, down, up int64) (string, bool) {
	if g.steps == 0 || now.Sub(g.since) < bgAutotuneDigestEvery {
		return "", false
	}
	elapsed := logging.HumanDuration(int64(now.Sub(g.since).Seconds()))
	steps := g.steps
	g.since, g.lastInfo, g.steps = now, now, 0
	if down <= 0 && up <= 0 && g.minDown <= 0 && g.maxDown <= 0 && g.minUp <= 0 && g.maxUp <= 0 {
		return fmt.Sprintf("🎚️ Autotune (last %s): %s, no speed limit the whole time.",
			elapsed, countLabel(steps, "adjustment", "adjustments")), true
	}
	return fmt.Sprintf("🎚️ Autotune (last %s): %s. Download %s, upload %s; now %s.",
		elapsed, countLabel(steps, "adjustment", "adjustments"),
		bgLimitRange(g.minDown, g.maxDown), bgLimitRange(g.minUp, g.maxUp),
		speedPairText(down, up)), true
}

// bg_limitMin/bg_limitMax order speed limits where 0 (or less) is unlimited,
// the highest.
func bgLimitMin(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func bgLimitMax(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > b {
		return a
	}
	return b
}

// bg_limitRange renders "128 KB/s–1.0 MB/s", "up to unlimited" or a single
// value, in the unit a person reads.
func bgLimitRange(lo, hi int64) string {
	if lo <= 0 && hi <= 0 {
		return "unlimited"
	}
	if lo == hi {
		return speedLimitText(lo)
	}
	if hi <= 0 {
		return speedLimitText(lo) + "–unlimited"
	}
	if lo >= 1024 && hi >= 1024 {
		return fmt.Sprintf("%.1f–%.1f MB/s", float64(lo)/1024, float64(hi)/1024)
	}
	return speedLimitText(lo) + "–" + speedLimitText(hi)
}

// bg_speedDeltaText renders the change against the previously logged value.
func bgSpeedDeltaText(prev, next int64) string {
	switch {
	case prev == next:
		return "="
	case prev <= 0:
		return "from unlimited"
	case next <= 0:
		return "to unlimited"
	case next > prev:
		return fmt.Sprintf("+%d%%", bgSpeedPct(prev, next))
	default:
		return fmt.Sprintf("-%d%%", bgSpeedPct(prev, next))
	}
}

// bg_speedMaxText renders the maximum of the policy in force, not the highest
// number ever configured. An Auto window has no numeric user cap (the
// controller is the cap; its internal ceiling is 100 MB/s), and an unlimited
// policy has none either: both say "no line max". Showing the inactive
// schedule's 8000 next to a 14166 KiB/s cap would be a contradiction.
func bgSpeedMaxText(cfg *Config) string {
	_, _, source := speedPolicy(cfg)
	if !speedSourceIsAuto(source) {
		// The line already names the limits in force; repeating them as a
		// "maximum" would just say the same number twice.
		return ""
	}
	if ld, lu := latencyGuardLineMaxKib(cfg); ld > 0 || lu > 0 {
		return "line max " + bgSpeedPairText(ld, lu)
	}
	return "no line max"
}

// bg_speedPairText renders a download/upload pair in the unit a person reads.
func bgSpeedPairText(down, up int64) string {
	switch {
	case down > 0 && up > 0:
		return speedLimitText(down) + " down, " + speedLimitText(up) + " up"
	case down > 0:
		return speedLimitText(down) + " down, upload unlimited"
	default:
		return "download unlimited, " + speedLimitText(up) + " up"
	}
}

// bgDownloading reports whether any torrent is receiving data right now, with
// the same rates the Downloads page shows. The speed and autotune lines are
// worth a line only while something downloads: with only seeding, or in an
// idle session, they would explain a speed nobody is using.
func bgDownloading(torrents TorrentSession) bool {
	for _, view := range SessionSnapshot(torrents) {
		if view.DownloadRate > 0 {
			return true
		}
	}
	return false
}

// bg_pingText renders the latency measured by the guard next to the speed, or
// nothing when the probe has not measured it yet.
func bgPingText(st latencyGuardStatus) string {
	if st.LatencyMs <= 0 {
		return ""
	}
	if st.BaselineMs > 0 {
		return fmt.Sprintf("ping %d ms (baseline %d ms)", st.LatencyMs, st.BaselineMs)
	}
	return fmt.Sprintf("ping %d ms", st.LatencyMs)
}

// bg_speedStatusText is the one line that says which limits are in force and
// why. The internal mode names stay out of it.
func bgSpeedStatusText(down, up int64, label, maxText, ping string) string {
	line := "🚦 Speed: " + speedPairText(down, up)
	if label != "" {
		line += " (" + label + ")"
	}
	return line + bgSpeedDetailSuffix(maxText, ping)
}

// bg_autotuneStepText is one Autotune adjustment: the limits now in force and
// the change, without repeating "unlimited" twice.
func bgAutotuneStepText(down, up int64, changes []string, maxText, ping string) string {
	step := "🎚️ Autotune: " + speedPairText(down, up)
	// "no limit" is already the new state: a "to unlimited" change would say
	// it again, and when both sides are unlimited there is nothing to add.
	if down > 0 || up > 0 {
		kept := make([]string, 0, len(changes))
		for _, change := range changes {
			if !strings.HasSuffix(change, "to unlimited") {
				kept = append(kept, change)
			}
		}
		if len(kept) > 0 {
			step += " · " + strings.Join(kept, ", ")
		}
	}
	return step + bgSpeedDetailSuffix(maxText, ping)
}

// bg_speedDetailSuffix adds the line maximum and the measured ping, omitting
// the ones that carry no information ("no line max", no measurement).
func bgSpeedDetailSuffix(maxText, ping string) string {
	details := make([]string, 0, 2)
	if maxText != "" && maxText != "no line max" {
		details = append(details, maxText)
	}
	if ping != "" {
		details = append(details, ping)
	}
	if len(details) == 0 {
		return ""
	}
	return " · " + strings.Join(details, " · ")
}

func bgResidentKB() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * 4
}

// ---------------------------------------------------------------------------
// optimize_worker
// ---------------------------------------------------------------------------

// optimizeWorker implements `optimize_worker`: it re-asserts the engine's own
// optimization (cache sized from the RAM, queue policy) every period.
func optimizeWorker(state *AppState) {
	const optimizePeriod = 15 * time.Minute
	for {
		if !state.SleepBackground(optimizePeriod) {
			return
		}
		// gx-torrent owns its cache sizing: the daemon keeps it automatic
		// (1/32 read, 1/16 write of the RAM). Re-assert the policy periodically
		// so a machine/RAM change or a settings edit is re-applied; this is the
		// gx-torrent continuous optimization and is always on. qBittorrent owns
		// its own cache, tuned by the managed runtime.
		if gx, ok := state.activeEngine().(*gxTorrentEngine); ok {
			if _, err := gx.ApplyOptimization(latestConfig(state)); err != nil {
				logging.Debug("gx-torrent continuous optimization failed", "error", err.Error())
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ipfilter_refresh_worker
// ---------------------------------------------------------------------------

// ipFilterRefreshInterval is how often the configured IP filter is downloaded
// again and reloaded while the daemon stays up. The refresh at service boot is
// separate and reuses the cached file when it is younger than 24h.
const ipFilterRefreshInterval = 24 * time.Hour

// ipFilterRefreshWorker keeps the IP filter fresh on a long-running daemon:
// once a day it re-downloads the configured list (when it is a URL) and
// reloads it into the active engine, so a stale blocklist does not survive for
// months. A backend without IP filter support is skipped.
func ipFilterRefreshWorker(state *AppState) {
	for {
		if !state.SleepBackground(ipFilterRefreshInterval) {
			return
		}
		cfg := latestConfig(state)
		if cfg == nil || strings.TrimSpace(cfg.Transfer.IpFilterPath) == "" {
			continue
		}
		if _, ok := state.activeEngine().(interface {
			LoadIPFilter(path string) (int, error)
		}); !ok {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		rules, path, err := applyIPFilter(ctx, state)
		cancel()
		if err != nil {
			logging.Warn("IP filter refresh failed", "error", err.Error())
			continue
		}
		logging.Info(fmt.Sprintf("🛡️ IP filter refreshed: %s from %s", countLabel(rules, "rule", "rules"), path))
	}
}

// ---------------------------------------------------------------------------
// db_checkpoint_worker
// ---------------------------------------------------------------------------

// dbCheckpointWorker truncates the WALs periodically so heavy writes (archive
// FTS batches, housekeeping deletes, episode updates) do not leave a
// multi-hundred-MB `-wal` file between restarts.
func dbCheckpointWorker(state *AppState) {
	for {
		if !state.SleepBackground(15 * time.Minute) {
			return
		}
		// Periodic housekeeping also returns any freed heap to the OS.
		TrimMemory()
		db := state.db
		archive := state.archive
		comics := state.comics
		i18n := state.i18n
		if db != nil {
			_ = db.Checkpoint()
		}
		if archive != nil {
			_ = archive.Checkpoint()
		}
		if comics != nil {
			_ = comics.Checkpoint()
		}
		if i18n != nil {
			_ = i18n.Checkpoint()
		}
	}
}

// ---------------------------------------------------------------------------
// temp_cleanup_worker
// ---------------------------------------------------------------------------

// bg_dirHasFiles reports whether the directory contains at least one file (also
// in subdirectories).
func bgDirHasFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			if bgDirHasFiles(path) {
				return true
			}
		} else {
			return true
		}
	}
	return false
}

// bg_cleanupEmptyTempDirs removes the EMPTY directories left in
// `libtorrent_temp_dir` (leftovers of completed or removed downloads). It skips
// active torrent directories and too-recent ones, so a just-started download is
// not disturbed.
func bgCleanupEmptyTempDirs(cfg *Config, torrents TorrentSession) {
	if cfg.DownloadTempDir == nil {
		return
	}
	temp := *cfg.DownloadTempDir
	live := torrents.List()
	active := map[string]struct{}{}
	activePaths := make([]string, 0, len(live))
	for _, torrent := range live {
		active[torrent.Name] = struct{}{}
		activePaths = append(activePaths, torrent.SavePath)
	}
	entries, err := os.ReadDir(temp)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(temp, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			continue
		}
		name := entry.Name()
		if _, ok := active[name]; ok {
			continue
		}
		activeChild := false
		for _, activePath := range activePaths {
			if pathStartsWith(activePath, path) {
				activeChild = true
				break
			}
		}
		if activeChild {
			continue
		}
		if bgDirHasFiles(path) {
			continue
		}
		// Only if it has been there for at least an hour: avoid removing the
		// directory of a download just created and not yet populated.
		if time.Since(info.ModTime()) < time.Hour {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			logging.Debug("could not remove empty temp folder", "dir", path, "error", err)
		} else {
			logging.Info(fmt.Sprintf("🧹 Removed the empty temporary folder %s", path))
		}
	}
}

// tempCleanupWorker periodically cleans empty folders and stale temporary copy
// files left behind by crashes or aborted transfers.
func tempCleanupWorker(state *AppState) {
	const cleanupPeriod = 30 * time.Minute
	// Run initial sweep 60s after startup to clean remnants from previous runs
	if !state.SleepBackground(60 * time.Second) {
		return
	}
	cfg := latestConfig(state)
	bgCleanupEmptyTempDirs(cfg, state.activeEngine())
	SweepStaleTempFiles(cfg)
	trashOrphanedTempData(cfg, state.activeEngine(), state.db, time.Now())

	for {
		if !state.SleepBackground(cleanupPeriod) {
			return
		}
		cfg := latestConfig(state)
		bgCleanupEmptyTempDirs(cfg, state.activeEngine())
		SweepStaleTempFiles(cfg)
		trashOrphanedTempData(cfg, state.activeEngine(), state.db, time.Now())
	}
}

// ---------------------------------------------------------------------------
// housekeeping_worker
// ---------------------------------------------------------------------------

// housekeepingWorker runs the periodic data hygiene (bounded tables + database
// compaction). The first pass is delayed so startup stays fast; the interval is
// configurable (`housekeeping_interval_hours`, 0/disabled via
// `housekeeping_enabled`).
func housekeepingWorker(state *AppState) {
	// The last run is remembered across restarts: a restart (an update) must
	// not trigger the cleanup again, it runs once per interval.
	if !state.SleepBackground(housekeepingFirstDelay(latestConfig(state), time.Now())) {
		return
	}
	for {
		cfg := latestConfig(state)
		if err := SaveSetting(cfg.DataDir, "housekeeping_last_run", strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
			logging.Debug("cannot record the housekeeping run", "error", err)
		}
		enabled := true
		if value, ok := cfg.Settings[settingHousekeepingEnabled]; ok {
			enabled = settingTruthy(value)
		}
		if enabled {
			if report, ok := runHousekeeping(state); ok && report != nil {
				if summary := housekeepingSummary(report, HousekeepingParams{}.FromSettings(cfg.Settings)); summary != "" {
					logging.Info("🧹 Routine cleanup removed " + summary)
				}
				logging.Debug("housekeeping completed",
					"cycles", report.OldCyclesRemoved,
					"torrents", report.StaleTorrentsRemoved,
					"seen", report.SeenRemoved,
					"gap_logs", report.GapLogsRemoved,
					"providers", report.StaleProvidersRemoved,
					"staged_torrents", report.StagedTorrentsRemoved,
				)
			}
		}
		// The release archive has its own retention setting; it is independent
		// of the technical housekeeping above, so it runs on the same cadence
		// even when that switch is off. It never touches downloaded files, the
		// library or the download history: only the searchable catalogue rows.
		if _, err := applyArchiveRetention(cfg, state.archive); err != nil {
			logging.Warn("⚠️ The release archive cleanup failed", "error", err)
		}
		if !state.SleepBackground(housekeepingInterval(cfg)) {
			return
		}
	}
}

// housekeepingInterval is `housekeeping_interval_hours` (default 24, 1–720).
func housekeepingInterval(cfg *Config) time.Duration {
	hours := int64(24)
	if value, ok := cfg.Settings[settingHousekeepingIntervalHours]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			hours = parsed
		}
	}
	if hours < 1 {
		hours = 1
	}
	if hours > 24*30 {
		hours = 24 * 30
	}
	return time.Duration(hours) * time.Hour
}

// housekeepingFirstDelay waits at least 10 minutes after the start, and until
// one interval has passed since the last run recorded before the restart.
func housekeepingFirstDelay(cfg *Config, now time.Time) time.Duration {
	delay := 10 * time.Minute
	if last, err := strconv.ParseInt(strings.TrimSpace(cfg.Settings["housekeeping_last_run"]), 10, 64); err == nil && last > 0 {
		if due := time.Unix(last, 0).Add(housekeepingInterval(cfg)).Sub(now); due > delay {
			delay = due
		}
	}
	return delay
}

// ---------------------------------------------------------------------------
// watched_folders_worker
// ---------------------------------------------------------------------------

type bgWatchedSignature struct {
	length   uint64
	modified uint64
}

type bgWatchedKey struct {
	path     string
	length   uint64
	modified uint64
}

type bgWatchedFailure struct {
	attempts  int
	nextRetry time.Time
	signature bgWatchedSignature
}

// watchedRecordAddOutcome records the outcome of adding one watched file:
// a failure schedules its bounded backoff, an already-in-session result and
// a successful add both mark the file processed (so it is not re-added on
// every poll) and consume it, with the log line saying which happened.
func watchedRecordAddOutcome(folder WatchedFolder, path, pathKey string, key bgWatchedKey, signature bgWatchedSignature, result bool, addErr error, now time.Time, processed map[bgWatchedKey]struct{}, failures map[string]bgWatchedFailure) {
	if addErr != nil {
		attempts := 0
		if failure, ok := failures[pathKey]; ok {
			attempts = failure.attempts
		}
		attempts++
		shift := attempts - 1
		if shift > 7 {
			shift = 7
		}
		if shift < 0 {
			shift = 0
		}
		backoff := time.Duration(uint64(15)*(uint64(1)<<uint(shift))) * time.Second
		if backoff > 30*time.Minute {
			backoff = 30 * time.Minute
		}
		failures[pathKey] = bgWatchedFailure{
			attempts:  attempts,
			nextRetry: now.Add(backoff),
			signature: signature,
		}
		logging.Warn("watched folder: could not add torrent; retry scheduled",
			"file", path, "error", addErr, "attempts", attempts, "retry_in_secs", uint64(backoff/time.Second))
		return
	}
	if !result {
		// A nil error with a false result means the torrent is
		// already in the session (a refused session reports an
		// error instead, and dry-run never reaches this loop):
		// mark the file processed so it is not re-added every
		// poll, and consume it like an imported one.
		delete(failures, pathKey)
		processed[key] = struct{}{}
		if folder.DeleteAfter {
			if err := os.Remove(path); err != nil {
				logging.Warn("watched folder: could not remove imported file", "file", path, "error", err)
			}
		} else if err := Consume(path, false); err != nil {
			logging.Warn("watched folder: could not mark imported file", "file", path, "error", err)
		}
		logging.Info("📥 watched folder: torrent already in the session", "file", path, "folder", folder.Path)
		return
	}
	delete(failures, pathKey)
	processed[key] = struct{}{}
	if folder.DeleteAfter {
		if err := os.Remove(path); err != nil {
			logging.Warn("watched folder: could not remove imported file", "file", path, "error", err)
		}
	} else if err := Consume(path, false); err != nil {
		logging.Warn("watched folder: could not mark imported file", "file", path, "error", err)
	}
	logging.Info("📥 watched folder: torrent added", "file", path, "folder", folder.Path)
}

// trimWatchedMap evicts entries one at a time until the map is within the
// limit, keeping the remaining entries (and their processed state) instead of
// forgetting everything at once.
func trimWatchedMap[K comparable, V any](entries map[K]V, limit int) {
	if limit < 0 {
		return
	}
	for len(entries) > limit {
		for key := range entries {
			delete(entries, key)
			break
		}
	}
}

// watchedFoldersWorker polls the configured watched folders and adds dropped
// `.torrent`/`.magnet` files, mirroring qBittorrent's "watched folders". Files
// that cannot be added are retried indefinitely with a bounded exponential
// backoff.
func watchedFoldersWorker(state *AppState) {
	const period = 15 * time.Second
	processed := map[bgWatchedKey]struct{}{}
	oversizedWatched := map[string]struct{}{}
	observed := map[string]bgWatchedSignature{}
	failures := map[string]bgWatchedFailure{}
	for {
		if !state.SleepBackground(period) {
			return
		}
		now := time.Now()
		cfg := latestConfig(state)
		if cfg.DryRun {
			continue
		}
		folders := LoadWatchedFolders(cfg.Settings)
		for _, folder := range folders {
			if !folder.Enabled {
				continue
			}
			for _, path := range ScanFolder(folder) {
				info, err := os.Stat(path)
				if err != nil {
					continue
				}
				pathKey := path
				// A .torrent/.magnet is a few kilobytes: never load an oversized
				// file dropped by mistake into memory.
				if info.Size() > maxWatchedFileBytes {
					if _, warned := oversizedWatched[pathKey]; !warned {
						oversizedWatched[pathKey] = struct{}{}
						logging.Warn("watched folder file too large; ignored",
							"path", pathKey, "size", info.Size(), "max", maxWatchedFileBytes)
					}
					continue
				}
				length := uint64(info.Size())
				modified := uint64(0)
				if nanos := info.ModTime().UnixNano(); nanos > 0 {
					modified = uint64(nanos)
				}
				signature := bgWatchedSignature{length: length, modified: modified}
				// A producer may copy a .torrent/.magnet directly into the watched
				// directory. Require two identical observations so we never parse a
				// half-written file.
				if previous, ok := observed[pathKey]; !ok || previous != signature {
					observed[pathKey] = signature
					continue
				}
				if failure, ok := failures[pathKey]; ok {
					if failure.signature != signature {
						delete(failures, pathKey)
					} else if now.Before(failure.nextRetry) {
						continue
					}
				}
				key := bgWatchedKey{path: pathKey, length: length, modified: modified}
				if _, ok := processed[key]; ok {
					continue
				}
				var result bool
				var addErr error
				if strings.HasSuffix(strings.ToLower(pathKey), ".magnet") {
					if magnet := MagnetFromFile(path); magnet != nil {
						result, addErr = state.activeEngine().AddWithPath(*magnet, cfg, nil)
					} else {
						addErr = fmt.Errorf("no magnet URI in %s", path)
					}
				} else {
					result, addErr = state.activeEngine().AddFileWithPath(path, cfg, nil)
				}
				watchedRecordAddOutcome(folder, path, pathKey, key, signature, result, addErr, now, processed, failures)
			}
		}
		// Evict one entry at a time instead of clearing a whole map: a
		// wholesale clear forgot every processed file at once and re-added
		// them all in a burst on the next poll.
		trimWatchedMap(processed, 4096)
		trimWatchedMap(failures, 4096)
		trimWatchedMap(observed, 4096)
		trimWatchedMap(oversizedWatched, 4096)
	}
}

// ---------------------------------------------------------------------------
// cycle_worker
// ---------------------------------------------------------------------------

// formatScheduledCycleTime says when a cycle is due, relative to today.
func formatScheduledCycleTime(now, due time.Time) string {
	location := due.Location()
	now = now.In(location)
	if now.Year() == due.Year() && now.Month() == due.Month() && now.Day() == due.Day() {
		return "at " + due.Format("15:04")
	}
	tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, location)
	if due.Year() == tomorrow.Year() && due.Month() == tomorrow.Month() && due.Day() == tomorrow.Day() {
		return "tomorrow at " + due.Format("15:04")
	}
	return "on " + due.Format("02/01 at 15:04")
}

// resumedCycleDue is when the first cycle after a start runs: the previous
// cycle's start plus the interval, when that is still in the future. ok is
// false when the cycle runs at once (no previous cycle, interval elapsed) or
// the automatic cycle is off.
func resumedCycleDue(active bool, refreshSecs uint64, lastAt time.Time, haveLast bool, now time.Time) (time.Time, bool) {
	if !active || !haveLast {
		return time.Time{}, false
	}
	if refreshSecs < 1 {
		refreshSecs = 1
	}
	due := lastAt.Add(durationFromSeconds(refreshSecs))
	if !due.After(now) {
		return time.Time{}, false
	}
	return due, true
}

// nextSearchNote is the start line's "next search" part.
func nextSearchNote(now, due time.Time) string {
	return fmt.Sprintf("next search %s (in %s)", formatScheduledCycleTime(now, due.Local()), logDuration(due.Sub(now)))
}

// cycleWorker runs the scheduled scrape/cycle loop and, every
// `rename_verify_interval` hours, performs the archive rename repair.
func cycleWorker(state *AppState) {
	// Cancelled on shutdown so a cycle in progress releases the torrent engine
	// before the daemon tears it down.
	ctx, cancel := state.BackgroundContext()
	defer cancel()
	lastRenameCheck := time.Now().Add(-6 * time.Hour)
	// Guards against overlapping archive repairs (they can be slow on NFS).
	var renameRepairRunning atomic.Bool
	// lastRenameAllGood is when the "all episodes correctly named" line was
	// last logged (unix seconds): at most once a day when nothing changes.
	var lastRenameAllGood atomic.Int64
	var lastInactiveLog *time.Time
	firstRun := true
	for {
		loaded, err := LoadConfig(state.config_path)
		if err != nil {
			logging.Error("scheduled config reload failed", "error", err)
			if !state.SleepBackground(60 * time.Second) {
				return
			}
			continue
		}
		cfg := loaded
		if state.dryRunForced {
			cfg.DryRun = true
		}
		refresh := cfg.RefreshSecs
		if refresh < 1 {
			refresh = 1
		}
		if firstRun {
			firstRun = false
			// Resume the persisted schedule: a restart must not trigger an
			// immediate full scrape when the previous cycle is still within the
			// configured interval.
			if cfg.Active {
				if lastAt, ok := state.db.LastCycleAt(); ok {
					due := lastAt.Add(durationFromSeconds(refresh))
					if remaining := time.Until(due); remaining > 0 {
						// The start line already says it when it knew the same
						// time: a restart reads as one line, not two.
						if announced := state.announcedNextSearch.Load(); announced != due.Unix() {
							logging.Info(fmt.Sprintf("⏰ Next search %s (in %s)",
								formatScheduledCycleTime(time.Now(), due.Local()), logDuration(remaining)))
						}
						for {
							remaining = time.Until(due)
							if remaining <= 0 {
								break
							}
							chunk := 60 * time.Second
							if remaining < chunk {
								chunk = remaining
							}
							if !state.SleepBackground(chunk) {
								return
							}
							if reloaded, err := LoadConfig(state.config_path); err == nil && !reloaded.Active {
								// Carry the reloaded inactive state out of the delay. Without
								// this assignment the stale `cfg.Active` below could still
								// launch exactly one unwanted scheduled cycle.
								cfg = reloaded
								if state.dryRunForced {
									cfg.DryRun = true
								}
								break
							}
						}
					}
				}
			}
		}
		if cfg.Active && !state.stopping() {
			state.cycle_lock.Lock()
			// Publish the start time immediately (see the manual path).
			startedAt := time.Now().UTC()
			state.last_cycle.Set(models.CycleStats{LastStartedAt: &startedAt})
			notifier := FromConfig(&cfg).Async()
			stats, runErr := RunCycle(
				ctx,
				&cfg,
				state.engine,
				state.db,
				state.archive,
				state.comics,
				notifier,
				state.activeEngine(),
			)
			if runErr != nil {
				logging.Error("scheduled cycle failed", "error", runErr)
			} else if stats != nil {
				state.last_cycle.Set(*stats)
				// The scrape/evaluation peak can leave freed C++ arena and Go
				// heap pages resident; return them before the long idle window.
				TrimMemory()
			}
			// Subtitles asked for on series and movies are fetched in a detached
			// pass: a slow provider must not hold the cycle worker.
			if state.subtitle_auto != nil && state.subtitle_auto.begin() {
				done := state.trackOperation("automatic subtitle search")
				go func(current Config) {
					defer recoverGoroutine("automatic subtitles")
					defer done()
					defer state.subtitle_auto.end()
					added, err := runAutomaticSubtitles(ctx, &current, state.db, state.subtitle_auto, time.Now())
					if err != nil {
						logging.Debug("Automatic subtitles could not run", "error", err.Error())
						return
					}
					if added > 0 {
						logging.Info(fmt.Sprintf("Added %d subtitle files", added))
					}
				}(cfg)
			}
			renameHours := uint64(6)
			if value, ok := cfg.Settings[settingRenameVerifyInterval]; ok {
				if parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
					renameHours = parsed
				}
			}
			if renameHours > 0 && time.Since(lastRenameCheck) >= durationFromHours(renameHours) {
				lastRenameCheck = time.Now()
				if cfg.RenameEpisodes {
					// The archive lives on a (possibly slow) NFS mount, so run the
					// repair on a dedicated goroutine: blocking filesystem I/O there
					// cannot stall the daemon.
					if !renameRepairRunning.Swap(true) {
						names := make([]string, 0, len(cfg.Series))
						for _, series := range cfg.Series {
							names = append(names, series.Name)
						}
						done := state.trackOperation("library check")
						go func(names []string) {
							defer recoverGoroutine("archive rename repair")
							defer done()
							// Deferred so a panic cannot leave the repair marked as
							// running forever.
							defer renameRepairRunning.Store(false)
							libraryCheckRunning.Store(true)
							defer libraryCheckRunning.Store(false)
							var renamed, discarded, duplicates, errs, correct int64
							for _, name := range names {
								_, value := seriesRenameApply(state, name, true, false, false)
								values, ok := value.(map[string]any)
								if !ok {
									continue
								}
								renamed += bgCountKey(values, "renamed_count")
								discarded += bgCountKey(values, "discarded_count")
								duplicates += bgCountKey(values, "duplicates_removed")
								errs += bgCountKey(values, "error_count")
								correct += bgCountKey(values, "already_ok_count")
							}
							recordLibraryCheck(len(names), correct, renamed, discarded, duplicates, errs)
							if renamed+discarded+duplicates+errs > 0 {
								logging.Info(renameRepairReportText(len(names), correct, renamed, discarded, duplicates, errs))
								lastRenameAllGood.Store(0)
							} else if now := time.Now().Unix(); now-lastRenameAllGood.Load() >= 24*3600 {
								// Nothing to do is still worth one line a day: it shows
								// the library is being checked, not ignored.
								logging.Info(renameRepairReportText(len(names), correct, 0, 0, 0, 0))
								lastRenameAllGood.Store(now)
							} else {
								logging.Debug(fmt.Sprintf("🗂 Archive rename repair: %d series checked, nothing to change", len(names)))
							}
						}(names)
					}
				} else if !cfg.DebugEnabled() {
					// The check below stats every archived file (often on NFS) only
					// to print a debug line: skip it unless diagnostics are on.
				} else if files, err := state.db.ArchivedEpisodeFiles(); err == nil {
					missing := 0
					for _, file := range files {
						if _, statErr := os.Stat(file[1]); statErr != nil {
							missing++
						}
					}
					logging.Debug("rename verify: rename disabled", "missing", missing, "total", len(files))
				}
			}
			state.cycle_lock.Unlock()
		} else if lastInactiveLog == nil || time.Since(*lastInactiveLog) >= 900*time.Second {
			// Avoid an empty log when the daemon is not active or is in dry-run.
			logging.Info("automatic cycle paused: daemon not active (enable active mode to resume)",
				"dry_run", cfg.DryRun, "refresh_secs", cfg.RefreshSecs)
			stamp := time.Now()
			lastInactiveLog = &stamp
		}
		if !state.SleepBackground(durationFromSeconds(refresh)) {
			return
		}
	}
}

// completionRetry tracks the transient failures of one torrent's completion.
type completionRetry struct {
	attempts int
	next     time.Time
}

// completionRetryMaxAttempts bounds the automatic retries of a completion that
// fails with a transient error; afterwards the failure becomes terminal.
const completionRetryMaxAttempts = 6

// completionRetryDelay is the wait before attempt n+1: 1, 2, 4, 8, 16, 32 minutes.
func completionRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<(attempt-1)) * time.Minute
}

// isTransientCompletionError reports errors that can disappear on their own:
// an unavailable or slow volume, a timeout, a momentarily full disk or a busy
// database. Identity mismatches and missing sources stay terminal.
func isTransientCompletionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	for _, errno := range []syscall.Errno{
		syscall.EIO, syscall.ENOSPC, syscall.EBUSY, syscall.EAGAIN, syscall.ETIMEDOUT,
		syscall.ESTALE, syscall.ENOTCONN, syscall.EHOSTDOWN, syscall.EHOSTUNREACH,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.ECONNRESET, syscall.ECONNREFUSED,
		syscall.EINTR, syscall.EDQUOT,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") || strings.Contains(message, "sqlite_busy")
}

var (
	mediaRefreshMu      sync.Mutex
	mediaRefreshRunning bool
	mediaRefreshPending *mediaRefreshRequest
)

// mediaRefreshRequest collects the folders to rescan; full asks for a whole
// library refresh (a completion whose folder is not known).
type mediaRefreshRequest struct {
	cfg     *Config
	folders []string
	full    bool
}

func (r *mediaRefreshRequest) add(cfg *Config, folder string) {
	r.cfg = cfg
	if folder == "" {
		r.full = true
		return
	}
	r.folders = append(r.folders, folder)
}

func (r *mediaRefreshRequest) run() {
	if r.full {
		RefreshMediaLibraries(r.cfg)
		return
	}
	RefreshMediaLibraries(r.cfg, r.folders...)
}

// requestMediaLibraryRefresh asks Jellyfin/Plex to rescan folder (the whole
// library when folder is "") without blocking the torrent event worker (each
// request can take up to 20 seconds). Requests that arrive while a refresh
// runs are coalesced into a single follow-up refresh, so a burst of
// completions (a season pack) does not queue one scan per file.
func requestMediaLibraryRefresh(cfg *Config, folder string) {
	mediaRefreshMu.Lock()
	if mediaRefreshRunning {
		if mediaRefreshPending == nil {
			mediaRefreshPending = &mediaRefreshRequest{}
		}
		mediaRefreshPending.add(cfg, folder)
		mediaRefreshMu.Unlock()
		return
	}
	mediaRefreshRunning = true
	mediaRefreshMu.Unlock()
	first := &mediaRefreshRequest{}
	first.add(cfg, folder)
	go func(current *mediaRefreshRequest) {
		defer func() {
			if r := recover(); r != nil {
				logging.Error("media library refresh panicked; recovered", "panic", fmt.Sprint(r))
				mediaRefreshMu.Lock()
				mediaRefreshRunning = false
				mediaRefreshPending = nil
				mediaRefreshMu.Unlock()
			}
		}()
		for {
			current.run()
			// Clear the running flag under the same lock that checks for a
			// pending request, so a request arriving now is never lost.
			mediaRefreshMu.Lock()
			if mediaRefreshPending == nil {
				mediaRefreshRunning = false
				mediaRefreshMu.Unlock()
				return
			}
			current = mediaRefreshPending
			mediaRefreshPending = nil
			mediaRefreshMu.Unlock()
		}
	}(first)
}

// settledTorrent remembers a completed torrent that needs no recovery.
type settledTorrent struct {
	savePath string
	until    time.Time
}

// settledRecheckInterval is how long a settled torrent is skipped by the
// completion-recovery scan. A storage move (new save path) or any event for the
// torrent ends the skip at once.
const settledRecheckInterval = 60 * time.Second

// maxWatchedFileBytes bounds the .torrent/.magnet files read from watched
// folders (large multi-file torrents stay well below this).
const maxWatchedFileBytes = 32 << 20
