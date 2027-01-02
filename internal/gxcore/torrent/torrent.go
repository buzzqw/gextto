package torrent

import (
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/acceptor"
	"github.com/buzzqw/gextto/internal/gxcore/internal/addrlist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/allocator"
	"github.com/buzzqw/gextto/internal/gxcore/internal/announcer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bandwidth"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/blocklist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bufferpool"
	"github.com/buzzqw/gextto/internal/gxcore/internal/externalip"
	"github.com/buzzqw/gextto/internal/gxcore/internal/handshaker/incominghandshaker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/handshaker/outgoinghandshaker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/infodownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/merkle"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/mse"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/pexlist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecedownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecepicker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecewriter"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage"
	"github.com/buzzqw/gextto/internal/gxcore/internal/suspendchan"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/unchoker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/urldownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/verifier"
	"github.com/buzzqw/gextto/internal/gxcore/internal/webseedsource"
	"github.com/rcrowley/go-metrics"
)

// torrent is one download: its metadata, files, pieces, peers and every
// worker driving them. All mutable state belongs to the run() goroutine;
// other goroutines reach it through commands, queries, or the documented
// locks/atomics on individual fields.
type torrent struct {
	// lastTurnover and turnoverPeak drive the peer turnover (torrent_evict.go):
	// when it last ran and the best download rate seen while downloading.
	lastTurnover time.Time
	turnoverPeak float64

	session *Session
	id      string
	addedAt time.Time

	// Identity: info hash, trackers, magnet extras, display name.
	infoHash [20]byte
	// infoHashStr is the rendered hex form of infoHash, built once at
	// construction so every event does not re-encode it. Hand-built torrents
	// (tests) leave it empty and baseEvent falls back to encoding.
	infoHashStr string
	trackers    []tracker.Tracker
	rawTrackers [][]string
	fixedPeers  []string
	name        string
	// displayName is the rename override (qBittorrent torrents/rename), empty
	// when the torrent was never renamed. nameMu guards it: it is read from
	// several goroutines.
	displayName string
	nameMu      sync.RWMutex

	// hasV2Hint remembers a btmh-identified magnet while its info dict is
	// unknown; Info.HasV2 rules once known.
	hasV2Hint bool

	// selectOnly is the engine-side BEP 53 "so" seed (non-padding indices),
	// authoritative until Config.FileSelection speaks. The daemon may clear
	// it live, hence the mutex.
	selectOnly   []int
	selectOnlyMu sync.Mutex

	// Storage, port and metadata. infoPtr is atomic: published once by the
	// run loop, read lock-free from anywhere — never touch the field. port is
	// atomic because announcer goroutines read it while the run loop rebinds
	// it; use getPort/setPort instead of touching the field.
	storage storage.Storage
	port    atomic.Int64
	infoPtr atomic.Pointer[metainfo.Info]

	// pieceLayers carries the v2 top-level layers for export and serving.
	pieceLayers map[string][]byte

	// BEP 52 hash-fetch state: v2 magnets learn per-file layers from peers
	// before any piece builds or verifies.
	v2LayerFiles  []*v2LayerFile
	v2LayerByRoot map[string]*v2LayerFile
	v2Trees       map[string]*merkle.LayerTree
	// v2FilePiecePrefix[i] is the global piece index of V2Files[i]; it is
	// built once by initV2Layers and used by v2FilePieceRange on the hot
	// per-piece/per-request paths. v2FilePiecePrefixFor pins the info dict
	// the table was built from, so a replaced metadata dictionary falls back
	// to the walk instead of using stale offsets.
	v2FilePiecePrefix    []int
	v2FilePiecePrefixFor *metainfo.Info
	// v2BlockTrees caches leaf-layer trees built off-loop from verified
	// data, for answering block-level hash requests; builds in flight
	// refuse, failures cool down. v2BlockMu guards bookkeeping only.
	v2BlockTrees  map[string]*v2BlockTreeEntry
	v2BlockBytes  int64
	v2BlockMu     sync.Mutex
	v2BlockBusy   map[string]bool
	v2BlockBuilds int
	v2BlockFailed map[string]time.Time
	v2Pending     map[*peer.Peer]*v2HashRequest
	v2NoHashPeers map[*peer.Peer]struct{}
	// hashReqBudget/hashReqRefill pace the leaf-layer hash answers that read
	// from disk on the run loop (BEP 52). Run loop only.
	hashReqBudget int
	hashReqRefill time.Time

	// Verified pieces, set only after bytes hit storage. mBitfield guards
	// announcer-side reads (bitfield and completed) against the run loop.
	bitfield  *bitfield.Bitfield
	mBitfield sync.RWMutex

	// Per-torrent peer id.
	peerID [20]byte

	// Files, pieces and the picker.
	files       []allocator.File
	pieces      []piece.Piece
	piecePicker *piecepicker.PiecePicker
	// filePaths is the persisted override of the storage paths (nil = none),
	// written to the resume on the full-spec writes and applied to the info
	// before allocation. Set by the resume loader and by the rename methods.
	filePaths []string
	// contentLayout is the qBittorrent content layout chosen at add time
	// (content_layout.go); a magnet applies it when its metadata arrives.
	contentLayout string

	// Seed mode (torrent_seedmode.go): the data is trusted without the full
	// check and each piece is hashed the first time it is served.
	// seedVerified holds the pieces already hashed, seedPending the requests
	// waiting for a hash, seedHashing the hashes in flight; seedGen discards
	// results from an earlier seed-mode session, and seedRecheck restarts the
	// torrent through the verification after a failed piece.
	seedMode     bool
	seedVerified *bitfield.Bitfield
	seedPending  map[uint32][]seedModeRequest
	// seedParked counts the parked requests per peer (bounded by MaxRequestsIn).
	seedParked  map[*peer.Peer]int
	seedHashing map[uint32]struct{}
	seedHashC   chan seedHashResult
	seedGen     uint64
	seedRecheck bool

	// Peer pumps and registries.
	peerDisconnectedC chan *peer.Peer
	pieceMessagesC    *suspendchan.Chan[peer.PieceMessage]
	messages          chan peer.Message
	peers             map[*peer.Peer]struct{}
	incomingPeers     map[*peer.Peer]struct{}
	outgoingPeers     map[*peer.Peer]struct{}

	// recentlySeen seeds underpopulated PEX lists.
	recentlySeen pexlist.RecentlySeen

	unchoker *unchoker.Unchoker

	// pieceDownloaders maps each peer to its active piece fetches by index.
	// Multi-piece pipelining allows several per peer (see maxPiecesPerPeer).
	// Run loop only.
	pieceDownloaders map[*peer.Peer]map[uint32]*piecedownloader.PieceDownloader

	peerSnubbedC chan *peer.Peer

	// Metadata (BEP 9) fetches, plus the snubbed subset.
	infoDownloaders        map[*peer.Peer]*infodownloader.InfoDownloader
	infoDownloadersSnubbed map[*peer.Peer]*infodownloader.InfoDownloader

	pieceWriterResultC chan *piecewriter.PieceWriter

	// completeC closes on verified completion; completeMetadataC on info
	// arrival.
	completeC         chan struct{}
	completeMetadataC chan struct{}

	// completed latches once every wanted piece verifies.
	completed bool

	// errC carries the fatal error out; lastError remembers it.
	errC      chan error
	lastError error

	// portC reports the listening port after start.
	portC chan int

	// Run-loop lifecycle: closeC stops, doneC confirms exit, commandC feeds
	// API closures (see torrent_commands.go for the senders).
	closeC   chan struct{}
	doneC    chan struct{}
	commandC chan func()

	// Peer supply: tracker and DHT addresses, candidate pool, raw and routed
	// sockets, duplicate-id registry, listener.
	addrsFromTrackers chan []*net.TCPAddr
	addrList          *addrlist.AddrList
	incomingConnC     chan net.Conn
	routedConnC       chan *incominghandshaker.IncomingHandshaker
	peerIDs           map[[20]byte]struct{}
	acceptor          *acceptor.Acceptor

	// sKeyHash feeds the MSE stream-key lookup.
	sKeyHash [20]byte

	// Tracker and DHT announcers plus their result channels.
	announcers            []*announcer.PeriodicalAnnouncer
	stoppedEventAnnouncer *announcer.StopAnnouncer
	dhtAnnouncer          *announcer.DHTAnnouncer
	dhtPeersC             chan []*net.TCPAddr

	// Handshake tracking: live handshakers and their result channels.
	incomingHandshakers       map[*incominghandshaker.IncomingHandshaker]struct{}
	outgoingHandshakers       map[*outgoinghandshaker.OutgoingHandshaker]struct{}
	incomingHandshakerResultC chan *incominghandshaker.IncomingHandshaker
	outgoingHandshakerResultC chan *outgoinghandshaker.OutgoingHandshaker

	// infoDownloaderResultC is unused by the current metadata flow (kept for
	// the channel inventory).
	infoDownloaderResultC chan *infodownloader.InfoDownloader

	// unchokeTicker paces the 10 s unchoke round.
	unchokeTicker *time.Ticker

	// Allocation and verification workers with progress/result channels and
	// their counters.
	allocator          *allocator.Allocator
	allocatorProgressC chan allocator.Progress
	allocatorResultC   chan *allocator.Allocator
	bytesAllocated     int64
	verifier           *verifier.Verifier
	verifierProgressC  chan verifier.Progress
	verifierResultC    chan *verifier.Verifier
	// checkPrefixC carries what a running file check has proved so far, at
	// most once a minute (see verifier.CheckpointC): the run loop records it so
	// an interrupted check continues where it stopped, also after a restart.
	checkPrefixC  chan []byte
	checkedPieces uint32
	// storageHeld is set while a torrent waits for its storage to come back
	// (the drive is gone, the share is not mounted): the run loop looks again
	// every storageRetryDelay. stopQuietly suppresses the error line and the
	// error event of the next stop, so a retry that fails again stays quiet.
	storageHeld   bool
	stopQuietly   bool
	storageRetryC chan struct{}
	// uploadReadFailedC wakes the run loop when an upload could not read a
	// piece: a file may have left the disk (torrent_lostfiles.go).
	uploadReadFailedC chan struct{}
	// uploadReadFailed is noteUploadReadFailure bound once, so serving a
	// piece does not allocate a closure.
	uploadReadFailed  func()
	storageRetryTimer *time.Timer
	// storageDev is the filesystem the save folder was on when the torrent
	// started (see storageDevice): a different value later means a mount was
	// removed or replaced, and the folder now sits on another disk. The zero
	// value with storageDevOK false skips the check.
	storageDev   uint64
	storageDevOK bool
	// verifiedPrefix is the bitfield of a check stopped before it finished:
	// those pieces keep their verified bits when a later check resumes, so a
	// recheck interrupted at 90% does not start again from zero.
	verifiedPrefix []byte

	// localData snapshots pieces+storage for sibling-torrent Swarm Merging
	// reads off the run loop (phase 1). See localmerge.go.
	localData atomic.Pointer[localDataSnapshot]

	// syncingSince is when the running data flush started (UnixNano), 0 when
	// none is running. The health check reads it off the run loop to tell a
	// slow disk from a stuck loop.
	syncingSince atomic.Int64
	// answeredAt is when the run loop last took a command (UnixNano): a loop
	// that answered a poller within the health-check interval is alive, and the
	// probe does not wake it again.
	answeredAt atomic.Int64
	// changes counts the events and commands the run loop has handled, apart
	// from the reads that change nothing (quietCommand): a poller that sees the
	// same count on a stopped torrent can keep its last sample.
	changes atomic.Uint64
	// loopStopped is set while the torrent is stopped (markStopped), read by
	// the health check to space out its probes.
	loopStopped atomic.Bool
	// quietCommand is set by a read-only command while it runs, so the loop
	// does not count it in changes. Touched only by the run loop.
	quietCommand bool

	// mergedPieces holds merge re-verified pieces for the verifier to skip
	// (consumed by startVerifier). See localmerge.go.
	mergedPieces map[uint32]bool
	// partialBlocks are, per piece, the 16 KiB blocks the swarm merge wrote
	// from a partially verified v2 source (Phase 3, localmerge.go): the piece
	// downloader takes them from disk. Dropped when the piece completes or
	// fails its hash. Run loop only.
	partialBlocks map[uint32][]uint32
	// mergeOut receives the merge result from the verifier goroutine; the run
	// loop reads it once the verifier is done (handleVerificationDone).
	mergeOut *mergeResult
	// laterMergeC is a coalescing wake-up: a sibling that has just published
	// new local data pings it so this torrent can merge it too, when it is
	// already downloading (the allocation-time merge only saw the siblings
	// that existed then). Run loop only. See localmerge.go.
	laterMergeC chan struct{}
	// mergeWaiting/mergePending hold a later merge that is draining the
	// in-flight piece writes before it can run (a piece adopting mid-merge
	// would be lost by the verifier's bitfield swap). mergeRecheck re-runs the
	// candidate scan after a verification/merge that a request arrived during.
	// Run loop only.
	mergeWaiting bool
	mergePending []*Torrent
	mergeRecheck bool
	// externalSources are the files MergeExternal queued; mergeExternal the
	// ones a pending or running merge reads. Run loop only.
	externalSources []ExternalSource
	mergeExternal   []ExternalSource
	// notifyCount is the verified-piece count at the last sibling wake-up: a
	// torrent only notifies when it has gained verified pieces since, so two
	// torrents cannot ping each other forever with no-op merges. Run loop only.
	notifyCount uint32

	// skipBits marks deselected-file pieces (nil when none): interest and
	// usefulness ignore them. Run loop only.
	skipBits *bitfield.Bitfield
	// selectionMask/selectionMaskSet cache skipMask(): the mask of deselected
	// pieces, refreshed by applySkippedPieces. Run loop only.
	selectionMask    []bool
	selectionMaskSet bool

	// wantedMissing counts the wanted pieces still absent from the bitfield.
	// Kept in step with the bitfield and the selection mask so wantedComplete
	// is an O(1) check on the piece-completion path instead of a bit-by-bit
	// walk of the whole torrent. Run loop only.
	wantedMissing    int
	wantedCountValid bool
	// interestCountValid marks that every peer's WantedMissing counter is kept
	// in step with the bitfields. Until then updateInterestedState falls back
	// to the exact scan (hand-built torrents in tests). Run loop only.
	interestCountValid bool

	// Super-seeding indices, built when the mode becomes active:
	// superAvail counts peers advertising each piece, superAdv marks pieces
	// currently advertised by any peer, and superCandidate is the scratch
	// slice for a pick. Together they replace the O(pieces × peers) scan.
	// Run loop only.
	superAvail     []uint16
	superAdv       []bool
	superCandidate []int32

	// pendingWrites bounds the write ring (maxPendingWrites): the network
	// flows during writes instead of stopping the world. Run loop only.
	pendingWrites int

	// Off-loop data work (piece writes, lazy seed hashes and v2 block-tree
	// builds) is registered here before it starts. A stop cancels every
	// registered context and waits for the workers before files are closed;
	// workMu also prevents a new worker from joining while that drain runs.
	workMu       sync.Mutex
	workWG       sync.WaitGroup
	workCancels  map[*torrentDataWork]struct{}
	workStopping bool

	// Meters and counters.
	downloadSpeed   metrics.Meter
	uploadSpeed     metrics.Meter
	bytesDownloaded metrics.Counter
	bytesUploaded   metrics.Counter
	bytesWasted     metrics.Counter
	seededFor       metrics.Counter

	seedDurationUpdatedAt time.Time

	// connectedPeerIPs prevents duplicate connections per IP.
	connectedPeerIPs map[string]struct{}

	// seedPeerIPs remembers the peers that answered "both seeds" while
	// seeding: they have nothing to ask for, so a seeding torrent that dials
	// candidates to find leechers must not knock on them twice.
	seedPeerIPs map[string]struct{}

	// bannedPeerIPs holds corrupt-data peers.
	bannedPeerIPs map[string]struct{}

	// holepunchAttempted allows one BEP 55 rendezvous per endpoint, so dead
	// dials cannot flood relays.
	holepunchAttempted map[string]struct{}
	// holepunchDials counts the holepunch handshakes in flight: they bypass
	// the normal dial budget (a seed must still answer a rendezvous), and a
	// peer naming new endpoints must not turn the client into a connection
	// factory. Torrent goroutine only.
	holepunchDials int

	// announcersStoppedC fires when the stopped announcer finishes; buffered
	// so a detached one never blocks.
	announcersStoppedC chan struct{}

	// piecePool recycles piece buffers off the GC, retaining at most a
	// piecePoolBudgetBytes worth of them (see NewForPieces).
	piecePool *bufferpool.Pool

	// externalIP seeds BEP 40 peer priority from local interfaces, refreshed
	// from BEP 10 "yourip" fields.
	externalIP net.IP

	// ramNotifyC wakes RAM-granted piece starts.
	ramNotifyC chan *peer.Peer

	// Webseeds: shared client, sources, results, retries and the active
	// download count.
	webseedClient          *http.Client
	webseedSources         []*webseedsource.WebseedSource
	rawWebseedSources      []string
	webseedPieceResultC    *suspendchan.Chan[*urldownloader.PieceResult]
	webseedRetryC          chan *webseedsource.WebseedSource
	webseedActiveDownloads int

	// pendingVerify triggers verification as soon as the current run stops;
	// stopAfterVerify stops the torrent again once that verification ends.
	pendingVerify   bool
	stopAfterVerify bool

	// stopAfterDownload/stopAfterMetadata auto-stop at those milestones.
	stopAfterDownload bool
	stopAfterMetadata bool

	// sequential/firstLast order the picks (streaming-friendly).
	sequential bool
	firstLast  bool

	// superSeeding arms BEP 16: while seeding, one advertised piece at a
	// time, served only then, so the swarm spreads data. Opt-in seeding
	// strategy; never touches queue, seed policy or bandwidth.
	superSeeding bool

	// superSeedPeers tracks per-peer super-seeding, populated only while
	// seeding with the flag on. Run goroutine owned.
	superSeedPeers map[*peer.Peer]*superSeedPeer

	// Per-torrent limiters inherit the session ones until explicit limits
	// land; peers hold these, so changes apply without reconnecting.
	bucketDownload *bandwidth.Limiter
	bucketUpload   *bandwidth.Limiter
	// bandwidthWeight is the share of a limited line in percent (0 = 100);
	// noDHT and noPEX turn those peer sources off for this torrent only.
	bandwidthWeight int
	noDHT           bool
	noPEX           bool
	// uploadClassCounts are this torrent's peers per upload class as last
	// added to the session's split (index = bandwidth.Class*).
	uploadClassCounts [3]int64
	// unchokeIdle: the unchoke round is paused because no peer is connected
	// (idleUnchokeIfAlone); the first peer restarts it.
	unchokeIdle bool
	// bucketLocalDownload/bucketLocalUpload are held by the peers on the local
	// network: unlimited, or forwarding to the torrent limiters when the
	// session applies the limits to LAN peers (applyLocalPeerLimits).
	bucketLocalDownload *bandwidth.Limiter
	bucketLocalUpload   *bandwidth.Limiter
	// downloadLimitKib/uploadLimitKib are explicit KiB/s caps (-1 inherits).
	downloadLimitKib int64
	uploadLimitKib   int64
	// maxConnections caps the peers (0 = session budgets only). maxUploads is
	// the upload slots: negative = automatic, 0 = every interested peer.
	maxConnections int
	maxUploads     int
	// autoSlots and the last reading of the upload drive tuneUploadSlots.
	autoSlots      slotTuner
	autoSlotsAt    time.Time
	autoSlotsBytes int64

	// completeCmdRun remembers the fired completion hook.
	completeCmdRun bool

	log logger.Logger
}

