package main

// ui_settings.go is the standalone settings page: folders, network, protocols,
// queue/cache, bandwidth and scheduler, language and notifications.
//
// In standalone settings.json is authoritative (read at startup; see optStr in
// main.go). Folders, network and protocol changes apply from the next start;
// the queue limits live in the queue config (state.json) and apply at once,
// like the bandwidth and the scheduler.

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/bwschedule"
	"github.com/buzzqw/gextto/internal/gxcore/torrent"
	"github.com/buzzqw/gextto/internal/notify"
	"github.com/buzzqw/gextto/internal/queue"
	"github.com/buzzqw/gextto/internal/settings"
)

// handleUILang saves the interface language chosen from the sidebar picker of
// the main page (standalone). It writes the same setting as the settings page;
// the page is translated on every request from the store, so the redirect lands
// already in the new language.
func (d *Daemon) handleUILang(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) || !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()
	lang := strings.ToLower(strings.TrimSpace(r.FormValue("lang")))
	var err error
	if !validStandaloneLang(lang) {
		err = fmt.Errorf("unknown language: %q", r.FormValue("lang"))
	} else {
		d.opts.Settings.Set("lang", lang)
		err = d.opts.Settings.Save()
	}
	d.uiDone(w, r, "Language changed", err)
}

// uiSettingsPath is the standalone settings page.
const uiSettingsPath = "/ui/settings"

