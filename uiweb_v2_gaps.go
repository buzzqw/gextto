package gextto

// uiweb_v2_gaps.go is the Missing tab of the Series page: the missing episodes
// grouped by series and season instead of one flat row per episode. A click on
// an episode opens the same search window as the series page (results from the
// local archive, then online, each with Download); "Cerca mancanti" searches a
// whole series and reports the outcome next to it.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

// v2SeriesPage is /?view=series: the monitored list or the Missing tab.
type v2SeriesPage struct {
	Tab       string
	Monitored v2PanelsView
	Gaps      v2GapsView
	GapCount  int
}

// v2GapsView is the Missing tab.
type v2GapsView struct {
	Total       int
	SeriesCount int
	Filter      string
	// Open unfolds every series: few of them, or a filter typed on purpose.
	Open   bool
	Series []v2GapSeries
}

type v2GapSeries struct {
	Name     string
	PathName string
	Count    int
	Latest   string
	Seasons  []v2GapSeason
}

type v2GapSeason struct {
	Season   int64
	Episodes []v2GapEpisode
}

type v2GapEpisode struct {
	Season  int64
	Episode int64
	Code    string
	AirDate string
}

func v2SeriesPageFrom(s *AppState, r *http.Request) v2SeriesPage {
	page := v2SeriesPage{Tab: "monitored"}
	gaps, _ := libraryGaps(s)
	page.GapCount = len(gaps)
	if r.FormValue("tab") == "gaps" {
		page.Tab = "gaps"
		page.Gaps = v2GapsViewFrom(gaps, r.FormValue("f"))
		return page
	}
	page.Monitored = v2PanelsViewFrom(s, r, "series")
	return page
}

// v2GapsViewFrom groups the missing episodes by series (alphabetical) and
// season; filter keeps the series whose name contains it.
func v2GapsViewFrom(gaps []libraryGap, filter string) v2GapsView {
	view := v2GapsView{Filter: strings.TrimSpace(filter)}
	needle := strings.ToLower(view.Filter)
	bySeries := map[string]*v2GapSeries{}
	for _, gap := range gaps {
		if needle != "" && !strings.Contains(strings.ToLower(gap.Series), needle) {
			continue
		}
		series := bySeries[gap.Series]
		if series == nil {
			series = &v2GapSeries{Name: gap.Series, PathName: url.PathEscape(gap.Series)}
			bySeries[gap.Series] = series
		}
		series.Count++
		view.Total++
		if gap.AirDate > series.Latest {
			series.Latest = gap.AirDate
		}
		episode := v2GapEpisode{Season: gap.Season, Episode: gap.Episode, AirDate: gap.AirDate,
			Code: fmt.Sprintf("S%02dE%02d", gap.Season, gap.Episode)}
		placed := false
		for i := range series.Seasons {
			if series.Seasons[i].Season == gap.Season {
				series.Seasons[i].Episodes = append(series.Seasons[i].Episodes, episode)
				placed = true
				break
			}
		}
		if !placed {
			series.Seasons = append(series.Seasons, v2GapSeason{Season: gap.Season, Episodes: []v2GapEpisode{episode}})
		}
	}
	for _, series := range bySeries {
		sort.Slice(series.Seasons, func(i, j int) bool { return series.Seasons[i].Season < series.Seasons[j].Season })
		for _, season := range series.Seasons {
			sort.Slice(season.Episodes, func(i, j int) bool { return season.Episodes[i].Episode < season.Episodes[j].Episode })
		}
		view.Series = append(view.Series, *series)
	}
	sort.Slice(view.Series, func(i, j int) bool {
		return strings.ToLower(view.Series[i].Name) < strings.ToLower(view.Series[j].Name)
	})
	view.SeriesCount = len(view.Series)
	view.Open = view.Filter != "" || view.SeriesCount <= 3
	return view
}

// gapSlowSearchKind is the job kind of the slow half of the missing search:
// the eD2k season queries and the outside-profile copies, shown in their own
// tab so the fast results and the bulk action never wait for aMule.
const gapSlowSearchKind = "missing-ed2k"

// v2GapSearchUnit is one step of the search plan as the panel prints it.
type v2GapSearchUnit struct {
	// Code is the display code ("S03E07", "S03") of an episode or season step.
	Code string
	// Kind is "metadata", "local", "season", "episode" or "ed2k": the template turns it
	// into a translated label.
	Kind string
	// State is "pending", "running", "done" or "stopped".
	State  string
	Done   int
	Total  int
	Found  int
	Source string
	// WebSource is set when the last answer came from the group of web engines.
	WebSource bool
}

// v2GapSearchProgress is the live state of a running whole-series search: how
// many episodes are done, the plan step by step and the releases found so far.
type v2GapSearchProgress struct {
	Done  int
	Total int
	Phase string
	// Units are the steps that started or finished; Pending the ones still
	// waiting, so the panel can name what remains without listing every row
	// twice.
	Units        []v2GapSearchUnit
	Pending      []v2GapSearchUnit
	PendingCount int
	Results      []v2SourceRow
	Revision     int64
}

