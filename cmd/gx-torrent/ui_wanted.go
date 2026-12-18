package main

// ui_wanted.go is the dedicated "wanted" page (/ui/wanted): the titles the
// operator is looking for. The list is edited here; the engine (see wanted.go)
// searches the configured indexers and the RSS feeds for each title, on the
// periodic cycle or immediately (the page's "Search all wanted" / per-row
// "Search" buttons). The "search in feeds" step probes the indexers and the
// configured RSS feeds for candidate series, filtered by the language/quality
// typed so far.
//
// A wanted title does not generate a feed or a rule: it is the engine that
// queries the indexers and the feeds for it.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/buzzqw/gextto/internal/rss"
	"github.com/buzzqw/gextto/internal/torznab"
)

// wantedEpisodeListMax bounds how many episodes the Have/Missing list of a
// wanted row shows before a trailing "+N".
const wantedEpisodeListMax = 24

// wantedSearchEpisodesMax bounds the episodes listed under one suggested title;
// the total count covers all of them.
const wantedSearchEpisodesMax = 12

// handleUIWanted adds, edits, pauses/resumes or removes one wanted title.
func (d *Daemon) handleUIWanted(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		d.handleUIWantedGet(w, r)
		return
	}
	if !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()
	// The page's find field saves without leaving the page: it asks for a
	// JSON answer (X-GX-Fetch) instead of the redirect, and gets the index of
	// the title it saved.
	fetchMode := r.Header.Get("X-GX-Fetch") != ""
	lang := d.uiLang(r)
	fail := func(msg string) {
		if fetchMode {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": uiTr(lang, msg)})
			return
		}
		d.renderWanted(w, r, msg)
	}
	savedName := ""
	list := d.wantedList()
	switch strings.TrimSpace(r.FormValue("op")) {
	case "remove":
		index, err := parseFormIndex(r.FormValue("index"))
		if err != nil || index < 0 || index >= len(list) {
			fail("The wanted title to remove does not exist anymore.")
			return
		}
		list = append(list[:index], list[index+1:]...)
	case "toggle-pause", "pause":
		index, err := parseFormIndex(r.FormValue("index"))
		if err != nil || index < 0 || index >= len(list) {
			fail("The wanted title to pause or resume does not exist anymore.")
			return
		}
		list[index].Paused = !list[index].Paused
	case "pause-all", "resume-all":
		paused := strings.TrimSpace(r.FormValue("op")) == "pause-all"
		for index := range list {
			list[index].Paused = paused
		}
	default:
		entry := wantedEntry{
			Name:          strings.TrimSpace(r.FormValue("name")),
			Kind:          strings.TrimSpace(r.FormValue("kind")),
			Seasons:       strings.TrimSpace(r.FormValue("seasons")),
			Language:      strings.TrimSpace(r.FormValue("language")),
			Subtitles:     strings.TrimSpace(r.FormValue("subtitles")),
			Quality:       strings.TrimSpace(r.FormValue("quality")),
			Profile:       strings.TrimSpace(r.FormValue("profile")),
			Exclude:       strings.TrimSpace(r.FormValue("exclude")),
			EpisodeFilter: strings.TrimSpace(r.FormValue("episode_filter")),
			Category:      strings.TrimSpace(r.FormValue("category")),
			SavePath:      strings.TrimSpace(r.FormValue("savepath")),
			Paused:        formBool(r, "paused"),
		}
		if entry.Name == "" {
			fail("A wanted title needs a name.")
			return
		}
		// defaults=1: what the form leaves empty comes from the last saved
		// title of the same kind (the find field saves with one click).
		if formBool(r, "defaults") {
			entry = wantedWithKindDefaults(list, entry)
		}
		savedName = entry.Name
		if pattern, ok := titleRegexPattern(entry.Name); ok {
			if _, err := regexp.Compile("(?i)" + pattern); err != nil {
				fail("The title regular expression is not valid.")
				return
			}
		}
		if _, err := rss.ParseEpisodeFilter(entry.episodeFilter()); err != nil {
			fail(err.Error())
			return
		}
		if index, err := parseFormIndex(r.FormValue("index")); err == nil && index >= 0 {
			if index >= len(list) {
				fail("The wanted title to edit does not exist anymore.")
				return
			}
			entry = keepLegacyQuality(r, entry, list[index].Quality)
			list[index] = entry
		} else {
			replaced := false
			for i := range list {
				if strings.EqualFold(list[i].Name, entry.Name) {
					entry = keepLegacyQuality(r, entry, list[i].Quality)
					list[i] = entry
					replaced = true
					break
				}
			}
			if !replaced {
				list = append(list, entry)
			}
		}
	}
	if err := d.saveWanted(list); err != nil {
		fail("Cannot save the wanted list: " + err.Error())
		return
	}
	d.pokeFeeds()
	if fetchMode {
		index := -1
		for i := range list {
			if savedName != "" && strings.EqualFold(list[i].Name, savedName) {
				index = i
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "index": index})
		return
	}
	http.Redirect(w, r, "/ui/wanted", http.StatusSeeOther)
}

func (d *Daemon) handleUIWantedGet(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	d.renderWanted(w, r, "")
}

// wantedEpisodeView is one episode of a wanted title for the episode grid: its
// state (downloaded, downloading or missing) and, when the episode is in the
// session, the torrent that holds it, so the page can link to it.
type wantedEpisodeView struct {
	Season   int     `json:"season"`
	Episode  int     `json:"episode"`
	Have     bool    `json:"have"`
	State    string  `json:"state"`
	Hash     string  `json:"hash,omitempty"`
	Name     string  `json:"name,omitempty"`
	Progress float64 `json:"progress,omitempty"`
	// Air is the air date from the real episode list (YYYY-MM-DD).
	Air string `json:"air,omitempty"`
}

