package gextto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tmdbAPIBaseURL is the TMDB API v3 base URL used by every endpoint. It is a
// package-level var so tests can point it at an httptest server.
var tmdbAPIBaseURL = "https://api.themoviedb.org/3"

// tmdbRetryUnit is the back-off step between TMDB retries (250 ms, then
// 500 ms…); the tests shorten it.
var tmdbRetryUnit = 250 * time.Millisecond

// TmdbImageBaseURL is the TMDB image CDN prefix. Callers append a size segment
// (for example "w154") and the poster path, exactly as the web module did with
// "https://image.tmdb.org/t/p/w154{path}".
const TmdbImageBaseURL = "https://image.tmdb.org/t/p"

// TmdbClient is the Go implementation of the `TmdbClient`. The cache mirrors the
// `Arc<Mutex<HashMap<String, Option<String>>>>`: a present key with a nil value
// is a cached `None`.
type TmdbClient struct {
	client   *http.Client
	key      *string
	language string
	cache    map[string]*string
	cacheMu  *sync.Mutex
}

// SearchResult mirrors the `SearchResult`.
type SearchResult struct {
	Results []TmdbItem `json:"results"`
}

// TmdbItem mirrors the `TmdbItem`.
type TmdbItem struct {
	ID           int64    `json:"id"`
	Name         *string  `json:"name"`
	Title        *string  `json:"title"`
	Overview     *string  `json:"overview"`
	PosterPath   *string  `json:"poster_path"`
	FirstAirDate *string  `json:"first_air_date"`
	ReleaseDate  *string  `json:"release_date"`
	VoteAverage  *float64 `json:"vote_average"`
	// InLibrary marks a discovery/search result already present in the local
	// library so the UI can show a "Già in lista" badge instead of offering a
	// duplicate insert.
	InLibrary bool `json:"in_library,omitempty"`
}

// gh_tmdbItemInLibrary reports whether a TMDB discovery/search result already
// exists in the monitored library. It matches first by external id, then by
// name (with the year for movies) so a card never offers a duplicate insert.
func ghTmdbItemInLibrary(cfg *Config, kind string, item TmdbItem) bool {
	if cfg == nil {
		return false
	}
	name := ""
	if item.Name != nil {
		name = strings.TrimSpace(*item.Name)
	}
	if name == "" && item.Title != nil {
		name = strings.TrimSpace(*item.Title)
	}
	id := ""
	if item.ID > 0 {
		id = strconv.FormatInt(item.ID, 10)
	}
	if strings.EqualFold(strings.TrimSpace(kind), "movie") {
		year := ""
		if item.ReleaseDate != nil {
			year = strings.TrimSpace(*item.ReleaseDate)
			if len(year) > 4 {
				year = year[:4]
			}
		}
		for _, movie := range cfg.Movies {
			if id != "" && strings.TrimSpace(movie.TmdbID) == id {
				return true
			}
			if name != "" && strings.EqualFold(strings.TrimSpace(movie.Name), name) &&
				(year == "" || movie.Year == "" || strings.HasPrefix(movie.Year, year)) {
				return true
			}
		}
		return false
	}
	for _, series := range cfg.Series {
		if id != "" && strings.TrimSpace(series.TmdbID) == id {
			return true
		}
		if name != "" && strings.EqualFold(strings.TrimSpace(series.Name), name) {
			return true
		}
	}
	return false
}

// TmdbMovieDetails mirrors the `TmdbMovieDetails`: editorial movie data
// that can be persisted, separate from download settings.
type TmdbMovieDetails struct {
	ID            int64   `json:"id"`
	Title         *string `json:"title"`
	OriginalTitle *string `json:"original_title"`
	Overview      *string `json:"overview"`
	PosterPath    *string `json:"poster_path"`
	ReleaseDate   *string `json:"release_date"`
	// Runtime is the film's runtime in minutes, as TMDB reports it.
	Runtime *int64 `json:"runtime"`
}

// episodeResult mirrors the private `EpisodeResult`.
type episodeResult struct {
	Name *string `json:"name"`
}

