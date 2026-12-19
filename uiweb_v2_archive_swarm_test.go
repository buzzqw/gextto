package gextto

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// swarmTestEngine is an engine that can scrape the DHT; only ScrapeSwarm is
// ever reached. The counter is atomic: a batch scrapes its hashes at once.
type swarmTestEngine struct {
	TorrentEngine
	seeders, peers int
	err            error
	calls          atomic.Int64
}

func (e *swarmTestEngine) ScrapeSwarm(string) (int, int, error) {
	e.calls.Add(1)
	return e.seeders, e.peers, e.err
}

// resetArchiveSwarmCache empties the shared count cache for one test.
func resetArchiveSwarmCache(t *testing.T) {
	t.Helper()
	archiveSwarmMu.Lock()
	archiveSwarmCache = map[string]archiveSwarmCount{}
	archiveSwarmMu.Unlock()
	t.Cleanup(func() {
		archiveSwarmMu.Lock()
		archiveSwarmCache = map[string]archiveSwarmCount{}
		archiveSwarmMu.Unlock()
	})
}

func swarmTestItems(n int) []map[string]any {
	items := make([]map[string]any, 0, n)
	for i := 1; i <= n; i++ {
		items = append(items, map[string]any{
			"id":     float64(i),
			"title":  fmt.Sprintf("Series A S01E%02d 1080p", i),
			"magnet": fmt.Sprintf("magnet:?xt=urn:btih:%040x&dn=x", i),
		})
	}
	return items
}

func swarmTestRequest(query string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/table?view=archive&"+query, nil)
}

// TestArchiveSwarmNotAskedForAPlainPage: opening the Archive, or paging
// through it, asks the DHT nothing.
func TestArchiveSwarmNotAskedForAPlainPage(t *testing.T) {
	s := &AppState{torrent_engine: &swarmTestEngine{}}
	data := v2TableData{}
	columns := v2ArchiveSwarmPrepare(s, swarmTestRequest(""), &data, nil, swarmTestItems(100), 50000)
	if len(columns) != 0 || len(data.SwarmBatches) != 0 {
		t.Fatalf("a plain page got the column (%d) or batches (%d)", len(columns), len(data.SwarmBatches))
	}
	if !data.SwarmAvailable {
		t.Fatal("the box must be offered when the engine can scrape")
	}
	// A search with many results is not enough either.
	data = v2TableData{Query: "series"}
	columns = v2ArchiveSwarmPrepare(s, swarmTestRequest("q=series"), &data, nil, swarmTestItems(100), 500)
	if len(columns) != 0 || len(data.SwarmBatches) != 0 {
		t.Fatal("a search with 500 results asked the DHT without the box")
	}
}

// TestArchiveSwarmAutoForAFewResults: a search with at most 20 results gets
// the counts without the box.
func TestArchiveSwarmAutoForAFewResults(t *testing.T) {
	s := &AppState{torrent_engine: &swarmTestEngine{}}
	data := v2TableData{Query: "series a"}
	items := swarmTestItems(5)
	columns := v2ArchiveSwarmPrepare(s, swarmTestRequest("q=series+a"), &data, nil, items, 5)
	if len(columns) != 1 || columns[0].Format != "swarm" {
		t.Fatalf("columns = %+v, want the seed/leech column", columns)
	}
	if !data.SwarmAuto || len(data.SwarmBatches) != 1 || strings.Count(data.SwarmBatches[0], ",") != 4 {
		t.Fatalf("auto=%v batches=%v, want one batch of five hashes", data.SwarmAuto, data.SwarmBatches)
	}
	if items[0]["info_hash"] != fmt.Sprintf("%040x", 1) {
		t.Fatalf("row hash = %v", items[0]["info_hash"])
	}
}

// TestArchiveSwarmBoxCoversThePage: with the box the rows on screen are asked
// for, in batches of archiveSwarmBatch, each hash once.
func TestArchiveSwarmBoxCoversThePage(t *testing.T) {
	s := &AppState{torrent_engine: &swarmTestEngine{}}
	data := v2TableData{}
	items := append(swarmTestItems(45), swarmTestItems(1)...) // one duplicate
	columns := v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1"), &data, nil, items, 50000)
	if len(columns) != 1 || data.SwarmAuto {
		t.Fatalf("columns=%d auto=%v", len(columns), data.SwarmAuto)
	}
	if len(data.SwarmBatches) != 3 {
		t.Fatalf("%d batches, want 3 for 45 distinct hashes", len(data.SwarmBatches))
	}
	total := 0
	for _, batch := range data.SwarmBatches {
		total += len(strings.Split(batch, ","))
	}
	if total != 45 {
		t.Fatalf("%d hashes in the batches, want 45", total)
	}
}

// TestArchiveSwarmNeedsAScrapingEngine: qBittorrent (or no engine) cannot
// scrape a torrent it does not hold: no box, no column.
func TestArchiveSwarmNeedsAScrapingEngine(t *testing.T) {
	for _, s := range []*AppState{{}, {torrent_engine: nullEngine{}}} {
		data := v2TableData{Query: "series a"}
		columns := v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1&q=series+a"), &data, nil, swarmTestItems(3), 3)
		if data.SwarmAvailable || len(columns) != 0 || len(data.SwarmBatches) != 0 {
			t.Fatalf("an engine that cannot scrape got the box or the column: %+v", data)
		}
	}
}

