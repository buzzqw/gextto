package amule_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/amule"
	"github.com/buzzqw/gextto/internal/amule/amuletest"
)

func TestClientAgainstFakeCore(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	ctx := context.Background()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != "2.3.3" || !status.Ed2kConnected || !status.HighID || status.ServerName != "Fake Server" ||
		status.ServerAddress != "10.0.0.1:4717" || !status.KadConnected || status.DownloadRate != 2048 {
		t.Fatalf("status = %+v", status)
	}
	servers, err := client.Servers(ctx)
	if err != nil || len(servers) != 1 || !servers[0].Connected || servers[0].Users != 5000 {
		t.Fatalf("servers = %+v, %v", servers, err)
	}
	if err := client.ConnectServer(ctx, "10.0.0.1:4717"); err != nil {
		t.Fatal(err)
	}
	if err := client.ConnectServer(ctx, "not-an-address"); err == nil {
		t.Fatal("a bad server address was accepted")
	}
	if err := client.StopKad(ctx); err != nil {
		t.Fatal(err)
	}
	if got := core.Commands(); len(got) != 2 || got[0] != "server_connect" || got[1] != "kad_stop" {
		t.Fatalf("commands = %v", got)
	}

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "few.mkv", Size: 10, Sources: 1},
		{Hash: "22222222222222222222222222222222", Name: "many.mkv", Size: 20, Sources: 9},
	}, "")
	// aMule answers with files whose names carry the query's words.
	results, err := client.Search(ctx, "mkv", amule.SearchOptions{Type: amule.SearchKad, Wait: 5 * time.Second, Poll: 10 * time.Millisecond})
	if err != nil || len(results) != 2 || results[0].Name != "many.mkv" {
		t.Fatalf("results = %+v, %v", results, err)
	}
	core.SetResults(nil, "Kad search can't be done if Kad is not running")
	if _, err := client.Search(ctx, "query", amule.SearchOptions{Type: amule.SearchKad}); !errors.Is(err, amule.ErrSearchRefused) {
		t.Fatalf("err = %v", err)
	}

	wrong := amule.New(amule.Config{Address: core.Address(), Password: "wrong"})
	defer wrong.Close()
	if err := wrong.Ping(ctx); !errors.Is(err, amule.ErrAuth) {
		t.Fatalf("wrong password: %v", err)
	}
	// A core that went away is reported, not hidden.
	core.Close()
	if err := client.Ping(ctx); err == nil {
		t.Fatal("a closed core still answered")
	}
}

func TestSearchRetriesWhenAnotherClientReplacesResults(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "The.Pitt.S01E01.mkv", Size: 10, Sources: 3},
	}, "")
	// Another client starts a search right after the first poll of ours.
	core.SetSearchInterference([]amuletest.Result{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Unrelated.S01E01.mkv", Size: 10, Sources: 1},
		{Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "Other.S02E02.mkv", Size: 20, Sources: 1},
	}, 1, 1, 1)

	results, err := client.Search(context.Background(), "the pitt",
		amule.SearchOptions{Type: amule.SearchKad, Wait: 2 * time.Second, Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Name != "The.Pitt.S01E01.mkv" {
		t.Fatalf("results = %+v", results)
	}
	if got := core.Searches(); len(got) != 2 {
		t.Fatalf("searches = %v, want the query restarted once", got)
	}
}

func TestSearchRefusesWhenAnotherClientKeepsSearching(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "The.Pitt.S01E01.mkv", Size: 10, Sources: 3},
	}, "")
	core.SetSearchInterference([]amuletest.Result{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Unrelated.S01E01.mkv", Size: 10, Sources: 1},
	}, 1, 1, 0)

	_, err = client.Search(context.Background(), "the pitt",
		amule.SearchOptions{Type: amule.SearchKad, Wait: 2 * time.Second, Poll: 5 * time.Millisecond})
	if !errors.Is(err, amule.ErrSearchBusy) {
		t.Fatalf("err = %v, want ErrSearchBusy", err)
	}
	if got := core.Searches(); len(got) != 3 {
		t.Fatalf("searches = %v, want three attempts", got)
	}
}

