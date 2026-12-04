package announcer

import (
	"context"
	"testing"
	"time"
)

// TestPacerCountsQueuedAnnounces: an announce waiting for its host's next
// token is counted, and the count drops when it leaves.
func TestPacerCountsQueuedAnnounces(t *testing.T) {
	p := NewPacer(0.01, 1)
	if err := p.Wait(context.Background(), "a:1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.Wait(ctx, "a:1"); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for p.Queued() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the waiting announce was not counted")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if n := p.Queued(); n != 0 {
		t.Fatalf("queued after leaving = %d", n)
	}
	var none *Pacer
	if none.Queued() != 0 {
		t.Fatal("a nil pacer reports a queue")
	}
}
