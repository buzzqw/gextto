package unchoker

import "testing"

// TestOptimisticPeerKeepsItsSlotForAWholeCycle: the optimistic peer is slow by
// definition (it has had no chance yet), so a round that ranks by speed alone
// choked it after ten seconds instead of the thirty the protocol gives it.
func TestOptimisticPeerKeepsItsSlotForAWholeCycle(t *testing.T) {
	s := newSimulation(1, 1, makeSpeeds("p", []int{100, 1, 1, 1}, []int{0, 0, 0, 0})...)
	for cycle := range 5 {
		s.tick(false)
		var chosen *simPeer
		for _, p := range s.peers {
			if p.optimistic {
				chosen = p
			}
		}
		if chosen == nil {
			t.Fatalf("cycle %d: nobody holds the optimistic slot", cycle)
		}
		for range 2 {
			s.tick(false)
			if chosen.choking || !chosen.optimistic {
				t.Fatalf("cycle %d: %s lost the optimistic slot before the next optimistic round", cycle, chosen.name)
			}
			if n := len(s.unchoked()); n != 2 {
				t.Fatalf("cycle %d: %d peers unchoked, want 2", cycle, n)
			}
		}
	}
}

// TestFreedSlotGoesToAWaitingPeer: a slot given back by a peer that left or
// wants nothing is used at once, by the peer the next round would rank first.
func TestFreedSlotGoesToAWaitingPeer(t *testing.T) {
	s := newSimulation(1, 0, makeSpeeds("p", []int{100, 10, 50}, []int{0, 0, 0})...)
	s.tick(false)
	s.peers[0].interested = false
	if !s.u.Release(s.peers[0]) {
		t.Fatal("the unchoked peer held no slot")
	}
	s.u.FillFreeSlots(s.peersOf(), false)
	if s.peers[2].choking || !s.peers[1].choking {
		t.Fatalf("unchoked = %v, want p2 to take the slot", names(s.unchoked()))
	}
	if s.u.Release(s.peers[1]) {
		t.Fatal("a choked peer gave back a slot it did not hold")
	}
}

// TestPeerThatWantsDataAgainTakesAFreeSlot: a peer that gave its slot back
// stays unchoked, so asking again must count against the slots.
func TestPeerThatWantsDataAgainTakesAFreeSlot(t *testing.T) {
	s := newSimulation(1, 0, makeSpeeds("p", []int{100, 10}, []int{0, 0})...)
	s.peers[1].interested = false
	s.tick(false)
	s.peers[0].interested = false
	s.u.Release(s.peers[0])
	s.peers[0].interested = true
	s.u.FastUnchoke(s.peers[0])
	s.peers[1].interested = true
	s.u.FastUnchoke(s.peers[1])
	if !s.peers[1].choking {
		t.Fatal("two peers share the only slot")
	}
}
