package gextto

import (
	"strings"
	"testing"
)

// TestTorrentOriginsFor pins the targeted origin lookup: only the requested
// hashes come back, matching is case-insensitive, duplicates and blanks are
// ignored, and the categories agree with the full TorrentOrigins scan.
func TestTorrentOriginsFor(t *testing.T) {
	db := newTestDB(t)
	insert := func(hash, source, kind, tag string) {
		if _, err := db.db.Exec("INSERT INTO torrent_meta(hash,source,kind,tag,status,updated_at) VALUES (?1,?2,?3,?4,'completed',datetime('now'))", hash, source, kind, tag); err != nil {
			t.Fatal(err)
		}
	}
	insert("AAAA1111", "TrackerA", "movie", "")
	insert("BBBB2222", "TrackerB", "comic", "")
	insert("CCCC3333", "", "", "comic")
	insert("DDDD4444", "TrackerD", "series", "")
	wantComic := "BBBB2222"

	origins, err := db.TorrentOriginsFor([]string{"aaaa1111", "BBBB2222", "cccc3333", "missing", "", "AAAA1111"})
	if err != nil {
		t.Fatal(err)
	}
	if len(origins) != 3 {
		t.Fatalf("origins = %v, want the 3 requested known hashes", origins)
	}
	if got := origins["aaaa1111"]; got.Source != "TrackerA" || got.Category != "movie" {
		t.Fatalf("aaaa1111 = %+v, want TrackerA/movie", got)
	}
	if got := origins[strings.ToLower(wantComic)]; got.Category != "comic" {
		t.Fatalf("comic by kind = %+v", got)
	}
	if got := origins["cccc3333"]; got.Category != "comic" {
		t.Fatalf("comic by tag = %+v", got)
	}
	if _, ok := origins["dddd4444"]; ok {
		t.Fatal("an unrequested hash must not be returned")
	}

	empty, err := db.TorrentOriginsFor(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("TorrentOriginsFor(nil) = %v, %v; want empty", empty, err)
	}

	// The targeted answer agrees with the full cached scan on the subset.
	full, err := db.TorrentOrigins()
	if err != nil {
		t.Fatal(err)
	}
	for hash, origin := range origins {
		if full[hash] != origin {
			t.Fatalf("origin for %s: targeted %+v vs full %+v", hash, origin, full[hash])
		}
	}
}
