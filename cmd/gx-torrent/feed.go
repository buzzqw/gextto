package main

// feed.go is the standalone RSS engine: it follows the configured feeds
// (Jackett, Prowlarr, MIRCrew and any RSS listing), applies include/exclude
// rules and adds the matching torrents. It runs only in standalone mode: in
// managed mode Gextto owns acquisition, so the loop never starts.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/rss"
)

const (
	feedsSettingKey     = "feeds"
	rulesSettingKey     = "rules"
	feedIntervalKey     = "feed-interval-secs"
	defaultFeedInterval = 180 * time.Minute
	feedSeenRetention   = 30 * 24 * time.Hour
	// feedSeenPruneEvery is how often the whole FeedSeen map is scanned for
	// expired entries. Retention is a month, so a scan every ten minutes is
	// plenty and keeps a poll that adds many items from rescanning the map for
	// each one, under the daemon lock.
	feedSeenPruneEvery = 10 * time.Minute
	feedRequestTimeout = 30 * time.Second
	// indexerSearchTimeout gives a Torznab indexer more room than a plain RSS
	// fetch: MirCrew, for instance, may search its forum before answering.
	indexerSearchTimeout = 45 * time.Second
	feedMaxAddsPerPoll   = 25
)

// feedConfig is one configured feed with its rules. A feed is either an RSS
// URL or a Torznab search query ("search"); the search results are processed by
// the same rules as a feed.
type feedConfig struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Search   string `json:"search,omitempty"`  // Torznab query, across all indexers
	Folder   string `json:"folder,omitempty"`  // optional group shown in the page
	Include  string `json:"include,omitempty"` // comma-separated
	Exclude  string `json:"exclude,omitempty"`
	Category string `json:"category,omitempty"`
	SavePath string `json:"savepath,omitempty"`
	Paused   bool   `json:"paused,omitempty"`
	// Disabled stops the automatic polling of the feed without deleting it
	// (qBittorrent's "disable feed"); its reload button still works.
	Disabled bool `json:"disabled,omitempty"`
	// All downloads every item the feed returns even without a covering rule
	// and without include/exclude. By default such a feed only grows the
	// archive: the operator decides what to download with rules and wanted
	// titles, and those also search the archived material.
	All bool `json:"all,omitempty"`
}

func (c feedConfig) rule() rss.TitleFilter {
	return rss.TitleFilter{Include: splitList(c.Include), Exclude: splitList(c.Exclude)}
}

// feedStatus is the last outcome of one feed, for the page.
type feedStatus struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Items int    `json:"items"`
	// Rows is what the page of the last check carried: with Items at zero it
	// means the listing changed its markup and the feed is blind.
	Rows  int `json:"rows,omitempty"`
	Added int `json:"added"`
	New   int `json:"new"` // items not seen before (archived)
	// Total is the torrents the feed has brought into the archive (filled for
	// the page, not stored).
	Total     int    `json:"total"`
	LastError string `json:"last_error,omitempty"`
	LastCheck int64  `json:"last_check,omitempty"`
}

func splitList(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '\n' })
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if field = strings.TrimSpace(field); field != "" {
			out = append(out, field)
		}
	}
	return out
}

// feeds returns the configured feeds (empty when none/invalid).
func (d *Daemon) feeds() []feedConfig {
	if d.opts.Settings == nil {
		return nil
	}
	raw := strings.TrimSpace(d.opts.Settings.Get(feedsSettingKey, ""))
	if raw == "" {
		return nil
	}
	var list []feedConfig
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		logfError("cannot parse the feeds setting: %v", err)
		return nil
	}
	return list
}

func (d *Daemon) feedInterval() time.Duration {
	if d.opts.Settings == nil {
		return defaultFeedInterval
	}
	raw := strings.TrimSpace(d.opts.Settings.Get(feedIntervalKey, ""))
	if raw == "" {
		return defaultFeedInterval
	}
	secs, err := time.ParseDuration(raw + "s")
	if err != nil || secs < 60*time.Second {
		return defaultFeedInterval
	}
	return secs
}

