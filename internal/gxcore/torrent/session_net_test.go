package torrent

import (
	"net"
	"strconv"
	"testing"
	"time"
)

func ipv6LoopbackAvailable() bool {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func TestListenTCPOnUnspecifiedIsDualStack(t *testing.T) {
	l, err := listenTCPOn("0.0.0.0", 0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	if c, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 2*time.Second); err != nil {
		t.Errorf("IPv4 loopback dial failed: %v", err)
	} else {
		c.Close()
	}
	if !ipv6LoopbackAvailable() {
		t.Log("no IPv6 loopback: skipping IPv6 leg")
		return
	}
	if c, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)), 2*time.Second); err != nil {
		t.Errorf("IPv6 loopback dial failed: %v", err)
	} else {
		c.Close()
	}
}

func TestListenTCPOnSpecificAddressIsSingleStack(t *testing.T) {
	l, err := listenTCPOn("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	if ip := l.Addr().(*net.TCPAddr).IP; ip.To4() == nil {
		t.Errorf("specific IPv4 host bound %q, want IPv4", ip)
	}
}

func TestUDPProtoSelection(t *testing.T) {
	hosts := []struct{ host, want string }{
		{"", "udp"}, {"0.0.0.0", "udp"}, {"::", "udp"},
		{"127.0.0.1", "udp4"}, {"192.168.1.5", "udp4"},
		{"::1", "udp6"}, {"2001:db8::1", "udp6"}, {"fe80::1%eth0", "udp6"},
	}
	for _, c := range hosts {
		if got := udpProtoForHost(c.host); got != c.want {
			t.Errorf("udpProtoForHost(%q) = %q, want %q", c.host, got, c.want)
		}
	}
	addrs := []struct {
		addr net.Addr
		want string
	}{
		{&net.UDPAddr{}, "udp"},
		{&net.UDPAddr{IP: net.IPv4zero}, "udp4"},
		{&net.UDPAddr{IP: net.ParseIP("127.0.0.1")}, "udp4"},
		{&net.UDPAddr{IP: net.ParseIP("::1")}, "udp6"},
		{&net.UDPAddr{IP: net.IPv6zero}, "udp"},
		{&net.TCPAddr{IP: net.ParseIP("127.0.0.1")}, "udp"},
	}
	for _, c := range addrs {
		if got := udpProtoForAddr(c.addr); got != c.want {
			t.Errorf("udpProtoForAddr(%v) = %q, want %q", c.addr, got, c.want)
		}
	}
}

func TestListenUDPOnUnspecifiedIsDualStack(t *testing.T) {
	pc, err := listenUDPOn("0.0.0.0", 0)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer pc.Close()
	port := pc.LocalAddr().(*net.UDPAddr).Port

	recv := func(network, host string) {
		t.Helper()
		c, err := net.Dial(network, net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			t.Errorf("%s dial: %v", network, err)
			return
		}
		defer c.Close()
		if _, err := c.Write([]byte("ping")); err != nil {
			t.Errorf("%s write: %v", network, err)
			return
		}
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		if _, _, err := pc.ReadFrom(buf); err != nil {
			t.Errorf("%s not received on the shared socket: %v", network, err)
		}
	}

	recv("udp4", "127.0.0.1")
	if ipv6LoopbackAvailable() {
		recv("udp6", "::1")
	} else {
		t.Log("no IPv6 loopback: skipping IPv6 leg")
	}
}

// TestDatagramBufferIsSaidInWords covers the sizes the socket-buffer log line
// prints: the units a person says, with one decimal for megabytes.
func TestDatagramBufferIsSaidInWords(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{4 << 20, "4.0 MiB"},
		{208 << 10, "208 KiB"},
		{64 << 10, "64 KiB"},
		{900, "900 bytes"},
	}
	for _, c := range cases {
		if got := datagramBuffer(c.n); got != c.want {
			t.Errorf("datagramBuffer(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}
