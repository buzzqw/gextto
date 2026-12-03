// maintenance_library.go is the library part of the night maintenance:
//
//   - the library report lists the files the database knows and the disk no
//     longer has. A series folder that cannot be read at all (a NAS that is
//     not mounted) is reported as unreachable, never as hundreds of missing
//     files. The periodic library check (rename repair) already renames, links
//     and de-duplicates; its last result is shown next to the report;
//   - the audio cleanup of the library runs the same cleanup as the import on
//     every video of the library (the archived files and the rest of the
//     library folders), one at a time, while the window is open and
//     Gextto idle. Every file is checked once (its size and modification time
//     are remembered); a file still hardlinked to a seeding download waits for
//     the end of the seed, so the cleaned copy never doubles the space.

package gextto

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
)

const (
	// maintenanceMissingLimit bounds the list kept for the panel.
	maintenanceMissingLimit = 500
	// maintenanceAudioMinAge leaves alone a file written in the last hour: the
	// import cleanup handles new files, and a copy may still be in progress.
	maintenanceAudioMinAge = time.Hour
	// maintenanceAudioRetryFailed is when a file whose cleanup failed is tried
	// again although it did not change (a full disk, a NAS hiccup).
	maintenanceAudioRetryFailed = 7 * 24 * time.Hour
)

// maintenanceAudioLibraryEnabled reports whether the archive is cleaned at
// night: it needs the cleanup itself to be on.
func maintenanceAudioLibraryEnabled(cfg *Config) bool {
	if _, enabled := audioCleanupSettings(cfg); !enabled {
		return false
	}
	return settingsBool(cfg, maintenanceAudioSetting, false)
}

// archivedEpisodeRow is one archived episode with its stored path.
type archivedEpisodeRow struct {
	Series  string
	Season  int64
	Episode int64
	Path    string
}

