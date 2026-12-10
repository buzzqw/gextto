package fetchcache

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestApplyAsksOnlyAboutTheSameURL: the validators describe one file, so a
// different address gets a full request.
func TestApplyAsksOnlyAboutTheSameURL(t *testing.T) {
	v := Validators{URL: "https://example.test/list.gz", ETag: `"v1"`, LastModified: "Mon, 01 Dec 2026 10:00:00 GMT"}
	req, _ := http.NewRequest(http.MethodGet, v.URL, nil)
	if !v.Apply(req, v.URL) {
		t.Fatal("Apply did not ask about the cached copy")
	}
	if got := req.Header.Get("If-None-Match"); got != `"v1"` {
		t.Errorf("If-None-Match = %q", got)
	}
	if got := req.Header.Get("If-Modified-Since"); got != v.LastModified {
		t.Errorf("If-Modified-Since = %q", got)
	}

	other, _ := http.NewRequest(http.MethodGet, "https://example.test/other.gz", nil)
	if v.Apply(other, "https://example.test/other.gz") {
		t.Fatal("the validators of one address were sent to another")
	}
	if other.Header.Get("If-None-Match") != "" {
		t.Fatal("a header was set for a different address")
	}
	empty := Validators{URL: v.URL}
	if empty.Apply(req, v.URL) {
		t.Fatal("an empty cache set a conditional header")
	}
}

// TestSidecarRoundTrip: the validators survive a restart and an unreadable
// sidecar is an empty cache, never an error.
func TestSidecarRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ipfilter.meta.json")
	want := Validators{URL: "https://example.test/list.gz", ETag: `"v1"`, LastModified: "Mon, 01 Dec 2026 10:00:00 GMT"}
	if err := want.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := Load(path); got != want {
		t.Fatalf("Load = %+v, want %+v", got, want)
	}
	// A list that stops sending validators drops the sidecar.
	if err := (Validators{URL: want.URL}).Save(path); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	if got := Load(path); !got.Empty() {
		t.Fatalf("Load after an empty save = %+v, want empty", got)
	}
	// A damaged sidecar never fails the caller.
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); !got.Empty() {
		t.Fatalf("Load of a damaged sidecar = %+v, want empty", got)
	}
}

func writeFile(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o644)
}
