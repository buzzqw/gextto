package announcer

import (
	"context"
	"errors"
	"math"
	"net"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/backoff"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resolver"
	"github.com/buzzqw/gextto/internal/gxcore/internal/safego"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker/httptracker"
)

// Status is the announcer's contact state.
type Status int

const (
	// NotContactedYet sent nothing yet.
	NotContactedYet Status = iota
	// Contacting waits for a reply.
	Contacting
	// Working heard back fine.
	Working
	// NotWorking failed the last announce.
	NotWorking
)

// PeriodicalAnnouncer announces one torrent to one tracker on the tracker's
// own schedule: started/completed events immediately, steady state at the
// advertised interval (or the minimum while peers are wanted), failures on
// exponential backoff (or the tracker's own retry-in).
type PeriodicalAnnouncer struct {
	Tracker       tracker.Tracker
	status        Status
	statsCommandC chan statsRequest
	numWant       int
	interval      time.Duration
	minInterval   time.Duration
	seeders       int
	leechers      int
	warningMsg    string
	lastError     *AnnounceError
	log           logger.Logger
	completedC    chan struct{}
	newPeers      chan []*net.TCPAddr
	backoff       backoff.BackOff
	getTorrent    func() tracker.Torrent
	lastAnnounce  time.Time
	nextAnnounce  time.Time
	// announceStarted is when the announce in flight left; the reply or the
	// error that arrives on the loop after it gives its duration, which feeds
	// the latency window the statistics report.
	announceStarted time.Time
	// latencies keeps the last announceLatencyWindow durations, so the median
	// tells a slow tracker from one slow announce.
	latencies    []time.Duration
	HasAnnounced bool
	responseC    chan *tracker.AnnounceResponse
	errC         chan error
	// onResult, when set, observes every announce outcome. It runs on the
	// announcer goroutine and must not block.
	onResult func(*tracker.AnnounceResponse, error)
	closeC   chan struct{}
	doneC    chan struct{}

	// scrapeC brings back the counts asked for with a scrape when an announce
	// reply left them out. One scrape runs at a time, and none before
	// scrapeAfter once the tracker failed one.
	scrapeC     chan scrapeResult
	scraping    bool
	scrapeAfter time.Time

	needMorePeers  bool
	mNeedMorePeers sync.RWMutex
	needMorePeersC chan struct{}
	// pacer is the session-wide per-host announce gate; nil = no pacing.
	pacer *Pacer
	host  string
}

// NewPeriodicalAnnouncer prepares an announcer; run it with Run.
func NewPeriodicalAnnouncer(trk tracker.Tracker, numWant int, minInterval time.Duration, getTorrent func() tracker.Torrent, completedC chan struct{}, newPeers chan []*net.TCPAddr, l logger.Logger, pacer *Pacer) *PeriodicalAnnouncer {
	return &PeriodicalAnnouncer{
		Tracker:        trk,
		status:         NotContactedYet,
		pacer:          pacer,
		host:           AnnounceHost(trk.URL()),
		statsCommandC:  make(chan statsRequest),
		numWant:        numWant,
		minInterval:    minInterval,
		log:            l,
		completedC:     completedC,
		newPeers:       newPeers,
		getTorrent:     getTorrent,
		needMorePeersC: make(chan struct{}, 1),
		responseC:      make(chan *tracker.AnnounceResponse),
		errC:           make(chan error),
		closeC:         make(chan struct{}),
		scrapeC:        make(chan scrapeResult),
		doneC:          make(chan struct{}),
		backoff: &backoff.ExponentialBackOff{
			InitialInterval:     5 * time.Second,
			RandomizationFactor: 0.5,
			Multiplier:          2,
			MaxInterval:         30 * time.Minute,
		},
	}
}

// SetResultHook observes every announce outcome. Call before Run; the hook
// must not block.
func (a *PeriodicalAnnouncer) SetResultHook(f func(*tracker.AnnounceResponse, error)) {
	a.onResult = f
}

// Close stops the announcer and waits for the loop to exit.
func (a *PeriodicalAnnouncer) Close() {
	close(a.closeC)
	<-a.doneC
}

type statsRequest struct {
	Response chan Stats
}

