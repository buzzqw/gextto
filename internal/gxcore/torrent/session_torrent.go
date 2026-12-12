package torrent

import (
	"archive/tar"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/netx"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peersource"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer/boltdbresumer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"go.etcd.io/bbolt"
)

// Torrent is the public handle of one session torrent. It forwards to the
// run-loop-owned state; the query/command helpers in torrent_commands.go
// carry the calls across.
type Torrent struct {
	torrent *torrent
}

// InfoHash is the 20-byte torrent identity, hex-rendered as 40 chars.
type InfoHash [20]byte

// String hex-encodes the info hash.
func (h InfoHash) String() string {
	return hex.EncodeToString(h[:])
}

// ---------------------------------------------------------------------------
// Identity and views
// ---------------------------------------------------------------------------

// ID is the session-unique torrent id.
func (t *Torrent) ID() string {
	return t.torrent.id
}

// Name is the torrent name (the initial one for magnets; Stats carries the
// info-dict name once known).
func (t *Torrent) Name() string {
	return t.torrent.Name()
}

// Collections returns the BEP 38 collection hints for local-data reuse;
// empty without hints or metadata.
func (t *Torrent) Collections() []string {
	return t.torrent.Collections()
}

// SimilarTorrents returns the BEP 38 similar info hashes for local-data reuse.
func (t *Torrent) SimilarTorrents() [][20]byte {
	return t.torrent.Similar()
}

// Dir holds the torrent's files.
func (t *Torrent) Dir() string {
	return t.torrent.Dir()
}

// Files lists the files; it fails before metadata arrives.
func (t *Torrent) Files() ([]File, error) {
	return t.torrent.Files()
}

// FileStats reports per-file completion; it fails while stopped.
func (t *Torrent) FileStats() ([]FileStats, error) {
	// The live pieces belong to the run loop: read them there, like Stats and
	// PieceStates, never from the caller's goroutine.
	type result struct {
		stats    []FileStats
		err      error
		answered bool
	}
	r := query(t.torrent, func() result {
		stats, err := t.torrent.FileStats()
		return result{stats: stats, err: err, answered: true}
	})
	if !r.answered {
		return nil, errClosed
	}
	return r.stats, r.err
}

// InfoHash identifies the torrent's files (shared across duplicate adds).
func (t *Torrent) InfoHash() InfoHash {
	var ih InfoHash
	copy(ih[:], t.torrent.InfoHash())
	return ih
}

// AltHash is the other identity of a hybrid torrent. A hybrid carries both a v1
// hash and a BEP 52 v2 hash for the same payload, and it is added under one of
// them: the v1 hash for a .torrent or a v1 magnet, the truncated SHA-256 for a
// v2-only magnet. A caller that adds or looks up a torrent by the other half
// would otherwise hold the same payload twice, under two keys. ok is false for
// a torrent that is not a hybrid (v1-only or v2-only) and before its metadata
// has arrived.
func (t *Torrent) AltHash() (InfoHash, bool) {
	info := t.torrent.info()
	// V2 marks a v2-only torrent (no v1 pieces); a hybrid carries both and is
	// the only kind with an "other half".
	if info == nil || !info.HasV2 || info.V2 {
		return InfoHash{}, false
	}
	var v2 InfoHash
	copy(v2[:], info.V2Hash[:20])
	v1 := InfoHash(info.Hash)
	primary := t.InfoHash()
	switch {
	case primary == v2 && v1 != v2:
		return v1, true
	case primary == v1 && v2 != v1:
		return v2, true
	}
	return InfoHash{}, false
}