// v2GapSearchResult is the outcome shown next to a series after "Cerca
// mancanti". It carries the releases themselves, not just their count.
type v2GapSearchResult struct {
	Error    string
	Results  int
	Episodes int
	Total    int
	Series   string
	Sources  v2SourcesView
	Running  bool
	Queued   bool
	JobID    string
	Filter   string
	Slot     string
	Progress v2GapSearchProgress
	// Units and Live are the same plan and results while the job runs: they are
	// read from Progress and kept separate so the template stays readable.
	Units        []v2GapSearchUnit
	Pending      []v2GapSearchUnit
	PendingCount int
	Live         []v2SourceRow
	// Groups is Live grouped by episode for the table.
	Groups []v2SourceGroup
	// Extras are the copies the profile refuses, grouped by episode and listed
	// below the plan and the cancel button.
	Extras      []v2SourceGroup
	ExtrasCount int
	// CopiesURL is where the table asks for the other copies of one episode.
	CopiesURL   string
	LiveRev     int64
	LiveChanged bool
	// Stopped marks a search the operator cancelled: the results it had already
	// found stay on the page, without the bulk action they cannot justify.
	Stopped bool
	// Season is the season of a search for better versions (zero for the
	// missing-episode search): the result and the bulk button speak of
	// better versions instead of missing episodes.
	Season int64
	// picks are the releases «Aggiungi le migliori puntate mancanti» queues:
	// the best copy for each missing episode, one per release. They are not
	// rendered.
	picks []v2GapPick
	// Picks counts them: the bulk button is shown only when there is
	// something to queue.
	Picks int
	// Unshared counts the releases the bulk action leaves out because the
	// indexer says nobody shares them.
	Unshared int
	// SlowJobID is the separate background job of the eD2k search and the
	// outside-profile copies for the gaps the fast search could not fill. Empty
	// when there is nothing for the slow plane to do.
	SlowJobID string
}

// v2GapSearchUnitFrom turns one step of the plan into what the panel prints.
func v2GapSearchUnitFrom(unit missingSearchUnit) v2GapSearchUnit {
	view := v2GapSearchUnit{
		Kind:   unit.Kind,
		State:  unit.State,
		Done:   unit.Done,
		Total:  unit.Total,
		Found:  unit.Found,
		Source: unit.Source,
	}
	switch unit.Kind {
	case "episode":
		view.Code = fmt.Sprintf("S%02dE%02d", unit.Season, unit.Episode)
	case "ed2k", "season":
		view.Code = fmt.Sprintf("S%02d", unit.Season)
	}
	if view.Source == webSearchSourceName {
		view.Source = ""
		view.WebSource = true
	}
	return view
}

// v2GapSearchProgressFromUpdate is what the job carries while the search runs.
func v2GapSearchProgressFromUpdate(update missingSearchUpdate) v2GapSearchProgress {
	progress := v2GapSearchProgress{
		Done:     update.Done,
		Total:    update.Total,
		Phase:    update.Phase,
		Revision: update.Revision,
	}
	// A series with a hundred gaps would print a hundred finished rows: the
	// panel keeps the phases, the steps that are working and the three episodes
	// finished last, and summarises the ones still to query under the list.
	finished := make([]v2GapSearchUnit, 0, len(update.Units))
	for _, unit := range update.Units {
		view := v2GapSearchUnitFrom(unit)
		switch {
		case view.State == "pending":
			progress.Pending = append(progress.Pending, view)
		case view.Kind == "episode" && view.State == "done":
			finished = append(finished, view)
		default:
			progress.Units = append(progress.Units, view)
		}
	}
	if len(finished) > 3 {
		finished = finished[len(finished)-3:]
	}
	progress.Units = append(progress.Units, finished...)
	progress.PendingCount = len(progress.Pending)
	if len(update.Results) > 0 {
		progress.Results = make([]v2SourceRow, 0, len(update.Results))
		for index := range update.Results {
			result := &update.Results[index]
			progress.Results = append(progress.Results,
				v2SourceRowFromRelease(&result.Release, result.Origin, result.Season, result.Episode))
		}
	}
	return progress
}

// v2GapPick is one release the bulk action queues and the missing episodes it
// fills: a pack fills several at once, and the log has to name them all. The
// gaps keep their own season, because a multi-season pack fills more than one.
type v2GapPick struct {
	Result gh2EpisodeResult
	Gaps   [][2]int64
}

func v2GapSearchRedirect(filter string) string {
	redirect := "/?view=series&tab=gaps"
	if filter = strings.TrimSpace(filter); filter != "" {
		redirect += "&f=" + url.QueryEscape(filter)
	}
	return redirect
}

func v2GapSearchResultFromOutcome(outcome missingSearchOutcome, redirect, series string) v2GapSearchResult {
	view := v2GapSearchResult{
		Episodes: outcome.Searched,
		Total:    outcome.TotalMissing,
		Series:   series,
		Season:   outcome.UpgradeSeason,
		Sources:  v2SourcesView{Redirect: redirect, ShowEpisode: true},
	}
	rows := make([]v2SourceRow, 0, len(outcome.Results))
	for _, result := range outcome.Results {
		rows = append(rows, v2SourceRowFromRelease(&result.Release, result.Origin, result.Season, result.Episode))
	}
	results, extras := v2SplitSourceRows(rows)
	view.Sources.Results = results
	view.Sources.Groups = v2SourceGroups(view.Sources.Results)
	view.Sources.Extras = v2SourceGroups(extras)
	view.Sources.ExtrasCount = len(extras)
	view.Results = len(view.Sources.Results)
	view.ExtrasCount = len(extras)
	view.picks, view.Unshared = v2BestGapPicks(outcome.Results, outcome.Gaps, outcome.UpgradeSeason > 0)
	view.Picks = len(view.picks)
	return view
}

