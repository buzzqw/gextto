package httptracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/zeebo/bencode"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bencodecheck"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
)

// BEP 31 "retry in" is an integer or "never": the integer used to make the
// whole failure undecodable, reason included.
func TestFailureWithAnyRetryIn(t *testing.T) {
	for body, want := range map[string]tracker.Error{
		"d14:failure reason9:try later8:retry ini5ee": {FailureReason: "try later", RetryIn: 5 * time.Minute},
		"d14:failure reason9:try later8:retry in1:5e": {FailureReason: "try later", RetryIn: 5 * time.Minute},
		"d14:failure reason4:gone8:retry in5:nevere":  {FailureReason: "gone", NeverRetry: true},
		"d14:failure reason4:gonee":                   {FailureReason: "gone"},
	} {
		var response announceResponse
		if err := bencodecheck.DecodeBytes([]byte(body), &response); err != nil {
			t.Errorf("%s: %v", body, err)
			continue
		}
		if got := tracker.NewError(response.FailureReason, tracker.RetryInText(response.RetryIn)); *got != want {
			t.Errorf("%s = %+v, want %+v", body, *got, want)
		}
	}
}

func TestDictionaryPeerWithoutAnIPIsSkipped(t *testing.T) {
	peers, err := parsePeersDictionary(bencode.RawMessage("ld2:ip12:peer.example4:porti6881eed2:ip11:203.0.113.54:porti6882eee"))
	if err != nil || len(peers) != 1 || peers[0].String() != "203.0.113.5:6882" {
		t.Fatalf("peers = %v, %v; want only the one with an address", peers, err)
	}
}

// A dictionary peer has a 16-byte IPv4 and the tracker's "external ip" 4 bytes.
func TestOwnAddressIsDroppedFromADictionary(t *testing.T) {
	peers, err := parsePeersDictionary(bencode.RawMessage("ld2:ip11:203.0.113.54:porti6882eee"))
	if err != nil {
		t.Fatal(err)
	}
	if kept := filterExternalIP(peers, []byte{203, 0, 113, 5}); len(kept) != 0 {
		t.Fatalf("our own address stayed in the list: %v", kept)
	}
}

func TestAnnounceTellsMissingCountsFromZero(t *testing.T) {
	for body, missing := range map[string]bool{
		"d8:completei0e10:incompletei0e8:intervali60e5:peers0:e": false,
		"d8:completei4e8:intervali60e5:peers0:e":                 true,
		"d8:intervali60e5:peers0:e":                              true,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		u, _ := url.Parse(srv.URL + "/announce")
		resp, err := New(u.String(), u, 5*time.Second, &http.Transport{}, "test", 1<<20).Announce(context.Background(), tracker.AnnounceRequest{})
		srv.Close()
		if err != nil || resp.CountsMissing != missing {
			t.Errorf("%s: %+v, %v; want missing = %v", body, resp, err, missing)
		}
	}
}
