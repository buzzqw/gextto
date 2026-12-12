package gextto

// Core web handlers: the entry page, magnet landing page, static assets, i18n,
// health/status/config views, log streaming and the shared middlewares. This is
// the Go implementation of the matching handlers .

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/messages"
	"golang.org/x/sync/singleflight"
)

// durationFromSeconds converts a non-negative seconds count to a time.Duration,
// saturating when the value would exceed the range of an int64 millisecond
// count instead of silently overflowing (CodeQL go/incorrect-integer-conversion).
func durationFromSeconds(seconds uint64) time.Duration {
	if seconds > uint64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	value := time.Duration(seconds)
	if max := time.Duration(math.MaxInt64); value > max/time.Second {
		return max
	}
	return value * time.Second
}

// durationFromHours is durationFromSeconds expressed in hours.
func durationFromHours(hours uint64) time.Duration {
	if hours > uint64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	value := time.Duration(hours)
	if max := time.Duration(math.MaxInt64); value > max/time.Hour {
		return max
	}
	return value * time.Hour
}

// ---------------------------------------------------------------------------
// Middlewares
// ---------------------------------------------------------------------------

// noCacheWriter injects the Cache-Control header before the first write so it
// is present even when the wrapped handler writes the header itself ( can
// mutate the response after the fact, Go cannot).
type noCacheWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *noCacheWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.ResponseWriter.Header().Set("Cache-Control", "no-cache")
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *noCacheWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *noCacheWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *noCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// UiNoCache disables browser caching for every server-rendered UI route — the
// shell (`/`), its HTMX fragments and the static assets (`/static/*`). The JSON
// and streaming API under `/api` keeps its own cache semantics.
func UiNoCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api") {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&noCacheWriter{ResponseWriter: w}, r)
	})
}

// ---------------------------------------------------------------------------
// Static pages
// ---------------------------------------------------------------------------

// MagnetHandler is the landing page for `magnet:` links.
func MagnetHandler(w http.ResponseWriter, r *http.Request, s *AppState) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, magnetPage)
}

const magnetPage = `<!doctype html>
<html lang="it">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
  <title>Gextto — aggiungi magnet</title>
  <style>
    body { font-family: Inter, system-ui, sans-serif; background: #0a0f1a; color: #e9f0fb; display: grid; place-items: center; min-height: 100vh; margin: 0; }
    main { max-width: 560px; padding: 28px; text-align: center; }
    h1 { font-size: 20px; margin: 0 0 8px; }
    p { color: #9aaccb; }
    a { color: #6cb8ff; }
    .ok { color: #7ce7bd; }
    .err { color: #ff9fb0; word-break: break-word; }
    #link { word-break: break-all; }
    button { font: inherit; padding: 10px 18px; border: 0; border-radius: 8px; background: #2f6fde; color: #fff; cursor: pointer; }
    button:disabled { opacity: .5; cursor: default; }
  </style>
</head>
<body>
  <main>
    <h1>Gextto</h1>
    <p>Hai aperto un link da aggiungere alla sessione. Controlla il link e,
       se è quello che vuoi, premi il pulsante: niente viene aggiunto da
       solo aprendo questa pagina.</p>
    <p id="link" lang="und"></p>
    <p><button id="add" type="button" disabled>Aggiungi alla sessione</button></p>
    <p id="status" role="status" aria-live="polite"></p>
    <p><a href="/">Torna a Gextto</a></p>
  </main>
  <script>
    const magnet = new URLSearchParams(location.search).get("url") || decodeURIComponent(location.hash.slice(1));
    const status = document.getElementById("status");
    const link = document.getElementById("link");
    const add = document.getElementById("add");
    if (!magnet) {
      status.textContent = "Nessun magnet ricevuto.";
      status.className = "err";
    } else {
      // The link is shown, never executed: only the explicit click below
      // sends it, so opening a crafted link cannot add anything by itself.
      link.textContent = magnet;
      add.disabled = false;
      add.addEventListener("click", function () {
        add.disabled = true;
        status.textContent = "Invio del magnet alla sessione…";
        fetch("/api/send-magnet", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ magnet }),
        })
          .then(async (response) => {
            const payload = await response.json().catch(() => ({}));
            if (!response.ok) throw payload.error || ("HTTP " + response.status);
            status.textContent = "Magnet aggiunto alla sessione.";
            status.className = "ok";
          })
          .catch((error) => {
            status.textContent = "Errore: " + error;
            status.className = "err";
            add.disabled = false;
          });
      });
    }
  </script>
</body>
</html>`