// v2BestGapPicks chooses, for every missing episode the search found, the copy
// to queue: a copy someone shares before one only leechers have, then within
// the profile before a last-resort copy, then the highest score, then the most
// seeders. A release that covers several episodes (a multi-episode file or a
// pack) is queued once: the episodes it covers are not downloaded again on
// their own.
//
// A copy the profile cannot confirm because its name declares no language
// (outside profile) is never queued here: it is listed among the extras and
// the operator downloads it one by one. Adding it automatically would download
// a release whose language nobody declared, typically a non-Italian one.
//
// A release the indexer reports with nobody sharing it is left out, as the
// cycle does (swarmBlockReason): it would wait for a file list that never
// comes. For better versions (upgrade) a copy with no seeders is left out even
// when it has leechers, because the copy in the library is already complete.
// The second value counts the distinct releases left out.
//
// The coverage is read against every gap of the series, not only the results:
// the search asks each episode on its own, so a pack can answer for one of them
// and hold the others. Those episodes are filled by the pack all the same, and
// the bulk action has to count and name them.
func v2BestGapPicks(results []gh2EpisodeResult, gaps [][2]int64, upgrade bool) ([]v2GapPick, int) {
	type episodeKey struct{ season, episode int64 }
	approval := ""
	if upgrade {
		approval = "upgrade"
	}
	best := map[episodeKey]gh2EpisodeResult{}
	unshared := map[string]bool{}
	for _, result := range results {
		if result.Season < 1 || result.Episode < 1 || !v2GapReleaseDownloadable(&result.Release) {
			continue
		}
		if result.Release.OutsideProfile {
			continue
		}
		if swarmBlockReason(&result.Release, approval) != "" {
			unshared[v2GapReleaseIdentity(&result.Release)] = true
			continue
		}
		key := episodeKey{season: result.Season, episode: result.Episode}
		if current, ok := best[key]; !ok || v2GapPickPreferred(result, current) {
			best[key] = result
		}
	}
	// The gaps are the episodes there is something to fill, whether the search
	// found a result for each of them or not.
	targets := make(map[episodeKey]struct{}, len(gaps))
	for _, gap := range gaps {
		if gap[0] < 1 || gap[1] < 1 {
			continue
		}
		targets[episodeKey{season: gap[0], episode: gap[1]}] = struct{}{}
	}
	if len(targets) == 0 {
		for key := range best {
			targets[key] = struct{}{}
		}
	}
	// One entry per release: the same pack can be the best copy of several
	// episodes, and it has to reach the engine once.
	candidates := map[string]gh2EpisodeResult{}
	for _, result := range best {
		key := v2GapReleaseIdentity(&result.Release)
		if current, ok := candidates[key]; !ok || v2GapPickPreferred(result, current) {
			candidates[key] = result
		}
	}
	ordered := make([]gh2EpisodeResult, 0, len(candidates))
	for _, result := range candidates {
		ordered = append(ordered, result)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return v2GapPickPreferred(ordered[i], ordered[j])
	})
	covered := map[episodeKey]bool{}
	picks := make([]v2GapPick, 0, len(ordered))
	for _, candidate := range ordered {
		filled := make([][2]int64, 0, 1)
		for key := range targets {
			if covered[key] || !v2GapReleaseCovers(&candidate.Release, key.season, key.episode) {
				continue
			}
			filled = append(filled, [2]int64{key.season, key.episode})
		}
		if len(filled) == 0 {
			continue
		}
		sort.Slice(filled, func(i, j int) bool {
			if filled[i][0] != filled[j][0] {
				return filled[i][0] < filled[j][0]
			}
			return filled[i][1] < filled[j][1]
		})
		picks = append(picks, v2GapPick{Result: candidate, Gaps: filled})
		for key := range targets {
			if v2GapReleaseCovers(&candidate.Release, key.season, key.episode) {
				covered[key] = true
			}
		}
	}
	return picks, len(unshared)
}

// v2GapAddedEpisodesText names the episodes the bulk action queued, season by
// season and in the compact form of the log: "S01E01–S01E03, S02E04". A pack
// counts once for every episode it fills.
func v2GapAddedEpisodesText(picks []v2GapPick) string {
	bySeason := map[int64][]int64{}
	seasons := make([]int64, 0, 1)
	for _, pick := range picks {
		for _, gap := range pick.Gaps {
			if _, seen := bySeason[gap[0]]; !seen {
				seasons = append(seasons, gap[0])
			}
			bySeason[gap[0]] = append(bySeason[gap[0]], gap[1])
		}
	}
	sort.Slice(seasons, func(i, j int) bool { return seasons[i] < seasons[j] })
	parts := make([]string, 0, len(seasons))
	for _, season := range seasons {
		if label := episodeRangeLabel(season, bySeason[season]); label != "" {
			parts = append(parts, label)
		}
	}
	return strings.Join(parts, ", ")
}

