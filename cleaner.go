package gextto

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// ErrInferiorDuplicate is returned when an incoming release is discarded
// because an existing file is equal or superior in quality.
var ErrInferiorDuplicate = errors.New("release inferior to existing file")

// IndexArchive implements `index_archive`: scans an archive folder
// recursively, groups video files by `(season, episode)` and keeps the file
// with the highest score. It implements the legacy
// `_best_quality_in_path`/`episode_archive_presence` helpers.
func IndexArchive(seriesName, archivePath string, cfg *Config) models.ArchiveQualityIndex {
	index := models.ArchiveQualityIndex{Best: map[[2]int64]models.ArchiveQuality{}}
	settings := map[string]string{}
	if cfg != nil {
		settings = cfg.Settings
	}
	if archivePath == "" {
		return index
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return index
	}
	pattern, err := utils.CachedRegex(
		`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})`,
	)
	if err != nil {
		return index
	}
	normalized := NormalizeSeriesName(seriesName)
	files, err := VideoFiles(archivePath)
	if err != nil {
		return index
	}
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		season := int64(0)
		episode := int64(0)
		matched := false
		captures := pattern.FindStringSubmatch(name)
		if captures != nil {
			fileSeries := cleanerCapture(pattern, captures, "name")
			if fileSeries != "" && SeriesNamesMatch(normalized, fileSeries) {
				seasonRaw := cleanerCapture(pattern, captures, "s", "ns")
				episodeRaw := cleanerCapture(pattern, captures, "e")
				if seasonRaw != "" && episodeRaw != "" {
					s, errS := strconv.ParseInt(seasonRaw, 10, 64)
					e, errE := strconv.ParseInt(episodeRaw, 10, 64)
					if errS == nil && errE == nil {
						season = s
						episode = e
						matched = true
					}
				}
			}
		}
		if !matched {
			idSeries, idSeason, idEpisode, ok := extractEpisodeIdentityFromPath(file, name)
			if ok && SeriesNamesMatch(normalized, idSeries) {
				season = idSeason
				episode = idEpisode
				matched = true
			}
		}
		if !matched {
			continue
		}
		quality := ParseQuality(name)
		score := ScoreQuality(&quality, settings)
		if cfg != nil {
			// Keep the archive score on the same basis as the acquisition score
			// (size included); comparing a size/health-enhanced candidate with a
			// quality-only old score caused false upgrades.
			score = cfg.FileScore(file, "series", seriesName)
		}
		key := [2]int64{season, episode}
		existing, found := index.Best[key]
		if !found || score > existing.Score {
			index.Best[key] = models.ArchiveQuality{Quality: quality, Score: score, Path: file}
		}
	}
	return index
}

// qualityUpgradeAllowed reports whether the semantic upgrade rules allow `new`
// to replace `old`. When candidateQuality carries the approved release, the
// score-only rule also requires a technical gain: the same rule the acquisition
// decision applies, so a bigger file or a preferred subtitle cannot replace a
// copy of the same quality after the download. Callers that only have the two
// file names (archive maintenance) keep the source-aware rule.
func qualityUpgradeAllowed(newQuality, oldQuality, candidateQuality *models.Quality, newScore, oldScore, minDiff int64, settings map[string]string) bool {
	if candidateQuality != nil {
		return upgradeReasonWith(newQuality, oldQuality, newScore, oldScore, minDiff, settings) != ""
	}
	return sourceAwareUpgradeReason(newQuality, oldQuality, newScore, oldScore, minDiff, settings) != ""
}

// audioDowngradeAtSameResolution reports a candidate whose audio is worse than
// the existing copy without a resolution improvement. Such a file must not
// replace the archived one merely because its size or group score is higher.
func audioDowngradeAtSameResolution(newQuality, oldQuality *models.Quality) bool {
	if newQuality == nil || oldQuality == nil {
		return false
	}
	// Only an explicitly recognised, worse audio track counts: an archive name
	// that omits the audio tag must not turn a better incoming file into a
	// downgrade by accident.
	return newQuality.AudioTier() > 0 &&
		newQuality.ResolutionRank() <= oldQuality.ResolutionRank() &&
		newQuality.AudioRank() < oldQuality.AudioRank()
}

// languageMatch implements the `LanguageMatch` enum.
type languageMatch int

const (
	languagePreferred languageMatch = iota
	languageOther
	languageUnknown
)

// languageMatchFor classifies the language declared by a file name. Unknown
// when no language tag is present (no preference is applied then).
func languageMatchFor(name, preferred string) languageMatch {
	preferred = strings.ToLower(strings.TrimSpace(preferred))
	if preferred == "" {
		return languageUnknown
	}
	quality := ParseQuality(name)
	detected := []string{}
	if quality.IsIta {
		detected = append(detected, "ita")
	}
	if strings.TrimSpace(quality.Language) != "" {
		detected = append(detected, strings.ToLower(quality.Language))
	}
	for _, code := range quality.Languages {
		detected = append(detected, strings.ToLower(code))
	}
	kept := detected[:0]
	for _, code := range detected {
		if code != "" {
			kept = append(kept, code)
		}
	}
	detected = kept
	if len(detected) == 0 {
		return languageUnknown
	}
	matches := func(code string) bool {
		return code == preferred ||
			(preferred == "ita" && code == "it") ||
			(preferred == "eng" && code == "en") ||
			(preferred == "spa" && code == "es") ||
			(preferred == "deu" && code == "de") ||
			(preferred == "fra" && code == "fr")
	}
	for _, code := range detected {
		if matches(code) {
			return languagePreferred
		}
	}
	return languageOther
}

