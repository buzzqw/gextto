package gextto

// web_search.go holds the manual search handlers: the dashboard and classic
// search, the archive search, adding a result, explaining a decision, probing an
// indexer, and the whole-series search of the missing episodes with its sources.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
)

func ManualArchiveSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	if !SetupComplete(s.cfg) {
		jsonError(w, http.StatusConflict, uiText(s, "completa prima la configurazione iniziale"))
		return
	}
	var input SearchInput
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := strings.TrimSpace(input.Query)
	if query == "" || len(query) > 256 {
		jsonError(w, http.StatusBadRequest, uiText(s, "la ricerca deve contenere da 1 a 256 caratteri"))
		return
	}
	cfg := latestConfig(s)
	results := archiveReleasesForQuery(s, cfg, query)
	seen := map[string]struct{}{}
	kept := results[:0]
	for _, release := range results {
		hash, ok := utils.MagnetHash(release.Magnet)
		if !ok {
			continue
		}
		if _, exists := seen[hash]; exists {
			continue
		}
		seen[hash] = struct{}{}
		kept = append(kept, release)
	}
	for index := range kept {
		kept[index].Score = cfg.ReleaseScore(&kept[index])
	}
	sort.SliceStable(kept, func(i, j int) bool {
		return kept[i].Score > kept[j].Score
	})
	jsonStatus(w, http.StatusOK, map[string]any{"ok": true, "query": query, "results": kept})
}

// ManualSearch is the handler of POST /api/search, the classic manual search.
func ManualSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	manualSearch(w, r, s, false)
}

// ManualSearchDashboard is the v2 manual search. Unlike the classic endpoint,
// it keeps globally rejected releases visible because the user is explicitly
// inspecting arbitrary RSS/indexer/web results and may choose to queue one.
func ManualSearchDashboard(w http.ResponseWriter, r *http.Request, s *AppState) {
	manualSearch(w, r, s, true)
}

// AddSearchResult is the handler of POST /api/search/add: it queues a result
// chosen in the interface.
func AddSearchResult(w http.ResponseWriter, r *http.Request, s *AppState) {
	var input SearchAddInput
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	status, value := AddSearchRelease(s, input.Release)
	jsonStatus(w, status, value)
}

// IndexerTest is the handler of POST /api/indexer/test: probe a single indexer
// as typed in the editor (which may not be saved yet) and report reachability
// plus any Torznab application error. It is the per-row "Testa" action of the
// Indexer editor.
func IndexerTest(w http.ResponseWriter, r *http.Request, s *AppState) {
	var input IndexerConfig
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	rawURL := strings.TrimSpace(input.URL)
	if rawURL == "" || len(rawURL) > 2048 {
		jsonError(w, http.StatusBadRequest, "a valid indexer url is required")
		return
	}
	if len(input.APIKey) > 512 {
		jsonError(w, http.StatusBadRequest, "api key is too long")
		return
	}
	status, reachable, body := servicesProbe(HealthProbeURL(input), 10*time.Second)
	torznabError := ""
	if reachable {
		torznabError = TorznabError(body)
	}
	ok := reachable && status >= 200 && status < 300 && torznabError == ""
	message := ""
	switch {
	case !reachable:
		message = "irraggiungibile"
	case torznabError != "":
		message = torznabError
	case !ok:
		message = fmt.Sprintf("HTTP %d", status)
	}
	// A direct Torznab service (e.g. mircrew-indexer) is neither a manager nor
	// a known product: it is shown as "torznab" instead of guessing Jackett.
	kind := "torznab"
	if isManagerSource(input) {
		kind = managerKind(input)
	}
	text := indexerTestText(kind, input.Name, domainOf(rawURL), reachable, ok, status, torznabError)
	if ok {
		logging.Info(text)
	} else {
		logging.Warn(text)
	}
	if torznabError != "" {
		logging.Debug("indexer test detail", "name", strings.TrimSpace(input.Name), "error", torznabError)
	}
	jsonResponse(w, map[string]any{
		"ok":        ok,
		"reachable": reachable,
		"status":    status,
		"error":     message,
	})
}

// ExplainRelease is the handler of POST /api/search/explain: it returns the
// trace of the decision taken on a release.
func ExplainRelease(w http.ResponseWriter, r *http.Request, s *AppState) {
	var input ExplainReleaseInput
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(input.Release.Title) == "" {
		jsonError(w, http.StatusBadRequest, "release senza titolo")
		return
	}
	cfg := latestConfig(s)
	scanRelease := input.Release
	disk := ArchiveQuality(cfg, &scanRelease)
	trace, err := ExplainWithArchive(cfg, s.db, &input.Release, disk)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonResponse(w, map[string]any{"ok": true, "trace": trace})
}

// requestCycle starts the search cycle of one domain, or joins the request
// already waiting. It is shared by the manual request from the interface and by
// the file integrity check, which asks for a search as soon as it finds a
// damaged file. origin says who asked, for the log line. It reports whether the
// cycle was already running (so the request was queued) and whether the request
// joined one already pending.
func requestCycle(s *AppState, domain *string, origin string) (running, queued bool, err error) {
	cfg, err := LoadConfig(s.config_path)
	if err != nil {
		return false, false, err
	}
	if s.dryRun() {
		cfg.DryRun = true
	}
	if !SetupComplete(&cfg) {
		return false, false, errSetupIncomplete
	}
	if !cfg.Active {
		return false, false, errDaemonInactive
	}
	running = true
	if s.cycle_lock.TryLock() {
		s.cycle_lock.Unlock()
		running = false
	}
	if !s.manualCyclePending.CompareAndSwap(false, true) {
		logging.Info(fmt.Sprintf("A %s cycle is already waiting to start: this request joins it", domainLabel(domain)))
		return running, true, nil
	}
	logging.Info(fmt.Sprintf("▶️ %s (%s)", origin, cycleModeLabel(domainLabel(domain))))
	taskDomain := domain
	// Cancelled on shutdown so a manual cycle releases the torrent engine
	// before the native session is destroyed.
	cycleCtx, cancelCycle := s.BackgroundContext()
	done := s.trackOperation("search started by hand")
	go func() {
		defer recoverGoroutine("g1 background")
		defer done()
		defer cancelCycle()
		defer s.manualCyclePending.Store(false)
		s.cycle_lock.Lock()
		defer s.cycle_lock.Unlock()
		logging.Debug("search cycle started", "domain", domainLabel(taskDomain))
		now := time.Now().UTC()
		s.last_cycle.Set(models.CycleStats{LastStartedAt: &now, ErrorDetails: map[string]int{}})
		notifier := FromConfig(&cfg).Async()
		stats, runErr := RunCycleDomain(
			cycleCtx,
			&cfg,
			s.engine,
			s.db,
			s.archive,
			s.comics,
			notifier,
			s.activeEngine(),
			taskDomain,
		)
		if runErr != nil {
			logging.Error("search cycle failed", "domain", domainLabel(taskDomain), "error", runErr.Error())
			return
		}
		// The cycle has already reported its outcome in the log with the
		// "Search finished" line; repeating the same numbers here would only
		// duplicate it in a less readable form.
		if stats != nil {
			s.last_cycle.Set(*stats)
		}
		// The same peak the scheduled cycle trims: a manual run leaves the
		// scrape and evaluation heap resident until the next burst otherwise.
		TrimMemory()
	}()
	return running, false, nil
}