func TestSearchDetectsAForeignListOnTheFirstPoll(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "The.Pitt.S01E01.mkv", Size: 10, Sources: 3},
	}, "")
	// Another client's search fills the list before our first poll: there is
	// no earlier list to compare with, but none of its files names the query.
	core.SetSearchInterference([]amuletest.Result{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Unrelated.S01E01.mkv", Size: 10, Sources: 1},
	}, 0, 1, 1)

	results, err := client.Search(context.Background(), "the pitt",
		amule.SearchOptions{Type: amule.SearchKad, Wait: 2 * time.Second, Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Name != "The.Pitt.S01E01.mkv" {
		t.Fatalf("results = %+v", results)
	}
	if got := core.Searches(); len(got) != 2 {
		t.Fatalf("searches = %v, want the query restarted once", got)
	}
}

func TestSearchReportsTheContextWhileWaitingToRetry(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "The.Pitt.S01E01.mkv", Size: 10, Sources: 3},
	}, "")
	core.SetSearchInterference([]amuletest.Result{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Unrelated.S01E01.mkv", Size: 10, Sources: 1},
	}, 1, 1, 0)

	// The first attempt is replaced at once; the deadline expires during the
	// pause before the retry.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = client.Search(ctx, "the pitt",
		amule.SearchOptions{Type: amule.SearchKad, Wait: 2 * time.Second, Poll: 5 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context deadline", err)
	}
}

// TestServerSearchEndsWhenTheResultsAreStable: a server search used to be read
// until the configured duration even after the answers had stopped, so a season
// of the missing search paid the full timeout for every name and network. It
// now ends once the list has brought something and stopped growing; an empty
// answer still waits its short grace (TestServerSearchEndsEarlyWhenEmpty).
func TestServerSearchEndsWhenTheResultsAreStable(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()

	core.SetResults([]amuletest.Result{
		{Hash: "11111111111111111111111111111111", Name: "SurrealEstate.S02E01.mkv", Size: 10, Sources: 3},
	}, "")
	started := time.Now()
	results, err := client.Search(context.Background(), "surrealestate s02", amule.SearchOptions{
		Type: amule.SearchGlobal, Wait: 2 * time.Second, Poll: 10 * time.Millisecond,
	})
	if err != nil || len(results) != 1 {
		t.Fatalf("results = %+v, %v", results, err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("a stable answer took %s, want it closed as soon as the list stopped growing", elapsed)
	}

	core.SetResults(nil, "")
	started = time.Now()
	if results, err := client.Search(context.Background(), "surrealestate s02", amule.SearchOptions{
		Type: amule.SearchGlobal, Wait: 400 * time.Millisecond, Poll: 10 * time.Millisecond,
	}); err != nil || len(results) != 0 {
		t.Fatalf("empty results = %+v, %v", results, err)
	}
	if elapsed := time.Since(started); elapsed > 350*time.Millisecond {
		t.Fatalf("an empty answer took %s, want the short empty grace", elapsed)
	}
}

// TestServerSearchEndsEarlyWhenEmpty: a server search with no results used to
// wait the whole configured timeout. It ends after the short empty grace (or
// half the wait, whichever is shorter), so an empty title does not cost a
// minute.
func TestServerSearchEndsEarlyWhenEmpty(t *testing.T) {
	core, err := amuletest.Start("secret")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	core.SetResults(nil, "")
	client := amule.New(amule.Config{Address: core.Address(), Password: "secret"})
	defer client.Close()
	started := time.Now()
	results, err := client.Search(context.Background(), "nobody has this", amule.SearchOptions{
		Type: amule.SearchGlobal, Wait: time.Second, Poll: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("results = %+v, want none", results)
	}
	if elapsed := time.Since(started); elapsed >= 900*time.Millisecond {
		t.Fatalf("an empty server search waited %s, want the early end", elapsed)
	}
}
