package gextto

// media_integrity.go checks the archived media files with ffprobe and ffmpeg.
// The probe validates the container and the streams, then ffmpeg decodes every
// video and audio stream to find damage in the middle of a file that a
// header-only probe would never see. The scan walks the library one file at a
// time and keeps its position, so it can run in the background for hours and be
// resumed after a restart.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

const (
	// mediaIntegrityJobKind is the JobManager kind and deduplication key.
	mediaIntegrityJobKind = "media-integrity"

	// mediaIntegrityProbeTimeout bounds the metadata probe: reading the header
	// of a file on a slow network share must never pin the worker.
	mediaIntegrityProbeTimeout = 2 * time.Minute
	// mediaIntegrityDecodeTimeout is the minimum time a full decode may take.
	// Beyond the bound the file is reported as unreadable with the timeout as
	// the reason, and the scan moves on.
	mediaIntegrityDecodeTimeout = 30 * time.Minute
	// mediaIntegrityDecodeSlowFactor is how much wall time the decode may take
	// for every second of media. A 4K HEVC file on a low-power CPU decodes at
	// about real time, so a fixed bound would call it unreadable while it is
	// only slow.
	mediaIntegrityDecodeSlowFactor = 3
	// mediaIntegrityDecodeTimeoutMax caps the adaptive bound, so a stalled read
	// cannot pin the worker for a whole day.
	mediaIntegrityDecodeTimeoutMax = 6 * time.Hour
	// mediaIntegrityUnreadableRetry is how long a file that could not be read
	// waits before another attempt: a timeout says nothing about the file.
	mediaIntegrityUnreadableRetry = 24 * time.Hour
	// mediaIntegrityDetailLimit bounds the ffmpeg message kept for a file.
	mediaIntegrityDetailLimit = 500
	// mediaIntegrityStateKey is the ui_state key holding the resumable scan.
	mediaIntegrityStateKey = "media_integrity_state"
	// mediaIntegrityVerifiedManifestSetting points to an external report of
	// files already verified by another tool (the italian_audio_batch state).
	mediaIntegrityVerifiedManifestSetting = "media_integrity_verified_manifest"
	// mediaIntegrityQuick4KSetting switches the quick check for 4K files on.
	mediaIntegrityQuick4KSetting = "media_integrity_quick_4k"
	// mediaIntegrityRedownloadSetting switches the automatic re-download of the
	// files found damaged on.
	mediaIntegrityRedownloadSetting = "media_integrity_redownload"
)

// mediaIntegrityPause lets the disk (and the rest of Gextto) breathe between
// two files. It is a variable so the tests can remove the wait.
var mediaIntegrityPause = 2 * time.Second

// databaseMediaIntegritySchema stores the files the scan found damaged. The
// columns of the identity are NOT NULL with a 0/"" sentinel so the UNIQUE
// constraint recognises the same item across passes (SQLite treats NULL values
// as distinct). target_id is the episode or movie row that the UI uses to offer
// a re-download.
const databaseMediaIntegritySchema = `CREATE TABLE IF NOT EXISTS media_integrity (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                target_id INTEGER NOT NULL DEFAULT 0,
                kind TEXT NOT NULL,
                series_name TEXT NOT NULL DEFAULT '',
                season INTEGER NOT NULL DEFAULT 0,
                episode INTEGER NOT NULL DEFAULT 0,
                movie_name TEXT NOT NULL DEFAULT '',
                movie_year INTEGER NOT NULL DEFAULT 0,
                path TEXT NOT NULL,
                status TEXT NOT NULL,
                detail TEXT NOT NULL DEFAULT '',
                size_bytes INTEGER NOT NULL DEFAULT 0,
                modified_ns INTEGER NOT NULL DEFAULT 0,
                checked_at TEXT NOT NULL,
                UNIQUE(kind, series_name, season, episode, movie_name, movie_year)
            );
            CREATE INDEX IF NOT EXISTS idx_media_integrity_checked ON media_integrity(checked_at);
            CREATE TABLE IF NOT EXISTS media_integrity_replacements (
                kind TEXT NOT NULL,
                series_name TEXT NOT NULL DEFAULT '',
                season INTEGER NOT NULL DEFAULT 0,
                episode INTEGER NOT NULL DEFAULT 0,
                movie_name TEXT NOT NULL DEFAULT '',
                movie_year INTEGER NOT NULL DEFAULT 0,
                old_title TEXT NOT NULL DEFAULT '',
                old_path TEXT NOT NULL DEFAULT '',
                requested_at TEXT NOT NULL,
                PRIMARY KEY(kind, series_name, season, episode, movie_name, movie_year)
            );`

// MediaIntegrityTarget is one archived file the scan has to check.
type MediaIntegrityTarget struct {
	// Kind is "episode" or "movie".
	Kind      string
	ID        int64
	Series    string
	Season    *int64
	Episode   *int64
	MovieName string
	MovieYear *int64
	Path      string
	// SizeBytes and ModifiedNS are the current file identity, read when the
	// target is selected. They are stored with the outcome so a later pass can
	// skip the file while it is unchanged.
	SizeBytes  int64
	ModifiedNS int64
	// Resolved is the video file actually probed: an archived folder is
	// resolved to its largest video file.
	Resolved string
}

// Label names the library item the way the operator sees it.
func (t MediaIntegrityTarget) Label() string {
	if t.Kind == "movie" {
		if t.MovieYear != nil && *t.MovieYear > 0 {
			return fmt.Sprintf("%s (%d)", t.MovieName, *t.MovieYear)
		}
		return t.MovieName
	}
	if t.Season != nil && t.Episode != nil {
		return fmt.Sprintf("%s S%02dE%02d", t.Series, *t.Season, *t.Episode)
	}
	return t.Series
}

// cursor is the resumable position of the target in the scan.
func (t MediaIntegrityTarget) cursor() string {
	if t.Kind == "movie" {
		return fmt.Sprintf("m:%d", t.ID)
	}
	return fmt.Sprintf("e:%d", t.ID)
}

// MediaIntegrityProblem is a damaged or unreadable file stored by the scan.
type MediaIntegrityProblem struct {
	TargetID   int64  `json:"target_id"`
	Kind       string `json:"kind"`
	Series     string `json:"series"`
	Season     int64  `json:"season"`
	Episode    int64  `json:"episode"`
	MovieName  string `json:"movie_name"`
	MovieYear  int64  `json:"movie_year"`
	Path       string `json:"path"`
	Status     string `json:"status"`
	Detail     string `json:"detail"`
	SizeBytes  int64  `json:"size_bytes"`
	ModifiedNS int64  `json:"modified_ns"`
	CheckedAt  string `json:"checked_at"`
}

// Label names the problem the way the operator sees it.
func (p MediaIntegrityProblem) Label() string {
	if p.Kind == "movie" {
		if p.MovieYear > 0 {
			return fmt.Sprintf("%s (%d)", p.MovieName, p.MovieYear)
		}
		return p.MovieName
	}
	if p.Season > 0 || p.Episode > 0 {
		return fmt.Sprintf("%s S%02dE%02d", p.Series, p.Season, p.Episode)
	}
	return p.Series
}