// runFeeds polls the feeds on an interval until stop is closed. It runs for the
// whole standalone lifetime so feeds added at runtime (the RSS page, the
// wizard) are picked up on the next round; with no feed configured it still
// drives the wanted titles, which search the indexers directly. In managed mode
// Gextto owns acquisition, so the loop never starts.
func (d *Daemon) runFeeds(stop <-chan struct{}) {
	if d.opts.Mode != ModeStandalone {
		return
	}
	// A short initial delay lets the session settle before the first poll; a
	// feed added meanwhile (the wizard or the RSS page) skips the wait.
	select {
	case <-stop:
		return
	case <-d.feedWake:
	case <-time.After(30 * time.Second):
	}
	for {
		d.pollFeeds()
		interval := d.feedInterval()
		d.feedMu.Lock()
		d.feedNextPoll = time.Now().Add(interval)
		d.feedMu.Unlock()
		select {
		case <-stop:
			return
		case <-d.feedWake:
			// The feeds were just edited: poll again now instead of waiting a
			// whole interval.
		case <-time.After(interval):
		}
	}
}

// pokeFeeds asks the RSS loop for an immediate poll, so a feed saved at runtime
// (handleUIRssConfig) is checked at once instead of after the whole interval.
func (d *Daemon) pokeFeeds() {
	if d.feedWake == nil {
		return
	}
	select {
	case d.feedWake <- struct{}{}:
	default:
	}
}

// pollFeeds fetches every feed once, applies its rules and adds the matching
// torrents that were not added before. Only one poll runs at a time: the loop
// and the manual button must not fetch the same feed together.
func (d *Daemon) pollFeeds() {
	d.pollFeedsOnly("")
}

// feedPollResult is the summary outcome of polling RSS feeds.
type feedPollResult struct {
	OK     bool     `json:"ok"`
	Feeds  int      `json:"feeds"`
	Items  int      `json:"items"`
	New    int      `json:"new"`
	Added  int      `json:"added"`
	Errors []string `json:"errors,omitempty"`
}

// pollFeedsOnly is pollFeeds limited to one feed (by name or URL) when only is
// set: the feed page's reload button. A single-feed poll skips the wanted
// search and the archive pruning, which belong to the full cycle. It reports
// false when another poll was already running.
func (d *Daemon) pollFeedsOnly(only string) bool {
	res := d.pollFeedsOnlyDetailed(only)
	return res.OK
}

// pollFeedsAll polls all configured feeds and wanted titles synchronously.
func (d *Daemon) pollFeedsAll() feedPollResult {
	return d.pollFeedsOnlyDetailed("")
}

