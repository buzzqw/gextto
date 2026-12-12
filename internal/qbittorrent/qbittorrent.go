// Package qbittorrent is a small, dependency-free client for the qBittorrent
// Web API (v2). It deliberately does not import Gextto types so it can be unit
// tested against a fake HTTP server and reused by any backend adapter.
//
// Scope: login/session handling, torrent add/list/inspect, pause/resume,
// delete, recheck, storage move, per-torrent and global transfer limits,
// incremental sync (sync/maindata) and version negotiation.
package qbittorrent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Errors returned by the client. Callers can match them with errors.Is.
var (
	ErrUnavailable = errors.New("qbittorrent: backend unavailable")
	ErrAuth        = errors.New("qbittorrent: authentication failed")
	ErrNotFound    = errors.New("qbittorrent: torrent not found")
	ErrRejected    = errors.New("qbittorrent: torrent rejected")
)

const loginPath = "/api/v2/auth/login"

// Config configures a Client.
type Config struct {
	BaseURL        string
	Username       string
	Password       string
	RequestTimeout time.Duration
}

// Client talks to one qBittorrent-nox instance. It is safe for concurrent use.
type Client struct {
	base string
	user string
	pass string
	http *http.Client

	mu       sync.Mutex
	loginMu  sync.Mutex
	loggedIn bool
	appVer   string
	apiVer   string
}

// New builds a client. The BaseURL must include scheme and host (and any path
// prefix). A cookie jar is created automatically for the SID session cookie.
func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("qbittorrent: empty base url")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent: invalid base url: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("qbittorrent: base url must be an http(s) URL with a host")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &Client{
		base: base,
		user: cfg.Username,
		pass: cfg.Password,
		http: &http.Client{Timeout: timeout, Jar: jar},
	}, nil
}

// AddOptions are the add-time parameters shared by magnets and .torrent files.
type AddOptions struct {
	SavePath string
	Category string
	Tags     string
	// Paused adds the torrent stopped. qBittorrent 4.x calls this parameter
	// "paused", 5.x replaced it with "stopped": both are sent so the same
	// request is understood by either release.
	Paused     bool
	Sequential bool
	FirstLast  bool
	// SkipChecking adds the torrent in seed mode (qBittorrent skip_checking):
	// the data on disk is trusted without the initial check.
	SkipChecking bool
	// StopAtMetadata stops the torrent as soon as its metadata arrives
	// (stopCondition=MetadataReceived, qBittorrent 4.5 and later; older
	// releases ignore the field and start the download).
	StopAtMetadata bool
	// Share limits applied by qBittorrent as soon as the torrent is added.
	// Pointers because 0 is a meaningful limit on qBittorrent's scale.
	RatioLimit               *float64
	SeedingTimeLimit         *int64
	InactiveSeedingTimeLimit *int64
}

// Torrent is the subset of /torrents/info this client consumes. It is wider
// than strictly needed so the backend adapter can build a faithful
// models.TorrentView without a second round trip.
type Torrent struct {
	Hash           string  `json:"hash"`
	Name           string  `json:"name"`
	State          string  `json:"state"`
	Progress       float64 `json:"progress"`
	Size           int64   `json:"size"`
	TotalSize      int64   `json:"total_size"`
	Downloaded     int64   `json:"downloaded"`
	AmountLeft     int64   `json:"amount_left"`
	Uploaded       int64   `json:"uploaded"`
	DownloadRate   int64   `json:"dlspeed"`
	UploadRate     int64   `json:"upspeed"`
	NumSeeds       int     `json:"num_seeds"`
	NumLeechs      int     `json:"num_leechs"`
	Seeds          int     `json:"seeds"`
	Peers          int     `json:"peers"`
	SeedsTotal     int     `json:"num_complete"`
	PeersTotal     int     `json:"num_incomplete"`
	SavePath       string  `json:"save_path"`
	ContentPath    string  `json:"content_path"`
	Category       string  `json:"category"`
	Tags           string  `json:"tags"`
	Ratio          float64 `json:"ratio"`
	ETASeconds     int64   `json:"eta"`
	SeedingTime    int64   `json:"seeding_time"`
	ActiveTime     int64   `json:"time_active"`
	AddedOn        int64   `json:"added_on"`
	CompletedOn    int64   `json:"completion_on"`
	LastActivity   int64   `json:"last_activity"`
	Priority       int     `json:"priority"`
	ForceStart     bool    `json:"force_start"`
	Sequential     bool    `json:"seq_dl"`
	AutoManaged    bool    `json:"auto_tmm"`
	SuperSeeding   bool    `json:"super_seeding"`
	DownloadLimit  int64   `json:"dl_limit"`
	UploadLimit    int64   `json:"up_limit"`
	MaxRatio       float64 `json:"max_ratio"`
	MaxSeedingTime int64   `json:"max_seeding_time"`
	RatioLimit     float64 `json:"ratio_limit"`
	SeedingLimit   int64   `json:"seeding_time_limit"`
	InactiveLimit  int64   `json:"inactive_seeding_time_limit"`
	Magnet         string  `json:"magnet_uri"`
	Tracker        string  `json:"tracker"`
	InfohashV1     string  `json:"infohash_v1"`
	InfohashV2     string  `json:"infohash_v2"`
	Error          string  `json:"-"`
}

