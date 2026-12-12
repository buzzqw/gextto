package gextto

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

func manualTorrentRemovalInfo(s *AppState, hash string) (name, state string, hasMetadata bool) {
	name = ""
	if s != nil && s.hasTorrentEngine() {
		for _, torrent := range s.activeEngine().List() {
			if !strings.EqualFold(torrent.Hash, hash) {
				continue
			}
			name = strings.TrimSpace(torrent.Name)
			state = torrent.State
			hasMetadata = torrent.HasMetadata
			break
		}
	}
	if name == "" && s != nil && s.db != nil {
		if metadata, err := s.db.TorrentMeta(hash); err == nil && metadata != nil {
			name = strings.TrimSpace(metadata.Release.Title)
		}
	}
	if name == "" {
		name = hash
	}
	return name, state, hasMetadata
}

// logManualTorrentRemoval records user removals even when the engine has not
// received torrent metadata yet, which is otherwise easy to miss in the log.
// trashTarget is the trash location the files were moved to, empty when they
// were kept or deleted outright.
func logManualTorrentRemoval(hash, files, name, state string, hasMetadata bool) {
	logging.Info(fmt.Sprintf("🗑️ You removed «%s» from the download list; %s", name, files))
	logging.Debug("torrent removed by user", "hash", hash, "state", state, "metadata_available", hasMetadata)
}

// moveRemovedToTrash moves the payload of a removed torrent into the trash,
// logging a failure.
func moveRemovedToTrash(hash, source, trash string) (string, error) {
	target, err := MoveToTrash(source, trash)
	if err != nil {
		logging.Error(fmt.Sprintf("❌ Could not move %s to the trash after removing its torrent", source), "hash", hash, "error", err)
		return "", err
	}
	logging.Debug("removed torrent source moved to trash", "hash", hash, "source", source, "trash", target)
	return target, nil
}

// torrentNothingDownloaded reports a torrent that has not received any data.
func torrentNothingDownloaded(view *models.TorrentView) bool {
	switch strings.ToLower(view.State) {
	case "seeding", "finished", "completed", "uploading", "stalledup", "pausedup", "queuedup":
		return false
	}
	return view.TotalDone <= 0 && view.Progress <= 0
}

// sameFilesystem reports whether a rename from source into dir stays on one
// filesystem (no copy). Unknown counts as different, the safe side.
func sameFilesystem(source, dir string) bool {
	var a, b syscall.Stat_t
	if syscall.Stat(source, &a) != nil {
		return false
	}
	if syscall.Stat(dir, &b) != nil {
		if syscall.Stat(filepath.Dir(filepath.Clean(dir)), &b) != nil {
			return false
		}
	}
	return a.Dev == b.Dev
}

// logAutomaticTorrentRemoval records a removal that gextto performed on its own
// as part of end-of-seed archiving or cleanup. It stays at DEBUG so the single
// friendly archive summary line remains the headline; the cleanup endpoint
// already reports its own removed/skipped totals at INFO.
func logAutomaticTorrentRemoval(hash, name, state string) {
	logging.Debug("completed download removed from the session", "hash", hash, "name", name, "state", state)
}

// SafeRemoveTorrent safely removes a torrent from the active engine.
// It ensures that:
//  1. Files in the permanent archive library (NAS) are NEVER deleted when the user
//     didn't explicitly request deletion, even if the torrent payload is marked disposable.
//  2. When file deletion is requested and trash is configured, files are moved
//     to the trash directory instead of being permanently unlinked.
//  3. Engine removal is properly recorded in the database.
func SafeRemoveTorrent(s *AppState, cfg *Config, hash string, requestedDeleteFiles bool) (bool, error) {
	return safeRemoveTorrent(s, cfg, hash, requestedDeleteFiles, true)
}