// domainLabel names the cycle's domain in the logs, "full" when none was given.
func domainLabel(domain *string) string {
	if domain == nil || *domain == "" {
		return "full"
	}
	return *domain
}

func manualSearch(w http.ResponseWriter, r *http.Request, s *AppState, includeRejected bool) {
	if !SetupComplete(s.cfg) {
		jsonError(w, http.StatusConflict, uiText(s, "completa prima la configurazione iniziale"))
		return
	}
	var input SearchInput
	if err := decodeJSON(r, &input); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := strings.TrimSpace(input.Query)
	if query == "" || len(query) > 256 {
		jsonError(w, http.StatusBadRequest, uiText(s, "la ricerca deve contenere da 1 a 256 caratteri"))
		return
	}
	startedAt := time.Now()
	logging.Info(fmt.Sprintf("🔎 Searching for «%s» by hand", query))
	cfg := latestConfig(s)
	manualSearchBudget := 90 * time.Second
	if includeRejected {
		// The Dashboard search must not wait behind the automatic cycle. The
		// cycle can legitimately hold cycle_lock for several minutes while
		// scraping feeds, leaving the browser with a fetch that appears to have
		// failed at the network layer. Search providers still receive this
		// bounded request context and return completed sources.
		manualSearchBudget = 20 * time.Second
	} else {
		// Preserve the classic endpoint's existing serialization with cycles.
		s.cycle_lock.Lock()
		defer s.cycle_lock.Unlock()
	}
	ctx, cancel := context.WithTimeout(r.Context(), manualSearchBudget)
	defer cancel()
	var results []models.Release
	if includeRejected {
		results = s.engine.SearchQueryManualAll(ctx, cfg, query)
	} else {
		results = s.engine.SearchQueryManual(ctx, cfg, query)
	}
	// eD2k/Kad is a search provider, not a torrent engine: when it is enabled
	// and this search explicitly asked for it, its results sit next to torrent
	// ones, labelled by Network. The UI only offers them for inspection while
	// gx-ed2k reports download=false.
	if input.Kad {
		// The checkbox is an explicit per-search opt-in: start the managed
		// daemon if the global provider is off, without persisting the switch.
		results = append(results, SearchED2KManual(ctx, cfg, query)...)
	}
	if ctx.Err() == context.DeadlineExceeded {
		logging.Warn(fmt.Sprintf("⏱️ The search for «%s» ran out of its %s: keeping the %s found so far",
			query, logDuration(manualSearchBudget), countLabel(len(results), "result", "results")))
		// searchOneWithDB deliberately preserves releases received before the
		// deadline. The v2 dashboard must show those partial RSS/indexer/web
		// results instead of throwing them away and falling back to the archive.
		if !includeRejected {
			// Keep the classic endpoint's historical behaviour unchanged.
			results = nil
		}
	}
	results = append(results, archiveReleasesForQuery(s, cfg, query)...)
	seen := map[string]struct{}{}
	deduped := make([]models.Release, 0, len(results))
	for _, release := range results {
		key, ok := releaseDedupKey(&release)
		if !ok {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, release)
	}
	results = deduped
	for index := range results {
		results[index].Score = cfg.ReleaseScore(&results[index])
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})
	logging.Info(fmt.Sprintf("🔎 The search for «%s» found %s in %s",
		query, countLabel(len(results), "result", "results"), logDuration(time.Since(startedAt))))
	jsonResponse(w, map[string]any{"ok": true, "query": query, "results": results})
}

// trashRoot returns the configured trash directory, or "" when none is set.
func trashRoot(cfg *Config) string {
	if cfg == nil || cfg.TrashPath == nil {
		return ""
	}
	return strings.TrimSpace(*cfg.TrashPath)
}

// missingSearchOutcome is the result of a whole-series missing search.
// Searched is how many gaps were actually looked up: a synchronous caller stops
// at its deadline and gets the partial answer, while the background job goes on
// to the end.
type missingSearchOutcome struct {
	// UpgradeSeason is the season of a search for better versions; zero for
	// the missing-episode search.
	UpgradeSeason int64
	Results       []gh2EpisodeResult
	Gaps          [][2]int64
	// SlowGaps are the gaps with no copy the profile can confirm: the slow
	// job runs the eD2k search and lists the outside-profile copies for them,
	// without holding back the fast search.
	SlowGaps      [][2]int64
	TotalMissing  int
	Searched      int
	Complete      bool
	MetadataReady bool
}

// missingSearchUnit is one step of a whole-series search, as the interface
// shows it while the job runs: the series metadata, the local archive and the
// feeds, one episode on the remote sources, one season on eD2k.
type missingSearchUnit struct {
	// ID identifies the step within one search ("metadata", "local", "ep:3:7",
	// "ed2k:3"). The display form is built from Kind and the season/episode.
	ID string
	// Kind is "metadata", "local", "season" (one query for a season's gaps),
	// "episode" or "ed2k".
	Kind string
	// Season and Episode are zero for the steps that cover no episode.
	Season  int64
	Episode int64
	// State is "pending", "running", "done" or "stopped".
	State string
	// Done and Total count the sources that answered for one episode; both stay
	// zero for the steps with nothing to count.
	Done  int
	Total int
	// Found is how many usable releases the step added.
	Found int
	// Source names the provider that answered last (webSearchSourceName marks
	// the group of web engines, which answers as one).
	Source string
}

