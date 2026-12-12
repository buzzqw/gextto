package gextto

// engine.go implements the core module: the scrape/search engine that fans
// a cycle out to HTML/RSS feeds, Torznab indexers and web engines, applies the
// global filters and reports the per-source outcome.
//
// Cross-module calls rely on the sibling implements `rss.go` (`FetchFeed`,
// `FetchTorznabFlareSolverr`) and `websearch.go` (`SearchWithTimeout`); see the
// note at the bottom of this file for the exact signatures.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/cache"
	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/rules"
	"github.com/buzzqw/gextto/internal/utils"
)

// Engine fans a scrape or a single title search out to every configured
// source. `db` is optional: `nil` in read-only tools that never touch the
// archive database.
type Engine struct {
	client *http.Client
	db     *Database
}

func seriesExternalIDs(series *SeriesConfig) [][2]string {
	if series == nil {
		return nil
	}
	ids := make([][2]string, 0, 2)
	if value := strings.TrimSpace(series.TvdbID); value != "" {
		ids = append(ids, [2]string{"tvdbid", value})
	}
	if value := strings.TrimSpace(series.TmdbID); value != "" {
		ids = append(ids, [2]string{"tmdbid", value})
	}
	return ids
}

// Concurrency and timeout budgets, copied verbatim .
const (
	queryConcurrency    = 6
	feedConcurrency     = 4
	feedFetchBudget     = 75 * time.Second
	manualSearchTimeout = 15 * time.Second // per web source in a manual search
	// A full library can take several minutes: keep the operator informed while
	// bounded title searches are still in flight, without logging every title.
	searchProgressInterval = time.Minute
)

// indexerRequestTimeout bounds a single indexer/manager request. It is shorter
// than automaticSearchTimeout so that one slow source fails on its own while the
// healthy sources still return their results, instead of consuming the whole
// search budget. (With a 25s budget the 45s indexer limit was never reached: a
// MirCrew on-demand answer was cut at 25s and only arrived one cycle later.)
var (
	// automaticSearchTimeout bounds one title search across every source; it
	// is longer than the longest per-source limit, so each source can use its
	// own.
	automaticSearchTimeout = 100 * time.Second
	// 45s: enough for the MirCrew indexer, which may search its forum and thank
	// a topic on an on-demand query before answering.
	indexerRequestTimeout = 45 * time.Second
	// managerRequestTimeout is the limit for a Jackett/Prowlarr aggregate. The
	// manager serves each of its indexers one search at a time and answers when
	// the slowest has: measured on 2026-10-17, six concurrent title searches
	// each waited 24.6 s behind a 3.9 s/search indexer, and a full cycle
	// queues more than that, so 45 s cut answers that were on their way.
	managerRequestTimeout = 90 * time.Second
)

// NewEngine builds the default engine, mirroring `Engine::new`.
func NewEngine() *Engine {
	return &Engine{
		client: &http.Client{Timeout: 75 * time.Second},
	}
}

// WithDB binds the engine to the archive database so provider backoff survives
// restarts and is shared with the rest of the daemon.
func (e *Engine) WithDB(db *Database) *Engine {
	return &Engine{client: NewEngine().client, db: db}
}

// FetchTorrent downloads a `.torrent` file or resolves a magnet redirect from a
// feed that does not expose a magnet directly. Returns either the torrent file
// bytes or the target magnet link. The full URL is never logged: it can carry a
// passkey. Without a configuration no host is trusted, so the fetch goes
// through the public-address dial guard and safeRedirect like any other
// feed-chosen link; callers that know the configured feeds and indexers pass
// them with FetchTorrentWithConfig.
func (e *Engine) FetchTorrent(ctx context.Context, rawURL string) ([]byte, string, error) {
	return e.FetchTorrentWithConfig(ctx, rawURL, nil)
}

// FetchTorrentWithConfig is FetchTorrent with the operator's configuration:
// a link on a configured feed or indexer host may reach a private address
// (a Jackett or Prowlarr on the LAN), every other hop passes the public dial
// guard, and redirects never downgrade HTTPS or carry credentials to another
// origin (safeRedirect).
func (e *Engine) FetchTorrentWithConfig(ctx context.Context, rawURL string, cfg *Config) ([]byte, string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if strings.HasPrefix(rawURL, "magnet:?") {
		return nil, rawURL, nil
	}
	var redirectedMagnet string
	client := &http.Client{
		Timeout:   90 * time.Second,
		Transport: torrentFetchTransport(cfg, rawURL),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL != nil && strings.EqualFold(req.URL.Scheme, "magnet") {
				redirectedMagnet = req.URL.String()
				return http.ErrUseLastResponse
			}
			return safeRedirect(req, via)
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "gextto/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if redirectedMagnet != "" {
		return nil, redirectedMagnet, nil
	}
	if loc := resp.Header.Get("Location"); loc != "" && strings.HasPrefix(strings.TrimSpace(loc), "magnet:?") {
		return nil, strings.TrimSpace(loc), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		host := "feed"
		if parsed, err := url.Parse(rawURL); err == nil && parsed.Host != "" {
			// Host and port: all the indexers can share one address (e.g.
			// 192.168.1.161 with Jackett on 9117 and Prowlarr on 9696), so the
			// hostname alone does not say which one answered. The path and
			// query are left out: they carry the API key.
			host = parsed.Host
		}
		reason := torrentFetchFailureReason(resp.Body)
		if torrentFetchTransient(resp.StatusCode, reason) {
			// The source knows the release but cannot serve it right now:
			// mircrew answers 404 "no magnet for this request" for a topic
			// whose magnet it has not stored (the first post must be thanked),
			// and 502 when its login needs renewing. That is not a dead link.
			return nil, "", fmt.Errorf("%w: HTTP %d from %s: %s", errTorrentNotAvailable, resp.StatusCode, host, reason)
		}
		if reason != "" {
			// The proxy's own words ("MirCrew login failed: …") say what to do;
			// a bare status code makes the operator guess.
			return nil, "", fmt.Errorf("HTTP %d fetching torrent from %s: %s", resp.StatusCode, host, reason)
		}
		return nil, "", fmt.Errorf("HTTP %d fetching torrent from %s", resp.StatusCode, host)
	}
	payload, err := readLimitedBodyHint(resp.Body, maxFeedResponseBytes, resp.ContentLength)
	if err != nil {
		return nil, "", err
	}
	trimmedPayload := strings.TrimSpace(string(payload))
	if strings.HasPrefix(trimmedPayload, "magnet:?") {
		return nil, trimmedPayload, nil
	}
	return payload, "", nil
}

// errTorrentNotAvailable marks a link the source knows but cannot serve right
// now: mircrew answers 404 "no magnet for this request" for a topic whose
// magnet it has not stored (the first post must be thanked), and 502 when its
// login needs renewing. Neither means the link is dead: it must stay eligible
// and must not be quarantined.
var errTorrentNotAvailable = errors.New("torrent not available yet")

