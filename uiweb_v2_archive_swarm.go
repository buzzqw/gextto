package gextto

// uiweb_v2_archive_swarm.go draws the Archive's seed/leech column. The counts
// change by the minute, so they are never stored: the table is drawn at once
// with an empty cell per row, and the cells are filled by a few follow-up
// requests that ask the engine's DHT (a BEP 33 scrape through gx-torrent).
// They are asked only for the rows on screen and only when the operator wants
// them: the «Seed/leech» box for the page shown, or a search with few results.
// Opening the Archive alone asks nothing.
//
// A row that is only a `.torrent` link has no hash until the link is opened:
// for the rows on screen of a public source Gextto opens it once, keeps the
// hash in the row (the link stays) and counts it like a magnet. A private
// tracker's torrent (BEP 27) never uses the DHT: its cell says so with a lock
// instead of a count, and its link is never opened for this. A source is
// private when its indexer manager declares it, or once one of its torrents
// carried the private flag.

import (
	"context"
	"fmt"
	stdhtml "html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/utils"
)

const (
	// archiveSwarmAutoRows is the largest search result that gets its counts
	// without the box: a handful of rows costs a handful of scrapes.
	archiveSwarmAutoRows = 20
	// archiveSwarmBatch is how many hashes one follow-up request carries:
	// a page of 100 rows becomes five requests the browser sends together.
	archiveSwarmBatch = 20
	// archiveSwarmParallel bounds the scrapes running at once across every
	// request and browser tab.
	archiveSwarmParallel = 20
	// archiveSwarmTTL is how long a count is reused: the same search or page
	// shown again within it asks the DHT nothing.
	archiveSwarmTTL = 10 * time.Minute
	// archiveSwarmCacheMax bounds the counts kept in memory.
	archiveSwarmCacheMax = 5000
	// archiveSwarmLinksPerPage bounds the `.torrent` links one page opens;
	// the rest keep their dash until the page is shown again.
	archiveSwarmLinksPerPage = 50
	// archiveSwarmLinkParallel bounds the links opened at once: each one is
	// a download from the indexer, which fetches it from the site.
	archiveSwarmLinkParallel = 4
	// archiveSwarmLinkRetry is how long a link that could not be opened is
	// left alone.
	archiveSwarmLinkRetry = 10 * time.Minute
	// archiveSwarmPrivate and archiveSwarmLinkPrefix are the values a row's
	// info_hash cell takes for a private torrent and for a link to open.
	archiveSwarmPrivate    = "private"
	archiveSwarmLinkPrefix = "link:"
)

// archiveSwarmCount is one cached DHT answer.
type archiveSwarmCount struct {
	seeders, peers int
	failed         bool
	at             time.Time
}

var (
	archiveSwarmMu    sync.Mutex
	archiveSwarmCache = map[string]archiveSwarmCount{}
	archiveSwarmSlots = make(chan struct{}, archiveSwarmParallel)

	archiveSwarmLinkSlots = make(chan struct{}, archiveSwarmLinkParallel)
	// archiveSwarmLinkFailed holds the rows whose link failed, and when.
	archiveSwarmLinkFailed = map[int64]time.Time{}
	// archiveSwarmLinkHash holds the hash learned for a row the archive
	// could not keep it in (another row already carries that torrent), so
	// the link is not opened again on every page.
	archiveSwarmLinkHash = map[int64]string{}
	// archiveSwarmLearnedPrivate holds the sources (lower case) seen serving
	// a private torrent.
	archiveSwarmLearnedPrivate = map[string]bool{}
)

// archiveSourceTitles maps the sites behind the configured indexer managers,
// lower case, to whether each is private. It reads the managers' cached
// lists, the same the searches use.
func archiveSourceTitles(ctx context.Context, cfg *Config) map[string]bool {
	titles := map[string]bool{}
	if cfg == nil {
		return titles
	}
	for _, indexer := range cfg.Indexers {
		if !indexer.Enabled || explicitManagerKind(indexer) == "" && !strings.Contains(strings.ToLower(indexer.Name+indexer.URL), "indexarr") {
			continue
		}
		list, _ := managerIndexersCached(ctx, indexer)
		for _, item := range list {
			if title := strings.ToLower(strings.TrimSpace(item.title)); title != "" {
				titles[title] = titles[title] || item.private
			}
		}
	}
	return titles
}

