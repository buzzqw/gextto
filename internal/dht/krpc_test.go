package dht

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"testing"

	bencode "github.com/jackpal/bencode-go"
)

// binaryContact builds the binary host:port part of a compact node/peer
// contact (6 bytes for IPv4, 18 bytes for IPv6) using the engine's compact
// encoding, the same one used on the wire.
func binaryContact(t *testing.T, hostPort string) string {
	t.Helper()
	c := encodeCompactPeerAddr(hostPort)
	if c == "" {
		t.Fatalf("encodeCompactPeerAddr(%q) returned empty", hostPort)
	}
	return c
}

// TestListenIPv6Brackets locks in that an IPv6 listen address is bracketed
// before use, otherwise net.ListenPacket fails with "too many colons".
func TestListenIPv6Brackets(t *testing.T) {
	if l, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback")
	} else {
		l.Close()
	}
	conn, err := listen("::1", 0, "udp6", &nullLogger{})
	if err != nil {
		t.Fatalf("listen on ::1 failed: %v", err)
	}
	conn.Close()
}

func TestParseNodesString(t *testing.T) {
	const (
		id4 = "AAAAAAAAAAAAAAAAAAAA" // 20 bytes
		id6 = "BBBBBBBBBBBBBBBBBBBB" // 20 bytes
	)
	v4contact := binaryContact(t, "1.2.3.4:6881")
	v6contact := binaryContact(t, "[2001:db8::1]:6881")
	if len(v4contact) != v4nodeContactLen-nodeIdLen {
		t.Fatalf("unexpected v4 contact length: %d", len(v4contact))
	}
	if len(v6contact) != v6nodeContactLen-nodeIdLen {
		t.Fatalf("unexpected v6 contact length: %d", len(v6contact))
	}

	v4nodes := id4 + v4contact
	v6nodes := id6 + v6contact
	if len(v4nodes) != v4nodeContactLen {
		t.Fatalf("unexpected v4 node length: %d", len(v4nodes))
	}
	if len(v6nodes) != v6nodeContactLen {
		t.Fatalf("unexpected v6 node length: %d", len(v6nodes))
	}

	tests := []struct {
		name    string
		nodes   string
		proto   string
		want    map[string]string
		wantNil bool
	}{
		{
			name:  "ipv4 26 bytes",
			nodes: v4nodes,
			proto: "udp4",
			want:  map[string]string{id4: "1.2.3.4:6881"},
		},
		{
			name:  "ipv6 38 bytes",
			nodes: v6nodes,
			proto: "udp6",
			want:  map[string]string{id6: "[2001:db8::1]:6881"},
		},
		{
			name:  "mixed string rejected as udp4",
			nodes: v4nodes + v6nodes,
			proto: "udp4",
			want:  map[string]string{},
		},
		{
			name:  "mixed string rejected as udp6",
			nodes: v4nodes + v6nodes,
			proto: "udp6",
			want:  map[string]string{},
		},
		{
			name:  "invalid length",
			nodes: id4 + v4contact[:len(v4contact)-1], // 25 bytes
			proto: "udp4",
			want:  map[string]string{},
		},
		{
			name:  "empty string is a valid, empty parse",
			nodes: "",
			proto: "udp4",
			want:  map[string]string{},
		},
		{
			name:    "family-agnostic proto is not parsable directly",
			nodes:   v4nodes,
			proto:   "udp",
			wantNil: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseNodesString(tc.nodes, tc.proto, &nullLogger{})
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %#v", got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("expected %d parsed nodes, got %d (%#v)", len(tc.want), len(got), got)
			}
			for id, addr := range tc.want {
				if got[id] != addr {
					t.Fatalf("for id %q expected %q, got %q", id, addr, got[id])
				}
			}
		})
	}
}

// TestReadResponseDualStackFields checks that both BEP 32 contact fields are
// decoded from the wire (and that the struct tags keep their bencode keys).
func TestReadResponseDualStackFields(t *testing.T) {
	payload := map[string]interface{}{
		"t": "aa",
		"y": "r",
		"r": map[string]interface{}{
			"id":     strings.Repeat("I", 20),
			"token":  "tok",
			"nodes":  "v4blob",
			"nodes6": "v6blob",
		},
	}
	var b bytes.Buffer
	if err := bencode.Marshal(&b, payload); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := readResponse(packetType{b: b.Bytes()}, &nullLogger{})
	if err != nil {
		t.Fatalf("readResponse: %v", err)
	}
	if resp.T != "aa" || resp.Y != "r" {
		t.Fatalf("unexpected envelope: t=%q y=%q", resp.T, resp.Y)
	}
	if resp.R.Id != strings.Repeat("I", 20) || resp.R.Token != "tok" {
		t.Fatalf("unexpected id/token: %q / %q", resp.R.Id, resp.R.Token)
	}
	if resp.R.Nodes != "v4blob" || resp.R.Nodes6 != "v6blob" {
		t.Fatalf("nodes fields not decoded: nodes=%q nodes6=%q", resp.R.Nodes, resp.R.Nodes6)
	}
}