// v2GapPickPreferred reports whether candidate is the copy to queue over
// current: a swarm someone seeds (or one the indexer does not count) beats a
// leechers-only one, then the profile beats a last resort, which beats a copy
// whose name declares no language, then the score, then the seeders, then the
// origin (a live indexer result over a stored one).
func v2GapPickPreferred(candidate, current gh2EpisodeResult) bool {
	if candidateTier, currentTier := swarmTier(&candidate.Release), swarmTier(&current.Release); candidateTier != currentTier {
		return candidateTier > currentTier
	}
	if candidateTier, currentTier := gapReleaseTier(&candidate.Release), gapReleaseTier(&current.Release); candidateTier != currentTier {
		return candidateTier > currentTier
	}
	if candidate.Release.Score != current.Release.Score {
		return candidate.Release.Score > current.Release.Score
	}
	if candidate.Release.Seeders != current.Release.Seeders {
		return candidate.Release.Seeders > current.Release.Seeders
	}
	if rank := v2GapOriginRank(candidate.Origin); rank != v2GapOriginRank(current.Origin) {
		return rank > v2GapOriginRank(current.Origin)
	}
	// Same score, seeders and origin: pick the same one on every run.
	return strings.ToLower(candidate.Release.Title) < strings.ToLower(current.Release.Title)
}

// gapReleaseTier ranks a copy of the bulk action by what the profile can say
// about it: within the profile first, then the last resort (the requested
// language, a resolution outside it), then a copy whose name declares no
// language at all. A higher tier wins.
func gapReleaseTier(release *models.Release) int {
	switch {
	case release == nil:
		return 2
	case release.OutsideProfile:
		return 0
	case release.LastResort:
		return 1
	default:
		return 2
	}
}

func v2GapOriginRank(origin string) int {
	switch {
	case strings.EqualFold(origin, episodeOriginIndexer):
		return 3
	case strings.EqualFold(origin, episodeOriginArchive):
		return 2
	case strings.EqualFold(origin, episodeOriginFeed):
		return 1
	default:
		return 0
	}
}

// v2GapReleaseDownloadable reports whether a result carries a usable transfer.
func v2GapReleaseDownloadable(release *models.Release) bool {
	if release == nil {
		return false
	}
	if strings.TrimSpace(release.Magnet) != "" || strings.TrimSpace(release.Ed2kLink) != "" {
		return true
	}
	return release.TorrentURL != nil && strings.TrimSpace(*release.TorrentURL) != ""
}

// v2GapReleaseIdentity names a release for de-duplication: its infohash, the
// infohash the indexer declared, its link or, as a last resort, its title.
func v2GapReleaseIdentity(release *models.Release) string {
	if hash, err := releaseIdentityHash(release); err == nil && hash != "" {
		return "hash:" + strings.ToLower(hash)
	}
	if hash := strings.ToLower(strings.TrimSpace(release.InfoHash)); hash != "" {
		return "hash:" + hash
	}
	if strings.TrimSpace(release.Magnet) != "" {
		return "link:" + strings.TrimSpace(release.Magnet)
	}
	if release.TorrentURL != nil && strings.TrimSpace(*release.TorrentURL) != "" {
		return "url:" + strings.TrimSpace(*release.TorrentURL)
	}
	return "title:" + strings.ToLower(strings.TrimSpace(release.Title))
}

// v2GapReleaseCovers reports whether the release holds that episode: its own
// number, its declared range, or the whole season of a complete pack.
func v2GapReleaseCovers(release *models.Release, season, episode int64) bool {
	if release == nil || !release.CoversSeason(season) {
		return false
	}
	if hasCompleteRange(release) {
		return true
	}
	if release.Episode != nil && *release.Episode == episode {
		return true
	}
	for _, value := range release.EpisodeRange {
		if value == episode {
			return true
		}
	}
	return false
}

// V2SeriesGapsListPartial renders only the list of missing episodes, filtered
// by `f`. The search box above it asks for this while the person types, so the
// list narrows without a full page load and the focus stays in the field.
func V2SeriesGapsListPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	gaps, _ := libraryGaps(s)
	v2Render(w, http.StatusOK, "v2_gaps_list_wrap", v2GapsViewFrom(gaps, r.FormValue("f")), s)
}