// missingSearchUpdate is the live state of a whole-series search: the plan, how
// far it got and the releases found so far. It is published on every change, so
// the interface can show results while the search still runs.
type missingSearchUpdate struct {
	Units    []missingSearchUnit
	Results  []gh2EpisodeResult
	Done     int
	Total    int
	Phase    string
	Revision int64
}

// missingSearchPublishInterval keeps a burst of source answers from rebuilding
// the whole snapshot for every one of them: the panel polls every two seconds.
const missingSearchPublishInterval = 300 * time.Millisecond

// missingSearchReporter owns the live state of one search and hands immutable
// updates to the caller. A nil reporter is valid and does nothing, so the
// synchronous API (no progress observer) needs no special cases.
type missingSearchReporter struct {
	emit     missingSearchProgress
	cfg      *Config
	mu       sync.Mutex
	units    []missingSearchUnit
	index    map[string]int
	gaps     [][2]int64
	perGap   [][]episodeSource
	done     int
	total    int
	phase    string
	revision int64
	last     time.Time
}

func newMissingSearchReporter(emit missingSearchProgress, cfg *Config) *missingSearchReporter {
	if emit == nil {
		return nil
	}
	return &missingSearchReporter{emit: emit, cfg: cfg, index: map[string]int{}}
}

// plan sets the steps of the search and the gaps they cover.
func (r *missingSearchReporter) plan(gaps [][2]int64, units []missingSearchUnit) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.gaps = gaps
	r.perGap = make([][]episodeSource, len(gaps))
	r.units = append([]missingSearchUnit(nil), units...)
	r.index = make(map[string]int, len(units))
	for index := range r.units {
		r.index[r.units[index].ID] = index
	}
	r.total = len(gaps)
	r.mu.Unlock()
	r.publish(true)
}

// addUnits appends the steps discovered while the search runs: the eD2k seasons
// that still have a gap once the torrents have answered.
func (r *missingSearchReporter) addUnits(units ...missingSearchUnit) {
	if r == nil || len(units) == 0 {
		return
	}
	r.mu.Lock()
	for _, unit := range units {
		if _, exists := r.index[unit.ID]; exists {
			continue
		}
		r.index[unit.ID] = len(r.units)
		r.units = append(r.units, unit)
	}
	r.mu.Unlock()
	r.publish(false)
}

func (r *missingSearchReporter) updateUnit(id string, update func(*missingSearchUnit)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if index, ok := r.index[id]; ok {
		update(&r.units[index])
	}
	r.mu.Unlock()
}

func (r *missingSearchReporter) start(id string) {
	r.updateUnit(id, func(unit *missingSearchUnit) { unit.State = "running" })
	r.publish(false)
}

// sources records how many sources of one episode have answered and which one
// answered last.
func (r *missingSearchReporter) sources(id string, done, total int, source string) {
	r.updateUnit(id, func(unit *missingSearchUnit) {
		unit.Done, unit.Total, unit.Source = done, total, source
	})
	r.publish(false)
}

// finish closes one step: done, or stopped when the caller cancelled and the
// step did not answer.
func (r *missingSearchReporter) finish(id string, found int, complete bool) {
	r.updateUnit(id, func(unit *missingSearchUnit) {
		unit.Found = found
		if complete {
			unit.State = "done"
		} else {
			unit.State = "stopped"
		}
	})
	r.publish(true)
}

func (r *missingSearchReporter) episodes(done int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.done = done
	r.mu.Unlock()
	r.publish(false)
}

func (r *missingSearchReporter) setPhase(phase string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.phase = phase
	r.mu.Unlock()
	r.publish(true)
}

// results publishes the accepted releases of one gap: they replace what the same
// gap showed before, because the eD2k fallback and the last resort arrive later.
func (r *missingSearchReporter) results(gap int, list []episodeSource) {
	if r == nil || gap < 0 {
		return
	}
	r.mu.Lock()
	if gap < len(r.perGap) {
		r.perGap[gap] = append([]episodeSource(nil), list...)
		r.revision++
	}
	r.mu.Unlock()
	r.publish(false)
}

// final publishes the definitive list, already ordered and deduplicated by the
// caller as the answer of the search.
func (r *missingSearchReporter) final(results []gh2EpisodeResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.revision++
	update := missingSearchUpdate{
		Units:    append([]missingSearchUnit(nil), r.units...),
		Results:  results,
		Done:     r.done,
		Total:    r.total,
		Phase:    r.phase,
		Revision: r.revision,
	}
	r.mu.Unlock()
	r.emit(update)
}

func (r *missingSearchReporter) publish(force bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !force && time.Since(r.last) < missingSearchPublishInterval {
		r.mu.Unlock()
		return
	}
	r.last = time.Now()
	update := missingSearchUpdate{
		Units:    append([]missingSearchUnit(nil), r.units...),
		Results:  r.buildResultsLocked(),
		Done:     r.done,
		Total:    r.total,
		Phase:    r.phase,
		Revision: r.revision,
	}
	r.mu.Unlock()
	r.emit(update)
}

// buildResultsLocked is the display list: the accepted releases of every gap,
// deduplicated by release and origin and scored so the table can sort them.
func (r *missingSearchReporter) buildResultsLocked() []gh2EpisodeResult {
	seen := map[string]struct{}{}
	results := []gh2EpisodeResult{}
	for index, gap := range r.gaps {
		for _, result := range r.perGap[index] {
			key, ok := releaseDedupKey(&result.Release)
			if !ok {
				continue
			}
			key += ":" + result.Origin
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			results = append(results, gh2EpisodeResult{
				Release: result.Release,
				Origin:  result.Origin,
				Season:  gap[0],
				Episode: gap[1],
			})
		}
	}
	if r.cfg != nil {
		for index := range results {
			results[index].Release.Score = r.cfg.ReleaseScore(&results[index].Release)
		}
	}
	return results
}

// missingSearchEpisodeUnit is the plan step of one gap: its episode on every
// configured source.
func missingSearchEpisodeUnit(season, episode int64) string {
	return fmt.Sprintf("ep:%d:%d", season, episode)
}

