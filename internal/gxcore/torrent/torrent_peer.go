package torrent

import (
	"net"
	"strconv"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/ctxutil"
	"github.com/buzzqw/gextto/internal/gxcore/internal/handshaker/outgoinghandshaker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/mse"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peersource"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resolver"
)

// setNeedMorePeers tells the announce machinery whether the swarm still
// wants peers.
func (t *torrent) setNeedMorePeers(val bool) {
	for _, an := range t.announcers {
		an.NeedMorePeers(val)
	}
	if t.dhtAnnouncer != nil {
		t.dhtAnnouncer.NeedMorePeers(val)
	}
}

// addPeerString queues a "host:port" peer from the operator: literals go
// straight to the dial pool, names resolve in the background.
func (t *torrent) addPeerString(addr string) error {
	return t.addPeerFrom(addr, peersource.Manual)
}

// addPeerFrom queues a "host:port" peer and records where it came from, so the
// detail page can say which source works for the torrent.
func (t *torrent) addPeerFrom(addr string, source peersource.Source) error {
	hoststr, portstr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port64, err := strconv.ParseUint(portstr, 10, 16)
	if err != nil {
		return err
	}
	port := int(port64)
	ip := net.ParseIP(hoststr)
	if ip == nil {
		go t.resolveAndAddPeer(hoststr, port, source)
		return nil
	}
	taddr := &net.TCPAddr{IP: ip, Port: port}
	if source == peersource.Manual {
		go t.AddPeers([]*net.TCPAddr{taddr})
		return nil
	}
	t.sendCommand(func() {
		t.handleNewPeers([]*net.TCPAddr{taddr}, source)
	})
	return nil
}

// resolveAndAddPeer resolves a peer added by hand without the blocklist
// (operator overrides) and feeds it to the swarm with its own source.
func (t *torrent) resolveAndAddPeer(host string, port int, source peersource.Source) {
	ctx, cancel := ctxutil.FromChan(t.closeC)
	defer cancel()
	ip, resolvedPort, err := resolver.Resolve(ctx, net.JoinHostPort(host, strconv.Itoa(port)), t.session.config.DNSResolveTimeout, nil)
	if err != nil {
		return
	}
	t.sendCommand(func() {
		t.handleNewPeers([]*net.TCPAddr{{IP: ip, Port: resolvedPort}}, source)
	})
}

// handleNewPeers absorbs discovered addresses: eagerness off (we have
// candidates again), unless stopped. A seeding torrent dials too: it has
// nothing to download, but a leecher behind a NAT cannot reach us, so the only
// way to find someone to upload to is to knock.
func (t *torrent) handleNewPeers(addrs []*net.TCPAddr, source peersource.Source) {
	t.log.Debugf("received %d peers from %s", len(addrs), source)
	t.setNeedMorePeers(false)
	if status := t.status(); status == Stopped || status == Stopping {
		return
	}
	addrs = t.filterBannedIPs(addrs)
	if source == peersource.PEX {
		// PEX is the one channel where a peer names addresses for us.
		// Tracker, DHT and manual peers keep every address: a private
		// tracker on the LAN is legitimate, a stranger gossiping
		// 127.0.0.1 is not.
		addrs = filterLocalEndpoints(addrs)
	}
	t.addrList.Push(addrs, source)
	t.dialAddresses()
}

// ipBanned checks the per-torrent ban plus the session-wide time-limited ban
// set on corrupt data.
func (t *torrent) ipBanned(ip string) bool {
	if _, ok := t.bannedPeerIPs[ip]; ok {
		return true
	}
	return t.session != nil && t.session.IsBannedIP(ip)
}

// maxRememberedPeerIPs bounds the per-torrent address sets (banned peers, seeds
// that answered "both seeds", endpoints already offered a holepunch). A busy
// swarm can meet thousands of distinct addresses over days; the sets are
// dropped and start over past the cap instead of growing for the life of the
// torrent. The session-wide ban (with its TTL) still covers the recent past.
const maxRememberedPeerIPs = 4096