// handleUISettings renders the settings page (GET) and saves it (POST).
func (d *Daemon) handleUISettings(w http.ResponseWriter, r *http.Request) {
	if d.opts.Mode != ModeStandalone || d.opts.Settings == nil {
		http.NotFound(w, r)
		return
	}
	if !d.uiAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		msg := strings.TrimSpace(r.URL.Query().Get("msg"))
		d.renderSettings(w, r, msg, r.URL.Query().Get("ok") == "0")
		return
	}
	if !d.uiSameOrigin(w, r) {
		return
	}
	_ = r.ParseForm()

	store := d.opts.Settings

	// Cookies are validated first, so a bad value does not leave a half-applied
	// page (the store keeps unsaved changes in memory).
	if err := d.saveCookiesFromForm(r.FormValue("cookies")); err != nil {
		d.renderSettings(w, r, "Cookies: "+err.Error(), true)
		return
	}

	// Queue cache and limits (queue config, applied at once). A value equal to
	// the current one is left out of the patch.
	cfg, _, _ := d.config()
	patch := map[string]json.RawMessage{}
	putInt := func(key string, value int64) {
		raw, _ := json.Marshal(value)
		patch[key] = raw
	}
	if v, ok := parseFormKib(r.FormValue("speed-download")); ok && v != cfg.SpeedLimitDownload {
		putInt("speed_limit_download", v)
	}
	if v, ok := parseFormKib(r.FormValue("speed-upload")); ok && v != cfg.SpeedLimitUpload {
		putInt("speed_limit_upload", v)
	}
	if v := formInt(r, "active-downloads", int64(cfg.ActiveDownloads)); v > 0 && v != int64(cfg.ActiveDownloads) {
		putInt("active_downloads", v)
	}
	if v := formInt(r, "active-seeds", int64(cfg.ActiveSeeds)); v >= 0 && v != int64(cfg.ActiveSeeds) {
		putInt("active_seeds", v)
	}
	if v := formInt(r, "active-limit", int64(cfg.ActiveLimit)); v > 0 && v != int64(cfg.ActiveLimit) {
		putInt("active_limit", v)
	}
	if v := formInt(r, "active-metadata", int64(cfg.ActiveMetadata)); v >= 0 && v != int64(cfg.ActiveMetadata) {
		putInt("active_metadata", v)
	}
	if v := formInt(r, "max-conns-per-torrent", int64(cfg.MaxConnectionsPerTorrent)); v >= 0 && v != int64(cfg.MaxConnectionsPerTorrent) {
		putInt("max_connections_per_torrent", v)
	}
	if v := formBool(r, "prefer-local-peers"); v != cfg.PreferLocalPeers {
		raw, _ := json.Marshal(v)
		patch["prefer_local_peers"] = raw
	}
	if v := formBool(r, "conn-auto"); v != queue.BoolOn(cfg.ConnAuto) {
		raw, _ := json.Marshal(v)
		patch["conn_auto"] = raw
	}
	if v := formInt(r, "cache-mb", cfg.CacheMB); v != cfg.CacheMB {
		putInt("cache_mb", v)
	}
	if v := formInt(r, "min-free-mb", cfg.MinFree()>>20); v >= 0 && v != cfg.MinFree()>>20 {
		putInt("min_free_mb", v)
	}
	if v := formBool(r, "preallocate"); v != cfg.Preallocate {
		raw, _ := json.Marshal(v)
		patch["preallocate"] = raw
	}
	if v := formBool(r, "sequential"); v != cfg.Sequential {
		raw, _ := json.Marshal(v)
		patch["sequential"] = raw
	}
	if len(patch) > 0 {
		if _, err := d.setConfig(patch); err != nil {
			d.renderSettings(w, r, "The queue settings could not be applied: "+err.Error(), true)
			return
		}
		// Re-read the config: the upload limit below may have just changed.
		cfg, _, _ = d.config()
	}

	// Scheduler window (settings.json).
	enabled := formBool(r, "schedule-enabled")
	start := strings.TrimSpace(r.FormValue("schedule-start"))
	end := strings.TrimSpace(r.FormValue("schedule-end"))
	scheduleDL, dlSet := parseFormKib(r.FormValue("schedule-download"))
	scheduleUL, ulSet := parseFormKib(r.FormValue("schedule-upload"))
	if !dlSet {
		scheduleDL = int64FromSetting(store.Get(scheduleDLKey, "0"))
	}
	if !ulSet {
		scheduleUL = int64FromSetting(store.Get(scheduleULKey, "0"))
	}
	days := parseScheduleDayForm(r.Form["schedule-day"])
	// The day group carries a marker so a form posted without it (an older
	// client) keeps the stored days instead of clearing them.
	daysProvided := r.FormValue("schedule-days-form") == "1"
	if !daysProvided {
		days = scheduleDaysSet(store.Get(scheduleDaysKey, ""))
	}
	// The per-day table (one window and limits per weekday) supersedes the
	// single window; a form without it (an older client) keeps the old path.
	if r.FormValue("schedule-week-form") == "1" {
		week, errKey := parseScheduleWeekForm(r)
		if errKey == "" && enabled && !week.AnyOn() {
			errKey = "Select at least one day for the scheduler window."
		}
		if errKey != "" {
			d.renderSettings(w, r, errKey, true)
			return
		}
		store.Set(scheduleEnabledKey, strconv.FormatBool(enabled))
		store.Set(scheduleWeekKey, week.String())
		scheduleUL = 0
		for _, day := range week {
			if day.On && day.Upload > scheduleUL {
				scheduleUL = day.Upload
			}
		}
	} else {
		if errKey := saveScheduleSingleWindow(store, enabled, start, end, scheduleDL, scheduleUL, days, daysProvided); errKey != "" {
			d.renderSettings(w, r, errKey, true)
			return
		}
	}

	// Automatic speed (settings.json, applied at once): the controller moves
	// both directions, so no positive upload ceiling is required. A manual
	// limit, when present, is only a ceiling.
	autoEnabled := formBool(r, "autospeed-enabled")
	autoTarget := strings.TrimSpace(r.FormValue("autospeed-target"))
	autoMin := formInt(r, "autospeed-min", autoSpeedDefaultMinKiB)
	if autoMin < 1 {
		autoMin = autoSpeedDefaultMinKiB
	}
	autoLineDown := max(formInt(r, "autospeed-line-down", 0), 0)
	autoLineUp := max(formInt(r, "autospeed-line-up", 0), 0)
	store.Set(autospeedEnabledKey, strconv.FormatBool(autoEnabled))
	store.Set(autospeedTargetKey, autoTarget)
	store.Set(autospeedMinKey, strconv.FormatInt(autoMin, 10))
	store.Set(autospeedLineDownKey, strconv.FormatInt(autoLineDown, 10))
	store.Set(autospeedLineUpKey, strconv.FormatInt(autoLineUp, 10))
	d.wakeAutoSpeed()

	// Global seeding limits (settings.json, enforced by the queue tick). The
	// per-torrent limits set through the API always win.
	store.Set(maxRatioEnabledKey, strconv.FormatBool(formBool(r, "max-ratio-enabled")))
	if v, ok := parseFiniteFloat(r.FormValue("max-ratio")); ok && v >= 0 {
		store.Set(maxRatioKey, strconv.FormatFloat(v, 'f', -1, 64))
	}
	act := "0"
	if formBool(r, "max-ratio-remove") {
		act = "1"
	}
	store.Set(maxRatioActKey, act)
	store.Set(maxSeedingTimeEnabledKey, strconv.FormatBool(formBool(r, "max-seeding-time-enabled")))
	// Global autoTMM default (off unless enabled): new torrents follow their
	// category's save path.
	store.Set(autoTMMEnabledKey, strconv.FormatBool(formBool(r, "auto-tmm-enabled")))
	// Completion actions: move the finished data and/or run a program.
	store.Set(postProcessMoveCategoryKey, strconv.FormatBool(formBool(r, "postprocess-move-category")))
	// Verify a finished download once before seeding it.
	store.Set(recheckOnCompleteKey, strconv.FormatBool(formBool(r, "recheck-on-complete")))
	store.Set(payloadCheckKey, strconv.FormatBool(formBool(r, "payload-check")))
	if r.FormValue("metadata-form") == "1" {
		store.Set(metadataEpisodesKey, strconv.FormatBool(formBool(r, "metadata-episodes")))
		store.Set(wantedExcludeCinemaKey, strconv.FormatBool(formBool(r, wantedExcludeCinemaKey)))
		if hours := formInt(r, wantedDeadHoursKey, wantedDeadHoursDefault); hours >= 0 && hours <= 720 {
			store.Set(wantedDeadHoursKey, strconv.FormatInt(hours, 10))
		}
		if days := formInt(r, wantedMissingDaysKey, wantedMissingDaysDefault); days >= 0 && days <= 365 {
			store.Set(wantedMissingDaysKey, strconv.FormatInt(days, 10))
		}
	}
	if layout, ok := torrent.ParseContentLayout(r.FormValue("content-layout")); ok {
		store.Set(contentLayoutKey, layout)
	}
	// Alternative web interface (VueTorrent) at the root address.
	store.Set(altWebUISettingKey, strconv.FormatBool(formBool(r, "webui-alternative")))
	if v, err := strconv.Atoi(strings.TrimSpace(r.FormValue("max-seeding-time"))); err == nil && v >= 0 {
		store.Set(maxSeedingTimeKey, strconv.Itoa(v))
	}
	store.Set(maxInactiveSeedingTimeEnabledKey, strconv.FormatBool(formBool(r, "max-inactive-seeding-time-enabled")))
	// All three limits together instead of the first one that fires.
	store.Set(shareLimitsAllKey, strconv.FormatBool(formBool(r, "share-limits-all")))
	if v, err := strconv.Atoi(strings.TrimSpace(r.FormValue("max-inactive-seeding-time"))); err == nil && v >= 0 {
		store.Set(maxInactiveSeedingTimeKey, strconv.Itoa(v))
	}

	// Alternative limits and the manual toggle (settings.json, applied at once).
	altDL, altUL, _ := d.altSpeedSettings()
	if v, ok := parseFormKib(r.FormValue("alt-speed-download")); ok && v != altDL {
		store.Set(altSpeedDLKey, strconv.FormatInt(v, 10))
	}
	if v, ok := parseFormKib(r.FormValue("alt-speed-upload")); ok && v != altUL {
		store.Set(altSpeedULKey, strconv.FormatInt(v, 10))
	}
	// Only touch the toggle when the form carries it, so an older client that
	// does not post the checkbox does not clear the mode set from the API.
	if r.Form.Has("alt-speed-limits-on") {
		store.Set(altSpeedEnabledKey, strconv.FormatBool(formBool(r, "alt-speed-limits-on")))
	}
	store.Set(limitLANPeersKey, strconv.FormatBool(formBool(r, limitLANPeersKey)))
	store.Set(seedingOutgoingKey, strconv.FormatBool(formBool(r, seedingOutgoingKey)))
	if share, err := strconv.Atoi(strings.TrimSpace(r.FormValue(uploadTradingShareKey))); err == nil && share >= 0 && share <= 99 {
		store.Set(uploadTradingShareKey, strconv.Itoa(share))
	}
	// Peer sources and clients: applied live by the speed-limit tick.
	store.Set(clientFilterKey, strconv.FormatBool(formBool(r, clientFilterKey)))
	store.Set(clientFilterListKey, strings.Join(splitRuleList(r.FormValue(clientFilterListKey)), "\n"))
	store.Set(bannedIPsKey, strings.Join(splitRuleList(r.FormValue(bannedIPsKey)), "\n"))
	store.Set(trackerListKey, strconv.FormatBool(formBool(r, trackerListKey)))
	store.Set(trackerListURLKey, strings.TrimSpace(r.FormValue(trackerListURLKey)))
	store.Set(peerCountryKey, strconv.FormatBool(formBool(r, peerCountryKey)))
	store.Set(geoIPFileKey, strings.TrimSpace(r.FormValue(geoIPFileKey)))

	// Folders, network, protocols, language and notifications (settings.json,
	// read at the next start).
	for _, key := range []string{
		"download-dir", "temp-dir", "listen", "peer-ports", "listen-interface",
		"outgoing-interface", "proxy", "token", qbitAPIKey, qbitVersionKey, "ipfilter", "dht-bootstrap",
		"watch-folders", "export-dir", "export-dir-fin",
		postProcessMoveKey, postProcessRunKey,
		"notify-url", "lang", notifyWebhookTokenKey, notifyWebhookUserKey,
		notifyTelegramTokenKey, notifyTelegramChatKey, notifyEmailSMTPKey,
		notifyEmailFromKey, notifyEmailToKey,
		notifyDiscordURLKey, notifySlackURLKey, notifyGotifyURLKey,
		notifyGotifyTokenKey, notifyNtfyURLKey, notifyNtfyTopicKey,
		notifyNtfyTokenKey, notifyPushoverTokenKey, notifyPushoverUserKey,
		notifyAppriseURLKey, notifyAppriseKeyKey, notifyScriptKey,
		notifyScriptArgsKey,
	} {
		store.Set(key, strings.TrimSpace(r.FormValue(key)))
	}
	encryption := int(formInt(r, "encryption", 1))
	if encryption < 0 || encryption > 2 {
		encryption = 1
	}
	store.Set("encryption", strconv.Itoa(encryption))
	// Notifications: the password is kept as typed (it may hold spaces).
	store.Set(notifyEmailPasswordKey, r.FormValue(notifyEmailPasswordKey))
	format := strings.TrimSpace(r.FormValue(notifyFormatKey))
	if !slices.Contains(notify.Formats, format) {
		format = "json"
	}
	store.Set(notifyFormatKey, format)
	for _, key := range []string{notifyOnCompleteKey, notifyOnFeedMatchKey, notifyOnFeedErrorKey,
		notifyOnWantedAddedKey, notifyOnWantedUpgradedKey, notifyOnWantedDeadKey, notifyOnWantedMissingKey} {
		store.Set(key, strconv.FormatBool(formBool(r, key)))
	}
	store.Set("ipfilter-trackers", strconv.FormatBool(formBool(r, "ipfilter-trackers")))
	if hours := formInt(r, ipFilterRefreshKey, ipFilterDefaultRefreshHours); hours >= 0 && hours <= 24*30 {
		store.Set(ipFilterRefreshKey, strconv.FormatInt(hours, 10))
	}
	store.Set("dht-read-only", strconv.FormatBool(formBool(r, "dht-read-only")))
	store.Set("web-sources-allow-private", strconv.FormatBool(formBool(r, "web-sources-allow-private")))
	store.Set("anonymous-mode", strconv.FormatBool(formBool(r, "anonymous-mode")))
	store.Set(clientIdentityKey, normalizeClientIdentity(r.FormValue(clientIdentityKey)))
	store.Set(clientIdentityVersionKey, validClientIdentityVersion(r.FormValue(clientIdentityVersionKey)))
	// DLNA media server (settings.json, applied by the DLNA loop).
	store.Set(dlnaEnabledKey, strconv.FormatBool(formBool(r, "dlna-enabled")))
	store.Set(dlnaListenKey, strings.TrimSpace(r.FormValue("dlna-listen")))
	store.Set(dlnaNameKey, strings.TrimSpace(r.FormValue("dlna-name")))
	store.Set(dlnaFoldersKey, strings.Join(dlnaSplitList(r.FormValue("dlna-folders")), ";"))
	store.Set(updateCheckKey, strconv.FormatBool(formBool(r, updateCheckKey)))
	if hours, err := strconv.Atoi(strings.TrimSpace(r.FormValue(updateHoursKey))); err == nil && hours >= 1 && hours <= updateMaxHours {
		store.Set(updateHoursKey, strconv.Itoa(hours))
	}
	for _, toggle := range []string{"dht", "pex", "utp", "holepunch", "lsd", "upnp", "natpmp"} {
		store.Set("no-"+toggle, strconv.FormatBool(!formBool(r, toggle)))
	}
	store.Set("announce-all-in-tier", strconv.FormatBool(formBool(r, "announce-all-in-tier")))
	if err := store.Save(); err != nil {
		d.renderSettings(w, r, "Cannot save the settings: "+err.Error(), true)
		return
	}
	d.applyScheduleNow()
	d.applyManualBans()
	http.Redirect(w, r, uiSettingsPath+"?msg="+url.QueryEscape("Settings saved")+"&ok=1", http.StatusSeeOther)
}

