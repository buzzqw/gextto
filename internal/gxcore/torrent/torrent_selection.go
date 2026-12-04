package torrent

// torrent_selection.go: download only some files of a torrent.

import (
	"path/filepath"
	"slices"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/peer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piece"
	"github.com/buzzqw/gextto/internal/gxcore/internal/piecedownloader"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage"
	"github.com/buzzqw/gextto/internal/gxcore/internal/storage/filestorage"
)

// selectionPriorities resolves the priority of every info.Files entry
// (0 = skip, 1..4 = normal, 5..7 = high), or nil when no explicit selection is
// configured. An app-provided FilePriorities list takes precedence over the
// legacy FileSelection skip list; when neither is set the BEP 53 magnet "so="
// seed is used.
func (t *torrent) selectionPriorities() []int {
	if t.info() == nil {
		return nil
	}
	if fp := t.session.config.FilePriorities; fp != nil {
		if prio := fp(t.id); len(prio) > 0 {
			return prioritiesToInfoFiles(t.info(), prio)
		}
	}
	if selection := t.session.config.FileSelection; selection != nil {
		if flags := selection(t.id); len(flags) > 0 {
			prio := make([]int, len(flags))
			for i, skip := range flags {
				if !skip {
					prio[i] = piece.PriorityNormal
				}
			}
			return prioritiesToInfoFiles(t.info(), prio)
		}
	}
	if skip := maskFromSelectOnly(t.info(), t.getSelectOnly()); skip != nil {
		prio := make([]int, len(t.info().Files))
		for i := range prio {
			prio[i] = piece.PriorityNormal
			if skip[i] {
				prio[i] = 0
			}
		}
		return prio
	}
	return nil
}

// skippedInfoFiles maps the selection onto info.Files: true means "do not
// download". nil means every file is wanted.
func (t *torrent) skippedInfoFiles() []bool {
	prio := t.selectionPriorities()
	if prio == nil {
		return nil
	}
	out := make([]bool, len(prio))
	any := false
	for i, p := range prio {
		if p <= 0 {
			out[i] = true
			any = true
		}
	}
	if !any {
		return nil
	}
	return out
}

// prioritiesToInfoFiles maps a per-non-padding-file priority list onto
// info.Files (padding files are normal). nil means no explicit selection, so
// every file is normal.
func prioritiesToInfoFiles(info *metainfo.Info, prio []int) []int {
	out := make([]int, len(info.Files))
	any := false
	j := 0
	for i, f := range info.Files {
		out[i] = piece.PriorityNormal
		if f.Padding {
			continue
		}
		if j < len(prio) {
			out[i] = prio[j]
		}
		if out[i] != piece.PriorityNormal {
			any = true
		}
		j++
	}
	if !any {
		return nil
	}
	return out
}

// piecePriorities returns the priority of every piece: the highest priority of
// the non-padding files it holds data from (0 when it holds no wanted file).
// nil means "every piece is normal", so the picker keeps no per-piece value.
func (t *torrent) piecePriorities() []uint8 {
	prio := t.selectionPriorities()
	if prio == nil || t.info() == nil {
		return nil
	}
	out := make([]uint8, t.info().NumPieces)
	forEachFilePiece(t.info(), func(fi int, p uint32, _ int64) {
		if fi < len(prio) && prio[fi] > 0 && int(p) < len(out) && uint8(prio[fi]) > out[p] {
			out[p] = uint8(prio[fi])
		}
	})
	return out
}

// getSelectOnly returns the BEP 53 "so" seed. See selectOnlyMu.
func (t *torrent) getSelectOnly() []int {
	t.selectOnlyMu.Lock()
	defer t.selectOnlyMu.Unlock()
	return t.selectOnly
}

// setSelectOnly replaces the BEP 53 "so" seed. See selectOnlyMu.
func (t *torrent) setSelectOnly(wanted []int) {
	t.selectOnlyMu.Lock()
	t.selectOnly = wanted
	t.selectOnlyMu.Unlock()
}

// maskFromFlags turns a per-non-padding-file skip list into a mask indexed by
// info.Files (padding included). nil means nothing is skipped.
func maskFromFlags(info *metainfo.Info, flags []bool) []bool {
	out := make([]bool, len(info.Files))
	any := false
	j := 0
	for i, f := range info.Files {
		if f.Padding {
			continue
		}
		if j < len(flags) && flags[j] {
			out[i] = true
			any = true
		}
		j++
	}
	if !any {
		return nil
	}
	return out
}

// maskFromSelectOnly returns the skip mask for a BEP 53 "so" selection: every
// non-padding file whose index is not in wanted is skipped. nil means every
// file is wanted: the parameter is ignored when it names no valid file (this
// avoids a magnet that would download nothing).
func maskFromSelectOnly(info *metainfo.Info, wanted []int) []bool {
	if len(wanted) == 0 {
		return nil
	}
	want := make(map[int]struct{}, len(wanted))
	for _, i := range wanted {
		if i >= 0 {
			want[i] = struct{}{}
		}
	}
	out := make([]bool, len(info.Files))
	anyWanted, anySkip := false, false
	j := 0
	for i, f := range info.Files {
		if f.Padding {
			continue
		}
		if _, ok := want[j]; ok {
			anyWanted = true
		} else {
			out[i] = true
			anySkip = true
		}
		j++
	}
	if !anyWanted || !anySkip {
		return nil
	}
	return out
}