// V2SeriesGapsSearch is POST /series/gaps/search: it starts the whole-series
// search as a background job and answers with a fragment that polls it. The
// search used to stop at 15 episodes and hold the request open for minutes;
// the job covers every gap and can be followed (or cancelled) while it runs.
func V2SeriesGapsSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	name := strings.TrimSpace(r.FormValue("series"))
	filter := strings.TrimSpace(r.FormValue("filter"))
	slot := strings.TrimSpace(r.FormValue("slot"))
	redirect := v2GapSearchRedirect(filter)
	// A season asks for its better versions: every episode of it, the ones in
	// the library too. Without it the search covers the missing episodes.
	upgradeSeason, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("season")), 10, 64)
	if upgradeSeason < 0 {
		upgradeSeason = 0
	}
	view := v2GapSearchResult{
		Filter:  filter,
		Slot:    slot,
		Season:  upgradeSeason,
		Sources: v2SourcesView{Redirect: redirect, ShowEpisode: true},
	}
	if name == "" {
		view.Error = "Serie non indicata."
	} else if cfg := latestConfig(s); cfg == nil {
		view.Error = "Ricerca non avviata."
	} else if series := findSeries(cfg, name); series == nil {
		view.Error = "Serie non trovata."
	} else {
		if slot == "series" || strings.HasPrefix(slot, "series-") {
			// Started from the series page: the Download buttons of the results
			// must come back there, not to the Missing tab.
			redirect = "/?view=series&series=" + url.QueryEscape(series.Name)
			view.Sources.Redirect = redirect
		}
		kind, key := "missing-search", "missing-search:"+strings.ToLower(series.Name)
		if upgradeSeason > 0 {
			kind, key = "upgrade-search", fmt.Sprintf("upgrade-search:%s:%d", strings.ToLower(series.Name), upgradeSeason)
		}
		job, created := s.jobs.Create(kind, key)
		if job == nil {
			// The manager is closed (the daemon is shutting down): there is no
			// job to show, and a nil dereference would take the page with it.
			view.Error = "Ricerca non avviata."
		} else if created {
			if err := s.jobs.Start(job.ID, func(ctx context.Context, jobID string) {
				gate := newGapSlowGate()
				slowJobID := ""
				finalized := false
				defer func() {
					if finalized {
						return
					}
					if slowJobID != "" {
						s.jobs.Cancel(slowJobID)
					}
					gate.release(nil, nil)
				}()
				onLocal := func(localSlowGaps [][2]int64) {
					if slowJobID != "" || s.engine == nil || !ed2kFallbackEligible(cfg) || len(localSlowGaps) == 0 {
						return
					}
					slowJobID = startEarlyGapSlowSearchJob(s, cfg, series, upgradeSeason, localSlowGaps, gate, filter, slot, redirect, jobID)
				}
				outcome := searchSeriesEpisodesFastWithLocal(ctx, s, cfg, series, upgradeSeason, onLocal, func(update missingSearchUpdate) {
					progress := 0.0
					if update.Total > 0 {
						progress = float64(update.Done) / float64(update.Total)
					}
					s.jobs.SetProgress(jobID, progress, update.Phase)
					s.jobs.SetResult(jobID, v2GapSearchProgressFromUpdate(update))
				})
				// The copies whose language the profile cannot confirm go to
				// the slow tab; the fast results keep the ones it can confirm
				// or take as a last resort, so the bulk action is available
				// while the eD2k search is still running in its own job.
				fastRows := make([]gh2EpisodeResult, 0, len(outcome.Results))
				extras := make([]gh2EpisodeResult, 0)
				for _, result := range outcome.Results {
					if result.Release.OutsideProfile {
						extras = append(extras, result)
						continue
					}
					fastRows = append(fastRows, result)
				}
				fastOutcome := outcome
				fastOutcome.Results = fastRows
				if ctx.Err() != nil {
					if slowJobID != "" {
						s.jobs.Cancel(slowJobID)
					}
					gate.release(nil, nil)
					finalized = true
					// The operator stopped the search: keep what it had already
					// found, so the results they were reading do not vanish.
					partial := v2GapSearchResultFromOutcome(fastOutcome, redirect, series.Name)
					partial.Stopped = true
					partial.picks, partial.Picks = nil, 0
					partial.Unshared = 0
					s.jobs.SetResult(jobID, partial)
					return
				}
				result := v2GapSearchResultFromOutcome(fastOutcome, redirect, series.Name)
				finalSlowID := slowJobID
				switch {
				case finalSlowID != "" && len(outcome.SlowGaps) == 0 && len(extras) == 0:
					// The indexers filled every gap the local phase had left:
					// the early slow job has nothing left to show.
					s.jobs.Cancel(finalSlowID)
					gate.release(nil, nil)
					finalized = true
					finalSlowID = ""
				case finalSlowID != "":
					gate.release(outcome.SlowGaps, extras)
					finalized = true
				default:
					gate.release(nil, nil)
					finalSlowID = startGapSlowSearchJob(s, cfg, series, upgradeSeason, outcome.SlowGaps, extras, filter, slot, redirect)
					finalized = true
				}
				result.SlowJobID = finalSlowID
				s.jobs.SetResult(jobID, result)
				s.jobs.SetProgress(jobID, 1, "done")
			}); err != nil {
				s.jobs.Fail(job.ID, err)
				view.Error = "Ricerca non avviata."
			}
		}
		if view.Error == "" {
			current := *job
			if snapshot, ok := s.jobs.Get(job.ID); ok {
				current = snapshot
			}
			view.Running = true
			view.JobID = job.ID
			view.CopiesURL = v2GapCopiesURL(job.ID, filter, slot)
			view.Queued = current.State == JobQueued
			if current.State == JobRunning {
				if progress, ok := current.Result.(v2GapSearchProgress); ok {
					view.Progress = progress
					v2GapSearchApplyLive(&view, progress, false)
				}
			}
		}
	}
	v2Render(w, http.StatusOK, "v2_gap_search_result", view, s)
}

