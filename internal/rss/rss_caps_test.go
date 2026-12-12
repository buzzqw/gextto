package rss

import (
	"strings"
	"testing"
)

func rssItemXML(title, link string) string {
	return "<item><title>" + title + "</title><link>" + link + "</link></item>"
}

func TestParseCapsItemCount(t *testing.T) {
	var body strings.Builder
	body.WriteString("<rss><channel>")
	for i := 0; i < maxRSSItems+50; i++ {
		body.WriteString(rssItemXML("Release", "magnet:?xt=urn:btih:abcdef"))
	}
	body.WriteString("</channel></rss>")
	items, rows, err := parseCounted(strings.NewReader(body.String()), "test")
	if err != nil {
		t.Fatal(err)
	}
	if rows <= maxRSSItems {
		t.Fatalf("rows = %d, want the count to stop at the cap (%d)", rows, maxRSSItems)
	}
	if len(items) > maxRSSItems {
		t.Fatalf("kept %d items, want at most %d", len(items), maxRSSItems)
	}
}

func TestParseTruncatesDescription(t *testing.T) {
	long := strings.Repeat("x", maxRSSDescriptionBytes+4096)
	body := "<rss><channel><item><title>Release</title><link>magnet:?xt=urn:btih:abcdef</link><description>" +
		long + "</description></item></channel></rss>"
	items, err := Parse(strings.NewReader(body), "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if len(items[0].Description) > maxRSSDescriptionBytes {
		t.Fatalf("description = %d bytes, want at most %d", len(items[0].Description), maxRSSDescriptionBytes)
	}
}
