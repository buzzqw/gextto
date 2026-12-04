package gextto

import (
	"testing"

	"github.com/buzzqw/gextto/internal/models"
)

// TestV2PeerContribution: the detail's Contribution column works on the
// engine's percent progress, for every engine.
func TestV2PeerContribution(t *testing.T) {
	const mb = 1 << 20
	if got := v2PeerContribution(models.PeerView{TotalUpload: 5 * mb, Progress: 50}, 100*mb); got != 10 {
		t.Fatalf("half-done peer: %v, want 10", got)
	}
	if got := v2PeerContribution(models.PeerView{TotalUpload: 75 * mb}, 100*mb); got != 75 {
		t.Fatalf("peer with nothing: %v, want 75", got)
	}
	if got := v2PeerContribution(models.PeerView{Progress: 50}, 100*mb); got != 0 {
		t.Fatalf("nothing sent: %v, want 0", got)
	}
}
