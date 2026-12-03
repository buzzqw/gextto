//go:build !linux

package transport

import "net"

// grantedReceiveBuffer is unknown where it cannot be read back.
func grantedReceiveBuffer(net.PacketConn) int { return 0 }
