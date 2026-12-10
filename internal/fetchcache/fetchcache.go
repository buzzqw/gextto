// Package fetchcache remembers what a server said about a file it serves, so
// the next download asks "did this change?" instead of fetching it again. It
// is the small piece of HTTP logic a daily list needs: the validators of the
// last good copy (ETag, Last-Modified), the conditional headers, and a JSON
// sidecar to keep them beside the file they describe.
package fetchcache

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
)

// Validators identify one version of a downloaded file. URL is the address the
// copy came from: the validators are dropped when the configured address
// changes, because they describe a different file.
type Validators struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

// Empty reports whether there is nothing to ask about.
func (v Validators) Empty() bool {
	return v.ETag == "" && v.LastModified == ""
}

// Apply sets the conditional headers of a request for url, and reports whether
// it set any. A URL that differs from the one in the cache asks for the whole
// file.
func (v Validators) Apply(req *http.Request, url string) bool {
	h := make(map[string]string, 2)
	if !v.Headers(url, h) {
		return false
	}
	for k, value := range h {
		req.Header.Set(k, value)
	}
	return true
}

// Headers adds the conditional headers for url to a header set, and reports
// whether it added any. It is the same rule as Apply for the callers that build
// their request around a map of headers.
func (v Validators) Headers(url string, h map[string]string) bool {
	if v.URL != url || v.Empty() {
		return false
	}
	if v.ETag != "" {
		h["If-None-Match"] = v.ETag
	}
	if v.LastModified != "" {
		h["If-Modified-Since"] = v.LastModified
	}
	return true
}

// From reads the validators of a fresh answer.
func From(resp *http.Response, url string) Validators {
	return Validators{
		URL:          url,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}
}

// NotModified reports the server's "you already have it" answer.
func NotModified(resp *http.Response) bool {
	return resp.StatusCode == http.StatusNotModified
}

// Load reads the sidecar of a file. A missing or unreadable sidecar is an
// empty cache: the next download is a full one, which is always correct.
func Load(path string) Validators {
	var v Validators
	data, err := os.ReadFile(path)
	if err != nil {
		return Validators{}
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return Validators{}
	}
	return v
}

// Save writes the sidecar, creating its folder. An empty cache removes the
// sidecar instead of writing one that says nothing.
func (v Validators) Save(path string) error {
	if v.Empty() || v.URL == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
