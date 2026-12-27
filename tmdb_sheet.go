package gextto

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The title page of a film or a series shows artwork, people and dates that
// are not stored in the library. They are read from TMDB in one request and
// kept in memory: opening the same page again costs nothing, and a TMDB outage
// shows the last known sheet instead of an empty page.

const (
	tmdbSheetTTL        = 6 * time.Hour
	tmdbSheetMaxEntries = 256
	tmdbSheetCastLimit  = 12
	tmdbSheetCrewLimit  = 3
)

type tmdbSheetKey struct {
	base, kind, id, language string
}

type tmdbSheetEntry struct {
	value  any
	readAt time.Time
}

var tmdbSheets = struct {
	sync.Mutex
	entries map[tmdbSheetKey]tmdbSheetEntry
}{entries: map[tmdbSheetKey]tmdbSheetEntry{}}

// tmdbSheet returns the cached value of key, reading it again when it is older
// than tmdbSheetTTL. A failed read falls back to the old value. The values are
// shared between requests: callers must not modify them.
func tmdbSheet[T any](key tmdbSheetKey, read func() (T, error)) (T, error) {
	tmdbSheets.Lock()
	entry, found := tmdbSheets.entries[key]
	tmdbSheets.Unlock()
	cached, valid := entry.value.(T)
	valid = valid && found
	if valid && time.Since(entry.readAt) < tmdbSheetTTL {
		return cached, nil
	}
	value, err := read()
	if err != nil {
		if valid {
			return cached, nil
		}
		return value, err
	}
	tmdbSheets.Lock()
	defer tmdbSheets.Unlock()
	if _, exists := tmdbSheets.entries[key]; !exists && len(tmdbSheets.entries) >= tmdbSheetMaxEntries {
		var oldest tmdbSheetKey
		var oldestAt time.Time
		for candidate, item := range tmdbSheets.entries {
			if oldestAt.IsZero() || item.readAt.Before(oldestAt) {
				oldest, oldestAt = candidate, item.readAt
			}
		}
		delete(tmdbSheets.entries, oldest)
	}
	tmdbSheets.entries[key] = tmdbSheetEntry{value: value, readAt: time.Now()}
	return value, nil
}

// forgetTmdbSheet drops what is remembered of a title, so that a refresh asked
// by the user really reads TMDB again.
func forgetTmdbSheet(kind, id string) {
	id = strings.TrimSpace(id)
	tmdbSheets.Lock()
	defer tmdbSheets.Unlock()
	for key := range tmdbSheets.entries {
		if key.kind == kind && key.id == id {
			delete(tmdbSheets.entries, key)
		}
	}
}

// tmdbReleaseCountry is one country of the TMDB release dates.
type tmdbReleaseCountry struct {
	Country      string `json:"iso_3166_1"`
	ReleaseDates []struct {
		ReleaseDate string `json:"release_date"`
		Type        int    `json:"type"`
	} `json:"release_dates"`
}

// TMDB release types.
const (
	tmdbReleaseTheatrical = 3
	tmdbReleaseDigital    = 4
	tmdbReleasePhysical   = 5
)

// tmdbLocalReleases returns the first day ("YYYY-MM-DD") of every release type
// in country.
func tmdbLocalReleases(results []tmdbReleaseCountry, country string) map[int]string {
	first := map[int]string{}
	for _, result := range results {
		if !strings.EqualFold(result.Country, country) {
			continue
		}
		for _, release := range result.ReleaseDates {
			day := release.ReleaseDate
			if len(day) >= 10 {
				day = day[:10]
			}
			if day == "" {
				continue
			}
			if current, seen := first[release.Type]; !seen || day < current {
				first[release.Type] = day
			}
		}
	}
	return first
}

// TmdbMovieSheet is everything the page of a film shows from TMDB.
type TmdbMovieSheet struct {
	TmdbMovieDetails
	BackdropPath string  `json:"backdrop_path"`
	Tagline      string  `json:"tagline"`
	VoteAverage  float64 `json:"vote_average"`
	Genres       []struct {
		Name string `json:"name"`
	} `json:"genres"`
	Collection *struct {
		Name string `json:"name"`
	} `json:"belongs_to_collection"`
	Credits struct {
		Cast []CastMember `json:"cast"`
		Crew []struct {
			Name string `json:"name"`
			Job  string `json:"job"`
		} `json:"crew"`
	} `json:"credits"`
	Releases struct {
		Results []tmdbReleaseCountry `json:"results"`
	} `json:"release_dates"`
	Videos struct {
		Results []tmdbVideo `json:"results"`
	} `json:"videos"`
	ExternalIDs struct {
		ImdbID string `json:"imdb_id"`
	} `json:"external_ids"`
	Translations tmdbTranslations `json:"translations"`
	// OverviewLanguage is "en" when TMDB has no plot in the requested language
	// and Overview is the English one.
	OverviewLanguage string `json:"-"`
}

// tmdbTranslations are the texts of a title in every language TMDB has.
type tmdbTranslations struct {
	Translations []struct {
		Language string `json:"iso_639_1"`
		Data     struct {
			Overview string `json:"overview"`
		} `json:"data"`
	} `json:"translations"`
}