// newTorrent builds a torrent: the add paths (resume load, .torrent add,
// magnet add) converge here. Channels, maps, meters and registries start
// empty; info, bitfield, stats and options arrive as arguments.
func newTorrent(
	s *Session,
	id string,
	addedAt time.Time,
	infoHash []byte,
	sto storage.Storage,
	name string,
	port int,
	trackers []tracker.Tracker,
	fixedPeers []string,
	info *metainfo.Info,
	bf *bitfield.Bitfield,
	stats resumer.Stats,
	ws []*webseedsource.WebseedSource,
	stopAfterDownload bool,
	stopAfterMetadata bool,
	completeCmdRun bool,
	sequential bool,
	firstLast bool,
	superSeeding bool,
) (*torrent, error) {
	if len(infoHash) != 20 {
		return nil, errors.New("invalid infoHash (must be 20 bytes)")
	}
	cfg := s.config
	var ih [20]byte
	copy(ih[:], infoHash)
	t := &torrent{
		session:                   s,
		id:                        id,
		addedAt:                   addedAt,
		infoHash:                  ih,
		infoHashStr:               hex.EncodeToString(ih[:]),
		trackers:                  trackers,
		fixedPeers:                fixedPeers,
		name:                      name,
		storage:                   sto,
		bitfield:                  bf,
		log:                       logger.New("torrent " + id),
		peerDisconnectedC:         make(chan *peer.Peer),
		messages:                  make(chan peer.Message),
		pieceMessagesC:            suspendchan.New[peer.PieceMessage](0),
		peers:                     make(map[*peer.Peer]struct{}),
		incomingPeers:             make(map[*peer.Peer]struct{}),
		outgoingPeers:             make(map[*peer.Peer]struct{}),
		pieceDownloaders:          make(map[*peer.Peer]map[uint32]*piecedownloader.PieceDownloader),
		peerSnubbedC:              make(chan *peer.Peer),
		infoDownloaders:           make(map[*peer.Peer]*infodownloader.InfoDownloader),
		infoDownloadersSnubbed:    make(map[*peer.Peer]*infodownloader.InfoDownloader),
		pieceWriterResultC:        make(chan *piecewriter.PieceWriter),
		seedHashC:                 make(chan seedHashResult),
		completeC:                 make(chan struct{}),
		completeMetadataC:         make(chan struct{}),
		closeC:                    make(chan struct{}),
		commandC:                  make(chan func()),
		addrsFromTrackers:         make(chan []*net.TCPAddr),
		peerIDs:                   make(map[[20]byte]struct{}),
		incomingConnC:             make(chan net.Conn),
		routedConnC:               make(chan *incominghandshaker.IncomingHandshaker),
		sKeyHash:                  mse.HashSKey(ih[:]),
		infoDownloaderResultC:     make(chan *infodownloader.InfoDownloader),
		incomingHandshakers:       make(map[*incominghandshaker.IncomingHandshaker]struct{}),
		outgoingHandshakers:       make(map[*outgoinghandshaker.OutgoingHandshaker]struct{}),
		incomingHandshakerResultC: make(chan *incominghandshaker.IncomingHandshaker),
		outgoingHandshakerResultC: make(chan *outgoinghandshaker.OutgoingHandshaker),
		allocatorProgressC:        make(chan allocator.Progress),
		allocatorResultC:          make(chan *allocator.Allocator),
		verifierProgressC:         make(chan verifier.Progress),
		verifierResultC:           make(chan *verifier.Verifier),
		checkPrefixC:              make(chan []byte, 1),
		storageRetryC:             make(chan struct{}, 1),
		uploadReadFailedC:         make(chan struct{}, 1),
		connectedPeerIPs:          make(map[string]struct{}),
		seedPeerIPs:               make(map[string]struct{}),
		bannedPeerIPs:             make(map[string]struct{}),
		holepunchAttempted:        make(map[string]struct{}),
		announcersStoppedC:        make(chan struct{}, 1),
		dhtPeersC:                 make(chan []*net.TCPAddr, 1),
		externalIP:                externalip.FirstExternalIP(),
		downloadSpeed:             metrics.NilMeter{},
		uploadSpeed:               metrics.NilMeter{},
		bytesDownloaded:           metrics.NewCounter(),
		bytesUploaded:             metrics.NewCounter(),
		bytesWasted:               metrics.NewCounter(),
		seededFor:                 metrics.NewCounter(),
		ramNotifyC:                make(chan *peer.Peer),
		laterMergeC:               make(chan struct{}, 1),
		webseedClient:             &s.webseedClient,
		webseedSources:            ws,
		webseedPieceResultC:       suspendchan.New[*urldownloader.PieceResult](0),
		webseedRetryC:             make(chan *webseedsource.WebseedSource),
		doneC:                     make(chan struct{}),
		stopAfterDownload:         stopAfterDownload,
		stopAfterMetadata:         stopAfterMetadata,
		completeCmdRun:            completeCmdRun,
		sequential:                sequential,
		firstLast:                 firstLast,
		superSeeding:              superSeeding,
		superSeedPeers:            make(map[*peer.Peer]*superSeedPeer),
	}
	t.setPort(port)
	t.finishConstruction(s, cfg, info, stats)
	n := t.copyPeerIDPrefix()
	if err := fillPeerIDSuffix(t.peerID[:], n); err != nil {
		return nil, err
	}
	t.maxUploads = -1
	t.unchoker = unchoker.New(cfg.UnchokedPeers, cfg.OptimisticUnchokedPeers)
	go t.run()
	return t, nil
}

