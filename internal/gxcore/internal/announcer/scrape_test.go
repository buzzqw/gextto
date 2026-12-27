package announcer

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
)

type countlessTracker struct {
	url       string
	missing   bool
	scrapeErr error
	announces atomic.Int32
	scrapes   atomic.Int32
}

func (c *countlessTracker) Announce(context.Context, tracker.AnnounceRequest) (*tracker.AnnounceResponse, error) {
	c.announces.Add(1)
	return &tracker.AnnounceResponse{Interval: time.Hour, CountsMissing: c.missing}, nil
}

func (c *countlessTracker) Scrape(context.Context, tracker.ScrapeRequest) (*tracker.ScrapeResponse, error) {
	c.scrapes.Add(1)
	if c.scrapeErr != nil {
		return nil, c.scrapeErr
	}
	return &tracker.ScrapeResponse{Seeders: 7, Leechers: 3}, nil
}

func (c *countlessTracker) URL() string { return c.url }

func runAnnouncer(t *testing.T, trk tracker.Tracker) *PeriodicalAnnouncer {
	t.Helper()
	a := NewPeriodicalAnnouncer(trk, 50, time.Minute, func() tracker.Torrent { return tracker.Torrent{} },
		make(chan struct{}), make(chan []*net.TCPAddr, 8), logger.New("test"), nil)
	go a.Run()
	t.Cleanup(a.Close)
	return a
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func TestMissingCountsAreScraped(t *testing.T) {
	trk := &countlessTracker{url: "http://a.example/announce", missing: true}
	a := runAnnouncer(t, trk)
	waitFor(t, "the scraped counts", func() bool {
		s := a.Stats()
		return s.Status == Working && s.Seeders == 7 && s.Leechers == 3
	})
}

func TestCountsInTheReplyNeedNoScrape(t *testing.T) {
	trk := &countlessTracker{url: "http://a.example/announce"}
	a := runAnnouncer(t, trk)
	waitFor(t, "the announce", func() bool { return a.Stats().Status == Working })
	time.Sleep(50 * time.Millisecond)
	if n := trk.scrapes.Load(); n != 0 {
		t.Fatalf("%d scrapes for a tracker that sends its counts", n)
	}
}

// A tracker without scrape keeps announcing for its tier, even when it answers
// the scrape with "never", and is not asked again right away.
func TestAFailedScrapeDoesNotMoveTheTier(t *testing.T) {
	never := &tracker.Error{FailureReason: "no scrape", NeverRetry: true}
	for _, scrapeErr := range []error{errors.New("404"), never} {
		tier := tracker.NewTier([]tracker.Tracker{
			&countlessTracker{url: "http://a.example/announce", missing: true, scrapeErr: scrapeErr},
			&countlessTracker{url: "http://b.example/announce", missing: true, scrapeErr: scrapeErr},
		})
		first := tier.Trackers[0].(*countlessTracker)
		a := runAnnouncer(t, tier)
		waitFor(t, "the scrape", func() bool { return first.scrapes.Load() == 1 })
		time.Sleep(50 * time.Millisecond)
		if s := a.Stats(); s.Status != Working || s.Error != nil {
			t.Errorf("a failed scrape changed the announce status: %+v", s)
		}
		if tier.URL() != first.url {
			t.Errorf("the tier moved to %s after a failed scrape", tier.URL())
		}
	}
}

func TestAFailedScrapeIsPutOff(t *testing.T) {
	a := &PeriodicalAnnouncer{scraping: true, log: logger.New("test")}
	a.handleScrape(scrapeResult{})
	if a.scraping || !a.scrapeAfter.IsZero() {
		t.Fatal("an abandoned scrape counted as a refusal")
	}
	a.handleScrape(scrapeResult{err: tracker.ErrScrapeNotSupported})
	if a.scraping || time.Until(a.scrapeAfter) < scrapeRetryInterval-time.Minute {
		t.Fatalf("scraping %v, next scrape in %s", a.scraping, time.Until(a.scrapeAfter))
	}
	a.startScrape(context.Background())
	if a.scraping {
		t.Fatal("a tracker that just failed a scrape was asked again")
	}
}
