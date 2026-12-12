package torznab

import (
	"bytes"
	"testing"
)

// FuzzParse feeds arbitrary bytes to the Torznab XML and Prowlarr JSON parsers.
// Both read remote, untrusted bodies: they must return an error or a result
// list, never panic.
func FuzzParse(f *testing.F) {
	f.Add([]byte(`<?xml version="1.0"?><rss><channel><item><title>t</title></item></channel></rss>`))
	f.Add([]byte(`{"Results":[{"Title":"t","Size":1}]}`))
	f.Add([]byte(`&`))
	f.Add([]byte(`<rss>`))
	// Realistic fixtures from torznab_test.go: the sample Torznab feed, an
	// HTTP-200 error document, and the Prowlarr aggregate-search JSON shape
	// (magnetUrl, infoHash-only and usenet results).
	f.Add([]byte(sampleFeed))
	f.Add([]byte(`<?xml version="1.0" encoding="UTF-8"?><error code="100" description="Invalid API Key" />`))
	f.Add([]byte(`[
 {"title":"Example S02E07 1080p","size":2000000000,"seeders":40,"leechers":3,"magnetUrl":"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567","protocol":"torrent","publishDate":"2026-10-01T10:00:00Z"},
 {"title":"Example S01 pack","size":9000000000,"seeders":12,"infoHash":"ABCDEF0123456789ABCDEF0123456789ABCDEF01","downloadUrl":"http://p/dl?link=x&file=y","protocol":"torrent"},
 {"title":"Example nzb","size":1,"protocol":"usenet","downloadUrl":"http://p/nzb"}
]`))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = Parse(bytes.NewReader(b), "fuzz")
		_, _ = ParseProwlarr(bytes.NewReader(b), "fuzz")
	})
}