// pollFeedsOnlyDetailed executes the poll and returns summary statistics.
func (d *Daemon) pollFeedsOnlyDetailed(only string) feedPollResult {
	if !d.feedPollMu.TryLock() {
		return feedPollResult{OK: false, Errors: []string{"a feed check is already running"}}
	}
	defer d.feedPollMu.Unlock()
	// The wanted titles run even with no feed configured: pollWanted searches
	// the indexers directly, so a standalone client that only has indexers and
	// wanted titles is still driven. Do not return early when feeds is empty.
	feeds := d.feeds()
	client := outboundClient(feedRequestTimeout)
	var rulesOnce []string
	onceHit := map[string]bool{}
	var (
		feedsChecked int
		totalItems   int
		totalNew     int
		totalAdded   int
		errorsList   []string
		archiveOnly  []string
		// rateLimitedByHost counts the feeds skipped because their site asked to
		// slow down, so the cycle reports it once per host instead of once per
		// feed.
		rateLimitedByHost = map[string]int{}
	)
	for _, feed := range feeds {
		if only != "" && feed.Name != only && feed.URL != only {
			continue
		}
		if feed.Disabled && only == "" {
			continue
		}
		search := strings.TrimSpace(feed.Search)
		dht := isDHTFeed(feed.URL)
		if strings.TrimSpace(feed.URL) == "" && search == "" {
			continue
		}
		source := feed.URL
		switch {
		case search != "":
			source = "search:" + search
		case dht:
			source = feed.URL // dht://… is its own source label
		}
		name := feed.Name
		if name == "" {
			name = source
		}
		timeout := feedRequestTimeout
		if search != "" {
			timeout = indexerSearchTimeout
		} else if dht {
			timeout = dhtFeedTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		// Many feeds of one site must not be fetched back to back: space them,
		// and leave a host that answered 429 alone until it cools down.
		host := feedHost(feed.URL, search)
		if cooldown := d.feedPace.wait(ctx, host); cooldown > 0 {
			cancel()
			rateLimitedByHost[host]++
			d.setFeedStatus(feedStatus{
				Name: name, URL: source, LastCheck: time.Now().Unix(),
				LastError: "HTTP 429: the site is limiting the requests",
			})
			continue
		}
		var items []rss.Item
		var rows int
		var err error
		switch {
		case dht:
			items, err = d.fetchDHTFeedItems(feed.URL)
		case search != "":
			items, err = d.searchFeed(ctx, name, search)
		default:
			items, rows, err = d.fetchFeedItems(ctx, client, feed.URL, name)
		}
		cancel()
		d.feedPace.done(host, err)
		feedsChecked++
		status := feedStatus{Name: name, URL: source, LastCheck: time.Now().Unix(), Rows: rows}
		// Notify only when a feed enters the error state: a feed that keeps
		// failing at every poll must not send the same webhook over and over.
		wasError := d.feedErrorState(name)
		addErrorNotified := false
		if err != nil {
			status.LastError = err.Error()
			errorsList = append(errorsList, name+": "+err.Error())
			logf("feed %s: %v", name, err)
			if !wasError {
				d.notify("feed_error", map[string]any{"feed": name, "error": err.Error()})
			}
			d.setFeedStatus(status)
			continue
		}
		status.Items = len(items)
		totalItems += len(items)
		if newItems, err := d.archive().record(name, items, time.Now()); err != nil {
			logfError("feed %s: cannot archive the items: %v", name, err)
		} else {
			status.New = newItems
			totalNew += newItems
		}
		// Wanted titles decide first. An item a title takes is marked as seen,
		// so the rules below only see what no title claimed: one release, one
		// decision, with the title's quality profile and episode list in charge.
		now := time.Now()
		// Each take of a title is notified on its own (wanted_added), so the
		// feed notification lists only what the rules added.
		wantedAdded, _ := d.applyWanted(now, name, items)
		added := wantedAdded
		var addedTitles []string
		rules := d.rules()
		if feedTakesEverything(rules, feed, name) {
			archiveOnly = append(archiveOnly, name)
		}
		for _, item := range items {
			if added >= feedMaxAddsPerPoll {
				break
			}
			rule, smart, ok := filterFeedItem(rules, feed, name, item, now, d.ruleLastMatch)
			if !ok {
				continue
			}
			if rule.Action.Once && onceHit[rule.Name] {
				continue
			}
			if d.feedSeen(name, item.GUID) || d.archive().alreadyAdded(name, item) {
				continue
			}
			smartKey := ""
			smartSeason := 0
			var smartTokens []string
			if smart {
				series, season, episode, found := rss.FindEpisode(item.Title)
				if !found {
					continue
				}
				smartKey = fmt.Sprintf("%s\x00%d", series, season)
				smartSeason = season
				smartTokens = d.smartEpisodeVerdict(smartKey, item.Title, episode)
				if len(smartTokens) == 0 {
					continue
				}
			}
			newlyAdded, err := d.addFeedItem(item, rule.Action)
			if err != nil {
				status.LastError = err.Error()
				logfError("feed %s: cannot add %q: %v", name, item.Title, err)
				if !wasError && !addErrorNotified {
					d.notify("feed_error", map[string]any{"feed": name, "title": item.Title, "error": err.Error()})
					addErrorNotified = true
				}
				continue
			}
			d.markFeedSeen(name, item.GUID)
			d.archive().markAdded(name, item)
			if smartKey != "" {
				d.markSmartEpisode(smartKey, smartTokens)
				d.markRuleEpisodes(rule.Name, smartSeason, smartTokens)
			}
			if rule.IgnoreDays > 0 {
				d.markRuleMatch(rule.Name, now)
			}
			if newlyAdded {
				added++
				addedTitles = append(addedTitles, item.Title)
				if rule.Action.Once {
					onceHit[rule.Name] = true
					rulesOnce = append(rulesOnce, rule.Name)
				}
			}
		}
		totalAdded += added
		status.Added = added
		if added > 0 {
			logf("feed %s: added %d torrent(s)", name, added)
			if len(addedTitles) > 0 {
				d.notify("feed_match", map[string]any{"feed": name, "added": len(addedTitles), "titles": addedTitles})
			}
		}
		d.setFeedStatus(status)
	}
	// One line for all the feeds that only grow the archive, not one per feed.
	d.logArchiveOnly(archiveOnly)
	// A host that answered 429 is reported once, with how long it is left alone.
	for host, skipped := range rateLimitedByHost {
		errorsList = append(errorsList, fmt.Sprintf("%s: %d feed(s) left for the next check, the site is limiting the requests", host, skipped))
		logfWarn("rate limited by %s: %d feed(s) left for the next check", host, skipped)
	}
	if len(rulesOnce) > 0 {
		d.disableRules(rulesOnce)
	}
	// One atomic write at the end of the cycle: markFeedSeen/markSmartEpisode only
	// set dirty, so a poll that adds many items does not rewrite state.json once
	// per item (and re-scan the whole FeedSeen/FeedSmart maps each time).
	d.mu.Lock()
	if d.dirty {
		d.saveLocked()
	}
	d.mu.Unlock()

	if only != "" {
		return feedPollResult{
			OK:     true,
			Feeds:  feedsChecked,
			Items:  totalItems,
			New:    totalNew,
			Added:  totalAdded,
			Errors: errorsList,
		}
	}
	d.pruneArchive(time.Now())

	// Wanted titles: search the indexers and take the missing episodes/movies,
	// plus the gap search for what appeared but was not downloaded.
	gapCtx, cancelGap := context.WithTimeout(context.Background(), 5*time.Minute)
	wRes := d.pollWantedLocked(gapCtx, "")
	cancelGap()
	totalAdded += wRes.Added
	errorsList = append(errorsList, wRes.Errors...)

	return feedPollResult{
		OK:     true,
		Feeds:  feedsChecked,
		Items:  totalItems,
		New:    totalNew,
		Added:  totalAdded,
		Errors: errorsList,
	}
}

// feedTakesEverything reports whether a feed would download every item it
// returns: no rule covers it, it has no include/exclude of its own, and the
// operator has not explicitly asked for all of it. Such a feed only grows the
// archive; downloads come from rules and wanted titles, which also search the
// archived material.
func feedTakesEverything(rules []rss.Rule, feed feedConfig, feedName string) bool {
	if feed.All || rss.FeedCoveredByRules(rules, feedName) {
		return false
	}
	return strings.TrimSpace(feed.Include) == "" && strings.TrimSpace(feed.Exclude) == ""
}

// logArchiveOnly prints one line for the feeds that only grow the archive (no
// rule and no filter): a valid, intentional configuration (the search for series
// and movies reads the archive), so it is said once per feed and as a single
// line — a list of 30 imported feeds must not fill the log with 30 lines at the
// first check.
func (d *Daemon) logArchiveOnly(names []string) {
	if len(names) == 0 {
		return
	}
	d.archiveOnlyMu.Lock()
	if d.archiveOnlyLogged == nil {
		d.archiveOnlyLogged = map[string]bool{}
	}
	var fresh []string
	for _, name := range names {
		if !d.archiveOnlyLogged[name] {
			d.archiveOnlyLogged[name] = true
			fresh = append(fresh, name)
		}
	}
	d.archiveOnlyMu.Unlock()
	if len(fresh) > 0 {
		logf("archive only (no rule and no filter, nothing downloaded): %s", strings.Join(fresh, ", "))
	}
}

// filterFeedItem decides whether an item is added and with which action. When at
// least one rule covers the feed the rules are ordered and the first match wins
// (PASS adds, FAIL skips); otherwise the feed's own include/exclude filter
// applies. It returns the matched rule so the caller can record its last-match
// time.
func filterFeedItem(rules []rss.Rule, feed feedConfig, feedName string, item rss.Item, now time.Time, lastMatch func(string) time.Time) (rss.Rule, bool, bool) {
	if item.Download() == "" || item.Title == "" {
		return rss.Rule{}, false, false
	}
	if rss.FeedCoveredByRules(rules, feedName) {
		rule, pass, matched := rss.EvaluateWithLastMatch(rules, feedName, item, now, lastMatch)
		if !matched || !pass {
			return rss.Rule{}, false, false
		}
		return rule, rule.Match.SmartEpisode, true
	}
	// A feed with no covering rule and no include/exclude of its own would take
	// everything: by default it only grows the archive (see feedTakesEverything).
	if feedTakesEverything(rules, feed, feedName) {
		return rss.Rule{}, false, false
	}
	if !feed.rule().Match(item.Title) {
		return rss.Rule{}, false, false
	}
	return rss.Rule{Action: rss.Action{
		SavePath: feed.SavePath,
		Category: feed.Category,
		Paused:   feed.Paused,
	}}, false, true
}

// addFeedItem adds one feed item with the rule's action: a magnet directly, a
// .torrent URL downloaded first. It reports whether the torrent was newly added
// (false when it was already in the session).
func (d *Daemon) addFeedItem(item rss.Item, action rss.Action) (bool, error) {
	newly, _, err := d.addFeedItemHash(item, action)
	return newly, err
}

// addFeedItemHash is addFeedItem with the torrent hash, so the caller that
// tracks a wanted episode can remember what covers it.
func (d *Daemon) addFeedItemHash(item rss.Item, action rss.Action) (bool, string, error) {
	req := addRequest{
		Destination: strings.TrimSpace(action.SavePath),
		Paused:      action.Paused,
		Category:    strings.TrimSpace(action.Category),
		Tags:        action.Tags,
		Sequential:  action.Sequential,
		FirstLast:   action.FirstLast,
		QueueTop:    action.Top,
	}
	if item.Magnet != "" {
		req.Magnet = item.Magnet
	} else {
		data, magnet, err := d.fetchFeedTorrentSource(item.Link)
		if err != nil {
			return false, "", err
		}
		if magnet != "" {
			req.Magnet = magnet
		} else {
			req.TorrentData = data
		}
	}
	hash, existing, err := d.add(req)
	return !existing, hash, err
}

// rules returns the configured ordered rules (empty when none/invalid).
func (d *Daemon) rules() []rss.Rule {
	if d.opts.Settings == nil {
		return nil
	}
	raw := strings.TrimSpace(d.opts.Settings.Get(rulesSettingKey, ""))
	if raw == "" {
		return nil
	}
	var list []rss.Rule
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		logfError("cannot parse the rules setting: %v", err)
		return nil
	}
	return list
}