// rememberPeerIP adds ip to a bounded address set.
func rememberPeerIP(set map[string]struct{}, ip string) {
	if ip == "" {
		return
	}
	if _, ok := set[ip]; ok {
		return
	}
	if len(set) >= maxRememberedPeerIPs {
		clear(set)
	}
	set[ip] = struct{}{}
}

// filterBannedIPs drops the addresses banned in this torrent or in the
// session, preserving the order and reusing the slice.
func (t *torrent) filterBannedIPs(a []*net.TCPAddr) []*net.TCPAddr {
	b := a[:0]
	for _, x := range a {
		if !t.ipBanned(x.IP.String()) {
			b = append(b, x)
		}
	}
	return b
}

// localEndpoint reports an address a remote peer must never make us dial:
// loopback, link-local, unspecified or multicast. None of them can be a
// BitTorrent peer reached through someone else's gossip, and dialling them on
// request turns the client into a scanner of its own host and router
// (libtorrent refuses them at PEX and, since 2.1.1, at the holepunch
// rendezvous). Private LAN addresses stay: a peer on the same network
// legitimately gossips them, and BEP 40 already ranks them.
func localEndpoint(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast()
}

// filterLocalEndpoints drops the addresses localEndpoint refuses, preserving
// the order and reusing the slice.
func filterLocalEndpoints(addrs []*net.TCPAddr) []*net.TCPAddr {
	b := addrs[:0]
	for _, a := range addrs {
		if a == nil || localEndpoint(a.IP) {
			continue
		}
		b = append(b, a)
	}
	return b
}

// seedDialBudget is how many outgoing connections a seeding torrent keeps
// open. A seed has nothing to download: the connections exist only to find
// leechers to upload to, and each one that turns out to be a seed costs a slot
// and a handshake, so the budget stays small.
const seedDialBudget = 10

// dialBudget is how many outgoing connections the torrent may open: the
// session's MaxPeerDial while downloading, seedDialBudget while seeding, none
// while seeding when the session keeps seeds to incoming connections only.
func (t *torrent) dialBudget() int {
	maxDial := t.session.config.MaxPeerDial
	if t.completed {
		if t.session.noSeedDials.Load() {
			return 0
		}
		maxDial = min(maxDial, seedDialBudget)
	}
	if t.maxConnections > 0 {
		if allowed := t.maxConnections - len(t.peers) - len(t.incomingHandshakers); allowed < maxDial {
			maxDial = allowed
		}
	}
	return maxDial
}

// dialAddresses fills the outgoing dial budget from the candidate pool.
// An emptied pool marks the swarm hungry again while downloading; a seed stays
// quiet, because the next regular announce brings a fresh list and an eager one
// would only repeat the seeds it already knows.
func (t *torrent) dialAddresses() {
	peersConnected := func() int {
		return len(t.outgoingPeers) + len(t.outgoingHandshakers)
	}
	maxDial := t.dialBudget()
	for peersConnected() < maxDial {
		addr, src := t.nextDialAddress()
		if addr == nil {
			if !t.completed {
				t.setNeedMorePeers(true)
			}
			return
		}
		ip := addr.IP.String()
		h := outgoinghandshaker.New(addr, src)
		t.outgoingHandshakers[h] = struct{}{}
		t.connectedPeerIPs[ip] = struct{}{}
		go h.Run(
			t.session.config.PeerConnectTimeout,
			t.session.config.PeerHandshakeTimeout,
			t.peerID,
			t.infoHash,
			t.outgoingHandshakerResultC,
			t.ourExtensions(),
			t.session.config.DisableOutgoingEncryption,
			t.session.config.ForceOutgoingEncryption,
		)
	}
}