// CastMember mirrors the `CastMember`.
type CastMember struct {
	ID        *int64  `json:"id"`
	Name      *string `json:"name"`
	Character *string `json:"character"`
	Order     *int64  `json:"order"`
	// ProfilePath is the photo of the person, as a TMDB path.
	ProfilePath *string `json:"profile_path"`
}

// seriesDetails mirrors the private `SeriesDetails`.
type seriesDetails struct {
	Seasons          []seasonSummary `json:"seasons"`
	NextEpisodeToAir *TmdbEpisode    `json:"next_episode_to_air"`
}

// seasonSummary mirrors the private `SeasonSummary`.
type seasonSummary struct {
	SeasonNumber *int64 `json:"season_number"`
	EpisodeCount *int64 `json:"episode_count"`
}

// seasonDetails mirrors the private `SeasonDetails`.
type seasonDetails struct {
	Episodes []TmdbEpisode `json:"episodes"`
}

// TmdbEpisode mirrors the `TmdbEpisode`.
type TmdbEpisode struct {
	ID            *int64  `json:"id"`
	Name          *string `json:"name"`
	SeasonNumber  *int64  `json:"season_number"`
	EpisodeNumber *int64  `json:"episode_number"`
	AirDate       *string `json:"air_date"`
}

// TmdbCastEntry is one person of the main cast of a series.
type TmdbCastEntry struct {
	ID        int64
	Name      string
	Character string
	// Photo is a TMDB path, empty when TMDB has none.
	Photo string
}

// NewTmdbClient mirrors `TmdbClient::new` (Italian default language).
func NewTmdbClient(key *string) *TmdbClient {
	return NewTmdbClientWithLanguage(key, "it-IT")
}

// tmdbTransport is shared by every TmdbClient. Clients are built per page,
// per request and per worker pass: with a transport each, no connection was
// reused and every TMDB call paid a new TCP + TLS handshake (66 in 150 s
// after a start-up), leaving the idle connections of the old ones open.
var tmdbTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          16,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: time.Second,
}

// NewTmdbClientWithLanguage mirrors `TmdbClient::with_language`.
func NewTmdbClientWithLanguage(key *string, language string) *TmdbClient {
	// tested `language.trim().is_empty()` but stored the original string.
	stored := language
	if strings.TrimSpace(language) == "" {
		stored = "it-IT"
	}
	return &TmdbClient{
		client: &http.Client{
			Timeout:   20 * time.Second,
			Transport: tmdbTransport,
		},
		key:      key,
		language: stored,
		cache:    map[string]*string{},
		cacheMu:  &sync.Mutex{},
	}
}

// Configured reports whether a non-blank TMDB API key is set.
func (t *TmdbClient) Configured() bool {
	return t != nil && t.key != nil && strings.TrimSpace(*t.key) != ""
}

// Clone mirrors the derived `Clone` impl: the cache (and its lock) is shared,
// just like the `Arc<Mutex<...>>`.
func (t *TmdbClient) Clone() *TmdbClient {
	if t == nil {
		return nil
	}
	copied := *t
	return &copied
}

// getJSON mirrors the `get_json`: it appends the API key, retries 429 and
// 5xx responses up to three times with a linear backoff, and decodes the body
// into target on success.
func (t *TmdbClient) getJSON(ctx context.Context, rawURL string, params [][2]string, target any) error {
	if t.key == nil {
		return errors.New("TMDB API key is not configured")
	}
	for attempt := 0; attempt < 3; attempt++ {
		query := url.Values{}
		for _, param := range params {
			query.Add(param[0], param[1])
		}
		query.Set("api_key", *t.key)
		requestURL := rawURL
		if encoded := query.Encode(); encoded != "" {
			requestURL = rawURL + "?" + encoded
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return err
		}
		response, err := t.client.Do(request)
		if err != nil {
			// A temporary DNS/TCP reset is as recoverable as a 5xx. Do not retry
			// caller cancellation: that is a deliberate lifecycle event, not a
			// TMDB outage.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt == 2 {
				return fmt.Errorf("TMDB request failed: %w", err)
			}
			if err := tmdbRetryWait(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			decodeErr := json.NewDecoder(response.Body).Decode(target)
			response.Body.Close()
			return decodeErr
		}
		retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		response.Body.Close()
		if !retryable || attempt == 2 {
			return fmt.Errorf("TMDB request failed: HTTP %d", response.StatusCode)
		}
		if err := tmdbRetryWait(ctx, attempt); err != nil {
			return err
		}
	}
	return errors.New("unreachable")
}