// archiveSourcePrefixes are the manager labels an archived source starts
// with, from the current naming and from older versions.
var archiveSourcePrefixes = []string{"indexarr:", "jackett:", "prowlarr:", "jackett rss - ", "jackett - ", "prowlarr - "}

// archiveSourcePrivate reports whether an archived source is a private
// tracker: a source learned private, or the longest site title it names
// («TorrentGalaxy – an uploader» is the TorrentGalaxy site).
func archiveSourcePrivate(titles map[string]bool, source string) bool {
	name := strings.ToLower(strings.TrimSpace(source))
	if name == "" {
		return false
	}
	archiveSwarmMu.Lock()
	learned := archiveSwarmLearnedPrivate[name]
	archiveSwarmMu.Unlock()
	if learned {
		return true
	}
	for _, prefix := range archiveSourcePrefixes {
		if strings.HasPrefix(name, prefix) {
			name = strings.TrimSpace(name[len(prefix):])
			break
		}
	}
	best, private := 0, false
	for title, isPrivate := range titles {
		if len(title) <= best {
			continue
		}
		if name == title || strings.HasPrefix(name, title+" ") {
			best, private = len(title), isPrivate
		}
	}
	return private
}

// archiveSwarmProber is the active engine when it can scrape the DHT for a
// torrent it does not hold (gx-torrent); nil otherwise.
func archiveSwarmProber(s *AppState) TorrentEngineSwarmProbe {
	if s == nil || !s.hasTorrentEngine() {
		return nil
	}
	prober, _ := s.activeEngine().(TorrentEngineSwarmProbe)
	return prober
}

// v2ArchiveSwarmPrepare decides whether the page shows the seed/leech column
// and, when it does, adds it, gives every row its info hash (from the magnet
// or, for a `.torrent` link, from the hash the archive learned) and splits
// the hashes into the batches the page will ask for.
func v2ArchiveSwarmPrepare(s *AppState, r *http.Request, data *v2TableData, columns []uiColumn, items []map[string]any, total int) []uiColumn {
	data.Swarm = r.FormValue("swarm") == "1" || strings.EqualFold(r.FormValue("swarm"), "true")
	data.SwarmAvailable = archiveSwarmProber(s) != nil
	if !data.SwarmAvailable || len(items) == 0 {
		return columns
	}
	auto := strings.TrimSpace(data.Query) != "" && total > 0 && total <= archiveSwarmAutoRows
	if !data.Swarm && !auto {
		return columns
	}
	data.SwarmAuto = auto && !data.Swarm
	titles := archiveSourceTitles(r.Context(), latestConfig(s))
	var missing []int64
	for _, item := range items {
		if archiveSourcePrivate(titles, v2String(item["source"])) {
			item["info_hash"] = archiveSwarmPrivate
			data.SwarmPrivate = true
			continue
		}
		if hash, ok := utils.MagnetHash(v2String(item["magnet"])); ok {
			item["info_hash"] = strings.ToLower(hash)
			continue
		}
		if id, err := strconv.ParseInt(v2SelectValue(item["id"]), 10, 64); err == nil {
			missing = append(missing, id)
		}
	}
	var known map[int64]string
	if len(missing) > 0 && s.archive != nil {
		known, _ = s.archive.InfoHashesByID(missing)
	}
	links := 0
	now := time.Now()
	for _, item := range items {
		if _, done := item["info_hash"]; done {
			continue
		}
		id, err := strconv.ParseInt(v2SelectValue(item["id"]), 10, 64)
		if err != nil {
			continue
		}
		archiveSwarmMu.Lock()
		learned := archiveSwarmLinkHash[id]
		failedAt, failed := archiveSwarmLinkFailed[id]
		archiveSwarmMu.Unlock()
		if hash := known[id]; hash != "" {
			item["info_hash"] = hash
			continue
		}
		if learned != "" {
			item["info_hash"] = learned
			continue
		}
		if IsTorrentURL(v2String(item["magnet"])) && links < archiveSwarmLinksPerPage &&
			(!failed || now.Sub(failedAt) >= archiveSwarmLinkRetry) {
			item["info_hash"] = archiveSwarmLinkPrefix + strconv.FormatInt(id, 10)
			links++
		}
	}
	seen := map[string]bool{}
	var hashes, ids []string
	flush := func(param string, list *[]string, force bool) {
		if len(*list) == archiveSwarmBatch || force && len(*list) > 0 {
			data.SwarmBatches = append(data.SwarmBatches, param+"="+strings.Join(*list, ","))
			*list = nil
		}
	}
	for _, item := range items {
		value, _ := item["info_hash"].(string)
		if value == "" || value == archiveSwarmPrivate || seen[value] {
			continue
		}
		seen[value] = true
		if strings.HasPrefix(value, archiveSwarmLinkPrefix) {
			ids = append(ids, strings.TrimPrefix(value, archiveSwarmLinkPrefix))
			flush("l", &ids, false)
			continue
		}
		hashes = append(hashes, value)
		flush("h", &hashes, false)
	}
	flush("h", &hashes, true)
	flush("l", &ids, true)
	data.SwarmShown = true
	return append(columns, uiColumn{Key: "info_hash", Label: "Seed/leech", Format: "swarm"})
}