// Favicon serves the site favicon.
func Favicon(w http.ResponseWriter, r *http.Request, s *AppState) {
	data, err := fs.ReadFile(v2StaticFSRoot(), "favicon.ico")
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	_, _ = w.Write(data)
}

// ---------------------------------------------------------------------------
// I18n
// ---------------------------------------------------------------------------

// I18nLanguage switches the active UI language.
func I18nLanguage(w http.ResponseWriter, r *http.Request, s *AppState) {
	var input LanguageInput
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if input.Lang != "it" && input.Lang != "en" && input.Lang != "de" && input.Lang != "fr" && input.Lang != "es" && input.Lang != "pl" {
		jsonError(w, http.StatusBadRequest, "language must be it, en, de, fr, es or pl")
		return
	}
	if err := s.i18n.SetLanguage(input.Lang); err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Keep backend notifications/log summaries in the same language.
	messages.SetLanguage(input.Lang)
	jsonResponse(w, map[string]any{"ok": true, "lang": input.Lang, "restart_required": true})
}

// I18nLanguages lists the supported languages.
func I18nLanguages(w http.ResponseWriter, r *http.Request, s *AppState) {
	jsonResponse(w, map[string]any{
		"ok": true,
		"items": []map[string]any{
			{"lang": "it", "name": "Italiano"},
			{"lang": "en", "name": "English"},
			{"lang": "de", "name": "Deutsch"},
			{"lang": "fr", "name": "Français"},
			{"lang": "es", "name": "Español"},
			{"lang": "pl", "name": "Polski"},
		},
	})
}

// I18nActive returns the active UI language.
func I18nActive(w http.ResponseWriter, r *http.Request, s *AppState) {
	lang, err := s.i18n.Language()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonResponse(w, map[string]any{"ok": true, "lang": lang})
}

// ---------------------------------------------------------------------------
// Health / status
// ---------------------------------------------------------------------------

// healthChecks runs one report at a time: the blocking checks (NFS stats,
// trash walks) are shared by every poll that arrives while they run, so the
// poll cannot queue a probe per request.
var healthChecks singleflight.Group

// HealthApi returns the system health report, cached for 8 seconds.
func HealthApi(w http.ResponseWriter, r *http.Request, s *AppState) {
	if cached, ok := cacheGet("health", 8*time.Second); ok {
		jsonResponse(w, cached)
		return
	}
	result := healthChecks.DoChan("health", func() (any, error) {
		// A report finished while this caller was waiting for the group.
		if cached, ok := cacheGet("health", 8*time.Second); ok {
			return cached, nil
		}
		value, err := healthReportValue(LatestConfig(s))
		if err != nil {
			return nil, err
		}
		cachePut("health", value)
		return value, nil
	})
	select {
	case <-r.Context().Done():
		// The client left: the shared check goes on for the others.
		return
	case outcome := <-result:
		if outcome.Err != nil {
			jsonError(w, http.StatusInternalServerError, outcome.Err.Error())
			return
		}
		jsonResponse(w, outcome.Val)
	}
}

