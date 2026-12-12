package torrent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/backoff"
	"github.com/buzzqw/gextto/internal/gxcore/internal/blocklist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/ctxutil"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/netx"
	"go.etcd.io/bbolt"
)

// startBlocklistReloader primes the IP filter at startup — from the session
// db when fresh, from the remote URL otherwise — and arms the periodic
// reloader. Empty URL disables the whole machinery.
func (s *Session) startBlocklistReloader() error {
	if s.config.BlocklistURL == "" {
		return nil
	}
	storedAt, err := s.getBlocklistTimestamp()
	if err != nil {
		return err
	}
	s.mBlocklist.Lock()
	s.blocklistTimestamp = storedAt
	s.mBlocklist.Unlock()

	deadline := storedAt.Add(s.config.BlocklistUpdateInterval)
	now := time.Now()
	var nextReload time.Duration
	switch {
	case storedAt.IsZero():
		s.log.Infof("Blocklist is empty. Loading blocklist...")
		s.retryReloadBlocklist()
		nextReload = s.config.BlocklistUpdateInterval
	case deadline.Before(now):
		s.log.Infof("Last blocklist reload was %s ago. Reloading blocklist...", now.Sub(s.blocklistTimestamp).Truncate(time.Second).String())
		s.retryReloadBlocklist()
		nextReload = s.config.BlocklistUpdateInterval
	default:
		s.log.Infof("Loading blocklist from session db...")
		if err := s.loadBlocklistFromDB(); err != nil {
			s.log.Errorln("Couldn't load blocklist from session db:", err)
			s.log.Infof("Loading blocklist from remote URL...")
			s.retryReloadBlocklist()
			nextReload = s.config.BlocklistUpdateInterval
		} else {
			nextReload = deadline.Sub(now)
		}
	}
	go s.blocklistReloader(nextReload)
	return nil
}

// getBlocklistTimestamp reads the stored filter time, but only when the
// stored URL hash still matches the configured URL — a changed URL
// invalidates the cache.
func (s *Session) getBlocklistTimestamp() (time.Time, error) {
	sum := sha1.Sum([]byte(s.config.BlocklistURL))
	var t time.Time
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(sessionBucket)
		if val := b.Get(blocklistURLHashKey); val == nil || !bytes.Equal(val, sum[:]) {
			return nil
		}
		val := b.Get(blocklistTimestampKey)
		if val == nil {
			return nil
		}
		var err error
		t, err = time.Parse(time.RFC3339, string(val))
		return err
	})
	return t, err
}

// retryReloadBlocklist refetches until success, logging each failure. The
// zero max elapsed time means unbounded retries while the session lives.
func (s *Session) retryReloadBlocklist() {
	ctx, cancel := ctxutil.FromChan(s.closeC)
	defer cancel()
	_, _ = backoff.Retry(ctx, func() (result struct{}, err error) {
		if err = s.reloadBlocklist(ctx); err != nil {
			s.log.Errorln("cannot load blocklist:", err.Error())
		}
		return struct{}{}, err
	}, backoff.WithMaxElapsedTime(0))
}

// blocklistValidators returns the ETag and Last-Modified of the stored copy,
// for the same URL: a changed address invalidates them.
func (s *Session) blocklistValidators() (etag, lastModified string) {
	sum := sha1.Sum([]byte(s.config.BlocklistURL))
	err := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(sessionBucket)
		if val := b.Get(blocklistURLHashKey); val == nil || !bytes.Equal(val, sum[:]) {
			return nil
		}
		etag = string(b.Get(blocklistETagKey))
		lastModified = string(b.Get(blocklistModTimeKey))
		return nil
	})
	if err != nil {
		return "", ""
	}
	return etag, lastModified
}