// MagnetXTH is the xt topic of the link that names this torrent: the v1 info
// hash for a v1 torrent or a hybrid (its v1 side is the portable one), the full
// SHA-256 multihash for a v2-only one. The 20-byte identity is not enough for
// v2: it is the truncated form used on the wire, and a btih link built from it
// names no torrent. It reads the metadata only, never the run loop.
func (t *Torrent) MagnetXTH() string {
	if info := t.torrent.info(); info != nil {
		switch {
		case info.V2 && info.V2Hash != ([32]byte{}):
			return "urn:btmh:1220" + hex.EncodeToString(info.V2Hash[:])
		case info.HasV2 && !info.V2:
			return "urn:btih:" + hex.EncodeToString(info.Hash[:])
		}
	}
	ih := t.InfoHash()
	return "urn:btih:" + ih.String()
}

// AddedAt is the add time.
func (t *Torrent) AddedAt() time.Time {
	return t.torrent.addedAt
}

// Stats snapshots the torrent.
func (t *Torrent) Stats() Stats {
	return t.torrent.Stats()
}

// StatusWithin returns the lifecycle status, or ok=false when the run loop did
// not answer within timeout. It lets a caller enforce its own deadline even
// while a storage operation is holding the run loop.
func (t *Torrent) StatusWithin(timeout time.Duration) (Status, bool) {
	return queryWithin(t.torrent, timeout, func() Status {
		return t.torrent.status()
	})
}

// Magnet exports the link; private torrents refuse.
func (t *Torrent) Magnet() (string, error) {
	return t.torrent.Magnet()
}

// Torrent exports the .torrent bytes; it fails before metadata arrives.
func (t *Torrent) Torrent() ([]byte, error) {
	return t.torrent.Torrent()
}

// Trackers lists the torrent's trackers.
func (t *Torrent) Trackers() []Tracker {
	return t.torrent.Trackers()
}

// Peers lists the handshaked peers.
func (t *Torrent) Peers() []Peer {
	return t.torrent.Peers()
}

// Sample is what a periodic poller reads from one torrent: its stats, peers,
// trackers and connection cap.
type Sample struct {
	Stats          Stats
	Peers          []Peer
	Trackers       []Tracker
	MaxConnections int
}

// Sample reads the four in one round trip of the run loop. A poller asking
// for each separately woke every torrent four times per round, which is what
// a long list of idle torrents spent its CPU on.
func (t *Torrent) Sample() Sample {
	tt := t.torrent
	return query(tt, func() Sample {
		tt.quietCommand = true
		return Sample{Stats: tt.stats(), Peers: tt.getPeers(), Trackers: tt.getTrackers(), MaxConnections: tt.maxConnections}
	})
}

// SampleLite is Sample without the peer slice: the tick only needs the seed
// count, which Stats.Peers.Seeds carries. Skipping getPeers avoids one string
// per peer, one address string and a bitfield count per peer per tick.
type SampleLite struct {
	Stats          Stats
	Trackers       []Tracker
	MaxConnections int
}

// SampleLite reads stats, trackers and the connection cap in one run-loop
// round trip, without materializing the peers.
func (t *Torrent) SampleLite() SampleLite {
	tt := t.torrent
	return query(tt, func() SampleLite {
		tt.quietCommand = true
		return SampleLite{Stats: tt.stats(), Trackers: tt.getTrackers(), MaxConnections: tt.maxConnections}
	})
}

// Changes is a count that moves whenever the torrent's run loop handles
// something other than a Sample or a liveness probe. Read without waking the
// loop: a stopped torrent whose count has not moved since its last Sample
// would answer the same Sample again.
func (t *Torrent) Changes() uint64 {
	return t.torrent.changes.Load()
}

// Webseeds lists the HTTP sources.
func (t *Torrent) Webseeds() []Webseed {
	return t.torrent.Webseeds()
}

// Port is the listening peer port.
func (t *Torrent) Port() int {
	return t.torrent.getPort()
}

// NotifyClose fires on RemoveTorrent.
func (t *Torrent) NotifyClose() <-chan struct{} {
	return t.torrent.NotifyClose()
}

// NotifyStop carries the stop error; call after Start.
func (t *Torrent) NotifyStop() <-chan error {
	return t.torrent.NotifyError()
}

