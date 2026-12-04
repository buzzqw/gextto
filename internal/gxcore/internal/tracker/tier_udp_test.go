package tracker

import (
	"strings"
	"testing"
)

// TestPreferUDPWithinTheTier: the UDP tracker of a host goes before its HTTP
// tracker; other members keep their order and a UDP member already first, or
// without an HTTP twin, does not move.
func TestPreferUDPWithinTheTier(t *testing.T) {
	order := func(urls ...string) string {
		trackers := make([]Tracker, len(urls))
		for i, u := range urls {
			trackers[i] = &scriptedTracker{url: u}
		}
		var got []string
		for _, trk := range preferUDP(trackers) {
			got = append(got, trk.URL())
		}
		return strings.Join(got, " ")
	}
	cases := []struct{ in, want []string }{
		{
			[]string{"https://a.example/announce", "http://b.example/announce", "udp://a.example:6969/announce"},
			[]string{"udp://a.example:6969/announce", "https://a.example/announce", "http://b.example/announce"},
		},
		{
			[]string{"udp://a.example:1/announce", "http://a.example/announce"},
			[]string{"udp://a.example:1/announce", "http://a.example/announce"},
		},
		{
			[]string{"http://b.example/announce", "udp://c.example:1/announce", "http://a.example/announce"},
			[]string{"http://b.example/announce", "udp://c.example:1/announce", "http://a.example/announce"},
		},
	}
	for _, c := range cases {
		if got := order(c.in...); got != strings.Join(c.want, " ") {
			t.Errorf("preferUDP(%v) = %s", c.in, got)
		}
	}
}
