package main

// Tests for the D-section findings (daemon crash/consistency fixes): move
// intent reconciliation, selection rollback, the rename queue, state backup,
// transient-error retry, trash-name removal, trusted-host redirects, the
// exposed-standalone warning, update durability, destination overlap and the
// duplicate-add link.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// D1: when repointing the link fails after the data moved, the data is put
// back at the source and the pending intent is cleared, instead of leaving
// the data at the destination with the state pointing at the source.
func TestFinishMoveRollsBackWhenLinkCannotBeRepointed(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 100_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "seeding", func() bool { return stateOf(d, hash) == "seeding" })

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	id := tor.ID()
	meta.UserPaused = true
	meta.PendingMoveDest = filepath.Join(t.TempDir(), "library")
	dst := meta.PendingMoveDest
	d.moving[id] = true
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	// A real directory where the link should be: pointLink refuses it.
	if err := os.Remove(d.linkPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d.linkPath(id), 0o755); err != nil {
		t.Fatal(err)
	}

	d.finishMove(id, tor, src, dst, "payload.bin", payloadOf(tor, meta, "payload.bin"), false, false, false)

	if _, err := os.Stat(filepath.Join(src, "payload.bin")); err != nil {
		t.Fatalf("the payload is not back at the source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "payload.bin")); err == nil {
		t.Fatal("the payload stayed at the destination after the rollback")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if meta.SavePath != src || meta.PendingMoveDest != "" || !strings.Contains(meta.Error, "move failed") {
		t.Fatalf("save path %q, pending %q, error %q: want the source, no pending intent and a move error", meta.SavePath, meta.PendingMoveDest, meta.Error)
	}
}

// D1: a crash between moving the data and repointing the link is settled at
// startup: the destination holds the complete payload, so the state adopts
// it and the link is repointed there.
func TestReconcilePendingMoveAdoptsDestination(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 100_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "seeding", func() bool { return stateOf(d, hash) == "seeding" })

	d.mu.Lock()
	tor, meta := d.findLocked(hash)
	meta.UserPaused = true
	d.mu.Unlock()
	if err := tor.Stop(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "payload.bin"), filepath.Join(dst, "payload.bin")); err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	meta.PendingMoveDest = dst
	d.reconcileLocked()
	if meta.SavePath != dst || meta.PendingMoveDest != "" {
		t.Fatalf("save path %q, pending %q: want the destination adopted and the intent cleared", meta.SavePath, meta.PendingMoveDest)
	}
	if link, ok := d.readLink(tor.ID()); !ok || filepath.Clean(link) != filepath.Clean(dst) {
		t.Fatalf("link = %q (%v), want %q", link, ok, dst)
	}
}

// D2: a file selection that fails part way puts the files already moved
// back and restores the previous priorities in the state and the engine.
func TestFinishSelectionRollsBackOnFirstFailure(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeMultiTorrent(t, src, "Season", []int{50_000, 70_000, 40_000})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	id := torrentID(d, hash)
	before, err := os.ReadFile(filepath.Join(src, "Season", "part1.bin"))
	if err != nil {
		t.Fatal(err)
	}
	// The second skipped file cannot move: its target already exists.
	blocker := filepath.Join(d.opts.PartsDir, id, "Season", "part2.bin")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not ours"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := d.setFilePriorities(hash, []int{4, 0, 0}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failed selection to be recorded", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		meta, ok := d.state.Torrents[id]
		return ok && strings.Contains(meta.Error, "file selection failed")
	})

	after, err := os.ReadFile(filepath.Join(src, "Season", "part1.bin"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the first moved file is not back at the source: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(d.opts.PartsDir, id, "Season", "part1.bin")); err == nil {
		t.Fatal("the first file stayed in the parts folder after the rollback")
	}
	if _, err := os.Lstat(filepath.Join(src, "Season", "part2.bin")); err != nil {
		t.Fatalf("the file that failed to move left the source: %v", err)
	}
	d.mu.Lock()
	meta := d.state.Torrents[id]
	d.mu.Unlock()
	if meta == nil || len(meta.FilePriorities) != 0 {
		t.Fatalf("meta.FilePriorities = %v, want the previous (empty) selection restored", meta.FilePriorities)
	}
	if got := d.prioritiesFor(id); got != nil {
		t.Fatalf("engine selection = %v, want the previous (none) restored", got)
	}
}