// v2SwarmCell is the empty cell a row starts with; the follow-up request
// replaces it by its id.
func v2SwarmCell(raw any) string {
	hash := strings.ToLower(v2String(raw))
	if hash == archiveSwarmPrivate {
		return archiveSwarmPrivateCell("", nil)
	}
	if id := strings.TrimPrefix(hash, archiveSwarmLinkPrefix); id != hash {
		if _, err := strconv.ParseInt(id, 10, 64); err == nil {
			return `<span class="swarm-cell muted" id="v2-swarm-l` + id + `" title="Gextto apre il link .torrent per leggerne l'hash, poi chiede alla DHT…">…</span>`
		}
	}
	if !archiveSwarmHashValid(hash) {
		return `<span class="muted" title="Senza un hash del torrent non c'è niente da contare: succede con i link .torrent che Gextto non ha ancora aperto.">—</span>`
	}
	return `<span class="swarm-cell muted" id="v2-swarm-` + hash + `" title="Seed e leech in arrivo dalla DHT…">…</span>`
}

// archiveSwarmHashValid accepts a 40-character lowercase hexadecimal hash.
func archiveSwarmHashValid(hash string) bool {
	if len(hash) != 40 {
		return false
	}
	for _, c := range hash {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// archiveSwarmLookup returns the count for hash, from the cache or from the
// DHT, waiting for a free slot so a full page never floods the engine.
func archiveSwarmLookup(ctx context.Context, prober TorrentEngineSwarmProbe, hash string, now time.Time) archiveSwarmCount {
	archiveSwarmMu.Lock()
	if cached, ok := archiveSwarmCache[hash]; ok && now.Sub(cached.at) < archiveSwarmTTL {
		archiveSwarmMu.Unlock()
		return cached
	}
	archiveSwarmMu.Unlock()
	select {
	case archiveSwarmSlots <- struct{}{}:
	case <-ctx.Done():
		return archiveSwarmCount{failed: true, at: now}
	}
	seeders, peers, err := prober.ScrapeSwarm(hash)
	<-archiveSwarmSlots
	count := archiveSwarmCount{seeders: seeders, peers: peers, failed: err != nil, at: now}
	archiveSwarmMu.Lock()
	if len(archiveSwarmCache) >= archiveSwarmCacheMax {
		for key, old := range archiveSwarmCache {
			if now.Sub(old.at) >= archiveSwarmTTL || len(archiveSwarmCache) >= archiveSwarmCacheMax {
				delete(archiveSwarmCache, key)
			}
		}
	}
	if !count.failed {
		archiveSwarmCache[hash] = count
	}
	archiveSwarmMu.Unlock()
	return count
}

// V2ArchiveSwarm answers one batch of the seed/leech column: an out-of-band
// fragment per hash that replaces the row's empty cell.
func V2ArchiveSwarm(w http.ResponseWriter, r *http.Request, s *AppState) {
	tr := func(italian string) string { return uiText(s, italian) }
	var b strings.Builder
	archiveSwarmLinks(r.Context(), s, r.FormValue("l"), &b, tr)
	var hashes []string
	seen := map[string]bool{}
	for _, part := range strings.Split(r.FormValue("h"), ",") {
		hash := strings.ToLower(strings.TrimSpace(part))
		if archiveSwarmHashValid(hash) && !seen[hash] && len(hashes) < archiveSwarmBatch {
			seen[hash] = true
			hashes = append(hashes, hash)
		}
	}
	prober := archiveSwarmProber(s)
	counts := make([]archiveSwarmCount, len(hashes))
	if prober != nil {
		now := time.Now()
		var wg sync.WaitGroup
		for i, hash := range hashes {
			wg.Add(1)
			go func(i int, hash string) {
				defer wg.Done()
				defer recoverGoroutine("archive seed/leech count")
				counts[i] = archiveSwarmLookup(r.Context(), prober, hash, now)
			}(i, hash)
		}
		wg.Wait()
	}
	for i, hash := range hashes {
		writeArchiveSwarmCount(&b, hash, prober == nil, counts[i], tr)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(b.String()))
}

// writeArchiveSwarmCount writes the out-of-band cell of one count; key is the
// hash, or "l<id>" for a row that was a link.
func writeArchiveSwarmCount(b *strings.Builder, key string, noProber bool, count archiveSwarmCount, tr func(string) string) {
	// The key is a validated hex hash or "l" plus an integer id: escaping it
	// changes nothing, and keeps the request value out of the HTML even if a
	// future caller forgets the validation.
	key = stdhtml.EscapeString(key)
	switch {
	case noProber || count.failed:
		fmt.Fprintf(b, `<span class="swarm-cell muted" id="v2-swarm-%s" hx-swap-oob="true" title="%s">?</span>`,
			key, stdhtml.EscapeString(tr("La DHT non ha risposto: riprova più tardi.")))
	case count.seeders == 0 && count.peers == 0:
		fmt.Fprintf(b, `<span class="swarm-cell muted" id="v2-swarm-%s" hx-swap-oob="true" title="%s">- / -</span>`,
			key, stdhtml.EscapeString(tr("Nessuno annuncia questo torrent sulla DHT: può essere morto, oppure vivere solo sul suo tracker.")))
	default:
		fmt.Fprintf(b, `<span class="swarm-cell" id="v2-swarm-%s" hx-swap-oob="true" title="%s">≈ %d / %d</span>`,
			key, stdhtml.EscapeString(fmt.Sprintf(tr("Stima dalla DHT: %d seed e %d leech. Non conta chi usa solo il tracker."), count.seeders, count.peers)), count.seeders, count.peers)
	}
}

// archiveSwarmPrivateCell is the cell of a private tracker's torrent: a lock
// that says this is how private torrents work, not a failure. With an id it
// is the out-of-band answer for a link that turned out private.
func archiveSwarmPrivateCell(id string, tr func(string) string) string {
	title := "Torrent di un tracker privato: non usa la DHT, quindi seed e leech li conosce solo il suo tracker. Non è un errore."
	if tr == nil {
		return `<span class="swarm-cell swarm-private muted" role="img" aria-label="` + stdhtml.EscapeString(title) + `" title="` + stdhtml.EscapeString(title) + `">🔒</span>`
	}
	title = stdhtml.EscapeString(tr(title))
	return `<span class="swarm-cell swarm-private muted" id="v2-swarm-l` + id + `" hx-swap-oob="true" role="img" aria-label="` + title + `" title="` + title + `">🔒</span>`
}

// archiveSwarmLinkResult is what opening one row's link taught.
type archiveSwarmLinkResult struct {
	id      string
	hash    string
	private bool
	failed  bool
}

// archiveSwarmLinks opens the `.torrent` links of a batch of rows (ids,
// comma-separated), keeps the hash each one reveals in its row and writes the
// rows' cells: a count, a lock for a private torrent, or a dash when the link
// could not be opened. The link and source come from the archive, never from
// the request.
func archiveSwarmLinks(ctx context.Context, s *AppState, raw string, b *strings.Builder, tr func(string) string) {
	if strings.TrimSpace(raw) == "" || s == nil || s.archive == nil {
		return
	}
	var ids []int64
	seen := map[int64]bool{}
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err == nil && id > 0 && !seen[id] && len(ids) < archiveSwarmBatch {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	cfg := latestConfig(s)
	titles := archiveSourceTitles(ctx, cfg)
	prober := archiveSwarmProber(s)
	results := make([]archiveSwarmLinkResult, len(ids))
	counts := make([]archiveSwarmCount, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id int64) {
			defer wg.Done()
			defer recoverGoroutine("archive seed/leech link")
			result := archiveSwarmOpenLink(ctx, s, cfg, titles, id)
			results[i] = result
			if result.hash != "" && !result.private && prober != nil {
				counts[i] = archiveSwarmLookup(ctx, prober, result.hash, time.Now())
			}
		}(i, id)
	}
	wg.Wait()
	for i, result := range results {
		switch {
		case result.private:
			b.WriteString(archiveSwarmPrivateCell(result.id, tr))
		case result.failed || result.hash == "":
			fmt.Fprintf(b, `<span class="swarm-cell muted" id="v2-swarm-l%s" hx-swap-oob="true" title="%s">—</span>`,
				result.id, stdhtml.EscapeString(tr("Il link .torrent non si è aperto, quindi l'hash non è noto: Gextto riprova tra qualche minuto.")))
		default:
			writeArchiveSwarmCount(b, "l"+result.id, prober == nil, counts[i], tr)
		}
	}
}

// archiveSwarmOpenLink opens one row's link, once at a time per
// archiveSwarmLinkParallel, and learns its hash and privacy.
func archiveSwarmOpenLink(ctx context.Context, s *AppState, cfg *Config, titles map[string]bool, id int64) archiveSwarmLinkResult {
	result := archiveSwarmLinkResult{id: strconv.FormatInt(id, 10)}
	fail := func() archiveSwarmLinkResult {
		archiveSwarmMu.Lock()
		if len(archiveSwarmLinkFailed) >= archiveSwarmCacheMax {
			archiveSwarmLinkFailed = map[int64]time.Time{}
		}
		archiveSwarmLinkFailed[id] = time.Now()
		archiveSwarmMu.Unlock()
		result.failed = true
		return result
	}
	link, source, err := s.archive.ListingByID(id)
	if err != nil {
		return fail()
	}
	if archiveSourcePrivate(titles, source) {
		result.private = true
		return result
	}
	if hash, ok := utils.MagnetHash(link); ok {
		result.hash = strings.ToLower(hash)
		return result
	}
	if !IsTorrentURL(link) || s.engine == nil {
		return fail()
	}
	select {
	case archiveSwarmLinkSlots <- struct{}{}:
	case <-ctx.Done():
		return fail()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	payload, magnet, err := s.engine.FetchTorrentWithConfig(fetchCtx, link, cfg)
	cancel()
	<-archiveSwarmLinkSlots
	if err != nil {
		return fail()
	}
	hash, ok := "", false
	if magnet != "" {
		hash, ok = utils.MagnetHash(magnet)
	} else if utils.TorrentPrivate(payload) {
		archiveSwarmMu.Lock()
		archiveSwarmLearnedPrivate[strings.ToLower(strings.TrimSpace(source))] = true
		archiveSwarmMu.Unlock()
		result.private = true
		return result
	} else {
		hash, ok = utils.TorrentInfoHash(payload)
	}
	hash = strings.ToLower(hash)
	if !ok || !archiveSwarmHashValid(hash) {
		return fail()
	}
	if err := s.archive.SetListingHash(id, hash); err != nil {
		logging.Debug("archive: could not keep the hash learned from a link", "error", err)
	}
	archiveSwarmMu.Lock()
	if len(archiveSwarmLinkHash) >= archiveSwarmCacheMax {
		archiveSwarmLinkHash = map[int64]string{}
	}
	archiveSwarmLinkHash[id] = hash
	archiveSwarmMu.Unlock()
	result.hash = hash
	return result
}
