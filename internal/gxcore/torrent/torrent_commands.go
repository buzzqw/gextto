package torrent

import (
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/magnet"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peersource"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer/boltdbresumer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"go.etcd.io/bbolt"
)

// ---------------------------------------------------------------------------
// Run-loop plumbing: every public method below executes on the torrent's own
// goroutine through these two helpers.
// ---------------------------------------------------------------------------

// sendCommand runs f on the run loop, reporting false when the torrent
// closed first.
func (t *torrent) sendCommand(f func()) bool {
	select {
	case t.commandC <- f:
		t.answeredAt.Store(time.Now().UnixNano())
		return true
	case <-t.closeC:
		return false
	}
}

// query runs f on the run loop and returns its result, or the zero value
// when the torrent closed first. Free function (not a method) because
// methods cannot introduce type parameters. The buffered reply channel keeps
// the run loop from ever waiting on the caller.
func query[T any](t *torrent, f func() T) T {
	var zero T
	resp := make(chan T, 1)
	if !t.sendCommand(func() { resp <- f() }) {
		return zero
	}
	select {
	case v := <-resp:
		return v
	case <-t.closeC:
		return zero
	}
}

// queryWithin is query with a deadline. It is for callers that must keep a
// timeout even when the run loop is blocked: a command that cannot be queued,
// or an answer that does not arrive, returns ok=false instead of waiting
// forever. A command already queued may still run later; its buffered reply
// does not block the run loop.
func queryWithin[T any](t *torrent, timeout time.Duration, f func() T) (value T, ok bool) {
	resp := make(chan T, 1)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case t.commandC <- func() { resp <- f() }:
	case <-t.closeC:
		return value, false
	case <-timer.C:
		return value, false
	}
	select {
	case value = <-resp:
		return value, true
	case <-t.closeC:
		return value, false
	case <-timer.C:
		return value, false
	}
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// Start downloads (seeding continues after completion until Stop).
func (t *torrent) Start() {
	t.sendCommand(t.start)
}

// Stop halts downloading and seeding, closing every peer connection.
func (t *torrent) Stop() {
	t.sendCommand(func() {
		t.pendingVerify = false
		t.stopAfterVerify = false
		// An explicit stop also ends a wait for the storage: the person does
		// not want the torrent restarted when the drive comes back.
		t.clearStorageHold()
		t.stop(nil)
	})
}

// Announce asks trackers and DHT for peers right now.
func (t *torrent) Announce() {
	t.sendCommand(func() { t.setNeedMorePeers(true) })
}

// Verify re-checks the files against the piece hashes.
func (t *torrent) Verify() {
	t.sendCommand(t.handleVerifyCommand)
}

// Close releases every resource. Call it before dropping the torrent.
func (t *torrent) Close() {
	close(t.closeC)
	<-t.doneC
}

// NotifyClose fires when the torrent closes.
func (t *torrent) NotifyClose() <-chan struct{} {
	return t.closeC
}

// NotifyComplete fires on download completion.
func (t *torrent) NotifyComplete() <-chan struct{} {
	return t.completeC
}

// NotifyMetadata fires once the info dict arrives.
func (t *torrent) NotifyMetadata() <-chan struct{} {
	return t.completeMetadataC
}

// NotifyError carries the stopping error. Read it on the run loop: the
// channel exists only while running (start creates it, stop drops it).
func (t *torrent) NotifyError() <-chan error {
	return query(t, func() chan error { return t.errC })
}

// NotifyListen fires with the peer port once listening. Call after Start.
func (t *torrent) NotifyListen() <-chan int {
	return query(t, func() chan int { return t.portC })
}

// ---------------------------------------------------------------------------
// Data access
// ---------------------------------------------------------------------------

// magnetSnapshot carries the result of the run-loop read out of query, which
// takes a function with a single return value.
type magnetSnapshot struct {
	link string
	err  error
}

// torrentSnapshot does the same for the .torrent bytes.
type torrentSnapshot struct {
	data []byte
	err  error
}