// smartEpisodeSeen reports whether an episode token of a series+season was
// already taken (smart episode). Keeping the whole set, not just the highest
// number, means an episode that arrives after a newer one is still accepted.
func (d *Daemon) smartEpisodeSeen(key, token string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	eps, ok := d.state.FeedSmart[key]
	if !ok {
		return false
	}
	_, seen := eps[token]
	return seen
}

// smartEpisodeVerdict decides whether a smart-episode item must be added and
// returns the tokens to record on success (nil = skip). It mirrors qBittorrent's
// smart episode filter: the first release of an episode is taken; a later REPACK
// or PROPER of an already-taken episode is taken once per combination, so a
// repack is not downloaded again and again.
func (d *Daemon) smartEpisodeVerdict(key, title string, episode int) []string {
	base := strconv.Itoa(episode)
	upper := strings.ToUpper(title)
	isRepack := strings.Contains(upper, "REPACK")
	isProper := strings.Contains(upper, "PROPER")
	token := base
	if isRepack {
		token += "-REPACK"
	}
	if isProper {
		token += "-PROPER"
	}
	if !d.smartEpisodeSeen(key, base) {
		// A brand-new episode that arrives as a repack/proper: record the base
		// (so the plain release is not taken afterwards) and every lower token,
		// so a later single REPACK or PROPER of the same episode is not taken a
		// second time.
		tokens := []string{base}
		if isRepack {
			tokens = append(tokens, base+"-REPACK")
		}
		if isProper {
			tokens = append(tokens, base+"-PROPER")
		}
		if isRepack && isProper {
			tokens = append(tokens, token)
		}
		return tokens
	}
	// The episode is already taken: only a new repack/proper combination is.
	if !isRepack && !isProper {
		return nil
	}
	if d.smartEpisodeSeen(key, token) {
		return nil
	}
	tokens := []string{token}
	if isRepack && isProper {
		tokens = append(tokens, base+"-REPACK", base+"-PROPER")
	}
	return tokens
}

