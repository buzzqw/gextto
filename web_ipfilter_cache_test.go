package gextto

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestFetchIpfilterNotModified: the list is fetched in full once, its
// validators are kept beside it, and the next refresh gets a "not modified"
// answer that downloads nothing. When the stored copy is gone the question is
// not asked, so the daemon is never left with a 304 and no file.
func TestFetchIpfilterNotModified(t *testing.T) {
	const list = "10.0.0.0/8\n"
	var requests, notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()

	dir := t.TempDir()
	local := filepath.Join(dir, "ipfilter.dat")
	ctx := context.Background()

	data, unchanged, errMessage := fetchIpfilterNotModified(ctx, dir, local, srv.URL)
	if errMessage != "" || unchanged || string(data) != list {
		t.Fatalf("first fetch = (%q, %v, %q), want the list", data, unchanged, errMessage)
	}
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatal(err)
	}

	data, unchanged, errMessage = fetchIpfilterNotModified(ctx, dir, local, srv.URL)
	if errMessage != "" || !unchanged || data != nil {
		t.Fatalf("second fetch = (%q, %v, %q), want not modified", data, unchanged, errMessage)
	}
	if notModified.Load() != 1 {
		t.Fatalf("the server saw %d conditional requests, want 1", notModified.Load())
	}

	// The stored list disappeared: ask for it in full again.
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	data, unchanged, errMessage = fetchIpfilterNotModified(ctx, dir, local, srv.URL)
	if errMessage != "" || unchanged || string(data) != list {
		t.Fatalf("fetch without a stored copy = (%q, %v, %q), want the list", data, unchanged, errMessage)
	}
	if requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3 (two full downloads and one asked-unchanged)", requests.Load())
	}
}
