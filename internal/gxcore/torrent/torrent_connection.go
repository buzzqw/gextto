package torrent

import (
	"net"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/handshaker/incominghandshaker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/safego"
)

// handleNewConnection vets an accepted socket through the admission gates —
// capacity, blocklist, duplicate IP, session ban — and handshakes the
// survivors. Rejections close the socket immediately and say why at debug
// level; the IP is only pinned once a handshaker owns it.
func (t *torrent) handleNewConnection(conn net.Conn) {
	// The socket comes from the network: a fault while vetting it closes the
	// socket and leaves the session untouched.
	defer safego.RecoverWith(t.log, "incoming connection handler", func() { conn.Close() })
	remote := conn.RemoteAddr().String()
	if len(t.incomingHandshakers)+len(t.incomingPeers) >= t.session.config.MaxPeerAccept {
		t.log.Debugln("incoming peer limit reached, rejecting peer", remote)
		conn.Close()
		return
	}
	ip := conn.RemoteAddr().(*net.TCPAddr).IP
	ipstr := ip.String()
	if t.session.config.BlocklistEnabledForIncomingConnections && t.session.blocklist != nil && t.session.blocklist.Blocked(ip) {
		t.session.noteBlocked()
		t.log.Debugln("peer is blocked:", remote)
		conn.Close()
		return
	}
	if _, ok := t.connectedPeerIPs[ipstr]; ok {
		old := t.silentPeer(func(pe *peer.Peer) bool { return pe.IP() == ipstr })
		if old == nil {
			t.log.Debugln("received duplicate connection from same IP: ", ipstr)
			conn.Close()
			return
		}
		// The peer is reconnecting over a connection that died without a FIN:
		// the new one wins instead of waiting out the old read window.
		t.log.Debugln("replacing silent connection from same IP: ", ipstr)
		t.closePeer(old)
		if _, still := t.connectedPeerIPs[ipstr]; still {
			conn.Close()
			return
		}
	}
	if t.ipBanned(ipstr) {
		t.log.Debugln("connection attempt from banned IP: ", ipstr)
		conn.Close()
		return
	}
	// The per-torrent connection cap is not checked here: the incoming peer
	// must complete the handshake first, and the slot (possibly freed by
	// closing an idle connection) is decided in handleIncomingHandshakeDone
	// or handleRoutedConnection. Otherwise a stranger could drop our
	// connections by opening sockets and abandoning them.
	h := incominghandshaker.New(conn)
	t.incomingHandshakers[h] = struct{}{}
	t.connectedPeerIPs[ipstr] = struct{}{}
	go h.Run(
		t.peerID,
		t.getSKey,
		t.checkInfoHash,
		t.incomingHandshakerResultC,
		t.session.config.PeerHandshakeTimeout,
		t.ourExtensions(),
		t.session.config.ForceIncomingEncryption,
	)
}

// staleConnectionAfter is how long an established peer must have sent nothing
// before a new connection from the same address or peer id replaces it. A
// healthy peer sends a keepalive at least every two minutes and seldom
// reconnects while its connection works, so a reconnect over a silent one
// means the old socket died without a FIN (a NAT reset, a sleeping laptop).
var staleConnectionAfter = time.Minute

// silentPeer returns the established peer matching match that has been silent
// for staleConnectionAfter, or nil.
func (t *torrent) silentPeer(match func(*peer.Peer) bool) *peer.Peer {
	for pe := range t.peers {
		if match(pe) && pe.SilentFor() >= staleConnectionAfter {
			return pe
		}
	}
	return nil
}
