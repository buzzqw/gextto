package gextto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

// videoExtensions is the set of container extensions accepted as video files by
// `video_files` (implementation of the match arm).
var videoExtensions = map[string]bool{
	"mkv":  true,
	"mp4":  true,
	"avi":  true,
	"m4v":  true,
	"mov":  true,
	"ts":   true,
	"webm": true,
	"wmv":  true,
}

// isVideoExtension reports whether a file name ends in a recognised video
// extension.
func isVideoExtension(name string) bool {
	extension := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	return videoExtensions[extension]
}

// tagMatchesRelease implements `tag_matches_release`: a rule tag matches a
// release when it names its source/kind or one of the legacy aliases.
func tagMatchesRelease(tag string, release *models.Release) bool {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if tag == "" {
		return false
	}
	if tag == strings.ToLower(release.Source) || tag == strings.ToLower(release.Kind) {
		return true
	}
	var aliases []string
	switch release.Kind {
	case "movie":
		aliases = []string{"film", "movies", "movie"}
	case "series":
		aliases = []string{"serie", "series", "serie tv", "tv", "show", "tv show"}
	}
	for _, alias := range aliases {
		if alias == tag {
			return true
		}
	}
	return false
}

// ruleString returns the string value stored under key, or "" when the key is
// absent or not a JSON string (mirrors `Value::as_str().unwrap_or_default()`).
func ruleString(rule map[string]any, key string) string {
	if value, ok := rule[key]; ok {
		if text, ok := value.(string); ok {
			return text
		}
	}
	return ""
}

// parseTagDirRules parses the `tag_dir_rules` setting; invalid JSON yields none.
func parseTagDirRules(raw string) []map[string]any {
	var rules []map[string]any
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil
	}
	return rules
}

// ConfiguredDestinationFor resolves only an explicitly configured archive
// destination. It deliberately does not fall back to the download directory:
// folder-shaped downloads must stay there when no NAS/archive is configured.
func ConfiguredDestinationFor(release *models.Release, cfg *Config) (string, bool) {
	season := int64(0)
	if release.Season != nil {
		season = *release.Season
	}
	return ConfiguredDestinationForSeason(release, season, cfg)
}

// ConfiguredDestinationForSeason is ConfiguredDestinationFor for one season of
// the release: a pack spanning several seasons files each one in its own
// season subfolder, and the series must be monitored for that season.
func ConfiguredDestinationForSeason(release *models.Release, season int64, cfg *Config) (string, bool) {
	if raw, ok := cfg.Settings["tag_dir_rules"]; ok {
		if rules := parseTagDirRules(raw); rules != nil {
			for _, rule := range rules {
				if !tagMatchesRelease(ruleString(rule, "tag"), release) {
					continue
				}
				if finalDir := strings.TrimSpace(ruleString(rule, "final_dir")); finalDir != "" {
					return finalDir, true
				}
				break
			}
		}
	}
	if release.Kind == "series" && release.Series != nil {
		matchSeason := release.Season
		if season > 0 {
			value := season
			matchSeason = &value
		}
		if series := cfg.FindSeriesMatch(*release.Series, matchSeason); series != nil {
			if destination := cfg.ResolveArchivePath(series); destination != nil {
				if series.SeasonSubfolders && season > 0 {
					return filepath.Join(*destination, fmt.Sprintf("Stagione %02d", season)), true
				}
				return *destination, true
			}
		}
	}
	if cfg.ArchiveRoot != nil {
		if destination := strings.TrimSpace(*cfg.ArchiveRoot); destination != "" {
			return destination, true
		}
	}
	return "", false
}

// DestinationFor resolves the archive folder of a release (implementation of
// `destination_for`). Its historical download-directory fallback remains for
// direct single-file downloads; folder-shaped downloads use
// ConfiguredDestinationFor when they must distinguish a real archive from the
// download area.
func DestinationFor(release *models.Release, cfg *Config) (string, bool) {
	if destination, ok := ConfiguredDestinationFor(release, cfg); ok {
		return destination, true
	}
	return cfg.DownloadDir, true
}

// DownloadDirFor returns the per-tag temporary download directory for a
// release, if configured (implementation of `download_dir_for`).
func DownloadDirFor(release *models.Release, cfg *Config) (string, bool) {
	raw, ok := cfg.Settings["tag_dir_rules"]
	if !ok {
		return "", false
	}
	rules := parseTagDirRules(raw)
	if rules == nil {
		return "", false
	}
	for _, rule := range rules {
		if !tagMatchesRelease(ruleString(rule, "tag"), release) {
			continue
		}
		temp := strings.TrimSpace(ruleString(rule, "temp_dir"))
		if temp == "" {
			return "", false
		}
		if info, err := os.Stat(temp); err != nil || !info.IsDir() {
			return "", false
		}
		return temp, true
	}
	return "", false
}

// CategoryDirs returns the temporary and final directories of a category from
// the "Percorsi NAS per categoria (tag)" rules. `temp` is only reported when it
// exists as a directory (implementation of `category_dirs`).
func CategoryDirs(cfg *Config, category string) (temp string, tempOK bool, finalDir string, finalDirOK bool) {
	raw, ok := cfg.Settings["tag_dir_rules"]
	if !ok {
		return
	}
	rules := parseTagDirRules(raw)
	for _, rule := range rules {
		tag := ruleString(rule, "tag")
		if !strings.EqualFold(strings.TrimSpace(tag), category) {
			continue
		}
		tempValue := strings.TrimSpace(ruleString(rule, "temp_dir"))
		if tempValue != "" {
			if info, err := os.Stat(tempValue); err == nil && info.IsDir() {
				temp = tempValue
				tempOK = true
			}
		}
		finalValue := strings.TrimSpace(ruleString(rule, "final_dir"))
		if finalValue != "" {
			finalDir = finalValue
			finalDirOK = true
		}
		return
	}
	return
}

// CategoryDownloadDir prefers the final destination of a category, then the
// temporary one (implementation of `category_download_dir`).
func CategoryDownloadDir(cfg *Config, category string) (string, bool) {
	temp, tempOK, finalDir, finalOK := CategoryDirs(cfg, category)
	if finalOK {
		return finalDir, true
	}
	if tempOK {
		return temp, true
	}
	return "", false
}

// ComicDownloadDir resolves the comics download folder, accepting both `Comic`
// and `Fumetto` as the category name (implementation of `comic_download_dir`).
func ComicDownloadDir(cfg *Config) (string, bool) {
	if value, ok := CategoryDownloadDir(cfg, "Comic"); ok {
		return value, true
	}
	return CategoryDownloadDir(cfg, "Fumetto")
}

// canonicalizePath returns the absolute, symlink-resolved form of path,
// mirroring `fs::canonicalize`.
func canonicalizePath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// resolvedPathForContainment returns path absolute, with symlinks resolved in
// its nearest existing ancestor and the remainder appended lexically. A
// containment check on this form cannot be walked out of by a pre-existing
// symlink inside the allowed folder, while a not-yet-created subfolder under
// an existing ancestor still checks out.
func resolvedPathForContainment(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	abs = filepath.Clean(abs)
	current := abs
	var suffix []string
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			parts := append([]string{resolved}, suffix...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return abs
		}
		suffix = append([]string{filepath.Base(current)}, suffix...)
		current = parent
	}
}

// pathWithinResolved reports whether path lies at or below root after both
// sides are resolved through their nearest existing ancestor (see
// resolvedPathForContainment).
func pathWithinResolved(path, root string) bool {
	resolvedPath := resolvedPathForContainment(path)
	resolvedRoot := resolvedPathForContainment(root)
	if resolvedPath == "" || resolvedRoot == "" {
		return false
	}
	return pathStartsWith(resolvedPath, resolvedRoot)
}