// Completeness reports whether the torrent finished downloading.
func (t Torrent) Completeness() float64 {
	if t.Progress <= 0 {
		return 0
	}
	if t.Progress > 1 {
		return 1
	}
	return t.Progress
}

// StateName maps a normalized state (the Gextto/daemon vocabulary, see
// NormalizeState for the inverse) back to the qBittorrent Web API state
// names. It is the single mapping shared by Gextto's compatibility API and
// the gx-torrent daemon, so both report the same state for the same torrent:
// complete refines paused/stalled/checking into their DL/UP halves, pinned
// torrents read forced*, and a queue-held paused torrent (autoManaged) reads
// queued* instead of paused*.
func StateName(state string, complete, pinned, autoManaged bool) string {
	switch state {
	case "downloading":
		if pinned {
			return "forcedDL"
		}
		return "downloading"
	case "downloading_metadata":
		if pinned {
			return "forcedMetaDL"
		}
		return "metaDL"
	case "seeding":
		if pinned {
			return "forcedUP"
		}
		return "uploading"
	case "paused":
		if autoManaged {
			if complete {
				return "queuedUP"
			}
			return "queuedDL"
		}
		if complete {
			return "pausedUP"
		}
		return "pausedDL"
	case "queued":
		if complete {
			return "queuedUP"
		}
		return "queuedDL"
	case "stalled":
		if complete {
			return "stalledUP"
		}
		return "stalledDL"
	case "checking_files":
		if complete {
			return "checkingUP"
		}
		return "checkingDL"
	case "moving":
		return "moving"
	case "error":
		return "error"
	}
	return "unknown"
}

// NormalizeState maps a qBittorrent state to the normalized Gextto vocabulary.
func NormalizeState(state string) string {
	switch state {
	case "metaDL", "forcedMetaDL":
		return "downloading_metadata"
	case "downloading", "forcedDL":
		return "downloading"
	case "stalledDL":
		return "stalled"
	case "queuedDL", "queuedUP":
		return "queued"
	case "pausedDL", "stoppedDL", "pausedUP", "stoppedUP":
		return "paused"
	case "checkingDL", "checkingUP", "checkingResumeData", "allocating":
		return "checking_files"
	case "moving":
		return "moving"
	case "uploading", "forcedUP", "stalledUP":
		return "seeding"
	case "error", "missingFiles":
		return "error"
	default:
		return "unknown"
	}
}

type bodyBuilder func() (io.Reader, string)

func staticBody(raw, contentType string) bodyBuilder {
	return func() (io.Reader, string) {
		return strings.NewReader(raw), contentType
	}
}

func formBody(form url.Values) bodyBuilder {
	encoded := form.Encode()
	return staticBody(encoded, "application/x-www-form-urlencoded")
}