// startGapSlowSearchJob starts the slow half of a missing search as its own
// background job: the outside-profile copies the fast search found and, when
// the eD2k fallback is enabled, one eD2k query per season of the gaps the
// profile could not fill. It returns the job id, or "" when there is nothing
// for the slow plane to do. A running job for the same series and gaps is
// reused rather than started twice.
func startGapSlowSearchJob(s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, slowGaps [][2]int64, extras []gh2EpisodeResult, filter, slot, redirect string) string {
	needED2K := s.engine != nil && ed2kFallbackEligible(cfg) && len(slowGaps) > 0
	if len(extras) == 0 && !needED2K {
		return ""
	}
	gapsCopy := sortedGapPairs(slowGaps)
	seriesCopy := *series
	key := fmt.Sprintf("%s:%s:%d:%v", gapSlowSearchKind, strings.ToLower(seriesCopy.Name), upgradeSeason, gapsCopy)
	return runGapSlowSearchJob(s, cfg, &seriesCopy, upgradeSeason, gapsCopy, extras, filter, slot, redirect, nil, key)
}

// startEarlyGapSlowSearchJob starts the eD2k part of the slow search while the
// fast search is still asking the indexers, with its own gate: until the fast
// search releases the gate the slow job keeps its rows private.
func startEarlyGapSlowSearchJob(s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, slowGaps [][2]int64, gate *gapSlowGate, filter, slot, redirect, fastJobID string) string {
	gapsCopy := sortedGapPairs(slowGaps)
	seriesCopy := *series
	key := fmt.Sprintf("%s:early:%s", gapSlowSearchKind, fastJobID)
	return runGapSlowSearchJob(s, cfg, &seriesCopy, upgradeSeason, gapsCopy, nil, filter, slot, redirect, gate, key)
}

func sortedGapPairs(gaps [][2]int64) [][2]int64 {
	copied := append([][2]int64(nil), gaps...)
	sort.Slice(copied, func(i, j int) bool {
		if copied[i][0] != copied[j][0] {
			return copied[i][0] < copied[j][0]
		}
		return copied[i][1] < copied[j][1]
	})
	return copied
}

func runGapSlowSearchJob(s *AppState, cfg *Config, series *SeriesConfig, upgradeSeason int64, slowGaps [][2]int64, extras []gh2EpisodeResult, filter, slot, redirect string, gate *gapSlowGate, key string) string {
	extrasCopy := append([]gh2EpisodeResult(nil), extras...)
	job, created := s.jobs.Create(gapSlowSearchKind, key)
	if job == nil {
		if gate != nil {
			gate.release(nil, nil)
		}
		return ""
	}
	if created {
		if err := s.jobs.Start(job.ID, func(ctx context.Context, jobID string) {
			outcome := searchSeriesSlowEpisodesGated(ctx, s, cfg, series, upgradeSeason, slowGaps, extrasCopy, gate, func(update missingSearchUpdate) {
				s.jobs.SetProgress(jobID, 0, update.Phase)
				s.jobs.SetResult(jobID, v2GapSearchProgressFromUpdate(update))
			})
			result := v2GapSearchResultFromOutcome(outcome, redirect, series.Name)
			result.Filter = filter
			result.Slot = slot
			if ctx.Err() != nil {
				result.Stopped = true
				result.picks, result.Picks = nil, 0
				result.Unshared = 0
			}
			s.jobs.SetResult(jobID, result)
			s.jobs.SetProgress(jobID, 1, "done")
		}); err != nil {
			s.jobs.Fail(job.ID, err)
			if gate != nil {
				gate.release(nil, nil)
			}
			return ""
		}
	} else if gate != nil {
		gate.release(nil, nil)
	}
	return job.ID
}

// v2GapSearchApplyLive copies the plan and the partial results of a running job
// into the view the panel renders. includeExtras is true only for the slow job:
// the fast panel leaves the outside-profile copies to its own tab.
func v2GapSearchApplyLive(view *v2GapSearchResult, progress v2GapSearchProgress, includeExtras bool) {
	view.Units = progress.Units
	view.Pending = progress.Pending
	view.PendingCount = len(progress.Pending)
	results, extras := v2SplitSourceRows(progress.Results)
	view.Live = results
	view.Groups = v2SourceGroups(view.Live)
	if includeExtras {
		view.Extras = v2SourceGroups(extras)
		view.ExtrasCount = len(extras)
	} else {
		view.Extras = nil
		view.ExtrasCount = 0
	}
	view.LiveRev = progress.Revision
}