// torrentFetchTransient reports whether the source's own answer is "not now"
// rather than "this link is dead". A login is a whole-source condition: it
// fails every link the source serves until it works again, and the link itself
// is fine, so a login the source names in any form ("login failed: credenziali
// rifiutate" from mircrew, "site requires a login" or "site returned a login
// page" from an aggregator such as indexarr) must not quarantine the release.
func torrentFetchTransient(status int, reason string) bool {
	lower := strings.ToLower(reason)
	if status == http.StatusNotFound && strings.Contains(lower, "no magnet") {
		return true
	}
	return strings.Contains(lower, "login") ||
		strings.Contains(lower, "log in") ||
		strings.Contains(lower, "credenziali")
}

// torrentFetchFailureReason is the readable cause a failed `.torrent` download
// carried in its body. A proxy indexer such as mircrew answers 502 with a
// sentence ("magnet not available: MirCrew login failed: credenziali rifiutate
// o verifica richiesta") that tells the operator to sign in again; a bare status
// code does not. The text is flattened to one line, redacted and bounded: the
// body can be a long HTML error page and must never carry a credential into the
// log.
func torrentFetchFailureReason(body io.Reader) string {
	if body == nil {
		return ""
	}
	payload, err := io.ReadAll(io.LimitReader(body, 4<<10))
	if err != nil && len(payload) == 0 {
		return ""
	}
	// A Torznab error (indexarr, Jackett) is reduced to its code and
	// description: the raw XML only makes the log line unreadable.
	if torznabError := TorznabError(string(payload)); torznabError != "" {
		return boundReason(utils.RedactURLSecrets(torznabError), torrentFetchReasonLimit)
	}
	reason := strings.Join(strings.Fields(strings.ToValidUTF8(string(payload), " ")), " ")
	reason = strings.TrimSpace(utils.RedactURLSecrets(reason))
	return boundReason(reason, torrentFetchReasonLimit)
}

// ScrapeAll scans every configured feed and then searches every enabled series
// and movie on the Torznab indexers and web engines, returning the unique
// releases that survive the global filters.
func (e *Engine) ScrapeAll(ctx context.Context, cfg *Config) ([]models.Release, []models.CycleSourceStat, error) {
	return e.ScrapeAllDomain(ctx, cfg, nil)
}