// MediaIntegrityState is the resumable progress of the scan. It is stored as
// JSON in ui_state so a restart continues where it left off.
type MediaIntegrityState struct {
	Cursor string `json:"cursor"`
	// Force rechecks every file, even the ones already checked and unchanged.
	Force bool `json:"force"`
	// ManifestFingerprint identifies the external report last applied. When it
	// changes, the pass starts again so the new verified files are honoured.
	ManifestFingerprint string `json:"manifest_fingerprint"`
	Total               int    `json:"total"`
	Checked             int    `json:"checked"`
	Running             bool   `json:"running"`
	// Stopped records that the last run ended because the operator stopped it,
	// so the next run says in the log that the check resumes from here.
	Stopped    bool   `json:"stopped"`
	Done       bool   `json:"done"`
	Current    string `json:"current"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
}

// MediaIntegrityStatus is the answer of the status endpoint and the model of the
// Maintenance panel.
type MediaIntegrityStatus struct {
	OK         bool                    `json:"ok"`
	Available  bool                    `json:"available"`
	Missing    []string                `json:"missing,omitempty"`
	Running    bool                    `json:"running"`
	Done       bool                    `json:"done"`
	Total      int                     `json:"total"`
	Checked    int                     `json:"checked"`
	Damaged    int                     `json:"damaged"`
	Unreadable int                     `json:"unreadable"`
	Cursor     string                  `json:"cursor"`
	Current    string                  `json:"current"`
	StartedAt  string                  `json:"started_at"`
	FinishedAt string                  `json:"finished_at"`
	Problems   []MediaIntegrityProblem `json:"problems"`
}

// ---------------------------------------------------------------------------
// Database
// ---------------------------------------------------------------------------

// mediaIntegrityCandidate is one archived file with its current identity and
// the outcome stored by an earlier pass (when any).
type mediaIntegrityCandidate struct {
	target       MediaIntegrityTarget
	storedSize   int64
	storedMTime  int64
	storedStatus string
	// storedCheckedAt is when the outcome was recorded, used to retry a file
	// that could not be read after a while.
	storedCheckedAt string
	hasStored       bool
}

// needsCheck reports whether the file has to be probed again: never checked,
// changed since the last check, or a forced pass. A file that timed out is
// retried once the wait has passed, because a timeout is not proof of damage;
// a file found damaged is not decoded again by itself, the operator decides.
func (c mediaIntegrityCandidate) needsCheck(force bool) bool {
	if force || !c.hasStored {
		return true
	}
	if c.target.SizeBytes != c.storedSize || c.target.ModifiedNS != c.storedMTime {
		return true
	}
	if c.storedStatus == "unreadable" {
		checked, err := time.Parse(time.RFC3339, c.storedCheckedAt)
		if err != nil {
			return true
		}
		return time.Since(checked) >= mediaIntegrityUnreadableRetry
	}
	return false
}

// mediaIntegrityFileIdentity returns the resolved file, its size and its
// modification time. A missing or unreadable path yields empty/zeros, so a file
// that appears later is always seen as changed.
func mediaIntegrityFileIdentity(path string) (string, int64, int64) {
	file, err := mediaIntegrityResolveFile(path)
	if err != nil {
		return "", 0, 0
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", 0, 0
	}
	return file, info.Size(), info.ModTime().UnixNano()
}

// queryMediaIntegrityCandidates reads up to limit archived items after the
// cursor, with the outcome of the previous pass when it exists. Episodes come
// first (ordered by row id), then movies.
func (d *Database) queryMediaIntegrityCandidates(after string, limit int) ([]mediaIntegrityCandidate, error) {
	limit = clampInt(limit, 1, 1000)
	if after == "done" {
		return nil, nil
	}
	kind := ""
	var afterID int64
	switch {
	case strings.HasPrefix(after, "e:"):
		kind = "episode"
		fmt.Sscanf(after[2:], "%d", &afterID)
	case strings.HasPrefix(after, "m:"):
		kind = "movie"
		fmt.Sscanf(after[2:], "%d", &afterID)
	}

	candidates := make([]mediaIntegrityCandidate, 0, limit)
	if kind != "movie" {
		type episodeRow struct {
			id, season, episode, size, modified int64
			series, path, status, checkedAt     string
		}
		var rowsData []episodeRow
		rows, err := d.db.Query(`SELECT e.id, s.name, e.season, e.episode, e.archive_path,
				COALESCE(mi.size_bytes,0), COALESCE(mi.modified_ns,0), COALESCE(mi.status,''),
				COALESCE(mi.checked_at,'')
			FROM episodes e
			JOIN series s ON s.id=e.series_id
			LEFT JOIN media_integrity mi ON mi.kind='episode' AND mi.series_name=s.name
				AND mi.season=e.season AND mi.episode=e.episode
			WHERE e.id > ?1 AND COALESCE(e.archive_path,'') <> ''
			ORDER BY e.id LIMIT ?2`, afterID, limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var row episodeRow
			if err := rows.Scan(&row.id, &row.series, &row.season, &row.episode, &row.path,
				&row.size, &row.modified, &row.status, &row.checkedAt); err != nil {
				rows.Close()
				return nil, err
			}
			rowsData = append(rowsData, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		for _, row := range rowsData {
			season, episode := row.season, row.episode
			resolved, size, modified := mediaIntegrityFileIdentity(row.path)
			candidates = append(candidates, mediaIntegrityCandidate{
				target: MediaIntegrityTarget{
					Kind: "episode", ID: row.id, Series: row.series,
					Season: &season, Episode: &episode, Path: row.path,
					SizeBytes: size, ModifiedNS: modified, Resolved: resolved,
				},
				storedSize: row.size, storedMTime: row.modified,
				storedCheckedAt: row.checkedAt,
				hasStored:       strings.TrimSpace(row.status) != "",
				storedStatus:    row.status,
			})
			if len(candidates) >= limit {
				return candidates, nil
			}
		}
	}

	remaining := limit - len(candidates)
	if remaining > 0 {
		movieAfter := int64(0)
		if kind == "movie" {
			movieAfter = afterID
		}
		type movieRow struct {
			id, year, size, modified      int64
			name, path, status, checkedAt string
		}
		var rowsData []movieRow
		rows, err := d.db.Query(`SELECT m.id, COALESCE(m.name,''), COALESCE(m.year,0), t.processed_path,
				COALESCE(mi.size_bytes,0), COALESCE(mi.modified_ns,0), COALESCE(mi.status,''),
				COALESCE(mi.checked_at,'')
			FROM movies m
			JOIN torrent_meta t ON lower(t.hash)=lower(m.magnet_hash)
			LEFT JOIN media_integrity mi ON mi.kind='movie' AND mi.movie_name=COALESCE(m.name,'')
				AND mi.movie_year=COALESCE(m.year,0)
			WHERE m.id > ?1 AND m.removed_at IS NULL AND COALESCE(t.processed_path,'') <> ''
			ORDER BY m.id LIMIT ?2`, movieAfter, remaining)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var row movieRow
			if err := rows.Scan(&row.id, &row.name, &row.year, &row.path,
				&row.size, &row.modified, &row.status, &row.checkedAt); err != nil {
				rows.Close()
				return nil, err
			}
			rowsData = append(rowsData, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		for _, row := range rowsData {
			year := row.year
			resolved, size, modified := mediaIntegrityFileIdentity(row.path)
			candidates = append(candidates, mediaIntegrityCandidate{
				target: MediaIntegrityTarget{
					Kind: "movie", ID: row.id, MovieName: row.name,
					MovieYear: &year, Path: row.path, SizeBytes: size, ModifiedNS: modified,
					Resolved: resolved,
				},
				storedSize: row.size, storedMTime: row.modified,
				storedCheckedAt: row.checkedAt,
				hasStored:       strings.TrimSpace(row.status) != "",
				storedStatus:    row.status,
			})
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	return candidates, nil
}

// MediaIntegrityTargets returns up to limit files that need a check after the
// given cursor, and the cursor to use for the next call. Files already checked
// and unchanged are skipped unless force is set. "done" means the library has
// been walked completely.
func (d *Database) MediaIntegrityTargets(after string, limit int, force bool) ([]MediaIntegrityTarget, string, error) {
	limit = clampInt(limit, 1, 100)
	if after == "done" {
		return nil, "done", nil
	}
	// A forced pass reads one file per step. A normal pass reads a wider
	// window so a long run of already checked files is skipped with few
	// queries instead of one per file.
	chunk := limit
	if !force {
		chunk = limit * 20
		if chunk < 200 {
			chunk = 200
		}
		if chunk > 1000 {
			chunk = 1000
		}
	}
	targets := make([]MediaIntegrityTarget, 0, limit)
	cursor := after
	lastExamined := after
	for len(targets) < limit {
		candidates, err := d.queryMediaIntegrityCandidates(cursor, chunk)
		if err != nil {
			return nil, "", err
		}
		if len(candidates) == 0 {
			if len(targets) == 0 {
				return nil, "done", nil
			}
			return targets, lastExamined, nil
		}
		for _, candidate := range candidates {
			lastExamined = candidate.target.cursor()
			if !candidate.needsCheck(force) {
				continue
			}
			targets = append(targets, candidate.target)
			if len(targets) >= limit {
				return targets, lastExamined, nil
			}
		}
		cursor = lastExamined
	}
	return targets, lastExamined, nil
}

// CountMediaIntegrityTargets counts the files the next pass will check.
func (d *Database) CountMediaIntegrityTargets(force bool) (int, error) {
	total := 0
	cursor := ""
	for {
		candidates, err := d.queryMediaIntegrityCandidates(cursor, 500)
		if err != nil {
			return 0, err
		}
		if len(candidates) == 0 {
			return total, nil
		}
		for _, candidate := range candidates {
			if candidate.needsCheck(force) {
				total++
			}
		}
		cursor = candidates[len(candidates)-1].target.cursor()
	}
}

// SaveMediaIntegrityCheck stores or updates the outcome of one file, including
// the identity used to skip it while it does not change.
func (d *Database) SaveMediaIntegrityCheck(check MediaIntegrityProblem) error {
	_, err := d.db.Exec(`INSERT INTO media_integrity
		(target_id, kind, series_name, season, episode, movie_name, movie_year, path, status, detail,
		 size_bytes, modified_ns, checked_at)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13)
		ON CONFLICT(kind, series_name, season, episode, movie_name, movie_year) DO UPDATE SET
			target_id=excluded.target_id, path=excluded.path, status=excluded.status,
			detail=excluded.detail, size_bytes=excluded.size_bytes, modified_ns=excluded.modified_ns,
			checked_at=excluded.checked_at`,
		check.TargetID, check.Kind, check.Series, check.Season, check.Episode,
		check.MovieName, check.MovieYear, check.Path, check.Status, check.Detail,
		check.SizeBytes, check.ModifiedNS, check.CheckedAt)
	return err
}

// MediaIntegrityProblems lists the damaged or unreadable files, newest first.
func (d *Database) MediaIntegrityProblems() ([]MediaIntegrityProblem, error) {
	rows, err := d.db.Query(`SELECT target_id, kind, series_name, season, episode, movie_name,
		movie_year, path, status, detail, size_bytes, modified_ns, checked_at
		FROM media_integrity WHERE status <> 'ok' ORDER BY checked_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	problems := make([]MediaIntegrityProblem, 0)
	for rows.Next() {
		var problem MediaIntegrityProblem
		if err := rows.Scan(&problem.TargetID, &problem.Kind, &problem.Series, &problem.Season,
			&problem.Episode, &problem.MovieName, &problem.MovieYear, &problem.Path,
			&problem.Status, &problem.Detail, &problem.SizeBytes, &problem.ModifiedNS, &problem.CheckedAt); err != nil {
			return nil, err
		}
		problems = append(problems, problem)
	}
	return problems, rows.Err()
}