// v2GapSearchStatusView is the state of one search, as the polling fragment and
// the cancel button render it.
func v2GapSearchStatusView(r *http.Request, s *AppState) v2GapSearchResult {
	filter := strings.TrimSpace(r.FormValue("filter"))
	slot := strings.TrimSpace(r.FormValue("slot"))
	view := v2GapSearchResult{
		Filter:  filter,
		Slot:    slot,
		Sources: v2SourcesView{Redirect: v2GapSearchRedirect(filter), ShowEpisode: true},
	}
	redirect := strings.TrimSpace(r.FormValue("redirect"))
	if redirect != "" {
		view.Sources.Redirect = redirect
	}
	id := strings.TrimSpace(r.FormValue("job"))
	job, ok := s.jobs.Get(id)
	if !ok {
		view.Error = "Ricerca non trovata o scaduta."
		return view
	}
	switch job.State {
	case JobQueued, JobRunning:
		view.Running = true
		view.Queued = job.State == JobQueued
		view.JobID = job.ID
		view.CopiesURL = v2GapCopiesURL(job.ID, filter, slot)
		if progress, ok := job.Result.(v2GapSearchProgress); ok {
			view.Progress = progress
			v2GapSearchApplyLive(&view, progress, job.Kind == gapSlowSearchKind)
		}
		// The results are sent again only when there is something new: the
		// block is replaced out of band, so a Download button the operator
		// reached with the keyboard is not thrown away by every poll.
		clientRev, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("rev")), 10, 64)
		view.LiveChanged = view.LiveRev != clientRev
	case JobSucceeded:
		if result, ok := job.Result.(v2GapSearchResult); ok {
			view = result
			view.Filter = filter
			view.Slot = slot
			// The bulk button needs the job to read the chosen releases.
			view.JobID = job.ID
			view.CopiesURL = v2GapCopiesURL(job.ID, filter, slot)
			view.Sources.CopiesURL = view.CopiesURL
			// The redirect was decided when the job started: the Missing
			// tab comes back to the tab, the series page to the series.
			view.Running = false
		} else {
			view.Error = "Ricerca non riuscita."
		}
	case JobFailed:
		view.Error = job.Error
		if view.Error == "" {
			view.Error = "Ricerca non riuscita."
		}
	case JobCanceled:
		if result, ok := job.Result.(v2GapSearchResult); ok {
			view = result
			view.Filter = filter
			view.Slot = slot
			view.JobID = job.ID
			view.CopiesURL = v2GapCopiesURL(job.ID, filter, slot)
			view.Sources.CopiesURL = view.CopiesURL
			view.Running = false
			view.Stopped = true
			view.picks, view.Picks = nil, 0
			view.Unshared = 0
		} else {
			view.Error = "Ricerca annullata."
		}
	default:
		view.Error = "Ricerca annullata."
	}
	if redirect != "" {
		view.Sources.Redirect = redirect
	}
	return view
}

// v2GapCopiesURL is where the results table asks for the other copies of one
// episode: the table adds the season and the episode, the endpoint reads them.
func v2GapCopiesURL(jobID, filter, slot string) string {
	query := url.Values{}
	query.Set("job", jobID)
	query.Set("filter", filter)
	query.Set("slot", slot)
	return "/series/gaps/search/copies?" + query.Encode()
}

// V2SeriesGapsSearchStatus is GET /series/gaps/search/status: it renders the
// running plan and results or, once the job is done, the same result table. The
// response replaces the polled fragment; the results block is updated out of
// band and only when it changed.
func V2SeriesGapsSearchStatus(w http.ResponseWriter, r *http.Request, s *AppState) {
	id := strings.TrimSpace(r.FormValue("job"))
	job, jobOK := s.jobs.Get(id)
	slow := strings.TrimSpace(r.FormValue("slow")) == "1" || (jobOK && job.Kind == gapSlowSearchKind)
	view := v2GapSearchStatusView(r, s)
	name := "v2_gap_search_final"
	if view.Running {
		name = "v2_gap_search_status"
	}
	if slow {
		switch {
		case view.Running && strings.TrimSpace(r.FormValue("initial")) == "1":
			name = "v2_gap_slow_running"
		case view.Running:
			name = "v2_gap_slow_status"
		default:
			name = "v2_gap_slow_final"
		}
	}
	v2Render(w, http.StatusOK, name, view, s)
}

// V2SeriesGapsSearchCancel is POST /series/gaps/search/cancel: it asks the job
// to stop and renders the search again, which shows the partial results when
// the worker has observed the cancellation.
func V2SeriesGapsSearchCancel(w http.ResponseWriter, r *http.Request, s *AppState) {
	id := strings.TrimSpace(r.FormValue("job"))
	slow := strings.TrimSpace(r.FormValue("slow")) == "1"
	if job, ok := s.jobs.Get(id); ok && job.Kind == gapSlowSearchKind {
		slow = true
	}
	if id != "" {
		s.jobs.Cancel(id)
	}
	name := "v2_gap_search_result"
	if slow {
		name = "v2_gap_slow_result"
	}
	v2Render(w, http.StatusOK, name, v2GapSearchStatusView(r, s), s)
}

// v2GapCopiesView is the list of the other copies of one episode.
type v2GapCopiesView struct {
	Rows     []v2SourceRow
	Redirect string
	Missing  bool
}

