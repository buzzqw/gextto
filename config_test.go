package gextto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/buzzqw/gextto/internal/models"
)

func TestResolveArchivePathAutoDetectsSeriesFolder(t *testing.T) {
	base := filepath.Join(t.TempDir(), "archive-root")
	if err := os.MkdirAll(filepath.Join(base, "Example Show"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := base
	cfg := DefaultConfig()
	cfg.ArchiveRoot = &root

	series := SeriesConfig{Name: "Example Show"}
	got := cfg.ResolveArchivePath(&series)
	want := filepath.Join(base, "Example Show")
	if got == nil || *got != want {
		t.Fatalf("expected %q, got %v", want, got)
	}

	// `archive_path` configurato ha la priorità sull'auto-detect.
	configured := SeriesConfig{Name: "Example Show", ArchivePath: "/custom/path"}
	got = cfg.ResolveArchivePath(&configured)
	if got == nil || *got != "/custom/path" {
		t.Fatalf("expected /custom/path, got %v", got)
	}

	// Nessuna cartella corrispondente: nessun risultato.
	other := SeriesConfig{Name: "Altra Serie"}
	if cfg.ResolveArchivePath(&other) != nil {
		t.Fatal("expected no archive path for unmatched series")
	}
}

func TestPrepareDirsDoesNotCreateTheImportSource(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = filepath.Join(root, "data")
	cfg.StateDir = filepath.Join(cfg.DataDir, "state")
	cfg.DownloadDir = filepath.Join(cfg.DataDir, "downloads")
	temp := filepath.Join(cfg.DataDir, "incomplete")
	cfg.DownloadTempDir = &temp
	trash := filepath.Join(cfg.DataDir, "trash")
	cfg.TrashPath = &trash

	if err := cfg.PrepareDirs(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(cfg.DataDir); err != nil || !info.IsDir() {
		t.Fatal("data dir was not created")
	}
}

func TestNormalizesLanguageCodes(t *testing.T) {
	cases := map[string]string{
		"IT":       "ita",
		"ITA":      "ita",
		"italian":  "ita",
		"English":  "eng",
		"eng":      "eng",
		" custom ": "custom",
	}
	for input, want := range cases {
		if got := normalizeLanguageCode(input); got != want {
			t.Fatalf("normalizeLanguageCode(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestLanguageRequirementsSkipNonRequiredAndParseCSV(t *testing.T) {
	jsonValue := `[{"language":"ita","required":true},{"language":"eng","required":false},{"language":"fra"}]`
	if got, want := parseLanguageRequirements(jsonValue), []string{"ita", "fra"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("json requirements = %v, want %v", got, want)
	}
	if got, want := parseLanguageRequirements("ita, eng"), []string{"ita", "eng"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("csv requirements = %v, want %v", got, want)
	}
	if got, want := parseLanguageRequirements("EN+ita"), []string{"eng", "ita"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plus requirements = %v, want %v", got, want)
	}
	if got := parseLanguageRequirements("   "); len(got) != 0 {
		t.Fatalf("blank requirements = %v, want empty", got)
	}
}

func TestPreservesMovieIDsWhenClientSendsZero(t *testing.T) {
	dir := t.TempDir()
	movie := func(id int64) MovieConfig {
		return MovieConfig{ID: id, Name: "Afterburn", Year: "2025"}
	}
	readID := func() int64 {
		conn, err := OpenConfigDB(filepath.Join(dir, "gextto_config.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var id int64
		if err := conn.QueryRow("SELECT id FROM movies_config WHERE name='Afterburn'").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if err := SaveLibrary(dir, []SeriesConfig{}, []MovieConfig{movie(0)}); err != nil {
		t.Fatal(err)
	}
	assigned := readID()
	if assigned <= 0 {
		t.Fatalf("expected an assigned id, got %d", assigned)
	}
	// Un secondo salvataggio con `id: 0` (come farebbe la UI) non deve
	// riassegnare un id diverso.
	if err := SaveLibrary(dir, []SeriesConfig{}, []MovieConfig{movie(0)}); err != nil {
		t.Fatal(err)
	}
	if got := readID(); got != assigned {
		t.Fatalf("id changed from %d to %d", assigned, got)
	}
	// Un id esplicito valido viene mantenuto.
	if err := SaveLibrary(dir, []SeriesConfig{}, []MovieConfig{movie(12345)}); err != nil {
		t.Fatal(err)
	}
	if got := readID(); got != 12345 {
		t.Fatalf("explicit id not preserved: %d", got)
	}
}

func TestLoadConfigOrdersMoviesAlphabetically(t *testing.T) {
	dir := t.TempDir()
	if err := SaveLibrary(dir, []SeriesConfig{}, []MovieConfig{
		{Name: "Zulu", Year: "2024"},
		{Name: "alpha", Year: "2025"},
		{Name: "Beta", Year: "2023"},
	}); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "gextto.json")
	if err := os.WriteFile(configPath, []byte(`{"data_dir":"`+dir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(cfg.Movies))
	for _, movie := range cfg.Movies {
		got = append(got, movie.Name)
	}
	want := []string{"alpha", "Beta", "Zulu"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("movie order = %v, want %v", got, want)
	}
}

func TestMatchesEnabledSeriesAliasAndRespectsIgnoredSeason(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Series = append(cfg.Series, SeriesConfig{
		Name:           "Grey's Anatomy",
		Aliases:        []string{"Greys Anatomy"},
		Enabled:        true,
		IgnoredSeasons: []int64{14},
	})
	season15 := int64(15)
	if got := cfg.FindSeriesMatch("Greys.Anatomy", &season15); got == nil || got.Name != "Grey's Anatomy" {
		t.Fatalf("expected alias match, got %v", got)
	}
	season14 := int64(14)
	if cfg.FindSeriesMatch("Greys Anatomy", &season14) != nil {
		t.Fatal("ignored season must not match")
	}
}

func TestMatchesOnlyConfiguredSeasonRanges(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Series = append(cfg.Series, SeriesConfig{
		Name:    "Example",
		Seasons: "1,3-4,7+",
		Enabled: true,
	})
	for _, season := range []int64{1, 4, 8} {
		value := season
		if cfg.FindSeriesMatch("Example", &value) == nil {
			t.Fatalf("season %d should match", season)
		}
	}
	season2 := int64(2)
	if cfg.FindSeriesMatch("Example", &season2) != nil {
		t.Fatal("season 2 should not match")
	}
}

func TestPrefersExactSeriesNameBeforeYearSuffixMatching(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Series = append(cfg.Series,
		SeriesConfig{Name: "Scrubs", Enabled: true},
		SeriesConfig{Name: "Scrubs 2026", Enabled: true},
	)
	season := int64(1)
	got := cfg.FindSeriesMatch("Scrubs 2026", &season)
	if got == nil || got.Name != "Scrubs 2026" {
		t.Fatalf("expected exact match Scrubs 2026, got %v", got)
	}
}

// TestSeasonBoundsMatchSeasonAllowed locks the parsed form the series index
// builds to the specification parser seasonAllowed uses: the index must accept
// and reject exactly the same seasons for every accepted grammar, including the
// malformed parts seasonAllowed silently skips.
func TestSeasonBoundsMatchSeasonAllowed(t *testing.T) {
	specifications := []string{
		"", " ", "*", "  *  ",
		"1", " 1 ", "1,3-4,7+", "1, 3 - 4 , 7 +",
		"0-2", "3+", "2-2", "5-3", // an inverted range never matches
		"1-", "-5", "1-2-3", "a+", "abc", "1,,2", ",", "+", "-",
		"7+,1", "1,1", "2026", "010",
	}
	seasons := []int64{-5, -1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 100, 2026}
	for _, specification := range specifications {
		bounds := parseSeasonBounds(specification)
		for _, season := range seasons {
			want := seasonAllowed(specification, season)
			if got := bounds.allows(season); got != want {
				t.Errorf("parseSeasonBounds(%q).allows(%d) = %v, seasonAllowed says %v", specification, season, got, want)
			}
			if got := SeasonAllowedForScan(specification, season); got != want {
				t.Errorf("SeasonAllowedForScan(%q, %d) = %v, want %v", specification, season, got, want)
			}
		}
	}
}

// TestSeriesIndexFollowsSeasonAndEnabledEdits checks the index cache is keyed by
// the fields eligibility depends on: a season specification or the enabled flag
// changed in place must be seen by the next lookup, not only a renamed series.
func TestSeriesIndexFollowsSeasonAndEnabledEdits(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Series = []SeriesConfig{{Name: "Example", Seasons: "1", Enabled: true}}
	seasonThree := int64(3)
	if cfg.FindSeriesMatch("Example", &seasonThree) != nil {
		t.Fatal("season 3 must not match a series limited to season 1")
	}
	cfg.Series[0].Seasons = "1,3"
	if got := cfg.FindSeriesMatch("Example", &seasonThree); got == nil || got.Name != "Example" {
		t.Fatalf("the season range edited in place was not seen: %v", got)
	}
	cfg.Series[0].Enabled = false
	if got := cfg.FindSeriesMatch("Example", &seasonThree); got != nil {
		t.Fatalf("the series disabled in place still matched: %v", got)
	}
	cfg.Series[0].Enabled = true
	cfg.Series[0].IgnoredSeasons = []int64{3}
	if got := cfg.FindSeriesMatch("Example", &seasonThree); got != nil {
		t.Fatalf("the season ignored in place still matched: %v", got)
	}
}

func TestContentFilterExcludesNotRequires(t *testing.T) {
	filters := []string{"[non-latino]"}
	if titleIsContentFiltered("Example S01E01 1080p ITA", filters) {
		t.Fatal("latin title must not be filtered")
	}
	if !titleIsContentFiltered("Пример сериала 1080p", filters) {
		t.Fatal("cyrillic title must be filtered")
	}
	words := []string{"anime"}
	if !titleIsContentFiltered("Some.Anime.S01E01", words) {
		t.Fatal("anime token must be filtered")
	}
	if titleIsContentFiltered("Some.Show.S01E01", words) {
		t.Fatal("unrelated title must not be filtered")
	}
	adult := []string{"[porno]"}
	if !titleIsContentFiltered("Brazzers.Exxtra.22.03.13.MILF", adult) {
		t.Fatal("adult release must be filtered")
	}
	if !titleIsContentFiltered("My.Porn.Movie.2024", adult) {
		t.Fatal("porn word must be filtered")
	}
	if titleIsContentFiltered("Analisi.Di.Un.Film.2024", adult) {
		t.Fatal("analisi must not match anal")
	}
	if titleIsContentFiltered("The.Analyst.2024.1080p", adult) {
		t.Fatal("analyst must not match anal")
	}
}

func TestBlacklistUsesWordBoundaries(t *testing.T) {
	patterns := []string{"ts"}
	if titleIsBlacklisted("Subtitles.ITA.1080p", patterns) {
		t.Fatal("subtitles must not match ts")
	}
	if !titleIsBlacklisted("Movie.TS.1080p", patterns) {
		t.Fatal("ts token must match")
	}
}

func TestMovieLanguageRequirementsJSONIsParsed(t *testing.T) {
	cfg := DefaultConfig()
	movie := MovieConfig{
		Name:                 "Example",
		Quality:              "any",
		Language:             "ita",
		LanguageRequirements: `[{"language": "ita", "required": true}]`,
	}
	italian := models.Quality{Languages: []string{"ita"}, Language: "ita"}
	if !cfg.MovieReleaseAllowed(&movie, &italian) {
		t.Fatal("italian release should be allowed")
	}
	english := models.Quality{Languages: []string{"eng"}, Language: "eng"}
	if cfg.MovieReleaseAllowed(&movie, &english) {
		t.Fatal("english release should be rejected")
	}
}

func TestMovieLanguageRequirementsPlainListIsParsed(t *testing.T) {
	cfg := DefaultConfig()
	movie := MovieConfig{
		Name:     "Example",
		Quality:  "any",
		Language: "ita,eng",
	}
	english := models.Quality{Languages: []string{"eng"}, Language: "eng"}
	if !cfg.MovieReleaseAllowed(&movie, &english) {
		t.Fatal("english release should be allowed")
	}
}

func TestMovieSubtitlesOptionalButRequirementsMandatory(t *testing.T) {
	base := models.Quality{Language: "ita", Languages: []string{"ita"}}

	// "Sottotitoli" è solo una preferenza: una release senza sottotitoli
	// resta valida, ma non riceve il bonus.
	preferred := MovieConfig{
		Name:     "Example",
		Quality:  "any",
		Language: "ita",
		Subtitle: "ita",
	}
	cfg := DefaultConfig()
	if !cfg.MovieReleaseAllowed(&preferred, &base) {
		t.Fatal("preferred subtitles must not block")
	}
	if got := MovieSubtitleBonus(&preferred, &base); got != 0 {
		t.Fatalf("expected 0 bonus, got %d", got)
	}
	withSub := base
	withSub.HasSubtitle = true
	withSub.SubtitleLanguages = []string{"ita"}
	if got := MovieSubtitleBonus(&preferred, &withSub); got != 50 {
		t.Fatalf("expected 50 bonus, got %d", got)
	}

	// "Requisiti sottotitoli" è obbligatorio: senza quei sottotitoli la
	// release viene scartata.
	strict := MovieConfig{
		Name:                 "Example",
		Quality:              "any",
		Language:             "ita",
		SubtitleRequirements: "ita",
	}
	if cfg.MovieReleaseAllowed(&strict, &base) {
		t.Fatal("strict requirements must reject release without subtitles")
	}
	if !cfg.MovieReleaseAllowed(&strict, &withSub) {
		t.Fatal("strict requirements must accept release with subtitles")
	}
}

func TestSeriesSubtitlePreference(t *testing.T) {
	cfg := DefaultConfig()
	series := SeriesConfig{Name: "Example", Seasons: "1+", Quality: "any", Language: "ita", Subtitle: "ita,eng"}
	withoutSubtitles := models.Quality{Language: "ita", Languages: []string{"ita"}}
	if !cfg.SeriesReleaseAllowed(&series, &withoutSubtitles, "Example S01E01") {
		t.Fatal("preferred subtitles must not block a series release")
	}
	if got := SeriesSubtitleBonus(&series, &withoutSubtitles); got != 0 {
		t.Fatalf("expected no subtitle bonus, got %d", got)
	}
	withItalianSubtitles := withoutSubtitles
	withItalianSubtitles.HasSubtitle = true
	withItalianSubtitles.SubtitleLanguages = []string{"ita"}
	if got := SeriesSubtitleBonus(&series, &withItalianSubtitles); got != 50 {
		t.Fatalf("expected Italian subtitle bonus, got %d", got)
	}
}

func TestMovieMatchingRequiresYearAndHonorsExclusions(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Movies = append(cfg.Movies, MovieConfig{
		Name:    "The Batman",
		Year:    "2022",
		Enabled: true,
		Exclude: "animated,extended",
	})
	year2022 := int64(2022)
	if cfg.FindMovieMatch("The.Batman.2022.1080p.WEB-DL", &year2022) == nil {
		t.Fatal("2022 release should match")
	}
	year2025 := int64(2025)
	if cfg.FindMovieMatch("The.Batman.2025.1080p.WEB-DL", &year2025) != nil {
		t.Fatal("2025 release should not match")
	}
	if cfg.FindMovieMatch("The.Batman.2022.Extended.1080p", &year2022) != nil {
		t.Fatal("excluded word must reject the release")
	}
	cfg.Movies = append(cfg.Movies, MovieConfig{Name: "No Year Movie", Enabled: true})
	if cfg.FindMovieMatch("No.Year.Movie.2022", &year2022) != nil {
		t.Fatal("movie without a configured year should not match")
	}
}

func TestManualMovieMatchingToleratesPunctuationAndMissingYear(t *testing.T) {
	cfg := DefaultConfig()
	for _, entry := range [][2]string{
		{"Spider-Man Brand New Day", "2026"},
		{"Minions & Monsters", "2026"},
		{"Highlander", "2027"},
		{"Creation of the Gods Under Heaven", ""},
	} {
		cfg.Movies = append(cfg.Movies, MovieConfig{
			Name:    entry[0],
			Year:    entry[1],
			Enabled: true,
		})
	}
	// Punteggiatura e nomi di una parola: il match manuale ora funziona.
	if cfg.FindMovieMatchManual("Spider-Man.Brand.New.Day.1080p", nil) == nil {
		t.Fatal("punctuated manual match failed")
	}
	if cfg.FindMovieMatchManual("Minions.and.Monsters.2026.1080p", nil) == nil {
		t.Fatal("ampersand manual match failed")
	}
	year2027 := int64(2027)
	if cfg.FindMovieMatchManual("Highlander.2027.1080p", &year2027) == nil {
		t.Fatal("single word manual match failed")
	}
	// Anno del film vuoto: l'accoda manuale accetta, quella automatica no.
	if cfg.FindMovieMatchManual("Creation.of.the.Gods.Under.Heaven.1080p", nil) == nil {
		t.Fatal("missing movie year must be accepted manually")
	}
	if cfg.FindMovieMatch("Creation.of.the.Gods.Under.Heaven.1080p", nil) != nil {
		t.Fatal("missing movie year must be rejected automatically")
	}
	// Anno palesemente diverso: resta il vincolo ±1.
	year2010 := int64(2010)
	if cfg.FindMovieMatchManual("Highlander.2010.1080p", &year2010) != nil {
		t.Fatal("year difference beyond ±1 must be rejected")
	}
}

// A release can satisfy more than one monitored movie when one name is part of
// another: the most specific title wins, so a short name cannot take the
// releases of a longer film. Punctuation must not change the match.
func TestMovieMatchingKeepsTheMostSpecificTitle(t *testing.T) {
	year2026 := int64(2026)
	for _, order := range [][]MovieConfig{
		{
			{Name: "Example Saga", Year: "2026", Enabled: true},
			{Name: "Example Saga Chapter Two", Year: "2026", Enabled: true},
			{Name: "Example Deep", Year: "2026", Enabled: true},
			{Name: "Example Deep  Side Story", Year: "2026", Enabled: true},
		},
		{
			{Name: "Example Deep  Side Story", Year: "2026", Enabled: true},
			{Name: "Example Deep", Year: "2026", Enabled: true},
			{Name: "Example Saga Chapter Two", Year: "2026", Enabled: true},
			{Name: "Example Saga", Year: "2026", Enabled: true},
		},
	} {
		cfg := DefaultConfig()
		cfg.Movies = order
		for _, title := range []string{
			"Example Saga Chapter Two 2026 1080p",
			"Example Saga Chapter Two (2026)",
		} {
			if got := cfg.FindMovieMatchManual(title, &year2026); got == nil || got.Name != "Example Saga Chapter Two" {
				t.Errorf("release %q matched %v, want the longer title", title, got)
			}
		}
		for _, title := range []string{
			"Example Deep Side Story 2026 1080p",
			"Example Deep  Side Story (2026)",
		} {
			if got := cfg.FindMovieMatchManual(title, &year2026); got == nil || got.Name != "Example Deep  Side Story" {
				t.Errorf("release %q matched %v, want the longer title", title, got)
			}
		}
		// The short film still matches its own release.
		if got := cfg.FindMovieMatchManual("Example Saga 2026 1080p", &year2026); got == nil || got.Name != "Example Saga" {
			t.Errorf("short film matched %v, want Example Saga", got)
		}
		if got := cfg.FindMovieMatch("Example Deep 2026 1080p", &year2026); got == nil || got.Name != "Example Deep" {
			t.Errorf("short film matched %v, want Example Deep", got)
		}
	}
}

// The colon is a separator, not part of the title: a release with it matches a
// configured movie without it and the other way round.
func TestMovieMatchingIgnoresTheColon(t *testing.T) {
	year2025 := int64(2025)
	for _, configured := range []string{"Example Film: The Return", "Example Film The Return"} {
		cfg := DefaultConfig()
		cfg.Movies = []MovieConfig{{Name: configured, Year: "2025", Enabled: true}}
		for _, title := range []string{
			"Example Film The Return 2025 1080p WEB-DL",
			"Example Film: The Return (2025) 1080p WEB-DL",
		} {
			if got := cfg.FindMovieMatch(title, &year2025); got == nil || got.Name != configured {
				t.Errorf("configured %q, release %q matched %v", configured, title, got)
			}
		}
	}
}

// A film monitored under its localized title must also match the releases
// published with the alternative titles TMDB provides.
func TestMovieMatchingUsesAlternativeTitles(t *testing.T) {
	year2026 := int64(2026)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{
		Name:          "Apocalipsis Z: Il Nuovo Mondo",
		Year:          "2026",
		OriginalTitle: "Apocalipsis Z: Nuevo Mundo",
		Aliases:       []string{"Apocalypse Z: New World"},
		Enabled:       true,
	}}
	for _, title := range []string{
		"Apocalypse Z - New World (2026) 1080p H264 iTA EnG Spa AC3-MIRCrew",
		"Apocalipsis.Z.Il.Nuovo.Mondo.2026.ENG-ITA.1080p.WEB-DL.DDP.5.1.H.264-ZioRip.mkv",
		"Apocalipsis Z Nuevo Mundo (2026) 1080p",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got == nil {
			t.Errorf("release %q did not match the film", title)
		}
	}
	// An alias is not a wildcard: it only matches a release holding all of its
	// words.
	if got := cfg.FindMovieMatch("Another New World (2026) 1080p", &year2026); got != nil {
		t.Errorf("release without the alias prefix matched %v", got)
	}
}

// An alternative title written in another script must match only releases that
// carry its own words, never the bare number it ends with: an alias such as
// "듄 3" used to reduce to ["3"] and take every 2026 release with a "3" in the
// title for the film.
func TestMovieMatchingNeverMatchesOnNumbersAlone(t *testing.T) {
	year2026 := int64(2026)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{
		Name:    "Dune - Parte tre",
		Year:    "2026",
		Aliases: []string{"Dune 3", "듄 3", "חולית 3", "Дюна: Частина Третя"},
		Enabled: true,
	}}
	// Titles with a stray number that is not the film's own name.
	for _, title := range []string{
		"Camp.Rock.3.2026.iTA-ENG.WEBDL.2160p.HEVC.HDR.x265-CYBER.mkv",
		"Another Film 3 2026 1080p WEB-DL iTA ENG",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got != nil {
			t.Errorf("release %q matched %q on a number alone", title, got.Name)
		}
	}
	// The film's own releases, in Latin and in another script, still match.
	for _, title := range []string{
		"Dune.Parte.tre.2026.iTA-ENG.WEBDL.2160p.HEVC.HDR.x265-CYBER.mkv",
		"Dune 3 2026 2160p WEB-DL HDR ITA",
		"Дюна Частина Третя 2026 2160p",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got == nil || got.Name != "Dune - Parte tre" {
			t.Errorf("release %q matched %v, want the monitored film", title, got)
		}
	}
}

// The film title is compared whole, as Sonarr and Radarr do: the release name
// must open with it. Looking for its words anywhere took a release of another
// film that happened to carry the name of a character, even a whole alias in
// the middle of its name.
func TestMovieMatchingComparesTheWholeTitleAtTheStart(t *testing.T) {
	year2027 := int64(2027)
	year2026 := int64(2026)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{
		Name:          "Example Cat",
		Year:          "2027",
		OriginalTitle: "Example Cat",
		Aliases:       []string{"Nero", "Example Alias"},
		Enabled:       true,
	}}
	// Another film, published a year earlier (inside the ±1 window), whose
	// title carries an alias word or the whole alias, just not at the start.
	for _, title := range []string{
		"Another.Film.Nero.2026.WebDL.1080p.ITA.mkv",
		"Another.Example.Alias.2026.WebDL.1080p.ITA.mkv",
		"Cat.Example.2027.1080p.WEB-DL.ITA.mkv",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got != nil {
			t.Errorf("release %q matched %q without opening with its title", title, got.Name)
		}
	}
	// The film's own releases match, through its name and its aliases, also
	// when an indexer puts a tag before the title.
	for _, title := range []string{
		"Nero.2027.1080p.WEB-DL.ITA.mkv",
		"Example.Cat.2027.1080p.WEB-DL.ITA.mkv",
		"Example.Alias.2027.1080p.WEB-DL.ITA.mkv",
		"[ITA] Example.Cat.2027.1080p.WEB-DL.mkv",
		"ITA.Example.Cat.2027.1080p.WEB-DL.mkv",
	} {
		if got := cfg.FindMovieMatch(title, &year2027); got == nil || got.Name != "Example Cat" {
			t.Errorf("release %q matched %v, want the monitored film", title, got)
		}
	}
}

// The title matched must end there: what follows it is a technical tag or
// stops the name. Without that boundary a film whose article-less title is the
// first word of another film's took that film's releases: "The Beast" (the
// article is dropped, so the title is one word) matched
// "Beast.Race.2026.1080p.ITA-POR-ENG…", a different film, and it was
// downloaded in its place.
func TestMovieMatchingRequiresTheTitleToEndOnAReleaseTag(t *testing.T) {
	year2026 := int64(2026)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{Name: "The Beast", Year: "2026", Enabled: true}}
	// Another film whose name opens with the same word, or a longer name of
	// the same word: none of them is "The Beast".
	for _, title := range []string{
		"Beast.Race.2026.1080p.ITA-POR-ENG.MULTI.WEBRip.x265.AAC-V3SP4EV3R.mkv",
		"Heart.of.the.Beast.2026.1080p.WEB-DL",
		"The.Beast.Within.2026.1080p.WEB-DL",
		"Beast.2.2026.1080p.WEB-DL",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got != nil {
			t.Errorf("release %q matched %q: the title does not end there", title, got.Name)
		}
	}
	// The film's own releases keep matching, whatever tag follows the title.
	for _, title := range []string{
		"The.Beast.2026.1080p.WEB-DL",
		"The Beast (2026) WEB-DL [H.264/1080p]",
		"The Beast 2026 MULTi 1080p WEB H264 SUPPLY",
		"Beast 2026 iTALiAN MD 1080p HDTS x264",
		"THE BEAST (2026) 720p TELESYNC HEVC",
		"The Beast (2026) HQ HDRip - x264 - [Tel Tam Hin]",
		"The.Beast.2026.Extended.1080p.BluRay.x264-GRP",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got == nil || got.Name != "The Beast" {
			t.Errorf("release %q matched %v, want The Beast", title, got)
		}
	}
}

// The labels an indexer adds after the year are not part of the name: the
// release is the film's even when the indexer writes its own words there. A
// release whose *name* goes on after the title is another film.
func TestMovieMatchingIgnoresLabelsAfterTheYear(t *testing.T) {
	year2026 := int64(2026)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{Name: "Coyote vs. Acme", Year: "2026", Enabled: true}}
	for _, title := range []string{
		"Coyote.vs.Acme.(2026).DCPRip.1080p.mkv",
		"Coyote vs. Acme (2026) [PL.AI.720p.WEB-DL.XviD.AC3] [Lektor PL syntezator mowy]",
		"Coyote vs. Acme (2026) TSScreener Latino.mp4",
		"Coyote vs Acme (2026) DCPRip 1080p.mkv",
	} {
		if got := cfg.FindMovieMatch(title, &year2026); got == nil {
			t.Errorf("release %q did not match its own film", title)
		}
	}
	// A sequel is not the film: the name continues after the title.
	if got := cfg.FindMovieMatch("Coyote.vs.Acme.The.Second.(2026).1080p.mkv", &year2026); got != nil {
		t.Errorf("release of a sequel matched %q", got.Name)
	}
}

// A release that spells two titles of the same film one after the other
// ("local title - original title") keeps matching: the words after the title
// are another title of the film, not a continuation of its name.
func TestMovieMatchingAcceptsASecondTitleOfTheSameFilm(t *testing.T) {
	year2014 := int64(2014)
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{
		Name:          "Vita da vampiro",
		OriginalTitle: "What We Do in the Shadows",
		Year:          "2014",
		Enabled:       true,
	}}
	for _, title := range []string{
		"Vita.da.vampiro.What.We.Do.in.the.Shadows.2014.1080p.WEB-DL",
		"Vita da vampiro - What We Do in the Shadows (2014) AC3 5.1 ITA ENG 1080p",
	} {
		if got := cfg.FindMovieMatch(title, &year2014); got == nil {
			t.Errorf("release %q did not match its own film", title)
		}
	}
	// A word that is neither a tag nor another title of the film closes the
	// match: it belongs to the name of another film.
	if got := cfg.FindMovieMatch("Vita.da.vampiro.Racconti.2014.1080p", &year2014); got != nil {
		t.Errorf("release with another film's word matched %q", got.Name)
	}
}

// A film monitored under a localized title must be searched under the names
// that matter: the monitored name, the original title (the original language
// of the film), the title in the language chosen for it and the English one.
// The other localizations stay for the match and the archive, not for a query
// of their own.
func TestMovieIndexerTitlesUseTheChosenLanguageOriginalAndEnglish(t *testing.T) {
	movie := &MovieConfig{
		Name:          "封神第二部：战火西岐",
		OriginalTitle: "封神第二部：战火西岐",
		Language:      "ita",
		Aliases:       []string{"Feng Shen 2", "Criação dos Deuses 2", "Творение богов"},
		TitleTranslations: map[string]string{
			"it": "La Creazione degli Dei II",
			"en": "Creation of the Gods II: Demon Force",
			"pt": "Criação dos Deuses 2",
		},
	}
	got := movieIndexerTitles(movie)
	want := []string{"封神第二部：战火西岐", "La Creazione degli Dei II", "Creation of the Gods II: Demon Force"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("movieIndexerTitles = %q, want %q", got, want)
	}

	// While TMDB's per-language titles were never read, the aliases are the
	// best remaining names (the English one comes first) and the list is
	// capped: an indexer query is a request.
	fallback := &MovieConfig{
		Name:    "Film",
		Aliases: []string{"Alias A", "Alias B", "Alias C", "Alias D", "Alias E"},
	}
	got = movieIndexerTitles(fallback)
	want = []string{"Film", "Alias A", "Alias B", "Alias C", "Alias D"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fallback titles = %q, want %q", got, want)
	}

	// The archive is local and cheap: it searches every known name.
	archive := movieArchiveTitles(movie)
	for _, name := range []string{"封神第二部：战火西岐", "Feng Shen 2", "Criação dos Deuses 2", "Творение богов", "La Creazione degli Dei II", "Creation of the Gods II: Demon Force"} {
		found := false
		for _, title := range archive {
			if title == name {
				found = true
			}
		}
		if !found {
			t.Errorf("archive titles %q do not contain %q", archive, name)
		}
	}
	if got := movieIndexerTitles(nil); got != nil {
		t.Fatalf("a nil movie must return no titles, got %q", got)
	}
}

// The series match receives the name the parser extracted, which keeps the
// colon: it must resolve against a configured name with or without it.
func TestSeriesMatchingIgnoresTheColon(t *testing.T) {
	season := int64(3)
	for _, configured := range []string{"Example Show: The Next Chapter", "Example Show The Next Chapter"} {
		cfg := DefaultConfig()
		cfg.Series = []SeriesConfig{{Name: configured, Seasons: "1+", Enabled: true}}
		for _, name := range []string{"Example Show The Next Chapter", "Example Show: The Next Chapter"} {
			if got := cfg.FindSeriesMatch(name, &season); got == nil || got.Name != configured {
				t.Errorf("configured %q, release name %q matched %v", configured, name, got)
			}
		}
	}
}

func TestProwlarrTMDBIDMatchesMovieWithoutReleaseYear(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Movies = []MovieConfig{{Name: "Example Film", Year: "2026", TmdbID: "987", Enabled: true}}
	release := &models.Release{Title: "Example Film 1080p WEB-DL", Kind: "movie", TmdbID: "987"}
	if got := cfg.FindMovieMatchForRelease(release, false); got == nil || got.Name != "Example Film" {
		t.Fatalf("Prowlarr TMDB release match = %#v", got)
	}
}

func TestQualityRulesSupportRangesAndMultiLanguageRequirements(t *testing.T) {
	quality := models.Quality{
		Resolution: "1080p",
		Language:   "ita",
		Languages:  []string{"ita", "eng"},
	}
	if !QualityAllowed(&quality, "720p-1080p", "ita,eng", "") {
		t.Fatal("720p-1080p should allow 1080p")
	}
	high := quality
	high.Resolution = "2160p"
	if !QualityAllowed(&high, "1080p", "ita", "") {
		t.Fatal("1080p requirement should allow 2160p")
	}
	if QualityAllowed(&high, "720p-1080p", "ita", "") {
		t.Fatal("720p-1080p must reject 2160p")
	}
	other := quality
	other.Language = "deu"
	other.Languages = []string{"deu"}
	if QualityAllowed(&other, "", "ita,eng", "") {
		t.Fatal("unsupported language must be rejected")
	}
	cfg := DefaultConfig()
	movie := MovieConfig{
		Language:             "eng",
		SubtitleRequirements: "ita",
	}
	if !cfg.MovieReleaseAllowed(&movie, &models.Quality{
		Language:          "eng",
		Languages:         []string{"eng"},
		HasSubtitle:       true,
		SubtitleLanguages: []string{"ita"},
	}) {
		t.Fatal("ita subtitles should satisfy the requirement")
	}
	if cfg.MovieReleaseAllowed(&movie, &models.Quality{
		Language:          "eng",
		Languages:         []string{"eng"},
		HasSubtitle:       true,
		SubtitleLanguages: []string{"eng"},
	}) {
		t.Fatal("eng subtitles must not satisfy an ita requirement")
	}
}

func TestQualitySentinelLanguagesAndLowResolutionRequirements(t *testing.T) {
	cfg := DefaultConfig()
	quality := models.Quality{Resolution: "360p", Language: "deu", Languages: []string{"deu"}}
	if parsed := ParseQuality("Example.360p.WEB"); parsed.Resolution != "360p" {
		t.Fatalf("360p release parsed as %q", parsed.Resolution)
	}
	if !QualityAllowed(&quality, "360p", "any", "") {
		t.Fatal("any language must not reject a release")
	}
	if QualityAllowed(&quality, "480p", "any", "") {
		t.Fatal("360p must not satisfy a 480p minimum")
	}
	multi := quality
	multi.Languages = []string{"ita", "eng"}
	multi.Language = "ita"
	if !QualityAllowed(&multi, "", "multi", "") {
		t.Fatal("multi language must require more than one detected audio language")
	}

	movie := MovieConfig{Name: "Example", Quality: "any", Language: "any", Exclude: "cam, ts"}
	if cfg.MovieReleaseAllowedForTitle(&movie, &models.Quality{Language: "eng"}, "Example.2026.WEB") == false {
		t.Fatal("allowed movie release was rejected")
	}
	if cfg.MovieReleaseAllowedForTitle(&movie, &models.Quality{Language: "eng"}, "Example.2026.CAM") {
		t.Fatal("movie exclusion token must reject the release")
	}
}

func TestMovieSubtitleAnyRequirementNeedsSubtitles(t *testing.T) {
	cfg := DefaultConfig()
	movie := MovieConfig{Quality: "any", Language: "any", SubtitleRequirements: "any"}
	without := &models.Quality{Language: "eng"}
	if cfg.MovieReleaseAllowed(&movie, without) {
		t.Fatal("any subtitle requirement must reject a release without subtitles")
	}
	with := &models.Quality{Language: "eng", HasSubtitle: true}
	if !cfg.MovieReleaseAllowed(&movie, with) {
		t.Fatal("any subtitle requirement must accept subtitles")
	}
}

func TestGlobalFiltersRejectBlacklistedAndStaleReleases(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Blacklist = []string{"cam"}
	cfg.ContentFilters = []string{"[non-latino]"}
	cfg.MaxReleaseAgeDays = 7
	release := func(title string, ageDays int64) models.Release {
		year := int64(2026)
		return models.Release{
			Title:        title,
			Magnet:       "magnet:?xt=urn:btih:0123456789012345678901234567890123456789",
			Source:       "test",
			Kind:         "movie",
			EpisodeRange: []int64{},
			Year:         &year,
			Seeders:      -1,
			Peers:        -1,
			DiscoveredAt: time.Now().UTC().AddDate(0, 0, int(-ageDays)),
		}
	}
	clean := release("Movie.1080p.ITA", 1)
	if !cfg.ReleaseAllowed(&clean) {
		t.Fatal("clean release should be allowed")
	}
	blacklisted := release("Movie.1080p.CAM.ITA", 1)
	if cfg.ReleaseAllowed(&blacklisted) {
		t.Fatal("blacklisted release should be rejected")
	}
	cyrillic := release("Фильм.1080p.ITA", 1)
	if cfg.ReleaseAllowed(&cyrillic) {
		t.Fatal("content filtered release should be rejected")
	}
	unrelated := release("Movie.1080p.ENG", 1)
	if !cfg.ReleaseAllowed(&unrelated) {
		t.Fatal("unrelated release should be allowed")
	}
	stale := release("Movie.1080p.ITA", 8)
	if cfg.ReleaseAllowed(&stale) {
		t.Fatal("stale release should be rejected")
	}
}

func TestSourceFiltersBlockOnlyTheirOwnSource(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceFilters = []SourceFilter{{
		Source:   "ExtTo - MIRCrewRS",
		Keywords: []string{"x265"},
		Enabled:  true,
	}}
	release := func(title string, source string) models.Release {
		year := int64(2026)
		return models.Release{
			Title:        title,
			Magnet:       "magnet:?xt=urn:btih:0123456789012345678901234567890123456789",
			Source:       source,
			Kind:         "movie",
			EpisodeRange: []int64{},
			Year:         &year,
			Seeders:      -1,
			Peers:        -1,
			DiscoveredAt: time.Now().UTC(),
		}
	}
	// Blocked: matching source and keyword.
	blocked := release("Film 1080p x265", "ExtTo - MIRCrewRS")
	if cfg.ReleaseAllowed(&blocked) {
		t.Fatal("matching source and keyword should be blocked")
	}
	// Different source: allowed even with the keyword.
	other := release("Film 1080p x265", "jackett")
	if !cfg.ReleaseAllowed(&other) {
		t.Fatal("other source should be allowed")
	}
	// Same source, no keyword: allowed.
	noKeyword := release("Film 1080p h264", "ExtTo - MIRCrewRS")
	if !cfg.ReleaseAllowed(&noKeyword) {
		t.Fatal("same source without keyword should be allowed")
	}
	// Disabled filter never blocks.
	cfg.SourceFilters[0].Enabled = false
	disabled := release("Film 1080p x265", "ExtTo - MIRCrewRS")
	if !cfg.ReleaseAllowed(&disabled) {
		t.Fatal("disabled filter must not block")
	}
}

func TestCommentedFeedLinesStayInTheSettingButAreNotProcessed(t *testing.T) {
	dir := t.TempDir()
	raw, err := json.Marshal([]string{
		"https://example.test/active.xml",
		"# https://example.test/disabled-with-space.xml",
		"#https://example.test/disabled-without-space.xml",
		"   # https://example.test/disabled-indented.xml",
		"https://example.test/second.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfigSetting(dir, "url", string(raw)); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	want := []string{"https://example.test/active.xml", "https://example.test/second.xml"}
	if !reflect.DeepEqual(cfg.FeedURLs, want) {
		t.Fatalf("active feeds = %#v, want %#v", cfg.FeedURLs, want)
	}
	// The editor keeps every stored line, comments included: disabling a feed
	// must not erase it.
	all := feedLinesFromSetting(cfg.Settings["url"])
	if len(all) != 5 || all[1] == "" || !strings.HasPrefix(strings.TrimSpace(all[1]), "#") {
		t.Fatalf("stored feed lines were not preserved: %#v", all)
	}
}

func TestFeedEditorKeepsCommentedLines(t *testing.T) {
	text := "https://example.test/active.xml\n# https://example.test/one.xml\n#https://example.test/two.xml\n\n"
	stored := feedSettingLines(text)
	if len(stored) != 3 {
		t.Fatalf("stored lines = %#v, want 3", stored)
	}
	if !reflect.DeepEqual(activeFeedURLs(stored), []string{"https://example.test/active.xml"}) {
		t.Fatalf("active feeds = %#v", activeFeedURLs(stored))
	}
}

func TestSavesAndReloadsLibraryConfiguration(t *testing.T) {
	dir := t.TempDir()
	series := []SeriesConfig{{Name: "Example", Enabled: true}}
	movies := []MovieConfig{{Name: "Example Movie", Year: "2024", Enabled: true}}
	if err := SaveLibrary(dir, series, movies); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Series) == 0 || cfg.Series[0].Name != "Example" {
		t.Fatalf("series not reloaded: %+v", cfg.Series)
	}
	if len(cfg.Movies) == 0 || cfg.Movies[0].Name != "Example Movie" {
		t.Fatalf("movies not reloaded: %+v", cfg.Movies)
	}
}

// TestStallAlternativeDefaultsAreActive proves the temporary quality tolerance
// is on by default (6 hours, 100 points) and can be tuned or disabled from the
// settings without a code change.
func TestStallAlternativeDefaultsAreActive(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if cfg.StallAlternativeAfterMin != 30 || cfg.StallAlternativeScoreDrop != 100 {
		t.Fatalf("defaults = %d/%d, want 30/100", cfg.StallAlternativeAfterMin, cfg.StallAlternativeScoreDrop)
	}
	if err := saveConfigSetting(dir, "stall_alternative_after_min", "0"); err != nil {
		t.Fatal(err)
	}
	if err := saveConfigSetting(dir, "stall_alternative_score_drop", "50"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if cfg.StallAlternativeAfterMin != 0 || cfg.StallAlternativeScoreDrop != 50 {
		t.Fatalf("overrides = %d/%d, want 0/50", cfg.StallAlternativeAfterMin, cfg.StallAlternativeScoreDrop)
	}
}

func TestSavesAndReloadsMovieStaticMetadata(t *testing.T) {
	dir := t.TempDir()
	movies := []MovieConfig{{
		Name:          "Titolo Italiano",
		Year:          "2024",
		TmdbID:        "12345",
		OriginalTitle: "Original Title",
		Overview:      "Trama del film.",
		PosterPath:    "/poster.jpg",
		Quality:       "1080p",
		Language:      "ita",
		Enabled:       true,
	}}
	if err := SaveLibrary(dir, []SeriesConfig{}, movies); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	movie := cfg.Movies[0]
	if movie.TmdbID != "12345" {
		t.Fatalf("tmdb id = %q", movie.TmdbID)
	}
	if movie.OriginalTitle != "Original Title" {
		t.Fatalf("original title = %q", movie.OriginalTitle)
	}
	if movie.Overview != "Trama del film." {
		t.Fatalf("overview = %q", movie.Overview)
	}
	if movie.PosterPath != "/poster.jpg" {
		t.Fatalf("poster path = %q", movie.PosterPath)
	}
	// I dati di download restano separati e invariati.
	if movie.Quality != "1080p" {
		t.Fatalf("quality = %q", movie.Quality)
	}
	if movie.Language != "ita" {
		t.Fatalf("language = %q", movie.Language)
	}
}

func TestSavesAndReloadsMovieAlternativeTitles(t *testing.T) {
	dir := t.TempDir()
	movies := []MovieConfig{{
		ID:      7,
		Name:    "Titolo Italiano",
		Year:    "2026",
		Aliases: []string{"Apocalypse Z: New World", "  ", "Apocalypse Z: New World"},
		Enabled: true,
	}}
	if err := SaveLibrary(dir, []SeriesConfig{}, movies); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Movies[0].Aliases; !reflect.DeepEqual(got, []string{"Apocalypse Z: New World"}) {
		t.Fatalf("aliases = %#v", got)
	}
	// The targeted save used by the TMDB refresh updates only this film.
	if err := SaveMovieAliases(dir, 7, []string{"Another Title"}); err != nil {
		t.Fatal(err)
	}
	cfg = DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Movies[0].Aliases; !reflect.DeepEqual(got, []string{"Another Title"}) {
		t.Fatalf("aliases after targeted save = %#v", got)
	}
}

// The per-language titles the indexer search uses are stored with the film and
// survive a reload: "not read yet" (empty) and "read, none" (empty map) must
// stay distinguishable too.
func TestSavesAndReloadsMovieTitleTranslations(t *testing.T) {
	dir := t.TempDir()
	movies := []MovieConfig{{
		ID:      7,
		Name:    "封神第二部：战火西岐",
		Year:    "2025",
		Enabled: true,
		TitleTranslations: map[string]string{
			"en": "Creation of the Gods II: Demon Force",
			"it": "La Creazione degli Dei II",
			"pt": "Criação dos Deuses 2",
		},
	}}
	if err := SaveLibrary(dir, []SeriesConfig{}, movies); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	got := cfg.Movies[0].TitleTranslations
	want := map[string]string{"en": "Creation of the Gods II: Demon Force", "it": "La Creazione degli Dei II", "pt": "Criação dos Deuses 2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("title translations = %#v", got)
	}
	// The targeted save used by the TMDB refresh updates only this film.
	if err := SaveMovieTitleTranslations(dir, 7, map[string]string{"en": "English Title"}); err != nil {
		t.Fatal(err)
	}
	cfg = DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	got = cfg.Movies[0].TitleTranslations
	if !reflect.DeepEqual(got, map[string]string{"en": "English Title"}) {
		t.Fatalf("title translations after targeted save = %#v", got)
	}
	// A movie never looked up is nil, one looked up with no titles is empty.
	if err := SaveMovieTitleTranslations(dir, 7, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	cfg = DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Movies[0].TitleTranslations; got == nil || len(got) != 0 {
		t.Fatalf("an empty translation map must stay non-nil, got %#v", got)
	}
}

func TestPersistsActiveSettingWithoutForcingDryRunDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSetting(dir, "active", "yes"); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if !cfg.Active {
		t.Fatal("active setting was not applied")
	}
	if !cfg.DryRun {
		t.Fatal("dry_run default should be preserved")
	}
}

func TestPersistsGlobalFiltersFromJSONOrCSVValues(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSetting(dir, "blacklist", `["cam","ts"]`); err != nil {
		t.Fatal(err)
	}
	if err := SaveSetting(dir, "content_filters", "ita,web-dl"); err != nil {
		t.Fatal(err)
	}
	if err := SaveSetting(dir, "max_release_age_days", "14"); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Blacklist, []string{"cam", "ts"}) {
		t.Fatalf("blacklist = %v", cfg.Blacklist)
	}
	if !reflect.DeepEqual(cfg.ContentFilters, []string{"ita", "web-dl"}) {
		t.Fatalf("content filters = %v", cfg.ContentFilters)
	}
	if cfg.MaxReleaseAgeDays != 14 {
		t.Fatalf("max release age = %d", cfg.MaxReleaseAgeDays)
	}
}

func TestLoadsImportedSeriesAndLegacyExttoFilterKeys(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSetting(dir, "content_filter", "ita"); err != nil {
		t.Fatal(err)
	}
	if err := SaveSetting(dir, "max_age_days", "21"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(filepath.Join(dir, "gextto_series.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS series (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, seasons TEXT DEFAULT '1+', quality TEXT DEFAULT '', language TEXT DEFAULT 'ita', enabled INTEGER DEFAULT 1, archive_path TEXT DEFAULT '', tmdb_id TEXT DEFAULT '', aliases TEXT DEFAULT '')"); err != nil {
		t.Fatal(err)
	}
	for _, column := range [][2]string{
		{"timeframe", "INTEGER DEFAULT 0"},
		{"ignored_seasons", "TEXT DEFAULT '[]'"},
		{"subtitle", "TEXT DEFAULT ''"},
		{"exclude", "TEXT DEFAULT ''"},
	} {
		if err := ensureColumn(db, "series", column[0], column[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO series(name,seasons,quality,language,enabled,archive_path,tmdb_id,aliases,timeframe,ignored_seasons,subtitle,exclude) VALUES ('Imported Show','1-3','1080p','ita',1,'/nas/shows','123','[\"Imported Alias\"]',48,'[2]','yes','cam')"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.ContentFilters, []string{"ita"}) {
		t.Fatalf("content filters = %v", cfg.ContentFilters)
	}
	if cfg.MaxReleaseAgeDays != 21 {
		t.Fatalf("max release age = %d", cfg.MaxReleaseAgeDays)
	}
	if len(cfg.Series) != 1 {
		t.Fatalf("series = %+v", cfg.Series)
	}
	if cfg.Series[0].Timeframe != 48 {
		t.Fatalf("timeframe = %d", cfg.Series[0].Timeframe)
	}
	if !reflect.DeepEqual(cfg.Series[0].IgnoredSeasons, []int64{2}) {
		t.Fatalf("ignored seasons = %v", cfg.Series[0].IgnoredSeasons)
	}
	if cfg.Series[0].Exclude != "cam" {
		t.Fatalf("exclude = %q", cfg.Series[0].Exclude)
	}
}

func TestLegacyQualityRangesStillCoverTheCommonProfiles(t *testing.T) {
	cfg := DefaultConfig()
	quality := func(resolution string) models.Quality {
		return models.Quality{Resolution: resolution}
	}
	// "720p" means 720p and above; "1080p" means 1080p and above.
	if !cfg.MovieReleaseAllowed(&MovieConfig{
		Name:    "Film",
		Year:    "2020",
		Quality: "720p",
		Enabled: true,
	}, &models.Quality{Resolution: "2160p"}) {
		t.Fatal("720p should allow 2160p")
	}
	// "720p-1080p" caps the range.
	ranged := MovieConfig{
		Name:    "Film",
		Year:    "2020",
		Quality: "720p-1080p",
		Enabled: true,
	}
	res1080 := quality("1080p")
	res720 := quality("720p")
	res2160 := quality("2160p")
	res576 := quality("576p")
	if !cfg.MovieReleaseAllowed(&ranged, &res1080) {
		t.Fatal("720p-1080p should allow 1080p")
	}
	if !cfg.MovieReleaseAllowed(&ranged, &res720) {
		t.Fatal("720p-1080p should allow 720p")
	}
	if cfg.MovieReleaseAllowed(&ranged, &res2160) {
		t.Fatal("720p-1080p must reject 2160p")
	}
	if cfg.MovieReleaseAllowed(&ranged, &res576) {
		t.Fatal("720p-1080p must reject 576p")
	}
}

func TestTitlesDefaultToAllowingUpgrades(t *testing.T) {
	series := SeriesConfig{}
	movie := MovieConfig{}
	if series.DisableUpgrades {
		t.Fatal("series must default to upgrades allowed")
	}
	if movie.DisableUpgrades {
		t.Fatal("movie must default to upgrades allowed")
	}
	// The flag round-trips through the JSON config.
	toggled := SeriesConfig{DisableUpgrades: true, Name: "Show"}
	encoded, err := json.Marshal(toggled)
	if err != nil {
		t.Fatal(err)
	}
	var parsed SeriesConfig
	if err := json.Unmarshal(encoded, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.DisableUpgrades {
		t.Fatal("disable_upgrades did not round-trip")
	}
	if parsed.UpgradesAllowed() {
		t.Fatal("upgrades_allowed should be false when disabled")
	}
}

// TestConfigUnmarshalKeepsDefaultsForAbsentKeys locks in the fix for a partial
// gextto.json: unmarshalling `{}` (or a file with only some keys) must not wipe
// data_dir, listen and the other DefaultConfig values.
func TestConfigUnmarshalKeepsDefaultsForAbsentKeys(t *testing.T) {
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte("{}"), &cfg); err != nil {
		t.Fatalf("unmarshal empty object: %v", err)
	}
	if cfg.DataDir == "" {
		t.Fatal("data_dir default was wiped by an empty JSON")
	}
	if cfg.Listen == "" {
		t.Fatal("listen default was wiped by an empty JSON")
	}
	if cfg.EngineListen == "" {
		t.Fatal("engine_listen default was wiped by an empty JSON")
	}
	if cfg.RefreshSecs == 0 {
		t.Fatal("refresh_secs default was wiped by an empty JSON")
	}
	if cfg.DownloadTempDir == nil {
		t.Fatal("libtorrent temp dir default was wiped by an empty JSON")
	}

	// A single key only overrides that key.
	cfg2 := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"data_dir":"/srv/gextto","refresh_secs":42}`), &cfg2); err != nil {
		t.Fatalf("unmarshal partial: %v", err)
	}
	if cfg2.DataDir != "/srv/gextto" {
		t.Fatalf("data_dir = %q, want /srv/gextto", cfg2.DataDir)
	}
	if cfg2.RefreshSecs != 42 {
		t.Fatalf("refresh_secs = %d, want 42", cfg2.RefreshSecs)
	}
	if cfg2.Listen == "" {
		t.Fatal("listen default was wiped by a partial JSON")
	}
}

// TestLoadConfigPartialFileKeepsDefaults exercises the real loader: a
// gextto.json containing only `{}` must behave like the defaults.
func TestLoadConfigPartialFileKeepsDefaults(t *testing.T) {
	// The default data_dir is relative ("data"), and the loader opens the
	// settings database inside it: without this the test creates a data/
	// directory in the checkout — and fails where the tree is read-only.
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "gextto.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.DataDir == "" || cfg.Listen == "" || cfg.EngineListen == "" || cfg.RefreshSecs == 0 {
		t.Fatalf("partial config lost defaults: data_dir=%q listen=%q engine_listen=%q refresh=%d",
			cfg.DataDir, cfg.Listen, cfg.EngineListen, cfg.RefreshSecs)
	}

	customDir := filepath.Join(dir, "custom")
	if err := os.WriteFile(path, []byte(`{"data_dir":"`+customDir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig custom: %v", err)
	}
	if cfg.DataDir != customDir {
		t.Fatalf("data_dir = %q, want %q", cfg.DataDir, customDir)
	}
	if cfg.Listen == "" {
		t.Fatal("listen default was wiped by a partial JSON file")
	}
}

func TestValidatePathSettingRejectsDangerousPaths(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DataDir = "/var/lib/gextto"
	cfg.StateDir = "/var/lib/gextto/state"
	cfg.DownloadDir = "/var/lib/gextto/downloads"

	for _, bad := range []string{"/", "/var", "/var/lib", "/var/lib/gextto", "relative/path"} {
		if err := validatePathSetting("trash_path", bad, &cfg); err == nil {
			t.Fatalf("validatePathSetting accepted unsafe trash_path %q", bad)
		}
	}
	if err := validatePathSetting("trash_path", "/mnt/nas/trash", &cfg); err != nil {
		t.Fatalf("valid trash_path rejected: %v", err)
	}
	if err := validatePathSetting("archive_root", "", &cfg); err != nil {
		t.Fatalf("empty path must be allowed: %v", err)
	}
	if safeTrashRoot(&cfg, "/") {
		t.Fatal("safeTrashRoot accepted the filesystem root")
	}
	if safeTrashRoot(&cfg, "/var/lib/gextto") {
		t.Fatal("safeTrashRoot accepted the data directory")
	}
	if !safeTrashRoot(&cfg, "/var/lib/gextto/trash") {
		t.Fatal("safeTrashRoot rejected the default trash subfolder")
	}
}

func TestTrashRetentionRejectsNegative(t *testing.T) {
	if err := validateBackendSetting("trash_retention_days", "-1"); err == nil {
		t.Fatal("negative trash_retention_days must be rejected")
	}
	for _, value := range []string{"0", "7"} {
		if err := validateBackendSetting("trash_retention_days", value); err != nil {
			t.Fatalf("valid retention %q rejected: %v", value, err)
		}
	}
}

// TestNumericSettingRejectsGarbage pins the write-time check on the settings
// whose reader falls back to the default: a typo must be refused instead of
// silently disabling the rule (an edited score, the seed ratio, a port).
func TestNumericSettingRejectsGarbage(t *testing.T) {
	rejected := []struct{ key, value string }{
		{"score_res_1080p", "abc"},
		{"score_bonus_dv", "1.5"},
		{"upgrade_min_score_diff", "-1"},
		{"stall_alternative_after_min", "soon"},
		{"min_free_space_gb", "-2"},
		{"torrent_seed_ratio", "-5"},
		{"torrent_port_min", "70000"},
		{"torrent_port_max", "0"},
	}
	for _, item := range rejected {
		if err := validateNumericSetting(item.key, item.value); err == nil {
			t.Errorf("%s=%q must be rejected", item.key, item.value)
		}
	}

	accepted := []struct{ key, value string }{
		{"score_res_1080p", "1500"},
		{"score_group_tbk", "125"},
		{"upgrade_min_score_diff", "0"},
		{"min_free_space_gb", "3.5"},
		{"torrent_seed_ratio", "2"},
		{"torrent_port_min", "6881"},
		{"torrent_port_max", "6891"},
		// Empty clears the setting and lets the default apply.
		{"score_res_1080p", ""},
		{"torrent_seed_ratio", ""},
	}
	for _, item := range accepted {
		if err := validateNumericSetting(item.key, item.value); err != nil {
			t.Errorf("%s=%q must be accepted: %v", item.key, item.value, err)
		}
	}
}

// TestPrepareDirsReportOnlyRequiresDataAndState pins the restore case: a
// configuration from another machine names folders that cannot be created
// here. Download, temporary and trash folders become warnings so the daemon
// starts and they can be fixed from the interface; the data folder stays
// required.
func TestPrepareDirsReportOnlyRequiresDataAndState(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "not-a-folder")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = filepath.Join(root, "data")
	cfg.StateDir = filepath.Join(cfg.DataDir, "state")
	cfg.DownloadDir = filepath.Join(blocker, "downloads")
	temp := filepath.Join(blocker, "incomplete")
	cfg.DownloadTempDir = &temp
	trash := filepath.Join(blocker, "trash")
	cfg.TrashPath = &trash
	warnings, err := cfg.PrepareDirsReport()
	if err != nil {
		t.Fatalf("an unavailable download folder must not stop the start: %v", err)
	}
	if len(warnings) != 3 {
		t.Fatalf("warnings = %v, want the download, temporary and trash folders", warnings)
	}
	cfg.DataDir = filepath.Join(blocker, "data")
	if _, err := cfg.PrepareDirsReport(); err == nil {
		t.Fatal("an unavailable data folder must stop the start")
	}
}

func TestAudioAllowedUsesMinimumTierAndChannels(t *testing.T) {
	cases := []struct {
		name     string
		quality  models.Quality
		minAudio string
		minChans string
		want     bool
	}{
		{"any accepts unknown", models.Quality{}, "", "", true},
		{"lossless accepts truehd", models.Quality{Audio: "truehd"}, "lossless", "", true},
		{"lossless accepts dts-hd", models.Quality{Audio: "dts-hd"}, "lossless", "", true},
		{"lossless rejects hra", models.Quality{Audio: "dts-hd-hra"}, "lossless", "", false},
		{"lossless rejects ddp", models.Quality{Audio: "ddp"}, "lossless", "", false},
		{"high accepts dts", models.Quality{Audio: "dts"}, "high", "", true},
		{"high accepts ddp", models.Quality{Audio: "ddp"}, "high", "", true},
		{"high rejects ac3", models.Quality{Audio: "ac3"}, "high", "", false},
		{"standard accepts ac3", models.Quality{Audio: "ac3"}, "standard", "", true},
		{"standard rejects aac", models.Quality{Audio: "aac"}, "standard", "", false},
		{"channels 5.1 accepts 5.1", models.Quality{Audio: "ac3", AudioChannels: "5.1"}, "", "5.1", true},
		{"channels 5.1 accepts 7.1", models.Quality{Audio: "ac3", AudioChannels: "7.1"}, "", "5.1", true},
		{"channels 7.1 rejects 5.1", models.Quality{Audio: "ac3", AudioChannels: "5.1"}, "", "7.1", false},
		{"channels 7.1 rejects unknown", models.Quality{Audio: "ac3"}, "", "7.1", false},
		{"lossless 7.1 accepts truehd 7.1", models.Quality{Audio: "truehd", AudioChannels: "7.1"}, "lossless-7.1", "", true},
		{"lossless 7.1 rejects truehd 5.1", models.Quality{Audio: "truehd", AudioChannels: "5.1"}, "lossless-7.1", "", false},
		{"high 5.1 accepts dts 5.1", models.Quality{Audio: "dts", AudioChannels: "5.1"}, "high-5.1", "", true},
		{"standard 5.1 accepts ac3 5.1", models.Quality{Audio: "ac3", AudioChannels: "5.1"}, "standard-5.1", "", true},
		{"compressed 5.1 rejects aac 2.0", models.Quality{Audio: "aac", AudioChannels: "2.0"}, "compressed-5.1", "", false},
		{"legacy channels still apply", models.Quality{Audio: "truehd", AudioChannels: "7.1"}, "lossless", "7.1", true},
	}
	for _, tc := range cases {
		if got := AudioAllowed(&tc.quality, tc.minAudio, tc.minChans); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAudioPreferenceDisplayCombinesLegacyFields(t *testing.T) {
	cases := []struct{ audio, channels, want string }{
		{"lossless", "5.1", "lossless-5.1"},
		{"high", "7.1", "high-7.1"},
		{"standard-5.1", "7.1", "standard-5.1"},
		{"", "", ""},
	}
	for _, tc := range cases {
		if got := audioPreferenceDisplay(tc.audio, tc.channels); got != tc.want {
			t.Errorf("display(%q,%q) = %q, want %q", tc.audio, tc.channels, got, tc.want)
		}
	}
}

func TestSavesAudioPreferencesForSeriesAndMovies(t *testing.T) {
	dir := t.TempDir()
	if err := SaveLibrary(dir,
		[]SeriesConfig{{Name: "Show", Quality: "1080p", Audio: "lossless", AudioChannels: "5.1", Enabled: true}},
		[]MovieConfig{{Name: "Film", Year: "2024", Audio: "high", AudioChannels: "7.1", Enabled: true}},
	); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Series) != 1 || cfg.Series[0].Audio != "lossless-5.1" {
		t.Fatalf("series audio = %#v", cfg.Series)
	}
	if len(cfg.Movies) != 1 || cfg.Movies[0].Audio != "high-7.1" {
		t.Fatalf("movie audio = %#v", cfg.Movies)
	}
}

func TestOldLibraryRowsDefaultToAnyAudio(t *testing.T) {
	dir := t.TempDir()
	if err := SaveLibrary(dir, []SeriesConfig{{Name: "Old Show", Enabled: true}}, []MovieConfig{{Name: "Old Film", Year: "1999", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if cfg.Series[0].Audio != "" || cfg.Series[0].AudioChannels != "" {
		t.Fatalf("old series audio = %#v", cfg.Series[0])
	}
	if cfg.Movies[0].Audio != "" || cfg.Movies[0].AudioChannels != "" {
		t.Fatalf("old movie audio = %#v", cfg.Movies[0])
	}
}

func TestMigratesOldAudioScoreDefaults(t *testing.T) {
	dir := t.TempDir()
	for key, value := range map[string]string{
		"score_audio_dts-hd": "120",
		"score_audio_dts":    "100",
		"score_audio_ddp":    "80",
		"score_audio_aac":    "30",
		"score_audio_truehd": "999", // user override: must survive
	} {
		if err := SaveSetting(dir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"score_audio_dts-hd": "150",
		"score_audio_dts":    "90",
		"score_audio_ddp":    "90",
		"score_audio_aac":    "40",
		"score_audio_truehd": "999",
	}
	for key, value := range want {
		if got := cfg.Settings[key]; got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	if cfg.Settings["_audio_score_groups_v1"] != "1" {
		t.Fatal("audio score migration marker missing")
	}
}

func TestMigratesMixedCaseScoreGroupKeys(t *testing.T) {
	dir := t.TempDir()
	for key, value := range map[string]string{
		"score_group_Me7alh":  "30",
		"score_group_NAHOM":   "10", // the lower-case spelling below wins
		"score_group_nahom":   "50",
		"score_group_mircrew": "30",
	} {
		if err := SaveSetting(dir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"score_group_me7alh": "30", "score_group_nahom": "50", "score_group_mircrew": "30"}
	for key, value := range want {
		if got := cfg.Settings[key]; got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	for _, key := range []string{"score_group_Me7alh", "score_group_NAHOM"} {
		if _, ok := cfg.Settings[key]; ok {
			t.Errorf("%s still present after the migration", key)
		}
	}
	// The bonus now reaches a release of that group.
	quality := ParseQuality("Show.S01E01.1080p.WEB-DL.H264-Me7alh")
	plain := ParseQuality("Show.S01E01.1080p.WEB-DL.H264-NOGRP")
	if got := cfg.QualityScore(&quality) - cfg.QualityScore(&plain); got != 30 {
		t.Fatalf("group bonus = %d, want 30", got)
	}
	// And it survives a reload from the database.
	again := DefaultConfig()
	again.DataDir = dir
	if err := again.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if again.Settings["score_group_me7alh"] != "30" || again.Settings["score_group_Me7alh"] != "" {
		t.Fatalf("migration not persisted: %v", again.Settings)
	}
}

func TestScoreWeightsFingerprintIncludesScorerVersion(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Settings = map[string]string{"score_res_1080p": "1000"}
	first := cfg.ScoreWeightsFingerprint()
	if first != cfg.ScoreWeightsFingerprint() {
		t.Fatal("fingerprint is not stable")
	}
	// The fingerprint of no setting at all still depends on the scorer: a
	// fresh install with only default weights must rescore after a scorer
	// change too.
	empty := DefaultConfig()
	empty.Settings = map[string]string{}
	if empty.ScoreWeightsFingerprint() == hex.EncodeToString(sha256.New().Sum(nil)) {
		t.Fatal("the scorer version is not part of the fingerprint")
	}
}

func TestCleanupMovieRequirementsFoldsIntoLanguageAndSubtitle(t *testing.T) {
	dir := t.TempDir()
	movies := []MovieConfig{
		{ID: 1, Name: "Same", Language: "ita", LanguageRequirements: `[{"language":"ita","required":true}]`, Enabled: true},
		{ID: 2, Name: "Chinese", Language: "any", LanguageRequirements: `[{"language":"chi","required":true}]`, Subtitle: "eng", SubtitleRequirements: "eng", Enabled: true},
		{ID: 3, Name: "OnlyRequired", Language: "ita", SubtitleRequirements: "eng", Enabled: true},
	}
	if err := SaveLibrary(dir, nil, movies); err != nil {
		t.Fatal(err)
	}
	if err := CleanupMovieRequirements(dir); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	byName := map[string]MovieConfig{}
	for _, movie := range cfg.Movies {
		byName[movie.Name] = movie
	}
	if m := byName["Same"]; m.Language != "ita" || m.LanguageRequirements != "" {
		t.Fatalf("Same = %+v", m)
	}
	// The requirement decided alone: it becomes the language.
	if m := byName["Chinese"]; m.Language != "chi" || m.LanguageRequirements != "" || m.Subtitle != "eng" || m.SubtitleRequirements == "" {
		t.Fatalf("Chinese = %+v", m)
	}
	// A subtitle requirement without a preferred language gives it one.
	if m := byName["OnlyRequired"]; m.Subtitle != "eng" || m.SubtitleRequirements == "" {
		t.Fatalf("OnlyRequired = %+v", m)
	}
	// Running it again changes nothing.
	if err := CleanupMovieRequirements(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMovieUpdateSubtitleRequiredSwitch(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveLibrary(state.cfg.DataDir, nil, []MovieConfig{{ID: 5, Name: "Film", Language: "eng", Subtitle: "eng", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	post := func(required string) MovieConfig {
		form := url.Values{"view": {"movies"}, "path": {"/api/movies/5"}, "name": {"Film"}, "language": {"eng"}, "subtitle": {"eng"},
			"subtitle_required": {required}, "_v2_kind_subtitle_required": {"select"}}
		if code, body := v2Request(t, server, http.MethodPost, "/section/form", form); code >= 400 {
			t.Fatalf("save -> %d %s", code, body)
		}
		for _, movie := range latestConfig(state).Movies {
			if movie.ID == 5 {
				return movie
			}
		}
		t.Fatal("movie lost")
		return MovieConfig{}
	}
	if m := post("true"); m.SubtitleRequirements == "" {
		t.Fatalf("Sì must make the subtitles required: %+v", m)
	}
	if m := post("false"); m.SubtitleRequirements != "" {
		t.Fatalf("No must leave the subtitles as a preference: %+v", m)
	}
}

func TestMovieRenameTemplateIsLoadedAndDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSetting(dir, "rename_format", "custom"); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = dir
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if cfg.RenameMovieTemplate != defaultRenameMovieTemplateValue {
		t.Fatalf("no saved movie template: %q", cfg.RenameMovieTemplate)
	}
	if err := SaveSetting(dir, "rename_movie_template", "{Titolo} [{HDR}]"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if cfg.RenameMovieTemplate != "{Titolo} [{HDR}]" {
		t.Fatalf("saved movie template: %q", cfg.RenameMovieTemplate)
	}
	// An emptied field is not an empty name: the default applies again.
	if err := SaveSetting(dir, "rename_movie_template", ""); err != nil {
		t.Fatal(err)
	}
	fresh := DefaultConfig()
	fresh.DataDir = dir
	if err := fresh.loadConfigDB(); err != nil {
		t.Fatal(err)
	}
	if fresh.RenameMovieTemplate != defaultRenameMovieTemplateValue {
		t.Fatalf("emptied movie template: %q", fresh.RenameMovieTemplate)
	}
}

// A link that points at an indexer manager the operator switched off is not
// worth a request: Jackett answers "this indexer is not configured" for the
// downloads it still holds. The archive keeps those listings for its whole
// retention, so the check is what stops a cycle from asking a disabled source
// again and again.
func TestTorrentLinkFromDisabledIndexer(t *testing.T) {
	cfg := &Config{Indexers: []IndexerConfig{
		{Name: "jackett", URL: "http://192.168.1.161:9117", Enabled: false},
		{Name: "prowlarr", URL: "http://192.168.1.161:9696/", Enabled: false},
		{Name: "indexarr", URL: "http://192.168.1.161:8788", Enabled: true},
	}}
	cases := map[string]bool{
		"http://192.168.1.161:9117/dl/torrentgalaxyclone/?jackett_api=1&path=x": true,
		"http://192.168.1.161:9696/1/download?apikey=x":                         true,
		"http://192.168.1.161:8788/dl/590515.torrent?apikey=x":                  false,
		"https://rss24h.torrentleech.org/rss/download/241864488/a4ae63ba":       false,
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567":          false,
		"not a url": false,
	}
	for link, want := range cases {
		if got := cfg.TorrentLinkFromDisabledIndexer(link); got != want {
			t.Errorf("TorrentLinkFromDisabledIndexer(%q) = %v, want %v", link, got, want)
		}
	}
	if (&Config{}).TorrentLinkFromDisabledIndexer("http://192.168.1.161:9117/dl/1.torrent") {
		t.Error("an empty configuration reported a disabled indexer")
	}
	var nilConfig *Config
	if nilConfig.TorrentLinkFromDisabledIndexer("http://192.168.1.161:9117/dl/1.torrent") {
		t.Error("a nil configuration reported a disabled indexer")
	}
}

// A feed removed from Sources (or commented out) leaves its listings in the
// archive, but their `.torrent` links must stop being tried: the feed line
// stored with the row is what tells them apart, because the source label is
// shared by several feeds.
func TestTorrentLinkFromRemovedFeed(t *testing.T) {
	active := "https://extto.org/browse/?filter=u=Paso77"
	removed := "https://extto.org/browse/?filter=u=LittleMouse"
	cfg := &Config{FeedURLs: []string{active, "  https://rss.knaben.org/ita  "}}
	if cfg.TorrentLinkFromRemovedFeed(active) {
		t.Error("an active feed was reported as removed")
	}
	if !cfg.TorrentLinkFromRemovedFeed(removed) {
		t.Error("a removed feed was not reported")
	}
	if cfg.TorrentLinkFromRemovedFeed("https://rss.knaben.org/ita") {
		t.Error("a feed line with surrounding spaces in the configuration was not recognised")
	}
	if cfg.TorrentLinkFromRemovedFeed("") {
		t.Error("a row archived before the feed line was stored must keep today's behaviour")
	}
	if (&Config{FeedURLs: []string{active}}).ArchiveTorrentLinkUnavailable("https://rss.example.org/x.torrent", removed) == false {
		t.Error("a link from a removed feed should be unavailable")
	}
	if (&Config{}).ArchiveTorrentLinkUnavailable("https://rss24h.torrentleech.org/rss/download/1/a", "") {
		t.Error("a link without a feed must stay usable")
	}
	var nilConfig *Config
	if nilConfig.TorrentLinkFromRemovedFeed(active) {
		t.Error("a nil configuration reported a removed feed")
	}
}

// TestRetiredWebEnginesAreDroppedFromTheSavedList keeps a name whose service was
// retired out of the loaded configuration: it can never run, and left in place
// it showed up in the health page and in every count of the enabled engines.
// Torrentz2 and BitSearch were retired in November 2026.
func TestRetiredWebEnginesAreDroppedFromTheSavedList(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  []string
	}{
		{"json", `["bitsearch","tpb","torrentz2","nope","limetorrents"]`, []string{"tpb", "limetorrents"}},
		{"plain list", "tpb, bitsearch ,torrentz2", []string{"tpb"}},
		{"empty", `[]`, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := saveConfigSetting(dir, "websearch_engines", tc.value); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultConfig()
			cfg.DataDir = dir
			if err := cfg.loadConfigDB(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.WebsearchEngines, tc.want) {
				t.Fatalf("engines = %#v, want %#v", cfg.WebsearchEngines, tc.want)
			}
		})
	}
}

// `[musica]` takes out music releases, never a film or an episode whose name
// lists its audio track.
func TestMusicContentFilter(t *testing.T) {
	filters := []string{"[musica]"}
	music := []string{
		"Artist - Album (2020) [FLAC 24bit]",
		"Artist.Name-Greatest.Hits-2019-MP3-320kbps",
		"Some Band Discography 1990-2010",
		"Artist - Live Concert WAV",
	}
	for _, title := range music {
		if !titleIsContentFiltered(title, filters) {
			t.Errorf("%q is music and should be filtered", title)
		}
	}
	video := []string{
		"Example.Movie.1999.1080p.BluRay.FLAC.2.0.x264-GROUP",
		"Series.A.S01E02.WEB-DL.AAC.ITA.mkv",
		"Example Movie 2001 DVDRip MP3 ITA",
		"Series A 1x05 ITA MP3",
	}
	for _, title := range video {
		if titleIsContentFiltered(title, filters) {
			t.Errorf("%q is a video and must not be filtered as music", title)
		}
	}
}