// D3: a second rename of the same torrent is refused explicitly while the
// first is queued; a rename of another torrent queues fine.
func TestQueueRenameRejectsSecondRenameOfSameTorrent(t *testing.T) {
	d := &Daemon{}
	d.opts.LinkDir = t.TempDir()
	plan := torrent.RenamePlan{Paths: []string{"new.bin"}}
	if err := d.queueRename("aaa", plan); err != nil {
		t.Fatalf("first rename: %v", err)
	}
	if err := d.queueRename("aaa", plan); err == nil || !strings.Contains(err.Error(), "already waiting") {
		t.Fatalf("second rename of the same torrent = %v, want an explicit refusal", err)
	}
	if err := d.queueRename("bbb", plan); err != nil {
		t.Fatalf("rename of another torrent: %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pendingRenames) != 2 {
		t.Fatalf("queued renames = %d, want 2", len(d.pendingRenames))
	}
}

// D3: a rename whose moves fail is recorded in the torrent's error, not
// only in the daemon log.
func TestApplyPendingRenameRecordsFailureInMetaError(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.bin")
	newPath := filepath.Join(dir, "taken.bin")
	if err := os.WriteFile(oldPath, []byte("ours"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("someone else's"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		state: persistedState{Torrents: map[string]*torrentMeta{
			"x": {ID: "x", Hash: "abc"},
		}},
		pendingRenames: []*pendingRename{{
			id:    "x",
			moves: []absRename{{old: oldPath, new: newPath}},
			paths: []string{"taken.bin"},
		}},
	}
	d.applyPendingRename()
	if got := d.state.Torrents["x"].Error; !strings.Contains(got, "rename failed") {
		t.Fatalf("meta.Error = %q, want the rename failure recorded", got)
	}
	if body, _ := os.ReadFile(newPath); string(body) != "someone else's" {
		t.Fatalf("the existing target was touched: %q", body)
	}
}

// D4: every successful state write rotates the previous state to .bak, and
// loadState falls back to it when the main file is damaged or missing.
func TestWriteStateKeepsBackupAndLoadsItWhenMainIsDamaged(t *testing.T) {
	d := benchState(t.TempDir(), 2, 0)
	setCategory := func(category string) {
		d.mu.Lock()
		for _, meta := range d.state.Torrents {
			meta.Category = category
		}
		d.saveLocked()
		d.mu.Unlock()
	}
	setCategory("first")
	setCategory("second")

	bak, err := os.ReadFile(d.opts.StatePath + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bak), `"first"`) || strings.Contains(string(bak), `"second"`) {
		t.Fatalf("the backup does not hold the previous state:\n%s", bak)
	}
	if _, err := os.Stat(d.opts.StatePath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("the temporary state file was left behind: %v", err)
	}

	if err := os.WriteFile(d.opts.StatePath, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.loadState(); err != nil {
		t.Fatalf("loadState with a damaged main file: %v", err)
	}
	for _, meta := range d.state.Torrents {
		if meta.Category != "first" {
			t.Fatalf("loaded category = %q, want the backup's state", meta.Category)
		}
	}

	if err := os.Remove(d.opts.StatePath); err != nil {
		t.Fatal(err)
	}
	if err := d.loadState(); err != nil {
		t.Fatalf("loadState with only the backup left: %v", err)
	}
	for _, meta := range d.state.Torrents {
		if meta.Category != "first" {
			t.Fatalf("loaded category = %q, want the backup's state", meta.Category)
		}
	}
}

// D5: the backoff grows and is capped, and only clearly fatal errors skip
// the retry.
func TestEngineErrorBackoffAndFatalClassification(t *testing.T) {
	prev := time.Duration(0)
	for attempt := 1; attempt <= engineErrorMaxAttempts; attempt++ {
		delay := engineErrorBackoff(attempt)
		if delay <= prev {
			t.Fatalf("backoff(%d) = %s, want more than the previous %s", attempt, delay, prev)
		}
		prev = delay
	}
	if got := engineErrorBackoff(99); got != prev {
		t.Fatalf("backoff past the cap = %s, want %s", got, prev)
	}
	if engineErrorBackoff(0) != engineErrorBackoff(1) {
		t.Fatal("backoff(0) must clamp to the first delay")
	}
	for _, tc := range []struct {
		err   string
		fatal bool
	}{
		{"invalid torrent file", true},
		{"corrupt torrent data", true},
		{"open /mnt/disk/file: no such device", false},
		{"connection reset by peer", false},
		{"i/o timeout", false},
	} {
		if got := isFatalEngineError(errors.New(tc.err)); got != tc.fatal {
			t.Errorf("isFatalEngineError(%q) = %v, want %v", tc.err, got, tc.fatal)
		}
	}
	if isFatalEngineError(nil) {
		t.Fatal("a nil error must not be fatal")
	}
}

// D6: the trash rename runs under the lock, so deleting the trash names
// afterwards cannot touch a payload re-created at the original paths.
func TestMoveToTrashLeavesRecreatedPayloadAlone(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "show", "movie.bin"), "old payload")
	p := payload{root: "show"}
	trash, err := p.moveToTrash(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(trash) != 1 {
		t.Fatalf("trash = %v, want one entry", trash)
	}
	if _, err := os.Lstat(filepath.Join(dir, "show")); err == nil {
		t.Fatal("the payload is still at its original path after the trash rename")
	}
	// A re-added torrent recreates its payload at the original path.
	writeTestFile(t, filepath.Join(dir, "show", "movie.bin"), "new payload")
	for _, path := range trash {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	if body, err := os.ReadFile(filepath.Join(dir, "show", "movie.bin")); err != nil || string(body) != "new payload" {
		t.Fatalf("the recreated payload = %q, %v: the deferred deletion touched it", body, err)
	}
}

func TestRemoveWithFilesDeletesPayload(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	data := makeTorrent(t, src, "movie.bin", 30_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	if err := d.remove(hash, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(src, "movie.bin")); err == nil {
		t.Fatal("the payload stayed behind after a remove with files")
	}
}

// D7: a redirect from the trusted host to another private host never
// reaches it, while a redirect within the trusted host still works.
func TestFeedTorrentRedirectsStayOnTheTrustedHost(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		_, _ = w.Write([]byte("d4:infod4:name1:xee"))
	}))
	defer other.Close()

	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, other.URL+"/x.torrent", http.StatusFound)
			return
		}
		if r.URL.Path == "/self" {
			http.Redirect(w, r, "/x.torrent", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("d4:infod4:name1:xee"))
	}))
	defer trusted.Close()

	d := feedDaemon(t, "")
	d.opts.Settings.Set(feedsSettingKey, `[{"name":"lan","url":"`+trusted.URL+`/rss"}]`)

	if _, _, err := d.fetchFeedTorrentSource(trusted.URL + "/redir"); err == nil {
		t.Fatal("a redirect from the trusted host to another private host was followed")
	}
	if otherHits.Load() != 0 {
		t.Fatalf("the other private host received %d requests", otherHits.Load())
	}

	data, _, err := d.fetchFeedTorrentSource(trusted.URL + "/self")
	if err != nil {
		t.Fatalf("a redirect within the trusted host was refused: %v", err)
	}
	if len(data) == 0 || data[0] != 'd' {
		t.Fatalf("data = %q, want the torrent bytes", data)
	}
}

