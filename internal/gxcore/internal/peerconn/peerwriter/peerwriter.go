package peerwriter

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bandwidth"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerconn/peerreader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/buzzqw/gextto/internal/gxcore/internal/safego"
)

// keepAlivePeriod spaces the keepalive probes; the ticker runs at half that.
const keepAlivePeriod = 2 * time.Minute

// writeTimeout bounds one socket write. Without it a peer that sends only
// keepalives keeps the reader alive while this writer blocks for ever on a
// zero TCP window, holding the upload slot. It matches the reader's idle
// window, and like there it is re-armed per write rather than per message:
// writes are batched, so this is a handful of deadline calls, and the arming
// cost on uTP is paid once per batch instead of per datagram. A variable so
// tests can shrink it.
var writeTimeout = 2 * time.Minute

// maxBatch caps the small messages handed to the writer in one go (the
// in-flight request cap is 250 by default, so one refill fits).
const maxBatch = 256

// maxPieceBatch caps the blocks written to the socket in one call when the queue
// holds several. One write per 16 KiB block was the largest cost of an upload at
// full speed. It stays small because a block handed over can no longer be
// cancelled, and because the buffer is memory held per uploading peer while it runs.
const maxPieceBatch = 8

// pieceBatchBufs holds the buffers of the batched writes, shared by every peer so
// a connection that uploads nothing costs nothing.
var pieceBatchBufs = sync.Pool{New: func() any {
	return bytes.NewBuffer(make([]byte, 0, maxPieceBatch*(5+8+peerreader.MaxBlockSize)+bytes.MinRead))
}}

// servedWindowSize caps the remembered served blocks: an unbounded set grew
// forever and rejected legitimate re-requests (e.g. after a corrupt
// transfer) for the rest of the connection.
const servedWindowSize = 1024

// maxQueuedControl bounds the small messages staged for one peer. A peer that
// stops reading, or floods requests to make us answer with rejects, would
// otherwise grow the queue (and every cancel's scan) without limit. The bound
// is far above a healthy backlog — tens of thousands of HAVEs is minutes of a
// fast download to a peer that reads nothing — so reaching it means the peer
// is not keeping up at all, and the connection is closed.
const maxQueuedControl = 16384

// servedWindow remembers the most recent served requests for duplicate
// suppression, evicting oldest-first past capacity.
type servedWindow struct {
	m   map[peerprotocol.RequestMessage]struct{}
	q   []peerprotocol.RequestMessage
	max int
}

func newServedWindow(n int) *servedWindow {
	// A peer usually serves a handful of blocks: reserving the full window
	// would cost 12 KB per connection before the first request. The slice
	// grows on demand to n.
	initial := min(n, 16)
	return &servedWindow{
		m:   make(map[peerprotocol.RequestMessage]struct{}),
		q:   make([]peerprotocol.RequestMessage, 0, initial),
		max: n,
	}
}

// seen records r, reporting whether it was already inside the window.
func (w *servedWindow) seen(r peerprotocol.RequestMessage) bool {
	if _, ok := w.m[r]; ok {
		return true
	}
	w.m[r] = struct{}{}
	w.q = append(w.q, r)
	if len(w.q) > w.max {
		delete(w.m, w.q[0])
		w.q = w.q[1:]
	}
	return false
}

