package utp

import (
	"errors"
	"net"
)

// SocketBufferSize is the datagram buffer asked of the system on the shared
// UDP socket. The default the system gives (about 208 KiB on Linux, 64 KiB on
// Windows) holds a few dozen packets at a fast line and overflows in a few
// milliseconds, and uTP reads every lost datagram as congestion: asking for
// 4 MiB is what turned a uTP transfer from a crawl into line speed on a fast
// path in gx-torrent's own measurement. Linux grants no more than
// net.core.rmem_max and net.core.wmem_max, so the caller logs what it got.
const SocketBufferSize = 4 << 20

// bufferSetter is the part of net.UDPConn that resizes the kernel buffers.
type bufferSetter interface {
	SetReadBuffer(bytes int) error
	SetWriteBuffer(bytes int) error
}

// ErrNoBufferControl reports a PacketConn that cannot resize its buffers (a
// wrapper, or an in-memory connection in a test): the transfer still works
// with the system's defaults.
var ErrNoBufferControl = errors.New("the socket does not expose its buffers")

// SetSocketBuffers asks pc for size bytes of receive and send buffer and
// returns what the system granted, in bytes. A granted size of 0 means the
// value could not be read back on this platform; the request is still made.
func SetSocketBuffers(pc net.PacketConn, size int) (rcv, snd int, err error) {
	s, ok := pc.(bufferSetter)
	if !ok {
		return 0, 0, ErrNoBufferControl
	}
	if err = s.SetReadBuffer(size); err != nil {
		return 0, 0, err
	}
	if err = s.SetWriteBuffer(size); err != nil {
		return 0, 0, err
	}
	rcv, snd = grantedSocketBuffers(pc)
	return rcv, snd, nil
}
