package main

// wanted_view.go builds one consistent snapshot for the Series & movies page.
// Before, the page locked the daemon and copied the whole state or torrent list
// once per title (and again for the filter counts and for the upcoming
// episodes): with 100 titles and 1,000 torrents that is 100,000 comparisons
// and 100 copies of a 1,000-element slice for a single page. The snapshot reads
// the state and the session once and computes every title from it.

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/rss"
)

// wantedView is the data the Series & movies page renders, gathered once.
type wantedView struct {
	list   []wantedEntry
	now    time.Time
	metaOn bool

	seen  map[string]smartEpisodes
	taken map[string]smartEpisodes
	meta  map[string]wantedMetadata
	last  map[string]int64
	gap   map[string]int64

	views  []torrentInfo
	media  []map[wantedEpisode]torrentInfo
	stats  []wantedStats
	lastAt []time.Time
	nextAt []time.Time
}

// wantedStateSnapshot copies the per-title state maps under the daemon lock
// once. The inner episode maps are read-only from the caller's point of view,
// like the copies the per-title readers made before.
func (d *Daemon) wantedStateSnapshot() (seen, taken map[string]smartEpisodes, meta map[string]wantedMetadata, last, gap map[string]int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen = make(map[string]smartEpisodes, len(d.state.WantedSeen))
	for key, eps := range d.state.WantedSeen {
		seen[key] = eps
	}
	taken = make(map[string]smartEpisodes, len(d.state.WantedTaken))
	for key, eps := range d.state.WantedTaken {
		taken[key] = eps
	}
	meta = make(map[string]wantedMetadata, len(d.state.WantedMeta))
	for key, value := range d.state.WantedMeta {
		meta[key] = value
	}
	last = make(map[string]int64, len(d.state.WantedSearchLast))
	for key, value := range d.state.WantedSearchLast {
		last[key] = value
	}
	gap = make(map[string]int64, len(d.state.WantedGapLast))
	for key, value := range d.state.WantedGapLast {
		gap[key] = value
	}
	return seen, taken, meta, last, gap
}

// wantedViewSnapshot prepares the page snapshot.
func (d *Daemon) wantedViewSnapshot() *wantedView {
	view := &wantedView{
		list:   d.wantedList(),
		now:    time.Now(),
		metaOn: d.metadataEpisodesEnabled(),
	}
	view.seen, view.taken, view.meta, view.last, view.gap = d.wantedStateSnapshot()
	view.views = d.snapshotViews()
	view.media = make([]map[wantedEpisode]torrentInfo, len(view.list))
	view.stats = make([]wantedStats, len(view.list))
	view.lastAt = make([]time.Time, len(view.list))
	view.nextAt = make([]time.Time, len(view.list))
	lowerNames := make([]string, len(view.views))
	for index, item := range view.views {
		lowerNames[index] = strings.ToLower(item.Name)
	}
	for index, w := range view.list {
		name := strings.TrimSpace(w.Name)
		re, firstWord := compileWantedTitle(w.Name)
		media := wantedSessionMediaFromViewsLowered(w, re, firstWord, view.views, lowerNames)
		view.media[index] = media
		inSession := make(map[wantedEpisode]bool, len(media))
		for ep := range media {
			inSession[ep] = true
		}
		metaEpisodes := wantedMetadataEpisodesFrom(view.meta[name], view.metaOn, w, view.now)
		ledger := wantedLedgerEpisodesFrom(w, view.taken)
		missing := wantedMissingFrom(w, view.seen, view.taken, inSession, metaEpisodes)
		view.stats[index] = wantedStatsFrom(w, ledger, media, missing)
		if at := view.last[name]; at > 0 {
			view.lastAt[index] = time.Unix(at, 0)
		}
		view.nextAt[index] = wantedNextGapFrom(view.gap[name], view.now)
	}
	return view
}

// compileWantedTitle compiles the title match regex once for this snapshot;
// nil means the title has no valid pattern. firstWord is the title's first
// plain word (empty for a /regex/ title): a release whose lower-cased name
// does not even contain it cannot match, so the regex is skipped.
func compileWantedTitle(name string) (*regexp.Regexp, string) {
	pattern := titleMatchRegex(name)
	if pattern == "" {
		return nil, ""
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, ""
	}
	firstWord := ""
	if _, isRegex := titleRegexPattern(name); !isRegex {
		words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
			return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
		})
		for _, word := range words {
			if word != "" {
				firstWord = word
				break
			}
		}
	}
	return re, firstWord
}

