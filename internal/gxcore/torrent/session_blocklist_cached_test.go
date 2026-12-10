package torrent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestBlocklistReloadAsksWhetherItChanged: the stored validators go out with
// the next request, and a "not modified" answer keeps the loaded list instead
// of downloading and parsing it again.
func TestBlocklistReloadAsksWhetherItChanged(t *testing.T) {
	const list = "10.0.0.0/8\n192.168.0.0/16\n"
	var requests, notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := DefaultConfig
	cfg.Database = filepath.Join(dir, "session.db")
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.ListenPort = 0
	cfg.DHTEnabled = false
	cfg.RPCEnabled = false
	cfg.ResumeOnStartup = false
	// The session starts without a list, so no background reloader races this
	// test: the two rounds here are the whole experiment.
	s, err := NewSession(cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.Close()
	s.config.BlocklistURL = srv.URL

	ctx := context.Background()
	if err := s.reloadBlocklist(ctx); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	first := s.BlocklistRules()
	if first.Len() == 0 {
		t.Fatal("the first reload loaded no rules")
	}
	if err := s.reloadBlocklist(ctx); err != nil {
		t.Fatalf("second reload: %v", err)
	}
	if notModified.Load() != 1 {
		t.Fatalf("the second reload did not ask the server whether it changed (%d 304 answers)", notModified.Load())
	}
	second := s.BlocklistRules()
	if second.Len() != first.Len() {
		t.Fatalf("rules after a 304 = %d, want the %d already loaded", second.Len(), first.Len())
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2", requests.Load())
	}
}
