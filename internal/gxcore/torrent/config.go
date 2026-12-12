package torrent

import (
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage"
)

// Client identity: peer id prefix, handshake client string and tracker user
// agent all derive from the build version.
var (
	publicPeerIDPrefix                    = "-GX" + Version + "-"
	publicExtensionHandshakeClientVersion = "gx-core " + Version
	trackerHTTPPublicUserAgent            = "gx-core/" + Version
)

func init() {
	metainfo.Creator = publicExtensionHandshakeClientVersion
}

// SetCreator changes the "created by" field of .torrent files minted after
// this call. The daemon sets it to the announced client identity.
func SetCreator(value string) {
	if strings.TrimSpace(value) != "" {
		metainfo.Creator = value
	}
}

// Config tunes a Session. Copy DefaultConfig and adjust — never use the zero
// value. Field names and yaml tags are the daemon's settings contract:
// renaming either breaks stored configurations.
type Config struct {
	// Storage: where torrent bytes live.
	// Database file to save resume data.
	Database string `yaml:"database"`
	// DataDir is where files are downloaded.
	// Effective only when default storage provider is used.
	DataDir string `yaml:"data-dir"`
	// If true, torrent files are saved into <data_dir>/<torrent_id>/<torrent_name>.
	// Useful if downloading the same torrent from multiple sources.
	// Effective only when default storage provider is used.
	DataDirIncludesTorrentID bool `yaml:"data-dir-includes-torrent-id"`
	// Host to listen for TCP Acceptor. Port is computed automatically
	Host string `yaml:"host"`
	// New torrents will be listened at selected port in this range.
	PortBegin uint16 `yaml:"port-begin"`
	PortEnd   uint16 `yaml:"port-end"`
	// At start, client will set max open files limit to this number. (like "ulimit -n" command)
	MaxOpenFiles uint64 `yaml:"max-open-files"`
	// Enable peer exchange protocol.
	PEXEnabled bool `yaml:"pex-enabled"`
	// Resume data (bitfield & stats) are saved to disk at interval to keep IO lower.
	ResumeWriteInterval time.Duration `yaml:"resume-write-interval"`
	// Peer id is prefixed with this string. See BEP 20. Remaining bytes of peer id will be randomized.
	// PublicPeerIDPrefix applies to every torrent; PrivatePeerIDPrefix only to
	// private torrents (a tracker whitelist sometimes wants a different one).
	PublicPeerIDPrefix  string `yaml:"public-peer-id-prefix"`
	PrivatePeerIDPrefix string `yaml:"private-peer-id-prefix"`
	// Client version sent in the BEP 10 handshake and the tracker User-Agent.
	PublicExtensionHandshakeClientVersion string `yaml:"public-extension-handshake-client-version"`
	PublicTrackerHTTPUserAgent            string `yaml:"public-tracker-http-user-agent"`
	// Client version that is sent in BEP 10 handshake message.
	// Only applies to private torrents.
	PrivateExtensionHandshakeClientVersion string `yaml:"private-extension-handshake-client-version"`
	// Anonymous mode masks what peers and public trackers see: the peer id
	// loses the version, the extension handshake carries no client version and
	// public trackers get no client User-Agent. Private trackers keep their
	// configured agent, as qBittorrent does. It does not hide the IP address.
	AnonymousMode bool `yaml:"anonymous-mode"`

	// URL to the blocklist file in CIDR format.
	BlocklistURL string `yaml:"blocklist-url"`
	// When to refresh blocklist
	BlocklistUpdateInterval time.Duration `yaml:"blocklist-update-interval"`
	// HTTP timeout for downloading blocklist
	BlocklistUpdateTimeout time.Duration `yaml:"blocklist-update-timeout"`
	// Do not contact tracker if it's IP is blocked
	BlocklistEnabledForTrackers bool `yaml:"blocklist-enabled-for-trackers"`
	// Do not connect to peer if it's IP is blocked
	BlocklistEnabledForOutgoingConnections bool `yaml:"blocklist-enabled-for-outgoing-connections"`
	// Do not accept connections from peer if it's IP is blocked
	BlocklistEnabledForIncomingConnections bool `yaml:"blocklist-enabled-for-incoming-connections"`
	// Do not accept response larger than this size
	BlocklistMaxResponseSize int64 `yaml:"blocklist-max-response-size"`
	// Time to wait when adding torrent with AddURI().
	TorrentAddHTTPTimeout time.Duration `yaml:"torrent-add-http-timeout"`
	// Maximum allowed size to be received by metadata extension.
	MaxMetadataSize uint `yaml:"max-metadata-size"`
	// Maximum allowed size to be read when adding torrent.
	MaxTorrentSize uint `yaml:"max-torrent-size"`
	// Maximum allowed number of pieces in a torrent. It is a guard against a
	// hostile or broken info dict, not a practical ceiling: a 4K season pack of
	// a few hundred gigabytes carries hundreds of thousands of pieces, and the
	// sizes that really bound it are MaxTorrentSize and MaxMetadataSize (a
	// 10 MiB .torrent can describe at most ~524k SHA-1 pieces). The old 64 Ki
	// default refused genuine packs with "too many pieces".
	MaxPieces uint32 `yaml:"max-pieces"`
	// Maximum allowed number of files in a torrent, the same guard for the
	// file list as MaxPieces is for the piece list: a 10 MiB info dict can
	// declare hundreds of thousands of tiny files, and allocating them all
	// (open files, allocator entries, duplicate-name scans) exhausts the
	// host. A non-zero value is plumbed into the metainfo parser (Limits),
	// so it is the effective ceiling above and below the parser default;
	// zero leaves that default (100000 files) in force.
	MaxFiles uint32 `yaml:"max-files"`
	// Time to wait when resolving host names for trackers and peers.
	DNSResolveTimeout time.Duration `yaml:"dns-resolve-timeout"`
	// CookieJar, when set, supplies the cookies for the .torrent/metadata
	// downloads (addURL, the magnet xs=/as= sources) and the web seed fetches.
	// It is used by the daemon's qBittorrent-compatible cookie API. Not serialized.
	CookieJar http.CookieJar `yaml:"-"`

	// Networking: single port, uTP, holepunch, egress control.
	// ListenPort, when non-zero, is the single TCP port shared by all
	// torrents. Zero keeps one port per torrent, the classic behaviour.
	ListenPort uint16 `yaml:"listen-port"`
	// UTP accepts and dials peers over uTP too. It needs
	// ListenPort: the UDP port is shared with the DHT.
	UTP bool `yaml:"utp"`
	// UTPOnly dials peers over uTP alone (tests); by default uTP and TCP are
	// tried together and the first to connect wins.
	UTPOnly bool `yaml:"utp-only"`
	// Holepunch advertises and honors the BEP 55 ut_holepunch extension, so a
	// peer behind a NAT can still be reached through a relaying peer. It needs
	// UTP and works best with PEX enabled.
	Holepunch bool `yaml:"holepunch"`
	// Preallocate reserves the full size of new files instead of creating
	// them sparse.
	Preallocate bool `yaml:"preallocate"`
	// Mmap serves torrent files from a shared memory mapping on Linux: writes
	// become asynchronous page-cache writes (memcpy) and reads avoid a
	// syscall. It falls back to plain files elsewhere or on mapping failure.
	Mmap bool `yaml:"mmap"`
	// OutgoingInterface binds every outgoing connection to an interface name
	// or local IPv4 (VPN killswitch): when it has no address,
	// nothing is sent.
	OutgoingInterface string `yaml:"outgoing-interface"`
	// Proxy routes peers, trackers and web seeds through a proxy:
	// socks5://[user:pass@]host:port or http://[user:pass@]host:port. UDP
	// trackers are disabled while it is set.
	Proxy string `yaml:"proxy"`

	// Selection: which files to fetch.
	// FileSelection returns, for a torrent ID, the files to skip (one flag
	// per non-padding file, true = do not download). Skipped files are kept
	// in PartsDir/<id> instead of the save path. It is called
	// from the torrent goroutine and must not block on the session.
	//
	// FileSelection is the legacy skip/download-only contract; FilePriorities
	// (below) takes precedence when both are set.
	FileSelection func(torrentID string) []bool `yaml:"-"`
	// FilePriorities returns, for a torrent ID, one priority per non-padding
	// file on the libtorrent/qBittorrent 0..7 scale: 0 = skip, 1..4 = normal,
	// 5..7 = high (downloaded before the rest). A short slice or nil means
	// "normal". Like FileSelection it is called from the torrent goroutine and
	// must not block. The engine only reads the returned slice.
	FilePriorities func(torrentID string) []int `yaml:"-"`
	// PartsDir holds the pieces of skipped files that border wanted ones.
	PartsDir string `yaml:"parts-dir"`

	// Limits and behavior.
	// Global download speed limit in KB/s.
	SpeedLimitDownload int64 `yaml:"speed-limit-download"`
	// Global upload speed limit in KB/s.
	SpeedLimitUpload int64 `yaml:"speed-limit-upload"`
	// LimitLocalPeers applies the speed limits to peers on the local network
	// too (loopback, link-local and private addresses, IPv6 ULA included). Off,
	// the default, LAN peers transfer at full speed, as in libtorrent and
	// qBittorrent: the limits exist for the internet line.
	LimitLocalPeers bool `yaml:"limit-local-peers"`
	// NoSeedingOutgoingConnections stops a complete torrent from dialing
	// peers: it only answers the ones that connect to it, as libtorrent's
	// seeding_outgoing_connections=false. Useful behind a router with few
	// NAT slots or a line that counts connections; off, the default, a seed
	// keeps seedDialBudget outgoing connections to find leechers.
	NoSeedingOutgoingConnections bool `yaml:"no-seeding-outgoing-connections"`
	// UploadTradingShare is the percent of a limited upload that goes first to
	// trading peers (peers of a torrent still downloading that send data back)
	// when seeding peers want the same bandwidth; the rest goes to seeding.
	// 0 (the default) is automatic: no fixed split, each trading peer weighs
	// more the more it sends back (reciprocityWeight). It only matters when an
	// upload limit is in place — always, with automatic speed.
	UploadTradingShare int `yaml:"upload-trading-share"`
	// ClientFilter lists the clients refused as peers: a rule starting with
	// "-" is a peer ID prefix ("-XL"), any other rule is looked for in the
	// client name the peer announces. Empty turns the filter off.
	ClientFilter []string `yaml:"client-filter"`
	// Start torrent automatically if it was running when previous session was closed.
	ResumeOnStartup bool `yaml:"resume-on-startup"`
	// Check each torrent loop for aliveness. Helps to detect bugs earlier.
	HealthCheckInterval time.Duration `yaml:"health-check-interval"`
	// If torrent loop is stuck for more than this duration. Program crashes with stacktrace.
	HealthCheckTimeout time.Duration `yaml:"health-check-timeout"`
	// The unix permission of created files, execute bit is removed for files.
	// Effective only when default storage provider is used.
	FilePermissions fs.FileMode `yaml:"file-permissions"`

	// RPC server (daemon control plane).
	// Enable RPC server
	RPCEnabled bool `yaml:"rpc-enabled"`
	// Host to listen for RPC server
	RPCHost string `yaml:"rpc-host"`
	// Listen port for RPC server
	RPCPort int `yaml:"rpc-port"`
	// Time to wait for ongoing requests before shutting down RPC HTTP server.
	RPCShutdownTimeout time.Duration `yaml:"rpc-shutdown-timeout"`

	// DHT node.
	// Enable DHT node.
	DHTEnabled bool `yaml:"dht-enabled"`
	// DHT node will listen on this IP.
	DHTHost string `yaml:"dht-host"`
	// DHTReadOnly runs the DHT node read-only (BEP 43): it does not answer
	// queries and asks other nodes not to add it to their routing tables.
	DHTReadOnly bool `yaml:"dht-read-only"`
	// DHT node will listen on this UDP port.
	DHTPort uint16 `yaml:"dht-port"`
	// DHT announce interval
	DHTAnnounceInterval time.Duration `yaml:"dht-announce-interval"`
	// Minimum announce interval when announcing to DHT.
	DHTMinAnnounceInterval time.Duration `yaml:"dht-min-announce-interval"`
	// Known routers to bootstrap local DHT node.
	DHTBootstrapNodes []string `yaml:"dht-bootstrap-nodes"`

	// Trackers.
	// Number of peer addresses to request in announce request.
	TrackerNumWant int `yaml:"tracker-num-want"`
	// AnnounceAllInTier contacts every tracker of a tier in parallel and merges
	// the peers (qBittorrent's "always announce to all trackers in a tier").
	// Tiers themselves already announce in parallel: one announcer per tier.
	AnnounceAllInTier bool `yaml:"announce-all-in-tier"`
	// Time to wait for announcing stopped event.
	// Stopped event is sent to the tracker when torrent is stopped.
	TrackerStopTimeout time.Duration `yaml:"tracker-stop-timeout"`
	// When the client needs new peer addresses to connect, it ask to the tracker.
	// To prevent spamming the tracker an interval is set to wait before the next announce.
	TrackerMinAnnounceInterval time.Duration `yaml:"tracker-min-announce-interval"`
	// Total time to wait for response to be read.
	// This includes ConnectTimeout and TLSHandshakeTimeout.
	TrackerHTTPTimeout time.Duration `yaml:"tracker-http-timeout"`
	// User agent sent when communicating with HTTP trackers.
	// Only applies to private torrents.
	TrackerHTTPPrivateUserAgent string `yaml:"tracker-http-private-user-agent"`
	// Max number of bytes in a tracker response.
	TrackerHTTPMaxResponseSize uint `yaml:"tracker-http-max-response-size"`
	// Check and validate TLS ceritificates.
	TrackerHTTPVerifyTLS bool `yaml:"tracker-http-verify-tls"`

	// Peers: slots, queues and timeouts.
	// Number of unchoked peers.
	UnchokedPeers int `yaml:"unchoked-peers"`
	// Number of optimistic unchoked peers.
	OptimisticUnchokedPeers int `yaml:"optimistic-unchoked-peers"`
	// Max number of blocks allowed to be queued without dropping any.
	MaxRequestsIn int `yaml:"max-requests-in"`
	// Max number of blocks requested from a peer but not received yet.
	// `rreq` value from extended handshake cannot exceed this limit.
	MaxRequestsOut int `yaml:"max-requests-out"`
	// Number of bloks requested from peer if it does not send `rreq` value in extended handshake.
	DefaultRequestsOut int `yaml:"default-requests-out"`
	// Time to wait for a requested block to be received before marking peer as snubbed
	RequestTimeout time.Duration `yaml:"request-timeout"`
	// Max number of running downloads on piece in endgame mode, snubbed and choed peers don't count
	EndgameMaxDuplicateDownloads int `yaml:"endgame-max-duplicate-downloads"`
	// Max number of outgoing connections to dial
	MaxPeerDial int `yaml:"max-peer-dial"`
	// PreferLocalPeers pops the addresses on our own networks (loopback, the
	// private, link-local and unique-local ranges) before every remote one,
	// whatever BEP 40 says: a peer on the LAN costs the line nothing.
	PreferLocalPeers bool `yaml:"prefer-local-peers"`
	// Max number of incoming connections to accept
	MaxPeerAccept int `yaml:"max-peer-accept"`
	// PeerTurnover is the fraction of a downloading torrent's peers closed every
	// PeerTurnoverInterval while the torrent sits at its connection cap with
	// addresses still queued and downloads below PeerTurnoverCutoff of the
	// best rate it reached: the slowest ones make room for untried peers, as
	// libtorrent's peer_turnover does. 0 disables it.
	PeerTurnover         float64       `yaml:"peer-turnover"`
	PeerTurnoverInterval time.Duration `yaml:"peer-turnover-interval"`
	PeerTurnoverCutoff   float64       `yaml:"peer-turnover-cutoff"`
	// Running metadata downloads, snubbed peers don't count
	ParallelMetadataDownloads int `yaml:"parallel-metadata-downloads"`
	// Time to wait for TCP connection to open.
	PeerConnectTimeout time.Duration `yaml:"peer-connect-timeout"`
	// Time to wait for BitTorrent handshake to complete.
	PeerHandshakeTimeout time.Duration `yaml:"peer-handshake-timeout"`
	// When peer has started to send piece block, if it does not send any bytes in PieceReadTimeout, the connection is closed.
	PieceReadTimeout time.Duration `yaml:"piece-read-timeout"`
	// Max number of peer addresses to keep in connect queue.
	MaxPeerAddresses int `yaml:"max-peer-addresses"`
	// Number of allowed-fast messages to send after handshake.
	AllowedFastSet int `yaml:"allowed-fast-set"`

	// Disk IO: caches and parallelism.
	// Number of bytes to read when a piece is requested by a peer.
	ReadCacheBlockSize int64 `yaml:"read-cache-block-size"`
	// Number of cached bytes for piece read requests.
	ReadCacheSize int64 `yaml:"read-cache-size"`
	// Read bytes for a piece part expires after duration.
	ReadCacheTTL time.Duration `yaml:"read-cache-ttl"`
	// Number of read operations to do in parallel.
	ParallelReads uint `yaml:"parallel-reads"`
	// Number of write operations to do in parallel.
	ParallelWrites uint `yaml:"parallel-writes"`
	// Number of bytes allocated in memory for downloading piece data.
	WriteCacheSize int64 `yaml:"write-cache-size"`

	// Encryption policy.
	// When the client want to connect a peer, first it tries to do encrypted handshake.
	// If it does not work, it connects to same peer again and does unencrypted handshake.
	// This behavior can be changed via this variable.
	DisableOutgoingEncryption bool `yaml:"disable-outgoing-encryption"`
	// Dial only encrypted connections.
	ForceOutgoingEncryption bool `yaml:"force-outgoing-encryption"`
	// Do not accept unencrypted connections.
	ForceIncomingEncryption bool `yaml:"force-incoming-encryption"`

	// Webseeds.
	// TCP connect timeout for WebSeed sources
	WebseedDialTimeout time.Duration `yaml:"webseed-dial-timeout"`
	// TLS handshake timeout for WebSeed sources
	WebseedTLSHandshakeTimeout time.Duration `yaml:"webseed-tls-handshake-timeout"`
	// HTTP header timeout for WebSeed sources
	WebseedResponseHeaderTimeout time.Duration `yaml:"webseed-response-header-timeout"`
	// HTTP body read timeout for WebSeed sources
	WebseedResponseBodyReadTimeout time.Duration `yaml:"webseed-response-body-read-timeout"`
	// Retry interval for restarting failed downloads
	WebseedRetryInterval time.Duration `yaml:"webseed-retry-interval"`
	// Verify TLS certificate for WebSeed URLs
	WebseedVerifyTLS bool `yaml:"webseed-verify-tls"`
	// WebSourcesAllowPrivate lets the URLs that come from torrent or magnet
	// data — web seeds (url-list, ws=), xs=/as= metadata sources and trackers —
	// reach private, loopback and link-local addresses. Off by default: a magnet
	// from an RSS feed must not make the client request services on the LAN (SSRF).
	WebSourcesAllowPrivate bool `yaml:"web-sources-allow-private"`
	// Limit the number of WebSeed sources in torrent.
	WebseedMaxSources int `yaml:"webseed-max-sources"`
	// Number of maximum simulateous downloads from WebSeed sources.
	WebseedMaxDownloads int `yaml:"webseed-max-downloads"`

	// Hooks and overrides.
	// Shell command to execute on torrent completion.
	OnCompleteCmd []string `yaml:"on-complete-cmd"`

	// Replace default log handler
	CustomLogHandler logger.Handler `yaml:"-"`
	// Replace default storage provider
	CustomStorage storage.Provider `yaml:"-"`

	// Enable debugging
	Debug bool `yaml:"debug"`
}