func tmdbRetryWait(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(attempt+1) * tmdbRetryUnit):
		return nil
	}
}

func (t *TmdbClient) cacheGet(key string) (*string, bool) {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	value, ok := t.cache[key]
	return value, ok
}

func (t *TmdbClient) cacheSet(key string, value *string) {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	t.cache[key] = value
}

// SearchSeries mirrors `search_series`.
func (t *TmdbClient) SearchSeries(ctx context.Context, name string) ([]TmdbItem, error) {
	if t.key == nil {
		return []TmdbItem{}, nil
	}
	cacheKey := "search_tv:" + strings.ToLower(strings.TrimSpace(name))
	if cached, ok := t.cacheGet(cacheKey); ok && cached != nil {
		var items []TmdbItem
		if err := json.Unmarshal([]byte(*cached), &items); err == nil {
			return items, nil
		}
	}
	var result SearchResult
	err := t.getJSON(ctx, tmdbAPIBaseURL+"/search/tv", [][2]string{
		{"query", name},
		{"language", t.language},
	}, &result)
	if err != nil {
		return nil, err
	}
	if data, err := json.Marshal(result.Results); err == nil {
		s := string(data)
		t.cacheSet(cacheKey, &s)
	}
	return result.Results, nil
}

// SearchMovies mirrors `search_movies`.
func (t *TmdbClient) SearchMovies(ctx context.Context, name string) ([]TmdbItem, error) {
	if t.key == nil {
		return []TmdbItem{}, nil
	}
	var result SearchResult
	err := t.getJSON(ctx, tmdbAPIBaseURL+"/search/movie", [][2]string{
		{"query", name},
		{"language", t.language},
	}, &result)
	if err != nil {
		return nil, err
	}
	return result.Results, nil
}

// Trending mirrors `trending`.
func (t *TmdbClient) Trending(ctx context.Context, kind, window string) ([]TmdbItem, error) {
	if t.key == nil {
		return []TmdbItem{}, nil
	}
	media := "tv"
	if kind == "movie" {
		media = "movie"
	}
	period := "week"
	if window == "day" {
		period = "day"
	}
	rawURL := fmt.Sprintf("%s/trending/%s/%s", tmdbAPIBaseURL, media, period)
	var result SearchResult
	err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &result)
	if err != nil {
		return nil, err
	}
	return result.Results, nil
}

// Popular mirrors `popular`.
func (t *TmdbClient) Popular(ctx context.Context, kind string) ([]TmdbItem, error) {
	if t.key == nil {
		return []TmdbItem{}, nil
	}
	path := "tv/popular"
	if kind == "movie" {
		path = "movie/popular"
	}
	rawURL := fmt.Sprintf("%s/%s", tmdbAPIBaseURL, path)
	var result SearchResult
	err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &result)
	if err != nil {
		return nil, err
	}
	return result.Results, nil
}

// Category mirrors `category`: curated TMDB categories used by the discovery
// view. TV has no exact counterpart for the two movie-only categories, so the
// closest official TV endpoints are used.
func (t *TmdbClient) Category(ctx context.Context, kind, category string) ([]TmdbItem, error) {
	if t.key == nil {
		return []TmdbItem{}, nil
	}
	path, ok := categoryPath(kind, category)
	if !ok {
		return nil, fmt.Errorf("unsupported TMDB category: %s", category)
	}
	rawURL := fmt.Sprintf("%s/%s", tmdbAPIBaseURL, path)
	var result SearchResult
	err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &result)
	if err != nil {
		return nil, err
	}
	return result.Results, nil
}

