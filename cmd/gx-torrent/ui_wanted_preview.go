package main

// ui_wanted_preview.go answers "what would this wanted title take, and why
// not the rest?" (GET /ui/wanted-preview). It reads the archive the feeds and
// the indexers fill, and gives every release of the title a verdict: taken
// already, had (in the session from elsewhere), would be taken now, or the
// first filter that turns it away (season, episode filter, language, quality,
// excluded term). The add/edit dialog shows it live while the filters are
// typed, the list shows it per title: nothing is decided out of sight.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/rss"
)

// wantedPreviewMax bounds the releases listed (the counts cover all of them).
const wantedPreviewMax = 60

// Verdicts of a release for a wanted title. The labels are catalog keys.
const (
	verdictTaken    = "Taken"
	verdictHad      = "Already in the client"
	verdictTake     = "Would be taken"
	verdictSeason   = "Season not wanted"
	verdictEpisode  = "Not in the episode filter"
	verdictNoEp     = "No episode number"
	verdictLanguage = "Language does not match"
	verdictSubtitle = "Subtitles do not match"
	verdictQuality  = "Quality does not match"
	verdictExcluded = "Excluded term"
	verdictOther    = "Another title"
	verdictCinema   = "Cinema recording"
	verdictDead     = "Refused: it did not download"
	verdictNotAired = "Episode not aired yet"
	// verdictSeasonTaken marks a season pack refused because episodes of that
	// season were already taken: taking it would download them again.
	verdictSeasonTaken = "The season already has episodes"
	// verdictAlternative marks a release that passes every filter while a
	// better copy of the same movie or episode is the one taken: the automatic
	// take adds one copy, the best (wantedReleaseRank), and skips the rest.
	verdictAlternative = "Another copy is better"
)

// Why an alternative ranks below the copy that is taken, in the order
// releaseRank.better compares them. The labels are catalog keys.
const (
	whyWeakerSwarm = "too few seeders to be safe"
	whyLowerQual   = "lower quality"
	whyNotProper   = "the chosen copy is a PROPER/REPACK"
	whyFewerSeeds  = "fewer seeders"
	whyListedLater = "same rank, found later"
)

// alternativeReason says why a ranks below the chosen copy best.
func alternativeReason(a, best releaseRank) string {
	switch {
	case a.healthy != best.healthy:
		return whyWeakerSwarm
	case a.quality != best.quality:
		return whyLowerQual
	case a.proper != best.proper:
		return whyNotProper
	case a.seeders != best.seeders:
		return whyFewerSeeds
	}
	return whyListedLater
}

// wantedKindHint suggests the other kind when the releases matching the title
// clearly belong to it: a series whose releases carry no episode or season
// number is a movie, a movie whose releases all carry one is a series. Few
// matches say nothing; mixed results keep the operator's choice.
func wantedKindHint(kind string, matched, episodic int) string {
	if matched < wantedKindHintMin {
		return ""
	}
	switch {
	case kind != "movie" && episodic*5 <= matched:
		return "movie"
	case kind == "movie" && episodic*5 >= matched*4:
		return "series"
	}
	return ""
}

// wantedKindHintMin is the number of matching releases below which the
// preview does not suggest the other kind.
const wantedKindHintMin = 3

