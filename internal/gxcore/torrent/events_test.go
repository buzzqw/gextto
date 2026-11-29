package torrent

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEventBusSubscribeAndCancel(t *testing.T) {
	s := &Session{}
	ch, cancel := s.Subscribe()

	s.emit(Event{Type: EventTorrentAdded, Torrent: "abc"})
	select {
	case ev := <-ch:
		if ev.Type != EventTorrentAdded || ev.Torrent != "abc" {
			t.Fatalf("got %+v", ev)
		}
		if ev.At.IsZero() {
			t.Error("event timestamp not set")
		}
	case <-time.After(time.Second):
		t.Fatal("no event received")
	}

	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel not closed after cancel")
	}
}

// TestEventBusDoesNotBlock: a full subscriber channel must drop events instead
// of stalling the engine.
func TestEventBusDoesNotBlock(t *testing.T) {
	s := &Session{}
	_, cancel := s.Subscribe()
	defer cancel()

	done := make(chan struct{})
	go func() {
		for i := 0; i < subscribeBuffer*3; i++ {
			s.emit(Event{Type: EventTorrentAdded})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("emit blocked on a full subscriber")
	}
}

// TestEventBusFastPathAroundSubscribeCancel covers the lock-free path with no
// subscribers and the hand-over at both ends: events emitted after Subscribe
// returns are delivered, cancel closes the channel, and a later subscriber
// receives new events. A repeated cancel is harmless.
func TestEventBusFastPathAroundSubscribeCancel(t *testing.T) {
	s := &Session{}
	for i := 0; i < 32; i++ {
		s.emit(Event{Type: EventTorrentAdded})
	}
	if got := s.subCount.Load(); got != 0 {
		t.Fatalf("subscriber count with no subscribers = %d, want 0", got)
	}

	ch, cancel := s.Subscribe()
	if got := s.subCount.Load(); got != 1 {
		t.Fatalf("subscriber count after Subscribe = %d, want 1", got)
	}
	const n = 32
	for i := 0; i < n; i++ {
		s.emit(Event{Type: EventTorrentPiece, Piece: uint32(i)})
	}
	for i := 0; i < n; i++ {
		select {
		case ev := <-ch:
			if ev.Type != EventTorrentPiece || ev.Piece != uint32(i) {
				t.Fatalf("event %d = %+v", i, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("event %d was lost after Subscribe", i)
		}
	}

	cancel()
	cancel() // idempotent: the channel must not be closed twice
	if got := s.subCount.Load(); got != 0 {
		t.Fatalf("subscriber count after cancel = %d, want 0", got)
	}
	if _, ok := <-ch; ok {
		t.Fatal("channel not closed after cancel")
	}
	for i := 0; i < n; i++ {
		s.emit(Event{Type: EventTorrentAdded})
	}

	ch2, cancel2 := s.Subscribe()
	defer cancel2()
	s.emit(Event{Type: EventTorrentStopped})
	select {
	case ev := <-ch2:
		if ev.Type != EventTorrentStopped {
			t.Fatalf("event after resubscribe = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("event lost after resubscribe")
	}
}

// TestEventBusConcurrentSubscribeCancel races emits against subscriptions:
// the atomic count must never leave a subscriber registered after every
// cancel, nor let emit send on a channel being closed.
func TestEventBusConcurrentSubscribeCancel(t *testing.T) {
	s := &Session{}
	stop := make(chan struct{})
	emitterDone := make(chan struct{})
	go func() {
		defer close(emitterDone)
		for {
			select {
			case <-stop:
				return
			default:
				s.emit(Event{Type: EventTorrentPiece})
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				ch, cancel := s.Subscribe()
				s.emit(Event{Type: EventTorrentAdded})
				select {
				case <-ch:
				default:
				}
				cancel()
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-emitterDone

	if got := s.subCount.Load(); got != 0 {
		t.Fatalf("subscriber count after all cancels = %d, want 0", got)
	}
	s.subMu.Lock()
	n := len(s.subs)
	s.subMu.Unlock()
	if n != 0 {
		t.Fatalf("%d subscribers left registered, want 0", n)
	}
}

// TestTorrentBaseEventUsesCachedInfoHash pins the rendered-hash cache used by
// the high-frequency event path.
func TestTorrentBaseEventUsesCachedInfoHash(t *testing.T) {
	tr := &torrent{infoHash: [20]byte{0xff}, infoHashStr: "cached-hash"}
	if got := tr.baseEvent(EventTorrentStopped).Torrent; got != "cached-hash" {
		t.Fatalf("event hash = %q, want the cached string", got)
	}
}

func TestTorrentEmitInfoHash(t *testing.T) {
	s := &Session{}
	ch, cancel := s.Subscribe()
	defer cancel()

	tr := &torrent{session: s, infoHash: [20]byte{0xab, 0x01}}
	tr.emit(EventTorrentStopped, nil)

	ev := <-ch
	if ev.Type != EventTorrentStopped {
		t.Fatalf("type = %q", ev.Type)
	}
	if ev.Torrent != strings.Repeat("ab", 1)+"01"+strings.Repeat("00", 18) {
		t.Fatalf("hash = %q", ev.Torrent)
	}
}

func TestTorrentEmitPieceAndPeer(t *testing.T) {
	s := &Session{}
	ch, cancel := s.Subscribe()
	defer cancel()

	tr := &torrent{session: s, infoHash: [20]byte{0x01}}
	tr.emitPiece(42)
	if ev := <-ch; ev.Type != EventTorrentPiece || ev.Piece != 42 {
		t.Fatalf("piece event = %+v", ev)
	}
	tr.emitPeer(EventPeerConnected, "10.0.0.1:6881")
	if ev := <-ch; ev.Type != EventPeerConnected || ev.Peer != "10.0.0.1:6881" {
		t.Fatalf("peer event = %+v", ev)
	}
}
