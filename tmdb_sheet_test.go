package gextto

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const tmdbSheetFixture = `{
	"id":603,"title":"Film A","original_title":"Movie A","overview":"Plot.","poster_path":"/p.jpg","release_date":"1999-03-30","runtime":136,
	"backdrop_path":"/b.jpg","tagline":"Line.","vote_average":8.25,
	"genres":[{"name":"Azione"}],"belongs_to_collection":{"name":"Collection A"},
	"credits":{"cast":[{"id":1,"name":"Person One","character":"Role One","order":0,"profile_path":"/one.jpg"},{"id":2,"name":"Person Two","character":"","order":1,"profile_path":null}],
		"crew":[{"name":"Dir One","job":"Director"},{"name":"Dir One","job":"Writer"},{"name":"Other","job":"Editor"}]},
	"release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"release_date":"1999-03-30T00:00:00.000Z","type":3}]},
		{"iso_3166_1":"IT","release_dates":[{"release_date":"1999-05-07T00:00:00.000Z","type":3},{"release_date":"2020-07-14T00:00:00.000Z","type":4}]}]},
	"videos":{"results":[{"key":"bad key\"","site":"YouTube","type":"Trailer","iso_639_1":"it"},{"key":"englishKey1","site":"YouTube","type":"Trailer","iso_639_1":"en"},{"key":"italianKey1","site":"YouTube","type":"Trailer","iso_639_1":"it"}]},
	"external_ids":{"imdb_id":"tt0000001"}}`

func TestMovieSheetIsReadOnceAndSurvivesAnOutage(t *testing.T) {
	previous := tmdbRetryUnit
	tmdbRetryUnit = time.Millisecond
	t.Cleanup(func() { tmdbRetryUnit = previous })
	var hits atomic.Int32
	var down atomic.Bool
	tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		tmdbWriteJSON(t, w, tmdbSheetFixture)
	})
	read := func() *TmdbMovieSheet {
		t.Helper()
		sheet, err := NewTmdbClient(tmdbTestKey()).MovieSheet(context.Background(), "603")
		if err != nil {
			t.Fatal(err)
		}
		return sheet
	}
	read()
	read()
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1: the second page must come from memory", hits.Load())
	}
	for key, entry := range tmdbSheets.entries {
		entry.readAt = time.Now().Add(-2 * tmdbSheetTTL)
		tmdbSheets.entries[key] = entry
	}
	down.Store(true)
	if sheet := read(); sheet.Tagline != "Line." {
		t.Fatalf("an outage must show the last known sheet, got %+v", sheet)
	}
	down.Store(false)
	before := hits.Load()
	forgetTmdbSheet("movie", " 603 ")
	read()
	if hits.Load() != before+1 {
		t.Fatal("a refresh asked by the user must read TMDB again")
	}
}

// A recent title often has no plot in the requested language yet.
func TestPlotFallsBackToEnglish(t *testing.T) {
	const fixture = `{"id":%s,"name":"Series A","title":"Film A","overview":"","translations":{"translations":[
		{"iso_639_1":"it","data":{"overview":""}},{"iso_639_1":"fr","data":{"overview":"Intrigue."}},{"iso_639_1":"en","data":{"overview":"English plot."}}]}}`
	tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movie/604", "/tv/604":
			if !strings.Contains(r.URL.Query().Get("append_to_response"), "translations") {
				t.Errorf("%s does not ask for the translations", r.URL.Path)
			}
			tmdbWriteJSON(t, w, strings.Replace(fixture, "%s", "604", 1))
		default:
			http.NotFound(w, r)
		}
	})
	state := newTestAppState(t)
	cfg := Config{Settings: map[string]string{}, TmdbAPIKey: tmdbTestKey(),
		Series: []SeriesConfig{{Name: "Series A", TmdbID: "604", Enabled: true}},
		Movies: []MovieConfig{
			{ID: 7, Name: "Film A", TmdbID: "604", Enabled: true},
			{ID: 8, Name: "Film B", TmdbID: "604", Overview: "Trama salvata.", Enabled: true},
		}}
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}
	for address, want := range map[string]string{
		"/?view=movies&movie=7":           `<p class="series-overview" lang="en">English plot.</p>`,
		"/?view=movies&movie=8":           `<p class="series-overview">Trama salvata.</p>`,
		"/?view=series&series=Series%20A": `<p class="series-overview" lang="en">English plot.</p>`,
	} {
		recorder := httptest.NewRecorder()
		Router(state).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, address, nil))
		if !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("%s lacks %q", address, want)
		}
	}
}

func TestTmdbSheetCacheIsBounded(t *testing.T) {
	clear(tmdbSheets.entries)
	t.Cleanup(func() { clear(tmdbSheets.entries) })
	for index := 0; index < tmdbSheetMaxEntries+5; index++ {
		key := tmdbSheetKey{id: strings.Repeat("x", index)}
		if _, err := tmdbSheet(key, func() (int, error) { return index, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if len(tmdbSheets.entries) != tmdbSheetMaxEntries {
		t.Fatalf("entries = %d, want %d", len(tmdbSheets.entries), tmdbSheetMaxEntries)
	}
}

func TestMoviePageShowsFacesAndFacts(t *testing.T) {
	tmdbTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/movie/603" {
			http.NotFound(w, r)
			return
		}
		tmdbWriteJSON(t, w, tmdbSheetFixture)
	})
	state := newTestAppState(t)
	cfg := Config{Settings: map[string]string{}, TmdbAPIKey: tmdbTestKey(), Movies: []MovieConfig{{ID: 7, Name: "Film A", Year: "1999", TmdbID: "603", Enabled: true}}}
	state.config_cache = &ConfigCache{generation: ConfigGeneration(), cfg: &cfg, valid: true}
	recorder := httptest.NewRecorder()
	Router(state).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/?view=movies&movie=7", nil))
	page := recorder.Body.String()
	for _, want := range []string{
		TmdbImageBaseURL + "/w1280/b.jpg", TmdbImageBaseURL + "/w342/p.jpg", TmdbImageBaseURL + "/w185/one.jpg",
		"Role One", ">PT</span>", "https://www.themoviedb.org/person/1", "8.2", "2 h 16 min", "Line.", "Dir One",
		"Movie A", "Collection A", "1999-05-07", "2020-07-14", "https://www.imdb.com/title/tt0000001/", "watch?v=italianKey1",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the film page lacks %q", want)
		}
	}
	if strings.Contains(page, "bad key") {
		t.Error("a malformed video key must not reach the page")
	}
}