// PeerWriter serializes queued protocol messages onto the connection: a
// queue loop stages them, a writer loop frames and sends them.
//
// The writer asks for work on readyC and the queue loop answers on batchC
// with either one block upload or the run of small messages at the head of
// the queue (requests, haves, …), which the writer frames into one buffer and
// sends with one Write: a refill of 250 requests is one syscall and a few
// segments instead of 250 of each. Uploads still travel alone, so
// cancellation, the choke purge and the throttle see them as before.
type PeerWriter struct {
	conn       net.Conn
	queueC     chan peerprotocol.Message
	cancelC    chan peerprotocol.CancelMessage
	writeQueue *list.List
	// queuedPieces indexes the staged uploads by request: a CANCEL used to
	// scan up to maxQueuedRequests elements, now it is a map lookup. The
	// slice holds the queued copies of a request in FIFO order; every
	// removal path takes one from the front, so keeping it needs no scan of
	// the queue itself.
	queuedPieces      map[peerprotocol.RequestMessage][]*list.Element
	maxQueuedRequests int
	fastEnabled       bool
	// allowedFast holds the pieces we granted with allowed_fast (BEP 6): their
	// queued uploads survive a choke.
	allowedFast           map[uint32]struct{}
	currentQueuedRequests int
	// queuedControl counts the staged messages that are not uploads (have,
	// reject, choke, extension...). maxQueuedRequests bounds only uploads.
	queuedControl int
	// overflowed is set once the control queue went past its bound and the
	// connection was closed: nothing more is staged.
	overflowed bool
	readyC     chan struct{}
	batchC     chan []peerprotocol.Message
	// batches are the two hand-off slices, used in turn: the writer asks for
	// the next batch only after it has sent the previous one, so the slice
	// filled now is never the one being written.
	batches        [2][]peerprotocol.Message
	nextBatch      int
	frameBuf       bytes.Buffer
	messages       chan any
	servedRequests *servedWindow
	bucket         *bandwidth.Limiter // rate changes at runtime
	// uploadClasses and uploadClass give this peer its share of a limited
	// upload (trading or seeding); nil or ClassNone leaves the plain share.
	uploadClasses atomic.Pointer[bandwidth.UploadClasses]
	uploadClass   atomic.Int32
	// uploadWeight is this peer's own share of a limited upload in percent
	// (0 = 100), set by the torrent from what the peer sends back.
	uploadWeight atomic.Int32
	log          logger.Logger
	stopC        chan struct{}
	doneC        chan struct{}
}

// New stages a writer over conn.
func New(conn net.Conn, l logger.Logger, maxQueuedRequests int, fastEnabled bool, b *bandwidth.Limiter) *PeerWriter {
	return &PeerWriter{
		conn:              conn,
		queueC:            make(chan peerprotocol.Message),
		cancelC:           make(chan peerprotocol.CancelMessage),
		writeQueue:        list.New(),
		queuedPieces:      make(map[peerprotocol.RequestMessage][]*list.Element),
		maxQueuedRequests: maxQueuedRequests,
		fastEnabled:       fastEnabled,
		readyC:            make(chan struct{}),
		batchC:            make(chan []peerprotocol.Message, 1),
		messages:          make(chan any),
		servedRequests:    newServedWindow(servedWindowSize),
		bucket:            b,
		log:               l,
		stopC:             make(chan struct{}),
		doneC:             make(chan struct{}),
	}
}

// Messages reports upload completions. See BlockUploaded.
func (p *PeerWriter) Messages() <-chan any {
	return p.messages
}

// SendMessage queues a protocol message, dropping it when stopped.
func (p *PeerWriter) SendMessage(msg peerprotocol.Message) {
	select {
	case p.queueC <- msg:
	case <-p.doneC:
	}
}

// SendPiece queues one block upload; the bytes are read from storage at
// send time, not now.
func (p *PeerWriter) SendPiece(msg peerprotocol.RequestMessage, pi io.ReaderAt) {
	m := Piece{Data: pi, RequestMessage: msg}
	select {
	case p.queueC <- m:
	case <-p.doneC:
	}
}

// CancelRequest withdraws a queued piece request.
func (p *PeerWriter) CancelRequest(msg peerprotocol.CancelMessage) {
	select {
	case p.cancelC <- msg:
	case <-p.doneC:
	}
}

// Stop ends the loops; Done closes when they exited.
func (p *PeerWriter) Stop() {
	close(p.stopC)
}

// Done closes when the run loop exits.
func (p *PeerWriter) Done() chan struct{} {
	return p.doneC
}

// Run stages queued messages and hands the head to the writer when ready.
// A choke purges queued uploads; an overfull piece queue rejects (or drops)
// the newest.
func (p *PeerWriter) Run() {
	defer safego.Recover("peer writer")
	defer close(p.doneC)

	safego.Go("peer writer", p.messageWriter)

	for {
		var readyC chan struct{}
		if p.writeQueue.Len() > 0 {
			readyC = p.readyC
		}
		select {
		case msg := <-p.queueC:
			p.queueMessage(msg)
		case <-readyC:
			p.batchC <- p.takeBatch()
		case cm := <-p.cancelC:
			p.cancelRequest(cm)
		case <-p.stopC:
			return
		}
	}
}