// markSmartEpisode records the episode tokens as taken and prunes entries older
// than the retention window.
func (d *Daemon) markSmartEpisode(key string, tokens []string) {
	if len(tokens) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.FeedSmart == nil {
		d.state.FeedSmart = map[string]smartEpisodes{}
	}
	eps := d.state.FeedSmart[key]
	if eps == nil {
		eps = smartEpisodes{}
		d.state.FeedSmart[key] = eps
	}
	now := time.Now()
	for _, token := range tokens {
		eps[token] = now.Unix()
	}
	for token, at := range eps {
		if at > 0 && now.Sub(time.Unix(at, 0)) > feedSeenRetention {
			delete(eps, token)
		}
	}
	// Only mark dirty: pollFeeds does one atomic save at the end of the cycle,
	// instead of rewriting state.json for every item added.
	d.dirty = true
}

// ruleLastMatch returns the wall-clock time a rule last accepted an item, or the
// zero time when the rule never matched (used by the ignore-days cooldown).
func (d *Daemon) ruleLastMatch(name string) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.state.RuleLastMatch[name]
	if !ok || at <= 0 {
		return time.Time{}
	}
	return time.Unix(at, 0)
}

// markRuleMatch records the wall-clock time a rule last accepted an item, so the
// ignore-days cooldown is measured from the match, not from item dates.
func (d *Daemon) markRuleMatch(name string, at time.Time) {
	if strings.TrimSpace(name) == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.RuleLastMatch == nil {
		d.state.RuleLastMatch = map[string]int64{}
	}
	d.state.RuleLastMatch[name] = at.Unix()
	d.dirty = true
}