// pathStartsWith reports whether path lies at or below prefix, comparing whole
// path components like `Path::starts_with`.
func pathStartsWith(path, prefix string) bool {
	if strings.TrimSpace(prefix) == "" {
		return false
	}
	relative, err := filepath.Rel(prefix, path)
	if err != nil {
		return false
	}
	return relative == "." ||
		(relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

// hasParentComponent reports whether path contains a ".." component, the only
// form of directory traversal. A substring check would also reject legitimate
// names such as "From - S02E10 - C'era una volta... .mkv".
func hasParentComponent(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// SamePath reports whether two paths refer to the same filesystem location
// (implementation of `same_path`).
func SamePath(left, right string) bool {
	if left == right || filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	leftPath, leftErr := canonicalizePath(left)
	rightPath, rightErr := canonicalizePath(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return leftPath == rightPath
}

// saturatingAdd adds two int64 values, clamping at the i64 bounds.
func saturatingAdd(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

// SizeOfPath returns the total size of a file or directory tree without
// following symlinks (implementation of `size_of_path`).
func SizeOfPath(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("completed torrent path does not exist: %s", path)
	}
	if !info.IsDir() {
		return info.Size(), nil
	}
	total := int64(0)
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		child := filepath.Join(path, entry.Name())
		switch {
		case entry.IsDir():
			size, err := SizeOfPath(child)
			if err != nil {
				return 0, err
			}
			total = saturatingAdd(total, size)
		case entry.Type().IsRegular():
			childInfo, err := entry.Info()
			if err != nil {
				return 0, err
			}
			total = saturatingAdd(total, childInfo.Size())
		}
	}
	return total, nil
}

// completionComponent mimics `Path::file_name`: it returns the final component
// unless the path is empty or terminates in `.`/`..`.
func completionComponent(name string) (string, bool) {
	trimmed := strings.TrimRight(name, "/")
	if trimmed == "" {
		return "", false
	}
	index := strings.LastIndexByte(trimmed, '/')
	component := trimmed[index+1:]
	if component == "" || component == "." || component == ".." {
		return "", false
	}
	return component, true
}

// CompletionPath is the path of the completed download (implementation of
// `completion_path`). An engine-reported ContentPath is authoritative only when
// it is absolute and stays inside SavePath; this also permits the save path
// itself for a backend's no-subfolder layout. Otherwise `event.name` is
// untrusted: only its final component is kept, and a missing name never falls
// back to the shared root.
func CompletionPath(event *models.TorrentEvent) string {
	root := filepath.Clean(event.SavePath)
	if event.ContentPath != "" && filepath.IsAbs(event.ContentPath) {
		content := filepath.Clean(event.ContentPath)
		if pathWithin(content, root) {
			return content
		}
	}
	if name, ok := completionComponent(event.Name); ok {
		return filepath.Join(root, name)
	}
	return filepath.Join(root, fmt.Sprintf(".gextto-missing-%s", event.Hash))
}

// destinationProbeTimeout bounds the writability probe. The probe runs inside
// the torrent event worker (every 750 ms); a hung network share would otherwise
// block the whole worker forever. On timeout the completion is treated as a
// transient failure and retried, instead of freezing every other torrent.
//
// It is a variable so tests can shorten it without touching the filesystem.
var destinationProbeTimeout = 30 * time.Second

// destinationWritable is the probe run by ValidateDestination. It is a variable
// so tests can substitute a hung mount without a real network filesystem.
var destinationWritable = probeDestinationWritable

// destinationProbes tracks the destinations with a probe goroutine still in
// flight, so a hung probe is not duplicated by every later caller.
var (
	destinationProbesMu sync.Mutex
	destinationProbes   = map[string]struct{}{}
)

// ValidateDestination creates the post-processing destination (implementation of
// `validate_destination`). It also verifies that the target directory is writable,
// catching read-only mounts, network timeouts or disconnected NAS shares. A
// destination that does not answer within destinationProbeTimeout is reported as
// an error rather than hanging the caller.
func ValidateDestination(destination string) error {
	if destination == "" {
		return errors.New("empty post-processing destination")
	}
	if strings.ContainsRune(destination, '\x00') {
		return errors.New("invalid post-processing destination")
	}
	// Read the probe once, in the caller's goroutine: tests swap it while they
	// run, and the goroutine below may outlive a timeout.
	probe := destinationWritable
	// Single-flight per destination: a hung NAS probe cannot be cancelled, so
	// without this every caller (the seed-limit tick runs every 750 ms) would
	// spawn another goroutine blocked on the same dead mount forever. While
	// one probe for a destination is in flight, later callers fail fast; the
	// entry is cleared only when the probe goroutine itself finishes.
	key := filepath.Clean(destination)
	destinationProbesMu.Lock()
	if _, inFlight := destinationProbes[key]; inFlight {
		destinationProbesMu.Unlock()
		return fmt.Errorf("post-processing destination check already in progress: %s", destination)
	}
	destinationProbes[key] = struct{}{}
	destinationProbesMu.Unlock()
	done := make(chan error, 1)
	go func() {
		defer func() {
			destinationProbesMu.Lock()
			delete(destinationProbes, key)
			destinationProbesMu.Unlock()
		}()
		done <- probe(destination)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(destinationProbeTimeout):
		return fmt.Errorf("post-processing destination did not respond within %s: %s", destinationProbeTimeout, destination)
	}
}

// probeDestinationWritable creates the directory and writes a temporary probe to
// catch read-only mounts or hung NAS shares. It performs blocking filesystem
// calls, so ValidateDestination runs it under a timeout.
func probeDestinationWritable(destination string) error {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	probe := filepath.Join(destination, fmt.Sprintf(".gextto-probe-%s", randomToken()))
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("destination directory not writable: %w", err)
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return nil
}

// ValidateDestinationFrom creates the destination and refuses to write inside
// the source tree (implementation of `validate_destination_from`).
func ValidateDestinationFrom(source, destination string) error {
	if err := ValidateDestination(destination); err != nil {
		return err
	}
	sourceRoot, err := canonicalizePath(source)
	if err != nil {
		return err
	}
	destinationRoot, err := canonicalizePath(destination)
	if err != nil {
		return err
	}
	if destinationRoot == sourceRoot || pathStartsWith(destinationRoot, sourceRoot) {
		return fmt.Errorf(
			"refusing to write post-processing output inside its source tree: %s",
			destination,
		)
	}
	return nil
}

// copyFiles copies the given files flat into destination, skipping targets that
// already exist (implementation of `copy_files`).
func copyFiles(files []string, source, destination string) ([]string, error) {
	if err := ValidateDestinationFrom(source, destination); err != nil {
		return nil, err
	}
	copied := []string{}
	for _, file := range files {
		name := filepath.Base(file)
		if name == "" || name == "." || name == ".." {
			return nil, errors.New("season pack file has no name")
		}
		target := filepath.Join(destination, name)
		if _, err := os.Stat(target); err == nil {
			copied = append(copied, target)
			continue
		}
		if err := copyFileAtomically(file, target); err != nil {
			return nil, err
		}
		copied = append(copied, target)
	}
	if len(copied) == 0 {
		return nil, fmt.Errorf("season pack contains no video files: %s", source)
	}
	return copied, nil
}

// CopyPackFiles copies every video file of a season pack flat into destination
// without removing the source (implementation of `copy_pack_files`).
func CopyPackFiles(source, destination string) ([]string, error) {
	files, err := VideoFiles(source)
	if err != nil {
		return nil, err
	}
	return copyFiles(files, source, destination)
}

// PackSourceFile pairs a pack file path with its resolved season/episode.
type PackSourceFile struct {
	Path    string
	Season  int64
	Episode int64
}

// submatchNamed returns the named capture from a match, or "".
func submatchNamed(pattern *regexp.Regexp, match []string, name string) string {
	index := pattern.SubexpIndex(name)
	if index < 0 || index >= len(match) {
		return ""
	}
	return match[index]
}

// containsPath reports whether files already contains path.
func containsPath(files []PackSourceFile, path string) bool {
	for _, file := range files {
		if file.Path == path {
			return true
		}
	}
	return false
}

// sameIntSet reports whether two int64 sets hold the same members.
func sameIntSet(left, right map[int64]bool) bool {
	if len(left) != len(right) {
		return false
	}
	for key := range left {
		if !right[key] {
			return false
		}
	}
	return true
}

// fileStem returns a path's file name without its final extension.
func fileStem(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// MatchingPackFiles resolves the episode identity of every file that can safely
// be imported from a pack.
func MatchingPackFiles(source string, release *models.Release) ([]PackSourceFile, error) {
	episodePattern, err := utils.CachedRegex(
		`(?i)(?:s(?P<season>\d{1,2})e|(?P<nseason>\d{1,2})x)(?P<episode>\d{1,4})`,
	)
	if err != nil {
		return nil, err
	}
	files, err := VideoFiles(source)
	if err != nil {
		return nil, err
	}
	bareEpisode, err := utils.CachedRegex(`(?i)^(?:e(?:pisode)?[ ._-]?)?0*(\d{1,4})$`)
	if err != nil {
		return nil, err
	}
	matched := []PackSourceFile{}
	for _, file := range files {
		if isSampleVideo(file) {
			continue
		}
		name := filepath.Base(file)
		match := episodePattern.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		seasonText := submatchNamed(episodePattern, match, "season")
		if seasonText == "" {
			seasonText = submatchNamed(episodePattern, match, "nseason")
		}
		if seasonText == "" {
			continue
		}
		season, err := strconv.ParseInt(seasonText, 10, 64)
		if err != nil {
			continue
		}
		episode, err := strconv.ParseInt(submatchNamed(episodePattern, match, "episode"), 10, 64)
		if err != nil {
			continue
		}
		if len(release.EpisodeRange) != 0 &&
			!containsInt64(release.EpisodeRange, 0) &&
			!containsInt64(release.EpisodeRange, episode) {
			continue
		}
		if !release.CoversSeason(season) {
			continue
		}
		matched = append(matched, PackSourceFile{Path: file, Season: season, Episode: episode})
	}
	declared := map[int64]bool{}
	for _, episode := range release.EpisodeRange {
		if episode > 0 {
			declared[episode] = true
		}
	}
	// A complete pack has no trustworthy explicit episode list: import only
	// files carrying their own season/episode identity.
	if len(declared) == 0 || release.Season == nil {
		if release.MultiSeason() {
			// Files named only "01.mkv" inside "Season 2" are that episode of
			// season 2: the folder names the season, the file the episode.
			for _, file := range files {
				if containsPath(matched, file) {
					continue
				}
				season := packFileSeason(file, 0)
				if season == 0 || !release.CoversSeason(season) {
					continue
				}
				match := bareEpisode.FindStringSubmatch(fileStem(file))
				if match == nil {
					continue
				}
				episode, err := strconv.ParseInt(match[1], 10, 64)
				if err != nil || episode < 1 {
					continue
				}
				matched = append(matched, PackSourceFile{Path: file, Season: season, Episode: episode})
			}
			sort.SliceStable(matched, func(i, j int) bool {
				if matched[i].Season != matched[j].Season {
					return matched[i].Season < matched[j].Season
				}
				return matched[i].Episode < matched[j].Episode
			})
			matched = dedupePackFiles(matched)
		}
		return matched, nil
	}
	expected := make(map[int64]bool, len(declared))
	for episode := range declared {
		expected[episode] = true
	}
	// An "in progress" pack ("Stagione 3 [IN CORSO][04/08]") declares how many
	// episodes the pack held when it was published, not what its .torrent
	// carries: the pre-download check keeps it as long as it holds at least one
	// wanted episode (see incompletePackReason). The completion check reads the
	// same declaration the same way, or a pack chosen because it holds S03E01
	// would be rejected — and its download thrown away — because S03E02–S03E04
	// are not inside it yet.
	inProgress := release.InProgressEpisodes > 0
	// Episodes left out on purpose by the in-download inspection (priority 0)
	// are not expected on disk; the files that were kept are enough. For a
	// multi-season pack the pair is needed: an episode number alone would also
	// excuse the same episode of another season.
	for _, skipped := range release.SkippedEpisodes {
		delete(expected, skipped)
	}
	if len(expected) == 0 {
		return matched, nil
	}
	found := map[int64]bool{}
	for _, file := range matched {
		found[file.Episode] = true
	}
	for _, file := range files {
		if containsPath(matched, file) {
			continue
		}
		stem := fileStem(file)
		match := bareEpisode.FindStringSubmatch(stem)
		if match == nil {
			continue
		}
		episode, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return []PackSourceFile{}, nil
		}
		if !expected[episode] || found[episode] {
			if inProgress {
				// A pack that grew past its declared count is not a different
				// pack: the extra files are simply outside this download.
				continue
			}
			return []PackSourceFile{}, nil
		}
		found[episode] = true
		matched = append(matched, PackSourceFile{
			Path:    file,
			Season:  packFileSeason(file, *release.Season),
			Episode: episode,
		})
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].Season != matched[j].Season {
			return matched[i].Season < matched[j].Season
		}
		return matched[i].Episode < matched[j].Episode
	})
	matched = dedupePackFiles(matched)
	if inProgress {
		// The declared count is a promise, not a checklist: the files the pack
		// holds are the ones that are imported, and the episodes that are still
		// missing stay gaps the next search can fill.
		return matched, nil
	}
	if len(release.SkippedEpisodes) > 0 || len(release.SkippedSeasonEpisodes) > 0 {
		// The pack was deliberately downloaded in part: accept the files that
		// are here as long as every one of them belongs to the declared range.
		for episode := range found {
			if !declared[episode] {
				return []PackSourceFile{}, nil
			}
		}
		return matched, nil
	}
	if !sameIntSet(found, expected) {
		return []PackSourceFile{}, nil
	}
	return matched, nil
}

// PackArchivePath is the folder recorded for a completed pack: the only
// destination of a single-season pack, the series folder for a pack spanning
// several seasons (each season sits in its own subfolder).
func PackArchivePath(release *models.Release, cfg *Config, destination string) string {
	if release == nil || !release.MultiSeason() {
		return destination
	}
	if seriesFolder, ok := ConfiguredDestinationForSeason(release, 0, cfg); ok {
		return seriesFolder
	}
	return destination
}

// dedupePackFiles keeps one file per season/episode, the better quality when
// the pack carries the same episode twice (an AAC and a DDP track set).
func dedupePackFiles(files []PackSourceFile) []PackSourceFile {
	deduped := make([]PackSourceFile, 0, len(files))
	for _, file := range files {
		if len(deduped) == 0 || deduped[len(deduped)-1].Episode != file.Episode ||
			deduped[len(deduped)-1].Season != file.Season {
			deduped = append(deduped, file)
			continue
		}
		previous := &deduped[len(deduped)-1]
		if packFileQuality(*previous) < packFileQuality(file) {
			*previous = file
		}
	}
	return deduped
}

// packFileSeason reads the season of a pack file whose own name carries only
// the episode: the season folder it sits in ("Season 2", "Stagione 02", "S02"),
// or fallback when the folder does not name one.
func packFileSeason(path string, fallback int64) int64 {
	pattern, err := utils.CachedRegex(`(?i)^(?:season|stagione|s)\s*0*(\d{1,2})$`)
	if err != nil {
		return fallback
	}
	match := pattern.FindStringSubmatch(filepath.Base(filepath.Dir(path)))
	if match == nil {
		return fallback
	}
	value, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || value < 1 || value > 40 {
		return fallback
	}
	return value
}

// packFileQuality scores a pack file from its own name, so two copies of the
// same episode keep the better one.
func packFileQuality(file PackSourceFile) int64 {
	quality := ParseQuality(filepath.Base(file.Path))
	return quality.Score()
}

// CopyMatchingPackFiles copies only the pack files whose identity agrees with
// the release metadata (implementation of `copy_matching_pack_files`).
func CopyMatchingPackFiles(source, destination string, release *models.Release) ([]string, error) {
	files, err := MatchingPackFiles(source, release)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf(
			"season pack files do not match declared season: %s",
			source,
		)
	}
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return copyFiles(paths, source, destination)
}

// PackFileResult is the outcome of processing one staged pack episode.
type PackFileResult struct {
	Season       int64
	Episode      int64
	Path         string
	SizeBytes    int64
	QualityScore int64
	Discarded    bool
	Upgrade      bool
	TrashCount   int
}

// BestEpisodeFile returns the best-quality video file in dir matching the given
// season/episode (implementation of `best_episode_file`).
func BestEpisodeFile(dir string, season, episode int64) (string, bool) {
	files, err := VideoFiles(dir)
	if err != nil {
		return "", false
	}
	return BestEpisodeFileFromFiles(files, season, episode)
}

// BestEpisodeFileFromFiles is BestEpisodeFile over an already-enumerated file
// list, so callers that process many episodes can walk the directory once
// instead of once per episode.
func BestEpisodeFileFromFiles(files []string, season, episode int64) (string, bool) {
	best := ""
	bestScore := int64(0)
	haveBest := false
	for _, file := range files {
		name := filepath.Base(file)
		if isSampleVideo(file) || !filenameMatchesEpisode(name, season, episode) {
			continue
		}
		quality := ParseQuality(name)
		score := quality.Score()
		if haveBest && bestScore >= score {
			continue
		}
		best = file
		bestScore = score
		haveBest = true
	}
	if !haveBest {
		return "", false
	}
	return best, true
}

// randomToken returns a random hex token used for temporary copy names.
func randomToken() string {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buffer)
}

