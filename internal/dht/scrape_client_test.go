package dht

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestScrapeSubmitObeysTimeout: with the run loop not draining the request
// channel, Scrape must give up at its timeout instead of hanging on the
// submit until the DHT stops.
func TestScrapeSubmitObeysTimeout(t *testing.T) {
	d := &DHT{stop: make(chan bool), scrapeRequest: make(chan scrapeRequest)}
	done := make(chan error, 1)
	go func() {
		_, err := d.Scrape(InfoHash("01234567890123456789"), 50*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Scrape accepted with nobody draining the run loop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Scrape hung past its timeout on the submit")
	}
}

// TestScrapeCollectorAggregate checks the client aggregation: filters collected
// from several nodes are unioned and estimated.
func TestScrapeCollectorAggregate(t *testing.T) {
	d := &DHT{scrapes: map[InfoHash]*scrapeCollector{}}
	ih := InfoHash("01234567890123456789")
	resultC := make(chan SwarmEstimate, 1)
	d.scrapes[ih] = &scrapeCollector{results: []chan SwarmEstimate{resultC}}

	var s1, s2, p1 scrapeBloom
	for i := 0; i < 50; i++ {
		s1.insert([]byte{10, 1, 0, byte(i)})
		s2.insert([]byte{10, 1, 1, byte(i)})
		p1.insert([]byte{10, 2, 0, byte(i)})
	}
	d.collectScrape(ih, getPeersResponse{BFsd: string(s1[:]), BFpe: string(p1[:])})
	d.collectScrape(ih, getPeersResponse{BFsd: string(s2[:])})

	// A wrongly sized filter is ignored.
	d.collectScrape(ih, getPeersResponse{BFsd: "short"})

	d.finishScrape(ih)
	est := <-resultC
	if est.Err != nil {
		t.Fatalf("estimate error: %v", est.Err)
	}
	if est.Seeders < 90 || est.Seeders > 110 {
		t.Fatalf("seeders = %.1f, want ~100", est.Seeders)
	}
	if est.Peers < 40 || est.Peers > 60 {
		t.Fatalf("peers = %.1f, want ~50", est.Peers)
	}
	if _, ok := d.scrapes[ih]; ok {
		t.Fatal("the collector was not removed after finish")
	}
}

// TestScrapeSameInfohashCoalesces drives two concurrent Scrape calls for the
// same infohash through a stand-in run loop. Both callers must receive the
// same estimate, share a single collector and send only one round of queries:
// the second request used to overwrite the first collector and strand it.
func TestScrapeSameInfohashCoalesces(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.scrapeRequest = make(chan scrapeRequest, 4)
	d.scrapeDone = make(chan InfoHash, 4)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("c", 20), "udp4")

	stop := make(chan struct{})
	var loop sync.WaitGroup
	loop.Add(1)
	go func() {
		defer loop.Done()
		for {
			select {
			case req := <-d.scrapeRequest:
				d.startScrape(req)
			case ih := <-d.scrapeDone:
				d.finishScrape(ih)
			case <-stop:
				return
			}
		}
	}()

	ih := InfoHash("01234567890123456789")
	estimates := make([]SwarmEstimate, 2)
	errs := make([]error, 2)
	var callers sync.WaitGroup
	for i := 0; i < 2; i++ {
		callers.Add(1)
		go func(i int) {
			defer callers.Done()
			estimates[i], errs[i] = d.Scrape(ih, 50*time.Millisecond)
		}(i)
	}
	callers.Wait()
	close(stop)
	loop.Wait()

	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if estimates[i].Seeders != estimates[1-i].Seeders || estimates[i].Peers != estimates[1-i].Peers {
			t.Fatalf("callers got different estimates: %+v vs %+v", estimates[0], estimates[1])
		}
	}
	if got := countGetPeersWrites(conn); got != 1 {
		t.Fatalf("%d scrape get_peers written, want 1 (callers must coalesce)", got)
	}
	if len(d.scrapes) != 0 {
		t.Fatalf("%d collectors left after finish, want 0", len(d.scrapes))
	}
}

// scrapeQueryTo returns the transaction of the scrape get_peers last written to
// addr, failing when none was sent there or when it lacks scrape=1.
func scrapeQueryTo(t *testing.T, conn *fakeConn, addr string) string {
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
		a, _ := m["a"].(map[string]interface{})
		if a["scrape"] != int64(1) {
			t.Fatalf("the get_peers sent to %s is not a scrape: %v", addr, a)
		}
		tid, _ := m["t"].(string)
		return tid
	}
	t.Fatalf("no scrape get_peers was sent to %s", addr)
	return ""
}