// ScrapeAllDomain is ScrapeAll with the online title search restricted to one
// domain (`series` or `movies`); a nil domain means "full". The feeds are still
// read whole because they fill the shared local archive, but a movies-only
// cycle must not spend minutes querying the indexers for every enabled series
// only to discard those releases afterwards: the domain filter runs before the
// search, not after it.
func (e *Engine) ScrapeAllDomain(ctx context.Context, cfg *Config, domain *string) ([]models.Release, []models.CycleSourceStat, error) {
	var all []models.Release
	maxPages := cfg.FeedMaxPages()
	maxAgeDays := cfg.MaxReleaseAgeDays
	oldRatio := cfg.StopOnOldPageRatio()
	// Each cycle reports only its own sources: drop anything accumulated since
	// the previous drain (e.g. manual searches from the UI).
	_ = logging.TakeSourceStats()
	logging.Info(fmt.Sprintf("🔎 Reading %s…", countLabel(int64(len(cfg.FeedURLs)), "feed", "feeds")))

	// Feed fan-out, bounded by `feedConcurrency`, scheduled in config order.
	feedResults := make([][]models.Release, len(cfg.FeedURLs))
	var feedWG sync.WaitGroup
	feedSem := make(chan struct{}, feedConcurrency)
	for i, feedURL := range cfg.FeedURLs {
		feedWG.Add(1)
		feedSem <- struct{}{}
		go func(index int, rawURL string) {
			defer recoverGoroutine("feed scrape")
			defer feedWG.Done()
			defer func() { <-feedSem }()
			feedResults[index] = e.scrapeFeed(ctx, cfg, rawURL, maxPages, maxAgeDays, oldRatio)
		}(i, feedURL)
	}
	feedWG.Wait()
	// One allocation of the exact size instead of growing the combined slice
	// one feed at a time: the copies are a large share of a cycle's churn.
	feedTotal := 0
	for _, items := range feedResults {
		feedTotal += len(items)
	}
	all = make([]models.Release, 0, feedTotal)
	for _, items := range feedResults {
		all = append(all, items...)
	}

	// One readable summary instead of one line per feed.
	feedsReleases := len(all)
	feedStats := logging.TakeSourceStats()
	breakdown := sourceBreakdown(feedStats)
	if breakdown == "" {
		breakdown = "none"
	}
	logging.Info(fmt.Sprintf("🌐 Feeds read: %s found (%s)",
		countLabel(int64(feedsReleases), "release", "releases"), breakdown))
	// Persist the detail-page cache right after the feed phase: the indexer
	// searches below can take minutes, and a restart would otherwise throw away
	// every magnet resolved in this cycle.
	cache.Save()

	if !cfg.ShouldSearchTitlesInCycle() {
		logging.Debug(fmt.Sprintf(
			"online title search skipped (%d feeds provide releases for the local archive)",
			len(cfg.FeedURLs),
		))
	} else {
		// Build the per-target search list.
		type searchTarget struct {
			Query string
			IDs   [][2]string
			Type  string
		}
		var targets []searchTarget
		seenTargets := map[string]struct{}{}
		for _, series := range cfg.Series {
			if domainIs(domain, "movies") || !series.Enabled {
				continue
			}
			// Pass the real external ids to Torznab: `tvdbid` with the TVDB id and
			// `tmdbid` with the TMDB id.
			ids := seriesExternalIDs(&series)
			queries := append([]string{series.Name}, series.MatchAliases()...)
			for _, query := range queries {
				query = strings.TrimSpace(query)
				if query == "" {
					continue
				}
				key := strings.ToLower(query)
				if _, exists := seenTargets[key]; exists {
					continue
				}
				seenTargets[key] = struct{}{}
				targets = append(targets, searchTarget{Query: query, IDs: ids, Type: searchTypeTV})
			}
		}
		for _, movie := range cfg.Movies {
			if domainIs(domain, "series") || !movie.Enabled {
				continue
			}
			// A film monitored under its Chinese (or any localized) title is
			// often published under its international one: search the names
			// TMDB knows too, not only the monitored name.
			ids := [][2]string{}
			if tmdbID := strings.TrimSpace(movie.TmdbID); tmdbID != "" {
				ids = append(ids, [2]string{"tmdbid", tmdbID})
			}
			for _, title := range movieIndexerTitles(&movie) {
				query := strings.TrimSpace(title + " " + movie.Year)
				key := strings.ToLower(query)
				if _, exists := seenTargets[key]; exists {
					continue
				}
				seenTargets[key] = struct{}{}
				targets = append(targets, searchTarget{Query: query, IDs: ids, Type: searchTypeMovie})
			}
		}
		targetsTotal := len(targets)
		logging.Info(fmt.Sprintf("🔎 Searching the indexers for %s…", countLabel(int64(targetsTotal), "title", "titles")))

		// Title search fan-out, bounded by `queryConcurrency`.
		type searchResult struct {
			Query string
			Items []models.Release
		}
		results := make([]searchResult, len(targets))
		timeoutQueries := make(chan string, len(targets))
		var searchWG sync.WaitGroup
		var searchesCompleted atomic.Int32
		progressDone := make(chan struct{})
		if targetsTotal > 0 {
			go func() {
				defer recoverGoroutine("title search progress")
				ticker := time.NewTicker(searchProgressInterval)
				defer ticker.Stop()
				lastLogged := -1
				nextMilestone := 25
				for {
					select {
					case <-progressDone:
						return
					case <-ticker.C:
						completed := int(searchesCompleted.Load())
						if completed == lastLogged {
							// A minute without a finished title says nothing new.
							continue
						}
						lastLogged = completed
						if completed >= targetsTotal {
							// The end of the search has its own line.
							continue
						}
						percent := completed * 100 / targetsTotal
						if percent < nextMilestone {
							continue
						}
						for percent >= nextMilestone {
							nextMilestone += 25
						}
						logging.Info(searchProgressText(completed, targetsTotal))
					}
				}
			}()
		}
		searchSem := make(chan struct{}, queryConcurrency)
		for i, target := range targets {
			searchWG.Add(1)
			searchSem <- struct{}{}
			go func(index int, query string, ids [][2]string, searchType string) {
				defer recoverGoroutine("title search")
				defer searchWG.Done()
				defer func() { <-searchSem }()
				defer searchesCompleted.Add(1)
				started := time.Now()
				searchCtx, cancel := context.WithTimeout(ctx, automaticSearchTimeout)
				items := searchOneWithDBType(searchCtx, cfg, query, ids, nil, e.db, false, searchType, false)
				timedOut := errors.Is(searchCtx.Err(), context.DeadlineExceeded)
				cancel()
				if timedOut {
					logging.Debug("scheduled title search timed out",
						"query", query,
						"timeout_secs", int(automaticSearchTimeout.Seconds()))
					timeoutQueries <- query
				}
				logging.Debug("scheduled title search completed",
					"query", query,
					"elapsed_ms", time.Since(started).Milliseconds(),
					"results", len(items))
				results[index] = searchResult{Query: query, Items: items}
			}(i, target.Query, target.IDs, target.Type)
		}
		searchWG.Wait()
		close(progressDone)
		close(timeoutQueries)
		var timedOutQueries []string
		for query := range timeoutQueries {
			timedOutQueries = append(timedOutQueries, query)
		}
		if len(timedOutQueries) > 0 {
			indexerNames := make([]string, 0, len(cfg.Indexers))
			for _, indexer := range cfg.Indexers {
				if indexer.Enabled {
					indexerNames = append(indexerNames, indexer.Name)
				}
			}
			providers := strings.Join(indexerNames, ", ")
			if providers == "" {
				providers = "no indexers configured"
			}
			// A title cut at the budget is normal: the results that arrived are
			// kept and the next cycle retries it. Keep the summary at debug: a
			// WARN here only looks like a fault.
			logging.Debug(fmt.Sprintf(
				"scheduled title searches timed out: %d target(s) · indexers: %s · queries: %s",
				len(timedOutQueries), providers, strings.Join(timedOutQueries, ", ")),
				"timeout_secs", int(automaticSearchTimeout.Seconds()))
		}

		// "Compatible" count: a release is only useful when it passes the global
		// filters and those of the searched series/movie (language, quality,
		// exclude, subtitles). This keeps the log from announcing releases that
		// will never be downloaded.
		usable := func(query string, items []models.Release) int {
			for i := range cfg.Series {
				series := &cfg.Series[i]
				matchesQuery := strings.EqualFold(series.Name, query)
				if !matchesQuery {
					for _, alias := range series.MatchAliases() {
						if strings.EqualFold(strings.TrimSpace(alias), query) {
							matchesQuery = true
							break
						}
					}
				}
				if !matchesQuery {
					continue
				}
				count := 0
				for j := range items {
					if cfg.ReleaseAllowed(&items[j]) &&
						cfg.SeriesReleaseAllowed(series, &items[j].Quality, items[j].Title) {
						count++
					}
				}
				return count
			}
			for i := range cfg.Movies {
				movie := &cfg.Movies[i]
				if fmt.Sprintf("%s %s", movie.Name, movie.Year) != query {
					continue
				}
				count := 0
				for j := range items {
					if cfg.ReleaseAllowed(&items[j]) && cfg.MovieReleaseAllowedForTitle(movie, &items[j].Quality, items[j].Title) {
						count++
					}
				}
				return count
			}
			count := 0
			for j := range items {
				if cfg.ReleaseAllowed(&items[j]) {
					count++
				}
			}
			return count
		}

		targetsDone := 0
		targetsWithHits := 0
		step2Usable := 0
		// Grow once for the whole batch: appending every target one by one
		// reallocates the combined slice several times.
		resultTotal := 0
		for _, result := range results {
			resultTotal += len(result.Items)
		}
		all = slices.Grow(all, resultTotal)
		for _, result := range results {
			targetsDone++
			compatible := usable(result.Query, result.Items)
			if compatible > 0 {
				targetsWithHits++
				step2Usable += compatible
				// Per-target detail is diagnostic only. The cycle already reports
				// the total in "Step 2/2 complete".
				logging.Debug("🔎 compatible releases", "query", result.Query, "compatible", compatible)
			} else {
				logging.Debug("🔎 search: no matching releases", "query", result.Query, "found", len(result.Items))
			}
			all = append(all, result.Items...)
		}
		logging.Info(fmt.Sprintf("🔎 Found releases for %d of %s (%s in total)",
			targetsWithHits, countLabel(int64(targetsDone), "title", "titles"),
			countLabel(int64(step2Usable), "release", "releases")))
	}

	// Filter in place: the batch is replaced by the filtered view, and a
	// second slice of every release would cost another full copy.
	kept := all[:0]
	for _, release := range all {
		if reason := cfg.AllReleaseDeniedReason(&release); reason != "" {
			if cfg.ReleaseIsMonitored(&release) {
				rules.LogRejection(&release, reason)
			}
			continue
		}
		// A feed with only a `.torrent` link (e.g. TorrentLeech) has no magnet:
		// do not drop it here, the infohash is resolved in the cycle. In that
		// case deduplicate by URL.
		if _, ok := releaseDedupKey(&release); !ok {
			logging.Debug("filter skipped",
				"title", release.Title,
				"source", release.Source,
				"reason", "missing magnet hash")
			continue
		}
		kept = append(kept, release)
	}
	clear(all[len(kept):])
	// Copies of the same torrent from different sources become one release
	// with mirrors (release_dedup.go).
	all = mergeDuplicateReleases(kept)
	logging.Debug(fmt.Sprintf("scraping: %d unique releases after filters, %d duplicate copies merged", len(all), len(kept)-len(all)))
	sourceStats := append([]logging.SourceStatEntry{}, feedStats...)
	sourceStats = append(sourceStats, logging.TakeSourceStats()...)
	providerFailures := map[string]int{}
	failedSources := map[string]int{}
	for _, entry := range sourceStats {
		if entry.Stats.Fail == 0 {
			continue
		}
		providerFailures[entry.Kind] += entry.Stats.Fail
		failedSources[entry.Kind]++
	}
	if len(providerFailures) > 0 {
		logging.Warn("⚠️ Some sources did not answer in this search: " + failedSourcesSummary(sourceStats))
		logging.Debug("provider failures in cycle",
			"feed_failures", providerFailures["feed"],
			"feed_sources", failedSources["feed"],
			"indexer_failures", providerFailures["indexer"],
			"indexer_sources", failedSources["indexer"],
			"web_failures", providerFailures["web"],
			"web_sources", failedSources["web"],
		)
	}
	printSourceReport(sourceStats)
	cache.Save()
	return all, cycleSourceStats(sourceStats), nil
}