// copyFileAtomically copies a file through a hidden sibling and publishes it
// with one rename (implementation of `copy_file_atomically`). Both paths are
// normalized first so a crafted name cannot introduce “..“ traversal.
func copyFileAtomically(source, target string) error {
	source = filepath.Clean(source)
	target = filepath.Clean(target)
	defer beginFileOperation(target)()
	parent := filepath.Dir(target)
	if parent == "" {
		return fmt.Errorf("target has no parent: %s", target)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	name := filepath.Base(target)
	temporary := filepath.Join(
		parent,
		fmt.Sprintf(".%s.gextto-copy-%s", name, randomToken()),
	)
	result := func() error {
		// Open the source through an os.Root so its name cannot escape the
		// directory it lives in, even if it carries path separators.
		sourceRoot, err := os.OpenRoot(filepath.Dir(source))
		if err != nil {
			return err
		}
		defer sourceRoot.Close()
		sourceName := filepath.Base(source)
		input, err := sourceRoot.Open(sourceName)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		copied, err := io.Copy(output, input)
		if err != nil {
			output.Close()
			return err
		}
		if err := output.Sync(); err != nil {
			output.Close()
			return err
		}
		if err := output.Close(); err != nil {
			return err
		}
		sourceInfo, err := sourceRoot.Stat(sourceName)
		if err != nil {
			return err
		}
		targetInfo, err := os.Stat(temporary)
		if err != nil {
			return err
		}
		if copied != sourceInfo.Size() || targetInfo.Size() != sourceInfo.Size() {
			return fmt.Errorf(
				"atomic copy size mismatch for %s: source=%d copied=%d target=%d",
				source,
				sourceInfo.Size(),
				copied,
				targetInfo.Size(),
			)
		}
		return os.Rename(temporary, target)
	}()
	if result != nil {
		_ = os.Remove(temporary)
	}
	return result
}

// moveAcrossDevices renames source to target, falling back to a copy + remove
// on EXDEV (implementation of `move_across_devices`).
func moveAcrossDevices(source, target string) error {
	err := os.Rename(source, target)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EXDEV) {
		if err := copyFileAtomically(source, target); err != nil {
			return err
		}
		return os.Remove(source)
	}
	return err
}

// StagePackFile copies one season-pack episode into the destination through a
// temporary `.gextto-part` file (implementation of `stage_pack_file`).
// destinationFiles is the pre-enumerated content of the destination directory,
// so the caller can walk it once for the whole pack instead of once per episode.
// A nil destinationFiles means the caller has no library snapshot and takes
// the payload as placed at its target name; with a snapshot, a payload that
// differs from an existing target is staged under a hidden name so the pack
// gates in ProcessPackFiles decide before anything in the library is replaced.
func StagePackFile(
	file *PackSourceFile,
	source, destination string,
	destinationFiles []string,
	cfg *Config,
	releaseQuality models.Quality,
) (string, bool, error) {
	name := filepath.Base(file.Path)
	if name == "" || name == "." || name == ".." {
		return "", false, nil
	}
	// Validate the payload before any target handling: a preallocated but
	// never written, or truncated, pack file must not reuse, replace or
	// otherwise touch an existing library file.
	if err := validateCompletedFile(file.Path); err != nil {
		logging.Warn("season pack file failed integrity validation; skipping",
			"file", file.Path, "error", err.Error())
		return "", false, nil
	}
	season := file.Season
	episode := file.Episode
	if existing, ok := BestEpisodeFileFromFiles(destinationFiles, season, episode); ok {
		existingQuality := ParseQuality(filepath.Base(existing))
		incomingQuality := MergeQuality(ParseQuality(filepath.Base(file.Path)), releaseQuality)
		existingScore := cfg.FileScore(existing, "series", "")
		incomingScore := cfg.FileScore(file.Path, "series", "")
		// The same rule as the acquisition decision: an equal-quality pack file
		// does not replace the archived one because its size or group scores
		// higher. A real technical gain (resolution, source, codec, audio, HDR,
		// a REPACK/PROPER) still copies it.
		if upgradeReasonWith(&incomingQuality, &existingQuality, incomingScore, existingScore, cfg.UpgradeMinScoreDiff, cfg.Settings) == "" {
			return "", false, nil
		}
	}
	identityPattern, err := utils.CachedRegex(`(?i)(?:s\d{1,2}e|\d{1,2}x)\d{1,4}`)
	if err != nil {
		return "", false, err
	}
	targetName := name
	if !identityPattern.MatchString(name) {
		targetName = fmt.Sprintf(".gextto-pack-S%02dE%02d-%s", season, episode, name)
	}
	target := filepath.Join(destination, targetName)
	// publish is where the staged payload lands. Normally that is the
	// target name; the exceptions below keep an existing library file safe
	// until ProcessPackFiles has accepted the episode.
	publish := target
	if _, statErr := os.Stat(target); statErr == nil {
		if same, hashErr := sameFileContents(file.Path, target); hashErr == nil && same {
			// Identical contents (hash-verified, not just same size and
			// magic): the target already is this payload, reuse it.
			return target, true, nil
		}
		if destinationFiles != nil {
			// The caller gave a snapshot of the library, so it will run
			// the pack quality gates (ProcessPackFiles) on the placed
			// file: stage under a hidden name inside the destination
			// instead of replacing the existing target now. The gates
			// compare against the library as it stands, and only an
			// accepted episode is promoted over the old copy.
			extension := filepath.Ext(targetName)
			stem := strings.TrimSuffix(targetName, extension)
			publish = filepath.Join(destination, fmt.Sprintf(".%s.gextto-staging-%s%s", stem, randomToken(), extension))
		}
		// Without a library snapshot (direct callers) the validated
		// payload replaces a different-content namesake atomically,
		// as it always has.
	}
	if err := ValidateDestinationFrom(source, destination); err != nil {
		return "", false, err
	}
	if hardlinksEnabled(cfg) {
		// The pack keeps seeding from its download folder: a hardlink puts the
		// episode in the library without using the space a second time.
		if err := hardlinkAtomically(file.Path, publish); err == nil {
			return publish, true, nil
		} else {
			noteHardlinkFallback(file.Path, publish, err)
		}
	}
	// A random temporary name (like copyFileAtomically): a deterministic one
	// let two concurrent imports of the same episode overwrite each other's
	// staging file.
	temporary := filepath.Join(destination, fmt.Sprintf(".%s.gextto-part-%s", name, randomToken()))
	defer beginFileOperation(file.Path)()
	input, err := os.Open(file.Path)
	if err != nil {
		return "", false, err
	}
	defer input.Close()
	output, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", false, err
	}
	copied, err := io.Copy(output, input)
	if err != nil {
		output.Close()
		_ = os.Remove(temporary)
		return "", false, err
	}
	if err := output.Sync(); err != nil {
		output.Close()
		_ = os.Remove(temporary)
		return "", false, err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(temporary)
		return "", false, err
	}
	sourceInfo, err := os.Stat(file.Path)
	if err != nil {
		_ = os.Remove(temporary)
		return "", false, err
	}
	temporaryInfo, err := os.Stat(temporary)
	if err != nil {
		_ = os.Remove(temporary)
		return "", false, err
	}
	if copied != sourceInfo.Size() || temporaryInfo.Size() != sourceInfo.Size() {
		_ = os.Remove(temporary)
		return "", false, fmt.Errorf(
			"season pack copy size mismatch for %s: source=%d copied=%d target=%d",
			file.Path,
			sourceInfo.Size(),
			copied,
			temporaryInfo.Size(),
		)
	}
	if err := os.Rename(temporary, publish); err != nil {
		_ = os.Remove(temporary)
		return "", false, err
	}
	return publish, true, nil
}

// sha256File returns the hex SHA-256 of a file's contents.
func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// sameFileContents reports whether two files hold identical bytes: same size
// and same SHA-256.
func sameFileContents(first, second string) (bool, error) {
	firstInfo, err := os.Stat(first)
	if err != nil {
		return false, err
	}
	secondInfo, err := os.Stat(second)
	if err != nil {
		return false, err
	}
	if firstInfo.Size() != secondInfo.Size() {
		return false, nil
	}
	firstHash, err := sha256File(first)
	if err != nil {
		return false, err
	}
	secondHash, err := sha256File(second)
	if err != nil {
		return false, err
	}
	return firstHash == secondHash, nil
}

// packStagingTarget returns the library name a hidden staging file staged by
// StagePackFile belongs to, and whether path is such a staging file.
func packStagingTarget(path string) (string, bool) {
	base := filepath.Base(path)
	if !strings.HasPrefix(base, ".") {
		return "", false
	}
	index := strings.Index(base, ".gextto-staging-")
	if index <= 0 {
		return "", false
	}
	stem := base[1:index]
	return filepath.Join(filepath.Dir(path), stem+filepath.Ext(base)), true
}

// promoteStagedPackFile moves an accepted staging file over its library
// target. The pack gates have already accepted the episode, so replacing the
// old copy here is the decision they made; without cleanup_upgrades an
// existing target is still refused, like ResolveExistingTarget does.
func promoteStagedPackFile(staged, target string, cfg *Config) (string, error) {
	if SamePath(staged, target) {
		return staged, nil
	}
	if _, err := os.Stat(target); err == nil {
		if same, hashErr := sameFileContents(staged, target); hashErr == nil && same {
			_ = os.Remove(staged)
			return target, nil
		}
		if cfg == nil || !cfg.CleanupUpgrades {
			_ = os.Remove(staged)
			return "", fmt.Errorf("refusing to overwrite existing file without cleanup_upgrades: %s", target)
		}
	}
	if err := moveAcrossDevices(staged, target); err != nil {
		return "", err
	}
	return target, nil
}

// removeStagedPackFile deletes a staging file that is being abandoned, so a
// failed pack import never leaves a hidden copy in the library.
func removeStagedPackFile(path string) {
	if _, isStaging := packStagingTarget(path); isStaging {
		_ = os.Remove(path)
	}
}

// PackInput pairs a staged file path with its pack identity, mirroring the
// `(PathBuf, PackSourceFile)` tuple.
type PackInput struct {
	Path   string
	Source PackSourceFile
}

// ProcessPackFiles renames, deduplicates and scores each staged pack episode
// (implementation of `process_pack_files`).
func ProcessPackFiles(
	ctx context.Context,
	files []PackInput,
	release *models.Release,
	cfg *Config,
	tmdb *TmdbClient,
) ([]PackFileResult, error) {
	results := []PackFileResult{}
	series := ""
	if release.Series != nil {
		series = *release.Series
	}
	for _, input := range files {
		packFile := input.Source
		season := packFile.Season
		episode := packFile.Episode
		episodeRelease := *release
		episodeRelease.IsPack = false
		seasonValue := season
		episodeRelease.Season = &seasonValue
		episodeRelease.SeasonEnd = 0
		episodeValue := episode
		episodeRelease.Episode = &episodeValue
		episodeRelease.EpisodeRange = []int64{episodeValue}
		actual := input.Path
		if _, err := os.Stat(actual); err != nil {
			directory := filepath.Dir(actual)
			if found, ok := BestEpisodeFile(directory, season, episode); ok {
				actual = found
			}
		}
		renamed, err := RenameEpisode(ctx, actual, &episodeRelease, cfg, tmdb)
		if errors.Is(err, ErrInferiorDuplicate) {
			results = append(results, PackFileResult{
				Season:    season,
				Episode:   episode,
				Path:      actual,
				Discarded: true,
			})
			continue
		} else if err != nil {
			removeStagedPackFile(actual)
			return nil, err
		}
		finalPath := actual
		if renamed != "" {
			finalPath = renamed
		}
		archive := filepath.Dir(finalPath)
		// The pack release carries the whole pack's size: each episode must be
		// scored with its own file, or the size bonus would make an equal copy
		// look like an upgrade.
		if info, statErr := os.Stat(finalPath); statErr == nil {
			episodeRelease.SizeBytes = info.Size()
		}
		score := cfg.ReleaseScore(&episodeRelease)
		trashCount := 0
		discarded, err := DiscardIfInferiorWithQuality(
			cfg,
			series,
			season,
			episode,
			score,
			finalPath,
			archive,
			&episodeRelease.Quality,
		)
		if err != nil {
			removeStagedPackFile(finalPath)
			return nil, err
		}
		if !discarded {
			if stagingTarget, isStaging := packStagingTarget(finalPath); isStaging {
				// The gates accepted this episode: only now may it
				// replace the existing library copy it was staged
				// beside. A discarded episode never reaches this
				// point, so its old copy is still untouched.
				promoted, promoteErr := promoteStagedPackFile(finalPath, stagingTarget, cfg)
				if promoteErr != nil {
					return nil, promoteErr
				}
				finalPath = promoted
			}
			removed, err := CleanupOldEpisodeWithQuality(
				cfg,
				series,
				season,
				episode,
				score,
				finalPath,
				archive,
				episodeRelease.Quality,
			)
			if err != nil {
				return nil, err
			}
			trashCount = removed
		}
		qualityScore := cfg.FileScore(finalPath, "series", series)
		if score > qualityScore {
			qualityScore = score
		}
		size, _ := SizeOfPath(finalPath)
		results = append(results, PackFileResult{
			Season:       season,
			Episode:      episode,
			Path:         finalPath,
			SizeBytes:    size,
			QualityScore: qualityScore,
			Discarded:    discarded,
			Upgrade:      !discarded && trashCount > 0,
			TrashCount:   trashCount,
		})
	}
	return results, nil
}