// Stats queries the announcer state from its goroutine (zero after Close).
func (a *PeriodicalAnnouncer) Stats() Stats {
	var stats Stats
	req := statsRequest{Response: make(chan Stats, 1)}
	select {
	case a.statsCommandC <- req:
	case <-a.closeC:
	}
	select {
	case stats = <-req.Response:
	case <-a.closeC:
	}
	return stats
}

// NeedMorePeers switches the steady pace between minInterval (hungry) and
// the advertised interval (fed). The ping is lossy by design: only the
// latest pace matters.
func (a *PeriodicalAnnouncer) NeedMorePeers(val bool) {
	a.mNeedMorePeers.Lock()
	a.needMorePeers = val
	a.mNeedMorePeers.Unlock()
	select {
	case a.needMorePeersC <- struct{}{}:
	case <-a.doneC:
	default:
	}
}

// Run serves the announce loop. The first announce goes out as started
// (unless already complete — BEP 3 sends no completed for an initially
// complete torrent); then replies, errors, pace changes, the completed
// event and stats queries drive it until Close.
func (a *PeriodicalAnnouncer) Run() {
	// A tracker reply is a stranger's data: a fault ends this announce, and
	// Close still returns because doneC is closed first.
	defer safego.Recover("tracker announcer")
	defer close(a.doneC)
	a.backoff.Reset()

	timer := time.NewTimer(math.MaxInt64)
	defer timer.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	select {
	case <-a.completedC:
		a.completedC = nil
	default:
	}

	a.doAnnounce(ctx, tracker.EventStarted, a.numWant)
	for {
		select {
		case <-timer.C:
			if a.status == Contacting {
				break
			}
			a.doAnnounce(ctx, tracker.EventNone, a.numWant)
		case resp := <-a.responseC:
			a.handleResponse(timer, resp)
			if resp.CountsMissing {
				a.startScrape(ctx)
			}
		case res := <-a.scrapeC:
			a.handleScrape(res)
		case err := <-a.errC:
			a.handleError(timer, err)
		case <-a.needMorePeersC:
			if a.status == Contacting || a.status == NotWorking {
				break
			}
			a.resetTimer(timer, time.Until(a.lastAnnounce.Add(a.getNextInterval())))
		case <-a.completedC:
			if a.status == Contacting {
				cancel()
				ctx, cancel = context.WithCancel(context.Background())
			}
			// Ask for peers as well: the torrent starts seeding now, and a
			// leecher behind a NAT can only be reached by knocking first.
			a.doAnnounce(ctx, tracker.EventCompleted, a.numWant)
			a.completedC = nil // a single completed event per run
		case req := <-a.statsCommandC:
			req.Response <- a.stats()
		case <-a.closeC:
			cancel()
			return
		}
	}
}

// resetTimer arms timer for interval from now, recording the fire time. A
// negative interval means overdue: the timer fires immediately and the
// recorded time is now. It runs only on the Run goroutine, where the timer
// is either drained (timer.C branch) or safely re-armed.
func (a *PeriodicalAnnouncer) resetTimer(timer *time.Timer, interval time.Duration) {
	a.nextAnnounce = time.Now()
	if interval >= 0 {
		a.nextAnnounce = a.nextAnnounce.Add(interval)
	}
	timer.Reset(interval)
}

// handleResponse absorbs one announce reply: status, swarm counts, result
// hook, warning, refreshed schedule (honoring the tracker's min-interval),
// and the peer handoff to the torrent.
func (a *PeriodicalAnnouncer) handleResponse(timer *time.Timer, resp *tracker.AnnounceResponse) {
	a.recordAnnounceLatency()
	a.status = Working
	// Without counts the last known ones stay until the scrape answers.
	if !resp.CountsMissing {
		a.seeders = int(resp.Seeders)
		a.leechers = int(resp.Leechers)
	}
	if a.onResult != nil {
		a.onResult(resp, nil)
	}
	a.warningMsg = resp.WarningMessage
	if a.warningMsg != "" {
		a.log.Debugln("announce warning:", a.warningMsg)
	}
	a.interval = resp.Interval
	if resp.MinInterval > 0 {
		a.minInterval = tracker.ClampAnnounceInterval(resp.MinInterval)
	}
	a.interval = steadyAnnounceInterval(a.interval, a.minInterval)
	a.HasAnnounced = true
	a.lastError = nil
	a.backoff.Reset()
	a.resetTimer(timer, a.getNextInterval())
	go func() {
		select {
		case a.newPeers <- resp.Peers:
		case <-a.closeC:
		}
	}()
}