// nextDialAddress pops the next candidate worth a dial: the ones we are
// already connected to are skipped without consuming budget, and so are the
// seeds that already answered "both seeds" while we are one — the memory goes
// with the seeding, and a torrent that needs pieces again must knock on them.
func (t *torrent) nextDialAddress() (*net.TCPAddr, peersource.Source) {
	for {
		addr, src := t.addrList.Pop()
		if addr == nil {
			return nil, 0
		}
		ip := addr.IP.String()
		if _, ok := t.connectedPeerIPs[ip]; ok {
			continue
		}
		if _, ok := t.seedPeerIPs[ip]; ok && t.completed {
			continue
		}
		return addr, src
	}
}

// startPeer adopts a handshaked connection: PEX seeding, duplicate-id
// rejection (same id twice means a crossed or replayed connection), peer
// registration and pump startup, metrics and greeting messages, and a kick
// for the v2 layer fetch on magnet torrents.
func (t *torrent) startPeer(
	conn net.Conn,
	source peersource.Source,
	peers map[*peer.Peer]struct{},
	peerID [20]byte,
	extensions [8]byte,
	cipher mse.CryptoMethod,
) {
	addr := conn.RemoteAddr().(*net.TCPAddr)
	if t.session.refuseClientByID(peerID) {
		t.log.Debugf("peer refused by the client filter. addr: %s", addr)
		conn.Close()
		delete(t.connectedPeerIPs, addr.IP.String())
		// Not dialled again: the same client would be refused again.
		rememberPeerIP(t.bannedPeerIPs, addr.IP.String())
		t.dialAddresses()
		return
	}
	if _, ok := t.peerIDs[peerID]; ok {
		if old := t.silentPeer(func(pe *peer.Peer) bool { return pe.ID == peerID }); old != nil {
			// Same peer, new socket, old one silent: keep the live one.
			t.log.Debugf("replacing silent connection of the same peer id. addr: %s", addr)
			oldIP := old.IP()
			t.closePeer(old)
			if oldIP == addr.IP.String() {
				// closePeer released the address this connection holds.
				t.connectedPeerIPs[oldIP] = struct{}{}
			}
		}
	}
	if _, ok := t.peerIDs[peerID]; ok {
		t.log.Debugf("peer with same id already connected. addr: %s id: %s", addr, peerID)
		conn.Close()
		delete(t.connectedPeerIPs, addr.IP.String())
		t.dialAddresses()
		return
	}
	t.peerIDs[peerID] = struct{}{}

	bucketDownload, bucketUpload := t.peerLimiters(conn.RemoteAddr())
	pe := peer.New(conn, &t.session.wire, source, peerID, extensions, cipher, t.session.config.PieceReadTimeout, t.session.config.RequestTimeout, t.session.config.MaxRequestsIn, int(t.session.config.MaxMetadataSize), bucketDownload, bucketUpload)
	pe.SetUploadClasses(&t.session.uploadClasses)
	t.peers[pe] = struct{}{}
	t.pexAddPeer(pe.WatchAddr())
	t.wakeUnchoke()
	peers[pe] = struct{}{}
	if t.info() != nil {
		pe.Bitfield = bitfield.New(t.info().NumPieces)
	}
	go pe.Run(t.messages, t.pieceMessagesC.SendC(), t.peerSnubbedC, t.peerDisconnectedC)
	t.session.metrics.Peers.Inc(1)
	t.emitPeer(EventPeerConnected, pe.Addr().String())
	t.sendFirstMessage(pe)
	t.recentlySeen.Add(pe.WatchAddr())
	t.startV2LayerDownload()
}

// sendFirstMessage greets a peer: availability first (super-seed offer or
// bitfield), then the extension handshake, the DHT port, and the
// allowed-fast set — skipped while super-seeding, where unadvertised pieces
// must stay ungrabbable (libtorrent parity).
func (t *torrent) sendFirstMessage(p *peer.Peer) {
	if t.superSeedActive() {
		t.superSeedStartPeer(p, true)
	} else {
		t.sendBitfield(p)
	}
	if p.ExtensionsEnabled {
		t.sendExtensionHandshake(p)
	}
	if p.DHTEnabled {
		p.SendMessage(peerprotocol.PortMessage{Port: t.session.config.DHTPort})
	}
	if p.FastEnabled && t.pieces != nil && !t.superSeedActive() {
		p.GenerateAndSendAllowedFastMessages(t.session.config.AllowedFastSet, t.info().NumPieces, t.infoHash, t.pieces)
	}
}

