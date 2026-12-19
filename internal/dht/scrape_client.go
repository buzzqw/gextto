package dht

import (
	"errors"
	"sort"
	"time"
)

// BEP 33 client side: request a scrape from the closest nodes and aggregate the
// returned bloom filters into a swarm-size estimate.

// SwarmEstimate is the estimated swarm size from a DHT scrape.
type SwarmEstimate struct {
	Seeders float64
	Peers   float64
	Err     error
}

type scrapeRequest struct {
	ih      InfoHash
	timeout time.Duration
	result  chan SwarmEstimate
}

const (
	// scrapeMaxQueries bounds the queries of one scrape. The nodes that
	// store a swarm sit three or four hops away from our table; a walk of
	// eight closest-first fronts reaches them in about 70 queries.
	scrapeMaxQueries = 72
	// scrapeFanout is how many new queries a reply may start: the walk
	// keeps a front of about eight queries in flight, always the closest
	// candidates first, instead of asking every node a reply names.
	scrapeFanout = 2
	// scrapeMaxCandidates bounds the nodes waiting to be asked; the
	// farthest are dropped first.
	scrapeMaxCandidates = 128
)

type scrapeCollector struct {
	seeds   [][]byte
	peers   [][]byte
	results []chan SwarmEstimate
	walkFront
}

// walkFront is the state of one closest-first walk towards an info hash,
// shared by the scrape and the peer lookup.
type walkFront struct {
	// asked holds the addresses already queried, sent how many queries went
	// out: the walk asks each node once and stops at its budget.
	asked map[string]bool
	sent  int
	// candidates are the nodes replies named and nobody asked yet.
	candidates []scrapeCandidate
}

// claim reports whether the walk may ask the node at addr: once per node and
// within budget. A true answer counts the query.
func (w *walkFront) claim(addr string, budget int) bool {
	if w.sent >= budget || w.asked[addr] {
		return false
	}
	w.asked[addr] = true
	w.sent++
	return true
}

// advance adds the nodes a reply named to the candidates and asks the fanout
// closest ones not yet asked, within budget. The routing table is usually
// full, so the nodes met on the way are kept as transient contacts
// (lookupContact) instead of being refused.
func (d *DHT) advance(w *walkFront, from *remoteNode, ih InfoHash, fields []nodesField, fanout, budget int, ask func(*remoteNode)) {
	for _, field := range fields {
		if field.raw == "" {
			continue
		}
		for id, address := range parseNodesString(field.raw, field.proto, d.DebugLogger) {
			if id == d.nodeId || w.asked[address] || address == from.address.String() {
				continue
			}
			w.addCandidate(scrapeCandidate{id: id, address: address, proto: field.proto, distance: hashDistance(ih, InfoHash(id))})
		}
	}
	now := time.Now()
	for started := 0; started < fanout && w.sent < budget && len(w.candidates) > 0; {
		next := w.candidates[0]
		w.candidates = w.candidates[1:]
		if w.asked[next.address] {
			continue
		}
		r, err := d.routingTable.lookupContact(next.id, next.address, next.proto, now)
		if err != nil {
			continue
		}
		if !w.claim(r.address.String(), budget) {
			continue
		}
		ask(r)
		started++
	}
}

// scrapeCandidate is a node a reply named, with its distance to the swarm.
type scrapeCandidate struct {
	id, address, proto string
	distance           string
}

// Scrape queries the DHT for the approximate swarm size of an infohash (BEP 33)
// and blocks until the answers are collected or the timeout elapses.
func (d *DHT) Scrape(ih InfoHash, timeout time.Duration) (SwarmEstimate, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	result := make(chan SwarmEstimate, 1)
	// The timeout covers the submit too: waiting only on d.stop here left a
	// caller hanging past its timeout whenever the run loop was busy.
	submit := time.NewTimer(timeout)
	select {
	case d.scrapeRequest <- scrapeRequest{ih: ih, timeout: timeout, result: result}:
	case <-d.stop:
		submit.Stop()
		return SwarmEstimate{}, errors.New("dht: stopped")
	case <-submit.C:
		return SwarmEstimate{}, errors.New("dht: scrape timeout")
	}
	submit.Stop()
	select {
	case est := <-result:
		return est, est.Err
	case <-time.After(timeout + time.Second):
		return SwarmEstimate{}, errors.New("dht: scrape timeout")
	}
}