// cycleSourceStats converts the drained per-source outcomes into the compact
// form stored in the cycle history.
func cycleSourceStats(entries []logging.SourceStatEntry) []models.CycleSourceStat {
	out := make([]models.CycleSourceStat, 0, len(entries))
	for _, entry := range entries {
		out = append(out, models.CycleSourceStat{
			Kind:      entry.Kind,
			Name:      entry.Name,
			OK:        entry.Stats.OK,
			Fail:      entry.Stats.Fail,
			Results:   entry.Stats.Results,
			LastError: entry.Stats.LastError,
		})
	}
	return out
}

// scrapeFeed runs one feed inside its backoff window and total time budget,
// updating the provider backoff and the per-source stats.
func (e *Engine) scrapeFeed(ctx context.Context, cfg *Config, rawURL string, maxPages int, maxAgeDays int64, oldRatio float64) []models.Release {
	if cfg != nil {
		ConfigureCloudflareState(cfg.DataDir)
	}
	feed := feedLabel(rawURL)
	source := feedSourceName(rawURL)
	statKey := feedStatKey(rawURL)
	// Skip sources inside their backoff window instead of hammering them once
	// more every cycle.
	if e.db != nil {
		if blocked, err := e.db.ProviderBlocked("feed", source); err == nil && blocked {
			logging.Debug("feed skipped (backoff)", "feed", feed)
			e.maybeAutoDisableFeed(cfg, rawURL, statKey)
			return nil
		}
	}
	// A site that answered 429 is left alone until its cooldown ends. The other
	// feeds of that host wait for the next cycle too: asking them one after the
	// other is what turns a single rate limit into a dozen failing feeds.
	if wait, cooling := hostCooling(rawURL); cooling {
		logging.Debug("feed skipped while the site cools down after a rate limit",
			"feed", feed, "retry_in_seconds", int(wait.Seconds()))
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, feedFetchBudget)
	defer cancel()
	items, read, err := FetchFeedWithRead(fetchCtx, rawURL, cfg.FlaresolverrURL, maxPages, maxAgeDays, oldRatio)
	if err == nil {
		// A page that lists rows and yields no release is a listing whose markup
		// no longer matches the parser: it must not pass for a feed with nothing
		// new, or the panel stays green while the feed is blind.
		if read.Rows > 0 && read.Kept == 0 {
			logging.Warn(fmt.Sprintf("⚠️ %s lists %d rows but Gextto reads none of them as a release: the page has probably changed its layout", feed, read.Rows))
		}
		logging.SourceOK("feed", source, len(items))
		logging.Debug("RSS feed analyzed", "feed", feed, "items", len(items))
		if e.db != nil {
			_ = e.db.RecordSourceAttempt(SourceAttempt{
				Kind: "feed", Provider: statKey, OK: true,
				Results: len(items), Rows: read.Rows,
			})
			_ = e.db.ProviderSuccess("feed", source)
		}
		return items
	}
	// Cancellation of the whole cycle (shutdown, stopped search) belongs to
	// the search lifecycle, not to the feed: do not put the provider in
	// backoff or emit a warning, as searchOneWithDB does for indexers.
	if ctx.Err() != nil {
		logging.Debug("feed fetch stopped with the cycle context", "feed", feed, "reason", err)
		return nil
	}
	if errors.Is(err, errHostCooling) {
		// The site asked to slow down while this feed was running: the feed is
		// not broken, it simply waits for the next cycle.
		logging.Debug("feed interrupted while the site cools down after a rate limit", "feed", feed)
		return nil
	}
	message := utils.RedactURLSecrets(err.Error())
	if errors.Is(err, context.DeadlineExceeded) {
		message = fmt.Sprintf("feed exceeded the %ds total time budget", int(feedFetchBudget.Seconds()))
	} else if strings.Contains(message, "decoding response body") {
		// Cloudflare sometimes closes the stream halfway: reqwest reports it as
		// a decoding error. Say it plainly.
		message = "connection interrupted before the feed was complete"
	}
	logging.SourceFail("feed", source, message)
	logging.Warn(fmt.Sprintf("⚠️ RSS feed unavailable — %s: %s", feed, message))
	if e.db != nil {
		_ = e.db.RecordSourceAttempt(SourceAttempt{Kind: "feed", Provider: statKey, Error: message})
		_ = e.db.ProviderFailure("feed", source, message)
		e.maybeAutoDisableFeed(cfg, rawURL, statKey)
	}
	return nil
}

// feedAutoDisableDays is how many days without a successful request make a
// feed eligible for automatic disabling. 0 turns the rule off.
func feedAutoDisableDays(cfg *Config) int {
	const fallback = 7
	if cfg == nil {
		return fallback
	}
	raw := strings.TrimSpace(cfg.Settings[settingFeedAutoDisableDays])
	if raw == "" {
		return fallback
	}
	days, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if days < 0 {
		return 0
	}
	return days
}