// healthReportValue runs the health checks and returns the report as JSON.
func healthReportValue(cfg *Config) (map[string]any, error) {
	dataDir := cfg.DataDir
	trashPath := filepath.Join(dataDir, "trash")
	if cfg.TrashPath != nil {
		trashPath = *cfg.TrashPath
	}
	archiveRoot := ""
	if cfg.ArchiveRoot != nil {
		archiveRoot = *cfg.ArchiveRoot
	}
	ramdiskPath := ""
	if value, ok := cfg.Settings[settingTorrentRamdiskDir]; ok && value != "" {
		ramdiskPath = value
	}
	report := CheckWithPaths(&HealthPaths{
		DataDir:      dataDir,
		TrashPath:    trashPath,
		DownloadPath: cfg.DownloadDir,
		ArchiveRoot:  archiveRoot,
		RamdiskPath:  ramdiskPath,
	})
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	value := map[string]any{}
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// ProcessMetricsApi returns the lightweight process-only metrics.
func ProcessMetricsApi(w http.ResponseWriter, r *http.Request, s *AppState) {
	jsonResponse(w, ProcessMetrics())
}

// SetupStatus reports the first-run setup state.
func SetupStatus(w http.ResponseWriter, r *http.Request, s *AppState) {
	marker := SetupComplete(s.cfg)
	completed := marker
	autoCompleted := false
	if !marker {
		hasSeries := false
		if value, err := s.db.HasData(); err == nil {
			hasSeries = value
		}
		hasArchive := false
		if value, err := s.archive.Count(); err == nil {
			hasArchive = value > 0
		}
		if hasSeries || hasArchive {
			if err := CompleteSetup(s.cfg); err == nil {
				completed = true
				autoCompleted = true
			}
		}
	}
	jsonResponse(w, map[string]any{
		"completed":      completed,
		"auto_completed": autoCompleted,
	})
}

// Status returns the daemon status summary.
func Status(w http.ResponseWriter, r *http.Request, s *AppState) {
	cfg := LatestConfig(s)
	var seenMovies, seenSeries int64
	if movies, series, err := s.db.SeenCounts(); err == nil {
		seenMovies, seenSeries = movies, series
	}
	// Next scheduled cycle. Derive it from the persisted start time (the same
	// source the scheduler uses to resume after a restart) and fall back to the
	// in-memory snapshot while a cycle is running. Without this the UI only saw
	// the in-memory value, which is null after a restart; the countdown then
	// collapsed to a constant equal to refresh_secs.
	var nextCycleAt any
	if cfg.RefreshSecs > 0 {
		start, ok := s.db.LastCycleAt()
		if snapshot := s.last_cycle.Snapshot(); snapshot.LastStartedAt != nil && (!ok || snapshot.LastStartedAt.After(start)) {
			start, ok = *snapshot.LastStartedAt, true
		}
		if ok {
			nextCycleAt = start.Add(durationFromSeconds(cfg.RefreshSecs)).UTC().Format(time.RFC3339)
		}
	}
	jsonResponse(w, map[string]any{
		"name":            "gextto",
		"version":         constants.VersionLabel(),
		"build":           constants.Build,
		"active":          cfg.Active,
		"dry_run":         cfg.DryRun,
		"setup_completed": SetupComplete(cfg),
		"last_cycle":      s.last_cycle.Snapshot(),
		"next_cycle_at":   nextCycleAt,
		"torrent_stats":   s.activeEngine().Stats(),
		"seen": map[string]any{
			"movies": seenMovies,
			"series": seenSeries,
			"groups": seenMovies + seenSeries,
		},
	})
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

// rustLines splits text like the `str::lines()`: trailing newline does not
// create an empty final line, and a trailing `\r` is stripped.
func rustLines(text string) []string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// coreTailLines reads the last `limit` lines of a file without loading it all:
// only a trailing window proportional to the requested line count is read.
func coreTailLines(path string, limit int) []string {
	empty := []string{}
	const maxWindow int64 = 2 * 1024 * 1024
	file, err := os.Open(path)
	if err != nil {
		return empty
	}
	defer file.Close()
	size := int64(0)
	if info, err := file.Stat(); err == nil {
		size = info.Size()
	}
	window := int64(limit)*512 + 4096
	if window > maxWindow {
		window = maxWindow
	}
	start := size - window
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return empty
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return empty
	}
	if !utf8.Valid(data) {
		// The window can begin in the middle of a multi-byte UTF-8 rune
		// (logs commonly contain emoji). Move past the partial rune before
		// validating the buffer; otherwise one unlucky line-count value makes
		// the whole log appear empty.
		aligned := false
		for offset := 1; offset <= utf8.UTFMax && offset < len(data); offset++ {
			if utf8.Valid(data[offset:]) {
				data = data[offset:]
				start += int64(offset)
				aligned = true
				break
			}
		}
		if !aligned {
			return empty
		}
	}
	lines := rustLines(string(data))
	if start > 0 && len(lines) > 0 {
		// The first line of the window may be truncated mid-way.
		lines = lines[1:]
	}
	skip := len(lines) - limit
	if skip < 0 {
		skip = 0
	}
	return lines[skip:]
}

// coreLogBaseName is the base name of the daemon log. The rotating writer keeps
// the current file plus numbered backups (`gextto.log.1`, `gextto.log.2`, ...).
const coreLogBaseName = "gextto.log"

// coreLogFiles lists the daemon log files that actually exist, in reading order:
// the current file first, then the rotated backups from newest to oldest.
func coreLogFiles(dir string) []string {
	// The current file is always offered, even before it is created, so the
	// selector is never empty and the default is the log currently in use.
	files := []string{coreLogBaseName}
	for index := 1; index <= 99; index++ {
		name := fmt.Sprintf("%s.%d", coreLogBaseName, index)
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			files = append(files, name)
		}
	}
	return files
}

// coreResolveLog selects a log file by name, refusing anything outside the known
// set so the query parameter can never escape the data directory. An empty or
// unknown name falls back to the current log.
func coreResolveLog(dir, name string) (string, string) {
	available := coreLogFiles(dir)
	if name != "" {
		for _, candidate := range available {
			if candidate == name {
				return filepath.Join(dir, candidate), candidate
			}
		}
	}
	if len(available) > 0 {
		return filepath.Join(dir, available[0]), available[0]
	}
	return filepath.Join(dir, coreLogBaseName), coreLogBaseName
}

