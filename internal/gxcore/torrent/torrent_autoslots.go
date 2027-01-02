package torrent

import "time"

// Automatic upload slots of a seeding torrent. A fixed number of slots leaves a
// line partly unused whenever the peers served are slower than it: four peers
// taking 256 KiB/s each are 1 MB/s, whatever the line and however many others
// wait. So while peers wait and the upload limit is not reached, slots are
// added and kept only if the upload grows with them. A line that is already
// full shows no gain: the slots go back and the next attempt waits.
//
// It works only while seeding and without a limit chosen for the torrent. A
// download keeps its few slots for the peers that give something back, and
// super-seeding decides on its own who gets what.

const (
	// maxAutoSlots bounds the automatic slots of one torrent.
	maxAutoSlots = 100
	// autoSlotsHold is how many rounds (10 s each) pass after a useless step.
	autoSlotsHold = 12
)

// slotTuner is the hill climb, free of clocks and peers.
type slotTuner struct {
	slots    int
	added    int   // slots added last round, still to be judged
	rateThen int64 // the upload before they were added
	hold     int
}

// next returns the regular slots for the coming round, given the upload of the
// last one in bytes/s, the interested peers, how many of them have no slot, and
// whether the upload limit is reached.
func (s *slotTuner) next(base int, rate int64, interested, waiting int, atLimit bool) int {
	if interested <= base {
		*s = slotTuner{slots: base}
		return base
	}
	s.slots = max(s.slots, base)
	if added := s.added; added > 0 {
		s.added = 0
		// Peers like the ones already served would raise the upload in
		// proportion; a quarter of that is enough to keep the new slots.
		before := int64(s.slots - added)
		if rate <= s.rateThen+s.rateThen*int64(added)/(4*before) {
			s.slots -= added
			s.hold = autoSlotsHold
			return s.slots
		}
	}
	if s.hold > 0 {
		s.hold--
		return s.slots
	}
	if waiting <= 0 || atLimit || s.slots >= maxAutoSlots {
		return s.slots
	}
	s.added = min(waiting, max(2, s.slots), maxAutoSlots-s.slots)
	s.rateThen = rate
	s.slots += s.added
	return s.slots
}

// tuneUploadSlots runs before each unchoke round.
func (t *torrent) tuneUploadSlots(now time.Time) {
	if t.maxUploads >= 0 {
		return
	}
	base := t.session.config.UnchokedPeers
	if !t.completed || t.superSeedActive() {
		t.autoSlots = slotTuner{}
		t.autoSlotsAt = time.Time{}
		t.unchoker.SetNumUnchoked(base)
		return
	}
	total := t.bytesUploaded.Count()
	elapsed := now.Sub(t.autoSlotsAt)
	var rate int64
	if !t.autoSlotsAt.IsZero() && elapsed > 0 {
		rate = int64(float64(total-t.autoSlotsBytes) / elapsed.Seconds())
	}
	t.autoSlotsAt, t.autoSlotsBytes = now, total

	interested, waiting := 0, 0
	for pe := range t.peers {
		if pe.PeerInterested {
			interested++
			if pe.ClientChoking {
				waiting++
			}
		}
	}
	t.unchoker.SetNumUnchoked(t.autoSlots.next(base, rate, interested, waiting, t.atUploadLimit(rate)))
}

// atUploadLimit reports an upload that already takes nine tenths of the limit
// in force: the torrent's own, or the session's, shared with the others.
func (t *torrent) atUploadLimit(rate int64) bool {
	limit := t.bucketUpload.Rate()
	if limit <= 0 {
		return false
	}
	if t.uploadLimitKib < 0 {
		rate = max(rate, int64(t.session.metrics.SpeedUpload.Rate1()))
	}
	return rate >= limit/10*9
}
