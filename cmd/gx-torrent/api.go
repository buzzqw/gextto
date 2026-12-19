package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/buzzqw/gextto/internal/webui/assets"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

const maxTorrentFile = 32 << 20

func (d *Daemon) routes() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/v1/health", d.handleHealth)
	api.HandleFunc("GET /api/v1/stats", d.handleStats)
	api.HandleFunc("GET /api/v1/dht", d.handleDHT)
	api.HandleFunc("GET /api/v1/stats/history", d.handleStatsHistory)
	api.HandleFunc("GET /api/v1/portcheck", d.handlePortCheck)
	api.HandleFunc("GET /api/v1/scrape", d.handleScrapeHash)
	api.HandleFunc("GET /api/v1/torrents", d.handleList)
	api.HandleFunc("GET /api/v1/torrents/{hash}", d.handleGetTorrent)
	api.HandleFunc("POST /api/v1/add", d.handleAdd)
	api.HandleFunc("POST /api/v1/add-file", d.handleAddFile)
	api.HandleFunc("DELETE /api/v1/torrents/{hash}", d.handleRemove)
	api.HandleFunc("GET /api/v1/torrents/{hash}/{what}", d.handleInspect)
	api.HandleFunc("POST /api/v1/torrents/{hash}/{action}", d.handleAction)
	api.HandleFunc("POST /api/v1/pins/clear", d.handleClearPins)
	api.HandleFunc("POST /api/v1/ipfilter", d.handleIPFilter)
	api.HandleFunc("GET /api/v1/config", d.handleGetConfig)
	api.HandleFunc("POST /api/v1/config", d.handleSetConfig)
	api.HandleFunc("POST /api/v1/create-torrent", d.handleCreateTorrent)
	api.HandleFunc("GET /api/v1/dht-feed", d.handleDHTFeed)
	api.HandleFunc("POST /api/v1/dht-feed/publish", d.handlePublishDHTFeed)
	api.HandleFunc("GET /api/v1/metrics", d.handleMetrics)
	api.HandleFunc("GET /api/v1/events", d.handleAPIEvents)

	root := http.NewServeMux()
	// The API keeps the token middleware; the read-only page below is served
	// outside it (handleUI checks the token itself) so a browser can open
	// http://127.0.0.1:8890/ without sending a custom header.
	root.Handle("/api/", d.authenticate(api))
	root.HandleFunc("GET /{$}", d.handleUI)
	root.HandleFunc("GET /favicon.ico", handleFavicon)
	root.HandleFunc("POST /ui/webui-install", d.handleUIWebUIInstall)
	// The shared stylesheet and script are public like the icon: the sign-in
	// and setup pages need them before any session exists.
	root.HandleFunc("GET /assets/theme.css", handleStaticAsset("text/css; charset=utf-8", assets.ThemeCSS))
	root.HandleFunc("GET /assets/common.js", handleStaticAsset("text/javascript; charset=utf-8", assets.CommonJS))
	root.HandleFunc("GET /assets/icons.svg", handleStaticAsset("image/svg+xml", assets.IconsSVG))
	root.HandleFunc("GET /manifest.webmanifest", handleStaticAsset("application/manifest+json", assets.Manifest))
	root.HandleFunc("GET /sw.js", handleStaticAsset("text/javascript; charset=utf-8", assets.ServiceWorker))
	root.HandleFunc("GET /ui", d.handleUI)
	root.HandleFunc("GET /ui/live", d.handleUILive)
	root.HandleFunc("GET /ui/rows", d.handleUIRows)
	root.HandleFunc("GET /ui/cookie-domains", d.handleUICookieDomains)
	root.HandleFunc("GET /ui/uiprefs", d.handleUIGetPrefs)
	root.HandleFunc("POST /ui/uiprefs", d.handleUIPostPrefs)
	root.HandleFunc("GET /ui/events", d.handleUIEvents)
	root.HandleFunc("GET /ui/detail", d.handleUIDetail)
	root.HandleFunc("GET /ui/gextto-log", d.handleUIGexttoLog)
	root.HandleFunc("GET /ui/log", d.handleUILog)
	root.HandleFunc("GET /ui/search", d.handleUISearch)
	root.HandleFunc("GET /ui/feeds", d.handleUIFeeds)
	root.HandleFunc("POST /ui/feeds/poll", d.handleUIFeedPoll)
	root.HandleFunc("POST /ui/dht-feed/publish", d.handleUIPublishDHTFeed)
	root.HandleFunc("GET /ui/feed-items", d.handleUIFeedItems)
	root.HandleFunc("GET /ui/rss", d.handleUIRss)
	root.HandleFunc("POST /ui/rss-config", d.handleUIRssConfig)
	root.HandleFunc("GET /ui/rss-export", d.handleUIRssExport)
	root.HandleFunc("POST /ui/notify-test", d.handleUINotifyTest)
	root.HandleFunc("POST /ui/rss-settings", d.handleUIRssSettings)
	root.HandleFunc("POST /ui/rss-flaresolverr-test", d.handleUIRssFlareTest)
	root.HandleFunc("GET /ui/archive", d.handleUIArchive)
	root.HandleFunc("GET /ui/archive/items", d.handleUIArchiveItems)
	root.HandleFunc("POST /ui/archive/add", d.handleUIArchiveAdd)
	root.HandleFunc("POST /ui/archive/delete", d.handleUIArchiveDelete)
	root.HandleFunc("POST /ui/archive/maintenance", d.handleUIArchiveMaintenance)
	root.HandleFunc("GET /ui/wanted", d.handleUIWanted)
	root.HandleFunc("POST /ui/wanted", d.handleUIWanted)
	root.HandleFunc("POST /ui/wanted-poll", d.handleUIWantedPoll)
	root.HandleFunc("GET /ui/wanted-episodes", d.handleUIWantedEpisodes)
	root.HandleFunc("POST /ui/wanted-episodes", d.handleUIWantedEpisodes)
	root.HandleFunc("GET /ui/wanted-search", d.handleUIWantedSearch)
	root.HandleFunc("GET /ui/wanted-preview", d.handleUIWantedPreview)
	root.HandleFunc("POST /ui/wanted-grab", d.handleUIWantedGrab)
	root.HandleFunc("GET /ui/wanted-calendar.ics", d.handleUIWantedCalendar)
	root.HandleFunc("POST /ui/wanted-calendar-key", d.handleUIWantedCalendarKey)
	root.HandleFunc("POST /ui/rules-notice", d.handleUIRulesNotice)
	root.HandleFunc("GET /ui/rss-suggest", d.handleUIRssSuggest)
	root.HandleFunc("GET /ui/settings", d.handleUISettings)
	root.HandleFunc("POST /ui/settings", d.handleUISettings)
	root.HandleFunc("POST /ui/lang", d.handleUILang)
	root.HandleFunc("GET /ui/stats", d.handleUIStats)
	root.HandleFunc("GET /ui/portcheck", d.handleUIPortCheck)
	root.HandleFunc("GET /ui/stream", d.handleUIStream)
	root.HandleFunc("GET /ui/dhtscrape", d.handleUIDhtScrape)
	root.HandleFunc("GET /ui/magnet", d.handleUIMagnet)
	root.HandleFunc("GET /ui/login", d.handleUILogin)
	root.HandleFunc("POST /ui/login", d.handleUILogin)
	root.HandleFunc("POST /ui/logout", d.handleUILogout)
	root.HandleFunc("GET /ui/setup", d.handleUISetup)
	root.HandleFunc("POST /ui/setup", d.handleUISetup)
	root.HandleFunc("GET "+uiBrowsePath, d.handleUIBrowseDir)
	root.HandleFunc("POST /ui/rss-indexer", d.handleUIRssIndexer)
	root.HandleFunc("POST /ui/rss-indexer-test", d.handleUIRssIndexerTest)
	root.HandleFunc("POST /ui/rss-feed", d.handleUIRssFeed)
	root.HandleFunc("POST /ui/rss-rule", d.handleUIRssRule)
	root.HandleFunc("POST /ui/rss-rule-preview", d.handleUIRssRulePreview)
	root.HandleFunc("GET /ui/torrent-file", d.handleUITorrentFile)
	root.HandleFunc("POST /ui/action", d.handleUIAction)
	root.HandleFunc("POST /ui/bulk", d.handleUIBulk)
	root.HandleFunc("POST /ui/bulk-limits", d.handleUIBulkLimits)
	root.HandleFunc("POST /ui/bulk-move", d.handleUIBulkMove)
	root.HandleFunc("POST /ui/global-limits", d.handleUIGlobalLimits)
	root.HandleFunc("POST /ui/peers", d.handleUIPeers)
	root.HandleFunc("POST /ui/remove", d.handleUIRemove)
	root.HandleFunc("POST /ui/rename", d.handleUIRename)
	root.HandleFunc("POST /ui/rename-file", d.handleUIRenameFile)
	root.HandleFunc("POST /ui/rename-folder", d.handleUIRenameFolder)
	root.HandleFunc("POST /ui/alt-speed", d.handleUIAltSpeed)
	root.HandleFunc("POST /ui/add", d.handleUIAdd)
	root.HandleFunc("POST /ui/add-preview", d.handleUIAddPreview)
	root.HandleFunc("POST /ui/add-file", d.handleUIAddFile)
	root.HandleFunc("POST /ui/ipfilter", d.handleUIIPFilter)
	root.HandleFunc("POST /ui/optimize", d.handleUIOptimize)
	root.HandleFunc("POST /ui/update", d.handleUIUpdate)
	root.HandleFunc("POST /ui/update-notes", d.handleUIUpdateNotes)
	root.HandleFunc("POST /ui/file-priority", d.handleUIFilePriority)
	root.HandleFunc("POST /ui/trackers", d.handleUITrackers)
	root.HandleFunc("POST /ui/create-torrent", d.handleUICreateTorrent)
	root.HandleFunc("POST /ui/webseeds", d.handleUIWebSeeds)
	root.HandleFunc("POST /ui/seed-limits", d.handleUISeedLimits)
	root.HandleFunc("POST /ui/peer-options", d.handleUIPeerOptions)
	root.HandleFunc("POST /ui/super-seeding", d.handleUISuperSeeding)
	root.HandleFunc("POST /ui/move", d.handleUIMove)
	root.HandleFunc("POST /ui/pin", d.handleUIPin)
	root.HandleFunc("POST /ui/category", d.handleUICategory)
	root.HandleFunc("POST /ui/category-manage", d.handleUICategoryManage)
	root.HandleFunc("POST /ui/quality-profile", d.handleUIQualityProfile)
	if d.opts.Mode == ModeStandalone {
		// The qBittorrent-compatible API lets *arr and the mobile apps drive
		// the standalone daemon; managed mode is driven by Gextto only.
		root.Handle("/api/v2/", d.routesQbit())
	}
	return denyFraming(d.standaloneGuard(d.altWebUIFallback(root)))
}