// reloadBlocklist downloads, validates, gunzips, installs and persists one
// filter snapshot. A server that answers "not modified" (the validators of the
// stored copy match) keeps the copy in force and only moves the timestamp on,
// so the whole list is not downloaded and parsed again for nothing. Responses
// must fit the configured ceiling: a body without a declared length is read
// through a bounded reader and refused if it passes the ceiling.
func (s *Session) reloadBlocklist(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.config.BlocklistURL, nil)
	if err != nil {
		return err
	}
	etag, lastModified := s.blocklistValidators()
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}
	client := http.Client{
		Timeout:   s.config.BlocklistUpdateTimeout,
		Transport: netx.HTTPTransport(),
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	s.log.Infoln("Blocklist response status code:", resp.StatusCode)
	s.log.Infoln("Blocklist response content length:", resp.ContentLength)
	s.log.Infoln("Blocklist response content type:", resp.Header.Get("content-type"))

	if resp.StatusCode == http.StatusNotModified {
		s.log.Infoln("The blocklist has not changed on the server: keeping the one already in force.")
		return s.storeBlocklistTimestamp(time.Now(), nil, etag, lastModified)
	}
	if resp.StatusCode != 200 {
		return errors.New("invalid blocklist status code")
	}
	if resp.ContentLength > s.config.BlocklistMaxResponseSize {
		return errors.New("response too big")
	}
	var buf []byte
	if resp.ContentLength >= 0 {
		buf = make([]byte, resp.ContentLength)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			return err
		}
	} else {
		// A chunked answer declares no length: read it through the same ceiling
		// plus one byte, so an oversized body is detected instead of consumed.
		buf, err = io.ReadAll(io.LimitReader(resp.Body, s.config.BlocklistMaxResponseSize+1))
		if err != nil {
			return err
		}
		if int64(len(buf)) > s.config.BlocklistMaxResponseSize {
			return errors.New("response too big")
		}
	}
	resp.Body.Close()

	if resp.Header.Get("content-type") == "application/x-gzip" {
		buf, err = gunzipLimited(buf, s.config.BlocklistMaxResponseSize)
		if err != nil {
			return err
		}
	}
	if err := s.loadBlocklistReader(bytes.NewReader(buf)); err != nil {
		return err
	}
	now := time.Now()
	s.mBlocklist.Lock()
	s.blocklistTimestamp = now
	s.mBlocklist.Unlock()

	return s.storeBlocklistTimestamp(now, buf, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"))
}

// gunzipLimited decompresses a gzipped blocklist, refusing anything past max
// decompressed bytes. The ceiling on the compressed body alone is not enough:
// a gzip of zeros compresses about a thousand to one, so a few megabytes on
// the wire could otherwise become gigabytes in memory (and in the session db).
func gunzipLimited(buf []byte, max int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	out, err := io.ReadAll(io.LimitReader(gr, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > max {
		return nil, errors.New("decompressed blocklist too big")
	}
	return out, nil
}

// storeBlocklistTimestamp persists one answer: the list (nil when the server
// reported it unchanged), the time it was confirmed and the validators that
// describe it. One transaction keeps the three in step.
func (s *Session) storeBlocklistTimestamp(now time.Time, buf []byte, etag, lastModified string) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(sessionBucket)
		if buf != nil {
			if err := b.Put(blocklistKey, buf); err != nil {
				return err
			}
		}
		sum := sha1.Sum([]byte(s.config.BlocklistURL))
		if err := b.Put(blocklistURLHashKey, sum[:]); err != nil {
			return err
		}
		if err := b.Put(blocklistETagKey, []byte(etag)); err != nil {
			return err
		}
		if err := b.Put(blocklistModTimeKey, []byte(lastModified)); err != nil {
			return err
		}
		return b.Put(blocklistTimestampKey, []byte(now.Format(time.RFC3339)))
	})
}

// loadBlocklistFromDB installs the persisted snapshot, failing when empty.
func (s *Session) loadBlocklistFromDB() error {
	return s.db.View(func(tx *bbolt.Tx) error {
		val := tx.Bucket(sessionBucket).Get(blocklistKey)
		if len(val) == 0 {
			return errors.New("no blocklist data in db")
		}
		return s.loadBlocklistReader(bytes.NewReader(val))
	})
}