// attempt performs one HTTP round trip. It never follows the session-refresh
// logic so do() can retry cleanly.
func (c *Client) attempt(ctx context.Context, method, path string, build bodyBuilder) (int, []byte, error) {
	var body io.Reader
	contentType := ""
	if build != nil {
		body, contentType = build()
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	// qBittorrent requires a matching Referer/Origin for POST requests (CSRF).
	request.Header.Set("Referer", c.base)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, payload, nil
}

// do runs a request, ensures a session, and refreshes it once on 403 (expired
// SID). It returns the raw response body on success.
func (c *Client) do(ctx context.Context, method, path string, build bodyBuilder) ([]byte, error) {
	if path != loginPath {
		if err := c.ensureLogin(ctx); err != nil {
			return nil, err
		}
	}
	status, payload, err := c.attempt(ctx, method, path, build)
	if err != nil {
		return nil, err
	}
	if status == http.StatusForbidden {
		// Session expired (or banned): re-login once and retry.
		c.markLoggedOut()
		if err := c.Login(ctx); err != nil {
			return nil, err
		}
		status, payload, err = c.attempt(ctx, method, path, build)
		if err != nil {
			return nil, err
		}
	}
	switch {
	case status == http.StatusNotFound:
		return nil, ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return nil, ErrAuth
	case status == http.StatusUnsupportedMediaType || status == http.StatusBadRequest:
		return nil, fmt.Errorf("%w: HTTP %d", ErrRejected, status)
	case status < 200 || status >= 300:
		return nil, fmt.Errorf("qbittorrent: %s %s: HTTP %d", method, path, status)
	}
	return payload, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	payload, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	return decodeJSON(path, payload, out)
}

// getText fetches an endpoint that returns plain text (app/version, ...).
func (c *Client) getText(ctx context.Context, path string) (string, error) {
	payload, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	return string(payload), nil
}

func decodeJSON(path string, payload []byte, out any) error {
	if out == nil || len(payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		// Some qBittorrent-compatible proxies (aMuTorrent, for one) write the
		// numeric fields as strings. A quoted number cannot be decoded into a
		// float64 and fails the whole response, so the backend looked
		// unreachable: retry with the quoted numbers made bare. Real
		// qBittorrent never takes this path.
		if fixed, changed := unquoteNumericValues(payload); changed {
			if retry := json.Unmarshal(fixed, out); retry == nil {
				return nil
			}
		}
		return fmt.Errorf("qbittorrent: decode %s: %w", path, err)
	}
	return nil
}

// unquoteNumericValues turns quoted numbers into bare ones in a JSON document:
// `"progress": "0.5"` becomes `"progress": 0.5`. Keys and strings that are not
// numbers are left as they are. It rewrites the raw bytes so every field of
// every structure is covered at once, and it only runs when the strict decode
// has already failed.
func unquoteNumericValues(payload []byte) ([]byte, bool) {
	fixed := make([]byte, 0, len(payload))
	changed := false
	for i := 0; i < len(payload); i++ {
		if payload[i] != '"' {
			fixed = append(fixed, payload[i])
			continue
		}
		end := jsonStringEnd(payload, i)
		if end < 0 {
			return nil, false
		}
		content := payload[i+1 : end]
		if jsonValueIsKey(payload, end+1) || !isJSONNumberLiteral(content) {
			fixed = append(fixed, payload[i:end+1]...)
			i = end
			continue
		}
		fixed = append(fixed, content...)
		changed = true
		i = end
	}
	return fixed, changed
}

// jsonStringEnd returns the index of the quote that closes the string starting
// at start, or -1 when it is not closed.
func jsonStringEnd(payload []byte, start int) int {
	for i := start + 1; i < len(payload); i++ {
		switch payload[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// jsonValueIsKey reports whether the value closed at pos belongs to an object
// key: the string reads as a key when a colon follows it.
func jsonValueIsKey(payload []byte, pos int) bool {
	for pos < len(payload) && isJSONSpace(payload[pos]) {
		pos++
	}
	return pos < len(payload) && payload[pos] == ':'
}

// isJSONSpace reports the four whitespace bytes JSON allows.
func isJSONSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\n' || value == '\r'
}

// isJSONNumberLiteral reports whether the text is a JSON number: an optional
// minus, digits without a leading zero, and an optional fraction and exponent.
func isJSONNumberLiteral(text []byte) bool {
	if len(text) == 0 {
		return false
	}
	i := 0
	if text[i] == '-' {
		i++
	}
	if i >= len(text) {
		return false
	}
	if text[i] == '0' {
		i++
	} else if text[i] >= '1' && text[i] <= '9' {
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(text) && text[i] == '.' {
		i++
		if i >= len(text) || text[i] < '0' || text[i] > '9' {
			return false
		}
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
	}
	if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
		i++
		if i < len(text) && (text[i] == '+' || text[i] == '-') {
			i++
		}
		if i >= len(text) || text[i] < '0' || text[i] > '9' {
			return false
		}
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
	}
	return i == len(text)
}

func (c *Client) postForm(ctx context.Context, path string, form url.Values) error {
	_, err := c.do(ctx, http.MethodPost, path, formBody(form))
	return err
}

func (c *Client) markLoggedOut() {
	c.mu.Lock()
	c.loggedIn = false
	c.mu.Unlock()
}

func (c *Client) ensureLogin(ctx context.Context) error {
	c.mu.Lock()
	logged := c.loggedIn
	c.mu.Unlock()
	if logged {
		return nil
	}
	return c.Login(ctx)
}

// Login authenticates and stores the SID cookie in the jar.
func (c *Client) Login(ctx context.Context) error {
	// Several workers can notice an expired SID at the same time. Serialize the
	// refresh and re-check the flag after waiting, otherwise qBittorrent sees a
	// burst of needless logins (and may rate-limit the account).
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.mu.Lock()
	if c.loggedIn {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	form := url.Values{"username": {c.user}, "password": {c.pass}}
	status, payload, err := c.attempt(ctx, http.MethodPost, loginPath, formBody(form))
	if err != nil {
		return err
	}
	if status == http.StatusForbidden {
		return fmt.Errorf("%w: banned or too many attempts", ErrAuth)
	}
	// qBittorrent up to 5.1 answers 200 with "Ok."; 5.2 and later answer 204
	// with no body. A 200 with any other body (for example "Fails." on 4.x)
	// is a failed login.
	if status == http.StatusNoContent {
		c.mu.Lock()
		c.loggedIn = true
		c.mu.Unlock()
		return nil
	}
	if status != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", ErrAuth, status)
	}
	body := strings.TrimSpace(string(payload))
	if body != "Ok." {
		return fmt.Errorf("%w: %s", ErrAuth, body)
	}
	c.mu.Lock()
	c.loggedIn = true
	c.mu.Unlock()
	return nil
}

// AppVersion returns the qBittorrent version string (e.g. "v5.0.0").
func (c *Client) AppVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.appVer
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var raw string
	raw, err := c.getText(ctx, "/api/v2/app/version")
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.appVer = raw
	c.mu.Unlock()
	return raw, nil
}

// WebAPIVersion returns the Web API version (e.g. "2.11.2").
func (c *Client) WebAPIVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.apiVer
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var raw string
	raw, err := c.getText(ctx, "/api/v2/app/webapiVersion")
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.apiVer = raw
	c.mu.Unlock()
	return raw, nil
}

// Torrents lists every torrent.
func (c *Client) Torrents(ctx context.Context) ([]Torrent, error) {
	var items []Torrent
	if err := c.getJSON(ctx, "/api/v2/torrents/info", &items); err != nil {
		return nil, err
	}
	return items, nil
}

// TorrentInfo returns a single torrent by hash.
func (c *Client) TorrentInfo(ctx context.Context, hash string) (Torrent, error) {
	query := url.Values{"hashes": {strings.ToLower(hash)}}
	var items []Torrent
	if err := c.getJSON(ctx, "/api/v2/torrents/info?"+query.Encode(), &items); err != nil {
		return Torrent{}, err
	}
	if len(items) == 0 {
		return Torrent{}, ErrNotFound
	}
	return items[0], nil
}

// AddMagnet adds a magnet link and returns its lowercased infohash.
func (c *Client) AddMagnet(ctx context.Context, magnet string, opts AddOptions) (string, error) {
	hash := magnetHash(magnet)
	if err := c.add(ctx, magnet, "", opts); err != nil {
		return "", err
	}
	return hash, nil
}

// AddTorrentFile uploads a .torrent file.
func (c *Client) AddTorrentFile(ctx context.Context, path string, opts AddOptions) error {
	return c.add(ctx, "", path, opts)
}

func (c *Client) add(ctx context.Context, magnet, torrentPath string, opts AddOptions) error {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	var writeErr error
	field := func(key, value string) {
		if writeErr != nil || value == "" {
			return
		}
		writeErr = writer.WriteField(key, value)
	}
	field("urls", magnet)
	field("savepath", opts.SavePath)
	field("category", opts.Category)
	field("tags", opts.Tags)
	if opts.Paused {
		// qBittorrent 4.x reads "paused", 5.x reads "stopped": send both and
		// let the running release ignore the parameter it does not know.
		field("paused", "true")
		field("stopped", "true")
	}
	if opts.Sequential {
		field("sequentialDownload", "true")
	}
	if opts.FirstLast {
		field("firstLastPiecePrio", "true")
	}
	if opts.StopAtMetadata {
		field("stopCondition", "MetadataReceived")
	}
	if opts.SkipChecking {
		field("skip_checking", "true")
	}
	if opts.RatioLimit != nil {
		field("ratioLimit", strconv.FormatFloat(*opts.RatioLimit, 'f', -1, 64))
	}
	if opts.SeedingTimeLimit != nil {
		field("seedingTimeLimit", strconv.FormatInt(*opts.SeedingTimeLimit, 10))
	}
	if opts.InactiveSeedingTimeLimit != nil {
		field("inactiveSeedingTimeLimit", strconv.FormatInt(*opts.InactiveSeedingTimeLimit, 10))
	}
	if torrentPath != "" && writeErr == nil {
		clean := filepath.Clean(torrentPath)
		if !filepath.IsAbs(clean) {
			writeErr = fmt.Errorf("qbittorrent: torrent path must be absolute: %s", torrentPath)
		} else {
			var file *os.File
			file, writeErr = os.OpenInRoot(filepath.Dir(clean), filepath.Base(clean))
			if writeErr == nil {
				defer file.Close()
				var part io.Writer
				part, writeErr = writer.CreateFormFile("torrents", filepath.Base(clean))
				if writeErr == nil {
					_, writeErr = io.Copy(part, file)
				}
			}
		}
	}
	if writeErr == nil {
		writeErr = writer.Close()
	}
	if writeErr != nil {
		return writeErr
	}
	contentType := writer.FormDataContentType()
	_, err := c.do(ctx, http.MethodPost, "/api/v2/torrents/add", staticBody(buffer.String(), contentType))
	return err
}

// Pause stops (or pauses) the given torrents. qBittorrent 5.x renamed the
// endpoint, so the modern name is tried first and the legacy one on 404.
func (c *Client) Pause(ctx context.Context, hashes ...string) error {
	return c.control(ctx, hashes, "stop", "pause")
}

// Resume starts (or resumes) the given torrents.
func (c *Client) Resume(ctx context.Context, hashes ...string) error {
	return c.control(ctx, hashes, "start", "resume")
}

func (c *Client) control(ctx context.Context, hashes []string, modern, legacy string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}}
	_, err := c.do(ctx, http.MethodPost, "/api/v2/torrents/"+modern, formBody(form))
	if errors.Is(err, ErrNotFound) {
		_, err = c.do(ctx, http.MethodPost, "/api/v2/torrents/"+legacy, formBody(form))
	}
	return err
}