// denyFraming wraps the whole daemon handler, outside the standalone checks and
// the alternative interface fallback, so every response carries the policy:
// HTML, fragments, API errors, redirects and static assets included.
func denyFraming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// authenticate requires the shared token on every request when one is set. In
// standalone mode there is usually no token: the page password is then the
// guard for /api/v1 too, with the same criteria as the page (no password set,
// LAN bypass, or a session cookie), so a password-protected daemon does not
// leave its whole v1 API open to anyone reaching the port.
func (d *Daemon) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		markAPISeen()
		if d.opts.Token != "" {
			given := r.Header.Get("X-Gx-Token")
			if given == "" {
				given = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			}
			if subtle.ConstantTimeCompare([]byte(given), []byte(d.opts.Token)) != 1 {
				writeError(w, http.StatusUnauthorized, errors.New("missing or wrong token"))
				return
			}
		} else if d.opts.Mode == ModeStandalone && !d.standaloneAPIAllowed(r) {
			writeError(w, http.StatusUnauthorized, errors.New("authentication required"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func writeResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, err)
	default:
		writeError(w, http.StatusConflict, err)
	}
}

func formBool(r *http.Request, key string) bool {
	switch strings.ToLower(strings.TrimSpace(r.FormValue(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func formFloat(r *http.Request, key string, fallback float64) float64 {
	if value, ok := parseFiniteFloat(r.FormValue(key)); ok {
		return value
	}
	return fallback
}

// parseFiniteFloat reads a decimal number and refuses NaN and the infinities,
// which strconv accepts: a non-finite ratio cannot be written to the state
// file (JSON has no spelling for it), so letting one in would make every later
// save fail, not just the one that carried it.
func parseFiniteFloat(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func formInt(r *http.Request, key string, fallback int64) int64 {
	if value, err := strconv.ParseInt(strings.TrimSpace(r.FormValue(key)), 10, 64); err == nil {
		return value
	}
	return fallback
}

// splitFormList splits a list form field into its items: one per comma, pipe or
// line break, trimmed and without empty entries. Pages and both APIs use it for
// "tags", "peers", "plugins" and the like.
func splitFormList(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == '|' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if field = strings.TrimSpace(field); field != "" {
			out = append(out, field)
		}
	}
	return out
}

// errNotATorrent reports a URL that answered with neither a .torrent file nor
// a magnet link.
var errNotATorrent = errors.New("the URL contains neither a .torrent file nor a magnet link")

// maxTorrentRedirects bounds the redirect chain of a download link: trackers
// use two or three hops (a login, a mirror), never ten.
const maxTorrentRedirects = 10

// magnetIn returns raw when it is a magnet link, "" otherwise. The check is on
// the scheme only, so the tracker list and the display name survive untouched.
func magnetIn(raw string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "magnet:") {
		return strings.TrimSpace(raw)
	}
	return ""
}

// urlScheme names the scheme of raw for an error message ("unknown" when it
// cannot be parsed), so a refused redirect says what it was.
func urlScheme(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" {
		return "unknown"
	}
	return parsed.Scheme
}

// fetchTorrentSource downloads a torrent source from an http(s) URL and says
// which of the three shapes the indexer handed out: the .torrent bytes, a
// magnet link as the body, or a redirect to a magnet instead of a file.
//
// The redirect has to be read here: with the stock redirect policy Go tries to
// request the magnet as if it were HTTP and fails with `unsupported protocol
// scheme "magnet"`, losing the release. The RSS auto-download, the compatible
// API and the page all come through this one function, so they cannot disagree
// about which shapes are understood.
func (d *Daemon) fetchTorrentSource(rawURL string) (data []byte, magnet string, err error) {
	return d.fetchTorrentSourceVia(rawURL, torrent.HTTPTransport())
}

// fetchFeedTorrentSource downloads a .torrent link that came from a feed, an
// indexer search or the feed archive. Unlike a link the operator pasted, its
// target is chosen by a remote server: it may reach a private address only
// when its host is one of the configured feeds or indexers (a Jackett or
// Prowlarr on the LAN hands out links to itself) or when the operator allowed
// private web sources. Any other link is fetched through a transport that
// refuses non-public addresses at dial time.
func (d *Daemon) fetchFeedTorrentSource(rawURL string) (data []byte, magnet string, err error) {
	if d.opts.Network.WebSourcesAllowPrivate {
		// The operator allowed private web sources outright.
		return d.fetchTorrentSource(rawURL)
	}
	if d.trustedSourceHost(rawURL) {
		// Only hops back to the trusted host itself may use the trusted
		// transport: a redirect from a configured indexer to any other
		// host (a metadata service, a LAN page) must pass the same
		// public-address dial guard as an untrusted link, or the trusted
		// path would be a way around it.
		return d.fetchTorrentSourceVia(rawURL, d.trustedHostTransport(rawURL))
	}
	return d.fetchTorrentSourceVia(rawURL, torrent.PublicHTTPTransport())
}

// trustedHostTransport returns a transport that reaches rawURL's own host
// through the trusted transport and every other host through the public one
// (which refuses private addresses at dial time).
func (d *Daemon) trustedHostTransport(rawURL string) http.RoundTripper {
	target, err := url.Parse(strings.TrimSpace(rawURL))
	trustedHost := ""
	if err == nil {
		trustedHost = target.Host
	}
	return &scopedHostTransport{
		trustedHost: trustedHost,
		trusted:     torrent.HTTPTransport(),
		public:      torrent.PublicHTTPTransport(),
	}
}

// scopedHostTransport sends requests to one host through one transport and
// everything else through another, decided per request: a redirect chain
// re-enters RoundTrip for each hop, so each hop gets the guard its host
// earns.
type scopedHostTransport struct {
	trustedHost string
	trusted     http.RoundTripper
	public      http.RoundTripper
}

func (t *scopedHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.trustedHost != "" && strings.EqualFold(req.URL.Host, t.trustedHost) {
		return t.trusted.RoundTrip(req)
	}
	return t.public.RoundTrip(req)
}

// trustedSourceHost reports whether rawURL is on the host (and port) of a
// configured feed or indexer.
func (d *Daemon) trustedSourceHost(rawURL string) bool {
	target, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || target.Host == "" {
		return false
	}
	same := func(raw string) bool {
		u, err := url.Parse(strings.TrimSpace(raw))
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, target.Host)
	}
	for _, f := range d.feeds() {
		if same(f.URL) {
			return true
		}
	}
	for _, ix := range d.indexers() {
		if same(ix.URL) {
			return true
		}
	}
	return false
}

func (d *Daemon) fetchTorrentSourceVia(rawURL string, transport http.RoundTripper) (data []byte, magnet string, err error) {
	client := outboundClientWithJar(60*time.Second, d.cookieJar())
	client.Transport = transport
	var redirectedTo string
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if scheme := strings.ToLower(req.URL.Scheme); scheme != "http" && scheme != "https" {
			// Not fetchable over HTTP: stop the chain and look at it below. Only
			// a magnet is a torrent source; anything else is refused, so a
			// redirect cannot talk us into treating a file: or ftp: target as
			// the release.
			redirectedTo = req.URL.String()
			return http.ErrUseLastResponse
		}
		if len(via) >= maxTorrentRedirects {
			return fmt.Errorf("stopped after %d redirects", maxTorrentRedirects)
		}
		return nil
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		if atMagnet := magnetIn(redirectedTo); atMagnet != "" {
			return nil, atMagnet, nil
		}
		return nil, "", err
	}
	defer resp.Body.Close()
	if redirectedTo != "" {
		if atMagnet := magnetIn(redirectedTo); atMagnet != "" {
			return nil, atMagnet, nil
		}
		return nil, "", fmt.Errorf("%w: it redirects to a %s URL", errNotATorrent, urlScheme(redirectedTo))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("torrent URL returned %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxTorrentFile))
	if err != nil {
		return nil, "", err
	}
	if trimmed := strings.TrimSpace(string(data)); strings.HasPrefix(strings.ToLower(trimmed), "magnet:") {
		return nil, trimmed, nil
	}
	// A .torrent is a bencoded dictionary: it starts with 'd'. Anything else
	// (an HTML page, a login form, an empty body) is not a torrent.
	if len(data) == 0 || data[0] != 'd' {
		return nil, "", errNotATorrent
	}
	return data, "", nil
}

// addRequestFromForm builds the options shared by the add endpoints (API and
// UI, magnet/URL and file): one place for the parameter names so the forms
// cannot drift apart. Callers set Magnet or TorrentData on top.
func addRequestFromForm(r *http.Request) addRequest {
	req := addRequest{
		Destination:    r.FormValue("destination"),
		Paused:         formBool(r, "paused"),
		QueueTop:       formBool(r, "top"),
		StopAtMetadata: formBool(r, "stop_at_metadata"),
		Sequential:     formBool(r, "sequential"),
		FirstLast:      formBool(r, "first_last"),
		SuperSeeding:   formBool(r, "super_seeding"),
		SeedMode:       formBool(r, "seed_mode"),
		SeedRatio:      formFloat(r, "seed_ratio", -1),
		SeedDays:       formInt(r, "seed_days", -1),
		Category:       strings.TrimSpace(r.FormValue("category")),
		Tags:           splitFormList(r.FormValue("tags")),
		// content_layout: Original, Subfolder or NoSubfolder (qBittorrent);
		// empty = Original through the API, the settings default from the page.
		ContentLayout: strings.TrimSpace(r.FormValue("content_layout")),
	}
	// Per-torrent limits (KiB/s): empty = inherit the global limit,
	// 0 = unlimited. formInt cannot tell "empty" from 0, so read raw.
	if raw := strings.TrimSpace(r.FormValue("download_limit")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			req.DownloadLimitKib = &v
		}
	}
	if raw := strings.TrimSpace(r.FormValue("upload_limit")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			req.UploadLimitKib = &v
		}
	}
	// Automatic management is opt-in per add: the checkbox sends auto_tmm=1
	// only when ticked, otherwise the global default applies.
	if _, ok := r.Form["auto_tmm"]; ok {
		req.AutoTMM, req.AutoTMMSet = formBool(r, "auto_tmm"), true
	}
	// File selection from the add dialog: one priority per real file, in
	// metadata order (0 = skip, 4 = normal). A malformed value is ignored
	// whole, rather than applying half a selection.
	if raw := strings.TrimSpace(r.FormValue("file_priorities")); raw != "" {
		priorities := make([]int, 0, 8)
		valid := true
		for _, part := range strings.Split(raw, ",") {
			v, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || v < 0 || v > 7 {
				valid = false
				break
			}
			priorities = append(priorities, v)
		}
		if valid && len(priorities) > 0 {
			req.FilePriorities = priorities
		}
	}
	return req
}