// wantedVerdict is the first reason a release is not taken for w, or one of
// the taking verdicts. have holds the episodes already taken or in session.
// A season pack (episode 0) is a whole season: it takes the season when wanted.
func wantedVerdict(w wantedEntry, re *regexp.Regexp, title string, now time.Time, taken, inSession map[wantedEpisode]bool) (verdict string, ep wantedEpisode) {
	if re != nil && !re.MatchString(title) {
		return verdictOther, ep
	}
	ep = wantedEpisode{season: -1}
	if w.kind() != "movie" {
		if _, season, episode, ok := rss.FindEpisode(title); ok {
			ep = wantedEpisode{season: season, episode: episode}
			if !seasonAllowed(w.Seasons, season) && strings.TrimSpace(w.EpisodeFilter) == "" {
				return verdictSeason, ep
			}
		} else if first, last, ok := wantedPackSeason(title); ok {
			// A multi-season pack takes the first season it covers that is
			// wanted; the others are filled by the same pack.
			packSeason := first
			for season := first; season <= last; season++ {
				if seasonAllowed(w.Seasons, season) {
					packSeason = season
					break
				}
			}
			ep = wantedEpisode{season: packSeason, episode: 0}
			if !seasonAllowed(w.Seasons, packSeason) && strings.TrimSpace(w.EpisodeFilter) == "" {
				return verdictSeason, ep
			}
			if filter, err := rss.ParseEpisodeFilter(w.episodeFilter()); err != nil || !filter.MatchesSeason(packSeason) {
				return verdictEpisode, ep
			}
		} else {
			return verdictNoEp, ep
		}
	} else if _, _, _, ok := rss.FindEpisode(title); ok {
		return verdictOther, ep
	}
	for _, term := range splitList(w.Language) {
		if strings.TrimSpace(term) != "" && !rss.HasTerm(title, term) {
			return verdictLanguage, ep
		}
	}
	for _, term := range splitList(w.Subtitles) {
		if strings.TrimSpace(term) != "" && !rss.HasTerm(title, term) {
			return verdictSubtitle, ep
		}
	}
	if !w.qualityMatch(title) {
		return verdictQuality, ep
	}
	for _, term := range splitList(w.Exclude) {
		if rss.HasTerm(title, term) {
			return verdictExcluded, ep
		}
	}
	if ep.season > 0 && ep.episode == 0 {
		// Season pack: the season and name checks above are the verdict;
		// the episode-based criteria would reject the pack for having no
		// episode number.
	} else if !w.criteria().Match(rss.Item{Title: title}, now) {
		return verdictEpisode, ep
	}
	switch {
	case taken[ep]:
		return verdictTaken, ep
	case inSession[ep]:
		return verdictHad, ep
	}
	// A pack is refused when its season already holds episodes: taking it would
	// download them a second time. The automatic take refuses it too.
	if ep.season >= 0 && ep.episode == 0 && seasonHasEpisodes(ep.season, taken, inSession) {
		return verdictSeasonTaken, ep
	}
	return verdictTake, ep
}

