package transport

import (
	"net"
	"testing"
	"time"
)

// TestDelayedPacketConnCarriesDatagrams is the harness check: the wrapper must
// deliver datagrams, in order, after the delay, and let a plain UDP exchange
// through.
func TestDelayedPacketConnCarriesDatagrams(t *testing.T) {
	aInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := newDelayedPacketConn(aInner, 2*time.Millisecond)
	b := newDelayedPacketConn(bInner, 2*time.Millisecond)
	defer a.Close()
	defer b.Close()

	start := time.Now()
	for i := 0; i < 10; i++ {
		msg := []byte{byte(i)}
		if _, err := a.WriteTo(msg, b.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		n, _, err := b.ReadFrom(buf)
		if err != nil {
			t.Fatalf("datagram %d: %v", i, err)
		}
		if n != 1 || buf[0] != byte(i) {
			t.Fatalf("datagram %d: got %v", i, buf[:n])
		}
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("10 datagrams in %s: the delay is not applied", elapsed)
	}
}

// TestDelayedPacketConnUTPTransfer is the same through a uTP connection: if
// this stalls, the harness is at fault and not the transfer.
func TestDelayedPacketConnUTPTransfer(t *testing.T) {
	serverInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	clientInner, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewSocketFromPacketConn(newDelayedPacketConn(serverInner, 5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer server.CloseNow()
	client, err := NewSocketFromPacketConn(newDelayedPacketConn(clientInner, 5*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := server.Accept(); err == nil {
			accepted <- c
		}
	}()
	conn, err := client.DialContext(t.Context(), "udp", server.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	var srv net.Conn
	select {
	case srv = <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("accept timed out")
	}
	defer srv.Close()

	payload := make([]byte, 32<<10)
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = srv.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := readFull(srv, payload); err != nil {
		t.Fatalf("read: %v", err)
	}
}

func readFull(c net.Conn, p []byte) (int, error) {
	read := 0
	for read < len(p) {
		n, err := c.Read(p[read:])
		if err != nil {
			return read, err
		}
		read += n
	}
	return read, nil
}