// dhtScrapeWindow is how long a DHT scrape collects answers. The scrape walks
// to the nodes that store the swarm in about two seconds; three leave room for
// a slow hop and keep Gextto's Archive column and queue check quick.
const dhtScrapeWindow = 3 * time.Second

// handleScrapeHash asks the DHT how many peers an info hash has, for a torrent
// the session does not hold: Gextto uses it before a release takes a slot, so a
// release whose seeder count the indexer left unknown starts on a real number.
func (d *Daemon) handleScrapeHash(w http.ResponseWriter, r *http.Request) {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hash")))
	decoded, err := hex.DecodeString(raw)
	if err != nil || len(decoded) != 20 {
		writeError(w, http.StatusBadRequest, errors.New("hash must be a 40-character hexadecimal info hash"))
		return
	}
	var ih [20]byte
	copy(ih[:], decoded)
	d.mu.Lock()
	session := d.session
	d.mu.Unlock()
	if session == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("the torrent session is not open"))
		return
	}
	seeders, peers, err := session.DHTScrape(ih, dhtScrapeWindow)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"seeders": int(seeders), "peers": int(peers)})
}

func (d *Daemon) handleHealth(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	ok := d.session != nil
	count := len(d.state.Torrents)
	d.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "version": displayVersion(), "build": constants.GxTorrentBuild, "torrents": count,
		"pid": os.Getpid(), "mode": string(d.opts.Mode), "fingerprint": d.opts.Fingerprint, "data_dir": d.opts.DataDir})
}

