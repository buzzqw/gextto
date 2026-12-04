package blocklist

import (
	"net"
	"strings"
	"testing"
)

// TestManualBansSurviveAReload: the operator's own bans take single
// addresses, CIDR blocks and ranges, report what they cannot read, and stay
// in force when the loaded list is reloaded.
func TestManualBansSurviveAReload(t *testing.T) {
	b := New()
	n, invalid := b.SetManual([]string{"203.0.113.7", "198.51.100.0/24", "192.0.2.10-192.0.2.20", "2001:db8::1", "2001:db8:1::/48", "", "# note", "not an address"})
	if n != 5 || len(invalid) != 1 || invalid[0] != "not an address" {
		t.Fatalf("installed %d, invalid %q", n, invalid)
	}
	if _, err := b.Reload(strings.NewReader("10.0.0.0/8\n")); err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{
		"203.0.113.7": true, "203.0.113.8": false, "198.51.100.200": true, "192.0.2.15": true,
		"192.0.2.21": false, "2001:db8::1": true, "2001:db8::2": false, "2001:db8:1::99": true, "10.1.1.1": true,
	} {
		if got := b.Blocked(net.ParseIP(ip)); got != want {
			t.Errorf("%s blocked=%v, want %v", ip, got, want)
		}
	}
	if n, _ := b.SetManual(nil); n != 0 || b.Blocked(net.ParseIP("203.0.113.7")) {
		t.Fatal("clearing the manual bans left one in force")
	}
	if b.Len() != 1 {
		t.Fatalf("the loaded list changed: %d rules", b.Len())
	}
}
