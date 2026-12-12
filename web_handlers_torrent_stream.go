package gextto

// web_handlers_torrent_stream.go proxies a player's request to the gx-torrent
// daemon's streaming endpoint server-side, adding the daemon token as a
// header. The token never appears in a redirect Location (history, logs,
// Referer), and the daemon's Range answer is passed through untouched. The
// daemon downloads the pieces of the requested window first, so the player
// can start before the file is complete.

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// TorrentStream implements GET /api/torrents/{hash}/stream?file=N.
func TorrentStream(w http.ResponseWriter, r *http.Request, s *AppState) {
	if s.activeEngine().Name() != BackendGxTorrent {
		jsonError(w, http.StatusConflict, "lo streaming è disponibile solo con il motore gx-torrent")
		return
	}
	cfg := latestConfig(s)
	base := strings.TrimRight(strings.TrimSpace(cfg.Settings[settingGxtorrentUrl]), "/")
	if base == "" {
		jsonError(w, http.StatusConflict, "gxtorrent_url non configurato")
		return
	}
	hash := pathParam(r, "hash")
	file := strings.TrimSpace(r.URL.Query().Get("file"))
	if file == "" {
		jsonError(w, http.StatusBadRequest, "file mancante")
		return
	}
	target := fmt.Sprintf("%s/ui/stream?%s", base,
		url.Values{"hash": {hash}, "file": {file}}.Encode())
	request, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
	if err != nil {
		jsonError(w, http.StatusBadGateway, "could not reach the torrent engine")
		return
	}
	if token := strings.TrimSpace(cfg.Settings[settingGxtorrentToken]); token != "" {
		request.Header.Set("X-Gx-Token", token)
	}
	// A player seeks with Range (and If-Range with the validator it got
	// from a previous answer): forward both verbatim.
	for _, name := range []string{"Range", "If-Range"} {
		if value := r.Header.Get(name); value != "" {
			request.Header.Set(name, value)
		}
	}
	// No client timeout: a stream may wait for pieces the player asked for.
	client := &http.Client{Transport: http.DefaultTransport}
	response, err := client.Do(request)
	if err != nil {
		jsonError(w, http.StatusBadGateway, "could not reach the torrent engine")
		return
	}
	defer response.Body.Close()
	for name, values := range response.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	copyStream(w, response.Body)
}

// copyStream forwards a stream body, flushing as the daemon sends (it waits
// for pieces between chunks, so a buffered copy would stall the player).
func copyStream(w http.ResponseWriter, body io.Reader) {
	flusher, _ := w.(http.Flusher)
	buffer := make([]byte, 64*1024)
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