// finishConstruction publishes info, inherits the session limiters, caps an
// overlong webseed list, restores counters, and wires the address pool and
// piece pool.
func (t *torrent) finishConstruction(s *Session, cfg Config, info *metainfo.Info, stats resumer.Stats) {
	t.setInfo(info)
	t.bucketDownload = bandwidth.New(0)
	t.bucketDownload.SetParent(s.bucketDownload)
	t.bucketUpload = bandwidth.New(0)
	t.bucketUpload.SetParent(s.bucketUpload)
	t.bucketLocalDownload = bandwidth.New(0)
	t.bucketLocalUpload = bandwidth.New(0)
	t.applyLocalPeerLimits(s.limitLocalPeers.Load())
	t.downloadLimitKib = -1
	t.uploadLimitKib = -1
	t.webseedSources = capWebseedSources(t.webseedSources, s.config.WebseedMaxSources)
	t.webseedSources = expandWebseedSources(t.webseedSources, s.config.WebseedMaxDownloads)
	t.bytesDownloaded.Inc(stats.BytesDownloaded)
	t.bytesUploaded.Inc(stats.BytesUploaded)
	t.bytesWasted.Inc(stats.BytesWasted)
	t.seededFor.Inc(stats.SeededFor)
	var blocklistForOutgoingConns *blocklist.Blocklist
	if cfg.BlocklistEnabledForOutgoingConnections {
		blocklistForOutgoingConns = s.blocklist
	}
	t.addrList = addrlist.New(cfg.MaxPeerAddresses, blocklistForOutgoingConns, t.getPort(), &t.externalIP, cfg.PreferLocalPeers)
	if t.info() != nil {
		t.piecePool = bufferpool.NewForPieces(int(t.info().PieceLength), piecePoolBudgetBytes)
	}
}

