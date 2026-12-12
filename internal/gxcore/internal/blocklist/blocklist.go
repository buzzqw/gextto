package blocklist

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
)

var errNotIPv4Address = errors.New("address is not ipv4")

var errAllowRule = errors.New("allow rule")

// Blocklist holds the blocked IP ranges. IPv4 and IPv6 rules are kept as
// sorted, merged interval slices and queried with a binary search: one rule
// costs a few bytes, instead of the segment-tree node per interval endpoint
// used before, and a lookup allocates nothing.
type Blocklist struct {
	logger Logger

	v4 []ipRange
	v6 []ip6Range

	// manual4/manual6 are the operator's own bans (SetManual): they live
	// beside the loaded list, so reloading or refreshing it keeps them.
	manual4 []ipRange
	manual6 []ip6Range

	m     sync.RWMutex
	count int
}

// Logger prints error messages during loading. Arguments are handled in the manner of fmt.Printf.
type Logger func(format string, v ...any)

// New returns a new Blocklist.
func New() *Blocklist {
	return NewLogger(nil)
}

// NewLogger returns a new Blocklist with a logger that prints error messages during loading.
func NewLogger(logger Logger) *Blocklist {
	return &Blocklist{logger: logger}
}

// Len returns the number of rules in the Blocklist.
func (b *Blocklist) Len() int {
	b.m.RLock()
	defer b.m.RUnlock()
	return b.count
}

// Blocked returns true if ip is in Blocklist.
func (b *Blocklist) Blocked(ip net.IP) bool {
	b.m.RLock()
	defer b.m.RUnlock()

	if ip4 := ip.To4(); ip4 != nil {
		v := binary.BigEndian.Uint32(ip4)
		return v4Contains(b.v4, v) || v4Contains(b.manual4, v)
	}
	if ip16 := ip.To16(); ip16 != nil {
		return v6Contains(b.v6, ip16) || v6Contains(b.manual6, ip16)
	}
	return false
}

// SetManual replaces the operator's own bans. Each entry is one address
// (IPv4 or IPv6), a CIDR block or an IPv4 range "a.b.c.d-e.f.g.h"; empty
// entries and "#" comments are skipped. It returns how many entries were
// installed and the ones it could not read, which are left out.
func (b *Blocklist) SetManual(entries []string) (int, []string) {
	var v4 []ipRange
	var v6 []ip6Range
	var invalid []string
	for _, raw := range entries {
		e := strings.TrimSpace(raw)
		if e == "" || e[0] == '#' {
			continue
		}
		line := e
		if ip := net.ParseIP(e); ip != nil {
			if ip.To4() != nil {
				line = e + "/32"
			} else {
				line = e + "/128"
			}
		}
		r4, err := parseCIDR([]byte(line))
		switch {
		case err == nil:
			v4 = append(v4, r4)
		case err == errNotIPv4Address:
			if r6, ok := parseV6CIDR([]byte(line)); ok {
				v6 = append(v6, r6)
			} else {
				invalid = append(invalid, e)
			}
		default:
			invalid = append(invalid, e)
		}
	}
	b.m.Lock()
	b.manual4, b.manual6 = sortMergeV4(v4), sortMergeV6(v6)
	b.m.Unlock()
	return len(v4) + len(v6), invalid
}

// Reload the rules by reading new rules from a io.Reader. The parse runs
// outside the lock, like SetManual: a large list takes seconds to read, and
// Blocked is on the hot path of the DHT loop and the dial resolver, so
// holding the write lock through it would freeze every peer decision for the
// duration. Only the swap of the finished slices takes the lock.
func (b *Blocklist) Reload(r io.Reader) (int, error) {
	v4, v6, nv4, nv6, err := load(r, b.logger)
	if err != nil {
		return nv4 + nv6, err
	}

	b.m.Lock()
	b.v4 = v4
	b.v6 = v6
	b.count = nv4 + nv6
	count := b.count
	b.m.Unlock()
	return count, nil
}

// Rules is a parsed rule set. Its slices are never modified after a load, so
// one set can be installed into another Blocklist without reading the source
// again.
type Rules struct {
	v4    []ipRange
	v6    []ip6Range
	count int
}

// Len returns the number of rules in the set.
func (r Rules) Len() int { return r.count }

// Rules returns the current rule set.
func (b *Blocklist) Rules() Rules {
	b.m.RLock()
	defer b.m.RUnlock()
	return Rules{v4: b.v4, v6: b.v6, count: b.count}
}

