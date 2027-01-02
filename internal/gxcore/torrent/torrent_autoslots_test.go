package torrent

import "testing"

// climb runs the tuner against a line of capacity bytes/s where every served
// peer takes perPeer, and returns the slots after each round.
func climb(rounds, peers int, perPeer, capacity int64, atLimit bool) []int {
	const base = 3
	var s slotTuner
	slots := base
	out := make([]int, 0, rounds)
	for range rounds {
		served := min(slots, peers)
		rate := min(int64(served)*perPeer, capacity)
		slots = s.next(base, rate, peers, peers-served, atLimit)
		out = append(out, slots)
	}
	return out
}

// TestAutoSlotsServeEveryoneOnAFastLine: slow peers on a line with room are all
// served within a minute.
func TestAutoSlotsServeEveryoneOnAFastLine(t *testing.T) {
	got := climb(6, 30, 256<<10, 1<<40, false)
	if got[len(got)-1] < 30 {
		t.Fatalf("slots = %v, want at least the 30 peers", got)
	}
}

// TestAutoSlotsStopWhenTheLineIsFull: slots that add nothing go back, and the
// next attempt waits instead of trying every round.
func TestAutoSlotsStopWhenTheLineIsFull(t *testing.T) {
	got := climb(60, 30, 1<<20, 3<<20, false)
	tries := 0
	for _, slots := range got {
		if slots > 3 {
			tries++
		}
	}
	if tries == 0 || tries > 60/autoSlotsHold+1 {
		t.Fatalf("slots = %v: %d rounds above the base, want one try every %d", got, tries, autoSlotsHold)
	}
}

// TestAutoSlotsRespectTheLimit: at the upload limit nothing is added.
func TestAutoSlotsRespectTheLimit(t *testing.T) {
	for _, slots := range climb(20, 30, 1<<20, 1<<40, true) {
		if slots != 3 {
			t.Fatalf("slots = %d at the limit, want 3", slots)
		}
	}
}

// TestAutoSlotsSkipSilentPeers: peers that hold the slots without asking for
// anything do not keep the others out.
func TestAutoSlotsSkipSilentPeers(t *testing.T) {
	var s slotTuner
	if got := s.next(3, 0, 10, 7, false); got <= 3 {
		t.Fatalf("slots = %d with idle holders, want more than 3", got)
	}
}

// TestAutoSlotsReturnToTheBase once the crowd is gone.
func TestAutoSlotsReturnToTheBase(t *testing.T) {
	s := slotTuner{slots: 40}
	if got := s.next(3, 0, 2, 0, false); got != 3 {
		t.Fatalf("slots = %d with two peers left, want 3", got)
	}
}