// maybeAutoDisableFeed disables a feed that has not succeeded for the configured
// number of days. It only acts when another feed succeeded today: when every
// feed fails, the cause is probably the network, DNS or FlareSolverr, and
// disabling the whole list would make the outage worse.
func (e *Engine) maybeAutoDisableFeed(cfg *Config, rawURL, statKey string) {
	days := feedAutoDisableDays(cfg)
	if e.db == nil || cfg == nil || days <= 0 {
		return
	}
	health, err := e.db.SourceHealth("feed", statKey)
	if err != nil || health.FirstAttemptAt == "" {
		return
	}
	first, ok := utils.ParseTimestamp(health.FirstAttemptAt)
	if !ok {
		return
	}
	now := time.Now().UTC()
	if now.Sub(first) < time.Duration(days)*24*time.Hour {
		return
	}
	if health.LastSuccessAt != "" {
		if last, ok := utils.ParseTimestamp(health.LastSuccessAt); ok && now.Sub(last) < time.Duration(days)*24*time.Hour {
			return
		}
	}
	otherSucceeded, err := e.db.AnySourceSuccessToday("feed", statKey)
	if err != nil || !otherSucceeded {
		logging.Debug("feed not disabled automatically: no other feed succeeded today", "feed", feedLabel(rawURL))
		return
	}
	disabled, err := disableFeedInConfig(cfg, rawURL)
	if err != nil {
		logging.Warn(fmt.Sprintf("⚠️ Could not disable the RSS feed %s automatically", feedLabel(rawURL)), "error", err)
		return
	}
	if !disabled {
		return
	}
	reason := strconv.Itoa(days)
	_ = e.db.MarkSourceAutoDisabled("feed", statKey, reason, now)
	logging.Warn(fmt.Sprintf("⚠️ The RSS feed %s has not worked for %d days: it has been disabled with a # in Settings → Sources. Fix its address, or remove the # to try it again.", feedLabel(rawURL), days))
}

// disableFeedInConfig prepends '#' to the one feed line that matches rawURL,
// preserving every other line and comment. It reports whether the line was
// changed; an already commented line is left alone.
func disableFeedInConfig(cfg *Config, rawURL string) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	rawSetting := cfg.Settings["url"]
	if saved, err := loadConfigSetting(cfg.DataDir, "url"); err == nil && saved != "" {
		rawSetting = saved
	}
	lines := feedLinesFromSetting(rawSetting)
	target := strings.TrimSpace(rawURL)
	changed := false
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || trimmed != target {
			continue
		}
		lines[index] = "# " + line
		changed = true
		break
	}
	if !changed {
		return false, nil
	}
	encoded, err := json.Marshal(lines)
	if err != nil {
		return false, err
	}
	if err := saveConfigSetting(cfg.DataDir, "url", string(encoded)); err != nil {
		return false, err
	}
	return true, nil
}

// SearchQuery is the gap-fill title search: the whole fan-out is bounded by the
// automatic timeout.
func (e *Engine) SearchQuery(ctx context.Context, cfg *Config, query string) []models.Release {
	searchCtx, cancel := context.WithTimeout(ctx, automaticSearchTimeout)
	defer cancel()
	items := e.SearchQueryIDs(searchCtx, cfg, query, nil)
	if errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
		logging.Warn("gap-fill title search timed out",
			"query", query,
			"timeout_secs", int(automaticSearchTimeout.Seconds()))
	}
	return items
}

// SearchQueryManual is the interactive search: Torznab indexers stay available
// for their whole search, while each web engine gets a short budget of its own
// once it starts, so a source waiting for a slot is not cut off unseen.
func (e *Engine) SearchQueryManual(ctx context.Context, cfg *Config, query string) []models.Release {
	timeout := manualSearchTimeout
	return searchOneWithDB(ctx, cfg, query, nil, &timeout, e.db, false)
}

// SearchQueryManualAll keeps globally rejected releases visible so the user can
// inspect or manually queue them. Automatic acquisition still uses the filtered
// methods above.
func (e *Engine) SearchQueryManualAll(ctx context.Context, cfg *Config, query string) []models.Release {
	timeout := manualSearchTimeout
	return searchOneWithDB(ctx, cfg, query, nil, &timeout, e.db, true)
}

// SearchQueryIDs searches with explicit external ids (`tvdbid`/`tmdbid`).
func (e *Engine) SearchQueryIDs(ctx context.Context, cfg *Config, query string, externalIDs [][2]string) []models.Release {
	return searchOneWithDB(ctx, cfg, query, externalIDs, nil, e.db, false)
}

// searchProgress is how many sources of one search have answered so far, and
// which one answered last: a panel that waits for a whole series can then say
// what it is interrogating instead of only counting.
type searchProgress struct {
	Done  int
	Total int
	// Source is the provider that answered. The web engines answer as one
	// group, so they report webSearchSourceName, which the interface prints as
	// a translated label.
	Source string
}

// webSearchSourceName marks the group of web search engines in searchProgress:
// a provider name cannot contain a NUL, so it never collides with a lane.
const webSearchSourceName = "\x00web"

// searchProgressContextKey carries the observer of a running search.
type searchProgressContextKey struct{}

// withSearchProgress attaches an observer to ctx: the search reports one update
// every time a source (an indexer lane, the group of web engines) answers. The
// manual episode search uses it to say what it is doing while the fan-out runs,
// instead of leaving the panel on a generic "search in progress".
func withSearchProgress(ctx context.Context, report func(searchProgress)) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, searchProgressContextKey{}, report)
}

// searchProgressObserver reads the observer once per search: without one the
// fan-out only pays a nil check per answered source.
func searchProgressObserver(ctx context.Context) func(searchProgress) {
	report, _ := ctx.Value(searchProgressContextKey{}).(func(searchProgress))
	return report
}

// withoutSearchProgress hides the observer from a secondary fan-out, for a
// caller that shows one counter and runs several searches at the same time: the
// searches would each restart the count. A nil observer stored under the key
// reads back as no observer, so this costs the extra searches nothing.
func withoutSearchProgress(ctx context.Context) context.Context {
	if searchProgressObserver(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, searchProgressContextKey{}, (func(searchProgress))(nil))
}

// SearchSeriesEpisode searches one known episode using its structured TV
// identity. It is used by gap filling and episode-level manual searches: a
// broad title search can miss older episodes even when the indexer supports an
// exact season/episode request. The query runs under the monitored name and
// under the aliases (see searchSeriesTitles).
func (e *Engine) SearchSeriesEpisode(ctx context.Context, cfg *Config, series *SeriesConfig, season, episode int64, manual bool) []models.Release {
	if series == nil || season < 1 || episode < 1 {
		return nil
	}
	return e.searchSeriesTitles(ctx, cfg, series, fmt.Sprintf("S%02dE%02d", season, episode), manual)
}

// SearchSeriesSeason is the broader fallback for a known episode gap. It can
// discover partial and complete season packs that an episode-specific indexer
// query does not return. Callers must still verify that each result covers the
// target episode before accepting it.
func (e *Engine) SearchSeriesSeason(ctx context.Context, cfg *Config, series *SeriesConfig, season int64, manual bool) []models.Release {
	if series == nil || season < 1 {
		return nil
	}
	return e.searchSeriesTitles(ctx, cfg, series, fmt.Sprintf("S%02d", season), manual)
}

