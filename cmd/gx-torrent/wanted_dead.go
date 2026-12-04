package main

// wanted_dead.go replaces the wanted downloads that never finish. A download a
// wanted title took and that has not received a byte for wantedDeadHours
// (paused and queued time excluded) is removed with its partial data, its
// release is refused for the title, and the episode (or movie) goes back to
// missing, so the next search takes another release. It also notifies the
// episodes that stay missing for days.

import (
	"strconv"
	"strings"
	"time"
)

// wantedStall is how far a wanted download had got and since when it has not
// moved.
type wantedStall struct {
	Done  int64 `json:"done"`
	Since int64 `json:"since"`
}

const (
	// wantedDeadHoursKey: hours without progress after which a wanted
	// download is replaced (0 = never).
	wantedDeadHoursKey     = "wanted-dead-hours"
	wantedDeadHoursDefault = 12
	// wantedMissingDaysKey: days an episode stays missing before it is
	// notified (0 = never).
	wantedMissingDaysKey     = "wanted-missing-notify-days"
	wantedMissingDaysDefault = 7
)

func (d *Daemon) wantedDeadHours() int {
	return d.settingIntRange(wantedDeadHoursKey, wantedDeadHoursDefault, 0, 720)
}

func (d *Daemon) wantedMissingDays() int {
	return d.settingIntRange(wantedMissingDaysKey, wantedMissingDaysDefault, 0, 365)
}

// settingIntRange reads an integer setting, falling back to def when it is
// missing or outside [lo, hi].
func (d *Daemon) settingIntRange(key string, def, lo, hi int) int {
	if d.opts.Settings == nil {
		return def
	}
	v, err := strconv.Atoi(strings.TrimSpace(d.opts.Settings.Get(key, "")))
	if err != nil || v < lo || v > hi {
		return def
	}
	return v
}

// wantedDownload is one download a wanted title took.
type wantedDownload struct {
	name    string
	season  int
	episode int
	hash    string
}