// safeRemoveTorrent is SafeRemoveTorrent; log says whether to write the
// per-torrent line, so a bulk removal can write one line for all of them.
func safeRemoveTorrent(s *AppState, cfg *Config, hash string, requestedDeleteFiles, log bool) (bool, error) {
	if s == nil || !s.hasTorrentEngine() {
		return false, fmt.Errorf("torrent engine not available")
	}
	hash = strings.ToLower(strings.TrimSpace(hash))
	var targetTorrent *models.TorrentView
	for _, t := range s.activeEngine().List() {
		if strings.EqualFold(t.Hash, hash) {
			tCopy := t
			targetTorrent = &tCopy
			break
		}
	}

	deleteFiles := requestedDeleteFiles
	engineDeleteFiles := deleteFiles
	trashSource, trashDir := "", ""
	if targetTorrent != nil && deleteFiles && cfg != nil && cfg.TrashPath != nil && strings.TrimSpace(*cfg.TrashPath) != "" && cfg.CleanupAction != "delete" {
		source := CompletionPath(&models.TorrentEvent{
			Kind:     "torrent_finished",
			Hash:     targetTorrent.Hash,
			Name:     targetTorrent.Name,
			SavePath: targetTorrent.SavePath,
		})
		// A download that never received a byte holds only placeholder
		// (preallocated) files: moving gigabytes of zeros into the trash is
		// pointless, the engine deletes them.
		if !torrentNothingDownloaded(targetTorrent) {
			if _, statErr := os.Stat(source); statErr == nil {
				trashSource, trashDir = source, *cfg.TrashPath
				engineDeleteFiles = false
			}
		}
	}

	removalName, removalState, removalHasMetadata := manualTorrentRemovalInfo(s, hash)
	// The torrent leaves the engine first: until then it keeps its files open
	// (and may still write them), and moving an open file off an NFS share
	// leaves a busy .nfsXXXX behind that makes the move fail.
	removed, err := s.activeEngine().Remove(hash, engineDeleteFiles)
	if err == nil && removed {
		files := "its files are kept"
		switch {
		case trashSource != "" && sameFilesystem(trashSource, trashDir):
			// A rename: instant, done before answering.
			if target, moveErr := moveRemovedToTrash(hash, trashSource, trashDir); moveErr == nil {
				files = "its files were moved to the trash: " + target
			} else {
				files = "moving its files to the trash failed, so they are kept: " + moveErr.Error()
			}
		case trashSource != "":
			// Another filesystem means a full copy, which can take minutes
			// on a NAS: it runs in the background so the page answers now.
			files = "its files are being moved to the trash: " + trashDir
			go func(source, dir string) {
				if target, moveErr := moveRemovedToTrash(hash, source, dir); moveErr == nil {
					logging.Info(fmt.Sprintf("🗑️ Files of «%s» moved to the trash: %s", removalName, target))
				}
			}(trashSource, trashDir)
		case deleteFiles:
			files = "its files were deleted"
		}
		if log {
			logManualTorrentRemoval(hash, files, removalName, removalState, removalHasMetadata)
		}
		if s.db != nil {
			captureTorrentTransferFinal(cfg, s.db, targetTorrent, "removed by the operator", "operator")
			_ = s.db.MarkTorrentRemoved(hash)
			_ = s.db.ForgetRemovedTorrent(hash)
		}
	} else {
		// A removal the user asked for that did not go through is worth a
		// line, whatever the caller does with the answer.
		reason := "the torrent engine refused"
		if err != nil {
			reason = err.Error()
		}
		logging.Warn(fmt.Sprintf("❌ Could not remove «%s» from the download list: %s", removalName, reason), "hash", hash)
	}
	return removed, err
}

