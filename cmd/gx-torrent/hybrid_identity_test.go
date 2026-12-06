package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeHybridTorrent writes a payload and returns a hybrid .torrent (the v1
// fields plus the BEP 52 meta version and file tree), its v1 hash and its
// v2-only magnet. The payload fits one piece, so no piece layers are needed:
// BEP 52 asks for them from the second piece of a file on.
func makeHybridTorrent(t *testing.T, dir, name string, size int) ([]byte, string, string) {
	t.Helper()
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	const pieceLength = 16384
	var pieces []byte
	for offset := 0; offset < size; offset += pieceLength {
		end := min(offset+pieceLength, size)
		sum := sha1.Sum(payload[offset:end])
		pieces = append(pieces, sum[:]...)
	}
	info := map[string]any{
		"name":         name,
		"length":       size,
		"piece length": pieceLength,
		"pieces":       pieces,
		"meta version": 2,
		"file tree": map[string]any{
			name: map[string]any{"": map[string]any{"length": size}},
		},
	}
	raw := bencode(info)
	v1 := sha1.Sum(raw)
	v2 := sha256.Sum256(raw)
	magnet := "magnet:?xt=urn:btmh:1220" + hex.EncodeToString(v2[:]) + "&dn=" + name
	return bencode(map[string]any{"info": info}), hex.EncodeToString(v1[:]), magnet
}

// TestMagnetFollowsTheTorrentVersion: the link a client copies must name the
// torrent. The 20-byte identity of a v2 torrent is the truncated SHA-256 used
// on the wire: a btih magnet built from it names no torrent, so the copied and
// exported links carry btmh with the full digest. A hybrid lists both topics,
// v1 first, and a v1 torrent keeps btih.
func TestMagnetFollowsTheTorrentVersion(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()

	// v1: btih with the info hash.
	v1Data, v1Hash := makeTorrentWithHash(t, src, "v1.bin", 100)
	if _, _, err := d.add(addRequest{TorrentData: v1Data, Destination: src, SeedRatio: -1, SeedDays: -1}); err != nil {
		t.Fatalf("v1 add: %v", err)
	}
	if view, ok := findInfo(d, v1Hash); !ok || view.MagnetXTH != "urn:btih:"+v1Hash {
		t.Fatalf("v1 xt = %q, want btih %s", view.MagnetXTH, v1Hash)
	}
	v1Torrent, _ := d.findLocked(v1Hash)
	if link, err := v1Torrent.Magnet(); err != nil || !strings.HasPrefix(link, "magnet:?xt=urn:btih:"+v1Hash) {
		t.Fatalf("v1 magnet = %q, %v", link, err)
	}

	// hybrid: both topics, v1 first.
	hybridData, hybridV1, _ := makeHybridTorrent(t, src, "hybrid.bin", 100)
	if _, _, err := d.add(addRequest{TorrentData: hybridData, Destination: src, SeedRatio: -1, SeedDays: -1}); err != nil {
		t.Fatalf("hybrid add: %v", err)
	}
	if view, ok := findInfo(d, hybridV1); !ok || view.MagnetXTH != "urn:btih:"+hybridV1 {
		t.Fatalf("hybrid xt = %q, want btih %s", view.MagnetXTH, hybridV1)
	}
	hybridTorrent, _ := d.findLocked(hybridV1)
	if link, err := hybridTorrent.Magnet(); err != nil ||
		!strings.HasPrefix(link, "magnet:?xt=urn:btih:"+hybridV1) || !strings.Contains(link, "&xt=urn:btmh:1220") {
		t.Fatalf("hybrid magnet = %q, %v", link, err)
	}

	// v2-only: btmh with the full digest, never the truncated btih.
	v2Data := makeV2TorrentMulti(t, []v2FileSpec{{name: "a.bin", data: v2Payload(1000, 1)}}, v2BlockSize)
	digest := strings.TrimPrefix(v2MagnetFromTorrent(t, v2Data), "magnet:?xt=urn:btmh:1220")
	if len(digest) != 64 {
		t.Fatalf("v2 digest = %q", digest)
	}
	hash, _, err := d.add(addRequest{TorrentData: v2Data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatalf("v2 add: %v", err)
	}
	if strings.EqualFold(hash, digest) {
		t.Fatal("the v2 identity must be the truncated digest, not the full one")
	}
	view, ok := findInfo(d, hash)
	v2Torrent, _ := d.findLocked(hash)
	if !ok || view.MagnetXTH != "urn:btmh:1220"+digest {
		t.Fatalf("v2 xt = %q, want btmh %s", view.MagnetXTH, digest)
	}
	if link, err := v2Torrent.Magnet(); err != nil || !strings.HasPrefix(link, "magnet:?xt=urn:btmh:1220"+digest) {
		t.Fatalf("v2 magnet = %q, %v", link, err)
	}
	// The compatible API exports the same link.
	exported := qbitView(view).MagnetURI
	if !strings.HasPrefix(exported, "magnet:?xt=urn:btmh:1220"+digest) {
		t.Fatalf("magnet_uri = %q, want the btmh link", exported)
	}
}

// TestHybridAddedByV1ThenByV2IsOneTorrent: a hybrid added by its .torrent (the
// v1 identity) must not be added again by a magnet that carries only the v2
// half. Without the other half in the lookup index the daemon saw two different
// keys and kept two entries over the same files.
func TestHybridAddedByV1ThenByV2IsOneTorrent(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	data, v1, v2Magnet := makeHybridTorrent(t, src, "hybrid.bin", 100)

	hash, existing, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil || existing {
		t.Fatalf("first add: %v existing=%v", err, existing)
	}
	if !strings.EqualFold(hash, v1) {
		t.Fatalf("first add hash = %s, want the v1 half %s", hash, v1)
	}

	hash, existing, err = d.add(addRequest{Magnet: v2Magnet, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatalf("v2 add: %v", err)
	}
	if !existing {
		t.Fatalf("the v2 half of a hybrid already present must be refused as existing, got %s", hash)
	}
	if !strings.EqualFold(hash, v1) {
		t.Fatalf("the refused add must name the torrent already present (%s), got %s", v1, hash)
	}
	if n := len(d.session.ListTorrents()); n != 1 {
		t.Fatalf("torrents = %d, want 1", n)
	}
	if _, ok := findInfo(d, v1); !ok {
		t.Fatal("the torrent must stay lookup-able by its v1 hash")
	}
}

// TestHybridAddedByV2ThenByV1IsOneTorrent is the other order: a v2-only magnet
// arrives first (no metadata yet, so only the v2 identity is known), then the
// .torrent carries the v1 half too. The .torrent's own metadata names both
// halves, so the second add is still recognised as the same payload.
func TestHybridAddedByV2ThenByV1IsOneTorrent(t *testing.T) {
	d := newTestDaemon(t)
	src := t.TempDir()
	data, v1, v2Magnet := makeHybridTorrent(t, src, "hybrid.bin", 100)

	if _, existing, err := d.add(addRequest{Magnet: v2Magnet, Destination: src, SeedRatio: -1, SeedDays: -1}); err != nil || existing {
		t.Fatalf("v2 add: %v existing=%v", err, existing)
	}
	_, existing, err := d.add(addRequest{TorrentData: data, Destination: src, SeedRatio: -1, SeedDays: -1})
	if err != nil {
		t.Fatalf("v1 add: %v", err)
	}
	if !existing {
		t.Fatalf("the v1 half of a hybrid already added by its v2 half must be refused as existing (v1 %s)", v1)
	}
	if n := len(d.session.ListTorrents()); n != 1 {
		t.Fatalf("torrents = %d, want 1", n)
	}
}