// V2SeriesGapsSearchCopies is GET /series/gaps/search/copies: the other copies
// of one episode, opened on demand under the row of the best one. A season
// query can answer with dozens of copies per gap, and sending them with every
// poll of the panel made the page megabytes wide.
func V2SeriesGapsSearchCopies(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := v2GapCopiesView{Redirect: v2GapSearchRedirect(strings.TrimSpace(r.FormValue("filter")))}
	if redirect := strings.TrimSpace(r.FormValue("redirect")); redirect != "" {
		view.Redirect = redirect
	}
	season, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("season")), 10, 64)
	episode, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("episode")), 10, 64)
	// The extras table has its own disclosure: it lists only the copies the
	// profile refuses, while the results table lists only the accepted ones.
	extras := strings.TrimSpace(r.FormValue("outside")) == "1"
	rows := []v2SourceRow{}
	if job, ok := s.jobs.Get(strings.TrimSpace(r.FormValue("job"))); ok {
		switch current := job.Result.(type) {
		case v2GapSearchProgress:
			rows = current.Results
		case v2GapSearchResult:
			rows = append(rows, current.Sources.Results...)
			for _, group := range current.Sources.Extras {
				rows = append(rows, group.Best)
				rows = append(rows, group.Others...)
			}
		}
	}
	kept := make([]v2SourceRow, 0, len(rows))
	for _, row := range rows {
		if row.OutsideProfile == extras {
			kept = append(kept, row)
		}
	}
	for _, group := range v2SourceGroups(kept) {
		if group.Best.Season == season && group.Best.EpisodeNumber == episode {
			view.Rows = group.Others
			break
		}
	}
	view.Missing = len(view.Rows) == 0
	v2Render(w, http.StatusOK, "v2_gap_copies", view, s)
}

// v2GapDownloadBestResult is the answer of the bulk action: a toast, because
// the search results must stay on the page.
type v2GapDownloadBestResult struct {
	// Upgrade is the bulk action of a search for better versions.
	Upgrade bool
	Added   int
	// Episodes names the episodes the queued releases fill, because a pack is
	// one download for several episodes.
	Episodes string
	Error    bool
	Message  string
}

// V2SeriesGapsDownloadBest is POST /series/gaps/download-best: it queues, for
// every missing episode, the best copy found (a shared copy before one only
// leechers have, within the profile before a last resort, then the score, then
// the seeders), naming every episode a pack fills.
// It runs as a background job because a `.torrent` link has to be opened first:
// a series with a hundred gaps would otherwise hold the request for minutes.
func V2SeriesGapsDownloadBest(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := v2GapDownloadBestResult{}
	searchID := strings.TrimSpace(r.FormValue("job"))
	job, found := s.jobs.Get(searchID)
	result, resultOK := v2GapSearchResult{}, false
	if found {
		result, resultOK = job.Result.(v2GapSearchResult)
	}
	switch {
	case !found:
		view.Error = true
		view.Message = "Ricerca non trovata o scaduta: rilancia «Cerca mancanti»."
	case job.State != JobSucceeded || !resultOK:
		view.Error = true
		view.Message = "La ricerca non è ancora finita: aspetta i risultati."
	case len(result.picks) == 0:
		view.Error = true
		view.Message = "Nessuna puntata da aggiungere: la ricerca non ha risultati scaricabili."
	default:
		bulk, created := s.jobs.Create("missing-download", "missing-download:"+searchID)
		switch {
		case bulk == nil:
			view.Error = true
			view.Message = "Aggiunta non avviata."
		case !created:
			view.Error = true
			view.Message = "Aggiunta già in corso."
		default:
			picks := result.picks
			series := result.Series
			upgrade := result.Season > 0
			view.Upgrade = upgrade
			if err := s.jobs.Start(bulk.ID, func(ctx context.Context, id string) {
				added, episodes, rejected := 0, 0, 0
				queued := make([]v2GapPick, 0, len(picks))
				for index, pick := range picks {
					if ctx.Err() != nil {
						return
					}
					status, _ := AddRelease(s, pick.Result.Release)
					if (status >= 200 && status < 300) || status == http.StatusAccepted {
						added++
						episodes += len(pick.Gaps)
						queued = append(queued, pick)
					} else {
						rejected++
						logging.Debug("best missing episode not queued",
							"series", series, "title", pick.Result.Release.Title, "status", status)
					}
					s.jobs.SetProgress(id, float64(index+1)/float64(len(picks)), "")
				}
				// Name the episodes filled, not the releases queued: a pack is
				// one download for several episodes and the message lists them.
				message := fmt.Sprintf("📥 Added %s of «%s» to the downloads",
					countLabel(int64(episodes), "best missing episode", "best missing episodes"), series)
				if upgrade {
					message = fmt.Sprintf("📥 Added %s of «%s» to the downloads",
						countLabel(int64(episodes), "better version", "better versions"), series)
				}
				if episodes := v2GapAddedEpisodesText(queued); episodes != "" {
					message += ": " + episodes
				}
				if rejected > 0 {
					message += fmt.Sprintf("; %d could not be started", rejected)
				}
				logging.Info(message)
			}); err != nil {
				s.jobs.Fail(bulk.ID, err)
				view.Error = true
				view.Message = "Aggiunta non avviata."
			} else {
				view.Added = len(picks)
				view.Episodes = v2GapAddedEpisodesText(picks)
			}
		}
	}
	v2Render(w, http.StatusOK, "v2_gap_download_best_result", view, s)
}