func (d *Daemon) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, d.stats())
}

// handleStatsHistory answers the Statistics page's graph: the speed samples of
// one range, with their peaks.
func (d *Daemon) handleStatsHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, d.rateHist.snapshot(strings.TrimSpace(r.URL.Query().Get("range"))))
}

// handlePortCheck is the eMule-style "test ports": is the daemon listening and
// does the router actually forward the peer port?
func (d *Daemon) handlePortCheck(w http.ResponseWriter, r *http.Request) {
	targetPort := 0
	if p := strings.TrimSpace(r.URL.Query().Get("port")); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 {
			targetPort = n
		}
	}
	writeJSON(w, http.StatusOK, d.checkPort(targetPort))
}

func (d *Daemon) checkPort(targetPort int) portCheck {
	var pc portCheck
	switch {
	case targetPort > 0 && d.mapper != nil:
		pc = d.mapper.checkPort(targetPort)
	case targetPort > 0:
		tmp := newPortMapper(targetPort, true, true)
		pc = tmp.checkPort(targetPort)
	case d.mapper != nil:
		pc = d.mapper.check()
	}
	// Only the real peer port has a DHT counterpart: a wizard test of a
	// different port has no socket behind it.
	if targetPort == 0 && d.session != nil {
		dht := d.session.Stats().DHTStats
		if rp := dht["reflected_port"]; rp > 0 {
			pc.ReflectedPort = int(rp)
		}
		switch dht["nat_mapping"] {
		case 1:
			pc.NATMapping = "cone"
		case 2:
			pc.NATMapping = "symmetric"
		}
	}
	return pc
}

