package utp

import (
	"errors"
	"net"
	"runtime"
	"testing"
)

// TestSetSocketBuffersAsksTheKernel covers the socket buffer the system gives
// by default: the call must never fail the transfer, and on Linux it reports
// the size the kernel really granted (net.core.rmem_max caps it).
func TestSetSocketBuffersAsksTheKernel(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	rcv, snd, err := SetSocketBuffers(pc, SocketBufferSize)
	if err != nil {
		t.Fatalf("SetSocketBuffers: %v", err)
	}
	if runtime.GOOS != "linux" {
		return // the value is read back on Linux only
	}
	if rcv <= 0 || snd <= 0 {
		t.Fatalf("granted buffers = %d/%d, want both above zero on Linux", rcv, snd)
	}
	// The kernel halves nothing: what it reports is what a transfer can hold,
	// so the request is either met or reduced by the system limit.
	if rcv > SocketBufferSize {
		t.Fatalf("granted receive buffer = %d, above the %d requested", rcv, SocketBufferSize)
	}
}

// TestSetSocketBuffersWithoutControl checks the fallback: a PacketConn that
// cannot resize (a wrapper) is reported, and the caller keeps the defaults.
func TestSetSocketBuffersWithoutControl(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, _, err := SetSocketBuffers(wrappedPC{pc}, SocketBufferSize); !errors.Is(err, ErrNoBufferControl) {
		t.Fatalf("err = %v, want ErrNoBufferControl", err)
	}
}

// wrappedPC hides the extra methods of a PacketConn, as a wrapper does.
type wrappedPC struct{ net.PacketConn }
