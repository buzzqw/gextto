package main

// payload.go describes what of a save path belongs to a torrent. Normally that
// is one entry, the content root (a file, or the folder holding every file),
// handled as a whole (storage.go). With the NoSubfolder content layout a
// multi-file torrent has no folder of its own: its files sit directly in the
// save path, next to anything else there, so they are deleted and moved one by
// one and only the folders they leave empty are removed.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// payload is a torrent's data under its save path: root, or files when the
// torrent has no folder of its own. allFiles lists every torrent-relative
// file known from the metadata, also for a root payload: completeness checks
// use it, so a folder that merely exists (an empty folder somebody else made)
// is not mistaken for the moved data.
type payload struct {
	root     string
	files    []string
	allFiles []string
}

// payloadOf returns the torrent's payload. name is the fallback root while the
// metadata is unknown.
func payloadOf(t *torrent.Torrent, meta *torrentMeta, name string) payload {
	var paths []string
	if t != nil {
		if files, err := t.Files(); err == nil {
			paths = make([]string, 0, len(files))
			for _, f := range files {
				paths = append(paths, f.Path())
			}
		}
	}
	if meta != nil && meta.ContentLayout == torrent.ContentLayoutNoSubfolder && len(paths) > 1 {
		return payload{files: paths, allFiles: paths}
	}
	if t != nil {
		if root := t.ContentRoot(); root != "" {
			return payload{root: root, allFiles: paths}
		}
	}
	return payload{root: name, allFiles: paths}
}

// knownFiles is every torrent-relative file the payload knows about: the
// loose files themselves, or every file known from the metadata.
func (p payload) knownFiles() []string {
	if p.files != nil {
		return p.files
	}
	return p.allFiles
}

// contentPath is where the torrent's content is: the root under the save path,
// or the save path itself for loose files (qBittorrent's content_path).
func (p payload) contentPath(savePath string) string {
	if p.files != nil || p.root == "" {
		return savePath
	}
	return filepath.Join(savePath, p.root)
}

// filePath resolves one torrent-relative file under base, refusing a path that
// would leave it.
func payloadFilePath(base, rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe torrent file path %q", rel)
	}
	return filepath.Join(base, cleaned), nil
}

// delete removes the torrent's own data, never the save path itself. guard is
// the daemon's check against its own state files; nil skips it (tests and
// callers without an owner).
func (p payload) delete(savePath string, guard func(string) error) error {
	if p.files == nil {
		return deletePayload(savePath, p.root, guard)
	}
	for _, rel := range p.files {
		target, err := payloadFilePath(savePath, rel)
		if err != nil {
			return err
		}
		if guard != nil {
			if err := guard(target); err != nil {
				return err
			}
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	pruneEmptyDirs(savePath, p.files)
	return nil
}

// completeAt reports that the whole payload is present under base. When the
// torrent's files are known, every one of them must be there: the mere
// existence of the root (a folder somebody else made, empty) is not the moved
// data. Only while the metadata is unknown does the root's existence stand in.
func (p payload) completeAt(base string) bool {
	if rels := p.knownFiles(); len(rels) > 0 {
		for _, rel := range rels {
			target, err := payloadFilePath(base, rel)
			if err != nil {
				return false
			}
			if _, err := os.Lstat(target); err != nil {
				return false
			}
		}
		return true
	}
	if p.files != nil {
		return false
	}
	if p.root == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(base, p.root))
	return err == nil
}

// destinationConflict refuses a move (before anything is stopped, persisted
// or moved) when the destination already holds some of the payload this move
// would put there. It is the existence test payload.move applies file by
// file, run up front: a destination that already contains the data must never
// be recorded as the intent of a move, or a crash in that window would adopt
// whatever was already there as the moved payload.
func (p payload) destinationConflict(savePath, dest string) error {
	if p.files == nil {
		source, err := payloadPath(savePath, p.root)
		if err != nil {
			return err
		}
		target, err := payloadPath(dest, p.root)
		if err != nil {
			return err
		}
		if filepath.Clean(source) == filepath.Clean(target) {
			return nil
		}
		if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
			return nil // nothing downloaded yet: only the destination folder is prepared
		}
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("destination already contains %q", p.root)
		}
		return nil
	}
	for _, rel := range p.files {
		from, err := payloadFilePath(savePath, rel)
		if err != nil {
			return err
		}
		to, err := payloadFilePath(dest, rel)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(from); errors.Is(err, os.ErrNotExist) {
			continue // not downloaded yet
		}
		if _, err := os.Lstat(to); err == nil {
			return fmt.Errorf("destination already contains %q", rel)
		}
	}
	return nil
}

