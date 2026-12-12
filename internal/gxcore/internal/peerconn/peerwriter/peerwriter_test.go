package peerwriter

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bandwidth"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
)

// TestServedWindowBounded verifies the engine change: the dedup window is
// bounded, evicts the oldest, and stops rejecting blocks re-requested later.
func TestServedWindowBounded(t *testing.T) {
	w := newServedWindow(3)
	r := func(i uint32) peerprotocol.RequestMessage {
		return peerprotocol.RequestMessage{Index: i}
	}

	if w.seen(r(0)) {
		t.Fatal("first sight of block 0 reported as duplicate")
	}
	if !w.seen(r(0)) {
		t.Fatal("immediate re-request of block 0 not reported as duplicate")
	}
	w.seen(r(1))
	w.seen(r(2))

	// Adding a fourth entry evicts the oldest (block 0).
	w.seen(r(3))
	if w.seen(r(0)) {
		t.Fatal("block 0 still within the window after eviction")
	}
	if !w.seen(r(2)) {
		t.Fatal("block 2 was evicted too early")
	}

	// It never grows without bound.
	for i := uint32(0); i < 5000; i++ {
		w.seen(r(i))
	}
	if len(w.m) > 3 || len(w.q) > 3 {
		t.Fatalf("window grew to map=%d queue=%d, want <= 3", len(w.m), len(w.q))
	}
}

// queuedKinds lists the staged messages: "piece:<index>", "reject:<index>",
// or the message name.
func queuedKinds(w *PeerWriter) []string {
	var out []string
	for e := w.writeQueue.Front(); e != nil; e = e.Next() {
		switch m := e.Value.(type) {
		case Piece:
			out = append(out, "piece:"+strconv.Itoa(int(m.Index)))
		case peerprotocol.RejectMessage:
			out = append(out, "reject:"+strconv.Itoa(int(m.Index)))
		default:
			out = append(out, m.(peerprotocol.Message).ID().String())
		}
	}
	return out
}

// With the fast extension a choke must not drop requests in silence (BEP 6):
// each one not served is rejected, and allowed-fast pieces stay queued.
func TestChokeRejectsQueuedUploadsWithFast(t *testing.T) {
	w := New(nil, logger.New("test"), 250, true, nil)
	src := bytes.NewReader(make([]byte, 16384))
	w.queueMessage(peerprotocol.AllowedFastMessage{HaveMessage: peerprotocol.HaveMessage{Index: 7}})
	w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: 3, Length: 16384}})
	w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: 7, Length: 16384}})
	w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: 5, Length: 16384}})
	w.queueMessage(peerprotocol.ChokeMessage{})
	got := strings.Join(queuedKinds(w), " ")
	want := "allowed fast reject:3 piece:7 reject:5 choke"
	if got != want {
		t.Fatalf("queue after choke: %q, want %q", got, want)
	}
	if w.currentQueuedRequests != 1 {
		t.Fatalf("%d uploads counted, want 1", w.currentQueuedRequests)
	}
}

// Without the fast extension the choke itself drops the requests.
func TestChokeDropsQueuedUploadsWithoutFast(t *testing.T) {
	w := New(nil, logger.New("test"), 250, false, nil)
	src := bytes.NewReader(make([]byte, 16384))
	w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: 3, Length: 16384}})
	w.queueMessage(peerprotocol.ChokeMessage{})
	if got := strings.Join(queuedKinds(w), " "); got != "choke" {
		t.Fatalf("queue after choke: %q, want only the choke", got)
	}
	if w.currentQueuedRequests != 0 {
		t.Fatalf("%d uploads counted, want 0", w.currentQueuedRequests)
	}
}

// TestServedWindowStartsSmall: the window still caps at servedWindowSize, but
// it does not reserve it per connection (12 KB) before the first request.
func TestServedWindowStartsSmall(t *testing.T) {
	w := newServedWindow(servedWindowSize)
	if cap(w.q) > 16 {
		t.Fatalf("served window reserves %d entries, want at most 16", cap(w.q))
	}
	for i := 0; i < servedWindowSize+10; i++ {
		w.seen(peerprotocol.RequestMessage{Index: uint32(i)})
	}
	if len(w.q) > servedWindowSize {
		t.Fatalf("window grew past its cap: %d", len(w.q))
	}
}