// wantedEpisodeViews lists the known episodes of a wanted title, ordered by
// season then episode, with what the operator has: downloaded (taken by the
// engine, or in the session and complete), downloading (in the session, still
// running) or missing (seen in the feeds/indexers, not taken).
func (d *Daemon) wantedEpisodeViews(w wantedEntry) []wantedEpisodeView {
	d.mu.Lock()
	seen := map[string]smartEpisodes{}
	for key, eps := range d.state.WantedSeen {
		seen[key] = eps
	}
	taken := map[string]smartEpisodes{}
	for key, eps := range d.state.WantedTaken {
		taken[key] = eps
	}
	d.mu.Unlock()
	media := d.wantedSessionMedia(w)

	prefix := strings.TrimSpace(w.Name) + "\x00"
	states := map[[2]int]string{}
	mediaByKey := map[[2]int]torrentInfo{}
	var keys [][2]int
	record := func(k [2]int, state string) {
		if _, ok := states[k]; !ok {
			keys = append(keys, k)
		}
		states[k] = strongerEpisodeState(states[k], state)
	}
	add := func(byKey map[string]smartEpisodes, state string) {
		for key, eps := range byKey {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			season, err := strconv.Atoi(strings.TrimPrefix(key, prefix))
			if err != nil {
				continue
			}
			for token := range eps {
				episode, err := strconv.Atoi(strings.SplitN(token, "-", 2)[0])
				if err != nil {
					continue
				}
				record([2]int{season, episode}, state)
			}
		}
	}
	add(seen, wantedEpisodeMissing)
	add(taken, wantedEpisodeDownloaded)
	for ep, view := range media {
		state := wantedEpisodeDownloading
		if mediaDownloaded(view) {
			state = wantedEpisodeDownloaded
		}
		k := [2]int{ep.season, ep.episode}
		record(k, state)
		mediaByKey[k] = view
	}
	// The real episode list fills the gaps the feeds never showed: an episode
	// that exists and has aired counts as missing even if no release passed by.
	for _, ep := range d.wantedMetadataEpisodes(w, time.Now()) {
		record([2]int{ep.season, ep.episode}, wantedEpisodeMissing)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	airs := map[[2]int]string{}
	if d.metadataEpisodesEnabled() && w.kind() != "movie" {
		for _, e := range d.wantedMetadataFor(w.Name).Episodes {
			if at, ok := episodeAirTime(e); ok {
				airs[[2]int{e.Season, e.Number}] = at.Local().Format("2006-01-02")
			}
		}
	}
	out := make([]wantedEpisodeView, 0, len(keys))
	for _, k := range keys {
		state := states[k]
		view := wantedEpisodeView{
			Season:  k[0],
			Episode: k[1],
			Have:    state == wantedEpisodeDownloaded,
			State:   state,
			Air:     airs[k],
		}
		if media, ok := mediaByKey[k]; ok {
			view.Hash = media.Hash
			view.Name = media.Name
			view.Progress = media.Progress
		}
		out = append(out, view)
	}
	return out
}

// strongerEpisodeState keeps the most advanced of two states of the same
// episode: downloaded beats downloading beats missing.
func strongerEpisodeState(a, b string) string {
	if a == "" {
		return b
	}
	rank := func(s string) int {
		switch s {
		case wantedEpisodeDownloaded:
			return 2
		case wantedEpisodeDownloading:
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// handleUIWantedEpisodes reads and edits the episode ledger of one wanted title:
// the episode manager marks what is present and what is missing. A GET returns
// the episodes; a POST (op=have|missing|add) changes one.
func (d *Daemon) handleUIWantedEpisodes(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	list := d.wantedList()
	if r.Method == http.MethodGet {
		index, err := parseFormIndex(r.URL.Query().Get("index"))
		if err != nil || index < 0 || index >= len(list) {
			writeError(w, http.StatusNotFound, errNotFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"name":     list[index].Name,
			"kind":     list[index].kind(),
			"episodes": d.wantedEpisodeViews(list[index]),
		})
		return
	}
	if !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()
	index, err := parseFormIndex(r.FormValue("index"))
	if err != nil || index < 0 || index >= len(list) {
		writeError(w, http.StatusNotFound, errNotFound)
		return
	}
	entry := list[index]
	if entry.kind() == "movie" {
		writeError(w, http.StatusBadRequest, errors.New("a movie has no episodes"))
		return
	}
	season, errSeason := strconv.Atoi(strings.TrimSpace(r.FormValue("season")))
	if errSeason != nil || season < 0 {
		writeError(w, http.StatusBadRequest, errors.New("season is required"))
		return
	}
	// The episode is optional for "missing": an empty episode marks the whole
	// season, so the operator does not have to clear it one episode at a time.
	episode := 0
	if raw := strings.TrimSpace(r.FormValue("episode")); raw != "" {
		value, errEpisode := strconv.Atoi(raw)
		if errEpisode != nil || value < 0 {
			writeError(w, http.StatusBadRequest, errors.New("episode is not valid"))
			return
		}
		episode = value
	}
	switch strings.TrimSpace(r.FormValue("op")) {
	case "have":
		if episode <= 0 {
			writeError(w, http.StatusBadRequest, errors.New("episode is required"))
			return
		}
		d.setWantedTaken(entry.Name, season, episode, true)
	case "missing", "add":
		if episode <= 0 {
			d.markWantedSeasonMissing(entry.Name, season)
		} else {
			// Known and not downloaded: it counts as missing and is searched again.
			d.addWantedSeen(entry.Name, season, episode)
			d.setWantedTaken(entry.Name, season, episode, false)
		}
	default:
		writeError(w, http.StatusBadRequest, errors.New("unknown episode operation"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "episodes": d.wantedEpisodeViews(entry)})
}

// keepLegacyQuality resolves the one quality control the dialog has, the
// profile. A title saved with a profile drops the plain quality (the profile
// decides which resolutions are taken); a title saved without one keeps the
// quality it already had, so editing an older entry (whose quality is no
// longer a form field) does not silently lose it.
func keepLegacyQuality(r *http.Request, entry wantedEntry, previous string) wantedEntry {
	if entry.Profile != "" {
		entry.Quality = ""
		return entry
	}
	if !r.Form.Has("quality") {
		entry.Quality = previous
	}
	return entry
}

func (d *Daemon) renderWanted(w http.ResponseWriter, r *http.Request, errKey string) {
	lang := d.uiLang(r)
	view := d.wantedViewSnapshot()
	wanteds := view.list
	missingCount, downloadingCount, completeCount, pausedCount := 0, 0, 0, 0
	for index, w := range wanteds {
		switch wantedTitleState(w, view.stats[index]) {
		case "paused":
			pausedCount++
		case "downloading":
			downloadingCount++
		case "missing":
			missingCount++
		case "uptodate":
			completeCount++
		}
	}
	errorHTML := template.HTML("")
	if errKey != "" {
		errorHTML = template.HTML(`<div class="notice err" role="alert">` + html.EscapeString(uiTr(lang, errKey)) + `</div>`)
	}
	noticeHTML := template.HTML("")
	if n := d.rulesNoticeCount(); n > 0 {
		noticeHTML = template.HTML(`<div class="notice warn" role="status"><b>` + strconv.Itoa(n) + `</b> ` +
			html.EscapeString(uiTr(lang, "rules were switched off when they moved into this page. Recreate what you need as a title above, or remove them below.")) +
			`<form method="post" action="/ui/rules-notice"><button type="submit" class="sm">` + html.EscapeString(uiTr(lang, "Dismiss")) + `</button></form></div>`)
	}
	d.uiWritePage(w, r, "wanted", map[string]any{
		"RULESNOTICE":       noticeHTML,
		"RULEROWS":          template.HTML(d.uiRuleRowsHTML(lang)),
		"RULEFEEDS":         template.HTML(d.uiRuleFeedsHTML(lang)),
		"WANTEDCOUNT":       strconv.Itoa(len(wanteds)),
		"WANTEDMISSING":     strconv.Itoa(missingCount),
		"WANTEDDOWNLOADING": strconv.Itoa(downloadingCount),
		"WANTEDCOMPLETE":    strconv.Itoa(completeCount),
		"WANTEDPAUSED":      strconv.Itoa(pausedCount),
		"PROFILE_OPTIONS":   template.HTML(d.wantedProfileOptions(lang, "")),
		"KINDDEFAULTS":      wantedKindDefaults(wanteds),
		"WANTEDROWS":        template.HTML(d.uiWantedRowsHTMLFromView(view, lang)),
		"WANTEDUPCOMING":    template.HTML(d.uiWantedUpcomingHTMLFromView(view, lang)),
		"SOURCEWARN":        template.HTML(d.uiWantedSourceWarnHTML(lang)),
		"ERROR":             errorHTML,
	})
}

func (d *Daemon) handleUIWantedPoll(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) || !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	res := d.pollWantedTitles(ctx, name)
	writeJSON(w, http.StatusOK, res)
}

// wantedSearchResult is the answer of the wanted-title search step: the series
// names found, plus where they came from. The counts let the page say whether
// the indexers were queried (and whether they answered) instead of leaving the
// operator guessing why only feed names showed up.
type wantedSearchResult struct {
	Names        []string             `json:"names"`
	Series       []wantedSearchSeries `json:"series,omitempty"`
	Indexers     int                  `json:"indexers"`
	IndexerHits  int                  `json:"indexer_hits"`
	FeedHits     int                  `json:"feed_hits"`
	ArchiveHits  int                  `json:"archive_hits"`
	IndexerError string               `json:"indexer_error,omitempty"`
	// AutoLive is set when the indexers were asked because the archive and
	// the feeds suggested no title.
	AutoLive bool `json:"auto_live,omitempty"`
	// LanguageHidden counts the titles that match but have no release in the
	// language asked for.
	LanguageHidden int `json:"language_hidden,omitempty"`
}

// wantedSearchEpisode is one episode of a suggested title already in the
// archive, with what the add/edit form copies from its release name when the
// operator picks it: the title itself, its resolution and its audio language.
type wantedSearchEpisode struct {
	Season   int    `json:"season"`
	Episode  int    `json:"episode"`
	Pack     bool   `json:"pack,omitempty"`
	Quality  string `json:"quality,omitempty"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
}

// wantedSearchSeries is one suggested title with the episodes of it the archive
// holds, so the operator can see what already exists and take the quality and
// the language of a real release instead of typing them.
type wantedSearchSeries struct {
	Name     string                `json:"name"`
	Total    int                   `json:"total"`
	Episodes []wantedSearchEpisode `json:"episodes,omitempty"`
	// Kind is set by a kind=auto search: "series" or "movie".
	Kind string `json:"kind,omitempty"`
	// A movie carries how many releases were found, with their qualities
	// and languages, instead of episodes.
	Releases  int      `json:"releases,omitempty"`
	Qualities []string `json:"qualities,omitempty"`
	Languages []string `json:"languages,omitempty"`
}

// wantedEpisodeChoice is the archived release kept for one (season, episode):
// the one that wins is the one already taken, then the best resolution, then
// the most seeded.
type wantedEpisodeChoice struct {
	Episode wantedSearchEpisode
	Added   bool
	Res     int
	Seeders int
	Seen    int64
}

// better reports whether a is a better representative of the episode than b.
func (a wantedEpisodeChoice) better(b wantedEpisodeChoice) bool {
	switch {
	case a.Added != b.Added:
		return a.Added
	case a.Res != b.Res:
		return a.Res > b.Res
	case a.Seeders != b.Seeders:
		return a.Seeders > b.Seeders
	}
	return a.Seen > b.Seen
}

// wantedArchiveScan bounds how many archive entries the wanted step reads.
const wantedArchiveScan = 500

// archiveWantedEntries returns the archived entries whose title matches the
// query, most seeded first. The archive is where the feeds keep what they
// find, so a wanted title searches it too, next to the indexers.
func (d *Daemon) archiveWantedEntries(query string, limit int) []archiveEntry {
	archive := d.archive()
	if archive == nil || strings.TrimSpace(query) == "" {
		return nil
	}
	page, err := archive.search(parseArchiveQuery(query, "", false), "seeds", 1, wantedArchiveScan)
	if err != nil {
		return nil
	}
	out := make([]archiveEntry, 0, len(page.Items))
	for _, entry := range page.Items {
		if len(out) >= limit {
			break
		}
		out = append(out, entry)
	}
	return out
}

// archiveWantedItems returns the archived releases whose title matches the
// query, as feed items.
func (d *Daemon) archiveWantedItems(query string, limit int) []rss.Item {
	entries := d.archiveWantedEntries(query, limit)
	out := make([]rss.Item, 0, len(entries))
	for _, entry := range entries {
		out = append(out, archiveItemToRSS(entry))
	}
	return out
}

// archiveItemToRSS maps an archived entry to the feed item shape used by the
// rules and wanted pipeline.
func archiveItemToRSS(entry archiveEntry) rss.Item {
	item := rss.Item{
		Title:    entry.Title,
		Size:     entry.Size,
		Seeders:  entry.Seeders,
		Leechers: entry.Leechers,
		Source:   entry.Feed,
		GUID:     entry.Download,
	}
	if strings.HasPrefix(entry.Download, "magnet:") {
		item.Magnet = entry.Download
	} else {
		item.Link = entry.Download
	}
	if entry.Published > 0 {
		item.Published = time.Unix(entry.Published, 0)
	}
	return item
}

// handleUIWantedSearch searches for candidate series. By default it reads the
// archive (+ the configured RSS feeds), which is fast; with live=1 it also
// queries the configured indexers (slow) and archives the results.
func (d *Daemon) handleUIWantedSearch(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	// A /regex/ title is searched by its literal words.
	query := titleSearchText(r.URL.Query().Get("q"))
	langFilters := splitList(r.URL.Query().Get("language"))
	// A movie is searched as a movie: its names come with the year, from the
	// releases without an episode number, instead of the series names.
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	movie := kind == "movie"
	// kind=auto answers with series and movies together, each marked with its
	// kind: the page's find field does not ask the kind first.
	auto := kind == "auto"
	// quick=1 is the search-as-you-type of the find field: the archive only,
	// no feed download and no indexer; the indexers are asked by a second,
	// separate request (live=1).
	quick := r.URL.Query().Get("quick") == "1"
	qualityFilter := strings.TrimSpace(r.URL.Query().Get("quality"))
	if len([]rune(query)) < 2 {
		writeJSON(w, http.StatusOK, wantedSearchResult{Names: []string{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), indexerSearchTimeout)
	defer cancel()

	// The archive is the search index: the feeds and the periodic indexer polls
	// keep it full, so a search answers at once. The indexers are queried live
	// when asked (live=1), and by themselves when the archive and the feeds
	// suggest no title: the first search must not come back empty only
	// because nobody asked the indexers for this title yet.
	live := strings.TrimSpace(r.URL.Query().Get("live")) == "1"
	indexers := d.indexers()
	// The feeds are fetched once: the automatic indexer pass reuses them.
	var feedItems []rss.Item
	if !quick {
		feedItems = d.wantedRSSItems(ctx)
	}
	if auto {
		result, archiveEntries, terms := d.wantedSearchOnce(ctx, query, langFilters, qualityFilter, indexers, feedItems, live && !quick, false)
		// A series is a name with episodes or season packs in the archive: the
		// fallback names of wantedSearchOnce (no episode at all) are movies,
		// and those come from movieNameSuggestions below.
		var series []wantedSearchSeries
		for _, one := range wantedSearchSeriesList(result.Names, archiveEntries, terms) {
			if one.Total > 0 {
				one.Kind = "series"
				series = append(series, one)
			}
		}
		var items []rss.Item
		for _, entry := range archiveEntries {
			items = append(items, archiveItemToRSS(entry))
		}
		movies := movieNameSuggestions(query, items, langFilters, qualityFilter, 20)
		for i := range movies {
			movies[i].Kind = "movie"
		}
		result.Series = append(series, movies...)
		result.Names = result.Names[:0]
		for _, s := range result.Series {
			result.Names = append(result.Names, s.Name)
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	result, archiveEntries, terms := d.wantedSearchOnce(ctx, query, langFilters, qualityFilter, indexers, feedItems, live && !quick, movie)
	if len(result.Names) == 0 && !live && !quick && len(indexers) > 0 {
		result, archiveEntries, terms = d.wantedSearchOnce(ctx, query, langFilters, qualityFilter, indexers, feedItems, true, movie)
		result.AutoLive = true
	}
	if len(result.Names) == 0 && len(langFilters) > 0 {
		// Say when the language is what hides the matches: the releases found
		// carry the title but none of them the language asked for.
		var items []rss.Item
		for _, entry := range archiveEntries {
			items = append(items, archiveItemToRSS(entry))
		}
		if names := baseNameSuggestions(query, items, nil, qualityFilter, false); len(names) > 0 {
			result.LanguageHidden = len(names)
		}
	}
	// Every suggested series also carries the episodes the archive already
	// holds, with the resolution and the language the add dialog can copy; a
	// movie already carries its releases.
	if !movie {
		result.Series = wantedSearchSeriesList(result.Names, archiveEntries, terms)
	}
	writeJSON(w, http.StatusOK, result)
}

// wantedSearchSeriesList pairs every suggested title with the episodes of it
// the archive already holds, so the add dialog can show what exists and take
// the quality and the language of a real release. One entry per episode: the
// release already taken wins, then the best resolution, then the most seeded.
func wantedSearchSeriesList(names []string, entries []archiveEntry, terms []string) []wantedSearchSeries {
	if len(names) == 0 {
		return nil
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[strings.ToLower(strings.TrimSpace(name))] = true
	}
	byTitle := map[string]map[[2]int]wantedEpisodeChoice{}
	for _, entry := range entries {
		title := strings.TrimSpace(entry.Title)
		if title == "" {
			continue
		}
		base, season, episode, ok := wantedArchiveEpisode(title, terms)
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(base))
		if !wanted[key] {
			continue
		}
		episodes := byTitle[key]
		if episodes == nil {
			episodes = map[[2]int]wantedEpisodeChoice{}
			byTitle[key] = episodes
		}
		choice := wantedEpisodeChoice{
			Episode: wantedSearchEpisode{
				Season:   season,
				Episode:  episode,
				Pack:     episode == 0,
				Quality:  titleQuality(title),
				Language: strings.Join(titleLanguageTerms(title), ", "),
				Title:    title,
			},
			Added:   entry.Added,
			Res:     extractResolutionNumber(strings.ToLower(title)),
			Seeders: entry.Seeders,
			Seen:    entry.LastSeen,
		}
		k := [2]int{season, episode}
		if old, seen := episodes[k]; !seen || choice.better(old) {
			episodes[k] = choice
		}
	}
	out := make([]wantedSearchSeries, 0, len(names))
	for _, name := range names {
		series := wantedSearchSeries{Name: name}
		episodes := byTitle[strings.ToLower(strings.TrimSpace(name))]
		keys := make([][2]int, 0, len(episodes))
		for k := range episodes {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i][0] != keys[j][0] {
				return keys[i][0] < keys[j][0]
			}
			return keys[i][1] < keys[j][1]
		})
		series.Total = len(keys)
		for _, k := range keys {
			if len(series.Episodes) >= wantedSearchEpisodesMax {
				break
			}
			series.Episodes = append(series.Episodes, episodes[k].Episode)
		}
		out = append(out, series)
	}
	return out
}

// wantedArchiveEpisode reduces an archived release title to its series, its
// season and its episode; episode 0 marks a season pack, like everywhere else
// in the wanted engine.
func wantedArchiveEpisode(title string, terms []string) (base string, season, episode int, ok bool) {
	if series, s, e, found := rss.FindEpisode(title); found {
		return series, s, e, true
	}
	s, found := rss.FindSeason(title)
	if !found {
		return "", 0, 0, false
	}
	base, _ = releaseBaseName(title, terms...)
	if strings.TrimSpace(base) == "" {
		return "", 0, 0, false
	}
	return base, s, 0, true
}

// titleLanguageTags maps the language words a release name declares to the
// terms the wanted filter uses, so the form can be filled with them. «multi»
// and «multisub» are left out: they name a release with several tracks, not a
// language, and the field asks for the audio language the title wants.
var titleLanguageTags = map[string]string{
	"ita": "ita", "italian": "ita", "italiano": "ita", "italiana": "ita",
	"eng": "eng", "english": "eng", "inglese": "eng",
	"ger": "ger", "deu": "ger", "german": "ger", "tedesco": "ger", "deutsch": "ger",
	"fra": "fra", "fre": "fra", "french": "fra", "francese": "fra",
	"spa": "spa", "esp": "spa", "spanish": "spa", "spagnolo": "spa",
	"pol": "pol", "polish": "pol", "polacco": "pol",
}

// titleLanguageTerms reads the audio languages a release name declares, as the
// terms the wanted language field uses (ita, eng, ...). A tag right
// after "sub" is a subtitle, not the audio, and is not reported: the form
// fills the language field, not the subtitles. A release that declares none
// reports nothing, so the field keeps what it had.
func titleLanguageTerms(title string) []string {
	tokens := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out []string
	seen := map[string]bool{}
	previous := ""
	for _, token := range tokens {
		switch previous {
		case "sub", "subs", "subtitle", "subtitles", "sottotitoli":
			previous = token
			continue
		}
		if language, ok := titleLanguageTags[token]; ok && !seen[language] {
			seen[language] = true
			out = append(out, language)
		}
		previous = token
	}
	return out
}

// mergeNames appends the names of extra that are not in base yet (case
// insensitively), up to limit.
func mergeNames(base, extra []string, limit int) []string {
	seen := map[string]bool{}
	for _, name := range base {
		seen[strings.ToLower(name)] = true
	}
	for _, name := range extra {
		if len(base) >= limit {
			break
		}
		if !seen[strings.ToLower(name)] {
			seen[strings.ToLower(name)] = true
			base = append(base, name)
		}
	}
	return base
}

// wantedRSSItems fetches the items of every configured RSS feed (not the search
// feeds, whose results come from the indexers), for the wanted search step.
func (d *Daemon) wantedRSSItems(ctx context.Context) []rss.Item {
	var out []rss.Item
	client := outboundClient(feedRequestTimeout)
	for _, feed := range d.feeds() {
		if strings.TrimSpace(feed.URL) == "" || feed.Paused {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		items, _, err := d.fetchFeedItems(ctx, client, feed.URL, feed.Name)
		if err != nil {
			continue
		}
		out = append(out, items...)
	}
	return out
}

// titleHasAllTerms reports whether the lower-cased title contains every term.
func titleHasAllTerms(lowerTitle string, terms []string) bool {
	for _, term := range terms {
		if term != "" && !strings.Contains(lowerTitle, term) {
			return false
		}
	}
	return true
}

// filterSuggestions reduces release titles to unique series names whose title
// contains every word of the query and every include term, most frequent first.
// The query matters because the RSS feeds hand over their whole current content,
// not a search: without it the suggestions list unrelated series of the feeds.
func filterSuggestions(query string, items []rss.Item, includeLang []string, quality string, limit int) []string {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	counts := map[string]int{}
	var names []string
	for _, item := range items {
		title := strings.ToLower(item.Title)
		if !titleHasAllTerms(title, terms) {
			continue
		}
		ok := true
		for _, term := range includeLang {
			if term = strings.ToLower(strings.TrimSpace(term)); term != "" && !strings.Contains(title, term) {
				ok = false
				break
			}
		}
		if !ok || !wantedQualityMatch(quality, title) {
			continue
		}
		series, _, _, found := rss.FindEpisode(item.Title)
		if !found || len([]rune(series)) < 2 {
			continue
		}
		if _, seen := counts[series]; !seen {
			names = append(names, series)
		}
		counts[series]++
	}
	sort.SliceStable(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	if len(names) > limit {
		names = names[:limit]
	}
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = titleCase(name)
	}
	return out
}

// releaseSeasonMarker matches a season marker without an episode (S01, a disc
// S03D01, Season 2, Stagione 3, a complete pack); releaseNameCut matches where
// the name of a release ends: a year, a resolution, a source/codec/format tag
// or the start of a bracketed group.
var (
	releaseSeasonMarker = regexp.MustCompile(`(?i)(^|[\s._\-(\[])(s\d{1,2}(d\d{1,2})?(\b|[\s._\-])|season[\s._]*\d|stagione[\s._]*\d|complete\b|completa\b)`)
	releaseNameCut      = regexp.MustCompile(`(?i)(^|[\s._\-(\[])((19|20)\d{2}\b|\d{3,4}p\b|\d+bit\b|4k\w*|uhd\b|imax\b|hdr\b|web[\s._\-]?(dl|rip)?\b|blu[\s._\-]?ray|bd\w*\b|hdts\b|hdtv|dvdrip|x26[45]|h[\s._]?26[45]|hevc|remux|ita\b|eng\b|multi\b)|[\[(*]`)
	releaseNameSymbols  = regexp.MustCompile(`[^\p{L}\p{N}' ]+`)
)

var releaseBaseNameReplacer = strings.NewReplacer(".", " ", "_", " ")

// releaseBaseName reduces a release title to the name it is about and says
// whether it is a season pack ("The.Mandalorian.S01.2160p" -> "the mandalorian",
// true; "The Mandalorian and Grogu 2026 1080p" -> "the mandalorian and grogu",
// false). A title in two languages ("Мандалорец / The Mandalorian") keeps the
// part that matches the query terms.
func releaseBaseName(title string, terms ...string) (name string, seasonPack bool) {
	title = html.UnescapeString(html.UnescapeString(title))
	if parts := strings.Split(title, " / "); len(parts) > 1 {
		title = parts[len(parts)-1]
		for _, part := range parts {
			if titleHasAllTerms(strings.ToLower(part), terms) {
				title = part
				break
			}
		}
	}
	cut := len(title)
	if loc := releaseSeasonMarker.FindStringIndex(title); loc != nil {
		cut, seasonPack = loc[0], true
	}
	if loc := releaseNameCut.FindStringIndex(title[:cut]); loc != nil && loc[0] > 0 {
		cut = loc[0]
	}
	name = strings.ToLower(title[:cut])
	name = strings.ReplaceAll(name, "&", " and ")
	name = releaseNameSymbols.ReplaceAllString(releaseBaseNameReplacer.Replace(name), " ")
	return strings.Join(strings.Fields(name), " "), seasonPack
}

// baseNameSuggestions returns the clean names of the matching releases, most
// frequent first, with the same query/language/quality filters as
// filterSuggestions. With packsOnly it keeps only season packs (series without
// an episode marker); otherwise every release counts (movies, specials).
func baseNameSuggestions(query string, items []rss.Item, includeLang []string, quality string, packsOnly bool) []string {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	counts := map[string]int{}
	var names []string
	for _, item := range items {
		lower := strings.ToLower(item.Title)
		if !titleHasAllTerms(lower, terms) {
			continue
		}
		ok := true
		for _, term := range includeLang {
			if term = strings.ToLower(strings.TrimSpace(term)); term != "" && !strings.Contains(lower, term) {
				ok = false
				break
			}
		}
		if !ok || !wantedQualityMatch(quality, lower) {
			continue
		}
		if _, _, _, episode := rss.FindEpisode(item.Title); episode {
			continue // already a series name in filterSuggestions
		}
		name, pack := releaseBaseName(item.Title, terms...)
		if (packsOnly && !pack) || len([]rune(name)) < 2 || !titleHasAllTerms(name, terms) {
			continue
		}
		if _, seen := counts[name]; !seen {
			names = append(names, name)
		}
		counts[name]++
	}
	sort.SliceStable(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = titleCase(name)
	}
	return out
}

// wantedSessionHash returns the torrent of a wanted title currently in the
// session, when there is one, so the row's primary action can open it.
func (d *Daemon) wantedSessionHash(w wantedEntry) string {
	for _, media := range d.wantedSessionMedia(w) {
		if media.Hash != "" {
			return media.Hash
		}
	}
	return ""
}

// uiWantedRowsHTML renders the wanted titles as rows, each with Search,
// Edit, Pause/Resume and Remove actions, and the missing episodes found so far.
func (d *Daemon) uiWantedRowsHTML(lang string) string {
	return d.uiWantedRowsHTMLFromView(d.wantedViewSnapshot(), lang)
}

// uiWantedRowsHTMLFromView renders the rows from a page snapshot, so the
// counts, the rows and the upcoming episodes all share one read of the state
// and one copy of the session list.
func (d *Daemon) uiWantedRowsHTMLFromView(view *wantedView, lang string) string {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	list := view.list
	if len(list) == 0 {
		return `<li class="empty"><svg class="i wanted-empty-icon"><use href="/assets/icons.svg#i-tv"/></svg><h3>` + tr("Nothing wanted yet") + `</h3><p>` + tr("Add a series or a movie: gx-torrent watches the feeds and the indexers for it and downloads what is missing.") + `</p><button type="button" class="primary sm" onclick="document.getElementById('wanted-find').focus()" title="` + tr("Type the title in the field at the top: what is found appears under it, with one button to follow it") + `">` + tr("Find a series or movie") + `</button></li>`
	}
	var b strings.Builder
	for index, w := range list {
		idx := strconv.Itoa(index)
		stats := view.stats[index]
		state := wantedTitleState(w, stats)
		badgeClass, badgeLabel := wantedBadge(lang, state, w.kind())
		icon, kindLabel := "i-tv", tr("Series")
		if w.kind() == "movie" {
			icon, kindLabel = "i-film", tr("Movie")
		}
		cls := "item"
		if w.Paused {
			cls += " off"
		}
		pauseText, pauseTitle := tr("Pause monitoring"), tr("Pause monitoring this title")
		if w.Paused {
			pauseText, pauseTitle = tr("Resume monitoring"), tr("Resume monitoring this title")
		}
		lastSearch := view.lastAt[index]
		nextGap := view.nextAt[index]
		hash := view.sessionHash(index)
		attrs := `data-wanted-edit data-index="` + idx + `"` +
			` data-name="` + html.EscapeString(w.Name) + `"` +
			` data-kind="` + w.kind() + `"` +
			` data-seasons="` + html.EscapeString(w.Seasons) + `"` +
			` data-language="` + html.EscapeString(w.Language) + `"` +
			` data-subtitles="` + html.EscapeString(w.Subtitles) + `"` +
			` data-quality="` + html.EscapeString(w.Quality) + `"` +
			` data-profile="` + html.EscapeString(w.Profile) + `"` +
			` data-exclude="` + html.EscapeString(w.Exclude) + `"` +
			` data-episode="` + html.EscapeString(w.EpisodeFilter) + `"` +
			` data-category="` + html.EscapeString(w.Category) + `"` +
			` data-savepath="` + html.EscapeString(w.SavePath) + `"` +
			` data-paused="` + strconv.FormatBool(w.Paused) + `"`
		b.WriteString(`<li class="` + cls + `" data-wanted-row="` + idx + `" data-wanted-state="` + state + `" data-wanted-name="` + html.EscapeString(w.Name) + `" data-wanted-missing="` + strconv.Itoa(stats.Missing) + `" data-wanted-downloading="` + strconv.Itoa(stats.Downloading) + `" data-wanted-last="` + strconv.FormatInt(lastSearch.Unix(), 10) + `" data-wanted-gap="` + strconv.FormatInt(nextGap.Unix(), 10) + `" data-wanted-index="` + idx + `"><div class="kind-icon" aria-hidden="true"><svg class="i"><use href="/assets/icons.svg#` + icon + `"/></svg></div><div class="item-main">`)
		b.WriteString(`<div class="item-title"><button type="button" class="name name-link" ` + attrs + ` title="` + tr("Edit this title") + `">` + html.EscapeString(w.Name) + `</button><span class="chip">` + kindLabel + `</span><span class="badge ` + badgeClass + `">` + badgeLabel + `</span></div>`)

		var chips strings.Builder
		if w.kind() != "movie" && strings.TrimSpace(w.Seasons) != "" {
			chips.WriteString(uiChip("", tr("Seasons"), w.Seasons))
		}
		if strings.TrimSpace(w.Language) != "" {
			chips.WriteString(uiChip("in", tr("Language"), w.Language))
		}
		if strings.TrimSpace(w.Subtitles) != "" {
			chips.WriteString(uiChip("in", tr("Subtitles"), w.Subtitles))
		}
		if q := strings.TrimSpace(w.Quality); q != "" {
			chips.WriteString(uiChip("in", tr("Quality"), q))
		}
		if profile := strings.TrimSpace(w.Profile); profile != "" {
			chips.WriteString(uiChip("in", tr("Profile"), profile))
		}
		if metaChip := view.metadataChip(index); metaChip != "" {
			chips.WriteString(uiChip("in", tr("Episode list"), metaChip))
		}
		if strings.TrimSpace(w.Exclude) != "" {
			chips.WriteString(uiChip("out", tr("Exclude"), w.Exclude))
		}
		if strings.TrimSpace(w.EpisodeFilter) != "" {
			chips.WriteString(uiChip("", tr("Episodes"), w.EpisodeFilter))
		}
		if strings.TrimSpace(w.Category) != "" {
			chips.WriteString(uiChip("act", tr("Category"), w.Category))
		}
		if strings.TrimSpace(w.SavePath) != "" {
			chips.WriteString(uiChip("act", tr("Save to"), w.SavePath))
		}
		if chips.Len() > 0 {
			b.WriteString(`<div class="chips">` + chips.String() + `</div>`)
		}

		// What the operator has, honestly: how many episodes are downloaded,
		// how many are still downloading and how many were found but not taken.
		// A season we only partly saw is never claimed complete.
		var line []string
		if status := d.uiWantedStatusHTMLWithMedia(w, stats, lang, view.media[index]); status != "" {
			line = append(line, status)
		}
		if !lastSearch.IsZero() {
			line = append(line, `<span class="muted" title="`+tr("When the indexers were last searched for this title")+`"><span>`+tr("Last search")+`</span> `+lastSearch.Format("02/01 15:04")+`</span>`)
		}
		if !w.Paused {
			line = append(line, `<span class="muted" title="`+tr("When the missing episodes are searched next")+`"><span>`+tr("Next search")+`</span> `+uiWantedWait(lang, int64(time.Until(nextGap).Seconds()))+`</span>`)
		}
		if len(line) > 0 {
			b.WriteString(`<div class="item-status">` + strings.Join(line, ` · `) + `</div>`)
		}
		if w.kind() != "movie" {
			// The episode grid is loaded on demand into this container.
			b.WriteString(`<div class="epgrid" data-wanted-grid="` + idx + `" data-name="` + html.EscapeString(w.Name) + `" hidden></div>`)
		}
		b.WriteString(`<div class="item-status" data-wanted-status="` + idx + `" aria-live="polite"></div></div><div class="item-actions">`)

		// One primary action, chosen from the state; everything else is in the
		// "More" menu so the row never becomes a wall of buttons.
		episodesButton := `<button type="button" class="sm" data-wanted-episodes data-index="` + idx + `" data-name="` + html.EscapeString(w.Name) + `" aria-expanded="false" title="` + tr("Show or hide the episodes of this title") + `"><svg class="i"><use href="/assets/icons.svg#i-list"/></svg>` + tr("Episodes") + `</button>`
		releasesButton := `<button type="button" class="sm" data-wanted-releases data-index="` + idx + `" data-name="` + html.EscapeString(w.Name) + `" title="` + tr("See the releases found and why they were not taken") + `">` + tr("Why not?") + `</button>`
		searchButton := `<button type="button" class="sm" data-wanted-poll data-index="` + idx + `" data-name="` + html.EscapeString(w.Name) + `" title="` + tr("Search this title now") + `"><svg class="i"><use href="/assets/icons.svg#i-search"/></svg>` + tr("Search now") + `</button>`
		missingButton := `<button type="button" class="sm primary" data-wanted-poll data-index="` + idx + `" data-name="` + html.EscapeString(w.Name) + `" title="` + tr("Search the missing episodes now") + `"><svg class="i"><use href="/assets/icons.svg#i-search"/></svg>` + tr("Search missing") + `</button>`
		switch {
		case w.Paused:
			b.WriteString(`<form method="post" action="/ui/wanted"><input type="hidden" name="op" value="toggle-pause"><input type="hidden" name="index" value="` + idx + `"><button type="submit" class="sm primary" title="` + tr("Resume monitoring this title") + `">` + tr("Resume monitoring") + `</button></form>`)
		case stats.Missing > 0:
			b.WriteString(missingButton)
		case stats.Downloading > 0 && hash != "":
			b.WriteString(`<a class="btn sm primary" href="/?open=` + html.EscapeString(hash) + `" title="` + tr("Open the torrent in the session") + `">` + tr("Open") + `</a>`)
		case stats.Downloading > 0:
			b.WriteString(searchButton)
		case stats.Downloaded > 0 && w.kind() != "movie":
			b.WriteString(episodesButton)
		case stats.Downloaded > 0:
			b.WriteString(releasesButton)
		default:
			b.WriteString(searchButton)
		}
		b.WriteString(`<details class="row-more"><summary class="sm" aria-label="` + tr("More actions for this title") + `" title="` + tr("More actions: releases, episodes, edit, pause, remove") + `">` + tr("More") + `</summary><div class="row-more-menu">`)
		b.WriteString(releasesButton)
		if w.kind() != "movie" {
			b.WriteString(episodesButton)
		}
		b.WriteString(searchButton)
		b.WriteString(`<button type="button" class="sm" ` + attrs + ` title="` + tr("Edit this title") + `">` + tr("Edit") + `</button>`)
		b.WriteString(`<form method="post" action="/ui/wanted"><input type="hidden" name="op" value="toggle-pause"><input type="hidden" name="index" value="` + idx + `"><button type="submit" class="sm ghost" title="` + pauseTitle + `">` + pauseText + `</button></form>`)
		b.WriteString(`<form method="post" action="/ui/wanted" data-confirm="Stop monitoring this title?"><input type="hidden" name="op" value="remove"><input type="hidden" name="index" value="` + idx + `"><button type="submit" class="ghost icon sm danger" title="` + tr("Remove this title from the list") + `" aria-label="` + tr("Remove this title from the list") + `"><svg class="i"><use href="/assets/icons.svg#i-trash"/></svg></button></form>`)
		b.WriteString(`</div></details></div></li>`)
	}
	return b.String()
}

// uiWantedWait formats the time until the next search; a title never searched
// is "soon" rather than "0s".
func uiWantedWait(lang string, seconds int64) string {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	if seconds <= 0 {
		return tr("soon")
	}
	return uiDuration(seconds)
}

// wantedBadge maps a title state to its badge class and label (a catalog key).
func wantedBadge(lang, state, kind string) (class, label string) {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	switch state {
	case "paused":
		return "b-paused", tr("Paused")
	case "downloading":
		return "b-downloading", tr("Downloading")
	case "missing":
		return "b-missing", tr("Missing")
	case "uptodate":
		return "b-seeding", tr("Up to date")
	default:
		if kind == "movie" {
			return "b-paused", tr("Not found yet")
		}
		return "b-paused", tr("No episodes yet")
	}
}

// uiWantedStatusHTML renders the "what I have" line of one wanted title: the
// counts of downloaded, downloading and known-missing episodes, with a chip per
// season. For a movie it shows the single release and links to its torrent.
func (d *Daemon) uiWantedStatusHTML(w wantedEntry, stats wantedStats, lang string) string {
	var media map[wantedEpisode]torrentInfo
	if w.kind() == "movie" {
		media = d.wantedSessionMedia(w)
	}
	return d.uiWantedStatusHTMLWithMedia(w, stats, lang, media)
}

// uiWantedStatusHTMLWithMedia is uiWantedStatusHTML with the session media
// already read by the page snapshot.
func (d *Daemon) uiWantedStatusHTMLWithMedia(w wantedEntry, stats wantedStats, lang string, media map[wantedEpisode]torrentInfo) string {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	if w.kind() == "movie" {
		return d.uiWantedMovieStatusHTMLWithMedia(w, stats, lang, media)
	}
	var parts []string
	if stats.Downloaded > 0 {
		parts = append(parts, `<span class="ok" title="`+tr("Episodes downloaded for this title")+`">✓</span> <b>`+strconv.Itoa(stats.Downloaded)+`</b> <span>`+tr("Downloaded")+`</span>`)
	}
	if stats.Downloading > 0 {
		parts = append(parts, `<span class="warn" title="`+tr("Episodes still downloading")+`">◐</span> <b>`+strconv.Itoa(stats.Downloading)+`</b> <span>`+tr("Downloading")+`</span>`)
	}
	if stats.Missing > 0 {
		parts = append(parts, `<span class="warn" title="`+tr("Seen by feeds or indexers, not downloaded yet")+`">○</span> <b>`+strconv.Itoa(stats.Missing)+`</b> <span>`+tr("Missing")+`</span>`)
	}
	if len(parts) == 0 {
		// The badge already says no episode was found: the line keeps only
		// the times of the searches.
		return ""
	}
	status := d.uiWantedProgressHTML(stats, lang) + strings.Join(parts, ` · `)
	if len(stats.Seasons) > 0 {
		var chips []string
		for _, season := range stats.Seasons {
			chips = append(chips, uiWantedSeasonChip(season))
		}
		status += `<div class="seasons" title="` + tr("Episodes per season") + `">` + strings.Join(chips, " ") + `</div>`
	}
	return status
}

// uiWantedProgressHTML is the progress of the episodes known so far: the bar
// is downloaded / (downloaded + downloading + found but not downloaded). It is
// deliberately not a claim about the whole series, which gx-torrent does not
// know: the tooltip says "of the episodes found so far".
func (d *Daemon) uiWantedProgressHTML(stats wantedStats, lang string) string {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	known := stats.Downloaded + stats.Downloading + stats.Missing
	if known == 0 {
		return ""
	}
	pct := stats.Downloaded * 100 / known
	return `<div class="wprogress" role="progressbar" aria-valuenow="` + strconv.Itoa(pct) + `" aria-valuemin="0" aria-valuemax="100" aria-label="` + tr("Downloaded episodes out of the ones found so far") + `" title="` + tr("Downloaded episodes out of the ones found so far") + `"><i style="--pct:` + strconv.Itoa(pct) + `%"></i></div>`
}

// uiWantedSeasonChip renders one season with its episode counts (only the
// non-zero ones), so a partly-seen season is not mistaken for a complete one.
func uiWantedSeasonChip(s wantedSeasonStat) string {
	var parts []string
	if s.Downloaded > 0 {
		parts = append(parts, `<span class="ok">✓`+strconv.Itoa(s.Downloaded)+`</span>`)
	}
	if s.Downloading > 0 {
		parts = append(parts, `<span class="warn">◐`+strconv.Itoa(s.Downloading)+`</span>`)
	}
	if s.Missing > 0 {
		parts = append(parts, `<span class="warn">○`+strconv.Itoa(s.Missing)+`</span>`)
	}
	return `<span class="chip seasonchip">` + fmt.Sprintf("S%02d", s.Season) + ` ` + strings.Join(parts, " ") + `</span>`
}

// uiWantedMovieStatusHTML shows the state of a wanted movie and links to its
// torrent in the session when there is one.
func (d *Daemon) uiWantedMovieStatusHTML(w wantedEntry, stats wantedStats, lang string) string {
	return d.uiWantedMovieStatusHTMLWithMedia(w, stats, lang, d.wantedSessionMedia(w))
}

// uiWantedMovieStatusHTMLWithMedia is uiWantedMovieStatusHTML with the
// session media already read by the page snapshot.
func (d *Daemon) uiWantedMovieStatusHTMLWithMedia(w wantedEntry, stats wantedStats, lang string, mediaByEpisode map[wantedEpisode]torrentInfo) string {
	tr := func(phrase string) string { return uiTr(lang, phrase) }
	media, _ := mediaByEpisode[wantedEpisode{season: -1}]
	if media.Hash != "" {
		link := `<a class="eplink" href="/?open=` + media.Hash + `" title="` + tr("Opens the torrent in the session") + `">` + html.EscapeString(media.Name) + `</a>`
		if mediaDownloaded(media) {
			return `<span class="ok">✓</span> <span>` + tr("Downloaded") + `</span> · ` + link
		}
		return `<span class="warn">◐</span> <span>` + tr("Downloading") + `</span> <b>` + fmt.Sprintf("%.0f%%", media.Progress) + `</b> · ` + link
	}
	if stats.Downloaded > 0 {
		return `<span class="ok">✓</span> <span>` + tr("Downloaded") + `</span> · <span class="muted">` + tr("Downloaded earlier, not in the session") + `</span>`
	}
	// The badge already says nothing was found.
	return ""
}

// wantedProgress returns how many episodes (or releases) were taken for a
// wanted title and when its indexers were last searched.
func (d *Daemon) wantedProgress(w wantedEntry) (taken int, lastSearch time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	prefix := strings.TrimSpace(w.Name) + "\x00"
	for key, eps := range d.state.WantedTaken {
		if strings.HasPrefix(key, prefix) {
			taken += len(eps)
		}
	}
	if last := d.state.WantedSearchLast[strings.TrimSpace(w.Name)]; last > 0 {
		lastSearch = time.Unix(last, 0)
	}
	return taken, lastSearch
}

// uiWantedSourceWarnHTML warns when there is no feed and no indexer: the
// titles would wait for a search that can never find anything.
func (d *Daemon) uiWantedSourceWarnHTML(lang string) string {
	if len(d.feeds()) > 0 || len(d.indexers()) > 0 {
		return ""
	}
	tr := func(phrase string) string { return html.EscapeString(uiTr(lang, phrase)) }
	return `<div class="notice warn" id="wanted-no-source" role="status"><b>` + tr("No feed and no indexer yet.") + `</b> ` +
		tr("The titles below cannot be found until a source is added: an indexer answers the searches, a feed brings the new releases.") +
		` <a class="btn sm primary" href="/ui/rss#indexers" title="` + tr("Open RSS & indexers to add an indexer or a feed") + `">` + tr("Add a source") + `</a></div>`
}

// wantedKindDefaults are the category and save path the add dialog fills in
// for each kind: those of the last saved title of that kind that has them, so
// a new movie lands with the other movies and a new series with the series.
func wantedKindDefaults(list []wantedEntry) map[string]string {
	out := map[string]string{}
	for _, w := range list {
		kind := w.kind()
		if category := strings.TrimSpace(w.Category); category != "" {
			out[kind+"Category"] = category
		}
		if savePath := strings.TrimSpace(w.SavePath); savePath != "" {
			out[kind+"SavePath"] = savePath
		}
		if profile := strings.TrimSpace(w.Profile); profile != "" {
			out[kind+"Profile"] = profile
		}
		// The language of the last title saved: the find field starts with it.
		out["language"] = strings.TrimSpace(w.Language)
	}
	return out
}

// wantedSearchOnce is one pass of the add dialog's title search: the indexers
// when live (their results are archived), the feeds, then the archive. It
// returns the suggested names, the archive entries read and the query terms.
// feedItems is the current content of the feeds, fetched by the caller.
func (d *Daemon) wantedSearchOnce(ctx context.Context, query string, langFilters []string, qualityFilter string, indexers []torznab.Indexer, feedItems []rss.Item, live, movie bool) (wantedSearchResult, []archiveEntry, []string) {
	result := wantedSearchResult{Names: []string{}, Indexers: len(indexers)}
	var items []rss.Item
	if live && len(indexers) > 0 {
		found, errs := searchIndexersLanguage(ctx, indexers, query, strings.Join(langFilters, " "))
		// Every failing indexer is reported, also when the others answered:
		// a silent failure made a search look complete when it was not.
		var failed []string
		for _, err := range errs {
			failed = append(failed, err.Error())
		}
		result.IndexerError = strings.Join(failed, "; ")
		result.IndexerHits = len(found)
		items = append(items, found...)
		// The live results are archived too, so the next search reads them from
		// the archive instead of asking the indexer again.
		if len(found) > 0 {
			if _, aerr := d.archive().record("search:"+strings.ToLower(query), found, time.Now()); aerr != nil {
				logfError("wanted search %q: cannot archive the indexer results: %v", query, aerr)
			}
		}
	}
	// A feed hands over its whole current content, not a search: only the items
	// that match the query count as hits, otherwise the counter looks full
	// while nothing relevant was found.
	terms := strings.Fields(strings.ToLower(query))
	for _, item := range feedItems {
		if titleHasAllTerms(strings.ToLower(item.Title), terms) {
			result.FeedHits++
			items = append(items, item)
		}
	}
	archiveEntries := d.archiveWantedEntries(query, wantedArchiveScan)
	result.ArchiveHits = len(archiveEntries)
	for _, entry := range archiveEntries {
		items = append(items, archiveItemToRSS(entry))
	}
	if movie {
		result.Series = movieNameSuggestions(query, items, langFilters, qualityFilter, 20)
		for _, m := range result.Series {
			result.Names = append(result.Names, m.Name)
		}
		return result, archiveEntries, terms
	}
	result.Names = filterSuggestions(query, items, langFilters, qualityFilter, 20)
	// Season packs ("Show S01", "Show Season 2") are series too, without an
	// episode marker: their names join the list.
	result.Names = mergeNames(result.Names, baseNameSuggestions(query, items, langFilters, qualityFilter, true), 20)
	if len(result.Names) == 0 {
		// Nothing looks like a series (a movie, a special): suggest the clean
		// names of the matching releases, never a raw release title.
		result.Names = baseNameSuggestions(query, items, langFilters, qualityFilter, false)
		if len(result.Names) > 20 {
			result.Names = result.Names[:20]
		}
	}
	return result, archiveEntries, terms
}

// releaseYearAfterName finds the year a movie release carries right after its
// name ("Name.1999.1080p", "Name (1999)").
var releaseYearAfterName = regexp.MustCompile(`(?:^|[\s._\-(\[])((?:19|20)\d{2})(?:$|[\s._\-)\]])`)

// movieNameSuggestions returns the movies among the matching releases: those
// without an episode number or a season marker, one per name and year, the
// most found first. The name carries the year, so a saga's films stay apart
// and the title matches only that film; each one says how many releases were
// found and with which qualities and languages.
func movieNameSuggestions(query string, items []rss.Item, includeLang []string, quality string, limit int) []wantedSearchSeries {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	type movieFound struct {
		name      string
		releases  int
		qualities map[string]bool
		languages map[string]bool
		order     int
	}
	found := map[string]*movieFound{}
	// The same release can come from a feed and from the archive: it counts once.
	seen := map[string]bool{}
	for _, item := range items {
		lower := strings.ToLower(item.Title)
		if seen[lower] || !titleHasAllTerms(lower, terms) || !wantedQualityMatch(quality, lower) {
			continue
		}
		seen[lower] = true
		ok := true
		for _, term := range includeLang {
			if term = strings.TrimSpace(term); term != "" && !rss.HasTerm(item.Title, term) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if _, _, _, episode := rss.FindEpisode(item.Title); episode {
			continue
		}
		name, pack := releaseBaseName(item.Title, terms...)
		if pack || len([]rune(name)) < 2 || !titleHasAllTerms(name, terms) {
			continue
		}
		if m := releaseYearAfterName.FindStringSubmatch(item.Title); m != nil {
			name += " " + m[1]
		}
		entry := found[name]
		if entry == nil {
			entry = &movieFound{name: name, qualities: map[string]bool{}, languages: map[string]bool{}, order: len(found)}
			found[name] = entry
		}
		entry.releases++
		if q := titleQuality(item.Title); q != "" {
			entry.qualities[q] = true
		}
		for _, l := range titleLanguageTerms(item.Title) {
			entry.languages[l] = true
		}
	}
	list := make([]*movieFound, 0, len(found))
	for _, entry := range found {
		list = append(list, entry)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].releases != list[j].releases {
			return list[i].releases > list[j].releases
		}
		return list[i].order < list[j].order
	})
	if len(list) > limit {
		list = list[:limit]
	}
	keys := func(set map[string]bool) []string {
		out := make([]string, 0, len(set))
		for k := range set {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	out := make([]wantedSearchSeries, 0, len(list))
	for _, entry := range list {
		out = append(out, wantedSearchSeries{Name: titleCase(entry.name), Releases: entry.releases,
			Qualities: keys(entry.qualities), Languages: keys(entry.languages)})
	}
	return out
}

// wantedWithKindDefaults fills what entry leaves empty — category, save path,
// quality profile, subtitles, language — from the last saved title of the
// same kind, so a title saved with one click lands like the previous ones.
func wantedWithKindDefaults(list []wantedEntry, entry wantedEntry) wantedEntry {
	for i := len(list) - 1; i >= 0; i-- {
		last := list[i]
		if last.kind() != entry.kind() {
			continue
		}
		if entry.Category == "" {
			entry.Category = last.Category
		}
		if entry.SavePath == "" {
			entry.SavePath = last.SavePath
		}
		if entry.Profile == "" && entry.Quality == "" {
			entry.Profile = last.Profile
		}
		if entry.Subtitles == "" {
			entry.Subtitles = last.Subtitles
		}
		if entry.Language == "" {
			entry.Language = last.Language
		}
		break
	}
	return entry
}