// missingSearchSeasonUnit is the plan step of the eD2k fallback for a season,
// which answers for every gap of it at once.
func missingSearchSeasonUnit(season int64) string {
	return fmt.Sprintf("ed2k:%d", season)
}

// missingSearchSweepUnit is the step of the season sweep.
func missingSearchSweepUnit(season int64) string {
	return fmt.Sprintf("season:%d", season)
}

// missingSweepMinGaps is how many gaps a season needs before one season query
// replaces their episode queries: with a single gap the season query would be
// one request more, not one less.
const missingSweepMinGaps = 2

// sweepMissingSeasons runs one season query for every season with at least
// missingSweepMinGaps gaps, a few seasons at a time, and gives each gap the
// releases of that season that match it. covered marks the gaps the sweep left
// with an acceptable copy: they need no episode query of their own.
func sweepMissingSeasons(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, gaps [][2]int64,
	perGap, accepted [][]episodeSource, covered []bool, owned map[[2]int64]models.ArchiveQuality,
	accept func(int) []episodeSource, reporter *missingSearchReporter) {
	bySeason := map[int64][]int{}
	seasons := []int64{}
	for index, gap := range gaps {
		if _, seen := bySeason[gap[0]]; !seen {
			seasons = append(seasons, gap[0])
		}
		bySeason[gap[0]] = append(bySeason[gap[0]], index)
	}
	swept := seasons[:0]
	for _, season := range seasons {
		if len(bySeason[season]) >= missingSweepMinGaps {
			swept = append(swept, season)
		}
	}
	if len(swept) == 0 {
		return
	}
	units := make([]missingSearchUnit, 0, len(swept))
	for _, season := range swept {
		units = append(units, missingSearchUnit{ID: missingSearchSweepUnit(season), Kind: "season", Season: season, State: "pending"})
	}
	reporter.addUnits(units...)
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	var mu sync.Mutex
sweep:
	for _, season := range swept {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break sweep
		}
		wg.Add(1)
		go func(season int64) {
			defer recoverGoroutine("search missing season")
			defer wg.Done()
			defer func() { <-sem }()
			unitID := missingSearchSweepUnit(season)
			reporter.start(unitID)
			searchCtx := withSearchProgress(ctx, func(state searchProgress) {
				reporter.sources(unitID, state.Done, state.Total, state.Source)
			})
			releases := s.engine.SearchSeriesSeason(searchCtx, cfg, series, season, true)
			found := 0
			mu.Lock()
			for _, index := range bySeason[season] {
				fresh := map[string]struct{}{}
				for _, release := range releases {
					if gh2ReleaseMatchesSeriesEpisode(&release, series, season, gaps[index][1]) {
						perGap[index] = append(perGap[index], episodeSource{Release: release, Origin: episodeOriginIndexer})
						if key, ok := releaseDedupKey(&release); ok {
							fresh[key] = struct{}{}
						}
					}
				}
				if len(fresh) == 0 {
					continue
				}
				accepted[index] = accept(index)
				_, inHand := owned[gaps[index]]
				listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, inHand)
				reporter.results(index, listed)
				found += len(listed)
				// Covered only by what this sweep brought: a stored row from the
				// archive or the feeds may be stale, so it does not spare the
				// online episode query.
				for _, kept := range accepted[index] {
					if key, ok := releaseDedupKey(&kept.Release); ok {
						if _, fromSweep := fresh[key]; fromSweep {
							covered[index] = true
							break
						}
					}
				}
			}
			mu.Unlock()
			reporter.finish(unitID, found, ctx.Err() == nil)
		}(season)
	}
	wg.Wait()
}

// searchMissingEpisodes searches every missing episode of one series: the
// local archive and feeds first, then each episode on the indexers, then eD2k
// per season when the operator enabled the fallback. There is no cap: a series
// with a hundred gaps is searched in full, and the caller can report progress.
//
// The context is the whole budget: a synchronous caller gives it a deadline and
// receives the episodes looked up so far, while the background job gives it the
// cancel button. Only the gaps whose search actually ran are marked as
// searched, so an interrupted pass does not push them behind the deep interval.
func searchMissingEpisodes(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, progress missingSearchProgress) missingSearchOutcome {
	return searchSeriesEpisodes(ctx, s, cfg, series, 0, progress)
}

// searchSeriesEpisodes is searchMissingEpisodes and, with upgradeSeason above
// zero, the search for better versions of one season: every episode of it,
// the ones already in the library too. An episode in hand only lists the
// copies that would replace it by the same upgrade rules the cycle applies
// (resolution, source, HDR, audio, the minimum score gap); a missing one of
// that season lists what it would list in the missing search.
func searchSeriesEpisodes(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, progress missingSearchProgress) missingSearchOutcome {
	return searchSeriesEpisodesMode(ctx, s, cfg, series, upgradeSeason, true, nil, progress)
}

// searchSeriesEpisodesFast is the fast half of the whole-series search: the
// archive, the feeds and the indexers, without the eD2k season queries. The
// interface runs it as its own job so the fast results and the bulk action are
// available at once; the slow half (eD2k and the outside-profile copies) runs
// in the separate job built from its SlowGaps.
func searchSeriesEpisodesFast(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, progress missingSearchProgress) missingSearchOutcome {
	return searchSeriesEpisodesMode(ctx, s, cfg, series, upgradeSeason, false, nil, progress)
}

// searchSeriesEpisodesFastWithLocal is searchSeriesEpisodesFast and calls
// onLocal as soon as the archive and feed phase finishes, with the gaps the
// profile has not filled yet: the interface starts the slow eD2k job there, so
// its wait overlaps the online indexer searches.
func searchSeriesEpisodesFastWithLocal(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, onLocal func([][2]int64), progress missingSearchProgress) missingSearchOutcome {
	return searchSeriesEpisodesMode(ctx, s, cfg, series, upgradeSeason, false, onLocal, progress)
}

