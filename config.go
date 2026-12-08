package gextto

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/rules"
	"github.com/buzzqw/gextto/internal/utils"
)

// CONFIG_GENERATION is a monotonic counter bumped on every persisted
// configuration change. It lets `Config` loading be cached until something
// changes, avoiding re-reading files and SQLite on every HTTP request.
var configGeneration atomic.Uint64

func init() {
	configGeneration.Store(1)
}

// ConfigGeneration returns the current monotonic configuration generation.
func ConfigGeneration() uint64 {
	return configGeneration.Load()
}

// TouchConfigGeneration bumps the configuration generation.
func TouchConfigGeneration() {
	configGeneration.Add(1)
}

// SeriesConfig is one monitored series.
type SeriesConfig struct {
	Name             string            `json:"name"`
	Year             string            `json:"year,omitempty"`
	Seasons          string            `json:"seasons"`
	Quality          string            `json:"quality"`
	Qualities        []string          `json:"qualities,omitempty"`
	Cutoff           string            `json:"cutoff,omitempty"`
	Audio            string            `json:"audio"`
	AudioChannels    string            `json:"audio_channels"`
	Language         string            `json:"language"`
	ArchivePath      string            `json:"archive_path"`
	Timeframe        int64             `json:"timeframe"`
	Aliases          []string          `json:"aliases"`
	// TmdbTitles are the other titles TMDB gives the series (the full
	// localized title, the official translations), read on every metadata
	// refresh. They are kept apart from Aliases, which the person types: a
	// removed alias does not come back, and these follow TMDB. They match
	// releases like an alias.
	TmdbTitles       []string          `json:"tmdb_titles,omitempty"`
	TmdbID           string            `json:"tmdb_id"`
	TvdbID           string            `json:"tvdb_id"`
	ExternalIDs      map[string]string `json:"external_ids,omitempty"`
	Subtitle         string            `json:"subtitle"`
	Exclude          string            `json:"exclude"`
	Enabled          bool              `json:"enabled"`
	IgnoredSeasons   []int64           `json:"ignored_seasons"`
	SeasonSubfolders bool              `json:"season_subfolders"`
	// Anime series number releases by absolute episode ("Title - 1071"):
	// those numbers are mapped onto TMDB seasons.
	Anime bool `json:"anime"`
	// When true, a better release never replaces an archived file for this
	// series. Default false (= upgrades allowed).
	DisableUpgrades bool `json:"disable_upgrades"`
	// StatusOverride is the operator's answer to «is this series over?»: ""
	// leaves it to the sources (series_end_status.go), "ended" or
	// "continuing" beats them.
	StatusOverride string `json:"status_override,omitempty"`
	// Priority orders automatic acquisition and the download queue for this
	// title: high, normal (the default) or low.
	Priority string `json:"priority,omitempty"`
	// SeasonStrategy chooses how automatic acquisition treats season packs:
	// auto, singles or wait-for-pack.
	SeasonStrategy string `json:"season_strategy,omitempty"`
}

// UpgradesAllowed reports whether a better release may replace an archived
// file (default true).
func (s *SeriesConfig) UpgradesAllowed() bool { return !s.DisableUpgrades }

// MatchAliases are the names a release of the series may carry besides its
// own: the aliases typed by hand, then the titles read from TMDB.
func (s *SeriesConfig) MatchAliases() []string {
	if len(s.TmdbTitles) == 0 {
		return s.Aliases
	}
	names := make([]string, 0, len(s.Aliases)+len(s.TmdbTitles))
	names = append(names, s.Aliases...)
	return append(names, s.TmdbTitles...)
}

// MovieConfig is one monitored movie.
type MovieConfig struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Year string `json:"year"`
	// Identificativi e dati editoriali: non intervengono nei filtri o nello
	// stato del download e possono essere aggiornati dalla scelta TMDB/TVDB.
	TmdbID        string            `json:"tmdb_id"`
	TvdbID        string            `json:"tvdb_id"`
	ExternalIDs   map[string]string `json:"external_ids,omitempty"`
	OriginalTitle string            `json:"original_title"`
	// Aliases are the other titles the film is released under (the
	// international title, for example). They are filled from TMDB and used by
	// the title match and the archive search, so a film monitored under its
	// Italian title is also found when the release uses another one.
	Aliases []string `json:"aliases"`
	// TitleTranslations holds TMDB's localized title for each language
	// (ISO 639-1: "it", "en", …). The indexer search uses the title in the
	// language chosen for the film and the English one; a nil map means "not
	// read yet".
	TitleTranslations    map[string]string `json:"title_translations,omitempty"`
	Overview             string            `json:"overview"`
	PosterPath           string            `json:"poster_path"`
	Quality              string            `json:"quality"`
	Qualities            []string          `json:"qualities,omitempty"`
	Cutoff               string            `json:"cutoff,omitempty"`
	Audio                string            `json:"audio"`
	AudioChannels        string            `json:"audio_channels"`
	Language             string            `json:"language"`
	Enabled              bool              `json:"enabled"`
	Subtitle             string            `json:"subtitle"`
	Exclude              string            `json:"exclude"`
	LanguageRequirements string            `json:"language_requirements"`
	SubtitleRequirements string            `json:"subtitle_requirements"`
	// When true, a better release never replaces an archived file for this
	// movie. Default false (= upgrades allowed).
	DisableUpgrades bool `json:"disable_upgrades"`
	// Priority orders automatic acquisition and the download queue for this
	// movie: high, normal (the default) or low.
	Priority string `json:"priority,omitempty"`
}

// UpgradesAllowed reports whether a better release may replace an archived
// file (default true).
func (m *MovieConfig) UpgradesAllowed() bool { return !m.DisableUpgrades }

// IndexerConfig describes one configured indexer.
//
// `Manager` optionally declares that the indexer is a Jackett/Prowlarr manager
// entry ("jackett" or "prowlarr"), so the endpoint is chosen explicitly instead
// of being inferred from the URL/port/name.
type IndexerConfig struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	APIKey  string `json:"api_key"`
	Enabled bool   `json:"enabled"`
	Manager string `json:"manager,omitempty"`
}

// UnmarshalJSON applies the JSON default: `enabled` defaults to true when the
// key is absent. The plain Go zero value keeps it false, matching
// `IndexerConfig::default()`.
func (i *IndexerConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		APIKey  string `json:"api_key"`
		Enabled *bool  `json:"enabled"`
		Manager string `json:"manager"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	i.Name = raw.Name
	i.URL = raw.URL
	i.APIKey = raw.APIKey
	i.Enabled = true
	if raw.Enabled != nil {
		i.Enabled = *raw.Enabled
	}
	i.Manager = normalizeManagerKind(raw.Manager)
	return nil
}

// SourceFilter is a per-source content filter: when a release's `source`
// contains `source` (case-insensitive), any of `keywords` found in the title
// blocks the release. Lets the user silence one feed/indexer/engine without
// disabling it entirely.
type SourceFilter struct {
	Source   string   `json:"source"`
	Keywords []string `json:"keywords"`
	Enabled  bool     `json:"enabled"`
}

// UnmarshalJSON applies the JSON default: `enabled` defaults to true when the
// key is absent. The plain Go zero value keeps it false, matching
// `SourceFilter::default()`.
func (f *SourceFilter) UnmarshalJSON(data []byte) error {
	var raw struct {
		Source   string   `json:"source"`
		Keywords []string `json:"keywords"`
		Enabled  *bool    `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.Source = raw.Source
	f.Keywords = raw.Keywords
	f.Enabled = true
	if raw.Enabled != nil {
		f.Enabled = *raw.Enabled
	}
	return nil
}

// ParseSourceFilters parses the `source_filters` setting (a JSON array); bad
// input yields none.
func ParseSourceFilters(raw string) []SourceFilter {
	var filters []SourceFilter
	if err := json.Unmarshal([]byte(raw), &filters); err != nil {
		return nil
	}
	return filters
}

// TransferSettings mirrors the libtorrent session configuration.
type TransferSettings struct {
	PortMin          uint16  `json:"port_min"`
	PortMax          uint16  `json:"port_max"`
	DownloadLimitKib int64   `json:"download_limit_kib"`
	UploadLimitKib   int64   `json:"upload_limit_kib"`
	SeedRatio        float64 `json:"seed_ratio"`
	SeedTimeMinutes  int64   `json:"seed_time_minutes"`
	SeedTimeDays     int64   `json:"seed_time_days"`
	// SeedIdleMinutes stops a seed that uploaded nothing for that long while
	// seeding (0 = off); see seed_rules.go.
	SeedIdleMinutes int64 `json:"seed_idle_minutes"`
	// SeedLimitsAll makes the three share limits work together: a torrent keeps
	// seeding until the ratio, the time and the inactivity limit are all
	// satisfied, instead of stopping at the first one that fires.
	SeedLimitsAll   bool  `json:"seed_limits_all"`
	ActiveDownloads int64 `json:"active_downloads"`
	ActiveSeeds     int64 `json:"active_seeds"`
	ActiveLimit     int64 `json:"active_limit"`
	// ActiveMetadata is the budget for the torrents still fetching their info
	// dict: a magnet takes one of these instead of a download slot. 0 = off.
	ActiveMetadata  int64 `json:"active_metadata"`
	Dht             bool  `json:"dht"`
	Pex             bool  `json:"pex"`
	Lsd             bool  `json:"lsd"`
	Upnp            bool  `json:"upnp"`
	Natpmp          bool  `json:"natpmp"`
	DynamicQueue    bool  `json:"dynamic_queue"`
	DynamicQueueMin int64 `json:"dynamic_queue_min"`
	DynamicQueueMax int64 `json:"dynamic_queue_max"`
	// Quando è true, i torrent che non trasferiscono payload non occupano uno
	// slot attivo: evita che gli swarm senza peer blocchino i download sani.
	DontCountSlowTorrents bool `json:"dont_count_slow_torrents"`
	AutoRemoveCompleted   bool `json:"auto_remove_completed"`
	// Extended session settings.
	ConnectionsLimit int64 `json:"connections_limit"`
	CacheSize        int64 `json:"cache_size"`
	CacheExpiry      int64 `json:"cache_expiry"`
	Utp              bool  `json:"utp"`
	Holepunch        bool  `json:"holepunch"`
	// LimitLanPeers applies the speed limits to the peers on the local network
	// too (gx-torrent only); off, they transfer at full speed.
	LimitLanPeers bool `json:"limit_lan_peers"`
	// SeedingOutgoingConnections lets complete torrents dial peers (gx-torrent
	// only, default on); off, a seed only answers incoming connections.
	SeedingOutgoingConnections bool `json:"seeding_outgoing_connections"`
	// UploadTradingShare, ClientFilter(List), TrackerListURL and GeoIPFile
	// are gx-torrent peer policies passed as start arguments.
	UploadTradingShare int64  `json:"upload_trading_share"`
	ClientFilter       bool   `json:"client_filter"`
	ClientFilterList   string `json:"client_filter_list"`
	TrackerList        bool   `json:"tracker_list"`
	TrackerListURL     string `json:"tracker_list_url"`
	PeerCountry        bool   `json:"peer_country"`
	GeoIPFile          string `json:"geoip_file"`
	ApplyIpFilter      bool   `json:"apply_ip_filter"`
	Encryption         int64  `json:"encryption"`
	IpFilterPath       string `json:"ip_filter_path"`
	// BannedIPs is the operator's own ban list (gx-torrent -banned-ips).
	BannedIPs        string `json:"banned_ips"`
	ListenInterfaces string `json:"listen_interfaces"`
	// Interfaccia forzata per il traffico in uscita (killswitch VPN). Quando è
	// impostata, libtorrent annuncia e si connette solo da questa scheda.
	OutgoingInterface string `json:"outgoing_interface"`
	DhtBootstrapNodes string `json:"dht_bootstrap_nodes"`
}

// DefaultTransferSettings implements `impl Default for TransferSettings`.
func DefaultTransferSettings() TransferSettings {
	return TransferSettings{
		PortMin:               6881,
		PortMax:               6891,
		DownloadLimitKib:      0,
		UploadLimitKib:        0,
		SeedRatio:             0.0,
		SeedTimeMinutes:       0,
		SeedTimeDays:          0,
		SeedIdleMinutes:       0,
		ActiveDownloads:       3,
		ActiveSeeds:           3,
		ActiveLimit:           5,
		Dht:                   true,
		Pex:                   true,
		Lsd:                   true,
		Upnp:                  true,
		Natpmp:                true,
		DynamicQueue:          false,
		DynamicQueueMin:       1,
		DynamicQueueMax:       10,
		DontCountSlowTorrents: true,
		SeedLimitsAll:         true,
		AutoRemoveCompleted:   false,
		ConnectionsLimit:      200,
		CacheSize:             -1,
		CacheExpiry:           300,
		Utp:                   true,
		Holepunch:             true,
		// Seeds dial a few peers to find leechers (gx-torrent only).
		SeedingOutgoingConnections: true,
		// The peer policies work out of the box (gx-torrent only).
		ClientFilter:      true,
		ClientFilterList:  defaultClientFilterList,
		TrackerList:       true,
		TrackerListURL:    defaultTrackerListURL,
		PeerCountry:       true,
		ApplyIpFilter:     false,
		Encryption:        1,
		IpFilterPath:      constants.DefaultIPFilterURL,
		ListenInterfaces:  "",
		OutgoingInterface: "",
		DhtBootstrapNodes: "",
	}
}

// UnmarshalJSON overlays the present JSON keys on top of the defaults, so
// an omitted field keeps its documented default instead of the Go zero value.
func (s *TransferSettings) UnmarshalJSON(data []byte) error {
	*s = DefaultTransferSettings()
	type alias TransferSettings
	return json.Unmarshal(data, (*alias)(s))
}

// Config is the runtime configuration of the daemon.
type Config struct {
	DataDir           string            `json:"data_dir"`
	Listen            string            `json:"listen"`
	EngineListen      string            `json:"engine_listen"`
	RefreshSecs       uint64            `json:"refresh_secs"`
	Active            bool              `json:"active"`
	DryRun            bool              `json:"dry_run"`
	FeedURLs          []string          `json:"feed_urls"`
	Blacklist         []string          `json:"blacklist"`
	ContentFilters    []string          `json:"content_filters"`
	SourceFilters     []SourceFilter    `json:"source_filters"`
	MaxReleaseAgeDays int64             `json:"max_release_age_days"`
	Series            []SeriesConfig    `json:"series"`
	Movies            []MovieConfig     `json:"movies"`
	Indexers          []IndexerConfig   `json:"indexers"`
	WebsearchEngines  []string          `json:"websearch_engines"`
	FlaresolverrURL   *string           `json:"flaresolverr_url"`
	Settings          map[string]string `json:"settings"`
	TmdbAPIKey        *string           `json:"tmdb_api_key"`
	RenameEpisodes    bool              `json:"rename_episodes"`
	RenameFormat      string            `json:"rename_format"`
	RenameTemplate    string            `json:"rename_template"`
	// RenameMovieTemplate is the "custom" format for movies: the episode
	// template has season and episode tokens a movie does not have.
	RenameMovieTemplate string  `json:"rename_movie_template"`
	ArchiveRoot         *string `json:"archive_root"`
	TrashPath           *string `json:"trash_path"`
	NotifyTelegram      bool    `json:"notify_telegram"`
	TelegramBotToken    *string `json:"telegram_bot_token"`
	TelegramChatID      *string `json:"telegram_chat_id"`
	NotifyWebhookURL    *string `json:"notify_webhook_url"`
	NotifyWebhookSecret *string `json:"notify_webhook_secret"`
	NotifyWebhookFormat string  `json:"notify_webhook_format"`
	NotifyWebhookToken  *string `json:"notify_webhook_token"`
	NotifyWebhookUser   *string `json:"notify_webhook_user"`
	NotifyEmail         bool    `json:"notify_email"`
	EmailSMTP           string  `json:"email_smtp"`
	EmailFrom           *string `json:"email_from"`
	EmailTo             *string `json:"email_to"`
	EmailPassword       *string `json:"email_password"`
	// Dedicated notification channels, the same ones indexarr and the
	// gx-torrent daemon offer next to Telegram, the generic webhook and e-mail.
	NotifyDiscordURL       *string `json:"notify_discord_url"`
	NotifySlackURL         *string `json:"notify_slack_url"`
	NotifyGotifyURL        *string `json:"notify_gotify_url"`
	NotifyGotifyToken      *string `json:"notify_gotify_token"`
	NotifyNtfyURL          *string `json:"notify_ntfy_url"`
	NotifyNtfyTopic        *string `json:"notify_ntfy_topic"`
	NotifyNtfyToken        *string `json:"notify_ntfy_token"`
	NotifyPushoverToken    *string `json:"notify_pushover_token"`
	NotifyPushoverUser     *string `json:"notify_pushover_user"`
	NotifyAppriseURL       *string `json:"notify_apprise_url"`
	NotifyAppriseKey       *string `json:"notify_apprise_key"`
	NotifyScriptPath       *string `json:"notify_script_path"`
	NotifyScriptArgs       *string `json:"notify_script_args"`
	NotifyEventDownloads   bool    `json:"notify_events_downloads"`
	NotifyEventErrors      bool    `json:"notify_events_errors"`
	NotifyEventHealth      bool    `json:"notify_events_health"`
	NotifyEventMaintenance bool    `json:"notify_events_maintenance"`
	NotifyCooldownMinutes  int64   `json:"notify_cooldown_minutes"`
	NotifyLanguage         string  `json:"notify_language"`
	CleanupUpgrades        bool    `json:"cleanup_upgrades"`
	CleanupMinScoreDiff    int64   `json:"cleanup_min_score_diff"`
	UpgradeMinScoreDiff    int64   `json:"upgrade_min_score_diff"`
	UpgradeUntilScore      int64   `json:"upgrade_until_score"`
	// StallAlternativeAfterMin/ScoreDrop relax the quality floor for an episode
	// whose download is stuck: after this many minutes without progress an
	// alternative scoring up to ScoreDrop points less may be started, while the
	// stuck torrent stays in the session. 0 disables either half.
	StallAlternativeAfterMin  int64            `json:"stall_alternative_after_min"`
	StallAlternativeScoreDrop int64            `json:"stall_alternative_score_drop"`
	CleanupAction             string           `json:"cleanup_action"`
	Transfer                  TransferSettings `json:"transfer"`
	DownloadDir               string           `json:"torrent_dir"`
	DownloadTempDir           *string          `json:"torrent_temp_dir"`
	StateDir                  string           `json:"state_dir"`
}

const defaultRenameFormatValue = "base"
const defaultRenameTemplateValue = "{Serie} - {Stagione}{Episodio} - {Titolo} [{Risoluzione}][{Lingue}]"

// defaultRenameMovieTemplateValue is the name the custom format gave movies
// before they had a template of their own, so an existing library keeps its
// names until the operator edits it.
const defaultRenameMovieTemplateValue = "{Titolo} ({Anno}) [{Risoluzione}]"

// defaultBlacklist implements `default_blacklist()`.
func defaultBlacklist() []string {
	return []string{
		"cam",
		"camrip",
		"ts",
		"telesync",
		"telecine",
		"scr",
		"screener",
		"workprint",
		"sample",
	}
}

// parseConfigList parses a JSON array of strings, falling back to a
// comma-separated list.
func parseConfigList(value string) []string {
	if strings.HasPrefix(strings.TrimSpace(value), "[") {
		var items []string
		if err := json.Unmarshal([]byte(value), &items); err == nil {
			return items
		}
	}
	result := []string{}
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			result = append(result, part)
		}
	}
	return result
}