// handleUIWantedPreview previews a wanted title from the dialog's fields (or
// a saved one, by index).
func (d *Daemon) handleUIWantedPreview(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	q := r.URL.Query()
	entry := wantedEntry{
		Name: strings.TrimSpace(q.Get("name")), Kind: q.Get("kind"), Seasons: q.Get("seasons"),
		Language: q.Get("language"), Subtitles: q.Get("subtitles"), Quality: q.Get("quality"), Exclude: q.Get("exclude"),
		EpisodeFilter: q.Get("episode_filter"), Category: q.Get("category"), SavePath: q.Get("savepath"),
	}
	savedIndex := -1
	if raw := strings.TrimSpace(q.Get("index")); raw != "" {
		list := d.wantedList()
		if index, err := parseFormIndex(raw); err == nil && index >= 0 && index < len(list) {
			entry = list[index]
			savedIndex = index
		}
	}
	// The dialog has one quality control, the profile: resolve it here, or the
	// preview would ignore it and list releases the save would refuse.
	if name := strings.TrimSpace(q.Get("profile")); name != "" && entry.Profile == "" {
		entry.Profile = name
	}
	if entry.Profile != "" && entry.profile.Name == "" {
		if profile, ok := d.qualityProfileByName(entry.Profile); ok {
			entry.profile = profile
		}
	}
	// live asks the indexers now (the interactive search): the archive is read
	// anyway and the two sources are merged, so a release found both in the
	// archive and by the indexers appears once.
	live := q.Get("live") == "1"
	// season+episode scope the whole preview to one episode: the per-episode
	// interactive search, which asks the indexers for "Title SxxEyy" (or reads
	// the archive) and lists only that episode.
	season, episode := -1, -1
	if raw := strings.TrimSpace(q.Get("season")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			season = v
		}
	}
	if raw := strings.TrimSpace(q.Get("episode")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			episode = v
		}
	}
	oneEpisode := season >= 0 && episode >= 0
	type release struct {
		Title   string `json:"title"`
		Size    int64  `json:"size,omitempty"`
		Seeders int    `json:"seeders,omitempty"`
		Quality string `json:"quality,omitempty"`
		Source  string `json:"source,omitempty"`
		Episode string `json:"episode,omitempty"`
		Verdict string `json:"verdict"`
		// Why is set on an alternative: why the copy taken is better.
		Why    string `json:"why,omitempty"`
		Take   bool   `json:"take,omitempty"`
		Magnet string `json:"download,omitempty"`
		rank   releaseRank
		ep     wantedEpisode
	}
	out := map[string]any{"releases": []release{}, "total": 0}
	text := titleSearchText(entry.Name)
	pattern := titleMatchRegex(entry.Name)
	if len([]rune(strings.TrimSpace(entry.Name))) < 2 || pattern == "" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	if oneEpisode {
		// The per-episode search looks for the episode itself, not the title: an
		// indexer asked for "Title" alone would return the whole series.
		if text == "" {
			text = strings.Trim(strings.TrimSpace(entry.Name), "/")
		}
		text = fmt.Sprintf("%s S%02dE%02d", text, season, episode)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("the title regular expression is not valid"))
		return
	}
	var items []rss.Item
	if text != "" {
		items = d.archiveWantedItems(text, wantedArchiveScan)
	}
	// The interactive search: ask the indexers now, so a release that is not in
	// the archive yet can be seen (with its verdict) and taken by hand.
	indexerError := ""
	indexers := len(d.indexers())
	if live && text != "" && indexers > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), indexerSearchTimeout)
		found, err := d.searchFeedWanted(ctx, wantedFeedName(entry.Name), text, entry.Language)
		cancel()
		if err != nil {
			indexerError = err.Error()
		} else {
			items = mergeFeedItems(items, found)
		}
	}
	taken := map[wantedEpisode]bool{}
	for _, ep := range d.wantedLedgerEpisodes(entry) {
		taken[ep] = true
	}
	inSession := d.wantedSessionEpisodes(entry)
	now := time.Now()
	counts := map[string]int{}
	var releases []release
	willTake := map[wantedEpisode]bool{}
	// matched/episodic feed the kind hint: how many releases carry the title,
	// and how many of them an episode or season number.
	matched, episodic := 0, 0
	for _, item := range items {
		if oneEpisode {
			// Only the asked episode: the same list is used by the automatic
			// verdict, which would otherwise fill up with the other episodes.
			_, itemSeason, itemEpisode, ok := rss.FindEpisode(item.Title)
			if !ok || itemSeason != season || itemEpisode != episode {
				continue
			}
		}
		if !oneEpisode && re.MatchString(item.Title) {
			matched++
			if _, _, _, ok := rss.FindEpisode(item.Title); ok {
				episodic++
			} else if _, _, ok := wantedPackSeason(item.Title); ok {
				episodic++
			}
		}
		verdict, ep := wantedVerdict(entry, re, item.Title, now, taken, inSession)
		if verdict == verdictOther {
			continue
		}
		// The checks the automatic take makes beyond the title's own filters.
		if verdict == verdictTake {
			switch {
			case d.wantedNotAiredYet(entry, ep.season, ep.episode, now):
				verdict = verdictNotAired
			case d.wantedReleaseBlocked(entry.Name, item):
				verdict = verdictDead
			case d.wantedRefusesCinema(entry, item.Title):
				verdict = verdictCinema
			}
		}
		counts[verdict]++
		take := verdict == verdictTake
		if take {
			willTake[ep] = true
		}
		quality, _ := rss.QualityRank(item.Title)
		rel := release{Title: item.Title, Size: item.Size, Seeders: item.Seeders, Quality: quality, Source: item.Source,
			Verdict: verdict, Take: take, Magnet: item.Download(), rank: wantedReleaseRank(item), ep: ep}
		if ep.season >= 0 {
			if ep.episode == 0 {
				rel.Episode = fmt.Sprintf("S%02d pack", ep.season)
			} else {
				rel.Episode = fmt.Sprintf("S%02dE%02d", ep.season, ep.episode)
			}
		}
		releases = append(releases, rel)
	}
	// The automatic take adds one copy per movie or episode, the best ranked
	// (the first one in archive order among equals): the other copies that
	// pass the filters are alternatives, with the reason they rank lower.
	best := map[wantedEpisode]int{}
	for i := range releases {
		if !releases[i].Take {
			continue
		}
		if j, ok := best[releases[i].ep]; !ok || releases[i].rank.better(releases[j].rank) {
			best[releases[i].ep] = i
		}
	}
	for i := range releases {
		if !releases[i].Take {
			continue
		}
		chosen := best[releases[i].ep]
		if chosen == i {
			continue
		}
		releases[i].Take = false
		releases[i].Verdict = verdictAlternative
		releases[i].Why = alternativeReason(releases[i].rank, releases[chosen].rank)
		counts[verdictTake]--
		counts[verdictAlternative]++
	}
	if counts[verdictTake] == 0 {
		delete(counts, verdictTake)
	}
	// What would be taken first, then its alternatives, then the rest; inside
	// each group the best release first, in the order the take would pick them.
	rank := func(v string) int {
		switch v {
		case verdictTake:
			return 0
		case verdictAlternative:
			return 1
		case verdictTaken, verdictHad:
			return 2
		}
		return 3
	}
	sort.SliceStable(releases, func(i, j int) bool {
		if a, b := rank(releases[i].Verdict), rank(releases[j].Verdict); a != b {
			return a < b
		}
		if releases[i].rank != releases[j].rank {
			return releases[i].rank.better(releases[j].rank)
		}
		return releases[i].Title < releases[j].Title
	})
	total := len(releases)
	if len(releases) > wantedPreviewMax {
		releases = releases[:wantedPreviewMax]
	}
	var takeEps []wantedEpisode
	for ep := range willTake {
		takeEps = append(takeEps, ep)
	}
	sort.Slice(takeEps, func(i, j int) bool {
		if takeEps[i].season != takeEps[j].season {
			return takeEps[i].season < takeEps[j].season
		}
		return takeEps[i].episode < takeEps[j].episode
	})
	type count struct {
		Verdict string `json:"verdict"`
		Count   int    `json:"count"`
	}
	var byVerdict []count
	for v, n := range counts {
		byVerdict = append(byVerdict, count{Verdict: v, Count: n})
	}
	// What would be taken leads the badges, then its alternatives, then the
	// other verdicts by how many releases they hold.
	sort.Slice(byVerdict, func(i, j int) bool {
		if a, b := rank(byVerdict[i].Verdict), rank(byVerdict[j].Verdict); a != b && (a < 2 || b < 2) {
			return a < b
		}
		return byVerdict[i].Count > byVerdict[j].Count
	})
	takeSummary := ""
	if entry.kind() != "movie" {
		var takePacks []int
		var takeRegular []wantedEpisode
		for _, ep := range takeEps {
			if ep.episode == 0 && ep.season > 0 {
				takePacks = append(takePacks, ep.season)
			} else {
				takeRegular = append(takeRegular, ep)
			}
		}
		parts := []string{}
		for _, season := range takePacks {
			parts = append(parts, fmt.Sprintf("S%02d pack", season))
		}
		if ranges := formatEpisodeRanges(takeRegular, wantedEpisodeListMax); ranges != "" {
			parts = append(parts, ranges)
		}
		takeSummary = strings.Join(parts, ", ")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"releases": releases, "total": total, "counts": byVerdict,
		"take": len(willTake), "take_episodes": takeSummary,
		"had": len(taken) + len(inSession), "movie": entry.kind() == "movie",
		// kind_hint names the other kind when the releases clearly belong to it.
		"kind_hint": wantedKindHint(entry.kind(), matched, episodic),
		// The action a release taken from here gets, and how the live search
		// went (the page adds a release with the title's own category and path).
		"category": entry.Category, "savepath": entry.SavePath,
		"live": live, "indexers": indexers, "indexer_error": indexerError,
		"season": season, "episode": episode,
		// index is set for a saved title: its releases are taken through
		// /ui/wanted-grab, which books them in the title's episode list.
		"index": savedIndex,
	})
}