// takeBatch removes the head of the queue for the writer: a run of block uploads
// (at most maxPieceBatch, one when a rate limit paces them), or the run of small
// messages up to the next upload (at most maxBatch). Small messages are never
// cancelled or purged, so handing them over together changes nothing but the
// number of writes.
func (p *PeerWriter) takeBatch() []peerprotocol.Message {
	batch := p.batches[p.nextBatch][:0]
	for e := p.writeQueue.Front(); e != nil && len(batch) < maxBatch; e = p.writeQueue.Front() {
		msg := e.Value.(peerprotocol.Message)
		if _, ok := msg.(Piece); ok {
			if len(batch) > 0 {
				break
			}
			return p.finishBatch(p.takePieces(batch))
		}
		p.writeQueue.Remove(e)
		p.queuedControl--
		batch = append(batch, msg)
	}
	return p.finishBatch(batch)
}

// finishBatch keeps the slice for reuse and flips to the other one.
func (p *PeerWriter) finishBatch(batch []peerprotocol.Message) []peerprotocol.Message {
	p.batches[p.nextBatch] = batch
	p.nextBatch ^= 1
	return batch
}

// takePieces moves the run of block uploads at the head of the queue into batch.
func (p *PeerWriter) takePieces(batch []peerprotocol.Message) []peerprotocol.Message {
	limit := maxPieceBatch
	if p.bucket.Rate() > 0 {
		limit = 1
	}
	for e := p.writeQueue.Front(); e != nil && len(batch) < limit; e = p.writeQueue.Front() {
		msg := e.Value.(peerprotocol.Message)
		if _, ok := msg.(Piece); !ok {
			break
		}
		p.removeQueuedPiece(e)
		batch = append(batch, msg)
	}
	return batch
}

// queueMessage stages msg, enforcing the piece-queue bound: silent drop by
// default, reject message when the fast extension is on.
func (p *PeerWriter) queueMessage(msg peerprotocol.Message) {
	if p.overflowed {
		return
	}
	if req, ok := msg.(Piece); ok {
		if p.currentQueuedRequests >= p.maxQueuedRequests {
			if p.fastEnabled {
				p.pushControl(peerprotocol.RejectMessage{RequestMessage: req.RequestMessage}, nil)
			}
			return
		}
		p.currentQueuedRequests++
		e := p.writeQueue.PushBack(msg)
		if p.queuedPieces == nil {
			p.queuedPieces = make(map[peerprotocol.RequestMessage][]*list.Element)
		}
		p.queuedPieces[req.RequestMessage] = append(p.queuedPieces[req.RequestMessage], e)
		return
	} else if af, ok := msg.(peerprotocol.AllowedFastMessage); ok {
		if p.allowedFast == nil {
			p.allowedFast = make(map[uint32]struct{})
		}
		p.allowedFast[af.Index] = struct{}{}
	} else if _, ok := msg.(peerprotocol.ChokeMessage); ok {
		p.cancelQueuedPieceMessages()
	}
	p.pushControl(msg, nil)
}

// pushControl stages a non-upload message, at the back or before mark. Past
// maxQueuedControl the peer is not reading: the connection is closed (its
// reader and writer then fail and the torrent drops the peer) and nothing
// more is staged.
func (p *PeerWriter) pushControl(msg peerprotocol.Message, mark *list.Element) {
	if p.overflowed {
		return
	}
	if p.queuedControl >= maxQueuedControl {
		p.overflowed = true
		p.log.Debugf("peer is not reading: %d control messages queued, closing the connection", p.queuedControl)
		_ = p.conn.Close()
		return
	}
	if mark != nil {
		p.writeQueue.InsertBefore(msg, mark)
	} else {
		p.writeQueue.PushBack(msg)
	}
	p.queuedControl++
}