// coreGxLogBaseName is the gx-torrent daemon log basename. The daemon keeps its
// own rotating log (5 MB × 4) under <data>/gx-torrent/, separate from Gextto's.
const coreGxLogBaseName = "gx-torrent.log"

// coreGxLogDir is where the managed gx-torrent daemon writes its log. It is the
// same path buildManagedGxCommand passes as -log-file.
func coreGxLogDir(dataDir string) string {
	return filepath.Join(dataDir, "gx-torrent")
}

// coreGxLogFiles lists the gx-torrent log files that actually exist, current
// first, then the rotated backups from newest to oldest.
func coreGxLogFiles(dataDir string) []string {
	dir := coreGxLogDir(dataDir)
	files := []string{coreGxLogBaseName}
	for index := 1; index <= 99; index++ {
		name := fmt.Sprintf("%s.%d", coreGxLogBaseName, index)
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			files = append(files, name)
		}
	}
	return files
}

// coreResolveGxLog selects a gx-torrent log file by name, refusing anything
// outside the known set so the query parameter can never escape the data
// directory. An empty or unknown name falls back to the current log.
func coreResolveGxLog(dataDir, name string) (string, string) {
	dir := coreGxLogDir(dataDir)
	available := coreGxLogFiles(dataDir)
	if name != "" {
		for _, candidate := range available {
			if candidate == name {
				return filepath.Join(dir, candidate), candidate
			}
		}
	}
	if len(available) > 0 {
		return filepath.Join(dir, available[0]), available[0]
	}
	return filepath.Join(dir, coreGxLogBaseName), coreGxLogBaseName
}

// Logs returns the tail of the daemon log.
func Logs(w http.ResponseWriter, r *http.Request, s *AppState) {
	limit := queryIntVal(r, "limit", 200)
	if limit < 1 {
		limit = 1
	}
	if limit > 2000 {
		limit = 2000
	}
	current := filepath.Join(s.cfg.DataDir, "gextto.log")
	lines := coreTailLines(current, limit)
	if len(lines) < limit {
		// Include the most recent rotated backup to fill the requested window.
		backup := filepath.Join(s.cfg.DataDir, "gextto.log.1")
		previous := coreTailLines(backup, limit-len(lines))
		lines = append(previous, lines...)
	}
	start := len(lines) - limit
	if start < 0 {
		start = 0
	}
	jsonResponse(w, map[string]any{"items": lines[start:]})
}

func readFileFrom(path string, offset int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("invalid UTF-8 in log file")
	}
	return string(data), nil
}

func writeSSEEvent(w io.Writer, id string, event string, data string) {
	var builder strings.Builder
	if event != "" {
		builder.WriteString("event: ")
		builder.WriteString(event)
		builder.WriteByte('\n')
	}
	if id != "" {
		builder.WriteString("id: ")
		builder.WriteString(id)
		builder.WriteByte('\n')
	}
	builder.WriteString("data: ")
	builder.WriteString(data)
	builder.WriteByte('\n')
	builder.WriteByte('\n')
	_, _ = io.WriteString(w, builder.String())
}

func sseFlush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}

// LogsStream streams the log tail over SSE and then follows the file, reading
// only the bytes appended since the previous tick.
func LogsStream(w http.ResponseWriter, r *http.Request, s *AppState) {
	path := filepath.Join(s.cfg.DataDir, "gextto.log")
	limit := queryIntVal(r, "limit", 200)
	if limit < 1 {
		limit = 1
	}
	if limit > 5000 {
		limit = 5000
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	snapshot := coreTailLines(path, limit)
	offset := int64(0)
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	}
	snapshotJSON, _ := json.Marshal(map[string]any{"snapshot": snapshot})
	writeSSEEvent(w, strconv.FormatInt(offset, 10), "", string(snapshotJSON))
	sseFlush(w)

	lastActivity := time.Now()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.Size() < offset {
			// Rotation or truncation: restart from the beginning of the new file.
			offset = 0
		}
		if info.Size() == offset {
			if time.Since(lastActivity) >= 15*time.Second {
				_, _ = io.WriteString(w, ":\n\n")
				sseFlush(w)
				lastActivity = time.Now()
			}
			continue
		}
		chunk, err := readFileFrom(path, offset)
		if err != nil {
			continue
		}
		// Emit only complete lines: the last line may still be mid-write.
		complete := ""
		if index := strings.LastIndex(chunk, "\n"); index >= 0 {
			complete = chunk[:index+1]
		}
		for _, line := range rustLines(complete) {
			data, _ := json.Marshal(map[string]any{"line": line})
			writeSSEEvent(w, strconv.FormatInt(offset, 10), "", string(data))
		}
		if complete == "" {
			continue
		}
		offset += int64(len(complete))
		sseFlush(w)
		lastActivity = time.Now()
	}
}