// mergeFeedItems merges the indexer results into the archive ones for the
// preview: one entry per release. The key is the lower-cased title, because the
// same release read from the archive and from the indexers does not carry the
// same identity (the archive keeps an info-hash or a detail URL, the indexer a
// magnet), while the title is what the operator recognises.
func mergeFeedItems(base, extra []rss.Item) []rss.Item {
	seen := map[string]bool{}
	for _, item := range base {
		seen[strings.ToLower(item.Title)] = true
	}
	out := base
	for _, item := range extra {
		key := strings.ToLower(item.Title)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

// wantedLedgerEpisodes are the episodes the wanted engine itself recorded as
// taken (wantedTakenEpisodes without the session ones).
func (d *Daemon) wantedLedgerEpisodes(w wantedEntry) []wantedEpisode {
	d.mu.Lock()
	defer d.mu.Unlock()
	prefix := strings.TrimSpace(w.Name) + "\x00"
	var out []wantedEpisode
	for key, eps := range d.state.WantedTaken {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		var season int
		if _, err := fmt.Sscanf(strings.TrimPrefix(key, prefix), "%d", &season); err != nil {
			continue
		}
		for token := range eps {
			var episode int
			if _, err := fmt.Sscanf(strings.SplitN(token, "-", 2)[0], "%d", &episode); err == nil {
				out = append(out, wantedEpisode{season: season, episode: episode})
			}
		}
	}
	return out
}

// handleUIWantedGrab takes one release of a saved wanted title by hand, from
// the release list: it is added with the title's category and folder and
// booked in the title's episode list like an automatic take, so the episode
// counts as downloaded and the notification goes out. A release the filters
// turn away can be taken too: the operator chose it. Taking a release of an
// episode already taken replaces the previous download (its files are kept).
func (d *Daemon) handleUIWantedGrab(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) || !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()
	lang := d.uiLang(r)
	reply := func(ok bool, msg string) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "msg": uiTr(lang, msg)})
	}
	list := d.wantedList()
	index, err := parseFormIndex(r.FormValue("index"))
	if err != nil || index < 0 || index >= len(list) {
		reply(false, "The wanted title does not exist anymore.")
		return
	}
	entry := list[index]
	title := strings.TrimSpace(r.FormValue("title"))
	source := strings.TrimSpace(r.FormValue("source"))
	if title == "" || source == "" {
		reply(false, "The release has nothing to download.")
		return
	}
	item := rss.Item{Title: title}
	if strings.HasPrefix(strings.ToLower(source), "magnet:") {
		item.Magnet = source
	} else {
		item.Link = source
	}
	season, episode := wantedItemEpisode(entry, title)
	if entry.kind() != "movie" && season < 0 {
		reply(false, "The release has no episode number, so it cannot be booked for this series.")
		return
	}
	replace := d.wantedTaken(entry.Name, season, episode)
	action := rss.Action{SavePath: strings.TrimSpace(entry.SavePath), Category: strings.TrimSpace(entry.Category)}
	newly, hash, err := d.addFeedItemHash(item, action)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "msg": uiTr(lang, "Cannot add the release:") + " " + err.Error()})
		return
	}
	if !newly {
		reply(false, "This release is already in the client.")
		return
	}
	if replace {
		d.dropUpgradedTorrent(entry, season, episode, hash)
	}
	d.recordWantedGot(entry, season, episode, item, hash, replace, "manual")
	d.mu.Lock()
	if d.dirty {
		d.saveLocked()
	}
	d.mu.Unlock()
	reply(true, "Release added and booked for the title.")
}
