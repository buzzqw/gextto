package torrent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestWebseedRedirectHidesTheFirstAddress: a host that sees a Referer from
// another site may ignore the range and send the whole file.
func TestWebseedRedirectHidesTheFirstAddress(t *testing.T) {
	var referer, span string
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		referer, span = r.Header.Get("Referer"), r.Header.Get("Range")
	}))
	defer target.Close()
	first := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer first.Close()

	client := webseedHTTPClient(Config{
		WebSourcesAllowPrivate: true,
		DNSResolveTimeout:      5 * time.Second,
		WebseedDialTimeout:     5 * time.Second,
	}, nil)
	req, err := http.NewRequest(http.MethodGet, first.URL+"/file?key=secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=10-19")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if referer != "" {
		t.Errorf("Referer = %q, want none", referer)
	}
	if span != "bytes=10-19" {
		t.Errorf("Range = %q, want it kept across the redirect", span)
	}
}