// NotificationsStream pushes torrent lifecycle events over SSE as they appear.
func NotificationsStream(w http.ResponseWriter, r *http.Request, s *AppState) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	cursor := len(s.torrent_events.Snapshot())
	lastActivity := time.Now()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
		items := s.torrent_events.Snapshot()
		// The buffer drops its oldest entries once it exceeds its cap.
		if len(items) < cursor {
			cursor = 0
		}
		if cursor > len(items) {
			cursor = len(items)
		}
		batch := items[cursor:]
		cursor = len(items)
		for _, item := range batch {
			data, _ := json.Marshal(item)
			writeSSEEvent(w, "", "torrent", string(data))
		}
		if len(batch) > 0 {
			sseFlush(w)
			lastActivity = time.Now()
		} else if time.Since(lastActivity) >= 15*time.Second {
			_, _ = io.WriteString(w, ":\n\n")
			sseFlush(w)
			lastActivity = time.Now()
		}
	}
}

// ---------------------------------------------------------------------------
// Config view
// ---------------------------------------------------------------------------

func settingsOr(cfg *Config, key string, fallback string) string {
	if value, ok := cfg.Settings[key]; ok {
		return value
	}
	return fallback
}

func settingsBool(cfg *Config, key string, fallback bool) bool {
	if value, ok := cfg.Settings[key]; ok {
		return settingTruthy(value)
	}
	return fallback
}

// settingsBoolString renders a boolean setting as "true"/"false" using the
// effective fallback, so the UI shows the real behavior of an unset key.
func settingsBoolString(cfg *Config, key string, fallback bool) string {
	if settingsBool(cfg, key, fallback) {
		return "true"
	}
	return "false"
}

func settingsOrNil(cfg *Config, key string) *string {
	if value, ok := cfg.Settings[key]; ok {
		return &value
	}
	return nil
}

func settingsNonEmpty(cfg *Config, key string) bool {
	value, ok := cfg.Settings[key]
	return ok && strings.TrimSpace(value) != ""
}

func settingsParseInt(cfg *Config, key string, fallback int64) int64 {
	if value, ok := cfg.Settings[key]; ok {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			return parsed
		}
	}
	return fallback
}

func settingsParseUint(cfg *Config, key string, fallback int) int {
	if value, ok := cfg.Settings[key]; ok {
		if parsed, err := strconv.Atoi(value); err == nil && parsed >= 0 {
			return parsed
		}
	}
	return fallback
}