// rollbackPartial puts back, from dest to savePath, exactly the payload files
// that are present at dest and absent at the source: the ones a crashed move
// had already renamed (or copied) when it was interrupted. Files present in
// both places are left alone (the source copy is the one the state points
// at), and files that never reached dest stay where they are. It returns the
// files put back and the ones that could not be put back.
func (p payload) rollbackPartial(dest, savePath string) (moved, stuck []string) {
	rels := p.knownFiles()
	if len(rels) == 0 && p.files == nil && p.root != "" {
		rels = []string{p.root}
	}
	for _, rel := range rels {
		atDest, err := payloadFilePath(dest, rel)
		if err != nil {
			stuck = append(stuck, rel)
			continue
		}
		atSource, err := payloadFilePath(savePath, rel)
		if err != nil {
			stuck = append(stuck, rel)
			continue
		}
		if _, err := os.Lstat(atDest); err != nil {
			continue // never reached the destination (or unreadable there)
		}
		if _, err := os.Lstat(atSource); err == nil {
			continue // still at the source too: nothing to put back
		}
		if err := moveBackOne(atDest, atSource); err != nil {
			stuck = append(stuck, rel)
			continue
		}
		moved = append(moved, rel)
	}
	if len(rels) > 0 {
		pruneEmptyDirs(dest, rels)
	}
	if p.files == nil && p.root != "" {
		// A root folder left empty by the rollback is not the payload.
		if target, err := payloadFilePath(dest, p.root); err == nil {
			_ = os.Remove(target)
		}
	}
	return moved, stuck
}

// moveBackOne moves one file (or folder) back: a rename on the same
// filesystem, a copy through a temporary name across filesystems.
func moveBackOne(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	err := renamePayloadFile(from, to)
	if err == nil {
		return nil
	}
	if !isCrossDevice(err) {
		return err
	}
	if err := copyInto(from, to); err != nil {
		return err
	}
	removeMovedSource(from)
	return nil
}

// trashDirs are the folders holding this payload's trash names: the save
// path for a root payload, each loose file's own folder otherwise. The
// startup sweep uses them so it only ever looks where a deletion could have
// left a trash name behind.
func (p payload) trashDirs(savePath string) []string {
	rels := p.knownFiles()
	if len(rels) == 0 {
		return []string{savePath}
	}
	seen := map[string]bool{}
	var dirs []string
	for _, rel := range rels {
		target, err := payloadFilePath(savePath, rel)
		if err != nil {
			continue
		}
		if dir := filepath.Dir(target); !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return []string{savePath}
	}
	return dirs
}

// sweepTrashDirs removes the ".gx-trash-" entries left behind in dirs (one
// level: the entries themselves, never a descent into subfolders). A guard
// may refuse a target; refused or unremovable entries are reported in the
// log and left alone. It returns the entries that were removed.
func sweepTrashDirs(dirs []string, guard func(string) error) (removed []string) {
	seen := map[string]bool{}
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !strings.Contains(entry.Name(), ".gx-trash-") {
				continue
			}
			target := filepath.Join(dir, entry.Name())
			if guard != nil {
				if err := guard(target); err != nil {
					logfWarn("an orphaned file left behind by an interrupted deletion was kept in %s, because touching it was refused: %v", target, err)
					continue
				}
			}
			if err := os.RemoveAll(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				logfError("an orphaned file left behind by an interrupted deletion could not be removed from %s: %v", target, err)
				continue
			}
			removed = append(removed, target)
		}
	}
	return removed
}