// TestScrapeFollowsCloserNodes: the nodes that store a swarm are the closest
// to its info hash in the whole network, rarely the closest in our own table.
// A scrape must walk towards them keeping scrape=1, and count their filters;
// asking only the first hop answered 0 for almost every swarm.
func TestScrapeFollowsCloserNodes(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.peerStore = newPeerStore(16, 16)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	d.scrapeDone = make(chan InfoHash, 1)
	ih := InfoHash("01234567890123456789")
	far := strings.Repeat("\xf0", 20) // first hop, far from ih
	near := "0123456789012345678\xff" // shares 19 bytes with ih
	d.insertTestNode(t, "192.0.2.1:6881", far, "udp4")

	result := make(chan SwarmEstimate, 1)
	d.startScrape(scrapeRequest{ih: ih, timeout: time.Hour, result: result})
	first, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	tid := scrapeQueryTo(t, conn, "192.0.2.1:6881")

	// The far node knows nothing of the swarm and points at a closer node.
	nodes := near + encodeCompactPeerAddr("192.0.2.2:6881")
	d.processGetPeerResults(first, responseType{T: tid, R: getPeersResponse{Id: far, Nodes: nodes}})
	tid2 := scrapeQueryTo(t, conn, "192.0.2.2:6881")

	// The close node stores the swarm: its filters must reach the estimate.
	var seeds scrapeBloom
	for i := 0; i < 40; i++ {
		seeds.insert([]byte{10, 3, 0, byte(i)})
	}
	second, _, _, _ := d.routingTable.hostPortToNode("192.0.2.2:6881", "udp4")
	d.processGetPeerResults(second, responseType{T: tid2, R: getPeersResponse{Id: near, BFsd: string(seeds[:])}})
	d.finishScrape(ih)
	est := <-result
	if est.Seeders < 30 || est.Seeders > 50 {
		t.Fatalf("seeders = %.1f, want ~40 from the node that stores the swarm", est.Seeders)
	}
}

// TestScrapeWalkIsBounded: a reply full of ever closer nodes must not turn a
// scrape into an unbounded flood, and a node is asked only once.
func TestScrapeWalkIsBounded(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.peerStore = newPeerStore(16, 16)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	ih := InfoHash(strings.Repeat("\x00", 20))
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xff", 20), "udp4")
	d.startScrape(scrapeRequest{ih: ih, timeout: time.Hour, result: make(chan SwarmEstimate, 1)})
	first, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	tid := scrapeQueryTo(t, conn, "192.0.2.1:6881")

	var nodes strings.Builder
	for i := 0; i < 200; i++ {
		id := []byte(strings.Repeat("\x00", 20))
		id[0], id[1] = byte(1+i/250), byte(i%250)
		nodes.WriteString(string(id) + encodeCompactPeerAddr(fmt.Sprintf("198.51.%d.%d:6881", 100+i/250, 1+i%250)))
	}
	resp := responseType{T: tid, R: getPeersResponse{Id: strings.Repeat("\xff", 20), Nodes: nodes.String()}}
	d.processGetPeerResults(first, resp)
	if got := countGetPeersWrites(conn); got != 1+scrapeFanout {
		t.Fatalf("%d scrape queries after one reply, want %d: a reply starts at most scrapeFanout", got, 1+scrapeFanout)
	}
	// The closest candidates go first: the two asked are the two nearest.
	for _, want := range []string{"198.51.100.1:6881", "198.51.100.2:6881"} {
		scrapeQueryTo(t, conn, want)
	}
	for i := 0; i < 500; i++ {
		d.processGetPeerResults(first, resp) // replies keep coming
	}
	if got := countGetPeersWrites(conn); got != scrapeMaxQueries {
		t.Fatalf("%d scrape queries sent, want exactly the budget %d", got, scrapeMaxQueries)
	}
	seen := map[string]bool{}
	for i, a := range conn.addrs {
		if seen[a.String()] {
			t.Fatalf("query %d asked %s twice", i, a.String())
		}
		seen[a.String()] = true
	}
}