// ClearMediaIntegrityChecks forgets every outcome: the next pass rechecks the
// whole library.
func (d *Database) ClearMediaIntegrityChecks() error {
	_, err := d.db.Exec(`DELETE FROM media_integrity`)
	return err
}

// PruneMediaIntegrityChecks removes the outcomes of episodes and movies that
// left the library, so the panel and the skip list only describe current items.
func (d *Database) PruneMediaIntegrityChecks() error {
	_, err := d.db.Exec(`DELETE FROM media_integrity
		WHERE (kind='episode' AND NOT EXISTS (
			SELECT 1 FROM episodes e JOIN series s ON s.id=e.series_id
			WHERE s.name=media_integrity.series_name AND e.season=media_integrity.season
				AND e.episode=media_integrity.episode))
		OR (kind='movie' AND NOT EXISTS (
			SELECT 1 FROM movies m WHERE m.name=media_integrity.movie_name
				AND COALESCE(m.year,0)=media_integrity.movie_year AND m.removed_at IS NULL))`)
	return err
}

// ClearMediaIntegrityProblem removes one item once it has been sent back to the
// downloads, so the panel does not keep offering a file that is already gone.
func (d *Database) ClearMediaIntegrityProblem(problem MediaIntegrityProblem) error {
	_, err := d.db.Exec(`DELETE FROM media_integrity
		WHERE kind=?1 AND series_name=?2 AND season=?3 AND episode=?4 AND movie_name=?5 AND movie_year=?6`,
		problem.Kind, problem.Series, problem.Season, problem.Episode, problem.MovieName, problem.MovieYear)
	return err
}

// mediaIntegrityManifestEntry is one file an external tool already verified:
// the size and modification time are the identity it must still have.
type mediaIntegrityManifestEntry struct {
	size  int64
	mtime int64
}