func searchSeriesEpisodesMode(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, includeED2K bool, onLocal func([][2]int64), progress missingSearchProgress) missingSearchOutcome {
	outcome := missingSearchOutcome{UpgradeSeason: upgradeSeason}
	// The interface follows the plan while the search runs: what has answered,
	// what is being interrogated now and what still has to be asked.
	reporter := newMissingSearchReporter(progress, cfg)
	reporter.plan(nil, []missingSearchUnit{{ID: "metadata", Kind: "metadata", State: "running"}})
	// A newly added series may not have season counts yet. Populate them before
	// calculating gaps so the first manual search does not misleadingly report
	// zero episodes just because the background refresh has not run.
	if metadataConfigured(cfg) {
		stale, err := s.db.SeriesMetadataStale(series.Name, 24)
		if err != nil || stale {
			if err := refreshSeriesMetadataForSearch(ctx, cfg, s.db, series); err != nil {
				logging.Debug("manual missing search: metadata refresh unavailable", "series", series.Name, "error", err)
			}
		}
	}
	reporter.finish("metadata", 0, true)
	// The Missing tab and this search must answer with the same list: an
	// episode already in hand is not a gap, even while it is still seeding in
	// the download folder and has no archive path yet.
	allGaps, err := s.db.ArchiveGapsForSeries(series.Name)
	if err != nil {
		allGaps = nil
	}
	gaps := make([][2]int64, 0, len(allGaps))
	for _, gap := range allGaps {
		if containsInt64(series.IgnoredSeasons, gap[0]) {
			continue
		}
		if !SeasonAllowedForScan(series.Seasons, gap[0]) {
			continue
		}
		if upgradeSeason > 0 && gap[0] != upgradeSeason {
			continue
		}
		gaps = append(gaps, gap)
	}
	// The episodes already in the library: in the search for better versions
	// they are searched too, and each keeps only what beats its copy.
	owned := map[[2]int64]models.ArchiveQuality{}
	if upgradeSeason > 0 {
		for key, held := range s.db.SeriesQualityIndex(series.Name, upgradeSeason, cfg).Best {
			owned[key] = held
			gaps = append(gaps, key)
		}
		sort.Slice(gaps, func(i, j int) bool { return gaps[i][1] < gaps[j][1] })
	}
	outcome.Gaps = gaps
	outcome.TotalMissing = len(gaps)
	units := make([]missingSearchUnit, 0, len(gaps)+2)
	units = append(units,
		missingSearchUnit{ID: "metadata", Kind: "metadata", State: "done"},
		missingSearchUnit{ID: "local", Kind: "local"},
	)
	for _, gap := range gaps {
		units = append(units, missingSearchUnit{
			ID:      missingSearchEpisodeUnit(gap[0], gap[1]),
			Kind:    "episode",
			Season:  gap[0],
			Episode: gap[1],
			State:   "pending",
		})
	}
	reporter.plan(gaps, units)
	reporter.episodes(0)
	perGap := make([][]episodeSource, len(gaps))
	accepted := make([][]episodeSource, len(gaps))
	accept := func(index int) []episodeSource {
		list := finalizeEpisodeSearchResults(perGap[index], cfg, series)
		if held, ok := owned[gaps[index]]; ok {
			list = betterThanOwned(list, held, cfg)
		}
		return list
	}
	// The local archive and the rows the feeds already brought answer without
	// any network traffic: they are published at once, while the online search
	// is starting, so the operator sees something in the first second.
	reporter.start("local")
	localFound := 0
	for index, gap := range gaps {
		perGap[index] = append(perGap[index], gh2StoredSeriesEpisodeSources(s, series, gap[0], gap[1])...)
		accepted[index] = accept(index)
		_, inHand := owned[gap]
		listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, inHand)
		localFound += len(listed)
		reporter.results(index, listed)
	}
	reporter.finish("local", localFound, true)
	if onLocal != nil {
		localSlow := make([][2]int64, 0)
		for index, gap := range gaps {
			if _, inHand := owned[gap]; inHand {
				continue
			}
			if len(accepted[index]) == 0 {
				localSlow = append(localSlow, gap)
			}
		}
		onLocal(localSlow)
	}
	searchedGaps := make([]bool, len(gaps))
	if s.engine == nil {
		// Nothing to ask online (dry run or a deliberately engine-less daemon):
		// the gaps were covered by the archive and the stored results.
		for index := range searchedGaps {
			searchedGaps[index] = true
			reporter.finish(missingSearchEpisodeUnit(gaps[index][0], gaps[index][1]), len(accepted[index]), true)
		}
		reporter.episodes(len(gaps))
	}
	// A season with several gaps is swept first with one season query: an
	// indexer answers it with the episodes and the packs of that season in one
	// request, instead of one request per gap. A gap the sweep leaves with an
	// acceptable copy is done; every other gap still gets its own episode
	// search below, so nothing the episode query would find is lost.
	sweptCovered := make([]bool, len(gaps))
	if s.engine != nil && len(gaps) > 0 {
		sweepMissingSeasons(ctx, s, cfg, series, gaps, perGap, accepted, sweptCovered, owned, accept, reporter)
	}
	if s.engine != nil && len(gaps) > 0 {
		// A generic title query can return only recent episodes and miss an old
		// gap. Search every gap with the structured TV identity, a few at a
		// time so the indexers are not flooded.
		sem := make(chan struct{}, 3)
		var wg sync.WaitGroup
		var done atomic.Int64
		for index := range gaps {
			if sweptCovered[index] {
				searchedGaps[index] = true
				_, inHand := owned[gaps[index]]
				listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, inHand)
				reporter.finish(missingSearchEpisodeUnit(gaps[index][0], gaps[index][1]), len(listed), true)
				reporter.episodes(int(done.Add(1)))
			}
		}
	search:
		for index, gap := range gaps {
			if sweptCovered[index] {
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break search
			}
			wg.Add(1)
			go func(index int, season, episode int64) {
				defer recoverGoroutine("search missing episode")
				defer wg.Done()
				defer func() { <-sem }()
				unitID := missingSearchEpisodeUnit(season, episode)
				reporter.start(unitID)
				// The panel names the source that answered last, so a long wait
				// shows what is being interrogated instead of a bare spinner.
				searchCtx := withSearchProgress(ctx, func(state searchProgress) {
					reporter.sources(unitID, state.Done, state.Total, state.Source)
				})
				for _, release := range s.engine.SearchSeriesEpisode(searchCtx, cfg, series, season, episode, true) {
					if gh2ReleaseMatchesSeriesEpisode(&release, series, season, episode) {
						perGap[index] = append(perGap[index], episodeSource{Release: release, Origin: episodeOriginIndexer})
					}
				}
				accepted[index] = accept(index)
				_, inHand := owned[gap]
				listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, inHand)
				reporter.results(index, listed)
				complete := ctx.Err() == nil
				if complete {
					searchedGaps[index] = true
				}
				reporter.finish(unitID, len(listed), complete)
				reporter.episodes(int(done.Add(1)))
			}(index, gap[0], gap[1])
		}
		wg.Wait()
	}
	cancelled := ctx.Err() != nil
	// The gaps the profile could not fill are the slow plane's work: eD2k and
	// the outside-profile copies the interface shows in its own tab.
	slowGaps := make([][2]int64, 0)
	for index, gap := range gaps {
		if _, inHand := owned[gap]; inHand {
			continue
		}
		if len(accepted[index]) == 0 {
			slowGaps = append(slowGaps, gap)
		}
	}
	outcome.SlowGaps = slowGaps
	results := []gh2EpisodeResult{}
	// Nothing usable from the torrent plane for some gaps: ask eD2k/Kad too, on
	// the same explicit switch as the automatic fallback. The check uses the
	// filtered results, so a stored release rejected by quality or language
	// does not hide the gap. One query per season (not per episode) keeps the
	// wait bounded: aMule serialises its searches.
	//
	// A caller that has already given up does not start it: aMule answers one
	// season at a time and the wait is minutes.
	if includeED2K && ed2kFallbackEligible(cfg) && !cancelled {
		searched := map[int64]bool{}
		for _, gap := range gaps {
			if ctx.Err() != nil {
				break
			}
			season := gap[0]
			if searched[season] {
				continue
			}
			needsFallback := false
			for index := range gaps {
				if _, inHand := owned[gaps[index]]; !inHand && gaps[index][0] == season && len(accepted[index]) == 0 {
					needsFallback = true
					break
				}
			}
			if !needsFallback {
				continue
			}
			searched[season] = true
			unitID := missingSearchSeasonUnit(season)
			reporter.addUnits(missingSearchUnit{ID: unitID, Kind: "ed2k", Season: season, State: "running"})
			reporter.setPhase("ed2k")
			candidates := ed2kManualSeasonFallback(ctx, s.engine, cfg, series, season)
			if len(candidates) == 0 {
				reporter.finish(unitID, 0, true)
				continue
			}
			added := 0
			for index, candidateGap := range gaps {
				if _, inHand := owned[candidateGap]; inHand || candidateGap[0] != season || len(accepted[index]) != 0 {
					continue
				}
				for _, release := range candidates {
					if gh2ReleaseMatchesSeriesEpisode(&release, series, season, candidateGap[1]) {
						perGap[index] = append(perGap[index], episodeSource{Release: release, Origin: episodeOriginED2K})
					}
				}
				accepted[index] = finalizeEpisodeSearchResults(perGap[index], cfg, series)
				listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, false)
				added += len(listed)
				reporter.results(index, listed)
			}
			reporter.finish(unitID, added, true)
		}
		reporter.setPhase("")
	}
	for index, gap := range gaps {
		season, episode := gap[0], gap[1]
		_, inHand := owned[gap]
		// Within the profile first; then the copies the profile can confirm as a
		// last resort, then the ones whose name declares no language, marked
		// «fuori profilo»: the operator sees every copy the search really found.
		listed := displayedEpisodeSources(perGap[index], accepted[index], cfg, series, inHand)
		for _, result := range listed {
			results = append(results, gh2EpisodeResult{
				Release: result.Release,
				Origin:  result.Origin,
				Season:  season,
				Episode: episode,
			})
		}
	}
	seen := map[string]struct{}{}
	deduped := make([]gh2EpisodeResult, 0, len(results))
	for _, result := range results {
		key, ok := releaseDedupKey(&result.Release)
		if !ok {
			continue
		}
		key += ":" + result.Origin
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, result)
	}
	results = deduped
	for index := range results {
		results[index].Release.Score = cfg.ReleaseScore(&results[index].Release)
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Release.Score > results[j].Release.Score
	})
	// The definitive list is published before the write, so the operator gets
	// the answer while the archive is storing it.
	reporter.final(results)
	// Persist what the search found, exactly like a single-episode search: the
	// archive can then answer the next click locally instead of throwing the
	// result away with this response.
	if len(results) > 0 {
		releases := make([]models.Release, 0, len(results))
		for _, result := range results {
			releases = append(releases, result.Release)
		}
		if s.archive != nil {
			if err := s.archive.SaveBatch(releases, cfg); err != nil {
				logging.Warn("failed to save missing-episode search results to archive",
					"series", series.Name, "error", err)
			}
		}
		if s.db != nil {
			if err := s.db.RecordSeenBatch(releases, cfg); err != nil {
				logging.Warn("missing-episode search seen recording failed", "error", err)
			}
		}
	}
	for index, gap := range gaps {
		if _, inHand := owned[gap]; inHand || !searchedGaps[index] {
			continue
		}
		_ = s.db.MarkGapSearched(series.Name, gap[0], gap[1])
	}
	// Searched is what the caller may rely on: a synchronous call that hit its
	// deadline returns a partial set, and says so with Complete.
	for _, ok := range searchedGaps {
		if ok {
			outcome.Searched++
		}
	}
	outcome.Complete = !cancelled && outcome.Searched == len(gaps)
	if upgradeSeason > 0 {
		what := fmt.Sprintf("better versions of %s season %d", series.Name, upgradeSeason)
		if cancelled {
			logging.Info(fmt.Sprintf("🔎 Search for %s stopped early: %s for %d of %d episodes",
				what, countLabel(len(results), "result", "results"), outcome.Searched, len(gaps)))
		} else {
			logging.Info(fmt.Sprintf("🔎 Search for %s: %s for %s",
				what, countLabel(len(results), "result", "results"), countLabel(len(gaps), "episode", "episodes")))
		}
	} else if cancelled {
		logging.Info(fmt.Sprintf("🔎 Search for the missing episodes of %s stopped early: %s for %d of %d episodes",
			series.Name, countLabel(len(results), "result", "results"), outcome.Searched, len(gaps)))
	} else {
		logging.Info(fmt.Sprintf("🔎 Search for the missing episodes of %s: %s for %s",
			series.Name, countLabel(len(results), "result", "results"), countLabel(len(gaps), "episode", "episodes")))
	}
	seasonMetadata, _ := s.db.SeriesSeasonCounts(series.Name)
	outcome.Results = results
	outcome.MetadataReady = len(seasonMetadata) > 0 || len(allGaps) > 0
	return outcome
}

