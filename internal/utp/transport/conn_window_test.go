package transport

import (
	"testing"
)

// TestMaxInFlightFollowsThePeerWindow locks the send-side window: the packets
// in flight follow the window the peer advertises, so a 4 MiB window is not
// capped by the 256-packet ceiling of a 1 MiB one, and the ceiling holds a peer
// that claims a window it does not have.
func TestMaxInFlightFollowsThePeerWindow(t *testing.T) {
	c := &Conn{}
	c.peerWndSize = 1 << 20
	oneMiB := c.maxInFlight()
	if want := 1<<20/maxPayloadSize + 8; oneMiB != want {
		t.Fatalf("maxInFlight(1 MiB) = %d, want %d", oneMiB, want)
	}
	// 1 MiB of payload in 256 packets would be a 4 KiB packet.
	if oneMiB <= 256 {
		t.Fatalf("maxInFlight(1 MiB) = %d, still under the old 256-packet ceiling", oneMiB)
	}
	c.peerWndSize = 4 << 20
	fourMiB := c.maxInFlight()
	if fourMiB <= oneMiB {
		t.Fatalf("maxInFlight(4 MiB) = %d, not above maxInFlight(1 MiB) = %d", fourMiB, oneMiB)
	}
	if fourMiB > maxUnackedSends {
		t.Fatalf("maxInFlight(4 MiB) = %d, above the %d ceiling", fourMiB, maxUnackedSends)
	}
	c.peerWndSize = ^uint32(0)
	if got := c.maxInFlight(); got != maxUnackedSends {
		t.Fatalf("maxInFlight(huge window) = %d, want the %d ceiling", got, maxUnackedSends)
	}
}

// TestSelectiveAckStaysWithinOneByte covers the trap a bigger window opens: the
// selective-ACK length is one byte on the wire, so a block past 255 bytes would
// wrap and the peer would read it as data and drop the connection.
func TestSelectiveAckStaysWithinOneByte(t *testing.T) {
	c := &Conn{inbound: make([]recv, 3000, 3000)}
	for i := range c.inbound {
		c.inbound[i].seen = true
	}
	ack := c.selectiveAck()
	if len(ack) > maxSelectiveAck {
		t.Fatalf("selective ACK is %d bytes, above the %d limit", len(ack), maxSelectiveAck)
	}
	if len(ack) > 255-2 {
		t.Fatalf("selective ACK is %d bytes, too long for the length byte", len(ack))
	}
	if len(ack)%4 != 0 {
		t.Fatalf("selective ACK is %d bytes, not a multiple of four", len(ack))
	}
	if len(ack) == 0 {
		t.Fatal("selective ACK is empty with 2999 out-of-order packets")
	}
	// The header that carries it must fit the codec's buffer.
	h := header{Extensions: []extensionField{{Type: extensionTypeSelectiveAck, Bytes: ack}}}
	if n := h.Marshal(make([]byte, maxHeaderSize)); n > maxHeaderSize {
		t.Fatalf("header with a %d-byte ACK is %d bytes, above the %d buffer", len(ack), n, maxHeaderSize)
	}
}