// NotifyComplete fires on download completion; call after Start.
func (t *Torrent) NotifyComplete() <-chan struct{} {
	return t.torrent.NotifyComplete()
}

// NotifyMetadata fires on magnet metadata arrival; call after Start.
func (t *Torrent) NotifyMetadata() <-chan struct{} {
	return t.torrent.NotifyMetadata()
}

// ---------------------------------------------------------------------------
// Swarm membership
// ---------------------------------------------------------------------------

// AddPeer queues a peer; silent while stopped.
func (t *Torrent) AddPeer(addr string) error {
	return t.torrent.addPeerString(addr)
}

// AddLocalPeer queues a peer announced on the local network (BEP 14), so the
// detail page can tell a local peer from one added by hand.
func (t *Torrent) AddLocalPeer(addr string) error {
	return t.torrent.addPeerFrom(addr, peersource.LSD)
}

// AddTracker appends a tracker and persists it in resume.
func (t *Torrent) AddTracker(uri string) error {
	var private bool
	if t.torrent.info() != nil {
		private = t.torrent.info().Private
	}
	tr, err := t.torrent.session.trackerManager.Get(uri, t.torrent.session.config.TrackerHTTPTimeout, t.torrent.session.getTrackerUserAgent(private), int64(t.torrent.session.config.TrackerHTTPMaxResponseSize))
	if err != nil {
		return err
	}
	err = t.torrent.session.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(torrentsBucket).Bucket([]byte(t.torrent.id))
		if b == nil {
			return nil
		}
		value := b.Get(boltdbresumer.Keys.Trackers)
		// A torrent that never had a tracker has no key in resume: the empty
		// value is not JSON, and this is exactly the case AddTracker serves
		// (adding the first tracker to a trackerless torrent).
		var trackers [][]string
		if len(value) > 0 {
			if err := json.Unmarshal(value, &trackers); err != nil {
				return err
			}
		}
		trackers = append(trackers, []string{uri})
		value, err = json.Marshal(trackers)
		if err != nil {
			return err
		}
		return b.Put(boltdbresumer.Keys.Trackers, value)
	})
	if err != nil {
		return err
	}
	t.torrent.AddTrackers([]tracker.Tracker{tr})
	return nil
}

// SetTrackers hot-swaps the tracker list (empty removes all, libtorrent
// style): connected peers stay, departed trackers get a best-effort stopped
// announce, and resume follows the new list.
func (t *Torrent) SetTrackers(uris []string) error {
	private := t.torrent.info() != nil && t.torrent.info().Private
	var (
		resolved []tracker.Tracker
		raw      [][]string
		seen     = make(map[string]struct{}, len(uris))
	)
	for _, uri := range uris {
		uri = strings.TrimSpace(uri)
		if uri == "" {
			continue
		}
		if _, dup := seen[uri]; dup {
			continue
		}
		seen[uri] = struct{}{}
		tr, err := t.torrent.session.trackerManager.Get(uri, t.torrent.session.config.TrackerHTTPTimeout, t.torrent.session.getTrackerUserAgent(private), int64(t.torrent.session.config.TrackerHTTPMaxResponseSize))
		if err != nil {
			return err
		}
		resolved = append(resolved, tr)
		raw = append(raw, []string{uri})
	}
	err := t.torrent.session.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(torrentsBucket).Bucket([]byte(t.torrent.id))
		if b == nil {
			return nil
		}
		if len(raw) == 0 {
			return b.Delete(boltdbresumer.Keys.Trackers)
		}
		value, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		return b.Put(boltdbresumer.Keys.Trackers, value)
	})
	if err != nil {
		return err
	}
	t.torrent.sendCommand(func() { t.torrent.handleSetTrackers(resolved, raw) })
	return nil
}

