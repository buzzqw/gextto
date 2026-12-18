package dht

import (
	"fmt"
	"math/rand"
	"net"
	"strings"
	"testing"
	"time"
)

func bep51TestHash(i int) InfoHash {
	return InfoHash(fmt.Sprintf("%020d", i))
}

func newBep51TestNode(t *testing.T) *DHT {
	t.Helper()
	cfg := NewConfig()
	cfg.SaveRoutingTable = false
	cfg.Port = 0
	cfg.Address = "127.0.0.1"
	cfg.DHTRouters = ""
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return node
}

// TestBep51SampleInfohashesEndToEnd runs two real nodes on loopback: the
// client asks the server for a sample and gets a subset of what peers
// announced to it, the total, the interval and the closest nodes. Our own
// download never appears, even though a peer announced it too.
func TestBep51SampleInfohashesEndToEnd(t *testing.T) {
	server := newBep51TestNode(t)
	announced := map[InfoHash]bool{}
	for i := 0; i < 30; i++ {
		ih := bep51TestHash(i)
		if !server.peerStore.addContact(ih, encodeCompactPeerAddr(fmt.Sprintf("10.0.0.%d:6881", i+1)), false) {
			t.Fatalf("contact %d not stored", i)
		}
		server.peerStore.noteAnnounced(ih)
		announced[ih] = true
	}
	own := bep51TestHash(99)
	server.peerStore.addContact(own, encodeCompactPeerAddr("10.0.1.1:6881"), false)
	server.peerStore.noteAnnounced(own)
	server.peerStore.addLocalDownload(own, 6881)
	// One node in the server's table, so the reply carries closest nodes.
	server.insertTestNode(t, "192.0.2.7:6881", strings.Repeat("n", 20), "udp4")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()

	client := newBep51TestNode(t)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Stop()

	address := net.JoinHostPort("127.0.0.1", fmt.Sprint(server.Port()))
	res, err := client.SampleInfohashes(address, InfoHash(strings.Repeat("t", 20)), 5*time.Second)
	if err != nil {
		t.Fatalf("SampleInfohashes: %v", err)
	}
	if len(res.Samples) != bep51MaxSamples {
		t.Fatalf("samples = %d, want %d", len(res.Samples), bep51MaxSamples)
	}
	seen := map[InfoHash]bool{}
	for _, ih := range res.Samples {
		if ih == own {
			t.Fatal("our own download was sampled")
		}
		if !announced[ih] {
			t.Fatalf("sampled %q, never announced", string(ih))
		}
		if seen[ih] {
			t.Fatalf("%q sampled twice", string(ih))
		}
		seen[ih] = true
	}
	if res.Num != 30 {
		t.Fatalf("num = %d, want 30 (own download excluded)", res.Num)
	}
	if res.Interval <= 0 || res.Interval > bep51Interval {
		t.Fatalf("interval = %v, want within (0, %v]", res.Interval, bep51Interval)
	}
	if len(res.Nodes) != 1 || res.Nodes[0] != "192.0.2.7:6881" {
		t.Fatalf("nodes = %v, want the server's table node", res.Nodes)
	}
}

// TestBep51OnlyAnnouncedHashesAreSampled: a swarm the store holds only
// because we looked it up (get_peers results) is never sampled, and a swarm
// the LRU evicts leaves the index with it.
func TestBep51OnlyAnnouncedHashesAreSampled(t *testing.T) {
	store := newPeerStore(2, 10)
	rnd := rand.New(rand.NewSource(1))
	looked := bep51TestHash(1)
	store.addContact(looked, encodeCompactPeerAddr("10.0.0.1:6881"), false)
	if got, n := store.sampleAnnounced(20, rnd); len(got) != 0 || n != 0 {
		t.Fatalf("looked-up hash sampled: %v (num %d)", got, n)
	}
	// noteAnnounced on a hash the store does not hold is ignored.
	store.noteAnnounced(bep51TestHash(7))
	if store.announcedCount() != 0 {
		t.Fatal("a hash absent from the store entered the index")
	}
	a, b := bep51TestHash(2), bep51TestHash(3)
	for _, ih := range []InfoHash{a, b} {
		store.addContact(ih, encodeCompactPeerAddr("10.0.0.2:6881"), false)
		store.noteAnnounced(ih)
	}
	// Capacity 2: adding a and b evicted the looked-up hash; a third
	// announced hash evicts a.
	c := bep51TestHash(4)
	store.addContact(c, encodeCompactPeerAddr("10.0.0.3:6881"), false)
	store.noteAnnounced(c)
	got, n := store.sampleAnnounced(20, rnd)
	if n != 2 || len(got) != 2 {
		t.Fatalf("sample = %v (num %d), want b and c", got, n)
	}
	for _, ih := range got {
		if ih == a {
			t.Fatal("an evicted hash is still sampled")
		}
	}
}