// saveScheduleSingleWindow stores the older single-window scheduler form (one
// window and one pair of limits on the selected days). It returns a catalog
// key when the form is invalid.
func saveScheduleSingleWindow(store *settings.Store, enabled bool, start, end string, scheduleDL, scheduleUL int64, days [7]bool, daysProvided bool) string {
	if enabled {
		startMinute, okStart := parseClock(start)
		endMinute, okEnd := parseClock(end)
		if !okStart || !okEnd {
			return "The scheduler window must be two times in HH:MM."
		}
		if startMinute == endMinute {
			return "The scheduler start and end must differ."
		}
		if scheduleDaysSelected(days) == 0 {
			return "Select at least one day for the scheduler window."
		}
	}
	store.Set(scheduleEnabledKey, strconv.FormatBool(enabled))
	store.Set(scheduleStartKey, start)
	store.Set(scheduleEndKey, end)
	store.Set(scheduleDLKey, strconv.FormatInt(scheduleDL, 10))
	store.Set(scheduleULKey, strconv.FormatInt(scheduleUL, 10))
	if daysProvided {
		store.Set(scheduleDaysKey, formatScheduleDays(days))
	}
	// A single-window form replaces any per-day schedule.
	store.Set(scheduleWeekKey, "")
	return ""
}