// RenameEpisode renames an episode file according to the configured template
// and returns the new path, or "" when there is nothing to do (implementation of
// `rename_episode`).
func RenameEpisode(
	ctx context.Context,
	path string,
	release *models.Release,
	cfg *Config,
	tmdb *TmdbClient,
) (string, error) {
	source, target, ok, err := episodeTarget(ctx, path, release, cfg, tmdb)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	if SamePath(source, target) {
		ApplySidecars(source, target, cfg)
		return target, nil
	}
	series := ""
	if release.Series != nil {
		series = *release.Series
	}
	resolved, err := ResolveExistingTarget(
		source,
		target,
		cfg.ReleaseScore(release),
		cfg,
		"series",
		series,
		&release.Quality,
	)
	if err != nil {
		return "", err
	}
	if resolved {
		return "", ErrInferiorDuplicate
	}
	if err := moveAcrossDevices(source, target); err != nil {
		return "", err
	}
	ApplySidecars(source, target, cfg)
	return target, nil
}

// PreviewEpisodeRename reports only the files that would actually change name
// (implementation of `preview_episode_rename`).
func PreviewEpisodeRename(
	ctx context.Context,
	path string,
	release *models.Release,
	cfg *Config,
	tmdb *TmdbClient,
) (string, error) {
	source, target, ok, err := episodeTarget(ctx, path, release, cfg, tmdb)
	if err != nil {
		return "", err
	}
	if ok && !SamePath(source, target) {
		return target, nil
	}
	return "", nil
}

// filenameMatchesEpisode reports whether a file name contains the given
// season/episode identity (S01E02, 1x02, …).
func filenameMatchesEpisode(name string, season, episode int64) bool {
	lower := strings.ToLower(name)
	if strings.Contains(lower, fmt.Sprintf("s%02de%02d", season, episode)) ||
		strings.Contains(lower, fmt.Sprintf("s%de%d", season, episode)) ||
		strings.Contains(lower, fmt.Sprintf("%dx%02d", season, episode)) ||
		strings.Contains(lower, fmt.Sprintf("%dx%d", season, episode)) {
		return true
	}
	// A multi-episode file ("S01E01-E02", also the scene form "S01E01E02")
	// covers every episode of its range.
	nameSeason, first, last, ok := multiEpisodeRange(name)
	return ok && nameSeason == season && first <= episode && episode <= last
}

// multiEpisodeRange parses the episode range of a multi-episode file name
// ("S01E01-E02", the scene form "S01E01E02"). The range must end at a word
// boundary and stay short, so a dash before the resolution ("S01E01-1080p")
// or a year is never read as a run of hundreds of episodes.
func multiEpisodeRange(name string) (season, first, last int64, ok bool) {
	pattern := utils.MustCachedRegex(`(?i)\bs(?:tagione)?\s*(\d{1,2})\s*e(?:p(?:isodio)?)?\.?\s*(\d{1,4})(?:[-–]e?|e)(\d{1,4})\b`)
	match := pattern.FindStringSubmatch(name)
	if match == nil {
		return 0, 0, 0, false
	}
	season, errSeason := strconv.ParseInt(match[1], 10, 64)
	first, errFirst := strconv.ParseInt(match[2], 10, 64)
	last, errLast := strconv.ParseInt(match[3], 10, 64)
	if errSeason != nil || errFirst != nil || errLast != nil || last < first || last-first >= 100 {
		return 0, 0, 0, false
	}
	return season, first, last, true
}

// namingTagGroups returns the bracket and parenthesis groups of a file stem.
// The rename templates put the quality tags there, so a token found in a group
// is the audio/HDR value the file already uses, not a word of its title.
func namingTagGroups(stem string) []string {
	groups := []string{}
	for _, pattern := range []string{`\[([^\]]*)\]`, `\(([^\)]*)\)`} {
		for _, match := range utils.MustCachedRegex(pattern).FindAllStringSubmatch(stem, -1) {
			if len(match) > 1 {
				groups = append(groups, match[1])
			}
		}
	}
	return groups
}

// namingAudioToken returns the audio codec as written in a file name ("EAC3",
// "ddp", "DTS-HD"), so a repair keeps the spelling the file already carries.
// MediaInfo calls E-AC-3 "EAC3" and ffprobe calls it "ddp": a repair that
// switched between the two aliases renamed the same episode back and forth on
// every pass, depending on which probe answered first.
func namingAudioToken(name string) string {
	pattern := utils.MustCachedRegex(`(?i)(?:^|[^a-z])(e-?ac-?3|dd\+|ddp|dts[- ]?hd(?:[- ]?hra)?|dts[- ]?x|dts|truehd|ac-?3|aac|flac|opus|mp3)(?:[^a-z]|$)`)
	scan := func(value string) string {
		match := pattern.FindStringSubmatchIndex(value)
		if match == nil {
			return ""
		}
		token := value[match[2]:match[3]]
		// "EAC3 Atmos" is one label: keep the object-audio bit so a repair does
		// not drop it just because the token scan stopped at the codec.
		if strings.HasPrefix(strings.ToLower(strings.TrimLeft(value[match[1]:], " .-_")), "atmos") {
			token += " Atmos"
		}
		return token
	}
	stem := fileStem(name)
	groups := namingTagGroups(stem)
	for _, group := range groups {
		if token := scan(group); token != "" {
			return token
		}
	}
	// Bracketed names keep their tags in the groups: scanning the title too
	// would read a word of the episode ("DTS", "AC3") as a codec.
	if len(groups) == 0 {
		return scan(stem)
	}
	return ""
}

// namingAudioFamily groups the spellings of the same audio codec.
func namingAudioFamily(value string) string {
	lowered := strings.ToLower(strings.TrimSpace(value))
	lowered = strings.TrimSuffix(lowered, " atmos")
	switch lowered {
	case "ddp", "dd+", "eac3", "e-ac-3", "eac-3", "dolby digital plus":
		return "ddp"
	case "ac3", "ac-3", "dolby digital":
		return "ac3"
	case "truehd", "true hd":
		return "truehd"
	case "dts-hd", "dts hd", "dtshd", "dts-hd-hra", "dts-hd hra", "dts-hd ma", "dts-hd-ma":
		return "dts-hd"
	case "dtsx", "dts-x", "dts:x":
		return "dts-x"
	case "dts", "aac", "flac", "opus", "mp3":
		return lowered
	}
	return ""
}

// namingAudio returns the audio token to render in the target name: the
// spelling already in the file when it means the same codec, otherwise the
// probe result (a real correction), otherwise the release value.
func namingAudio(name string, release models.Quality, media mediaTags) string {
	audio := release.Audio
	if token := namingAudioToken(name); token != "" {
		audio = token
	}
	if media.AudioCodec != nil {
		family := namingAudioFamily(*media.AudioCodec)
		if family != "" && family != namingAudioFamily(audio) {
			audio = *media.AudioCodec
		}
	}
	return namingAudioDisplay(audio)
}

// namingAudioDisplays is how a codec reads in a file name when the only
// spelling at hand is the parser's or ffprobe's lower-case label.
var namingAudioDisplays = map[string]string{
	"ddp": "DDP", "ac3": "AC3", "truehd": "TrueHD", "dts": "DTS", "dts-hd": "DTS-HD",
	"dts-x": "DTS-X", "aac": "AAC", "flac": "FLAC", "opus": "Opus", "mp3": "MP3",
}

// namingAudioDisplay writes an all-lower-case audio label ("ddp", "ac3 atmos")
// the way names spell it ("DDP", "AC3 Atmos"). A label with any capital came
// from the file name or MediaInfo and is kept as written.
func namingAudioDisplay(audio string) string {
	if audio == "" || audio != strings.ToLower(audio) {
		return audio
	}
	label, atmos := audio, false
	if trimmed := strings.TrimSuffix(label, " atmos"); trimmed != label {
		label, atmos = trimmed, true
	}
	display, ok := namingAudioDisplays[namingAudioFamily(label)]
	if !ok {
		return audio
	}
	if atmos {
		display += " Atmos"
	}
	return display
}

// namingHDRToken returns the HDR label as written in a file name. As with the
// audio token, the spelling must not change just because one pass has a probe
// result and the next one falls back to the name.
func namingHDRToken(name string) string {
	pattern := utils.MustCachedRegex(`(?i)(?:^|[^a-z0-9])(dv[ .-]?hdr ?10\+?|dovi|dv|hdr10\+|hdr10plus|hdr10|hlg|hdr)(?:[^a-z0-9]|$)`)
	scan := func(value string) string {
		if match := pattern.FindStringSubmatch(value); match != nil {
			return match[1]
		}
		return ""
	}
	stem := fileStem(name)
	groups := namingTagGroups(stem)
	for _, group := range groups {
		if token := scan(group); token != "" {
			return token
		}
	}
	if len(groups) == 0 {
		return scan(stem)
	}
	return ""
}

// namingHDR keeps the label already in the file when no probe contradicts it:
// a probe result only wins when it says something new, never when it merely
// says less ("DV" against an existing "DV HDR10").
func namingHDR(name string, release models.Quality, media mediaTags) string {
	hdr := release.HDR
	if token := namingHDRToken(name); token != "" {
		hdr = token
	}
	if media.HDR != nil && !strings.EqualFold(strings.TrimSpace(*media.HDR), strings.TrimSpace(hdr)) {
		if hdr == "" {
			hdr = *media.HDR
		} else if !hdrAlreadyCovered(hdr, *media.HDR) {
			hdr = *media.HDR
		}
	}
	return hdr
}

// hdrAlreadyCovered reports whether the existing label already carries every
// hint of the probe result, ignoring the order and the punctuation ("DV HDR10"
// covers "DV", and "DVHDR" covers "DV HDR10").
func hdrAlreadyCovered(existing, probe string) bool {
	tokens := func(value string) map[string]bool {
		lowered := strings.ToLower(value)
		out := map[string]bool{}
		for _, token := range []string{"dv", "hdr10plus", "hdr10", "hlg", "hdr"} {
			if strings.Contains(lowered, token) {
				out[token] = true
			}
		}
		return out
	}
	have, want := tokens(existing), tokens(probe)
	if len(want) == 0 {
		return true
	}
	for token := range want {
		if !have[token] && !(token == "hdr10" && have["hdr10plus"]) {
			return false
		}
	}
	return true
}

// episodeTarget computes the (source, target) rename pair for an episode
// (implementation of `episode_target`).
func episodeTarget(
	ctx context.Context,
	path string,
	release *models.Release,
	cfg *Config,
	tmdb *TmdbClient,
) (string, string, bool, error) {
	if !cfg.RenameEpisodes || release.IsPack || release.Kind != "series" {
		return "", "", false, nil
	}
	if release.Season == nil || release.Episode == nil || release.Series == nil {
		return "", "", false, nil
	}
	season := *release.Season
	episode := *release.Episode
	series := cfg.FindSeriesByName(*release.Series)
	if series == nil {
		return "", "", false, nil
	}
	var resolvedTitle *string
	// TMDB has no per-episode endpoint for E00 specials/recaps. Keep the
	// configured fallback title instead of failing the completed import on its
	// expected 404 response.
	// Titles come from TMDB, or from TVDB without a TMDB key.
	meta := seriesMetadataWith(cfg, tmdb)
	if tmdb != nil && episode > 0 && meta.Configured() {
		tmdbID := meta.StoredID(series)
		if tmdbID == "" {
			resolved, err := meta.ResolveSeriesID(ctx, series.Name)
			if err != nil {
				if meta.Source() == "tmdb" {
					return "", "", false, err
				}
				// The TVDB login (key/PIN) is easier to get wrong: a failure
				// only costs the episode title, never the import.
				logging.Warn("episode metadata unavailable; using fallback title",
					"series", series.Name, "source", meta.Source(), "error", err.Error())
			}
			if resolved != nil {
				tmdbID = *resolved
			} else {
				tmdbID = ""
			}
		}
		if tmdbID != "" {
			t, err := meta.EpisodeTitle(ctx, tmdbID, season, episode)
			if err != nil {
				// Metadata only improves the display name. A missing/unknown
				// episode (or a temporary provider failure) must never prevent a
				// completed video from being archived and compared by quality.
				logging.Warn("episode metadata unavailable; using fallback title",
					"series", series.Name, "season", season, "episode", episode, "error", err.Error())
			} else {
				resolvedTitle = t
			}
		}
	}
	title := fmt.Sprintf("Episodio %d", episode)
	if episode == 0 {
		title = "Speciale"
	}
	if resolvedTitle != nil {
		title = *resolvedTitle
	}
	files, err := VideoFiles(path)
	if err != nil {
		return "", "", false, err
	}
	mainFiles := make([]string, 0, len(files))
	for _, file := range files {
		if !isSampleVideo(file) {
			mainFiles = append(mainFiles, file)
		}
	}
	files = mainFiles
	var source string
	if len(files) == 1 {
		source = files[0]
	} else {
		matches := []string{}
		for _, file := range files {
			if filenameMatchesEpisode(filepath.Base(file), season, episode) {
				matches = append(matches, file)
			}
		}
		if len(matches) != 1 {
			return "", "", false, nil
		}
		source = matches[0]
	}
	extension := strings.TrimPrefix(filepath.Ext(source), ".")
	if extension == "" {
		extension = "mkv"
	}
	title = safeComponent(title)
	effective, audioFull, channels, language := namingQualityFor(source, release.Quality, cfg.DefaultLanguage())
	targetStem := renderEpisodeName(cfg, series.Name, title, season, episodeFileRun(release), effective, audioFull, channels, language)
	targetStem = cleanupFilename(sanitizeInvalid(targetStem))
	targetName := fmt.Sprintf("%s.%s", targetStem, extension)
	target := filepath.Join(filepath.Dir(source), targetName)
	return source, target, true, nil
}