// slowDisplayedSources is the list of the slow plane for one gap: the copies
// within the profile as normal results, the last resort in the requested
// language, and the copies whose name declares no language marked as outside
// the profile. It is the same classification the search uses, applied to the
// outside-profile rows and the eD2k candidates together.
func slowDisplayedSources(sources []episodeSource, cfg *Config, series *SeriesConfig) []episodeSource {
	kept := make([]episodeSource, 0, len(sources))
	seen := map[string]struct{}{}
	add := func(list []episodeSource) {
		for _, result := range list {
			key, ok := releaseDedupKey(&result.Release)
			if !ok {
				continue
			}
			key += ":" + result.Origin
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			kept = append(kept, result)
		}
	}
	add(finalizeEpisodeSearchResults(sources, cfg, series))
	add(lastResortEpisodeSources(sources, cfg, series))
	add(outsideProfileEpisodeSources(sources, cfg, series))
	return kept
}

// gapSlowGate carries the final gaps and the outside-profile extras from the
// fast job to a slow job started while the fast search is still running. Until
// the fast job finishes the slow job keeps its results for itself; when the
// gate opens it drops the rows of gaps the indexers filled and adds the extras
// the indexer phase found.
type gapSlowGate struct {
	ready chan struct{}
	once  sync.Once
	mu    sync.Mutex
	// allowed is nil until the gate opens.
	allowed map[[2]int64]bool
	extras  []gh2EpisodeResult
}

