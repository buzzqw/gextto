// Package utils provides shared helpers based on gextto's utils module.
package utils

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// regexCache is a global cache of compiled regexes.
var (
	regexMu    sync.RWMutex
	regexCache = map[string]*regexp.Regexp{}
)

// CachedRegex compiles (and caches) a regular expression.
func CachedRegex(pattern string) (*regexp.Regexp, error) {
	regexMu.RLock()
	compiled, ok := regexCache[pattern]
	regexMu.RUnlock()
	if ok {
		return compiled, nil
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	regexMu.Lock()
	if len(regexCache) < 8192 {
		regexCache[pattern] = compiled
	}
	regexMu.Unlock()
	return compiled, nil
}

// MustCachedRegex is CachedRegex for constant patterns.
func MustCachedRegex(pattern string) *regexp.Regexp {
	re, err := CachedRegex(pattern)
	if err != nil {
		panic(err)
	}
	return re
}

// ParseDateAny parses a date out of arbitrary listing text: relative Italian
// expressions and the common numeric formats.
func ParseDateAny(text string) (time.Time, bool) {
	if strings.TrimSpace(text) == "" {
		return time.Time{}, false
	}
	txt := strings.ToLower(text)
	now := time.Now().UTC()
	if strings.Contains(txt, "oggi") {
		return now, true
	}
	if strings.Contains(txt, "ieri") {
		return now.Add(-24 * time.Hour), true
	}
	if m := MustCachedRegex(`(\d+)\s*(minut[oi]|min|or[ae]|h|giorn[oi]|settiman[ae])\s*fa`).FindStringSubmatch(txt); m != nil {
		quantity, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		unit := m[2]
		var delta time.Duration
		switch {
		case strings.HasPrefix(unit, "min"):
			delta = time.Duration(quantity) * time.Minute
		case strings.HasPrefix(unit, "or") || unit == "h":
			delta = time.Duration(quantity) * time.Hour
		case strings.HasPrefix(unit, "settiman"):
			delta = time.Duration(quantity) * 7 * 24 * time.Hour
		default:
			delta = time.Duration(quantity) * 24 * time.Hour
		}
		return now.Add(-delta), true
	}
	if m := MustCachedRegex(`(20\d{2})[-/](\d{1,2})[-/](\d{1,2})`).FindStringSubmatch(txt); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		if date, ok := utcDate(y, mo, d); ok {
			return date, true
		}
	}
	if m := MustCachedRegex(`(\d{1,2})[-/](\d{1,2})[-/](20\d{2})`).FindStringSubmatch(txt); m != nil {
		d, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		y, _ := strconv.Atoi(m[3])
		if date, ok := utcDate(y, mo, d); ok {
			return date, true
		}
	}
	return time.Time{}, false
}