// parseScheduleWeekForm reads the per-day scheduler table: for every weekday
// "schedule-<day>-on", "-start", "-end", "-dl" and "-ul" (day = sun…sat). A
// day that is on needs two different HH:MM times; blank limits mean 0
// (unlimited). The error is a catalog key.
func parseScheduleWeekForm(r *http.Request) (bwschedule.Week, string) {
	var week bwschedule.Week
	for n := range week {
		prefix := "schedule-" + bwschedule.DayName(time.Weekday(n)) + "-"
		// One choice per day. The older form used an "on" checkbox; keep reading
		// it so a page loaded before the change still saves.
		mode := strings.ToLower(strings.TrimSpace(r.FormValue(prefix + "mode")))
		switch {
		case mode == "off" || mode == "limit" || mode == "auto":
		case formBool(r, prefix+"on"):
			mode = "limit"
		default:
			mode = "off"
		}
		on := mode == "limit" || mode == "auto"
		start, okStart := parseClock(r.FormValue(prefix + "start"))
		end, okEnd := parseClock(r.FormValue(prefix + "end"))
		if on && (!okStart || !okEnd) {
			return week, "The scheduler window must be two times in HH:MM."
		}
		if on && start == end {
			return week, "The scheduler start and end must differ."
		}
		// "Auto": the window has no cap, the auto-speed measures the line there.
		if mode == "auto" {
			week[n] = bwschedule.Day{On: true, Start: start, End: end, Download: bwschedule.AutoLimit, Upload: bwschedule.AutoLimit}
			continue
		}
		day := bwschedule.Day{On: on, Start: start, End: end}
		day.Download, _ = parseFormKib(r.FormValue(prefix + "dl"))
		day.Upload, _ = parseFormKib(r.FormValue(prefix + "ul"))
		week[n] = day
	}
	return week, ""
}

