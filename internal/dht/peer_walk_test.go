package dht

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// newWalkTestDHT is a client node with the engine's peer target (0: the
// engine never asks for "more peers") and a consumer for the found peers.
func newWalkTestDHT(t *testing.T) (*DHT, *fakeConn) {
	t.Helper()
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.config.NumTargetPeers = 0
	d.peerStore = newPeerStore(16, 16)
	d.PeersRequestResults = make(chan map[InfoHash][]string, 16)
	return d, conn
}

// plainQueryTo returns the transaction of the plain get_peers last written to
// addr, failing when none was sent there.
func plainQueryTo(t *testing.T, conn *fakeConn, addr string) string {
	t.Helper()
	for i := len(conn.writes) - 1; i >= 0; i-- {
		if conn.addrs[i].String() != addr {
			continue
		}
		v, err := decodeBencode(conn.writes[i])
		if err != nil {
			continue
		}
		m, _ := v.(map[string]interface{})
		if m["q"] != "get_peers" {
			continue
		}
		tid, _ := m["t"].(string)
		return tid
	}
	t.Fatalf("no get_peers was sent to %s", addr)
	return ""
}

// announcesTo lists the addresses that received an announce_peer.
func announcesTo(conn *fakeConn) []string {
	var out []string
	for i, raw := range conn.writes {
		v, err := decodeBencode(raw)
		if err != nil {
			continue
		}
		if m, _ := v.(map[string]interface{}); m["q"] == "announce_peer" {
			out = append(out, conn.addrs[i].String())
		}
	}
	return out
}

func peersFound(d *DHT, ih InfoHash) int {
	n := 0
	for {
		select {
		case m := <-d.PeersRequestResults:
			n += len(m[ih])
		default:
			return n
		}
	}
}

// TestPeerLookupFollowsCloserNodes: the nodes that store a swarm are rarely in
// our table. A lookup must follow the closer nodes a reply names even when the
// engine asks for no peer target; it used to stop at the first hop and found
// no peer for almost every swarm.
func TestPeerLookupFollowsCloserNodes(t *testing.T) {
	d, conn := newWalkTestDHT(t)
	ih := InfoHash("01234567890123456789")
	far := strings.Repeat("\xf0", 20)
	near := "0123456789012345678\xff"
	d.insertTestNode(t, "192.0.2.1:6881", far, "udp4")

	d.getPeers(ih)
	first, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	tid := plainQueryTo(t, conn, "192.0.2.1:6881")
	d.processGetPeerResults(first, responseType{T: tid, R: getPeersResponse{Id: far, Nodes: near + encodeCompactPeerAddr("192.0.2.2:6881")}})
	tid2 := plainQueryTo(t, conn, "192.0.2.2:6881")

	second, _, _, _ := d.routingTable.hostPortToNode("192.0.2.2:6881", "udp4")
	values := []string{encodeCompactPeerAddr("10.5.0.1:51413"), encodeCompactPeerAddr("10.5.0.2:51413")}
	d.processGetPeerResults(second, responseType{T: tid2, R: getPeersResponse{Id: near, Values: values}})
	if got := peersFound(d, ih); got != 2 {
		t.Fatalf("%d peers found, want the 2 of the node that stores the swarm", got)
	}
}

// TestPeerLookupWalksPastAFullTable: with the table full, the closer nodes are
// transient contacts; their replies must still deliver peers, and the table
// must not grow.
func TestPeerLookupWalksPastAFullTable(t *testing.T) {
	d, conn := newWalkTestDHT(t)
	ih := InfoHash("01234567890123456789")
	far := strings.Repeat("\xf0", 20)
	near := "0123456789012345678\xff"
	d.insertTestNode(t, "192.0.2.1:6881", far, "udp4")
	d.routingTable.maxNodes = 1

	d.getPeers(ih)
	tid := plainQueryTo(t, conn, "192.0.2.1:6881")
	d.handleResponsePacket(
		packetType{raddr: net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 6881}},
		responseType{T: tid, Y: "r", R: getPeersResponse{Id: far, Nodes: near + encodeCompactPeerAddr("192.0.2.2:6881")}})
	tid2 := plainQueryTo(t, conn, "192.0.2.2:6881")
	d.handleResponsePacket(
		packetType{raddr: net.UDPAddr{IP: net.ParseIP("192.0.2.2"), Port: 6881}},
		responseType{T: tid2, Y: "r", R: getPeersResponse{Id: near, Values: []string{encodeCompactPeerAddr("10.5.0.1:51413")}}})
	if got := peersFound(d, ih); got != 1 {
		t.Fatalf("%d peers found, want 1: the reply of a node outside the full table was lost", got)
	}
	if d.routingTable.length() != 1 {
		t.Fatalf("the table grew to %d nodes past its limit", d.routingTable.length())
	}
}