// feedLinesFromSetting returns every line stored for the feed list, comments
// included. The settings editor shows them so the operator can re-enable a
// feed without retyping its URL.
func feedLinesFromSetting(value string) []string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var lines []string
		if err := json.Unmarshal([]byte(raw), &lines); err == nil {
			return lines
		}
	}
	// Older installations stored a single URL, or a newline-separated list,
	// without the JSON array.
	return strings.Split(raw, "\n")
}

// feedSettingLines normalizes what the editor sends: one source per line, with
// empty lines dropped and comments (a leading '#') kept.
func feedSettingLines(text string) []string {
	lines := make([]string, 0)
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// activeFeedURLs removes empty and commented lines. A line whose first
// non-space character is '#' stays in the setting but is never read: it is how
// the operator disables a source without deleting it.
func activeFeedURLs(lines []string) []string {
	feeds := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		feeds = append(feeds, trimmed)
	}
	return feeds
}

// TorrentLinkFromDisabledIndexer reports whether a `.torrent` link belongs to
// an indexer manager that is configured but switched off. Its links are no
// longer served — Jackett answers "this indexer is not configured" for the
// downloads it still has in its catalogue — so a release whose only source is
// one of them cannot be downloaded. The release archive keeps those listings
// for a year: opening one every cycle costs a request and an error message
// about a source the operator already turned off.
func (c *Config) TorrentLinkFromDisabledIndexer(rawURL string) bool {
	if c == nil {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return false
	}
	for _, indexer := range c.Indexers {
		if indexer.Enabled {
			continue
		}
		manager, err := url.Parse(strings.TrimSpace(indexer.URL))
		if err != nil || manager.Host == "" {
			continue
		}
		if strings.EqualFold(manager.Host, parsed.Host) {
			return true
		}
	}
	return false
}

// TorrentLinkFromRemovedFeed reports whether a listing comes from a feed that
// is no longer in Sources. The archive row remembers the feed line it came from
// (models.Release.FeedURL), because the source label does not identify it: the
// ext.to uploader listings all read as `ExtTo - <user>` and several feeds can
// share a name. A feed deleted or commented out in the list behaves like a
// switched-off indexer: its rows stay in the catalogue and stay browsable, but
// their `.torrent` links are no longer opened. Rows archived before the feed
// line was stored carry an empty value and keep the old behaviour.
func (c *Config) TorrentLinkFromRemovedFeed(feedURL string) bool {
	if c == nil {
		return false
	}
	feedURL = strings.TrimSpace(feedURL)
	if feedURL == "" {
		return false
	}
	for _, raw := range c.FeedURLs {
		if strings.TrimSpace(raw) == feedURL {
			return false
		}
	}
	return true
}

// ArchiveTorrentLinkUnavailable reports whether an archived `.torrent` link
// must not be opened any more: it belongs to a switched-off indexer or to a
// feed removed from Sources.
func (c *Config) ArchiveTorrentLinkUnavailable(rawURL, feedURL string) bool {
	return c.TorrentLinkFromDisabledIndexer(rawURL) || c.TorrentLinkFromRemovedFeed(feedURL)
}

// contentFilterRanges maps a named Unicode-script filter to its code point
// ranges.
func contentFilterRanges(filter string) ([][2]int64, bool) {
	switch filter {
	case "[cjk]":
		return [][2]int64{
			{0x4E00, 0x9FFF},
			{0x3400, 0x4DBF},
			{0xF900, 0xFAFF},
			{0x3040, 0x30FF},
			{0xAC00, 0xD7AF},
			{0x3000, 0x303F},
		}, true
	case "[cirillico]":
		return [][2]int64{{0x0400, 0x04FF}, {0x0500, 0x052F}}, true
	case "[arabo]":
		return [][2]int64{
			{0x0600, 0x06FF},
			{0x0750, 0x077F},
			{0xFB50, 0xFDFF},
			{0xFE70, 0xFEFF},
		}, true
	case "[ebraico]":
		return [][2]int64{{0x0590, 0x05FF}, {0xFB00, 0xFB4F}}, true
	case "[thai]":
		return [][2]int64{{0x0E00, 0x0E7F}}, true
	default:
		return nil, false
	}
}

// adultFilterKeywords are the words recognised by the `[porno]`/`[adulto]`
// content filters.
var adultFilterKeywords = []string{
	"porn",
	"porno",
	"xxx",
	"milf",
	"anal",
	"creampie",
	"hentai",
	"onlyfans",
	"brazzers",
	"bangbros",
	"tushy",
	"vixen",
	"legalporno",
	"japorn",
	"fakings",
	"erotic",
	"erotico",
	"erotica",
	"hardcore",
	"blowjob",
	"cumshot",
	"deepthroat",
	"squirt",
	"stepmom",
	"stepsister",
	"sextape",
	"nsfw",
	"xhamster",
	"xvideos",
	"pornhub",
	"redtube",
	"youporn",
	"chaturbate",
	"camgirl",
}

var adultFilterRe = utils.MustCachedRegex(`\b(` + strings.Join(adultFilterKeywords, "|") + `)\b`)

// musicFilterRe recognises a music release for the `[musica]` content filter:
// an audio format or bitrate, a sample depth, a discography.
var musicFilterRe = utils.MustCachedRegex(`\b(mp3|flac|wav|wave|ogg|m4a|alac|ape|aiff|wma|dsd|dsf|(?:128|192|256|320) ?kbps|(?:16|24) ?bits?|discography|discografia|discographie)\b`)

// musicFilterVideoRe marks a video release. Video names carry their audio
// track (`BluRay 1080p FLAC 5.1`, `WEB-DL AAC`): with one of these words the
// release is a film or an episode, never music, and `[musica]` lets it pass.
var musicFilterVideoRe = utils.MustCachedRegex(`\b(\d{3,4}p|4k|uhd|x26[45]|h ?26[45]|hevc|avc|xvid|divx|av1|bluray|bdrip|brrip|web ?dl|webrip|web|hdtv|dvdrip|dvd|remux|mkv|mp4|avi|s\d{1,2}e\d{1,3}|s\d{1,2}|\d{1,2}x\d{2})\b`)

// isMusicRelease is the `[musica]` content filter on a normalised title. The
// regular expressions are slow on a whole archive (seconds on 400,000 titles):
// they run only on the titles whose words could make them match.
func isMusicRelease(normalized string) bool {
	if !musicCandidate(normalized) {
		return false
	}
	return musicFilterRe.MatchString(normalized) && !musicFilterVideoRe.MatchString(normalized)
}

// adultFilterWords is adultFilterKeywords as a set: every keyword is one
// word, so `\b(kw|…)\b` matches exactly when one word of the title is a
// keyword.
var adultFilterWords = func() map[string]struct{} {
	set := make(map[string]struct{}, len(adultFilterKeywords))
	for _, keyword := range adultFilterKeywords {
		set[keyword] = struct{}{}
	}
	return set
}()

// musicFilterWords are the single words musicFilterRe can match on its own.
var musicFilterWords = map[string]struct{}{
	"mp3": {}, "flac": {}, "wav": {}, "wave": {}, "ogg": {}, "m4a": {}, "alac": {}, "ape": {},
	"aiff": {}, "wma": {}, "dsd": {}, "dsf": {}, "discography": {}, "discografia": {}, "discographie": {},
}

// isRegexWordByte is \w as Go's \b sees it: ASCII letters, digits, '_'.
func isRegexWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// eachRegexWord calls visit for every maximal run of word bytes, the words a
// `\b…\b` pattern can match; it stops when visit returns true.
func eachRegexWord(text string, visit func(string) bool) bool {
	start := -1
	for index := 0; index <= len(text); index++ {
		if index < len(text) && isRegexWordByte(text[index]) {
			if start < 0 {
				start = index
			}
			continue
		}
		if start >= 0 {
			if visit(text[start:index]) {
				return true
			}
			start = -1
		}
	}
	return false
}

// isAdultRelease is the `[porno]` content filter on a normalised title.
func isAdultRelease(normalized string) bool {
	return eachRegexWord(normalized, func(word string) bool {
		_, found := adultFilterWords[word]
		return found
	})
}

// musicCandidate is a quick test that never misses a title musicFilterRe
// would match: a music word, or a word ending a bitrate or a sample depth.
func musicCandidate(normalized string) bool {
	return eachRegexWord(normalized, func(word string) bool {
		if _, found := musicFilterWords[word]; found {
			return true
		}
		return strings.HasSuffix(word, "kbps") || strings.HasSuffix(word, "bit") || strings.HasSuffix(word, "bits")
	})
}

var titleIsBlacklistedReplacer = strings.NewReplacer(".", " ", "_", " ", "-", " ")

// legacy blacklist semantics: exclude when a pattern matches the title as a word.
func titleIsBlacklisted(title string, patterns []string) bool {
	if title == "" || len(patterns) == 0 {
		return false
	}
	normalized := strings.ToLower(titleIsBlacklistedReplacer.Replace(title))
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == "" {
			continue
		}
		if re, err := utils.CachedRegex(`\b` + regexp.QuoteMeta(pattern) + `\b`); err == nil && re.MatchString(normalized) {
			return true
		}
	}
	return false
}

var titleIsContentFilteredReplacer = strings.NewReplacer(".", " ", "_", " ", "-", " ")

// legacy content-filter semantics: exclude when the title contains a filtered
// token (word) or a filtered Unicode script (e.g. `[non-latino]`).
func titleIsContentFiltered(title string, filters []string) bool {
	if title == "" || len(filters) == 0 {
		return false
	}
	normalized := strings.ToLower(titleIsContentFilteredReplacer.Replace(title))
	for _, filter := range filters {
		filter = strings.ToLower(strings.TrimSpace(filter))
		if filter == "" {
			continue
		}
		if filter == "[non-latino]" {
			for _, character := range title {
				if unicode.IsLetter(character) && int64(character) > 0x024F {
					return true
				}
			}
			continue
		}
		if filter == "[musica]" || filter == "[music]" {
			if isMusicRelease(normalized) {
				return true
			}
			continue
		}
		if filter == "[porno]" || filter == "[adulto]" {
			if isAdultRelease(normalized) {
				return true
			}
			continue
		}
		if ranges, ok := contentFilterRanges(filter); ok {
			for _, character := range title {
				code := int64(character)
				for _, bounds := range ranges {
					if code >= bounds[0] && code <= bounds[1] {
						return true
					}
				}
			}
			continue
		}
		if re, err := utils.CachedRegex(`\b` + regexp.QuoteMeta(filter) + `\b`); err == nil && re.MatchString(normalized) {
			return true
		}
	}
	return false
}

// normalizeLanguageCode canonicalises a language code.
func normalizeLanguageCode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "it", "ita", "italian":
		return "ita"
	case "en", "eng", "english":
		return "eng"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

// parseLanguageRequirements parses a language requirement, supporting both the
// legacy legacy JSON form (`[{"language": "ita", "required": true}]`) and a
// plain comma-separated list (`ita,eng`). Only entries with `required != false`
// are returned.
func parseLanguageRequirements(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &items); err == nil {
			result := []string{}
			for _, item := range items {
				var object map[string]json.RawMessage
				if err := json.Unmarshal(item, &object); err != nil {
					continue
				}
				required := true
				if rawRequired, ok := object["required"]; ok {
					var parsed bool
					if err := json.Unmarshal(rawRequired, &parsed); err == nil {
						required = parsed
					}
				}
				if !required {
					continue
				}
				rawLanguage, ok := object["language"]
				if !ok {
					continue
				}
				var language string
				if err := json.Unmarshal(rawLanguage, &language); err != nil {
					continue
				}
				normalized := normalizeLanguageCode(language)
				if normalized != "" {
					result = append(result, normalized)
				}
			}
			return result
		}
	}
	result := []string{}
	for _, value := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == ',' || r == '+' }) {
		normalized := normalizeLanguageCode(value)
		if normalized != "" {
			result = append(result, normalized)
		}
	}
	return result
}

// SanitizeLanguageRequirements cleans a stored `language_requirements`: drops
// empty/`-` entries and returns the canonical JSON form (or an empty string).
func SanitizeLanguageRequirements(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "-" {
		return ""
	}
	type entry struct {
		Language string `json:"language"`
		Required bool   `json:"required"`
	}
	entries := []entry{}
	if strings.HasPrefix(trimmed, "[") {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &items); err == nil {
			for _, item := range items {
				var object map[string]json.RawMessage
				if err := json.Unmarshal(item, &object); err != nil {
					continue
				}
				rawLanguage, ok := object["language"]
				if !ok {
					continue
				}
				var language string
				if err := json.Unmarshal(rawLanguage, &language); err != nil {
					continue
				}
				language = strings.TrimSpace(language)
				if language == "" || language == "-" {
					continue
				}
				required := false
				if rawRequired, ok := object["required"]; ok {
					var parsed bool
					if err := json.Unmarshal(rawRequired, &parsed); err == nil {
						required = parsed
					}
				}
				normalized := normalizeLanguageCode(language)
				if normalized == "" {
					continue
				}
				entries = append(entries, entry{Language: normalized, Required: required})
			}
		}
	} else {
		for _, value := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == ',' || r == '+' }) {
			value = strings.TrimSpace(value)
			if value == "" || value == "-" {
				continue
			}
			normalized := normalizeLanguageCode(value)
			if normalized == "" {
				continue
			}
			entries = append(entries, entry{Language: normalized, Required: true})
		}
	}
	if len(entries) == 0 {
		return ""
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// SanitizeSubtitleRequirements cleans a stored `subtitle_requirements` into a
// plain comma list.
func SanitizeSubtitleRequirements(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "-" {
		return ""
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return ""
		}
		languages := []string{}
		for _, item := range items {
			var language string
			if err := json.Unmarshal(item, &language); err != nil {
				var object map[string]json.RawMessage
				if err := json.Unmarshal(item, &object); err != nil {
					continue
				}
				rawLanguage, ok := object["language"]
				if !ok {
					continue
				}
				if err := json.Unmarshal(rawLanguage, &language); err != nil {
					continue
				}
			}
			language = strings.TrimSpace(language)
			if language == "" || language == "-" {
				continue
			}
			normalized := normalizeLanguageCode(language)
			if normalized != "" {
				languages = append(languages, normalized)
			}
		}
		return strings.Join(languages, ",")
	}
	return trimmed
}

// OpenConfigDB opens the shared `gextto_config.db` (used by the daemon, i18n
// and libtorrent) with the pragmas required for concurrent access: WAL journal
// mode and a busy timeout, so a concurrent writer waits instead of failing with
// `SQLITE_BUSY` and silently losing the update.
func OpenConfigDB(path string) (*sql.DB, error) {
	return OpenSQLite(path)
}

// OpenConfigDBWritable opens `gextto_config.db` for a save that may run next to
// another one (the series list and the movie list are saved independently): its
// transactions take the write lock at BEGIN, so the loser of the race waits for
// the busy timeout instead of failing at once when it upgrades a transaction it
// has already read in. See OpenSQLiteWritable.
func OpenConfigDBWritable(path string) (*sql.DB, error) {
	return OpenSQLiteWritable(path)
}

