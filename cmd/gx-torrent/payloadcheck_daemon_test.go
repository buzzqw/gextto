package main

import (
	"crypto/sha1"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// makeFileTorrent builds a one-file .torrent whose file has the given name.
func makeFileTorrent(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	sum := sha1.Sum(content)
	return bencode(map[string]any{
		"info": map[string]any{
			"name":         name,
			"length":       len(content),
			"piece length": 16384,
			"pieces":       sum[:],
		},
	})
}

// TestPayloadCheckHoldsAFakeDownload: a torrent whose file is a program
// dressed as a video is added paused, with the reasons recorded, and the page
// offers the way out.
func TestPayloadCheckHoldsAFakeDownload(t *testing.T) {
	d := newTestDaemonFullMode(t, NetworkOptions{PortBegin: 42100, PortEnd: 42200, Encryption: 1, PEX: true}, nil, ModeStandalone)
	body := make([]byte, 200)
	hash, _, err := d.add(addRequest{
		TorrentData: makeFileTorrent(t, "Serie.S01E02.1080p.mkv.exe", body),
		Destination: t.TempDir(), SeedRatio: -1, SeedDays: -1,
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	info, ok := findInfo(d, hash)
	if !ok {
		t.Fatal("the fake torrent is not in the list")
	}
	if !info.PayloadHeld || len(info.Suspicious) == 0 {
		t.Fatalf("payload held = %v, reasons = %v, want held with reasons", info.PayloadHeld, info.Suspicious)
	}

	server := httptest.NewServer(d.routes())
	defer server.Close()
	resp, err := http.Get(server.URL + "/ui/detail?hash=" + hash + "&tab=general")
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "Download anyway") {
		t.Fatal("the page does not offer to download it anyway")
	}

	if ok, msg := uiPost(t, server, "/ui/action", url.Values{"hash": {hash}, "op": {"payload-anyway"}}); !ok {
		t.Fatalf("download anyway failed: %s", msg)
	}
	info, ok = findInfo(d, hash)
	if !ok {
		t.Fatal("the torrent disappeared")
	}
	if info.PayloadHeld || len(info.Suspicious) != 0 {
		t.Fatalf("after the decision held = %v, reasons = %v, want free", info.PayloadHeld, info.Suspicious)
	}
}

// TestPayloadCheckLeavesARealTorrentRunning: an ordinary torrent is not held
// and carries no reasons.
func TestPayloadCheckLeavesARealTorrentRunning(t *testing.T) {
	d := newTestDaemonFullMode(t, NetworkOptions{PortBegin: 42200, PortEnd: 42300, Encryption: 1, PEX: true}, nil, ModeStandalone)
	hash, _, err := d.add(addRequest{
		TorrentData: makeFileTorrent(t, "Serie.2x05.Il.Titolo.ITA.1080p.WEB-DL.mkv", make([]byte, 200)),
		Destination: t.TempDir(), SeedRatio: -1, SeedDays: -1,
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	info, ok := findInfo(d, hash)
	if !ok {
		t.Fatal("the torrent is not in the list")
	}
	if info.PayloadHeld || len(info.Suspicious) != 0 {
		t.Fatalf("an ordinary torrent was held (%v) or marked (%v)", info.PayloadHeld, info.Suspicious)
	}
}