// Delete removes torrents, optionally deleting their data.
func (c *Client) Delete(ctx context.Context, deleteFiles bool, hashes ...string) error {
	form := url.Values{
		"hashes":      {joinHashes(hashes)},
		"deleteFiles": {strconv.FormatBool(deleteFiles)},
	}
	return c.postForm(ctx, "/api/v2/torrents/delete", form)
}

// Recheck forces a data re-check.
func (c *Client) Recheck(ctx context.Context, hashes ...string) error {
	return c.postForm(ctx, "/api/v2/torrents/recheck", url.Values{"hashes": {joinHashes(hashes)}})
}

// Reannounce forces a tracker announce.
func (c *Client) Reannounce(ctx context.Context, hashes ...string) error {
	return c.postForm(ctx, "/api/v2/torrents/reannounce", url.Values{"hashes": {joinHashes(hashes)}})
}

// SetLocation moves the torrent storage to location (as seen by qBittorrent).
func (c *Client) SetLocation(ctx context.Context, location string, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "location": {location}}
	return c.postForm(ctx, "/api/v2/torrents/setLocation", form)
}

// SetTorrentDownloadLimit sets a per-torrent download limit (bytes/s; 0 = none).
func (c *Client) SetTorrentDownloadLimit(ctx context.Context, limit int64, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "limit": {strconv.FormatInt(limit, 10)}}
	return c.postForm(ctx, "/api/v2/torrents/setDownloadLimit", form)
}