// TestReadResponseDecodesIPField pins the BEP 42 "ip" field decoding: the NAT
// reflected address depends on it. It confirms the gap seen live is the field
// being absent from the traffic, not a codec bug.
func TestReadResponseDecodesIPField(t *testing.T) {
	field := string([]byte{1, 2, 3, 4, 0x1a, 0xe1}) // 1.2.3.4:6881
	// BEP 42: "ip" is a top-level key of the reply.
	payload := map[string]interface{}{
		"t":  "bb",
		"y":  "r",
		"ip": field,
		"r": map[string]interface{}{
			"id": strings.Repeat("I", 20),
		},
	}
	var b bytes.Buffer
	if err := bencode.Marshal(&b, payload); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := readResponse(packetType{b: b.Bytes()}, &nullLogger{})
	if err != nil {
		t.Fatalf("readResponse: %v", err)
	}
	if resp.IP != field {
		t.Fatalf("ip field = %q, want %q", resp.IP, field)
	}
	if _, port, ok := parseReflected(resp.IP); !ok || port != 6881 {
		t.Fatalf("parseReflected(decoded ip) = port %d, ok %v", port, ok)
	}
}

// newTestDHT builds a DHT with an empty routing table, enough for the
// pure functions under test that do not talk to the network.
func newTestDHT() *DHT {
	d := &DHT{DebugLogger: &nullLogger{}}
	d.routingTable = newRoutingTable(&d.DebugLogger, nil)
	d.peerStore = newPeerStore(10, 10)
	return d
}

func (d *DHT) insertTestNode(t *testing.T, hostPort, id, proto string) {
	t.Helper()
	addr, err := net.ResolveUDPAddr(proto, hostPort)
	if err != nil {
		t.Fatalf("ResolveUDPAddr(%q, %q): %v", proto, hostPort, err)
	}
	node := newRemoteNode(*addr, id, &d.DebugLogger)
	if err := d.routingTable.insert(node, proto); err != nil {
		t.Fatalf("insert(%s): %v", hostPort, err)
	}
}

func TestNodesForInfoHashSplitsFamilies(t *testing.T) {
	const (
		id4 = "aaaaaaaaaaaaaaaaaaaa"
		id6 = "bbbbbbbbbbbbbbbbbbbb"
	)
	ih := InfoHash("xxxxxxxxxxxxxxxxxxxx")

	tests := []struct {
		name   string
		nodes  []struct{ hostPort, id, proto string }
		wantV4 int // bytes in n4
		wantV6 int // bytes in n6
		v4ID   string
		v6ID   string
	}{
		{
			name:   "no v6 node -> empty n6",
			nodes:  []struct{ hostPort, id, proto string }{{"1.2.3.4:6881", id4, "udp4"}},
			wantV4: v4nodeContactLen,
			wantV6: 0,
			v4ID:   id4,
		},
		{
			name:   "one v6 node -> appears in n6",
			nodes:  []struct{ hostPort, id, proto string }{{"[2001:db8::1]:6881", id6, "udp6"}},
			wantV4: 0,
			wantV6: v6nodeContactLen,
			v6ID:   id6,
		},
		{
			name: "mixed families are split",
			nodes: []struct{ hostPort, id, proto string }{
				{"1.2.3.4:6881", id4, "udp4"},
				{"[2001:db8::1]:6881", id6, "udp6"},
			},
			wantV4: v4nodeContactLen,
			wantV6: v6nodeContactLen,
			v4ID:   id4,
			v6ID:   id6,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDHT()
			for _, n := range tc.nodes {
				d.insertTestNode(t, n.hostPort, n.id, n.proto)
			}
			n4, n6 := d.nodesForInfoHash(ih)
			if len(n4) != tc.wantV4 {
				t.Fatalf("len(n4)=%d, want %d (%q)", len(n4), tc.wantV4, n4)
			}
			if len(n6) != tc.wantV6 {
				t.Fatalf("len(n6)=%d, want %d (%q)", len(n6), tc.wantV6, n6)
			}
			if tc.v4ID != "" {
				if !strings.HasPrefix(n4, tc.v4ID) {
					t.Fatalf("n4=%q does not start with IPv4 id %q", n4, tc.v4ID)
				}
				if strings.Contains(n6, tc.v4ID) {
					t.Fatalf("IPv4 contact leaked into n6: %q", n6)
				}
			}
			if tc.v6ID != "" {
				if !strings.HasPrefix(n6, tc.v6ID) {
					t.Fatalf("n6=%q does not start with IPv6 id %q", n6, tc.v6ID)
				}
				if strings.Contains(n4, tc.v6ID) {
					t.Fatalf("IPv6 contact leaked into n4: %q", n4)
				}
			}
		})
	}
}