// TestFrameIsAllocatedOnFirstPiece: a connection that never sends a piece pays
// no 16 KB frame; the first piece reserves it once.
func TestFrameIsAllocatedOnFirstPiece(t *testing.T) {
	p := &PeerWriter{}
	if cap(p.frameBuf.Bytes()) != 0 {
		t.Fatalf("frame preallocated at %d bytes", cap(p.frameBuf.Bytes()))
	}
	p.ensureFrame()
	if cap(p.frameBuf.Bytes()) < maxFrameSize {
		t.Fatalf("frame capacity %d, want at least %d", cap(p.frameBuf.Bytes()), maxFrameSize)
	}
}

// closeCountingConn records Close: the writer closes the connection of a
// peer whose control queue overflowed.
type closeCountingConn struct {
	net.Conn
	closed int
}

func (c *closeCountingConn) Close() error { c.closed++; return nil }

// A peer flooding requests past the upload bound makes us answer with
// rejects: without a bound on control messages the queue grew for ever (the
// report measured 10,001 entries from 10,000 rejects with a cap of one).
func TestControlQueueIsBounded(t *testing.T) {
	conn := &closeCountingConn{}
	w := New(conn, logger.New("test"), 1, true, nil)
	src := bytes.NewReader(make([]byte, 16384))
	w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: 1, Length: 16384}})
	for i := 0; i < maxQueuedControl+10000; i++ {
		w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: uint32(i + 2), Length: 16384}})
	}
	if n := w.writeQueue.Len(); n > maxQueuedControl+1 {
		t.Fatalf("queue length %d, want at most %d", n, maxQueuedControl+1)
	}
	if conn.closed != 1 || !w.overflowed {
		t.Fatalf("connection closed %d times, overflowed=%v: a peer that reads nothing must be dropped", conn.closed, w.overflowed)
	}
}

// TestCancelRequestUsesQueuedPieceIndex cancels half of a full upload window
// and then drains the rest through the batch path: the index, the counter and
// the list must stay in step throughout.
func TestCancelRequestUsesQueuedPieceIndex(t *testing.T) {
	const n = 250 // the default in-flight request cap
	w := New(nil, logger.New("test"), n, false, bandwidth.New(0))
	src := bytes.NewReader(make([]byte, 16384))
	req := func(i int) peerprotocol.RequestMessage {
		return peerprotocol.RequestMessage{Index: uint32(i), Begin: uint32(i) * 16384, Length: 16384}
	}
	for i := 0; i < n; i++ {
		w.queueMessage(Piece{Data: src, RequestMessage: req(i)})
	}
	if len(w.queuedPieces) != n || w.currentQueuedRequests != n || w.writeQueue.Len() != n {
		t.Fatalf("after queueing: index=%d count=%d list=%d, want %d each", len(w.queuedPieces), w.currentQueuedRequests, w.writeQueue.Len(), n)
	}

	for i := 0; i < n; i += 2 {
		w.cancelRequest(peerprotocol.CancelMessage{RequestMessage: req(i)})
	}
	if len(w.queuedPieces) != n/2 || w.currentQueuedRequests != n/2 || w.writeQueue.Len() != n/2 {
		t.Fatalf("after cancels: index=%d count=%d list=%d, want %d each", len(w.queuedPieces), w.currentQueuedRequests, w.writeQueue.Len(), n/2)
	}
	for i := 0; i < n; i += 2 {
		if _, ok := w.queuedPieces[req(i)]; ok {
			t.Fatalf("cancelled request %d still indexed", i)
		}
	}
	for e := w.writeQueue.Front(); e != nil; e = e.Next() {
		pi := e.Value.(Piece)
		if pi.Index%2 == 0 || w.queuedPieces[pi.RequestMessage][0] != e {
			t.Fatalf("unexpected queued/indexed piece after cancels: %+v", pi.RequestMessage)
		}
	}

	for w.writeQueue.Len() > 0 {
		_ = w.takeBatch()
	}
	if len(w.queuedPieces) != 0 || w.currentQueuedRequests != 0 {
		t.Fatalf("after the batch drain: index=%d count=%d, want 0 and 0", len(w.queuedPieces), w.currentQueuedRequests)
	}
}

