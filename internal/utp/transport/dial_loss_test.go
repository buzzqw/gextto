package transport

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

// A lost handshake packet must be retried at the RTO the connection started
// with. Before the handshake there is no established peer to be patient with
// and no congestion to relieve, so the loss-driven backoff has nothing to say:
// applying it anyway turned one lost SYN into a nine-second dial and four into
// a dial that never finished, which is how a healthy loopback handshake timed
// out under load.
func TestAnUnansweredSynKeepsTheInitialRTO(t *testing.T) {
	adaptiveRTO.Store(true)
	defer adaptiveRTO.Store(true)

	s := testSocket(t)
	c := s.newConn(&net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 51413})
	defer c.packetReadTimeoutTimer.Stop()
	if c.rtoBackoff != 1 {
		t.Fatalf("a fresh connection starts at backoff %d, want 1", c.rtoBackoff)
	}

	c.noteRTOTimeout()
	c.noteRTOTimeout()
	if c.rtoBackoff != 1 {
		t.Fatalf("an unanswered SYN backed off to %d before the handshake", c.rtoBackoff)
	}

	c.synAcked = true
	c.noteRTOTimeout()
	if c.rtoBackoff != 2 {
		t.Fatalf("after the handshake a timeout must double the backoff, got %d", c.rtoBackoff)
	}
}

// dropWritesPacketConn loses the first writes, like a socket whose send buffer
// was full or a datagram lost on the way.
type dropWritesPacketConn struct {
	net.PacketConn
	mu   sync.Mutex
	drop int
}

func (d *dropWritesPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	d.mu.Lock()
	if d.drop > 0 {
		d.drop--
		d.mu.Unlock()
		return len(p), nil
	}
	d.mu.Unlock()
	return d.PacketConn.WriteTo(p, addr)
}

// A dial whose first packets are lost still completes: the SYN is
// retransmitted, so a lossy path delays a connection instead of losing it.
func TestDialSurvivesLostSyns(t *testing.T) {
	const lost = 4
	server := testSocket(t)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewSocketFromPacketConn(&dropWritesPacketConn{PacketConn: pc, drop: lost})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })
	// A 10 ms path keeps the retransmissions at tens of milliseconds, so the
	// test measures the retries and not a real initial RTT of 400 ms.
	client.SetInitialLatencyEstimator(func(string) (time.Duration, bool) {
		return 10 * time.Millisecond, true
	})

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := server.Accept(); err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := client.DialContext(ctx, "udp", server.Addr().String())
	if err != nil {
		t.Fatalf("dial after %d lost SYNs: %v", lost, err)
	}
	_ = conn.Close()
	select {
	case c := <-accepted:
		_ = c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never accepted the connection")
	}
}