func newGapSlowGate() *gapSlowGate {
	return &gapSlowGate{ready: make(chan struct{})}
}

func (g *gapSlowGate) release(gaps [][2]int64, extras []gh2EpisodeResult) {
	if g == nil {
		return
	}
	g.once.Do(func() {
		allowed := make(map[[2]int64]bool, len(gaps))
		for _, gap := range gaps {
			allowed[gap] = true
		}
		g.mu.Lock()
		g.allowed = allowed
		g.extras = append([]gh2EpisodeResult(nil), extras...)
		g.mu.Unlock()
		close(g.ready)
	})
}

func (g *gapSlowGate) opened() bool {
	if g == nil {
		return true
	}
	select {
	case <-g.ready:
		return true
	default:
		return false
	}
}

func (g *gapSlowGate) wait(ctx context.Context) (map[[2]int64]bool, []gh2EpisodeResult, bool) {
	if g == nil {
		return nil, nil, true
	}
	select {
	case <-g.ready:
	case <-ctx.Done():
		return nil, nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allowed, append([]gh2EpisodeResult(nil), g.extras...), true
}

// searchSeriesSlowEpisodes is the slow half of the whole-series search: the
// outside-profile copies the fast search found are published at once, then
// eD2k/Kad answers for the seasons of the gaps that still have no copy the
// profile can confirm. It runs in its own background job, so the fast results
// and their bulk action never wait for aMule.
func searchSeriesSlowEpisodes(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, slowGaps [][2]int64, extras []gh2EpisodeResult, progress missingSearchProgress) missingSearchOutcome {
	return searchSeriesSlowEpisodesGated(ctx, s, cfg, series, upgradeSeason, slowGaps, extras, nil, progress)
}

// searchSeriesSlowEpisodesGated is searchSeriesSlowEpisodes with an optional
// gate for the slow job started before the fast search ends. While the gate is
// closed no live update is emitted; when it opens the job keeps only the final
// gaps, adds the extras the fast search found and publishes the current state.
func searchSeriesSlowEpisodesGated(ctx context.Context, s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, slowGaps [][2]int64, extras []gh2EpisodeResult, gate *gapSlowGate, progress missingSearchProgress) missingSearchOutcome {
	outcome := missingSearchOutcome{UpgradeSeason: upgradeSeason, Gaps: slowGaps, TotalMissing: len(slowGaps)}
	gateOpen := gate == nil
	emit := func(update missingSearchUpdate) {
		if progress == nil || !gateOpen {
			return
		}
		progress(update)
	}
	reporter := newMissingSearchReporter(emit, cfg)
	seasons := make([]int64, 0)
	seenSeason := map[int64]bool{}
	if s.engine != nil && ed2kFallbackEligible(cfg) {
		for _, gap := range slowGaps {
			if !seenSeason[gap[0]] {
				seenSeason[gap[0]] = true
				seasons = append(seasons, gap[0])
			}
		}
	}
	units := make([]missingSearchUnit, 0, len(seasons))
	for _, season := range seasons {
		units = append(units, missingSearchUnit{ID: missingSearchSeasonUnit(season), Kind: "ed2k", Season: season, State: "pending"})
	}
	reporter.plan(slowGaps, units)
	if len(seasons) > 0 {
		reporter.setPhase("ed2k")
	}
	perGap := make([][]episodeSource, len(slowGaps))
	gapIndex := map[[2]int64]int{}
	for index, gap := range slowGaps {
		gapIndex[gap] = index
	}
	allowed := map[[2]int64]bool{}
	if gate == nil {
		for _, gap := range slowGaps {
			allowed[gap] = true
		}
	} else {
		allowed = nil
	}
	if gate == nil {
		for _, extra := range extras {
			if index, ok := gapIndex[[2]int64{extra.Season, extra.Episode}]; ok {
				perGap[index] = append(perGap[index], episodeSource{Release: extra.Release, Origin: extra.Origin})
			}
		}
	}
	resultGaps := slowGaps
	listed := func(index int) []episodeSource {
		if allowed != nil && !allowed[slowGaps[index]] {
			return nil
		}
		return slowDisplayedSources(perGap[index], cfg, series)
	}
	publishAll := func() {
		for index := range slowGaps {
			reporter.results(index, listed(index))
		}
	}
	if gate == nil {
		publishAll()
	}
	// adopt reads the gate once the fast search has released it: it filters the
	// gaps and adds the outside-profile rows the fast phase collected.
	adopt := func(wait bool) bool {
		if gate == nil || allowed != nil {
			return true
		}
		if !wait && !gate.opened() {
			return false
		}
		finalAllowed, extraRows, ok := gate.wait(ctx)
		if !ok {
			return false
		}
		allowed = finalAllowed
		resultGaps = make([][2]int64, 0, len(slowGaps))
		for _, gap := range slowGaps {
			if allowed[gap] {
				resultGaps = append(resultGaps, gap)
			}
		}
		for _, extra := range extraRows {
			key := [2]int64{extra.Season, extra.Episode}
			if !allowed[key] {
				continue
			}
			if index, ok := gapIndex[key]; ok {
				perGap[index] = append(perGap[index], episodeSource{Release: extra.Release, Origin: extra.Origin})
			}
		}
		gateOpen = true
		reporter.setPhase("ed2k")
		publishAll()
		return true
	}
	if gate != nil {
		adopt(false)
	}
	for _, season := range seasons {
		if ctx.Err() != nil {
			break
		}
		if gate != nil && allowed != nil {
			needed := false
			for _, gap := range slowGaps {
				if gap[0] == season && allowed[gap] {
					needed = true
					break
				}
			}
			if !needed {
				reporter.finish(missingSearchSeasonUnit(season), 0, true)
				continue
			}
		}
		unitID := missingSearchSeasonUnit(season)
		reporter.start(unitID)
		candidates := ed2kManualSeasonFallback(ctx, s.engine, cfg, series, season)
		added := 0
		for index, gap := range slowGaps {
			if gap[0] != season {
				continue
			}
			if allowed != nil && !allowed[gap] {
				continue
			}
			for _, release := range candidates {
				if gh2ReleaseMatchesSeriesEpisode(&release, series, season, gap[1]) {
					perGap[index] = append(perGap[index], episodeSource{Release: release, Origin: episodeOriginED2K})
				}
			}
			if gateOpen {
				list := listed(index)
				added += len(list)
				reporter.results(index, list)
			} else {
				added += len(slowDisplayedSources(perGap[index], cfg, series))
			}
		}
		reporter.finish(unitID, added, ctx.Err() == nil)
		if gate != nil && allowed == nil {
			adopt(false)
		}
	}
	if gate != nil && allowed == nil {
		adopt(true)
	}
	if ctx.Err() != nil && allowed == nil {
		// The fast search was cancelled before its gate opened: this slow job is
		// cancelled with it and must not publish a partial list it cannot trust.
		gateOpen = true
		allowed = map[[2]int64]bool{}
		resultGaps = nil
	}
	cancelled := ctx.Err() != nil
	results := []gh2EpisodeResult{}
	for _, gap := range resultGaps {
		index := gapIndex[gap]
		for _, result := range listed(index) {
			results = append(results, gh2EpisodeResult{
				Release: result.Release,
				Origin:  result.Origin,
				Season:  gap[0],
				Episode: gap[1],
			})
		}
	}
	seen := map[string]struct{}{}
	deduped := make([]gh2EpisodeResult, 0, len(results))
	for _, result := range results {
		key, ok := releaseDedupKey(&result.Release)
		if !ok {
			continue
		}
		key += ":" + result.Origin
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, result)
	}
	results = deduped
	for index := range results {
		results[index].Release.Score = cfg.ReleaseScore(&results[index].Release)
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Release.Score > results[j].Release.Score
	})
	reporter.final(results)
	if len(results) > 0 {
		releases := make([]models.Release, 0, len(results))
		for _, result := range results {
			releases = append(releases, result.Release)
		}
		if s.archive != nil {
			if err := s.archive.SaveBatch(releases, cfg); err != nil {
				logging.Warn("failed to save eD2k search results to archive",
					"series", series.Name, "error", err)
			}
		}
		if s.db != nil {
			if err := s.db.RecordSeenBatch(releases, cfg); err != nil {
				logging.Warn("eD2k search seen recording failed", "error", err)
			}
		}
	}
	if upgradeSeason > 0 {
		logging.Info(fmt.Sprintf("🔎 eD2k and outside-profile search for %s season %d: %s for %s",
			series.Name, upgradeSeason, countLabel(len(results), "result", "results"), countLabel(len(resultGaps), "episode", "episodes")))
	} else {
		logging.Info(fmt.Sprintf("🔎 eD2k and outside-profile search for the missing episodes of %s: %s for %s",
			series.Name, countLabel(len(results), "result", "results"), countLabel(len(resultGaps), "episode", "episodes")))
	}
	outcome.Gaps = resultGaps
	outcome.TotalMissing = len(resultGaps)
	outcome.Searched = len(resultGaps)
	outcome.Complete = !cancelled
	outcome.Results = results
	outcome.MetadataReady = true
	return outcome
}

