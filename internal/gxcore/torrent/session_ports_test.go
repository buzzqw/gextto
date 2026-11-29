package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piececache"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resourcemanager"
	"github.com/buzzqw/gextto/internal/gxcore/internal/semaphore"
)

// TestNewPortPoolSkipsASharedPort: with a shared ListenPort every torrent uses
// the same port, so the per-torrent pool must not be allocated at all.
func TestNewPortPoolSkipsASharedPort(t *testing.T) {
	if pool := newPortPool(Config{ListenPort: 51413, PortBegin: 20000, PortEnd: 30000}); pool != nil {
		t.Fatalf("pool allocated with a shared port: %d entries", len(pool))
	}
	// An empty or inverted range has nothing to hand out either.
	if pool := newPortPool(Config{PortBegin: 20000, PortEnd: 20000}); pool != nil {
		t.Fatalf("pool allocated without a range: %d entries", len(pool))
	}
}

// TestNewPortPoolCoversTheRange: without a shared port the pool holds exactly
// the configured range, and getPort/releasePort keep it consistent.
func TestNewPortPoolCoversTheRange(t *testing.T) {
	cfg := Config{PortBegin: 20000, PortEnd: 20003}
	pool := newPortPool(cfg)
	if len(pool) != 3 {
		t.Fatalf("pool has %d entries, want 3", len(pool))
	}

	s := &Session{config: cfg, availablePorts: pool, log: logger.New("test")}
	seen := map[int]bool{}
	for i := 0; i < 3; i++ {
		port, err := s.getPort()
		if err != nil {
			t.Fatalf("getPort %d: %v", i, err)
		}
		if port < 20000 || port >= 20003 || seen[port] {
			t.Fatalf("getPort returned %d (already seen: %v)", port, seen)
		}
		seen[port] = true
	}
	if _, err := s.getPort(); err == nil {
		t.Fatal("getPort must report an exhausted range")
	}
	for port := range seen {
		s.releasePort(port)
	}
	if len(s.availablePorts) != 3 {
		t.Fatalf("after release the pool has %d entries, want 3", len(s.availablePorts))
	}
}

// TestSharedPortSessionWithoutPool: a session with a shared port answers
// getPort with it, releasePort is a no-op on the nil pool, and the metric
// reports zero instead of assuming a map.
func TestSharedPortSessionWithoutPool(t *testing.T) {
	s := &Session{config: Config{ListenPort: 51413}, log: logger.New("test")}
	if s.availablePorts != nil {
		t.Fatal("a shared-port session must not build a port pool")
	}
	port, err := s.getPort()
	if err != nil || port != 51413 {
		t.Fatalf("getPort = %d, %v; want the shared port", port, err)
	}
	s.releasePort(port) // nil pool: must not panic
	if s.availablePorts != nil {
		t.Fatal("releasePort allocated a pool")
	}

	// The gauge is registered in tests too: a nil pool reads as zero.
	s.pieceCache = piececache.New(0, 0, 0)
	s.ram = resourcemanager.New[*peer.Peer](1)
	s.semWrite = semaphore.New(1)
	defer s.ram.Close()
	s.initMetrics()
	if got := s.metrics.PortsAvailable.Value(); got != 0 {
		t.Fatalf("ports_available = %d, want 0", got)
	}
}
