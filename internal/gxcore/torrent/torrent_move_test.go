package torrent

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
)

// TestMoveTimesOutAgainstASilentTarget: the target accepts the connection
// and then says nothing. Move used the default client with no timeout, so
// the caller (with the torrent already stopped) hung for ever; and when
// building the request failed, the body pipe was never closed, stranding
// the prepare/tar goroutine pair. The transfer now runs under a deadline
// and the pipe is failed on every exit.
func TestMoveTimesOutAgainstASilentTarget(t *testing.T) {
	// The handler accepts and says nothing for a while (a handler blocked
	// on its request context would never notice the client going away,
	// because it never reads the body).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer srv.Close()

	torrentFile := moveTestTorrent(t)

	old := moveTimeout
	moveTimeout = 200 * time.Millisecond
	defer func() { moveTimeout = old }()

	done := make(chan error, 1)
	go func() { done <- torrentFile.Move(srv.URL) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Move to a silent target succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Move hung past its deadline against a silent target")
	}
}

// moveTestTorrent builds a stopped one-piece torrent in a throwaway session.
func moveTestTorrent(t *testing.T) *Torrent {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig
	cfg.Database = filepath.Join(dir, "session.db")
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.ListenPort = 0
	cfg.DHTEnabled = false
	cfg.RPCEnabled = false
	cfg.ResumeOnStartup = false
	s, err := NewSession(cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	raw, err := metainfo.NewBytes(pieceLimitInfoBytes(t, 1), nil, nil, "")
	if err != nil {
		t.Fatalf("NewBytes: %v", err)
	}
	torrentFile, err := s.AddTorrent(bytes.NewReader(raw), &AddTorrentOptions{Stopped: true})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}
	return torrentFile
}

// TestMoveEarlyErrorResponseLeavesNoStrandedGoroutine: the target answers
// non-200 without reading the body. That exit used to return without
// closing the pipe reader, stranding the prepareBody/tar goroutine pair on
// a writer nobody drained. Move must fail the pipe on that path too, so no
// prepareBody/generateTar goroutine survives the return. A goroutine count
// would be noise in a package full of sessions and timers; the stack dump
// names the stranded pair directly.
func TestMoveEarlyErrorResponseLeavesNoStrandedGoroutine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	torrentFile := moveTestTorrent(t)

	// A payload larger than the socket buffers, on disk where generateTar
	// streams it from: with an empty data dir the whole body fits in the
	// transport's buffers before the 500 arrives, and prepareBody would
	// finish anyway. Unconsumed, it is still blocked on the pipe when the
	// early response lands.
	provider, ok := torrentFile.torrent.session.storage.(*fileStorageProvider)
	if !ok {
		t.Fatal("test session is not using file storage")
	}
	root := provider.getDataDir(torrentFile.torrent.id)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), make([]byte, 16<<20), 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- torrentFile.Move(srv.URL) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("Move to an erroring target = %v, want the HTTP 500", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Move did not return against an erroring target")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !moveStacksMentionPipePair() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("prepareBody/generateTar goroutine stranded after an early-error Move")
}

// moveStacksMentionPipePair reports whether any goroutine is inside the
// Move body pipe pair.
func moveStacksMentionPipePair() bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	s := string(buf)
	return strings.Contains(s, "(*Torrent).prepareBody") || strings.Contains(s, "(*Torrent).generateTar")
}