// removeEmptyParents removes emptied directories after a move, stopping before
// the series/movie root (parity with EXTTO).
func removeEmptyParents(path, stopAt string) {
	directory := filepath.Dir(path)
	for {
		if directory == stopAt || !cleanerPathWithin(directory, stopAt) {
			break
		}
		entries, err := os.ReadDir(directory)
		empty := err == nil && len(entries) == 0
		if !empty || os.Remove(directory) != nil {
			break
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
		directory = parent
	}
}

// cleanerPathWithin reports whether child is lexically inside ancestor.
func cleanerPathWithin(child, ancestor string) bool {
	rel, err := filepath.Rel(ancestor, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// localPath reports whether a path is a local filesystem path (not a URL).
func localPath(path string) bool {
	value := strings.ToLower(path)
	for _, prefix := range []string{"http://", "https://", "ftp://", "smb://", "nfs://"} {
		if strings.HasPrefix(value, prefix) {
			return false
		}
	}
	return true
}

// duplicateTarget builds a unique destination inside the trash folder.
func duplicateTarget(trash, file string) string {
	name := ""
	if base, ok := cleanerName(file); ok {
		name = base
	}
	candidate := filepath.Join(trash, name)
	if !cleanerExists(candidate) {
		return candidate
	}
	stem := cleanerFileStem(file)
	if stem == "" {
		stem = "duplicate"
	}
	extension := cleanerFileExtension(file)
	for index := 1; index <= 10000; index++ {
		candidate := filepath.Join(trash, fmt.Sprintf("%s__duplicate_%d%s", stem, index, extension))
		if !cleanerExists(candidate) {
			return candidate
		}
	}
	// Pathological: thousands of duplicates already present. Fall back to a
	// random suffix so the loop always terminates instead of spinning forever.
	return filepath.Join(trash, fmt.Sprintf("%s__duplicate_%s%s", stem, randomToken(), extension))
}

// handleDuplicate removes a duplicate file according to the cleanup action.
func handleDuplicate(file string, cfg *Config) error {
	file = filepath.Clean(file)
	if hasParentComponent(file) {
		return fmt.Errorf("invalid path: %s", file)
	}
	if cfg.CleanupAction == "delete" {
		if err := os.Remove(file); err != nil {
			return err
		}
	} else {
		// ResolveTrashPath always yields a usable directory (configured trash_path
		// or <data>/trash); MoveToTrash creates it when missing.
		if _, err := MoveToTrash(file, cfg.ResolveTrashPath()); err != nil {
			return err
		}
	}
	// A replacement or an inferior copy takes its companions with it. Leaving
	// them behind makes an upgrade keep the old subtitles beside the new video.
	_, err := DiscardSidecars(file, cfg)
	return err
}

// logInferiorCopiesReplaced logs one line for the copies of one old file (the
// same name in more than one folder of the library).
func logInferiorCopiesReplaced(cfg *Config, files []string, replacement string) {
	if len(files) == 0 {
		return
	}
	action := "is in the trash"
	if cfg.CleanupAction == "delete" {
		action = "was deleted"
	}
	copies := ""
	if len(files) > 1 {
		copies = fmt.Sprintf(" (%d copies in different folders)", len(files))
		action = "are in the trash"
		if cfg.CleanupAction == "delete" {
			action = "were deleted"
		}
	}
	logging.Info(fmt.Sprintf("🗑️ Replaced with a better version: «%s»; the old file «%s»%s %s",
		filepath.Base(replacement), filepath.Base(files[0]), copies, action))
	for _, file := range files {
		logging.Debug("inferior file replaced", "file", file, "replacement", replacement)
	}
}

// logRemovedFiles logs one "replaced" line per removed file name. Used by the
// callers that do not emit a combined upgrade line of their own (background
// cleanup and post-processing); the completion handler logs a single line.
func logRemovedFiles(cfg *Config, files []string, replacement string) {
	var order []string
	byName := map[string][]string{}
	for _, file := range files {
		name := filepath.Base(file)
		if _, seen := byName[name]; !seen {
			order = append(order, name)
		}
		byName[name] = append(byName[name], file)
	}
	for _, name := range order {
		logInferiorCopiesReplaced(cfg, byName[name], replacement)
	}
}

// MoveToTrash moves a file or directory to the trash with a unique name; it
// falls back to a recursive copy + remove when the trash is on another
// filesystem (a plain rename fails with EXDEV, typical with a NAS).
func MoveToTrash(source, trash string) (string, error) {
	source = filepath.Clean(source)
	trash = filepath.Clean(trash)
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return "", err
	}
	// A trash folder equal to or inside the source makes the cross-device copy
	// fallback recurse into itself until the disk is full. Refuse it up front.
	if SamePath(source, trash) || pathWithin(trash, source) {
		return "", fmt.Errorf("trash path %q is inside the source %q", trash, source)
	}
	if hasParentComponent(source) {
		return "", fmt.Errorf("invalid source path %q", source)
	}
	target := duplicateTarget(trash, source)
	if hasParentComponent(target) {
		return "", fmt.Errorf("invalid target path %q", target)
	}
	renameErr := os.Rename(source, target)
	if renameErr == nil {
		touchTrashEntry(target)
		recordTrashMove(trash, source, target)
		return target, nil
	}
	// Only a cross-device rename needs the copy fallback. Any other failure
	// (permissions, invalid argument, target missing) must be reported, not
	// turned into a copy that can misbehave.
	if !errors.Is(renameErr, syscall.EXDEV) {
		return "", renameErr
	}
	// Copy into a hidden sibling first. The final rename makes the complete
	// trash entry visible atomically, so an interrupted cross-filesystem copy
	// cannot look like a valid archived duplicate.
	base := "item"
	if name, ok := cleanerName(target); ok && name != "" {
		base = name
	}
	partial := filepath.Join(trash, fmt.Sprintf(".%s.gextto-trash-%s", base, backupUUID()))
	if err := copyRecursive(source, partial); err != nil {
		_ = removeAfterCopy(partial)
		return "", err
	}
	if err := os.Rename(partial, target); err != nil {
		_ = removeAfterCopy(partial)
		return "", err
	}
	if err := removeAfterCopy(source); err != nil {
		return "", err
	}
	touchTrashEntry(target)
	recordTrashMove(trash, source, target)
	return target, nil
}

// touchTrashEntry refreshes the modification time of a trash entry and its
// contents, so retention counts from the moment the entry entered the trash
// instead of the original file's mtime.
func touchTrashEntry(target string) {
	now := time.Now()
	_ = filepath.Walk(target, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chtimes(path, now, now)
		return nil
	})
}

// removeAfterCopy retries the specific ENOTEMPTY race that can happen when a
// torrent client finishes a filesystem operation while its handle is being
// removed.
func removeAfterCopy(source string) error {
	const retries = 10
	const retryDelay = 100 * time.Millisecond

	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		var err error
		if info, statErr := os.Stat(source); statErr == nil && info.IsDir() {
			err = os.RemoveAll(source)
		} else {
			err = os.Remove(source)
		}
		if err == nil {
			return nil
		}
		if _, statErr := os.Stat(source); statErr != nil {
			return nil
		}
		if cleanerIsNotEmpty(err) && attempt < retries {
			lastErr = err
			time.Sleep(retryDelay)
			continue
		}
		return err
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("remove_after_copy exhausted its retry loop")
}

// cleanerIsNotEmpty reports whether err is a DirectoryNotEmpty failure.
func cleanerIsNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}

