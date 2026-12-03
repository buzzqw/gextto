//go:build !linux

package utp

import "net"

// grantedSocketBuffers reports nothing where the value cannot be read back;
// the caller logs the request instead of the grant.
func grantedSocketBuffers(net.PacketConn) (rcv, snd int) { return 0, 0 }