// startScrape is called in the run loop: it sends a scrape get_peers to the
// closest nodes and schedules the final aggregation.
func (d *DHT) startScrape(req scrapeRequest) {
	if c, ok := d.scrapes[req.ih]; ok {
		// Another caller is already scraping this infohash. Join its collector
		// instead of overwriting it: overwriting stranded the first caller and
		// mixed the two callers' bloom sets into one estimate.
		c.results = append(c.results, req.result)
		return
	}
	c := &scrapeCollector{results: []chan SwarmEstimate{req.result}, walkFront: walkFront{asked: map[string]bool{}}}
	d.scrapes[req.ih] = c

	for _, r := range d.walkStart(req.ih, time.Now()) {
		d.sendScrapeQuery(c, r, req.ih)
	}

	go func() {
		timer := time.NewTimer(req.timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-d.stop:
		}
		select {
		case d.scrapeDone <- req.ih:
		case <-d.stop:
		}
	}()
}

// finishScrape is called in the run loop when the scrape window closes.
func (d *DHT) finishScrape(ih InfoHash) {
	c, ok := d.scrapes[ih]
	if !ok {
		return
	}
	delete(d.scrapes, ih)
	seeders, peers, err := EstimateScrape(c.seeds, c.peers)
	est := SwarmEstimate{Seeders: seeders, Peers: peers, Err: err}
	for _, result := range c.results {
		// Each caller supplies a buffered channel; never stall the run loop
		// if a caller has already given up.
		select {
		case result <- est:
		default:
		}
	}
}

// collectScrape adds the bloom filters of a scrape response to the collector.
func (d *DHT) collectScrape(ih InfoHash, resp getPeersResponse) {
	c, ok := d.scrapes[ih]
	if !ok {
		return
	}
	if len(resp.BFsd) == 256 {
		c.seeds = append(c.seeds, []byte(resp.BFsd))
	}
	if len(resp.BFpe) == 256 {
		c.peers = append(c.peers, []byte(resp.BFpe))
	}
}

// sendScrapeQuery asks r for the swarm's filters, once per node and within
// the scrape's query budget.
func (d *DHT) sendScrapeQuery(c *scrapeCollector, r *remoteNode, ih InfoHash) {
	if r == nil || !c.claim(r.address.String(), scrapeMaxQueries) {
		return
	}
	d.getPeersFromScrape(r, ih)
}

// followScrape walks a scrape towards the swarm. The nodes that store it are
// the closest to its info hash in the whole network, rarely the closest in our
// own table, so the scrape walks like a Kademlia lookup: the nodes a reply
// names join the candidates, and the reply asks the scrapeFanout closest ones
// not yet asked, with scrape=1. Following them with a plain get_peers, as
// before, never collected the filters of the nodes that know the swarm, and
// asking every node named spent the budget one hop away from the target; both
// answered zero for almost every swarm.
func (d *DHT) followScrape(node *remoteNode, ih InfoHash, fields []nodesField) {
	c, ok := d.scrapes[ih]
	if !ok {
		return
	}
	d.advance(&c.walkFront, node, ih, fields, scrapeFanout, scrapeMaxQueries, func(r *remoteNode) {
		d.getPeersFromScrape(r, ih)
	})
}

// addCandidate keeps the candidates sorted closest first, without duplicates,
// and at most scrapeMaxCandidates long.
func (c *walkFront) addCandidate(n scrapeCandidate) {
	i := sort.Search(len(c.candidates), func(i int) bool { return c.candidates[i].distance >= n.distance })
	for j := i; j < len(c.candidates) && c.candidates[j].distance == n.distance; j++ {
		if c.candidates[j].address == n.address {
			return
		}
	}
	if i >= scrapeMaxCandidates {
		return
	}
	c.candidates = append(c.candidates, scrapeCandidate{})
	copy(c.candidates[i+1:], c.candidates[i:])
	c.candidates[i] = n
	if len(c.candidates) > scrapeMaxCandidates {
		c.candidates = c.candidates[:scrapeMaxCandidates]
	}
}

// getPeersFromScrape sends a scrape get_peers (BEP 33) to a single node.
func (d *DHT) getPeersFromScrape(r *remoteNode, ih InfoHash) {
	if r == nil {
		return
	}
	transId := r.newQuery("get_peers")
	if q, ok := r.pendingQueries[transId]; ok {
		q.ih = ih
		q.scrape = true
	}
	queryArguments := map[string]interface{}{
		"id":        d.nodeId,
		"info_hash": ih,
		"scrape":    1,
	}
	if d.dualStack() {
		queryArguments["want"] = []string{"n4", "n6"}
	}
	query := queryMessage{transId, "q", "get_peers", queryArguments, d.readOnlyFlag()}
	r.lastSearchTime = time.Now()
	d.sendMsg(r.address, query)
}