// skippedPieces flags the pieces that touch no wanted file. nil means none.
func (t *torrent) skippedPieces(skipFiles []bool) []bool {
	if skipFiles == nil || t.info() == nil {
		return nil
	}
	wanted := make([]bool, t.info().NumPieces)
	forEachFilePiece(t.info(), func(fi int, p uint32, _ int64) {
		if (fi >= len(skipFiles) || !skipFiles[fi]) && int(p) < len(wanted) {
			wanted[p] = true
		}
	})
	skip := make([]bool, len(wanted))
	for i := range wanted {
		skip[i] = !wanted[i]
	}
	return skip
}

func (t *torrent) partsStorage(skip []bool) storage.Storage {
	dir := t.session.config.PartsDir
	if skip == nil || dir == "" {
		return nil
	}
	sto, err := filestorage.New(filepath.Join(dir, t.id), t.session.config.FilePermissions)
	if err != nil {
		t.log.Errorf("cannot open parts storage: %s", err)
		return nil
	}
	return sto
}

func (t *torrent) applySkippedPieces() {
	skip := t.skippedPieces(t.skippedInfoFiles())
	t.selectionMask, t.selectionMaskSet = skip, true
	prio := t.piecePriorities()
	t.skipBits = nil
	for i := range t.pieces {
		t.pieces[i].Skip = skip != nil && skip[i]
		if t.pieces[i].Skip {
			if t.skipBits == nil {
				t.skipBits = bitfield.New(uint32(len(t.pieces)))
			}
			t.skipBits.Set(uint32(i))
		}
		t.pieces[i].Priority = piece.PriorityNormal
		if prio != nil {
			t.pieces[i].Priority = prio[i]
		}
	}
	if t.piecePicker != nil {
		t.piecePicker.RefreshPriorities()
	}
	refill := t.cancelSkippedDownloads()
	t.recomputeWantedMissing()
	t.refreshInterest()
	for _, pe := range refill {
		t.fillPeerDownloads(pe)
	}
}

// cancelSkippedDownloads withdraws the fetches of pieces that a new selection
// no longer wants: without it a file deselected mid-download kept arriving
// until every piece already started on it was complete. It returns the peers
// that lost a fetch, to be handed wanted pieces once interest is refreshed.
func (t *torrent) cancelSkippedDownloads() []*peer.Peer {
	var refill []*peer.Peer
	for pe, m := range t.pieceDownloaders {
		var drop []*piecedownloader.PieceDownloader
		for i, pd := range m {
			if int(i) < len(t.pieces) && t.pieces[i].Skip {
				drop = append(drop, pd)
			}
		}
		for _, pd := range drop {
			t.closePieceDownloader(pd)
			pd.CancelPending()
		}
		if len(drop) > 0 {
			refill = append(refill, pe)
		}
	}
	return refill
}

// recomputeWantedMissing rebuilds the wanted-piece counter from the pieces and
// the verified bitfield. Called when either changes wholesale (allocation,
// verification, selection), never on the per-piece path.
func (t *torrent) recomputeWantedMissing() {
	t.wantedMissing = 0
	for i := range t.pieces {
		if t.pieces[i].Skip {
			continue
		}
		if t.bitfield == nil || !t.bitfield.Test(uint32(i)) {
			t.wantedMissing++
		}
	}
	t.wantedCountValid = true
}

// wantedFromPeer reports whether piece i is advertised by pe, still wanted by
// us and not yet verified. It is the single predicate behind the incremental
// interest counter.
func (t *torrent) wantedFromPeer(pe *peer.Peer, i uint32) bool {
	return !t.completed && pe.Bitfield != nil && t.bitfield != nil &&
		pe.Bitfield.Has(i) && !t.bitfield.Has(i) &&
		(t.skipBits == nil || !t.skipBits.Has(i))
}

// recomputePeerWanted rebuilds every peer's counter without sending anything:
// callers that are about to send HAVEs use it, then let their own interest
// update run after the messages so the wire order stays unchanged.
func (t *torrent) recomputePeerWanted() {
	t.interestCountValid = true
	for pe := range t.peers {
		pe.WantedMissing = 0
		if t.bitfield != nil && pe.Bitfield != nil {
			pe.Bitfield.ForEachSet(func(i uint32) {
				if t.wantedFromPeer(pe, i) {
					pe.WantedMissing++
				}
			})
		}
	}
}

// refreshInterest rebuilds the counters and emits the interest transitions
// that follow a wholesale change of bitfield, selection or completion state.
func (t *torrent) refreshInterest() {
	t.recomputePeerWanted()
	for pe := range t.peers {
		t.updateInterestedState(pe)
	}
}