// AddWebseeds appends webseed URLs live; duplicates and the ceiling are
// ignored.
func (t *Torrent) AddWebseeds(urls []string) error {
	t.torrent.sendCommand(func() { t.torrent.handleAddWebseeds(urls) })
	return nil
}

// RemoveWebseeds drops webseed URLs by exact match, live.
func (t *Torrent) RemoveWebseeds(urls []string) error {
	t.torrent.sendCommand(func() { t.torrent.handleRemoveWebseeds(urls) })
	return nil
}

// ---------------------------------------------------------------------------
// Runtime tuning
// ---------------------------------------------------------------------------

// SetSequential toggles sequential download on the running torrent.
func (t *Torrent) SetSequential(sequential bool) error {
	t.torrent.sendCommand(func() { t.torrent.setOrder(sequential, t.torrent.firstLast) })
	return nil
}

// SetFirstLast toggles the file-ends-first priority on the running torrent.
func (t *Torrent) SetFirstLast(firstLast bool) error {
	t.torrent.sendCommand(func() { t.torrent.setOrder(t.torrent.sequential, firstLast) })
	return nil
}

// Sequential reports the sequential flag.
func (t *Torrent) Sequential() bool {
	return query(t.torrent, func() bool { return t.torrent.sequential })
}

// SetSuperSeeding toggles BEP 16 super-seeding live; it bites once complete.
func (t *Torrent) SetSuperSeeding(superSeeding bool) error {
	t.torrent.sendCommand(func() { t.torrent.setSuperSeeding(superSeeding) })
	return nil
}

// SuperSeeding reports the super-seeding flag.
func (t *Torrent) SuperSeeding() bool {
	return query(t.torrent, func() bool { return t.torrent.superSeeding })
}

// SelectOnly reads the BEP 53 "so" seed (nil wants everything). It copies:
// the caller must not mutate engine state.
func (t *Torrent) SelectOnly() []int {
	wanted := t.torrent.getSelectOnly()
	if len(wanted) == 0 {
		return nil
	}
	return append([]int(nil), wanted...)
}

// ClearSelectOnly drops the "so" seed, restoring Config.FileSelection (or
// want-everything) as authoritative. The daemon calls it after recording
// the seed explicitly.
func (t *Torrent) ClearSelectOnly() {
	t.torrent.setSelectOnly(nil)
}

// RefreshSelection reapplies Config.FilePriorities/FileSelection live,
// without restarting. Only priority levels change here; a different skipped
// set still needs stop/relocate/start.
func (t *Torrent) RefreshSelection() {
	t.torrent.sendCommand(func() { t.torrent.applySkippedPieces() })
}

// PieceStates maps every piece to "have", "downloading", "skipped" or ""
// (missing), in index order. False means no metadata/pieces yet. Past
// completion the picker is gone, so only "downloading" consults it.
func (t *Torrent) PieceStates() ([]string, bool) {
	states := query(t.torrent, func() []string {
		pieces := t.torrent.pieces
		if len(pieces) > 0 {
			out := make([]string, len(pieces))
			for i := range pieces {
				switch {
				case pieces[i].Done:
					out[i] = "have"
				case pieces[i].Skip:
					out[i] = "skipped"
				case t.torrent.piecePicker != nil && t.torrent.piecePicker.PieceDownloading(uint32(i)):
					out[i] = "downloading"
				default:
					out[i] = ""
				}
			}
			return out
		}
		// A stopped torrent (paused or parked) releases its piece list but keeps
		// the verified bitfield, so the map stays readable instead of looking
		// like a torrent whose metadata never arrived.
		t.torrent.mBitfield.RLock()
		defer t.torrent.mBitfield.RUnlock()
		return pieceStatesFromBitfield(t.torrent.info(), t.torrent.bitfield, t.torrent.skipBits)
	})
	return states, states != nil
}