// SetTorrentUploadLimit sets a per-torrent upload limit (bytes/s; 0 = none).
func (c *Client) SetTorrentUploadLimit(ctx context.Context, limit int64, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "limit": {strconv.FormatInt(limit, 10)}}
	return c.postForm(ctx, "/api/v2/torrents/setUploadLimit", form)
}

// SetShareLimits sets the per-torrent share limits in one request.
// ratio: -2 = use global, -1 = infinite, >=0 explicit. minutes and
// inactiveMinutes follow the same convention (-2 global, -1 infinite, >=0
// minutes).
//
// qBittorrent 4.6+ requires all three limits in the same call; 5.2+ also
// requires shareLimitAction and 5.3+ shareLimitsMode. Both are sent with the
// special value "Default" (follow the global setting), which is also what the
// older releases assume when the fields are absent; releases that do not know
// a field ignore it.
func (c *Client) SetShareLimits(ctx context.Context, ratio float64, minutes, inactiveMinutes int64, hashes ...string) error {
	form := url.Values{
		"hashes":                   {joinHashes(hashes)},
		"ratioLimit":               {strconv.FormatFloat(ratio, 'f', -1, 64)},
		"seedingTimeLimit":         {strconv.FormatInt(minutes, 10)},
		"inactiveSeedingTimeLimit": {strconv.FormatInt(inactiveMinutes, 10)},
		"shareLimitAction":         {"Default"},
		"shareLimitsMode":          {"Default"},
	}
	return c.postForm(ctx, "/api/v2/torrents/setShareLimits", form)
}

