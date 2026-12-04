package torrent

import "testing"

// TestNoSeedingOutgoingConnections: with outgoing connections off for seeds, a
// complete torrent dials nobody while a downloading one keeps its budget, and
// the switch acts live.
func TestNoSeedingOutgoingConnections(t *testing.T) {
	seeding := dialTestTorrent(true, 80)
	downloading := dialTestTorrent(false, 80)
	downloading.session = seeding.session
	seeding.session.SetSeedingOutgoingConnections(false)
	if got := seeding.dialBudget(); got != 0 {
		t.Fatalf("seeding budget with outgoing off = %d, want 0", got)
	}
	if got := downloading.dialBudget(); got != 80 {
		t.Fatalf("downloading budget with seed dials off = %d, want 80", got)
	}
	seeding.session.SetSeedingOutgoingConnections(true)
	if got := seeding.dialBudget(); got != seedDialBudget {
		t.Fatalf("seeding budget back on = %d, want %d", got, seedDialBudget)
	}
	if !seeding.session.SeedingOutgoingConnections() {
		t.Fatal("the session does not report the switch back on")
	}
}