// namingQualityFor is the quality a file is named with: the release's tags,
// corrected by what MediaInfo (or ffprobe) reads from the file itself, with
// the audio joined to its channels ("AC3 5.1") for the legacy {Audio} token
// and the languages of the tracks, or defaultLanguage when neither the file
// nor the release says.
func namingQualityFor(source string, quality models.Quality, defaultLanguage string) (effective models.Quality, audioFull, channels, language string) {
	media := readMediaTags(source)
	effective = quality
	if media.Resolution != nil {
		effective.Resolution = *media.Resolution
	}
	if media.VideoCodec != nil {
		effective.Codec = *media.VideoCodec
	}
	effective.Audio = namingAudio(filepath.Base(source), quality, media)
	effective.HDR = namingHDR(filepath.Base(source), quality, media)
	language = defaultLanguage
	if media.Languages != nil && *media.Languages != "" {
		language = *media.Languages
	} else if strings.TrimSpace(quality.Language) != "" {
		language = quality.Language
	}
	if mapped := mediaLanguage(language); mapped != nil {
		language = *mapped
	} else {
		language = ""
	}
	audioParts := []string{}
	if effective.Audio != "" {
		audioParts = append(audioParts, effective.Audio)
	}
	if media.Channels != nil && *media.Channels != "" {
		audioParts = append(audioParts, *media.Channels)
		channels = *media.Channels
	}
	return effective, strings.Join(audioParts, " "), channels, language
}

// episodeFileRun is the run of episodes one file holds, used to name it: a
// single episode, or a contiguous multi-episode run ("S01E01-E02") that media
// servers list as every episode. Anything that is not a clean contiguous run
// falls back to the first episode, so a name never claims an episode the file
// may not contain.
func episodeFileRun(release *models.Release) []int64 {
	if release == nil {
		return nil
	}
	first := int64(0)
	if release.Episode != nil {
		first = *release.Episode
	}
	seen := make(map[int64]bool, len(release.EpisodeRange))
	run := make([]int64, 0, len(release.EpisodeRange))
	for _, episode := range release.EpisodeRange {
		if episode < 0 || seen[episode] {
			continue
		}
		seen[episode] = true
		run = append(run, episode)
	}
	sort.Slice(run, func(i, j int) bool { return run[i] < run[j] })
	if len(run) < 2 || first <= 0 || run[0] != first {
		if first > 0 || len(run) == 0 {
			return []int64{first}
		}
		return run[:1]
	}
	for index := 1; index < len(run); index++ {
		if run[index] != run[index-1]+1 {
			return []int64{first}
		}
	}
	return run
}

// episodeNameMarker renders the episode part of a file name: "E01", or
// "E01-E02" for a contiguous multi-episode file.
func episodeNameMarker(episodes []int64) string {
	if len(episodes) == 0 {
		return ""
	}
	if len(episodes) == 1 {
		return fmt.Sprintf("E%02d", episodes[0])
	}
	return fmt.Sprintf("E%02d-E%02d", episodes[0], episodes[len(episodes)-1])
}

// renderEpisodeName renders the configured rename format for one episode from
// already-resolved components. It is the single place the {Token} template is
// applied, so the import/rename path and the folder-rename review tool produce
// the same name.
func renderEpisodeName(cfg *Config, seriesName, title string, season int64, episodes []int64, quality models.Quality, audioFull, channels, language string) string {
	marker := episodeNameMarker(episodes)
	token := func(value string) string {
		value = strings.TrimSpace(value)
		if value == "" || strings.EqualFold(value, "unknown") {
			return ""
		}
		return value
	}
	if cfg == nil {
		return fmt.Sprintf("%s - S%02d%s - %s", seriesName, season, marker, title)
	}
	seriesName = sanitizeInvalid(seriesName)
	switch cfg.RenameFormat {
	case "standard":
		return fmt.Sprintf(
			"%s - S%02d%s - %s [%s][%s]",
			seriesName, season, marker, title, token(quality.Resolution), token(quality.Codec),
		)
	case "full", "completo":
		return fmt.Sprintf(
			"%s - S%02d%s - %s [%s][%s][%s][%s][%s]",
			seriesName, season, marker, title, token(quality.Resolution), token(quality.Audio), token(quality.HDR), token(quality.Codec), token(language),
		)
	case "custom":
		sourceToken := token(sourceLabel(quality.Source))
		rendered := cfg.RenameTemplate
		replacements := []struct{ from, to string }{
			{"{Serie}", seriesName},
			{"{Stagione}", fmt.Sprintf("S%02d", season)},
			{"{Episodio}", marker},
			{"{Titolo}", title},
			{"{Source}", sourceToken},
			{"{Sorgente}", sourceToken},
			{"{Gruppo}", token(quality.Group)},
			{"{Risoluzione}", token(quality.Resolution)},
			{"{VideoCodec}", token(quality.Codec)},
			{"{Audio}", token(audioFull)},
			{"{AudioCodec}", token(audioFull)},
			{"{Canali}", token(channels)},
			{"{HDR}", token(quality.HDR)},
			{"{Lingue}", token(language)},
		}
		for _, replacement := range replacements {
			rendered = strings.ReplaceAll(rendered, replacement.from, replacement.to)
		}
		return rendered
	default:
		return fmt.Sprintf("%s - S%02d%s - %s", seriesName, season, marker, title)
	}
}

// renderMovieName renders the custom movie template from resolved components;
// an empty template falls back to the default. Tokens a movie does not have
// ({Serie}, {Stagione}, {Episodio}) render empty, and the empty brackets they
// leave are removed by cleanupFilename like every other missing value.
func renderMovieName(template, title, year string, quality models.Quality, audioFull, channels, language string) string {
	token := func(value string) string {
		value = strings.TrimSpace(value)
		if value == "" || strings.EqualFold(value, "unknown") {
			return ""
		}
		return value
	}
	if strings.TrimSpace(template) == "" {
		template = defaultRenameMovieTemplateValue
	}
	sourceToken := token(sourceLabel(quality.Source))
	return strings.NewReplacer(
		"{Titolo}", title,
		"{Anno}", token(year),
		"{Source}", sourceToken,
		"{Sorgente}", sourceToken,
		"{Gruppo}", token(quality.Group),
		"{Risoluzione}", token(quality.Resolution),
		"{VideoCodec}", token(quality.Codec),
		"{Audio}", token(audioFull),
		"{AudioCodec}", token(audioFull),
		"{Canali}", token(channels),
		"{HDR}", token(quality.HDR),
		"{Lingue}", token(language),
		"{Serie}", "", "{Stagione}", "", "{Episodio}", "",
	).Replace(template)
}

// movieNameStem renders a movie's file name, without extension, in the
// configured rename format. It is the one place the format is applied to
// movies, so the import, the folder-rename tool and the settings preview give
// the same name.
func movieNameStem(cfg *Config, title, year string, quality models.Quality, audioFull, channels, language string) string {
	yearTag := ""
	if year != "" {
		yearTag = " (" + year + ")"
	}
	switch cfg.RenameFormat {
	case "standard":
		return fmt.Sprintf("%s%s [%s][%s]", title, yearTag, quality.Resolution, quality.Codec)
	case "full", "completo":
		return fmt.Sprintf("%s%s [%s][%s][%s][%s]", title, yearTag, quality.Resolution, audioFull, quality.HDR, quality.Codec)
	case "custom":
		return renderMovieName(cfg.RenameMovieTemplate, title, year, quality, audioFull, channels, language)
	default:
		return title + yearTag
	}
}

// officialMovieTitle is the title the library names a film with. When the film
// is monitored its own TMDB id is authoritative: a search by name returns the
// first fuzzy hit, and searching "The Beast" (2026) returns another film
// ("Heart of the Beast - Nel profondo selvaggio"), which named the file after
// the wrong movie. A release that is not in the list falls back to the search,
// keeping the first result that really carries the release's own name.
func officialMovieTitle(ctx context.Context, tmdb *TmdbClient, configuredName string, year *int64, tmdbID string) (string, error) {
	if !tmdb.Configured() {
		return configuredName, nil
	}
	if id := strings.TrimSpace(tmdbID); id != "" {
		details, err := tmdb.MovieDetails(ctx, id)
		if err != nil {
			return "", err
		}
		if details != nil && details.Title != nil && tmdbTitleFitsName(*details.Title, configuredName) {
			return *details.Title, nil
		}
		return configuredName, nil
	}
	results, err := tmdb.SearchMovies(ctx, configuredName)
	if err != nil {
		return "", err
	}
	if picked := pickSearchedMovieTitle(results, configuredName, year); picked != "" {
		return picked, nil
	}
	return configuredName, nil
}

// pickSearchedMovieTitle chooses, among the search results, the title of the
// film the release names: none of the others can rename it, because the first
// hit is often another film that only shares a word with it. The year settles
// the ties when both sides carry one.
func pickSearchedMovieTitle(results []TmdbItem, name string, year *int64) string {
	fallback := ""
	for _, item := range results {
		if item.Title == nil || !tmdbTitleFitsName(*item.Title, name) {
			continue
		}
		if year != nil && item.ReleaseDate != nil && len(*item.ReleaseDate) >= 4 {
			if itemYear, err := strconv.ParseInt((*item.ReleaseDate)[:4], 10, 64); err == nil && absInt64(itemYear-*year) <= 1 {
				return *item.Title
			}
		}
		if fallback == "" {
			fallback = *item.Title
		}
	}
	return fallback
}

// tmdbTitleFitsName reports whether a title TMDB returned describes the name a
// release carries: one opens the other, so "The Veil" fits a release named
// "The Veil 2024 1080p WEB-DL" while "Heart of the Beast" does not fit
// "The Beast".
func tmdbTitleFitsName(title, name string) bool {
	titleWords, titleOK := libraryTitleWords(title)
	nameWords, nameOK := libraryTitleWords(name)
	if !titleOK || !nameOK {
		return false
	}
	return wordsOpenTitle(titleWords, nameWords) || wordsOpenTitle(nameWords, titleWords)
}

