package gextto

// uiweb_v2_archive_swarm.go draws the Archive's seed/leech column. The counts
// change by the minute, so they are never stored: the table is drawn at once
// with an empty cell per row, and the cells are filled by a few follow-up
// requests that ask the engine's DHT (a BEP 33 scrape through gx-torrent).
// They are asked only for the rows on screen and only when the operator wants
// them: the «Seed/leech» box for the page shown, or a search with few results.
// Opening the Archive alone asks nothing.

import (
	"context"
	"fmt"
	stdhtml "html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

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
)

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
	var missing []int64
	for _, item := range items {
		if hash, ok := utils.MagnetHash(v2String(item["magnet"])); ok {
			item["info_hash"] = strings.ToLower(hash)
			continue
		}
		if id, err := strconv.ParseInt(v2SelectValue(item["id"]), 10, 64); err == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 && s.archive != nil {
		if known, err := s.archive.InfoHashesByID(missing); err == nil {
			for _, item := range items {
				id, _ := strconv.ParseInt(v2SelectValue(item["id"]), 10, 64)
				if hash := known[id]; hash != "" {
					item["info_hash"] = hash
				}
			}
		}
	}
	seen := map[string]bool{}
	var batch []string
	for _, item := range items {
		hash, _ := item["info_hash"].(string)
		if hash == "" || seen[hash] {
			continue
		}
		seen[hash] = true
		batch = append(batch, hash)
		if len(batch) == archiveSwarmBatch {
			data.SwarmBatches = append(data.SwarmBatches, strings.Join(batch, ","))
			batch = nil
		}
	}
	if len(batch) > 0 {
		data.SwarmBatches = append(data.SwarmBatches, strings.Join(batch, ","))
	}
	return append(columns, uiColumn{Key: "info_hash", Label: "Seed/leech", Format: "swarm"})
}

// v2SwarmCell is the empty cell a row starts with; the follow-up request
// replaces it by its id.
func v2SwarmCell(raw any) string {
	hash := strings.ToLower(v2String(raw))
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
	tr := func(italian string) string { return uiText(s, italian) }
	var b strings.Builder
	for i, hash := range hashes {
		count := counts[i]
		switch {
		case prober == nil || count.failed:
			fmt.Fprintf(&b, `<span class="swarm-cell muted" id="v2-swarm-%s" hx-swap-oob="true" title="%s">?</span>`,
				hash, stdhtml.EscapeString(tr("La DHT non ha risposto: riprova più tardi.")))
		case count.seeders == 0 && count.peers == 0:
			fmt.Fprintf(&b, `<span class="swarm-cell muted" id="v2-swarm-%s" hx-swap-oob="true" title="%s">0 / 0</span>`,
				hash, stdhtml.EscapeString(tr("Nessuno annuncia questo torrent sulla DHT: può essere morto, oppure vivere solo sul suo tracker.")))
		default:
			fmt.Fprintf(&b, `<span class="swarm-cell" id="v2-swarm-%s" hx-swap-oob="true" title="%s">≈ %d / %d</span>`,
				hash, stdhtml.EscapeString(fmt.Sprintf(tr("Stima dalla DHT: %d seed e %d leech. Non conta chi usa solo il tracker."), count.seeders, count.peers)), count.seeders, count.peers)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(b.String()))
}