// D8: the exposed-standalone warning fires only for a non-loopback
// standalone listen with neither a token nor a password.
func TestExposedStandaloneWarning(t *testing.T) {
	cases := []struct {
		name                string
		mode                Mode
		listen, token, pass string
		wantWarning         bool
	}{
		{"standalone exposed", ModeStandalone, "0.0.0.0:8890", "", "", true},
		{"standalone loopback", ModeStandalone, "127.0.0.1:8890", "", "", false},
		{"standalone with token", ModeStandalone, "0.0.0.0:8890", "secret", "", false},
		{"standalone with password", ModeStandalone, "0.0.0.0:8890", "", "secret", false},
		{"managed exposed", ModeManaged, "0.0.0.0:8890", "", "", false},
	}
	for _, tc := range cases {
		msg := exposedStandaloneWarning(tc.mode, tc.listen, tc.token, tc.pass)
		if tc.wantWarning && (msg == "" || !strings.Contains(msg, "full control")) {
			t.Errorf("%s: warning = %q, want the full-control warning", tc.name, msg)
		}
		if !tc.wantWarning && msg != "" {
			t.Errorf("%s: warning = %q, want none", tc.name, msg)
		}
	}
}

// D9: extracting a program verifies the copied size, and a failure after
// the pending notes were written clears them again.
func TestCopyEntryBytesRefusesShortCopy(t *testing.T) {
	var buf bytes.Buffer
	if err := copyEntryBytes(&buf, strings.NewReader("abc"), 10); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("a short copy = %v, want a truncation refusal", err)
	}
	buf.Reset()
	if err := copyEntryBytes(&buf, strings.NewReader("abc"), 3); err != nil {
		t.Fatalf("an exact copy: %v", err)
	}
	if buf.String() != "abc" {
		t.Fatalf("copied %q, want abc", buf.String())
	}
}

