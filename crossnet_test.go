package gextto

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/amule/amuletest"
	"github.com/buzzqw/gextto/internal/models"
)

// crossnetEngine is a gx-torrent stand-in: a list, the files of each torrent
// and a record of the external merges asked.
type crossnetEngine struct {
	nullEngine
	views  []models.TorrentView
	files  map[string][]models.FileView
	merged []string
}

func (e *crossnetEngine) Name() string                   { return BackendGxTorrent }
func (e *crossnetEngine) List() []models.TorrentView     { return e.views }
func (e *crossnetEngine) Snapshot() []models.TorrentView { return e.views }
func (e *crossnetEngine) Files(hash string) ([]models.FileView, bool, error) {
	return e.files[strings.ToLower(hash)], true, nil
}
func (e *crossnetEngine) MergeExternal(hash string, fileIndex int, path string) (bool, error) {
	e.merged = append(e.merged, fmt.Sprintf("%s#%d@%s", hash, fileIndex, path))
	return true, nil
}

func resetCrossnet() {
	crossnet.mu.Lock()
	crossnet.loaded = false
	crossnet.pairs = map[string]*crossnetPair{}
	crossnet.files = map[string][]models.FileView{}
	crossnet.stuckSince = map[string]time.Time{}
	crossnet.lastDone = map[string]int64{}
	crossnet.searchedAt = map[string]time.Time{}
	crossnet.checked = map[string]bool{}
	crossnet.early = map[string]int64{}
	crossnet.tempDir = ""
	crossnet.mu.Unlock()
}

func episodeRelease(t *testing.T, title string) models.Release {
	t.Helper()
	series, season, episode := "Show", int64(1), int64(2)
	return models.Release{Title: title, Kind: "series", Series: &series, Season: &season, Episode: &episode}
}

// TestCrossnetPairsAndMergesAndRemovesTheSpareCopy follows one episode on
// both networks: paired by identity and exact size, the torrent reads
// aMule's .part file once aMule has moved on, and when the torrent finishes
// first the eD2k copy is removed from aMule.
func TestCrossnetPairsAndMergesAndRemovesTheSpareCopy(t *testing.T) {
	resetCrossnet()
	t.Cleanup(resetCrossnet)
	core, cfg := ed2kTestCore(t, nil)
	cfg.DataDir = t.TempDir()
	temp := t.TempDir()
	core.SetTempDir(temp)
	const size = 100 << 20
	ed2kHash := "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(temp, "007.part"), make([]byte, 16), 0o644); err != nil {
		t.Fatal(err)
	}
	core.SetDownloads([]amuletest.File{{Hash: ed2kHash, Name: "Show.S01E02.mkv", Size: size, Done: 50 << 20, Status: 0, PartMetID: 7}})

	db := newTestDB(t)
	torrentHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tr := episodeRelease(t, "Show.S01E02.1080p")
	tr.Magnet = "magnet:?xt=urn:btih:" + torrentHash
	if err := db.RegisterTorrent(&tr); err != nil {
		t.Fatal(err)
	}
	er := episodeRelease(t, "Show.S01E02.mkv")
	er.Ed2kLink = fmt.Sprintf("ed2k://|file|Show.S01E02.mkv|%d|%s|/", size, ed2kHash)
	if err := db.RegisterTorrent(&er); err != nil {
		t.Fatal(err)
	}
	engine := &crossnetEngine{
		views: []models.TorrentView{{Hash: torrentHash, Name: "Show.S01E02.1080p", Progress: 40, State: "downloading"}},
		files: map[string][]models.FileView{torrentHash: {{Path: "Show/sample.mkv", Size: 1 << 20}, {Path: "Show/Show.S01E02.mkv", Size: size}}},
	}
	now := time.Now()
	crossnetTick(cfg, db, engine, nil, now)
	if len(engine.merged) != 1 || !strings.Contains(engine.merged[0], torrentHash+"#1@"+filepath.Join(temp, "007.part")) {
		t.Fatalf("merges = %v, want one read of the .part file for file 1", engine.merged)
	}
	// Nothing new from aMule: no second read.
	crossnetTick(cfg, db, engine, nil, now.Add(10*time.Minute))
	if len(engine.merged) != 1 {
		t.Fatalf("merged again without new eD2k data: %v", engine.merged)
	}
	// The torrent finishes first: the eD2k copy goes.
	engine.views[0].Progress = 100
	crossnetTick(cfg, db, engine, nil, now.Add(20*time.Minute))
	if left := core.Downloads(); len(left) != 0 {
		t.Fatalf("the eD2k copy was not removed: %+v", left)
	}
	pending, _ := db.PendingEd2kHashes()
	for _, hash := range pending {
		if hash == ed2kHash {
			t.Fatal("the absorbed eD2k download is still pending")
		}
	}
}