// SetGlobalDownloadLimit sets the session download limit (bytes/s).
func (c *Client) SetGlobalDownloadLimit(ctx context.Context, limit int64) error {
	return c.postForm(ctx, "/api/v2/transfer/setDownloadLimit", url.Values{"limit": {strconv.FormatInt(limit, 10)}})
}

// SetGlobalUploadLimit sets the session upload limit (bytes/s).
func (c *Client) SetGlobalUploadLimit(ctx context.Context, limit int64) error {
	return c.postForm(ctx, "/api/v2/transfer/setUploadLimit", url.Values{"limit": {strconv.FormatInt(limit, 10)}})
}

// File is one entry of /torrents/files.
type File struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
}

// Files lists a torrent's files.
func (c *Client) Files(ctx context.Context, hash string) ([]File, error) {
	query := url.Values{"hash": {strings.ToLower(hash)}}
	var files []File
	if err := c.getJSON(ctx, "/api/v2/torrents/files?"+query.Encode(), &files); err != nil {
		return nil, err
	}
	return files, nil
}

// PieceStates returns one state per piece of a torrent (torrents/pieceStates):
// 0 not downloaded, 1 being downloaded, 2 downloaded. A torrent without
// metadata yet answers an empty list.
func (c *Client) PieceStates(ctx context.Context, hash string) ([]int, error) {
	query := url.Values{"hash": {strings.ToLower(hash)}}
	var states []int
	if err := c.getJSON(ctx, "/api/v2/torrents/pieceStates?"+query.Encode(), &states); err != nil {
		return nil, err
	}
	return states, nil
}

// Tracker is one entry of /torrents/trackers.
type Tracker struct {
	URL      string `json:"url"`
	Status   int    `json:"status"`
	NumPeers int    `json:"num_peers"`
	Message  string `json:"msg"`
}

// Trackers lists a torrent's trackers.
func (c *Client) Trackers(ctx context.Context, hash string) ([]Tracker, error) {
	query := url.Values{"hash": {strings.ToLower(hash)}}
	var trackers []Tracker
	if err := c.getJSON(ctx, "/api/v2/torrents/trackers?"+query.Encode(), &trackers); err != nil {
		return nil, err
	}
	return trackers, nil
}

// Peer is one entry of sync/torrentPeers.
type Peer struct {
	IP        string  `json:"ip"`
	Port      int     `json:"port"`
	Client    string  `json:"client"`
	Progress  float64 `json:"progress"`
	DownSpeed int64   `json:"dl_speed"`
	UpSpeed   int64   `json:"up_speed"`
	// Connection is "BT" or "μTP"; Flags holds qBittorrent's peer flags
	// (E/e encrypted, I incoming, ...).
	Connection string `json:"connection"`
	Flags      string `json:"flags"`
	Downloaded int64  `json:"downloaded"`
	Uploaded   int64  `json:"uploaded"`
}

// Peers lists a torrent's connected peers.
func (c *Client) Peers(ctx context.Context, hash string) ([]Peer, error) {
	query := url.Values{"hash": {strings.ToLower(hash)}, "rid": {"0"}}
	var payload struct {
		Peers map[string]Peer `json:"peers"`
	}
	if err := c.getJSON(ctx, "/api/v2/sync/torrentPeers?"+query.Encode(), &payload); err != nil {
		return nil, err
	}
	peers := make([]Peer, 0, len(payload.Peers))
	for _, peer := range payload.Peers {
		peers = append(peers, peer)
	}
	return peers, nil
}

// TransferInfo returns the global transfer statistics.
func (c *Client) TransferInfo(ctx context.Context) (map[string]any, error) {
	var info map[string]any
	if err := c.getJSON(ctx, "/api/v2/transfer/info", &info); err != nil {
		return nil, err
	}
	return info, nil
}