// searchSeriesTitles runs the tvsearch fan-out for one episode or season
// suffix under every name the series is known by: the monitored one and its
// aliases. A series monitored under a localized title is published by most
// sources under the original one, and a search that only carries the localized
// words finds nothing there; the same release is invisible to an indexer that
// matches the words of the query (indexarr, for one) but not to its archive.
//
// One query per title, all at the same time: searching them one after the
// other would multiply the wait of a manual search. Only the monitored name
// also goes to the web engines; the aliases stay on the indexers, where the
// season/episode constraint makes them precise. The batches are merged and
// deduplicated, so a release that a source answers under two titles counts once.
func (e *Engine) searchSeriesTitles(ctx context.Context, cfg *Config, series *SeriesConfig, suffix string, manual bool) []models.Release {
	ids := seriesExternalIDs(series)
	var webTimeout *time.Duration
	if manual {
		timeout := manualSearchTimeout
		webTimeout = &timeout
	}
	titles := seriesIndexerTitles(series)
	if len(titles) == 0 {
		titles = []string{strings.TrimSpace(series.Name)}
	}
	if len(titles) == 1 {
		query := strings.TrimSpace(titles[0] + " " + suffix)
		return searchOneWithDBType(ctx, cfg, query, ids, webTimeout, e.db, false, searchTypeTV, true)
	}
	results := make([][]models.Release, len(titles))
	var group sync.WaitGroup
	for index, title := range titles {
		group.Add(1)
		go func(index int, title string) {
			defer recoverGoroutine("series title search")
			defer group.Done()
			// The manual panel shows how many sources answered: it counts the
			// fan-out of the monitored name, and the alias queries stay out of
			// it so the counter never goes backwards.
			searchCtx := ctx
			if index > 0 {
				searchCtx = withoutSearchProgress(ctx)
			}
			query := strings.TrimSpace(title + " " + suffix)
			results[index] = searchOneWithDBType(searchCtx, cfg, query, ids, webTimeout, e.db, false, searchTypeTV, index == 0)
		}(index, title)
	}
	group.Wait()
	total := 0
	for _, items := range results {
		total += len(items)
	}
	merged := make([]models.Release, 0, total)
	for _, items := range results {
		merged = append(merged, items...)
	}
	return mergeDuplicateReleases(merged)
}

// SearchMovie searches one configured movie using its movie mode and TMDB id
// where available, under every title it is known by (the monitored name, the
// original title and the first alternative titles TMDB supplied). `includeRejected`
// is reserved for the manual movie view, which applies its own per-movie
// filters before displaying results.
func (e *Engine) SearchMovie(ctx context.Context, cfg *Config, movie *MovieConfig, manual, includeRejected bool) []models.Release {
	if movie == nil || !movie.Enabled {
		return nil
	}
	ids := make([][2]string, 0, 1)
	if tmdbID := strings.TrimSpace(movie.TmdbID); tmdbID != "" {
		ids = append(ids, [2]string{"tmdbid", tmdbID})
	}
	var webTimeout *time.Duration
	if manual {
		timeout := manualSearchTimeout
		webTimeout = &timeout
	}
	titles := movieIndexerTitles(movie)
	if len(titles) <= 1 {
		query := strings.TrimSpace(movie.Name + " " + movie.Year)
		return searchOneWithDBType(ctx, cfg, query, ids, webTimeout, e.db, includeRejected, searchTypeMovie, true)
	}
	// One fan-out per known title, at the same time: searching them one after
	// the other would multiply the wait of a manual search. Only the monitored
	// name also goes to the web engines; the alternative titles stay on the
	// indexers, where they are cheap and precise.
	results := make([][]models.Release, len(titles))
	var group sync.WaitGroup
	for index, title := range titles {
		group.Add(1)
		go func(index int, title string) {
			defer recoverGoroutine("movie title search")
			defer group.Done()
			query := strings.TrimSpace(title + " " + movie.Year)
			results[index] = searchOneWithDBType(ctx, cfg, query, ids, webTimeout, e.db, includeRejected, searchTypeMovie, index == 0)
		}(index, title)
	}
	group.Wait()
	merged := make([]models.Release, 0, 32)
	seen := map[string]struct{}{}
	for _, items := range results {
		for _, item := range items {
			key := strings.ToLower(strings.TrimSpace(releaseInfoHash(&item)))
			if key != "" {
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
			}
			merged = append(merged, item)
		}
	}
	return merged
}

// searchOneWithDB runs the indexer and web fan-outs concurrently, then applies
// the global filters (unless `includeRejected`) and deduplicates by infohash.
func searchOneWithDB(
	ctx context.Context,
	cfg *Config,
	query string,
	externalIDs [][2]string,
	webTimeout *time.Duration,
	providerDB *Database,
	includeRejected bool,
) []models.Release {
	return searchOneWithDBType(ctx, cfg, query, externalIDs, webTimeout, providerDB, includeRejected, searchTypeAuto, true)
}