// ArchivedEpisodeRows lists the archived episodes with a stored path.
func (d *Database) ArchivedEpisodeRows() ([]archivedEpisodeRow, error) {
	rows, err := d.db.Query(`SELECT s.name, e.season, e.episode, e.archive_path FROM episodes e
		JOIN series s ON s.id=e.series_id
		WHERE COALESCE(e.archive_path,'')<>'' AND e.downloaded_at IS NOT NULL
		ORDER BY s.name, e.season, e.episode`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []archivedEpisodeRow{}
	for rows.Next() {
		var row archivedEpisodeRow
		if err := rows.Scan(&row.Series, &row.Season, &row.Episode, &row.Path); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	return list, rows.Err()
}

// monitoredArchivedEpisodes keeps the archived rows of the series and seasons
// the operator still follows: a file deleted from a season left out of the
// range, or from a disabled series, is not a loss to report. The database keeps
// the rows, so widening the range brings them back into the check.
func monitoredArchivedEpisodes(cfg *Config, rows []archivedEpisodeRow) []archivedEpisodeRow {
	if cfg == nil {
		return rows
	}
	index := make(map[string]*SeriesConfig, len(cfg.Series))
	for position := range cfg.Series {
		index[strings.ToLower(strings.TrimSpace(cfg.Series[position].Name))] = &cfg.Series[position]
	}
	kept := make([]archivedEpisodeRow, 0, len(rows))
	for _, row := range rows {
		series := index[strings.ToLower(strings.TrimSpace(row.Series))]
		if series == nil || !series.Enabled {
			continue
		}
		if !seasonAllowed(series.Seasons, row.Season) || containsInt64(series.IgnoredSeasons, row.Season) {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

// ArchivedMoviePaths lists the library paths of the movies still in the
// library.
func (d *Database) ArchivedMoviePaths() ([]string, error) {
	rows, err := d.db.Query(`SELECT COALESCE(t.processed_path,'') FROM movies m
		JOIN torrent_meta t ON lower(t.hash)=lower(m.magnet_hash)
		WHERE m.removed_at IS NULL AND COALESCE(t.processed_path,'')<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// ForgetMissingEpisode clears the archive row of an episode whose file is
// confirmed gone, so the search treats it as missing. It refuses when the file
// is back or the folder cannot be read.
func (d *Database) ForgetMissingEpisode(series string, season, episode int64) (bool, error) {
	var path string
	err := d.db.QueryRow(`SELECT COALESCE(e.archive_path,'') FROM episodes e JOIN series s ON s.id=e.series_id
		WHERE s.name=?1 AND e.season=?2 AND e.episode=?3`, series, season, episode).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(path) == "" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) || !archiveFileConfirmedMissing(path) {
		return false, nil
	}
	_, err = d.db.Exec(`UPDATE episodes SET downloaded_at=NULL,archive_path=NULL,size_bytes=0,media_info_json=''
		WHERE series_id=(SELECT id FROM series WHERE name=?1) AND season=?2 AND episode=?3`, series, season, episode)
	return err == nil, err
}

// runLibraryReport finds the archived files that are gone.
func runLibraryReport(ctx context.Context, state *AppState) {
	if state == nil || state.db == nil {
		return
	}
	rows, err := state.db.ArchivedEpisodeRows()
	if err != nil {
		logging.Warn("the library report could not read the archive", "error", err.Error())
		return
	}
	rows = monitoredArchivedEpisodes(latestConfig(state), rows)
	result := maintenanceLibraryResult{At: time.Now(), Files: len(rows)}
	unreachable := map[string]bool{}
	missing := 0
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if unreachable[row.Series] {
			continue
		}
		_, statErr := os.Stat(row.Path)
		if statErr == nil {
			continue
		}
		if !errors.Is(statErr, fs.ErrNotExist) || !archiveFileConfirmedMissing(row.Path) {
			// Not a deletion: the folder or the share cannot be read now.
			unreachable[row.Series] = true
			continue
		}
		missing++
		if len(result.Missing) < maintenanceMissingLimit {
			result.Missing = append(result.Missing, maintenanceMissingFile(row))
		}
	}
	for series := range unreachable {
		result.Unreachable = append(result.Unreachable, series)
	}
	sort.Strings(result.Unreachable)
	maintenanceStatusUpdate(func(status *maintenanceStatus) {
		status.Library = result
		status.Night.ReportDone = true
		status.Night.Missing = missing
	})
	if missing > 0 || len(result.Unreachable) > 0 {
		logging.Info(fmt.Sprintf("📚 Library report: %d of %d archived files are missing from the disk, %s could not be read",
			missing, len(rows), countLabel(len(result.Unreachable), "series folder", "series folders")))
	}
}

// forgetMaintenanceMissing removes one entry from the report after the
// operator acted on it.
func forgetMaintenanceMissing(series string, season, episode int64) {
	maintenanceStatusUpdate(func(status *maintenanceStatus) {
		kept := status.Library.Missing[:0]
		for _, item := range status.Library.Missing {
			if item.Series == series && item.Season == season && item.Episode == episode {
				continue
			}
			kept = append(kept, item)
		}
		status.Library.Missing = kept
	})
}

// ---------------------------------------------------------------------------
// Audio cleanup of the library
// ---------------------------------------------------------------------------

const audioCleanupLibrarySchema = `CREATE TABLE IF NOT EXISTS audio_cleanup_library (
	path TEXT PRIMARY KEY,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	modified_ns INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT '',
	checked_at TEXT NOT NULL DEFAULT ''
)`

// audioLibraryRecord is what the sweep remembers about one file.
type audioLibraryRecord struct {
	Size      int64
	Modified  int64
	Outcome   string
	CheckedAt time.Time
}

func (d *Database) audioLibraryRecords() (map[string]audioLibraryRecord, error) {
	if _, err := d.db.Exec(audioCleanupLibrarySchema); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT path, size_bytes, modified_ns, outcome, checked_at FROM audio_cleanup_library`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := map[string]audioLibraryRecord{}
	for rows.Next() {
		var path, outcome, checked string
		var record audioLibraryRecord
		if err := rows.Scan(&path, &record.Size, &record.Modified, &outcome, &checked); err != nil {
			return nil, err
		}
		record.Outcome = outcome
		record.CheckedAt, _ = time.Parse(time.RFC3339, checked)
		records[path] = record
	}
	return records, rows.Err()
}

func (d *Database) saveAudioLibraryRecord(path string, record audioLibraryRecord) error {
	_, err := d.db.Exec(`INSERT INTO audio_cleanup_library(path,size_bytes,modified_ns,outcome,checked_at)
		VALUES (?1,?2,?3,?4,?5) ON CONFLICT(path) DO UPDATE SET size_bytes=excluded.size_bytes,
		modified_ns=excluded.modified_ns, outcome=excluded.outcome, checked_at=excluded.checked_at`,
		path, record.Size, record.Modified, record.Outcome, record.CheckedAt.UTC().Format(time.RFC3339))
	return err
}

// audioLibraryCandidate is one library video file and the series it belongs
// to (nil for a movie).
type audioLibraryCandidate struct {
	Path   string
	Series *string
}

// audioLibraryCandidates lists the video files of the library: the archived
// episodes (a stored folder is opened), the movies, and then every other video
// under the library folders — the movie root and the folders that hold the
// series folders — so a series copied in by hand, or episodes older than
// Gextto, are cleaned too.
func audioLibraryCandidates(state *AppState) ([]audioLibraryCandidate, error) {
	rows, err := state.db.ArchivedEpisodeRows()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	candidates := []audioLibraryCandidate{}
	add := func(path string, series *string) {
		files, err := VideoFiles(path)
		if err != nil {
			return
		}
		for _, file := range files {
			if seen[file] {
				continue
			}
			seen[file] = true
			candidates = append(candidates, audioLibraryCandidate{Path: file, Series: series})
		}
	}
	for _, row := range rows {
		series := row.Series
		add(row.Path, &series)
	}
	movies, err := state.db.ArchivedMoviePaths()
	if err == nil {
		for _, path := range movies {
			add(path, nil)
		}
	}
	cfg := latestConfig(state)
	folders := audioLibrarySeriesFolders(cfg)
	for _, root := range audioLibraryRoots(cfg, folders) {
		for _, file := range audioLibraryWalk(root, cfg) {
			if seen[file] {
				continue
			}
			seen[file] = true
			candidates = append(candidates, audioLibraryCandidate{Path: file, Series: audioLibrarySeriesOf(file, folders)})
		}
	}
	return candidates, nil
}

// audioLibrarySeriesFolders maps the archive folder of every configured series
// to its name: a file found by the walk inside one of them is cleaned under
// the guard of that series, so an import of the same series waits for it.
func audioLibrarySeriesFolders(cfg *Config) map[string]string {
	folders := map[string]string{}
	if cfg == nil {
		return folders
	}
	for position := range cfg.Series {
		series := &cfg.Series[position]
		if path := cfg.ResolveArchivePath(series); path != nil && strings.TrimSpace(*path) != "" {
			folders[filepath.Clean(*path)] = series.Name
		}
	}
	return folders
}

// audioLibrarySeriesOf is the configured series whose folder holds file, nil
// when the file belongs to none.
func audioLibrarySeriesOf(file string, folders map[string]string) *string {
	for folder, name := range folders {
		if pathStartsWith(file, folder) {
			name := name
			return &name
		}
	}
	return nil
}

// audioLibraryRoots are the library folders the sweep walks: the movie root
// and every folder that holds the folders of at least two configured series
// (the series library). A single series folder elsewhere is already covered
// by its archived episodes; the home folder and the filesystem root are never
// walked whole.
func audioLibraryRoots(cfg *Config, folders map[string]string) []string {
	if cfg == nil {
		return nil
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		home = filepath.Clean(home)
	}
	roots := []string{}
	added := map[string]bool{}
	addRoot := func(path string) {
		path = filepath.Clean(strings.TrimSpace(path))
		if path == "" || path == "." || path == string(filepath.Separator) || path == home || added[path] {
			return
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			return
		}
		added[path] = true
		roots = append(roots, path)
	}
	if cfg.ArchiveRoot != nil {
		addRoot(*cfg.ArchiveRoot)
	}
	parents := map[string]int{}
	for folder := range folders {
		parents[filepath.Dir(folder)]++
	}
	ordered := make([]string, 0, len(parents))
	for parent, count := range parents {
		if count >= 2 {
			ordered = append(ordered, parent)
		}
	}
	sort.Strings(ordered)
	for _, parent := range ordered {
		addRoot(parent)
	}
	return roots
}

// mustRel is path relative to base; path is always inside base here.
func mustRel(base, path string) string {
	relative, err := filepath.Rel(base, path)
	if err != nil {
		return path
	}
	return relative
}

// audioLibraryWalk lists the video files under root, leaving out the trash,
// hidden folders and the NAS's own folders (@eaDir, #recycle, #snapshot).
func audioLibraryWalk(root string, cfg *Config) []string {
	trash := ""
	if cfg != nil {
		trash = filepath.Clean(cfg.ResolveTrashPath())
	}
	// A library folder is often a link to the NAS mount: the walk follows it
	// but reports the paths under the name the rest of Gextto uses, so a file
	// the database or the sweep already knows is recognised.
	walked := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		walked = resolved
	}
	files := []string{}
	_ = filepath.WalkDir(walked, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != walked && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@") || strings.HasPrefix(name, "#") || filepath.Clean(path) == trash || filepath.Join(root, mustRel(walked, path)) == trash) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() && !strings.HasPrefix(name, ".") && isVideoExtension(name) {
			files = append(files, filepath.Join(root, mustRel(walked, path)))
		}
		return nil
	})
	return files
}

// audioLibraryNeedsCheck decides from the remembered record whether the file
// has to be probed again. A new size or modification time always does; a
// `failed` record waits the retry interval. An `unsupported` one — every tool
// produced a copy the checks refused — is never retried on its own: the same
// file would fail the same way at every pass.
func audioLibraryNeedsCheck(record audioLibraryRecord, known bool, size, modified int64, now time.Time) bool {
	if !known || record.Size != size || record.Modified != modified {
		return true
	}
	return strings.HasPrefix(record.Outcome, "failed") && now.Sub(record.CheckedAt) >= maintenanceAudioRetryFailed
}

// fileLinkCount is the number of hard links of a file (1 for a plain file).
func fileLinkCount(info os.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Nlink)
	}
	return 1
}

// runLibraryAudioCleanup cleans the library files not checked yet, one at a
// time, while keepGoing allows it.
func runLibraryAudioCleanup(ctx context.Context, state *AppState, keepGoing func() bool) {
	if state == nil || state.db == nil || maintenanceStatusSnapshot().Night.audioDone() || !AudioCleanupAvailable() {
		return
	}
	candidates, err := audioLibraryCandidates(state)
	if err != nil {
		logging.Warn("the audio cleanup of the library could not list the files", "error", err.Error())
		return
	}
	records, err := state.db.audioLibraryRecords()
	if err != nil {
		logging.Warn("the audio cleanup of the library could not read its progress", "error", err.Error())
		return
	}
	now := time.Now()
	type pending struct {
		candidate audioLibraryCandidate
		info      os.FileInfo
	}
	todo := []pending{}
	checked := 0
	for _, candidate := range candidates {
		info, err := os.Stat(candidate.Path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		record, known := records[candidate.Path]
		if !audioLibraryNeedsCheck(record, known, info.Size(), info.ModTime().UnixNano(), now) {
			checked++
			continue
		}
		todo = append(todo, pending{candidate, info})
	}
	maintenanceStatusUpdate(func(status *maintenanceStatus) {
		status.Audio.At = now
		status.Audio.Total = len(candidates)
		status.Audio.Checked = checked
	})

	waiting := 0
	for _, item := range todo {
		if ctx.Err() != nil || !keepGoing() {
			return
		}
		cfg := latestConfig(state)
		opts, enabled := audioCleanupSettings(cfg)
		if !enabled || !maintenanceAudioLibraryEnabled(cfg) {
			return
		}
		// Seen again right before the work: it may have changed while the
		// earlier files were cleaned.
		info, err := os.Stat(item.candidate.Path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if time.Since(info.ModTime()) < maintenanceAudioMinAge || fileLinkCount(info) > 1 {
			// Too new, or still a hardlink of a seeding download: next night.
			waiting++
			continue
		}
		outcome, cleanedPath, report := runLibraryAudioCleanupFile(ctx, state, item.candidate, opts)
		if ctx.Err() != nil {
			return
		}
		if strings.HasPrefix(outcome, "interrupted") {
			// Nothing was decided about this file: with no record it is looked
			// at again at the next pass instead of a week from now.
			continue
		}
		after, err := os.Stat(cleanedPath)
		if err != nil {
			continue
		}
		if err := state.db.saveAudioLibraryRecord(cleanedPath, audioLibraryRecord{
			Size: after.Size(), Modified: after.ModTime().UnixNano(), Outcome: outcome, CheckedAt: time.Now(),
		}); err != nil {
			logging.Debug("the audio cleanup progress could not be saved", "path", cleanedPath, "error", err.Error())
		}
		maintenanceStatusUpdate(func(status *maintenanceStatus) {
			status.Audio.At = time.Now()
			status.Audio.Checked++
			switch {
			case report.Applied:
				status.Audio.Cleaned++
				status.Audio.Saved += report.SavedBytes
				status.Night.AudioCleaned++
				status.Night.AudioSaved += report.SavedBytes
			case strings.HasPrefix(outcome, "failed"), strings.HasPrefix(outcome, "unsupported"):
				status.Audio.Failed++
				status.Audio.LastFail = filepath.Base(item.candidate.Path) + ": " + strings.TrimPrefix(strings.TrimPrefix(outcome, "failed: "), "unsupported: ")
				status.Night.AudioFailed++
			}
		})
	}
	// The list is finished for tonight: the files that were too new or still
	// seeding are tried again next night, not every two minutes.
	if waiting > 0 {
		logging.Debug("audio cleanup of the library: files left for the next night", "files", waiting)
	}
	maintenanceStatusUpdate(func(status *maintenanceStatus) { status.Night.AudioDone = true })
}

// audioLibraryKnowsFile reports whether the database holds file as an archived
// episode or movie; when it cannot tell, it answers yes, so the rename that
// rebuilds the whole name is the one tried.
func audioLibraryKnowsFile(db *Database, path string) bool {
	if _, _, _, _, _, ok, err := db.ArchivedEpisodeForPath(path); err != nil || ok {
		return true
	}
	if _, _, _, ok, err := db.ArchivedMovieForPath(path); err != nil || ok {
		return true
	}
	return false
}

// runLibraryAudioCleanupFile cleans one file holding the heavy slot and the
// import guard of its series, like a cleanup after an import. It returns the
// outcome, the path the file has now (the rename that follows a cleanup can
// change it) and the report.
func runLibraryAudioCleanupFile(ctx context.Context, state *AppState, candidate audioLibraryCandidate, opts AudioCleanupOptions) (string, string, AudioCleanupReport) {
	release := acquireMaintenanceHeavy(ctx)
	if release == nil {
		return "", candidate.Path, AudioCleanupReport{}
	}
	defer release()
	maintenanceSetLive("Pulizia audio della libreria", "")
	guard := AcquireArchiveImportFor(candidate.Series, archiveHoldAudioCleanup)
	defer guard.Release()
	logging.Debug("library audio cleanup started", "path", candidate.Path)

	fileCtx, cancel := context.WithTimeout(ctx, audioCleanupTimeout)
	defer cancel()
	report, err := RunAudioCleanup(fileCtx, candidate.Path, opts)
	// The rename that follows a successful cleanup needs the archive for
	// itself, and a reservation is refused while the cleanup holds it.
	guard.Release()
	switch {
	case errors.Is(err, errAudioCleanupInterrupted):
		// A stop or a restart killed the tool: the file was not judged, so no
		// progress is recorded and the next pass looks at it again.
		logging.Info(fmt.Sprintf("🎧 «%s»: the audio cleanup was interrupted before it could finish, the file is untouched",
			filepath.Base(candidate.Path)))
		return "interrupted", candidate.Path, report
	case err != nil:
		if errors.Is(err, errAudioCleanupWouldDiffer) {
			// Every tool produced a copy the checks refused: this file cannot be
			// cleaned without changing it, so it is remembered as such and the
			// next nights leave it alone (a new size or date probes it again).
			logging.Info(fmt.Sprintf("🎧 «%s»: the audio cleanup would change the file%s, so it stays as it is and will not be tried again",
				filepath.Base(candidate.Path), audioCleanupRefusedNote(err)))
			return "unsupported: " + err.Error(), candidate.Path, report
		}
		logging.Warn(fmt.Sprintf("🎧 «%s»: audio cleanup failed, the file was left untouched",
			filepath.Base(candidate.Path)), "error", err)
		return "failed: " + err.Error(), candidate.Path, report
	case report.Applied:
		cleanedPath := candidate.Path
		rename := func() (string, error) {
			return renameAfterAudioCleanup(latestConfig(state), state.db, candidate.Path)
		}
		if !audioLibraryKnowsFile(state.db, candidate.Path) {
			rename = func() (string, error) {
				return renameUnknownAfterAudioCleanup(latestConfig(state), candidate.Path, candidate.Series, report)
			}
		}
		if renamed, renameErr := rename(); renameErr != nil {
			logging.Warn(fmt.Sprintf("🎧 «%s»: the file was cleaned but its name was not updated, it keeps the old language tag",
				filepath.Base(candidate.Path)), "error", renameErr)
		} else if renamed != "" {
			cleanedPath = renamed
		}
		if err := state.db.UpdateArchivedSizeAfterCleanup("", cleanedPath, report.NewSize); err != nil {
			logging.Debug("the archived size was not updated after the cleanup", "path", cleanedPath, "error", err.Error())
		}
		logging.Debug("library file cleaned of other audio languages", "path", cleanedPath,
			"removed", len(report.Dropped), "saved", report.SavedBytes, "tool", report.Backend)
		return "cleaned", cleanedPath, report
	default:
		return "skipped: " + report.SkipReason, candidate.Path, report
	}
}