// scheduleWeekRows renders the per-day scheduler table body, Monday first.
// The day names and column headers are catalog strings, translated with the
// page; every input is named by its row header plus its column header.
func scheduleWeekRows(lang string, week bwschedule.Week) string {
	tr := func(phrase string, args ...any) string { return uiTr(lang, phrase, args...) }
	names := map[time.Weekday]string{time.Monday: tr("Mon"), time.Tuesday: tr("Tue"), time.Wednesday: tr("Wed"),
		time.Thursday: tr("Thu"), time.Friday: tr("Fri"), time.Saturday: tr("Sat"), time.Sunday: tr("Sun")}
	var b strings.Builder
	for _, weekday := range bwschedule.MondayFirst {
		day := week[weekday]
		key := bwschedule.DayName(weekday)
		prefix := "schedule-" + key + "-"
		row := "sched-row-" + key
		mode := "off"
		if day.Auto() {
			mode = "auto"
		} else if day.On {
			mode = "limit"
		}
		selected := func(value string) string {
			if value == mode {
				return " selected"
			}
			return ""
		}
		// The two numbers only matter for a "Limit" day; elsewhere they are out
		// of the way (and stored as the AutoLimit sentinel for "Auto").
		disabled, dl, ul := "", day.Download, day.Upload
		if mode != "limit" {
			disabled, dl, ul = " disabled", 0, 0
		}
		fmt.Fprintf(&b, `<tr><th scope="row" id="%s">%s</th>`, row, names[weekday])
		fmt.Fprintf(&b, `<td><select name="%smode" aria-labelledby="%s sched-col-mode" title="%s"><option value="off"%s>%s</option><option value="limit"%s>%s</option><option value="auto"%s>%s</option></select></td>`, prefix, row,
			tr("Mode of the day: Off (no window), Limit (your values) or Auto (no cap, the auto-speed measures the line)"),
			selected("off"), tr("Off"), selected("limit"), tr("Limit"), selected("auto"), tr("Auto"))
		fmt.Fprintf(&b, `<td><input type="time" name="%sstart" value="%s" aria-labelledby="%s sched-col-start" title="%s"></td>`, prefix, bwschedule.FormatClock(day.Start), row, tr("Start time of the scheduled bandwidth window (HH:MM)"))
		fmt.Fprintf(&b, `<td><input type="time" name="%send" value="%s" aria-labelledby="%s sched-col-end" title="%s"></td>`, prefix, bwschedule.FormatClock(day.End), row, tr("End time of the scheduled bandwidth window (HH:MM)"))
		fmt.Fprintf(&b, `<td><input type="number" min="0" name="%sdl" value="%d"%s aria-labelledby="%s sched-col-dl" title="%s"></td>`, prefix, dl, disabled, row, tr("Download speed limit during scheduled window in KiB/s"))
		fmt.Fprintf(&b, `<td><input type="number" min="0" name="%sul" value="%d"%s aria-labelledby="%s sched-col-ul" title="%s"></td></tr>`, prefix, ul, disabled, row, tr("Upload speed limit during scheduled window in KiB/s"))
	}
	return b.String()
}

// parseScheduleDayForm reads the day checkboxes (weekday numbers, 0=Sunday) into
// a per-weekday set.
func parseScheduleDayForm(values []string) [7]bool {
	var days [7]bool
	for _, value := range values {
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n >= 0 && n <= 6 {
			days[n] = true
		}
	}
	return days
}

// parseFormKib reads a non-negative KiB/s value; ok is false when the field is
// blank or invalid (the caller then keeps the current value).
func parseFormKib(raw string) (value int64, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed < 0 {
		return 0, false
	}
	return parsed, true
}

// applyScheduleNow pushes the effective limits (scheduled or global) onto the
// running session, so a change on the settings page takes effect at once.
func (d *Daemon) applyScheduleNow() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.applyEffectiveSpeedLimitsLocked(time.Now())
}

// encryptionOptions renders the encryption select, marking the current value.
func encryptionOptions(lang, selected string) string {
	selected = strings.TrimSpace(selected)
	var b strings.Builder
	for _, option := range []struct{ value, label string }{
		{"0", "Disabled (0)"},
		{"1", "Enabled (1)"},
		{"2", "Forced (2)"},
	} {
		mark := ""
		if option.value == selected {
			mark = " selected"
		}
		b.WriteString(`<option value="` + option.value + `"` + mark + `>` + html.EscapeString(uiTr(lang, option.label)) + `</option>`)
	}
	return b.String()
}

// contentLayoutOptions renders the default content layout select.
func contentLayoutOptions(lang, selected string) string {
	var b strings.Builder
	for _, option := range []struct{ value, label string }{
		{torrent.ContentLayoutOriginal, "Original"},
		{torrent.ContentLayoutSubfolder, "Create subfolder"},
		{torrent.ContentLayoutNoSubfolder, "Don't create subfolder"},
	} {
		mark := ""
		if option.value == selected {
			mark = " selected"
		}
		b.WriteString(`<option value="` + option.value + `"` + mark + `>` + html.EscapeString(uiTr(lang, option.label)) + `</option>`)
	}
	return b.String()
}

// languageOptions renders the UI language select with the endonyms.
func languageOptions(lang, selected string) string {
	selected = strings.ToLower(strings.TrimSpace(selected))
	var b strings.Builder
	for _, item := range uiLanguageNames {
		mark := ""
		if item.Code == selected || (selected == "" && item.Code == "en") {
			mark = " selected"
		}
		b.WriteString(`<option value="` + item.Code + `"` + mark + `>` + html.EscapeString(item.Name) + `</option>`)
	}
	return b.String()
}

// categoryRows renders the category manager table: one row per category, with
// its save path editable in place and a remove button. The page creates the
// category automatically when a torrent is assigned a new name; this table is
// where the path that automatic torrent management moves to is set.
func (d *Daemon) categoryRows(lang string) string {
	categories := d.categoriesSnapshot()
	names := make([]string, 0, len(categories))
	for name := range categories {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return `<tr><td colspan="3" class="muted">` + uiTr(lang, "No categories yet. Add one below: torrents can then be assigned to it and moved to its folder.") + `</td></tr>`
	}
	var b strings.Builder
	for _, name := range names {
		escaped := html.EscapeString(name)
		fmt.Fprintf(&b, `<tr><td><strong>%s</strong></td><td>`+
			`<form method="post" action="/ui/category-manage" class="cat-edit">`+
			`<input type="hidden" name="op" value="edit"><input type="hidden" name="name" value="%s">`+
			`<input type="text" name="savepath" value="%s" placeholder="download folder" autocomplete="off" aria-label="`+html.EscapeString(uiTr(lang, "Save path of %s", name))+`" title="`+uiTr(lang, "Folder where the torrents of this category are saved (empty = the main download folder)")+`">`+
			`<button type="submit" class="sm" title="`+uiTr(lang, "Save the save path of this category")+`">`+uiTr(lang, "Save")+`</button>`+
			`</form></td><td>`+
			`<form method="post" action="/ui/category-manage" data-confirm="`+uiTr(lang, "Remove this category? Its torrents keep their files and lose the category.")+`">`+
			`<input type="hidden" name="op" value="remove"><input type="hidden" name="name" value="%s">`+
			`<button type="submit" class="sm danger" title="`+uiTr(lang, "Remove this category; its torrents keep their files and lose the category")+`">`+uiTr(lang, "Remove")+`</button>`+
			`</form></td></tr>`, escaped, escaped, html.EscapeString(categories[name]), escaped, escaped)
	}
	return b.String()
}

