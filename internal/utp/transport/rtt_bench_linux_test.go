//go:build linux

package transport

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// grantedReceiveBuffer is the receive buffer the kernel really set, as the
// session computes it from the same value (Linux reports twice the request).
func grantedReceiveBuffer(pc net.PacketConn) int {
	sc, ok := pc.(syscall.Conn)
	if !ok {
		return 0
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0
	}
	var v int
	if cerr := raw.Control(func(fd uintptr) {
		v, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
	}); cerr != nil {
		return 0
	}
	return v / 2
}
