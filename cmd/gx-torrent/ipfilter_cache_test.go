package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestFetchIPFilterURLAsksWhetherItChanged: the list is downloaded once, its
// validators are kept beside it, and the next refresh sends them. A "not
// modified" answer downloads nothing and leaves the stored copy alone.
func TestFetchIPFilterURLAsksWhetherItChanged(t *testing.T) {
	const list = "10.0.0.0/8\n"
	var notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()

	d := &Daemon{opts: Options{DataDir: t.TempDir()}}
	path, err := d.fetchIPFilterURL(srv.URL)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil || string(first) != list {
		t.Fatalf("stored list = %q (%v), want %q", first, err, list)
	}
	if _, err := os.Stat(filepath.Join(d.opts.DataDir, "ipfilter.meta.json")); err != nil {
		t.Fatalf("no validators were kept: %v", err)
	}

	if _, err := d.fetchIPFilterURL(srv.URL); !errors.Is(err, errIPFilterNotModified) {
		t.Fatalf("second fetch = %v, want errIPFilterNotModified", err)
	}
	if notModified.Load() != 1 {
		t.Fatalf("the server saw %d conditional requests, want 1", notModified.Load())
	}
	kept, err := os.ReadFile(path)
	if err != nil || string(kept) != list {
		t.Fatalf("the stored list changed on a 304: %q (%v)", kept, err)
	}
}

// TestFetchIPFilterURLDownloadsAgainAfterAnAddressChange: the validators
// describe one address, so a new list is fetched in full.
func TestFetchIPFilterURLDownloadsAgainAfterAnAddressChange(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", `"other"`)
		_, _ = w.Write([]byte("192.168.0.0/16\n"))
	}))
	defer srv.Close()

	d := &Daemon{opts: Options{DataDir: t.TempDir()}}
	if _, err := d.fetchIPFilterURL(srv.URL + "/a"); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if _, err := d.fetchIPFilterURL(srv.URL + "/b"); err != nil {
		t.Fatalf("fetch after the address changed: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2 full downloads", requests.Load())
	}
}
