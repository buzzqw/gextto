package httptracker

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bencodecheck"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"github.com/zeebo/bencode"
)

// HTTPTracker announces and scrapes over HTTP (BEP 3/23/48).
type HTTPTracker struct {
	rawURL            string
	log               logger.Logger
	http              *http.Client
	transport         *http.Transport
	trackerID         string
	userAgent         string
	maxResponseLength int64
}

var _ tracker.Tracker = (*HTTPTracker)(nil)

// New binds a tracker URL to the shared transport.
func New(rawURL string, u *url.URL, timeout time.Duration, t *http.Transport, userAgent string, maxResponseLength int64) *HTTPTracker {
	return &HTTPTracker{
		rawURL:            rawURL,
		log:               logger.New("tracker " + u.Host),
		transport:         t,
		userAgent:         userAgent,
		maxResponseLength: maxResponseLength,
		http: &http.Client{
			Timeout:   timeout,
			Transport: t,
		},
	}
}

// URL returns the configured tracker URL.
func (t *HTTPTracker) URL() string {
	return t.rawURL
}

// Announce reports progress and collects peers. The query spells info_hash
// and peer_id first: some private trackers reject any other order, which is
// why url.Values is not used here.
func (t *HTTPTracker) Announce(ctx context.Context, req tracker.AnnounceRequest) (*tracker.AnnounceResponse, error) {
	query := t.announceQuery(req)
	t.log.Debugf("making request to: %q", query)

	code, header, body, err := t.fetch(ctx, query)
	if uerr, ok := err.(*url.Error); ok && uerr.Err == context.Canceled {
		return nil, context.Canceled
	}
	if err != nil {
		return nil, err
	}
	t.log.Debugf("read %d bytes from body", len(body))

	var response announceResponse
	if err := bencodecheck.DecodeBytes(body, &response); err != nil {
		if code != 200 {
			return nil, &StatusError{Code: code, Header: header, Body: string(body)}
		}
		return nil, tracker.ErrDecode
	}
	if response.FailureReason != "" {
		return nil, tracker.NewError(response.FailureReason, tracker.RetryInText(response.RetryIn))
	}
	if response.TrackerID != "" {
		t.trackerID = response.TrackerID
	}
	peers, err := decodeAnnouncePeers(response)
	if err != nil {
		return nil, err
	}
	t.log.Debugf("got %d peers", len(peers))
	peers = filterExternalIP(peers, response.ExternalIP)

	return &tracker.AnnounceResponse{
		Interval:       tracker.AnnounceIntervalFromSeconds(response.Interval),
		MinInterval:    tracker.AnnounceIntervalFromSeconds(response.MinInterval),
		Leechers:       countOrZero(response.Incomplete),
		Seeders:        countOrZero(response.Complete),
		CountsMissing:  response.Complete == nil || response.Incomplete == nil,
		Peers:          peers,
		WarningMessage: response.WarningMessage,
	}, nil
}

func countOrZero(count *int32) int32 {
	if count == nil {
		return 0
	}
	return *count
}

