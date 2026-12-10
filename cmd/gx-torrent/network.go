package main

// network.go: listening port, interfaces, proxy, encryption and IP filter.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/fetchcache"
	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// NetworkOptions mirror Gextto's libtorrent network settings.
type NetworkOptions struct {
	// PortBegin..PortEnd: the first free port is the single peer port (TCP
	// for peers, UDP for the DHT). Zero keeps the engine's port per torrent.
	PortBegin uint16
	PortEnd   uint16
	// ListenInterface is an IP or an interface name for incoming peers.
	ListenInterface string
	// OutgoingInterface binds all outgoing traffic (VPN killswitch).
	OutgoingInterface string
	// Proxy: socks5:// or http:// URL. Disables DHT and UDP trackers.
	Proxy string
	// Encryption: 0 disabled, 1 enabled (default), 2 forced.
	Encryption int
	DHT        bool
	// DHTReadOnly runs the DHT in read-only mode (BEP 43): it does not answer
	// queries and asks not to be added to other nodes' routing tables.
	DHTReadOnly bool
	// DHTBootstrap are the routers used to bootstrap the DHT (comma-separated
	// from Gextto's libtorrent_dht_bootstrap_nodes); empty keeps the engine's defaults.
	DHTBootstrap []string
	PEX          bool
	// UTP adds uTP (UDP) next to TCP for peers; the UDP port is shared with
	// the DHT. UTPOnly dials uTP alone (tests).
	UTP     bool
	UTPOnly bool
	// Holepunch enables BEP 55 holepunching over uTP, so peers behind a NAT
	// can still be reached through a relaying peer.
	Holepunch bool
	// LSD finds peers on the local network (BEP 14 multicast).
	LSD    bool
	UPnP   bool
	NATPMP bool
	// IPFilter is a local file (CIDR, ranges, P2P or eMule format).
	IPFilter string
	// IPFilterTrackers applies the filter to trackers too.
	IPFilterTrackers bool
	// WebSourcesAllowPrivate lets web seeds, magnet xs=/as= sources and
	// torrent-supplied trackers reach private/LAN addresses (off by default,
	// against SSRF from untrusted torrents and feeds).
	WebSourcesAllowPrivate bool
	// LimitLANPeers applies the speed limits to peers on the local network
	// too; off (the default) they transfer at full speed. The settings key
	// limitLANPeersKey changes it at runtime.
	LimitLANPeers bool
	// SeedingOutgoing lets complete torrents dial peers (the default); off,
	// a seed only answers the peers that connect to it. The settings key
	// seedingOutgoingKey changes it at runtime.
	SeedingOutgoing bool
	// UploadTradingShare is the percent of a limited upload that goes first
	// to trading peers (0 = off); uploadTradingShareKey changes it live.
	UploadTradingShare int
	// ClientFilter refuses the clients on ClientFilterList (peer ID prefixes
	// starting with "-", or client names); empty list = the suggested one.
	ClientFilter     bool
	ClientFilterList string
	// BannedIPs is the operator's own ban list (addresses, CIDR blocks, IPv4
	// ranges, comma- or line-separated); bannedIPsKey changes it live.
	BannedIPs string
	// TrackerList appends the trackers of TrackerListURL (empty = the
	// built-in default list) to new public torrents; on by default.
	TrackerList    bool
	TrackerListURL string
	// PeerCountry shows the country of each peer, from GeoIPFile or, when
	// that is empty, from the DB-IP database downloaded every month.
	PeerCountry bool
	GeoIPFile   string
	// MaxRequestsOut/DefaultRequestsOut size the adaptive per-peer request
	// queue (pipelining): the depth starts at DefaultRequestsOut and grows by
	// one per delivered block up to MaxRequestsOut (or the peer's reqq). Zero
	// keeps the engine defaults (250/50). Used by the pipelining harness.
	MaxRequestsOut     int
	DefaultRequestsOut int
}

// resolveInterface turns an interface name or IP into an IPv4 address.
func resolveInterface(name string) (net.IP, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	if ip := net.ParseIP(name); ip != nil {
		return ip, nil
	}
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, fmt.Errorf("interface %s: %w", name, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
			return ipnet.IP.To4(), nil
		}
	}
	return nil, fmt.Errorf("interface %s has no IPv4 address", name)
}

// choosePeerPort returns the first port of the range free for both TCP and
// UDP on the listen address. An unspecified host is probed as dual-stack, the
// same binding the engine will use (F4 IPv6).
func choosePeerPort(host string, begin, end uint16) (int, error) {
	if end < begin {
		end = begin
	}
	probeHost := host
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		probeHost = ""
	}
	for port := int(begin); port <= int(end); port++ {
		address := net.JoinHostPort(probeHost, fmt.Sprint(port))
		tcp, err := net.Listen("tcp", address)
		if err != nil {
			continue
		}
		udp, err := net.ListenPacket("udp", address)
		tcp.Close()
		if err != nil {
			continue
		}
		udp.Close()
		return port, nil
	}
	return 0, fmt.Errorf("no free port in %d-%d", begin, end)
}

