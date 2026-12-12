package gextto

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/buzzqw/gextto/internal/bwschedule"
)

// validateBackendSetting provides immediate, field-specific feedback from the
// settings page instead of waiting for a restart to expose a typo.
func validateBackendSetting(key, value string) error {
	raw := strings.TrimSpace(value)
	switch key {
	case "torrent_backend":
		switch raw {
		case "", BackendQbittorrent, BackendGxTorrent:
			return nil
		default:
			return fmt.Errorf("torrent_backend must be qbittorrent or gx-torrent")
		}
	case "qbittorrent_url", "gxtorrent_url":
		if raw == "" {
			return nil
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fmt.Errorf("%s must be a complete http(s) URL", key)
		}
	case "gxtorrent_listen":
		if raw == "" {
			return nil
		}
		if _, port, err := net.SplitHostPort(raw); err != nil || strings.TrimSpace(port) == "" {
			return fmt.Errorf("gxtorrent_listen must be host:port (e.g. 0.0.0.0:8890)")
		}
	case "gxtorrent_proxy":
		return validateGxProxyURL(raw)
	case "qbittorrent_request_timeout_secs", "gxtorrent_request_timeout_secs":
		if raw == "" {
			return nil
		}
		return validateBackendInteger(key, raw, 1, 300)
	case "qbittorrent_poll_interval_ms", "gxtorrent_poll_interval_ms":
		if raw == "" || raw == "0" {
			return nil
		}
		return validateBackendInteger(key, raw, 250, 60000)
	case "qbittorrent_path_mappings", "jellyfin_path_mappings", "plex_path_mappings":
		_, err := ParsePathMappings(value)
		return err
	case "upgrade_until_score":
		if raw == "" {
			return nil
		}
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			return fmt.Errorf("upgrade_until_score must be zero or a positive score")
		}
		return nil
	case latencyGuardSourceKey:
		switch strings.ToLower(raw) {
		case "", latencySourcePing, latencySourceBoth, latencySourceRouter:
			return nil
		}
		return fmt.Errorf("%s must be %q, %q or %q", latencyGuardSourceKey, latencySourcePing, latencySourceBoth, latencySourceRouter)
	case "trash_retention_days":
		if raw == "" {
			return nil
		}
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			return fmt.Errorf("trash_retention_days must be zero or a positive number of days")
		}
		return nil
	}
	return nil
}

// validateGxProxyURL accepts the proxy forms the engine supports:
// socks5://[user:pass@]host:port and http://host:port. Empty clears it.
func validateGxProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return fmt.Errorf("gxtorrent_proxy must be socks5://host:port or http://host:port")
	}
	switch parsed.Scheme {
	case "socks5", "socks5h", "http", "https":
		return nil
	default:
		return fmt.Errorf("gxtorrent_proxy scheme must be socks5, socks5h, http or https")
	}
}

func validateBackendInteger(key, raw string, min, max int64) error {
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < min || value > max {
		return fmt.Errorf("%s must be between %d and %d", key, min, max)
	}
	return nil
}

// pathSettings are the configuration keys that hold filesystem paths.
var pathSettings = map[string]bool{
	"trash_path":          true,
	"archive_root":        true,
	"torrent_dir":         true,
	"torrent_temp_dir":    true,
	"torrent_copy_dir":    true,
	"torrent_ramdisk_dir": true,
}

// pathSettingError is a rejected path value. Error() is the English text the
// JSON API returns; UIText is the Italian source string the settings page
// shows, translated through the interface catalogs like every other label.
type pathSettingError struct {
	Key    string
	UIText string
	reason string
}

func (e *pathSettingError) Error() string { return e.Key + " " + e.reason }