// RenameMovie renames a movie file according to the configured template and
// returns the new path, or "" when there is nothing to do (implementation of
// `rename_movie`).
func RenameMovie(
	ctx context.Context,
	path string,
	release *models.Release,
	cfg *Config,
	tmdb *TmdbClient,
) (string, error) {
	if !cfg.RenameEpisodes || release.Kind != "movie" {
		return "", nil
	}
	configured := release.Title
	configuredName := strings.ReplaceAll(configured, ".", " ")
	tmdbID := ""
	if movie := cfg.FindMovieMatchManual(release.Title, release.Year); movie != nil {
		configuredName = movie.Name
		tmdbID = movie.TmdbID
	}
	officialTitle, err := officialMovieTitle(ctx, tmdb, configuredName, release.Year, tmdbID)
	if err != nil {
		return "", err
	}
	officialYear := release.Year
	files, err := VideoFiles(path)
	if err != nil {
		return "", err
	}
	mainFiles := make([]string, 0, len(files))
	for _, file := range files {
		if !isSampleVideo(file) {
			mainFiles = append(mainFiles, file)
		}
	}
	if len(mainFiles) != 1 {
		return "", nil
	}
	source := mainFiles[0]
	effective, audioFull, channels, language := namingQualityFor(source, release.Quality, cfg.DefaultLanguage())
	officialTitle = sanitizeInvalid(officialTitle)
	year := ""
	if officialYear != nil {
		year = strconv.FormatInt(*officialYear, 10)
	}
	stem := movieNameStem(cfg, officialTitle, year, effective, audioFull, channels, language)
	stem = cleanupFilename(sanitizeInvalid(stem))
	extension := strings.TrimPrefix(filepath.Ext(source), ".")
	if extension == "" {
		extension = "mkv"
	}
	target := filepath.Join(filepath.Dir(source), fmt.Sprintf("%s.%s", stem, extension))
	if SamePath(source, target) {
		return target, nil
	}
	resolved, err := ResolveExistingTarget(
		source,
		target,
		cfg.ReleaseScore(release),
		cfg,
		"movie",
		release.Title,
		&release.Quality,
	)
	if err != nil {
		return "", err
	}
	if resolved {
		return "", ErrInferiorDuplicate
	}
	if err := moveAcrossDevices(source, target); err != nil {
		return "", err
	}
	ApplySidecars(source, target, cfg)
	return target, nil
}

// movieArtworkKinds maps the generic artwork names bundled in release folders
// to the Jellyfin/Kodi sidecar suffix written next to the video.
var movieArtworkKinds = map[string]string{
	"poster":     "poster",
	"folder":     "poster",
	"cover":      "poster",
	"backdrop":   "backdrop",
	"fanart":     "backdrop",
	"background": "backdrop",
	"landscape":  "landscape",
	"thumb":      "thumb",
	"logo":       "logo",
	"clearart":   "clearart",
	"banner":     "banner",
	"disc":       "disc",
}

// movieSubtitleExtensions are the external subtitle containers kept next to the
// video when a movie folder is flattened.
var movieSubtitleExtensions = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".vtt": true, ".sup": true,
}

// movieFlatFilesEnabled reports whether single-video movie folders are moved up
// into the archive root as flat files. It is on by default; set
// `movies_flat_files` to no/false/0 to keep the original torrent folder.
func movieFlatFilesEnabled(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	value, ok := cfg.Settings[settingMoviesFlatFiles]
	if !ok {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "no", "false", "0", "off":
		return false
	default:
		return true
	}
}

// flattenMovieFolder moves a movie's single video — together with its external
// subtitles and bundled artwork — from its torrent folder up to the archive
// root, then removes the now-empty folder(s). It is a no-op when the feature is
// disabled, the archive root is unknown, the video already sits in the root, or
// the destination name is already taken (never clobber an existing movie).
func flattenMovieFolder(cfg *Config, release *models.Release, videoPath string) (string, error) {
	if !movieFlatFilesEnabled(cfg) || release == nil || strings.TrimSpace(videoPath) == "" {
		return videoPath, nil
	}
	root, ok := ConfiguredDestinationFor(release, cfg)
	if !ok || strings.TrimSpace(root) == "" {
		return videoPath, nil
	}
	root = filepath.Clean(root)
	videoPath = filepath.Clean(videoPath)
	dir := filepath.Clean(filepath.Dir(videoPath))
	if SamePath(dir, root) || !pathWithin(dir, root) {
		return videoPath, nil
	}
	target := filepath.Clean(filepath.Join(root, filepath.Base(videoPath)))
	if hasParentComponent(target) {
		return videoPath, fmt.Errorf("invalid movie destination path: %s", target)
	}
	if SamePath(videoPath, target) {
		return videoPath, nil
	}
	if _, err := os.Stat(target); err == nil {
		// An equally named movie is already archived: leave this one untouched
		// rather than overwrite it.
		return videoPath, nil
	}
	if err := moveAcrossDevices(videoPath, target); err != nil {
		return videoPath, err
	}
	moveMovieCompanions(dir, root, filepath.Base(videoPath), filepath.Base(target))
	removeEmptyDirsUpTo(dir, root)
	renameLeftoverMovieFolder(dir, root, strings.TrimSuffix(filepath.Base(target), filepath.Ext(target)))
	return target, nil
}

// renameLeftoverMovieFolder gives a clean name to a movie folder that could not
// be fully flattened (unknown companion files kept it non-empty), so it is
// still recognisable instead of keeping the raw torrent folder name.
func renameLeftoverMovieFolder(dir, root, stem string) {
	stem = safeComponent(strings.TrimSpace(stem))
	if stem == "" {
		return
	}
	dir = filepath.Clean(dir)
	root = filepath.Clean(root)
	if hasParentComponent(dir) || hasParentComponent(root) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	if !SamePath(filepath.Dir(dir), root) {
		return
	}
	target := filepath.Clean(filepath.Join(root, stem))
	if hasParentComponent(target) {
		return
	}
	if _, err := os.Stat(target); err == nil {
		return
	}
	_ = os.Rename(dir, target)
}

// moveMovieCompanions relocates the subtitles and artwork of a flattened movie
// next to the video, renaming them so media servers still associate them.
func moveMovieCompanions(oldDir, root, sourceBase, targetBase string) {
	oldDir = filepath.Clean(oldDir)
	root = filepath.Clean(root)
	if hasParentComponent(oldDir) || hasParentComponent(root) {
		return
	}
	stem := strings.TrimSuffix(filepath.Base(targetBase), filepath.Ext(targetBase))
	sourcePath := filepath.Join(oldDir, sourceBase)
	entries, err := os.ReadDir(oldDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		source := filepath.Clean(filepath.Join(oldDir, name))
		ext := strings.ToLower(filepath.Ext(name))
		var targetName string
		switch {
		case movieSubtitleExtensions[ext]:
			if remainder, ok := associatedSidecarRemainder(sourcePath, name); ok {
				targetName = stem + remainder
			} else {
				// A subtitle with a different stem is not proven to belong to
				// this movie; leave it in place instead of guessing a language.
				continue
			}
		case ext == ".nfo":
			targetName = stem + ".nfo"
		default:
			kind := movieArtworkKind(name)
			if kind == "" {
				// Unknown companion: keep it in place so nothing is lost or
				// silently clobbered in the shared root.
				continue
			}
			targetName = stem + "-" + kind + filepath.Ext(name)
		}
		target := filepath.Clean(filepath.Join(root, targetName))
		if hasParentComponent(target) {
			continue
		}
		if _, statErr := os.Stat(target); statErr == nil {
			continue
		}
		_ = moveAcrossDevices(source, target)
	}
}

// movieArtworkKind returns the Jellyfin sidecar suffix for a bundled artwork
// file, or "" when the name is not a recognised artwork kind.
func movieArtworkKind(name string) string {
	base := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name))))
	if kind, ok := movieArtworkKinds[base]; ok {
		return kind
	}
	return ""
}

// removeEmptyDirsUpTo deletes `from` and its empty parents up to (excluding)
// root, so a flattened folder leaves no empty shell behind.
func removeEmptyDirsUpTo(from, root string) {
	dir := filepath.Clean(from)
	root = filepath.Clean(root)
	if hasParentComponent(dir) || hasParentComponent(root) {
		return
	}
	for !SamePath(dir, root) && pathWithin(dir, root) {
		if hasParentComponent(dir) {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			return
		}
		parent := filepath.Dir(dir)
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = parent
	}
}

// RestoreSourceToken restores the source token in a name that lost it,
// inserting `[WEB-DL]`/`[HDTV]`… right before the first resolution tag (implementation of
// `restore_source_token`).
func RestoreSourceToken(name, source string) (string, bool) {
	label := strings.TrimSpace(sourceLabel(source))
	if label == "" || strings.EqualFold(label, "unknown") {
		return "", false
	}
	if strings.Contains(strings.ToLower(name), strings.ToLower(label)) {
		return "", false
	}
	marker, err := utils.CachedRegex(`(?i)\[(?:2160p|1080p|720p|576p|480p|360p)\]`)
	if err != nil {
		return "", false
	}
	location := marker.FindStringIndex(name)
	if location == nil {
		return "", false
	}
	var builder strings.Builder
	builder.Grow(len(name) + len(label) + 2)
	builder.WriteString(name[:location[0]])
	builder.WriteByte('[')
	builder.WriteString(label)
	builder.WriteByte(']')
	builder.WriteString(name[location[0]:])
	return builder.String(), true
}

// isGenericEpisodeTitle reports whether a metadata title is a placeholder
// rather than a real name: some providers answer "Episodio 5" (or the same in
// another language) for an episode whose translation is missing, and the real
// title only exists in the original language.
func isGenericEpisodeTitle(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	pattern, err := utils.CachedRegex(`(?i)^(?:episodio|episode|folge|épisode|aflevering|capítulo|capitulo|episódio|temporada)\s*\d+$`)
	return err == nil && pattern.MatchString(value)
}

// EpisodeNameConforms reports whether a file already follows the configured
// rename format, without TMDB or MediaInfo (implementation of `episode_name_conforms`).
func EpisodeNameConforms(path string, release *models.Release, cfg *Config) bool {
	if !cfg.RenameEpisodes || release.Kind != "series" {
		return false
	}
	if release.Season == nil || release.Episode == nil || release.Series == nil {
		return false
	}
	season := *release.Season
	episode := *release.Episode
	seriesName := *release.Series
	series := cfg.FindSeriesByName(seriesName)
	if series == nil {
		return false
	}
	stem := strings.ToLower(fileStem(path))
	seriesName = sanitizeInvalid(series.Name)
	var prefix string
	switch cfg.RenameFormat {
	case "custom":
		rendered := cfg.RenameTemplate
		rendered = strings.ReplaceAll(rendered, "{Serie}", seriesName)
		rendered = strings.ReplaceAll(rendered, "{Stagione}", fmt.Sprintf("S%02d", season))
		rendered = strings.ReplaceAll(rendered, "{Episodio}", fmt.Sprintf("E%02d", episode))
		if index := strings.Index(rendered, "{"); index >= 0 {
			prefix = rendered[:index]
		} else {
			prefix = rendered
		}
	default:
		prefix = fmt.Sprintf("%s - S%02dE%02d - ", seriesName, season, episode)
	}
	// Names with empty groups (`[]`/`()`) or literal placeholders are artifacts
	// of a partially applied template: they must be renamed to clean them up.
	emptyGroups, err := utils.CachedRegex(`\[\s*\]|\(\s*\)`)
	if (err == nil && emptyGroups.MatchString(stem)) ||
		strings.Contains(stem, "{") ||
		strings.Contains(stem, "}") {
		return false
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" || !strings.HasPrefix(stem, prefix) {
		return false
	}
	// A generic "Episodio N" title is the fallback the rename writes when the
	// episode metadata was unavailable. When a provider is configured a real
	// title can still arrive, so the name must be retried until it lands; with
	// no provider there is nothing to fetch and the fallback is the best we can
	// do, so it conforms. An episode the provider does not know yet keeps the
	// fallback and is simply retried on the next pass. The series prefix matched
	// first, so a real title that happens to mention "episodio" is left alone.
	if cfg.TmdbAPIKey != nil || cfg.TvdbAPIKey() != nil {
		if genericTitle, genericErr := utils.CachedRegex(`(?i)(?:^|[\s\-])episodio\s+\d+(?:\b|$)`); genericErr == nil && genericTitle.MatchString(stem) {
			return false
		}
	}
	return true
}

// sidecarSuffixAfterEpisode keeps language and flag suffixes when a sidecar
// with an older filename is adopted by episode identity (SxxEyy/NxNN).
func sidecarSuffixAfterEpisode(name, extension string) string {
	pattern, err := utils.CachedRegex(`(?i)(?:s\d{1,2}e|\d{1,2}x)\d{1,4}`)
	if err == nil {
		if match := pattern.FindStringIndex(name); match != nil {
			if remainder := strings.TrimLeft(name[match[1]:], " ._-"); remainder != "" {
				return remainder
			}
		}
	}
	return extension
}