// cancelQueuedPieceMessages withdraws the staged uploads on a choke. Without
// the fast extension the choke itself tells the peer they are dropped. With
// it (BEP 6) a choke rejects nothing by itself: every request not served gets
// an explicit reject, and the uploads of allowed-fast pieces stay queued,
// since those may be served while the peer is choked.
func (p *PeerWriter) cancelQueuedPieceMessages() {
	var next *list.Element
	for e := p.writeQueue.Front(); e != nil; e = next {
		next = e.Next()
		pi, ok := e.Value.(Piece)
		if !ok {
			continue
		}
		if p.fastEnabled {
			if _, keep := p.allowedFast[pi.Index]; keep {
				continue
			}
			p.pushControl(peerprotocol.RejectMessage{RequestMessage: pi.RequestMessage}, e)
		}
		p.removeQueuedPiece(e)
	}
}

// removeQueuedPiece unlinks a staged upload and keeps the cancel index in
// sync. Only the (usually one) queued copies of the same request are looked
// at, never the whole upload queue.
func (p *PeerWriter) removeQueuedPiece(e *list.Element) {
	pi := e.Value.(Piece)
	req := pi.RequestMessage
	if queued := p.queuedPieces[req]; len(queued) > 0 {
		for i, indexed := range queued {
			if indexed == e {
				queued = append(queued[:i], queued[i+1:]...)
				if len(queued) == 0 {
					delete(p.queuedPieces, req)
				} else {
					p.queuedPieces[req] = queued
				}
				break
			}
		}
	}
	p.writeQueue.Remove(e)
	p.currentQueuedRequests--
}

// cancelRequest withdraws the first staged upload matching cm in O(1).
func (p *PeerWriter) cancelRequest(cm peerprotocol.CancelMessage) {
	if queued := p.queuedPieces[cm.RequestMessage]; len(queued) > 0 {
		p.removeQueuedPiece(queued[0])
	}
}

// messageWriter frames staged messages (length + id + body) into a reused
// buffer and sends them, throttling uploads through the bucket, counting
// payload bytes, and probing keepalives. Duplicate served requests are
// rejected instead of re-served.
func (p *PeerWriter) messageWriter() {
	defer p.conn.Close()

	// The handshaker's write deadline must not linger into the session.
	if err := p.conn.SetWriteDeadline(time.Time{}); err != nil {
		if _, ok := err.(*net.OpError); ok {
			p.log.Debugln("cannot set deadline:", err)
		} else {
			p.log.Error(err)
		}
		return
	}

	keepAliveTicker := time.NewTicker(keepAlivePeriod / 2)
	defer keepAliveTicker.Stop()

	for {
		select {
		case p.readyC <- struct{}{}:
			batch := <-p.batchC
			if _, ok := batch[0].(Piece); ok {
				if !p.sendPieces(batch) {
					return
				}
				continue
			}
			if !p.sendBatch(batch) {
				return
			}
		case <-keepAliveTicker.C:
			if !p.sendKeepAlive() {
				return
			}
		case <-p.stopC:
			return
		}
	}
}

// appendFrame serializes msg (length + id + body) at the end of buf. False
// means the writer loop must exit.
func (p *PeerWriter) appendFrame(buf *bytes.Buffer, msg peerprotocol.Message) bool {
	start := buf.Len()
	buf.Write([]byte{0, 0, 0, 0, 0}) // length + id placeholder

	var m int64
	var err error
	if wt, ok := msg.(io.WriterTo); ok {
		m, err = wt.WriteTo(buf)
	} else {
		m, err = buf.ReadFrom(msg)
	}
	if err != nil {
		select {
		case <-p.stopC:
			return false
		default:
		}
		p.log.Errorf("cannot serialize message [%v]: %s", msg.ID(), err.Error())
		return false
	}
	frame := buf.Bytes()[start:]
	binary.BigEndian.PutUint32(frame[:4], uint32(1+m))
	frame[4] = uint8(msg.ID())
	return true
}

// maxFrameSize sizes the reusable frame for one max-block piece message:
// 4 length + 1 id + 8 piece header + block.
const maxFrameSize = 4 + 1 + 8 + peerreader.MaxBlockSize