// piecePoolBudgetBytes is the recycled-memory budget of one torrent's piece
// pool: 8 MiB, so the number of whole-piece buffers it keeps follows the piece
// length — four of 2 MiB, eight of 256 KiB, a single one of 8 MiB or more.
// Bounding the bytes instead of the count is what stops a torrent with large
// pieces from holding tens of megabytes after its download ends; the pool is
// trimmed outright on completion and on stop.
const piecePoolBudgetBytes = 8 << 20

// getPort returns the listening port. Announcer goroutines and stats readers
// call it while the run loop may be rebinding the socket.
func (t *torrent) getPort() int { return int(t.port.Load()) }

// setPort publishes a new listening port on the run loop.
func (t *torrent) setPort(p int) { t.port.Store(int64(p)) }

// copyPeerIDPrefix stamps the peer id prefix (masked on private torrents),
// returning the random tail's offset. Anonymous mode removes the version from
// the prefix, leaving the client code and zeros.
func (t *torrent) copyPeerIDPrefix() int {
	var prefix string
	if t.info() != nil && t.info().Private {
		prefix = t.session.config.PrivatePeerIDPrefix
	} else {
		prefix = t.session.config.PublicPeerIDPrefix
		if prefix == "" {
			prefix = publicPeerIDPrefix
		}
	}
	if t.session.config.AnonymousMode {
		prefix = anonymousPeerIDPrefix(prefix)
	}
	return copy(t.peerID[:], prefix)
}