// SearchMovie mirrors `search_movie`.
func (t *TmdbClient) SearchMovie(ctx context.Context, name string, year *int64) (*TmdbItem, error) {
	if t.key == nil {
		return nil, nil
	}
	y := int64(0)
	if year != nil {
		y = *year
	}
	cacheKey := fmt.Sprintf("search_movie:%s:%d", strings.ToLower(strings.TrimSpace(name)), y)
	if cached, ok := t.cacheGet(cacheKey); ok {
		if cached == nil {
			return nil, nil
		}
		var item TmdbItem
		if err := json.Unmarshal([]byte(*cached), &item); err == nil {
			return &item, nil
		}
	}
	params := [][2]string{
		{"query", name},
		{"language", t.language},
	}
	if year != nil {
		params = append(params, [2]string{"year", strconv.FormatInt(*year, 10)})
	}
	var result SearchResult
	if err := t.getJSON(ctx, tmdbAPIBaseURL+"/search/movie", params, &result); err != nil {
		return nil, err
	}
	if len(result.Results) == 0 {
		t.cacheSet(cacheKey, nil)
		return nil, nil
	}
	item := &result.Results[0]
	if data, err := json.Marshal(item); err == nil {
		s := string(data)
		t.cacheSet(cacheKey, &s)
	}
	return item, nil
}

// FindSeriesByTvdbID resolves a TVDB series id to the TMDB series (the
// /find endpoint), or nil when TMDB does not know it.
func (t *TmdbClient) FindSeriesByTvdbID(ctx context.Context, tvdbID int64) (*TmdbItem, error) {
	var found struct {
		TvResults []TmdbItem `json:"tv_results"`
	}
	rawURL := fmt.Sprintf("%s/find/%d", tmdbAPIBaseURL, tvdbID)
	params := [][2]string{{"external_source", "tvdb_id"}, {"language", t.language}}
	if err := t.getJSON(ctx, rawURL, params, &found); err != nil {
		return nil, err
	}
	if len(found.TvResults) == 0 {
		return nil, nil
	}
	return &found.TvResults[0], nil
}

// MovieDetails mirrors `movie_details`.
func (t *TmdbClient) MovieDetails(ctx context.Context, tmdbID string) (*TmdbMovieDetails, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, errors.New("invalid TMDB movie id")
	}
	var details TmdbMovieDetails
	rawURL := fmt.Sprintf("%s/movie/%d", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &details); err != nil {
		return nil, err
	}
	return &details, nil
}

// MovieRuntimeMinutes returns the film's runtime in minutes, or 0 when TMDB
// does not know it. It is cached: the identity check of a completed download
// asks for it once per film, and TMDB changes a runtime only for a film that is
// not out yet.
func (t *TmdbClient) MovieRuntimeMinutes(ctx context.Context, tmdbID string) (int64, error) {
	if !t.Configured() {
		return 0, nil
	}
	id := strings.TrimSpace(tmdbID)
	if id == "" {
		return 0, nil
	}
	cacheKey := "movie_runtime:" + id
	if cached, ok := t.cacheGet(cacheKey); ok {
		var minutes int64
		if cached != nil {
			if err := json.Unmarshal([]byte(*cached), &minutes); err == nil {
				return minutes, nil
			}
		}
		return 0, nil
	}
	details, err := t.MovieDetails(ctx, id)
	if err != nil {
		return 0, err
	}
	minutes := int64(0)
	if details != nil && details.Runtime != nil && *details.Runtime > 0 {
		minutes = *details.Runtime
	}
	if data, err := json.Marshal(minutes); err == nil {
		value := string(data)
		t.cacheSet(cacheKey, &value)
	}
	return minutes, nil
}

// MovieAlternativeTitles returns the alternative titles TMDB knows for a
// movie: localized titles and working titles. They let a film monitored under
// one title be found under another (the international one, for example), which
// is what indexers put in the release name.
func (t *TmdbClient) MovieAlternativeTitles(ctx context.Context, tmdbID string) ([]string, error) {
	if t.key == nil {
		return nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, errors.New("invalid TMDB movie id")
	}
	var payload struct {
		Titles []struct {
			Title string `json:"title"`
			Type  string `json:"type"`
		} `json:"titles"`
	}
	rawURL := fmt.Sprintf("%s/movie/%d/alternative_titles", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, nil, &payload); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(payload.Titles))
	aliases := make([]string, 0, len(payload.Titles))
	for _, item := range payload.Titles {
		title := strings.TrimSpace(item.Title)
		if title == "" {
			continue
		}
		// A working title is provisional and often belongs to another film
		// ("The Dark Knight" was the working title of Citizen Vigilante):
		// matching releases against it would fetch the wrong movie.
		if strings.EqualFold(strings.TrimSpace(item.Type), "working title") {
			continue
		}
		key := strings.ToLower(title)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		aliases = append(aliases, title)
	}
	return aliases, nil
}