// SetRules installs a rule set taken from Rules and returns its rule count.
func (b *Blocklist) SetRules(r Rules) int {
	b.m.Lock()
	defer b.m.Unlock()
	b.v4, b.v6, b.count = r.v4, r.v6, r.count
	return b.count
}

func load(r io.Reader, logger Logger) ([]ipRange, []ip6Range, int, int, error) {
	var v4 []ipRange
	var v6 []ip6Range
	var nv4, nv6 int
	var hasError bool
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		l := bytes.TrimSpace(scanner.Bytes())
		if len(l) == 0 {
			continue
		}
		if l[0] == '#' {
			continue
		}
		r4, err := parseCIDR(l)
		if err == errAllowRule {
			continue
		}
		if err == errNotIPv4Address {
			// IPv6 CIDR rules are kept in a separate interval list,
			// apart from the IPv4 ranges.
			if r6, ok := parseV6CIDR(l); ok {
				v6 = append(v6, r6)
				nv6++
			}
			continue
		}
		if err != nil {
			hasError = true
			if logger != nil {
				logger("cannot parse blocklist line (%q): %q", string(l), err.Error())
			}
			continue
		}
		v4 = append(v4, r4)
		nv4++
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, 0, 0, err
	}
	if nv4+nv6 == 0 && hasError {
		// Probably we couln't decode the stream correctly.
		// At least one line must be correct before we consider the load operation as successful.
		return nil, nil, 0, 0, errors.New("no valid rules")
	}
	return sortMergeV4(v4), sortMergeV6(v6), nv4, nv6, nil
}

// ipRange is an inclusive IPv4 range.
type ipRange struct {
	first, last uint32
}

// parseCIDR parses one rule. Besides CIDR, the engine accepts
// the formats Gextto uses for libtorrent:
//
//	1.2.3.0-1.2.3.255              plain range
//	Some name:1.2.3.0-1.2.3.255    P2P / PeerGuardian
//	001.002.003.000 - 001.002.003.255 , 000 , name   eMule ipfilter.dat
//
// IPv4 rules and the formats below; IPv6 CIDR rules go to a separate list.
func parseCIDR(b []byte) (r ipRange, err error) {
	// The range forms are parsed on the bytes of the line: a filter has
	// hundreds of thousands of rules, and strings per line would allocate tens
	// of megabytes at every load.
	if bytes.IndexByte(b, '-') < 0 {
		_, ipnet, perr := net.ParseCIDR(string(b))
		if perr != nil {
			err = perr
			return
		}
		if len(ipnet.IP) != 4 || len(ipnet.Mask) != 4 {
			err = errNotIPv4Address
			return
		}
		r.first = binary.BigEndian.Uint32(ipnet.IP)
		r.last = r.first | ^binary.BigEndian.Uint32(ipnet.Mask)
		return
	}
	line := b
	// P2P first: "Acme, Inc:1.2.3.0-1.2.3.255" has a comma in its label and
	// was taken for an eMule line, so the rule was dropped without a word.
	if colon := bytes.LastIndexByte(line, ':'); colon >= 0 {
		if left, right, ok := bytes.Cut(line[colon+1:], []byte{'-'}); ok {
			first, okFirst := parseIPv4(left)
			last, okLast := parseIPv4(right)
			if okFirst && okLast {
				r.first, r.last = min(first, last), max(first, last)
				return
			}
		}
	}
	if comma := bytes.IndexByte(line, ','); comma >= 0 {
		// eMule: "first - last , level , description". Level >= 128 allows.
		level := line[comma+1:]
		if next := bytes.IndexByte(level, ','); next >= 0 {
			level = level[:next]
		}
		if n, ok := parseDecimal(bytes.TrimSpace(level)); ok && n >= 128 {
			err = errAllowRule
			return
		}
		line = line[:comma]
	} else if colon := bytes.LastIndexByte(line, ':'); colon >= 0 {
		line = line[colon+1:]
	}
	left, right, _ := bytes.Cut(line, []byte{'-'})
	first, okFirst := parseIPv4(left)
	last, okLast := parseIPv4(right)
	if !okFirst || !okLast {
		err = errNotIPv4Address
		return
	}
	r.first, r.last = first, last
	if r.last < r.first {
		r.first, r.last = r.last, r.first
	}
	return
}

