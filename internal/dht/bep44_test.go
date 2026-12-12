package dht

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"strings"
	"testing"

	bencode "github.com/jackpal/bencode-go"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

func bencodeValue(t *testing.T, v interface{}) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := bencode.Marshal(&buf, v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const (
	vecPub = "77ff84905a91936367c01360803104f92432fcd904a43511876df5cdf3e7e548"
)

// TestBEP44Immutable checks the immutable target against the BEP 44 test 3.
func TestBEP44Immutable(t *testing.T) {
	encoded := bencodeValue(t, "Hello World!")
	if string(encoded) != "12:Hello World!" {
		t.Fatalf("encoded = %q", encoded)
	}
	target := ImmutableTarget(encoded)
	if hex.EncodeToString(target[:]) != "e5f96f6f38320f0f33959cb4d3d656452117aadb" {
		t.Fatalf("target = %x", target)
	}
}

// TestBEP44MutableVectors checks the signing buffer, the target and the
// official signature-verification vectors of BEP 44 (test 1, no salt; test 2,
// salt "foobar"). The official vectors give the private key in libtorrent's
// expanded form, so they are validated by verification rather than re-signing.
func TestBEP44MutableVectors(t *testing.T) {
	pub := mustHex(t, vecPub)
	encoded := bencodeValue(t, "Hello World!")

	// Test 1: no salt.
	if got := string(signBuffer(1, encoded, nil)); got != "3:seqi1e1:v12:Hello World!" {
		t.Fatalf("sign buffer = %q", got)
	}
	if mt := MutableTarget(pub, nil); hex.EncodeToString(mt[:]) != "4a533d47ec9c7d95b1ad75f576cffc641853b750" {
		t.Fatalf("target (no salt) = %x", mt)
	}
	sig1 := mustHex(t, "305ac8aeb6c9c151fa120f120ea2cfb923564e11552d06a5d856091e5e853cff"+
		"1260d3f39e4999684aa92eb73ffd136e6f4f3ecbfda0ce53a1608ecd7ae21f01")
	if !VerifyMutable(pub, encoded, nil, sig1, 1) {
		t.Fatal("VerifyMutable rejected the BEP 44 test-1 signature")
	}
	if VerifyMutable(pub, encoded, nil, sig1, 2) {
		t.Fatal("VerifyMutable accepted the signature at the wrong sequence")
	}

	// Test 2: salt "foobar".
	salt := []byte("foobar")
	if got := string(signBuffer(1, encoded, salt)); got != "4:salt6:foobar3:seqi1e1:v12:Hello World!" {
		t.Fatalf("sign buffer with salt = %q", got)
	}
	if mt := MutableTarget(pub, salt); hex.EncodeToString(mt[:]) != "411eba73b6f087ca51a3795d9c8c938d365e32c1" {
		t.Fatalf("target (salt) = %x", mt)
	}
	sig2 := mustHex(t, "6834284b6b24c3204eb2fea824d82f88883a3d95e8b4a21b8c0ded553d17d17d"+
		"df9a8a7104b1258f30bed3787e6cb896fca78c58f8e03b5f18f14951a87d9a08")
	if !VerifyMutable(pub, encoded, salt, sig2, 1) {
		t.Fatal("VerifyMutable rejected the BEP 44 test-2 signature")
	}
	if VerifyMutable(pub, encoded, nil, sig2, 1) {
		t.Fatal("VerifyMutable accepted the salted signature without the salt")
	}
}

// TestBEP44LocalStore checks the local put/get round-trip.
func TestBEP44LocalStore(t *testing.T) {
	d := &DHT{items: newItemStore()}

	target, err := d.PutImmutable("Hello World!")
	if err != nil {
		t.Fatal(err)
	}
	it := d.Get(target)
	if it == nil || it.Mutable() || it.Value != "Hello World!" {
		t.Fatalf("immutable item = %+v", it)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	salt := []byte("foobar")
	mtarget, err := d.PutMutable(priv, 1, "Hello World!", salt)
	if err != nil {
		t.Fatal(err)
	}
	if want := MutableTarget(pub, salt); mtarget != want {
		t.Fatalf("mutable target = %x, want %x", mtarget, want)
	}
	mit := d.Get(mtarget)
	if mit == nil || !mit.Mutable() || mit.Seq != 1 {
		t.Fatalf("mutable item = %+v", mit)
	}
	// The stored signature verifies against the public key and value.
	encoded := bencodeValue(t, "Hello World!")
	if !VerifyMutable(mit.PublicKey, encoded, salt, mit.Signature, mit.Seq) {
		t.Fatal("stored mutable signature does not verify")
	}
}

// TestBEP44PutMutableCompareAndPut: the seq/cas check and the insertion are
// one step inside the store lock, so a remote put validated against an older
// local value cannot overwrite a newer local publish that landed meanwhile.
func TestBEP44PutMutableCompareAndPut(t *testing.T) {
	s := newItemStore()
	target := MutableTarget([]byte(strings.Repeat("k", 32)), nil)
	mk := func(seq int64) *StoredItem {
		return &StoredItem{Target: target, Seq: seq, PublicKey: []byte(strings.Repeat("k", 32)), Value: "v"}
	}
	if got := s.putMutableIfCurrent(mk(5), false, 0); got != putMutableStored {
		t.Fatalf("first put outcome = %d, want stored", got)
	}
	if got := s.putMutableIfCurrent(mk(4), false, 0); got != putMutableSeqTooLow {
		t.Fatalf("older seq outcome = %d, want seq-too-low", got)
	}
	if got := s.putMutableIfCurrent(mk(6), true, 4); got != putMutableCASMismatch {
		t.Fatalf("stale cas outcome = %d, want cas-mismatch", got)
	}
	if got := s.get(target).Seq; got != 5 {
		t.Fatalf("stored seq = %d, want 5 (refusals must not overwrite)", got)
	}
	if got := s.putMutableIfCurrent(mk(6), true, 5); got != putMutableStored {
		t.Fatalf("matching cas outcome = %d, want stored", got)
	}
	// Equal seq is accepted, as before: a rewritten value at the same
	// sequence is the BEP 44 rule replyPut always applied.
	if got := s.putMutableIfCurrent(mk(6), false, 0); got != putMutableStored {
		t.Fatalf("equal seq outcome = %d, want stored", got)
	}
	if got := s.get(target).Seq; got != 6 {
		t.Fatalf("stored seq = %d, want 6", got)
	}
}

// TestBEP44StoreCap locks C-05: remote puts cannot grow the store without bound,
// and the oldest items are evicted first.
func TestBEP44StoreCap(t *testing.T) {
	s := newItemStore()
	target := func(i int) [20]byte {
		return ImmutableTarget([]byte{byte(i >> 8), byte(i)})
	}
	for i := 0; i < bep44MaxItems+50; i++ {
		s.put(&StoredItem{Target: target(i), Value: "v"})
	}
	s.mu.Lock()
	n := len(s.items)
	s.mu.Unlock()
	if n > bep44MaxItems {
		t.Fatalf("store holds %d items, want <= %d", n, bep44MaxItems)
	}
	if s.get(target(bep44MaxItems+49)) == nil {
		t.Fatal("the most recently stored item was evicted")
	}
	if s.get(target(0)) != nil {
		t.Fatal("the oldest item should have been evicted")
	}
}

// TestBEP44StoreHeapAtCapacity checks the O(log n) replacement of the store
// scans: at the cap, both the map and its expiry heap stay bounded, the heap
// keeps its ordering, and repeated refreshes of one key do not grow either.
func TestBEP44StoreHeapAtCapacity(t *testing.T) {
	s := newItemStore()
	target := func(i int) [20]byte {
		return ImmutableTarget([]byte{byte(i >> 8), byte(i)})
	}
	for i := 0; i < bep44MaxItems+10; i++ {
		s.put(&StoredItem{Target: target(i), Value: "v"})
	}
	sizes := func() (int, int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.items), len(s.order)
	}
	if n, h := sizes(); n != bep44MaxItems || h != bep44MaxItems {
		t.Fatalf("at capacity: %d items / %d heap entries, want %d each", n, h, bep44MaxItems)
	}
	s.mu.Lock()
	for i := 1; i < len(s.order); i++ {
		// Heap property is parent <= child, not adjacent-index ordering:
		// siblings at indexes 1 and 2 may legally be in either order.
		if s.order[i].expiry.Before(s.order[(i-1)/2].expiry) {
			t.Fatalf("expiry heap out of order at %d", i)
		}
	}
	for _, it := range s.items {
		if it.heapIndex < 0 || it.heapIndex >= len(s.order) || s.order[it.heapIndex] != it {
			t.Fatalf("item %x has stale heap index %d", it.Target, it.heapIndex)
		}
	}
	s.mu.Unlock()

	latest := target(bep44MaxItems + 9)
	for i := 0; i < 100; i++ {
		s.put(&StoredItem{Target: latest, Value: "v"})
	}
	if n, h := sizes(); n != bep44MaxItems || h != bep44MaxItems {
		t.Fatalf("after 100 refreshes: %d items / %d heap entries, want %d each", n, h, bep44MaxItems)
	}
	if s.get(latest) == nil {
		t.Fatal("the refreshed item was lost")
	}
	if s.get(target(0)) != nil {
		t.Fatal("the oldest item should have been evicted")
	}
}