// PieceAvailability reports, for every piece in index order, how many
// connected peers have it. False while the torrent is not downloading (no
// metadata, stopped, or complete: the picker that counts the holders exists
// only while pieces are being fetched).
func (t *Torrent) PieceAvailability() ([]uint32, bool) {
	out := query(t.torrent, func() []uint32 {
		pp := t.torrent.piecePicker
		if pp == nil || len(t.torrent.pieces) == 0 {
			return nil
		}
		counts := make([]uint32, len(t.torrent.pieces))
		for i := range counts {
			counts[i] = pp.Holders(uint32(i))
		}
		return counts
	})
	return out, out != nil
}

// pieceStatesFromBitfield maps a verified bitfield to piece states: "have",
// "skipped" (deselected file) or "" (missing). Nil when there is nothing to
// describe.
func pieceStatesFromBitfield(info *metainfo.Info, bits, skip *bitfield.Bitfield) []string {
	if info == nil || bits == nil || info.NumPieces == 0 {
		return nil
	}
	out := make([]string, info.NumPieces)
	for index := range out {
		switch {
		case bits.Test(uint32(index)):
			out[index] = "have"
		case skip != nil && skip.Test(uint32(index)):
			out[index] = "skipped"
		default:
			out[index] = ""
		}
	}
	return out
}

// PieceHashes returns the per-piece hashes (hex) in index order. Nil when the
// metadata has not arrived yet. Used by the qBittorrent API's pieceHashes.
func (t *Torrent) PieceHashes() []string {
	return query(t.torrent, func() []string {
		pieces := t.torrent.pieces
		if len(pieces) == 0 {
			return nil
		}
		out := make([]string, len(pieces))
		for i := range pieces {
			out[i] = hex.EncodeToString(pieces[i].Hash)
		}
		return out
	})
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// Start downloads (seeding past completion), persisting the started flag.
func (t *Torrent) Start() error {
	if err := t.torrent.session.resumer.WriteStarted(t.torrent.id, true); err != nil {
		return err
	}
	t.torrent.Start()
	return nil
}

// Stop halts without blocking; Stopping announces stopped, then Stopped
// follows (within ~5 s), persisting the cleared flag.
func (t *Torrent) Stop() error {
	if err := t.torrent.session.resumer.WriteStarted(t.torrent.id, false); err != nil {
		return err
	}
	t.torrent.Stop()
	return nil
}

// Announce asks trackers and DHT for peers now (minimum intervals still
// apply).
func (t *Torrent) Announce() {
	t.torrent.Announce()
}

// Verify re-hashes every file from disk: the torrent stops, verifies, and
// stays stopped.
func (t *Torrent) Verify() error {
	err := t.torrent.session.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(torrentsBucket).Bucket([]byte(t.torrent.id))
		return b.Delete([]byte("bitfield"))
	})
	if err != nil {
		return err
	}
	t.torrent.Verify()
	return nil
}

// ---------------------------------------------------------------------------
// Session transfer
// ---------------------------------------------------------------------------

// moveTimeout bounds one whole transfer. A move ships the torrent's files,
// so it cannot use a short request timeout; the bound exists so a target
// that accepts the connection and then says nothing cannot hang the caller
// (with the torrent already stopped) for ever. A variable for the tests.
var moveTimeout = time.Hour

// errMoveAborted fails the body pipe when Move leaves by a path that does
// not already close the reader with the real error (the non-200 exit), so
// prepareBody and the tar goroutine under it never stay blocked on a reader
// nobody will drain again.
var errMoveAborted = errors.New("move aborted before the transfer completed")