// TestCrossnetKeyNeedsTheSameEpisode: different episodes, packs and
// releases without numbers never pair.
func TestCrossnetKeyNeedsTheSameEpisode(t *testing.T) {
	a := episodeRelease(t, "a")
	b := episodeRelease(t, "b")
	if crossnetKey(&a) == "" || crossnetKey(&a) != crossnetKey(&b) {
		t.Fatal("the same episode must share a key")
	}
	other := int64(3)
	b.Episode = &other
	if crossnetKey(&a) == crossnetKey(&b) {
		t.Fatal("two episodes share a key")
	}
	b.Episode = a.Episode
	b.IsPack = true
	if crossnetKey(&b) != "" {
		t.Fatal("a pack must not pair")
	}
	if crossnetKey(&models.Release{Kind: "series"}) != "" {
		t.Fatal("a release without numbers must not pair")
	}
}

// TestEd2kLineShareIsBounded: the stored share is bound to 10..90 before it
// becomes an int, so a value from the settings cannot truncate into another
// share on a 32-bit build.
func TestEd2kLineShareIsBounded(t *testing.T) {
	cfg := DefaultConfig()
	for _, c := range []struct {
		stored string
		want   int
	}{
		{"", defaultEd2kLineShare},
		{"0", 10},
		{"5", 10},
		{"100", 90},
		{"4294967356", 90}, // 2^32+60 truncates into 60 on a 32-bit build
	} {
		cfg.Settings = map[string]string{ed2kLineShareSetting: c.stored}
		if got := ed2kLineShare(&cfg); got != c.want {
			t.Errorf("share for %q = %d, want %d", c.stored, got, c.want)
		}
	}
}

// TestSplitLineLendsTheIdleShare: both busy meet at the floors, an idle
// engine lends its floor, an unlimited line is not split.
func TestSplitLineLendsTheIdleShare(t *testing.T) {
	if gx, ed := splitLine(0, 1<<20, 1<<20, 60); gx != 0 || ed != 0 {
		t.Fatalf("unlimited split = %d/%d", gx, ed)
	}
	// Both using their floors (1000 KiB/s line: 600/400).
	if gx, ed := splitLine(1000, 600<<10, 400<<10, 60); gx != 600 || ed != 400 {
		t.Fatalf("both busy = %d/%d, want 600/400", gx, ed)
	}
	// eD2k idle: the torrents may take the whole line, eD2k keeps its floor.
	if gx, ed := splitLine(1000, 900<<10, 0, 60); gx != 1000 || ed != 400 {
		t.Fatalf("eD2k idle = %d/%d, want 1000/400", gx, ed)
	}
	// Torrents using 100 of their 600: eD2k may grow into the rest.
	if gx, ed := splitLine(1000, 100<<10, 400<<10, 60); gx != 600 || ed != 875 {
		t.Fatalf("torrents light = %d/%d, want 600/875", gx, ed)
	}
	// A tiny line keeps a minimum for each.
	if gx, ed := splitLine(10, 0, 0, 60); gx < lineSplitMinKib || ed < lineSplitMinKib {
		t.Fatalf("tiny line = %d/%d", gx, ed)
	}
}