func TestNodeResponseFields(t *testing.T) {
	tests := []struct {
		name  string
		proto string
		want  []nodesField
	}{
		{"udp4 reads only nodes", "udp4", []nodesField{{"v4blob", "udp4"}}},
		{"udp6 reads only nodes6", "udp6", []nodesField{{"v6blob", "udp6"}}},
		{"udp reads both", "udp", []nodesField{{"v4blob", "udp4"}, {"v6blob", "udp6"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDHT()
			d.config.UDPProto = tc.proto
			got := d.nodeResponseFields("v4blob", "v6blob")
			if len(got) != len(tc.want) {
				t.Fatalf("got %d fields, want %d (%#v)", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("field %d: got %#v, want %#v", i, got[i], tc.want[i])
				}
			}
			if wantDual := tc.proto == "udp"; d.dualStack() != wantDual {
				t.Fatalf("dualStack()=%v, want %v", d.dualStack(), wantDual)
			}
		})
	}
}

func FuzzParseNodesString(f *testing.F) {
	f.Add("AAAAAAAAAAAAAAAAAAAA\x01\x02\x03\x04\x1a\xe1", "udp4")
	f.Add("BBBBBBBBBBBBBBBBBBBB\x20\x01\x0d\xb8\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x1a\xe1", "udp6")
	f.Fuzz(func(t *testing.T, nodes, proto string) {
		_ = parseNodesString(nodes, proto, &nullLogger{})
	})
}

// TestPastQueriesStayBounded: a long-lived node must not keep every answered
// transaction forever; only the most recent window survives, and the oldest
// subject is the one evicted.
func TestPastQueriesStayBounded(t *testing.T) {
	node := &remoteNode{pastQueries: map[string]*queryType{}}
	for i := 0; i < maxPastQueries*3; i++ {
		key := strconv.Itoa(i)
		node.rememberPastQuery(key, &queryType{Type: "ping"})
	}
	if len(node.pastQueries) != maxPastQueries || len(node.pastOrder) != maxPastQueries {
		t.Fatalf("past queries = %d entries / %d order, want %d", len(node.pastQueries), len(node.pastOrder), maxPastQueries)
	}
	if _, ok := node.pastQueries["0"]; ok {
		t.Fatal("the oldest transaction was not evicted")
	}
	last := strconv.Itoa(maxPastQueries*3 - 1)
	if _, ok := node.pastQueries[last]; !ok {
		t.Fatal("the newest transaction is missing")
	}
	// A repeated id moves to the end and stays a single entry.
	node.rememberPastQuery("1", &queryType{Type: "get_peers"})
	if len(node.pastQueries) != maxPastQueries {
		t.Fatalf("repeated id grew the map to %d", len(node.pastQueries))
	}
}

// TestNewQueryKeepsOverlappingTransactions opens more transactions than fit in
// a single byte and checks that none is lost: newQuery must find a free id
// instead of cycling into a still-pending exchange and overwriting its tags.
func TestNewQueryKeepsOverlappingTransactions(t *testing.T) {
	var log DebugLogger = &nullLogger{}
	node := newRemoteNode(net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 6881}, strings.Repeat("n", 20), &log)
	node.lastQueryID = 1000 // deterministic range, away from the wraparound below
	const overlapping = 300 // > 256: the old `% 256` cursor lost exchanges here
	seen := make(map[string]bool, overlapping)
	ids := make([]string, 0, overlapping)
	for i := 0; i < overlapping; i++ {
		kind := "ping"
		if i%2 == 0 {
			kind = "get_peers"
		}
		id := node.newQuery(kind)
		if seen[id] {
			t.Fatalf("transaction id %q reused while still pending (query %d)", id, i)
		}
		seen[id] = true
		ids = append(ids, id)
		q := node.pendingQueries[id]
		if q == nil || q.Type != kind {
			t.Fatalf("query %d (%s) is not tagged: %+v", i, id, q)
		}
	}
	if len(node.pendingQueries) != overlapping {
		t.Fatalf("pending queries = %d, want %d", len(node.pendingQueries), overlapping)
	}

	// Answered ids go back on the reuse stack, never clobbering a live one.
	for _, id := range ids[:10] {
		delete(node.pendingQueries, id)
		node.releaseQueryID(id)
	}
	for i := 0; i < 10; i++ {
		id := node.newQuery("find_node")
		if !containsString(ids[:10], id) {
			t.Fatalf("new query %d took %q instead of a released id", i, id)
		}
		if _, busy := node.pendingQueries[id]; !busy {
			t.Fatalf("reused id %q is not pending", id)
		}
	}
	if len(node.pendingQueries) != overlapping {
		t.Fatalf("after reuse, pending queries = %d, want %d", len(node.pendingQueries), overlapping)
	}

	// Wraparound of the cursor must skip taken slots too.
	node.lastQueryID = transactionIDSpace - 2
	for i := 0; i < 5; i++ {
		id := node.newQuery("ping")
		if seen[id] {
			t.Fatalf("wrapped cursor reused pending id %q", id)
		}
		seen[id] = true
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
