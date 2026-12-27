package magnet

import (
	"strings"
	"testing"
)

func TestBase32InfoHashInEitherCase(t *testing.T) {
	const hash = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	upper, err := New("magnet:?xt=urn:btih:" + hash)
	if err != nil {
		t.Fatal(err)
	}
	lower, err := New("magnet:?xt=urn:btih:" + strings.ToLower(hash))
	if err != nil || lower.InfoHash != upper.InfoHash {
		t.Fatalf("lower case = %v, %v; want %x", lower, err, upper.InfoHash)
	}
}
