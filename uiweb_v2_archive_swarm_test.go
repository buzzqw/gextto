package gextto

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	// A link with no known hash is opened on demand: the page asks for it by
	// row id, never by URL.
	want := fmt.Sprintf("link:%d", id+1)
	if items[1]["info_hash"] != want {
		t.Fatalf("link row without hash = %v, want %s", items[1]["info_hash"], want)
	}
	if cell := v2SwarmCell(items[1]["info_hash"]); !strings.Contains(cell, fmt.Sprintf(`id="v2-swarm-l%d"`, id+1)) {
		t.Fatalf("a link row must wait for its cell, got %s", cell)
	}
	if len(data.SwarmBatches) != 2 || data.SwarmBatches[1] != fmt.Sprintf("l=%d", id+1) {
		t.Fatalf("batches = %v, want one of hashes and one of link rows", data.SwarmBatches)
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

// resetArchiveSwarmLinks empties what the link resolution learned.
func resetArchiveSwarmLinks(t *testing.T) {
	t.Helper()
	reset := func() {
		archiveSwarmMu.Lock()
		archiveSwarmLinkFailed = map[int64]time.Time{}
		archiveSwarmLinkHash = map[int64]string{}
		archiveSwarmLearnedPrivate = map[string]bool{}
		archiveSwarmMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// swarmLinkState is an archive with one `.torrent` row from source, whose
// link serves payload, and a state that may fetch from the test server.
func swarmLinkState(t *testing.T, source string, payload []byte) (*AppState, *Archive, int64, *swarmTestEngine) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)
	archive := openTestArchive(t)
	link := server.URL + "/dl/1.torrent"
	result, err := archive.db.Exec(
		"INSERT INTO archive(title,magnet,magnet_key,source,quality_score,added_at) VALUES ('Series A S01E01',?1,?2,?3,0,datetime('now'))",
		link, []byte("key-1"), source)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	cfg := DefaultConfig()
	if cfg.Settings == nil {
		cfg.Settings = map[string]string{}
	}
	cfg.Settings["web_sources_allow_private"] = "true"
	engine := &swarmTestEngine{seeders: 12, peers: 40}
	s := &AppState{torrent_engine: engine, archive: archive, engine: NewEngine()}
	s.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}
	return s, archive, id, engine
}