// scrapeRetryInterval is how long a tracker that failed a scrape is left alone:
// many trackers without counts do not support scrape either.
const scrapeRetryInterval = 6 * time.Hour

// scrapeResult is the outcome of one scrape; an abandoned one, cancelled by
// the completed event, has neither a response nor an error.
type scrapeResult struct {
	resp *tracker.ScrapeResponse
	err  error
}

// startScrape asks the tracker for the counts its announce reply left out, at
// the same per-host pace as the announces.
func (a *PeriodicalAnnouncer) startScrape(ctx context.Context) {
	if a.scraping || time.Now().Before(a.scrapeAfter) {
		return
	}
	a.scraping = true
	go func() {
		defer safego.Recover("tracker scrape")
		var res scrapeResult
		if a.pacer.Wait(ctx, a.host) == nil {
			scrape := a.Tracker.Scrape
			if tier, ok := a.Tracker.(*tracker.Tier); ok {
				scrape = tier.ScrapeCurrent
			}
			res.resp, res.err = scrape(ctx, tracker.ScrapeRequest{Torrent: a.getTorrent()})
		}
		if ctx.Err() != nil {
			res = scrapeResult{}
		}
		select {
		case a.scrapeC <- res:
		case <-a.doneC:
		}
	}()
}

// handleScrape records the counts of a scrape, or puts the next one off.
func (a *PeriodicalAnnouncer) handleScrape(res scrapeResult) {
	a.scraping = false
	switch {
	case res.err != nil:
		a.log.Debugln("scrape error:", res.err)
		a.scrapeAfter = time.Now().Add(scrapeRetryInterval)
	case res.resp != nil:
		a.seeders = int(res.resp.Seeders)
		a.leechers = int(res.resp.Leechers)
	}
}

// handleError absorbs one announce failure: humanized error, logging by
// severity, and reschedule on backoff (or the tracker's retry-in).
func (a *PeriodicalAnnouncer) handleError(timer *time.Timer, err error) {
	// A completed event cancels the announce in flight; its "context canceled"
	// is not a reply and must not enter the latency window as a near-zero one.
	if !errors.Is(err, context.Canceled) {
		a.recordAnnounceLatency()
	}
	a.status = NotWorking
	if a.onResult != nil {
		a.onResult(nil, err)
	}
	a.lastError = a.newAnnounceError(err)
	if a.lastError.Unknown {
		a.log.Errorln("announce error:", a.lastError.ErrorWithType())
	} else {
		a.log.Debugln("announce error:", a.lastError.Err.Error())
	}
	a.resetTimer(timer, a.getNextIntervalFromError(a.lastError))
}

func (a *PeriodicalAnnouncer) getNextInterval() time.Duration {
	a.mNeedMorePeers.RLock()
	need := a.needMorePeers
	a.mNeedMorePeers.RUnlock()
	if need {
		return a.minInterval
	}
	return a.interval
}

// steadyAnnounceInterval turns the pace a tracker asked for into the one to
// use: a missing, zero or negative interval keeps a working default instead of
// re-announcing as fast as the tracker replies, the minimum interval is a
// floor (a tracker may not ask us to announce faster than it allows), and a
// value past a week is capped. Every smart pointer in the loop needs a value
// that cannot overflow the timer or spin it.
func steadyAnnounceInterval(interval, minInterval time.Duration) time.Duration {
	interval = tracker.ClampAnnounceInterval(interval)
	if interval <= 0 {
		interval = tracker.DefaultAnnounceInterval
	}
	if interval < minInterval {
		interval = minInterval
	}
	return tracker.ClampAnnounceInterval(interval)
}

func (a *PeriodicalAnnouncer) getNextIntervalFromError(err *AnnounceError) time.Duration {
	if terr, ok := err.Err.(*tracker.Error); ok && terr.RetryIn > 0 {
		return terr.RetryIn
	}
	return a.backoff.NextBackOff()
}

