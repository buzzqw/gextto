package main

// wanted_bench_test.go measures one render of the Series & movies page with a
// library-sized list. The snapshot path reads the state and the session once
// and computes every title from that; "per-title" reproduces the old path that
// called the per-title readers (state lock, whole session copy, regex compile)
// for every row and again for the counts.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/settings"
)

func wantedBenchDaemon(b *testing.B) *Daemon {
	b.Helper()
	store, err := settings.Load(filepath.Join(b.TempDir(), "settings.json"))
	if err != nil {
		b.Fatal(err)
	}
	d := &Daemon{
		opts: Options{Mode: ModeStandalone, Settings: store, StatePath: filepath.Join(b.TempDir(), "state.json")},
	}
	const titles = 100
	const torrents = 1000
	list := make([]wantedEntry, 0, titles)
	d.state.WantedSeen = map[string]smartEpisodes{}
	d.state.WantedTaken = map[string]smartEpisodes{}
	d.state.WantedMeta = map[string]wantedMetadata{}
	d.state.WantedSearchLast = map[string]int64{}
	d.state.WantedGapLast = map[string]int64{}
	for index := 0; index < titles; index++ {
		name := fmt.Sprintf("Title%03d Show", index)
		kind := "series"
		if index%5 == 0 {
			kind = "movie"
		}
		list = append(list, wantedEntry{Name: name, Kind: kind, Seasons: "1+", Profile: ""})
		key := wantedKey(name, 1)
		d.state.WantedSeen[key] = smartEpisodes{}
		d.state.WantedTaken[key] = smartEpisodes{}
		for ep := 1; ep <= 10; ep++ {
			token := fmt.Sprint(ep)
			d.state.WantedSeen[key][token] = 1
			if ep <= 6 {
				d.state.WantedTaken[key][token] = 1
			}
		}
		d.state.WantedSearchLast[name] = 1_700_000_000
		d.state.WantedGapLast[name] = 1_700_000_000
	}
	raw, err := json.Marshal(list)
	if err != nil {
		b.Fatal(err)
	}
	store.Set(wantedSettingKey, string(raw))
	d.snapshot = make([]torrentInfo, 0, torrents)
	for index := 0; index < torrents; index++ {
		name := fmt.Sprintf("Title%03d Show S01E%02d 1080p WEB-DL", index%titles, index%10+1)
		d.snapshot = append(d.snapshot, torrentInfo{Hash: fmt.Sprintf("%040x", index+1), Name: name, State: "seeding", Progress: 100})
	}
	return d
}

func BenchmarkWantedPageRender(b *testing.B) {
	d := wantedBenchDaemon(b)
	b.Run("snapshot-data", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			view := d.wantedViewSnapshot()
			for index, w := range view.list {
				if state := wantedTitleState(w, view.stats[index]); state == "" {
					b.Fatal("no state")
				}
			}
		}
	})
	b.Run("per-title-data", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			now := time.Now()
			list := d.wantedList()
			for _, w := range list {
				_ = d.wantedMetadataChip(w)
				_ = d.wantedNextGap(w.Name, now)
				_ = d.wantedSessionHash(w)
				stats := d.wantedStatsFor(w)
				_ = d.uiWantedStatusHTML(w, stats, "")
			}
		}
	})
	b.Run("snapshot-render", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			view := d.wantedViewSnapshot()
			if rows := d.uiWantedRowsHTMLFromView(view, ""); len(rows) == 0 {
				b.Fatal("no rows")
			}
		}
	})
}