// markRuleEpisodes records the episodes a smart-filter rule took, in the
// qBittorrent "season x episode" form ("1x5", "1x5-REPACK") exposed as
// previouslyMatchedEpisodes by the qBittorrent API.
func (d *Daemon) markRuleEpisodes(name string, season int, tokens []string) {
	if strings.TrimSpace(name) == "" || season <= 0 || len(tokens) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.RuleEpisodes == nil {
		d.state.RuleEpisodes = map[string]smartEpisodes{}
	}
	eps := d.state.RuleEpisodes[name]
	if eps == nil {
		eps = smartEpisodes{}
		d.state.RuleEpisodes[name] = eps
	}
	now := time.Now()
	for _, token := range tokens {
		eps[fmt.Sprintf("%dx%s", season, token)] = now.Unix()
	}
	for token, at := range eps {
		if at > 0 && now.Sub(time.Unix(at, 0)) > feedSeenRetention {
			delete(eps, token)
		}
	}
	d.dirty = true
}

// ruleEpisodes returns the episodes a rule took, oldest first, in the form
// qBittorrent shows in previouslyMatchedEpisodes.
func (d *Daemon) ruleEpisodes(name string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	eps := d.state.RuleEpisodes[name]
	if len(eps) == 0 {
		return nil
	}
	type taken struct {
		token string
		at    int64
	}
	list := make([]taken, 0, len(eps))
	for token, at := range eps {
		list = append(list, taken{token, at})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].at != list[j].at {
			return list[i].at < list[j].at
		}
		return list[i].token < list[j].token
	})
	out := make([]string, len(list))
	for i, entry := range list {
		out[i] = entry.token
	}
	return out
}

