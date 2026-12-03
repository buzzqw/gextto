package transport

// BenchmarkTransferRTT measures one uTP transfer on a path with a real
// round-trip time, which the loopback benchmarks cannot: a datagram wrapper
// holds every packet for a fixed one-way delay, so the receive window, the
// packet count in flight and the socket buffer become the limits instead of the
// CPU. This is the harness for the window and buffer work: at 20 ms one way
// (40 ms RTT) the throughput of one connection is window/RTT, and a 1 MiB
// window cannot pass about 26 MB/s however fast the machine is.
//
//	go test ./internal/utp/transport/ -run '^$' -bench BenchmarkTransferRTT -benchtime 3s
//
// The datagram buffer is asked for and read back as the session does it, so the
// window follows the machine (GX_UTP_BENCH_WINDOW pins it to compare). On Linux
// net.core.rmem_max must be above 1 MiB or the window stays at its 1 MiB floor.

import (
	"container/heap"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// timedPacket is one datagram waiting for its delivery time.
type timedPacket struct {
	data []byte
	addr net.Addr
	at   time.Time
	seq  uint64
}

// packetQueue is a min-heap by delivery time, FIFO among equal times.
type packetQueue []timedPacket

func (q packetQueue) Len() int { return len(q) }
func (q packetQueue) Less(i, j int) bool {
	if q[i].at.Equal(q[j].at) {
		return q[i].seq < q[j].seq
	}
	return q[i].at.Before(q[j].at)
}
func (q packetQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *packetQueue) Push(x any)   { *q = append(*q, x.(timedPacket)) }
func (q *packetQueue) Pop() any {
	old := *q
	p := old[len(old)-1]
	*q = old[:len(old)-1]
	return p
}

// delayedPacketConn delays every datagram it writes by delay, so two of them
// facing each other emulate a path with a real RTT. Reads go straight through.
type delayedPacketConn struct {
	inner net.PacketConn
	delay time.Duration

	mu   sync.Mutex
	q    packetQueue
	seq  uint64
	wake chan struct{}
	done chan struct{}
	once sync.Once
}

func newDelayedPacketConn(inner net.PacketConn, delay time.Duration) *delayedPacketConn {
	d := &delayedPacketConn{inner: inner, delay: delay, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go d.dispatch()
	return d
}

func (d *delayedPacketConn) dispatch() {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		d.mu.Lock()
		if len(d.q) == 0 {
			d.mu.Unlock()
			select {
			case <-d.wake:
				continue
			case <-d.done:
				return
			}
		}
		next := d.q[0].at
		wait := time.Until(next)
		if wait <= 0 {
			p := heap.Pop(&d.q).(timedPacket)
			d.mu.Unlock()
			_, _ = d.inner.WriteTo(p.data, p.addr)
			continue
		}
		d.mu.Unlock()
		timer.Reset(wait)
		select {
		case <-timer.C:
		case <-d.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-d.done:
			return
		}
	}
}

func (d *delayedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	data := make([]byte, len(p))
	copy(data, p)
	d.mu.Lock()
	d.seq++
	heap.Push(&d.q, timedPacket{data: data, addr: addr, at: time.Now().Add(d.delay), seq: d.seq})
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (d *delayedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	return d.inner.ReadFrom(p)
}

func (d *delayedPacketConn) Close() error {
	d.once.Do(func() { close(d.done) })
	return d.inner.Close()
}

func (d *delayedPacketConn) LocalAddr() net.Addr { return d.inner.LocalAddr() }

func (d *delayedPacketConn) SetDeadline(t time.Time) error { return d.inner.SetDeadline(t) }

func (d *delayedPacketConn) SetReadDeadline(t time.Time) error { return d.inner.SetReadDeadline(t) }

func (d *delayedPacketConn) SetWriteDeadline(t time.Time) error { return d.inner.SetWriteDeadline(t) }

// benchReceiveWindow is the window the harness advertises: the datagram buffer
// the kernel granted, unless GX_UTP_BENCH_WINDOW pins it, which is how the
// window's own effect is measured with everything else unchanged.
func benchReceiveWindow(pc net.PacketConn) int {
	if v := os.Getenv("GX_UTP_BENCH_WINDOW"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return grantedReceiveBuffer(pc)
}

func BenchmarkTransferRTT(b *testing.B) {
	for _, rtt := range []time.Duration{0, 20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond} {
		b.Run(fmt.Sprintf("rtt=%s", rtt), func(b *testing.B) {
			rtt := rtt
			benchmarkTransferRTT(b, rtt/2)
		})
	}
}

// benchmarkTransferRTT streams blocks from one socket to the other as a
// download does: the writer never waits, the reader counts the blocks.
func benchmarkTransferRTT(b *testing.B, oneWay time.Duration) {
	serverInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	clientInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	// Ask for the datagram buffer and advertise the window from it, exactly as
	// the session does: without the buffer the kernel drops the burst a big
	// window allows, and the transfer measures loss recovery, not the window.
	for _, pc := range []net.PacketConn{serverInner, clientInner} {
		if udp, ok := pc.(*net.UDPConn); ok {
			_ = udp.SetReadBuffer(4 << 20)
			_ = udp.SetWriteBuffer(4 << 20)
		}
	}
	server, err := NewSocketFromPacketConn(newDelayedPacketConn(serverInner, oneWay))
	if err != nil {
		b.Fatal(err)
	}
	defer server.CloseNow()
	client, err := NewSocketFromPacketConn(newDelayedPacketConn(clientInner, oneWay))
	if err != nil {
		b.Fatal(err)
	}
	defer client.CloseNow()
	server.SetReceiveWindow(benchReceiveWindow(serverInner))
	client.SetReceiveWindow(benchReceiveWindow(clientInner))

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := server.Accept(); err == nil {
			accepted <- c
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := client.DialContext(ctx, "udp", server.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	var srv net.Conn
	select {
	case srv = <-accepted:
	case <-ctx.Done():
		b.Fatal("accept timed out")
	}
	defer srv.Close()

	const block = 16 << 10
	send := make([]byte, block)
	recv := make([]byte, block)

	stop := make(chan struct{})
	defer close(stop)
	var writeErr atomic.Value
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := conn.Write(send); err != nil {
				writeErr.Store(err)
				return
			}
		}
	}()

	b.SetBytes(block)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// A stalled transfer is the failure this harness exists to show: stop
		// the iteration with the writer's own error instead of waiting for the
		// connection's two-minute packet timeout.
		_ = srv.SetReadDeadline(time.Now().Add(15 * time.Second))
		if _, err := io.ReadFull(srv, recv); err != nil {
			if e, ok := writeErr.Load().(error); ok {
				b.Fatalf("read: %v (writer stopped with: %v)", err, e)
			}
			b.Fatalf("read: %v", err)
		}
	}
}