// loadMediaIntegrityVerifiedManifest reads the state.json of the
// italian_audio_batch tool. A "remuxed" file was compared packet by packet
// against the source (the batch runs --verify-packets on every file); a
// "skipped" file counts only when it was also fully decoded (deep). The
// identity is the post-remux size and the original modification time, which the
// batch preserves.
func loadMediaIntegrityVerifiedManifest(path string) (map[string]mediaIntegrityManifestEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var root struct {
		Folders map[string]struct {
			Path  string `json:"path"`
			Files map[string]struct {
				Status    string `json:"status"`
				Size      int64  `json:"size"`
				MTime     int64  `json:"mtime"`
				SizeAfter int64  `json:"size_after"`
				Deep      bool   `json:"deep"`
			} `json:"files"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	verified := map[string]mediaIntegrityManifestEntry{}
	for _, folder := range root.Folders {
		folderPath := strings.TrimSpace(folder.Path)
		if folderPath == "" {
			continue
		}
		for name, file := range folder.Files {
			if file.Status != "remuxed" && !(file.Status == "skipped" && file.Deep) {
				continue
			}
			size := file.SizeAfter
			if size <= 0 {
				size = file.Size
			}
			full := filepath.Clean(filepath.Join(folderPath, name))
			verified[full] = mediaIntegrityManifestEntry{size: size, mtime: file.MTime}
		}
	}
	return verified, nil
}

// ApplyMediaIntegrityManifest marks the archived files the external tool already
// verified as checked, so the pass does not decode them again. It only trusts an
// entry when the file on disk still has the size and modification time the
// report recorded.
func (d *Database) ApplyMediaIntegrityManifest(entries map[string]mediaIntegrityManifestEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	marked := 0
	cursor := ""
	now := time.Now().Format(time.RFC3339)
	for {
		candidates, err := d.queryMediaIntegrityCandidates(cursor, 500)
		if err != nil {
			return marked, err
		}
		if len(candidates) == 0 {
			return marked, nil
		}
		for _, candidate := range candidates {
			if candidate.target.Resolved == "" {
				continue
			}
			entry, ok := entries[filepath.Clean(candidate.target.Resolved)]
			if !ok || candidate.target.SizeBytes != entry.size || candidate.target.ModifiedNS != entry.mtime {
				continue
			}
			if candidate.hasStored && candidate.storedSize == entry.size &&
				candidate.storedMTime == entry.mtime && candidate.storedStatus == "ok" {
				continue
			}
			check := mediaIntegrityCheckFromTarget(candidate.target, "ok", "verified by the external batch")
			check.CheckedAt = now
			if err := d.SaveMediaIntegrityCheck(check); err != nil {
				return marked, err
			}
			marked++
		}
		cursor = candidates[len(candidates)-1].target.cursor()
	}
}

// MarkMediaIntegrityReplacement records that a damaged item was sent back to
// the downloads. The completion handler reads it to log which release replaced
// the damaged copy.
func (d *Database) MarkMediaIntegrityReplacement(problem MediaIntegrityProblem, oldTitle string) error {
	_, err := d.db.Exec(`INSERT INTO media_integrity_replacements
		(kind, series_name, season, episode, movie_name, movie_year, old_title, old_path, requested_at)
		VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9)
		ON CONFLICT(kind, series_name, season, episode, movie_name, movie_year) DO UPDATE SET
			old_title=excluded.old_title, old_path=excluded.old_path, requested_at=excluded.requested_at`,
		problem.Kind, problem.Series, problem.Season, problem.Episode, problem.MovieName,
		problem.MovieYear, oldTitle, problem.Path, time.Now().Format(time.RFC3339))
	return err
}

// TakeMediaIntegrityReplacement returns and clears the pending replacement of
// one item, if any.
func (d *Database) TakeMediaIntegrityReplacement(kind, series string, season, episode int64, movieName string, movieYear int64) (string, string, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return "", "", false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var oldTitle, oldPath string
	err = tx.QueryRow(`SELECT old_title, old_path FROM media_integrity_replacements
		WHERE kind=?1 AND series_name=?2 AND season=?3 AND episode=?4 AND movie_name=?5 AND movie_year=?6`,
		kind, series, season, episode, movieName, movieYear).Scan(&oldTitle, &oldPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if _, err := tx.Exec(`DELETE FROM media_integrity_replacements
		WHERE kind=?1 AND series_name=?2 AND season=?3 AND episode=?4 AND movie_name=?5 AND movie_year=?6`,
		kind, series, season, episode, movieName, movieYear); err != nil {
		return "", "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	committed = true
	return oldTitle, oldPath, true, nil
}

// MovieIdentityForRelease finds the configured movie name of a release, so a
// replacement recorded by movie name can be matched at completion.
func (d *Database) MovieIdentityForRelease(title string, year *int64) (string, int64, bool, error) {
	var name string
	var movieYear int64
	err := d.db.QueryRow(`SELECT name, COALESCE(year,0) FROM movies
		WHERE lower(title)=lower(?1) AND (?2 IS NULL OR year IS ?2) AND removed_at IS NULL
		ORDER BY (year IS ?2) DESC, id DESC LIMIT 1`, title, year).Scan(&name, &movieYear)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return name, movieYear, true, nil
}

// logMediaIntegrityReplacementAfterRelease logs the new release for a single
// episode or a movie when it replaces a copy the media check had found damaged.
func logMediaIntegrityReplacementAfterRelease(db *Database, hash string, release *models.Release, newPath string) {
	if db == nil || release == nil {
		return
	}
	switch {
	case release.Kind == "movie":
		name, year, found, err := db.MovieIdentityForRelease(release.Title, release.Year)
		if err == nil && found {
			logMediaIntegrityReplacement(db, hash, "movie", "", 0, 0, name, year, release.Title, newPath)
		}
	case release.Kind == "series" && release.Series != nil && release.Season != nil && release.Episode != nil:
		logMediaIntegrityReplacement(db, hash, "episode", *release.Series, *release.Season, *release.Episode, "", 0, release.Title, newPath)
	}
}

// logMediaIntegrityReplacement logs the new release that replaced a damaged item.
func logMediaIntegrityReplacement(db *Database, hash, kind, series string, season, episode int64, movieName string, movieYear int64, newTitle, newPath string) {
	if db == nil {
		return
	}
	oldTitle, oldPath, found, err := db.TakeMediaIntegrityReplacement(kind, series, season, episode, movieName, movieYear)
	if err != nil {
		logging.Warn("media check: could not read the pending replacement", "error", err)
		return
	}
	if !found {
		return
	}
	oldName := filepath.Base(oldPath)
	if oldName == "." || oldName == "/" || oldName == "" {
		oldName = oldTitle
	}
	if oldName == "" {
		oldName = "previous copy"
	}
	target := movieName
	if kind == "episode" {
		target = fmt.Sprintf("%s S%02dE%02d", series, season, episode)
	} else if movieYear > 0 {
		target = fmt.Sprintf("%s (%d)", movieName, movieYear)
	}
	logging.Info(fmt.Sprintf("🧪 %s: the damaged copy «%s» was replaced by «%s»", target, oldName, newTitle),
		"hash", hash, "path", newPath)
}

// mediaIntegrityCheckFromTarget carries the identity of a target into the row
// saved for an outcome.
func mediaIntegrityCheckFromTarget(target MediaIntegrityTarget, status, detail string) MediaIntegrityProblem {
	check := MediaIntegrityProblem{
		TargetID: target.ID, Kind: target.Kind, Series: target.Series,
		MovieName: target.MovieName, Path: target.Path,
		Status: status, Detail: detail,
		SizeBytes: target.SizeBytes, ModifiedNS: target.ModifiedNS,
		CheckedAt: time.Now().Format(time.RFC3339),
	}
	if target.Season != nil {
		check.Season = *target.Season
	}
	if target.Episode != nil {
		check.Episode = *target.Episode
	}
	if target.MovieYear != nil {
		check.MovieYear = *target.MovieYear
	}
	return check
}

// LoadMediaIntegrityState reads the resumable scan state.
func (d *Database) LoadMediaIntegrityState() MediaIntegrityState {
	raw, ok := d.uiStateValue(mediaIntegrityStateKey)
	if !ok {
		return MediaIntegrityState{}
	}
	var state MediaIntegrityState
	if json.Unmarshal([]byte(raw), &state) != nil {
		return MediaIntegrityState{}
	}
	return state
}

// SaveMediaIntegrityState writes the resumable scan state.
func (d *Database) SaveMediaIntegrityState(state MediaIntegrityState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return d.setUIStateValue(mediaIntegrityStateKey, string(raw))
}

// ---------------------------------------------------------------------------
// Tools and file check
// ---------------------------------------------------------------------------

// mediaIntegrityEnabled reports whether the periodic check is switched on.
func mediaIntegrityEnabled(cfg *Config) bool {
	return cfg != nil && settingTruthy(cfg.Settings[settingMediaIntegrityEnabled])
}

// mediaIntegrityQuick4K reports whether 4K files use the quick check: the whole
// file is read and demuxed but only keyframes are decoded. It is on unless the
// operator turns it off, because a full 4K decode on low-power hardware takes
// longer than the library can wait.
func mediaIntegrityQuick4K(cfg *Config) bool {
	if cfg == nil {
		return true
	}
	raw, ok := cfg.Settings[mediaIntegrityQuick4KSetting]
	if !ok {
		return true
	}
	return settingTruthy(raw)
}

// mediaIntegrityIntervalMinutes is the wait between two periodic passes.
func mediaIntegrityIntervalMinutes(cfg *Config) int {
	value := 60
	if cfg != nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(cfg.Settings[settingMediaIntegrityIntervalMinutes])); err == nil {
			value = parsed
		}
	}
	if value < 5 {
		value = 5
	}
	if value > 24*60 {
		value = 24 * 60
	}
	return value
}

// mediaIntegrityBatchSize is how many files one periodic pass checks.
func mediaIntegrityBatchSize(cfg *Config) int {
	value := 1
	if cfg != nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(cfg.Settings[settingMediaIntegrityBatch])); err == nil {
			value = parsed
		}
	}
	if value < 1 {
		value = 1
	}
	if value > 50 {
		value = 50
	}
	return value
}

// mediaIntegrityRedownload reports whether a file found damaged sends its
// episode or movie back to the downloads by itself. It is off unless the
// operator turns it on: removing a file from the library and searching again is
// his choice, and the check only reports by default.
func mediaIntegrityRedownloadEnabled(cfg *Config) bool {
	return cfg != nil && settingTruthy(cfg.Settings[mediaIntegrityRedownloadSetting])
}

// mediaIntegrityRedownload puts a file the check has just found damaged back in
// the downloads: the release that produced it is blocklisted, the file leaves
// the library, the episode or the movie is eligible again and the replacement
// is recorded for the completion log. It returns the domain whose search brings
// the new copy back, or "" when there is nothing to search.
func mediaIntegrityRedownload(s *AppState, target MediaIntegrityTarget) string {
	if s == nil || s.db == nil {
		return ""
	}
	cfg := latestConfig(s)
	if !mediaIntegrityRedownloadEnabled(cfg) {
		return ""
	}
	switch target.Kind {
	case "episode":
		if target.Season == nil || target.Episode == nil {
			return ""
		}
		if _, _, err := redownloadEpisode(s, cfg, target.Series, *target.Season, *target.Episode, false, true); err != nil {
			logging.Warn(fmt.Sprintf("🧪 «%s» could not be put back in the downloads", target.Label()), "error", err)
			return ""
		}
		return "series"
	case "movie":
		movieYear := int64(0)
		if target.MovieYear != nil {
			movieYear = *target.MovieYear
		}
		if _, _, err := redownloadMovie(s, cfg, target.ID, target.MovieName, movieYear, true); err != nil {
			logging.Warn(fmt.Sprintf("🧪 «%s» could not be put back in the downloads", target.Label()), "error", err)
			return ""
		}
		return "movies"
	}
	return ""
}

// mediaIntegrityStartSearch asks for the cycle that searches the releases of
// the damaged files put back in the downloads. It is a variable so the tests can
// observe the request without starting a real cycle.
var mediaIntegrityStartSearch = func(s *AppState, domain *string) (bool, bool, error) {
	return requestCycle(s, domain, "Searching for a replacement of the damaged files")
}

// mediaIntegrityRequestSearches starts the search as soon as a run of the check
// ends. A run checks a few files, so the search starts right after the damaged
// file was found instead of waiting for the whole library; one cycle covers
// every file of the same domain found in the run, because a broken season pack
// must not start one search per episode.
func mediaIntegrityRequestSearches(s *AppState, domains map[string]struct{}) {
	if s == nil || len(domains) == 0 || s.stopping() {
		return
	}
	var domain *string
	if len(domains) == 1 {
		for name := range domains {
			value := name
			domain = &value
		}
	}
	_, _, err := mediaIntegrityStartSearch(s, domain)
	switch {
	case errors.Is(err, errSetupIncomplete), errors.Is(err, errDaemonInactive):
		// The operator turned the daemon off: the damage stays in the panel and
		// the search starts with the next cycle, which picks the item up from
		// the forced gap.
		logging.Debug("media check: the search for a replacement waits for the daemon to be active", "error", err)
	case err != nil:
		logging.Warn("media check: the search for a replacement could not be started", "error", err)
	}
}

// mediaIntegrityManifestFingerprint identifies the external report: its path,
// size and modification time. A nightly batch rewrites the file, so a change is
// a new report and starts a new check pass.
func mediaIntegrityManifestFingerprint(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return "missing|" + path
	}
	return fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano())
}

// mediaIntegrityMissingTools reports which of the two tools is not on PATH.
func mediaIntegrityMissingTools() []string {
	missing := make([]string, 0, 2)
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	return missing
}

// mediaIntegrityResolveFile turns an archived path into the video file to check:
// a folder is resolved to its largest video file, exactly like ProbeBest.
func mediaIntegrityResolveFile(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("empty path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("cannot read the file: %w", err)
	}
	if info.Mode().IsRegular() {
		return path, nil
	}
	if !info.IsDir() {
		return "", errors.New("the path is neither a file nor a folder")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", fmt.Errorf("cannot read the folder: %w", err)
	}
	bestPath := ""
	bestSize := int64(-1)
	for _, entry := range entries {
		candidate := filepath.Join(path, entry.Name())
		candidateInfo, statErr := os.Stat(candidate)
		if statErr != nil || !candidateInfo.Mode().IsRegular() {
			continue
		}
		extension := strings.TrimPrefix(strings.ToLower(filepath.Ext(entry.Name())), ".")
		if !videoExtensions[extension] {
			continue
		}
		if bestSize < 0 || candidateInfo.Size() > bestSize {
			bestSize = candidateInfo.Size()
			bestPath = candidate
		}
	}
	if bestPath == "" {
		return "", errors.New("the folder contains no video file")
	}
	return bestPath, nil
}

// mediaIntegrityLimitedBuffer keeps at most limit bytes of the tool output.
type mediaIntegrityLimitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *mediaIntegrityLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			_, _ = b.buf.Write(p[:room])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else {
		b.truncated = true
	}
	return len(p), nil
}

func (b *mediaIntegrityLimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	content := b.buf.String()
	if b.truncated {
		// Only the beginning of the output is kept, so the last line is cut in
		// the middle. A truncated line matches no known message: a harmless
		// timestamp warning cut after "invalid, non" looked like a decode
		// error and sent a healthy episode to the recycle bin and to the
		// re-download. The incomplete line is not evidence either way, so it
		// is dropped and the complete lines before it are judged as usual.
		if last := strings.LastIndexByte(content, '\n'); last >= 0 {
			content = content[:last]
		} else {
			content = ""
		}
	}
	return content
}

// mediaIntegrityBenignOutput reports whether an ffmpeg line says nothing about
// the file being read. Two cases: the line comes from the null muxer, the sink
// the check itself writes to, whose messages describe the output it builds and
// never the source; or it only complains about the timestamps of that output,
// which the check now asks the muxer to pass through, but older ffmpeg may
// still report. The source is what matters, not the wording: a new complaint of
// the sink must not be read as damage to a healthy file.
func mediaIntegrityBenignOutput(line string) bool {
	trimmed := strings.TrimSpace(line)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "[null @") {
		return true
	}
	return strings.Contains(lower, "non monotonically increasing dts to muxer") ||
		strings.Contains(lower, "non-monotonous dts in output stream")
}

// mediaIntegrityDetail turns ffmpeg's multi-line stderr into one readable line,
// leaving out the warnings about the output timestamps that say nothing about
// the file itself. An empty result means ffmpeg found no problem worth naming.
func mediaIntegrityDetail(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || mediaIntegrityBenignOutput(line) {
			continue
		}
		kept = append(kept, line)
		if len(kept) == 4 {
			break
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return miTruncateRunes(strings.Join(kept, " · "), mediaIntegrityDetailLimit)
}

// mediaIntegrityDecodeTimeoutFor is the wall time a full decode of a file of
// runtimeSeconds may take: the base bound for short files, more for long ones
// on slow hardware, and a cap so a stalled read cannot pin the worker forever.
func mediaIntegrityDecodeTimeoutFor(runtimeSeconds int64) time.Duration {
	timeout := mediaIntegrityDecodeTimeout
	if runtimeSeconds > 0 {
		// The multiplier is capped before it is applied, so a nonsense
		// duration from a broken header cannot overflow the multiplication.
		capSeconds := int64(mediaIntegrityDecodeTimeoutMax / (time.Second * mediaIntegrityDecodeSlowFactor))
		if runtimeSeconds > capSeconds {
			return mediaIntegrityDecodeTimeoutMax
		}
		if scaled := time.Duration(runtimeSeconds) * time.Second * mediaIntegrityDecodeSlowFactor; scaled > timeout {
			timeout = scaled
		}
	}
	if timeout > mediaIntegrityDecodeTimeoutMax {
		return mediaIntegrityDecodeTimeoutMax
	}
	return timeout
}

// mediaIntegrityUsesQuickDecode reports whether the file is checked without
// decoding every frame: only 4K/UHD files, and only when the option is on.
func mediaIntegrityUsesQuickDecode(enabled bool, info MediaInfo) bool {
	return enabled && info.Resolution() == "2160p"
}

// mediaIntegrityFrameMode is the option that keeps the null muxer from
// complaining about the timestamps it is handed. With a variable frame rate the
// muxer passes the decoded timestamps through instead of rebuilding them, so a
// healthy source with repeated or out-of-order timestamps stays silent; the
// file is still decoded frame by frame. -fps_mode is the current spelling,
// ffmpeg 4.x (the one on Ubuntu 22.04) only knows -vsync.
var mediaIntegrityFrameMode = sync.OnceValue(func() string {
	command := exec.Command("ffmpeg", "-hide_banner", "-nostdin", "-fps_mode", "vfr", "-version")
	if err := command.Run(); err == nil {
		return "-fps_mode"
	}
	return "-vsync"
})

// mediaIntegrityDecodeArgs is the ffmpeg command line of the check. The quick
// mode adds -skip_frame nokey before the input: the whole file is still read
// and demuxed, but only keyframes are decoded, which is an order of magnitude
// faster on 4K and still finds truncation and unreadable data.
func mediaIntegrityDecodeArgs(file string, quick bool, frameMode string) []string {
	args := []string{
		"-nostdin",
		"-hide_banner",
		"-nostats",
		"-v", "error",
		"-protocol_whitelist", "file,pipe,data,crypto",
	}
	if quick {
		// Frame threading and -skip_frame nokey together make the HEVC
		// decoder report "PPS changed between slices" on healthy files, so the
		// quick check decodes on one thread. Only keyframes are decoded, so
		// the cost stays low and the read of the file dominates anyway.
		args = append(args, "-threads", "1", "-skip_frame", "nokey")
	}
	return append(args,
		"-i", file,
		// Video and audio are decoded. Subtitle streams are not: the null
		// muxer has no subtitle encoder, and copying them would read the whole
		// file a second time. ffprobe already validates their presence.
		"-map", "0:v?",
		"-map", "0:a?",
		// The sink is told to pass the decoded timestamps through: without
		// this, it rebuilds them and reports every repetition to stderr, which
		// says nothing about the file. A healthy episode with out-of-order
		// frames wrote thousands of those lines, enough to hide a real decode
		// error behind them.
		frameMode, "vfr",
		"-f", "null",
		"-",
	)
}

// mediaIntegrityDecode decodes the file with ffmpeg without writing anything,
// within the given bound. It reports "ok", "damaged", "unreadable" or
// "canceled". Only a message about the file itself counts as damage: the
// complaints about the timestamps of the output are dropped by
// mediaIntegrityDetail.
func mediaIntegrityDecode(parent context.Context, file string, timeout time.Duration, quick bool) (string, string) {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = mediaIntegrityDecodeTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, "ffmpeg", mediaIntegrityDecodeArgs(file, quick, mediaIntegrityFrameMode())...)
	stderr := &mediaIntegrityLimitedBuffer{limit: 64 * 1024}
	command.Stderr = stderr
	err := command.Run()
	detail := mediaIntegrityDetail(stderr.String())
	if ctx.Err() == context.DeadlineExceeded {
		// A timeout is not proof of damage: a large file on slow hardware or a
		// slow disk can just be slow. It stays a problem to look at and is
		// retried later, but it is not called broken.
		return "unreadable", fmt.Sprintf("the check did not finish within %s", logging.HumanDuration(int64(timeout/time.Second)))
	}
	if parent.Err() != nil {
		return "canceled", ""
	}
	if err != nil {
		if mediaIntegrityStoppedBySignal(err) {
			// A decoder stopped by a signal did not finish its work, so the
			// file was not read: nothing can be said about its health. The
			// parent context is still alive here (a cancelled parent was
			// handled above), so this is not a shutdown: record the file as
			// unreadable and let the caller advance, or a decoder that is
			// killed on every pass would wedge the scan on this one file
			// forever. The existing later retry for unreadable files applies.
			return "unreadable", "the check was stopped before it could finish"
		}
		if detail == "" {
			detail = err.Error()
		}
		return "damaged", detail
	}
	if detail != "" {
		return "damaged", detail
	}
	return "ok", ""
}

// mediaIntegrityStoppedBySignal reports whether the decoder was stopped from
// outside instead of failing on the file. ffmpeg exits with 255 and writes
// nothing when it receives SIGTERM or SIGINT, which is what happens when the
// daemon is restarted: systemd signals every process of the service and the
// child gets the signal together with Gextto. A process killed without a
// handler reports no exit code at all. Neither case is proof of damage.
func mediaIntegrityStoppedBySignal(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	code := exit.ExitCode()
	return code == -1 || code == 255
}

// mediaIntegrityCheckPath validates the container with ffprobe and then decodes
// the file with ffmpeg. When the quick check is on, a 4K file is read end to end
// but only its keyframes are decoded.
func mediaIntegrityCheckPath(ctx context.Context, path string, quick4K bool) (string, string) {
	file, err := mediaIntegrityResolveFile(path)
	if err != nil {
		return "unreadable", err.Error()
	}
	info, err := probeFileWithinContext(ctx, file, mediaIntegrityProbeTimeout)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return "canceled", ""
		}
		return "damaged", "ffprobe: " + err.Error()
	}
	if ctx != nil && ctx.Err() != nil {
		return "canceled", ""
	}
	quick := mediaIntegrityUsesQuickDecode(quick4K, info)
	return mediaIntegrityDecode(ctx, file, mediaIntegrityDecodeTimeoutFor(info.RuntimeSeconds), quick)
}

// ---------------------------------------------------------------------------
// Scan
// ---------------------------------------------------------------------------

// mediaIntegrityStatusFor reads the persisted state and the live job state.
func mediaIntegrityStatusFor(s *AppState) MediaIntegrityStatus {
	status := MediaIntegrityStatus{OK: true}
	status.Missing = mediaIntegrityMissingTools()
	status.Available = len(status.Missing) == 0
	if s.db != nil {
		state := s.db.LoadMediaIntegrityState()
		status.Done = state.Done
		status.Total = state.Total
		status.Checked = state.Checked
		status.Cursor = state.Cursor
		status.Current = state.Current
		status.StartedAt = state.StartedAt
		status.FinishedAt = state.FinishedAt
		if problems, err := s.db.MediaIntegrityProblems(); err == nil {
			status.Problems = problems
			// The panel shows how many files are damaged and how many could
			// not be read now, not only the ones found again in this pass: an
			// unchanged problem is skipped but still listed.
			status.Damaged, status.Unreadable = 0, 0
			for _, problem := range problems {
				if problem.Status == "damaged" {
					status.Damaged++
				} else {
					status.Unreadable++
				}
			}
		}
	}
	if s.jobs != nil {
		for _, job := range s.jobs.List(mediaIntegrityJobKind, "") {
			if !job.finished() {
				status.Running = true
				break
			}
		}
	}
	return status
}

// beginMediaIntegrityScan initialises (or resumes) the run and starts the job.
// It returns the existing job when one is already running.
func beginMediaIntegrityScan(s *AppState, restart bool, limit int) (*Job, bool, error) {
	job, created := s.jobs.Create(mediaIntegrityJobKind, mediaIntegrityJobKind)
	if !created {
		return job, false, nil
	}
	state := s.db.LoadMediaIntegrityState()
	manifestPath := ""
	if cfg := latestConfig(s); cfg != nil {
		manifestPath = strings.TrimSpace(cfg.Settings[mediaIntegrityVerifiedManifestSetting])
	}
	fingerprint := mediaIntegrityManifestFingerprint(manifestPath)
	switch {
	case restart:
		// Forget every outcome: the next pass probes the whole library.
		if err := s.db.ClearMediaIntegrityChecks(); err != nil {
			s.jobs.Fail(job.ID, err)
			return nil, false, err
		}
		state = MediaIntegrityState{Force: true, ManifestFingerprint: fingerprint}
	case state.Done:
		// A completed pass is over: start a new one that skips the files
		// already checked and unchanged.
		state = MediaIntegrityState{Force: false, ManifestFingerprint: fingerprint}
	case !state.Force && state.ManifestFingerprint != fingerprint:
		// A new or updated external report: the next run applies its entries.
		// A pass already under way keeps its cursor and its checked files; only
		// its total is recomputed after the new entries are marked.
		state.ManifestFingerprint = fingerprint
		state.Total = 0
		if state.Checked == 0 {
			state.Cursor = ""
			state.Done = false
			state.Current = ""
			state.FinishedAt = ""
		}
	case state.Total == 0:
		// Fresh state, or an empty library: keep the force flag (a forced pass
		// must stay forced) and start from the beginning.
		state.Cursor = ""
		state.Checked = 0
		state.Done = false
		state.Current = ""
		state.FinishedAt = ""
		state.ManifestFingerprint = fingerprint
	}
	state.Running = true
	state.Done = false
	state.Current = ""
	state.FinishedAt = ""
	if err := s.db.SaveMediaIntegrityState(state); err != nil {
		s.jobs.Fail(job.ID, err)
		return nil, false, err
	}
	if err := s.jobs.Start(job.ID, func(ctx context.Context, jobID string) {
		report, err := runMediaIntegrityScan(ctx, s, jobID, limit)
		if err != nil {
			s.jobs.Fail(jobID, err)
			return
		}
		s.jobs.SetResult(jobID, report)
	}); err != nil {
		s.jobs.Fail(job.ID, err)
		return nil, false, err
	}
	return job, true, nil
}

// runMediaIntegrityScan walks the library one file at a time, saving its
// position after every file.
func runMediaIntegrityScan(ctx context.Context, s *AppState, jobID string, limit int) (map[string]any, error) {
	state := s.db.LoadMediaIntegrityState()
	state.Running = true
	state.Done = false
	state.FinishedAt = ""
	if state.Total == 0 {
		// A new pass prepares its queue here, not in the HTTP request: reading
		// the external report and counting the files touches the disk and can
		// be slow on a network library.
		if err := s.db.PruneMediaIntegrityChecks(); err != nil {
			return nil, err
		}
		if !state.Force {
			if cfg := latestConfig(s); cfg != nil {
				manifestPath := strings.TrimSpace(cfg.Settings[mediaIntegrityVerifiedManifestSetting])
				if manifestPath != "" {
					entries, err := loadMediaIntegrityVerifiedManifest(manifestPath)
					if err != nil {
						logging.Warn("🧪 The external verified-file report could not be read", "path", manifestPath, "error", err)
					} else if marked, err := s.db.ApplyMediaIntegrityManifest(entries); err != nil {
						logging.Warn("🧪 The external verified-file report could not be applied", "path", manifestPath, "error", err)
					} else if marked > 0 {
						logging.Info(fmt.Sprintf("🧪 %s already verified outside Gextto were marked as checked", countLabel(marked, "file", "files")))
					}
				}
			}
		}
		total, err := s.db.CountMediaIntegrityTargets(state.Force)
		if err != nil {
			return nil, err
		}
		// A pass already under way counts the files checked so far as well;
		// a fresh pass starts from zero.
		state.Total = state.Checked + total
		state.StartedAt = time.Now().Format(time.RFC3339)
	}
	if state.Total > 0 && state.Checked > state.Total {
		state.Total = state.Checked
	}
	if err := s.db.SaveMediaIntegrityState(state); err != nil {
		return nil, err
	}
	// The start of a pass is written once, when the pass begins; a run that
	// picks it up again after a stop says so, so the "stopped" line always has
	// a matching line when the check comes back. The periodic runs in between
	// are reported by their own summary line, not by one more start line.
	resumedAfterStop := state.Stopped
	state.Stopped = false
	switch {
	case state.Checked == 0:
		logging.Info("🧪 Media integrity check started: the library is verified one file at a time")
	case resumedAfterStop:
		position := countLabel(state.Checked, "file", "files")
		if state.Total > 0 {
			position += " of " + countLabel(state.Total, "file", "files")
		}
		logging.Info(fmt.Sprintf("🧪 Media integrity check resumed: %s already checked", position))
	}
	startedAt := time.Now()
	checkedThisRun := 0
	quick4K := mediaIntegrityQuick4K(latestConfig(s))
	// The domains of the damaged files sent back to the downloads: the search
	// starts as soon as this run ends, so a file found damaged does not wait
	// for the whole library to be checked.
	searchDomains := map[string]struct{}{}
	for {
		if ctx.Err() != nil {
			break
		}
		targets, next, err := s.db.MediaIntegrityTargets(state.Cursor, 1, state.Force)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			state.Done = true
			state.Cursor = next
			break
		}
		target := targets[0]
		state.Current = target.Label()
		if err := s.db.SaveMediaIntegrityState(state); err != nil {
			return nil, err
		}
		if jobID != "" && state.Total > 0 {
			s.jobs.SetProgress(jobID, float64(state.Checked)/float64(state.Total), target.Label())
		}
		status, detail := mediaIntegrityCheckPath(ctx, target.Path, quick4K)
		if status == "interrupted" && ctx.Err() == nil {
			// A stopped decoder with a live parent context is not proof of
			// damage and not a shutdown: treat it as unreadable so the file
			// is recorded, the cursor advances and the scan is not wedged.
			status = "unreadable"
			if detail == "" {
				detail = "the check was stopped before it could finish"
			}
		}
		if ctx.Err() != nil || status == "canceled" || status == "interrupted" {
			// Nothing was learned about the file: it keeps its position so the
			// next pass checks it again, and no outcome is recorded.
			break
		}
		check := mediaIntegrityCheckFromTarget(target, status, detail)
		if err := s.db.SaveMediaIntegrityCheck(check); err != nil {
			return nil, err
		}
		switch status {
		case "damaged":
			// ffmpeg's own lines ("[h264 @ 0x55…] error while decoding MB…")
			// mean nothing to most people: the sentence says what was found,
			// the decoder's words follow as a detail.
			logging.Warn(fmt.Sprintf("🧪 The file of «%s» looks damaged: it cannot be played through without errors", target.Label()),
				"details", detail)
			if domain := mediaIntegrityRedownload(s, target); domain != "" {
				searchDomains[domain] = struct{}{}
			}
		case "unreadable":
			// Not proof of damage: the file was too slow to read within the
			// bound. It is retried later, and the log does not call it broken.
			logging.Warn(fmt.Sprintf("🧪 The file of «%s» could not be checked and will be retried later: %s", target.Label(), detail))
		}
		state.Checked++
		checkedThisRun++
		state.Cursor = next
		if err := s.db.SaveMediaIntegrityState(state); err != nil {
			return nil, err
		}
		if jobID != "" && state.Total > 0 {
			s.jobs.SetProgress(jobID, clampFloat(float64(state.Checked)/float64(state.Total), 0, 1), target.Label())
		}
		if next == "done" {
			state.Done = true
			break
		}
		if limit > 0 && checkedThisRun >= limit {
			// A periodic pass checks a few files and leaves the rest to the
			// next interval.
			break
		}
		if !sleepMediaIntegrity(ctx, mediaIntegrityPause) {
			break
		}
	}
	// The search for the damaged files starts now, as soon as this run ends.
	mediaIntegrityRequestSearches(s, searchDomains)
	state.Running = false
	state.Current = ""
	state.FinishedAt = time.Now().Format(time.RFC3339)
	// A run canceled from the panel leaves the pass where it is and says so on
	// the next start; the periodic end of a run is not a stop.
	state.Stopped = ctx.Err() != nil
	if err := s.db.SaveMediaIntegrityState(state); err != nil {
		return nil, err
	}
	// The summary counts the problems that are in the library now, split by
	// status, exactly like the panel: a file that timed out is not counted as
	// damaged, and a file already replaced no longer counts.
	damaged, unreadable := 0, 0
	if problems, err := s.db.MediaIntegrityProblems(); err != nil {
		logging.Debug("media check: the problem list could not be read for the summary", "error", err)
	} else {
		for _, problem := range problems {
			if problem.Status == "damaged" {
				damaged++
			} else {
				unreadable++
			}
		}
	}
	report := map[string]any{
		"ok":               true,
		"checked":          state.Checked,
		"checked_this_run": checkedThisRun,
		"total":            state.Total,
		"damaged":          damaged,
		"unreadable":       unreadable,
		"done":             state.Done,
		"canceled":         ctx.Err() != nil,
		"started_at":       state.StartedAt,
		"finished_at":      state.FinishedAt,
		"duration_secs":    int64(time.Since(startedAt).Seconds()),
	}
	switch {
	case ctx.Err() != nil && checkedThisRun == 0:
		// Stopped by a restart before it checked anything: the same counts as
		// the last line, nothing to tell.
		logging.Debug(fmt.Sprintf("🧪 Media integrity check stopped: %s", mediaIntegritySummary(state.Checked, damaged, unreadable, false)))
	case ctx.Err() != nil:
		logging.Info(fmt.Sprintf("🧪 Media integrity check stopped: %s", mediaIntegritySummary(state.Checked, damaged, unreadable, false)))
	case state.Done:
		logging.Info(fmt.Sprintf("🧪 Media integrity check finished: %s", mediaIntegritySummary(state.Checked, damaged, unreadable, false)))
	case checkedThisRun > 0:
		// The periodic runs check a few files each, every half hour: a line
		// per run repeated the same counts all day. A damaged file has its
		// own warning already; the progress gets a line every
		// mediaIntegrityProgressEvery files.
		line := fmt.Sprintf("🧪 Media integrity check: %s", mediaIntegritySummary(state.Checked, damaged, unreadable, true))
		if mediaIntegrityProgressDue(state.Checked-checkedThisRun, state.Checked) {
			logging.Info(line)
		} else {
			logging.Debug(line)
		}
	}
	return report, nil
}

// mediaIntegrityProgressEvery is how many checked files earn a progress line.
const mediaIntegrityProgressEvery = 50

// mediaIntegrityProgressDue reports a run that crossed a multiple of
// mediaIntegrityProgressEvery checked files.
func mediaIntegrityProgressDue(before, after int) bool {
	return after/mediaIntegrityProgressEvery > before/mediaIntegrityProgressEvery
}

// mediaIntegritySummary is the tail of the summary line: how many files were
// checked, which ones are damaged and which ones could not be read. Only the
// counts that happened are named, so the line stays one readable sentence.
func mediaIntegritySummary(checked, damaged, unreadable int, soFar bool) string {
	checkedLabel := "checked"
	if soFar {
		checkedLabel = "checked so far"
	}
	summary := fmt.Sprintf("%s %s, %s found damaged",
		countLabel(checked, "file", "files"), checkedLabel, countLabel(damaged, "file", "files"))
	if unreadable > 0 {
		summary += fmt.Sprintf(", %s could not be read",
			countLabel(unreadable, "file", "files"))
	}
	return summary
}

// sleepMediaIntegrity waits for d, returning false when the job was canceled.
func sleepMediaIntegrity(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// clampFloat keeps value inside [low, high].
func clampFloat(value, low, high float64) float64 {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

// EpisodeCurrentRelease reconstructs the release stored on an episode row so a
// re-download can blocklist it and search for a different copy.
func (d *Database) EpisodeCurrentRelease(series string, season, episode int64) (models.Release, bool, error) {
	var title, magnet, hash string
	err := d.db.QueryRow(`SELECT COALESCE(e.title,''), COALESCE(e.magnet_link,''), COALESCE(e.magnet_hash,'')
		FROM episodes e JOIN series s ON s.id=e.series_id
		WHERE lower(s.name)=lower(?1) AND e.season=?2 AND e.episode=?3`,
		series, season, episode).Scan(&title, &magnet, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Release{}, false, nil
	}
	if err != nil {
		return models.Release{}, false, err
	}
	release := models.Release{Title: title, Kind: "series", Magnet: magnet}
	if strings.TrimSpace(release.Magnet) == "" && strings.TrimSpace(hash) != "" {
		release.Magnet = "magnet:?xt=urn:btih:" + hash
	}
	seriesName, seasonValue, episodeValue := series, season, episode
	release.Series = &seriesName
	release.Season = &seasonValue
	release.Episode = &episodeValue
	return release, true, nil
}

// MovieCurrentRelease reconstructs the release stored on a movie row.
func (d *Database) MovieCurrentRelease(id int64) (models.Release, bool, error) {
	var title, magnet, hash string
	var year int64
	err := d.db.QueryRow(`SELECT COALESCE(NULLIF(title,''), COALESCE(name,'')), COALESCE(year,0),
		COALESCE(magnet_link,''), COALESCE(magnet_hash,'') FROM movies WHERE id=?1`, id).
		Scan(&title, &year, &magnet, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Release{}, false, nil
	}
	if err != nil {
		return models.Release{}, false, err
	}
	release := models.Release{Title: title, Kind: "movie", Magnet: magnet}
	if strings.TrimSpace(release.Magnet) == "" && strings.TrimSpace(hash) != "" {
		release.Magnet = "magnet:?xt=urn:btih:" + hash
	}
	if year > 0 {
		release.Year = &year
	}
	return release, true, nil
}

// MovieProcessedPath returns the archived path of a movie, when known.
func (d *Database) MovieProcessedPath(id int64) (string, error) {
	var path string
	err := d.db.QueryRow(`SELECT COALESCE(t.processed_path,'') FROM movies m
		JOIN torrent_meta t ON lower(t.hash)=lower(m.magnet_hash) WHERE m.id=?1`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return path, err
}