// DecodeOptionalJSON decodes a request body that may be absent: an empty body
// leaves the target at its zero value, a malformed one answers 400.
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if r.Body == nil {
		return true
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	if err := json.Unmarshal(body, target); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func gh6DecodeOptionalJSON(r *http.Request, target any) error {
	if r.ContentLength == 0 {
		return nil
	}
	err := decodeJSON(r, target)
	if err == io.EOF {
		return nil
	}
	return err
}

// withSearchStages attaches an observer of the stages of a manual episode
// search: "sources" before the indexer fan-out and "ed2k" before the fallback.
// The inline episode panel uses it to say what the search is doing; the cycle
// and the other callers carry no observer and pay nothing for it.
func withSearchStages(ctx context.Context, report func(string)) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, searchStageContextKey{}, report)
}

// betterThanOwned keeps the sources that would replace the copy in the
// library: the upgrade rules of the acquisition cycle, with its minimum score
// gap. A copy of the same quality, or a worse one, is not a better version.
func betterThanOwned(sources []episodeSource, owned models.ArchiveQuality, cfg *Config) []episodeSource {
	kept := sources[:0:0]
	for _, source := range sources {
		release := source.Release
		quality := release.Quality
		if upgradeReasonWith(&quality, &owned.Quality, cfg.ReleaseScore(&release), owned.Score, cfg.UpgradeMinScoreDiff, cfg.Settings) != "" {
			kept = append(kept, source)
		}
	}
	return kept
}