// MainData is the incremental sync payload from sync/maindata.
type MainData struct {
	RID         int64              `json:"rid"`
	FullUpdate  bool               `json:"full_update"`
	Torrents    map[string]Torrent `json:"torrents"`
	Removed     []string           `json:"torrents_removed"`
	ServerState map[string]any     `json:"server_state"`
}

// Sync fetches the changes since rid (0 for a full snapshot).
func (c *Client) Sync(ctx context.Context, rid int64) (MainData, error) {
	query := url.Values{"rid": {strconv.FormatInt(rid, 10)}}
	var data MainData
	if err := c.getJSON(ctx, "/api/v2/sync/maindata?"+query.Encode(), &data); err != nil {
		return MainData{}, err
	}
	return data, nil
}

// FilePrioritySkip/normal/high/maximal mirror the qBittorrent priority scale.
const (
	FilePrioritySkip    = 0
	FilePriorityNormal  = 1
	FilePriorityHigh    = 6
	FilePriorityMaximal = 7
)

// SetFilePriorities applies one priority to a list of file indices.
func (c *Client) SetFilePriorities(ctx context.Context, hash string, ids []int, priority int) error {
	if len(ids) == 0 {
		return nil
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.Itoa(id))
	}
	form := url.Values{
		"hash":     {strings.ToLower(hash)},
		"id":       {strings.Join(parts, "|")},
		"priority": {strconv.Itoa(priority)},
	}
	return c.postForm(ctx, "/api/v2/torrents/filePrio", form)
}

// AddTrackers appends trackers (one URL per line).
func (c *Client) AddTrackers(ctx context.Context, hash string, urls []string) error {
	form := url.Values{"hash": {strings.ToLower(hash)}, "urls": {strings.Join(urls, "\n")}}
	return c.postForm(ctx, "/api/v2/torrents/addTrackers", form)
}

// RemoveTrackers removes trackers (pipe-separated URLs).
func (c *Client) RemoveTrackers(ctx context.Context, hash string, urls []string) error {
	form := url.Values{"hash": {strings.ToLower(hash)}, "urls": {strings.Join(urls, "|")}}
	return c.postForm(ctx, "/api/v2/torrents/removeTrackers", form)
}

// EditTracker replaces one tracker URL.
func (c *Client) EditTracker(ctx context.Context, hash, original, replacement string) error {
	form := url.Values{
		"hash":    {strings.ToLower(hash)},
		"origUrl": {original},
		"newUrl":  {replacement},
	}
	return c.postForm(ctx, "/api/v2/torrents/editTracker", form)
}

// SetCategory assigns torrents to a category.
func (c *Client) SetCategory(ctx context.Context, category string, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "category": {category}}
	return c.postForm(ctx, "/api/v2/torrents/setCategory", form)
}

// CreateCategory creates a category with an optional save path.
func (c *Client) CreateCategory(ctx context.Context, name, savePath string) error {
	form := url.Values{"category": {name}}
	if savePath != "" {
		form.Set("savePath", savePath)
	}
	return c.postForm(ctx, "/api/v2/torrents/createCategory", form)
}

// AddTags attaches comma-separated tags.
func (c *Client) AddTags(ctx context.Context, tags string, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "tags": {tags}}
	return c.postForm(ctx, "/api/v2/torrents/addTags", form)
}

// RemoveTags detaches comma-separated tags.
func (c *Client) RemoveTags(ctx context.Context, tags string, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "tags": {tags}}
	return c.postForm(ctx, "/api/v2/torrents/removeTags", form)
}

// ToggleSequentialDownload flips the sequential-download flag.
func (c *Client) ToggleSequentialDownload(ctx context.Context, hashes ...string) error {
	return c.postForm(ctx, "/api/v2/torrents/toggleSequentialDownload", url.Values{"hashes": {joinHashes(hashes)}})
}

