package gextto

// web_ipfilter.go fetches an IP filter list (plain, gzip or zip) and loads it
// into the active torrent engine.

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/fetchcache"
)

// ipFilterMaxDecompressedBytes caps the decompressed IP filter list. The
// fetch API returns the list as bytes (callers write it to a file), so the
// decompressed form is buffered — but bounded at 64 MiB instead of the
// generic 512 MiB archive cap: a gzip of zeros from a hostile or broken
// server must not expand into hundreds of megabytes of RAM.
const ipFilterMaxDecompressedBytes = 64 << 20

// ipFilterMetaName is the sidecar that remembers what the server said about
// the last good copy (ETag, Last-Modified), so a refresh can ask whether the
// list changed instead of downloading it whole.
const ipFilterMetaName = "ipfilter.meta.json"

// ipFilterMetaPath is the sidecar of the list kept in dir.
func ipFilterMetaPath(dir string) string { return filepath.Join(dir, ipFilterMetaName) }

// fetchIpfilterNotModified downloads an IP filter list the way fetchIpfilter
// does, but first asks the server whether the copy already saved at localPath
// changed: a 304 answer costs no download and no download of the whole list.
// When the local file is gone the question is not asked, so a cached "not
// modified" can never leave the daemon with nothing to load.
func fetchIpfilterNotModified(ctx context.Context, dataDir, localPath, rawURL string) (data []byte, notModified bool, errMessage string) {
	headers := map[string]string{"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"}
	metaPath := ipFilterMetaPath(dataDir)
	// Ask only when there is a stored copy of this same address to compare with.
	if _, err := os.Stat(localPath); err == nil {
		fetchcache.Load(metaPath).Headers(rawURL, headers)
	}
	resp, err := HTTPGet(ctx, rawURL, headers)
	if err != nil {
		return nil, false, err.Error()
	}
	defer resp.Body.Close()
	if fetchcache.NotModified(resp) {
		_ = fetchcache.From(resp, rawURL).Save(metaPath)
		return nil, true, ""
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	data, errMessage = decodeIpfilterBody(resp, rawURL)
	if errMessage != "" {
		return nil, false, errMessage
	}
	_ = fetchcache.From(resp, rawURL).Save(metaPath)
	return data, false, ""
}

// fetchIpfilter downloads an IP filter list, transparently decoding gzip
// and zip payloads.
func fetchIpfilter(ctx context.Context, rawURL string) ([]byte, string) {
	return fetchIpfilterWithHeaders(ctx, rawURL, map[string]string{
		"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
	})
}

// fetchIpfilterWithHeaders is fetchIpfilter with the request headers chosen by
// the caller (a conditional refresh adds them).
func fetchIpfilterWithHeaders(ctx context.Context, rawURL string, headers map[string]string) ([]byte, string) {
	resp, err := HTTPGet(ctx, rawURL, headers)
	if err != nil {
		return nil, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return decodeIpfilterBody(resp, rawURL)
}

// decodeIpfilterBody reads an IP filter answer, transparently decoding gzip and
// zip payloads.
func decodeIpfilterBody(resp *http.Response, rawURL string) ([]byte, string) {
	data, err := readLimitedBodyHint(resp.Body, maxFeedResponseBytes, resp.ContentLength)
	if err != nil {
		return nil, err.Error()
	}
	lower := strings.ToLower(strings.SplitN(rawURL, "?", 2)[0])
	if strings.HasSuffix(lower, ".gz") || (len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b) {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err.Error()
		}
		defer reader.Close()
		text, err := readLimitedBody(reader, ipFilterMaxDecompressedBytes)
		if err != nil {
			return nil, err.Error()
		}
		return text, ""
	}
	if strings.HasSuffix(lower, ".zip") || (len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 0x03 && data[3] == 0x04) {
		reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err.Error()
		}
		for _, file := range reader.File {
			name := strings.ToLower(file.Name)
			if strings.HasSuffix(name, ".p2p") || strings.HasSuffix(name, ".dat") ||
				strings.HasSuffix(name, ".txt") || strings.HasSuffix(name, ".list") {
				handle, err := file.Open()
				if err != nil {
					return nil, err.Error()
				}
				text, err := readLimitedBody(handle, ipFilterMaxDecompressedBytes)
				handle.Close()
				if err != nil {
					return nil, err.Error()
				}
				return text, ""
			}
		}
		return nil, "archivio zip senza lista riconosciuta"
	}
	preview := data
	if len(preview) > 300 {
		preview = preview[:300]
	}
	previewText := strings.ToLower(string(preview))
	if strings.Contains(previewText, "<html") || strings.Contains(previewText, "<body") {
		return nil, "l'URL ha restituito una pagina web invece della lista"
	}
	return data, ""
}

// applyIPFilter downloads (when the configured value is a URL) and loads the IP
// filter into the active engine, returning the number of rules.
func applyIPFilter(ctx context.Context, s *AppState) (int, string, error) {
	var loader interface {
		LoadIPFilter(path string) (int, error)
	}
	active, ok := s.activeEngine().(interface {
		LoadIPFilter(path string) (int, error)
	})
	if !ok {
		return 0, "", fmt.Errorf("the active engine does not support the IP filter")
	}
	loader = active
	cfg := latestConfig(s)
	target := strings.TrimSpace(cfg.Transfer.IpFilterPath)
	if target == "" {
		return 0, "", fmt.Errorf("no IP filter configured")
	}
	localPath := target
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		path := filepath.Join(cfg.DataDir, "ipfilter.dat")
		data, notModified, fetchErr := fetchIpfilterNotModified(ctx, cfg.DataDir, path, target)
		if fetchErr != "" {
			return 0, "", fmt.Errorf("%s", fetchErr)
		}
		if notModified {
			// Up to date on the server: reload the copy already on disk, so the
			// button still applies the list and does not download it again.
			now := time.Now()
			_ = os.Chtimes(path, now, now)
		} else if err := os.WriteFile(path, data, 0o644); err != nil {
			return 0, "", err
		}
		localPath = path
	}
	rules, err := loader.LoadIPFilter(localPath)
	if err != nil {
		return 0, "", err
	}
	return rules, localPath, nil
}