// sendExtensionHandshake sends our BEP 10 handshake, flagging upload_only
// while a (partial) seed per BEP 21 and carrying the port peers can reach us
// on: an outgoing connection's local port is ephemeral, so leaving "p" out
// makes other clients gossip an unreachable port for us.
func (t *torrent) sendExtensionHandshake(p *peer.Peer) {
	var metadataSize uint32
	if t.info() != nil {
		metadataSize = uint32(len(t.info().Bytes))
	}
	listenPort := 0
	if p := t.getPort(); p > 0 && p <= 65535 {
		listenPort = p
	}
	p.SendMessage(peerprotocol.ExtensionMessage{
		ExtendedMessageID: peerprotocol.ExtensionIDHandshake,
		Payload: peerprotocol.NewExtensionHandshake(
			metadataSize,
			t.getClientVersion(),
			p.Addr().IP,
			t.session.config.MaxRequestsIn,
			t.session.config.Holepunch,
			t.uploadOnly(),
			listenPort,
		),
	})
}

// sendBitfield advertises our pieces compactly for fast peers
// (have-all/have-none) and verbatim otherwise.
func (t *torrent) sendBitfield(p *peer.Peer) {
	bf := t.bitfield
	switch {
	case p.FastEnabled && bf != nil && bf.All():
		p.SendMessage(peerprotocol.HaveAllMessage{})
	case p.FastEnabled && (bf == nil || bf.Count() == 0):
		p.SendMessage(peerprotocol.HaveNoneMessage{})
	case bf != nil:
		bitfieldData := make([]byte, len(bf.Bytes()))
		copy(bitfieldData, bf.Bytes())
		p.SendMessage(&peerprotocol.BitfieldMessage{Data: bitfieldData})
	}
}

// getClientVersion reports the extension-handshake client string, masked for
// private torrents and omitted in anonymous mode.
func (t *torrent) getClientVersion() string {
	private := t.info() != nil && t.info().Private
	return t.session.clientVersion(private)
}

// clientVersion is the BEP 10 client string for a public or private torrent.
func (s *Session) clientVersion(private bool) string {
	if s.config.AnonymousMode {
		return ""
	}
	if private {
		return s.config.PrivateExtensionHandshakeClientVersion
	}
	if version := s.config.PublicExtensionHandshakeClientVersion; version != "" {
		return version
	}
	return publicExtensionHandshakeClientVersion
}

// processQueuedMessages replays the messages peers sent before metadata
// arrived, now that the torrent can interpret them.
func (t *torrent) processQueuedMessages() {
	for pe := range t.peers {
		for _, msg := range pe.Messages {
			t.handlePeerMessage(peer.Message{Peer: pe, Message: msg})
		}
		pe.Messages = nil
		pe.QueuedBytes = 0
	}
}

// handlePeerSnubbed slows a stalled peer down to the base request queue (as
// after a choke) and tells the picker, or parks a stalled metadata fetch.
func (t *torrent) handlePeerSnubbed(pe *peer.Peer) {
	if m := t.pieceDownloaders[pe]; len(m) > 0 {
		// A stopped snub timer may still fire after a choke.
		if pe.PeerChoking {
			return
		}
		pe.Snubbed = true
		t.resetRequestQueue(pe)
		if t.piecePicker != nil {
			for _, pd := range m {
				t.piecePicker.HandleSnubbed(pe, pd.Piece.Index)
			}
		}
		t.startPieceDownloaders()
	} else if id, ok := t.infoDownloaders[pe]; ok {
		pe.Snubbed = true
		t.infoDownloadersSnubbed[pe] = id
		t.startInfoDownloaders()
	}
}
