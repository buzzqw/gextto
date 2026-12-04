package dht

import (
	"net"
	"strings"
	"testing"
)

// TestFindNodeReplyHasNoDuplicates: with fewer than kNodes in the table, the
// unfiltered top-up returns the filtered contacts again; each must be sent
// once.
func TestFindNodeReplyHasNoDuplicates(t *testing.T) {
	d := &DHT{nodeId: strings.Repeat("a", 20), items: newItemStore()}
	d.DebugLogger = &nullLogger{}
	conn := &fakeConn{}
	d.conn = conn
	d.routingTable = newRoutingTable(&d.DebugLogger, nil)
	for i := 0; i < 3; i++ {
		id := []byte(strings.Repeat("b", 20))
		id[19] ^= byte(i + 1)
		node := newRemoteNode(net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(10+i)), Port: 6881}, string(id), &d.DebugLogger)
		if err := d.routingTable.insert(node, "udp"); err != nil {
			t.Fatal(err)
		}
	}
	d.replyFindNode(net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51413},
		responseType{T: "t1", A: answerType{Target: strings.Repeat("b", 20)}})
	r := replyTop(t, conn, 0)["r"].(map[string]interface{})
	nodes, _ := r["nodes"].(string)
	if len(nodes) != 3*26 {
		t.Fatalf("nodes carries %d contacts, want the 3 in the table once each", len(nodes)/26)
	}
}
