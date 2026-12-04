package main

// wanted_pick.go decides which release of an episode (or movie) the wanted
// titles take when several match: the best one, not the first the indexer
// listed. It also keeps the releases that turned out dead out of the way, and
// recognises the cinema recordings a movie should not be taken from.

import (
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/buzzqw/gextto/internal/rss"
)

// wantedHealthySeeders is the swarm size from which a release counts as
// healthy. A release with fewer seeders can still be taken, but a healthy one
// of any quality the profile accepts goes first: one or two seeders often
// means a download that never finishes.
const wantedHealthySeeders = 3

// releaseRank orders the candidate releases of one episode. Seeders 0 means
// "not reported" as often as "none" (an RSS feed has no swarm data), so it is
// not treated as dead: the dead-download check (wanted_dead.go) catches a
// release that never starts.
type releaseRank struct {
	healthy bool
	quality int
	proper  bool
	seeders int
}

func wantedReleaseRank(item rss.Item) releaseRank {
	_, quality := rss.QualityRank(item.Title)
	return releaseRank{
		healthy: item.Seeders >= wantedHealthySeeders,
		quality: quality,
		proper:  releaseIsProper(item.Title),
		seeders: item.Seeders,
	}
}

// better reports whether a is a better pick than b: a healthy swarm first,
// then the quality, then a PROPER/REPACK over the original, then more seeders.
func (a releaseRank) better(b releaseRank) bool {
	switch {
	case a.healthy != b.healthy:
		return a.healthy
	case a.quality != b.quality:
		return a.quality > b.quality
	case a.proper != b.proper:
		return a.proper
	}
	return a.seeders > b.seeders
}

// sortWantedItems puts the best releases first, keeping the original order
// among equals.
func sortWantedItems(items []rss.Item) {
	sort.SliceStable(items, func(i, j int) bool {
		return wantedReleaseRank(items[i]).better(wantedReleaseRank(items[j]))
	})
}

func releaseIsProper(title string) bool {
	for _, token := range releaseTokens(title) {
		switch token {
		case "PROPER", "REPACK", "RERIP":
			return true
		}
	}
	return false
}

// releaseTokens splits a release name into upper-case words.
func releaseTokens(title string) []string {
	return strings.FieldsFunc(strings.ToUpper(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// cinemaRecordingTags are the release tags of a copy filmed or captured in a
// cinema: camcorder (CAM), telesync (TS), telecine (TC) and the pre-DVD rips
// made from them. A movie taken from one of them has poor picture and sound.
var cinemaRecordingTags = map[string]bool{
	"CAM": true, "CAMRIP": true, "HDCAM": true, "TS": true, "HDTS": true,
	"TELESYNC": true, "PDVD": true, "PREDVD": true, "TC": true, "HDTC": true,
	"TELECINE": true,
}

// releaseIsCinemaRecording reports whether a release name carries a cinema
// recording tag. Only the words after the year are looked at when the name has
// one ("Title.2024.HDCAM"), so a movie whose own title contains "Cam" is not
// mistaken for a recording.
func releaseIsCinemaRecording(title string) bool {
	tokens := releaseTokens(title)
	start := 0
	for i, token := range tokens {
		if i > 0 && len(token) == 4 && (strings.HasPrefix(token, "19") || strings.HasPrefix(token, "20")) && isDigits(token) {
			start = i + 1
			break
		}
	}
	for _, token := range tokens[start:] {
		if cinemaRecordingTags[token] {
			return true
		}
	}
	return false
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// wantedExcludeCinemaKey is the settings key of "do not take movies from
// cinema recordings" (on by default).
const wantedExcludeCinemaKey = "wanted-exclude-cinema"

func (d *Daemon) wantedExcludeCinema() bool {
	return d.settingBool(wantedExcludeCinemaKey, true)
}

// wantedRefusesCinema reports whether a movie release is refused for being a
// cinema recording.
func (d *Daemon) wantedRefusesCinema(w wantedEntry, title string) bool {
	return w.kind() == "movie" && d.wantedExcludeCinema() && releaseIsCinemaRecording(title)
}

// releaseKey is the identity of a release in the list of the dead ones: its
// name with case and separators folded, so the same release read from two
// indexers is the same entry.
func releaseKey(title string) string {
	return strings.ToLower(strings.Join(releaseTokens(title), " "))
}

// wantedBlockedDays is how long a dead release stays refused.
const wantedBlockedDays = 30

// blockWantedRelease refuses a release (by name and by info-hash) for a title.
func (d *Daemon) blockWantedRelease(name, title, hash string, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.WantedBlocked == nil {
		d.state.WantedBlocked = map[string]map[string]int64{}
	}
	key := strings.TrimSpace(name)
	if d.state.WantedBlocked[key] == nil {
		d.state.WantedBlocked[key] = map[string]int64{}
	}
	if k := releaseKey(title); k != "" {
		d.state.WantedBlocked[key][k] = now.Unix()
	}
	if hash = strings.ToLower(strings.TrimSpace(hash)); hash != "" {
		d.state.WantedBlocked[key]["btih:"+hash] = now.Unix()
	}
	d.dirty = true
}

// wantedReleaseBlocked reports whether a release was refused as dead for the
// title, by name or by the info-hash its magnet carries.
func (d *Daemon) wantedReleaseBlocked(name string, item rss.Item) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	blocked := d.state.WantedBlocked[strings.TrimSpace(name)]
	if len(blocked) == 0 {
		return false
	}
	if _, ok := blocked[releaseKey(item.Title)]; ok {
		return true
	}
	if hash, ok := magnetInfoHash(item.Magnet); ok {
		if _, ok := blocked["btih:"+hash]; ok {
			return true
		}
	}
	return false
}

// pruneWantedBlocked forgets the dead releases older than wantedBlockedDays
// and those of titles no longer wanted.
func (d *Daemon) pruneWantedBlocked(list []wantedEntry, now time.Time) {
	keep := make(map[string]bool, len(list))
	for _, w := range list {
		keep[strings.TrimSpace(w.Name)] = true
	}
	limit := now.Add(-wantedBlockedDays * 24 * time.Hour).Unix()
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, releases := range d.state.WantedBlocked {
		if !keep[name] {
			delete(d.state.WantedBlocked, name)
			d.dirty = true
			continue
		}
		for k, at := range releases {
			if at < limit {
				delete(releases, k)
				d.dirty = true
			}
		}
		if len(releases) == 0 {
			delete(d.state.WantedBlocked, name)
		}
	}
}