// destOverlapsPayload reports whether the payload's new location under dest
// would overlap its current location: the new path inside the old one (or the
// old one inside the new) would make the data move into itself, and a copy
// across filesystems would chase its own output until the paths stop fitting.
// Only the payload's own paths count: a destination folder that merely holds
// the source (for instance a temp folder nested inside the final folder) is
// fine when dest/root lands next to the source payload.
func destOverlapsPayload(dest, savePath string, p payload) bool {
	if p.files == nil {
		if p.root == "" {
			return false
		}
		source, err := payloadPath(savePath, p.root)
		if err != nil {
			return true
		}
		target, err := payloadPath(dest, p.root)
		if err != nil {
			return true
		}
		canonSource, canonTarget := canonicalMust(source), canonicalMust(target)
		return pathWithin(canonTarget, canonSource) || pathWithin(canonSource, canonTarget)
	}
	sources := make([]string, 0, len(p.files))
	for _, rel := range p.files {
		source, err := payloadFilePath(savePath, rel)
		if err != nil {
			return true
		}
		sources = append(sources, canonicalMust(source))
	}
	sort.Strings(sources)
	for _, rel := range p.files {
		target, err := payloadFilePath(dest, rel)
		if err != nil {
			return true
		}
		canonTarget := canonicalMust(target)
		// A target inside a source, or a source inside a target:
		// pathWithin(inner, outer) is true when outer is an ancestor.
		if i := sort.SearchStrings(sources, canonTarget); i < len(sources) && sources[i] == canonTarget {
			return true
		}
		prefix := canonTarget + string(os.PathSeparator)
		if i := sort.SearchStrings(sources, prefix); i < len(sources) && strings.HasPrefix(sources[i], prefix) {
			return true
		}
		for dir := filepath.Dir(canonTarget); ; dir = filepath.Dir(dir) {
			if i := sort.SearchStrings(sources, dir); i < len(sources) && sources[i] == dir {
				return true
			}
			if parent := filepath.Dir(dir); parent == dir {
				break
			}
		}
	}
	return false
}

// guardTargets runs guard over every path delete would remove, so a removal
// can refuse a protected target before anything is taken out of the session.
func (p payload) guardTargets(savePath string, guard func(string) error) error {
	if guard == nil {
		return nil
	}
	if p.files == nil {
		target, err := payloadPath(savePath, p.root)
		if err != nil {
			return err
		}
		return guard(target)
	}
	for _, rel := range p.files {
		target, err := payloadFilePath(savePath, rel)
		if err != nil {
			return err
		}
		if err := guard(target); err != nil {
			return err
		}
	}
	return nil
}

// moveToTrash renames the payload to unique trash names next to where it
// lives and returns those names. Renaming under the daemon lock is what
// makes a deferred deletion safe: a torrent re-added for the same content
// recreates its files at the original paths, and deleting the trash names
// afterwards cannot touch the new torrent's data.
func (p payload) moveToTrash(savePath string, guard func(string) error) ([]string, error) {
	suffix, err := randomID()
	if err != nil {
		return nil, err
	}
	trashSuffix := ".gx-trash-" + suffix
	var targets []string
	if p.files == nil {
		if p.root == "" {
			return nil, nil
		}
		target, err := payloadPath(savePath, p.root)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	} else {
		for _, rel := range p.files {
			target, err := payloadFilePath(savePath, rel)
			if err != nil {
				return nil, err
			}
			targets = append(targets, target)
		}
	}
	var out []string
	for _, src := range targets {
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return out, err
		}
		if guard != nil {
			if err := guard(src); err != nil {
				return out, err
			}
		}
		dst := src + trashSuffix
		if err := os.Rename(src, dst); err != nil {
			return out, err
		}
		out = append(out, dst)
	}
	return out, nil
}

// gone reports that none of the torrent's data is left in the save path.
func (p payload) gone(savePath string) bool {
	if p.files == nil {
		if p.root == "" {
			return false
		}
		_, err := os.Lstat(filepath.Join(savePath, p.root))
		return errors.Is(err, os.ErrNotExist)
	}
	for _, rel := range p.files {
		if target, err := payloadFilePath(savePath, rel); err == nil {
			if _, err := os.Lstat(target); err == nil {
				return false
			}
		}
	}
	return true
}