// TestScrapeWalksPastAFullTable: the routing table is full most of the time
// (500 nodes), and a full table refuses new addresses. The scrape must still
// reach the closer nodes a reply names, and their replies must be matched,
// or every scrape stops at the first hop and answers zero.
func TestScrapeWalksPastAFullTable(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.peerStore = newPeerStore(16, 16)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	ih := InfoHash("01234567890123456789")
	far := strings.Repeat("\xf0", 20)
	near := "0123456789012345678\xff"
	d.insertTestNode(t, "192.0.2.1:6881", far, "udp4")
	d.routingTable.maxNodes = 1 // the table is full from now on

	result := make(chan SwarmEstimate, 1)
	d.startScrape(scrapeRequest{ih: ih, timeout: time.Hour, result: result})
	tid := scrapeQueryTo(t, conn, "192.0.2.1:6881")
	nodes := near + encodeCompactPeerAddr("192.0.2.2:6881")
	d.handleResponsePacket(
		packetType{raddr: net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 6881}},
		responseType{T: tid, Y: "r", R: getPeersResponse{Id: far, Nodes: nodes}})
	tid2 := scrapeQueryTo(t, conn, "192.0.2.2:6881")

	var seeds scrapeBloom
	for i := 0; i < 40; i++ {
		seeds.insert([]byte{10, 4, 0, byte(i)})
	}
	d.handleResponsePacket(
		packetType{raddr: net.UDPAddr{IP: net.ParseIP("192.0.2.2"), Port: 6881}},
		responseType{T: tid2, Y: "r", R: getPeersResponse{Id: near, BFsd: string(seeds[:])}})
	d.finishScrape(ih)
	if est := <-result; est.Seeders < 30 || est.Seeders > 50 {
		t.Fatalf("seeders = %.1f, want ~40: the reply of a node outside the full table was lost", est.Seeders)
	}
	if d.routingTable.length() != 1 {
		t.Fatalf("the table grew to %d nodes past its limit", d.routingTable.length())
	}
}

// TestRateLimitLetsOurRepliesThrough: the packet rate limit is there for other
// people's queries. With the bucket empty, the answer of a node we queried
// still passes and costs no token; anybody else is dropped.
func TestRateLimitLetsOurRepliesThrough(t *testing.T) {
	d, _ := newClientTestDHT(t)
	d.config.RateLimit = 100
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xf0", 20), "udp4")
	d.insertTestNode(t, "192.0.2.3:6881", strings.Repeat("\xe0", 20), "udp4")
	asked, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	asked.newQuery("get_peers")

	bucket := int64(0)
	if !d.admitPacket(net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 6881}, &bucket) {
		t.Fatal("the reply of a node we queried was dropped by the rate limit")
	}
	if bucket != 0 {
		t.Fatalf("an expected reply spent a token: bucket %d", bucket)
	}
	if d.admitPacket(net.UDPAddr{IP: net.ParseIP("192.0.2.3"), Port: 6881}, &bucket) {
		t.Fatal("a packet from a node we never queried passed an empty bucket")
	}
	if d.admitPacket(net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 6881}, &bucket) {
		t.Fatal("a packet from a stranger passed an empty bucket")
	}
	bucket = 1
	if !d.admitPacket(net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 6881}, &bucket) || bucket != 0 {
		t.Fatalf("a stranger's packet with tokens left must pass and spend one (bucket %d)", bucket)
	}
}

// TestScrapeRepeatedSoonStillStarts: a scrape of a swarm asked about a moment
// ago (the Archive shown again, a second tab) must start from the table like
// the first one did; the recent-contact filter of peer lookups left it with
// nobody to ask, and the estimate was zero.
func TestScrapeRepeatedSoonStillStarts(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = ""
	d.peerStore = newPeerStore(16, 16)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	d.scrapeDone = make(chan InfoHash, 2)
	ih := InfoHash("01234567890123456789")
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xf0", 20), "udp4")
	for round := 1; round <= 2; round++ {
		d.startScrape(scrapeRequest{ih: ih, timeout: time.Hour, result: make(chan SwarmEstimate, 1)})
		if got := countGetPeersWrites(conn); got != round {
			t.Fatalf("scrape %d sent %d queries in all, want %d", round, got, round)
		}
		d.finishScrape(ih)
	}
}

// TestScrapeFallsBackToRoutersWithAFullTable: with an empty view of the
// target and a full table, the bootstrap routers are asked as transient
// contacts instead of being refused.
func TestScrapeFallsBackToRoutersWithAFullTable(t *testing.T) {
	d, conn := newClientTestDHT(t)
	d.config.DHTRouters = "192.0.2.50:6881"
	d.peerStore = newPeerStore(16, 16)
	d.scrapes = make(map[InfoHash]*scrapeCollector)
	d.routingTable.maxNodes = 1
	d.insertTestNode(t, "192.0.2.1:6881", strings.Repeat("\xf0", 20), "udp4")
	first, _, _, _ := d.routingTable.hostPortToNode("192.0.2.1:6881", "udp4")
	for i := 0; i <= maxNodePendingQueries; i++ {
		first.newQuery("ping") // congested: skipped as a starting node
	}
	d.startScrape(scrapeRequest{ih: InfoHash("01234567890123456789"), timeout: time.Hour, result: make(chan SwarmEstimate, 1)})
	scrapeQueryTo(t, conn, "192.0.2.50:6881")
}