// loadConfigSetting reads one value from gextto_config.db. A missing key is an
// empty value, not an error: the caller may be reading a setting that has never
// been saved.
func loadConfigSetting(dataDir, key string) (string, error) {
	conn, err := OpenConfigDB(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var value string
	if err := conn.QueryRow("SELECT value FROM settings WHERE key=?1", key).Scan(&value); err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return value, nil
}

// CleanupMovieRequirements is a one-time cleanup of legacy/imported dirty movie
// requirement rows. It also folds the legacy «Lingue richieste» into the
// movie's single «Lingua»: when present the requirement decided alone, so the
// language becomes the required list and the requirement is cleared (the
// decision does not change). A subtitle requirement without a preferred
// subtitle language gives it one: «Sottotitoli obbligatori» is then just the
// switch on that language.
func CleanupMovieRequirements(dataDir string) error {
	path := filepath.Join(dataDir, "gextto_config.db")
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return nil
	}
	conn, err := OpenConfigDB(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	rows, err := conn.Query("SELECT id,COALESCE(language,''),COALESCE(subtitle,''),COALESCE(language_requirements,''),COALESCE(subtitle_requirements,'') FROM movies_config")
	if err != nil {
		return err
	}
	type requirementRow struct {
		id                 int64
		language, subtitle string
		languageReq        string
		subtitleReq        string
	}
	var entries []requirementRow
	for rows.Next() {
		var row requirementRow
		if err := rows.Scan(&row.id, &row.language, &row.subtitle, &row.languageReq, &row.subtitleReq); err != nil {
			continue
		}
		entries = append(entries, row)
	}
	rows.Close()
	for _, row := range entries {
		language := row.language
		if required := parseLanguageRequirements(SanitizeLanguageRequirements(row.languageReq)); len(required) > 0 {
			language = strings.Join(required, ",")
		}
		subtitleReq := SanitizeSubtitleRequirements(row.subtitleReq)
		subtitle := row.subtitle
		if strings.TrimSpace(subtitle) == "" && subtitleReq != "" {
			if required := parseLanguageRequirements(subtitleReq); len(required) > 0 {
				subtitle = strings.Join(required, ",")
			} else {
				subtitle = subtitleReq
			}
		}
		if language != row.language || subtitle != row.subtitle || row.languageReq != "" || subtitleReq != row.subtitleReq {
			if _, err := conn.Exec(
				"UPDATE movies_config SET language=?1, subtitle=?2, language_requirements='', subtitle_requirements=?3 WHERE id=?4",
				language, subtitle, subtitleReq, row.id,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

// DefaultConfig implements `impl Default for Config`.
func DefaultConfig() Config {
	dataDir, ok := os.LookupEnv("GEXTTO_DATA_DIR")
	if !ok {
		dataDir = "data"
	}
	listen, ok := os.LookupEnv("GEXTTO_LISTEN")
	if !ok {
		listen = constants.DefaultListen
	}
	engineListen, ok := os.LookupEnv("GEXTTO_ENGINE_LISTEN")
	if !ok {
		engineListen = constants.DefaultEngineListen
	}
	incompleteDir := filepath.Join(dataDir, "incomplete")
	trashPath := filepath.Join(dataDir, "trash")
	return Config{
		StateDir:                  filepath.Join(dataDir, constants.DefaultStateDir),
		DownloadDir:               filepath.Join(dataDir, "downloads"),
		DownloadTempDir:           &incompleteDir,
		ArchiveRoot:               nil,
		TrashPath:                 &trashPath,
		NotifyTelegram:            false,
		TelegramBotToken:          nil,
		TelegramChatID:            nil,
		NotifyWebhookURL:          nil,
		NotifyWebhookSecret:       nil,
		NotifyWebhookFormat:       "gextto",
		NotifyWebhookToken:        nil,
		NotifyWebhookUser:         nil,
		NotifyEmail:               false,
		EmailSMTP:                 "smtp.gmail.com:587",
		EmailFrom:                 nil,
		EmailTo:                   nil,
		EmailPassword:             nil,
		NotifyEventDownloads:      true,
		NotifyEventErrors:         true,
		NotifyEventHealth:         true,
		NotifyEventMaintenance:    true,
		NotifyCooldownMinutes:     30,
		CleanupUpgrades:           true,
		CleanupMinScoreDiff:       0,
		UpgradeMinScoreDiff:       200,
		StallAlternativeAfterMin:  30,
		StallAlternativeScoreDrop: 100,
		CleanupAction:             "move",
		Listen:                    listen,
		EngineListen:              engineListen,
		Active:                    true,
		DryRun:                    true,
		DataDir:                   dataDir,
		RefreshSecs:               constants.DefaultRefreshSecs,
		FeedURLs:                  []string{},
		Blacklist:                 defaultBlacklist(),
		ContentFilters:            []string{},
		SourceFilters:             []SourceFilter{},
		MaxReleaseAgeDays:         0,
		Series:                    []SeriesConfig{},
		Movies:                    []MovieConfig{},
		Settings:                  map[string]string{},
		Indexers:                  []IndexerConfig{},
		WebsearchEngines:          []string{},
		FlaresolverrURL:           nil,
		TmdbAPIKey:                nil,
		RenameEpisodes:            false,
		Transfer:                  DefaultTransferSettings(),
		RenameFormat:              defaultRenameFormatValue,
		RenameTemplate:            defaultRenameTemplateValue,
		RenameMovieTemplate:       defaultRenameMovieTemplateValue,
	}
}

// UnmarshalJSON reproduces the JSON JSON default attributes of
// `Config`: `blacklist`, `rename_format` and `rename_template`
// fall back to their defaults when the key is absent.
func (c *Config) UnmarshalJSON(data []byte) error {
	type configAlias Config
	// Start from the current value (the caller pre-fills DefaultConfig) so a
	// partial JSON file only overrides the keys it actually contains instead of
	// zeroing data_dir/listen/refresh_secs and the other defaults.
	decoded := configAlias(*c)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*c = Config(decoded)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if _, ok := raw["blacklist"]; !ok {
		c.Blacklist = defaultBlacklist()
	}
	if _, ok := raw["rename_format"]; !ok {
		c.RenameFormat = defaultRenameFormatValue
	}
	if _, ok := raw["rename_template"]; !ok {
		c.RenameTemplate = defaultRenameTemplateValue
	}
	if _, ok := raw["rename_movie_template"]; !ok {
		c.RenameMovieTemplate = defaultRenameMovieTemplateValue
	}
	if _, ok := raw["transfer"]; !ok {
		c.Transfer = DefaultTransferSettings()
	}
	return nil
}

// ScoreQuality applies the configured quality weights without requiring a full
// `Config`. Archive indexing uses this same primitive while it is handed a
// settings map rather than the complete runtime configuration.
func ScoreQuality(quality *models.Quality, settings map[string]string) int64 {
	return quality.ScoreWithSettings(settings)
}

// scoreAlgorithmVersion names the scorer and parser rules built into the code
// (default weights, audio tiers, tag recognition). Raise it whenever a change
// can move the score of an already archived release: the fingerprint then
// changes and the stored scores are recomputed before the next cycle, so a code
// change cannot masquerade as an upgrade either.
const scoreAlgorithmVersion = "2"

// ScoreWeightsFingerprint is a stable hash of every score-* setting and of the
// scorer version. The daemon compares it across restarts to detect a scoring
// change: stored quality scores are then recomputed so a weight edit cannot
// masquerade as an upgrade and trigger pointless re-downloads.
func (c *Config) ScoreWeightsFingerprint() string {
	keys := make([]string, 0, len(c.Settings))
	for key := range c.Settings {
		if strings.HasPrefix(strings.ToLower(key), "score_") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	hash := sha256.New()
	hash.Write([]byte("scorer=" + scoreAlgorithmVersion + "\n"))
	for _, key := range keys {
		hash.Write([]byte(key))
		hash.Write([]byte("="))
		hash.Write([]byte(c.Settings[key]))
		hash.Write([]byte("\n"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// TmdbLanguage returns the BCP-47 language used for TMDB API calls (e.g.
// `it-IT`).
func (c *Config) TmdbLanguage() string {
	if value, ok := c.Settings[settingTmdbLanguage]; ok {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return "it-IT"
}

// DelayMinutes is the delay profile: minutes a series (`series`) or movie
// (`movie`) release is held before grabbing. `0` disables the delay.
func (c *Config) DelayMinutes(kind string) int64 {
	key := "delay_torrent_minutes"
	if kind == "movie" {
		key = "delay_movies_minutes"
	}
	minutes := int64(0)
	if value, ok := c.Settings[key]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			minutes = parsed
		}
	}
	if minutes < 0 {
		return 0
	}
	return minutes
}

// DelayBypassScore is the score at or above which a release is grabbed
// immediately, bypassing the delay profile. `0` disables the bypass.
func (c *Config) DelayBypassScore() int64 {
	if value, ok := c.Settings[settingDelayBypassScore]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

// DefaultLanguage is the default language for acquisitions and rename fallback
// (e.g. `ita`).
func (c *Config) DefaultLanguage() string {
	if value, ok := c.Settings[settingDefaultLanguage]; ok {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return "ita"
}

// FeedMaxPages is the number of listing pages to fetch per feed (legacy
// `MAX_PAGES`, default 3). This used to be read from
// `stop_on_old_page_threshold`, which in legacy is a 0..1 ratio — a value like
// `0.8` could not parse as a page count and silently fell back to 3.
func (c *Config) FeedMaxPages() int {
	// The UI field "Feed pages to read" persists to
	// `stop_on_old_page_threshold` for backward compatibility, but that key
	// also carries the legacy 0..1 "old page ratio". Accept an integer page
	// count there and prefer the explicit `feed_max_pages` key when present.
	pages := numberSettingUint64(c.Settings, "feed_max_pages", 0)
	if pages == 0 {
		if raw, ok := c.Settings[settingStopOnOldPageThreshold]; ok {
			if parsed, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); err == nil && parsed >= 1 {
				pages = parsed
			}
		}
	}
	if pages == 0 {
		pages = 3
	}
	if pages > 10 {
		return 10
	}
	return int(pages)
}

// StopOnOldPageRatio is the legacy `stop_on_old_page_threshold`: ratio (0..=1)
// of old releases on a page above which the listing walk stops early. Only
// meaningful together with `max_release_age_days`.
func (c *Config) StopOnOldPageRatio() float64 {
	if value, ok := c.Settings[settingStopOnOldPageThreshold]; ok {
		if parsed, err := strconv.ParseFloat(value, 64); err == nil && parsed >= 0.0 && parsed <= 1.0 {
			return parsed
		}
	}
	return 0.8
}

// ShouldSearchTitlesInCycle reports whether the daemon's scheduled cycle
// should run the online title search fan-out across Torznab indexers.
//
// By default ("auto" or empty), when feeds are configured they provide the
// continuous stream of releases that populate the local SQLite archive; the
// cycle then queries the archive in milliseconds, skipping the multi-minute
// online sweep across dozens of series and movies. When no feeds are
// configured, title search runs so installations without RSS/HTML feeds can
// still discover releases on their Torznab indexers.
//
// The operator can override this with the `cycle_title_search` setting:
// - "never" / "no" / "false": never search titles online during cycles.
// - "always" / "yes" / "true": always search titles online during cycles.
// - "auto" (default): search titles online only if FeedURLs is empty.
func (c *Config) ShouldSearchTitlesInCycle() bool {
	mode := strings.ToLower(strings.TrimSpace(c.Settings[settingCycleTitleSearch]))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(c.Settings["title_search_in_cycle"]))
	}
	switch mode {
	case "always", "yes", "true", "1":
		return true
	case "never", "no", "false", "0":
		return false
	default:
		return len(c.FeedURLs) == 0
	}
}

// DebugEnabled reports whether to log debug-level diagnostics (legacy
// `debug_*`).
func (c *Config) DebugEnabled() bool {
	return configBoolSetting(mapValue(c.Settings, "debug_enabled")) ||
		configBoolSetting(mapValue(c.Settings, "debug_mode"))
}

// TvdbAPIKey returns TheTVDB API key, when configured.
func (c *Config) TvdbAPIKey() *string {
	if value, ok := c.Settings[settingTvdbApiKey]; ok {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return &trimmed
		}
	}
	return nil
}

// TvdbPin is the TheTVDB subscriber PIN, needed at login by the
// "user-supported" API keys (blank when not set).
func (c *Config) TvdbPin() string {
	return strings.TrimSpace(c.Settings[settingTvdbPin])
}

// TvdbLanguage is the preferred TVDB language (falls back to the default
// acquisition language).
func (c *Config) TvdbLanguage() string {
	if value, ok := c.Settings[settingTvdbLanguage]; ok {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return c.DefaultLanguage()
}

// RamdiskDir returns the configured RAM disk directory, when non-empty.
func (c *Config) RamdiskDir() *string {
	return configPathSetting(mapValue(c.Settings, "torrent_ramdisk_dir"))
}

// RamdiskEnabled is true when the RAM disk download tier is active. A
// configured directory enables it unless `libtorrent_ramdisk_enabled` is
// explicitly falsy.
func (c *Config) RamdiskEnabled() bool {
	explicitlyOff := false
	if value, ok := c.Settings[settingTorrentRamdiskEnabled]; ok {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", "no", "false", "0":
			explicitlyOff = true
		}
	}
	return !explicitlyOff && c.RamdiskDir() != nil
}

// TorrentPreallocate reports whether new downloads reserve their full size
// on disk up front (`storage_mode_allocate`) instead of growing sparsely.
// Default true: it avoids fragmentation on NAS/HDD and surfaces "no space"
// immediately. It can be overridden per add.
func (c *Config) TorrentPreallocate() bool {
	value, ok := c.Settings[settingTorrentPreallocate]
	if !ok {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "no", "false", "0", "off":
		return false
	}
	return true
}

// TorrentCopyDir is the optional folder where the `.torrent` file of
// every started torrent is copied (empty disables the copy).
func (c *Config) TorrentCopyDir() *string {
	return configPathSetting(mapValue(c.Settings, "torrent_copy_dir"))
}

// RamdiskThresholdBytes is the maximum size (bytes) for a single torrent
// admitted to the RAM disk.
func (c *Config) RamdiskThresholdBytes() uint64 {
	return gibSetting(c.Settings, "torrent_ramdisk_threshold_gb", 3.5)
}

// RamdiskMarginBytes is the free space (bytes) to keep on the RAM disk after a
// download finishes.
func (c *Config) RamdiskMarginBytes() uint64 {
	return gibSetting(c.Settings, "torrent_ramdisk_margin_gb", 0.5)
}

// RamdiskMinFreeBytes is the explicit free-space floor in bytes; `0` derives it
// from the margin.
func (c *Config) RamdiskMinFreeBytes() uint64 {
	if value, ok := c.Settings[settingTorrentRamdiskMinFreeBytes]; ok {
		if parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

// configBoolSetting implements `bool_setting`.
func configBoolSetting(value *string) bool {
	if value == nil {
		return false
	}
	return settingTruthy(*value)
}

// settingTruthy is the single reading of a yes/no setting: "yes", "true", "1"
// or "on", ignoring case and surrounding spaces. Before, each setting had its
// own variant (some case-sensitive, some accepting "on"), so the same stored
// value could be on for one feature and off for another.
func settingTruthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes", "true", "1", "on":
		return true
	default:
		return false
	}
}

// boolSettingOr implements `bool_setting_or`.
func boolSettingOr(settings map[string]string, key string, defaultValue bool) bool {
	if value, ok := settings[key]; ok {
		return configBoolSetting(&value)
	}
	return defaultValue
}

// configPathSetting implements `path_setting`.
func configPathSetting(value *string) *string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	result := *value
	return &result
}

// settingsText returns the stored value of a setting, or "".
func settingsText(settings map[string]string, key string) string {
	return settings[key]
}

// mapValue returns a pointer to the value stored under key, or nil.
func mapValue(settings map[string]string, key string) *string {
	if value, ok := settings[key]; ok {
		return &value
	}
	return nil
}

// configOptionalText returns the trimmed value of a setting, or nil when it is
// absent or empty: an empty notification channel is off, not an empty string.
func configOptionalText(settings map[string]string, key string) *string {
	value := strings.TrimSpace(settings[key])
	if value == "" {
		return nil
	}
	return &value
}

// configNotifyLanguage reads the language of the notification messages: empty
// means "follow the interface", and an unsupported code is ignored rather than
// silently switched to Italian.
func configNotifyLanguage(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case value == "":
		return ""
	case strings.HasPrefix(value, "it"), value == "ita":
		return "it"
	case strings.HasPrefix(value, "en"), value == "eng":
		return "en"
	case strings.HasPrefix(value, "de"), value == "deu":
		return "de"
	case strings.HasPrefix(value, "fr"), value == "fra":
		return "fr"
	case strings.HasPrefix(value, "es"), value == "spa":
		return "es"
	case strings.HasPrefix(value, "pl"), value == "pol":
		return "pl"
	default:
		return ""
	}
}

// numberSettingInt parses an integer setting, falling back to default.
func numberSettingInt(settings map[string]string, key string, defaultValue int64) int64 {
	if value, ok := settings[key]; ok {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// numberSettingUint64 parses an unsigned setting, falling back to default.
func numberSettingUint64(settings map[string]string, key string, defaultValue uint64) uint64 {
	if value, ok := settings[key]; ok {
		if parsed, err := strconv.ParseUint(value, 10, 64); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// numberSettingUint16 parses a port, falling back to default.
func numberSettingUint16(settings map[string]string, key string, defaultValue uint16) uint16 {
	if value, ok := settings[key]; ok {
		if parsed, err := strconv.ParseUint(value, 10, 16); err == nil {
			return uint16(parsed)
		}
	}
	return defaultValue
}

// numberSettingFloat parses a float setting, falling back to default.
func numberSettingFloat(settings map[string]string, key string, defaultValue float64) float64 {
	if value, ok := settings[key]; ok {
		if parsed, err := strconv.ParseFloat(value, 64); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// gibSetting reads a GiB-sized setting (e.g. `3.5`) and returns it as bytes.
func gibSetting(settings map[string]string, key string, defaultValue float64) uint64 {
	gib := defaultValue
	if value, ok := settings[key]; ok {
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			gib = parsed
		}
	}
	if gib <= 0.0 {
		return 0
	}
	const gibBytes = 1024.0 * 1024.0 * 1024.0
	// Saturate instead of overflowing the float->uint64 conversion for absurd
	// inputs (the conversion is otherwise implementation-defined).
	if gib >= float64(^uint64(0))/gibBytes {
		return ^uint64(0)
	}
	return uint64(gib * gibBytes)
}

// FindSeriesMatch finds the monitored series a release belongs to, honouring
// enabled state, ignored seasons and the configured season ranges.
func (c *Config) FindSeriesMatch(name string, season *int64) *SeriesConfig {
	normalized := NormalizeSeriesName(name)
	// The configured names are indexed once and reused while the series list
	// does not change: without it the tolerant pass re-normalised every name and
	// alias of the library for every release (milliseconds per release).
	index := configuredSeriesIndex(c.Series)
	return c.findSeriesMatchIndexed(normalized, season, index)
}

// findSeriesMatchIndexed is FindSeriesMatch with the prepared index. The
// eligibility rule (enabled, ignored seasons, allowed seasons) is the same one
// seasonAllowed implements, but it reads the bounds parsed when the index was
// built instead of splitting and parsing the specification for every release.
func (c *Config) findSeriesMatchIndexed(normalized string, season *int64, index *seriesNameIndex) *SeriesConfig {
	// Prefer an exact normalized name over a tolerant suffix match. This keeps
	// similarly named monitored series distinct (for example `Scrubs` and
	// `Scrubs 2026`) while still accepting release years and technical suffixes
	// when no exact configuration exists.
	for _, position := range index.exact[normalized] {
		series := &c.Series[position]
		if seriesEligible(series, &index.seasons[position], season) {
			return series
		}
	}
	rightKey := seriesNameKey(normalized)
	rightWords := strings.Fields(rightKey)
	rightDigits := hasASCIIDigit(rightKey)
	for position := range c.Series {
		series := &c.Series[position]
		if !seriesEligible(series, &index.seasons[position], season) {
			continue
		}
		for _, candidate := range index.candidates[position] {
			if seriesKeyWordsMatchDigits(candidate.key, rightKey, candidate.words, rightWords, candidate.digits, rightDigits) {
				return series
			}
		}
	}
	return nil
}

// seriesEligible is the FindSeriesMatch eligibility rule: the series must be
// enabled, the season must not be ignored, and it must be inside the configured
// season specification. `seasons` is that specification already parsed by
// parseSeasonBounds, which accepts exactly the grammar seasonAllowed accepts.
func seriesEligible(series *SeriesConfig, seasons *seriesSeasonBounds, season *int64) bool {
	if !series.Enabled {
		return false
	}
	if season == nil {
		return true
	}
	return !containsInt64(series.IgnoredSeasons, *season) && seasons.allows(*season)
}

// seriesNameIndex is the prepared form of the configured series list: the exact
// key of every name and alias, the comparison key with its words for the
// tolerant pass, and the parsed season specification used for eligibility.
type seriesNameIndex struct {
	fingerprint uint64
	count       int
	exact       map[string][]int32
	candidates  [][]seriesCandidateKey
	seasons     []seriesSeasonBounds
}

// seriesCandidateKey is one configured name or alias, ready to be compared with
// a release name. The digit flag is what seriesKeyWordsMatch needs for the leet
// fold; it is computed here because the tolerant pass compares one release
// against every configured name and alias.
type seriesCandidateKey struct {
	key    string
	words  []string
	digits bool
}

var (
	seriesNameIndexMu    sync.Mutex
	seriesNameIndexCache *seriesNameIndex
)

// configuredSeriesIndex returns the index for the given series list, rebuilding
// it only when the list content changed. The fingerprint makes the cache safe
// against in-place edits of a Config (a handler appending a series), which a
// pointer-keyed cache would miss.
func configuredSeriesIndex(series []SeriesConfig) *seriesNameIndex {
	fingerprint := seriesFingerprint(series)
	seriesNameIndexMu.Lock()
	defer seriesNameIndexMu.Unlock()
	if cached := seriesNameIndexCache; cached != nil && cached.fingerprint == fingerprint && cached.count == len(series) {
		return cached
	}
	index := buildSeriesNameIndex(series, fingerprint)
	seriesNameIndexCache = index
	return index
}

// buildSeriesNameIndex prepares every configured name and alias.
func buildSeriesNameIndex(series []SeriesConfig, fingerprint uint64) *seriesNameIndex {
	index := &seriesNameIndex{
		fingerprint: fingerprint,
		count:       len(series),
		exact:       make(map[string][]int32, len(series)),
		candidates:  make([][]seriesCandidateKey, len(series)),
		seasons:     make([]seriesSeasonBounds, len(series)),
	}
	for position := range series {
		values := make([]string, 0, len(series[position].MatchAliases())+1)
		values = append(values, series[position].Name)
		values = append(values, series[position].MatchAliases()...)
		pairs := make([]seriesCandidateKey, 0, len(values))
		for _, value := range values {
			index.exact[NormalizeSeriesName(value)] = append(index.exact[NormalizeSeriesName(value)], int32(position))
			key := seriesNameKey(value)
			pairs = append(pairs, seriesCandidateKey{key: key, words: strings.Fields(key), digits: hasASCIIDigit(key)})
		}
		index.candidates[position] = pairs
		index.seasons[position] = parseSeasonBounds(series[position].Seasons)
	}
	return index
}

// seriesFingerprintSeed seeds the per-string hash of the index fingerprint. One
// seed per process is enough: the fingerprint only lives in memory, but it must
// be stable across calls, so it cannot be re-seeded per lookup.
var seriesFingerprintSeed = maphash.MakeSeed()

// seriesFingerprint hashes the fields the match depends on: the names, the
// aliases and the season filters that decide whether a series is eligible. It
// costs one pass over the configured names and is paid once per lookup, so each
// string goes through maphash.String — the runtime's seeded hash, several times
// cheaper than walking the bytes here for the short names of a library — and the
// per-string hashes are folded in order with the FNV step.
func seriesFingerprint(series []SeriesConfig) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	hash := uint64(offset)
	add := func(value string) {
		hash = (hash ^ maphash.String(seriesFingerprintSeed, value)) * prime
	}
	for position := range series {
		entry := &series[position]
		add(entry.Name)
		add(entry.Seasons)
		// The enabled flag and the ignored seasons are folded without a hash
		// call: they are tiny values, and a maphash.String call for the "1"/"0"
		// of every series was a visible share of the pass.
		if entry.Enabled {
			hash = (hash ^ enabledFingerprintMarker) * prime
		} else {
			hash = (hash ^ disabledFingerprintMarker) * prime
		}
		for _, season := range entry.IgnoredSeasons {
			hash = (hash ^ uint64(season) ^ ignoredSeasonFingerprintMarker) * prime
		}
		for _, alias := range entry.MatchAliases() {
			add(alias)
		}
	}
	return hash
}

const (
	enabledFingerprintMarker       = 0x9e3779b97f4a7c15
	disabledFingerprintMarker      = 0x517cc1b727220a95
	ignoredSeasonFingerprintMarker = 0x2545f4914f6cdd1d
)

// FindSeriesByName finds a configured series by name/alias ignoring the
// monitored season and enabled filters. Used to rename/operate on
// already-archived files, which must not be skipped just because their season
// is not monitored.
func (c *Config) FindSeriesByName(name string) *SeriesConfig {
	normalized := NormalizeSeriesName(name)
	for index := range c.Series {
		series := &c.Series[index]
		if SeriesNamesMatch(series.Name, normalized) {
			return series
		}
		for _, alias := range series.MatchAliases() {
			if SeriesNamesMatch(alias, normalized) {
				return series
			}
		}
	}
	return nil
}

// ResolveArchivePath is the effective archive folder of a series: `archive_path`
// when configured, otherwise a subfolder of `archive_root` whose name matches
// the series (or an alias). Port of the legacy auto-detect: it serves both the
// download destination and the on-disk file scan.
func (c *Config) ResolveArchivePath(series *SeriesConfig) *string {
	configured := strings.TrimSpace(series.ArchivePath)
	if configured != "" {
		return &configured
	}
	if c.ArchiveRoot == nil {
		return nil
	}
	root := *c.ArchiveRoot
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var candidates []string
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			continue
		}
		name := entry.Name()
		matches := SeriesNamesMatch(series.Name, name)
		if !matches {
			for _, alias := range series.MatchAliases() {
				if SeriesNamesMatch(alias, name) {
					matches = true
					break
				}
			}
		}
		if matches {
			candidates = append(candidates, path)
		}
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return nil
	}
	return &candidates[0]
}

// ResolveTrashPath returns the configured trash directory or a safe default
// under DataDir ("trash") when no path was explicitly configured.
func (c *Config) ResolveTrashPath() string {
	if c.TrashPath != nil && strings.TrimSpace(*c.TrashPath) != "" {
		return *c.TrashPath
	}
	return filepath.Join(c.DataDir, "trash")
}

// seasonAllowed parses a season specification like `1,3-4,7+` or `*`.
func seasonAllowed(specification string, season int64) bool {
	specification = strings.TrimSpace(specification)
	if specification == "" || specification == "*" {
		return true
	}
	for _, part := range strings.Split(specification, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasSuffix(part, "+") {
			if minimum, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(part, "+")), 10, 64); err == nil {
				if season >= minimum {
					return true
				}
				continue
			}
		}
		if startText, endText, found := strings.Cut(part, "-"); found {
			start, startErr := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
			end, endErr := strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
			if startErr == nil && endErr == nil {
				if season >= start && season <= end {
					return true
				}
				continue
			}
		}
		if value, err := strconv.ParseInt(part, 10, 64); err == nil && value == season {
			return true
		}
	}
	return false
}

// seasonRange is one inclusive span of a season specification. `to` is
// math.MaxInt64 for the open `N+` form.
type seasonRange struct {
	from int64
	to   int64
}

// seriesSeasonBounds is a season specification already parsed: the form
// seasonAllowed evaluates for every release, prepared once when the series
// index is built. `all` covers the empty specification and `*`.
type seriesSeasonBounds struct {
	all    bool
	ranges []seasonRange
}

// allows reports whether a season is inside the specification. It is the same
// answer seasonAllowed gives for the same text (see TestSeasonBoundsMatchSeasonAllowed).
func (bounds seriesSeasonBounds) allows(season int64) bool {
	if bounds.all {
		return true
	}
	for _, span := range bounds.ranges {
		if season >= span.from && season <= span.to {
			return true
		}
	}
	return false
}

// parseSeasonBounds parses a season specification with the grammar of
// seasonAllowed: an empty specification or `*` allows everything, then any
// number of comma-separated parts, each `N`, `N-M` or `N+`. Parts that do not
// parse are skipped, exactly as seasonAllowed skips them.
func parseSeasonBounds(specification string) seriesSeasonBounds {
	specification = strings.TrimSpace(specification)
	if specification == "" || specification == "*" {
		return seriesSeasonBounds{all: true}
	}
	var bounds seriesSeasonBounds
	for _, part := range strings.Split(specification, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasSuffix(part, "+") {
			if minimum, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(part, "+")), 10, 64); err == nil {
				bounds.ranges = append(bounds.ranges, seasonRange{from: minimum, to: math.MaxInt64})
				continue
			}
		}
		if startText, endText, found := strings.Cut(part, "-"); found {
			start, startErr := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
			end, endErr := strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
			if startErr == nil && endErr == nil {
				bounds.ranges = append(bounds.ranges, seasonRange{from: start, to: end})
				continue
			}
		}
		if value, err := strconv.ParseInt(part, 10, 64); err == nil {
			bounds.ranges = append(bounds.ranges, seasonRange{from: value, to: value})
		}
	}
	return bounds
}

// SeasonAllowedForScan is the static season-range check for archive scans.
func SeasonAllowedForScan(specification string, season int64) bool {
	return seasonAllowed(specification, season)
}

// containsInt64 reports whether values contains needle.
func containsInt64(values []int64, needle int64) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

// hasWordToken reports whether at least one token carries a letter, so a title
// made of digits alone ("3") can never identify a film.
func hasWordToken(words []string) bool {
	for _, word := range words {
		for _, r := range word {
			if unicode.IsLetter(r) {
				return true
			}
		}
	}
	return false
}

// movieIndexerAliasLimit is how many alternative titles of one film are sent
// to the indexers in the automatic cycle and by «Cerca». Searching every title
// TMDB lists (up to forty) would turn one film into forty requests per cycle,
// with almost the same results each time.
// movieIndexerAliasLimit is how many alternative titles of one film are used
// when TMDB's per-language titles were never read: the alias list is the only
// source then, and searching every entry (up to forty) would turn one film into
// forty requests per cycle.
const movieIndexerAliasLimit = 4

// movieIndexerTitles returns the names a film is searched under on the
// indexers, in order: the monitored name, the original title (the original
// language), the title in the language chosen for the film and the English one.
// The other localizations TMDB knows are not worth a query of their own: they
// stay in Aliases for the release match and the archive. Empty and repeated
// values are dropped.
func movieIndexerTitles(movie *MovieConfig) []string {
	if movie == nil {
		return nil
	}
	titles := make([]string, 0, 4)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		for _, existing := range titles {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		titles = append(titles, value)
	}
	add(movie.Name)
	add(movie.OriginalTitle)
	translated := false
	if movie.TitleTranslations != nil {
		language := movieEffectiveLanguage(movie)
		if index := strings.IndexByte(language, ','); index > 0 {
			language = language[:index]
		}
		if canonical := canonicalAudioLanguage(language); canonical != "" {
			if title := movie.TitleTranslations[canonical]; title != "" {
				add(title)
				translated = true
			}
		}
		if title := movie.TitleTranslations["en"]; title != "" {
			add(title)
			translated = true
		}
	}
	if !translated {
		// The per-language titles were never read (or TMDB has none): the
		// aliases are the best remaining names, and refreshMovieAlias puts the
		// English title first.
		for index, alias := range movie.Aliases {
			if index >= movieIndexerAliasLimit {
				break
			}
			add(alias)
		}
	}
	return titles
}

// seriesIndexerAliasLimit is how many aliases of one series are sent to the
// indexers on top of the monitored name. The eD2k search already asks every
// alias; on the indexers each title is a separate query against a manager that
// answers in seconds, so a series with a long alias list must not turn one
// episode into a dozen requests.
const seriesIndexerAliasLimit = 4

// seriesIndexerTitles returns the names a series is searched under on the
// indexers, in order: the monitored name first, then its aliases. The monitored
// name goes first because the caller also sends it to the web engines, which is
// the slowest and broadest source. A series with no aliases returns one title,
// so the single-query path stays exactly as it was. Empty and repeated values
// are dropped.
func seriesIndexerTitles(series *SeriesConfig) []string {
	if series == nil {
		return nil
	}
	titles := make([]string, 0, 1+seriesIndexerAliasLimit)
	add := func(value string) bool {
		value = strings.TrimSpace(value)
		if value == "" {
			return false
		}
		for _, existing := range titles {
			if strings.EqualFold(existing, value) {
				return false
			}
		}
		titles = append(titles, value)
		return true
	}
	add(series.Name)
	aliases := 0
	for _, alias := range series.MatchAliases() {
		if aliases >= seriesIndexerAliasLimit {
			break
		}
		if add(alias) {
			aliases++
		}
	}
	return titles
}

// movieArchiveTitles returns every name the film is known by, for the local
// archive search: the monitored name, the original title, all the alternative
// titles and every localized title TMDB supplied. A local query is cheap, so
// here completeness beats a short list.
func movieArchiveTitles(movie *MovieConfig) []string {
	if movie == nil {
		return nil
	}
	titles := make([]string, 0, 2+len(movie.Aliases)+len(movie.TitleTranslations))
	seen := map[string]struct{}{}
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		titles = append(titles, value)
	}
	add(movie.Name)
	add(movie.OriginalTitle)
	for _, alias := range movie.Aliases {
		add(alias)
	}
	for _, title := range movie.TitleTranslations {
		add(title)
	}
	return titles
}

// movieTitleSpecificity is the number of words of the monitored title that the
// release name opens with, or 0 when the film does not match.
//
// The comparison is the one Sonarr and Radarr make: a release carries the
// title at its beginning, so the whole title is compared, word by word, with
// the start of the name, exactly as `SeriesService.FindByTitleInexact` finds a
// series and `MovieService.FindByTitle` requires a movie's clean title to be
// the release's own title. Looking for the words anywhere in the name instead
// made a film match any release that happened to carry one of its words — a
// character's name, an alias — even when the release was of another film.
//
// When a release satisfies more than one monitored movie because one name is
// part of another ("Example Saga" and "Example Saga Chapter Two"), the caller
// keeps the highest value: the longer title wins, as the leftmost-and-longest
// rule does in Sonarr.
func movieTitleSpecificity(movie *MovieConfig, title string) int {
	release := newReleaseTitleShape(title)
	return movieTitleMatchFor(movie, &release).words
}

// releaseTitleShape is one release name reduced for the movie match: the words
// a title has to open, and the words of its clean name — the name the release
// gives the film, before the tags. A cycle compares the same release with every
// monitored film, so the reduction is done once (see FindMovieMatch); the clean
// name is computed only when the cheap checks cannot decide.
type releaseTitleShape struct {
	title     string
	words     []string
	clean     []string
	cleanDone bool
}

func newReleaseTitleShape(title string) releaseTitleShape {
	return releaseTitleShape{title: title, words: releaseTitleWords(title)}
}

// cleanWords is the release name cut where the film name ends: at the year or
// at the first technical token ("Coyote vs. Acme (2026) DCPRip 1080p" is the
// film "Coyote vs. Acme", whatever labels follow).
func (s *releaseTitleShape) cleanWords() []string {
	if !s.cleanDone {
		s.cleanDone = true
		s.clean = cleanMovieTitleWords(s.title)
	}
	return s.clean
}

// cleanMovieTitleWords reduces the name an indexer gives the film: the words
// before the year or the first technical token, with the same leading tags a
// release name may carry.
func cleanMovieTitleWords(title string) []string {
	words := movieTitleWords(utils.ExtractCleanMovieName(title))
	for len(words) > 1 && isLeadingReleaseTag(words[0]) {
		words = words[1:]
	}
	return words
}

// movieTitleMatch is how well a release name fits a monitored film: the number
// of title words it opens with, and the kind of title that matched. Radarr
// looks for the monitored name and the original title first, and only then
// gives the alternative titles and the translations a chance: two films of the
// library can carry the same name in different languages (the Italian title of
// one is an alternative title of the other), and the film named by the release
// itself must win.
type movieTitleMatch struct {
	words int
	tier  int
}

// movieTitleMatchFor finds the best title of the film the release name opens
// with. Tiers, the order Radarr tries them in: 0 = the monitored name, 1 = the
// original title, 2 = an alternative title, 3 = a translation.
func movieTitleMatchFor(movie *MovieConfig, release *releaseTitleShape) movieTitleMatch {
	best := movieTitleMatch{}
	if len(release.words) == 0 {
		return best
	}
	// No slice is built per call: this runs for every release against every
	// monitored film, and the per-call lists were a tenth of a cycle's
	// allocations.
	consider := func(value string, tier int) {
		words, usable := libraryTitleWords(value)
		if !usable || !wordsOpenTitle(release.words, words) {
			return
		}
		if !titleEndsOnReleaseTag(movie, release, words) {
			return
		}
		candidate := movieTitleMatch{words: len(words), tier: tier}
		if candidate.betterThan(best) {
			best = candidate
		}
	}
	consider(movie.Name, 0)
	consider(movie.OriginalTitle, 1)
	for _, alias := range movie.Aliases {
		consider(alias, 2)
	}
	for _, title := range movie.TitleTranslations {
		consider(title, 3)
	}
	return best
}

// libraryTitleWordsCache holds the reduction of the library's film titles:
// they change only with the configuration, while a cycle compares each of
// tens of thousands of releases with every name, alias and translation of
// every monitored film. Reducing them again for each release was a third of
// the CPU of a search cycle. The slices are shared: callers only read them.
var (
	libraryTitleWordsCache sync.Map // string -> libraryTitle
	libraryTitleWordsCount atomic.Int64
)

// libraryTitleWordsLimit bounds the cache: titles that left the library stay
// until it is cleared, which happens once it holds this many.
const libraryTitleWordsLimit = 20000

type libraryTitle struct {
	words  []string
	usable bool
}

// libraryTitleWords is movieTitleWords for a library title, cached; usable is
// false for a title with no word to match (empty, or only symbols).
func libraryTitleWords(value string) ([]string, bool) {
	if cached, ok := libraryTitleWordsCache.Load(value); ok {
		title := cached.(libraryTitle)
		return title.words, title.usable
	}
	words := movieTitleWords(value)
	title := libraryTitle{words: words, usable: len(words) > 0 && hasWordToken(words)}
	if libraryTitleWordsCount.Add(1) > libraryTitleWordsLimit {
		libraryTitleWordsCache.Clear()
		libraryTitleWordsCount.Store(1)
	}
	libraryTitleWordsCache.Store(value, title)
	return title.words, title.usable
}

// betterThan keeps a longer title first (so a short name cannot take the
// releases of a longer film) and, at the same length, the film's own name over
// an alternative title or a translation.
func (match movieTitleMatch) betterThan(other movieTitleMatch) bool {
	if match.words != other.words {
		return match.words > other.words
	}
	return match.tier < other.tier
}

// movieTitleWords reduces a title to the words the movie match compares:
// articles are dropped and accents folded (the same reduction the series match
// uses), punctuation becomes a separator, a bracketed year is removed and "&"
// reads as "and", the way a release spells it.
func movieTitleWords(value string) []string {
	words := strings.Fields(matchingName(stripYearTokens(NormalizeSeriesName(value))))
	kept := make([]string, 0, len(words))
	for _, word := range words {
		if word == "and" {
			continue
		}
		kept = append(kept, word)
	}
	return kept
}

// releaseTitleWords reduces a release name to the words its title starts with:
// the tags an indexer puts in front of the title (a bracketed group such as
// "[ITA] Title", a language or a resolution) are skipped, then the name is
// reduced like a title.
func releaseTitleWords(value string) []string {
	words := movieTitleWords(value)
	for len(words) > 1 && isLeadingReleaseTag(words[0]) {
		words = words[1:]
	}
	return words
}

// wordsOpenTitle reports whether title are the first words of the release name.
// A plural ("Minion" against "Minions") does not break it, as in the series
// match.
func wordsOpenTitle(release, title []string) bool {
	if len(title) > len(release) {
		return false
	}
	for index, word := range title {
		if !tokenEqualsOrPlural(word, release[index]) {
			return false
		}
	}
	return true
}

// titleEndsOnReleaseTag reports whether the matched title really ends where
// its words end: the release stops there, the next word is a technical tag, it
// is a second title of the same film, or the name the release gives the film is
// the title itself (what follows is then a label, not part of a name).
//
// Without this boundary a film whose (article-less) title is the first word of
// another film's name took that film's releases: "The Beast" reduced to
// "beast" and matched "Beast.Race.2026…", a different film, which was then
// downloaded in its place. A release ends a title on a separator — a year, a
// resolution, a source, a codec, a language, an edition — never in the middle
// of a name.
func titleEndsOnReleaseTag(movie *MovieConfig, release *releaseTitleShape, matched []string) bool {
	rest := release.words[len(matched):]
	if len(rest) == 0 || isReleaseTagWord(rest[0]) {
		return true
	}
	if movieTitleOpensAnotherTitle(movie, rest) {
		return true
	}
	return tokensMatchWords(matched, release.cleanWords())
}

// movieTitleOpensAnotherTitle reports whether the words left after a matched
// title open another title of the same film. A release can spell two of them
// one after the other — "Vita da vampiro - What We Do in the Shadows (2014)" —
// so the second one is a boundary like a tag is.
func movieTitleOpensAnotherTitle(movie *MovieConfig, words []string) bool {
	consider := func(value string) bool {
		titleWords, usable := libraryTitleWords(value)
		return usable && wordsOpenTitle(words, titleWords)
	}
	if consider(movie.Name) || consider(movie.OriginalTitle) {
		return true
	}
	for _, alias := range movie.Aliases {
		if consider(alias) {
			return true
		}
	}
	for _, title := range movie.TitleTranslations {
		if consider(title) {
			return true
		}
	}
	return false
}

// isReleaseTagWord reports whether a release word is a technical tag, the kind
// of token that closes a title in a release name. It is broader than
// isLeadingReleaseTag, which only skips the tags an indexer puts in front of a
// title: every tag a release can carry after a title also closes it.
func isReleaseTagWord(word string) bool {
	if isLeadingReleaseTag(word) || isReleaseSuffixWord(word) {
		return true
	}
	// A tag that carries a number: a resolution ("1080p"), a codec ("h264"),
	// an audio one ("dd5", "aac2"), a bit depth ("10bit"). A bare number is
	// not one: "Beast 2" is the second film, not the first one.
	if len(word) >= 3 && hasASCIIDigit(word) {
		return true
	}
	switch word {
	// High dynamic range and picture shape.
	case "hdr", "hdr10", "sdr", "dv", "dolby", "vision", "3d", "hfr", "hd", "fhd",
		"hdready", "4k", "uhd":
		return true
	// Source, release kind and streaming service.
	case "dl", "webdl", "webrip", "webmux", "dlmux", "bluray", "bd", "bdrip",
		"brrip", "bdremux", "remux", "hdtv", "pdtv", "dvd", "dvdrip", "dvdscr",
		"hdrip", "rip", "cam", "camrip", "hdcam", "ts", "hdts", "tc", "telesync",
		"telecine", "scr", "screener", "tsscreener", "satrip", "dcp", "dcprip",
		"iptv", "vod", "amzn", "dsnp", "atvp", "nf", "hmax", "max", "pcok",
		"stan", "itunes", "vudu", "hq":
		return true
	// Video codec.
	case "x264", "x265", "h264", "h265", "hevc", "avc", "av1", "vp9", "xvid",
		"divx", "mpeg2", "mpeg":
		return true
	// Audio codec.
	case "aac", "aac2", "aac5", "ac3", "eac3", "dd", "dd2", "dd5", "ddp", "ddp2",
		"ddp5", "dts", "dtshd", "truehd", "atmos", "flac", "mp3", "opus", "lpcm",
		"pcm", "dual":
		return true
	// Language names spelled in full.
	case "italian", "italiano", "english", "inglese", "spanish", "german",
		"french", "russian", "polish", "portuguese", "chinese", "japanese",
		"korean", "dutch", "norwegian", "swedish", "danish", "finnish",
		"turkish", "hindi", "arabic", "hebrew", "czech", "hungarian", "romanian",
		"greek", "thai", "indonesian", "malay", "multi", "multisub", "sub",
		"subs", "subbed", "dubbed":
		return true
	// Language and subtitle markers of the releases that are not in English.
	case "latino", "castellano", "dublado", "legendado", "nordic", "vostfr",
		"truefrench", "vff", "vfq", "vost", "plsub", "engsub", "subita",
		"subeng", "ita":
		return true
	// Edition and release revision.
	case "extended", "theatrical", "unrated", "remastered", "restored",
		"director", "directors", "cut", "imax", "criterion", "special",
		"collectors", "anniversary", "proper", "repack", "rerip", "real",
		"internal", "limited", "uncut":
		return true
	// Container extension.
	case "mkv", "mp4", "avi", "m4v", "wmv", "mov":
		return true
	}
	return false
}

// isLeadingReleaseTag reports whether a word is a tag an indexer puts before a
// title, not part of it. Only unambiguous words are listed — a language, a
// quality, a source, a codec — never a word that could name a film ("It", "Up",
// "Her"). A year is not a tag either: a film can be titled with one ("1917",
// "2012").
func isLeadingReleaseTag(word string) bool {
	switch word {
	case "ita", "italian", "italiano", "eng", "english",
		"jpn", "japanese", "kor", "korean", "spa", "spanish", "ger", "german",
		"fre", "french", "rus", "russian", "pol", "polish", "por", "portuguese",
		"chi", "chinese", "sub", "subs", "multisub", "multi", "dual",
		"1080p", "2160p", "720p", "576p", "480p", "360p", "4k", "uhd",
		"hdtv", "web", "webdl", "webrip", "bluray", "bdrip", "brrip", "dvdrip",
		"remux", "x264", "x265", "h264", "h265", "hevc", "avc", "aac", "ac3",
		"dts", "mp3":
		return true
	}
	return false
}

// movieTitleMatches is true when the release name opens with the monitored
// title (name, original title, an alternative title or a translation).
func movieTitleMatches(movie *MovieConfig, title string) bool {
	return movieTitleSpecificity(movie, title) > 0
}

// movieExcluded reports whether any exclusion word appears in the title.
func movieExcluded(movie *MovieConfig, title string) bool {
	if movie.Exclude == "" {
		return false
	}
	lowered := strings.ToLower(title)
	for _, word := range strings.Split(movie.Exclude, ",") {
		word = strings.TrimSpace(word)
		if word != "" && strings.Contains(lowered, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// FindMovieMatch finds the monitored movie matching title and year.
func (c *Config) FindMovieMatch(title string, year *int64) *MovieConfig {
	// legacy rejects obvious non-movies before matching (episodes, sport,
	// wrestling, magazines, videogames, console ROMs, some music).
	if !PassesMovieFilter(title) {
		return nil
	}
	release := newReleaseTitleShape(title)
	if len(release.words) == 0 {
		return nil
	}
	var matched *MovieConfig
	best := movieTitleMatch{}
	for index := range c.Movies {
		movie := &c.Movies[index]
		if !movie.Enabled || movieExcluded(movie, title) {
			continue
		}
		match := movieTitleMatchFor(movie, &release)
		if match.words == 0 {
			continue
		}
		configuredYear, err := strconv.ParseInt(strings.TrimSpace(movie.Year), 10, 64)
		if err != nil {
			continue
		}
		if year == nil || absInt64(*year-configuredYear) > 1 {
			continue
		}
		// A release can satisfy more than one monitored movie when one name is
		// part of another: keep the most specific one, so a short name cannot
		// take the releases of a longer film. At the same length the film's own
		// name wins over an alternative title.
		if match.betterThan(best) {
			best = match
			matched = movie
		}
	}
	return matched
}

// FindMovieMatchManual is like `FindMovieMatch`, but for manual queueing
// (archive, search, feed results): the title must match, while the year is
// optional. If both years are present they must stay within ±1; if the movie or
// release year is missing the match is accepted, so a monitored movie is not
// rejected with "film non monitorato".
func (c *Config) FindMovieMatchManual(title string, year *int64) *MovieConfig {
	if !PassesMovieFilter(title) {
		return nil
	}
	release := newReleaseTitleShape(title)
	if len(release.words) == 0 {
		return nil
	}
	var matched *MovieConfig
	best := movieTitleMatch{}
	for index := range c.Movies {
		movie := &c.Movies[index]
		if !movie.Enabled || movieExcluded(movie, title) {
			continue
		}
		match := movieTitleMatchFor(movie, &release)
		if match.words == 0 {
			continue
		}
		configuredYear, err := strconv.ParseInt(strings.TrimSpace(movie.Year), 10, 64)
		if err == nil && year != nil && absInt64(*year-configuredYear) > 1 {
			continue
		}
		// Same rule as FindMovieMatch: the most specific name wins, so a short
		// name cannot take the releases of a longer film, and the film's own
		// name wins over an alternative title.
		if match.betterThan(best) {
			best = match
			matched = movie
		}
	}
	return matched
}

// FindMovieMatchForRelease resolves a monitored movie from a collected
// release. Prowlarr supplies TmdbID in its native JSON response; use that
// authoritative identifier before the title/year fallback, because release
// titles frequently omit the theatrical year.
func (c *Config) FindMovieMatchForRelease(release *models.Release, manual bool) *MovieConfig {
	if release == nil {
		return nil
	}
	if tmdbID := strings.TrimSpace(release.TmdbID); tmdbID != "" {
		for index := range c.Movies {
			movie := &c.Movies[index]
			if movie.Enabled && strings.TrimSpace(movie.TmdbID) == tmdbID {
				return movie
			}
		}
	}
	if manual {
		return c.FindMovieMatchManual(release.Title, release.Year)
	}
	return c.FindMovieMatch(release.Title, release.Year)
}

// absInt64 returns the absolute value of value.
func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// resolutionPixels parses a numeric resolution label (e.g. "1080p").
func resolutionPixels(value string) (int64, bool) {
	parsed, err := strconv.ParseInt(strings.TrimRight(value, "p"), 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// resolutionAllowed implements the legacy resolution-range semantics.
func resolutionAllowed(quality *models.Quality, requirement string) bool {
	requirement = strings.ToLower(requirement)
	resolution := func(value string) *int64 {
		for _, candidate := range []string{"2160p", "1080p", "720p", "576p", "480p", "360p"} {
			if strings.Contains(value, candidate) {
				if parsed, ok := resolutionPixels(candidate); ok {
					return &parsed
				}
				return nil
			}
		}
		return nil
	}
	actual, actualOK := resolutionPixels(quality.Resolution)
	var actualPtr *int64
	if actualOK {
		actualPtr = &actual
	}
	var minimum, maximum *int64
	if strings.HasPrefix(strings.TrimLeft(requirement, " \t\r\n\v\f"), "<") {
		maximum = resolution(requirement)
	} else if startText, endText, found := strings.Cut(requirement, "-"); found {
		minimum = resolution(startText)
		maximum = resolution(endText)
	} else {
		minimum = resolution(requirement)
	}
	if minimum != nil && (actualPtr == nil || *actualPtr < *minimum) {
		return false
	}
	if maximum != nil && (actualPtr == nil || *actualPtr > *maximum) {
		return false
	}
	return true
}

// languageSubtitleAllowed checks the requested language list and the optional
// subtitle flag.
func languageSubtitleAllowed(quality *models.Quality, language string, subtitle string) bool {
	requested := []string{}
	for _, value := range strings.Split(language, ",") {
		normalized := normalizeLanguageCode(value)
		// These are UI/configuration sentinels, not literal audio language
		// codes.  Treating `any` as a required language made the v2
		// "Qualsiasi" option reject every release.
		if normalized == "any" || normalized == "*" || normalized == "none" || normalized == "custom" {
			continue
		}
		if normalized != "" {
			requested = append(requested, normalized)
		}
	}
	if len(requested) > 0 {
		detected := []string{}
		if len(quality.Languages) == 0 {
			detected = append(detected, normalizeLanguageCode(quality.Language))
		} else {
			for _, value := range quality.Languages {
				detected = append(detected, normalizeLanguageCode(value))
			}
		}
		// «multi» is not a language: the profile editor no longer offers it
		// (a title asks for the languages it wants), but a profile saved by an
		// earlier version still carries it, and it keeps meaning the release
		// declares more than one audio language.
		if len(requested) == 1 && requested[0] == "multi" {
			return len(detected) > 1
		}
		found := false
		for _, value := range detected {
			for _, wanted := range requested {
				if value == wanted {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false
		}
	}
	switch strings.ToLower(subtitle) {
	case "yes", "true", "1":
		if !quality.HasSubtitle {
			return false
		}
	}
	return true
}

// QualityAllowed implements the legacy resolution/language/subtitle checks,
// kept static for compatibility with tests and callers that have no `Config`.
func QualityAllowed(quality *models.Quality, requirement string, language string, subtitle string) bool {
	return resolutionAllowed(quality, requirement) &&
		languageSubtitleAllowed(quality, language, subtitle)
}

// qualityAllowedWithList is the title variant: an explicit accepted-resolution
// list from the quality profile wins over the legacy single expression.
func qualityAllowedWithList(quality *models.Quality, list []string, requirement, language, subtitle string) bool {
	return resolutionInList(quality, list, requirement) &&
		languageSubtitleAllowed(quality, language, subtitle)
}

// AudioAllowed applies the per-title minimum audio group and channel layout.
// The empty value (the UI "Qualsiasi") accepts every audio track, so existing
// titles keep their behaviour. A title with a requirement rejects releases
// whose track is below it; a missing or unrecognised track never guesses.
func AudioAllowed(quality *models.Quality, requirement, channels string) bool {
	if quality == nil {
		return false
	}
	group, requiredChannels := audioRequirementParts(requirement)
	if requiredChannels == "" {
		requiredChannels = normalizeAudioChannels(channels)
	}
	switch group {
	case "lossless":
		if quality.AudioTier() < 5 {
			return false
		}
	case "high":
		if quality.AudioTier() < 4 {
			return false
		}
	case "standard":
		if quality.AudioTier() < 3 {
			return false
		}
	case "compressed":
		if quality.AudioTier() < 2 {
			return false
		}
	}
	switch requiredChannels {
	case "5.1":
		if quality.AudioChannelRank() < 2 {
			return false
		}
	case "7.1":
		if quality.AudioChannelRank() < 3 {
			return false
		}
	}
	return true
}

// audioRequirementParts splits a stored or submitted preference into its audio
// group and channel suffix. The UI writes values such as "lossless-7.1"; the
// older "lossless" plus audio_channels pair remains accepted for the API and
// for titles saved before the presets existed.
func audioRequirementParts(value string) (string, string) {
	value = strings.ToLower(strings.TrimSpace(value))
	channels := ""
	for _, layout := range []string{"7.1", "5.1"} {
		for _, separator := range []string{"-", "+", " "} {
			if strings.HasSuffix(value, separator+layout) {
				value = strings.TrimSpace(strings.TrimSuffix(value, separator+layout))
				channels = layout
				break
			}
		}
		if channels != "" {
			break
		}
	}
	group := ""
	switch value {
	case "", "any", "*", "none", "custom":
		group = ""
	case "lossless", "truehd", "dts-hd", "flac":
		group = "lossless"
	case "high", "dts", "ddp", "eac3", "hra", "dts-hd-hra":
		group = "high"
	case "standard", "ac3":
		group = "standard"
	case "5.1":
		group, channels = "standard", "5.1"
	case "7.1":
		group, channels = "standard", "7.1"
	case "compressed", "aac", "opus":
		group = "compressed"
	case "mp3":
		group = "mp3"
	}
	return group, channels
}

func normalizeAudioRequirement(value string) string {
	group, channels := audioRequirementParts(value)
	if group == "" {
		return ""
	}
	if channels == "" {
		return group
	}
	return group + "-" + channels
}

// audioPreferenceDisplay returns the preset value to show in a title form: it
// folds a legacy audio + audio_channels pair into the corresponding combined
// preset.
func audioPreferenceDisplay(audio, channels string) string {
	group, layout := audioRequirementParts(audio)
	if group == "" {
		return ""
	}
	if layout == "" {
		layout = normalizeAudioChannels(channels)
	}
	if layout == "" {
		return group
	}
	return group + "-" + layout
}

func normalizeAudioChannels(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "7.1", "7.1+":
		return "7.1"
	case "5.1", "5.1+":
		return "5.1"
	default:
		return ""
	}
}

// MovieReleaseAllowed checks a movie release against the title requirements.
func (c *Config) MovieReleaseAllowed(movie *MovieConfig, quality *models.Quality) bool {
	return c.movieQualityAllowed(movie, quality)
}

// MovieReleaseAllowedForTitle applies the movie's technical requirements and
// its title-specific exclusion list to the raw release title.
func (c *Config) MovieReleaseAllowedForTitle(movie *MovieConfig, quality *models.Quality, title string) bool {
	return c.movieQualityAllowed(movie, quality) && !titleExcluded(movie.Exclude, title)
}

func (c *Config) movieQualityAllowed(movie *MovieConfig, quality *models.Quality) bool {
	requiredLanguages := parseLanguageRequirements(movie.LanguageRequirements)
	language := ""
	if len(requiredLanguages) == 0 {
		language = strings.Join(parseLanguageRequirements(movie.Language), ",")
	} else {
		language = strings.Join(requiredLanguages, ",")
	}
	if !qualityAllowedWithList(quality, movie.Qualities, movie.Quality, language, "") {
		return false
	}
	if !AudioAllowed(quality, movie.Audio, movie.AudioChannels) {
		return false
	}
	// "Requisiti sottotitoli" è obbligatorio: una release senza quei
	// sottotitoli viene scartata. Il campo "Sottotitoli" è invece facoltativo
	// (solo una preferenza) e non blocca nulla qui.
	requirements := strings.TrimSpace(movie.SubtitleRequirements)
	if requirements == "" {
		return true
	}
	required := parseLanguageRequirements(requirements)
	if len(required) == 0 {
		flag := isSubtitleFlag(requirements)
		return !flag || quality.HasSubtitle
	}
	for _, value := range required {
		if (isSubtitleFlag(value) || value == "any" || value == "multi") && quality.HasSubtitle {
			return true
		}
		for _, item := range quality.SubtitleLanguages {
			if normalizeLanguageCode(item) == value {
				return true
			}
		}
	}
	return false
}

// movieEffectiveLanguage is the audio language a movie really asks for: the
// legacy «Lingue richieste» when set (it decides alone), otherwise «Lingua».
func movieEffectiveLanguage(movie *MovieConfig) string {
	if required := parseLanguageRequirements(movie.LanguageRequirements); len(required) > 0 {
		return strings.Join(required, ",")
	}
	return movie.Language
}

// titleExcluded reports whether a release title contains one of the
// per-title exclusion tokens. An empty title is intentionally never rejected;
// callers can use this helper before canonicalising a matched movie/series.
func titleExcluded(exclude, title string) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	lowered := strings.ToLower(title)
	for _, word := range strings.Split(exclude, ",") {
		word = strings.TrimSpace(word)
		if word != "" && strings.Contains(lowered, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// isSubtitleFlag reports whether a requirement value is a generic subtitle
// flag rather than a language code.
func isSubtitleFlag(value string) bool {
	switch strings.ToLower(value) {
	case "yes", "true", "1", "sub", "subs":
		return true
	default:
		return false
	}
}

// MovieSubtitleBonus is the optional bonus when the release contains the movie's
// preferred subtitles ("Sottotitoli" field). It never blocks the download: it
// only helps prefer, at equal quality, releases that contain them.
func MovieSubtitleBonus(movie *MovieConfig, quality *models.Quality) int64 {
	return subtitlePreferenceBonus(movie.Subtitle, quality)
}

// SeriesSubtitleBonus is the optional score bonus for a monitored series'
// preferred subtitle languages. The series subtitle field is a preference, not
// a hard requirement; generic values such as yes/true/1 still mean that the
// release must carry subtitles, as in the legacy rule.
func SeriesSubtitleBonus(series *SeriesConfig, quality *models.Quality) int64 {
	return subtitlePreferenceBonus(series.Subtitle, quality)
}

func subtitlePreferenceBonus(raw string, quality *models.Quality) int64 {
	preferred := strings.TrimSpace(raw)
	if preferred == "" {
		return 0
	}
	wanted := parseLanguageRequirements(preferred)
	hasPreferred := false
	if len(wanted) == 0 {
		hasPreferred = isSubtitleFlag(preferred) && quality.HasSubtitle
	} else {
		for _, value := range wanted {
			if (isSubtitleFlag(value) || value == "any" || value == "multi") && quality.HasSubtitle {
				hasPreferred = true
				break
			}
			for _, item := range quality.SubtitleLanguages {
				if normalizeLanguageCode(item) == value {
					hasPreferred = true
					break
				}
			}
			if hasPreferred {
				break
			}
		}
	}
	if hasPreferred {
		return 50
	}
	return 0
}

// SeriesReleaseAllowed checks a series release against the title requirements.
func (c *Config) SeriesReleaseAllowed(series *SeriesConfig, quality *models.Quality, title string) bool {
	if !qualityAllowedWithList(quality, series.Qualities, series.Quality, series.Language, series.Subtitle) {
		return false
	}
	if !AudioAllowed(quality, series.Audio, series.AudioChannels) {
		return false
	}
	return !titleExcluded(series.Exclude, title)
}

// SeriesLastResortAllowed reports whether a series release fails only the
// resolution of the quality profile: language, subtitles, audio and the
// exclusions still hold. The missing-episode search takes such a release when
// nothing within the profile exists, rather than leaving the hole open.
func (c *Config) SeriesLastResortAllowed(series *SeriesConfig, quality *models.Quality, title string) bool {
	if !gapLastResortEnabled(c) || resolutionInList(quality, series.Qualities, series.Quality) {
		return false
	}
	if !languageSubtitleAllowed(quality, series.Language, series.Subtitle) ||
		!AudioAllowed(quality, series.Audio, series.AudioChannels) {
		return false
	}
	return !titleExcluded(series.Exclude, title)
}

// gapLastResortEnabled reads the gap_last_resort switch (on by default).
func gapLastResortEnabled(c *Config) bool {
	if c == nil {
		return true
	}
	value, ok := c.Settings[settingGapLastResort]
	return !ok || strings.TrimSpace(value) == "" || settingIsTrue(value)
}

// languageUndeclared reports whether a release declares no audio language:
// eD2k file names often carry only the release group, and "unknown" is what the
// parser reports when no code appears.
func languageUndeclared(quality *models.Quality) bool {
	if quality == nil {
		return true
	}
	if len(quality.Languages) > 0 {
		for _, value := range quality.Languages {
			code := normalizeLanguageCode(value)
			if code != "" && code != "unknown" {
				return false
			}
		}
		return true
	}
	code := normalizeLanguageCode(quality.Language)
	return code == "" || code == "unknown"
}

// SeriesOutsideProfileAllowed reports whether a copy the profile refuses differs
// from it only in facts its name does not declare: an undeclared language, or a
// resolution the profile does not accept. A declared different language, an
// audio below the title minimum and an excluded title still keep it out. The
// manual missing search lists such copies marked «fuori profilo»; the automatic
// cycle never takes them (the last resort still requires the requested
// language).
func (c *Config) SeriesOutsideProfileAllowed(series *SeriesConfig, quality *models.Quality, title string) bool {
	if series == nil || quality == nil || titleExcluded(series.Exclude, title) {
		return false
	}
	if !AudioAllowed(quality, series.Audio, series.AudioChannels) {
		return false
	}
	if languageUndeclared(quality) {
		return true
	}
	return languageSubtitleAllowed(quality, series.Language, series.Subtitle)
}

// ReleaseAllowed reports whether a release passes every global filter.
func (c *Config) ReleaseAllowed(release *models.Release) bool {
	return c.AllReleaseDeniedReason(release) == ""
}

// ReleaseIsMonitored reports whether a release belongs to a monitored title.
// Global filters run before acquisition matching, so unrelated indexer noise
// must not produce rejection logs (not even at DEBUG).
func (c *Config) ReleaseIsMonitored(release *models.Release) bool {
	switch release.Kind {
	case "series":
		if release.Series == nil {
			return false
		}
		return c.FindSeriesMatch(*release.Series, release.Season) != nil
	case "movie":
		return c.FindMovieMatchForRelease(release, false) != nil
	default:
		return false
	}
}

// AllReleaseDeniedReason combines every global rejection reason (static
// filters, per-source filters and the built-in sanity rules). Used for logging
// and the manual search `allowed` flag so all layers speak with one voice.
func (c *Config) AllReleaseDeniedReason(release *models.Release) string {
	if reason := c.ReleaseDeniedReason(release); reason != "" {
		return reason
	}
	if reason := c.SourceFilterDeniedReason(release); reason != "" {
		return reason
	}
	return rules.DeniedReason(release)
}

// QualityScore is the score used for every release decision's quality
// component.
func (c *Config) QualityScore(quality *models.Quality) int64 {
	return ScoreQuality(quality, c.Settings)
}

// ReleaseScore is the score used for acquisition, upgrade decisions and archive
// comparisons.
func (c *Config) ReleaseScore(release *models.Release) int64 {
	var movie *MovieConfig
	if release.Kind == "movie" {
		movie = c.FindMovieMatchForRelease(release, false)
	}
	score := c.releaseScoreWithMovie(release, movie)
	if movie == nil && release.Series != nil {
		if series := c.FindSeriesMatch(*release.Series, release.Season); series != nil {
			score += SeriesSubtitleBonus(series, &release.Quality)
		}
	}
	return score
}

// ReleaseScoreForMovie is the variant used by a movie-specific search, where
// the monitored movie is already known even if the raw release title is not a
// perfect match.
func (c *Config) ReleaseScoreForMovie(release *models.Release, movie *MovieConfig) int64 {
	return c.releaseScoreWithMovie(release, movie)
}

// releaseScoreWithMovie computes the combined release score.
func (c *Config) releaseScoreWithMovie(release *models.Release, movie *MovieConfig) int64 {
	score := c.QualityScore(&release.Quality)
	if movie != nil {
		score += MovieSubtitleBonus(movie, &release.Quality)
	}
	return score + rules.SizeScoreBonus(release)
}

// AcquisitionScore is ReleaseScore plus the swarm-health adjustment, and it is
// used only where a release is weighed against alternatives to actually claim a
// download slot. It is deliberately not folded into ReleaseScore: that score is
// also used for archived files and for the UI, where a swarm is meaningless
// (archived releases carry `Seeders = -1`, which the adjustment leaves neutral).
//
// The adjustment is intentionally small relative to quality: the bonus is capped
// below DefaultUpgradeMinScoreDiff and the empty-swarm penalty is bounded, so a
// better resolution always wins and health alone never forces an upgrade.
func (c *Config) AcquisitionScore(release *models.Release) int64 {
	return c.ReleaseScore(release) + freeleechBonus(release, c.Settings) + healthAdjustment(release)
}

// freeleechBonus prefers a free download among the candidates for the same
// missing episode. It is deliberately outside ReleaseScore: that score is also
// stored with archived files and drives upgrades, and a freeleech flag is a
// current tracker fact, not a better quality. A free release therefore wins a
// tie between candidates but never replaces an episode already in the library.
func freeleechBonus(release *models.Release, settings map[string]string) int64 {
	if release == nil || !release.Freeleech {
		return 0
	}
	bonus := int64(150)
	if raw, ok := settings["score_bonus_freeleech"]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			bonus = parsed
		}
	}
	if bonus < 0 {
		return 0
	}
	return bonus
}

// healthAdjustment nudges a candidate score by how alive its swarm looks.
// Indexers report seeders inconsistently: a negative count means "unknown"
// (most public/RSS sources never populate it) and stays neutral, while a
// definitively empty swarm (0 seeders and 0 peers) is pushed down so it cannot
// win a slot over a viable alternative. A swarm with only leechers is not dead
// (leechers still complete each other), so it is only mildly discounted.
func healthAdjustment(release *models.Release) int64 {
	if release == nil {
		return 0
	}
	switch {
	case release.Seeders < 0:
		return 0
	case release.Seeders == 0 && release.Peers == 0:
		return -400
	case release.Seeders == 0:
		return -150
	default:
		bonus := int64(30 * math.Log10(float64(release.Seeders)+1))
		if bonus > 150 {
			bonus = 150
		}
		return bonus
	}
}

// FileScore scores an already archived file with the same release scorer used at
// acquisition time. `title` is the monitored identity for movies (and is only
// informational for series); an empty title falls back to the file name. This
// keeps archive scans and post-processing from silently dropping the
// size/subtitle parts of the score.
func (c *Config) FileScore(path string, kind string, title string) int64 {
	sizeBytes := int64(0)
	if info, err := os.Stat(path); err == nil {
		size := info.Size()
		if size > int64(^uint64(0)>>1) {
			size = int64(^uint64(0) >> 1)
		}
		sizeBytes = size
	}
	return c.fileScoreWithSize(path, kind, title, sizeBytes)
}

// fileScoreWithSize is FileScore for a caller that already knows the size of the
// file: a walk of the archive stats every file once and then scores the few that
// match a title, instead of statting them again for every candidate.
func (c *Config) fileScoreWithSize(path string, kind string, title string, sizeBytes int64) int64 {
	fileName := filepath.Base(path)
	if path == "" {
		fileName = ""
	}
	if strings.TrimSpace(title) == "" {
		title = fileName
	}
	release := models.Release{
		Title:        title,
		Magnet:       "",
		Source:       "archive",
		Quality:      ParseQuality(fileName),
		Kind:         kind,
		EpisodeRange: []int64{},
		SizeBytes:    sizeBytes,
		Seeders:      -1,
		Peers:        -1,
		DiscoveredAt: time.Now().UTC(),
	}
	var movie *MovieConfig
	if kind == "movie" {
		movie = c.FindMovieMatchManual(title, nil)
	}
	return c.releaseScoreWithMovie(&release, movie)
}

// SourceFilterDeniedReason is the reason a release is refused by a per-source
// filter, if any. Unlike the global filters this needs the dynamic
// source/keyword names, so it returns an owned string.
func (c *Config) SourceFilterDeniedReason(release *models.Release) string {
	if len(c.SourceFilters) == 0 {
		return ""
	}
	source := strings.ToLower(release.Source)
	title := strings.ToLower(release.Title)
	for _, filter := range c.SourceFilters {
		if !filter.Enabled {
			continue
		}
		needle := strings.ToLower(strings.TrimSpace(filter.Source))
		if needle == "" || !strings.Contains(source, needle) {
			continue
		}
		for _, keyword := range filter.Keywords {
			keyword = strings.ToLower(strings.TrimSpace(keyword))
			if keyword != "" && strings.Contains(title, keyword) {
				return fmt.Sprintf(
					"blocked by source filter '%s' (keyword '%s')",
					strings.TrimSpace(filter.Source), keyword,
				)
			}
		}
	}
	return ""
}

// ReleaseDeniedReason is the human-readable reason a release is refused by the
// global filters, or `""` when it is allowed. Used to make every filter
// decision visible in the log instead of silently dropping releases.
func (c *Config) ReleaseDeniedReason(release *models.Release) string {
	if titleIsBlacklisted(release.Title, c.Blacklist) {
		return "title matches the blacklist"
	}
	if titleIsContentFiltered(release.Title, c.ContentFilters) {
		return "title matches a content filter"
	}
	if c.MaxReleaseAgeDays > 0 {
		maxAge := time.Duration(c.MaxReleaseAgeDays) * 24 * time.Hour
		if time.Now().UTC().Sub(release.DiscoveredAt) > maxAge {
			return "older than max_release_age_days"
		}
	}
	return ""
}

// libtorrentOnlyKeys are the settings read only by the embedded libtorrent
// engine. They are not migrated to `torrent_*`: the engine and its settings go
// away together.
var libtorrentOnlyKeys = map[string]bool{
	"libtorrent_aio_threads":                       true,
	"libtorrent_alert_queue_size":                  true,
	"libtorrent_allow_multiple_connections_per_ip": true,
	"libtorrent_announce_interval":                 true,
	"libtorrent_announce_to_all_tiers":             true,
	"libtorrent_announce_to_all_trackers":          true,
	"libtorrent_auto_optimize":                     true,
	"libtorrent_enabled":                           true,
	"libtorrent_extra_settings":                    true,
	"libtorrent_half_open_limit":                   true,
	"libtorrent_max_uploads_per_torrent":           true,
	"libtorrent_prefer_rc4":                        true,
	"libtorrent_torrent_connect_boost":             true,
	"libtorrent_upload_slots_limit":                true,
}

// migrateLibtorrentKeys renames the transfer settings that used to be prefixed
// `libtorrent_` to the engine-neutral `torrent_` prefix: the knobs never
// belonged to libtorrent alone (gx-torrent reads the same ones), and the
// embedded engine is being removed. The rename happens once, in place, so a
// database written by an older version keeps its values. A value already
// present under the new name wins; the stale row is dropped either way.
func migrateLibtorrentKeys(conn *sql.DB, cfg *Config) error {
	for key, value := range cfg.Settings {
		if !strings.HasPrefix(key, "libtorrent_") || libtorrentOnlyKeys[key] {
			continue
		}
		renamed := "torrent_" + strings.TrimPrefix(key, "libtorrent_")
		if renamed == "torrent_torrent_copy_dir" {
			// The old name carried "torrent" twice (libtorrent_torrent_copy_dir);
			// the neutral name keeps it once.
			renamed = "torrent_copy_dir"
		}
		if _, exists := cfg.Settings[renamed]; exists {
			delete(cfg.Settings, key)
			if _, err := conn.Exec("DELETE FROM settings WHERE key = ?1", key); err != nil {
				return err
			}
			continue
		}
		cfg.Settings[renamed] = value
		delete(cfg.Settings, key)
		if _, err := conn.Exec("UPDATE settings SET key = ?1 WHERE key = ?2", renamed, key); err != nil {
			return err
		}
	}
	return nil
}

// retiredEd2kKey reports the settings of the integrations eD2k had before the
// current aMule one: the first aMule client (extto: managed service, config
// dir, ports, folders) and the gx-ed2k daemon. Nothing reads them any more.
// amule_host, amule_port and amule_password are current and kept, so an old
// installation keeps its connection details.
func retiredEd2kKey(key string) bool {
	switch key {
	case "amule_host", "amule_port", "amule_password":
		return false
	case "ed2k_url", "ed2k_token", "ed2k_upnp", "ed2k_nodes_url", "ed2k_serverlist_url", "ed2k_servers":
		return true
	}
	return strings.HasPrefix(key, "amule_")
}

// dropRetiredEd2kKeys removes the retired eD2k/aMule settings from the
// configuration and from the database, once, at load.
func dropRetiredEd2kKeys(conn *sql.DB, cfg *Config) error {
	for key := range cfg.Settings {
		if !retiredEd2kKey(key) {
			continue
		}
		delete(cfg.Settings, key)
		if _, err := conn.Exec("DELETE FROM settings WHERE key = ?1", key); err != nil {
			return err
		}
	}
	return nil
}

// loadConfigDB overlays the settings stored in `gextto_config.db`, the legacy
// series database and the movies table on top of this configuration.
func (c *Config) loadConfigDB() error {
	path := filepath.Join(c.DataDir, "gextto_config.db")
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return nil
	}
	if c.Settings == nil {
		c.Settings = map[string]string{}
	}
	conn, err := OpenConfigDB(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if ok, err := c.readStoredSettings(conn, path); err != nil || !ok {
		return err
	}
	if err := c.migrateStoredSettings(conn); err != nil {
		return err
	}
	c.applyFilterSettings()
	if err := c.loadStoredSeries(); err != nil {
		return err
	}
	if err := c.loadStoredMovies(conn, path); err != nil {
		return err
	}
	c.applySourceSettings()
	c.applyCoreSettings()
	c.applyNotifySettings()
	c.applyUpgradeSettings()
	c.applyTransferSettings()
	if value := configPathSetting(mapValue(c.Settings, "torrent_dir")); value != nil {
		c.DownloadDir = *value
	}
	c.DownloadTempDir = configPathSetting(mapValue(c.Settings, "torrent_temp_dir"))
	return nil
}

// readStoredSettings overlays the settings table on c.Settings. ok is false
// on a first run, when there is no settings table yet and nothing to overlay.
func (c *Config) readStoredSettings(conn *sql.DB, path string) (ok bool, err error) {
	rows, err := conn.Query("SELECT key,value FROM settings")
	if err != nil {
		// A first run has no settings table yet: nothing to overlay. Any other
		// failure means the settings are unreadable, and continuing would hand
		// the caller a configuration made only of defaults, which the next save
		// would then write back over the real one.
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return false, nil
		}
		return false, fmt.Errorf("read the settings of %s: %w", path, err)
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return false, err
		}
		c.Settings[key] = value
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	return true, nil
}

// migrateStoredSettings drops the retired keys and renames the old ones, in
// the database as well as in c.Settings.
func (c *Config) migrateStoredSettings(conn *sql.DB) error {
	if _, ok := c.Settings["api_token"]; ok {
		delete(c.Settings, "api_token")
		if _, err := conn.Exec("DELETE FROM settings WHERE key = ?1", "api_token"); err != nil {
			return err
		}
	}
	if err := migrateLibtorrentKeys(conn, c); err != nil {
		return err
	}
	if err := dropRetiredEd2kKeys(conn, c); err != nil {
		return err
	}
	if err := migrateAudioScoreGroups(conn, c); err != nil {
		return err
	}
	if err := migrateScoreGroupKeys(conn, c); err != nil {
		return err
	}
	return nil
}

// applyFilterSettings reads the feeds and the release filters, the legacy
// spellings of the keys included.
func (c *Config) applyFilterSettings() {
	if value, ok := c.Settings["url"]; ok {
		c.FeedURLs = activeFeedURLs(feedLinesFromSetting(value))
	}
	if value, ok := c.Settings[settingBlacklist]; ok {
		c.Blacklist = parseConfigList(value)
	} else {
		c.Blacklist = defaultBlacklist()
	}
	if value, ok := c.Settings["content_filters"]; ok {
		c.ContentFilters = parseConfigList(value)
	} else if value, ok := c.Settings["content_filter"]; ok {
		c.ContentFilters = parseConfigList(value)
	} else {
		c.ContentFilters = []string{}
	}
	if value, ok := c.Settings["source_filters"]; ok {
		c.SourceFilters = ParseSourceFilters(value)
	} else {
		c.SourceFilters = []SourceFilter{}
	}
	c.MaxReleaseAgeDays = 0
	if value, ok := c.Settings[settingMaxReleaseAgeDays]; ok {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			c.MaxReleaseAgeDays = parsed
		}
	} else if value, ok := c.Settings["max_age_days"]; ok {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			c.MaxReleaseAgeDays = parsed
		}
	}
}

// loadStoredSeries reads the monitored series: the list in the settings, or
// the legacy series database when there is no list yet. An unreadable list
// keeps the one already loaded.
func (c *Config) loadStoredSeries() error {
	if value, ok := c.Settings["_migrated_series"]; ok {
		var series []SeriesConfig
		if err := json.Unmarshal([]byte(value), &series); err == nil {
			for i := range series {
				series[i].Audio = normalizeAudioRequirement(audioPreferenceDisplay(series[i].Audio, series[i].AudioChannels))
				series[i].Priority = storedTitlePriority(series[i].Priority)
				series[i].SeasonStrategy = storedSeasonStrategy(series[i].SeasonStrategy)
				if series[i].ExternalIDs == nil {
					series[i].ExternalIDs = map[string]string{}
				}
				if series[i].ExternalIDs["tmdb"] == "" && series[i].TmdbID != "" {
					series[i].ExternalIDs["tmdb"] = series[i].TmdbID
				}
				if series[i].ExternalIDs["tvdb"] == "" && series[i].TvdbID != "" {
					series[i].ExternalIDs["tvdb"] = series[i].TvdbID
				}
				if series[i].Cutoff != "" {
					series[i].Qualities = migrateTitleCutoff(series[i].Qualities, series[i].Quality, series[i].Cutoff)
					series[i].Cutoff = ""
				}
			}
			c.Series = series
		} else {
			// Keep the list already loaded (the JSON file or the legacy series
			// database): substituting an empty one would make the next save
			// erase every monitored series.
			logging.Error("The series list stored in the settings is unreadable; keeping the list loaded from the configuration file", "error", err)
		}
	}
	if len(c.Series) == 0 {
		seriesPath := filepath.Join(c.DataDir, "gextto_series.db")
		if info, err := os.Stat(seriesPath); err == nil && !info.IsDir() {
			seriesConn, err := OpenSQLite(seriesPath)
			if err != nil {
				return err
			}
			loaded, err := loadLegacySeries(seriesConn)
			seriesConn.Close()
			if err == nil {
				c.Series = loaded
			}
		}
	}
	return nil
}

// loadStoredMovies reads the monitored movies, whatever columns the table of
// an older installation has. A read error keeps the configuration from being
// handed back without its movies.
func (c *Config) loadStoredMovies(conn *sql.DB, path string) error {
	columns, err := tableColumns(conn, "movies_config")
	if err != nil {
		logging.Warn("Could not read the movie settings from the database; using the defaults", "error", err)
		columns = map[string]bool{}
	}
	hasMovieMetadata := columns["tmdb_id"] && columns["tvdb_id"] && columns["original_title"] && columns["overview"] && columns["poster_path"]
	hasDisableUpgrades := columns["disable_upgrades"]
	hasRequirements := columns["language_requirements"] && columns["subtitle_requirements"]
	hasExclude := columns["exclude"]
	selectColumns := []string{"id", "name", "year", "quality", "language", "enabled", "subtitle"}
	if hasExclude {
		selectColumns = append(selectColumns, "COALESCE(exclude,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if hasRequirements {
		selectColumns = append(selectColumns, "COALESCE(language_requirements,'')", "COALESCE(subtitle_requirements,'')")
	} else {
		selectColumns = append(selectColumns, "''", "''")
	}
	if hasMovieMetadata {
		selectColumns = append(selectColumns, "COALESCE(tmdb_id,'')", "COALESCE(tvdb_id,'')", "COALESCE(original_title,'')", "COALESCE(overview,'')", "COALESCE(poster_path,'')")
	} else {
		selectColumns = append(selectColumns, "''", "''", "''", "''", "''")
	}
	if columns["external_ids"] {
		selectColumns = append(selectColumns, "COALESCE(external_ids,'{}')")
	} else {
		selectColumns = append(selectColumns, "'{}'")
	}
	if hasDisableUpgrades {
		selectColumns = append(selectColumns, "COALESCE(disable_upgrades,0)")
	} else {
		selectColumns = append(selectColumns, "0")
	}
	if columns["audio"] {
		selectColumns = append(selectColumns, "COALESCE(audio,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if columns["audio_channels"] {
		selectColumns = append(selectColumns, "COALESCE(audio_channels,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if columns["aliases"] {
		selectColumns = append(selectColumns, "COALESCE(aliases,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if columns["title_translations"] {
		selectColumns = append(selectColumns, "COALESCE(title_translations,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if columns["qualities"] {
		selectColumns = append(selectColumns, "COALESCE(qualities,'[]')")
	} else {
		selectColumns = append(selectColumns, "'[]'")
	}
	if columns["cutoff"] {
		selectColumns = append(selectColumns, "COALESCE(cutoff,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	if columns["priority"] {
		selectColumns = append(selectColumns, "COALESCE(priority,'')")
	} else {
		selectColumns = append(selectColumns, "''")
	}
	movieQuery := "SELECT " + strings.Join(selectColumns, ",") + " FROM movies_config"
	// Keep the library presentation stable when a newly added movie is saved:
	// SQLite otherwise returns rows in insertion/rowid order.
	movieQuery += " ORDER BY name COLLATE NOCASE, year COLLATE NOCASE, id"
	rows, err := conn.Query(movieQuery)
	if err != nil {
		// A missing movies_config table is benign (no movies configured yet).
		// Any other error must not hand back an empty movie list: the next
		// SaveLibrary rewrites movies_config from it and would drop the
		// monitored movies.
		if !strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return fmt.Errorf("read the movies of %s: %w", path, err)
		}
	} else {
		movies := []MovieConfig{}
		for rows.Next() {
			var (
				id                                          int64
				name, year, quality, language               string
				enabled                                     int64
				subtitle, exclude, languageReq, subtitleReq string
				tmdbID, tvdbID, originalTitle, overview     string
				posterPath                                  string
				externalIDsRaw                              string
				disable                                     int64
				audio, audioChannels, aliases               string
				titleTranslations                           string
				qualitiesRaw, cutoff, priority              string
			)
			if err := rows.Scan(
				&id, &name, &year, &quality, &language, &enabled, &subtitle, &exclude,
				&languageReq, &subtitleReq, &tmdbID, &tvdbID, &originalTitle, &overview,
				&posterPath, &externalIDsRaw, &disable, &audio, &audioChannels, &aliases, &titleTranslations,
				&qualitiesRaw, &cutoff, &priority,
			); err != nil {
				rows.Close()
				return fmt.Errorf("read the movies of %s: %w", path, err)
			}
			qualities := decodeMovieQualities(qualitiesRaw)
			if cutoff != "" {
				qualities = migrateTitleCutoff(qualities, quality, cutoff)
			}
			externalIDs := decodeTitleTranslations(externalIDsRaw)
			if externalIDs == nil {
				externalIDs = map[string]string{}
			}
			if externalIDs["tmdb"] == "" && tmdbID != "" {
				externalIDs["tmdb"] = tmdbID
			}
			if externalIDs["tvdb"] == "" && tvdbID != "" {
				externalIDs["tvdb"] = tvdbID
			}
			movies = append(movies, MovieConfig{
				ID:                   id,
				Name:                 name,
				Year:                 year,
				Quality:              quality,
				Qualities:            qualities,
				Language:             language,
				Enabled:              enabled != 0,
				Subtitle:             subtitle,
				Exclude:              exclude,
				LanguageRequirements: SanitizeLanguageRequirements(languageReq),
				SubtitleRequirements: SanitizeSubtitleRequirements(subtitleReq),
				TmdbID:               tmdbID,
				TvdbID:               tvdbID,
				ExternalIDs:          externalIDs,
				OriginalTitle:        originalTitle,
				Aliases:              decodeMovieAliases(aliases),
				TitleTranslations:    decodeTitleTranslations(titleTranslations),
				Overview:             overview,
				PosterPath:           posterPath,
				Audio:                normalizeAudioRequirement(audioPreferenceDisplay(audio, audioChannels)),
				AudioChannels:        normalizeAudioChannels(audioChannels),
				DisableUpgrades:      disable != 0,
				Priority:             storedTitlePriority(priority),
			})
		}
		// An interrupted read (busy or damaged database) would otherwise
		// return a partial list, which the next save writes back as the whole.
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read the movies of %s: %w", path, err)
		}
		rows.Close()
		c.Movies = movies
	}
	return nil
}

// applySourceSettings reads the indexers, the web engines and FlareSolverr,
// turning the legacy Jackett and Prowlarr keys into indexers.
func (c *Config) applySourceSettings() {
	if value, ok := c.Settings["indexers"]; ok {
		var indexers []IndexerConfig
		if err := json.Unmarshal([]byte(value), &indexers); err == nil {
			c.Indexers = indexers
		} else {
			// Same reasoning as the series list: an unreadable value must not
			// replace the configured indexers with an empty list.
			logging.Error("The indexer list stored in the settings is unreadable; keeping the list loaded from the configuration file", "error", err)
		}
	}
	if value, ok := c.Settings["websearch_engines"]; ok {
		var engines []string
		if err := json.Unmarshal([]byte(value), &engines); err != nil {
			result := []string{}
			for _, part := range strings.Split(value, ",") {
				part = strings.TrimSpace(part)
				if part != "" {
					result = append(result, strings.ToLower(part))
				}
			}
			engines = result
		}
		// A saved list can name an engine that no longer exists (Torrentz2 and
		// BitSearch were retired in November 2026): it can never run, so it is
		// dropped here instead of showing up in the health page and in every
		// count of the enabled engines.
		c.WebsearchEngines = knownWebEngines(engines)
	}
	if value, ok := c.Settings["flaresolverr_url"]; ok && strings.TrimSpace(value) != "" {
		c.FlaresolverrURL = &value
	} else {
		c.FlaresolverrURL = nil
	}
	legacyIndexers := [][3]string{
		{"jackett", "jackett_url", "jackett_api"},
		{"prowlarr", "prowlarr_url", "prowlarr_api"},
	}
	for _, legacy := range legacyIndexers {
		name, urlKey, keyKey := legacy[0], legacy[1], legacy[2]
		exists := false
		for _, indexer := range c.Indexers {
			if strings.EqualFold(indexer.Name, name) {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		if url, ok := c.Settings[urlKey]; ok && strings.TrimSpace(url) != "" {
			apiKey := c.Settings[keyKey]
			c.Indexers = append(c.Indexers, IndexerConfig{
				Name:    name,
				URL:     url,
				APIKey:  apiKey,
				Enabled: true,
			})
		}
	}
}

// applyCoreSettings reads the cycle, the metadata key, the rename format and
// the library and trash folders.
func (c *Config) applyCoreSettings() {
	if value, ok := c.Settings[settingRefreshInterval]; ok {
		if parsed, err := strconv.ParseUint(value, 10, 64); err == nil {
			c.RefreshSecs = parsed
		}
	}
	if value, ok := c.Settings[settingActive]; ok {
		c.Active = configBoolSetting(&value)
	}
	if value, ok := c.Settings["dry_run"]; ok {
		c.DryRun = configBoolSetting(&value)
	}
	if value, ok := c.Settings[settingTmdbApiKey]; ok && value != "" {
		c.TmdbAPIKey = &value
	} else {
		c.TmdbAPIKey = nil
	}
	c.RenameEpisodes = configBoolSetting(mapValue(c.Settings, "rename_episodes"))
	if value, ok := c.Settings["rename_format"]; ok {
		switch value {
		case "base", "standard", "full", "completo", "custom":
			c.RenameFormat = value
		default:
			c.RenameFormat = defaultRenameFormatValue
		}
	} else {
		c.RenameFormat = defaultRenameFormatValue
	}
	if value, ok := c.Settings["rename_template"]; ok {
		c.RenameTemplate = value
	}
	if value, ok := c.Settings["rename_movie_template"]; ok && strings.TrimSpace(value) != "" {
		c.RenameMovieTemplate = value
	}
	c.ArchiveRoot = configPathSetting(mapValue(c.Settings, "archive_root"))
	if _, present := c.Settings[settingTrashPath]; present {
		// Honour an explicit value, including clearing it: an empty setting
		// disables the trash instead of silently keeping the previous path.
		c.TrashPath = configPathSetting(mapValue(c.Settings, "trash_path"))
	}
	// A present-but-empty trash path would otherwise reach os.MkdirAll("") and
	// abort startup. Treat it as "not configured".
	if c.TrashPath != nil && strings.TrimSpace(*c.TrashPath) == "" {
		c.TrashPath = nil
	}
}

// applyNotifySettings reads the notification channels and switches.
func (c *Config) applyNotifySettings() {
	c.NotifyTelegram = configBoolSetting(mapValue(c.Settings, "notify_telegram"))
	if value, ok := c.Settings[settingTelegramBotToken]; ok && value != "" {
		c.TelegramBotToken = &value
	} else {
		c.TelegramBotToken = nil
	}
	if value, ok := c.Settings[settingTelegramChatId]; ok && value != "" {
		c.TelegramChatID = &value
	} else {
		c.TelegramChatID = nil
	}
	if value, ok := c.Settings[settingNotifyWebhookUrl]; ok && value != "" {
		c.NotifyWebhookURL = &value
	} else {
		c.NotifyWebhookURL = nil
	}
	if value, ok := c.Settings[settingNotifyWebhookSecret]; ok && value != "" {
		c.NotifyWebhookSecret = &value
	} else {
		c.NotifyWebhookSecret = nil
	}
	if value, ok := c.Settings[settingNotifyWebhookFormat]; ok && strings.TrimSpace(value) != "" {
		c.NotifyWebhookFormat = strings.TrimSpace(value)
	} else {
		c.NotifyWebhookFormat = "gextto"
	}
	if value, ok := c.Settings[settingNotifyWebhookToken]; ok && value != "" {
		c.NotifyWebhookToken = &value
	} else {
		c.NotifyWebhookToken = nil
	}
	if value, ok := c.Settings[settingNotifyWebhookUser]; ok && value != "" {
		c.NotifyWebhookUser = &value
	} else {
		c.NotifyWebhookUser = nil
	}
	c.NotifyEmail = configBoolSetting(mapValue(c.Settings, "notify_email"))
	if value, ok := c.Settings[settingEmailSmtp]; ok {
		c.EmailSMTP = value
	} else {
		c.EmailSMTP = "smtp.gmail.com:587"
	}
	if value, ok := c.Settings[settingEmailFrom]; ok && value != "" {
		c.EmailFrom = &value
	} else {
		c.EmailFrom = nil
	}
	if value, ok := c.Settings[settingEmailTo]; ok && value != "" {
		c.EmailTo = &value
	} else {
		c.EmailTo = nil
	}
	if value, ok := c.Settings[settingEmailPassword]; ok && value != "" {
		c.EmailPassword = &value
	} else {
		c.EmailPassword = nil
	}
	c.NotifyDiscordURL = configOptionalText(c.Settings, "notify_discord_url")
	c.NotifySlackURL = configOptionalText(c.Settings, "notify_slack_url")
	c.NotifyGotifyURL = configOptionalText(c.Settings, "notify_gotify_url")
	c.NotifyGotifyToken = configOptionalText(c.Settings, "notify_gotify_token")
	c.NotifyNtfyURL = configOptionalText(c.Settings, "notify_ntfy_url")
	c.NotifyNtfyTopic = configOptionalText(c.Settings, "notify_ntfy_topic")
	c.NotifyNtfyToken = configOptionalText(c.Settings, "notify_ntfy_token")
	c.NotifyPushoverToken = configOptionalText(c.Settings, "notify_pushover_token")
	c.NotifyPushoverUser = configOptionalText(c.Settings, "notify_pushover_user")
	c.NotifyAppriseURL = configOptionalText(c.Settings, "notify_apprise_url")
	c.NotifyAppriseKey = configOptionalText(c.Settings, "notify_apprise_key")
	c.NotifyScriptPath = configOptionalText(c.Settings, "notify_script_path")
	c.NotifyScriptArgs = configOptionalText(c.Settings, "notify_script_args")
	// An installation that predates these switches keeps notifying everything:
	// only a switch explicitly saved as false turns a group off.
	c.NotifyEventDownloads = boolSettingOr(c.Settings, "notify_events_downloads", true)
	c.NotifyEventErrors = boolSettingOr(c.Settings, "notify_events_errors", true)
	c.NotifyEventHealth = boolSettingOr(c.Settings, "notify_events_health", true)
	c.NotifyEventMaintenance = boolSettingOr(c.Settings, "notify_events_maintenance", true)
	c.NotifyCooldownMinutes = numberSettingInt(c.Settings, "notify_cooldown_minutes", 30)
	if c.NotifyCooldownMinutes < 0 {
		c.NotifyCooldownMinutes = 0
	}
	c.NotifyLanguage = configNotifyLanguage(settingsText(c.Settings, settingNotifyLanguage))
}

// applyUpgradeSettings reads the upgrade and cleanup thresholds.
func (c *Config) applyUpgradeSettings() {
	c.CleanupUpgrades = configBoolSetting(mapValue(c.Settings, "cleanup_upgrades"))
	c.UpgradeMinScoreDiff = numberSettingInt(c.Settings, "upgrade_min_score_diff", 200)
	if c.UpgradeMinScoreDiff < 0 {
		c.UpgradeMinScoreDiff = 0
	}
	// One threshold for both: the acquisition upgrade and the library cleanup.
	// The old `cleanup_min_score_diff` is no longer read (and no longer shown).
	c.CleanupMinScoreDiff = c.UpgradeMinScoreDiff
	c.UpgradeUntilScore = numberSettingInt(c.Settings, "upgrade_until_score", 0)
	if c.UpgradeUntilScore < 0 {
		c.UpgradeUntilScore = 0
	}
	c.StallAlternativeAfterMin = numberSettingInt(c.Settings, "stall_alternative_after_min", 30)
	if c.StallAlternativeAfterMin < 0 {
		c.StallAlternativeAfterMin = 0
	}
	c.StallAlternativeScoreDrop = numberSettingInt(c.Settings, "stall_alternative_score_drop", 100)
	if c.StallAlternativeScoreDrop < 0 {
		c.StallAlternativeScoreDrop = 0
	}
	if value, ok := c.Settings[settingCleanupAction]; ok {
		switch value {
		case "move", "delete":
			c.CleanupAction = value
		default:
			c.CleanupAction = "move"
		}
	} else {
		c.CleanupAction = "move"
	}
}

// applyTransferSettings derives the typed TransferSettings from the raw
// `Settings` map, applying the fallback of every key that is absent. It is the
// single place that turns the `torrent_*` strings into the struct the engine
// receives; keeping it separate from loadConfigDB lets a test pin these
// fallbacks against DefaultTransferSettings without touching SQLite (see
// uiweb_settings_defaults_test.go).
func (c *Config) applyTransferSettings() {
	c.Transfer = TransferSettings{
		PortMin:                    numberSettingUint16(c.Settings, "torrent_port_min", 6881),
		PortMax:                    numberSettingUint16(c.Settings, "torrent_port_max", 6891),
		DownloadLimitKib:           numberSettingInt(c.Settings, "torrent_dl_limit", 0),
		UploadLimitKib:             numberSettingInt(c.Settings, "torrent_ul_limit", 0),
		SeedRatio:                  numberSettingFloat(c.Settings, "torrent_seed_ratio", 0.0),
		SeedTimeMinutes:            numberSettingInt(c.Settings, "torrent_seed_time", 0),
		SeedTimeDays:               numberSettingInt(c.Settings, "torrent_seed_time_days", 0),
		SeedIdleMinutes:            numberSettingInt(c.Settings, "torrent_seed_idle_minutes", 0),
		SeedLimitsAll:              boolSettingOr(c.Settings, "torrent_seed_limits_all", true),
		ActiveDownloads:            numberSettingInt(c.Settings, "torrent_active_downloads", 3),
		ActiveSeeds:                numberSettingInt(c.Settings, "torrent_active_seeds", 3),
		ActiveLimit:                numberSettingInt(c.Settings, "torrent_active_limit", 5),
		ActiveMetadata:             numberSettingInt(c.Settings, "torrent_active_metadata", 0),
		Dht:                        boolSettingOr(c.Settings, "torrent_dht", true),
		Pex:                        boolSettingOr(c.Settings, "torrent_pex", true),
		Lsd:                        boolSettingOr(c.Settings, "torrent_lsd", true),
		Upnp:                       boolSettingOr(c.Settings, "torrent_upnp", true),
		Natpmp:                     boolSettingOr(c.Settings, "torrent_natpmp", true),
		DynamicQueue:               boolSettingOr(c.Settings, "torrent_dynamic_queue", false),
		DynamicQueueMin:            numberSettingInt(c.Settings, "torrent_dynamic_queue_min", 1),
		DynamicQueueMax:            numberSettingInt(c.Settings, "torrent_dynamic_queue_max", 10),
		DontCountSlowTorrents:      boolSettingOr(c.Settings, "torrent_dont_count_slow_torrents", true),
		AutoRemoveCompleted:        configBoolSetting(mapValue(c.Settings, "auto_remove_completed")),
		ConnectionsLimit:           numberSettingInt(c.Settings, "torrent_connections_limit", 200),
		CacheSize:                  numberSettingInt(c.Settings, "torrent_cache_size", -1),
		CacheExpiry:                numberSettingInt(c.Settings, "torrent_cache_expiry", 300),
		Utp:                        boolSettingOr(c.Settings, "torrent_utp", true),
		Holepunch:                  boolSettingOr(c.Settings, "torrent_holepunch", true),
		LimitLanPeers:              boolSettingOr(c.Settings, "torrent_limit_lan_peers", false),
		SeedingOutgoingConnections: boolSettingOr(c.Settings, settingTorrentSeedingOutgoingConnections, true),
		UploadTradingShare:         numberSettingInt(c.Settings, "torrent_upload_trading_share", 0),
		ClientFilter:               boolSettingOr(c.Settings, settingTorrentClientFilter, true),
		ClientFilterList:           settingOrDefault(c.Settings, settingTorrentClientFilterList, defaultClientFilterList),
		TrackerList:                boolSettingOr(c.Settings, settingTorrentTrackerList, true),
		TrackerListURL:             settingOrDefault(c.Settings, settingTorrentTrackerListUrl, defaultTrackerListURL),
		PeerCountry:                boolSettingOr(c.Settings, settingTorrentPeerCountry, true),
		GeoIPFile:                  settingOrDefault(c.Settings, settingTorrentGeoipFile, ""),
		ApplyIpFilter:              boolSettingOr(c.Settings, "torrent_apply_ip_filter", false),
		Encryption:                 numberSettingInt(c.Settings, "torrent_encryption", 1),
		IpFilterPath:               settingOrDefault(c.Settings, settingTorrentIpfilterUrl, constants.DefaultIPFilterURL),
		BannedIPs:                  settingOrDefault(c.Settings, settingTorrentBannedIps, ""),
		ListenInterfaces:           settingOrDefault(c.Settings, settingTorrentListenInterfaces, ""),
		OutgoingInterface:          settingOrDefault(c.Settings, settingTorrentOutgoingInterface, ""),
		DhtBootstrapNodes:          settingOrDefault(c.Settings, settingTorrentDhtBootstrapNodes, ""),
	}
}

// migrateAudioScoreGroups aligns the old per-codec audio defaults with the
// grouped scale once per database. Values the user changed are preserved: only
// a stored value still equal to the old default is moved. New keys are left
// unset, so the UI and the scorer use their built-in defaults.
func migrateAudioScoreGroups(conn *sql.DB, c *Config) error {
	const versionKey = "_audio_score_groups_v1"
	if strings.TrimSpace(c.Settings[versionKey]) != "" {
		return nil
	}
	oldDefaults := map[string]string{
		"score_audio_dts-hd": "120",
		"score_audio_dts":    "100",
		"score_audio_ddp":    "80",
		"score_audio_aac":    "30",
	}
	newDefaults := map[string]string{
		"score_audio_dts-hd": "150",
		"score_audio_dts":    "90",
		"score_audio_ddp":    "90",
		"score_audio_aac":    "40",
	}
	for key, oldValue := range oldDefaults {
		if c.Settings[key] != oldValue {
			continue
		}
		if _, err := conn.Exec("UPDATE settings SET value=?1 WHERE key=?2 AND value=?3", newDefaults[key], key, oldValue); err != nil {
			return err
		}
		c.Settings[key] = newDefaults[key]
	}
	if _, err := conn.Exec("INSERT INTO settings(key,value) VALUES (?1,'1') ON CONFLICT(key) DO UPDATE SET value=excluded.value", versionKey); err != nil {
		return err
	}
	c.Settings[versionKey] = "1"
	return nil
}

// migrateScoreGroupKeys stores every custom release-group score under the
// lower-case key the scorer looks up (the parser lowers the group tag). Groups
// saved with capitals by older versions ("score_group_Me7alh") never matched a
// release, and the editor, which lists them lower-cased, could not delete them.
// When both spellings exist the lower-case one, saved by the current editor,
// wins.
func migrateScoreGroupKeys(conn *sql.DB, c *Config) error {
	for key, value := range c.Settings {
		lower := strings.ToLower(key)
		if key == lower || !strings.HasPrefix(lower, "score_group_") {
			continue
		}
		if _, exists := c.Settings[lower]; !exists {
			if _, err := conn.Exec("INSERT INTO settings(key,value) VALUES (?1,?2) ON CONFLICT(key) DO NOTHING", lower, value); err != nil {
				return err
			}
			c.Settings[lower] = value
		}
		if _, err := conn.Exec("DELETE FROM settings WHERE key=?1", key); err != nil {
			return err
		}
		delete(c.Settings, key)
	}
	return nil
}

// loadLegacySeries reads the legacy `series` table, tolerating missing columns.
func loadLegacySeries(conn *sql.DB) ([]SeriesConfig, error) {
	rows, err := conn.Query("SELECT name,seasons,quality,language,archive_path,COALESCE(timeframe,0),aliases,tmdb_id,COALESCE(subtitle,''),enabled,COALESCE(ignored_seasons,'[]'),COALESCE(exclude,'') FROM series")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := []SeriesConfig{}
	for rows.Next() {
		var (
			name, seasons, quality, language, archivePath string
			timeframe                                     int64
			aliases, tmdbID, subtitle                     string
			enabled                                       int64
			ignoredSeasons, exclude                       string
		)
		if err := rows.Scan(
			&name, &seasons, &quality, &language, &archivePath, &timeframe,
			&aliases, &tmdbID, &subtitle, &enabled, &ignoredSeasons, &exclude,
		); err != nil {
			continue
		}
		var aliasList []string
		if err := json.Unmarshal([]byte(aliases), &aliasList); err != nil {
			for _, value := range strings.Split(aliases, ",") {
				value = strings.TrimSpace(value)
				if value != "" {
					aliasList = append(aliasList, value)
				}
			}
		}
		var ignored []int64
		_ = json.Unmarshal([]byte(ignoredSeasons), &ignored)
		series = append(series, SeriesConfig{
			Name:             name,
			Seasons:          seasons,
			Quality:          quality,
			Language:         language,
			ArchivePath:      archivePath,
			Timeframe:        timeframe,
			Aliases:          aliasList,
			TmdbID:           tmdbID,
			TvdbID:           "",
			Subtitle:         subtitle,
			Enabled:          enabled != 0,
			IgnoredSeasons:   ignored,
			Exclude:          exclude,
			SeasonSubfolders: false,
			DisableUpgrades:  false,
		})
	}
	return series, rows.Err()
}

// settingOrDefault returns a settings value or a default string.
func settingOrDefault(settings map[string]string, key string, defaultValue string) string {
	if value, ok := settings[key]; ok {
		return value
	}
	return defaultValue
}

// FromEnv applies the environment overrides (implementation of `from_env`).
func (c *Config) FromEnv() {
	if value, ok := os.LookupEnv("GEXTTO_REFRESH_SECS"); ok {
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
			c.RefreshSecs = seconds
		}
	}
	if value, ok := os.LookupEnv("GEXTTO_ACTIVE"); ok {
		c.Active = value == "1" || strings.EqualFold(value, "true")
	}
	if value, ok := os.LookupEnv("GEXTTO_DRY_RUN"); ok {
		c.DryRun = value != "0"
	}
}

// LoadConfig reads the JSON configuration file, overlays the settings stored in
// `gextto_config.db` and finally applies the environment overrides.
func LoadConfig(path string) (Config, error) {
	// Start from the defaults so a partial gextto.json (or a missing one) never
	// leaves data_dir/listen/refresh_secs empty: the JSON only overrides the
	// keys it actually contains.
	cfg := DefaultConfig()
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return Config{}, fmt.Errorf("read %s: is a directory", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read %s: %w", path, err)
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	if err := cfg.loadConfigDB(); err != nil {
		return Config{}, err
	}
	cfg.FromEnv()
	ConfigureCloudflareState(cfg.DataDir)
	return cfg, nil
}

// SaveSetting persists one setting in `gextto_config.db`.
func SaveSetting(dataDir string, key string, value string) error {
	conn, err := OpenConfigDB(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := sqlExec(conn, "CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);"); err != nil {
		return err
	}
	if err := sqlExec(conn, "INSERT INTO settings(key,value) VALUES (?1,?2) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value); err != nil {
		return err
	}
	TouchConfigGeneration()
	return nil
}

// DeleteSetting removes one setting from `gextto_config.db`, reporting whether
// a row was actually deleted.
func DeleteSetting(dataDir string, key string) (bool, error) {
	conn, err := OpenConfigDB(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return false, err
	}
	defer conn.Close()
	result, err := conn.Exec("DELETE FROM settings WHERE key=?1", key)
	if err != nil {
		return false, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if removed > 0 {
		TouchConfigGeneration()
	}
	return removed > 0, nil
}

// encodeMovieQualities stores a movie's accepted resolutions as a JSON list in
// movies_config.qualities; an empty list means "any" and keeps the legacy
// quality expression in charge.
func encodeMovieQualities(list []string) string {
	raw, err := json.Marshal(normalizeQualityList(list))
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// decodeMovieQualities reads movies_config.qualities, tolerating older rows
// where the column is absent or empty.
func decodeMovieQualities(raw string) []string {
	var list []string
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	return normalizeQualityList(list)
}

// decodeMovieAliases reads the JSON list stored in movies_config.aliases. A
// plain comma-separated value written by an older configuration is accepted
// too. An empty value means "not looked up yet" and returns nil, so the TMDB
// refresh can tell it apart from a checked movie with no alternative titles.
func decodeMovieAliases(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var aliases []string
	if err := json.Unmarshal([]byte(raw), &aliases); err != nil {
		aliases = strings.Split(raw, ",")
	}
	return cleanMovieAliases(aliases)
}

// encodeMovieAliases serialises the alternative titles for movies_config. A
// nil list is stored as an empty value (still to look up); an empty but
// non-nil list is stored as `[]` (looked up, none found).
func encodeMovieAliases(aliases []string) string {
	if aliases == nil {
		return ""
	}
	data, err := json.Marshal(cleanMovieAliases(aliases))
	if err != nil {
		return ""
	}
	return string(data)
}

// cleanMovieAliases trims, drops empties and removes duplicates without
// changing the order (TMDB puts the most relevant title first).
func cleanMovieAliases(aliases []string) []string {
	cleaned := make([]string, 0, len(aliases))
	seen := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, alias)
	}
	return cleaned
}

// SaveMovieAliases stores the alternative titles of one movie without
// rewriting the whole library: the TMDB refresh runs in the background and
// must not overwrite a form the user is editing.
func SaveMovieAliases(dataDir string, id int64, aliases []string) error {
	if id <= 0 {
		return nil
	}
	conn, err := OpenConfigDB(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = sqlExec(conn, "ALTER TABLE movies_config ADD COLUMN aliases TEXT NOT NULL DEFAULT ''")
	if _, err := conn.Exec("UPDATE movies_config SET aliases=?1 WHERE id=?2", encodeMovieAliases(aliases), id); err != nil {
		return err
	}
	TouchConfigGeneration()
	return nil
}

// encodeTitleTranslations serialises the per-language titles for
// movies_config: a nil map is stored as an empty value (not read yet), an
// empty but non-nil map as `{}` (read, none found).
func encodeTitleTranslations(titles map[string]string) string {
	if titles == nil {
		return ""
	}
	cleaned := make(map[string]string, len(titles))
	for language, title := range titles {
		language = strings.ToLower(strings.TrimSpace(language))
		title = strings.TrimSpace(title)
		if language == "" || title == "" {
			continue
		}
		cleaned[language] = title
	}
	data, err := json.Marshal(cleaned)
	if err != nil {
		return ""
	}
	return string(data)
}

// decodeTitleTranslations reads the per-language titles stored in
// movies_config. An empty value means "not read yet" and returns nil, so the
// refresh can tell it apart from a read that found no translations.
func decodeTitleTranslations(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	titles := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &titles); err != nil {
		return nil
	}
	cleaned := make(map[string]string, len(titles))
	for language, title := range titles {
		language = strings.ToLower(strings.TrimSpace(language))
		title = strings.TrimSpace(title)
		if language == "" || title == "" {
			continue
		}
		cleaned[language] = title
	}
	return cleaned
}

// SaveMovieTitleTranslations stores the per-language titles of one movie
// without rewriting the whole library, like SaveMovieAliases.
func SaveMovieTitleTranslations(dataDir string, id int64, titles map[string]string) error {
	if id <= 0 {
		return nil
	}
	conn, err := OpenConfigDB(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = sqlExec(conn, "ALTER TABLE movies_config ADD COLUMN title_translations TEXT NOT NULL DEFAULT ''")
	if _, err := conn.Exec("UPDATE movies_config SET title_translations=?1 WHERE id=?2", encodeTitleTranslations(titles), id); err != nil {
		return err
	}
	TouchConfigGeneration()
	return nil
}

// SaveLibrary persists the monitored series and movies into `gextto_config.db`.
func SaveLibrary(dataDir string, series []SeriesConfig, movies []MovieConfig) error {
	return saveLibrary(dataDir, series, movies, true, true)
}

// SaveSeriesLibrary replaces only the monitored series. The movies table is not
// read or rewritten, so a concurrent movie save cannot be overwritten by a
// stale series-list snapshot.
func SaveSeriesLibrary(dataDir string, series []SeriesConfig) error {
	return saveLibrary(dataDir, series, nil, true, false)
}

// SaveMoviesLibrary replaces only the monitored movies, without touching the
// series list. Movie ids and all existing compatibility migrations are preserved.
func SaveMoviesLibrary(dataDir string, movies []MovieConfig) error {
	return saveLibrary(dataDir, nil, movies, false, true)
}

func saveLibrary(dataDir string, series []SeriesConfig, movies []MovieConfig, updateSeries, updateMovies bool) error {
	if series == nil {
		series = []SeriesConfig{}
	}
	if movies == nil {
		movies = []MovieConfig{}
	}
	for i := range series {
		series[i].Priority = storedTitlePriority(series[i].Priority)
		series[i].SeasonStrategy = storedSeasonStrategy(series[i].SeasonStrategy)
	}
	for i := range movies {
		movies[i].Priority = storedTitlePriority(movies[i].Priority)
	}
	conn, err := OpenConfigDBWritable(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := sqlExec(conn, "CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);"); err != nil {
		return err
	}
	if updateMovies {
		if err := sqlExec(conn, "CREATE TABLE IF NOT EXISTS movies_config (id INTEGER PRIMARY KEY, name TEXT NOT NULL, year TEXT DEFAULT '', quality TEXT DEFAULT '', language TEXT DEFAULT '', enabled INTEGER DEFAULT 1, subtitle TEXT DEFAULT '', exclude TEXT DEFAULT '', language_requirements TEXT DEFAULT '', subtitle_requirements TEXT DEFAULT '', tmdb_id TEXT DEFAULT '', tvdb_id TEXT DEFAULT '', original_title TEXT DEFAULT '', overview TEXT DEFAULT '', poster_path TEXT DEFAULT '', external_ids TEXT NOT NULL DEFAULT '{}', disable_upgrades INTEGER NOT NULL DEFAULT 0, audio TEXT NOT NULL DEFAULT '', audio_channels TEXT NOT NULL DEFAULT '', aliases TEXT NOT NULL DEFAULT '', title_translations TEXT NOT NULL DEFAULT '', qualities TEXT NOT NULL DEFAULT '[]', cutoff TEXT NOT NULL DEFAULT '', priority TEXT NOT NULL DEFAULT 'normal');"); err != nil {
			return err
		}
		_ = sqlExec(conn, "ALTER TABLE movies_config ADD COLUMN exclude TEXT NOT NULL DEFAULT ''")
		_ = sqlExec(conn, "ALTER TABLE movies_config ADD COLUMN language_requirements TEXT NOT NULL DEFAULT ''")
		_ = sqlExec(conn, "ALTER TABLE movies_config ADD COLUMN subtitle_requirements TEXT NOT NULL DEFAULT ''")
		for _, column := range []string{
			"tmdb_id TEXT NOT NULL DEFAULT ''",
			"tvdb_id TEXT NOT NULL DEFAULT ''",
			"original_title TEXT NOT NULL DEFAULT ''",
			"overview TEXT NOT NULL DEFAULT ''",
			"poster_path TEXT NOT NULL DEFAULT ''",
			"external_ids TEXT NOT NULL DEFAULT '{}'",
			"disable_upgrades INTEGER NOT NULL DEFAULT 0",
			"audio TEXT NOT NULL DEFAULT ''",
			"audio_channels TEXT NOT NULL DEFAULT ''",
			"aliases TEXT NOT NULL DEFAULT ''",
			"title_translations TEXT NOT NULL DEFAULT ''",
			"qualities TEXT NOT NULL DEFAULT '[]'",
			"cutoff TEXT NOT NULL DEFAULT ''",
			"priority TEXT NOT NULL DEFAULT 'normal'",
		} {
			_ = sqlExec(conn, fmt.Sprintf("ALTER TABLE movies_config ADD COLUMN %s", column))
		}
	}
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	if updateSeries {
		encodedSeries, err := json.Marshal(series)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec("INSERT INTO settings(key,value) VALUES ('_migrated_series',?1) ON CONFLICT(key) DO UPDATE SET value=excluded.value", string(encodedSeries)); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if updateMovies {
		// Preserve existing ids when the client sends id: 0 (a recently added
		// movie), matching by name and year. The lookup is inside the write
		// transaction so another movie save cannot change the ids underneath it.
		existingIDs := map[[2]string]int64{}
		rows, err := tx.Query("SELECT id,name,year FROM movies_config")
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for rows.Next() {
			var id int64
			var name, year string
			if err := rows.Scan(&id, &name, &year); err != nil {
				_ = rows.Close()
				_ = tx.Rollback()
				return err
			}
			existingIDs[[2]string{strings.ToLower(name), year}] = id
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return err
		}
		if err := rows.Close(); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec("DELETE FROM movies_config"); err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, movie := range movies {
			id := movie.ID
			if id <= 0 {
				id = existingIDs[[2]string{strings.ToLower(movie.Name), movie.Year}]
			}
			aliases := encodeMovieAliases(movie.Aliases)
			titleTranslations := encodeTitleTranslations(movie.TitleTranslations)
			externalIDs := map[string]string{}
			for key, value := range movie.ExternalIDs {
				externalIDs[key] = value
			}
			if externalIDs["tmdb"] == "" && movie.TmdbID != "" {
				externalIDs["tmdb"] = movie.TmdbID
			}
			if externalIDs["tvdb"] == "" && movie.TvdbID != "" {
				externalIDs["tvdb"] = movie.TvdbID
			}
			externalIDsRaw := encodeTitleTranslations(externalIDs)
			qualities := encodeMovieQualities(movie.Qualities)
			if id > 0 {
				if _, err := tx.Exec(
					"INSERT INTO movies_config(id,name,year,quality,language,enabled,subtitle,exclude,language_requirements,subtitle_requirements,tmdb_id,tvdb_id,original_title,overview,poster_path,external_ids,disable_upgrades,audio,audio_channels,aliases,title_translations,qualities,cutoff,priority) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16,?17,?18,?19,?20,?21,?22,?23,?24)",
					id, movie.Name, movie.Year, movie.Quality, movie.Language, boolToInt(movie.Enabled), movie.Subtitle, movie.Exclude,
					movie.LanguageRequirements, movie.SubtitleRequirements, movie.TmdbID, movie.TvdbID, movie.OriginalTitle,
					movie.Overview, movie.PosterPath, externalIDsRaw, boolToInt(movie.DisableUpgrades), movie.Audio, movie.AudioChannels, aliases,
					titleTranslations, qualities, movie.Cutoff, movie.Priority,
				); err != nil {
					_ = tx.Rollback()
					return err
				}
			} else {
				if _, err := tx.Exec(
					"INSERT INTO movies_config(name,year,quality,language,enabled,subtitle,exclude,language_requirements,subtitle_requirements,tmdb_id,tvdb_id,original_title,overview,poster_path,external_ids,disable_upgrades,audio,audio_channels,aliases,title_translations,qualities,cutoff,priority) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16,?17,?18,?19,?20,?21,?22,?23)",
					movie.Name, movie.Year, movie.Quality, movie.Language, boolToInt(movie.Enabled), movie.Subtitle, movie.Exclude,
					movie.LanguageRequirements, movie.SubtitleRequirements, movie.TmdbID, movie.TvdbID, movie.OriginalTitle,
					movie.Overview, movie.PosterPath, externalIDsRaw, boolToInt(movie.DisableUpgrades), movie.Audio, movie.AudioChannels, aliases,
					titleTranslations, qualities, movie.Cutoff, movie.Priority,
				); err != nil {
					_ = tx.Rollback()
					return err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	TouchConfigGeneration()
	return nil
}

// boolToInt converts a bool to the 0/1 integer SQLite stores.
func boolToInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// PrepareDirs creates the runtime directories.
func (c *Config) PrepareDirs() error {
	_, err := c.PrepareDirsReport()
	return err
}

// PrepareDirsReport creates the working folders. Only the data and state
// folders are required to start: a download, temporary or trash folder that
// cannot be created (a configuration restored on another machine, a NAS not
// mounted yet) is returned as a warning, so the daemon still starts and the
// paths can be fixed from the interface, where Health reports them.
func (c *Config) PrepareDirsReport() (warnings []string, err error) {
	for _, path := range []string{c.DataDir, c.StateDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, err
		}
	}
	optional := []string{c.DownloadDir}
	if c.DownloadTempDir != nil {
		optional = append(optional, *c.DownloadTempDir)
	}
	if c.TrashPath != nil {
		optional = append(optional, *c.TrashPath)
	}
	for _, path := range optional {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", path, err))
		}
	}
	return warnings, nil
}