// TestArchiveSwarmUsesTheHashOfATorrentLink: a `.torrent` link row takes the
// info hash the archive learned for it.
func TestArchiveSwarmUsesTheHashOfATorrentLink(t *testing.T) {
	archive := openTestArchive(t)
	hash := strings.Repeat("ab", 20)
	result, err := archive.db.Exec(
		"INSERT INTO archive(title,magnet,magnet_key,magnet_hash,source,quality_score,added_at) VALUES ('Series A S01E01',?1,?2,?3,'feed',0,datetime('now'))",
		"http://indexer.example/dl/1.torrent", []byte("key-1"), strings.ToUpper(hash))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	s := &AppState{torrent_engine: &swarmTestEngine{}, archive: archive}
	items := []map[string]any{{"id": float64(id), "magnet": "http://indexer.example/dl/1.torrent"}, {"id": float64(id + 1), "magnet": "http://indexer.example/dl/2.torrent"}}
	data := v2TableData{}
	v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1"), &data, nil, items, 2)
	if items[0]["info_hash"] != hash {
		t.Fatalf("link row hash = %v, want %s", items[0]["info_hash"], hash)
	}
	if _, ok := items[1]["info_hash"]; ok {
		t.Fatal("a row with no known hash got one")
	}
	if cell := v2SwarmCell(items[1]["info_hash"]); !strings.Contains(cell, "—") {
		t.Fatalf("a row without hash must show a dash, got %s", cell)
	}
}

// TestArchiveSwarmAnswersOutOfBand: one fragment per valid hash, replacing
// the row's cell, from the cache the second time.
func TestArchiveSwarmAnswersOutOfBand(t *testing.T) {
	resetArchiveSwarmCache(t)
	engine := &swarmTestEngine{seeders: 12, peers: 40}
	s := &AppState{torrent_engine: engine}
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := "/archive/swarm?h=" + url.QueryEscape(a+","+strings.ToUpper(b)+",not-a-hash,"+a)
	for round := 0; round < 2; round++ {
		w := httptest.NewRecorder()
		V2ArchiveSwarm(w, httptest.NewRequest(http.MethodGet, target, nil), s)
		body := w.Body.String()
		for _, hash := range []string{a, b} {
			if !strings.Contains(body, `id="v2-swarm-`+hash+`" hx-swap-oob="true"`) {
				t.Fatalf("no fragment for %s: %s", hash, body)
			}
		}
		if strings.Count(body, "hx-swap-oob") != 2 || !strings.Contains(body, "≈ 12 / 40") {
			t.Fatalf("round %d body: %s", round, body)
		}
	}
	if got := engine.calls.Load(); got != 2 {
		t.Fatalf("%d scrapes, want 2: the second round must come from the cache", got)
	}
}

// TestArchiveSwarmFailureIsNotCached: a DHT that did not answer shows «?»
// and is asked again next time.
func TestArchiveSwarmFailureIsNotCached(t *testing.T) {
	resetArchiveSwarmCache(t)
	engine := &swarmTestEngine{err: errors.New("timeout")}
	s := &AppState{torrent_engine: engine}
	target := "/archive/swarm?h=" + strings.Repeat("c", 40)
	for round := 0; round < 2; round++ {
		w := httptest.NewRecorder()
		V2ArchiveSwarm(w, httptest.NewRequest(http.MethodGet, target, nil), s)
		if !strings.Contains(w.Body.String(), ">?</span>") {
			t.Fatalf("a failed scrape must show «?»: %s", w.Body.String())
		}
	}
	if got := engine.calls.Load(); got != 2 {
		t.Fatalf("%d scrapes, want 2: a failure must not be cached", got)
	}
}

// TestArchiveSwarmBatchIsBounded: one request never scrapes more than a batch.
func TestArchiveSwarmBatchIsBounded(t *testing.T) {
	resetArchiveSwarmCache(t)
	engine := &swarmTestEngine{seeders: 1}
	s := &AppState{torrent_engine: engine}
	var hashes []string
	for i := 0; i < 60; i++ {
		hashes = append(hashes, fmt.Sprintf("%040x", i+1))
	}
	w := httptest.NewRecorder()
	V2ArchiveSwarm(w, httptest.NewRequest(http.MethodGet, "/archive/swarm?h="+strings.Join(hashes, ","), nil), s)
	if got := engine.calls.Load(); got != archiveSwarmBatch {
		t.Fatalf("%d scrapes for one request, want at most %d", got, archiveSwarmBatch)
	}
}

// TestArchiveSwarmRendersBoxColumnAndLoaders: the panel offers the box, the
// links keep it across pages and sorting, and each batch becomes one hidden
// request that fills the cells.
func TestArchiveSwarmRendersBoxColumnAndLoaders(t *testing.T) {
	s := &AppState{torrent_engine: &swarmTestEngine{}}
	data := v2TableData{View: "archive", BaseView: "archive", Title: "Archivio", Search: true, Page: 1, Pages: 3, Next: 2,
		Columns: []uiColumn{{Key: "title", Label: "Titolo", Format: "truncate"}}}
	items := swarmTestItems(3)
	data.Columns = v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1"), &data, data.Columns, items, 3)
	for _, item := range items {
		row := v2TableRow{}
		for _, column := range data.Columns {
			row.Cells = append(row.Cells, v2Cell{HTML: v2FormatCell(item, column)})
		}
		data.Rows = append(data.Rows, row)
	}
	w := httptest.NewRecorder()
	v2Render(w, http.StatusOK, "v2_table_panel", data, s)
	body := w.Body.String()
	for _, want := range []string{
		`name="swarm" value="1" checked`,
		`id="v2-swarm-` + fmt.Sprintf("%040x", 1) + `"`,
		`hx-get="/archive/swarm?h=`,
		`&amp;swarm=1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the archive panel lacks %q", want)
		}
	}
}