// englishOverview returns the English plot, or "". TMDB leaves the plot empty
// when nobody translated it, as happens with recent titles.
func (t tmdbTranslations) englishOverview() string {
	for _, item := range t.Translations {
		if text := strings.TrimSpace(item.Data.Overview); text != "" && strings.EqualFold(item.Language, "en") {
			return text
		}
	}
	return ""
}

type tmdbVideo struct {
	Key      string `json:"key"`
	Site     string `json:"site"`
	Type     string `json:"type"`
	Language string `json:"iso_639_1"`
}

// MovieSheet reads the page of a film in one request.
func (t *TmdbClient) MovieSheet(ctx context.Context, tmdbID string) (*TmdbMovieSheet, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, errors.New("invalid TMDB movie id")
	}
	key := tmdbSheetKey{tmdbAPIBaseURL, "movie", strconv.FormatInt(id, 10), t.language}
	return tmdbSheet(key, func() (*TmdbMovieSheet, error) {
		sheet := &TmdbMovieSheet{}
		err := t.getJSON(ctx, fmt.Sprintf("%s/movie/%d", tmdbAPIBaseURL, id), [][2]string{
			{"language", t.language},
			{"append_to_response", "credits,release_dates,videos,external_ids,translations"},
			{"include_video_language", tmdbShortLanguage(t.language) + ",en"},
		}, sheet)
		if err != nil {
			return nil, err
		}
		sheet.Credits.Cast = topCast(sheet.Credits.Cast)
		if sheet.Overview == nil || strings.TrimSpace(*sheet.Overview) == "" {
			if text := sheet.Translations.englishOverview(); text != "" {
				sheet.Overview, sheet.OverviewLanguage = &text, "en"
			}
		}
		// Only the plot is needed: the other languages do not stay in memory.
		sheet.Translations = tmdbTranslations{}
		return sheet, nil
	})
}

func tmdbShortLanguage(language string) string {
	short, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(language)), "-")
	return short
}

// crewNames returns the people with one of the jobs, each once.
func (sheet *TmdbMovieSheet) crewNames(jobs ...string) []string {
	names := []string{}
	for _, person := range sheet.Credits.Crew {
		name := strings.TrimSpace(person.Name)
		if name == "" || !listHasFold(jobs, person.Job) || listHasFold(names, name) {
			continue
		}
		if names = append(names, name); len(names) == tmdbSheetCrewLimit {
			break
		}
	}
	return names
}

func listHasFold(values []string, wanted string) bool {
	for _, value := range values {
		if strings.EqualFold(value, wanted) {
			return true
		}
	}
	return false
}

var youtubeKey = regexp.MustCompile(`^[A-Za-z0-9_-]{6,20}$`)

// trailerURL returns the YouTube trailer, in language when there is one.
func trailerURL(videos []tmdbVideo, language string) string {
	found := ""
	for _, video := range videos {
		if !strings.EqualFold(video.Site, "YouTube") || !strings.EqualFold(video.Type, "Trailer") || !youtubeKey.MatchString(video.Key) {
			continue
		}
		address := "https://www.youtube.com/watch?v=" + video.Key
		if strings.EqualFold(video.Language, language) {
			return address
		}
		if found == "" {
			found = address
		}
	}
	return found
}

// metadata is the sheet as `GET /api/movies/{id}` returns it. The release
// dates are those of country.
func (sheet *TmdbMovieSheet) metadata(language, country string) map[string]any {
	genres := []string{}
	for _, genre := range sheet.Genres {
		if genre.Name != "" {
			genres = append(genres, genre.Name)
		}
	}
	collection := ""
	if sheet.Collection != nil {
		collection = sheet.Collection.Name
	}
	releases := tmdbLocalReleases(sheet.Releases.Results, country)
	return map[string]any{
		"id":             sheet.ID,
		"title":          sheet.Title,
		"original_title": sheet.OriginalTitle,
		"overview":       sheet.Overview,
		// Set only when the plot is not in the requested language.
		"overview_language": sheet.OverviewLanguage,
		"poster_path":       sheet.PosterPath,
		"release_date":      sheet.ReleaseDate,
		"source":            "tmdb",
		"backdrop_path":     sheet.BackdropPath,
		"tagline":           sheet.Tagline,
		"vote":              sheet.VoteAverage,
		"runtime":           sheet.Runtime,
		"genres":            genres,
		"collection":        collection,
		"directors":         sheet.crewNames("Director"),
		"writers":           sheet.crewNames("Screenplay", "Writer"),
		"imdb_id":           sheet.ExternalIDs.ImdbID,
		"trailer_url":       trailerURL(sheet.Videos.Results, tmdbShortLanguage(language)),
		"releases": map[string]any{
			"country":    country,
			"theatrical": releases[tmdbReleaseTheatrical],
			"digital":    releases[tmdbReleaseDigital],
			"physical":   releases[tmdbReleasePhysical],
		},
	}
}