// loadBlocklistReader installs rules from r, reporting the count.
func (s *Session) loadBlocklistReader(r io.Reader) error {
	n, err := s.blocklist.Reload(r)
	if err != nil {
		return err
	}
	s.log.Infof("Loaded %d rules from blocklist.", n)
	return nil
}

// blocklistReloader refetches every interval until the session closes.
func (s *Session) blocklistReloader(d time.Duration) {
	for {
		select {
		case <-time.After(d):
		case <-s.closeC:
			return
		}
		s.log.Info("Reloading blocklist...")
		s.retryReloadBlocklist()
		d = s.config.BlocklistUpdateInterval
	}
}

// LoadBlocklist swaps the IP filter with rules read from r (local ipfilter
// files), returning the rule count.
func (s *Session) LoadBlocklist(r io.Reader) (int, error) {
	return s.blocklist.Reload(r)
}

// BlocklistRules is a parsed IP filter rule set (see BlocklistRules and
// SetBlocklistRules).
type BlocklistRules = blocklist.Rules

// BlocklistRules returns the parsed IP filter rules currently loaded.
func (s *Session) BlocklistRules() BlocklistRules {
	return s.blocklist.Rules()
}

// SetBlocklistRules installs rules parsed by an earlier session, so a
// session reopen does not read and parse the filter file again. It returns
// the rule count.
func (s *Session) SetBlocklistRules(r BlocklistRules) int {
	return s.blocklist.SetRules(r)
}

// blockedReportEvery paces the aggregated report of connections the filter
// dropped: the first one is reported at once (so an operator sees the filter
// working straight after a load), the rest at most once per interval.
const blockedReportEvery = 10 * time.Minute

// noteBlocked counts one connection dropped by the IP filter. The counter is
// what tells an operator that the list is loaded and working; the log line is
// aggregated, because a swarm of blocked peers would otherwise write a line
// each and drown everything else.
func (s *Session) noteBlocked() {
	s.blockedConnections.Add(1)
	seen := s.blockedSince.Add(1)
	due := false
	s.mBlockedLog.Lock()
	if s.lastBlockLog.IsZero() || time.Since(s.lastBlockLog) >= blockedReportEvery {
		s.lastBlockLog = time.Now()
		s.blockedSince.Store(0)
		due = true
	}
	s.mBlockedLog.Unlock()
	if !due {
		return
	}
	if seen == 1 {
		logger.New("session").Info("The IP filter dropped 1 connection that its rules refuse")
		return
	}
	logger.New("session").Infof("The IP filter dropped %d connections that its rules refuse", seen)
}

// SetManualBans replaces the operator's own banned addresses (one address,
// CIDR block or IPv4 range per entry). They sit beside the IP filter list, so
// reloading or refreshing the list keeps them, and they apply wherever the
// filter does. Peers already connected from a banned address are dropped.
// It returns how many entries were installed and the ones that could not be
// read.
func (s *Session) SetManualBans(entries []string) (int, []string) {
	n, invalid := s.blocklist.SetManual(entries)
	for _, t := range s.ListTorrents() {
		tr := t.torrent
		tr.sendCommand(func() { tr.dropBlockedPeers() })
	}
	return n, invalid
}

// dropBlockedPeers closes the connections the IP filter now refuses: a ban
// added while a peer is connected takes effect at once, not at its next dial.
func (t *torrent) dropBlockedPeers() {
	bl := t.session.blocklist
	if bl == nil {
		return
	}
	for pe := range t.peers {
		if a := pe.Addr(); a != nil && bl.Blocked(a.IP) {
			t.closePeer(pe)
		}
	}
}

// IPFilterBlocks reports whether the IP filter, manual bans included, refuses
// ip.
func (s *Session) IPFilterBlocks(ip net.IP) bool {
	return s.blocklist != nil && s.blocklist.Blocked(ip)
}