func searchOneWithDBType(
	ctx context.Context,
	cfg *Config,
	query string,
	externalIDs [][2]string,
	webTimeout *time.Duration,
	providerDB *Database,
	includeRejected bool,
	searchType string,
	includeWeb bool,
) []models.Release {
	if cfg != nil {
		ConfigureCloudflareState(cfg.DataDir)
	}
	var all []models.Release
	// Load the disabled set once, then exclude those providers from the fan-out.
	blockedProviders := map[[2]string]struct{}{}
	if providerDB != nil {
		if value, err := providerDB.BlockedProviders(); err == nil {
			blockedProviders = value
		}
	}
	var indexers []IndexerConfig
	for _, indexer := range cfg.Indexers {
		if !indexer.Enabled {
			continue
		}
		if _, blocked := blockedProviders[[2]string{"indexer", indexer.Name}]; blocked {
			continue
		}
		indexers = append(indexers, indexer)
	}

	type indexerResult struct {
		Name    string
		Query   string
		Items   []models.Release
		Err     error
		Skipped bool // a busy lane this title did not wait for
	}
	// Jackett and Prowlarr are searched one indexer at a time (lanes,
	// indexer_lanes.go); a lane the provider backoff holds is skipped like a
	// blocked indexer.
	var lanes []searchLane
	for _, lane := range expandSearchLanes(ctx, indexers) {
		if _, blocked := blockedProviders[[2]string{"indexer", lane.health}]; blocked {
			continue
		}
		lanes = append(lanes, lane)
	}
	// The manual episode search counts the answers while the panel waits: the
	// observer is attached to the context only by that panel, so the cycle pays
	// nothing for it.
	answeredTotal := len(lanes)
	if includeWeb && len(cfg.WebsearchEngines) > 0 {
		answeredTotal++
	}
	progress := searchProgressObserver(ctx)
	var progressMu sync.Mutex
	answered := 0
	noteAnswer := func(source string) {
		if progress == nil || answeredTotal == 0 {
			return
		}
		// Count and report under one lock: an atomic counter alone let a
		// goroutine that got Done=2 publish it before the one that got Done=1,
		// so the panel could show the progress going backwards.
		progressMu.Lock()
		answered++
		progress(searchProgress{Done: answered, Total: answeredTotal, Source: source})
		progressMu.Unlock()
	}
	// An interactive search does not queue behind the cycle's: it skips the
	// lane slots (the manager still serves it in its own order).
	interactive := webTimeout != nil
	indexerResults := make([]indexerResult, len(lanes))
	var indexerWG sync.WaitGroup
	for index, lane := range lanes {
		indexerWG.Add(1)
		go func(index int, lane searchLane) {
			defer recoverGoroutine("indexer search")
			defer indexerWG.Done()
			result := indexerResult{Name: lane.health, Query: query}
			defer func() { indexerResults[index] = result; noteAnswer(lane.health) }()
			if !interactive {
				release, err := acquireLane(ctx, lane)
				if errors.Is(err, errLaneBusy) {
					logging.Debug("indexer lane skipped: its queue outlasts this search", "indexer", lane.health, "query", query)
					result.Skipped = true
					return
				}
				if err != nil {
					result.Err = err
					return
				}
				defer release()
			}
			if ctx.Err() != nil {
				result.Err = ctx.Err()
				return
			}
			logging.Debug("indexer search started", "indexer", lane.health, "query", query)
			requestCtx, cancel := context.WithTimeout(ctx, lane.timeout)
			started := time.Now()
			result.Items, result.Err = fetchTorznabFlareSolverr(requestCtx, lane.indexer, query, externalIDs, cfg.FlaresolverrURL, searchType)
			cancel()
			if result.Err == nil || errors.Is(result.Err, context.DeadlineExceeded) && ctx.Err() == nil {
				noteLaneLatency(lane.key, time.Since(started))
			}
		}(index, lane)
	}

	var webResults []models.Release
	var webWG sync.WaitGroup
	if includeWeb && len(cfg.WebsearchEngines) > 0 {
		webWG.Add(1)
		go func() {
			defer recoverGoroutine("web search")
			defer webWG.Done()
			defer noteAnswer(webSearchSourceName)
			webResults = SearchWithTimeout(ctx, cfg, query, webTimeout)
			logging.Debug("web search completed", "query", query, "results", len(webResults))
		}()
	}

	indexerWG.Wait()
	// Grow the combined slice once: one title search can bring thousands of
	// releases from several indexers, and appending each batch reallocates.
	batchTotal := 0
	for _, result := range indexerResults {
		if !result.Skipped && result.Err == nil {
			batchTotal += len(result.Items)
		}
	}
	if includeWeb && len(cfg.WebsearchEngines) > 0 {
		webWG.Wait()
		batchTotal += len(webResults)
	}
	all = slices.Grow(all, batchTotal)
	for _, result := range indexerResults {
		if result.Skipped {
			continue
		}
		if result.Err == nil {
			logging.SourceOK("indexer", result.Name, len(result.Items))
			if providerDB != nil {
				_ = providerDB.ProviderSuccess("indexer", result.Name)
			}
			logging.Debug("indexer search completed",
				"indexer", result.Name,
				"results", len(result.Items),
				"query", result.Query)
			all = append(all, result.Items...)
		} else {
			// Cancellation belongs to the search/request lifecycle, not to the
			// indexer. Do not mark the provider as failed or emit a warning when
			// the caller has already stopped waiting for this search. A request
			// timeout that fires while the search is still running (the parent
			// context is alive) is a real per-source failure and is handled below.
			if (errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded)) && ctx.Err() != nil {
				logging.Debug("indexer search stopped with the search context",
					"indexer", result.Name,
					"query", result.Query,
					"reason", result.Err)
				continue
			}
			message := utils.RedactURLSecrets(result.Err.Error())
			logging.SourceFail("indexer", result.Name, message)
			if providerDB != nil {
				var limited *indexerRateLimitError
				if errors.As(result.Err, &limited) && limited.retryAfter > 0 {
					// The indexer named its own pause: honour it even when the
					// normal backoff would allow a retry sooner.
					until := time.Now().Add(limited.retryAfter)
					_ = providerDB.ProviderFailureUntil("indexer", result.Name, message, until)
				} else {
					_ = providerDB.ProviderFailure("indexer", result.Name, message)
				}
			}
			// SourceStats and the cycle-level provider summary retain the failure
			// details. Logging every failed title/indexer pair at WARN makes a
			// single provider outage look like dozens of independent incidents.
			logging.Debug("indexer search failed",
				"indexer", result.Name,
				"query", result.Query,
				"error", message)
		}
	}
	if includeWeb && len(cfg.WebsearchEngines) > 0 {
		all = append(all, webResults...)
	}

	// Filter in place: the batch is replaced by the filtered view.
	kept := all[:0]
	for _, release := range all {
		if !includeRejected {
			if reason := cfg.AllReleaseDeniedReason(&release); reason != "" {
				if cfg.ReleaseIsMonitored(&release) {
					rules.LogRejection(&release, reason)
				}
				continue
			}
		}
		if _, ok := releaseDedupKey(&release); !ok {
			continue
		}
		kept = append(kept, release)
	}
	clear(all[len(kept):])
	return mergeDuplicateReleases(kept)
}

// printSourceReport is one readable line per source (feed, indexer, web engine)
// telling the user whether it worked and how many releases it produced.
// Aggregated per cycle: attempts repeat for every query, so a raw per-attempt
// log would flood.
func printSourceReport(stats []logging.SourceStatEntry) {
	if len(stats) == 0 {
		return
	}
	// Detailed per-source reporting is useful for diagnostics, but can produce
	// dozens of lines per cycle. The summary ("Sources: ..." and unreachable
	// engine warnings) remains at INFO/WARN level.
	logging.Debug("📡 SOURCE REPORT — outcomes of every source in this cycle")
	for _, entry := range stats {
		stat := entry.Stats
		lastError := stat.LastError
		if lastError == "" {
			lastError = "unknown error"
		}
		switch {
		case stat.Fail == 0:
			logging.Debug(fmt.Sprintf("   ✅ [%s] %s: %d run(s), %d releases", entry.Kind, entry.Name, stat.OK, stat.Results))
		case stat.OK == 0:
			logging.Debug(fmt.Sprintf("   ❌ [%s] %s: %d failure(s) — %s", entry.Kind, entry.Name, stat.Fail, lastError))
		default:
			logging.Debug(fmt.Sprintf("   ⚠️ [%s] %s: %d ok / %d failed, %d releases — %s", entry.Kind, entry.Name, stat.OK, stat.Fail, stat.Results, lastError))
		}
	}
}

// failedSourcesSummary names the sources that failed in a cycle, with how
// many of their searches failed and the last error, so the warning says which
// source to look at and why ("indexer Jackett: 3 of 106 searches failed —
// timeout"). The first five are named; the rest are counted.
func failedSourcesSummary(stats []logging.SourceStatEntry) string {
	labels := map[string]string{"feed": "feed", "indexer": "indexer", "web": "search engine"}
	const named = 5
	var parts []string
	failed := 0
	for _, entry := range stats {
		stat := entry.Stats
		if stat.Fail == 0 {
			continue
		}
		failed++
		if len(parts) == named {
			continue
		}
		kind := labels[entry.Kind]
		if kind == "" {
			kind = entry.Kind
		}
		part := fmt.Sprintf("%s %s: %s", kind, entry.Name, plural(stat.Fail, "search failed", "searches failed"))
		if stat.OK > 0 {
			part = fmt.Sprintf("%s %s: %d of %d searches failed", kind, entry.Name, stat.Fail, stat.OK+stat.Fail)
		} else if stat.Fail > 1 {
			part = fmt.Sprintf("%s %s: all %d searches failed", kind, entry.Name, stat.Fail)
		}
		if reason := sourceFailureReason(stat.LastError); reason != "" {
			part += " — " + reason
		}
		parts = append(parts, part)
	}
	if failed > named {
		parts = append(parts, fmt.Sprintf("and %d more", failed-named))
	}
	return strings.Join(parts, "; ")
}