// ConfigView returns the configuration snapshot shown by the settings UI.
func ConfigView(w http.ResponseWriter, r *http.Request, s *AppState) {
	cfg := LatestConfig(s)

	indexers := make([]map[string]any, 0, len(cfg.Indexers))
	configuredKeys := 0
	for _, indexer := range cfg.Indexers {
		// The API key itself is never echoed (like the other secrets below):
		// the editor leaves the field empty to keep the stored key, and the
		// save handler preserves it by name and URL.
		entry := map[string]any{
			"name":               indexer.Name,
			"url":                indexer.URL,
			"api_key_configured": strings.TrimSpace(indexer.APIKey) != "",
			"enabled":            indexer.Enabled,
		}
		// Manager metadata is only present for indexers declared as a Jackett or
		// Prowlarr manager; keeping it in the response lets the editor round-trip
		// it instead of dropping it on save.
		if indexer.Manager != "" {
			entry["manager"] = indexer.Manager
		}
		indexers = append(indexers, entry)
		if strings.TrimSpace(indexer.APIKey) != "" {
			configuredKeys++
		}
	}

	scoreSettings := map[string]string{}
	for key, value := range cfg.Settings {
		if strings.HasPrefix(key, "score_") {
			scoreSettings[key] = value
		}
	}

	tvdbKey := cfg.TvdbAPIKey()
	// The TMDB/TVDB keys are secrets: only their presence is reported below
	// (tmdb_configured/tvdb_configured), never the values.

	paths := map[string]any{
		"data_dir":            cfg.DataDir,
		"torrent_dir":         cfg.DownloadDir,
		"torrent_temp_dir":    cfg.DownloadTempDir,
		"torrent_ramdisk_dir": settingsOrNil(cfg, settingTorrentRamdiskDir),
		"state_dir":           cfg.StateDir,
		"archive_root":        cfg.ArchiveRoot,
		"trash_path":          cfg.TrashPath,
	}

	jsonResponse(w, map[string]any{
		"active":                               cfg.Active,
		"dry_run":                              cfg.DryRun,
		"refresh_secs":                         cfg.RefreshSecs,
		"series_count":                         len(cfg.Series),
		"movie_count":                          len(cfg.Movies),
		"feed_urls":                            cfg.FeedURLs,
		"indexers":                             indexers,
		"indexer_api_keys_configured":          configuredKeys,
		"flaresolverr_url":                     cfg.FlaresolverrURL,
		"websearch_engines":                    cfg.WebsearchEngines,
		"blacklist":                            cfg.Blacklist,
		"content_filters":                      cfg.ContentFilters,
		"source_filters":                       cfg.SourceFilters,
		"max_release_age_days":                 cfg.MaxReleaseAgeDays,
		"gap_fill_max_per_series":              settingsParseUint(cfg, settingGapFillMaxPerSeries, 0),
		"gap_filling":                          settingsBool(cfg, settingGapFilling, true),
		"gap_deep_interval_hours":              settingsParseInt(cfg, settingGapDeepIntervalHours, 6),
		"gap_deep_max_per_cycle":               settingsParseUint(cfg, settingGapDeepMaxPerCycle, 5),
		"gap_last_resort":                      settingsBool(cfg, settingGapLastResort, true),
		"torrent_sched_enabled":                settingsOr(cfg, settingTorrentSchedEnabled, "false"),
		"torrent_speed_auto":                   settingsOr(cfg, settingTorrentSpeedAuto, "false"),
		"torrent_speed_mode":                   speedModeOf(cfg),
		"torrent_auto_latency_guard":           settingsOr(cfg, settingTorrentAutoLatencyGuard, "true"),
		"torrent_auto_latency_source":          settingsOr(cfg, settingTorrentAutoLatencySource, "both"),
		"torrent_auto_latency_target":          settingsOr(cfg, settingTorrentAutoLatencyTarget, ""),
		"torrent_line_max_down_kib":            settingsOr(cfg, settingTorrentLineMaxDownKib, "0"),
		"torrent_line_max_up_kib":              settingsOr(cfg, settingTorrentLineMaxUpKib, "0"),
		"torrent_sequential":                   settingsOr(cfg, settingTorrentSequential, "false"),
		"torrent_first_last":                   settingsOr(cfg, settingTorrentFirstLast, "false"),
		"torrent_sched_start":                  settingsOr(cfg, settingTorrentSchedStart, "23:00"),
		"torrent_sched_end":                    settingsOr(cfg, settingTorrentSchedEnd, "08:00"),
		"torrent_sched_days":                   settingsOr(cfg, settingTorrentSchedDays, ""),
		"torrent_sched_dl_limit":               settingsOr(cfg, settingTorrentSchedDlLimit, "0"),
		"torrent_sched_ul_limit":               settingsOr(cfg, settingTorrentSchedUlLimit, "0"),
		"torrent_sched_week":                   settingsOr(cfg, settingTorrentSchedWeek, ""),
		"torrent_temp_dl_limit":                settingsOr(cfg, "torrent_temp_dl_limit", "0"),
		"torrent_temp_ul_limit":                settingsOr(cfg, "torrent_temp_ul_limit", "0"),
		"torrent_temp_limit_enabled":           settingsOr(cfg, "torrent_temp_limit_enabled", "0"),
		"torrent_temp_limit_until":             settingsOr(cfg, "torrent_temp_limit_until", "0"),
		"torrent_temp_auto":                    settingsOr(cfg, "torrent_temp_auto", "0"),
		"score_settings":                       scoreSettings,
		"flaresolverr_configured":              cfg.FlaresolverrURL != nil,
		"tmdb_configured":                      cfg.TmdbAPIKey != nil,
		"jellyfin_configured":                  settingsNonEmpty(cfg, "jellyfin_url") && settingsNonEmpty(cfg, "jellyfin_api_key"),
		"jellyfin_url":                         settingsOr(cfg, "jellyfin_url", ""),
		"plex_configured":                      settingsNonEmpty(cfg, "plex_url") && settingsNonEmpty(cfg, "plex_token"),
		"plex_url":                             settingsOr(cfg, "plex_url", ""),
		"tmdb_language":                        cfg.TmdbLanguage(),
		"default_language":                     cfg.DefaultLanguage(),
		"tvdb_configured":                      tvdbKey != nil,
		"tvdb_pin":                             cfg.TvdbPin(),
		"tvdb_language":                        cfg.TvdbLanguage(),
		"simkl_configured":                     settingsOr(cfg, "simkl_client_id", "") != "",
		"simkl_authenticated":                  settingsOr(cfg, "simkl_access_token", "") != "",
		"mdblist_configured":                   settingsOr(cfg, mdblistAPIKeyKey, "") != "",
		"backup_send_telegram":                 settingsBool(cfg, "backup_send_telegram", false),
		"notify_telegram":                      cfg.NotifyTelegram,
		"notify_email":                         cfg.NotifyEmail,
		"telegram_configured":                  cfg.TelegramBotToken != nil && cfg.TelegramChatID != nil,
		"telegram_chat_id":                     cfg.TelegramChatID,
		"email_smtp":                           cfg.EmailSMTP,
		"email_from":                           cfg.EmailFrom,
		"email_to":                             cfg.EmailTo,
		"email_password_configured":            cfg.EmailPassword != nil,
		"webhook_configured":                   cfg.NotifyWebhookURL != nil,
		"notify_webhook_url":                   cfg.NotifyWebhookURL,
		"notify_webhook_format":                cfg.NotifyWebhookFormat,
		"notify_webhook_token_configured":      cfg.NotifyWebhookToken != nil,
		"notify_webhook_user":                  cfg.NotifyWebhookUser,
		"backup_retention":                     settingsOr(cfg, "backup_retention", "5"),
		"backup_cloud_dir":                     settingsOr(cfg, "backup_cloud_dir", ""),
		"min_free_space_gb":                    settingsOr(cfg, settingMinFreeSpaceGb, "0"),
		"trash_retention_days":                 settingsOr(cfg, settingTrashRetentionDays, "0"),
		"archive_cleanup_enabled":              settingsOr(cfg, settingArchiveCleanupEnabled, "false"),
		"archive_max_age_days":                 settingsOr(cfg, settingArchiveMaxAgeDays, "0"),
		"archive_keep_min":                     settingsOr(cfg, settingArchiveKeepMin, "0"),
		"stop_on_old_page_threshold":           settingsOr(cfg, settingStopOnOldPageThreshold, "3"),
		"debug_enabled":                        settingsOr(cfg, settingDebugEnabled, "false"),
		"move_episodes":                        settingsOr(cfg, settingMoveEpisodes, "false"),
		"auth_enabled":                         settingsOr(cfg, settingAuthEnabled, "false"),
		"auth_local_bypass":                    settingsOr(cfg, settingAuthLocalBypass, "true"),
		"auth_username":                        settingsOr(cfg, settingAuthUsername, "admin"),
		"auth_password_configured":             settingsNonEmpty(cfg, settingAuthPassword),
		"auth_api_key_configured":              settingsNonEmpty(cfg, settingAuthApiKey),
		"hardlink_seeding":                     settingsOr(cfg, settingHardlinkSeeding, "true"),
		"pack_inspection":                      settingsOr(cfg, settingPackInspection, "false"),
		"pack_inspection_prioritize":           settingsOr(cfg, settingPackInspectionPrioritize, "false"),
		"rename_verify_interval":               settingsOr(cfg, settingRenameVerifyInterval, "6"),
		"cleanup_min_score_diff":               cfg.CleanupMinScoreDiff,
		"upgrade_min_score_diff":               cfg.UpgradeMinScoreDiff,
		"upgrade_until_score":                  cfg.UpgradeUntilScore,
		"delay_torrent_minutes":                settingsOr(cfg, settingDelayTorrentMinutes, "0"),
		"delay_movies_minutes":                 settingsOr(cfg, settingDelayMoviesMinutes, "0"),
		"delay_bypass_score":                   settingsOr(cfg, settingDelayBypassScore, "0"),
		"housekeeping_enabled":                 settingsOr(cfg, settingHousekeepingEnabled, "true"),
		"housekeeping_interval_hours":          settingsOr(cfg, settingHousekeepingIntervalHours, "24"),
		"housekeeping_retain_cycles":           settingsOr(cfg, settingHousekeepingRetainCycles, "200"),
		"housekeeping_error_age_days":          settingsOr(cfg, settingHousekeepingErrorAgeDays, "7"),
		"housekeeping_seen_days":               settingsOr(cfg, settingHousekeepingSeenDays, "30"),
		"housekeeping_gap_log_days":            settingsOr(cfg, settingHousekeepingGapLogDays, "30"),
		"housekeeping_upgrade_backup_days":     settingsOr(cfg, settingHousekeepingUpgradeBackupDays, "30"),
		"housekeeping_history_days":            settingsOr(cfg, settingHousekeepingHistoryDays, "0"),
		"media_info_backfill_enabled":          settingsOr(cfg, settingMediaInfoBackfillEnabled, "true"),
		"media_info_backfill_interval_minutes": settingsOr(cfg, settingMediaInfoBackfillIntervalMinutes, "60"),
		"media_info_backfill_batch":            settingsOr(cfg, settingMediaInfoBackfillBatch, "10"),
		"temp_orphan_cleanup_enabled":          settingsOr(cfg, settingTempOrphanCleanupEnabled, "true"),
		"temp_orphan_min_age_days":             settingsOr(cfg, settingTempOrphanMinAgeDays, "7"),
		"feed_max_pages":                       strconv.Itoa(cfg.FeedMaxPages()),
		"cleanup_upgrades":                     cfg.CleanupUpgrades,
		"cleanup_action":                       cfg.CleanupAction,
		"auto_remove_completed":                cfg.Transfer.AutoRemoveCompleted,
		"rename_format":                        cfg.RenameFormat,
		"rename_template":                      cfg.RenameTemplate,
		"rename_movie_template":                cfg.RenameMovieTemplate,
		"rename_episodes":                      cfg.RenameEpisodes,
		// Torrent backend selection and its per-backend settings. The
		// qBittorrent password is never echoed: only its presence is reported.
		"torrent_backend":                  settingsOr(cfg, settingTorrentBackend, DefaultTorrentBackend),
		"qbittorrent_url":                  settingsOr(cfg, settingQbittorrentUrl, defaultManagedQbittorrentURL),
		"qbittorrent_username":             settingsOr(cfg, settingQbittorrentUsername, defaultQbittorrentUsername),
		"qbittorrent_category":             settingsOr(cfg, settingQbittorrentCategory, ""),
		"qbittorrent_tag":                  settingsOr(cfg, settingQbittorrentTag, ""),
		"qbittorrent_request_timeout_secs": settingsOr(cfg, settingQbittorrentRequestTimeoutSecs, "15"),
		"qbittorrent_poll_interval_ms":     settingsOr(cfg, settingQbittorrentPollIntervalMs, "1500"),
		"qbittorrent_path_mappings":        settingsOr(cfg, settingQbittorrentPathMappings, ""),
		"qbittorrent_managed":              settingsBoolString(cfg, settingQbittorrentManaged, false),
		"qbittorrent_managed_binary":       qbittorrentManagedBinary(cfg),
		"qbittorrent_password_configured":  settingsNonEmpty(cfg, settingQbittorrentPassword),
		"paths":                            paths,
		"transfer": map[string]any{
			"download_limit_kib": cfg.Transfer.DownloadLimitKib,
			"upload_limit_kib":   cfg.Transfer.UploadLimitKib,
		},
	})
}

