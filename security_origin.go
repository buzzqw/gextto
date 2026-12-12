package gextto

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
)

// hostNameWithoutPort reduces a Host value or an allowed-hosts entry to its
// bare name: a port (host:port, [v6]:port) is dropped, IPv6 brackets are
// removed and a trailing dot is trimmed.
func hostNameWithoutPort(host string) string {
	name := strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	return strings.TrimSuffix(name, ".")
}

// hostAllowedBasic mirrors the daemon's hostAllowed (cmd/gx-torrent/security.go):
// an IP literal (IPv4 or IPv6) or localhost is accepted, a plain name is not —
// a plain name is the DNS-rebinding vector, because an attacker's name can
// resolve to this machine and then looks same-origin to every check below it.
func hostAllowedBasic(host string) bool {
	name := hostNameWithoutPort(host)
	if name == "" {
		return false
	}
	if strings.EqualFold(name, "localhost") {
		return true
	}
	return net.ParseIP(name) != nil
}

// parseAllowedHosts parses the allowed_hosts setting: a comma/semicolon/newline
// separated list of host[:port] entries, compared by name without port.
func parseAllowedHosts(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if name := hostNameWithoutPort(field); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// allowedHostsFromConfig is the extra Host names the operator listed.
func allowedHostsFromConfig(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	return parseAllowedHosts(cfg.Settings[settingAllowedHosts])
}

// validateAllowedHosts rejects an allowed_hosts value whose entries are not
// plain host names or IP literals with an optional numeric port: a scheme, a
// path or a wildcard would quietly reopen the rebinding hole the setting
// exists to close for specific names.
func validateAllowedHosts(value string) error {
	for _, entry := range parseAllowedHosts(value) {
		if strings.ContainsAny(entry, "/\\?#@*") || strings.Contains(entry, "://") {
			return fmt.Errorf("%s must list host names or IP addresses (host or host:port), separated by commas", settingAllowedHosts)
		}
		if entry == "" {
			continue
		}
	}
	// Ports are checked on the raw entries before parseAllowedHosts drops them.
	for _, raw := range strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	}) {
		if _, port, err := net.SplitHostPort(raw); err == nil {
			n, convErr := strconv.Atoi(port)
			if convErr != nil || n < 1 || n > 65535 {
				return fmt.Errorf("%s must list host names or IP addresses (host or host:port), separated by commas", settingAllowedHosts)
			}
		} else if strings.Count(raw, ":") == 1 {
			// A single colon means host:port with an unparseable split.
			return fmt.Errorf("%s must list host names or IP addresses (host or host:port), separated by commas", settingAllowedHosts)
		}
	}
	return nil
}

// Refusals are logged once per host name for a while, so a rebinding page (or
// a misconfigured proxy) cannot flood the log with one line per request.
var hostRefusalLog = struct {
	sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

const hostRefusalLogInterval = 5 * time.Minute

// hostRefusalLogMaxEntries bounds the refusal log: without it, Host-header
// flooding with distinct names would grow the map forever.
const hostRefusalLogMaxEntries = 128

func logHostRefusal(host string) {
	now := time.Now()
	hostRefusalLog.Lock()
	if len(hostRefusalLog.last) >= hostRefusalLogMaxEntries {
		// Clear rather than evict: the rate-limit memory is a nicety, and
		// resetting it after 128 distinct refused hosts keeps the map
		// bounded under flooding.
		hostRefusalLog.last = map[string]time.Time{}
	}
	if last, ok := hostRefusalLog.last[host]; ok && now.Sub(last) < hostRefusalLogInterval {
		hostRefusalLog.Unlock()
		return
	}
	hostRefusalLog.last[host] = now
	hostRefusalLog.Unlock()
	logging.Warn(fmt.Sprintf("Refused a request with the host name «%s», which is not an IP address, localhost or a name listed in the allowed hosts setting", host))
}

// hostAllowlistGuard refuses requests whose Host header is neither an IP
// literal, localhost, nor a name the operator listed in allowed_hosts. It is
// the defence against DNS rebinding that crossOriginGuard cannot give: under
// rebinding the attacker's Origin and Host agree with each other, so only an
// allowlist on the Host name itself tells the request apart from a local one.
func hostAllowlistGuard(s *AppState, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hostAllowedBasic(r.Host) {
			next.ServeHTTP(w, r)
			return
		}
		name := hostNameWithoutPort(r.Host)
		for _, allowed := range allowedHostsFromConfig(latestConfig(s)) {
			if strings.EqualFold(allowed, name) {
				next.ServeHTTP(w, r)
				return
			}
		}
		logHostRefusal(r.Host)
		if requestWantsJSON(r) {
			jsonError(w, http.StatusForbidden, "host not allowed: use an IP address, localhost, or list the name in the allowed hosts setting")
			return
		}
		http.Error(w, "host not allowed: use an IP address, localhost, or list the name in the allowed hosts setting", http.StatusForbidden)
	})
}

// crossOriginGuard refuses cross-site state-changing requests, so a page served
// from another origin cannot reconfigure Gextto (settings, hooks, torrent
// actions) through the browser of a user who is on the local network. Gextto is
// meant for a trusted LAN and, by default, does not require a login from local
// addresses, so without this guard a malicious page could drive the API with
// the visitor's browser.
//
// It is built on net/http.CrossOriginProtection: the safe methods (GET, HEAD,
// OPTIONS) always pass, same-origin requests pass, and requests without an
// Origin/Sec-Fetch-Site header (curl, the TUI, the internal mux, other
// non-browser clients) pass too. Only browser requests that declare themselves
// cross-site are refused.
func crossOriginGuard(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logging.Warn(fmt.Sprintf("🛡️ Refused a request to %s %s coming from another site (%s)",
			r.Method, r.URL.Path, r.Header.Get("Origin")))
		if requestWantsJSON(r) {
			jsonError(w, http.StatusForbidden, "cross-origin request refused")
			return
		}
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
	}))
	guarded := protection.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This is the outermost web guard: pages, fragments, API responses and
		// refusals must all refuse to be embedded by another site.
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		guarded.ServeHTTP(w, r)
	})
}