// Move pushes the torrent to another session's /move-torrent endpoint
// (host:port) and drops the local copy keeping its data.
func (t *Torrent) Move(target string) error {
	t.torrent.Stop()
	spec, err := t.torrent.session.resumer.Read(t.torrent.id)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), moveTimeout)
	defer cancel()

	pr, pw := io.Pipe()
	// Guard every exit after the pipe exists: paths that return without
	// closing pr first (the non-200 response below) still fail the pipe, so
	// prepareBody cannot strand. The success path sets completed once the
	// 200 is in, keeping its semantics unchanged.
	completed := false
	defer func() {
		if !completed {
			_ = pr.CloseWithError(errMoveAborted)
		}
	}()
	mw := multipart.NewWriter(pw)
	go t.prepareBody(pw, mw, spec)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target+"/move-torrent?id="+t.torrent.id, pr)
	if err != nil {
		// Fail the pipe on every exit path: prepareBody (and the tar
		// goroutine under it) block on it, and an unclosed reader stranded
		// both goroutines on every failed attempt.
		_ = pr.CloseWithError(err)
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	client := http.Client{Transport: netx.HTTPTransport()}
	resp, err := client.Do(req)
	if err != nil {
		_ = pr.CloseWithError(err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http error: %d", resp.StatusCode)
	}
	completed = true
	return t.torrent.session.RemoveTorrent(t.torrent.id, true)
}

// prepareBody streams the id, JSON metadata and tarred data parts, failing
// the pipe on the first error.
func (t *Torrent) prepareBody(pw *io.PipeWriter, mw *multipart.Writer, spec *boltdbresumer.Spec) {
	var err error
	defer func() { _ = pw.CloseWithError(err) }()

	iw, err := mw.CreateFormField("id")
	if err != nil {
		t.torrent.log.Errorln("cannot create id form filed:", err)
		return
	}
	if _, err = iw.Write([]byte(t.torrent.id)); err != nil {
		t.torrent.log.Errorln("cannot write id:", err)
		return
	}
	fw, err := mw.CreateFormField("metadata")
	if err != nil {
		t.torrent.log.Errorln("cannot create metadata form filed:", err)
		return
	}
	if err = json.NewEncoder(fw).Encode(spec); err != nil {
		t.torrent.log.Errorln("cannot encode resumer spec:", err)
		return
	}
	dw, err := mw.CreateFormField("data")
	if err != nil {
		t.torrent.log.Errorln("cannot create data form filed:", err)
		return
	}
	tpr, tpw := io.Pipe()
	go t.generateTar(tpw)
	if _, err = io.Copy(dw, tpr); err != nil {
		// Close the tar pipe with the error, or generateTar blocks for
		// ever writing to a reader nobody will drain again.
		_ = tpr.CloseWithError(err)
		t.torrent.log.Errorln("error copying pipe:", err)
		return
	}
	_ = tpr.Close()
	if err = mw.Close(); err != nil {
		t.torrent.log.Errorln("cannot close multipart writer:", err)
		return
	}
}

// generateTar streams the torrent's data dir as a tar of regular files
// (0600, paths relative to the root). A vanished root transfers empty.
func (t *Torrent) generateTar(pw *io.PipeWriter) {
	var err error
	defer func() { _ = pw.CloseWithError(err) }()

	provider, ok := t.torrent.session.storage.(*fileStorageProvider)
	if !ok {
		err = errors.New("session is not using file storage")
		return
	}
	root := provider.getDataDir(t.torrent.id)

	tw := tar.NewWriter(pw)
	walkFunc := func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		hdr := &tar.Header{
			Name: path[len(root)+1:],
			Mode: 0600,
			Size: info.Size(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.torrent.log.Errorln("cannot write tar header:", err)
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			t.torrent.log.Errorln("cannot open file:", err)
			return err
		}
		_, err = io.Copy(tw, f)
		f.Close()
		if err != nil {
			t.torrent.log.Errorln("cannot copy storage file to tar writer:", err)
			return err
		}
		return nil
	}
	err = filepath.Walk(root, walkFunc)
	if os.IsNotExist(err) {
		err = nil
		return
	}
	if err != nil {
		t.torrent.log.Errorln("error walking files:", err)
		return
	}
	if err = tw.Close(); err != nil {
		t.torrent.log.Errorln("cannot close tar writer:", err)
		return
	}
}
