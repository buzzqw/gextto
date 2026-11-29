package main

import (
	"net/http"
	"os"
	"testing"
	"time"
)

// TestMain shortens the gap between two requests to the same feed host: the
// test feeds are local servers, and the production two seconds made every
// poll test wait. The pacer's own tests build their pacer with explicit gaps.
func TestMain(m *testing.M) {
	feedHostGap = 5 * time.Millisecond
	os.Exit(m.Run())
}

// TestHTTPServerTimeoutsKeepStreamsOpen: reads and idle connections are
// bounded, but a write deadline must stay off — SSE and /ui/stream hold the
// response open until the client leaves.
func TestHTTPServerTimeoutsKeepStreamsOpen(t *testing.T) {
	server := newHTTPServer(http.NotFoundHandler())
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 || server.IdleTimeout <= 0 {
		t.Fatalf("server read/idle timeouts are not set: %+v", server)
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("server WriteTimeout = %s, want 0 for SSE and file streams", server.WriteTimeout)
	}
}