// TestArchiveSwarmLinkLearnsItsHash: a public `.torrent` row is opened once,
// its hash is kept in the row (the link stays) and its cell gets a count.
func TestArchiveSwarmLinkLearnsItsHash(t *testing.T) {
	resetArchiveSwarmCache(t)
	resetArchiveSwarmLinks(t)
	info := "d6:lengthi1e4:name1:xe"
	payload := []byte("d4:info" + info + "e")
	sum := sha1.Sum([]byte(info))
	hash := hex.EncodeToString(sum[:])
	s, archive, id, engine := swarmLinkState(t, "indexarr:Public Site", payload)

	w := httptest.NewRecorder()
	V2ArchiveSwarm(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/archive/swarm?l=%d", id), nil), s)
	body := w.Body.String()
	if !strings.Contains(body, fmt.Sprintf(`id="v2-swarm-l%d" hx-swap-oob="true"`, id)) || !strings.Contains(body, "≈ 12 / 40") {
		t.Fatalf("no count for the link row: %s", body)
	}
	if engine.calls.Load() != 1 {
		t.Fatalf("%d scrapes, want 1", engine.calls.Load())
	}
	var stored, link string
	if err := archive.db.QueryRow("SELECT COALESCE(magnet_hash,''), magnet FROM archive WHERE id=?1", id).Scan(&stored, &link); err != nil {
		t.Fatal(err)
	}
	if stored != hash || !strings.HasSuffix(link, "/dl/1.torrent") {
		t.Fatalf("row hash %q link %q: want the hash kept and the link unchanged", stored, link)
	}
}

// TestArchiveSwarmPrivateTorrentShowsALock: a torrent with the private flag is
// never looked up on the DHT. Its cell is a lock that says why, the hash is not
// kept (a later page would scrape it), and its source is known private from
// then on, so its other rows are not opened at all.
func TestArchiveSwarmPrivateTorrentShowsALock(t *testing.T) {
	resetArchiveSwarmCache(t)
	resetArchiveSwarmLinks(t)
	payload := []byte("d4:infod6:lengthi1e4:name1:x7:privatei1eee")
	s, archive, id, engine := swarmLinkState(t, "https://feed.example/rss", payload)

	w := httptest.NewRecorder()
	V2ArchiveSwarm(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/archive/swarm?l=%d", id), nil), s)
	body := w.Body.String()
	if !strings.Contains(body, "🔒") || !strings.Contains(body, "swarm-private") || !strings.Contains(body, "Non è un errore") {
		t.Fatalf("a private torrent must show the lock with its reason: %s", body)
	}
	if engine.calls.Load() != 0 {
		t.Fatal("a private torrent was looked up on the DHT")
	}
	var stored string
	_ = archive.db.QueryRow("SELECT COALESCE(magnet_hash,'') FROM archive WHERE id=?1", id).Scan(&stored)
	if stored != "" {
		t.Fatalf("the hash of a private torrent was kept: %s", stored)
	}
	items := []map[string]any{
		{"id": float64(id + 1), "source": "https://feed.example/rss", "magnet": "https://feed.example/dl/2.torrent"},
		{"id": float64(id + 2), "source": "https://feed.example/rss", "magnet": "magnet:?xt=urn:btih:" + strings.Repeat("d", 40)},
	}
	data := v2TableData{}
	v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1"), &data, nil, items, 2)
	for _, item := range items {
		if item["info_hash"] != archiveSwarmPrivate {
			t.Fatalf("a row of a source known private = %v, want the lock", item["info_hash"])
		}
	}
	if len(data.SwarmBatches) != 0 || !data.SwarmPrivate || !data.SwarmShown {
		t.Fatalf("batches %v private %v shown %v: private rows ask nothing, and the note explains the lock", data.SwarmBatches, data.SwarmPrivate, data.SwarmShown)
	}
}

// TestArchiveSourcePrivateMatchesSites: an archived source names a site of the
// indexer manager in several ways; the longest site title it names decides.
func TestArchiveSourcePrivateMatchesSites(t *testing.T) {
	resetArchiveSwarmLinks(t)
	titles := map[string]bool{"torrentgalaxy": false, "mircrew": true, "extto": false, "iptorrents": true, "corsaroblu (account)": true, "corsaroblu": false}
	for source, want := range map[string]bool{
		"indexarr:MirCrew":                   true,
		"indexarr:TorrentGalaxy – MIRCrewRS": false,
		"ExtTo – MIRCrew":                    false,
		"Jackett - IPTorrents":               true,
		"mircrew indexerr":                   true,
		"indexarr:CorsaroBlu (account)":      true,
		"indexarr:CorsaroBlu":                false,
		"https://feed.example/rss":           false,
		"":                                   false,
	} {
		if got := archiveSourcePrivate(titles, source); got != want {
			t.Errorf("archiveSourcePrivate(%q) = %v, want %v", source, got, want)
		}
	}
}

// TestManagerPrivacyIsPrivate: the managers' privacy words.
func TestManagerPrivacyIsPrivate(t *testing.T) {
	for value, want := range map[string]bool{"private": true, "semi-private": true, "semiPrivate": true, "public": false, "": false} {
		if got := managerPrivacyIsPrivate(value); got != want {
			t.Errorf("managerPrivacyIsPrivate(%q) = %v, want %v", value, got, want)
		}
	}
}

// TestArchiveSwarmLinkOpenedOnce: a row whose hash the archive cannot keep
// (another row already carries that torrent) is not opened again: the next
// page takes the hash learned the first time.
func TestArchiveSwarmLinkOpenedOnce(t *testing.T) {
	resetArchiveSwarmCache(t)
	resetArchiveSwarmLinks(t)
	info := "d6:lengthi1e4:name1:xe"
	sum := sha1.Sum([]byte(info))
	hash := hex.EncodeToString(sum[:])
	s, archive, id, _ := swarmLinkState(t, "indexarr:Public Site", []byte("d4:info"+info+"e"))
	if _, err := archive.db.Exec(
		"INSERT INTO archive(title,magnet,magnet_key,magnet_hash,source,quality_score,added_at) VALUES ('Series A S01E01','magnet:?xt=urn:btih:'||?1,?2,?1,'other',0,datetime('now'))",
		hash, []byte("key-2")); err != nil {
		t.Fatal(err)
	}
	V2ArchiveSwarm(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, fmt.Sprintf("/archive/swarm?l=%d", id), nil), s)
	items := []map[string]any{{"id": float64(id), "source": "indexarr:Public Site", "magnet": "http://indexer.example/dl/1.torrent"}}
	data := v2TableData{}
	v2ArchiveSwarmPrepare(s, swarmTestRequest("swarm=1"), &data, nil, items, 1)
	if items[0]["info_hash"] != hash {
		t.Fatalf("the row = %v, want the hash learned the first time instead of opening the link again", items[0]["info_hash"])
	}
}

// TestArchiveSwarmNobodyAnnouncingIsADash: a DHT that knows no peer does not
// prove the swarm is empty (a tracker-only torrent looks the same), so the cell
// says «unknown», not a zero count.
func TestArchiveSwarmNobodyAnnouncingIsADash(t *testing.T) {
	var b strings.Builder
	writeArchiveSwarmCount(&b, strings.Repeat("e", 40), false, archiveSwarmCount{}, func(s string) string { return s })
	if !strings.Contains(b.String(), ">- / -</span>") || strings.Contains(b.String(), "0 / 0") {
		t.Fatalf("an empty DHT answer must show «- / -»: %s", b.String())
	}
}
