package dht

import (
	"net"
	"sort"
	"time"
)

// A peer lookup (get_peers for a download) walks closest-first towards the
// nodes that store the swarm, like the scrape does. Asking only the closest
// nodes of our own table, and following their referrals only while the
// download wanted more peers, stopped one hop away: with NumTargetPeers at 0
// (the engine's setting) the referrals were never followed, and with the
// table full (500 nodes, most of the time) the nodes they named were refused
// anyway. The lookup found no peer for almost every swarm.

const (
	// peerWalkMaxQueries bounds the queries of one lookup.
	peerWalkMaxQueries = 64
	// peerWalkFanout is how many new queries a reply may start.
	peerWalkFanout = 2
	// peerWalkEnough is how many replies with peers end the walk early: the
	// nodes that store a swarm are about eight, and a few of them already
	// return most of its peers.
	peerWalkEnough = 6
	// peerWalkWindow is how long a walk collects replies before it announces
	// and ends. The closest nodes answer within about two seconds.
	peerWalkWindow = 4 * time.Second
	// maxPeerWalks bounds the walks running at once; a session starting many
	// torrents queues the rest (maxPeerWalkWaiting at most).
	maxPeerWalks       = 8
	maxPeerWalkWaiting = 1024
	// peerWalkAnnounce is how many of the closest nodes that answered with a
	// token receive our announce_peer (BEP 5: the K closest).
	peerWalkAnnounce = 8
)

// peerWalk is one running peer lookup.
type peerWalk struct {
	walkFront
	started time.Time
	// valueReplies counts the replies that carried peers.
	valueReplies int
	// closest holds the answering nodes with a token, closest first.
	closest []walkResponder
}

// walkResponder is a node that answered the walk, kept for the announce.
type walkResponder struct {
	address  net.UDPAddr
	distance string
	token    string
}

// startPeerWalk starts a lookup for ih unless one is running; past
// maxPeerWalks it waits for a free slot.
func (d *DHT) startPeerWalk(ih InfoHash, now time.Time) {
	if d.peerWalks == nil {
		d.peerWalks = make(map[InfoHash]*peerWalk)
		d.peerWalkWaiting = make(map[InfoHash]struct{})
	}
	if _, running := d.peerWalks[ih]; running {
		return
	}
	if len(d.peerWalks) >= maxPeerWalks {
		if len(d.peerWalkWaiting) < maxPeerWalkWaiting {
			d.peerWalkWaiting[ih] = struct{}{}
		}
		return
	}
	delete(d.peerWalkWaiting, ih)
	w := &peerWalk{walkFront: walkFront{asked: map[string]bool{}}, started: now}
	d.peerWalks[ih] = w
	for _, r := range d.walkStart(ih, now) {
		if w.claim(r.address.String(), peerWalkMaxQueries) {
			d.getPeersFrom(r, ih)
		}
	}
}

// walkStart is where a walk towards ih begins: the closest nodes of the
// table, even those asked about it a moment ago (the recent-contact filter
// spares a node the repeated queries of the old lookups, but left a walk
// repeated within 15 s with nobody to start from), skipping only the
// congested ones; on an empty table the bootstrap routers, as transient
// contacts when the table is full, since a full table refused them too.
func (d *DHT) walkStart(target InfoHash, now time.Time) []*remoteNode {
	var closest []*remoteNode
	for _, r := range d.routingTable.lookup(target) {
		if len(r.pendingQueries) <= maxNodePendingQueries {
			closest = append(closest, r)
		}
	}
	if len(closest) == 0 {
		for _, s := range d.routers() {
			if r, e := d.routingTable.lookupContact("", s, d.config.UDPProto, now); e == nil {
				closest = append(closest, r)
			}
		}
	}
	return closest
}

// followPeerWalk records a plain get_peers reply in the walk of its info
// hash and asks the next closest nodes. It reports false when no walk runs
// for ih, so the caller keeps the old one-shot handling.
func (d *DHT) followPeerWalk(node *remoteNode, ih InfoHash, r getPeersResponse) bool {
	w, ok := d.peerWalks[ih]
	if !ok {
		return false
	}
	if r.Values != nil {
		w.valueReplies++
	}
	if node.id != "" && r.Token != "" {
		w.noteResponder(walkResponder{address: node.address, distance: hashDistance(ih, InfoHash(node.id)), token: r.Token})
	}
	if w.valueReplies >= peerWalkEnough {
		return true
	}
	d.advance(&w.walkFront, node, ih, d.nodeResponseFields(r.Nodes, r.Nodes6), peerWalkFanout, peerWalkMaxQueries, func(next *remoteNode) {
		d.getPeersFrom(next, ih)
	})
	return true
}

// noteResponder keeps the peerWalkAnnounce closest answering nodes.
func (w *peerWalk) noteResponder(n walkResponder) {
	i := sort.Search(len(w.closest), func(i int) bool { return w.closest[i].distance >= n.distance })
	for j := i; j < len(w.closest) && w.closest[j].distance == n.distance; j++ {
		if w.closest[j].address.String() == n.address.String() {
			return
		}
	}
	if i >= peerWalkAnnounce {
		return
	}
	w.closest = append(w.closest, walkResponder{})
	copy(w.closest[i+1:], w.closest[i:])
	w.closest[i] = n
	if len(w.closest) > peerWalkAnnounce {
		w.closest = w.closest[:peerWalkAnnounce]
	}
}

// runPeerWalkTick ends the walks whose window closed, announcing a local
// download to the closest nodes that answered, then starts the waiting ones.
func (d *DHT) runPeerWalkTick(now time.Time) {
	for ih, w := range d.peerWalks {
		if now.Sub(w.started) < peerWalkWindow {
			continue
		}
		delete(d.peerWalks, ih)
		if port := d.peerStore.hasLocalDownload(ih); port != 0 {
			for _, n := range w.closest {
				d.announcePeer(n.address, ih, port, n.token)
			}
		}
	}
	for ih := range d.peerWalkWaiting {
		if len(d.peerWalks) >= maxPeerWalks {
			break
		}
		d.startPeerWalk(ih, now)
	}
}