// peerHasWanted reports whether the peer advertises a piece we miss and want
// (not in a deselected file). It runs a word at a time over the bitfields, so
// it is cheap enough for every peer at every completed piece.
func (t *torrent) peerHasWanted(pe *peer.Peer) bool {
	if pe.Bitfield == nil || t.bitfield == nil {
		return false
	}
	return pe.Bitfield.HasAnyOutside(t.bitfield, t.skipBits)
}

// skipMask returns the pieces belonging to deselected files, cached until the
// selection changes (applySkippedPieces refreshes it). Rebuilding the mask on
// every Stats sample — every three seconds per torrent, plus every API detail
// request — would allocate two NumPieces-wide slices each time.
func (t *torrent) skipMask() []bool {
	if t.selectionMaskSet {
		return t.selectionMask
	}
	t.selectionMask = t.skippedPieces(t.skippedInfoFiles())
	t.selectionMaskSet = true
	return t.selectionMask
}

// wantedComplete reports whether every wanted piece is downloaded. The
// counter is the fast path on the piece-completion path; a torrent built by
// hand (tests) without a valid counter still takes the exact scan.
func (t *torrent) wantedComplete() bool {
	if t.bitfield == nil {
		return false
	}
	if t.wantedCountValid {
		return t.wantedMissing == 0
	}
	skip := t.skipMask()
	for i := uint32(0); i < t.bitfield.Len(); i++ {
		if skip != nil && skip[i] {
			continue
		}
		if !t.bitfield.Test(i) {
			return false
		}
	}
	return true
}

// uploadOnly reports whether we are a full or partial seed (BEP 21): every
// wanted piece is present, so we are not interested in downloading anything.
func (t *torrent) uploadOnly() bool {
	return t.completed
}

// resetCompletionIfWantedMissing reopens a torrent that was complete when
// the selection grew.
func (t *torrent) resetCompletionIfWantedMissing() {
	if t.completed && !t.wantedComplete() {
		t.setCompleted(false)
		t.completeC = make(chan struct{})
		// The peers that had nothing for us were remembered as "both seeds"
		// and skipped as dial candidates: now that pieces are wanted again
		// they are exactly who we are looking for, so the memory goes with
		// the completion it was built on. It is keyed by address, and a whole
		// address is too broad a sacrifice for a judgement made while the
		// torrent was a seed.
		clear(t.seedPeerIPs)
		// Interest was frozen while complete: rebuild it now that we need
		// pieces again (for example after the selection grew).
		t.refreshInterest()
	}
}

// reopenForGrownSelection re-evaluates completion when the selection changed
// while the torrent was stopped. The skip mask and the wanted-piece counter
// are cached from the previous selection: a selection that grew changes both,
// and trusting the cache would keep the torrent reading as a seed until
// allocation rebuilds it. In that window the peers that connect are told we
// are a seed, they are closed as "both seeds" and their addresses are
// remembered as such, so the download that is about to start has nobody left
// to ask (a file reselected after a completed subset stayed stuck at the
// percentage it had). Called from start, before any peer can join, and only
// for a completed torrent: a download in progress has nothing to reopen, and a
// restart with the same selection, a recheck included, keeps reading as it
// did.
func (t *torrent) reopenForGrownSelection() {
	if !t.completed {
		return
	}
	fresh := t.skippedPieces(t.skippedInfoFiles())
	if t.selectionMaskSet && slices.Equal(fresh, t.selectionMask) {
		t.resetCompletionIfWantedMissing()
		return
	}
	t.selectionMask, t.selectionMaskSet = fresh, true
	t.wantedMissing, t.wantedCountValid = 0, false
	t.resetCompletionIfWantedMissing()
}

// selectedBytes returns the size of the wanted pieces and how much of it is
// downloaded, from the bitfield (also while stopped).
func (t *torrent) selectedBytes() (total, done int64) {
	if t.info() == nil {
		return 0, 0
	}
	skip := t.skipMask()
	pieceLength := int64(t.info().PieceLength)
	if n := t.info().NumPieces; skip == nil && !t.info().V2 && n > 0 && (t.bitfield == nil || t.bitfield.Len() == n) {
		// Every piece wanted: the size of the torrent, and the done pieces
		// from a popcount instead of a test per piece.
		lastLength := t.info().Length - pieceLength*int64(n-1)
		total = pieceLength*int64(n-1) + lastLength
		if t.bitfield != nil {
			have := int64(t.bitfield.Count())
			if t.bitfield.Test(n - 1) {
				done = (have-1)*pieceLength + lastLength
			} else {
				done = have * pieceLength
			}
		}
		return total, done
	}
	// v2-only pieces end at every file's tail, so the length of each piece
	// comes from the layout, not from "full except the last one".
	forEachPieceLength(t.info(), func(i uint32, length int64) {
		if skip != nil && int(i) < len(skip) && skip[i] {
			return
		}
		total += length
		if t.bitfield != nil && i < t.bitfield.Len() && t.bitfield.Test(i) {
			done += length
		}
	})
	return total, done
}