// copyRecursive copies a file or directory tree.
func copyRecursive(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyRecursive(filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if parent := filepath.Dir(target); parent != "" {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	return cleanerCopyFile(source, target, info.Mode())
}

// cleanerCopyFile copies the contents of source into target, preserving the
// source mode ( `fs::copy`). Runs of zeros are skipped with a seek instead of
// written, so a sparse file stays sparse: a download abandoned at 20% is
// mostly holes, and copying it to a trash on another share (NFS 4.1 has no
// SEEK_HOLE) used to write tens of gigabytes of zeros to the NAS.
func cleanerCopyFile(source, target string, mode os.FileMode) error {
	source = filepath.Clean(source)
	target = filepath.Clean(target)
	if hasParentComponent(source) || hasParentComponent(target) {
		return fmt.Errorf("invalid path in copy: %s -> %s", source, target)
	}
	defer beginFileOperation(target)()
	reader, err := os.Open(source)
	if err != nil {
		return err
	}
	defer reader.Close()
	writer, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if err := copySparse(writer, reader); err != nil {
		writer.Close()
		return err
	}
	return writer.Close()
}

// sparseBlock is the granularity of hole detection: big enough to be cheap,
// small enough to catch the unfinished pieces of a torrent.
const sparseBlock = 1 << 20

// copySparse copies reader into writer, seeking over blocks made only of
// zeros. The final Truncate gives the target its full size even when the
// file ends with a hole.
func copySparse(writer *os.File, reader io.Reader) error {
	buffer := make([]byte, sparseBlock)
	zeros := make([]byte, sparseBlock)
	var size int64
	for {
		count, readErr := io.ReadFull(reader, buffer)
		if count > 0 {
			chunk := buffer[:count]
			if bytes.Equal(chunk, zeros[:count]) {
				if _, err := writer.Seek(int64(count), io.SeekCurrent); err != nil {
					return err
				}
			} else if _, err := writer.Write(chunk); err != nil {
				return err
			}
			size += int64(count)
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	return writer.Truncate(size)
}

// ResolveExistingTarget decides whether an incoming file must be discarded
// because an equal/better target already exists. It returns true when the
// incoming source was handled as a duplicate.
func ResolveExistingTarget(source, target string, newScore int64, cfg *Config, kind, title string, incoming *models.Quality) (bool, error) {
	if !cleanerExists(target) {
		return false, nil
	}
	oldScore := cfg.FileScore(target, kind, title)
	oldQuality := cleanerQualityFromPath(target)
	newQuality := cleanerQualityFromPath(source)
	if incoming != nil {
		newQuality = MergeQuality(newQuality, *incoming)
	}
	if !qualityUpgradeAllowed(&newQuality, &oldQuality, incoming, newScore, oldScore, cfg.UpgradeMinScoreDiff, cfg.Settings) {
		if err := handleDuplicate(source, cfg); err != nil {
			return true, err
		}
		return true, nil
	}
	if !cfg.CleanupUpgrades {
		return false, fmt.Errorf(
			"refusing to overwrite existing file without cleanup_upgrades: %s",
			target,
		)
	}
	if err := handleDuplicate(target, cfg); err != nil {
		return false, err
	}
	return false, nil
}

// CleanupOldEpisode removes archived files of the same series/season/episode
// that are clearly inferior to the new file.
func CleanupOldEpisode(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string) (int, error) {
	removed, err := cleanupOldEpisode(cfg, series, season, episode, newScore, newFile, archivePath, nil)
	logRemovedFiles(cfg, removed, newFile)
	return len(removed), err
}

// CleanupOldEpisodeWithQuality is used when the caller still has the approved
// release metadata. The final archive filename intentionally omits some
// release flags (notably REPACK), so technical tags parsed from the filename
// are merged with the release quality before comparing older files.
func CleanupOldEpisodeWithQuality(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string, candidateQuality models.Quality) (int, error) {
	removed, err := cleanupOldEpisode(cfg, series, season, episode, newScore, newFile, archivePath, &candidateQuality)
	logRemovedFiles(cfg, removed, newFile)
	return len(removed), err
}

// cleanupOldEpisode removes the archived files that the new release supersedes
// and returns their paths, so the caller can log a single line about the
// upgrade instead of one line per removed file.
func cleanupOldEpisode(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string, candidateQuality *models.Quality) ([]string, error) {
	if !cfg.CleanupUpgrades || !localPath(archivePath) {
		return nil, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	pattern, err := utils.CachedRegex(
		`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<season>\d{1,2})e|(?P<nseason>\d{1,2})x)(?P<episode>\d{1,4})(?:[ ._-]|$)`,
	)
	if err != nil {
		return nil, err
	}
	normalized := NormalizeSeriesName(series)
	aliases := seriesAliases(cfg, series)
	preferred := cfg.DefaultLanguage()
	var removed []string
	files, err := VideoFiles(archivePath)
	if err != nil {
		return removed, err
	}
	newName, _ := cleanerName(newFile)
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		if file == newFile || name == newName {
			continue
		}
		captures := pattern.FindStringSubmatch(name)
		epMatched := false
		if captures != nil {
			if cleanerEpisodeMatches(pattern, captures, season, episode) {
				fileSeries := cleanerCapture(pattern, captures, "name")
				if seriesNameMatchesAny(normalized, aliases, fileSeries) {
					epMatched = true
				}
			}
		}
		if !epMatched {
			idSeries, idSeason, idEpisode, ok := extractEpisodeIdentityFromPath(file, name)
			if ok && idSeason == season && idEpisode == episode && seriesNameMatchesAny(normalized, aliases, idSeries) {
				epMatched = true
			}
		}
		if !epMatched {
			continue
		}
		oldQuality := ParseQuality(name)
		oldScore := cfg.FileScore(file, "series", "")
		newQuality := cleanerQualityFromPath(newFile)
		if candidateQuality != nil {
			newQuality = MergeQuality(newQuality, *candidateQuality)
		}
		if audioDowngradeAtSameResolution(&newQuality, &oldQuality) {
			continue
		}
		if oldQuality.ResolutionRank() > 0 && oldQuality.ResolutionRank() == newQuality.ResolutionRank() {
			switch languageMatchFor(name, preferred) {
			case languagePreferred:
				if languageMatchFor(newName, preferred) == languageOther {
					continue
				}
			case languageOther:
				if languageMatchFor(newName, preferred) == languagePreferred {
					if err := handleDuplicate(file, cfg); err != nil {
						return removed, err
					}
					removeEmptyParents(file, archivePath)
					removed = append(removed, file)
					continue
				}
			}
		}
		if !qualityUpgradeAllowed(&newQuality, &oldQuality, candidateQuality, newScore, oldScore, cfg.CleanupMinScoreDiff, cfg.Settings) {
			continue
		}
		if err := handleDuplicate(file, cfg); err != nil {
			return removed, err
		}
		removeEmptyParents(file, archivePath)
		removed = append(removed, file)
	}
	return removed, nil
}

// DuplicateCandidate is a clearly inferior duplicate found in the library.
type DuplicateCandidate struct {
	Series         string `json:"series"`
	Season         int64  `json:"season"`
	Episode        int64  `json:"episode"`
	Path           string `json:"path"`
	ResolutionRank int    `json:"resolution_rank"`
	BestRank       int    `json:"best_rank"`
	// Reason is why the file is inferior: "resolution", "language", "quality"
	// (same resolution, the best copy would be an upgrade) or "identical" (a
	// second copy of the same file under another name).
	Reason string `json:"reason,omitempty"`
}

// inferiorGroupKey groups files by (directory, season, episode).
type inferiorGroupKey struct {
	directory string
	season    int64
	episode   int64
}

// inferiorFile pairs a resolution rank with a file path inside a group.
type inferiorFile struct {
	rank int
	path string
}

// FindInferiorDuplicatesInDir looks for strictly lower-resolution duplicates
// per episode inside a series folder. It is deliberately conservative: files at
// the same resolution (e.g. different languages) and files with an unrecognised
// resolution are never reported.
func FindInferiorDuplicatesInDir(series, archivePath string, protected map[string]struct{}, preferredLanguage string, aliases ...string) ([]DuplicateCandidate, error) {
	return findInferiorDuplicates(nil, series, aliases, archivePath, protected, preferredLanguage)
}

// FindSeriesDuplicatesInDir is FindInferiorDuplicatesInDir for a configured
// series: files named after one of its aliases count too, and copies at the
// same resolution are compared by quality, so an older or identical copy kept
// next to a better one is found as well.
func FindSeriesDuplicatesInDir(cfg *Config, series, archivePath string, protected map[string]struct{}) ([]DuplicateCandidate, error) {
	return findInferiorDuplicates(cfg, series, seriesAliases(cfg, series), archivePath, protected, cfg.DefaultLanguage())
}

func findInferiorDuplicates(cfg *Config, series string, aliases []string, archivePath string, protected map[string]struct{}, preferredLanguage string) ([]DuplicateCandidate, error) {
	if !localPath(archivePath) {
		return nil, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	pattern, err := utils.CachedRegex(
		`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})`,
	)
	if err != nil {
		return nil, err
	}
	normalized := NormalizeSeriesName(series)
	// Group by (folder, season, episode): the comparison only happens between
	// files in the same folder, so pack/source folders still seeding are left
	// alone.
	groups := map[inferiorGroupKey][]inferiorFile{}
	files, err := VideoFiles(archivePath)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if _, isProtected := protected[file]; isProtected {
			continue
		}
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		season := int64(0)
		episode := int64(0)
		matched := false
		captures := pattern.FindStringSubmatch(name)
		if captures != nil {
			fileSeries := cleanerCapture(pattern, captures, "name")
			if fileSeries != "" && seriesNameMatchesAny(normalized, aliases, fileSeries) {
				seasonRaw := cleanerCapture(pattern, captures, "s", "ns")
				episodeRaw := cleanerCapture(pattern, captures, "e")
				if seasonRaw != "" && episodeRaw != "" {
					s, errS := strconv.ParseInt(seasonRaw, 10, 64)
					e, errE := strconv.ParseInt(episodeRaw, 10, 64)
					if errS == nil && errE == nil {
						season = s
						episode = e
						matched = true
					}
				}
			}
		}
		if !matched {
			idSeries, idSeason, idEpisode, ok := extractEpisodeIdentityFromPath(file, name)
			if ok && seriesNameMatchesAny(normalized, aliases, idSeries) {
				season = idSeason
				episode = idEpisode
				matched = true
			}
		}
		if !matched {
			continue
		}
		quality := ParseQuality(name)
		rank := quality.ResolutionRank()
		directory := filepath.Dir(file)
		if directory == "" {
			directory = archivePath
		}
		key := inferiorGroupKey{directory: directory, season: season, episode: episode}
		groups[key] = append(groups[key], inferiorFile{rank: rank, path: file})
	}
	candidates := []DuplicateCandidate{}
	for key, grouped := range groups {
		if len(grouped) < 2 {
			continue
		}
		best := 0
		for _, item := range grouped {
			if item.rank > best {
				best = item.rank
			}
		}
		if best <= 0 {
			continue
		}
		bestHasPreferred := false
		for _, item := range grouped {
			if item.rank == best {
				if name, ok := cleanerName(item.path); ok && languageMatchFor(name, preferredLanguage) == languagePreferred {
					bestHasPreferred = true
					break
				}
			}
		}
		var sameResolution []string
		for _, item := range grouped {
			rank := item.rank
			file := item.path
			name, _ := cleanerName(file)
			lowerResolution := rank > 0 && rank < best
			wrongLanguage := bestHasPreferred && rank == best && languageMatchFor(name, preferredLanguage) == languageOther
			if lowerResolution || wrongLanguage {
				reason := "resolution"
				if !lowerResolution {
					reason = "language"
				}
				candidates = append(candidates, DuplicateCandidate{
					Series:         series,
					Season:         key.season,
					Episode:        key.episode,
					Path:           file,
					ResolutionRank: rank,
					BestRank:       best,
					Reason:         reason,
				})
			} else if rank == best {
				sameResolution = append(sameResolution, file)
			}
		}
		if cfg != nil {
			for _, file := range sameResolutionInferior(cfg, sameResolution, preferredLanguage) {
				candidates = append(candidates, DuplicateCandidate{
					Series:         series,
					Season:         key.season,
					Episode:        key.episode,
					Path:           file.path,
					ResolutionRank: best,
					BestRank:       best,
					Reason:         file.reason,
				})
			}
		}
	}
	return candidates, nil
}

// inferiorCopy is a same-resolution copy to drop and why.
type inferiorCopy struct {
	path   string
	reason string
}

// sameResolutionInferior picks, among copies of one episode at the same
// resolution, the ones to drop: those the best copy would replace by the same
// rules as a download upgrade, and second copies of the same file (same size)
// that only differ by name. A copy that would be an upgrade over the best one in
// some respect (HDR, remux, ...) is always kept, and so is a copy in the
// preferred language when the best one does not declare it.
func sameResolutionInferior(cfg *Config, files []string, preferredLanguage string) []inferiorCopy {
	if len(files) < 2 {
		return nil
	}
	type scored struct {
		path    string
		quality models.Quality
		score   int64
		size    int64
	}
	items := make([]scored, 0, len(files))
	for _, file := range files {
		name, _ := cleanerName(file)
		size, _ := SizeOfPath(file)
		items = append(items, scored{path: file, quality: ParseQuality(name), score: cfg.FileScore(file, "series", ""), size: size})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		if items[i].size != items[j].size {
			return items[i].size > items[j].size
		}
		return items[i].path < items[j].path
	})
	top := items[0]
	topPreferred := languageMatchFor(filepath.Base(top.path), preferredLanguage) == languagePreferred
	var inferior []inferiorCopy
	for _, item := range items[1:] {
		if upgradeReasonWith(&item.quality, &top.quality, item.score, top.score, cfg.CleanupMinScoreDiff, cfg.Settings) != "" {
			continue
		}
		if !topPreferred && languageMatchFor(filepath.Base(item.path), preferredLanguage) == languagePreferred {
			continue
		}
		switch {
		case upgradeReasonWith(&top.quality, &item.quality, top.score, item.score, cfg.CleanupMinScoreDiff, cfg.Settings) != "":
			inferior = append(inferior, inferiorCopy{item.path, "quality"})
		case item.size > 0 && item.size == top.size:
			inferior = append(inferior, inferiorCopy{item.path, "identical"})
		}
	}
	return inferior
}

// seriesAliases returns the aliases of a configured series, so a file named
// after one of them (often the long title of the release) is recognised as the
// series. An exact name wins over the tolerant match.
func seriesAliases(cfg *Config, series string) []string {
	if cfg == nil {
		return nil
	}
	normalized := NormalizeSeriesName(series)
	for index := range cfg.Series {
		if NormalizeSeriesName(cfg.Series[index].Name) == normalized {
			return cfg.Series[index].MatchAliases()
		}
	}
	if found := cfg.FindSeriesByName(series); found != nil {
		return found.MatchAliases()
	}
	return nil
}

// seriesNameMatchesAny reports whether fileSeries names the series or one of
// its aliases.
func seriesNameMatchesAny(series string, aliases []string, fileSeries string) bool {
	if SeriesNamesMatch(series, fileSeries) {
		return true
	}
	for _, alias := range aliases {
		if strings.TrimSpace(alias) != "" && SeriesNamesMatch(alias, fileSeries) {
			return true
		}
	}
	return false
}

// orphanThumbPattern matches a media-server thumbnail: "<video stem>-thumb.<ext>".
var orphanThumbPattern = regexp.MustCompile(`(?i)^(.+)-thumb\.(jpe?g|png|webp)$`)

// CleanupOrphanThumbs removes, below a series folder, the thumbnails whose
// video no longer exists next to them (renamed or discarded): media servers
// recreate them for the current files. Other sidecars are left alone.
func CleanupOrphanThumbs(cfg *Config, archivePath string) (int, error) {
	if !localPath(archivePath) {
		return 0, nil
	}
	if info, err := os.Stat(archivePath); err != nil || !info.IsDir() {
		return 0, nil
	}
	// Video stems per folder, read once: matching the entries covers any case
	// of the extension (.mkv, .MKV).
	stems := map[string]map[string]bool{}
	videoStems := func(directory string) map[string]bool {
		if found, ok := stems[directory]; ok {
			return found
		}
		found := map[string]bool{}
		if entries, err := os.ReadDir(directory); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() && isVideoExtension(entry.Name()) {
					found[strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))] = true
				}
			}
		}
		stems[directory] = found
		return found
	}
	removed := 0
	err := filepath.WalkDir(archivePath, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != archivePath && (strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "@")) {
				return filepath.SkipDir
			}
			return nil
		}
		match := orphanThumbPattern.FindStringSubmatch(entry.Name())
		if match == nil {
			return nil
		}
		if videoStems(filepath.Dir(path))[match[1]] {
			return nil
		}
		if err := trashOrRemove(path, cfg); err != nil {
			return err
		}
		removed++
		return nil
	})
	return removed, err
}