// Magnet exports the magnet link. Private torrents refuse (they must not
// leak into the DHT swarm). The tracker list is owned by the run loop, so the
// whole read runs there: a tracker hot-swap must not race this snapshot.
func (t *torrent) Magnet() (string, error) {
	got := query(t, func() magnetSnapshot {
		link, err := t.magnet()
		return magnetSnapshot{link: link, err: err}
	})
	return got.link, got.err
}

func (t *torrent) magnet() (string, error) {
	if t.info() != nil && t.info().Private {
		return "", errors.New("torrent is private")
	}
	m := magnet.Magnet{
		InfoHash: t.infoHash,
		Name:     t.Name(),
		Trackers: t.getTieredTrackers(),
		Peers:    t.fixedPeers,
	}
	// The 20-byte identity is the truncated form used on the wire: it cannot be
	// rendered as a link on its own. A v2-only torrent is named by its full
	// SHA-256, a hybrid by both topics (v1 first, as every client expects), a
	// v1 torrent by its info hash.
	if info := t.info(); info != nil {
		switch {
		case info.V2 && info.V2Hash != ([32]byte{}):
			m.HasV2, m.V2InfoHash = true, info.V2Hash
		case info.HasV2 && !info.V2:
			m.HasV1, m.InfoHash = true, info.Hash
			m.HasV2, m.V2InfoHash = true, info.V2Hash
		default:
			m.HasV1 = true
		}
	}
	return m.String(), nil
}

// Torrent exports the .torrent, preserving layers and BEP 38 hints. Trackers
// and web seeds are run-loop state: build the export there so a live update
// cannot change the list halfway through this snapshot.
func (t *torrent) Torrent() ([]byte, error) {
	got := query(t, func() torrentSnapshot {
		data, err := t.torrentBytes()
		return torrentSnapshot{data: data, err: err}
	})
	return got.data, got.err
}

func (t *torrent) torrentBytes() ([]byte, error) {
	if t.info() == nil {
		return nil, errors.New("torrent metadata not ready")
	}
	webseeds := make([]string, 0, len(t.webseedSources))
	for _, ws := range t.webseedSources {
		if ws.Replica {
			continue
		}
		webseeds = append(webseeds, ws.URL)
	}
	return metainfo.NewBytesWithHints(t.info().Bytes, t.getTieredTrackers(), webseeds, t.pieceLayers, "", t.info().Collections, t.info().Similar)
}

// getTieredTrackers groups tracker URLs back into tiers.
func (t *torrent) getTieredTrackers() [][]string {
	var trackers [][]string
	for _, tr := range t.trackers {
		if tier, ok := tr.(*tracker.Tier); ok {
			urls := make([]string, len(tier.Trackers))
			for i, tt := range tier.Trackers {
				urls[i] = tt.URL()
			}
			trackers = append(trackers, urls)
		} else {
			trackers = append(trackers, []string{tr.URL()})
		}
	}
	return trackers
}

// Stats snapshots the torrent.
func (t *torrent) Stats() Stats {
	return query(t, t.stats)
}

// ---------------------------------------------------------------------------
// Swarm membership
// ---------------------------------------------------------------------------

// AddPeers queues manual peers.
func (t *torrent) AddPeers(peers []*net.TCPAddr) {
	t.sendCommand(func() { t.handleNewPeers(peers, peersource.Manual) })
}

// AddTrackers announces to additional trackers.
func (t *torrent) AddTrackers(trackers []tracker.Tracker) {
	t.sendCommand(func() { t.handleNewTrackers(trackers) })
}

// unlimitedUnchokedPeers emulates "unlimited" upload slots.
const unlimitedUnchokedPeers = 1000

// applyMaxUploads maps maxUploads onto unchoker slots (zero = everyone,
// negative = the default, tuned while seeding).
// Runs on the torrent goroutine.
func (t *torrent) applyMaxUploads() {
	if t.unchoker == nil {
		return
	}
	if t.maxUploads < 0 {
		t.autoSlots = slotTuner{}
		t.unchoker.SetNumUnchoked(t.session.config.UnchokedPeers)
		return
	}
	if t.maxUploads == 0 {
		t.unchoker.SetNumUnchoked(unlimitedUnchokedPeers)
		return
	}
	t.unchoker.SetNumUnchoked(t.maxUploads)
}

