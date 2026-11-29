package resourcemanager

import "math/rand/v2"

// ResourceManager rations a finite budget (piece-buffer bytes) across
// requesters keyed by name. Unservable requests queue and are notified on
// room; an isolated over-limit request is always granted, so a limit smaller
// than one request can never wedge every requester forever.
type ResourceManager[T any] struct {
	limit     int64
	available int64
	objects   int
	requests  map[string][]request[T]
	requestC  chan request[T]
	releaseC  chan int64
	limitC    chan int64 // SetLimit
	statsC    chan chan Stats
	closeC    chan struct{}
	doneC     chan struct{}
}

// request is one queued or notified grant.
type request[T any] struct {
	key     string
	data    T
	n       int64
	notifyC chan T
	cancelC chan struct{}
	doneC   chan bool
}

// Stats snapshots the budget: allocated size/objects and queued keys.
type Stats struct {
	AllocatedSize    int64
	AllocatedObjects int
	PendingKeys      int
}

// New starts a manager over limit units.
func New[T any](limit int64) *ResourceManager[T] {
	m := &ResourceManager[T]{
		limit:     limit,
		available: limit,
		requests:  make(map[string][]request[T]),
		requestC:  make(chan request[T]),
		releaseC:  make(chan int64),
		limitC:    make(chan int64),
		statsC:    make(chan chan Stats),
		closeC:    make(chan struct{}),
		doneC:     make(chan struct{}),
	}
	go m.run()
	return m
}

// Close stops the manager and waits for the loop to exit.
func (m *ResourceManager[T]) Close() {
	close(m.closeC)
	<-m.doneC
}

// Stats queries the current budget. Zero after Close.
func (m *ResourceManager[T]) Stats() Stats {
	var stats Stats
	ch := make(chan Stats)
	select {
	case m.statsC <- ch:
		select {
		case stats = <-ch:
		case <-m.closeC:
		}
	case <-m.closeC:
	}
	return stats
}

// Request asks n units for key, delivering data on notifyC when granted.
// Release must follow every grant. Negative asks are refused outright;
// cancellation while queued reports ungranted.
func (m *ResourceManager[T]) Request(key string, data T, n int64, notifyC chan T, cancelC chan struct{}) (acquired bool) {
	if n < 0 {
		return
	}
	r := request[T]{
		key:     key,
		data:    data,
		n:       n,
		notifyC: notifyC,
		cancelC: cancelC,
		doneC:   make(chan bool),
	}
	select {
	case m.requestC <- r:
		select {
		case acquired = <-r.doneC:
		case <-m.closeC:
		}
	case <-m.closeC:
	}
	return
}

// SetLimit retunes the budget live. Shrinking below the allocated amount
// only pauses new grants until releases catch up. Negative limits are
// ignored.
func (m *ResourceManager[T]) SetLimit(limit int64) {
	if limit < 0 {
		return
	}
	select {
	case m.limitC <- limit:
	case <-m.closeC:
	}
}

// Release returns n units to the budget.
func (m *ResourceManager[T]) Release(n int64) {
	select {
	case m.releaseC <- n:
	case <-m.closeC:
	}
}

func (m *ResourceManager[T]) run() {
	for {
		req, i := m.grantable()
		select {
		case r := <-m.requestC:
			m.handleRequest(r)
		case limit := <-m.limitC:
			m.available += limit - m.limit
			m.limit = limit
		case n := <-m.releaseC:
			m.available += n
			m.objects--
			if m.available > m.limit {
				panic("invalid release call")
			}
		case req.notifyC <- req.data:
			m.available -= req.n
			m.objects++
			m.deleteRequest(req.key, i)
		case <-req.cancelC:
			m.deleteRequest(req.key, i)
		case ch := <-m.statsC:
			stats := Stats{
				AllocatedObjects: m.objects,
				AllocatedSize:    m.limit - m.available,
				PendingKeys:      len(m.requests),
			}
			select {
			case ch <- stats:
			case <-m.closeC:
			}
		case <-m.closeC:
			close(m.doneC)
			return
		}
	}
}

// canceled reports whether a requester has given up. A nil cancel channel
// never fires.
func canceled(cancelC chan struct{}) bool {
	if cancelC == nil {
		return false
	}
	select {
	case <-cancelC:
		return true
	default:
		return false
	}
}

// pruneCanceled drops queued requests whose requester gave up. Nothing wakes the
// loop when a queued request is canceled, so without this pass a canceled
// request stays in the map until some unrelated event arrives: a caller that
// retries (a webseed every 200 ms) would pile them up for the lifetime of the
// manager, a few MiB an hour per seed. The run loop calls it before every
// selection, so each new event drains the abandoned queue.
func (m *ResourceManager[T]) pruneCanceled() {
	for key, rs := range m.requests {
		kept := rs[:0]
		for _, r := range rs {
			if canceled(r.cancelC) {
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			delete(m.requests, key)
		} else {
			m.requests[key] = kept
		}
	}
}

// deleteRequest drops the i-th queued request of key, swap-with-last.
func (m *ResourceManager[T]) deleteRequest(key string, i int) {
	rs := m.requests[key]
	rs[i] = rs[len(rs)-1]
	rs = rs[:len(rs)-1]
	if len(rs) > 0 {
		m.requests[key] = rs
	} else {
		delete(m.requests, key)
	}
}

// grantable picks a queued request the free budget covers. With nothing
// outstanding it also returns an over-limit one: the single isolated grant
// may drive available negative, which is exactly the liveness guarantee.
// While anything is outstanding, only fitting requests are granted. Requests
// canceled since they were queued are dropped first.
func (m *ResourceManager[T]) grantable() (request[T], int) {
	m.pruneCanceled()
	for _, rs := range m.requests {
		// Start at a random position, but inspect the whole queue. Stopping at
		// the first over-budget request can starve a smaller request behind it
		// forever when no further release or limit change wakes the manager.
		start := rand.IntN(len(rs)) // nolint: gosec
		for offset := 0; offset < len(rs); offset++ {
			i := (start + offset) % len(rs)
			r := rs[i]
			if r.n <= m.available || m.objects == 0 {
				return r, i
			}
		}
	}
	return request[T]{}, -1
}

// handleRequest grants immediately when affordable (or nothing is out,
// preserving the liveness guarantee), else queues. A requester that already
// gave up is neither granted nor queued, and the answer always reaches Request
// so it never blocks waiting for a reply: a canceled request must not leave a
// goroutine behind either.
func (m *ResourceManager[T]) handleRequest(r request[T]) {
	if canceled(r.cancelC) {
		m.answer(r, false)
		return
	}
	acquired := m.available >= r.n || m.objects == 0
	select {
	case r.doneC <- acquired:
		if acquired {
			m.available -= r.n
			m.objects++
		} else {
			m.requests[r.key] = append(m.requests[r.key], r)
		}
	case <-r.cancelC:
		// Cancellation raced the answer: still tell Request, which is waiting
		// for it, that nothing was granted.
		m.answer(r, false)
	}
}

// answer delivers the verdict to a Request that is still waiting, unless the
// manager closed meanwhile (then Request has already left on closeC).
func (m *ResourceManager[T]) answer(r request[T], acquired bool) {
	select {
	case r.doneC <- acquired:
	case <-m.closeC:
	}
}