// SetSequentialDownload sets (or clears) sequential download for torrents. The
// Web API only exposes a toggle, so the current value is read first and only
// the torrents that differ are toggled (idempotent behavior).
func (c *Client) SetSequentialDownload(ctx context.Context, enabled bool, hashes ...string) error {
	current, err := c.Torrents(ctx)
	if err != nil {
		return err
	}
	wanted := map[string]struct{}{}
	for _, hash := range hashes {
		hash = strings.ToLower(strings.TrimSpace(hash))
		if hash != "" {
			wanted[hash] = struct{}{}
		}
	}
	toToggle := make([]string, 0, len(hashes))
	for _, torrent := range current {
		key := strings.ToLower(torrent.Hash)
		if _, ok := wanted[key]; !ok {
			continue
		}
		if torrent.Sequential == enabled {
			continue
		}
		toToggle = append(toToggle, key)
	}
	if len(toToggle) == 0 {
		return nil
	}
	return c.ToggleSequentialDownload(ctx, toToggle...)
}

// SetForceStart enables/disables force start.
func (c *Client) SetForceStart(ctx context.Context, enabled bool, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "value": {strconv.FormatBool(enabled)}}
	return c.postForm(ctx, "/api/v2/torrents/setForceStart", form)
}

// SetAutoManagement enables/disables automatic torrent management.
func (c *Client) SetAutoManagement(ctx context.Context, enabled bool, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "enable": {strconv.FormatBool(enabled)}}
	return c.postForm(ctx, "/api/v2/torrents/setAutoManagement", form)
}

// SetSuperSeeding enables/disables super seeding for torrents.
func (c *Client) SetSuperSeeding(ctx context.Context, enabled bool, hashes ...string) error {
	form := url.Values{"hashes": {joinHashes(hashes)}, "value": {strconv.FormatBool(enabled)}}
	return c.postForm(ctx, "/api/v2/torrents/setSuperSeeding", form)
}

// GlobalDownloadLimit returns the session download limit in bytes/s.
func (c *Client) GlobalDownloadLimit(ctx context.Context) (int64, error) {
	raw, err := c.getText(ctx, "/api/v2/transfer/downloadLimit")
	if err != nil {
		return 0, err
	}
	return parseLimit(raw)
}

// GlobalUploadLimit returns the session upload limit in bytes/s.
func (c *Client) GlobalUploadLimit(ctx context.Context) (int64, error) {
	raw, err := c.getText(ctx, "/api/v2/transfer/uploadLimit")
	if err != nil {
		return 0, err
	}
	return parseLimit(raw)
}

// DefaultSavePath returns the qBittorrent default save path (as the backend
// process sees it).
func (c *Client) DefaultSavePath(ctx context.Context) (string, error) {
	raw, err := c.getText(ctx, "/api/v2/app/defaultSavePath")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(raw), nil
}

// ExportTorrent downloads the .torrent of a torrent (qBittorrent >= 4.6).
// Older versions return 404 (ErrNotFound); callers must treat that as
// "export unavailable", not as fatal.
func (c *Client) ExportTorrent(ctx context.Context, hash string) ([]byte, error) {
	query := url.Values{"hash": {strings.ToLower(hash)}}
	return c.do(ctx, http.MethodGet, "/api/v2/torrents/export?"+query.Encode(), nil)
}

// Preferences returns the full application preferences document.
func (c *Client) Preferences(ctx context.Context) (map[string]any, error) {
	var prefs map[string]any
	if err := c.getJSON(ctx, "/api/v2/app/preferences", &prefs); err != nil {
		return nil, err
	}
	return prefs, nil
}

// SetPreferences writes a partial preferences document.
func (c *Client) SetPreferences(ctx context.Context, prefs map[string]any) error {
	encoded, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	form := url.Values{"json": {string(encoded)}}
	return c.postForm(ctx, "/api/v2/app/setPreferences", form)
}

func parseLimit(raw string) (int64, error) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("qbittorrent: parse limit %q: %w", strings.TrimSpace(raw), err)
	}
	return value, nil
}

func joinHashes(hashes []string) string {
	lowered := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		hash = strings.ToLower(strings.TrimSpace(hash))
		if hash != "" {
			lowered = append(lowered, hash)
		}
	}
	return strings.Join(lowered, "|")
}

// magnetHash extracts the btih infohash from a magnet URI, if present.
func magnetHash(magnet string) string {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(magnet)), "magnet:") {
		return ""
	}
	parsed, err := url.Parse(magnet)
	if err != nil {
		return ""
	}
	for _, xt := range parsed.Query()["xt"] {
		lowered := strings.ToLower(xt)
		if strings.HasPrefix(lowered, "urn:btih:") {
			hash := strings.TrimPrefix(lowered, "urn:btih:")
			// Base32 infohashes are 32 chars, hex 40: return as-is (lowercased).
			return strings.TrimSpace(hash)
		}
	}
	return ""
}
