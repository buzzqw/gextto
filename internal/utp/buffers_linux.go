//go:build linux

package utp

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// grantedSocketBuffers reads back the buffer sizes the kernel really set.
// Linux doubles the value a program asks for, as the kernel's accounting, so
// half of what getsockopt returns is reported here, in the same unit as the
// request.
func grantedSocketBuffers(pc net.PacketConn) (rcv, snd int) {
	sc, ok := pc.(syscall.Conn)
	if !ok {
		return 0, 0
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0, 0
	}
	var rv, sv int
	cerr := raw.Control(func(fd uintptr) {
		rv, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
		sv, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF)
	})
	if cerr != nil {
		return 0, 0
	}
	return rv / 2, sv / 2
}