func (d *Daemon) handleList(w http.ResponseWriter, r *http.Request) {
	// Serve the published snapshot: the read path never touches a torrent run
	// loop, so a torrent blocked on a slow network mount cannot make the API
	// time out and look like a dead daemon to Gextto.
	//
	// The optional ?limit= / ?offset= page the list so a caller with many
	// torrents does not serialize them all; without the parameters the response
	// is unchanged.
	q := r.URL.Query()
	views := d.snapshotViews()
	views = pageSlice(views, q.Get("limit"), q.Get("offset"))
	writeJSON(w, http.StatusOK, views)
}

// handleGetTorrent returns a single torrent's published view (cheap polling of
// one torrent). Additive to the v1 API: the list and the {hash}/{what}
// resources are unchanged.
func (d *Daemon) handleGetTorrent(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToLower(strings.TrimSpace(r.PathValue("hash")))
	for _, v := range d.snapshotViews() {
		if strings.ToLower(v.Hash) == hash {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	writeError(w, http.StatusNotFound, errNotFound)
}

// pageSlice applies the optional limit/offset query parameters to a list. A
// negative offset counts from the end, like qBittorrent. Without parameters the
// list is returned unchanged.
func pageSlice[T any](list []T, limitRaw, offsetRaw string) []T {
	if offsetRaw = strings.TrimSpace(offsetRaw); offsetRaw != "" {
		if offset, err := strconv.Atoi(offsetRaw); err == nil && offset != 0 {
			if offset < 0 {
				offset = len(list) + offset
			}
			if offset < 0 {
				offset = 0
			}
			if offset > len(list) {
				offset = len(list)
			}
			list = list[offset:]
		}
	}
	if limitRaw = strings.TrimSpace(limitRaw); limitRaw != "" {
		if limit, err := strconv.Atoi(limitRaw); err == nil && limit >= 0 && limit < len(list) {
			list = list[:limit]
		}
	}
	return list
}

func (d *Daemon) handleAdd(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.FormValue("magnet"))
	if source == "" {
		writeError(w, http.StatusBadRequest, errors.New("missing magnet"))
		return
	}
	req := addRequestFromForm(r)
	// A .torrent URL that redirects to a magnet goes through the same reader as
	// the page and the qBittorrent-compatible API: indexarr and Jackett answer
	// `302 Location: magnet:…` for a source that only has a magnet, and the
	// engine would follow it with a plain HTTP client and fail with
	// `unsupported protocol scheme "magnet"`.
	switch lower := strings.ToLower(source); {
	case strings.HasPrefix(lower, "magnet:"):
		req.Magnet = source
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		data, magnet, err := d.fetchTorrentSource(source)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if magnet != "" {
			req.Magnet = magnet
		} else {
			req.TorrentData = data
		}
	default:
		writeError(w, http.StatusBadRequest, fmt.Errorf("not a magnet link or a .torrent URL: %q", source))
		return
	}
	hash, existing, err := d.add(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "existing": existing})
}

func (d *Daemon) handleAddFile(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTorrentFile+1<<20)
	if err := r.ParseMultipartForm(maxTorrentFile); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	file, _, err := r.FormFile("torrent")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxTorrentFile))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req := addRequestFromForm(r)
	req.TorrentData = data
	hash, existing, err := d.add(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "existing": existing})
}

func (d *Daemon) handleRemove(w http.ResponseWriter, r *http.Request) {
	writeResult(w, d.remove(r.PathValue("hash"), formBool(r, "delete_files")))
}

func (d *Daemon) handleClearPins(w http.ResponseWriter, _ *http.Request) {
	writeResult(w, d.setPin("", false))
}