// wantedDownloads lists the downloads the wanted titles took, from the ledger.
func (d *Daemon) wantedDownloads(list []wantedEntry) []wantedDownload {
	names := make(map[string]bool, len(list))
	for _, w := range list {
		names[strings.TrimSpace(w.Name)] = true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []wantedDownload
	for key, eps := range d.state.WantedTakenTorrent {
		name, rawSeason, ok := strings.Cut(key, "\x00")
		if !ok || !names[name] {
			continue
		}
		season, err := strconv.Atoi(rawSeason)
		if err != nil {
			continue
		}
		for rawEpisode, hash := range eps {
			episode, err := strconv.Atoi(rawEpisode)
			if err != nil || hash == "" {
				continue
			}
			out = append(out, wantedDownload{name: name, season: season, episode: episode, hash: strings.ToLower(hash)})
		}
	}
	return out
}

// stallCounts reports whether the time in this state counts toward a dead
// download: running or waiting for data does, a pause, a check or a move
// does not.
func stallCounts(state string) bool {
	switch state {
	case "downloading", "downloading_metadata", "stalled":
		return true
	}
	return false
}

// replaceDeadWanted finds the wanted downloads that have not moved for the
// configured hours and replaces them. It returns how many it replaced.
func (d *Daemon) replaceDeadWanted(list []wantedEntry, now time.Time) int {
	hours := d.wantedDeadHours()
	downloads := d.wantedDownloads(list)
	views := map[string]torrentInfo{}
	for _, view := range d.snapshotViews() {
		views[strings.ToLower(view.Hash)] = view
	}
	byName := make(map[string]wantedEntry, len(list))
	for _, w := range list {
		byName[strings.TrimSpace(w.Name)] = w
	}
	live := map[string]bool{}
	var dead []wantedDownload
	d.mu.Lock()
	if d.state.WantedStall == nil {
		d.state.WantedStall = map[string]wantedStall{}
	}
	for _, dl := range downloads {
		view, ok := views[dl.hash]
		if !ok || view.Progress >= 100 || byName[dl.name].Paused {
			continue
		}
		live[dl.hash] = true
		rec, known := d.state.WantedStall[dl.hash]
		switch {
		case !known || view.TotalDone > rec.Done || !stallCounts(view.State):
			// New, moving, or not running: the clock starts again from now.
			d.state.WantedStall[dl.hash] = wantedStall{Done: view.TotalDone, Since: now.Unix()}
			d.dirty = true
		case hours > 0 && now.Sub(time.Unix(rec.Since, 0)) >= time.Duration(hours)*time.Hour:
			dead = append(dead, dl)
		}
	}
	for hash := range d.state.WantedStall {
		if !live[hash] {
			delete(d.state.WantedStall, hash)
			d.dirty = true
		}
	}
	d.mu.Unlock()
	for _, dl := range dead {
		d.replaceDeadDownload(byName[dl.name], dl, views[dl.hash], hours, now)
	}
	return len(dead)
}

// replaceDeadDownload removes one dead download with its partial data, refuses
// its release and puts the episode back among the missing ones.
func (d *Daemon) replaceDeadDownload(w wantedEntry, dl wantedDownload, view torrentInfo, hours int, now time.Time) {
	d.mu.Lock()
	release := d.state.WantedRelease[dl.hash]
	d.mu.Unlock()
	if release == "" {
		release = view.Name
	}
	if err := d.remove(dl.hash, true); err != nil && err != errNotFound {
		logfError("wanted %q: cannot remove the download that has not moved for %d hours, %s: %v", w.Name, hours, release, err)
		return
	}
	d.blockWantedRelease(w.Name, release, dl.hash, now)
	if view.Name != "" && view.Name != release {
		d.blockWantedRelease(w.Name, view.Name, "", now)
	}
	d.setWantedTaken(w.Name, dl.season, dl.episode, false)
	if dl.episode > 0 || w.kind() == "movie" {
		d.addWantedSeen(w.Name, dl.season, dl.episode)
	}
	d.mu.Lock()
	delete(d.state.WantedStall, dl.hash)
	delete(d.state.WantedRelease, dl.hash)
	// Look for another release at the next cycle, not after the usual wait.
	delete(d.state.WantedSearchLast, strings.TrimSpace(w.Name))
	delete(d.state.WantedGapLast, strings.TrimSpace(w.Name))
	d.dirty = true
	d.mu.Unlock()
	label := wantedEpisodeLabel(w, dl.season, dl.episode)
	where := strings.TrimSpace(w.Name)
	if label != "" {
		where += " " + label
	}
	logf("wanted %q: %s received nothing for %d hours, so %s was removed with its partial data and another release will be looked for", w.Name, where, hours, release)
	d.notify("wanted_dead", map[string]any{
		"title": strings.TrimSpace(w.Name), "episode": label, "release": release,
		"kind": w.kind(), "hours": hours, "hash": dl.hash,
	})
}

// notifyWantedMissing notifies, once per episode, the episodes of the wanted
// series that have been missing for the configured days. One notification per
// title lists them.
func (d *Daemon) notifyWantedMissing(list []wantedEntry, now time.Time) {
	days := d.wantedMissingDays()
	current := map[string]bool{}
	due := map[string][]wantedEpisode{}
	for _, w := range list {
		if w.Paused || w.kind() == "movie" {
			continue
		}
		missing := d.wantedMissing(w)
		d.mu.Lock()
		if d.state.WantedMissingSince == nil {
			d.state.WantedMissingSince = map[string]int64{}
		}
		if d.state.WantedMissingNotified == nil {
			d.state.WantedMissingNotified = map[string]int64{}
		}
		for _, ep := range missing {
			key := strings.TrimSpace(w.Name) + "\x00" + strconv.Itoa(ep.season) + "-" + strconv.Itoa(ep.episode)
			current[key] = true
			since, ok := d.state.WantedMissingSince[key]
			if !ok {
				d.state.WantedMissingSince[key] = now.Unix()
				d.dirty = true
				continue
			}
			if days <= 0 || now.Sub(time.Unix(since, 0)) < time.Duration(days)*24*time.Hour {
				continue
			}
			if _, done := d.state.WantedMissingNotified[key]; done {
				continue
			}
			d.state.WantedMissingNotified[key] = now.Unix()
			d.dirty = true
			due[w.Name] = append(due[w.Name], ep)
		}
		d.mu.Unlock()
	}
	d.mu.Lock()
	for _, m := range []map[string]int64{d.state.WantedMissingSince, d.state.WantedMissingNotified} {
		for key := range m {
			if !current[key] {
				delete(m, key)
				d.dirty = true
			}
		}
	}
	d.mu.Unlock()
	for name, eps := range due {
		logf("wanted %q: %s still missing after %d days", name, formatEpisodeRanges(eps, wantedEpisodeListMax), days)
		d.notify("wanted_missing", map[string]any{
			"title": name, "episodes": formatEpisodeRanges(eps, wantedEpisodeListMax), "days": days,
		})
	}
}