// anonymousPeerIDPrefix turns "-GX1.2.2066-" (or any client's prefix) into
// "-GX0000-": the client code stays, the version does not.
func anonymousPeerIDPrefix(prefix string) string {
	if len(prefix) >= 3 && prefix[0] == '-' {
		return prefix[:3] + "0000-"
	}
	return "-GX0000-"
}

// getPeersForUnchoker snapshots the peers for the unchoke round.
func (t *torrent) getPeersForUnchoker() []unchoker.Peer {
	peers := make([]unchoker.Peer, 0, len(t.peers))
	for pe := range t.peers {
		peers = append(peers, pe)
	}
	return peers
}

// fillFreedUploadSlot hands the upload slot a peer just gave back to one that
// is waiting, instead of leaving it empty until the next round (10 s).
func (t *torrent) fillFreedUploadSlot() {
	t.unchoker.FillFreeSlots(t.getPeersForUnchoker(), t.completed)
}

// Name is the display name: the rename override when there is one, otherwise
// the name the torrent was added with.
func (t *torrent) Name() string {
	if n := t.renamedName(); n != "" {
		return n
	}
	return t.name
}

// renamedName is the rename override, "" when the torrent was never renamed.
func (t *torrent) renamedName() string {
	t.nameMu.RLock()
	defer t.nameMu.RUnlock()
	return t.displayName
}