// MovieTranslations returns the localized title TMDB has for a movie, by
// language code (ISO 639-1: "it", "en", …). The indexer search uses the title
// in the language chosen for the film and the English one; the other entries
// here are used by the match and the archive search.
func (t *TmdbClient) MovieTranslations(ctx context.Context, tmdbID string) (map[string]string, error) {
	if t.key == nil {
		return nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, errors.New("invalid TMDB movie id")
	}
	var payload struct {
		Translations []struct {
			Language string `json:"iso_639_1"`
			Data     struct {
				Title string `json:"title"`
			} `json:"data"`
		} `json:"translations"`
	}
	rawURL := fmt.Sprintf("%s/movie/%d/translations", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, nil, &payload); err != nil {
		return nil, err
	}
	titles := make(map[string]string, len(payload.Translations))
	for _, item := range payload.Translations {
		language := strings.ToLower(strings.TrimSpace(item.Language))
		title := strings.TrimSpace(item.Data.Title)
		if language == "" || title == "" {
			continue
		}
		// The first entry of a language wins: TMDB can list a regional
		// variant, and both carry the same title.
		if _, exists := titles[language]; !exists {
			titles[language] = title
		}
	}
	return titles, nil
}

// MovieReleaseDate returns the release date of a movie in country (an ISO
// 3166-1 code such as "IT") and its kind: "digital", "physical" or
// "theatrical", preferring the first that exists. Movies reach a country
// months or years after the original release, so this is the date that
// matters for a local audience. ok is false when TMDB has no date for country.
func (t *TmdbClient) MovieReleaseDate(ctx context.Context, tmdbID, country string) (date, kind string, ok bool, err error) {
	if t.key == nil {
		return "", "", false, nil
	}
	id, parseErr := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if parseErr != nil {
		return "", "", false, errors.New("invalid TMDB movie id")
	}
	var response struct {
		Results []tmdbReleaseCountry `json:"results"`
	}
	rawURL := fmt.Sprintf("%s/movie/%d/release_dates", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, nil, &response); err != nil {
		return "", "", false, err
	}
	best := tmdbLocalReleases(response.Results, country)
	for _, choice := range []struct {
		kind  int
		label string
	}{{tmdbReleaseDigital, "digital"}, {tmdbReleasePhysical, "physical"}, {tmdbReleaseTheatrical, "theatrical"}} {
		if day, found := best[choice.kind]; found {
			return day, choice.label, true, nil
		}
	}
	return "", "", false, nil
}

// topCast returns the main cast members ordered by billing.
func topCast(cast []CastMember) []CastMember {
	if cast == nil {
		cast = []CastMember{}
	}
	sort.SliceStable(cast, func(i, j int) bool {
		return tmdbOrderOrMax(cast[i].Order) < tmdbOrderOrMax(cast[j].Order)
	})
	if len(cast) > tmdbSheetCastLimit {
		cast = cast[:tmdbSheetCastLimit]
	}
	return cast
}

// ResolveSeriesID mirrors `resolve_series_id`.
func (t *TmdbClient) ResolveSeriesID(ctx context.Context, name string) (*string, error) {
	cacheKey := "series:" + name
	if value, ok := t.cacheGet(cacheKey); ok {
		return value, nil
	}
	items, err := t.SearchSeries(ctx, name)
	if err != nil {
		return nil, err
	}
	var result *string
	if len(items) > 0 {
		id := strconv.FormatInt(items[0].ID, 10)
		result = &id
	}
	t.cacheSet(cacheKey, result)
	return result, nil
}

// PosterForSeries mirrors `poster_for_series`.
func (t *TmdbClient) PosterForSeries(ctx context.Context, name string) (*string, error) {
	if t.key == nil {
		return nil, nil
	}
	// Posters change rarely: cache to avoid a TMDB search on every listing.
	cacheKey := "poster:" + name
	if value, ok := t.cacheGet(cacheKey); ok {
		return value, nil
	}
	items, err := t.SearchSeries(ctx, name)
	if err != nil {
		return nil, err
	}
	var result *string
	if len(items) > 0 {
		result = items[0].PosterPath
	}
	t.cacheSet(cacheKey, result)
	return result, nil
}