// sourceFailureReason turns the engine's error chain into the short reason a
// person needs. The full text stays in the source's own diagnostics.
func sourceFailureReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "login failed") || strings.Contains(lower, "no form found"):
		return "login failed"
	case strings.Contains(lower, "429") || strings.Contains(lower, "too many requests"):
		return "over its request quota"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
		return "no answer in time"
	case strings.Contains(lower, "connection refused"):
		return "connection refused"
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "name resolution"):
		return "address not found"
	}
	if len([]rune(reason)) > 100 {
		reason = string([]rune(reason)[:100]) + "…"
	}
	return reason
}

// sourceBreakdown renders the per-feed outcome for the "Sources:" summary.
func sourceBreakdown(stats []logging.SourceStatEntry) string {
	var parts []string
	for _, entry := range stats {
		if entry.Kind != "feed" {
			continue
		}
		stat := entry.Stats
		switch {
		case stat.Fail > 0 && stat.OK == 0:
			parts = append(parts, entry.Name+" unavailable")
		case stat.Fail > 0:
			parts = append(parts, fmt.Sprintf("%s %s (%s failed)", entry.Name, logCount(int64(stat.Results)),
				countLabel(int64(stat.Fail), "feed", "feeds")))
		default:
			parts = append(parts, entry.Name+" "+logCount(int64(stat.Results)))
		}
	}
	return strings.Join(parts, " · ")
}

// feedSourceName maps a feed URL to the stable provider name used by the
// backoff table and the source report.
func feedSourceName(rawURL string) string {
	lower := strings.ToLower(rawURL)
	switch {
	case strings.Contains(lower, "ext.to") || strings.Contains(lower, "extto"):
		return "ExtTo"
	case strings.Contains(lower, "torrentgalaxy") || strings.Contains(lower, "tgx"):
		return "TGx"
	case strings.Contains(lower, "torrentleech"):
		return "TorrentLeech"
	case strings.Contains(lower, "knaben"):
		return "Knaben"
	case strings.Contains(lower, "eztv"):
		return "EZTV"
	}
	if parsed, err := url.Parse(rawURL); err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}
	return feedLabel(rawURL)
}

// feedProviderForSource maps a release source back to the configured feed it
// came from. Generic feeds use the raw URL as Source, the special parsers use a
// label; both resolve to the stable provider name the stats table stores.
func feedProviderForSource(cfg *Config, source string) (string, bool) {
	source = strings.TrimSpace(source)
	if cfg == nil || source == "" {
		return "", false
	}
	for _, raw := range cfg.FeedURLs {
		provider := feedSourceName(raw)
		if provider == "" {
			continue
		}
		key := feedStatKey(raw)
		if strings.EqualFold(source, provider) || strings.EqualFold(source, raw) ||
			strings.EqualFold(source, feedLabel(raw)) {
			return key, true
		}
		lower := strings.ToLower(source)
		if strings.HasPrefix(lower, strings.ToLower(provider)) && len(source) > len(provider) {
			rest := source[len(provider):]
			if strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "-") ||
				strings.HasPrefix(rest, "—") || strings.HasPrefix(rest, ":") ||
				strings.HasPrefix(rest, "/") {
				return key, true
			}
		}
	}
	return "", false
}

// recordFeedAccepted counts one release taken from a feed. It is deliberately
// silent: a missing feed match (an indexer, an archive release) is normal.
func recordFeedAccepted(db *Database, cfg *Config, release *models.Release) {
	if db == nil || release == nil {
		return
	}
	if provider, ok := feedProviderForSource(cfg, release.Source); ok {
		_ = db.RecordSourceAccepted("feed", provider)
	}
	_ = db.RecordSourceTrustAccepted(cfg, release)
}

// feedLabel is the short human label (host + path + a readable query) shown in
// the feed log lines and the activity table. The query is what distinguishes
// several uploader or category feeds on the same path (ext.to/browse?filter=…);
// values that look like credentials are masked.
func feedLabel(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		if index := strings.IndexByte(rawURL, '?'); index >= 0 {
			return rawURL[:index]
		}
		return rawURL
	}
	host := parsed.Hostname()
	if host == "" {
		host = "feed"
	}
	path := strings.TrimRight(parsed.Path, "/")
	label := host + path
	if query := safeFeedQuery(parsed.RawQuery); query != "" {
		label += "?" + query
	}
	return label
}

// feedStatKey is the stable identity of one configured feed in the activity
// history. Two feeds can share host and path (uploader and category listings);
// the short hash of the full URL keeps their statistics apart.
func feedStatKey(rawURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawURL)))
	return feedLabel(rawURL) + "#" + hex.EncodeToString(sum[:4])
}

// safeFeedQuery renders a query string for a label: it keeps the readable
// parameters, masks values whose name looks like a credential and bounds the
// result. It is a label, never a URL to fetch.
func safeFeedQuery(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return ""
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(key)
		secret := strings.Contains(lower, "key") || strings.Contains(lower, "token") ||
			strings.Contains(lower, "pass") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "auth")
		for _, value := range values[key] {
			if secret {
				parts = append(parts, safeQueryPart(key)+"=***")
				continue
			}
			if len(value) > 40 {
				value = cutAtRune(value, 40) + "…"
			}
			parts = append(parts, safeQueryPart(key)+"="+safeQueryPart(value))
		}
	}
	out := strings.Join(parts, "&")
	if len(out) > 80 {
		out = cutAtRune(out, 80) + "…"
	}
	return out
}

// safeQueryPart leaves a readable value alone when it only contains characters
// that are unambiguous in a label; anything else is percent-encoded.
func safeQueryPart(value string) string {
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("._~-=", character) {
			continue
		}
		return url.QueryEscape(value)
	}
	return value
}

// Cross-module calls reconciled with the shared ports:
//
//	rss.FetchFeed(ctx, rawURL string, flaresolverr *string, maxPages int,
// maxAgeDays int64, oldRatio float64) ([]models.Release, error)
//	rss.FetchTorznabFlareSolverr(ctx, indexer IndexerConfig, query string,
// externalIDs [][2]string, flaresolverr *string)
// ([]models.Release, error)
//	websearch.SearchWithTimeout(ctx, cfg *Config, query string,
// timeout *time.Duration) []models.Release
