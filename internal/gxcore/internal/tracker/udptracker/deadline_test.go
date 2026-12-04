package udptracker

import (
	"context"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/blocklist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/tracker"
)

// TestAnnounceToSilentTrackerEnds: a UDP tracker that never answers used to
// keep the announce retrying for good, so its tier never moved on. The
// exchange now ends at its deadline even when the caller's context has none.
func TestAnnounceToSilentTrackerEnds(t *testing.T) {
	old := exchangeTimeout
	exchangeTimeout = 300 * time.Millisecond
	defer func() { exchangeTimeout = old }()

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	transport := NewTransport(blocklist.New(), time.Second)
	go transport.Run()
	defer transport.Close()

	raw := "udp://" + pc.LocalAddr().String()
	u, _ := url.Parse(raw)
	tr := New(raw, u, transport)

	done := make(chan error, 1)
	go func() {
		_, err := tr.Announce(context.Background(), tracker.AnnounceRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("announce to a silent tracker ended with %v, want the deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("announce to a silent tracker never ended")
	}
}

// TestRetryStopsWhenConnectionIDExpires: BEP 15 forbids sending a connection
// id past its minute, so a retransmission scheduled after that is dropped.
func TestRetryStopsWhenConnectionIDExpires(t *testing.T) {
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	send := func(expiresAt time.Time) bool {
		req := newTransportScrapeRequest(context.Background(), [20]byte{}, pc.LocalAddr().String())
		trx := newTransaction(req)
		go retryTransaction(trx, conn, pc.LocalAddr(), expiresAt)
		defer trx.cancel()
		_ = pc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, _, err := pc.ReadFrom(make([]byte, 64))
		return err == nil
	}
	if !send(time.Now().Add(time.Minute)) {
		t.Fatal("a valid connection id was not sent")
	}
	if send(time.Now().Add(-time.Second)) {
		t.Fatal("an expired connection id was sent")
	}
}