// SeriesInfo mirrors `series_info`: extended TV metadata for the series detail
// header. It uses the stored numeric TMDB id when available, otherwise it
// resolves the series by name.
func (t *TmdbClient) SeriesInfo(ctx context.Context, name string, tmdbID *string) (map[string]any, error) {
	if t.key == nil {
		return nil, nil
	}
	var numeric *string
	if tmdbID != nil {
		trimmed := strings.TrimSpace(*tmdbID)
		if _, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			numeric = &trimmed
		}
	}
	var id string
	if numeric != nil {
		id = *numeric
	} else {
		resolved, err := t.ResolveSeriesID(ctx, name)
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			return nil, nil
		}
		id = *resolved
	}
	var value map[string]any
	rawURL := fmt.Sprintf("%s/tv/%s", tmdbAPIBaseURL, id)
	// external_ids carries the TheTVDB and IMDb ids TVmaze is asked by.
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}, {"append_to_response", "external_ids,translations"}}, &value); err != nil {
		return nil, err
	}
	if strings.TrimSpace(v2AnyString(value["overview"])) == "" {
		var translations tmdbTranslations
		if raw, err := json.Marshal(value["translations"]); err == nil && json.Unmarshal(raw, &translations) == nil {
			if text := translations.englishOverview(); text != "" {
				value["overview"], value["overview_language"] = text, "en"
			}
		}
	}
	delete(value, "translations")
	return value, nil
}

// SeriesCast returns the main cast of a series, ordered by billing. The
// character is the one played in most episodes.
func (t *TmdbClient) SeriesCast(ctx context.Context, tmdbID string) ([]TmdbCastEntry, error) {
	if t.key == nil {
		return []TmdbCastEntry{}, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return []TmdbCastEntry{}, nil
	}
	key := tmdbSheetKey{tmdbAPIBaseURL, "tv", strconv.FormatInt(id, 10), t.language}
	return tmdbSheet(key, func() ([]TmdbCastEntry, error) { return t.readSeriesCast(ctx, id) })
}

func (t *TmdbClient) readSeriesCast(ctx context.Context, id int64) ([]TmdbCastEntry, error) {
	var response struct {
		Cast []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			Order       *int64 `json:"order"`
			ProfilePath string `json:"profile_path"`
			Roles       []struct {
				Character string `json:"character"`
				Episodes  int64  `json:"episode_count"`
			} `json:"roles"`
		} `json:"cast"`
	}
	rawURL := fmt.Sprintf("%s/tv/%d/aggregate_credits", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &response); err != nil {
		return nil, err
	}
	cast := response.Cast
	sort.SliceStable(cast, func(i, j int) bool {
		return tmdbOrderOrMax(cast[i].Order) < tmdbOrderOrMax(cast[j].Order)
	})
	out := []TmdbCastEntry{}
	for _, member := range cast {
		if member.Name == "" {
			continue
		}
		entry := TmdbCastEntry{ID: member.ID, Name: member.Name, Photo: member.ProfilePath}
		most := int64(-1)
		for _, role := range member.Roles {
			if role.Character != "" && role.Episodes > most {
				entry.Character, most = role.Character, role.Episodes
			}
		}
		out = append(out, entry)
		if len(out) == tmdbSheetCastLimit {
			break
		}
	}
	return out, nil
}