func TestExtractBinaryCopiesTheNamedEntry(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "a.tar.gz")
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	body := "#!/bin/sh\necho 1.2.3\n"
	if err := tw.WriteHeader(&tar.Header{Name: "gx-torrent", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, raw.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "gx-torrent")
	if err := extractBinary(archivePath, "gx-torrent", dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != body {
		t.Fatalf("extracted %q, want %q", got, body)
	}
}

func TestInstallUpdateFailureAfterNotesClearsThem(t *testing.T) {
	srv := updateRelease(t, updNewBinary, false)
	d, exe := updateDaemon(t, srv)
	if err := d.checkUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	// .prev cannot be kept: it exists as a non-empty folder, so neither the
	// hard link nor the copy onto it can succeed. That failure happens
	// after the pending notes were written.
	if err := os.MkdirAll(exe+".prev", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exe+".prev", "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := d.installUpdate(context.Background(), d.updateStatus())
	if err == nil || !strings.Contains(err.Error(), "cannot keep the previous version") {
		t.Fatalf("err = %v, want the keep-previous failure", err)
	}
	if _, ok := readUpdateNotes(d.opts.DataDir); ok {
		t.Fatal("the pending notes were left behind by the failed installation")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Fatalf("binary = %q, want the old one untouched", b)
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatal("the .new file was left behind")
	}
}

// D10: a destination inside the payload (or holding it) is refused at once.
func TestMoveRefusesDestinationOverlappingPayload(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	// A folder payload: a destination inside it passes the generic
	// destination validation, so only the overlap check can refuse it.
	data := makeMultiTorrent(t, src, "Season", []int{30_000})
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	for _, dest := range []string{
		filepath.Join(src, "Season", "sub"), // the new payload would land inside the current one
		filepath.Join(src, "Season"),        // the payload folder itself
	} {
		if err := d.move(hash, dest, false); err == nil || !strings.Contains(err.Error(), "inside the torrent's own data") {
			t.Errorf("move to %s = %v, want an immediate overlap refusal", dest, err)
		}
	}
	// A destination that merely holds the source is fine: dest/Season lands
	// next to the current payload instead of inside it.
	if err := d.move(hash, filepath.Dir(src), false); err != nil {
		t.Fatalf("move from a nested folder to its parent = %v, want it accepted", err)
	}
	id := torrentID(d, hash)
	waitFor(t, "move to the parent folder", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		meta := d.state.Torrents[id]
		return meta.SavePath == filepath.Dir(src) && !d.moving[id]
	})

	p := payload{root: "show"}
	for _, tc := range []struct {
		dest, savePath string
		want           bool
	}{
		{"/data/incoming/show/sub", "/data/incoming", true},
		{"/data/incoming/show", "/data/incoming", true},
		{"/data/incoming", "/data/incoming", true},
		{"/library", "/data/incoming", false},
		{"/data/incoming/other", "/data/incoming", false},
		{"/data", "/data/incoming/transmission-temp", false}, // nested temp folder to its parent
	} {
		if got := destOverlapsPayload(tc.dest, tc.savePath, p); got != tc.want {
			t.Errorf("destOverlapsPayload(%q, %q) = %v, want %v", tc.dest, tc.savePath, got, tc.want)
		}
	}
}

// D11: a duplicate add leaves no orphaned link in LinkDir.
func TestDuplicateAddLeavesNoOrphanLink(t *testing.T) {
	d := newTestDaemon(t)
	src := filepath.Join(t.TempDir(), "src")
	data := makeTorrent(t, src, "payload.bin", 30_000)
	hash, _, err := d.add(addRequest{TorrentData: data, Destination: src})
	if err != nil {
		t.Fatal(err)
	}
	waitListed(t, d, hash)
	countLinks := func() int {
		entries, err := os.ReadDir(d.opts.LinkDir)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	if got := countLinks(); got != 1 {
		t.Fatalf("links after the add = %d, want 1", got)
	}
	if _, again, err := d.add(addRequest{TorrentData: data, Destination: src}); err != nil || !again {
		t.Fatalf("duplicate add: %v again=%v", err, again)
	}
	if got := countLinks(); got != 1 {
		t.Fatalf("links after the duplicate add = %d, want 1 (no orphan)", got)
	}
}