// announceQuery renders the announce URL with the tracker's required
// parameter order.
//
// The query is appended after the base address and never after a fragment: in
// "http://host/announce#x" the '#' starts a fragment, so "…/announce#x?info_hash=…"
// would carry every parameter inside the fragment, and the server would be
// asked to announce with no info hash at all. A tracker address in a torrent
// is untrusted input and does sometimes carry one; the fragment is dropped.
func (t *HTTPTracker) announceQuery(req tracker.AnnounceRequest) string {
	base := t.rawURL
	if i := strings.IndexByte(base, '#'); i >= 0 {
		base = base[:i]
	}
	var sb strings.Builder
	sb.WriteString(base)
	if strings.ContainsRune(base, '?') {
		sb.WriteString("&info_hash=")
	} else {
		sb.WriteString("?info_hash=")
	}
	sb.WriteString(percentEscape(req.Torrent.InfoHash))
	sb.WriteString("&peer_id=")
	sb.WriteString(peerIDEscape(req.Torrent.PeerID))
	sb.WriteString("&port=")
	sb.WriteString(strconv.Itoa(req.Torrent.Port))
	sb.WriteString("&uploaded=")
	sb.WriteString(strconv.FormatInt(req.Torrent.BytesUploaded, 10))
	sb.WriteString("&downloaded=")
	sb.WriteString(strconv.FormatInt(req.Torrent.BytesDownloaded, 10))
	sb.WriteString("&left=")
	sb.WriteString(strconv.FormatInt(req.Torrent.BytesLeft, 10))
	sb.WriteString("&compact=1")
	sb.WriteString("&no_peer_id=1")
	sb.WriteString("&numwant=")
	sb.WriteString(strconv.Itoa(req.NumWant))
	if req.Event != tracker.EventNone {
		sb.WriteString("&event=")
		sb.WriteString(req.Event.String())
	}
	if t.trackerID != "" {
		sb.WriteString("&trackerid=")
		// The id is whatever bytes the tracker chose: left as it is, a "&" or a
		// space would change the rest of the announce.
		sb.WriteString(url.QueryEscape(t.trackerID))
	}
	sb.WriteString("&key=")
	sb.WriteString(hex.EncodeToString(req.Torrent.PeerID[16:20]))
	if req.Torrent.IPv6 != "" {
		// BEP 7: the address the tracker cannot see because the
		// announce travels over IPv4. The colons are escaped.
		sb.WriteString("&ipv6=")
		sb.WriteString(url.QueryEscape(req.Torrent.IPv6))
	}
	return sb.String()
}

// decodeAnnouncePeers parses the peers leg in all its shapes: compact
// binary, dictionary list, plus the BEP 7 IPv6 tail.
func decodeAnnouncePeers(response announceResponse) ([]*net.TCPAddr, error) {
	var peers []*net.TCPAddr
	if len(response.Peers) > 0 {
		var err error
		if response.Peers[0] == 'l' {
			peers, err = parsePeersDictionary(response.Peers)
		} else {
			var b []byte
			if err = bencodecheck.DecodeBytes(response.Peers, &b); err != nil {
				return nil, tracker.ErrDecode
			}
			peers, err = tracker.DecodePeersCompact(b)
		}
		if err != nil {
			return nil, err
		}
	}
	if len(response.Peers6) > 0 {
		var b6 []byte
		if err := bencodecheck.DecodeBytes(response.Peers6, &b6); err != nil {
			return nil, tracker.ErrDecode
		}
		p6, err := tracker.DecodePeersCompact6(b6)
		if err != nil {
			return nil, err
		}
		peers = append(peers, p6...)
	}
	return peers, nil
}

// fetch GETs rawURL and returns status, headers and the body capped at
// maxResponseLength.
func (t *HTTPTracker) fetch(ctx context.Context, rawURL string) (int, http.Header, []byte, error) {
	httpReq, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	httpReq = httpReq.WithContext(ctx)
	httpReq.Header.Set("User-Agent", t.userAgent)

	resp, err := t.http.Do(httpReq)
	if err != nil {
		return 0, nil, nil, err
	}
	t.log.Debugf("tracker responded %d with %d bytes body", resp.StatusCode, resp.ContentLength)
	defer resp.Body.Close()
	if resp.ContentLength > t.maxResponseLength {
		return 0, resp.Header, nil, fmt.Errorf("tracker response too large: %d", resp.ContentLength)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, t.maxResponseLength))
	return resp.StatusCode, resp.Header, data, err
}

