package gextto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// defaultHTTPClient is the shared client for provider/source requests. It
// follows the reqwest defaults used by gextto (redirects, gzip automatic), but
// never forwards credentials to another origin or downgrades HTTPS.
var defaultHTTPClient = &http.Client{
	Timeout:       90 * time.Second,
	CheckRedirect: safeRedirect,
}

var sensitiveRedirectHeaders = [...]string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"X-Api-Key",
	"Api-Key",
	"X-Plex-Token",
	"X-Api-Token",
	"X-Auth-Token",
}

func safeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL != nil && strings.EqualFold(req.URL.Scheme, "magnet") {
		return http.ErrUseLastResponse
	}
	if len(via) == 0 || req.URL == nil {
		return nil
	}
	origin := via[0].URL
	if strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("refusing an HTTPS downgrade redirect")
	}
	if !strings.EqualFold(origin.Scheme, req.URL.Scheme) || !strings.EqualFold(origin.Host, req.URL.Host) {
		for _, name := range sensitiveRedirectHeaders {
			req.Header.Del(name)
		}
	}
	return nil
}

// --- Public-address dial guard -------------------------------------------
//
// A .torrent link that came from a feed or an indexer search was chosen by a
// remote server: following it with a plain transport lets that server make
// Gextto request LAN services or the cloud metadata address. The daemon has
// the same guard for its own fetches (fetchFeedTorrentSource); this is its
// counterpart for the Gextto side. A non-public address is reached only when
// the host is one of the configured feeds or indexers (a Jackett or Prowlarr
// on the LAN hands out links to itself) or when the operator allowed private
// web sources.

// errPrivateAddress is returned when a guarded fetch resolves to a non-public
// address.
var errPrivateAddress = errors.New("refusing to connect to a private or local address")

var privateAddressNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8",
		"64:ff9b:1::/48", "2001:db8::/32",
	} {
		if _, network, err := net.ParseCIDR(cidr); err == nil {
			out = append(out, network)
		}
	}
	return out
}()

func isPrivateAddress(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, network := range privateAddressNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// resolvePublicAddress resolves host and returns its first public address, so
// the connection goes to the checked IP and a DNS answer cannot switch to a
// private address afterwards.
func resolvePublicAddress(ctx context.Context, host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateAddress(ip) {
			return nil, fmt.Errorf("%w: %s", errPrivateAddress, host)
		}
		return ip, nil
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		if !isPrivateAddress(address.IP) {
			return address.IP, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errPrivateAddress, host)
}

var sharedPublicTransport = &http.Transport{
	DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ip, err := resolvePublicAddress(ctx, host)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{Timeout: 30 * time.Second}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	},
	MaxIdleConns:        16,
	MaxIdleConnsPerHost: 4,
	IdleConnTimeout:     90 * time.Second,
}

// publicHTTPTransport is a transport that refuses non-public addresses at dial
// time, for URLs chosen by a remote server.
func publicHTTPTransport() http.RoundTripper { return sharedPublicTransport }

// scopedHostTransport sends requests to one host through one transport and
// everything else through another, decided per request: a redirect chain
// re-enters RoundTrip for each hop, so each hop gets the guard its host earns.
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

// webSourcesAllowPrivate reports the operator's opt-in that lets web sources
// reach private addresses, mirroring the daemon's web-sources-allow-private
// (whose setting lives in the daemon's own store; on the Gextto side the same
// intent is read from the web_sources_allow_private setting or the daemon's
// environment variable, since both processes run on this host).
func webSourcesAllowPrivate(cfg *Config) bool {
	if cfg != nil && settingTruthy(cfg.Settings["web_sources_allow_private"]) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GX_TORRENT_WEB_SOURCES_ALLOW_PRIVATE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// trustedTorrentSourceHost reports whether rawURL is on the host (and port) of
// a configured feed or indexer.
func trustedTorrentSourceHost(cfg *Config, rawURL string) bool {
	if cfg == nil {
		return false
	}
	target, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || target.Host == "" {
		return false
	}
	sameHost := func(raw string) bool {
		u, err := url.Parse(strings.TrimSpace(raw))
		return err == nil && u.Host != "" && strings.EqualFold(u.Host, target.Host)
	}
	for _, feed := range cfg.FeedURLs {
		if sameHost(feed) {
			return true
		}
	}
	for _, indexer := range cfg.Indexers {
		if sameHost(indexer.URL) {
			return true
		}
	}
	return false
}

// torrentFetchTransport picks the transport for a .torrent link taken from a
// feed or indexer: the plain one when private web sources are allowed, a
// scoped one (trusted host plain, every other host public) for a configured
// feed/indexer host, and the public-only one for anything else. A link pasted
// by the operator is fetched by the caller through the same choice, so a
// redirect away from a configured host still passes the public guard.
func torrentFetchTransport(cfg *Config, rawURL string) http.RoundTripper {
	if webSourcesAllowPrivate(cfg) {
		return http.DefaultTransport
	}
	if trustedTorrentSourceHost(cfg, rawURL) {
		target, _ := url.Parse(strings.TrimSpace(rawURL))
		return &scopedHostTransport{
			trustedHost: target.Host,
			trusted:     http.DefaultTransport,
			public:      publicHTTPTransport(),
		}
	}
	return publicHTTPTransport()
}

// Response size limits. They are intentionally generous: the goal is to avoid
// unbounded memory use from a misconfigured feed or a hostile server, not to
// cap legitimate content.
const (
	maxAPIResponseBytes  = 32 << 20  // JSON/API replies
	maxFeedResponseBytes = 64 << 20  // RSS/HTML feeds and .torrent files
	maxDecompressedBytes = 512 << 20 // decompressed archives (e.g. blocklists)
	maxUpdateBytes       = 512 << 20 // self-update payloads
	// torrentFetchReasonLimit bounds the reason carried from a failed
	// `.torrent` download into the log and the notification.
	torrentFetchReasonLimit = 300
)

// readLimitedBody reads at most limit bytes from r; a larger body is an error
// so a misconfigured or hostile response cannot exhaust memory.
func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	return readLimitedBodyHint(r, limit, 0)
}