// renameRuleState carries the match history of a rule to its new name, so a
// rename does not lose the last-match time and the episodes already taken.
func (d *Daemon) renameRuleState(oldName, newName string) {
	if oldName == "" || newName == "" || oldName == newName {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if at, ok := d.state.RuleLastMatch[oldName]; ok {
		if d.state.RuleLastMatch == nil {
			d.state.RuleLastMatch = map[string]int64{}
		}
		d.state.RuleLastMatch[newName] = at
		delete(d.state.RuleLastMatch, oldName)
	}
	if eps, ok := d.state.RuleEpisodes[oldName]; ok {
		if d.state.RuleEpisodes == nil {
			d.state.RuleEpisodes = map[string]smartEpisodes{}
		}
		d.state.RuleEpisodes[newName] = eps
		delete(d.state.RuleEpisodes, oldName)
	}
	d.dirty = true
	d.saveLocked()
}

// clearRuleState forgets the match history of a rule that no longer exists.
func (d *Daemon) clearRuleState(name string) {
	if name == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.state.RuleLastMatch, name)
	delete(d.state.RuleEpisodes, name)
	d.dirty = true
	d.saveLocked()
}

// disableRules turns off the named rules (Once rules, after they added an item)
// and saves once for all of them. The rule stays in the list so the operator can
// re-enable it.
func (d *Daemon) disableRules(names []string) {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	rules := d.rules()
	changed := false
	var disabled []string
	for i := range rules {
		if !wanted[rules[i].Name] {
			continue
		}
		if rules[i].Enabled == nil || *rules[i].Enabled {
			off := false
			rules[i].Enabled = &off
			changed = true
			disabled = append(disabled, rules[i].Name)
		}
	}
	if !changed {
		return
	}
	if err := d.saveRules(rules); err != nil {
		logfError("cannot disable once rules %v: %v", disabled, err)
		return
	}
	for _, name := range disabled {
		logf("rule %q disabled after the first download (download once)", name)
	}
}

// feedSeenKey is the persisted key of one item.
func feedSeenKey(feed, guid string) string { return feed + "\x00" + guid }

// feedSeen reports whether an item was already added.
func (d *Daemon) feedSeen(feed, guid string) bool {
	if guid == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.state.FeedSeen[feedSeenKey(feed, guid)]
	return ok
}

// markFeedSeen records an item as added and prunes old entries.
func (d *Daemon) markFeedSeen(feed, guid string) {
	if guid == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state.FeedSeen == nil {
		d.state.FeedSeen = map[string]int64{}
	}
	now := time.Now()
	d.state.FeedSeen[feedSeenKey(feed, guid)] = now.Unix()
	// A poll can add hundreds of items and each insert used to walk the whole
	// map under d.mu. Expired entries are dropped at most once per
	// feedSeenPruneEvery: retention is a month, so a few extra minutes do not
	// matter, while the API latency no longer depends on the map size per item.
	if d.feedSeenPruned.IsZero() || now.Sub(d.feedSeenPruned) >= feedSeenPruneEvery {
		for key, at := range d.state.FeedSeen {
			if now.Sub(time.Unix(at, 0)) > feedSeenRetention {
				delete(d.state.FeedSeen, key)
			}
		}
		d.feedSeenPruned = now
	}
	// Only mark dirty: pollFeeds does one atomic save at the end of the cycle,
	// instead of rewriting state.json for every item added.
	d.dirty = true
}

// nextFeedPoll is when the RSS loop polls again (zero before the first poll).
func (d *Daemon) nextFeedPoll() time.Time {
	d.feedMu.Lock()
	defer d.feedMu.Unlock()
	return d.feedNextPoll
}

func (d *Daemon) setFeedStatus(status feedStatus) {
	d.feedMu.Lock()
	defer d.feedMu.Unlock()
	if d.feedStatuses == nil {
		d.feedStatuses = map[string]feedStatus{}
	}
	d.feedStatuses[status.Name] = status
}

// feedErrorState reports whether the last poll of this feed ended with an error.
// It is used to notify only when a feed enters (or was in) the error state,
// instead of on every failing poll.
func (d *Daemon) feedErrorState(name string) bool {
	d.feedMu.Lock()
	defer d.feedMu.Unlock()
	status, ok := d.feedStatuses[name]
	return ok && status.LastError != ""
}

// feedStatusesSnapshot returns the feeds' last outcomes, ordered by name.
func (d *Daemon) feedStatusesSnapshot() []feedStatus {
	d.feedMu.Lock()
	defer d.feedMu.Unlock()
	out := make([]feedStatus, 0, len(d.feedStatuses))
	for _, status := range d.feedStatuses {
		out = append(out, status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
