package dht

import (
	"errors"
	"math/rand"
	"net"
	"strings"
	"time"
)

// BEP 51, DHT Infohash Indexing. A node answers "sample_infohashes" with a
// random subset of the info hashes stored in it, how many it stores and how
// long the subset stays the same, plus the closest nodes to the target as in
// find_node, so an indexer can walk the whole keyspace.
//
// Only the info hashes other peers announced to us (announce_peer) are
// sampled. Hashes we looked up ourselves and the swarms we download never
// enter a sample: answering with them would tell anyone what this client is
// fetching.

const (
	// bep51MaxSamples is the subset size: 20 hashes (400 bytes) keep the
	// reply, nodes included, well inside one datagram. libtorrent uses the
	// same figure.
	bep51MaxSamples = 20
	// bep51Interval is how long a subset stays the same; the BEP caps it at
	// six hours and libtorrent uses the cap.
	bep51Interval = 6 * time.Hour
	// bep51MaxInterval bounds the interval a remote node asks us to wait.
	bep51MaxInterval = 21600
)

// bep51Sample is the cached subset served to every asker until it expires.
type bep51Sample struct {
	samples string
	num     int
	built   time.Time
}

// currentSample returns the subset to serve, rebuilding it when it expired,
// or when it is short while the store has grown past it (a node that just
// started would otherwise serve an empty subset for six hours).
func (d *DHT) currentSample(now time.Time) *bep51Sample {
	total := d.peerStore.announcedCount()
	cached := d.bep51
	if cached != nil && now.Sub(cached.built) < bep51Interval {
		have := len(cached.samples) / 20
		if have >= bep51MaxSamples || have >= total {
			return cached
		}
	}
	hashes, num := d.peerStore.sampleAnnounced(bep51MaxSamples, d.bep51Rand)
	var b strings.Builder
	b.Grow(len(hashes) * 20)
	for _, ih := range hashes {
		b.WriteString(string(ih))
	}
	d.bep51 = &bep51Sample{samples: b.String(), num: num, built: now}
	return d.bep51
}

// replySampleInfohashes answers a BEP 51 query: the closest nodes to the
// target (as find_node), the subset, the stored count and the interval.
func (d *DHT) replySampleInfohashes(addr net.UDPAddr, r responseType) {
	totalRecvSampleInfohashes.Add(1)
	now := time.Now()
	sample := d.currentSample(now)
	interval := int((bep51Interval - now.Sub(sample.built)) / time.Second)
	if interval < 0 {
		interval = 0
	}
	reply := replyMessage{
		T:  r.T,
		Y:  "r",
		IP: replyIP(addr),
		R: map[string]interface{}{
			"id":       d.nodeId,
			"interval": interval,
			"num":      sample.num,
			"samples":  sample.samples,
		},
	}
	v4, v6 := d.closestContacts(InfoHash(r.A.Target))
	if v4 != "" {
		reply.R["nodes"] = v4
	}
	if v6 != "" {
		reply.R["nodes6"] = v6
	}
	d.sendMsg(addr, reply)
}

// SampleResult is one node's answer to a BEP 51 query.
type SampleResult struct {
	// Samples are the info hashes in the node's current subset.
	Samples []InfoHash
	// Num is how many info hashes the node stores in all.
	Num int
	// Interval is how long the node keeps the same subset: asking again
	// sooner returns the same hashes.
	Interval time.Duration
	// Nodes are the closest nodes to the target ("host:port"), to continue
	// the walk of the keyspace.
	Nodes []string
	Err   error
}

type sampleRequest struct {
	address string
	target  InfoHash
	result  chan SampleResult
}

// SampleInfohashes asks the node at address ("host:port") for a sample of the
// info hashes it stores (BEP 51) and the nodes closest to target, and waits
// for the answer up to timeout. A node that does not implement BEP 51 simply
// never answers: the call ends with a timeout.
func (d *DHT) SampleInfohashes(address string, target InfoHash, timeout time.Duration) (SampleResult, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if len(target) != 20 {
		return SampleResult{}, errors.New("dht: sample target must be 20 bytes")
	}
	result := make(chan SampleResult, 1)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	select {
	case d.sampleRequest <- sampleRequest{address: address, target: target, result: result}:
	case <-d.stop:
		return SampleResult{}, errors.New("dht: stopped")
	case <-deadline.C:
		return SampleResult{}, errors.New("dht: sample timeout")
	}
	select {
	case res := <-result:
		return res, res.Err
	case <-d.stop:
		return SampleResult{}, errors.New("dht: stopped")
	case <-deadline.C:
		return SampleResult{}, errors.New("dht: sample timeout")
	}
}

// sendSampleInfohashes is called in the run loop: it sends the query and
// links the caller's result channel to the transaction.
func (d *DHT) sendSampleInfohashes(req sampleRequest) {
	r, err := d.routingTable.getOrCreateNode("", req.address, d.config.UDPProto)
	if err != nil {
		req.result <- SampleResult{Err: err}
		return
	}
	transId := r.newQuery("sample_infohashes")
	if q, ok := r.pendingQueries[transId]; ok {
		q.ih = req.target
		q.sample = req.result
	}
	args := map[string]interface{}{"id": d.nodeId, "target": req.target}
	if d.dualStack() {
		args["want"] = []string{"n4", "n6"}
	}
	d.sendMsg(r.address, queryMessage{transId, "q", "sample_infohashes", args, d.readOnlyFlag()})
}

// processSampleResults decodes a BEP 51 reply for the caller waiting on it.
// Malformed parts are dropped, never trusted: a sample length that is not a
// multiple of 20 keeps only the whole hashes, the interval is clamped.
func (d *DHT) processSampleResults(query *queryType, resp responseType) {
	totalRecvSampleInfohashesReply.Add(1)
	if query.sample == nil {
		return
	}
	res := SampleResult{Num: resp.R.Num}
	if res.Num < 0 {
		res.Num = 0
	}
	interval := resp.R.Interval
	if interval < 0 {
		interval = 0
	}
	if interval > bep51MaxInterval {
		interval = bep51MaxInterval
	}
	res.Interval = time.Duration(interval) * time.Second
	raw := resp.R.Samples
	res.Samples = make([]InfoHash, 0, len(raw)/20)
	for i := 0; i+20 <= len(raw); i += 20 {
		res.Samples = append(res.Samples, InfoHash(raw[i:i+20]))
	}
	for _, field := range d.nodeResponseFields(resp.R.Nodes, resp.R.Nodes6) {
		if field.raw == "" {
			continue
		}
		for id, address := range parseNodesString(field.raw, field.proto, d.DebugLogger) {
			if id == d.nodeId {
				continue
			}
			res.Nodes = append(res.Nodes, address)
		}
	}
	// The caller's channel is buffered; never stall the run loop if it has
	// already given up.
	select {
	case query.sample <- res:
	default:
	}
}

// bep51Picker is the random source of the subset (math/rand: dht.go imports
// crypto/rand under the same name).
type bep51Picker = rand.Rand

// newBep51Rand seeds the subset picker.
func newBep51Rand() *bep51Picker {
	return rand.New(rand.NewSource(time.Now().UnixNano()))
}
