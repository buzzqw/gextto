package main

// wanted_calendar.go uses the air dates of the real episode list (TVmaze):
// a release of an episode that has not aired yet is not taken (it is a fake),
// the wanted page lists the coming episodes, and an iCalendar feed puts them in
// the operator's calendar app.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/ical"
	"github.com/buzzqw/gextto/internal/tvmaze"
)

// wantedAirMargin is how early a release may appear before its episode airs:
// the networks of other time zones air it a day apart, and some streaming
// services publish a few hours early. Anything earlier is not taken.
const wantedAirMargin = 24 * time.Hour

// wantedUpcomingDays is how far ahead the wanted page lists the coming
// episodes.
const wantedUpcomingDays = 14

// wantedCalendarKey is the settings key of the secret that opens the
// calendar feed to a calendar app, which cannot log in.
const wantedCalendarKey = "wanted-calendar-key"

// episodeAirTime is when an episode airs, from its timestamp or, without one,
// its date. ok is false when TVmaze gives neither.
func episodeAirTime(e tvmaze.Episode) (time.Time, bool) {
	if stamp := strings.TrimSpace(e.AirStamp); stamp != "" {
		if t, err := time.Parse(time.RFC3339, stamp); err == nil {
			return t, true
		}
	}
	if date := strings.TrimSpace(e.AirDate); date != "" {
		if t, err := time.Parse("2006-01-02", date); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// wantedAirTime is when an episode of a wanted series airs, when the real
// episode list knows it.
func (d *Daemon) wantedAirTime(w wantedEntry, season, episode int) (time.Time, bool) {
	if w.kind() == "movie" || season <= 0 || episode <= 0 || !d.metadataEpisodesEnabled() {
		return time.Time{}, false
	}
	for _, e := range d.wantedMetadataFor(w.Name).Episodes {
		if e.Season == season && e.Number == episode {
			return episodeAirTime(e)
		}
	}
	return time.Time{}, false
}

// wantedNotAiredYet reports whether an episode airs more than wantedAirMargin
// from now: a release of it is a fake and is not taken. Without an air date
// nothing is refused.
func (d *Daemon) wantedNotAiredYet(w wantedEntry, season, episode int, now time.Time) bool {
	air, ok := d.wantedAirTime(w, season, episode)
	return ok && air.Sub(now) > wantedAirMargin
}

// wantedUpcomingEpisode is one coming episode of a wanted series.
type wantedUpcomingEpisode struct {
	Title   string
	Season  int
	Episode int
	Name    string
	Air     time.Time
	ID      int
}

// wantedUpcoming lists the episodes of the wanted series (paused ones
// excluded) that air between from and to, ordered by air time.
func (d *Daemon) wantedUpcoming(from, to time.Time) []wantedUpcomingEpisode {
	if !d.metadataEpisodesEnabled() {
		return nil
	}
	var out []wantedUpcomingEpisode
	for _, w := range d.wantedList() {
		if w.Paused || w.kind() == "movie" {
			continue
		}
		for _, e := range d.wantedMetadataFor(w.Name).Episodes {
			if e.Season <= 0 || e.Number <= 0 || !seasonAllowed(w.Seasons, e.Season) {
				continue
			}
			air, ok := episodeAirTime(e)
			if !ok || air.Before(from) || air.After(to) {
				continue
			}
			out = append(out, wantedUpcomingEpisode{
				Title: strings.TrimSpace(w.Name), Season: e.Season, Episode: e.Number,
				Name: e.Name, Air: air, ID: e.ID,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Air.Equal(out[j].Air) {
			return out[i].Air.Before(out[j].Air)
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// wantedUpcomingFromView is wantedUpcoming over a page snapshot.
func wantedUpcomingFromView(view *wantedView, from, to time.Time) []wantedUpcomingEpisode {
	if !view.metaOn {
		return nil
	}
	var out []wantedUpcomingEpisode
	for _, w := range view.list {
		if w.Paused || w.kind() == "movie" {
			continue
		}
		for _, e := range view.meta[strings.TrimSpace(w.Name)].Episodes {
			if e.Season <= 0 || e.Number <= 0 || !seasonAllowed(w.Seasons, e.Season) {
				continue
			}
			air, ok := episodeAirTime(e)
			if !ok || air.Before(from) || air.After(to) {
				continue
			}
			out = append(out, wantedUpcomingEpisode{
				Title: strings.TrimSpace(w.Name), Season: e.Season, Episode: e.Number,
				Name: e.Name, Air: air, ID: e.ID,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Air.Equal(out[j].Air) {
			return out[i].Air.Before(out[j].Air)
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// uiWantedUpcomingHTML is the "Coming episodes" section of the wanted page:
// the next two weeks, with the link of the calendar feed. Without the real
// episode list it says how to turn it on.
func (d *Daemon) uiWantedUpcomingHTML(lang string) string {
	return d.uiWantedUpcomingHTMLFromView(d.wantedViewSnapshot(), lang)
}

// uiWantedUpcomingHTMLFromView is uiWantedUpcomingHTML with the titles and the
// metadata already read by the page snapshot.
func (d *Daemon) uiWantedUpcomingHTMLFromView(view *wantedView, lang string) string {
	tr := func(s string) string { return html.EscapeString(uiTr(lang, s)) }
	var b strings.Builder
	b.WriteString(`<details class="panel more mt-20 p-14" id="wanted-upcoming" open><summary>` + tr("Coming episodes") + `</summary>`)
	if !view.metaOn {
		b.WriteString(`<p class="muted">` + tr("Turn on the real episode list (Settings, Series and movies) to see the coming episodes and to keep releases of episodes not aired yet out.") + `</p></details>`)
		return b.String()
	}
	now := view.now
	coming := wantedUpcomingFromView(view, now.Add(-24*time.Hour), now.Add(wantedUpcomingDays*24*time.Hour))
	if len(coming) == 0 {
		b.WriteString(`<p class="muted">` + tr("No episode of the wanted series airs in the next two weeks.") + `</p>`)
	} else {
		b.WriteString(`<ul class="items upcoming">`)
		for _, e := range coming {
			label := fmt.Sprintf("S%02dE%02d", e.Season, e.Episode)
			b.WriteString(`<li><time datetime="` + e.Air.UTC().Format(time.RFC3339) + `">` + html.EscapeString(e.Air.Local().Format("2006-01-02 15:04")) + `</time> `)
			b.WriteString(`<b>` + html.EscapeString(e.Title) + `</b> <span class="chip">` + label + `</span>`)
			if e.Name != "" {
				b.WriteString(` <span class="muted">` + html.EscapeString(e.Name) + `</span>`)
			}
			b.WriteString(`</li>`)
		}
		b.WriteString(`</ul>`)
	}
	link := "/ui/wanted-calendar.ics?key=" + d.wantedCalendarSecret()
	b.WriteString(`<p class="hint">` + tr("Calendar app:") + ` <a href="` + html.EscapeString(link) + `" title="` + tr("Subscribe to this address in your calendar app to see the episodes of the wanted series; it works without logging in, so keep it private") + `">` + tr("subscribe to the episode calendar") + `</a></p>`)
	b.WriteString(`<form method="post" action="/ui/wanted-calendar-key"><button type="submit" class="sm" title="` + tr("Make a new calendar address: the old one stops working, so a link you shared by mistake is closed") + `">` + tr("New calendar address") + `</button></form>`)
	b.WriteString(`</details>`)
	return b.String()
}

// wantedCalendarSecret returns the calendar key, creating it the first time.
func (d *Daemon) wantedCalendarSecret() string {
	if d.opts.Settings == nil {
		return ""
	}
	if key := strings.TrimSpace(d.opts.Settings.Get(wantedCalendarKey, "")); len(key) >= 32 {
		return key
	}
	return d.newWantedCalendarSecret()
}

func (d *Daemon) newWantedCalendarSecret() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	key := hex.EncodeToString(raw)
	d.opts.Settings.Set(wantedCalendarKey, key)
	if err := d.opts.Settings.Save(); err != nil {
		logfError("cannot save the calendar address: %v", err)
	}
	return key
}

// handleUIWantedCalendarKey replaces the calendar key.
func (d *Daemon) handleUIWantedCalendarKey(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) || !d.uiSameOrigin(w, r) {
		return
	}
	d.newWantedCalendarSecret()
	http.Redirect(w, r, "/ui/wanted#wanted-upcoming", http.StatusSeeOther)
}

// handleUIWantedCalendar serves the episodes of the wanted series as an
// iCalendar feed: the last 30 days and the next 90. The calendar key opens it
// without a login; without the key the usual page login applies.
func (d *Daemon) handleUIWantedCalendar(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	given := strings.TrimSpace(r.URL.Query().Get("key"))
	stored := strings.TrimSpace(d.opts.Settings.Get(wantedCalendarKey, ""))
	if given == "" || stored == "" || subtle.ConstantTimeCompare([]byte(given), []byte(stored)) != 1 {
		if !d.uiAuthorized(w, r) {
			return
		}
	}
	now := time.Now()
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(wantedICS(d.wantedUpcoming(now.Add(-30*24*time.Hour), now.Add(90*24*time.Hour)), now)))
}

// wantedICS renders the episodes as an iCalendar (RFC 5545) document: one
// all-day event per episode, on its air date.
func wantedICS(episodes []wantedUpcomingEpisode, now time.Time) string {
	var b strings.Builder
	line := func(s string) { b.WriteString(icsFold(s)); b.WriteString("\r\n") }
	line("BEGIN:VCALENDAR")
	line("VERSION:2.0")
	line("PRODID:-//gx-torrent//wanted series//EN")
	line("CALSCALE:GREGORIAN")
	line("X-WR-CALNAME:gx-torrent")
	stamp := now.UTC().Format("20060102T150405Z")
	for _, e := range episodes {
		day := e.Air.Local()
		summary := fmt.Sprintf("%s S%02dE%02d", e.Title, e.Season, e.Episode)
		if e.Name != "" {
			summary += " - " + e.Name
		}
		uid := "gx-" + strconv.Itoa(e.ID)
		if e.ID == 0 {
			uid = "gx-" + strings.ReplaceAll(strings.ToLower(e.Title), " ", "-") + fmt.Sprintf("-s%02de%02d", e.Season, e.Episode)
		}
		line("BEGIN:VEVENT")
		line("UID:" + icsEscape(uid) + "@gx-torrent")
		line("DTSTAMP:" + stamp)
		line("DTSTART;VALUE=DATE:" + day.Format("20060102"))
		line("DTEND;VALUE=DATE:" + day.AddDate(0, 0, 1).Format("20060102"))
		line("SUMMARY:" + icsEscape(summary))
		line("TRANSP:TRANSPARENT")
		line("END:VEVENT")
	}
	line("END:VCALENDAR")
	return b.String()
}

// icsEscape escapes a TEXT value (RFC 5545 3.3.11). The implementation is
// shared with Gextto's calendar feed in internal/ical; a lone CR now becomes
// a \n escape there instead of being dropped here.
func icsEscape(s string) string {
	return ical.Escape(s)
}

// icsFold folds a content line at 75 octets without splitting a UTF-8
// character (RFC 5545 3.1); the caller terminates the line with CRLF.
func icsFold(s string) string {
	return ical.Fold(s)
}