// validatePathSetting rejects path values that are unsafe for the role they
// play. Empty values are allowed (they clear/disable the setting). A path that
// is the filesystem root or that contains the daemon's data/state directory is
// refused: the trash cleanup deletes the contents recursively, so a mistyped
// `trash_path=/` would otherwise erase everything it can reach.
func validatePathSetting(key, value string, cfg *Config) error {
	if !pathSettings[key] {
		return nil
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	cleaned := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleaned) {
		return &pathSettingError{Key: key, UIText: "deve essere un percorso assoluto", reason: "must be an absolute path"}
	}
	if cleaned == string(filepath.Separator) {
		return &pathSettingError{Key: key, UIText: "non può essere la radice del filesystem", reason: "cannot be the filesystem root"}
	}
	// Symlinks resolved on the nearest existing ancestor: a link that points
	// at the filesystem root or at the data folder must not slip past the
	// lexical checks above.
	if resolved := resolvedPathForContainment(cleaned); resolved == string(filepath.Separator) {
		return &pathSettingError{Key: key, UIText: "non può essere la radice del filesystem", reason: "cannot be the filesystem root"}
	}
	if cfg == nil {
		return nil
	}
	for _, critical := range []string{cfg.DataDir, cfg.StateDir, cfg.DownloadDir} {
		if strings.TrimSpace(critical) == "" {
			continue
		}
		if pathWithinResolved(critical, cleaned) {
			return &pathSettingError{Key: key, UIText: "non può contenere la cartella dati o download di Gextto", reason: "cannot contain the Gextto data/download directory"}
		}
	}
	return nil
}

// validateSettingValue is the value check every write of a setting goes
// through — the JSON API, the settings page and the setup wizard — so a value
// one entry point rejects cannot slip in through another.
func validateSettingValue(key, value string, cfg *Config) error {
	if err := validateBackendSetting(key, value); err != nil {
		return err
	}
	if err := validateNumericSetting(key, value); err != nil {
		return err
	}
	if key == settingAllowedHosts {
		if err := validateAllowedHosts(value); err != nil {
			return err
		}
	}
	if key == speedModeSetting {
		if _, err := speedModeWrites(value); err != nil {
			return err
		}
	}
	if key == seedRulesKey {
		if err := validateSeedRulesSetting(value); err != nil {
			return err
		}
	}
	if key == "torrent_tracker_list_url" {
		if raw := strings.TrimSpace(value); raw != "" {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("the tracker list must be an http:// or https:// address")
			}
		}
	}
	if key == latencyGuardTargetKey {
		if err := validateLatencyTarget(value); err != nil {
			return err
		}
	}
	if key == audioCleanupSetting && settingTruthy(value) && !AudioCleanupAvailable() {
		return fmt.Errorf("audio cleanup needs ffprobe, ffmpeg and mkvmerge to be installed")
	}
	if key == audioCleanupLanguageSetting {
		if err := validateAudioCleanupLanguage(value); err != nil {
			return err
		}
	}
	if key == "notify_language" {
		raw := strings.TrimSpace(value)
		if raw != "" && configNotifyLanguage(raw) == "" {
			return fmt.Errorf("%s must be it, en, de, fr, es or pl", key)
		}
	}
	if key == settingIngressContentPolicy {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", ingressPolicyBlock, ingressPolicyQuarantine, ingressPolicyOff:
		default:
			return fmt.Errorf("%s must be block, quarantine or off", key)
		}
	}
	if key == audioCleanupPolicySetting {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", audioCleanupPolicyAll, audioCleanupPolicyBest, audioCleanupPolicyFirst:
		default:
			return fmt.Errorf("%s must be all, best or first", key)
		}
	}
	if key == maintenanceWindowStartSetting || key == maintenanceWindowEndSetting {
		if raw := strings.TrimSpace(value); raw != "" {
			if _, ok := bwschedule.ParseClock(raw); !ok {
				return fmt.Errorf("%s must be a time of day such as 01:00", key)
			}
		}
	}
	if key == audioCleanupUntaggedSetting {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", audioCleanupUntaggedKeep, audioCleanupUntaggedRemove, audioCleanupUntaggedSkip:
		default:
			return fmt.Errorf("%s must be keep, remove or skip", key)
		}
	}
	return validatePathSetting(key, value, cfg)
}

// validateAudioCleanupLanguage accepts an empty value (the default, "ita") or
// a two/three letter ISO 639 code. The tag is compared case-insensitively.
func validateAudioCleanupLanguage(value string) error {
	code := strings.ToLower(strings.TrimSpace(value))
	if code == "" {
		return nil
	}
	if len(code) < 2 || len(code) > 3 {
		return fmt.Errorf("%s must be a two or three letter language code", audioCleanupLanguageSetting)
	}
	for _, character := range code {
		if character < 'a' || character > 'z' {
			return fmt.Errorf("%s must be a two or three letter language code", audioCleanupLanguageSetting)
		}
	}
	return nil
}

