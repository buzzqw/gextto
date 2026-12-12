// Package ical holds the RFC 5545 text helpers shared by Gextto's calendar
// feed and the gx-torrent daemon's wanted-series calendar, which used to
// carry two slightly divergent copies of the same code.
package ical

import "strings"

var escapeReplacer = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`)

// Escape escapes a TEXT value (RFC 5545 §3.3.11).
func Escape(value string) string {
	return escapeReplacer.Replace(value)
}

// Fold splits a content line at 75 octets without breaking a UTF-8 character
// (RFC 5545 §3.1). Continuation lines start with a space, which the 74-octet
// budget of the following chunks accounts for. Fold does not append the
// terminating CRLF: callers that write CRLF-terminated lines add it.
func Fold(line string) string {
	if len(line) <= 75 {
		return line
	}
	var out strings.Builder
	limit := 75
	for len(line) > limit {
		cut := limit
		for cut > 0 && (line[cut]&0xC0) == 0x80 {
			cut--
		}
		out.WriteString(line[:cut])
		out.WriteString("\r\n ")
		line = line[cut:]
		limit = 74 // the leading space of the continuation counts
	}
	out.WriteString(line)
	return out.String()
}
