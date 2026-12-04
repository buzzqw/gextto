package torrent

import (
	"testing"
	"time"
)

// TestRequestLatencyAverage: the first sample sets the average, later ones
// move it by a sixty-fourth of the difference.
func TestRequestLatencyAverage(t *testing.T) {
	s := &Session{}
	s.noteRequestLatency(100 * time.Millisecond)
	if got := time.Duration(s.requestLatency.Load()); got != 100*time.Millisecond {
		t.Fatalf("first sample: %v", got)
	}
	s.noteRequestLatency(164 * time.Millisecond)
	if got := time.Duration(s.requestLatency.Load()); got != 101*time.Millisecond {
		t.Fatalf("second sample: %v, want 101ms", got)
	}
	s.noteRequestLatency(0)
	if got := time.Duration(s.requestLatency.Load()); got != 101*time.Millisecond {
		t.Fatalf("a zero sample moved the average: %v", got)
	}
}