// RemoveTorrentToDownload moves a torrent's payload into the default download
// folder and then removes the torrent from the session. It is the explicit
// "keep the files, but not in the temporary folder" choice in the removal
// dialog: unlike a plain session removal it never leaves the payload behind in
// transmission-temp or on the RAM disk.
func RemoveTorrentToDownload(s *AppState, cfg *Config, hash string) (bool, error) {
	if s == nil || !s.hasTorrentEngine() {
		return false, fmt.Errorf("torrent engine not available")
	}
	if cfg == nil {
		return false, fmt.Errorf("configuration not available")
	}
	hash = strings.ToLower(strings.TrimSpace(hash))
	var targetTorrent *models.TorrentView
	for _, torrent := range s.activeEngine().List() {
		if strings.EqualFold(torrent.Hash, hash) {
			copy := torrent
			targetTorrent = &copy
			break
		}
	}
	if targetTorrent == nil {
		return false, fmt.Errorf("torrent %s not found in the active session", hash)
	}

	destination := strings.TrimSpace(cfg.DownloadDir)
	if destination == "" {
		return false, fmt.Errorf("download folder is not configured")
	}
	source := CompletionPath(&models.TorrentEvent{
		Kind:        "torrent_finished",
		Hash:        targetTorrent.Hash,
		Name:        targetTorrent.Name,
		SavePath:    targetTorrent.SavePath,
		ContentPath: targetTorrent.ContentPath,
	})
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return false, fmt.Errorf("source file not found: %s: %w", source, err)
	}
	target := filepath.Join(destination, filepath.Base(filepath.Clean(source)))
	moved := false
	paused := false
	if !SamePath(source, target) {
		if _, err := os.Stat(target); err == nil {
			return false, fmt.Errorf("destination already exists: %s", target)
		}
		if err := os.MkdirAll(destination, 0o755); err != nil {
			return false, fmt.Errorf("cannot create the destination folder: %w", err)
		}
		if err := ValidateDestinationFrom(source, destination); err != nil {
			return false, err
		}
		// Pause before touching the payload: the engine may still hold the file
		// open, and moving an open file on a network share can leave it behind.
		if ok, pauseErr := s.activeEngine().Pause(hash); pauseErr == nil && ok {
			paused = true
		}
		if sourceInfo.IsDir() {
			err = moveDirAcrossDevices(source, target)
		} else {
			err = moveAcrossDevices(source, target)
		}
		if err != nil {
			if paused {
				_, _ = s.activeEngine().Resume(hash)
			}
			return false, fmt.Errorf("moving the files to the download folder failed: %w", err)
		}
		moved = true
	}

	removalName, removalState, removalHasMetadata := manualTorrentRemovalInfo(s, hash)
	removed, err := s.activeEngine().Remove(hash, false)
	if err != nil || !removed {
		// Put the payload back before returning: leaving it in the download
		// folder while the torrent still points at the old save path would leave
		// the session and the files out of step.
		if moved {
			if sourceInfo.IsDir() {
				if rollbackErr := moveDirAcrossDevices(target, source); rollbackErr != nil {
					logging.Warn(fmt.Sprintf("❌ Could not put «%s» back in the temporary folder after a failed removal", removalName), "hash", hash, "error", rollbackErr)
				}
			} else if rollbackErr := moveAcrossDevices(target, source); rollbackErr != nil {
				logging.Warn(fmt.Sprintf("❌ Could not put «%s» back in the temporary folder after a failed removal", removalName), "hash", hash, "error", rollbackErr)
			}
		}
		if paused {
			_, _ = s.activeEngine().Resume(hash)
		}
		reason := "the torrent engine refused"
		if err != nil {
			reason = err.Error()
		}
		logging.Warn(fmt.Sprintf("❌ Could not remove «%s» from the download list: %s", removalName, reason), "hash", hash)
		return false, errors.New(reason)
	}

	files := "its files are in " + destination
	if moved {
		files = "its files were moved to " + destination
	}
	logManualTorrentRemoval(hash, files, removalName, removalState, removalHasMetadata)
	if s.db != nil {
		captureTorrentTransferFinal(cfg, s.db, targetTorrent, "moved to the download folder by the operator", "operator")
		_ = s.db.MarkTorrentRemoved(hash)
		_ = s.db.ForgetRemovedTorrent(hash)
	}
	return true, nil
}