// prepareNetwork resolves the listen address and the shared port once at
// start; session restarts reuse them.
func (d *Daemon) prepareNetwork() error {
	n := d.opts.Network
	host := "0.0.0.0"
	if ip, err := resolveInterface(n.ListenInterface); err != nil {
		return err
	} else if ip != nil {
		host = ip.String()
	}
	d.listenHost = host
	if n.PortBegin > 0 {
		port, err := choosePeerPort(host, n.PortBegin, n.PortEnd)
		if err != nil {
			return err
		}
		d.peerPort = port
	}
	if n.OutgoingInterface != "" {
		if _, err := resolveInterface(n.OutgoingInterface); err != nil {
			// Killswitch: the session still starts, but nothing goes out
			// until the interface has an address.
			logfError("outgoing interface %s is not available (%v): no traffic until it comes up", n.OutgoingInterface, err)
		}
	}
	return nil
}

// applyNetwork fills the engine configuration.
func (d *Daemon) applyNetwork(cfg *torrent.Config) {
	n := d.opts.Network
	cfg.Host = d.listenHost
	if d.peerPort > 0 {
		cfg.ListenPort = uint16(d.peerPort)
		cfg.DHTPort = uint16(d.peerPort)
	}
	cfg.DHTHost = d.listenHost
	cfg.DHTEnabled = n.DHT
	cfg.DHTReadOnly = n.DHTReadOnly
	if len(n.DHTBootstrap) > 0 {
		cfg.DHTBootstrapNodes = n.DHTBootstrap
	}
	cfg.PEXEnabled = n.PEX
	cfg.OutgoingInterface = n.OutgoingInterface
	if n.MaxRequestsOut > 0 {
		cfg.MaxRequestsOut = n.MaxRequestsOut
	}
	if n.DefaultRequestsOut > 0 {
		cfg.DefaultRequestsOut = n.DefaultRequestsOut
	}
	if n.OutgoingInterface != "" {
		// The DHT is UDP: bind it to the VPN address or turn it off.
		if ip, err := resolveInterface(n.OutgoingInterface); err == nil {
			cfg.DHTHost = ip.String()
		} else {
			cfg.DHTEnabled = false
		}
	}
	cfg.UTP = n.UTP && d.peerPort > 0 && n.Proxy == ""
	cfg.UTPOnly = n.UTPOnly
	// Holepunching is uTP-only (it punches UDP mappings), so it follows uTP.
	cfg.Holepunch = n.Holepunch && cfg.UTP
	if n.OutgoingInterface != "" {
		// uTP shares the DHT socket, bound to the VPN address: without it,
		// UDP must not leave by another route.
		if _, err := resolveInterface(n.OutgoingInterface); err != nil {
			cfg.UTP = false
		}
	}
	cfg.Proxy = n.Proxy
	if n.Proxy != "" {
		// UDP cannot go through the proxy and must not leak around it.
		cfg.DHTEnabled = false
	}
	switch n.Encryption {
	case 0:
		cfg.DisableOutgoingEncryption = true
		cfg.ForceOutgoingEncryption = false
		cfg.ForceIncomingEncryption = false
	case 2:
		cfg.DisableOutgoingEncryption = false
		cfg.ForceOutgoingEncryption = true
		cfg.ForceIncomingEncryption = true
	default:
		cfg.DisableOutgoingEncryption = false
		cfg.ForceOutgoingEncryption = false
		cfg.ForceIncomingEncryption = false
	}
	cfg.BlocklistEnabledForTrackers = n.IPFilterTrackers
	cfg.WebSourcesAllowPrivate = n.WebSourcesAllowPrivate
	cfg.LimitLocalPeers = d.limitLANPeers()
	cfg.NoSeedingOutgoingConnections = !d.seedingOutgoing()
	cfg.UploadTradingShare = d.uploadTradingShare()
	cfg.ClientFilter = d.effectiveClientFilter()
	cfg.BlocklistEnabledForIncomingConnections = true
	cfg.BlocklistEnabledForOutgoingConnections = true
}

// ipFilterFileStamp identifies a filter file version as path|size|mtime.
func ipFilterFileStamp(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano()), nil
}

// loadIPFilterLocked (re)loads the IP filter into the session. While the file
// is unchanged the rules parsed for the previous session are reused; otherwise
// the file is streamed into the parser without holding it in memory.
func (d *Daemon) loadIPFilterLocked(path string) (int, error) {
	if path == "" || d.session == nil {
		return 0, nil
	}
	stamp, err := ipFilterFileStamp(path)
	if err != nil {
		return 0, err
	}
	var rules int
	if d.ipFilterStamp != "" && d.ipFilterStamp == stamp {
		rules = d.session.SetBlocklistRules(d.ipFilterSet)
	} else {
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		rules, err = d.session.LoadBlocklist(f)
		f.Close()
		if err != nil {
			return 0, err
		}
		d.ipFilterSet = d.session.BlocklistRules()
	}
	d.ipFilterStamp = stamp
	d.ipFilterRules = rules
	d.ipFilterPath = path
	return rules, nil
}