// parseIPv4 accepts zero-padded octets (eMule writes 001.002.003.004).
func parseIPv4(s []byte) (uint32, bool) {
	s = bytes.TrimSpace(s)
	var v uint32
	for i := 0; i < 4; i++ {
		part := s
		if dot := bytes.IndexByte(s, '.'); dot >= 0 {
			if i == 3 {
				return 0, false
			}
			part, s = s[:dot], s[dot+1:]
		} else if i < 3 {
			return 0, false
		}
		n, ok := parseDecimal(part)
		if !ok || n < 0 || n > 255 {
			return 0, false
		}
		v = v<<8 | uint32(n)
	}
	return v, true
}

// parseDecimal reads a base-10 integer with an optional sign and the range of
// strconv.Atoi, without converting the bytes to a string.
func parseDecimal(s []byte) (int, bool) {
	negative := false
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		negative = s[0] == '-'
		s = s[1:]
	}
	if len(s) == 0 {
		return 0, false
	}
	var u uint64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (math.MaxUint64-d)/10 {
			return 0, false
		}
		u = u*10 + d
	}
	if negative {
		if u > 1<<63 {
			return 0, false
		}
		return int(-int64(u)), true
	}
	if u > math.MaxInt64 {
		return 0, false
	}
	return int(u), true
}

// ip6Range is an inclusive IPv6 range (F4 IPv6).
type ip6Range struct {
	first, last [net.IPv6len]byte
}

// parseV6CIDR parses an IPv6 CIDR rule. Only the CIDR form is accepted; the
// range and P2P/eMule forms are IPv4-only.
func parseV6CIDR(b []byte) (ip6Range, bool) {
	line := string(b)
	if strings.Contains(line, "-") {
		return ip6Range{}, false
	}
	_, ipnet, err := net.ParseCIDR(line)
	if err != nil || ipnet.IP.To4() != nil || len(ipnet.Mask) != net.IPv6len {
		return ip6Range{}, false
	}
	first := ipnet.IP.To16()
	if first == nil {
		return ip6Range{}, false
	}
	var r ip6Range
	copy(r.first[:], first)
	for i := 0; i < net.IPv6len; i++ {
		r.last[i] = first[i] | ^ipnet.Mask[i]
	}
	return r, true
}

// sortMergeV4 sorts the ranges and merges the overlapping (or adjacent) ones,
// so a lookup is a single binary search.
func sortMergeV4(rs []ipRange) []ipRange {
	if len(rs) == 0 {
		return nil
	}
	slices.SortFunc(rs, func(a, b ipRange) int {
		if a.first != b.first {
			if a.first < b.first {
				return -1
			}
			return 1
		}
		if a.last < b.last {
			return -1
		}
		if a.last > b.last {
			return 1
		}
		return 0
	})
	out := rs[:1]
	for _, r := range rs[1:] {
		last := &out[len(out)-1]
		if r.first <= last.last || (last.last < math.MaxUint32 && r.first == last.last+1) {
			if r.last > last.last {
				last.last = r.last
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// v4Contains reports whether v falls in any merged IPv4 range.
func v4Contains(rs []ipRange, v uint32) bool {
	i := sort.Search(len(rs), func(i int) bool { return rs[i].first > v }) - 1
	if i < 0 {
		return false
	}
	return v <= rs[i].last
}

// sortMergeV6 sorts the ranges and merges the overlapping ones, so a lookup is
// a single binary search.
func sortMergeV6(rs []ip6Range) []ip6Range {
	if len(rs) == 0 {
		return nil
	}
	slices.SortFunc(rs, func(a, b ip6Range) int { return bytes.Compare(a.first[:], b.first[:]) })
	out := rs[:1]
	for _, r := range rs[1:] {
		last := &out[len(out)-1]
		if bytes.Compare(r.first[:], last.last[:]) <= 0 {
			if bytes.Compare(r.last[:], last.last[:]) > 0 {
				last.last = r.last
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// v6Contains reports whether ip16 falls in any merged IPv6 range.
func v6Contains(rs []ip6Range, ip16 net.IP) bool {
	if len(rs) == 0 || len(ip16) != net.IPv6len {
		return false
	}
	var key [net.IPv6len]byte
	copy(key[:], ip16)
	i := sort.Search(len(rs), func(i int) bool { return bytes.Compare(rs[i].first[:], key[:]) > 0 }) - 1
	if i < 0 {
		return false
	}
	return bytes.Compare(key[:], rs[i].last[:]) <= 0
}
