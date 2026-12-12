package gextto

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/qbittorrent"
)

func TestSelectivePriorities(t *testing.T) {
	files := []models.FileView{
		{Path: "Movie.2020.mkv", Size: 1000},
		{Path: "Movie.2020.srt", Size: 1},
		{Path: "sample.mkv", Size: 10},
		{Path: "info.nfo", Size: 1},
	}
	cases := map[string][]int32{
		"video":       {6, 1, 0, 0},
		"all":         {1, 1, 1, 1},
		"skip_extras": {1, 1, 0, 0},
	}
	for profile, want := range cases {
		got := selectivePriorities(files, profile)
		if len(got) != len(want) {
			t.Fatalf("%s: len = %d, want %d", profile, len(got), len(want))
		}
		for index := range want {
			if got[index] != want[index] {
				t.Fatalf("%s[%d] = %d, want %d (%+v)", profile, index, got[index], want[index], got)
			}
		}
	}
	if selectivePriorities(files, "wat") != nil {
		t.Fatal("unknown profile must return nil")
	}
}

func TestTorrentPiecesUnsupportedBackend(t *testing.T) {
	state := newTestAppState(t)
	api := httptest.NewServer(Router(state))
	defer api.Close()
	code, _, _ := webGet(t, api, "/api/torrents/"+repeatHash("a")+"/pieces")
	if code != http.StatusConflict {
		t.Fatalf("pieces on embedded -> %d, want 409", code)
	}
}

func TestTorrentSelectiveEndpoint(t *testing.T) {
	state := newTestAppState(t)
	fake := newFakeQB()
	server := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(server.Close)
	fake.setTorrents([]qbittorrent.Torrent{{
		Hash: "abc", Name: "movie", State: "downloading", Progress: 0.5, Size: 100,
		SavePath: state.cfg.DownloadDir,
	}})
	cfg := state.cfg
	cfg.Settings["torrent_backend"] = BackendQbittorrent
	cfg.Settings["qbittorrent_url"] = server.URL
	engine, err := newQbittorrentEngine(cfg)
	if err != nil {
		t.Fatalf("newQbittorrentEngine: %v", err)
	}
	state.setActiveEngine(engine)

	api := httptest.NewServer(Router(state))
	defer api.Close()
	code, body := webPostJSON(t, api, "/api/torrents/abc/selective", `{"profile":"video"}`)
	if code >= 400 {
		t.Fatalf("selective -> %d: %s", code, body)
	}
	// The single fake file is the main video, so it is set to priority 6.
	if got := fake.forms["/api/v2/torrents/filePrio"].Get("priority"); got != "6" {
		t.Fatalf("filePrio priority = %q, want 6", got)
	}
}

func repeatHash(character string) string {
	out := ""
	for i := 0; i < 40; i++ {
		out += character
	}
	return out
}

// TestTorrentStreamRedirectsToTheDaemon checks that the Gextto stream endpoint
// refuses other engines and, for gx-torrent, proxies the daemon's stream
// server-side with the token in a header — never in a redirect Location.
func TestTorrentStreamRedirectsToTheDaemon(t *testing.T) {
	state := newTestAppState(t)
	api := httptest.NewServer(Router(state))
	defer api.Close()
	if code, _, _ := webGet(t, api, "/api/torrents/"+repeatHash("a")+"/stream?file=0"); code != http.StatusConflict {
		t.Fatalf("embedded stream -> %d, want 409", code)
	}

	var daemonToken, daemonPath atomic.Value
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonToken.Store(r.Header.Get("X-Gx-Token"))
		daemonPath.Store(r.URL.String())
		_, _ = w.Write([]byte("stream-bytes"))
	}))
	defer daemon.Close()

	state.cfg.Settings["gxtorrent_url"] = daemon.URL
	state.cfg.Settings["gxtorrent_token"] = "secret"
	if err := SaveSetting(state.cfg.DataDir, "gxtorrent_url", daemon.URL); err != nil {
		t.Fatal(err)
	}
	if err := SaveSetting(state.cfg.DataDir, "gxtorrent_token", "secret"); err != nil {
		t.Fatal(err)
	}
	state.setActiveEngine(fakePieceEngine{hash: repeatHash("a")})

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/api/torrents/"+repeatHash("a")+"/stream?file=0", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "stream-bytes" {
		t.Fatalf("stream -> %d %q, want the proxied daemon body", resp.StatusCode, body)
	}
	if location := resp.Header.Get("Location"); location != "" {
		t.Fatalf("stream answered a redirect to %q", location)
	}
	if got, _ := daemonToken.Load().(string); got != "secret" {
		t.Fatalf("daemon token header = %q", got)
	}
	if got, _ := daemonPath.Load().(string); !strings.Contains(got, "/ui/stream?") || strings.Contains(got, "token=") {
		t.Fatalf("daemon request path = %q", got)
	}
}