// TestQueuedPieceIndexFollowsDuplicatesAndChoke covers the two paths that
// remove uploads other than CANCEL: a duplicated request takes over the index
// when its first copy is cancelled, and a choke clears it with the queue.
func TestQueuedPieceIndexFollowsDuplicatesAndChoke(t *testing.T) {
	w := New(nil, logger.New("test"), 10, false, bandwidth.New(0))
	src := bytes.NewReader(make([]byte, 16384))
	r := peerprotocol.RequestMessage{Index: 3, Begin: 0, Length: 16384}
	w.queueMessage(Piece{Data: src, RequestMessage: r})
	w.queueMessage(Piece{Data: src, RequestMessage: r})
	if queued := w.queuedPieces[r]; len(queued) != 2 || queued[0] != w.writeQueue.Front() {
		t.Fatalf("index must hold both copies in FIFO order, got %d", len(queued))
	}

	w.cancelRequest(peerprotocol.CancelMessage{RequestMessage: r})
	if queued := w.queuedPieces[r]; w.currentQueuedRequests != 1 || len(queued) != 1 || queued[0] != w.writeQueue.Front() {
		t.Fatalf("after one cancel: count=%d, %d copies indexed, second copy not at the head", w.currentQueuedRequests, len(queued))
	}
	w.cancelRequest(peerprotocol.CancelMessage{RequestMessage: r})
	if w.currentQueuedRequests != 0 || len(w.queuedPieces) != 0 || w.writeQueue.Len() != 0 {
		t.Fatalf("after both cancels: count=%d index=%d list=%d, want 0", w.currentQueuedRequests, len(w.queuedPieces), w.writeQueue.Len())
	}

	for i := 0; i < 3; i++ {
		w.queueMessage(Piece{Data: src, RequestMessage: peerprotocol.RequestMessage{Index: uint32(i), Length: 16384}})
	}
	w.queueMessage(peerprotocol.ChokeMessage{})
	if w.currentQueuedRequests != 0 || len(w.queuedPieces) != 0 {
		t.Fatalf("after choke: count=%d index=%d, want 0 and 0", w.currentQueuedRequests, len(w.queuedPieces))
	}
}

// TestWriteDeadlineBoundsAStalledPeer: a peer that keeps sending keepalives
// keeps the reader alive, so without a write deadline the writer blocked
// for ever on its zero window. A pipe nobody reads stands in for that peer.
func TestWriteDeadlineBoundsAStalledPeer(t *testing.T) {
	old := writeTimeout
	writeTimeout = 100 * time.Millisecond
	defer func() { writeTimeout = old }()

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	p := New(a, logger.New("test"), 250, false, bandwidth.New(0))

	done := make(chan error, 1)
	go func() {
		_, err := p.writeConn([]byte("hello"))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a write to a peer that reads nothing succeeded with no deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write hung past its deadline")
	}

	// A peer that does read is served normally, and the deadline is cleared.
	go func() {
		buf := make([]byte, 5)
		_, _ = b.Read(buf)
	}()
	if _, err := p.writeConn([]byte("hello")); err != nil {
		t.Fatalf("write to a reading peer: %v", err)
	}
}

// The control counter follows the queue through batches.
func TestControlCounterFollowsTheQueue(t *testing.T) {
	w := New(nil, logger.New("test"), 250, true, nil)
	for i := 0; i < 10; i++ {
		w.queueMessage(peerprotocol.HaveMessage{Index: uint32(i)})
	}
	if w.queuedControl != 10 {
		t.Fatalf("queuedControl = %d, want 10", w.queuedControl)
	}
	_ = w.takeBatch()
	if w.queuedControl != 0 || w.writeQueue.Len() != 0 {
		t.Fatalf("after a batch: queuedControl = %d, queue = %d, want 0 and 0", w.queuedControl, w.writeQueue.Len())
	}
}