// SaveConfigRoot accepts a full library configuration and delegates to the
// library saver, mirroring `save_config_root`.
func SaveConfigRoot(w http.ResponseWriter, r *http.Request, s *AppState) {
	SaveLibraryHandler(w, r, s)
}

// TagDirRules returns the configured tag directory rules.
func TagDirRules(w http.ResponseWriter, r *http.Request, s *AppState) {
	cfg := LatestConfig(s)
	rules := []TagDirRule{}
	if value, ok := cfg.Settings["tag_dir_rules"]; ok {
		parsed := []TagDirRule{}
		if err := json.Unmarshal([]byte(value), &parsed); err == nil {
			rules = parsed
		}
	}
	jsonResponse(w, map[string]any{"ok": true, "items": rules})
}

// SaveTagDirRules replaces the tag directory rules.
func SaveTagDirRules(w http.ResponseWriter, r *http.Request, s *AppState) {
	rules := []TagDirRule{}
	if err := decodeJSON(r, &rules); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(rules) > 100 {
		jsonError(w, http.StatusBadRequest, "invalid tag directory rules")
		return
	}
	for _, rule := range rules {
		if strings.TrimSpace(rule.Tag) == "" ||
			strings.TrimSpace(rule.FinalDir) == "" ||
			len(rule.Tag) > 128 ||
			len(rule.FinalDir) > 4096 ||
			len(rule.TempDir) > 4096 {
			jsonError(w, http.StatusBadRequest, "invalid tag directory rules")
			return
		}
	}
	payload, err := json.Marshal(rules)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := saveConfigSetting(s.cfg.DataDir, "tag_dir_rules", string(payload)); err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonResponse(w, map[string]any{"ok": true, "items": rules})
}