// renderSettings writes the settings page, localized like the daemon page.
func (d *Daemon) renderSettings(w http.ResponseWriter, r *http.Request, errKey string, isError bool) {
	cfg, _, _ := d.config()
	store := d.opts.Settings
	lang := d.uiLang(r)
	data := map[string]any{}
	// The values are HTML (fragments, escaped text, attributes): repl keeps
	// what the builder produced and lets the template place it.
	repl := func(key string, value any) {
		if text, ok := value.(string); ok {
			data[key] = template.HTML(text)
			return
		}
		data[key] = value
	}
	checkedIf := func(cond bool) template.HTMLAttr {
		if cond {
			return " checked"
		}
		return ""
	}
	boolSetting := func(key string) bool {
		return strings.EqualFold(strings.TrimSpace(store.Get(key, "")), "true")
	}
	// A protocol is enabled unless its "no-<x>" flag is set.
	featureOn := func(key string) bool { return !boolSetting("no-" + key) }
	get := func(key string) string { return html.EscapeString(store.Get(key, "")) }

	repl("SPEED_DL", strconv.FormatInt(cfg.SpeedLimitDownload, 10))
	repl("SPEED_UL", strconv.FormatInt(cfg.SpeedLimitUpload, 10))
	altDL, altUL, altManual := d.altSpeedSettings()
	repl("ALT_SPEED_DL", strconv.FormatInt(altDL, 10))
	repl("ALT_SPEED_UL", strconv.FormatInt(altUL, 10))
	repl("ALT_SPEED_ON", checkedIf(altManual))
	repl("LIMIT_LAN_PEERS", checkedIf(d.limitLANPeers()))
	repl("SEEDING_OUTGOING_ON", checkedIf(d.seedingOutgoing()))
	repl("UPLOAD_TRADING_SHARE", strconv.Itoa(d.uploadTradingShare()))
	repl("CLIENT_FILTER_ON", checkedIf(d.clientFilterEnabled()))
	repl("CLIENT_FILTER_LIST", html.EscapeString(strings.Join(d.clientFilterList(), "\n")))
	repl("TRACKER_LIST_ON", checkedIf(d.trackerListEnabled()))
	repl("TRACKER_LIST_URL", html.EscapeString(d.trackerListAddress()))
	repl("PEER_COUNTRY_ON", checkedIf(d.peerCountryEnabled()))
	repl("GEOIP_FILE", html.EscapeString(d.geoIPFile()))
	repl("PEER_POLICY_STATUS", d.peerPolicyStatus(lang))
	repl("SCHED_ENABLED", checkedIf(boolSetting(scheduleEnabledKey)))
	week, ok := d.scheduleWeek()
	if !ok {
		// Nothing usable saved yet: a night window, every day off, as a start.
		week = bwschedule.Uniform([7]bool{}, 1*60, 8*60, 0, 0)
	}
	repl("SCHED_WEEK_ROWS", scheduleWeekRows(lang, week))
	repl("AUTOSPEED_ENABLED", checkedIf(boolSetting(autospeedEnabledKey)))
	repl("AUTOSPEED_TARGET", get(autospeedTargetKey))
	autoSpeedMin := int64FromSetting(store.Get(autospeedMinKey, strconv.Itoa(autoSpeedDefaultMinKiB)))
	if autoSpeedMin < 1 {
		autoSpeedMin = autoSpeedDefaultMinKiB
	}
	repl("AUTOSPEED_MIN", strconv.FormatInt(autoSpeedMin, 10))
	autoLineDown := max(int64FromSetting(store.Get(autospeedLineDownKey, "0")), 0)
	autoLineUp := max(int64FromSetting(store.Get(autospeedLineUpKey, "0")), 0)
	repl("AUTOSPEED_LINE_DOWN", strconv.FormatInt(autoLineDown, 10))
	repl("AUTOSPEED_LINE_UP", strconv.FormatInt(autoLineUp, 10))
	repl("AUTOSPEED_STATUS", html.EscapeString(d.autoSpeedStatus(time.Now())))

	repl("DOWNLOAD_DIR", get("download-dir"))
	// The same value is proposed in the DLNA library-folders field; a distinct
	// placeholder is needed because repl replaces only the first occurrence.
	repl("DLNA_DOWNLOAD_DIR", get("download-dir"))
	if strings.TrimSpace(store.Get("download-dir", "")) == "" {
		repl("DOWNLOAD_DIR_DISABLED", template.HTMLAttr(" disabled"))
	} else {
		repl("DOWNLOAD_DIR_DISABLED", template.HTMLAttr(""))
	}
	repl("TEMP_DIR", get("temp-dir"))
	repl("EXPORT_DIR", get("export-dir"))
	repl("EXPORT_FIN_DIR", get("export-dir-fin"))
	repl("METADATA_EPISODES_ON", checkedIf(d.metadataEpisodesEnabled()))
	repl("WANTED_EXCLUDE_CINEMA_ON", checkedIf(d.wantedExcludeCinema()))
	repl("WANTED_DEAD_HOURS", strconv.Itoa(d.wantedDeadHours()))
	repl("WANTED_MISSING_DAYS", strconv.Itoa(d.wantedMissingDays()))
	repl("POSTPROCESS_MOVE", get(postProcessMoveKey))
	repl("POSTPROCESS_MOVE_CATEGORY", checkedIf(boolSetting(postProcessMoveCategoryKey)))
	repl("POSTPROCESS_RUN", get(postProcessRunKey))
	repl("AUTO_TMM_ON", checkedIf(boolSetting(autoTMMEnabledKey)))
	repl("MAX_RATIO_ON", checkedIf(boolSetting(maxRatioEnabledKey)))
	repl("MAX_RATIO", strconv.FormatFloat(d.settingFloat(maxRatioKey, -1), 'f', -1, 64))
	repl("MAX_RATIO_REMOVE", checkedIf(d.settingInt(maxRatioActKey, 0) == 1))
	repl("MAX_TIME_ON", checkedIf(boolSetting(maxSeedingTimeEnabledKey)))
	repl("MAX_TIME", strconv.Itoa(d.settingInt(maxSeedingTimeKey, -1)))
	repl("MAX_IDLE_ON", checkedIf(boolSetting(maxInactiveSeedingTimeEnabledKey)))
	repl("MAX_IDLE", strconv.Itoa(d.settingInt(maxInactiveSeedingTimeKey, -1)))
	repl("SHARE_LIMITS_ALL", checkedIf(boolSetting(shareLimitsAllKey)))
	repl("CLIENT_IDENTITY_OPTIONS", clientIdentityOptions(store.Get(clientIdentityKey, defaultClientIdentity)))
	repl("CLIENT_IDENTITY_VERSION", html.EscapeString(clientIdentityVersion(store.Get(clientIdentityVersionKey, ""))))
	repl("WATCH_FOLDERS", get("watch-folders"))
	repl("CATEGORIES_ROWS", d.categoryRows(lang))
	repl("QUALITY_PROFILE_ROWS", d.qualityProfileRows(lang))
	repl("COOKIES", html.EscapeString(d.cookiesPretty()))
	repl("ALT_WEBUI_ON", checkedIf(d.altWebUIEnabled()))
	altVersion := d.altWebUIVersion()
	if altVersion == "" {
		altVersion = uiTr(lang, "not installed")
	}
	repl("ALT_WEBUI_VERSION", html.EscapeString(altVersion))
	logoutForm := ""
	if d.loginEnabled() {
		logoutForm = `<button type="submit" formaction="/ui/logout" formmethod="post" class="secondary sm" title="` + uiTr(lang, "Sign out of the web interface") + `">` + uiTr(lang, "Sign out") + `</button>`
	}
	repl("LOGOUT_FORM", logoutForm)
	repl("LISTEN", get("listen"))
	repl("PEER_PORTS", get("peer-ports"))
	repl("LISTEN_IFACE", get("listen-interface"))
	repl("OUT_IFACE", get("outgoing-interface"))
	repl("PROXY", get("proxy"))
	repl("TOKEN", get("token"))
	repl("QBIT_API_KEY", get(qbitAPIKey))
	repl("QBIT_VERSION", get(qbitVersionKey))
	repl("IPFILTER", get("ipfilter"))
	repl("BANNED_IPS", html.EscapeString(strings.Join(d.bannedIPs(), "\n")))
	repl("IPFILTER_REFRESH", strconv.Itoa(int(d.ipFilterRefreshEvery()/time.Hour)))
	repl("IPFILTER_STATUS", d.ipFilterStatusHTML(lang))
	repl("OPT_STATUS", d.optimizationStatusHTML(lang))
	repl("IPFILTER_TRACKERS", checkedIf(!strings.EqualFold(strings.TrimSpace(store.Get("ipfilter-trackers", "false")), "false")))
	repl("ENC_OPTIONS", encryptionOptions(lang, store.Get("encryption", "1")))
	repl("LAYOUT_OPTIONS", contentLayoutOptions(lang, d.defaultContentLayout()))
	repl("DHT_BOOTSTRAP", get("dht-bootstrap"))
	repl("DHT_ON", checkedIf(featureOn("dht")))
	repl("PEX_ON", checkedIf(featureOn("pex")))
	repl("UTP_ON", checkedIf(featureOn("utp")))
	repl("HOLEPUNCH_ON", checkedIf(featureOn("holepunch")))
	repl("LSD_ON", checkedIf(featureOn("lsd")))
	repl("UPNP_ON", checkedIf(featureOn("upnp")))
	repl("NATPMP_ON", checkedIf(featureOn("natpmp")))
	repl("ANNOUNCE_ALL_TIER", checkedIf(d.settingBool("announce-all-in-tier", true)))
	repl("DHT_READONLY", checkedIf(boolSetting("dht-read-only")))
	repl("ANONYMOUS_ON", checkedIf(boolSetting("anonymous-mode")))
	repl("WEB_PRIVATE", checkedIf(boolSetting("web-sources-allow-private")))

	repl("ACTIVE_DL", strconv.Itoa(cfg.ActiveDownloads))
	repl("ACTIVE_META", strconv.Itoa(cfg.ActiveMetadata))
	repl("ACTIVE_SEEDS", strconv.Itoa(cfg.ActiveSeeds))
	repl("MIN_FREE_MB", strconv.FormatInt(cfg.MinFree()>>20, 10))
	repl("ACTIVE_LIMIT", strconv.Itoa(cfg.ActiveLimit))
	repl("MAX_CONNS_TORRENT", strconv.Itoa(cfg.MaxConnectionsPerTorrent))
	repl("CONN_AUTO", checkedIf(queue.BoolOn(cfg.ConnAuto)))
	repl("PREFER_LOCAL", checkedIf(cfg.PreferLocalPeers))
	cacheMB := cfg.CacheMB
	if cacheMB < 0 {
		cacheMB = 0
	}
	repl("CACHE_MB", strconv.FormatInt(cacheMB, 10))
	repl("PREALLOCATE", checkedIf(cfg.Preallocate))
	repl("SEQUENTIAL", checkedIf(cfg.Sequential))
	repl("RECHECK_ON_COMPLETE", checkedIf(boolSetting(recheckOnCompleteKey)))
	// The pre-download check is on unless it was turned off.
	repl("PAYLOAD_CHECK", checkedIf(d.settingBool(payloadCheckKey, true)))
	repl("DLNA_ENABLED", checkedIf(boolSetting(dlnaEnabledKey)))
	repl("DLNA_LISTEN", get(dlnaListenKey))
	repl("DLNA_NAME", get(dlnaNameKey))
	// One folder per line in the textarea; stored ";"-separated.
	repl("DLNA_FOLDERS", html.EscapeString(strings.Join(dlnaSplitList(store.Get(dlnaFoldersKey, "")), "\n")))
	dlnaStatus := uiTr(lang, "Media server off.")
	if base := d.dlnaStatusURL(); base != "" {
		dlnaStatus = uiTr(lang, "Media server running at %s", "<code>"+html.EscapeString(base)+"</code>")
	}
	repl("DLNA_STATUS", dlnaStatus)

	repl("UPDATE_CHECK", checkedIf(d.updateCheckEnabled()))
	repl("UPDATE_HOURS", strconv.Itoa(d.updateHours()))
	repl("UPDATE_STATUS", d.updateSectionHTML(lang))
	repl("UPDATE_NOTES", d.updateNotesDialogHTML(lang))

	repl("LANG_OPTIONS", languageOptions(lang, store.Get("lang", "")))
	repl("NOTIFY_URL", get("notify-url"))
	repl("NOTIFY_TG_TOKEN", get(notifyTelegramTokenKey))
	repl("NOTIFY_TG_CHAT", get(notifyTelegramChatKey))
	repl("NOTIFY_WH_TOKEN", get(notifyWebhookTokenKey))
	repl("NOTIFY_WH_USER", get(notifyWebhookUserKey))
	repl("NOTIFY_SMTP", get(notifyEmailSMTPKey))
	repl("NOTIFY_FROM", get(notifyEmailFromKey))
	repl("NOTIFY_TO", get(notifyEmailToKey))
	repl("NOTIFY_PASSWORD", get(notifyEmailPasswordKey))
	repl("NOTIFY_DISCORD_URL", get(notifyDiscordURLKey))
	repl("NOTIFY_SLACK_URL", get(notifySlackURLKey))
	repl("NOTIFY_GOTIFY_URL", get(notifyGotifyURLKey))
	repl("NOTIFY_GOTIFY_TOKEN", get(notifyGotifyTokenKey))
	repl("NOTIFY_NTFY_URL", get(notifyNtfyURLKey))
	repl("NOTIFY_NTFY_TOPIC", get(notifyNtfyTopicKey))
	repl("NOTIFY_NTFY_TOKEN", get(notifyNtfyTokenKey))
	repl("NOTIFY_PUSHOVER_TOKEN", get(notifyPushoverTokenKey))
	repl("NOTIFY_PUSHOVER_USER", get(notifyPushoverUserKey))
	repl("NOTIFY_APPRISE_URL", get(notifyAppriseURLKey))
	repl("NOTIFY_APPRISE_KEY", get(notifyAppriseKeyKey))
	repl("NOTIFY_SCRIPT", get(notifyScriptKey))
	repl("NOTIFY_SCRIPT_ARGS", get(notifyScriptArgsKey))
	repl("NOTIFY_ON_COMPLETE", checkedIf(d.notifyEventOn("download_complete")))
	repl("NOTIFY_ON_MATCH", checkedIf(d.notifyEventOn("feed_match")))
	repl("NOTIFY_ON_ERROR", checkedIf(d.notifyEventOn("feed_error")))
	repl("NOTIFY_ON_WANTED_ADDED", checkedIf(d.notifyEventOn("wanted_added")))
	repl("NOTIFY_ON_WANTED_UPGRADED", checkedIf(d.notifyEventOn("wanted_upgraded")))
	repl("NOTIFY_ON_WANTED_DEAD", checkedIf(d.notifyEventOn("wanted_dead")))
	repl("NOTIFY_ON_WANTED_MISSING", checkedIf(d.notifyEventOn("wanted_missing")))
	formatLabels := map[string]string{"json": uiTr(lang, "Generic JSON"), "discord": "Discord", "slack": "Slack", "gotify": "Gotify", "ntfy": "ntfy", "pushover": "Pushover"}
	var formats strings.Builder
	selectedFormat := store.Get(notifyFormatKey, "json")
	for _, format := range notify.Formats {
		mark := ""
		if format == selectedFormat {
			mark = " selected"
		}
		formats.WriteString(`<option value="` + format + `"` + mark + `>` + formatLabels[format] + `</option>`)
	}
	repl("NOTIFY_FORMAT_OPTIONS", formats.String())

	if errKey != "" {
		// A toast, so the confirmation of an action is visible wherever the
		// operator is in the page (a sub-tab, scrolled to a section) instead of
		// only at the top.
		class := "notice"
		if isError {
			class = "notice err"
		}
		data["ERROR"] = template.HTML(`<p class="` + class + `" data-toast role="alert">` + html.EscapeString(uiTr(lang, errKey)) + `</p>`)
	}
	d.uiWritePage(w, r, "settings", data)
}