// readLimitedBodyHint is readLimitedBody with the size the client expects
// (an HTTP Content-Length). Without it the buffer grows by doubling, which for
// a multi-MB feed is most of the body copied several times. When the size is
// unknown (a chunked response) a 64 KiB start still saves most doublings. A
// hint larger than the limit is ignored: the limit still decides.
func readLimitedBodyHint(r io.Reader, limit, hint int64) ([]byte, error) {
	if hint <= 0 {
		if sized, ok := r.(interface{ Len() int }); ok {
			hint = int64(sized.Len())
		}
	}
	if hint <= 0 {
		hint = 64 << 10
	}
	if hint > limit {
		hint = limit
	}
	// Content-Length is controlled by the remote server. Preallocating the
	// whole declaration lets a one-byte answer reserve tens of megabytes.
	const maxInitialBodyBuffer = 1 << 20
	if hint > maxInitialBodyBuffer {
		hint = maxInitialBodyBuffer
	}
	if hint < 0 {
		hint = 0
	}
	return readLimitedBodyInto(make([]byte, 0, int(hint)), r, limit)
}

// readLimitedBodyInto is readLimitedBody reusing buf, so a caller that reads
// several pages in a row does not allocate a fresh buffer for each one. buf is
// reset; its capacity is kept and grown only when the body needs it.
func readLimitedBodyInto(buf []byte, r io.Reader, limit int64) ([]byte, error) {
	buf = buf[:0]
	if cap(buf) == 0 {
		buf = make([]byte, 0, 64<<10)
	}
	for {
		if len(buf) == cap(buf) {
			next := cap(buf) * 2
			if int64(next) > limit+1 {
				next = int(limit) + 1
			}
			grown := make([]byte, len(buf), next)
			copy(grown, buf)
			buf = grown
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if int64(len(buf)) > limit {
			return nil, fmt.Errorf("response body exceeds the %d byte limit", limit)
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// copyLimited streams src into dst, failing when the source is larger than
// limit. It never buffers the whole body.
func copyLimited(dst io.Writer, src io.Reader, limit int64) error {
	written, err := io.Copy(dst, io.LimitReader(src, limit+1))
	if err != nil {
		return err
	}
	if written > limit {
		return fmt.Errorf("response body exceeds the %d byte limit", limit)
	}
	return nil
}

// HTTPRequest performs an HTTP request with the given headers and body.
func HTTPRequest(ctx context.Context, method, rawURL string, headers map[string]string, body []byte, contentType string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	return defaultHTTPClient.Do(request)
}

// HTTPGet performs a GET request.
func HTTPGet(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	return HTTPRequest(ctx, http.MethodGet, rawURL, headers, nil, "")
}

// HTTPGetBytes performs a GET and returns the body plus status code.
func HTTPGetBytes(ctx context.Context, rawURL string, headers map[string]string) ([]byte, int, error) {
	response, err := HTTPGet(ctx, rawURL, headers)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	payload, err := readLimitedBodyHint(response.Body, maxFeedResponseBytes, response.ContentLength)
	if err != nil {
		return nil, response.StatusCode, err
	}
	return payload, response.StatusCode, nil
}

// HTTPGetString performs a GET and returns the body as a string.
func HTTPGetString(ctx context.Context, rawURL string, headers map[string]string) (string, int, error) {
	payload, status, err := HTTPGetBytes(ctx, rawURL, headers)
	return string(payload), status, err
}

// HTTPPostJSON posts a JSON payload and returns the response body and status.
func HTTPPostJSON(ctx context.Context, rawURL string, headers map[string]string, payload []byte) ([]byte, int, error) {
	response, err := HTTPRequest(ctx, http.MethodPost, rawURL, headers, payload, "application/json")
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	body, err := readLimitedBodyHint(response.Body, maxAPIResponseBytes, response.ContentLength)
	if err != nil {
		return nil, response.StatusCode, err
	}
	return body, response.StatusCode, nil
}

// HTTPDownload streams a URL into a file writer, returning the byte count.
// The stream is capped so a misconfigured or hostile source cannot fill the
// target volume through an unbounded copy.
func HTTPDownload(ctx context.Context, rawURL string, headers map[string]string, writer io.Writer) (int64, error) {
	response, err := HTTPGet(ctx, rawURL, headers)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return 0, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	written, err := io.Copy(writer, io.LimitReader(response.Body, maxDecompressedBytes+1))
	if err != nil {
		return 0, err
	}
	if written > maxDecompressedBytes {
		return 0, fmt.Errorf("response body exceeds the %d byte limit", maxDecompressedBytes)
	}
	return written, nil
}