// info reads the published metadata (nil for magnets in flight). Every
// reader — run loop, daemon, announcers, Status — goes through the atomic
// pointer: never the field.
func (t *torrent) info() *metainfo.Info {
	return t.infoPtr.Load()
}

// setInfo publishes parsed metadata from the run loop.
func (t *torrent) setInfo(info *metainfo.Info) {
	t.infoPtr.Store(info)
}

// Collections exposes the BEP 38 collection hints (nil-safe copy).
func (t *torrent) Collections() []string {
	if t.info() == nil {
		return nil
	}
	return append([]string(nil), t.info().Collections...)
}

// Similar exposes the BEP 38 similar hashes (nil-safe copy).
func (t *torrent) Similar() [][20]byte {
	if t.info() == nil {
		return nil
	}
	return append([][20]byte(nil), t.info().Similar...)
}

// InfoHash copies the 20-byte identity out.
func (t *torrent) InfoHash() []byte {
	b := make([]byte, 20)
	copy(b, t.infoHash[:])
	return b
}

// Dir is the storage root.
func (t *torrent) Dir() string {
	return t.storage.RootDir()
}

// Files lists non-padding files; it fails before metadata arrives.
func (t *torrent) Files() ([]File, error) {
	if t.info() == nil {
		return nil, errors.New("torrent metadata not ready")
	}
	files := make([]File, 0, len(t.info().Files))
	for _, f := range t.info().Files {
		if !f.Padding {
			files = append(files, File{
				path:   f.Path,
				length: f.Length,
			})
		}
	}
	return files, nil
}