func (d *Daemon) loadIPFilter(path string) (int, error) {
	d.mu.Lock()
	if path == "" {
		path = d.ipFilterPath
	}
	if path == "" {
		path = d.opts.Network.IPFilter
	}
	// A manual reload must bypass the cache: the operator may have edited the
	// file without changing its path.
	d.ipFilterStamp = ""
	d.mu.Unlock()

	// Stat, read, parse and engine load can take seconds on a large list, so
	// none of them runs under d.mu. Only the published fields are written
	// under the lock. If a session restart replaces the session in the
	// meantime, redo the load on the new one rather than publishing rules to
	// a session that is about to be closed.
	for attempt := 0; attempt < 2; attempt++ {
		d.mu.Lock()
		session := d.session
		d.mu.Unlock()
		if session == nil {
			logf("IP filter loaded: 0 rules from %s", path)
			return 0, nil
		}
		stamp, err := ipFilterFileStamp(path)
		if err != nil {
			return 0, err
		}
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		rules, err := session.LoadBlocklist(f)
		f.Close()
		if err != nil {
			return 0, err
		}
		set := session.BlocklistRules()
		d.mu.Lock()
		if d.session != session {
			d.mu.Unlock()
			continue
		}
		d.ipFilterSet, d.ipFilterStamp = set, stamp
		d.ipFilterRules, d.ipFilterPath = rules, path
		d.mu.Unlock()
		logf("IP filter loaded: %d rules from %s", rules, path)
		return rules, nil
	}
	return 0, fmt.Errorf("the session was replaced while loading the IP filter %s", path)
}

// ipFilterFetchTimeout bounds the download of an IP filter list.
const ipFilterFetchTimeout = 60 * time.Second

// errIPFilterNotModified: the server answered 304, the list is the copy already
// loaded and nothing has to be downloaded, parsed or swapped.
var errIPFilterNotModified = errors.New("the IP filter has not changed on the server")

// ipFilterMetaPath is the sidecar that remembers what the server said about the
// last downloaded list (ETag, Last-Modified), so the next refresh asks whether
// it changed instead of downloading it again.
func (d *Daemon) ipFilterMetaPath() string {
	return filepath.Join(d.opts.DataDir, "ipfilter.meta.json")
}

// fetchIPFilterURL downloads an IP filter list (plain or gzip), stores it in the
// daemon data directory and returns the local path. It lets the page load a
// filter straight from a URL, like Gextto does. A list the server reports as
// unchanged returns errIPFilterNotModified and leaves the stored copy alone.
func (d *Daemon) fetchIPFilterURL(rawURL string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ipFilterFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "gx-torrent")
	// Ask only when there is a copy of this same address to compare with.
	metaPath := d.ipFilterMetaPath()
	fetchcache.Load(metaPath).Apply(req, rawURL)
	// The filter list is fetched like every other engine download: through the
	// configured proxy or VPN interface, never around it.
	client := &http.Client{Transport: torrent.HTTPTransport()}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if fetchcache.NotModified(resp) {
		return "", errIPFilterNotModified
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return "", err
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		reader, gzErr := gzip.NewReader(bytes.NewReader(data))
		if gzErr != nil {
			return "", gzErr
		}
		defer reader.Close()
		if data, err = io.ReadAll(io.LimitReader(reader, 256<<20)); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(d.opts.DataDir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(d.opts.DataDir, "ipfilter.dat")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	// Remember what this answer said, for the next refresh. A server that sends
	// no validators clears the sidecar, and the next refresh downloads again.
	_ = fetchcache.From(resp, rawURL).Save(metaPath)
	return path, nil
}

// seedingOutgoingKey is the settings.json key of "seeds dial peers too"
// (libtorrent's seeding_outgoing_connections).
const seedingOutgoingKey = "seeding-outgoing-connections"

// seedingOutgoing reports whether complete torrents dial peers: the saved
// setting, or the start-up flag when nothing is saved.
func (d *Daemon) seedingOutgoing() bool {
	return d.settingBool(seedingOutgoingKey, d.opts.Network.SeedingOutgoing)
}

// limitLANPeersKey is the settings.json key of "apply the speed limits to
// peers on the local network" (qBittorrent's limit_lan_peers).
const limitLANPeersKey = "limit-lan-peers"

// limitLANPeers reports whether the speed limits apply to LAN peers: the
// saved setting, or the start-up flag when nothing is saved.
func (d *Daemon) limitLANPeers() bool {
	return d.settingBool(limitLANPeersKey, d.opts.Network.LimitLANPeers)
}
