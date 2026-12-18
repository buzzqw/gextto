package torrent

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerconn"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/zeebo/bencode"
)

const lostFilesPiece = 16 << 10

// lostFilesContent is one file of two whole pieces, distinct per file.
func lostFilesContent(seed byte) []byte {
	data := make([]byte, 2*lostFilesPiece)
	for i := range data {
		data[i] = seed + byte(i%251)
	}
	return data
}

// lostFilesSession adds a two-file torrent (each file exactly two pieces) and
// writes the files the test asks for, then starts it and waits for the given
// status. priorities, when set, is the session's file selection.
func lostFilesSession(t *testing.T, write []bool, priorities []int, want Status) (*Torrent, []string) {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig
	cfg.Database = filepath.Join(dir, "session.db")
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.PartsDir = filepath.Join(dir, "parts")
	cfg.ListenPort = 0
	cfg.DHTEnabled = false
	cfg.RPCEnabled = false
	cfg.ResumeOnStartup = false
	if priorities != nil {
		cfg.FilePriorities = func(string) []int { return priorities }
	}
	s, err := NewSession(cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	contents := [][]byte{lostFilesContent(1), lostFilesContent(101)}
	var hashes []byte
	for _, c := range contents {
		for off := 0; off < len(c); off += lostFilesPiece {
			sum := sha1.Sum(c[off : off+lostFilesPiece])
			hashes = append(hashes, sum[:]...)
		}
	}
	raw, err := bencode.EncodeBytes(map[string]interface{}{
		"name":         "Pack",
		"piece length": int64(lostFilesPiece),
		"pieces":       string(hashes),
		"files": []interface{}{
			map[string]interface{}{"length": int64(len(contents[0])), "path": []string{"E01.mkv"}},
			map[string]interface{}{"length": int64(len(contents[1])), "path": []string{"E02.mkv"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mi, err := metainfo.NewBytes(raw, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	tt, err := s.AddTorrent(bytes.NewReader(mi), &AddTorrentOptions{ID: "lostfiles", Stopped: true})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}
	root := filepath.Join(cfg.DataDir, "lostfiles")
	paths := make([]string, len(contents))
	for i, f := range tt.torrent.info().Files {
		paths[i] = filepath.Join(root, filepath.FromSlash(f.Path))
		if !write[i] {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(paths[i]), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths[i], contents[i], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := tt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitLostFilesStatus(t, tt, want)
	return tt, paths
}

func waitLostFilesStatus(t *testing.T, tt *Torrent, want Status) Stats {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := tt.Stats()
		if st.Status == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %v (error %v), want %v", st.Status, st.Error, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// runUploadReadFailure runs the handler on the torrent's own run loop, as a
// failed upload read does.
func runUploadReadFailure(t *testing.T, tt *Torrent) {
	t.Helper()
	done := make(chan struct{})
	select {
	case tt.torrent.commandC <- func() { tt.torrent.handleUploadReadFailure(); close(done) }:
	case <-time.After(5 * time.Second):
		t.Fatal("the run loop did not take the command")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not run")
	}
}

// TestLostFileWhileSeedingDropsOnlyItsPieces: one episode of a seeding pack is
// deleted. Its two pieces leave the bitfield (they are downloaded again), the
// other episode keeps its pieces, and the torrent stays running.
func TestLostFileWhileSeedingDropsOnlyItsPieces(t *testing.T) {
	tt, paths := lostFilesSession(t, []bool{true, true}, nil, Seeding)
	if have := tt.Stats().Pieces.Have; have != 4 {
		t.Fatalf("pieces before = %d, want 4", have)
	}
	if err := os.Remove(paths[1]); err != nil {
		t.Fatal(err)
	}
	runUploadReadFailure(t, tt)
	st := tt.Stats()
	if st.Pieces.Have != 2 {
		t.Fatalf("pieces after = %d, want 2 (the deleted episode's two dropped)", st.Pieces.Have)
	}
	if st.Status != Downloading {
		t.Fatalf("status = %v, want Downloading (the lost pieces are wanted again)", st.Status)
	}
	tt.torrent.mBitfield.RLock()
	keepsFirst := tt.torrent.bitfield.Test(0) && tt.torrent.bitfield.Test(1)
	dropsSecond := !tt.torrent.bitfield.Test(2) && !tt.torrent.bitfield.Test(3)
	tt.torrent.mBitfield.RUnlock()
	if !keepsFirst || !dropsSecond {
		t.Fatal("the wrong pieces were dropped")
	}
	// A second failure with nothing new missing changes nothing.
	runUploadReadFailure(t, tt)
	if have := tt.Stats().Pieces.Have; have != 2 {
		t.Fatalf("pieces after a second look = %d, want 2", have)
	}
}

// TestEveryFileLostWhileSeedingHoldsTheTorrent: the whole pack is gone. The
// torrent stops with "files missing" and waits for the files, instead of
// offering nothing or downloading everything again.
func TestEveryFileLostWhileSeedingHoldsTheTorrent(t *testing.T) {
	tt, paths := lostFilesSession(t, []bool{true, true}, nil, Seeding)
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	runUploadReadFailure(t, tt)
	st := waitLostFilesStatus(t, tt, Stopped)
	var missing filesMissingError
	if !errors.As(st.Error, &missing) {
		t.Fatalf("stop error = %v, want files missing", st.Error)
	}
	tt.torrent.commandC <- tt.torrent.clearStorageHold
}

// TestSkippedFileIsNotALostFile: an episode the person chose not to download
// is not on disk by design. A failed read must not revoke anything for it, and
// the episode that is there keeps seeding.
func TestSkippedFileIsNotALostFile(t *testing.T) {
	tt, _ := lostFilesSession(t, []bool{true, false}, []int{1, 0}, Seeding)
	before := tt.Stats().Pieces.Have
	runUploadReadFailure(t, tt)
	st := tt.Stats()
	if st.Pieces.Have != before || st.Status != Seeding {
		t.Fatalf("pieces %d→%d, status %v: a skipped file was treated as lost", before, st.Pieces.Have, st.Status)
	}
}

// wirePeer is a running peer over loopback TCP plus the far end of the
// socket, to read what the peer writes.
func wirePeer(t *testing.T) (*peer.Peer, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far := <-accepted
	pe := peer.New(conn, &peerconn.WireStats{}, 0, [20]byte{9}, [8]byte{}, 0, time.Minute, time.Minute, 1, 1<<20, nil, nil)
	go pe.Conn.Run()
	go func() {
		for range pe.Conn.Messages() {
		}
	}()
	t.Cleanup(func() { pe.Conn.Close(); far.Close() })
	return pe, far
}

// readExtensionFrames reads frames from the far end until want extension
// messages (id 20) arrived, returning their payloads (extended id first).
func readExtensionFrames(t *testing.T, far net.Conn, want int) [][]byte {
	t.Helper()
	if err := far.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var got [][]byte
	for len(got) < want {
		var size [4]byte
		if _, err := io.ReadFull(far, size[:]); err != nil {
			t.Fatalf("after %d extension messages: %v", len(got), err)
		}
		frame := make([]byte, binary.BigEndian.Uint32(size[:]))
		if _, err := io.ReadFull(far, frame); err != nil {
			t.Fatal(err)
		}
		if len(frame) > 0 && frame[0] == 20 {
			got = append(got, frame[1:])
		}
	}
	return got
}

// TestDontHaveGoesOnlyToPeersThatNegotiatedIt: a peer that advertised
// lt_donthave gets one BEP 54 message per dropped piece, under the id it
// chose; a peer without the extension gets nothing.
func TestDontHaveGoesOnlyToPeersThatNegotiatedIt(t *testing.T) {
	tr := &torrent{}
	with, farWith := wirePeer(t)
	with.ExtensionHandshake = &peerprotocol.ExtensionHandshakeMessage{M: map[string]uint8{peerprotocol.ExtensionKeyDontHave: 7}}
	tr.sendDontHave(with, []uint32{2, 3})
	frames := readExtensionFrames(t, farWith, 2)
	for i, want := range []uint32{2, 3} {
		f := frames[i]
		if len(f) != 5 || f[0] != 7 || binary.BigEndian.Uint32(f[1:]) != want {
			t.Fatalf("message %d = %x, want id 7 and piece %d", i, f, want)
		}
	}

	without, farWithout := wirePeer(t)
	if peerSupportsDontHave(without) {
		t.Fatal("a peer without an extension handshake supports lt_donthave")
	}
	tr.sendDontHave(without, []uint32{2})
	if err := farWithout.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var size [4]byte
	if _, err := io.ReadFull(farWithout, size[:]); err == nil {
		t.Fatal("a peer without lt_donthave was sent something")
	}
}