// setOrder switches the piece order live and persists it. Runs on the
// torrent goroutine.
func (t *torrent) setOrder(sequential, firstLast bool) {
	t.sequential = sequential
	t.firstLast = firstLast
	if t.piecePicker != nil {
		t.piecePicker.SetOrder(sequential, firstLast)
	}
	t.persistOrder()
}

// persistOrder stores the order flags in resume, surviving reloads.
func (t *torrent) persistOrder() {
	_ = t.session.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(torrentsBucket).Bucket([]byte(t.id))
		if b == nil {
			return nil
		}
		if err := b.Put(boltdbresumer.Keys.Sequential, []byte(strconv.FormatBool(t.sequential))); err != nil {
			return err
		}
		return b.Put(boltdbresumer.Keys.FirstLast, []byte(strconv.FormatBool(t.firstLast)))
	})
}

// ---------------------------------------------------------------------------
// Tracker view
// ---------------------------------------------------------------------------

// TrackerStatus is a tracker's contact state.
type TrackerStatus int

const (
	// NotContactedYet means no announce went out yet.
	NotContactedYet TrackerStatus = iota
	// Contacting means a request is in flight.
	Contacting
	// Working answered as expected.
	Working
	// NotWorking failed or errored.
	NotWorking
)

func trackerStatusToString(s TrackerStatus) string {
	m := map[TrackerStatus]string{
		NotContactedYet: "Not contacted yet",
		Contacting:      "Contacting",
		Working:         "Working",
		NotWorking:      "Not working",
	}
	return m[s]
}

// Tracker is one tracker's live status.
type Tracker struct {
	URL          string
	Status       TrackerStatus
	Leechers     int
	Seeders      int
	Error        *AnnounceError
	Warning      string
	LastAnnounce time.Time
	NextAnnounce time.Time
	// InFlight is true while the announce waits for the tracker's reply;
	// LastLatency and MedianLatency are how long answers take (the median over
	// the last few announces, 0 before the first).
	InFlight      bool
	LastLatency   time.Duration
	MedianLatency time.Duration
}

// Trackers snapshots every tracker's status.
func (t *torrent) Trackers() []Tracker {
	return query(t, t.getTrackers)
}

// ---------------------------------------------------------------------------
// Peer and webseed views
// ---------------------------------------------------------------------------

// Peer is a handshaked connection: origin, choke/interest both ways,
// speeds, encryption, and v2-relevant progress.
type Peer struct {
	ID                 [20]byte
	Client             string
	Addr               net.Addr
	Source             PeerSource
	ConnectedAt        time.Time
	Downloading        bool
	ClientInterested   bool
	ClientChoking      bool
	PeerInterested     bool
	PeerChoking        bool
	OptimisticUnchoked bool
	Snubbed            bool
	EncryptedHandshake bool
	EncryptedStream    bool
	DownloadSpeed      int
	UploadSpeed        int
	// Downloaded and Uploaded are the piece bytes exchanged with the peer on
	// this connection.
	Downloaded int64
	Uploaded   int64
	// UTP marks uTP connections.
	UTP bool
	// Progress (0-1) and Seed derive from the peer's bitfield.
	Progress float64
	Seed     bool
}

// PeerSource tells how a peer was found.
type PeerSource int

const (
	// SourceTracker came from a tracker announce.
	SourceTracker PeerSource = iota
	// SourceDHT came from the DHT.
	SourceDHT
	// SourcePEX was gossiped by a peer.
	SourcePEX
	// SourceIncoming dialed us.
	SourceIncoming
	// SourceManual was added via AddPeer.
	SourceManual
	// SourceLSD was announced on the local network (BEP 14).
	SourceLSD
	// SourceHolepunch arrived via a BEP 55 rendezvous.
	SourceHolepunch
)

// Peers snapshots the connected peers.
func (t *torrent) Peers() []Peer {
	return query(t, t.getPeers)
}

// Webseed is one HTTP source: URL, last error and live speed.
type Webseed struct {
	URL           string
	Error         error
	DownloadSpeed int
}

// Webseeds snapshots the webseed sources.
func (t *torrent) Webseeds() []Webseed {
	return query(t, t.getWebseeds)
}