// RenameSidecars renames the files associated with a video (thumbnail,
// subtitles, nfo, …) so they follow the new base name (implementation of
// `rename_sidecars`). The second element of each pair is empty when the sidecar
// was moved to the trash.
func RenameSidecars(source, target string, cfg *Config) ([][2]string, error) {
	parent := filepath.Dir(source)
	sourceStem := fileStem(source)
	targetStem := fileStem(target)
	if sourceStem == "" || targetStem == "" {
		return [][2]string{}, nil
	}
	targetStemLower := strings.ToLower(targetStem)
	targetSeason, targetEpisode, targetSEOK := parseSE(targetStem)
	videoExts := map[string]bool{
		"mkv": true, "mp4": true, "avi": true, "m4v": true, "mov": true, "ts": true,
	}
	existing := sidecarNames(parent)
	moved := [][2]string{}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(parent, entry.Name())
		if path == source {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		name := entry.Name()
		extension := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
		if videoExts[extension] || !sidecarExtensions["."+extension] {
			continue
		}
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, targetStemLower) {
			continue
		}
		isDuplicate := strings.Contains(lower, "(copia") || strings.Contains(lower, "(copy")
		if remainder, ok := strings.CutPrefix(name, sourceStem); ok {
			if isDuplicate {
				if err := trashOrRemove(path, cfg); err != nil {
					return nil, err
				}
				moved = append(moved, [2]string{path, ""})
				continue
			}
			newPath := filepath.Join(parent, targetStem+remainder)
			if newPath == path {
				continue
			}
			if _, err := os.Stat(newPath); err == nil {
				// The target companion belongs to the copy being replaced. Keep
				// the incoming one, otherwise an upgrade silently retains the old
				// subtitles and throws away the new ones.
				if err := trashOrRemove(newPath, cfg); err != nil {
					return nil, err
				}
			} else if !os.IsNotExist(err) {
				return nil, err
			}
			if err := moveAcrossDevices(path, newPath); err != nil {
				return nil, err
			}
			moved = append(moved, [2]string{path, newPath})
			continue
		}
		// 2) sidecar "spurio" di un nome precedente: stesso episodio
		// (SxxEyy/NxNN).
		if !targetSEOK {
			continue
		}
		season, episode, ok := parseSE(name)
		if !ok || season != targetSeason || episode != targetEpisode {
			continue
		}
		if isDuplicate {
			if err := trashOrRemove(path, cfg); err != nil {
				return nil, err
			}
			moved = append(moved, [2]string{path, ""})
			continue
		}
		hasCounterpart := false
		for _, candidate := range existing {
			candidateLower := strings.ToLower(candidate)
			if candidate != name &&
				strings.HasPrefix(candidateLower, targetStemLower) &&
				strings.HasSuffix(candidateLower, "."+extension) {
				hasCounterpart = true
				break
			}
		}
		if hasCounterpart {
			if err := trashOrRemove(path, cfg); err != nil {
				return nil, err
			}
			moved = append(moved, [2]string{path, ""})
			continue
		}
		expected := fmt.Sprintf("%s.%s", targetStem, sidecarSuffixAfterEpisode(name, extension))
		if strings.Contains(lower, "-thumb") {
			expected = fmt.Sprintf("%s-thumb.%s", targetStem, sidecarSuffixAfterEpisode(name, extension))
		}
		newPath := filepath.Join(parent, expected)
		if newPath != path {
			if _, err := os.Stat(newPath); err == nil {
				if err := trashOrRemove(path, cfg); err != nil {
					return nil, err
				}
			} else if err := moveAcrossDevices(path, newPath); err != nil {
				return nil, err
			}
			moved = append(moved, [2]string{path, newPath})
		}
	}
	return moved, nil
}

// sidecarNames lists the names of the entries directly inside dir.
func sidecarNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// parseSE parses a (season, episode) pair from a name, accepting `S01E02` and
// `1x02`.
func parseSE(name string) (int64, int64, bool) {
	pattern, err := utils.CachedRegex(
		`(?i)(?:s(?P<s>\d{1,2})e|(?P<ns>\d{1,2})x)(?P<e>\d{1,4})`,
	)
	if err != nil {
		return 0, 0, false
	}
	match := pattern.FindStringSubmatch(name)
	if match == nil {
		return 0, 0, false
	}
	seasonText := submatchNamed(pattern, match, "s")
	if seasonText == "" {
		seasonText = submatchNamed(pattern, match, "ns")
	}
	if seasonText == "" {
		return 0, 0, false
	}
	season, err := strconv.ParseInt(seasonText, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	episode, err := strconv.ParseInt(submatchNamed(pattern, match, "e"), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return season, episode, true
}

// ApplySidecars applies the sidecar rename and logs the outcome (implementation of
// `apply_sidecars`).
func ApplySidecars(source, target string, cfg *Config) {
	sidecars, err := RenameSidecars(source, target, cfg)
	if err != nil {
		logging.Warn("rename sidecar failed", "error", err)
		return
	}
	for _, pair := range sidecars {
		if pair[1] == "" {
			logging.Debug("rename sidecar: duplicate moved to trash", "from", pair[0])
		} else {
			logging.Debug("rename sidecar", "from", pair[0], "to", pair[1])
		}
	}
}

// ApplySidecarsTo moves the sidecars of source into the directory of target,
// renaming them after the target stem. Used when the video moves to a different
// directory (manual archive): RenameSidecars would only rename them in place in
// the source folder, leaving the archived video without subtitles/NFO.
func ApplySidecarsTo(source, target string, cfg *Config) {
	sidecars, err := MoveSidecarsToTarget(source, target, cfg)
	if err != nil {
		logging.Warn("move sidecar failed", "error", err)
		return
	}
	for _, pair := range sidecars {
		if pair[1] == "" {
			logging.Debug("move sidecar: duplicate moved to trash", "from", pair[0])
		} else {
			logging.Debug("move sidecar", "from", pair[0], "to", pair[1])
		}
	}
}

// ApplyCopySidecarsTo is ApplySidecarsTo for a video that keeps seeding in its
// download folder: the library gets a copy of each companion.
func ApplyCopySidecarsTo(source, target string, cfg *Config) {
	sidecars, err := CopySidecarsToTarget(source, target, cfg)
	if err != nil {
		logging.Warn("copy sidecar failed", "error", err)
		return
	}
	for _, pair := range sidecars {
		logging.Debug("copy sidecar", "from", pair[0], "to", pair[1])
	}
}

// MoveSidecarsToTarget moves the sidecar files sitting next to source into the
// directory of target, renamed after the target stem. Only companions whose
// name starts with the complete source stem are moved.
func MoveSidecarsToTarget(source, target string, cfg *Config) ([][2]string, error) {
	return transferSidecarsToTarget(source, target, cfg, false)
}

// CopySidecarsToTarget is MoveSidecarsToTarget for a video that stays in the
// download folder to keep seeding: the library receives its own companion
// files without taking them away from the torrent.
func CopySidecarsToTarget(source, target string, cfg *Config) ([][2]string, error) {
	return transferSidecarsToTarget(source, target, cfg, true)
}

// DiscardSidecars moves the sidecars of a discarded duplicate video to the
// trash (implementation of `discard_sidecars`).
func DiscardSidecars(source string, cfg *Config) (int, error) {
	stem := fileStem(source)
	if stem == "" {
		return 0, nil
	}
	moved := 0
	for _, path := range sidecarPathsForVideo(source) {
		if err := trashOrRemove(path, cfg); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}

// trashOrRemove removes a sidecar according to the cleanup action (implementation of
// `trash_or_remove`). When the action is "move" the trash folder must be
// configured: refusing is safer than deleting a file the user asked to keep.
func trashOrRemove(path string, cfg *Config) error {
	path = filepath.Clean(path)
	if hasParentComponent(path) {
		return fmt.Errorf("invalid path: %s", path)
	}
	if cfg.CleanupAction == "delete" {
		return os.Remove(path)
	}
	// ResolveTrashPath always yields a usable directory (configured trash_path
	// or <data>/trash); MoveToTrash creates it when missing.
	_, err := MoveToTrash(path, cfg.ResolveTrashPath())
	return err
}

// safeComponent replaces the characters that cannot appear in a file name.
func safeComponent(value string) string {
	var builder strings.Builder
	for _, character := range value {
		switch character {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			builder.WriteRune('_')
		default:
			builder.WriteRune(character)
		}
	}
	return strings.TrimSpace(builder.String())
}

// mediaTags is the implemented `MediaTags`.
type mediaTags struct {
	Resolution *string
	VideoCodec *string
	AudioCodec *string
	Channels   *string
	HDR        *string
	Languages  *string
}

// mediainfoHeaderOnly is the parse speed of the read that names a file: at 0
// mediainfo stops after the container header instead of walking every frame.
// Resolution, codecs, HDR, channels and the tracks' languages are all in the
// header; a whole-file pass costs seconds on a 2160p release where the header
// costs milliseconds (docs/measurements.md, *Reading a file to name it*).
const mediainfoHeaderOnly = "0"

// mediainfoRead runs the `mediainfo` binary. A variable so the tests can stand
// in for it without the real binary and without a media file.
var mediainfoRead = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "mediainfo", args...).Output()
}

// readMediaTags runs the `mediainfo` binary and parses its JSON output (implementation of
// `read_media_tags`), falling back to `ffprobe` when `mediainfo` is not available or incomplete.
//
// The read is header-only. The whole file is parsed again only when the header
// did not describe the audio tracks at all (a container that keeps them at the
// end): naming would otherwise lose the codec, the channels and the languages.
func readMediaTags(path string) mediaTags {
	tags, audioTracks, parsed := readMediaTagsAtSpeed(path, mediainfoHeaderOnly)
	if parsed && audioTracks > 0 && tags.AudioCodec == nil && tags.Channels == nil && tags.Languages == nil {
		if full, _, ok := readMediaTagsAtSpeed(path, ""); ok {
			tags = full
		}
	}
	// Fallback/enrichment using ffprobe via Probe (mediainfo.go)
	if tags.Resolution == nil || tags.VideoCodec == nil || tags.AudioCodec == nil || tags.HDR == nil {
		if probe := Probe(path); probe != nil {
			tags = enrichTagsWithProbe(tags, probe)
		}
	}
	return tags
}

// readMediaTagsAtSpeed runs mediainfo at the given --ParseSpeed (empty for the
// default, whole-file read) and returns the tags, how many audio tracks the
// output listed and whether the output could be parsed at all.
func readMediaTagsAtSpeed(path, parseSpeed string) (mediaTags, int, bool) {
	// Bounded timeout so a hung probe or a stuck file cannot pin a worker
	// indefinitely (mirrors the ffprobe probe in mediainfo.go).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args := []string{"--Output=JSON"}
	if parseSpeed != "" {
		args = append(args, "--ParseSpeed="+parseSpeed)
	}
	args = append(args, path)
	output, err := mediainfoRead(ctx, args...)
	if err != nil {
		return mediaTags{}, 0, false
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return mediaTags{}, 0, false
	}
	object, ok := value.(map[string]any)
	if !ok {
		return mediaTags{}, 0, false
	}
	tags, audioTracks := parseMediaTags(object)
	return tags, audioTracks, true
}

// enrichTagsWithProbe merges ffprobe probe results into mediaTags when fields are missing.
func enrichTagsWithProbe(tags mediaTags, probe *MediaInfo) mediaTags {
	if tags.Resolution == nil {
		if res := probe.Resolution(); res != "" {
			tags.Resolution = &res
		}
	}
	if tags.VideoCodec == nil {
		if label, ok := CodecLabel(probe.VideoCodec); ok {
			tags.VideoCodec = &label
		}
	}
	if tags.AudioCodec == nil {
		if label, ok := AudioLabel(probe.AudioCodec); ok {
			tags.AudioCodec = &label
		}
	}
	if tags.Channels == nil && probe.AudioChannels > 0 {
		var ch string
		switch probe.AudioChannels {
		case 1:
			ch = "Mono"
		case 2:
			ch = "Stereo"
		case 6:
			ch = "5.1"
		case 8:
			ch = "7.1"
		default:
			ch = fmt.Sprintf("%dch", probe.AudioChannels)
		}
		tags.Channels = &ch
	}
	if tags.HDR == nil && probe.HDR != "" {
		hdr := probe.HDR
		tags.HDR = &hdr
	}
	if tags.Languages == nil && len(probe.AudioLanguages) > 0 {
		langs := make([]string, 0, len(probe.AudioLanguages))
		for _, l := range probe.AudioLanguages {
			if mapped := mediaLanguage(l); mapped != nil && !containsString(langs, *mapped) {
				langs = append(langs, *mapped)
			}
		}
		if len(langs) > 0 {
			joined := strings.Join(langs, "+")
			tags.Languages = &joined
		}
	}
	return tags
}

// mediaText returns the first non-empty string stored under keys in track.
func mediaText(track map[string]any, keys ...string) (string, bool) {
	if track == nil {
		return "", false
	}
	for _, key := range keys {
		if raw, ok := track[key]; ok {
			if text, ok := raw.(string); ok {
				text = strings.TrimSpace(text)
				if text != "" {
					return text, true
				}
			}
		}
	}
	return "", false
}

// trackType returns the `@type` of a MediaInfo track.
func trackType(track map[string]any) string {
	if value, ok := track["@type"].(string); ok {
		return value
	}
	return ""
}

// mediaResolution implements legacy `_resolution_tag`.
func mediaResolution(video map[string]any) *string {
	parse := func(keys ...string) *int64 {
		text, ok := mediaText(video, keys...)
		if !ok {
			return nil
		}
		fields := strings.Fields(text)
		if len(fields) == 0 {
			return nil
		}
		value, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return nil
		}
		return &value
	}
	height := parse("Height")
	width := parse("Width")
	if height == nil && width == nil {
		return nil
	}
	heightValue := int64(0)
	if height != nil {
		heightValue = *height
	}
	widthValue := int64(0)
	if width != nil {
		widthValue = *width
	}
	suffix := "p"
	if scan, ok := mediaText(video, "Scan_type"); ok && strings.EqualFold(scan, "interlaced") {
		suffix = "i"
	}
	var base string
	switch {
	case widthValue >= 3800 || heightValue >= 2000:
		base = "2160"
	case widthValue >= 1900 || heightValue >= 1000:
		base = "1080"
	case widthValue >= 1200 || heightValue >= 700:
		base = "720"
	case heightValue >= 540:
		base = "576"
	default:
		base = "480"
	}
	result := base + suffix
	return &result
}

