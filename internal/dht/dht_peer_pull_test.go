package dht

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// countGetPeersWrites counts the outbound get_peers queries recorded by a
// fakeConn, ignoring the other packet types the DHT emits.
func countGetPeersWrites(conn *fakeConn) int {
	n := 0
	for _, raw := range conn.writes {
		v, err := decodeBencode(raw)
		if err != nil {
			continue
		}
		m, ok := v.(map[string]interface{})
		if !ok || m["y"] != "q" || m["q"] != "get_peers" {
			continue
		}
		n++
	}
	return n
}

// TestFindNodeRepliesDoNotAmplifyPeerPulls locks the outbound amplification
// fix: a burst of find_node replies carrying many new nodes, with several
// active downloads, must not issue get_peers inline. Discovery only marks the
// wanting info hashes; a bounded, rate-limited tick drains them.
func TestFindNodeRepliesDoNotAmplifyPeerPulls(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.NumTargetPeers = 5
	d.peerStore = newPeerStore(64, 64)
	d.peerPulls = make(map[InfoHash]time.Time)
	d.config.DHTRouters = ""
	// d.nodesRequest is nil in this harness; the requeue select just drops.

	const downloads = 8
	for i := 0; i < downloads; i++ {
		ih := make([]byte, 20)
		ih[0], ih[1] = byte(i+1), 0x33
		d.peerStore.addLocalDownload(InfoHash(string(ih)), 6881)
	}

	responder := newRemoteNode(net.UDPAddr{IP: net.IPv4(10, 200, 0, 1), Port: 6881}, strings.Repeat("n", 20), &d.DebugLogger)
	query := &queryType{Type: "find_node", ih: InfoHash(strings.Repeat("q", 20))}

	// Feed many replies, each with a fresh batch of new nodes. The old code
	// issued one get_peers per (new node x active download) here.
	const replies, perReply = 20, 24
	for r := 0; r < replies; r++ {
		var blob strings.Builder
		for j := 0; j < perReply; j++ {
			id := make([]byte, 20)
			id[0], id[1] = byte(r+1), byte(j+1)
			for k := 2; k < len(id); k++ {
				id[k] = 0x5a
			}
			address := fmt.Sprintf("10.%d.%d.1:6881", r+1, j+1)
			blob.WriteString(string(id))
			blob.WriteString(binaryContact(t, address))
		}
		d.absorbFoundNodes(responder, query, nodesField{raw: blob.String(), proto: "udp4"})
	}

	if got := countGetPeersWrites(conn); got != 0 {
		t.Fatalf("%d get_peers written while absorbing discovery, want 0 (deferred to the tick)", got)
	}
	if got := len(d.peerPulls); got != downloads {
		t.Fatalf("peer pull set has %d hashes, want %d (one per download)", got, downloads)
	}

	// Drain four ticks: at most maxPeerPullsPerTick lookups each, each
	// looking up at most kNodes contacts. This is a hard cap independent of
	// the 480 discoveries fed above.
	base := time.Now()
	for i := 0; i < 4; i++ {
		d.runPeerPullTick(base.Add(time.Duration(i) * time.Second))
	}
	written := countGetPeersWrites(conn)
	if written == 0 {
		t.Fatal("the tick issued no peer pull")
	}
	if max := 4 * maxPeerPullsPerTick * kNodes; written > max {
		t.Fatalf("tick issued %d get_peers, want <= %d", written, max)
	}

	// Backoff holds the same hashes back until their next window.
	d.runPeerPullTick(base.Add(3*time.Second + 500*time.Millisecond))
	if got := countGetPeersWrites(conn); got != written {
		t.Fatalf("backoff elapsed early: get_peers grew from %d to %d", written, got)
	}
}