func moveDirAcrossDevices(source, target string) error {
	err := os.Rename(source, target)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EXDEV) {
		defer beginFileOperation(source)()
		if err := copyTree(source, target); err != nil {
			return err
		}
		return os.RemoveAll(source)
	}
	return err
}

// foreignTorrentAlreadyAnnounced reports whether a torrent without release
// metadata had its completion announced already: a foreign torrent is announced
// ("added manually") when it finishes downloading, and a comics torrent by the
// comics module, so archiving it is not a new completion.
func foreignTorrentAlreadyAnnounced(s *AppState, hash string) bool {
	if s.db != nil {
		if status, err := s.db.TorrentStatus(hash); err == nil && status != nil && *status == "completed" {
			return true
		}
	}
	if s.comics != nil {
		if comic, err := s.comics.Torrent(hash); err == nil && comic != nil {
			return true
		}
	}
	return false
}

func notifyArchivedTorrent(s *AppState, hash string, release *models.Release, finalPath string, sizeBytes int64, torrentName string) {
	if s == nil || s.notifier == nil {
		return
	}
	var durationSeconds *int64
	var averageSpeedBps *int64
	if s.db != nil {
		if times, err := s.db.TorrentTimes(hash); err == nil && times != nil {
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
	}
	title := torrentName
	var kindValue, seriesValue, seasonValue, episodeValue any
	if release != nil {
		title = release.Title
		kindValue = release.Kind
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
	var replacedTitleValue any
	if s.db != nil {
		if replacedName, ok := s.db.UpgradeReplacedInfo(hash); ok {
			replacedTitleValue = replacedName
		}
	}
	if err := s.notifier.NotifyEvent("torrent_completed", map[string]any{
		"hash":              hash,
		"name":              torrentName,
		"title":             title,
		"kind":              kindValue,
		"series":            seriesValue,
		"season":            seasonValue,
		"episode":           episodeValue,
		"path":              finalPath,
		"size_bytes":        sizeBytes,
		"duration_seconds":  durationSeconds,
		"average_speed_bps": averageSpeedBps,
		"replaced_title":    replacedTitleValue,
		"manual":            release == nil,
	}); err != nil {
		logging.Warn("archive completion notification failed", "hash", hash, "title", title, "error", err)
	} else {
		logging.Debug("completion notification sent", "hash", hash, "title", title)
	}

	if release != nil && s.db != nil && finalPath != "" {
		if info, probeErr := ProbeResult(finalPath); probeErr != nil {
			logging.Warn("MediaInfo probe failed for archived file", "title", release.Title, "path", finalPath, "error", probeErr)
		} else if err := s.db.SetMediaInfo(release, &info); err != nil {
			logging.Warn("could not save MediaInfo for archived file", "title", release.Title, "path", finalPath, "error", err)
		} else {
			logging.Debug("saved media details for archived file",
				"title", release.Title, "path", finalPath, "resolution", info.Resolution(), "hdr", info.HDR, "bit_depth", info.BitDepth)
		}
	}
}

// restoreRejectedArchivedCandidate takes a candidate the completion gates
// discarded back out of the library destination it was moved into for a
// manual archive: back to where it came from when that is another folder, or
// away entirely when it already sat in the destination. A candidate that is
// already gone (the discard helper trashed it) is left alone.
func restoreRejectedArchivedCandidate(hash, video, target string) {
	if _, err := os.Stat(target); err != nil {
		return
	}
	if !SamePath(video, target) {
		if err := os.MkdirAll(filepath.Dir(video), 0o755); err == nil {
			if err := moveAcrossDevices(target, video); err == nil {
				logging.Debug(fmt.Sprintf("rejected file «%s» was moved back out of the library", filepath.Base(target)), "hash", hash)
				return
			}
		}
	}
	if err := os.Remove(target); err != nil {
		logging.Warn(fmt.Sprintf("❌ Could not take the rejected file «%s» out of the library", filepath.Base(target)), "hash", hash, "error", err)
	}
}

// ArchiveAndRemoveTorrent stops a completed torrent from seeding, moves its
// files to the configured NAS archive destination (or default download dir if
// none is configured), performs filename renaming and quality checks, updates
// database records, and unloads the torrent from the engine.
func ArchiveAndRemoveTorrent(s *AppState, cfg *Config, hash string) (bool, error) {
	if s == nil || !s.hasTorrentEngine() {
		return false, fmt.Errorf("torrent engine not available")
	}
	hash = strings.ToLower(strings.TrimSpace(hash))
	var targetTorrent *models.TorrentView
	for _, t := range s.activeEngine().List() {
		if strings.EqualFold(t.Hash, hash) {
			tCopy := t
			targetTorrent = &tCopy
			break
		}
	}
	if targetTorrent == nil {
		return false, fmt.Errorf("torrent %s not found in the active session", hash)
	}

	// Guard against archiving an incomplete download
	isCompletedDB := false
	if s.db != nil {
		if st, _ := s.db.TorrentStatus(hash); st != nil && *st == "completed" {
			isCompletedDB = true
		}
	}
	done := (targetTorrent.Progress >= 99.99 && targetTorrent.TotalSize > 0 && targetTorrent.TotalDone >= targetTorrent.TotalSize) || isCompletedDB
	if !done {
		return false, fmt.Errorf("cannot archive an incomplete download (progress: %.1f%%)", targetTorrent.Progress)
	}

	// Fetch release metadata from DB if present
	var release *models.Release
	if s.db != nil {
		if meta, err := s.db.TorrentMeta(hash); err == nil && meta != nil {
			relCopy := meta.Release
			release = &relCopy
			normalizeReleaseSeries(cfg, release)
		}
	}

	// Check if already completed and archived on disk. A post-seed relocation
	// can drop the completed file straight into the archive folder under its
	// original torrent name when the import step was interrupted (for example by
	// a restart). That copy was never renamed nor quality-checked, so it must not
	// take the "already archived" shortcut: fall through to the full
	// finalization, which renames it and runs the quality checks on the file
	// already in place.
	if s.db != nil {
		if processed, err := s.db.TorrentProcessed(hash); err == nil && processed != nil && strings.TrimSpace(*processed) != "" {
			if _, statErr := os.Stat(*processed); statErr == nil {
				finalized := true
				if release != nil && !release.IsPack && strings.EqualFold(filepath.Base(filepath.Clean(*processed)), filepath.Base(strings.TrimSpace(targetTorrent.Name))) {
					finalized = false
					logging.Debug("archived copy still has the download name; renaming and running quality checks",
						"hash", hash, "name", targetTorrent.Name, "path", *processed)
				}
				if finalized {
					source := CompletionPath(&models.TorrentEvent{
						Kind:     "torrent_finished",
						Hash:     targetTorrent.Hash,
						Name:     targetTorrent.Name,
						SavePath: targetTorrent.SavePath,
					})
					inRamdisk := false
					if ramdisk := cfg.RamdiskDir(); ramdisk != nil {
						inRamdisk = PathOnRamdisk(targetTorrent.SavePath, *ramdisk)
					}
					inTemp := cfg.DownloadTempDir != nil && SamePath(targetTorrent.SavePath, *cfg.DownloadTempDir)
					if (inRamdisk || inTemp) && !SamePath(source, *processed) {
						_ = os.RemoveAll(source)
					}
					// Already finalized on disk: its completion was announced when
					// the archive copy was made, so only the session entry goes.
					removalName, removalState, _ := manualTorrentRemovalInfo(s, hash)
					removed, err := s.activeEngine().Remove(hash, false)
					if err == nil && removed {
						logAutomaticTorrentRemoval(hash, removalName, removalState)
					}
					_ = s.db.MarkTorrentRemoved(hash)
					_ = s.db.ForgetRemovedTorrent(hash)
					return true, nil
				}
			}
		}
	}

	// Pause immediately to stop network activity/seeding
	_, _ = s.activeEngine().Pause(hash)

	source := CompletionPath(&models.TorrentEvent{
		Kind:     "torrent_finished",
		Hash:     targetTorrent.Hash,
		Name:     targetTorrent.Name,
		SavePath: targetTorrent.SavePath,
	})

	sourceInfo, err := os.Stat(source)
	if err != nil {
		return false, fmt.Errorf("source file not found: %s: %w", source, err)
	}

	// Resolve destination: configured archive destination (NAS) or DownloadDir fallback
	destination := cfg.DownloadDir
	if release != nil {
		if dest, ok := DestinationFor(release, cfg); ok && strings.TrimSpace(dest) != "" {
			destination = dest
		}
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return false, fmt.Errorf("cannot create the destination folder: %w", err)
	}

	removalName, removalState, _ := manualTorrentRemovalInfo(s, hash)

	// Case 1: Season pack
	if release != nil && release.IsPack {
		matching, err := MatchingPackFiles(source, release)
		if err != nil {
			return false, err
		}
		if len(matching) == 0 {
			return false, fmt.Errorf("no file matching the season found in the season pack: %s", source)
		}
		guard := AcquireArchiveImport(release.Series)
		defer guard.Release()

		destinationFiles := map[string][]string{}
		filesIn := func(dir string) []string {
			if files, ok := destinationFiles[dir]; ok {
				return files
			}
			files, _ := VideoFiles(dir)
			destinationFiles[dir] = files
			return files
		}
		processed := []PackFileResult{}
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
				return false, err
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
			partial, err := ProcessPackFiles(context.Background(), []PackInput{{Path: placed, Source: file}}, release, cfg, s.tmdb)
			if err != nil {
				return false, err
			}
			processed = append(processed, partial...)
		}
		allDiscarded := tevAllPackFilesDiscarded(processed)
		if allDiscarded {
			// Same rejection as the automatic completion path: restore the
			// upgrade this pack replaced (or roll the release back), mark
			// the error and discard the source. The outcome is reported to
			// the caller as the failure it is, not swallowed.
			if s.db != nil {
				if _, rejectErr := tevRejectInferiorPack(cfg, s.activeEngine(), s.db, &models.TorrentEvent{
					Hash:     hash,
					Name:     targetTorrent.Name,
					SavePath: targetTorrent.SavePath,
				}, release, processed); rejectErr != nil {
					return false, rejectErr
				}
			} else {
				tevDiscardCompletedSource(cfg, s.db, s.activeEngine(), &models.TorrentEvent{
					Hash:     hash,
					Name:     targetTorrent.Name,
					SavePath: targetTorrent.SavePath,
				}, "season pack inferior to existing files")
			}
			return false, fmt.Errorf("every episode in the season pack was inferior to the existing files")
		}
		entries := []PackEpisode{}
		// Newly added episodes and episodes that replaced an inferior copy are
		// reported separately: a pack that upgrades a single episode already in
		// the library is not the same as a pack that adds episodes.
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
		size, _ := SizeOfPath(destination)
		if release.MultiSeason() {
			size = 0
			for _, item := range entries {
				size += item.SizeBytes
			}
		}
		if s.db != nil {
			_ = s.db.MarkPackCompleted(release, entries, PackArchivePath(release, cfg, destination), size)
		}
		archivedBytes := int64(0)
		for _, item := range entries {
			archivedBytes += item.SizeBytes
		}
		if archivedBytes <= 0 {
			archivedBytes = size
		}
		logging.Info(fmt.Sprintf("📁 Archived — «%s» · %d episodes · %s · saved to %s",
			release.Title, len(entries), logging.HumanBytesI64(archivedBytes), destination))
		if s.notifier != nil {
			discardedList := []any{}
			for _, item := range processed {
				if item.Discarded {
					discardedList = append(discardedList, map[string]any{
						"episode": item.Episode,
						"path":    item.Path,
						"name":    filepath.Base(item.Path),
					})
				}
			}
			if nErr := s.notifier.NotifyEvent("season_pack_completed", map[string]any{
				"series":          release.Series,
				"season":          release.Season,
				"title":           release.Title,
				"path":            destination,
				"size_bytes":      size,
				"new_count":       len(newEpisodes),
				"upgraded_count":  len(upgradedList),
				"discarded_count": len(discardedList),
				"episodes":        newEpisodes,
				"upgraded":        upgradedList,
				"discarded":       discardedList,
			}); nErr != nil {
				logging.Warn("archive pack completion notification failed", "hash", hash, "name", targetTorrent.Name, "error", nErr)
			} else {
				logging.Debug("season pack completion notification sent", "hash", hash, "name", targetTorrent.Name)
			}
		}
		// Clean up source on ramdisk/temp if needed
		inRamdisk := false
		if ramdisk := cfg.RamdiskDir(); ramdisk != nil {
			inRamdisk = PathOnRamdisk(targetTorrent.SavePath, *ramdisk)
		}
		inTemp := cfg.DownloadTempDir != nil && SamePath(targetTorrent.SavePath, *cfg.DownloadTempDir)
		if inRamdisk || inTemp {
			_ = os.RemoveAll(source)
		}
		removed, rErr := s.activeEngine().Remove(hash, false)
		if rErr == nil && removed {
			logAutomaticTorrentRemoval(hash, removalName, removalState)
		}
		if s.db != nil {
			_ = s.db.MarkTorrentRemoved(hash)
			_ = s.db.ForgetRemovedTorrent(hash)
		}
		return true, nil
	}

	// Case 2: Single Episode or Movie
	if release != nil && (release.Kind == "series" || release.Kind == "movie") {
		var video string
		if release.Kind == "movie" {
			v, err := resolveMovieCompletedFile(source)
			if err != nil {
				return false, err
			}
			video = v
		} else {
			v, err := tevResolveEpisodeCompletedFile(source, release)
			if err != nil {
				return false, err
			}
			video = v
		}

		// Validate before the physical move: a broken file must never reach
		// the library, and a file whose validation fails there is already
		// outside the torrent's save path. This is the same beside-the-file
		// check the completion path runs.
		validVideo, validationErr := validCompletedVideoBeside(video)
		if validationErr != nil {
			return false, fmt.Errorf("integrity validation failed: %w", validationErr)
		}
		video = validVideo

		target := filepath.Join(destination, filepath.Base(video))
		if !SamePath(video, target) {
			// Never overwrite an existing destination file: it may be the
			// good library copy a manual archive click would otherwise
			// replace before the quality gates even run. (A file already
			// relocated into the archive is the SamePath case above.)
			if _, statErr := os.Stat(target); statErr == nil {
				return false, fmt.Errorf("destination already exists: %s", target)
			}
			if err := ValidateDestinationFrom(video, destination); err != nil {
				return false, err
			}
			if err := moveAcrossDevices(video, target); err != nil {
				return false, fmt.Errorf("moving the file to the destination failed: %w", err)
			}
			if sourceInfo.IsDir() {
				ApplySidecarsTo(video, target, cfg)
				inRamdisk := false
				if ramdisk := cfg.RamdiskDir(); ramdisk != nil {
					inRamdisk = PathOnRamdisk(targetTorrent.SavePath, *ramdisk)
				}
				inTemp := cfg.DownloadTempDir != nil && SamePath(targetTorrent.SavePath, *cfg.DownloadTempDir)
				if inRamdisk || inTemp {
					_ = os.RemoveAll(source)
				}
			}
		}

		processedEvent := models.TorrentEvent{
			Kind:     "torrent_finished",
			Hash:     hash,
			Name:     filepath.Base(target),
			SavePath: destination,
		}
		processed, procErr := tevCompleteTorrentOptions(cfg, s.db, s.activeEngine(), &processedEvent, release, s.tmdb, tevImportSource{})
		if procErr != nil {
			return false, fmt.Errorf("post-processing failed: %w", procErr)
		}
		if !processed {
			// The completion gates discarded this release (inferior, or a
			// rejected upgrade): its discard helper has already restored
			// the upgrade, taken the torrent out of the session and moved
			// the source away. Report that outcome instead of removing the
			// torrent again and claiming the archive succeeded.
			// The discard helper leaves the files alone when the engine
			// refuses the removal, and this manual path already moved the
			// candidate into the library: take it back out so a rejected
			// file never sits in the library whatever the engine said.
			restoreRejectedArchivedCandidate(hash, video, target)
			logging.Warn("archive postprocessing did not keep release (inferior or discarded)", "hash", hash)
			return false, fmt.Errorf("the file was discarded: it is not better than the copy already in the library")
		} else {
			finalPath := target
			if s.db != nil {
				if p, err := s.db.TorrentProcessed(hash); err == nil && p != nil && strings.TrimSpace(*p) != "" {
					finalPath = *p
				}
			}
			size, _ := SizeOfPath(finalPath)
			notifyArchivedTorrent(s, hash, release, finalPath, size, targetTorrent.Name)
		}

		removed, rErr := s.activeEngine().Remove(hash, false)
		if rErr == nil && removed {
			logAutomaticTorrentRemoval(hash, removalName, removalState)
		}
		if s.db != nil {
			_ = s.db.MarkTorrentRemoved(hash)
			_ = s.db.ForgetRemovedTorrent(hash)
		}
		return true, nil
	}

	// Case 3: Foreign / unmonitored torrent (no release metadata)
	target := filepath.Join(destination, filepath.Base(source))
	// The same beside-the-file integrity check as the single-episode path,
	// before anything moves: a broken video must never reach the library.
	// A payload with no recognisable video at all (comics, music) is not a
	// video download gone wrong and keeps the plain move below.
	if _, validationErr := validCompletedVideoBeside(source); validationErr != nil {
		refuse := hasVideoExtension(source)
		if sourceInfo.IsDir() {
			if videos, videoErr := VideoFiles(source); videoErr == nil && len(videos) > 0 {
				refuse = true
			}
		}
		if refuse {
			return false, fmt.Errorf("integrity validation failed: %w", validationErr)
		}
	}
	if !SamePath(source, target) {
		if _, statErr := os.Stat(target); statErr == nil {
			return false, fmt.Errorf("destination already exists: %s", target)
		}
		if sourceInfo.IsDir() {
			if err := moveDirAcrossDevices(source, target); err != nil {
				return false, fmt.Errorf("moving the folder failed: %w", err)
			}
		} else {
			if err := moveAcrossDevices(source, target); err != nil {
				return false, fmt.Errorf("moving the file failed: %w", err)
			}
		}
	}
	size, _ := SizeOfPath(target)
	alreadyAnnounced := foreignTorrentAlreadyAnnounced(s, hash)
	if s.db != nil {
		_ = s.db.MarkTorrentCompleted(hash, target, size)
	}
	if !alreadyAnnounced {
		notifyArchivedTorrent(s, hash, nil, target, size, targetTorrent.Name)
	}
	removed, rErr := s.activeEngine().Remove(hash, false)
	if rErr == nil && removed {
		logAutomaticTorrentRemoval(hash, removalName, removalState)
	}
	if s.db != nil {
		_ = s.db.MarkTorrentRemoved(hash)
		_ = s.db.ForgetRemovedTorrent(hash)
	}
	return true, nil
}
