package torrent

import (
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer/boltdbresumer"
)

// TestCheckPrefixIsPersistedAndCleared covers the contract of a resumed file
// check: the bits a running check proved are written to the resume database, a
// torrent loaded from there continues from them, and clearing removes both.
func TestCheckPrefixIsPersistedAndCleared(t *testing.T) {
	file := newLifecycleWriteFile()
	p := lifecyclePiece(file, []byte("payload"))
	tr := newStopLifecycleTorrent(t, file, p)
	tr.id = "check-prefix"
	if err := tr.session.resumer.Write(tr.id, &boltdbresumer.Spec{InfoHash: make([]byte, 20)}); err != nil {
		t.Fatal(err)
	}

	bits := []byte{0xa0} // pieces 0 and 2 proved, 1 not (MSB first, as on the wire)
	tr.saveCheckPrefix(bits)

	if !verifiedPrefixSkip(tr.verifiedPrefix)(0) || !verifiedPrefixSkip(tr.verifiedPrefix)(2) {
		t.Fatalf("the prefix kept in memory does not carry the proved pieces: %x", tr.verifiedPrefix)
	}
	spec, err := tr.session.resumer.Read(tr.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.CheckPrefix) == 0 {
		t.Fatal("the resume record has no check prefix")
	}
	// A restart reads it through the same path a loaded torrent uses.
	reloaded := resumedCheckPrefix(spec)
	if !verifiedPrefixSkip(reloaded)(0) || verifiedPrefixSkip(reloaded)(1) {
		t.Fatalf("the reloaded prefix is wrong: %x", reloaded)
	}

	tr.saveCheckPrefix(nil)
	if tr.verifiedPrefix != nil {
		t.Fatal("clearing kept the prefix in memory")
	}
	spec, err = tr.session.resumer.Read(tr.id)
	if err != nil {
		t.Fatal(err)
	}
	if spec.CheckPrefix != nil {
		t.Fatalf("clearing left the prefix in the resume record: %x", spec.CheckPrefix)
	}
}

// TestResumedCheckPrefixIsACopy checks that the record read from the database is
// not shared with the torrent: the bitfield must not be mutated from outside the
// verifier that owns it.
func TestResumedCheckPrefixIsACopy(t *testing.T) {
	spec := &boltdbresumer.Spec{CheckPrefix: []byte{0x01}}
	got := resumedCheckPrefix(spec)
	got[0] = 0x00
	if spec.CheckPrefix[0] != 0x01 {
		t.Fatal("the reloaded prefix aliases the resume record")
	}
	if resumedCheckPrefix(&boltdbresumer.Spec{}) != nil {
		t.Fatal("an empty record must give no prefix")
	}
}
