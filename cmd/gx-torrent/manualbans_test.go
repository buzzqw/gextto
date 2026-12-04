package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/settings"
)

// TestManualBansFromPreferencesAndFlag: qBittorrent's banned_IPs preference
// saves the list and applies it at once, ranges included; a managed daemon
// gets the same list from -banned-ips.
func TestManualBansFromPreferencesAndFlag(t *testing.T) {
	store, err := settings.Load(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	d := newTestDaemonFullMode(t, NetworkOptions{}, store, ModeStandalone)
	srv := httptest.NewServer(d.routesQbit())
	defer srv.Close()

	body := `{"banned_IPs":"203.0.113.7\n192.0.2.10-192.0.2.20\n2001:db8::/32"}`
	resp, err := http.PostForm(srv.URL+"/api/v2/app/setPreferences", url.Values{"json": {body}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setPreferences: %d", resp.StatusCode)
	}
	for ip, want := range map[string]bool{"203.0.113.7": true, "192.0.2.15": true, "192.0.2.30": false, "2001:db8::5": true} {
		if got := d.session.IPFilterBlocks(net.ParseIP(ip)); got != want {
			t.Errorf("%s blocked=%v, want %v", ip, got, want)
		}
	}
	if got := strings.Join(d.bannedIPs(), ","); got != "203.0.113.7,192.0.2.10-192.0.2.20,2001:db8::/32" {
		t.Fatalf("saved list = %q", got)
	}

	managed := newTestDaemonWith(t, NetworkOptions{BannedIPs: "198.51.100.0/24"})
	if !managed.session.IPFilterBlocks(net.ParseIP("198.51.100.9")) {
		t.Fatal("-banned-ips was not applied to the session")
	}
}