// FileStats reports per-file completion: from live pieces while running,
// from the verified bitfield while stopped (parked or abandoned packs stay
// inspectable without restarting).
func (t *torrent) FileStats() ([]FileStats, error) {
	if len(t.pieces) == 0 {
		return t.fileStatsFromBitfield()
	}

	files, err := t.Files()
	if err != nil {
		return nil, err
	}
	fileComp := make(map[string]int64)
	for _, p := range t.pieces {
		if p.Done {
			for _, d := range p.Data {
				if !d.Padding {
					fileComp[d.Name] += d.Length
				}
			}
		}
	}
	stats := make([]FileStats, 0, len(files))
	for _, f := range files {
		stats = append(stats,
			FileStats{
				File:           f,
				BytesCompleted: fileComp[f.path],
			})
	}
	return stats, nil
}

// FileStats pairs a file with its completed bytes.
type FileStats struct {
	File
	BytesCompleted int64
}

// File is one torrent file: storage path and length.
type File struct {
	path   string
	length int64
}

// Path is the storage-relative path.
func (f File) Path() string {
	return f.path
}

// Length is the file size.
func (f File) Length() int64 {
	return f.length
}

// announceDHT registers the torrent for DHT peer duty.
func (t *torrent) announceDHT() {
	t.session.mPeerRequests.Lock()
	t.session.dhtPeerRequests[t] = t.getPort()
	t.session.mPeerRequests.Unlock()
}

