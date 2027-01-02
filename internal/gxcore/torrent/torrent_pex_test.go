package torrent

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/buzzqw/gextto/internal/gxcore/internal/peerprotocol"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
)

func compactAddr(t *testing.T, addr string) string {
	t.Helper()
	a, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	var b []byte
	if tracker.IsIPv6(a) {
		b, err = tracker.NewCompactPeer6(a).MarshalBinary()
	} else {
		b, err = tracker.NewCompactPeer(a).MarshalBinary()
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestPEXCandidatesAddedOnly locks the BEP 11 fix: only "added"/"added6" become
// candidates; "dropped"/"dropped6" (peers that left) must not.
func TestPEXCandidatesAddedOnly(t *testing.T) {
	msg := peerprotocol.ExtensionPEXMessage{
		Added:   compactAddr(t, "203.0.113.5:6881"),
		Dropped: compactAddr(t, "198.51.100.9:51413"),
	}
	added4, added6 := pexCandidates(msg, false)
	if len(added4) != 1 || added4[0].Port != 6881 || added4[0].IP.String() != "203.0.113.5" {
		t.Fatalf("added4 = %v, want only the added peer", added4)
	}
	if len(added6) != 0 {
		t.Fatalf("added6 = %v, want none", added6)
	}
}

// TestPEXCandidatesAreCappedPerMessage: one ut_pex message can carry tens
// of thousands of addresses, and absorbing them all sorts and evicts on the
// torrent run loop per message. The candidates are truncated where they are
// decoded, before they reach the address list.
func TestPEXCandidatesAreCappedPerMessage(t *testing.T) {
	var added strings.Builder
	for i := range 600 {
		added.WriteString(compactAddr(t, fmt.Sprintf("203.0.113.5:%d", 10000+i)))
	}
	var added6 strings.Builder
	for i := range 600 {
		added6.WriteString(compactAddr(t, fmt.Sprintf("[2001:db8::1]:%d", 10000+i)))
	}
	added4, got6 := pexCandidates(peerprotocol.ExtensionPEXMessage{Added: added.String(), Added6: added6.String()}, false)
	if len(added4) != maxPEXCandidatesPerList {
		t.Fatalf("added4 = %d candidates, want the %d cap", len(added4), maxPEXCandidatesPerList)
	}
	if len(got6) != maxPEXCandidatesPerList {
		t.Fatalf("added6 = %d candidates, want the %d cap", len(got6), maxPEXCandidatesPerList)
	}
}

// TestPEXCandidatesMalformedAndV6 checks that a malformed "added" does not
// discard the valid "added6" list, and that dropped6 is ignored.
func TestPEXCandidatesMalformedAndV6(t *testing.T) {
	msg := peerprotocol.ExtensionPEXMessage{
		Added:    "bad", // length not a multiple of 6: decode error, skipped
		Added6:   compactAddr(t, "[2001:db8::1]:6881"),
		Dropped6: compactAddr(t, "[2001:db8::2]:6881"),
	}
	added4, added6 := pexCandidates(msg, false)
	if len(added4) != 0 {
		t.Fatalf("added4 = %v, want none", added4)
	}
	if len(added6) != 1 || added6[0].IP.String() != "2001:db8::1" || added6[0].Port != 6881 {
		t.Fatalf("added6 = %v, want only the added v6 peer", added6)
	}
}

// TestPEXCandidatesSkipSeeds: a seeding torrent does not spend its few dials
// on peers the sender already flagged as seeds; a flag list that does not match
// the addresses is ignored.
func TestPEXCandidatesSkipSeeds(t *testing.T) {
	msg := peerprotocol.ExtensionPEXMessage{
		Added:   compactAddr(t, "203.0.113.5:1") + compactAddr(t, "203.0.113.6:2"),
		AddedF:  "\x12\x10",
		Added6:  compactAddr(t, "[2001:db8::1]:3"),
		Added6F: "\x02",
	}
	if a4, a6 := pexCandidates(msg, false); len(a4) != 2 || len(a6) != 1 {
		t.Fatalf("downloading: %v %v, want every peer", a4, a6)
	}
	if a4, a6 := pexCandidates(msg, true); len(a4) != 1 || a4[0].Port != 2 || len(a6) != 0 {
		t.Fatalf("seeding: %v %v, want the one leecher", a4, a6)
	}
	msg.AddedF = "\x02"
	if a4, _ := pexCandidates(msg, true); len(a4) != 2 {
		t.Fatalf("mismatched flags: %v, want both peers", a4)
	}
}