// TestCrossnetEd2kFinishedFirstCompletesTheTorrent: aMule finishes first; its
// file goes to the torrent and the eD2k completion is not imported again.
func TestCrossnetEd2kFinishedFirstCompletesTheTorrent(t *testing.T) {
	resetCrossnet()
	t.Cleanup(resetCrossnet)
	_, cfg := ed2kTestCore(t, nil)
	cfg.DataDir = t.TempDir()
	incoming := t.TempDir()
	const size = 5 << 20
	ed2kHash := "fedcba9876543210fedcba9876543210"
	if err := os.WriteFile(filepath.Join(incoming, "Show.S01E02.mkv"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	db := newTestDB(t)
	torrentHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tr := episodeRelease(t, "Show.S01E02.1080p")
	tr.Magnet = "magnet:?xt=urn:btih:" + torrentHash
	er := episodeRelease(t, "Show.S01E02.mkv")
	er.Ed2kLink = fmt.Sprintf("ed2k://|file|Show.S01E02.mkv|%d|%s|/", size, ed2kHash)
	for _, r := range []*models.Release{&tr, &er} {
		if err := db.RegisterTorrent(r); err != nil {
			t.Fatal(err)
		}
	}
	engine := &crossnetEngine{
		views: []models.TorrentView{{Hash: torrentHash, Progress: 30, State: "downloading"}},
		files: map[string][]models.FileView{torrentHash: {{Path: "Show.S01E02.mkv", Size: size}}},
	}
	event := models.TorrentEvent{Kind: "torrent_finished", Hash: ed2kHash, Name: "Show.S01E02.mkv", SavePath: incoming}
	if !crossnetAbsorbs(cfg, db, engine, event) {
		t.Fatal("the eD2k completion was not taken by the torrent")
	}
	if len(engine.merged) != 1 || !strings.HasSuffix(engine.merged[0], filepath.Join(incoming, "Show.S01E02.mkv")) {
		t.Fatalf("merges = %v", engine.merged)
	}
	// Without a torrent of the same episode the completion is imported as usual.
	resetCrossnet()
	engine.views = nil
	if crossnetAbsorbs(cfg, db, engine, models.TorrentEvent{Kind: "torrent_finished", Hash: "11111111111111111111111111111111", Name: "x.mkv", SavePath: incoming}) {
		t.Fatal("an unpaired eD2k completion was absorbed")
	}
}

// crossnetWaitIdle waits for the eD2k search a tick started in the
// background.
func crossnetWaitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		crossnet.mu.Lock()
		busy := crossnet.searching
		crossnet.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the eD2k search did not end")
}

// crossnetSearchSetup is a reachable aMule with the fallback on, a database
// and a gx-torrent stand-in holding one downloading torrent of release.
func crossnetSearchSetup(t *testing.T, release models.Release, fileName string, size int64, ed2kHash string) (*amuletest.Core, *Config, *Database, *crossnetEngine, string) {
	t.Helper()
	resetCrossnet()
	t.Cleanup(resetCrossnet)
	core, cfg := ed2kTestCore(t, map[string]string{"ed2k_fallback": "true"})
	cfg.DataDir = t.TempDir()
	cfg.Series = []SeriesConfig{{Name: "Show", Enabled: true}}
	cfg.Movies = []MovieConfig{{ID: 1, Name: "Example Movie", Year: "2010", Enabled: true}}
	core.SetResults([]amuletest.Result{{Hash: ed2kHash, Name: fileName, Size: size, Sources: 12}}, "")
	db := newTestDB(t)
	torrentHash := "cccccccccccccccccccccccccccccccccccccccc"
	release.Magnet = "magnet:?xt=urn:btih:" + torrentHash
	if err := db.RegisterTorrent(&release); err != nil {
		t.Fatal(err)
	}
	engine := &crossnetEngine{
		views: []models.TorrentView{{Hash: torrentHash, Name: release.Title, Progress: 5, TotalDone: 1 << 20, DownloadRate: 50 << 10, State: "downloading"}},
		files: map[string][]models.FileView{torrentHash: {{Path: fileName, Size: size}}},
	}
	return core, cfg, db, engine, torrentHash
}

func crossnetPairedWith(torrentHash string) bool {
	crossnet.mu.Lock()
	defer crossnet.mu.Unlock()
	for _, p := range crossnet.pairs {
		if p.TorrentHash == torrentHash && p.Started {
			return true
		}
	}
	return false
}

// TestCrossnetFewSeedersSearchesEd2kAtOnce: an episode the indexer listed
// with two seeders is looked for on eD2k at the first tick, while it is still
// moving, and the copy of the same size starts beside it.
func TestCrossnetFewSeedersSearchesEd2kAtOnce(t *testing.T) {
	const size = 1500 << 20
	ed2kHash := "00112233445566778899aabbccddeeff"
	release := episodeRelease(t, "Show.S01E02.1080p")
	release.Seeders, release.Peers = 2, 6
	core, cfg, db, engine, torrentHash := crossnetSearchSetup(t, release, "Show.S01E02.1080p.mkv", size, ed2kHash)
	crossnetTick(cfg, db, engine, &Engine{}, time.Now())
	crossnetWaitIdle(t)
	if len(core.Searches()) == 0 {
		t.Fatal("a torrent with few seeders was not searched on eD2k at once")
	}
	if !crossnetPairedWith(torrentHash) || len(core.Downloads()) != 1 {
		t.Fatalf("the eD2k copy was not started beside the torrent: %+v", core.Downloads())
	}
}

// TestCrossnetFewSeedersCoversMovies: a movie with one seeder is searched
// under its monitored title and year and paired by exact size.
func TestCrossnetFewSeedersCoversMovies(t *testing.T) {
	const size = 4000 << 20
	ed2kHash := "ffeeddccbbaa99887766554433221100"
	year := int64(2010)
	release := models.Release{Title: "Example.Movie.2010.1080p.BluRay.x264", Kind: "movie", Year: &year, Seeders: 1, Peers: 3}
	core, cfg, db, engine, torrentHash := crossnetSearchSetup(t, release, "Example.Movie.2010.1080p.BluRay.x264.mkv", size, ed2kHash)
	crossnetTick(cfg, db, engine, &Engine{}, time.Now())
	crossnetWaitIdle(t)
	searched := false
	for _, query := range core.Searches() {
		searched = searched || query == "Example Movie 2010"
	}
	if !searched {
		t.Fatalf("searches = %v, want the movie title with its year", core.Searches())
	}
	if !crossnetPairedWith(torrentHash) {
		t.Fatalf("the movie's eD2k copy was not paired: %+v", core.Downloads())
	}
}

// TestCrossnetUnknownSwarmWaitsForTheStuckRule: a torrent whose source gave
// no swarm figures is not searched while it moves, and is searched once it
// has made no progress for ten minutes.
func TestCrossnetUnknownSwarmWaitsForTheStuckRule(t *testing.T) {
	const size = 1500 << 20
	release := episodeRelease(t, "Show.S01E02.1080p")
	core, cfg, db, engine, torrentHash := crossnetSearchSetup(t, release, "Show.S01E02.1080p.mkv", size, "0123456789abcdef0123456789abcdef")
	now := time.Now()
	crossnetTick(cfg, db, engine, &Engine{}, now)
	crossnetWaitIdle(t)
	if len(core.Searches()) != 0 {
		t.Fatalf("a moving torrent without swarm figures was searched: %v", core.Searches())
	}
	engine.views[0].DownloadRate = 0
	crossnetTick(cfg, db, engine, &Engine{}, now.Add(time.Minute))
	// The wait counts from the last progress, the first tick.
	crossnetTick(cfg, db, engine, &Engine{}, now.Add(crossnetStuckAfter-time.Second))
	crossnetWaitIdle(t)
	if len(core.Searches()) != 0 {
		t.Fatal("searched before the ten minutes")
	}
	crossnetTick(cfg, db, engine, &Engine{}, now.Add(crossnetStuckAfter))
	crossnetWaitIdle(t)
	if len(core.Searches()) == 0 || !crossnetPairedWith(torrentHash) {
		t.Fatalf("the stuck torrent was not helped from eD2k: searches %v", core.Searches())
	}
}

// TestCrossnetNegativeSeedersIsUnknown: an indexer that does not know the
// swarm lists -1 seeders. That is not "few seeders": the torrent is not
// searched at once, and the log never says "has only -1 seeders".
func TestCrossnetNegativeSeedersIsUnknown(t *testing.T) {
	if _, ok := crossnetFewSeedersOf(&models.Release{Seeders: -1, Peers: -1}); ok {
		t.Fatal("-1 seeders was taken for few seeders")
	}
	if _, ok := crossnetFewSeedersOf(&models.Release{Seeders: -1, Peers: 4}); ok {
		t.Fatal("-1 seeders with known peers was taken for few seeders")
	}
	const size = 1500 << 20
	release := episodeRelease(t, "Show.S01E02.1080p")
	release.Seeders, release.Peers = -1, -1
	core, cfg, db, engine, _ := crossnetSearchSetup(t, release, "Show.S01E02.1080p.mkv", size, "0123456789abcdef0123456789abcdef")
	crossnetTick(cfg, db, engine, &Engine{}, time.Now())
	crossnetWaitIdle(t)
	if len(core.Searches()) != 0 {
		t.Fatalf("a moving torrent with unknown seeders was searched at once: %v", core.Searches())
	}
}

// TestCrossnetPausedTorrentIsNotHelped: a torrent the operator paused is
// left alone, whatever its seeders.
func TestCrossnetPausedTorrentIsNotHelped(t *testing.T) {
	release := episodeRelease(t, "Show.S01E02.1080p")
	release.Seeders, release.Peers = 1, 1
	core, cfg, db, engine, _ := crossnetSearchSetup(t, release, "Show.S01E02.1080p.mkv", 1500<<20, "0123456789abcdef0123456789abcdef")
	engine.views[0].State = "paused"
	engine.views[0].DownloadRate = 0
	now := time.Now()
	crossnetTick(cfg, db, engine, &Engine{}, now)
	crossnetTick(cfg, db, engine, &Engine{}, now.Add(2*crossnetStuckAfter))
	crossnetWaitIdle(t)
	if len(core.Searches()) != 0 {
		t.Fatalf("a paused torrent was searched on eD2k: %v", core.Searches())
	}
}

// TestCrossnetFinishedEd2kFileIsHandedOverAgain: a torrent that still misses
// pieces after taking the finished eD2k file (pieces it was fetching from a
// peer at that moment) gets the file again every merge interval, so a peer
// that goes away cannot leave it short of the end.
func TestCrossnetFinishedEd2kFileIsHandedOverAgain(t *testing.T) {
	resetCrossnet()
	t.Cleanup(resetCrossnet)
	core, cfg := ed2kTestCore(t, nil)
	cfg.DataDir = t.TempDir()
	incoming := t.TempDir()
	const size = 5 << 20
	ed2kHash := "fedcba9876543210fedcba9876543210"
	if err := os.WriteFile(filepath.Join(incoming, "Show.S01E02.mkv"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	core.SetShared([]amuletest.File{{Hash: ed2kHash, Name: "Show.S01E02.mkv", Size: size}}, incoming)
	db := newTestDB(t)
	torrentHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tr := episodeRelease(t, "Show.S01E02.1080p")
	tr.Magnet = "magnet:?xt=urn:btih:" + torrentHash
	er := episodeRelease(t, "Show.S01E02.mkv")
	er.Ed2kLink = fmt.Sprintf("ed2k://|file|Show.S01E02.mkv|%d|%s|/", size, ed2kHash)
	for _, r := range []*models.Release{&tr, &er} {
		if err := db.RegisterTorrent(r); err != nil {
			t.Fatal(err)
		}
	}
	engine := &crossnetEngine{
		views: []models.TorrentView{{Hash: torrentHash, Progress: 30, State: "downloading"}},
		files: map[string][]models.FileView{torrentHash: {{Path: "Show.S01E02.mkv", Size: size}}},
	}
	event := models.TorrentEvent{Kind: "torrent_finished", Hash: ed2kHash, Name: "Show.S01E02.mkv", SavePath: incoming}
	if !crossnetAbsorbs(cfg, db, engine, event) || len(engine.merged) != 1 {
		t.Fatalf("first hand-over: merges %v", engine.merged)
	}
	now := time.Now()
	engine.views[0].Progress = 99.9
	crossnetTick(cfg, db, engine, nil, now.Add(time.Minute))
	if len(engine.merged) != 1 {
		t.Fatalf("handed over again before the interval: %v", engine.merged)
	}
	crossnetTick(cfg, db, engine, nil, now.Add(crossnetMergeEvery+time.Minute))
	if len(engine.merged) != 2 {
		t.Fatalf("a torrent still short of the end did not get the finished file again: %v", engine.merged)
	}
	engine.views[0].Progress = 100
	crossnetTick(cfg, db, engine, nil, now.Add(3*crossnetMergeEvery))
	if len(engine.merged) != 2 {
		t.Fatalf("a finished torrent got the file again: %v", engine.merged)
	}
}