// privateSwarm disables non-tracker discovery (DHT, PEX, LSD) on private
// torrents (BEP 27). Unknown metadata reads as public; a private magnet
// stops at info arrival.
func (t *torrent) privateSwarm() bool {
	return t.info() != nil && t.info().Private
}

// dhtAllowed reports whether this torrent may use the DHT: the session runs
// it, the swarm is public and the torrent has not turned it off.
func (t *torrent) dhtAllowed() bool {
	return t.session.config.DHTEnabled && !t.privateSwarm() && !t.noDHT
}

// pexAllowed reports the same for Peer Exchange.
func (t *torrent) pexAllowed() bool {
	return t.session.config.PEXEnabled && !t.privateSwarm() && !t.noPEX
}

// fileStatsFromBitfield derives per-file completion from the verified
// bitfield for pieces-less (stopped) torrents.
func (t *torrent) fileStatsFromBitfield() ([]FileStats, error) {
	t.mBitfield.RLock()
	defer t.mBitfield.RUnlock()
	if t.info() == nil || t.bitfield == nil || t.info().PieceLength == 0 {
		return nil, errors.New("torrent not running so file stats unavailable")
	}
	return fileStatsFromLayout(t.info(), t.bitfield.Test), nil
}

// fileStatsFromLayout counts completed bytes per non-padding file from the
// verified pieces, for either piece layout.
func fileStatsFromLayout(info *metainfo.Info, done func(uint32) bool) []FileStats {
	completed := make([]int64, len(info.Files))
	forEachFilePiece(info, func(fi int, p uint32, n int64) {
		if done(p) {
			completed[fi] += n
		}
	})
	stats := make([]FileStats, 0, len(info.Files))
	for fi, f := range info.Files {
		if f.Padding {
			continue
		}
		stats = append(stats, FileStats{File: File{path: f.Path, length: f.Length}, BytesCompleted: completed[fi]})
	}
	return stats
}