// ensureFrame reserves the full-piece frame only when a piece is actually
// sent: a peer that uploads nothing (or only haves and requests) does not pay
// 16 KB at connection time.
func (p *PeerWriter) ensureFrame() {
	if cap(p.frameBuf.Bytes()) < maxFrameSize {
		p.frameBuf.Grow(maxFrameSize)
	}
}

// resetFrameBuf empties the reused frame buffer. A small message starts from
// whatever the buffer holds (the zero value allocates a few bytes); a piece
// calls ensureFrame first, so its frame fits without growing mid-write.
func (p *PeerWriter) resetFrameBuf() *bytes.Buffer {
	p.frameBuf.Reset()
	return &p.frameBuf
}

// sendBatch frames a run of small messages back to back and writes them
// together, flushing early only when the next frame would not fit scratch.
// False means the writer loop must exit.
func (p *PeerWriter) sendBatch(batch []peerprotocol.Message) bool {
	buf := p.resetFrameBuf()
	for _, msg := range batch {
		if buf.Len() > peerreader.MaxBlockSize/2 {
			if !p.write(buf.Bytes(), msg) {
				return false
			}
			buf = p.resetFrameBuf()
		}
		if !p.appendFrame(buf, msg) {
			return false
		}
	}
	return p.write(buf.Bytes(), batch[len(batch)-1])
}

// writeConn sends b under a fresh write deadline and clears it afterwards,
// so no write can block past writeTimeout on a peer that stopped reading,
// and no deadline lingers into the next batch. Clearing costs a second
// SetWriteDeadline call per write; batches keep that rare, and it buys back
// the bounded stall the reader side already has.
//
// Clearing after Write returns is also sound for uTP, whose Write queues
// packets for acknowledgement instead of handing bytes to a kernel buffer:
// the uTP Conn.Write flushes its batch to the socket before it returns, and
// its write deadline is only consulted inside Write, while waiting for send
// window. Data already queued is bounded by the transport itself — its
// resend timer destroys the connection when a send stays unacknowledged
// past the uTP write timeout (15s by default in internal/utp/transport) —
// so clearing this deadline neither strands queued data nor extends that
// bound; writeConn re-arms before every write regardless.
func (p *PeerWriter) writeConn(b []byte) (int, error) {
	if err := p.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return 0, err
	}
	n, err := p.conn.Write(b)
	_ = p.conn.SetWriteDeadline(time.Time{})
	return n, err
}

// write sends b, logging a failure under msg's id. False means the writer
// loop must exit.
func (p *PeerWriter) write(b []byte, msg peerprotocol.Message) bool {
	_, err := p.writeConn(b)
	return p.writeOK(err, msg)
}

// writeOK classifies a write error: a network error ends the connection
// quietly (the peer went away), anything else is reported. False means the
// writer loop must exit.
func (p *PeerWriter) writeOK(err error, msg peerprotocol.Message) bool {
	if err == nil {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		p.log.Debugf("cannot write message [%v]: %s", msg.ID(), err.Error())
	} else {
		p.log.Errorf("cannot write message [%v]: %s", msg.ID(), err.Error())
	}
	return false
}

// answerTo is the frame to send for a queued upload: the block, or a reject when
// the peer already asked for and received it.
func (p *PeerWriter) answerTo(pi Piece) peerprotocol.Message {
	if p.servedRequests.seen(pi.RequestMessage) {
		return peerprotocol.RejectMessage{RequestMessage: pi.RequestMessage}
	}
	return pi
}