// CleanupInferiorDuplicatesInDir moves the inferior duplicates found by
// FindInferiorDuplicatesInDir to the trash.
func CleanupInferiorDuplicatesInDir(cfg *Config, series, archivePath string, protected map[string]struct{}) (int, error) {
	if !cfg.CleanupUpgrades {
		return 0, nil
	}
	candidates, err := FindSeriesDuplicatesInDir(cfg, series, archivePath, protected)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, candidate := range candidates {
		if err := handleDuplicate(candidate.Path, cfg); err != nil {
			return removed, err
		}
		removeEmptyParents(candidate.Path, archivePath)
		removed++
		action := "moved to the trash"
		if cfg.CleanupAction == "delete" {
			action = "deleted"
		}
		why := "a higher-resolution copy of the same episode is in the library"
		switch candidate.Reason {
		case "language":
			why = "a copy of the same episode in the preferred language is in the library"
		case "quality":
			why = "a better copy of the same episode is in the library"
		case "identical":
			why = "it is a second copy of a file already in the library"
		}
		logging.Info(fmt.Sprintf("🗑️ %s S%02dE%02d: «%s» %s — %s",
			candidate.Series, candidate.Season, candidate.Episode, filepath.Base(candidate.Path), action, why))
		logging.Debug(
			"inferior duplicate removed",
			"series", candidate.Series,
			"season", candidate.Season,
			"episode", candidate.Episode,
			"file", candidate.Path,
			"rank", candidate.ResolutionRank,
			"best", candidate.BestRank,
			"reason", candidate.Reason,
		)
	}
	return removed, nil
}