func (d *Daemon) handleAction(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	var err error
	switch r.PathValue("action") {
	case "pause":
		err = d.pause(hash)
	case "resume":
		err = d.resume(hash)
	case "verify":
		err = d.verify(hash)
	case "reannounce":
		err = d.reannounce(hash)
	case "restart":
		err = d.restart(hash, time.Duration(formInt(r, "probe_secs", 0))*time.Second)
	case "park":
		err = d.park(hash)
	case "unpark":
		err = d.unpark(hash)
	case "pin":
		err = d.setPin(hash, formBool(r, "pinned"))
	case "top":
		err = d.moveToTop(hash)
	case "rename":
		err = d.renameTorrent(hash, r.FormValue("name"))
	case "rename-file":
		err = d.renameFile(hash, r.FormValue("old"), r.FormValue("new"))
	case "rename-folder":
		err = d.renameFolder(hash, r.FormValue("old"), r.FormValue("new"))
	case "move":
		err = d.move(hash, r.FormValue("destination"), false)
	case "associate":
		err = d.move(hash, r.FormValue("destination"), true)
	case "seed-limits":
		var ratio *float64
		var days *int64
		if r.FormValue("seed_ratio") != "" {
			value := formFloat(r, "seed_ratio", -1)
			ratio = &value
		}
		if r.FormValue("seed_days") != "" {
			value := formInt(r, "seed_days", -1)
			days = &value
		}
		var download, upload *int64
		if r.FormValue("download_limit") != "" {
			value := formInt(r, "download_limit", -1)
			download = &value
		}
		if r.FormValue("upload_limit") != "" {
			value := formInt(r, "upload_limit", -1)
			upload = &value
		}
		err = d.setLimits(hash, download, upload, ratio, days)
	case "conn-limits":
		var maxConnections, maxUploads *int64
		if r.FormValue("max_connections") != "" {
			value := formInt(r, "max_connections", -1)
			maxConnections = &value
		}
		if r.FormValue("max_uploads") != "" {
			value := formInt(r, "max_uploads", -1)
			maxUploads = &value
		}
		err = d.setConnLimits(hash, maxConnections, maxUploads)
	case "external-merge":
		fileIndex := formInt(r, "file_index", -1)
		// A value that does not fit an int is refused before the conversion:
		// on a 32-bit build int(...) would truncate it into another file.
		if fileIndex < 0 || fileIndex > math.MaxInt32 {
			err = errors.New("the file index is out of range")
			break
		}
		err = d.mergeExternal(hash, int(fileIndex), strings.TrimSpace(r.FormValue("path")))
	case "peer-options":
		var weight *int64
		if r.FormValue("bandwidth_weight") != "" {
			value := formInt(r, "bandwidth_weight", 100)
			weight = &value
		}
		optional := func(field string) *bool {
			if !r.Form.Has(field) {
				return nil
			}
			value := formBool(r, field)
			return &value
		}
		err = d.setPeerOptions(hash, weight, optional("dht"), optional("pex"), optional("lsd"))
	case "super-seeding":
		err = d.setSuperSeeding(hash, formBool(r, "enabled"))
	case "file-priorities":
		var priorities []int
		for _, field := range strings.Split(r.FormValue("priorities"), ",") {
			value, convErr := strconv.Atoi(strings.TrimSpace(field))
			if convErr != nil {
				writeError(w, http.StatusBadRequest, fmt.Errorf("invalid priority %q", field))
				return
			}
			priorities = append(priorities, value)
		}
		err = d.setFilePriorities(hash, priorities)
	case "trackers":
		var urls []string
		for _, line := range strings.Split(r.FormValue("urls"), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				urls = append(urls, line)
			}
		}
		err = d.addTrackers(hash, urls)
	case "tracker-enabled":
		err = d.setTrackerEnabled(hash, r.FormValue("url"), formBool(r, "enabled"))
	case "set-trackers":
		var urls []string
		for _, line := range strings.Split(r.FormValue("urls"), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				urls = append(urls, line)
			}
		}
		err = d.setTrackers(hash, urls)
	case "webseeds":
		var urls []string
		for _, line := range strings.Split(r.FormValue("urls"), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				urls = append(urls, line)
			}
		}
		if r.FormValue("remove") == "1" {
			err = d.removeWebseeds(hash, urls)
		} else {
			err = d.addWebseeds(hash, urls)
		}
	default:
		writeError(w, http.StatusBadRequest, errors.New("unknown action"))
		return
	}
	writeResult(w, err)
}

type fileInfo struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Downloaded int64  `json:"downloaded"`
	Priority   int    `json:"priority"`
}

type peerInfo struct {
	Address string `json:"address"`
	Client  string `json:"client"`
	// Country is the peer's two-letter country code from the offline
	// database (empty without one).
	Country      string  `json:"country,omitempty"`
	Source       string  `json:"source"`
	DownloadRate int     `json:"download_rate"`
	UploadRate   int     `json:"upload_rate"`
	Incoming     bool    `json:"incoming"`
	Encrypted    bool    `json:"encrypted"`
	UTP          bool    `json:"utp"`
	Progress     float64 `json:"progress"`
	Seed         bool    `json:"seed"`
	// Downloaded and Uploaded are the bytes exchanged on this connection;
	// Contribution is the share of the peer's progress that came from us,
	// in percent (see peerContribution).
	Downloaded   int64   `json:"downloaded"`
	Uploaded     int64   `json:"uploaded"`
	Contribution float64 `json:"contribution"`
}

// peerContribution is how much of a peer's progress came from us, in
// percent, as qBittorrent's Contribution column: the bytes we sent divided by
// the bytes the peer reports to have (the whole torrent while it reports
// none). Near 100% the peer depends on us; well above it, much of what we
// send is wasted.
func peerContribution(uploaded int64, progress float64, total int64) float64 {
	if uploaded <= 0 || total <= 0 {
		return 0
	}
	base := progress * float64(total)
	if base <= 0 {
		base = float64(total)
	}
	return 100 * float64(uploaded) / base
}

type trackerInfo struct {
	URL    string `json:"url"`
	Status string `json:"status"`
	// Enabled is false for a tracker switched off by hand: it is listed so it
	// can be switched back on, but it sends no announce.
	Enabled      bool   `json:"enabled"`
	Seeders      int    `json:"seeders"`
	Leechers     int    `json:"leechers"`
	Message      string `json:"message,omitempty"`
	NextAnnounce int64  `json:"next_announce"`
	// Waiting is true while an announce waits for the tracker's reply;
	// last_ms and median_ms are how long answered announces took.
	Waiting  bool  `json:"waiting"`
	LastMs   int64 `json:"last_ms"`
	MedianMs int64 `json:"median_ms"`
}

