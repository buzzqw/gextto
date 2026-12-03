package torrent

// session_net.go (F4 IPv6): the listening sockets prefer
// dual-stack, so one port serves both IPv4 and IPv6 peers like qBittorrent.
//
// An unspecified host ("", "0.0.0.0" or "::") opens a dual-stack socket and
// falls back to IPv4 when the machine has no IPv6. A specific address binds its
// own family. IPv4-mapped peers keep their dotted-quad form in net.IP.String(),
// so the existing IP-keyed maps (connectedPeerIPs, bans) stay consistent.

import (
	"net"
	"strconv"
	"strings"

	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/utp"
)

// logSocketBuffers asks the shared UDP socket for a large datagram buffer, says
// what the system granted and reports the granted receive size in bytes (0 when
// it cannot be measured). The buffer the system gives by default (about 208 KiB
// on Linux, 64 KiB on Windows) holds a few dozen datagrams at a fast line,
// overflows within milliseconds and makes uTP slow down at every lost packet.
func logSocketBuffers(pc net.PacketConn, l logger.Logger) int {
	rcv, snd, err := utp.SetSocketBuffers(pc, utp.SocketBufferSize)
	requested := datagramBuffer(utp.SocketBufferSize)
	switch {
	case err != nil:
		l.Debugf("The uTP socket keeps the datagram buffer the system gives it: %v", err)
	case rcv == 0 && snd == 0:
		l.Infof("The uTP socket asked for %s of datagram buffer for receiving and for sending.", requested)
	case rcv < utp.SocketBufferSize/2 || snd < utp.SocketBufferSize/2:
		l.Warningf("The system gave the uTP socket %s for receiving and %s for sending, though %s were asked for: a fast line loses datagrams and slows down. On Linux, raise net.core.rmem_max and net.core.wmem_max.",
			datagramBuffer(rcv), datagramBuffer(snd), requested)
	default:
		l.Infof("The uTP socket holds %s of datagram buffer for receiving and %s for sending.", datagramBuffer(rcv), datagramBuffer(snd))
	}
	return rcv
}

// datagramBuffer writes a byte count as the person reading the log says it.
func datagramBuffer(n int) string {
	switch {
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MiB"
	case n >= 1<<10:
		return strconv.Itoa(n>>10) + " KiB"
	default:
		return strconv.Itoa(n) + " bytes"
	}
}

// listenTCPOn binds a TCP listener for the given host and port.
func listenTCPOn(host string, port int) (*net.TCPListener, error) {
	ip := net.ParseIP(host)
	switch {
	case ip != nil && ip.To4() != nil && !ip.IsUnspecified():
		return net.ListenTCP("tcp4", &net.TCPAddr{IP: ip.To4(), Port: port})
	case ip != nil && ip.To4() == nil && !ip.IsUnspecified():
		return net.ListenTCP("tcp6", &net.TCPAddr{IP: ip, Port: port})
	case ip == nil && strings.Contains(host, "%"):
		// A scoped IPv6 literal (fe80::1%eth0): net.ParseIP fails, and the zone
		// cannot go in a TCPAddr, so listen by address string.
		l, err := net.Listen("tcp6", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		return l.(*net.TCPListener), nil
	default:
		// Unspecified: prefer a dual-stack socket, fall back to IPv4-only.
		l, err := net.ListenTCP("tcp", &net.TCPAddr{Port: port})
		if err != nil {
			return net.ListenTCP("tcp4", &net.TCPAddr{Port: port})
		}
		return l, nil
	}
}

// listenUDPOn binds a UDP socket for the given host and port. The socket is
// shared by uTP and the DHT.
func listenUDPOn(host string, port int) (net.PacketConn, error) {
	ip := net.ParseIP(host)
	switch {
	case ip != nil && ip.To4() != nil && !ip.IsUnspecified():
		return net.ListenPacket("udp4", net.JoinHostPort(ip.To4().String(), strconv.Itoa(port)))
	case ip != nil && ip.To4() == nil && !ip.IsUnspecified():
		return net.ListenPacket("udp6", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	case ip == nil && strings.Contains(host, "%"):
		return net.ListenPacket("udp6", net.JoinHostPort(host, strconv.Itoa(port)))
	default:
		pc, err := net.ListenPacket("udp", net.JoinHostPort("", strconv.Itoa(port)))
		if err != nil {
			return net.ListenPacket("udp4", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
		}
		return pc, nil
	}
}

// udpProtoForAddr picks the DHT network for a bound socket: a dual-stack
// (unspecified) address maps to the family-agnostic "udp", which makes the DHT
// resolve and accept both IPv4 and IPv6 (BEP 32); a specific address stays on
// its family, so a VPN-bound or explicit address never widens.
func udpProtoForAddr(addr net.Addr) string {
	udp, ok := addr.(*net.UDPAddr)
	if !ok || udp.IP == nil {
		return "udp"
	}
	if udp.IP.To4() != nil {
		// A concrete IPv4 socket, including one bound to 0.0.0.0 after the
		// dual-stack bind fell back to IPv4 (no IPv6 on the host).
		return "udp4"
	}
	if udp.IP.IsUnspecified() {
		return "udp" // [::]: a dual-stack socket
	}
	return "udp6"
}

// udpProtoForHost picks the DHT network from a configured host string.
func udpProtoForHost(host string) string {
	ip := net.ParseIP(host)
	switch {
	case ip == nil && strings.Contains(host, "%"):
		return "udp6" // a scoped IPv6 literal (fe80::1%eth0)
	case ip == nil || ip.IsUnspecified():
		return "udp"
	case ip.To4() != nil:
		return "udp4"
	default:
		return "udp6"
	}
}
