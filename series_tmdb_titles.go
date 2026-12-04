package gextto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/buzzqw/gextto/internal/logging"
)

// seriesTmdbTitleLimit caps the titles one series takes from TMDB: the useful
// ones are a handful (the localized full title, the English one).
const seriesTmdbTitleLimit = 8

// tmdbAlternativeTitle is one entry of TMDB's alternative titles of a series.
type tmdbAlternativeTitle struct {
	Title   string
	Country string
	Type    string
}

// SeriesOtherTitles returns what TMDB knows a series as besides its name: the
// alternative titles with their country, and the official translated name by
// language (ISO 639-1).
func (t *TmdbClient) SeriesOtherTitles(ctx context.Context, tmdbID string) ([]tmdbAlternativeTitle, map[string]string, error) {
	if t == nil || t.key == nil {
		return nil, nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(tmdbID), 10, 64)
	if err != nil {
		return nil, nil, errors.New("invalid TMDB series id")
	}
	var alternatives struct {
		Results []struct {
			Title   string `json:"title"`
			Country string `json:"iso_3166_1"`
			Type    string `json:"type"`
		} `json:"results"`
	}
	if err := t.getJSON(ctx, fmt.Sprintf("%s/tv/%d/alternative_titles", tmdbAPIBaseURL, id), nil, &alternatives); err != nil {
		return nil, nil, err
	}
	var translations struct {
		Translations []struct {
			Language string `json:"iso_639_1"`
			Data     struct {
				Name string `json:"name"`
			} `json:"data"`
		} `json:"translations"`
	}
	if err := t.getJSON(ctx, fmt.Sprintf("%s/tv/%d/translations", tmdbAPIBaseURL, id), nil, &translations); err != nil {
		return nil, nil, err
	}
	titles := make([]tmdbAlternativeTitle, 0, len(alternatives.Results))
	for _, item := range alternatives.Results {
		titles = append(titles, tmdbAlternativeTitle{Title: item.Title, Country: item.Country, Type: item.Type})
	}
	names := map[string]string{}
	for _, item := range translations.Translations {
		language := strings.ToLower(strings.TrimSpace(item.Language))
		name := strings.TrimSpace(item.Data.Name)
		if language == "" || name == "" {
			continue
		}
		if _, exists := names[language]; !exists {
			names[language] = name
		}
	}
	return titles, names, nil
}

// seriesLanguageCodes maps the language of a series (ita, eng, …) to the
// ISO 639-1 code of TMDB's translations and the country of its alternative
// titles.
func seriesLanguageCodes(language string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "", "ita", "it", "italian":
		return "it", "IT"
	case "eng", "en", "english":
		return "en", "US"
	case "fre", "fra", "fr", "french":
		return "fr", "FR"
	case "ger", "deu", "de", "german":
		return "de", "DE"
	case "spa", "es", "spanish":
		return "es", "ES"
	case "pol", "pl", "polish":
		return "pl", "PL"
	default:
		return "", ""
	}
}

// seriesTmdbTitles chooses, among TMDB's other titles of a series, the ones
// safe to match releases with. TMDB lists everything a series was ever called
// somewhere: acronyms, working titles, a shorter title that is also the name
// of a film, the title of a spin-off. Matching on those would take another
// title's releases, so only two kinds are kept:
//
//   - the official translated name in the series language or in English, when
//     it is not an acronym;
//   - an alternative title of the series language's country, the US or the UK
//     that extends a name the series already has (it contains it, or starts
//     with the same word and is at least as long): «<name> - <subtitle>».
//
// Titles with brackets, outside the Latin script or equal to the name or an
// alias are dropped.
func seriesTmdbTitles(series *SeriesConfig, alternatives []tmdbAlternativeTitle, translations map[string]string) []string {
	if series == nil {
		return nil
	}
	language, country := seriesLanguageCodes(series.Language)
	known := [][]string{titleWords(series.Name)}
	for _, alias := range series.Aliases {
		if words := titleWords(alias); len(words) > 0 {
			known = append(known, words)
		}
	}
	seen := map[string]bool{}
	for _, words := range known {
		seen[strings.Join(words, " ")] = true
	}
	var titles []string
	consider := func(title string, translated bool) {
		title = strings.TrimSpace(title)
		if title == "" || len(titles) >= seriesTmdbTitleLimit || strings.ContainsAny(title, "[]") || !latinTitle(title) {
			return
		}
		words := titleWords(title)
		key := strings.Join(words, " ")
		if len(words) == 0 || seen[key] {
			return
		}
		keep := false
		if translated {
			keep = len(words) >= 2 || (len([]rune(words[0])) >= 5 && strings.ToUpper(title) != title)
		} else {
			for _, name := range known {
				if len(name) == 0 {
					continue
				}
				if (wordsContain(words, name) && len(words) > len(name)) || (words[0] == name[0] && len(words) >= len(name)) {
					keep = true
					break
				}
			}
		}
		if keep {
			seen[key] = true
			titles = append(titles, title)
		}
	}
	for _, code := range []string{language, "en"} {
		if code != "" {
			consider(translations[code], true)
		}
	}
	for _, item := range alternatives {
		code := strings.ToUpper(strings.TrimSpace(item.Country))
		if code == "" || (code != country && code != "US" && code != "GB") {
			continue
		}
		// A working title is provisional and often another production's.
		if strings.EqualFold(strings.TrimSpace(item.Type), "working title") {
			continue
		}
		consider(item.Title, false)
	}
	return titles
}