func (a *PeriodicalAnnouncer) doAnnounce(ctx context.Context, event tracker.Event, numWant int) {
	a.announceStarted = time.Now()
	go a.announce(ctx, event, numWant)
	a.status = Contacting
	a.lastAnnounce = time.Now()
}

func (a *PeriodicalAnnouncer) announce(ctx context.Context, event tracker.Event, numWant int) {
	// The host gate is shared by every torrent of the session: a burst of
	// interval expiries reaches one tracker at the bucket's pace, while a
	// tracker on another host proceeds at once. Closing the announcer cancels
	// the wait with the context.
	if err := a.pacer.Wait(ctx, a.host); err != nil {
		return
	}
	announce(ctx, a.Tracker, event, numWant, a.getTorrent(), a.responseC, a.errC)
}

// Stats about the announcer.
type Stats struct {
	Status       Status
	Error        *AnnounceError
	Warning      string
	Seeders      int
	Leechers     int
	LastAnnounce time.Time
	NextAnnounce time.Time
	// InFlight is true while an announce waits for the tracker's reply.
	InFlight bool
	// LastLatency is the duration of the last announce that got an answer
	// (reply or error; 0 before the first), MedianLatency the median over the
	// last announceLatencyWindow announces.
	LastLatency   time.Duration
	MedianLatency time.Duration
}

// announceLatencyWindow is how many announce durations the median is taken
// over: long enough to smooth one slow reply, short enough to follow a tracker
// that degrades.
const announceLatencyWindow = 20

// recordAnnounceLatency closes the announce in flight and adds its duration to
// the window. It runs on the Run goroutine only.
func (a *PeriodicalAnnouncer) recordAnnounceLatency() {
	if a.announceStarted.IsZero() {
		return
	}
	a.latencies = append(a.latencies, time.Since(a.announceStarted))
	if len(a.latencies) > announceLatencyWindow {
		a.latencies = a.latencies[len(a.latencies)-announceLatencyWindow:]
	}
	a.announceStarted = time.Time{}
}

// medianDuration is the median of the values (0 with none): the figure that
// tells a slow tracker from a single slow announce.
func medianDuration(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

func (a *PeriodicalAnnouncer) stats() Stats {
	var last time.Duration
	if len(a.latencies) > 0 {
		last = a.latencies[len(a.latencies)-1]
	}
	return Stats{
		Status:        a.status,
		Error:         a.lastError,
		Warning:       a.warningMsg,
		Seeders:       a.seeders,
		Leechers:      a.leechers,
		LastAnnounce:  a.lastAnnounce,
		NextAnnounce:  a.nextAnnounce,
		InFlight:      a.status == Contacting,
		LastLatency:   last,
		MedianLatency: medianDuration(a.latencies),
	}
}

// AnnounceError pairs a tracker failure with its human-readable message.
// Unknown marks failures nobody classified (logged as errors, not debug).
type AnnounceError struct {
	Err     error
	Message string
	Unknown bool
}

// newAnnounceError classifies err into a user-facing message. The strings
// below are operator-visible (UI/API); keep them stable.
func (a *PeriodicalAnnouncer) newAnnounceError(err error) (e *AnnounceError) {
	e = &AnnounceError{Err: err}
	// The HTTP client wraps what the dialer returns in *url.Error, so the
	// sentinels of the resolver and of the decoder are matched with errors.Is:
	// a direct comparison would miss them and report "unknown error in
	// announce" (a tracker blocked by the IP filter is the common case).
	switch {
	case errors.Is(err, resolver.ErrBlocked):
		e.Message = "tracker IP is blocked"
		return
	case errors.Is(err, resolver.ErrNotIPv4Address):
		parsed, _ := url.Parse(a.Tracker.URL())
		e.Message = "tracker has no IPv4 address: " + parsed.Hostname()
		return
	case errors.Is(err, resolver.ErrInvalidPort):
		parsed, _ := url.Parse(a.Tracker.URL())
		e.Message = "invalid port number in tracker address: " + parsed.Host
		return
	case errors.Is(err, tracker.ErrDecode):
		e.Message = "invalid response from tracker"
		return
	case errors.Is(err, tracker.ErrTierExhausted):
		e.Message = "all trackers in the tier asked to not be retried"
		return
	}
	if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
		e.Message = "timeout contacting tracker"
		return
	}
	switch err := err.(type) {
	case *net.DNSError:
		e.Message = dnsErrorMessage(err)
		if e.Message != "" {
			return
		}
	case *net.AddrError:
		if strings.HasSuffix(err.Error(), "missing port in address") {
			e.Message = "missing port in tracker address"
			return
		}
	case *url.Error:
		if msg, ok := urlErrorMessage(a.Tracker.URL(), err); ok {
			e.Message = msg
			return
		}
	case *httptracker.StatusError:
		if err.Code >= 400 {
			e.Message = "tracker returned HTTP status: " + strconv.Itoa(err.Code)
			if err.Header.Get("content-type") == "text/plain" {
				msg := err.Body
				if len(msg) > 100 {
					msg = msg[:97] + "..."
				}
				e.Message += " message: " + msg
			}
			return
		}
	case *tracker.Error:
		e.Message = "announce error: " + err.FailureReason
		return
	}
	// Nobody classified this one: say what happened, with the reason the
	// transport reported. The URL is left out because a private tracker puts
	// its passkey in the path.
	e.Message = "announce failed: " + announceReason(err)
	e.Unknown = true
	return
}

