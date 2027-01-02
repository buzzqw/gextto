package httptracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"github.com/zeebo/bencode"
)

func TestScrapeURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://tracker.example/announce", "http://tracker.example/scrape"},
		{"http://tracker.example/announce?passkey=abc", "http://tracker.example/scrape?passkey=abc"},
		{"http://tracker.example", "http://tracker.example/scrape"},
		{"http://tracker.example/x/announce.php?passkey=abc", "http://tracker.example/x/scrape.php?passkey=abc"},
		{"http://tracker.example/foo", "http://tracker.example/foo/scrape"},
	}
	for _, c := range cases {
		if got := scrapeURL(c.in); got != c.want {
			t.Errorf("scrapeURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHTTPScrape(t *testing.T) {
	hash := [20]byte{}
	for i := range hash {
		hash[i] = byte(i + 1)
	}

	var gotPath, gotHash string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHash = r.URL.Query().Get("info_hash")
		resp := scrapeResponse{Files: map[string]scrapeFile{
			string(hash[:]): {Complete: 7, Incomplete: 3, Downloaded: 42},
		}}
		body, err := bencode.EncodeBytes(resp)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/announce")
	tr := New(srv.URL+"/announce", u, 5*time.Second, &http.Transport{}, "test", 1<<20)

	resp, err := tr.Scrape(context.Background(), tracker.ScrapeRequest{Torrent: tracker.Torrent{InfoHash: hash}})
	if err != nil {
		t.Fatalf("Scrape: %s", err)
	}
	if gotPath != "/scrape" {
		t.Errorf("scrape path = %q, want /scrape", gotPath)
	}
	if gotHash != string(hash[:]) {
		t.Errorf("info_hash = %q, want the raw info hash", gotHash)
	}
	if resp.Seeders != 7 || resp.Leechers != 3 || resp.Downloaded != 42 {
		t.Errorf("got seeders=%d leechers=%d downloaded=%d", resp.Seeders, resp.Leechers, resp.Downloaded)
	}
}

func TestHTTPScrapeFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, _ := bencode.EncodeBytes(scrapeResponse{FailureReason: "scrape disabled"})
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/announce")
	tr := New(srv.URL+"/announce", u, 5*time.Second, &http.Transport{}, "test", 1<<20)

	_, err := tr.Scrape(context.Background(), tracker.ScrapeRequest{})
	if err == nil {
		t.Fatal("expected an error")
	}
	terr, ok := err.(*tracker.Error)
	if !ok || terr.FailureReason != "scrape disabled" {
		t.Fatalf("got %#v, want a tracker.Error with the failure reason", err)
	}
}

// TestHTTPAnnounceIntervalSanitized: the interval of an announce reply is
// stranger data. A negative one becomes zero (the announcer then keeps its
// default pace), a value past a week is capped, and a value larger than int32
// no longer makes the whole reply undecodable.
func TestHTTPAnnounceIntervalSanitized(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		want time.Duration
	}{
		{"negative", map[string]any{"interval": int64(-60)}, 0},
		{"huge", map[string]any{"interval": int64(1)<<32 + 1}, tracker.MaxAnnounceInterval},
		{"normal", map[string]any{"interval": int64(1800)}, 30 * time.Minute},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			body, _ := bencode.EncodeBytes(c.body)
			_, _ = w.Write(body)
		}))

		u, _ := url.Parse(srv.URL + "/announce")
		tr := New(srv.URL+"/announce", u, 5*time.Second, &http.Transport{}, "test", 1<<20)

		resp, err := tr.Announce(context.Background(), tracker.AnnounceRequest{
			Torrent: tracker.Torrent{InfoHash: [20]byte{1}, PeerID: [20]byte{2}, Port: 6881},
		})
		if err != nil {
			srv.Close()
			t.Fatalf("%s: Announce: %v", c.name, err)
		}
		if resp.Interval != c.want {
			t.Errorf("%s: interval = %v, want %v", c.name, resp.Interval, c.want)
		}
		srv.Close()
	}
}