// sendPieces writes a run of queued uploads, in one call when there are several.
// False means the writer loop must exit.
func (p *PeerWriter) sendPieces(batch []peerprotocol.Message) bool {
	if len(batch) == 1 {
		return p.sendFramed(p.answerTo(batch[0].(Piece)))
	}
	buf := pieceBatchBufs.Get().(*bytes.Buffer)
	defer pieceBatchBufs.Put(buf)
	buf.Reset()
	var blocks, payload int
	for _, queued := range batch {
		pi := queued.(Piece)
		msg := p.answerTo(pi)
		if buf.Len() > 0 && buf.Available() < 5+8+int(pi.Length)+bytes.MinRead {
			if !p.flushPieces(buf, blocks, payload, msg) {
				return false
			}
			blocks, payload = 0, 0
		}
		if !p.appendFrame(buf, msg) {
			return false
		}
		if _, ok := msg.(Piece); ok {
			blocks++
			payload += int(pi.Length)
		}
	}
	return p.flushPieces(buf, blocks, payload, batch[len(batch)-1])
}

// flushPieces waits out the upload throttle, writes the framed blocks and reports
// their payload. A write that failed halfway reports the bytes it can vouch for.
func (p *PeerWriter) flushPieces(buf *bytes.Buffer, blocks, payload int, msg peerprotocol.Message) bool {
	if blocks > 0 && !p.waitBucket(int64(buf.Len())) {
		return false
	}
	n, err := p.writeConn(buf.Bytes())
	buf.Reset()
	if err != nil {
		payload = min(payload, n-13*blocks)
	}
	p.countUploadBytes(payload)
	return p.writeOK(err, msg)
}

// SetUploadClasses attaches the session's trading/seeding split.
func (p *PeerWriter) SetUploadClasses(classes *bandwidth.UploadClasses) {
	p.uploadClasses.Store(classes)
}

// SetUploadClass sets the class this peer's uploads count in.
func (p *PeerWriter) SetUploadClass(class int32) { p.uploadClass.Store(class) }

// UploadClass reports the class this peer's uploads count in.
func (p *PeerWriter) UploadClass() int32 { return p.uploadClass.Load() }

// SetUploadWeight sets this peer's own share in percent (<= 0 = 100).
func (p *PeerWriter) SetUploadWeight(percent int32) { p.uploadWeight.Store(percent) }

// UploadWeight reports this peer's own share in percent.
func (p *PeerWriter) UploadWeight() int32 {
	if w := p.uploadWeight.Load(); w > 0 {
		return w
	}
	return 100
}

// waitBucket waits for the upload throttle to allow n bytes. False means the
// writer was stopped meanwhile.
func (p *PeerWriter) waitBucket(n int64) bool {
	factor := 1.0
	if classes := p.uploadClasses.Load(); classes != nil {
		factor = classes.Factor(p.uploadClass.Load())
	}
	if w := p.uploadWeight.Load(); w > 0 && w != 100 {
		factor *= float64(w) / 100
	}
	d := p.bucket.TakeWeighted(n, factor)
	if d <= 0 {
		return true
	}
	select {
	case <-time.After(d):
		return true
	case <-p.stopC:
		return false
	}
}

// sendFramed serializes one message into scratch and writes it, honoring
// the upload throttle for pieces and reporting payload bytes. False means
// the writer loop must exit.
func (p *PeerWriter) sendFramed(msg peerprotocol.Message) bool {
	if _, isPiece := msg.(Piece); isPiece {
		p.ensureFrame()
	}
	buf := p.resetFrameBuf()
	if !p.appendFrame(buf, msg) {
		return false
	}

	_, isPiece := msg.(Piece)
	if isPiece && !p.waitBucket(int64(buf.Len())) {
		return false
	}
	n, err := p.writeConn(buf.Bytes())
	if isPiece {
		p.countUploadBytes(n - 13) // message + piece header
	}
	return p.writeOK(err, msg)
}

// sendKeepAlive probes the connection. False means the loop must exit.
func (p *PeerWriter) sendKeepAlive() bool {
	_, err := p.writeConn([]byte{0, 0, 0, 0})
	if err == nil {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		p.log.Debugf("cannot write keepalive message: %s", err.Error())
	} else {
		p.log.Errorf("cannot write keepalive message: %s", err.Error())
	}
	return false
}

// countUploadBytes reports payload bytes written to the peer, if any.
func (p *PeerWriter) countUploadBytes(n int) {
	if n <= 0 {
		return
	}
	select {
	case p.messages <- BlockUploaded{Length: uint32(n)}:
	case <-p.stopC:
	}
}
