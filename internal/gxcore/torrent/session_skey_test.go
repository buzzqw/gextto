package torrent

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/buzzqw/gextto/internal/dht"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/mse"
)

// newSKeySession builds a session with the real torrent registries so the
// add path can be exercised without a resume database.
func newSKeySession() *Session {
	return &Session{
		torrents:           make(map[string]*Torrent),
		torrentsByInfoHash: make(map[dht.InfoHash][]*Torrent),
		sKeyIndex:          make(map[[20]byte]*Torrent),
	}
}

func addSKeyTorrent(s *Session, id string, ih [20]byte, key [20]byte) *Torrent {
	t := &torrent{id: id, infoHash: ih, sKeyHash: key, log: logger.New("test")}
	return s.insertTorrent(t)
}

// TestSharedSKeyIndexResolvesEveryTorrent inserts several torrents and
// resolves each MSE key through the index, then checks that removing one does
// not disturb the others.
func TestSharedSKeyIndexResolvesEveryTorrent(t *testing.T) {
	s := newSKeySession()
	const n = 8
	var hashes [][20]byte
	for i := 0; i < n; i++ {
		var ih [20]byte
		ih[0], ih[19] = byte(i+1), byte(i)
		hashes = append(hashes, ih)
		addSKeyTorrent(s, strconv.Itoa(i), ih, mse.HashSKey(ih[:]))
	}
	if len(s.sKeyIndex) != n {
		t.Fatalf("index has %d entries, want %d", len(s.sKeyIndex), n)
	}
	for i, ih := range hashes {
		got := s.sharedSKey(mse.HashSKey(ih[:]))
		if !bytes.Equal(got, ih[:]) {
			t.Fatalf("torrent %d: sKey resolved to %x, want %x", i, got, ih)
		}
	}
	if got := s.sharedSKey(mse.HashSKey([]byte("unknown torrent"))); got != nil {
		t.Fatalf("unknown sKey resolved to %x", got)
	}

	// Drop one through the same index maintenance the removal path uses.
	s.mTorrents.Lock()
	removed := s.torrents["3"]
	delete(s.torrents, "3")
	s.unindexSKey(removed)
	s.mTorrents.Unlock()
	if got := s.sharedSKey(mse.HashSKey(hashes[3][:])); got != nil {
		t.Fatalf("removed torrent still resolves: %x", got)
	}
	for i, ih := range hashes {
		if i == 3 {
			continue
		}
		if got := s.sharedSKey(mse.HashSKey(ih[:])); !bytes.Equal(got, ih[:]) {
			t.Fatalf("torrent %d broke after another torrent was removed: %x", i, got)
		}
	}
}

// TestSharedSKeyIndexCollision: a stream key is a hash, so two torrents may
// share one. Removing the indexed torrent must hand the key to the other.
func TestSharedSKeyIndexCollision(t *testing.T) {
	s := newSKeySession()
	var first, second [20]byte
	first[0], second[0] = 1, 2
	shared := mse.HashSKey([]byte("shared stream key"))
	addSKeyTorrent(s, "first", first, shared)
	addSKeyTorrent(s, "second", second, shared)

	if got := s.sharedSKey(shared); !bytes.Equal(got, second[:]) {
		t.Fatalf("collision resolves to %x, want the last added torrent %x", got, second)
	}
	s.mTorrents.Lock()
	indexed := s.torrents["second"]
	delete(s.torrents, "second")
	s.unindexSKey(indexed)
	s.mTorrents.Unlock()
	if got := s.sharedSKey(shared); !bytes.Equal(got, first[:]) {
		t.Fatalf("collision after removal resolves to %x, want %x", got, first)
	}
	s.mTorrents.Lock()
	last := s.torrents["first"]
	delete(s.torrents, "first")
	s.unindexSKey(last)
	s.mTorrents.Unlock()
	if got := s.sharedSKey(shared); got != nil {
		t.Fatalf("key still resolves after both torrents were removed: %x", got)
	}
}

// TestSharedSKeyWithoutIndex keeps the walking fallback for hand-built
// sessions that never went through assembleSession.
func TestSharedSKeyWithoutIndex(t *testing.T) {
	var ih [20]byte
	ih[0], ih[19] = 9, 9
	s := &Session{torrents: map[string]*Torrent{
		"one": {torrent: &torrent{infoHash: ih, sKeyHash: mse.HashSKey(ih[:])}},
	}}
	if got := s.sharedSKey(mse.HashSKey(ih[:])); !bytes.Equal(got, ih[:]) {
		t.Fatalf("fallback resolved to %x, want %x", got, ih)
	}
	if got := s.sharedSKey(mse.HashSKey([]byte("other"))); got != nil {
		t.Fatalf("fallback resolved an unknown key: %x", got)
	}
}