// mediaHDR implements legacy `_hdr_tag`.
func mediaHDR(video map[string]any) *string {
	format, _ := mediaText(video, "HDR_Format")
	formatString, _ := mediaText(video, "HDR_Format_String")
	compatibility, _ := mediaText(video, "HDR_Format_Compatibility")
	transfer, _ := mediaText(video, "Transfer_characteristics")
	all := strings.TrimSpace(format + " " + formatString + " " + compatibility)
	if all == "" && transfer == "" {
		return nil
	}
	dv := strings.Contains(all, "Dolby Vision")
	hdr10Plus := strings.Contains(all, "HDR10+") || strings.Contains(all, "HDR10 Plus")
	hdr10 := strings.Contains(all, "HDR10")
	hlg := strings.Contains(transfer, "HLG") || strings.Contains(all, "HLG")
	pq := strings.Contains(transfer, "PQ")
	var result string
	switch {
	case dv && hdr10:
		result = "DV HDR10"
	case dv:
		result = "DV"
	case hdr10Plus:
		result = "HDR10Plus"
	case hdr10:
		result = "HDR10"
	case hlg:
		result = "HLG"
	case pq:
		result = "HDR"
	default:
		return nil
	}
	return &result
}

// mediaVideoCodec implements legacy `_video_codec_tag`.
func mediaVideoCodec(video map[string]any) *string {
	format, _ := mediaText(video, "Format")
	format = strings.ToLower(format)
	codec, _ := mediaText(video, "CodecID")
	codec = strings.ToLower(codec)
	var result string
	switch {
	case format == "hevc" || strings.Contains(codec, "hevc"):
		result = "h265"
	case format == "avc" || strings.Contains(codec, "avc"):
		result = "h264"
	case format == "av1" || strings.Contains(codec, "av01"):
		result = "AV1"
	case strings.Contains(format, "xvid") || strings.Contains(codec, "xvid"):
		result = "XviD"
	case strings.Contains(format, "divx"):
		result = "DivX"
	case strings.Contains(format, "vc-1") || strings.Contains(format, "vc1"):
		result = "VC-1"
	case format != "":
		result = strings.ToUpper(format)
	default:
		return nil
	}
	return &result
}

// mediaAudioCodec implements legacy `_audio_codec_tag`.
func mediaAudioCodec(audio map[string]any) *string {
	format, _ := mediaText(audio, "Format")
	format = strings.ToLower(format)
	commercial, _ := mediaText(audio, "Commercial_Name")
	commercial = strings.ToLower(commercial)
	profile, _ := mediaText(audio, "Format_Profile")
	profile = strings.ToLower(profile)
	codec, _ := mediaText(audio, "CodecID")
	codec = strings.ToLower(codec)
	atmos := strings.Contains(profile, "atmos") ||
		strings.Contains(commercial, "atmos") ||
		strings.Contains(format, "joc")
	var result string
	switch {
	case strings.Contains(commercial, "truehd") || strings.Contains(format, "truehd"):
		if atmos {
			result = "TrueHD Atmos"
		} else {
			result = "TrueHD"
		}
	case strings.Contains(format, "e-ac-3") ||
		strings.Contains(format, "eac-3") ||
		strings.Contains(codec, "eac3") ||
		strings.Contains(commercial, "dolby digital plus"):
		if atmos {
			result = "EAC3 Atmos"
		} else {
			result = "EAC3"
		}
	case strings.Contains(format, "ac-3") ||
		strings.Contains(codec, "ac3") ||
		(strings.Contains(commercial, "dolby digital") && !strings.Contains(commercial, "plus")):
		result = "AC3"
	case strings.Contains(format, "dts") || strings.Contains(codec, "dts"):
		switch {
		case strings.Contains(profile, "ma") || strings.Contains(profile, "master"):
			result = "DTS-MA"
		case strings.Contains(profile, "x") && !strings.Contains(profile, "x:"):
			result = "DTS-X"
		default:
			result = "DTS"
		}
	case strings.Contains(format, "aac") || strings.Contains(codec, "aac"):
		result = "AAC"
	case strings.Contains(format, "flac"):
		result = "FLAC"
	case strings.Contains(format, "opus"):
		result = "Opus"
	case strings.Contains(format, "mp3") || strings.Contains(format, "mpeg"):
		result = "MP3"
	case strings.Contains(format, "pcm"):
		result = "PCM"
	case format != "":
		upper := strings.ToUpper(format)
		return &upper
	default:
		return nil
	}
	return &result
}

// mediaChannels implements legacy `_channels_tag`.
func mediaChannels(audio map[string]any) *string {
	// MediaInfo 21 and older wrote "Channel_s"; later releases write
	// "Channels". Without the second the channels were lost on every file
	// MediaInfo read in full, since ffprobe only fills the gaps.
	text, ok := mediaText(audio, "Channels", "Channel_s")
	if !ok {
		return nil
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}
	channels, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return nil
	}
	var result string
	switch channels {
	case 1:
		result = "Mono"
	case 2:
		result = "Stereo"
	case 6:
		result = "5.1"
	case 8:
		result = "7.1"
	default:
		result = fmt.Sprintf("%dch", channels)
	}
	return &result
}

// mediaLanguage implements legacy `_LANG_MAP` (primary subtag only). A track
// tagged as undetermined or "none" names no language: it returns nil so the
// caller falls back to the language declared by the release name instead of
// writing [UND] into the library file name.
func mediaLanguage(language string) *string {
	primary := strings.ToLower(language)
	if index := strings.IndexAny(primary, "-_"); index >= 0 {
		primary = primary[:index]
	}
	primary = strings.TrimSpace(primary)
	if audioLanguageUntagged(primary) {
		return nil
	}
	var mapped string
	switch primary {
	case "italian", "italiano", "it", "ita":
		mapped = "IT"
	case "english", "inglese", "en", "eng":
		mapped = "EN"
	case "french", "francese", "fr", "fra":
		mapped = "FR"
	case "spanish", "spagnolo", "es", "spa":
		mapped = "ES"
	case "german", "tedesco", "de", "deu":
		mapped = "DE"
	case "portuguese", "pt", "por":
		mapped = "PT"
	case "russian", "ru", "rus":
		mapped = "RU"
	case "japanese", "ja", "jpn":
		mapped = "JA"
	case "chinese", "zh", "zho":
		mapped = "ZH"
	case "arabic", "ar", "ara":
		mapped = "AR"
	default:
		if primary == "" {
			return nil
		}
		upper := strings.ToUpper(primary)
		return &upper
	}
	return &mapped
}

// sourceLabel implements legacy `_SOURCE_LABEL`.
func sourceLabel(source string) string {
	switch strings.ToLower(source) {
	case "bluray":
		return "BluRay"
	case "webdl":
		return "WEB-DL"
	case "webrip":
		return "WEBRip"
	case "hdtv":
		return "HDTV"
	case "dvdrip":
		return "DVDRip"
	case "remux":
		return "REMUX"
	default:
		return strings.ToLower(source)
	}
}

// sanitizeInvalid removes path-invalid characters without replacing them (port
// of legacy `_sanitize`).
func sanitizeInvalid(name string) string {
	var builder strings.Builder
	for _, character := range name {
		switch character {
		case '\\', '/', ':', '*', '?', '"', '<', '>', '|':
			continue
		default:
			builder.WriteRune(character)
		}
	}
	return strings.TrimSpace(builder.String())
}

// cleanupFilename implements the legacy post-template cleanup: drop empty
// brackets, collapse whitespace and trim trailing separators.
func cleanupFilename(stem string) string {
	emptyBrackets, err := utils.CachedRegex(`\[\s*\]|\(\s*\)`)
	withoutEmpty := stem
	if err == nil {
		withoutEmpty = emptyBrackets.ReplaceAllString(stem, "")
	}
	whitespace, err := utils.CachedRegex(`\s+`)
	collapsed := withoutEmpty
	if err == nil {
		collapsed = strings.TrimSpace(whitespace.ReplaceAllString(withoutEmpty, " "))
	}
	trailing, err := utils.CachedRegex(`[\s\-_]+$`)
	if err != nil {
		return collapsed
	}
	return trailing.ReplaceAllString(collapsed, "")
}

// parseMediaTags implements `parse_media_tags`.
func parseMediaTags(value map[string]any) (mediaTags, int) {
	tracks := []map[string]any{}
	if media, ok := value["media"].(map[string]any); ok {
		if rawTracks, ok := media["track"].([]any); ok {
			for _, item := range rawTracks {
				if track, ok := item.(map[string]any); ok {
					tracks = append(tracks, track)
				}
			}
		}
	}
	var video map[string]any
	audioTracks := []map[string]any{}
	for _, track := range tracks {
		switch trackType(track) {
		case "Video":
			if video == nil {
				video = track
			}
		case "Audio":
			audioTracks = append(audioTracks, track)
		}
	}
	// legacy prefers the audio track flagged Default=Yes.
	var audio map[string]any
	for _, track := range audioTracks {
		if text, ok := mediaText(track, "Default"); ok {
			switch strings.ToLower(text) {
			case "yes", "true", "1":
				audio = track
			}
		}
		if audio != nil {
			break
		}
	}
	if audio == nil && len(audioTracks) > 0 {
		audio = audioTracks[0]
	}
	languages := []string{}
	for _, track := range audioTracks {
		if language, ok := mediaText(track, "Language", "Language_String"); ok {
			if normalized := mediaLanguage(language); normalized != nil {
				if !containsString(languages, *normalized) {
					languages = append(languages, *normalized)
				}
			}
		}
	}
	var languagesPtr *string
	if len(languages) > 0 {
		joined := strings.Join(languages, "+")
		languagesPtr = &joined
	}
	return mediaTags{
		Resolution: mediaResolution(video),
		VideoCodec: mediaVideoCodec(video),
		AudioCodec: mediaAudioCodec(audio),
		Channels:   mediaChannels(audio),
		HDR:        mediaHDR(video),
		Languages:  languagesPtr,
	}, len(audioTracks)
}

// FindEpisodeFile returns the single video file for a season/episode inside a
// directory, if exactly one matches (implementation of `find_episode_file`).
func FindEpisodeFile(dir string, season, episode int64) (string, bool) {
	files, err := VideoFiles(dir)
	if err != nil {
		return "", false
	}
	matches := []string{}
	for _, file := range files {
		if isSampleVideo(file) {
			continue
		}
		if filenameMatchesEpisode(filepath.Base(file), season, episode) {
			matches = append(matches, file)
		}
	}
	if len(matches) != 1 {
		return "", false
	}
	return matches[0], true
}

// isSampleVideo reports whether path is an auxiliary sample clip bundled with
// a release (a name containing "sample", or a file inside a Sample folder)
// rather than the episode or the film to archive.
func isSampleVideo(path string) bool {
	if strings.Contains(strings.ToLower(filepath.Base(path)), "sample") {
		return true
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Dir(path)), "/") {
		if strings.EqualFold(part, "sample") {
			return true
		}
	}
	return false
}

// VideoFiles returns every video file under path without following symlinks
// (implementation of `video_files`).
func VideoFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err == nil && info.Mode().IsRegular() {
		if !isVideoExtension(path) {
			return []string{}, nil
		}
		return []string{path}, nil
	}
	if err != nil || !info.IsDir() {
		return []string{}, nil
	}
	files := []string{}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		child := filepath.Join(path, entry.Name())
		if entry.IsDir() {
			children, err := VideoFiles(child)
			if err != nil {
				return nil, err
			}
			files = append(files, children...)
			continue
		}
		if isVideoExtension(entry.Name()) {
			files = append(files, child)
		}
	}
	return files, nil
}