// titleWords is a title as lowercase words, accents folded: the form the
// title rule compares.
func titleWords(title string) []string {
	return strings.Fields(matchingName(strings.ToLower(title)))
}

// wordsContain reports whether part appears in words as consecutive words.
func wordsContain(words, part []string) bool {
	for start := 0; start+len(part) <= len(words); start++ {
		match := true
		for index := range part {
			if words[start+index] != part[index] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// latinTitle reports whether every letter of title is Latin: a Cyrillic or
// Japanese title of the series does not appear in the release names Gextto
// reads.
func latinTitle(title string) bool {
	for _, character := range title {
		if unicode.IsLetter(character) && !unicode.Is(unicode.Latin, character) {
			return false
		}
	}
	return true
}

// refreshSeriesTmdbTitles reads the other titles of one series from TMDB and
// stores them when they changed. It reports whether they did.
func refreshSeriesTmdbTitles(ctx context.Context, cfg *Config, series *SeriesConfig) (bool, error) {
	if cfg == nil || series == nil || cfg.TmdbAPIKey == nil {
		return false, nil
	}
	tmdbID := strings.TrimSpace(series.TmdbID)
	if tmdbID == "" && series.ExternalIDs != nil {
		tmdbID = strings.TrimSpace(series.ExternalIDs["tmdb"])
	}
	if tmdbID == "" {
		return false, nil
	}
	client := NewTmdbClientWithLanguage(cfg.TmdbAPIKey, cfg.TmdbLanguage())
	if !client.Configured() {
		return false, nil
	}
	alternatives, translations, err := client.SeriesOtherTitles(ctx, tmdbID)
	if err != nil {
		return false, err
	}
	titles := seriesTmdbTitles(series, alternatives, translations)
	if sameStrings(titles, series.TmdbTitles) {
		return false, nil
	}
	if err := SaveSeriesTmdbTitles(cfg.DataDir, series.Name, titles); err != nil {
		return false, err
	}
	added := 0
	for _, title := range titles {
		if !stringInFold(series.TmdbTitles, title) {
			added++
		}
	}
	series.TmdbTitles = titles
	if added > 0 {
		logging.Info(fmt.Sprintf("🏷️ %s: %s from TMDB, used to recognise its releases: %s",
			series.Name, countLabel(int64(added), "other title", "other titles"), strings.Join(titles, ", ")))
	}
	return true, nil
}

// SaveSeriesTmdbTitles stores the TMDB titles of one series. It rewrites only
// that field of that series, reading the stored list inside the write
// transaction: an edit saved meanwhile is not overwritten with an older list.
func SaveSeriesTmdbTitles(dataDir, name string, titles []string) error {
	conn, err := OpenConfigDBWritable(filepath.Join(dataDir, "gextto_config.db"))
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	var raw string
	if err := tx.QueryRow("SELECT value FROM settings WHERE key='_migrated_series'").Scan(&raw); err != nil {
		_ = tx.Rollback()
		return err
	}
	var series []SeriesConfig
	if err := json.Unmarshal([]byte(raw), &series); err != nil {
		_ = tx.Rollback()
		return err
	}
	found := false
	for index := range series {
		if series[index].Name == name {
			series[index].TmdbTitles = titles
			found = true
		}
	}
	if !found {
		_ = tx.Rollback()
		return nil
	}
	encoded, err := json.Marshal(series)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec("UPDATE settings SET value=?1 WHERE key='_migrated_series'", string(encoded)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	TouchConfigGeneration()
	return nil
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func stringInFold(values []string, value string) bool {
	for _, item := range values {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}
