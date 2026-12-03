package verifier

import (
	"bytes"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
)

// TestCheckpointHandsOutACopy locks what a running check publishes: a copy of
// the bits, so the consumer can store it while the check keeps hashing, and no
// blocking when nobody has picked the previous one up.
func TestCheckpointHandsOutACopy(t *testing.T) {
	v := New()
	v.Bitfield = bitfield.New(16)
	v.Bitfield.Set(0)
	v.Bitfield.Set(5)
	c := make(chan []byte, 1)
	v.CheckpointC = c

	v.checkpoint()
	var got []byte
	select {
	case got = <-c:
	default:
		t.Fatal("no checkpoint handed out")
	}
	if !bytes.Equal(got, v.Bitfield.Bytes()) {
		t.Fatalf("checkpoint = %x, want %x", got, v.Bitfield.Bytes())
	}

	// The consumer keeps the copy: a later bit must not appear in it.
	v.Bitfield.Set(7)
	if bytes.Equal(got, v.Bitfield.Bytes()) {
		t.Fatal("the checkpoint aliases the running bitfield")
	}

	// A full channel drops the step instead of stalling the check.
	c <- []byte{0xff}
	done := make(chan struct{})
	go func() {
		v.checkpoint()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("checkpoint blocked on a full channel")
	}
	if v.CheckpointC == nil {
		t.Fatal("CheckpointC cleared")
	}
}