// scrapeInfo is the live swarm statistic of one tracker (BEP 48).
type scrapeInfo struct {
	URL        string `json:"url"`
	Seeders    int    `json:"seeders"`
	Leechers   int    `json:"leechers"`
	Downloaded int    `json:"downloaded"`
	Error      string `json:"error,omitempty"`
}

// webseedInfo is one HTTP source of a torrent.
type webseedInfo struct {
	URL   string `json:"url"`
	Error string `json:"error,omitempty"`
}

// pieceRun is a compact run of consecutive pieces sharing a state. End is
// inclusive, matching the Gextto piece-diagnostics contract.
type pieceRun struct {
	Begin int    `json:"begin"`
	End   int    `json:"end"`
	State string `json:"state"`
}

// compressPieceRuns groups consecutive pieces with the same state, so a large
// torrent is a few runs instead of one entry per piece.
func compressPieceRuns(states []string) []pieceRun {
	runs := make([]pieceRun, 0, 8)
	for index, state := range states {
		if last := len(runs) - 1; last >= 0 && runs[last].State == state {
			runs[last].End = index
			continue
		}
		runs = append(runs, pieceRun{Begin: index, End: index, State: state})
	}
	return runs
}

func (d *Daemon) handleInspect(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	t, _ := d.findLocked(r.PathValue("hash"))
	d.mu.Unlock()
	if t == nil {
		writeError(w, http.StatusNotFound, errNotFound)
		return
	}
	switch r.PathValue("what") {
	case "files":
		d.mu.Lock()
		meta := d.metaLocked(t)
		d.mu.Unlock()
		files, err := t.Files()
		if err != nil {
			writeJSON(w, http.StatusOK, []fileInfo{})
			return
		}
		done := map[int]int64{}
		if stats, err := t.FileStats(); err == nil {
			for index, stat := range stats {
				done[index] = stat.BytesCompleted
			}
		}
		out := make([]fileInfo, 0, len(files))
		for index, file := range files {
			out = append(out, fileInfo{Path: file.Path(), Size: file.Length(), Downloaded: done[index], Priority: filePriority(meta, index)})
		}
		writeJSON(w, http.StatusOK, out)
	case "peers":
		out := []peerInfo{}
		total := t.Stats().Bytes.Total
		for _, peer := range t.Peers() {
			out = append(out, peerInfo{
				Address:      peer.Addr.String(),
				Client:       peer.Client,
				Country:      d.peerCountry(peer.Addr.String()),
				Source:       sourceName(peer.Source),
				DownloadRate: peer.DownloadSpeed,
				UploadRate:   peer.UploadSpeed,
				Incoming:     peer.Source == torrent.SourceIncoming,
				Encrypted:    peer.EncryptedStream,
				UTP:          peer.UTP,
				Progress:     peer.Progress * 100,
				Seed:         peer.Seed,
				Downloaded:   peer.Downloaded,
				Uploaded:     peer.Uploaded,
				Contribution: peerContribution(peer.Uploaded, peer.Progress, total),
			})
		}
		writeJSON(w, http.StatusOK, out)
	case "trackers":
		out := []trackerInfo{}
		seen := map[string]bool{}
		for _, tracker := range t.Trackers() {
			item := trackerInfo{URL: tracker.URL, Enabled: true, Seeders: tracker.Seeders, Leechers: tracker.Leechers, Message: tracker.Warning}
			seen[strings.TrimSpace(tracker.URL)] = true
			switch tracker.Status {
			case torrent.Working:
				item.Status = "working"
			case torrent.Contacting:
				item.Status = "contacting"
			case torrent.NotWorking:
				item.Status = "not_working"
			default:
				item.Status = "not_contacted"
			}
			if tracker.Error != nil {
				item.Message = tracker.Error.Error()
			}
			if !tracker.NextAnnounce.IsZero() {
				item.NextAnnounce = int64(time.Until(tracker.NextAnnounce).Seconds())
			}
			item.Waiting = tracker.InFlight
			item.LastMs = int64(tracker.LastLatency / time.Millisecond)
			item.MedianMs = int64(tracker.MedianLatency / time.Millisecond)
			out = append(out, item)
		}
		d.mu.Lock()
		off := append([]string(nil), d.metaLocked(t).TrackerOff...)
		d.mu.Unlock()
		for _, url := range off {
			url = strings.TrimSpace(url)
			if url == "" || seen[url] {
				continue
			}
			seen[url] = true
			out = append(out, trackerInfo{URL: url, Status: "disabled"})
		}
		writeJSON(w, http.StatusOK, out)
	case "scrape":
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		out := []scrapeInfo{}
		for _, stat := range t.Scrape(ctx) {
			out = append(out, scrapeInfo{
				URL:        stat.URL,
				Seeders:    stat.Seeders,
				Leechers:   stat.Leechers,
				Downloaded: stat.Downloaded,
				Error:      stat.Error,
			})
		}
		writeJSON(w, http.StatusOK, out)
	case "dhtscrape":
		seeders, peers, err := t.DHTScrape(dhtScrapeWindow)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"seeders": seeders, "peers": peers})
	case "collections":
		// BEP 38: the torrent's "collections"/"similar" hints and the local
		// torrents whose data could be reused.
		d.mu.Lock()
		info := d.collectionsLocked(t)
		d.mu.Unlock()
		writeJSON(w, http.StatusOK, info)
	case "webseeds":
		out := []webseedInfo{}
		for _, ws := range t.Webseeds() {
			seed := webseedInfo{URL: ws.URL}
			if ws.Error != nil {
				seed.Error = ws.Error.Error()
			}
			out = append(out, seed)
		}
		writeJSON(w, http.StatusOK, out)
	case "pieces":
		states, ready := t.PieceStates()
		if !ready {
			writeJSON(w, http.StatusOK, map[string]any{"piece_count": 0, "runs": []pieceRun{}})
			return
		}
		out := map[string]any{"piece_count": len(states), "runs": compressPieceRuns(states)}
		// Availability: per stretch of the torrent, the fewest connected peers
		// holding a piece still needed (-1: nothing needed there).
		if holders, ok := t.PieceAvailability(); ok {
			if counts, missing, most := availCounts(states, holders, barCells); counts != nil {
				out["availability"] = counts
				out["availability_missing"] = missing
				out["availability_most"] = most
			}
		}
		writeJSON(w, http.StatusOK, out)
	case "torrent-file":
		data, err := t.Torrent()
		if err != nil || len(data) == 0 {
			writeError(w, http.StatusNotFound, errors.New("metadata not available yet"))
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(data)
	default:
		writeError(w, http.StatusNotFound, errors.New("unknown resource"))
	}
}