// DefaultConfig seeds every Session. Copy it and adjust — never use the zero
// value. The values below are behavior: changing any of them changes what
// operators get out of the box.
var DefaultConfig = Config{
	// Session
	Database:                               "$HOME/gx-core/session.db",
	DataDir:                                "$HOME/gx-core/data",
	DataDirIncludesTorrentID:               true,
	Host:                                   "0.0.0.0",
	PortBegin:                              20000,
	PortEnd:                                30000,
	MaxOpenFiles:                           10240,
	PEXEnabled:                             true,
	ResumeWriteInterval:                    30 * time.Second,
	PublicPeerIDPrefix:                     "-GX" + Version + "-",
	PrivatePeerIDPrefix:                    "-GX" + Version + "-",
	PublicExtensionHandshakeClientVersion:  "gx-core " + Version,
	PrivateExtensionHandshakeClientVersion: "gx-core " + Version,
	BlocklistUpdateInterval:                24 * time.Hour,
	BlocklistUpdateTimeout:                 10 * time.Minute,
	BlocklistEnabledForTrackers:            true,
	BlocklistEnabledForOutgoingConnections: true,
	BlocklistEnabledForIncomingConnections: true,
	BlocklistMaxResponseSize:               100 << 20,
	TorrentAddHTTPTimeout:                  30 * time.Second,
	MaxMetadataSize:                        30 << 20,
	MaxTorrentSize:                         10 << 20,
	MaxPieces:                              2 << 20,
	MaxFiles:                               100000,
	DNSResolveTimeout:                      5 * time.Second,
	ResumeOnStartup:                        true,
	HealthCheckInterval:                    10 * time.Second,
	HealthCheckTimeout:                     60 * time.Second,
	FilePermissions:                        0o750,

	// RPC Server
	RPCEnabled:         true,
	RPCHost:            "127.0.0.1",
	RPCPort:            7246,
	RPCShutdownTimeout: 5 * time.Second,

	// Tracker
	TrackerNumWant:              200,
	AnnounceAllInTier:           true,
	TrackerStopTimeout:          5 * time.Second,
	TrackerMinAnnounceInterval:  time.Minute,
	TrackerHTTPTimeout:          10 * time.Second,
	PublicTrackerHTTPUserAgent:  "gx-core/" + Version,
	TrackerHTTPPrivateUserAgent: "gx-core/" + Version,
	TrackerHTTPMaxResponseSize:  2 << 20,
	TrackerHTTPVerifyTLS:        true,

	// DHT node
	DHTEnabled:          true,
	DHTHost:             "0.0.0.0",
	DHTPort:             7246,
	DHTAnnounceInterval: 30 * time.Minute,
	// DHTMinAnnounceInterval is how often the DHT is asked again while the
	// torrent still needs peers: it is the cold-start retry. The engine
	// announces immediately at start, then at this interval until it finds
	// peers (a fresh DHT routing table takes ~30 s to fill) and drops to
	// DHTAnnounceInterval once peers are connected. Before it was 1 minute,
	// which made a tracker-less magnet wait ~75 s for metadata.
	DHTMinAnnounceInterval: 15 * time.Second,
	DHTBootstrapNodes: []string{
		"router.bittorrent.com:6881",
		"dht.transmissionbt.com:6881",
		"router.utorrent.com:6881",
		"dht.libtorrent.org:25401",
		"dht.aelitis.com:6881",
	},

	// Peer
	UnchokedPeers:                3,
	OptimisticUnchokedPeers:      1,
	MaxRequestsIn:                250,
	MaxRequestsOut:               250,
	DefaultRequestsOut:           50,
	RequestTimeout:               20 * time.Second,
	EndgameMaxDuplicateDownloads: 20,
	MaxPeerDial:                  80,
	MaxPeerAccept:                20,
	PeerTurnover:                 0,
	PeerTurnoverInterval:         5 * time.Minute,
	PeerTurnoverCutoff:           0.9,
	ParallelMetadataDownloads:    2,
	PeerConnectTimeout:           5 * time.Second,
	PeerHandshakeTimeout:         10 * time.Second,
	PieceReadTimeout:             30 * time.Second,
	MaxPeerAddresses:             2000,
	AllowedFastSet:               10,

	// IO
	ReadCacheBlockSize: 128 << 10,
	ReadCacheSize:      256 << 20,
	ReadCacheTTL:       1 * time.Minute,
	ParallelReads:      1,
	ParallelWrites:     1,
	WriteCacheSize:     1 << 30,

	// Webseed settings
	WebseedDialTimeout:             10 * time.Second,
	WebseedTLSHandshakeTimeout:     10 * time.Second,
	WebseedResponseHeaderTimeout:   10 * time.Second,
	WebseedResponseBodyReadTimeout: 10 * time.Second,
	WebseedRetryInterval:           time.Minute,
	WebseedVerifyTLS:               true,
	WebseedMaxSources:              10,
	WebseedMaxDownloads:            4,
}