// EpisodeTitle mirrors `episode_title`.
func (t *TmdbClient) EpisodeTitle(ctx context.Context, tmdbID string, season, episode int64) (*string, error) {
	if t.key == nil {
		return nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, nil
	}
	cacheKey := fmt.Sprintf("episode:%d:%d:%d", id, season, episode)
	if value, ok := t.cacheGet(cacheKey); ok {
		return value, nil
	}
	var response episodeResult
	rawURL := fmt.Sprintf("%s/tv/%d/season/%d/episode/%d", tmdbAPIBaseURL, id, season, episode)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &response); err != nil {
		return nil, err
	}
	var result *string
	name := ""
	if response.Name != nil {
		name = strings.TrimSpace(*response.Name)
	}
	switch {
	case name == "":
		// Nothing known for the episode: leave it empty (cached as nil).
	case !isGenericEpisodeTitle(name):
		result = response.Name
	case !strings.HasPrefix(strings.ToLower(t.language), "en"):
		// The localized name is the provider's placeholder ("Episodio 5", i.e.
		// the translation is missing): the original (English) title exists and a
		// real title beats a generic one in the library name.
		var fallback episodeResult
		if err := t.getJSON(ctx, rawURL, [][2]string{{"language", "en-US"}}, &fallback); err == nil {
			if fallback.Name != nil && strings.TrimSpace(*fallback.Name) != "" && !isGenericEpisodeTitle(*fallback.Name) {
				result = fallback.Name
			}
		}
	}
	t.cacheSet(cacheKey, result)
	return result, nil
}

// SeasonCounts mirrors `season_counts`.
func (t *TmdbClient) SeasonCounts(ctx context.Context, tmdbID string) (map[int64]int64, error) {
	if t.key == nil {
		return map[int64]int64{}, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return map[int64]int64{}, nil
	}
	cacheKey := fmt.Sprintf("season_counts:%d", id)
	if cached, ok := t.cacheGet(cacheKey); ok && cached != nil {
		var counts map[int64]int64
		if err := json.Unmarshal([]byte(*cached), &counts); err == nil {
			return counts, nil
		}
	}
	var details seriesDetails
	rawURL := fmt.Sprintf("%s/tv/%d", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &details); err != nil {
		return nil, err
	}
	counts := map[int64]int64{}
	for _, season := range details.Seasons {
		if season.SeasonNumber != nil && season.EpisodeCount != nil {
			counts[*season.SeasonNumber] = *season.EpisodeCount
		}
	}
	if data, err := json.Marshal(counts); err == nil {
		s := string(data)
		t.cacheSet(cacheKey, &s)
	}
	return counts, nil
}

// SeasonEpisodes mirrors `season_episodes`: episodes and air dates for one
// season. Called only during an explicit metadata refresh; the caller persists
// them in the database.
func (t *TmdbClient) SeasonEpisodes(ctx context.Context, tmdbID string, season int64) ([]TmdbEpisode, error) {
	if t.key == nil || season < 1 {
		return []TmdbEpisode{}, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return []TmdbEpisode{}, nil
	}
	var details seasonDetails
	rawURL := fmt.Sprintf("%s/tv/%d/season/%d", tmdbAPIBaseURL, id, season)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &details); err != nil {
		return nil, err
	}
	if details.Episodes == nil {
		return []TmdbEpisode{}, nil
	}
	return details.Episodes, nil
}

// NextEpisode mirrors `next_episode`.
func (t *TmdbClient) NextEpisode(ctx context.Context, tmdbID string) (*TmdbEpisode, error) {
	if t.key == nil {
		return nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, nil
	}
	var details seriesDetails
	rawURL := fmt.Sprintf("%s/tv/%d", tmdbAPIBaseURL, id)
	if err := t.getJSON(ctx, rawURL, [][2]string{{"language", t.language}}, &details); err != nil {
		return nil, err
	}
	return details.NextEpisodeToAir, nil
}

// categoryPath mirrors the free function `category_path`.
func categoryPath(kind, category string) (string, bool) {
	movie := strings.EqualFold(kind, "movie")
	switch {
	case movie && category == "top_rated":
		return "movie/top_rated", true
	case !movie && category == "top_rated":
		return "tv/top_rated", true
	case movie && category == "now_playing":
		return "movie/now_playing", true
	case !movie && category == "now_playing":
		return "tv/on_the_air", true
	case movie && category == "upcoming":
		return "movie/upcoming", true
	case !movie && category == "upcoming":
		return "tv/airing_today", true
	default:
		return "", false
	}
}

// tmdbOrderOrMax mirrors `order.unwrap_or(i64::MAX)`.
func tmdbOrderOrMax(order *int64) int64 {
	if order == nil {
		return 1<<63 - 1
	}
	return *order
}
