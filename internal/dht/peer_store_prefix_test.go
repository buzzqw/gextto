package dht

import (
	"fmt"
	"testing"
)

func v6Contact(prefix byte, host int) string {
	b := make([]byte, 18)
	b[0], b[1], b[6] = 0x20, 0x01, prefix
	b[14], b[15] = byte(host>>8), byte(host)
	b[16], b[17] = 0x1a, 0xe1
	return string(b)
}

// TestOneIPv6PrefixCannotFillTheList: one /56 that announces from hundreds of
// its addresses keeps at most maxPeersPerV6Prefix entries, and the peers
// already stored from elsewhere stay.
func TestOneIPv6PrefixCannotFillTheList(t *testing.T) {
	h := newPeerStore(10, 256)
	ih := InfoHash("01234567890123456789")
	for i := 0; i < 100; i++ {
		h.addContact(ih, v6Contact(byte(i), 1), false)
	}
	for i := 0; i < 1000; i++ {
		h.addContact(ih, v6Contact(0xee, 1000+i), false)
	}
	set := h.get(ih)
	same := 0
	for _, c := range set.contacts {
		if c.addr[6] == 0xee {
			same++
		}
	}
	if same != maxPeersPerV6Prefix {
		t.Fatalf("one prefix holds %d entries, want %d", same, maxPeersPerV6Prefix)
	}
	for i := 0; i < 100; i++ {
		if _, ok := set.index[v6Contact(byte(i), 1)]; !ok && byte(i) != 0xee {
			t.Fatalf("peer %d from another prefix was pushed out", i)
		}
	}
	if got := set.Size(); got != 100+maxPeersPerV6Prefix {
		t.Fatal(fmt.Sprintf("list size %d", got))
	}
}