// DiscardIfInferior reports whether the incoming file must be discarded because
// an existing file of the same series/season/episode is better. When it returns
// true the incoming file has been handled as a duplicate.
func DiscardIfInferior(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string) (bool, error) {
	return discardIfInferiorWithQuality(cfg, series, season, episode, newScore, newFile, archivePath, nil)
}

// DiscardIfInferiorWithQuality is DiscardIfInferior with the release quality
// preserved across a display-name rename. In particular, normalized archive
// filenames intentionally omit markers such as REPACK, but that marker remains
// meaningful to the replacement policy.
func DiscardIfInferiorWithQuality(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string, incoming *models.Quality) (bool, error) {
	return discardIfInferiorWithQuality(cfg, series, season, episode, newScore, newFile, archivePath, incoming)
}

func discardIfInferiorWithQuality(cfg *Config, series string, season, episode, newScore int64, newFile, archivePath string, incoming *models.Quality) (bool, error) {
	if !cfg.CleanupUpgrades || !localPath(archivePath) {
		return false, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return false, nil
	}
	pattern, err := utils.CachedRegex(
		`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<season>\d{1,2})e|(?P<nseason>\d{1,2})x)(?P<episode>\d{1,4})(?:[ ._-]|$)`,
	)
	if err != nil {
		return false, err
	}
	normalized := NormalizeSeriesName(series)
	aliases := seriesAliases(cfg, series)
	preferred := cfg.DefaultLanguage()
	files, err := VideoFiles(archivePath)
	if err != nil {
		return false, err
	}
	newName, _ := cleanerName(newFile)
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		if file == newFile || name == newName {
			continue
		}
		captures := pattern.FindStringSubmatch(name)
		epMatched := false
		if captures != nil {
			if cleanerEpisodeMatches(pattern, captures, season, episode) {
				fileSeries := cleanerCapture(pattern, captures, "name")
				if seriesNameMatchesAny(normalized, aliases, fileSeries) {
					epMatched = true
				}
			}
		}
		if !epMatched {
			idSeries, idSeason, idEpisode, ok := extractEpisodeIdentityFromPath(file, name)
			if ok && idSeason == season && idEpisode == episode && seriesNameMatchesAny(normalized, aliases, idSeries) {
				epMatched = true
			}
		}
		if !epMatched {
			continue
		}
		oldQuality := ParseQuality(name)
		oldScore := cfg.FileScore(file, "series", "")
		newQuality := ParseQuality(newName)
		if incoming != nil {
			newQuality = MergeQuality(newQuality, *incoming)
		}
		if audioDowngradeAtSameResolution(&newQuality, &oldQuality) {
			if err := handleDuplicate(newFile, cfg); err != nil {
				return true, err
			}
			removeEmptyParents(newFile, archivePath)
			return true, nil
		}
		if oldQuality.ResolutionRank() > 0 && oldQuality.ResolutionRank() == newQuality.ResolutionRank() {
			switch languageMatchFor(name, preferred) {
			case languagePreferred:
				if languageMatchFor(newName, preferred) == languageOther {
					if err := handleDuplicate(newFile, cfg); err != nil {
						return true, err
					}
					removeEmptyParents(newFile, archivePath)
					return true, nil
				}
			case languageOther:
				if languageMatchFor(newName, preferred) == languagePreferred {
					return false, nil
				}
			}
		}
		if !qualityUpgradeAllowed(&newQuality, &oldQuality, incoming, newScore, oldScore, cfg.CleanupMinScoreDiff, cfg.Settings) &&
			oldScore >= saturatingAddInt64(newScore, cfg.CleanupMinScoreDiff) {
			if err := handleDuplicate(newFile, cfg); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	return false, nil
}

// cleanupOldMovie removes archived files of the same movie that are clearly
// inferior to the new file and returns their paths, so the caller can log a
// single line about the upgrade.
func cleanupOldMovie(cfg *Config, movie string, year *int64, newScore int64, newFile, archivePath string, incoming *models.Quality) ([]string, error) {
	if !cfg.CleanupUpgrades || !localPath(archivePath) {
		return nil, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	words := []string{}
	for _, word := range strings.Fields(NormalizeSeriesName(movie)) {
		if len(word) > 1 {
			words = append(words, word)
		}
	}
	preferred := cfg.DefaultLanguage()
	var removed []string
	yearPattern, err := utils.CachedRegex(`\b(19\d{2}|20\d{2})\b`)
	if err != nil {
		return nil, err
	}
	files, err := VideoFiles(archivePath)
	if err != nil {
		return removed, err
	}
	newName, _ := cleanerName(newFile)
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		if file == newFile || name == newName {
			continue
		}
		normalizedName := NormalizeSeriesName(name)
		if !cleanerContainsAllWords(normalizedName, words) {
			continue
		}
		if year != nil {
			capture := yearPattern.FindStringSubmatch(name)
			if capture == nil || capture[1] == "" {
				continue
			}
			oldYear, err := strconv.ParseInt(capture[1], 10, 64)
			if err != nil || absInt64(oldYear-*year) > 1 {
				continue
			}
		}
		oldQuality := ParseQuality(name)
		oldScore := cfg.FileScore(file, "movie", movie)
		newQuality := ParseQuality(newName)
		if incoming != nil {
			newQuality = MergeQuality(newQuality, *incoming)
		}
		if audioDowngradeAtSameResolution(&newQuality, &oldQuality) {
			// Keep the better archived track; the incoming file is handled by
			// DiscardIfInferiorMovie, not by the old-file cleanup.
			continue
		}
		if oldQuality.ResolutionRank() > 0 && oldQuality.ResolutionRank() == newQuality.ResolutionRank() {
			switch languageMatchFor(name, preferred) {
			case languagePreferred:
				if languageMatchFor(newName, preferred) == languageOther {
					continue
				}
			case languageOther:
				if languageMatchFor(newName, preferred) == languagePreferred {
					if err := handleDuplicate(file, cfg); err != nil {
						return removed, err
					}
					removeEmptyParents(file, archivePath)
					removed = append(removed, file)
					continue
				}
			}
		}
		if !qualityUpgradeAllowed(&newQuality, &oldQuality, incoming, newScore, oldScore, cfg.CleanupMinScoreDiff, cfg.Settings) {
			continue
		}
		if err := handleDuplicate(file, cfg); err != nil {
			return removed, err
		}
		removeEmptyParents(file, archivePath)
		removed = append(removed, file)
	}
	return removed, nil
}

// ArchiveMovieQuality finds the best matching movie already present in the
// configured archive root. It is the pre-download counterpart of
// DiscardIfInferiorMovie: a movie file can exist on the library volume while
// its database row is missing (legacy import, manual copy, a removed row or a
// rebuilt database). Without this check the cycle would download it again and
// only discard it after completion, wasting the whole transfer.
func ArchiveMovieQuality(cfg *Config, release *models.Release) *models.ArchiveQuality {
	return BuildMovieArchiveIndex(cfg).Best(cfg, release)
}

// MovieArchiveIndex is one walk of the archive root, kept for the whole cycle so
// that every movie candidate does not walk the tree again. The walk reads each
// file name once and stats each file once; the score of a matching file is
// computed per candidate, because the settings can single out a movie by title.

// movieArchiveFile is one video file of the archive.
type movieArchiveFile struct {
	name     string // base name, as shown to the user
	key      string // NormalizeSeriesName of the whole path
	year     int64  // 0 when the file name carries no year
	quality  models.Quality
	size     int64
	fileName string
}

// MovieArchiveIndex is one walk of the archive root, kept for the whole cycle so
// that every movie candidate does not walk the tree again. The walk reads each
// file name once and stats each file once; the score of a matching file is
// computed per candidate, because the settings can single out a movie by title.
type MovieArchiveIndex struct {
	root  bool
	files []movieArchiveFile
}

// BuildMovieArchiveIndex walks the archive root once. A nil or missing root
// gives an empty index, so a caller can always use it.
func BuildMovieArchiveIndex(cfg *Config) *MovieArchiveIndex {
	index := &MovieArchiveIndex{}
	if cfg == nil || cfg.ArchiveRoot == nil {
		return index
	}
	root := strings.TrimSpace(*cfg.ArchiveRoot)
	if root == "" {
		return index
	}
	files, err := VideoFiles(root)
	if err != nil {
		return index
	}
	yearPattern, err := utils.CachedRegex(`\b(19\d{2}|20\d{2})\b`)
	if err != nil {
		return index
	}
	index.root = true
	index.files = make([]movieArchiveFile, 0, len(files))
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		entry := movieArchiveFile{
			name:     name,
			key:      NormalizeSeriesName(file),
			quality:  ParseQuality(file),
			fileName: file,
		}
		if capture := yearPattern.FindStringSubmatch(file); capture != nil && capture[1] != "" {
			if year, err := strconv.ParseInt(capture[1], 10, 64); err == nil {
				entry.year = year
			}
		}
		if info, err := os.Stat(file); err == nil {
			size := info.Size()
			if size > int64(^uint64(0)>>1) {
				size = int64(^uint64(0) >> 1)
			}
			entry.size = size
		}
		index.files = append(index.files, entry)
	}
	return index
}