// validateLatencyTarget accepts an empty value (the built-in targets), a host
// or a host:port with a numeric port; a URL or spaces are refused.
func validateLatencyTarget(value string) error {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return nil
	}
	host := raw
	if h, port, err := net.SplitHostPort(raw); err == nil {
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%s: invalid port %q", latencyGuardTargetKey, port)
		}
		host = h
	}
	if host == "" || strings.ContainsAny(host, " /\\?#@") {
		return fmt.Errorf("%s must be a host or host:port, not %q", latencyGuardTargetKey, raw)
	}
	return nil
}

// validateNumericSetting rejects a non-numeric value for the settings whose
// reader silently falls back to the default. Without it a typo
// (`score_res_1080p=abc`, a port, the seed ratio) is accepted, does nothing,
// and disables the rule the operator meant to tune — with no error anywhere.
// Empty is always allowed: it clears the setting and the default applies.
func validateNumericSetting(key, value string) error {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return nil
	}
	switch {
	case strings.HasPrefix(key, "score_"):
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return fmt.Errorf("%s must be an integer score", key)
		}
	case key == "upgrade_min_score_diff", key == "cleanup_min_score_diff",
		key == "upgrade_until_score", key == "stall_alternative_after_min",
		key == "stall_alternative_score_drop", key == "torrent_seed_idle_minutes",
		key == settingTorrentDeadSwarmBlocklistDays:
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			return fmt.Errorf("%s must be zero or a positive integer", key)
		}
	case key == "torrent_ed2k_line_share":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 10 || parsed > 90 {
			return fmt.Errorf("%s must be between 10 and 90 percent", key)
		}
	case key == "torrent_upload_trading_share":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 99 {
			return fmt.Errorf("%s must be between 0 and 99 percent", key)
		}
	case key == latencyGuardLineMaxDownKey, key == latencyGuardLineMaxUpKey:
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 10_000_000 {
			return fmt.Errorf("%s must be between 0 and 10000000 KiB/s", key)
		}
	case key == "min_free_space_gb", key == "torrent_seed_ratio":
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || parsed < 0 {
			return fmt.Errorf("%s must be zero or a positive number", key)
		}
	case key == "torrent_port_min", key == "torrent_port_max", key == "amule_port":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 1 || parsed > 65535 {
			return fmt.Errorf("%s must be a port between 1 and 65535", key)
		}
	case key == "ed2k_min_sources":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 1000 {
			return fmt.Errorf("%s must be between 0 and 1000", key)
		}
	case key == "amule_host":
		if strings.ContainsAny(raw, " /\t") {
			return fmt.Errorf("amule_host must be a host name or an IP address")
		}
	case key == "ed2k_search_network":
		switch raw {
		case "kad", "both", "global", "local":
		default:
			return fmt.Errorf("ed2k_search_network must be kad, both, global or local")
		}
	case key == "ed2k_stall_days":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 365 {
			return fmt.Errorf("%s must be between 0 and 365 days", key)
		}
	case key == "feed_auto_disable_days":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 365 {
			return fmt.Errorf("%s must be between 0 and 365 days", key)
		}
	case key == "ed2k_search_timeout_secs":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 5 || parsed > 120 {
			return fmt.Errorf("%s must be between 5 and 120 seconds", key)
		}
	case key == "notify_cooldown_minutes":
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 || parsed > 10080 {
			return fmt.Errorf("%s must be between 0 and 10080 minutes", key)
		}
	}
	return nil
}

// safeTrashRoot also protects configurations already on disk (not just new
// saves): emptying a trash folder that is the filesystem root or an ancestor of
// the data directory would destroy Gextto's own data.
func safeTrashRoot(cfg *Config, root string) bool {
	cleaned := filepath.Clean(strings.TrimSpace(root))
	if cleaned == "" || cleaned == string(filepath.Separator) || cleaned == "." {
		return false
	}
	// A symlink to the filesystem root or to an ancestor of the data folder
	// is as unsafe as the path itself: resolve before comparing.
	if resolved := resolvedPathForContainment(cleaned); resolved == string(filepath.Separator) {
		return false
	}
	if cfg == nil {
		return true
	}
	for _, critical := range []string{cfg.DataDir, cfg.StateDir} {
		if strings.TrimSpace(critical) == "" {
			continue
		}
		if pathWithinResolved(critical, cleaned) {
			return false
		}
	}
	return true
}
