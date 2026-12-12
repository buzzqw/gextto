package dht

import (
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