// Best returns the best archived copy of the release, or nil when the archive
// has none: the same answer ArchiveMovieQuality gave walking the tree for every
// candidate.
func (index *MovieArchiveIndex) Best(cfg *Config, release *models.Release) *models.ArchiveQuality {
	if index == nil || cfg == nil || release == nil || !index.root {
		return nil
	}
	if release.Kind != "movie" {
		return nil
	}
	title := strings.TrimSpace(release.Title)
	if title == "" {
		return nil
	}
	words := make([]string, 0)
	for _, word := range strings.Fields(NormalizeSeriesName(title)) {
		if len(word) > 1 {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return nil
	}
	var best *models.ArchiveQuality
	for _, file := range index.files {
		if !cleanerContainsAllWords(file.key, words) {
			continue
		}
		if release.Year != nil {
			if file.year == 0 || absInt64(file.year-*release.Year) > 1 {
				continue
			}
		}
		score := cfg.fileScoreWithSize(file.fileName, "movie", title, file.size)
		if best == nil || score > best.Score {
			value := models.ArchiveQuality{Quality: file.quality, Score: score, Path: file.fileName}
			best = &value
		}
	}
	return best
}

// DiscardIfInferiorMovie reports whether the incoming movie file must be
// discarded because an existing file of the same movie is better.
func DiscardIfInferiorMovie(cfg *Config, movie string, year *int64, newScore int64, newFile, archivePath string, incoming *models.Quality) (bool, error) {
	if !cfg.CleanupUpgrades || !localPath(archivePath) {
		return false, nil
	}
	info, err := os.Stat(archivePath)
	if err != nil || !info.IsDir() {
		return false, nil
	}
	words := []string{}
	for _, word := range strings.Fields(NormalizeSeriesName(movie)) {
		if len(word) > 1 {
			words = append(words, word)
		}
	}
	yearPattern, err := utils.CachedRegex(`\b(19\d{2}|20\d{2})\b`)
	if err != nil {
		return false, err
	}
	preferred := cfg.DefaultLanguage()
	files, err := VideoFiles(archivePath)
	if err != nil {
		return false, err
	}
	newName, _ := cleanerName(newFile)
	for _, file := range files {
		name, ok := cleanerName(file)
		if !ok {
			continue
		}
		if file == newFile || name == newName {
			continue
		}
		normalizedName := NormalizeSeriesName(name)
		if !cleanerContainsAllWords(normalizedName, words) {
			continue
		}
		if year != nil {
			capture := yearPattern.FindStringSubmatch(name)
			if capture == nil || capture[1] == "" {
				continue
			}
			oldYear, err := strconv.ParseInt(capture[1], 10, 64)
			if err != nil || absInt64(oldYear-*year) > 1 {
				continue
			}
		}
		oldQuality := ParseQuality(name)
		oldScore := cfg.FileScore(file, "movie", movie)
		newQuality := ParseQuality(newName)
		if incoming != nil {
			newQuality = MergeQuality(newQuality, *incoming)
		}
		if audioDowngradeAtSameResolution(&newQuality, &oldQuality) {
			if err := handleDuplicate(newFile, cfg); err != nil {
				return true, err
			}
			removeEmptyParents(newFile, archivePath)
			return true, nil
		}
		if oldQuality.ResolutionRank() > 0 && oldQuality.ResolutionRank() == newQuality.ResolutionRank() {
			switch languageMatchFor(name, preferred) {
			case languagePreferred:
				if languageMatchFor(newName, preferred) == languageOther {
					if err := handleDuplicate(newFile, cfg); err != nil {
						return true, err
					}
					removeEmptyParents(newFile, archivePath)
					return true, nil
				}
			case languageOther:
				if languageMatchFor(newName, preferred) == languagePreferred {
					return false, nil
				}
			}
		}
		if !qualityUpgradeAllowed(&newQuality, &oldQuality, incoming, newScore, oldScore, cfg.CleanupMinScoreDiff, cfg.Settings) &&
			oldScore >= saturatingAddInt64(newScore, cfg.CleanupMinScoreDiff) {
			if err := handleDuplicate(newFile, cfg); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	return false, nil
}

// cleanerName implements `Path::file_name`, returning false when the path
// has no final component (“, `.`, `..`, `/`).
func cleanerName(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	base := filepath.Base(path)
	if base == "." || base == ".." || base == string(os.PathSeparator) {
		return "", false
	}
	return base, true
}

// cleanerFileStem implements `Path::file_stem`.
func cleanerFileStem(path string) string {
	base, ok := cleanerName(path)
	if !ok {
		return ""
	}
	if index := strings.LastIndex(base, "."); index > 0 {
		return base[:index]
	}
	return base
}

// cleanerFileExtension implements `Path::extension`, dotted and empty when
// there is none.
func cleanerFileExtension(path string) string {
	base, ok := cleanerName(path)
	if !ok {
		return ""
	}
	if index := strings.LastIndex(base, "."); index > 0 {
		return base[index:]
	}
	return ""
}

// cleanerQualityFromPath parses the quality of a path's file name, falling back
// to the zero Quality when there is none ( `unwrap_or_default`).
func cleanerQualityFromPath(path string) models.Quality {
	if name, ok := cleanerName(path); ok {
		return ParseQuality(name)
	}
	return models.Quality{}
}

// cleanerCapture returns the first non-empty named capture among names.
func cleanerCapture(pattern *regexp.Regexp, captures []string, names ...string) string {
	for _, name := range names {
		if index := pattern.SubexpIndex(name); index >= 0 && index < len(captures) && captures[index] != "" {
			return captures[index]
		}
	}
	return ""
}

// cleanerEpisodeMatches reports whether the captured season/episode match.
func cleanerEpisodeMatches(pattern *regexp.Regexp, captures []string, season, episode int64) bool {
	seasonRaw := cleanerCapture(pattern, captures, "season", "nseason")
	if seasonRaw == "" {
		return false
	}
	seasonValue, err := strconv.ParseInt(seasonRaw, 10, 64)
	if err != nil || seasonValue != season {
		return false
	}
	episodeRaw := cleanerCapture(pattern, captures, "episode")
	if episodeRaw == "" {
		return false
	}
	episodeValue, err := strconv.ParseInt(episodeRaw, 10, 64)
	if err != nil || episodeValue != episode {
		return false
	}
	return true
}

// extractEpisodeIdentityFromPath extracts the series, season and episode of an
// archived file. When the file name itself lacks the series title (common in
// season subfolders like "Stagione 01/S01E02.mkv" or "Stagione 01/02 - Titolo.mkv"),
// it falls back to inspecting the ancestor directories.
func extractEpisodeIdentityFromPath(filePath, fileName string) (series string, season int64, episode int64, ok bool) {
	primaryPattern, err := utils.CachedRegex(`(?i)^(?P<name>.+?)[ ._-]+(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})(?:[ ._-]|$)`)
	if err == nil {
		if captures := primaryPattern.FindStringSubmatch(fileName); captures != nil {
			sName := cleanerCapture(primaryPattern, captures, "name")
			sRaw := cleanerCapture(primaryPattern, captures, "s", "ns")
			eRaw := cleanerCapture(primaryPattern, captures, "e")
			if sName != "" && sRaw != "" && eRaw != "" {
				sVal, errS := strconv.ParseInt(sRaw, 10, 64)
				eVal, errE := strconv.ParseInt(eRaw, 10, 64)
				if errS == nil && errE == nil {
					return sName, sVal, eVal, true
				}
			}
		}
	}
	sePattern, err := utils.CachedRegex(`(?i)(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})`)
	if err == nil {
		if captures := sePattern.FindStringSubmatch(fileName); captures != nil {
			sRaw := cleanerCapture(sePattern, captures, "s", "ns")
			eRaw := cleanerCapture(sePattern, captures, "e")
			if sRaw != "" && eRaw != "" {
				sVal, errS := strconv.ParseInt(sRaw, 10, 64)
				eVal, errE := strconv.ParseInt(eRaw, 10, 64)
				if errS == nil && errE == nil {
					parentDir := filepath.Dir(filePath)
					parentName := filepath.Base(parentDir)
					seasonFolderPattern, _ := utils.CachedRegex(`(?i)^(?:season|stagione|s)\s*0*(\d{1,2})$`)
					if seasonFolderPattern != nil && seasonFolderPattern.MatchString(parentName) {
						grandParent := filepath.Dir(parentDir)
						return filepath.Base(grandParent), sVal, eVal, true
					}
					return parentName, sVal, eVal, true
				}
			}
		}
	}
	seasonFolderPattern, err := utils.CachedRegex(`(?i)^(?:season|stagione|s)\s*0*(\d{1,2})$`)
	if err == nil {
		parentDir := filepath.Dir(filePath)
		parentName := filepath.Base(parentDir)
		matchSeason := seasonFolderPattern.FindStringSubmatch(parentName)
		if matchSeason != nil {
			if sVal, errS := strconv.ParseInt(matchSeason[1], 10, 64); errS == nil {
				bareEpPattern, _ := utils.CachedRegex(`(?i)^(?:e(?:pisode)?[ ._-]?)?0*(\d{1,4})(?:[ ._-]|$)`)
				if bareEpPattern != nil {
					if matchEp := bareEpPattern.FindStringSubmatch(fileName); matchEp != nil {
						if eVal, errE := strconv.ParseInt(matchEp[1], 10, 64); errE == nil {
							grandParent := filepath.Dir(parentDir)
							return filepath.Base(grandParent), sVal, eVal, true
						}
					}
				}
			}
		}
	}
	return "", 0, 0, false
}

// cleanerContainsAllWords reports whether value contains every word.
func cleanerContainsAllWords(value string, words []string) bool {
	for _, word := range words {
		if !strings.Contains(value, word) {
			return false
		}
	}
	return true
}

// cleanerExists reports whether a path exists ( `Path::exists`).
func cleanerExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// saturatingAddInt64 reproduces the `i64::saturating_add`.
func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// SweepStaleTempFiles cleans up abandoned `.gextto-copy-*` and `*.gextto-part` files
// left behind by aborted atomic copies or daemon crashes. Only files older than
// minAge (2 hours) are removed so in-progress transfers are never disturbed.
func SweepStaleTempFiles(cfg *Config) int {
	if cfg == nil {
		return 0
	}
	roots := []string{}
	// Each root is resolved once and deduplicated by its real path: comparing
	// every series folder with every previous one through SamePath resolved
	// the symlinks of both again for each pair, quadratic in the number of
	// series and a stat per path component on a network share.
	seenRoots := map[string]bool{}
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			return
		}
		key := filepath.Clean(p)
		if resolved, err := canonicalizePath(p); err == nil {
			key = resolved
		}
		if seenRoots[key] {
			return
		}
		seenRoots[key] = true
		roots = append(roots, p)
	}
	addRoot(cfg.DownloadDir)
	if cfg.DownloadTempDir != nil {
		addRoot(*cfg.DownloadTempDir)
	}
	if cfg.RamdiskDir() != nil {
		addRoot(*cfg.RamdiskDir())
	}
	if cfg.ArchiveRoot != nil {
		addRoot(*cfg.ArchiveRoot)
	}
	for _, s := range cfg.Series {
		addRoot(s.ArchivePath)
	}

	cleaned := 0
	now := time.Now()
	const minAge = 2 * time.Hour

	// WalkDir reads the entry types from the directory listing: only the few
	// temporary names are stat'ed, not every file of a library on a NAS
	// (measured on 32,672 entries: 843 → 550 ms CPU per pass, warm cache).
	// A series folder inside the archive root is a root of its own, walked to
	// its own depth: the walk of the parent skips it instead of reading the
	// same folders twice.
	rootSet := make(map[string]bool, len(roots))
	for _, root := range roots {
		rootSet[filepath.Clean(root)] = true
	}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() {
				if path != root && rootSet[path] {
					return filepath.SkipDir
				}
				rel, relErr := filepath.Rel(root, path)
				if relErr == nil && strings.Count(rel, string(os.PathSeparator)) > 3 {
					return filepath.SkipDir
				}
				return nil
			}
			name := entry.Name()
			isStaleTemp := (strings.HasPrefix(name, ".") && strings.Contains(name, ".gextto-copy-")) ||
				(strings.HasPrefix(name, ".") && strings.Contains(name, ".gextto-trash-")) ||
				strings.HasSuffix(name, ".gextto-part")
			if !isStaleTemp {
				return nil
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				return nil
			}
			if now.Sub(info.ModTime()) > minAge {
				if remErr := os.Remove(path); remErr == nil {
					cleaned++
					logging.Info("🧹 removed stale temporary copy file",
						"file", path, "size", logging.HumanBytesI64(info.Size()), "age", now.Sub(info.ModTime()).Round(time.Minute).String())
				}
			}
			return nil
		})
	}
	return cleaned
}