// handleCreateTorrent builds a .torrent from a path on the server (mktorrent
// style) and returns it as a download. Token-protected like the rest of the API.
func (d *Daemon) handleCreateTorrent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path        string   `json:"path"`
		Name        string   `json:"name"`
		Trackers    []string `json:"trackers"`
		Webseeds    []string `json:"webseeds"`
		Private     bool     `json:"private"`
		PieceLength uint32   `json:"piece_length"`
		Comment     string   `json:"comment"`
		Format      string   `json:"format"`
		Source      string   `json:"source"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	data, err := torrent.CreateTorrent(strings.TrimSpace(req.Path), torrent.CreateOptions{
		Name:        req.Name,
		Trackers:    req.Trackers,
		Webseeds:    req.Webseeds,
		Private:     req.Private,
		PieceLength: req.PieceLength,
		Comment:     req.Comment,
		Format:      req.Format,
		Source:      req.Source,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = req.Path
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	w.Header().Set("Content-Disposition", `attachment; filename="`+safeFilename(name)+`.torrent"`)
	_, _ = w.Write(data)
}

func (d *Daemon) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	cfg, limits, restart := d.config()
	writeJSON(w, http.StatusOK, map[string]any{
		"config":          cfg,
		"effective":       map[string]int{"active_downloads": limits.Downloads, "active_seeds": limits.Seeds, "active_limit": limits.Limit},
		"restart_pending": restart,
	})
}

func (d *Daemon) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	// Standalone: a JSON body is required so a cross-site "simple request"
	// (form/plain text) cannot reach the decoder even if origin checks are
	// bypassed. In managed mode Gextto always sends application/json.
	if d.opts.Mode == ModeStandalone {
		if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, errors.New("Content-Type must be application/json"))
			return
		}
	}
	var patch map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := d.setConfig(patch)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": cfg})
}

// magnetInfoHash extracts the v1 info hash (hex or base32) from a magnet.
func magnetInfoHash(magnet string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil || parsed.Scheme != "magnet" {
		return "", false
	}
	var v2 string
	for _, xt := range parsed.Query()["xt"] {
		lower := strings.ToLower(xt)
		if value, found := strings.CutPrefix(lower, "urn:btih:"); found {
			switch len(value) {
			case 40:
				if _, err := hex.DecodeString(value); err == nil {
					return value, true
				}
			case 32:
				if raw, err := base32.StdEncoding.DecodeString(strings.ToUpper(value)); err == nil {
					return hex.EncodeToString(raw), true
				}
			}
			continue
		}
		// A v2-only magnet is identified by the first 20 bytes of its btmh
		// digest, the same truncated hash the engine uses on the wire.
		if value, found := strings.CutPrefix(lower, "urn:btmh:1220"); found {
			if raw, err := hex.DecodeString(value); err == nil && len(raw) >= 20 {
				v2 = hex.EncodeToString(raw[:20])
			}
		}
	}
	return v2, v2 != ""
}

// handleIPFilter reloads the IP filter. Form fields: `url` (downloaded and
// decoded) or `path` (local file); with neither it reloads the configured file.
func (d *Daemon) handleIPFilter(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.FormValue("path"))
	if rawURL := strings.TrimSpace(r.FormValue("url")); rawURL != "" {
		fetched, err := d.fetchIPFilterURL(rawURL)
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		path = fetched
	}
	rules, err := d.loadIPFilter(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

// magnetIsV2Only reports a magnet that carries only a v2 (btmh) hash.
func magnetIsV2Only(magnet string) bool {
	lower := strings.ToLower(magnet)
	return strings.Contains(lower, "urn:btmh:") && !strings.Contains(lower, "urn:btih:")
}

// normalizeMagnet makes the v1 (btih) hash the first xt and drops any
// btmh. The engine's magnet parser reads only the first xt and rejects a v2
// multihash, so a hybrid magnet that lists btmh before btih would otherwise be
// refused even though its v1 side is downloadable.
func normalizeMagnet(magnet string) string {
	parsed, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil || parsed.Scheme != "magnet" {
		return magnet
	}
	query := parsed.Query()
	v1 := ""
	for _, xt := range query["xt"] {
		if strings.HasPrefix(strings.ToLower(xt), "urn:btih:") {
			v1 = xt
			break
		}
	}
	if v1 == "" {
		// No v1 hash: leave it untouched (a v2-only magnet is rejected earlier).
		return magnet
	}
	ordered := url.Values{}
	ordered.Set("xt", v1)
	for key, values := range query {
		if key == "xt" {
			continue
		}
		for _, value := range values {
			ordered.Add(key, value)
		}
	}
	parsed.RawQuery = ordered.Encode()
	return parsed.String()
}

// torrentIsV2Only reports a .torrent whose info has "meta version" 2 and no
// v1 "pieces" (hybrids carry both).
func torrentIsV2Only(data []byte) bool {
	return bytes.Contains(data, []byte("12:meta versioni2e")) && !bytes.Contains(data, []byte("6:pieces"))
}
