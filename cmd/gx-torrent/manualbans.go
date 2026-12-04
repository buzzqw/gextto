package main

// manualbans.go is the list of addresses the operator bans by hand: single
// addresses, CIDR blocks and IPv4 ranges, kept beside the IP filter list (a
// reload or refresh of the list keeps them) and applied wherever the filter
// applies. Standalone it is a setting (and qBittorrent's banned_IPs
// preference); managed, Gextto passes it with -banned-ips.

import (
	"strings"
)

// bannedIPsKey holds the manual bans, one per line.
const bannedIPsKey = "banned-ips"

// bannedIPsUnset tells a missing setting apart from one saved empty.
const bannedIPsUnset = "\x00"

// bannedIPs returns the manual bans: the saved list, or the start-up one.
func (d *Daemon) bannedIPs() []string {
	raw := d.opts.Network.BannedIPs
	if d.opts.Settings != nil {
		if v := d.opts.Settings.Get(bannedIPsKey, bannedIPsUnset); v != bannedIPsUnset {
			raw = v
		}
	}
	return splitRuleList(raw)
}

// applyManualBans installs the manual bans in the current session; it is
// called when a session opens and whenever the list is saved. Entries that
// are not addresses are reported once in the log and left out.
func (d *Daemon) applyManualBans() {
	d.mu.Lock()
	session := d.session
	d.mu.Unlock()
	if session == nil {
		return
	}
	d.applyManualBansTo(session)
}

// applyManualBansTo is applyManualBans on a given session, for callers that
// already hold d.mu (openSessionLocked).
func (d *Daemon) applyManualBansTo(session interface {
	SetManualBans([]string) (int, []string)
}) {
	entries := d.bannedIPs()
	n, invalid := session.SetManualBans(entries)
	if len(invalid) > 0 {
		logfWarn("%d banned addresses could not be read and are ignored: %s", len(invalid), strings.Join(invalid, ", "))
	}
	if n > 0 {
		logf("%d addresses or ranges you banned by hand are blocked", n)
	}
}