// wantedNextGapFrom is the pure form of wantedNextGap.
func wantedNextGapFrom(last int64, now time.Time) time.Time {
	if last <= 0 {
		return now
	}
	next := time.Unix(last, 0).Add(wantedGapInterval)
	if next.Before(now) {
		return now
	}
	return next
}

// wantedSessionMediaFromViews maps the session episodes matching one title.
// re is compiled once per title by the snapshot; nil matches nothing.
func wantedSessionMediaFromViews(w wantedEntry, re *regexp.Regexp, views []torrentInfo) map[wantedEpisode]torrentInfo {
	return wantedSessionMediaFromViewsLowered(w, re, "", views, nil)
}

// wantedSessionMediaFromViewsLowered is wantedSessionMediaFromViews with the
// lower-cased view names precomputed (when lowerNames is not nil) and an
// optional first-word prefilter for plain titles.
func wantedSessionMediaFromViewsLowered(w wantedEntry, re *regexp.Regexp, firstWord string, views []torrentInfo, lowerNames []string) map[wantedEpisode]torrentInfo {
	if re == nil {
		return nil
	}
	out := map[wantedEpisode]torrentInfo{}
	for index, view := range views {
		name := view.Name
		if firstWord != "" {
			lower := ""
			if lowerNames != nil {
				lower = lowerNames[index]
			} else {
				lower = strings.ToLower(name)
			}
			if !strings.Contains(lower, firstWord) {
				continue
			}
		}
		if !re.MatchString(name) {
			continue
		}
		_, season, episode, ok := rss.FindEpisode(view.Name)
		if w.kind() == "movie" {
			if !ok {
				ep := wantedEpisode{season: -1}
				out[ep] = preferMedia(out[ep], view)
			}
			continue
		}
		if ok && seasonAllowed(w.Seasons, season) {
			ep := wantedEpisode{season: season, episode: episode}
			out[ep] = preferMedia(out[ep], view)
			continue
		}
		if !ok {
			if first, last, ok := wantedPackSeason(view.Name); ok {
				for season := first; season <= last; season++ {
					if seasonAllowed(w.Seasons, season) {
						ep := wantedEpisode{season: season, episode: 0}
						out[ep] = preferMedia(out[ep], view)
					}
				}
			}
		}
	}
	return out
}

// wantedMetadataEpisodesFrom lists the aired episodes of a cached metadata
// snapshot inside the wanted seasons, without touching the daemon state.
func wantedMetadataEpisodesFrom(meta wantedMetadata, enabled bool, w wantedEntry, now time.Time) []wantedEpisode {
	if !enabled || w.kind() == "movie" || meta.ID == 0 || len(meta.Episodes) == 0 {
		return nil
	}
	out := make([]wantedEpisode, 0, len(meta.Episodes))
	for _, episode := range meta.Episodes {
		if episode.Season <= 0 || episode.Number <= 0 || !seasonAllowed(w.Seasons, episode.Season) {
			continue
		}
		if !episode.Aired(now) {
			continue
		}
		out = append(out, wantedEpisode{season: episode.Season, episode: episode.Number})
	}
	return out
}

// wantedLedgerEpisodesFrom lists the episodes the engine recorded as taken
// for w from an already copied ledger map.
func wantedLedgerEpisodesFrom(w wantedEntry, taken map[string]smartEpisodes) []wantedEpisode {
	prefix := strings.TrimSpace(w.Name) + "\x00"
	var out []wantedEpisode
	for key, eps := range taken {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		season, err := strconv.Atoi(strings.TrimPrefix(key, prefix))
		if err != nil {
			continue
		}
		for token := range eps {
			episode, err := strconv.Atoi(strings.SplitN(token, "-", 2)[0])
			if err == nil {
				out = append(out, wantedEpisode{season: season, episode: episode})
			}
		}
	}
	return out
}