// TestHTTPAnnouncePublishesIPv6: the BEP 7 "ipv6" parameter carries the
// address a tracker reachable over IPv4 cannot see, and it is absent when the
// session has none to publish.
func TestHTTPAnnouncePublishesIPv6(t *testing.T) {
	cases := []struct {
		name string
		ipv6 string
		want string
	}{
		{"published", "2001:db8::10", "2001:db8::10"},
		{"none", "", ""},
	}
	for _, c := range cases {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query().Get("ipv6")
			body, _ := bencode.EncodeBytes(map[string]any{"interval": int64(1800)})
			_, _ = w.Write(body)
		}))

		u, _ := url.Parse(srv.URL + "/announce")
		tr := New(srv.URL+"/announce", u, 5*time.Second, &http.Transport{}, "test", 1<<20)
		_, err := tr.Announce(context.Background(), tracker.AnnounceRequest{
			Torrent: tracker.Torrent{InfoHash: [20]byte{1}, PeerID: [20]byte{2}, Port: 6881, IPv6: c.ipv6},
		})
		if err != nil {
			srv.Close()
			t.Fatalf("%s: Announce: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: ipv6 = %q, want %q", c.name, got, c.want)
		}
		srv.Close()
	}
}

// TestHTTPAnnounceDropsTheURLFragment: a tracker address that comes with a
// "#…" part is still announced with its parameters in the query. Appending them
// after the fragment would put them inside it, and the tracker would be asked
// with no info hash at all.
func TestHTTPAnnounceDropsTheURLFragment(t *testing.T) {
	var gotHash, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHash = r.URL.Query().Get("info_hash")
		body, _ := bencode.EncodeBytes(map[string]any{"interval": int64(1800)})
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	raw := srv.URL + "/announce#some-fragment"
	u, _ := url.Parse(raw)
	tr := New(raw, u, 5*time.Second, &http.Transport{}, "test", 1<<20)
	if _, err := tr.Announce(context.Background(), tracker.AnnounceRequest{
		Torrent: tracker.Torrent{InfoHash: [20]byte{1}, PeerID: [20]byte{2}, Port: 6881},
	}); err != nil {
		t.Fatalf("Announce: %v", err)
	}
	if gotPath != "/announce" {
		t.Errorf("path = %q, want /announce", gotPath)
	}
	if gotHash == "" {
		t.Fatal("the tracker received no info_hash: the fragment swallowed the query")
	}
}

// TestHTTPAnnounceFailureRetryIn checks that the BEP 31 "retry in" value from an
// announce failure is carried through the HTTP tracker: a number of minutes, or
// the "never" flag.
func TestHTTPAnnounceFailureRetryIn(t *testing.T) {
	cases := []struct {
		retryIn string
		want    time.Duration
		never   bool
	}{
		{"10", 10 * time.Minute, false},
		{"never", 0, true},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			body, _ := bencode.EncodeBytes(announceResponse{
				FailureReason: "unregistered torrent",
				RetryIn:       bencodedText(c.retryIn),
			})
			_, _ = w.Write(body)
		}))

		u, _ := url.Parse(srv.URL + "/announce")
		tr := New(srv.URL+"/announce", u, 5*time.Second, &http.Transport{}, "test", 1<<20)

		_, err := tr.Announce(context.Background(), tracker.AnnounceRequest{
			Torrent: tracker.Torrent{InfoHash: [20]byte{1}, PeerID: [20]byte{2}, Port: 6881},
		})
		terr, ok := err.(*tracker.Error)
		if !ok {
			srv.Close()
			t.Fatalf("retry in %q: got %#v, want a tracker.Error", c.retryIn, err)
		}
		if terr.FailureReason != "unregistered torrent" {
			t.Errorf("retry in %q: failure reason = %q", c.retryIn, terr.FailureReason)
		}
		if terr.RetryIn != c.want || terr.NeverRetry != c.never {
			t.Errorf("retry in %q: RetryIn=%v NeverRetry=%v, want %v/%v",
				c.retryIn, terr.RetryIn, terr.NeverRetry, c.want, c.never)
		}
		srv.Close()
	}
}

// bencodedText is s as a tracker sends it, nil when the key is missing.
func bencodedText(s string) bencode.RawMessage {
	if s == "" {
		return nil
	}
	return bencode.RawMessage(strconv.Itoa(len(s)) + ":" + s)
}

// TestHTTPAnnounceEscapesTheTrackerID: the id a tracker hands out goes back to
// it as one value, whatever characters it contains.
func TestHTTPAnnounceEscapesTheTrackerID(t *testing.T) {
	const id = "a b&left=0#x"
	u, _ := url.Parse("http://tracker.example/announce")
	tr := New(u.String(), u, time.Second, &http.Transport{}, "test", 1<<20)
	tr.trackerID = id
	got, err := url.Parse(tr.announceQuery(tracker.AnnounceRequest{Torrent: tracker.Torrent{BytesLeft: 7}}))
	if err != nil {
		t.Fatal(err)
	}
	q := got.Query()
	if q.Get("trackerid") != id || len(q["left"]) != 1 || q.Get("key") == "" {
		t.Fatalf("query = %v, want the tracker id as one value", q)
	}
}