func utcDate(year, month, day int) (time.Time, bool) {
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

// FlareSolverrLimiter is a small queue shared between RSS and web-search
// callers, because FlareSolverr is stateful and becomes unresponsive when many
// challenges are submitted at once.
var FlareSolverrLimiter = make(chan struct{}, 2)

// AcquireFlareSolverr blocks until a FlareSolverr slot is free.
func AcquireFlareSolverr() {
	FlareSolverrLimiter <- struct{}{}
}

// AcquireFlareSolverrContext waits for a FlareSolverr slot while still
// respecting request cancellation. This prevents a shutdown or an expired
// request from remaining blocked behind other browser sessions.
func AcquireFlareSolverrContext(ctx context.Context) error {
	select {
	case FlareSolverrLimiter <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReleaseFlareSolverr releases a FlareSolverr slot.
func ReleaseFlareSolverr() {
	select {
	case <-FlareSolverrLimiter:
	default:
	}
}

// AtomicWrite writes content to path atomically (tmp file + rename + fsync).
func AtomicWrite(path string, content []byte) error {
	tmp := path + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	if _, err = file.Write(content); err != nil {
		file.Close()
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	if parent := filepath.Dir(path); parent != "" {
		if dir, err := os.Open(parent); err == nil {
			_ = dir.Sync()
			_ = dir.Close()
		}
	}
	return nil
}

const (
	magnetHashV1 = iota
	magnetHashV2
)

// ParsedMagnetHash returns the canonical hash used internally for a magnet: the
// v1 info hash when the magnet carries one, otherwise the first 20 bytes of the
// BEP 52 v2 digest, which is the identity the engine uses on the wire and for
// the DHT topic. A v2 digest of 32 bytes in Gextto and 20 in the engine would be
// two keys for one torrent.
//
// The plain form (no escapes, no fragment) is read directly: the dedup and
// selection passes call this function several times per release, and
// url.Parse plus Query allocates for every parameter of every magnet. Anything
// unusual goes through the exact parser below.
func ParsedMagnetHash(magnet string) (string, bool) {
	if hash, ok, handled := simpleMagnetHash(magnet); handled {
		return hash, ok
	}
	return parsedMagnetHashSlow(magnet)
}

// simpleMagnetHash reads the xt parameters of a plain magnet without
// url.Parse. handled is false for forms whose decoding matters (percent
// escapes, '+', ';' separators, a fragment, control characters): the caller
// then uses the full parser.
func simpleMagnetHash(magnet string) (hash string, ok, handled bool) {
	const prefix = "magnet:?"
	if !strings.HasPrefix(magnet, prefix) {
		return "", false, false
	}
	query := magnet[len(prefix):]
	if strings.ContainsAny(query, "%+;#") ||
		strings.IndexFunc(query, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", false, false
	}
	var v2 string
	for query != "" {
		pair := query
		if index := strings.IndexByte(query, '&'); index >= 0 {
			pair, query = query[:index], query[index+1:]
		} else {
			query = ""
		}
		key, value, _ := strings.Cut(pair, "=")
		if key != "xt" {
			continue
		}
		lower := strings.ToLower(value)
		if strings.HasPrefix(lower, "urn:btih:") {
			if h, valid := v1MagnetHash(strings.TrimPrefix(lower, "urn:btih:")); valid {
				return h, true, true
			}
		} else if strings.HasPrefix(lower, "urn:btmh:") {
			value := strings.TrimPrefix(lower, "urn:btmh:")
			digest, cut := strings.CutPrefix(value, "1220")
			if cut && len(digest) == 64 && isHex(digest) {
				v2 = digest[:40]
			}
		}
	}
	if v2 != "" {
		return v2, true, true
	}
	return "", false, true
}

// v1MagnetHash applies the v1 rule: lowercase alphanumerics only, then 40 hex
// or 32 base32 characters. The value arrives already lowercased.
func v1MagnetHash(value string) (string, bool) {
	clean := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			clean = false
			break
		}
	}
	if clean {
		if len(value) == 40 || len(value) == 32 {
			return value, true
		}
		return "", false
	}
	var filtered strings.Builder
	for _, r := range value {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') {
			filtered.WriteRune(r)
		}
	}
	h := filtered.String()
	if len(h) == 40 || len(h) == 32 {
		return h, true
	}
	return "", false
}

// parsedMagnetHashSlow is the exact parser: url.Parse and Query handle every
// escape and separator the same way the rest of the program expects.
func parsedMagnetHashSlow(magnet string) (string, bool) {
	parsed, err := url.Parse(magnet)
	if err != nil {
		return "", false
	}
	var v2 string
	for _, value := range parsed.Query()["xt"] {
		lower := strings.ToLower(value)
		if strings.HasPrefix(lower, "urn:btih:") {
			if h, ok := v1MagnetHash(strings.TrimPrefix(lower, "urn:btih:")); ok {
				return h, true
			}
		} else if strings.HasPrefix(lower, "urn:btmh:") {
			value := strings.TrimPrefix(lower, "urn:btmh:")
			digest, ok := strings.CutPrefix(value, "1220")
			if !ok {
				continue
			}
			if len(digest) == 64 && isHex(digest) {
				v2 = digest[:40]
			}
		}
	}
	if v2 != "" {
		return v2, true
	}
	return "", false
}

func isHex(value string) bool {
	for _, r := range value {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// MagnetHash extracts the canonical infohash from a magnet.
func MagnetHash(magnet string) (string, bool) {
	return ParsedMagnetHash(magnet)
}

// ParseTimestamp parses the timestamp formats used in the databases: SQLite
// datetime and RFC3339.
func ParseTimestamp(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC(), true
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ParseSizeMB parses sizes like "4.5 GB" / "700 MiB" into megabytes. Returns 0
// when no size is found.
func ParseSizeMB(text string) float64 {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	re := MustCachedRegex(`(?i)([\d.]+)\s*([KMGT])i?B`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	unit := strings.ToUpper(m[2])
	switch unit {
	case "K":
		return value / 1024.0
	case "M":
		return value
	case "G":
		return value * 1024.0
	case "T":
		return value * 1024.0 * 1024.0
	default:
		return value
	}
}

func encodeTracker(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
			b == '/' || b == ':' || b == '?' || b == '.' || b == '_' || b == '-' || b == '~' {
			out.WriteByte(b)
		} else {
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// SanitizeMagnet normalises a magnet: keeps the canonical hash, a display name
// and the announce trackers (sorted and de-duplicated).
func SanitizeMagnet(input string, fallbackTitle *string) (string, bool) {
	input = strings.TrimSpace(input)
	if !strings.HasPrefix(input, "magnet:?") {
		return "", false
	}
	input = unescapeMagnetSeparators(input)
	parsed, err := url.Parse(input)
	if err != nil {
		return "", false
	}
	// One parse, one Query: the kind and the name/tracker values come from the
	// same decoded query (the old path parsed the magnet twice).
	query := parsed.Query()
	kind, hash, ok := magnetKindFromQuery(query)
	if !ok {
		return "", false
	}
	var out strings.Builder
	if kind == magnetHashV2 {
		out.WriteString("magnet:?xt=urn:btmh:1220")
	} else {
		out.WriteString("magnet:?xt=urn:btih:")
	}
	out.WriteString(hash)
	name := ""
	for _, dn := range query["dn"] {
		name = dn
		break
	}
	if name == "" && fallbackTitle != nil {
		name = *fallbackTitle
	}
	if name != "" {
		out.WriteString("&dn=")
		out.WriteString(url.QueryEscape(name))
	}
	trackers := query["tr"]
	filtered := make([]string, 0, len(trackers))
	for _, t := range trackers {
		if strings.TrimSpace(t) != "" {
			filtered = append(filtered, t)
		}
	}
	sort.Strings(filtered)
	filtered = dedup(filtered)
	for _, t := range filtered {
		out.WriteString("&tr=")
		out.WriteString(encodeTracker(t))
	}
	return out.String(), true
}

// unescapeMagnetSeparators turns the escaped separators an upstream may hand
// over (`&amp;dn=`, `&#38;tr=`, ...) back into '&'. A magnet that travelled
// through HTML or a feed sanitiser carries them; url.Parse then reports
// "invalid semicolon separator in query" and drops everything after the
// semicolon, so the name and the trackers would be lost while the infohash
// survives. Only an entity that introduces a magnet parameter is rewritten, so
// a literal "&amp;" inside a title stays as it is.
func unescapeMagnetSeparators(input string) string {
	if !strings.Contains(input, "&amp;") && !strings.Contains(input, "&#38;") &&
		!strings.Contains(input, "&#x26;") && !strings.Contains(input, "&#X26;") {
		return input
	}
	entities := []string{"&amp;", "&#38;", "&#x26;", "&#X26;"}
	var out strings.Builder
	out.Grow(len(input))
	for i := 0; i < len(input); {
		matched := ""
		for _, entity := range entities {
			if strings.HasPrefix(input[i:], entity) {
				matched = entity
				break
			}
		}
		if matched != "" && startsMagnetParam(input[i+len(matched):]) {
			out.WriteByte('&')
			i += len(matched)
			continue
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String()
}

// startsMagnetParam reports whether rest opens a magnet parameter: at least
// two letters followed by '=' (dn=, tr=, xl=, ...).
func startsMagnetParam(rest string) bool {
	letters := 0
	for letters < len(rest) && letters < 16 {
		c := rest[letters]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			letters++
			continue
		}
		break
	}
	return letters >= 2 && letters < len(rest) && rest[letters] == '='
}

// magnetKindFromQuery applies the xt rules to an already decoded query.
func magnetKindFromQuery(query url.Values) (int, string, bool) {
	var v2 string
	for _, value := range query["xt"] {
		lower := strings.ToLower(value)
		if strings.HasPrefix(lower, "urn:btih:") {
			if h, ok := v1MagnetHash(strings.TrimPrefix(lower, "urn:btih:")); ok {
				return magnetHashV1, h, true
			}
		} else if strings.HasPrefix(lower, "urn:btmh:") {
			value := strings.TrimPrefix(lower, "urn:btmh:")
			if digest, ok := strings.CutPrefix(value, "1220"); ok && len(digest) == 64 && isHex(digest) {
				v2 = digest
			}
		}
	}
	if v2 != "" {
		return magnetHashV2, v2, true
	}
	return 0, "", false
}

func dedup(values []string) []string {
	if len(values) == 0 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

// IndexASCIIFold is strings.Index with ASCII case folding, for a lower-case
// ASCII needle such as "</script". It searches the original bytes: the offset
// it returns is valid in s, which an index into strings.ToLower(s) is not when
// s holds invalid UTF-8 (a Latin-1 page) or a rune whose lower case has another
// length. It allocates nothing, so a page with many scripts is not copied once
// per script.
func IndexASCIIFold(s, needle string) int {
	if needle == "" {
		return 0
	}
	lower := func(c byte) byte {
		if 'A' <= c && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}
	for i := 0; i+len(needle) <= len(s); i++ {
		j := 0
		for j < len(needle) && lower(s[i+j]) == needle[j] {
			j++
		}
		if j == len(needle) {
			return i
		}
	}
	return -1
}

// RedactURLSecrets removes API keys from URLs embedded in error messages.
func RedactURLSecrets(input string) string {
	output := input
	searchFrom := 0
	for {
		if searchFrom >= len(output) {
			break
		}
		// The earlier of the two spellings: taking "apikey=" first skipped an
		// "api_key=" before it, which then stayed in the clear. The search
		// runs on the original bytes, so the offset is valid in output (an
		// index into strings.ToLower(output) is not, past invalid UTF-8).
		idx := IndexASCIIFold(output[searchFrom:], "apikey=")
		if other := IndexASCIIFold(output[searchFrom:], "api_key="); other >= 0 && (idx < 0 || other < idx) {
			idx = other
		}
		if idx < 0 {
			break
		}
		keyStart := searchFrom + idx
		eq := strings.IndexByte(output[keyStart:], '=')
		if eq < 0 {
			break
		}
		valueStart := keyStart + eq + 1
		if valueStart >= len(output) {
			break
		}
		valueEnd := len(output)
		for i := valueStart; i < len(output); i++ {
			switch output[i] {
			case '&', ' ', ')', ']', '"':
				valueEnd = i
			}
			if valueEnd != len(output) {
				break
			}
		}
		if strings.EqualFold(output[valueStart:valueEnd], "[redacted]") {
			searchFrom = valueEnd
			continue
		}
		output = output[:valueStart] + "[redacted]" + output[valueEnd:]
		searchFrom = valueStart + len("[redacted]")
	}
	// Telegram bot tokens travel in the path: /bot<id>:<secret>/method.
	return telegramBotTokenRe.ReplaceAllString(output, "/bot[redacted]")
}

var telegramBotTokenRe = regexp.MustCompile(`/bot[0-9]+:[A-Za-z0-9_-]+`)

// EnsureDir creates a directory tree.
func EnsureDir(path string) error {
	return os.MkdirAll(path, 0o755)
}

// StableID returns the SHA-1 hex digest of value.
func StableID(value string) string {
	sum := sha1.Sum([]byte(value))
	return hex.EncodeToString(sum[:])
}

// TorrentInfoHash returns the v1 infohash of a bencoded .torrent file.
func TorrentInfoHash(bytes []byte) (string, bool) {
	start, end, ok := bencodeInfoSpan(bytes)
	if !ok {
		return "", false
	}
	sum := sha1.Sum(bytes[start:end])
	return hex.EncodeToString(sum[:]), true
}

// TorrentPrivate reports whether a bencoded .torrent sets private=1 in its
// info dictionary (BEP 27): such a torrent must not be looked up on the DHT.
func TorrentPrivate(bytes []byte) bool {
	start, end, ok := bencodeInfoSpan(bytes)
	if !ok || start >= end || bytes[start] != 'd' {
		return false
	}
	info := bytes[:end]
	index := start + 1
	for index < end && info[index] != 'e' {
		keyEnd, ok := bencodeValueEnd(info, index)
		if !ok {
			return false
		}
		valueEnd, ok := bencodeValueEnd(info, keyEnd)
		if !ok || valueEnd > end {
			return false
		}
		if string(info[index:keyEnd]) == "7:private" {
			return string(info[keyEnd:valueEnd]) == "i1e"
		}
		index = valueEnd
	}
	return false
}

// TorrentName returns the name in the info dictionary of a bencoded .torrent
// file (the folder or file name the torrent creates).
func TorrentName(bytes []byte) (string, bool) {
	start, end, ok := bencodeInfoSpan(bytes)
	if !ok || start >= end || bytes[start] != 'd' {
		return "", false
	}
	info := bytes[:end]
	index := start + 1
	for index < end && info[index] != 'e' {
		keyEnd, ok := bencodeValueEnd(info, index)
		if !ok {
			return "", false
		}
		valueEnd, ok := bencodeValueEnd(info, keyEnd)
		if !ok || valueEnd > end {
			return "", false
		}
		if string(info[index:keyEnd]) == "4:name" {
			colon := indexByteFrom(info, keyEnd, ':')
			if colon < 0 || colon >= valueEnd {
				return "", false
			}
			return string(info[colon+1 : valueEnd]), true
		}
		index = valueEnd
	}
	return "", false
}

// maxBencodeDepth bounds the recursion of bencodeValueEnd so a deeply nested
// (hostile) .torrent cannot overflow the stack.
const maxBencodeDepth = 64

func bencodeValueEnd(bytes []byte, start int) (int, bool) {
	return bencodeValueEndDepth(bytes, start, 0)
}

func bencodeValueEndDepth(bytes []byte, start, depth int) (int, bool) {
	if depth > maxBencodeDepth {
		return 0, false
	}
	if start >= len(bytes) {
		return 0, false
	}
	switch {
	case bytes[start] == 'i':
		idx := indexByteFrom(bytes, start+1, 'e')
		if idx < 0 {
			return 0, false
		}
		return idx + 1, true
	case bytes[start] == 'l':
		index := start + 1
		for index < len(bytes) && bytes[index] != 'e' {
			next, ok := bencodeValueEndDepth(bytes, index, depth+1)
			if !ok {
				return 0, false
			}
			index = next
		}
		if index >= len(bytes) {
			return 0, false
		}
		return index + 1, true
	case bytes[start] == 'd':
		index := start + 1
		for index < len(bytes) && bytes[index] != 'e' {
			next, ok := bencodeValueEndDepth(bytes, index, depth+1)
			if !ok {
				return 0, false
			}
			next, ok = bencodeValueEndDepth(bytes, next, depth+1)
			if !ok {
				return 0, false
			}
			index = next
		}
		if index >= len(bytes) {
			return 0, false
		}
		return index + 1, true
	case bytes[start] >= '0' && bytes[start] <= '9':
		colon := indexByteFrom(bytes, start, ':')
		if colon < 0 {
			return 0, false
		}
		length, err := strconv.Atoi(string(bytes[start:colon]))
		if err != nil || length < 0 || length > len(bytes)-colon-1 {
			return 0, false
		}
		return colon + 1 + length, true
	default:
		return 0, false
	}
}

func indexByteFrom(bytes []byte, start int, target byte) int {
	for i := start; i < len(bytes); i++ {
		if bytes[i] == target {
			return i
		}
	}
	return -1
}

func bencodeInfoSpan(bytes []byte) (int, int, bool) {
	if len(bytes) == 0 || bytes[0] != 'd' {
		return 0, 0, false
	}
	index := 1
	for index < len(bytes) && bytes[index] != 'e' {
		keyStart := index
		keyEnd, ok := bencodeValueEnd(bytes, keyStart)
		if !ok {
			return 0, 0, false
		}
		valueStart := keyEnd
		valueEnd, ok := bencodeValueEnd(bytes, valueStart)
		if !ok {
			return 0, 0, false
		}
		if string(bytes[keyStart:keyEnd]) == "4:info" {
			return valueStart, valueEnd, true
		}
		index = valueEnd
	}
	return 0, 0, false
}

// CondensedKey lowercases and keeps only alphanumerics (legacy mfs_key).
func CondensedKey(value string) string {
	var out strings.Builder
	for _, r := range value {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			out.WriteRune(r)
		}
	}
	return strings.ToLower(out.String())
}

var extractCleanMovieNameReplacer = strings.NewReplacer(".", " ", "_", " ")

// ExtractCleanMovieName extracts the readable movie name from a release title.
func ExtractCleanMovieName(title string) string {
	cleaned := stripBrackets(title)
	cleaned = extractCleanMovieNameReplacer.Replace(cleaned)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	trimmed := func(value string) string {
		return strings.TrimSpace(strings.TrimRight(value, "(-._ "))
	}
	if found := MustCachedRegex(`\b(19\d{2}|20[012]\d)\b`).FindStringIndex(cleaned); found != nil {
		name := trimmed(cleaned[:found[0]])
		if len([]rune(name)) > 2 {
			return name
		}
	}
	techRe := `(?i)\b(2160p|1080p|720p|576p|480p|4k|uhd|blu[-\s]?ray|bluray|bdrip|dvdrip|dvdscr|dvd|webrip|web[-\s]?dl|webdl|web|hdtv|pdtv|ts|cam|hdrip|h[\.\s]?264|h[\.\s]?265|x264|x265|xvid|divx|hevc|avc|aac|ac3|ddp[57]|dd[57]\.?1|dts|truehd|flac|mp3|opus|ita|eng|multi|sub|subs|dub|hdr10\+|hdr10|hdr|dv|sdr|remux|proper|repack|extended|theatrical|mkv|mp4|avi|m4v)\b`
	if found := MustCachedRegex(techRe).FindStringIndex(cleaned); found != nil {
		name := trimmed(cleaned[:found[0]])
		if len([]rune(name)) > 2 {
			return name
		}
	}
	fallback := strings.TrimSpace(cleaned)
	if fallback == "" {
		return strings.TrimSpace(title)
	}
	return fallback
}

func stripBrackets(value string) string {
	var out strings.Builder
	depth := 0
	for _, r := range value {
		switch r {
		case '[', '{':
			depth++
		case ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				out.WriteRune(r)
			}
		}
	}
	return out.String()
}

// NetworkInterface describes one network interface with IPv4 and type.
type NetworkInterface struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
	Kind string `json:"kind"`
}

// ClassifyInterface classifies an interface from its name.
func ClassifyInterface(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "lo"):
		return "Loopback"
	case strings.HasPrefix(lower, "wl"),
		strings.HasPrefix(lower, "wlan"),
		strings.HasPrefix(lower, "wifi"),
		strings.HasPrefix(lower, "wi-fi"),
		strings.HasPrefix(lower, "airport"):
		return "WiFi"
	case strings.HasPrefix(lower, "tun"),
		strings.HasPrefix(lower, "wg"),
		strings.HasPrefix(lower, "ppp"),
		strings.HasPrefix(lower, "utun"),
		strings.HasPrefix(lower, "tailscale"),
		strings.HasPrefix(lower, "tap"):
		return "VPN"
	default:
		return "Ethernet"
	}
}

// NetworkInterfaces detects interfaces with IPv4 and type, excluding loopback.
func NetworkInterfaces() []NetworkInterface {
	ifaces, err := net.Interfaces()
	var result []NetworkInterface
	if err == nil {
		for _, iface := range ifaces {
			addrs, _ := iface.Addrs()
			ip := ""
			for _, addr := range addrs {
				var parsed net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					parsed = v.IP
				case *net.IPAddr:
					parsed = v.IP
				}
				if parsed != nil && parsed.To4() != nil {
					ip = parsed.String()
					break
				}
			}
			if ip != "" {
				result = append(result, NetworkInterface{Name: iface.Name, IP: ip, Kind: ClassifyInterface(iface.Name)})
			}
		}
	}
	if result == nil {
		result = interfacesViaSysfs()
	}
	filtered := result[:0]
	for _, iface := range result {
		if iface.Kind != "Loopback" {
			filtered = append(filtered, iface)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Name < filtered[j].Name })
	return filtered
}

func interfacesViaSysfs() []NetworkInterface {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil
	}
	var result []NetworkInterface
	for _, entry := range entries {
		result = append(result, NetworkInterface{Name: entry.Name(), Kind: ClassifyInterface(entry.Name())})
	}
	return result
}