// TestBep51SampleIsUniformAndBounded: reservoir sampling returns max distinct
// hashes and every stored hash has a fair chance to appear.
func TestBep51SampleIsUniformAndBounded(t *testing.T) {
	store := newPeerStore(1000, 10)
	for i := 0; i < 100; i++ {
		ih := bep51TestHash(i)
		store.addContact(ih, encodeCompactPeerAddr("10.0.0.1:6881"), false)
		store.noteAnnounced(ih)
	}
	rnd := rand.New(rand.NewSource(42))
	hits := map[InfoHash]int{}
	for round := 0; round < 2000; round++ {
		got, n := store.sampleAnnounced(bep51MaxSamples, rnd)
		if n != 100 || len(got) != bep51MaxSamples {
			t.Fatalf("round %d: %d samples of %d", round, len(got), n)
		}
		for _, ih := range got {
			hits[ih]++
		}
	}
	// Expected 400 hits per hash (2000 rounds × 20/100).
	for i := 0; i < 100; i++ {
		if h := hits[bep51TestHash(i)]; h < 280 || h > 520 {
			t.Fatalf("hash %d sampled %d times, want about 400", i, h)
		}
	}
}

// TestBep51SubsetIsCachedForTheInterval: askers within the interval get the
// same subset; a store that grows past a short subset rebuilds it.
func TestBep51SubsetIsCachedForTheInterval(t *testing.T) {
	d := &DHT{peerStore: newPeerStore(1000, 10), bep51Rand: newBep51Rand()}
	add := func(from, to int) {
		for i := from; i < to; i++ {
			ih := bep51TestHash(i)
			d.peerStore.addContact(ih, encodeCompactPeerAddr("10.0.0.1:6881"), false)
			d.peerStore.noteAnnounced(ih)
		}
	}
	now := time.Now()
	add(0, 5)
	first := d.currentSample(now)
	if len(first.samples) != 5*20 || first.num != 5 {
		t.Fatalf("first subset: %d bytes, num %d", len(first.samples), first.num)
	}
	add(5, 50)
	grown := d.currentSample(now.Add(time.Minute))
	if len(grown.samples) != bep51MaxSamples*20 || grown.num != 50 {
		t.Fatalf("grown store not resampled: %d bytes, num %d", len(grown.samples), grown.num)
	}
	add(50, 60)
	if again := d.currentSample(now.Add(time.Hour)); again != grown {
		t.Fatal("a full subset was rebuilt inside the interval")
	}
	if later := d.currentSample(now.Add(bep51Interval + time.Minute)); later == grown || later.num != 60 {
		t.Fatal("an expired subset was not rebuilt")
	}
}

// TestBep51MalformedReplyIsSanitized: a reply with a torn sample string, a
// negative count and an oversized interval reaches the caller cleaned up.
func TestBep51MalformedReplyIsSanitized(t *testing.T) {
	d, _ := newClientTestDHT(t)
	result := make(chan SampleResult, 1)
	query := &queryType{Type: "sample_infohashes", sample: result}
	var resp responseType
	resp.R.Samples = strings.Repeat("a", 20) + strings.Repeat("b", 20) + "torn"
	resp.R.Num = -3
	resp.R.Interval = 999999
	d.processSampleResults(query, resp)
	res := <-result
	if len(res.Samples) != 2 || res.Num != 0 || res.Interval != bep51MaxInterval*time.Second {
		t.Fatalf("sanitized reply = %d samples, num %d, interval %v", len(res.Samples), res.Num, res.Interval)
	}
	// A reply nobody waits for (no channel) is dropped without blocking.
	d.processSampleResults(&queryType{Type: "sample_infohashes"}, resp)
}

// TestBep51SubmitObeysTimeout: with the run loop not draining requests, the
// call gives up at its timeout instead of hanging.
func TestBep51SubmitObeysTimeout(t *testing.T) {
	d := &DHT{stop: make(chan bool), sampleRequest: make(chan sampleRequest)}
	start := time.Now()
	if _, err := d.SampleInfohashes("127.0.0.1:1", InfoHash(strings.Repeat("t", 20)), 50*time.Millisecond); err == nil {
		t.Fatal("no error with nobody draining the run loop")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("SampleInfohashes hung past its timeout")
	}
	if _, err := d.SampleInfohashes("127.0.0.1:1", InfoHash("short"), time.Second); err == nil {
		t.Fatal("a target that is not 20 bytes was accepted")
	}
}

// BenchmarkBep51AnnounceStore is the announce_peer store path with the BEP 51
// index update, on a full default-sized store (LRU evictions included).
func BenchmarkBep51AnnounceStore(b *testing.B) {
	store := newPeerStore(2048, 256)
	contact := encodeCompactPeerAddr("10.0.0.1:6881")
	hashes := make([]InfoHash, 4096)
	for i := range hashes {
		hashes[i] = bep51TestHash(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ih := hashes[i%len(hashes)]
		if store.addContact(ih, contact, false) {
			store.noteAnnounced(ih)
		}
	}
}

// BenchmarkBep51BuildSample is one subset rebuild over a full index.
func BenchmarkBep51BuildSample(b *testing.B) {
	d := &DHT{peerStore: newPeerStore(2048, 10), bep51Rand: newBep51Rand()}
	for i := 0; i < 2048; i++ {
		ih := bep51TestHash(i)
		d.peerStore.addContact(ih, encodeCompactPeerAddr("10.0.0.1:6881"), false)
		d.peerStore.noteAnnounced(ih)
	}
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.bep51 = nil
		d.currentSample(now)
	}
}