// move moves the data from savePath to dest: a rename on the same filesystem,
// a copy followed by removal across filesystems. Loose files are moved one by
// one; an existing target is never overwritten and a failure puts back the
// files already moved.
func (p payload) move(savePath, dest string) error {
	if p.files == nil {
		return movePayload(savePath, dest, p.root)
	}
	if filepath.Clean(savePath) == filepath.Clean(dest) {
		return nil
	}
	type step struct{ from, to string }
	steps := make([]step, 0, len(p.files))
	for _, rel := range p.files {
		from, err := payloadFilePath(savePath, rel)
		if err != nil {
			return err
		}
		to, err := payloadFilePath(dest, rel)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(from); errors.Is(err, os.ErrNotExist) {
			continue // not downloaded yet
		}
		if _, err := os.Lstat(to); err == nil {
			return fmt.Errorf("destination already contains %q", rel)
		}
		steps = append(steps, step{from, to})
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	// Two phases, so a failure can always be undone. First every file reaches
	// the destination: a rename on the same filesystem, a copy (the source
	// stays) across filesystems. Only when all of them are there are the
	// copied sources removed. A failure half way renames back what was renamed
	// and deletes what was copied, leaving the payload whole at the source,
	// where the state still points.
	type done struct {
		step
		copied bool
	}
	completed := make([]done, 0, len(steps))
	undo := func() {
		for i := len(completed) - 1; i >= 0; i-- {
			c := completed[i]
			if c.copied {
				_ = os.Remove(c.to)
			} else {
				_ = os.Rename(c.to, c.from)
			}
		}
	}
	for _, s := range steps {
		if err := os.MkdirAll(filepath.Dir(s.to), 0o755); err != nil {
			undo()
			return err
		}
		err := renamePayloadFile(s.from, s.to)
		copied := false
		if err != nil && isCrossDevice(err) {
			err = copyInto(s.from, s.to)
			copied = err == nil
		}
		if err != nil {
			undo()
			return err
		}
		completed = append(completed, done{step: s, copied: copied})
	}
	for _, c := range completed {
		if c.copied {
			removeMovedSource(c.from)
		}
	}
	pruneEmptyDirs(savePath, p.files)
	return nil
}

// discard drops the files of a torrent with nothing downloaded instead of
// moving them, and prepares the destination.
func (p payload) discard(savePath, dest string, guard func(string) error) error {
	if p.files == nil {
		return discardEmptyPayload(savePath, dest, p.root, guard)
	}
	if filepath.Clean(savePath) != filepath.Clean(dest) {
		if err := p.delete(savePath, guard); err != nil {
			return err
		}
	}
	return os.MkdirAll(dest, 0o755)
}

// renamePayloadFile is os.Rename; a test swaps it to act out a move across
// filesystems on a single one.
var renamePayloadFile = os.Rename

// copyInto copies one file to to through a temporary name, so to only ever
// appears complete. The source is left in place.
func copyInto(from, to string) error {
	partial := to + ".gxpart"
	_ = os.Remove(partial)
	if err := copyTree(from, partial); err != nil {
		_ = os.Remove(partial)
		return err
	}
	if err := os.Rename(partial, to); err != nil {
		_ = os.Remove(partial)
		return err
	}
	return nil
}

// removeMovedSource drops a source whose copy is already complete at the
// destination. Failing to remove it does not fail the move: the data is whole
// where the torrent now points, and reporting an error here would leave the
// state on a source that is partly gone. The leftover only takes space.
func removeMovedSource(path string) {
	if err := os.RemoveAll(path); err != nil {
		logfWarn("the data was copied to its new place, but the old copy could not be removed: %s (%v)", path, err)
	}
}

// pruneEmptyDirs removes the folders under base that held the files and are now
// empty, deepest first. base itself is never removed, and a folder holding
// anything else stays.
func pruneEmptyDirs(base string, files []string) {
	dirs := map[string]struct{}{}
	for _, rel := range files {
		for dir := filepath.Dir(filepath.FromSlash(rel)); dir != "." && dir != string(os.PathSeparator); dir = filepath.Dir(dir) {
			dirs[dir] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(dirs))
	for dir := range dirs {
		ordered = append(ordered, dir)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return strings.Count(ordered[i], string(os.PathSeparator)) > strings.Count(ordered[j], string(os.PathSeparator))
	})
	for _, dir := range ordered {
		if target, err := payloadFilePath(base, filepath.ToSlash(dir)); err == nil {
			_ = os.Remove(target) // fails, harmlessly, on a folder that is not empty
		}
	}
}