// TestPeerLookupAnnouncesToTheClosest: a download is announced when the walk
// ends, to the peerWalkAnnounce closest nodes that answered with a token
// (BEP 5), not to every node met on the way.
func TestPeerLookupAnnouncesToTheClosest(t *testing.T) {
	d, conn := newWalkTestDHT(t)
	ih := InfoHash(strings.Repeat("\x00", 20))
	d.peerStore.addLocalDownload(ih, 51413)
	start := time.Now()
	d.startPeerWalk(ih, start)
	var nodes []*remoteNode
	for i := 0; i < 10; i++ {
		id := []byte(strings.Repeat("\x00", 20))
		id[0] = byte(i + 1) // node i is closer than node i+1
		addr := fmt.Sprintf("198.51.100.%d:6881", i+1)
		d.insertTestNode(t, addr, string(id), "udp4")
		r, _, _, _ := d.routingTable.hostPortToNode(addr, "udp4")
		d.getPeersFrom(r, ih)
		nodes = append(nodes, r)
	}
	for i := len(nodes) - 1; i >= 0; i-- { // farthest answer first
		r := nodes[i]
		d.processGetPeerResults(r, responseType{T: plainQueryTo(t, conn, r.address.String()), R: getPeersResponse{Id: r.id, Token: "tok"}})
	}
	if got := announcesTo(conn); len(got) != 0 {
		t.Fatalf("announced to %v before the walk ended", got)
	}
	d.runPeerWalkTick(start.Add(peerWalkWindow))
	got := announcesTo(conn)
	if len(got) != peerWalkAnnounce {
		t.Fatalf("announced to %d nodes, want the %d closest", len(got), peerWalkAnnounce)
	}
	for _, a := range got {
		if a == "198.51.100.9:6881" || a == "198.51.100.10:6881" {
			t.Fatalf("announced to %s, one of the two farthest", a)
		}
	}
	if _, running := d.peerWalks[ih]; running {
		t.Fatal("the walk is still running after its window")
	}
}

// TestPeerLookupsAreBounded: a session starting many torrents runs at most
// maxPeerWalks walks at once and queues the rest; a walk never exceeds its
// query budget, however many nodes the replies name.
func TestPeerLookupsAreBounded(t *testing.T) {
	d, conn := newWalkTestDHT(t)
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xff", 20), "udp4")
	start := time.Now()
	for i := 0; i < maxPeerWalks+3; i++ {
		d.startPeerWalk(InfoHash(fmt.Sprintf("%020d", i)), start)
	}
	if len(d.peerWalks) != maxPeerWalks || len(d.peerWalkWaiting) != 3 {
		t.Fatalf("%d walks running and %d waiting, want %d and 3", len(d.peerWalks), len(d.peerWalkWaiting), maxPeerWalks)
	}
	d.runPeerWalkTick(start.Add(peerWalkWindow))
	if len(d.peerWalks) != 3 || len(d.peerWalkWaiting) != 0 {
		t.Fatalf("after the window: %d walks running and %d waiting, want the 3 queued ones started", len(d.peerWalks), len(d.peerWalkWaiting))
	}

	d, conn = newWalkTestDHT(t)
	ih := InfoHash(strings.Repeat("\x00", 20))
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xff", 20), "udp4")
	d.getPeers(ih)
	first, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	var nodes strings.Builder
	for i := 0; i < 200; i++ {
		id := []byte(strings.Repeat("\x00", 20))
		id[0], id[1] = byte(1+i/250), byte(i%250)
		nodes.WriteString(string(id) + encodeCompactPeerAddr(fmt.Sprintf("198.51.%d.%d:6881", 100+i/250, 1+i%250)))
	}
	resp := responseType{T: plainQueryTo(t, conn, "192.0.2.1:6881"), R: getPeersResponse{Id: strings.Repeat("\xff", 20), Nodes: nodes.String()}}
	for i := 0; i < 500; i++ {
		d.processGetPeerResults(first, resp)
	}
	if got := countGetPeersWrites(conn); got != peerWalkMaxQueries {
		t.Fatalf("%d get_peers sent, want exactly the budget %d", got, peerWalkMaxQueries)
	}
}