// announceReason is the bare reason of an announce failure, without the
// request URL, capped so the tracker table stays readable.
func announceReason(err error) string {
	reason := err.Error()
	if uerr, ok := err.(*url.Error); ok && uerr.Err != nil {
		reason = uerr.Err.Error()
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 120 {
		reason = reason[:117] + "..."
	}
	return reason
}

// dnsErrorMessage maps resolver failures to messages, or "" when unmatched.
func dnsErrorMessage(err *net.DNSError) string {
	s := err.Error()
	switch {
	case strings.HasSuffix(s, "no such host"),
		strings.HasSuffix(s, "server misbehaving"):
		return "host not found: " + err.Name
	case strings.HasSuffix(s, "Temporary failure in name resolution"):
		return "temporary failure in name resolution: " + err.Name
	case strings.HasSuffix(s, "No address associated with hostname"):
		return "no address associated with hostname: " + err.Name
	}
	return ""
}

// urlErrorMessage maps transport failures to messages; false when unmatched.
func urlErrorMessage(trackerURL string, err *url.Error) (string, bool) {
	parsed, _ := url.Parse(trackerURL)
	s := err.Error()
	switch {
	case strings.HasSuffix(s, "connection refused"):
		return "tracker refused the connection", true
	case strings.HasSuffix(s, "no such host"):
		return "no such host: " + parsed.Hostname(), true
	case strings.HasSuffix(s, "server misbehaving"):
		return "server misbehaving: " + parsed.Hostname(), true
	case strings.HasSuffix(s, "tls: handshake failure"):
		return "TLS handshake has failed", true
	case strings.HasSuffix(s, "no route to host"):
		return "no route to host: " + parsed.Hostname(), true
	case strings.HasSuffix(s, "No address associated with hostname"):
		return "no address associated with hostname: " + parsed.Hostname(), true
	case strings.HasSuffix(s, resolver.ErrNotIPv4Address.Error()):
		return "tracker has no IPv4 address: " + parsed.Hostname(), true
	case strings.HasSuffix(s, "connection reset by peer"),
		strings.HasSuffix(s, "EOF"):
		return "tracker closed the connection", true
	case strings.HasSuffix(s, "server gave HTTP response to HTTPS client"),
		strings.Contains(s, "malformed HTTP status code"):
		return "invalid server response", true
	case strings.Contains(s, "network is unreachable"):
		return "network is unreachable: " + parsed.Hostname(), true
	case strings.Contains(s, "x509:"),
		strings.Contains(s, "tls: failed to verify certificate"),
		strings.Contains(s, "certificate is not valid for"):
		return "TLS certificate rejected: " + parsed.Hostname(), true
	case strings.Contains(s, "unsupported protocol scheme"):
		return "invalid tracker address: " + parsed.Scheme, true
	case strings.Contains(s, "proxyconnect"):
		return "proxy refused the connection", true
	}
	return "", false
}

// ErrorWithType prefixes the message with the concrete error type.
func (e *AnnounceError) ErrorWithType() string {
	return reflect.TypeOf(e.Err).String() + ": " + e.Err.Error()
}
