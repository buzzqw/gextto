package gextto

import (
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/qbittorrent"
)

const testV2Digest = "aa11223344556677889900aabbccddeeff00112233445566778899aabbccddee"

// A torrent with no stored release (added from a .torrent file, restored after
// a migration) gets a magnet rebuilt from the engine: a v2-only torrent must be
// named by btmh with its full digest, not by a btih nobody can resolve.
func TestTorrentMagnetFallbackNamesAV2TorrentWithBtmh(t *testing.T) {
	state := &AppState{}
	xt := "urn:btmh:1220" + testV2Digest
	magnet := torrentMagnet(state, "aa11223344556677889900aabbccddeeff001122", "Example", xt)
	if !strings.HasPrefix(magnet, "magnet:?xt="+xt+"&dn=Example") {
		t.Fatalf("v2 fallback magnet = %q, want the btmh topic", magnet)
	}
	if strings.Contains(magnet, "btih") {
		t.Fatalf("v2 fallback magnet still carries a btih topic: %q", magnet)
	}
	// Without the engine's topic (or with something that is not one) the link
	// stays the v1 form built from the hash.
	for _, xt := range []string{"", "garbage"} {
		got := torrentMagnet(state, "ABCDEF", "", xt)
		if got != "magnet:?xt=urn:btih:abcdef" {
			t.Fatalf("fallback with xt %q = %q, want the btih link", xt, got)
		}
	}
}

// Both engines report the topic that names a v2-only torrent.
func TestEnginesCarryTheV2MagnetTopic(t *testing.T) {
	gx := (&gxTorrentEngine{}).toView(gxTorrentItem{
		Hash: "AB", Name: "x", State: "seeding", MagnetXTH: "urn:btmh:1220" + testV2Digest,
	}, time.Now())
	if gx.MagnetXTH != "urn:btmh:1220"+testV2Digest {
		t.Fatalf("gx-torrent view magnet topic = %q", gx.MagnetXTH)
	}
	_, engine, _ := newFakeQBEngine(t)
	v2 := engine.toView(qbittorrent.Torrent{Hash: "aa11", Name: "x", State: "uploading", Progress: 1, InfohashV2: testV2Digest})
	if v2.MagnetXTH != "urn:btmh:1220"+testV2Digest {
		t.Fatalf("qBittorrent v2-only view magnet topic = %q", v2.MagnetXTH)
	}
	hybrid := engine.toView(qbittorrent.Torrent{Hash: "aa11", Name: "x", State: "uploading", Progress: 1,
		InfohashV1: "aa11223344556677889900aabbccddeeff001122", InfohashV2: testV2Digest})
	if hybrid.MagnetXTH != "" {
		t.Fatalf("a hybrid keeps the btih fallback, got %q", hybrid.MagnetXTH)
	}
}
