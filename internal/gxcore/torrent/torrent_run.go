package torrent

import (
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/peersource"
)

// run is the torrent event loop: every subsystem (peers, trackers, storage,
// timers) reports here over channels, and the loop mutates the torrent
// state single-threaded. Public API calls arrive as commands carrying their
// own behavior — torrent_commands.go lists what can come through commandC.
// unchokeEvery paces the unchoke round of a running torrent.
const unchokeEvery = 10 * time.Second

func (t *torrent) run() {
	t.unchokeTicker = time.NewTicker(unchokeEvery)
	defer t.unchokeTicker.Stop()
	if t.status() == Stopped {
		// A queued or paused torrent has no peers to unchoke: start() turns
		// the round on.
		t.markStopped()
	}

	for {
		select {
		case <-t.closeC:
			t.close()
			close(t.doneC)
			return
		case f := <-t.commandC:
			f()
		case <-t.announcersStoppedC:
			t.handleStopped()
		case p := <-t.allocatorProgressC:
			t.bytesAllocated = p.AllocatedSize
		case al := <-t.allocatorResultC:
			t.handleAllocationDone(al)
		case p := <-t.verifierProgressC:
			t.checkedPieces = p.Checked
		case bits := <-t.checkPrefixC:
			t.saveCheckPrefix(bits)
		case <-t.storageRetryC:
			t.retryStorage()
		case <-t.uploadReadFailedC:
			t.handleUploadReadFailure()
		case ve := <-t.verifierResultC:
			t.handleVerificationDone(ve)
		case data := <-t.ramNotifyC:
			data.RAMQueued = false
			t.startSinglePieceDownloader(data)
		case addrs := <-t.addrsFromTrackers:
			t.handleNewPeers(addrs, peersource.Tracker)
		case addrs := <-t.dhtPeersC:
			t.handleNewPeers(addrs, peersource.DHT)
		case conn := <-t.incomingConnC:
			t.handleNewConnection(conn)
		case h := <-t.routedConnC:
			t.handleRoutedConnection(h)
		case res := <-t.webseedPieceResultC.ReceiveC():
			t.handleWebseedPieceResult(res)
		case src := <-t.webseedRetryC:
			t.startPieceDownloaderForWebseed(src)
		case r := <-t.seedHashC:
			t.handleSeedHashDone(r)
		case pw := <-t.pieceWriterResultC:
			t.handlePieceWriteDone(pw)
			t.maybeStartDeferredMerge()
		case <-t.laterMergeC:
			t.handleLaterMergeRequest()
		case pe := <-t.peerSnubbedC:
			t.handlePeerSnubbed(pe)
		case <-t.unchokeTicker.C:
			t.prunePeers()
			t.tuneUploadSlots(time.Now())
			t.unchoker.TickUnchoke(t.getPeersForUnchoker(), t.completed)
			t.updateUploadClasses(false)
			t.superSeedTick(time.Now())
			t.expireV2HashRequests(time.Now())
			t.idleUnchokeIfAlone()
		case ih := <-t.incomingHandshakerResultC:
			t.handleIncomingHandshakeDone(ih)
		case oh := <-t.outgoingHandshakerResultC:
			t.handleOutgoingHandshakeDone(oh)
		case pe := <-t.peerDisconnectedC:
			t.closePeer(pe)
		case pm := <-t.pieceMessagesC.ReceiveC():
			t.handlePieceMessage(pm)
		case pm := <-t.messages:
			t.handlePeerMessage(pm)
		}
		if t.quietCommand {
			t.quietCommand = false
		} else {
			t.changes.Add(1)
		}
	}
}

// markRunning turns the unchoke round on when the torrent starts and tells the
// health check to probe it at the normal pace.
func (t *torrent) markRunning() {
	t.loopStopped.Store(false)
	t.unchokeIdle = false
	if t.unchokeTicker != nil {
		t.unchokeTicker.Reset(unchokeEvery)
	}
}

// idleUnchokeIfAlone pauses the unchoke round of a running torrent left
// without peers: every job of the round (choking, pruning, super-seeding,
// v2 hash-request expiry) is about connected peers, and a long seeding list
// with nobody connected woke ten times a second for nothing. The first peer
// brings the round back (wakeUnchoke).
func (t *torrent) idleUnchokeIfAlone() {
	if len(t.peers) == 0 && t.unchokeTicker != nil && !t.loopStopped.Load() {
		t.unchokeTicker.Stop()
		t.unchokeIdle = true
	}
}

// wakeUnchoke restarts a round paused by idleUnchokeIfAlone.
func (t *torrent) wakeUnchoke() {
	if t.unchokeIdle && t.unchokeTicker != nil && !t.loopStopped.Load() {
		t.unchokeIdle = false
		t.unchokeTicker.Reset(unchokeEvery)
	}
}

// markStopped turns them down when it stops: with no peers there is nothing
// to unchoke and no I/O to watch, and a hundred queued torrents woke ten times
// a second for each.
func (t *torrent) markStopped() {
	t.loopStopped.Store(true)
	if t.unchokeTicker != nil {
		t.unchokeTicker.Stop()
	}
}
