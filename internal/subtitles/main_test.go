package subtitles

import (
	"os"
	"testing"
	"time"
)

// TestMain shortens the retry wait: the test providers answer at once.
func TestMain(m *testing.M) {
	RetryUnit = 5 * time.Millisecond
	os.Exit(m.Run())
}