// wantedMissingFrom is the pure form of wantedMissing.
func wantedMissingFrom(w wantedEntry, seen, taken map[string]smartEpisodes, inSession map[wantedEpisode]bool, metaEpisodes []wantedEpisode) []wantedEpisode {
	prefix := strings.TrimSpace(w.Name) + "\x00"
	var missing []wantedEpisode
	for key, eps := range seen {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		season, err := strconv.Atoi(strings.TrimPrefix(key, prefix))
		if err != nil || !seasonAllowed(w.Seasons, season) {
			continue
		}
		takenSeason := taken[key]
		// A season pack covers the whole season: nothing of it is missing.
		if _, pack := takenSeason["0"]; pack || inSession[wantedEpisode{season: season, episode: 0}] {
			continue
		}
		for token := range eps {
			episode, err := strconv.Atoi(strings.SplitN(token, "-", 2)[0])
			if err != nil || episode <= 0 {
				continue
			}
			if _, ok := takenSeason[token]; ok {
				continue
			}
			if inSession[wantedEpisode{season: season, episode: episode}] {
				continue
			}
			missing = append(missing, wantedEpisode{season: season, episode: episode})
		}
	}
	known := make(map[wantedEpisode]bool, len(missing))
	for _, ep := range missing {
		known[ep] = true
	}
	for _, ep := range metaEpisodes {
		if known[ep] || inSession[ep] {
			continue
		}
		if _, ok := taken[wantedKey(w.Name, ep.season)][strconv.Itoa(ep.episode)]; ok {
			continue
		}
		if _, ok := taken[wantedKey(w.Name, ep.season)]["0"]; ok {
			continue
		}
		known[ep] = true
		missing = append(missing, ep)
	}
	sortWantedEpisodes(missing)
	return missing
}

// sortWantedEpisodes orders episodes by season then episode.
func sortWantedEpisodes(episodes []wantedEpisode) {
	sort.Slice(episodes, func(i, j int) bool {
		if episodes[i].season != episodes[j].season {
			return episodes[i].season < episodes[j].season
		}
		return episodes[i].episode < episodes[j].episode
	})
}

// wantedStatsFrom is the pure form of wantedStatsFor.
func wantedStatsFrom(w wantedEntry, ledger []wantedEpisode, media map[wantedEpisode]torrentInfo, missing []wantedEpisode) wantedStats {
	if w.kind() == "movie" {
		var s wantedStats
		if view, ok := media[wantedEpisode{season: -1}]; ok {
			if mediaDownloaded(view) {
				s.Downloaded = 1
			} else {
				s.Downloading = 1
			}
		} else if len(ledger) > 0 {
			s.Downloaded = 1
		}
		return s
	}
	states := map[wantedEpisode]string{}
	for _, ep := range ledger {
		if seasonAllowed(w.Seasons, ep.season) {
			states[ep] = wantedEpisodeDownloaded
		}
	}
	for ep, view := range media {
		if !seasonAllowed(w.Seasons, ep.season) {
			continue
		}
		if mediaDownloaded(view) {
			states[ep] = wantedEpisodeDownloaded
		} else if states[ep] != wantedEpisodeDownloaded {
			states[ep] = wantedEpisodeDownloading
		}
	}
	for _, ep := range missing {
		if _, ok := states[ep]; !ok {
			states[ep] = wantedEpisodeMissing
		}
	}
	return summarizeWanted(states)
}

// metadataChipFrom is the pure form of wantedMetadataChip.
func metadataChipFrom(meta wantedMetadata, enabled bool, w wantedEntry) string {
	if !enabled || w.kind() == "movie" {
		return ""
	}
	switch {
	case meta.ID > 0 && len(meta.Episodes) > 0:
		return "TVmaze " + strconv.Itoa(len(meta.Episodes))
	case meta.NoMatch:
		return "TVmaze: not matched"
	case meta.Error != "":
		return "TVmaze: error"
	default:
		return "TVmaze: not matched"
	}
}

// sessionHash returns the torrent of a title in the session, if any.
func (v *wantedView) sessionHash(index int) string {
	for _, media := range v.media[index] {
		if media.Hash != "" {
			return media.Hash
		}
	}
	return ""
}

// metadataChip returns the episode-list chip of the title at index.
func (v *wantedView) metadataChip(index int) string {
	return metadataChipFrom(v.meta[strings.TrimSpace(v.list[index].Name)], v.metaOn, v.list[index])
}