// Scrape fetches swarm totals (BEP 48): the announce URL with its last path
// segment switched to "scrape", passkeys in the query preserved.
func (t *HTTPTracker) Scrape(ctx context.Context, req tracker.ScrapeRequest) (*tracker.ScrapeResponse, error) {
	su := scrapeURL(t.rawURL)
	var sb strings.Builder
	sb.WriteString(su)
	if strings.ContainsRune(su, '?') {
		sb.WriteString("&info_hash=")
	} else {
		sb.WriteString("?info_hash=")
	}
	sb.WriteString(percentEscape(req.Torrent.InfoHash))
	t.log.Debugf("making scrape request to: %q", sb.String())

	code, header, body, err := t.fetch(ctx, sb.String())
	if uerr, ok := err.(*url.Error); ok && uerr.Err == context.Canceled {
		return nil, context.Canceled
	}
	if err != nil {
		return nil, err
	}

	var response scrapeResponse
	if err := bencodecheck.DecodeBytes(body, &response); err != nil {
		if code != 200 {
			return nil, &StatusError{Code: code, Header: header, Body: string(body)}
		}
		return nil, tracker.ErrDecode
	}
	if response.FailureReason != "" {
		return nil, tracker.NewError(response.FailureReason, tracker.RetryInText(response.RetryIn))
	}
	file, ok := response.Files[string(req.Torrent.InfoHash[:])]
	if !ok {
		// Some trackers answer a single entry under an unreusable binary
		// key; accept it when it is the only one.
		if len(response.Files) == 1 {
			for _, f := range response.Files {
				file, ok = f, true
			}
		}
	}
	if !ok {
		return nil, tracker.ErrDecode
	}
	return &tracker.ScrapeResponse{
		Seeders:    file.Complete,
		Leechers:   file.Incomplete,
		Downloaded: file.Downloaded,
	}, nil
}

// scrapeURL rewrites an announce URL into its scrape sibling: a last segment
// that begins with "announce" keeps its ending ("announce.php" becomes
// "scrape.php").
func scrapeURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	slash := strings.LastIndexByte(u.Path, '/') + 1
	ending, announces := strings.CutPrefix(u.Path[slash:], "announce")
	switch {
	case announces:
		u.Path = u.Path[:slash] + "scrape" + ending
	case u.Path == "" || u.Path == "/":
		u.Path = "/scrape"
	default:
		u.Path = strings.TrimSuffix(u.Path, "/") + "/scrape"
	}
	return u.String()
}

// filterExternalIP drops peers matching our own tracker-reported external
// IP, in place and order-preserving, so we never dial ourselves.
func filterExternalIP(peers []*net.TCPAddr, externalIP []byte) []*net.TCPAddr {
	if len(externalIP) == 0 {
		return peers
	}
	kept := peers[:0]
	for _, p := range peers {
		if !p.IP.Equal(net.IP(externalIP)) {
			kept = append(kept, p)
		}
	}
	return kept
}

// peerIDEscape writes the peer id the way common clients do: the unreserved
// characters (A-Z a-z 0-9 - . _ ~) bare, every other byte as %XX. Some private
// trackers read the client prefix from the raw query and answered 403 to a
// prefix written as %2d%71%42...; url.QueryEscape is not used because it turns
// a space into "+".
func peerIDEscape(b [20]byte) string {
	const hexDigits = "0123456789abcdef"
	var sb strings.Builder
	sb.Grow(60)
	for _, c := range b {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			sb.WriteByte(c)
			continue
		}
		sb.WriteByte('%')
		sb.WriteByte(hexDigits[c>>4])
		sb.WriteByte(hexDigits[c&0x0f])
	}
	return sb.String()
}

// percentEscape escapes every byte as %XX: some trackers reject
// url.QueryEscape output, which leaves "safe" characters bare. The info hash
// keeps this form.
func percentEscape(b [20]byte) string {
	var sb strings.Builder
	sb.Grow(60)
	s := hex.EncodeToString(b[:])
	for i := range 20 {
		sb.WriteRune('%')
		sb.WriteByte(s[i*2])
		sb.WriteByte(s[i*2+1])
	}
	return sb.String()
}

// parsePeersDictionary decodes the non-compact peer list form. BEP 3 allows a
// DNS name as "ip": such a peer is skipped, since an address without an IP
// would be dialed on this very host.
func parsePeersDictionary(b bencode.RawMessage) ([]*net.TCPAddr, error) {
	var peers []struct {
		IP   string `bencode:"ip"`
		Port uint16 `bencode:"port"`
	}
	if err := bencodecheck.DecodeBytes(b, &peers); err != nil {
		return nil, tracker.ErrDecode
	}
	addrs := make([]*net.TCPAddr, 0, len(peers))
	for _, p := range peers {
		if ip := net.ParseIP(p.IP); ip != nil {
			addrs = append(addrs, &net.TCPAddr{IP: ip, Port: int(p.Port)})
		}
	}
	return addrs, nil
}
