package gextto

import "testing"

const parserTestMagnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"

func TestParseReleaseYearIgnoresNumericTitle(t *testing.T) {
	cases := map[string]int64{
		"Movie.1917.2019.1080p.WEB-DL":           2019,
		"2001.A.Space.Odyssey.1968.1080p.BluRay": 1968,
		"Wonder.Woman.1984.2020.2160p.WEB-DL":    2020,
		"The.Movie.2019.1080p.BluRay.x264-GRP":   2019,
		"1917.2019.REMUX.2160p.UHD.BluRay":       2019,
		"Movie.1080p.BluRay.2015":                2015, // year only after the tags
	}
	for title, want := range cases {
		release := ParseRelease(title, parserTestMagnet, "test")
		if release == nil || release.Year == nil || *release.Year != want {
			t.Errorf("%q: year = %v, want %d", title, release.Year, want)
		}
	}
}

func TestParseReleaseSeasonFormats(t *testing.T) {
	cases := []struct {
		title   string
		kind    string
		series  string
		season  int64
		episode int64
		pack    bool
	}{
		{"Show.Name.S2024E05.1080p", "series", "Show Name", 2024, 5, false},
		{"Show Name - Stagione 2 Episodio 3 ITA", "series", "Show Name", 2, 3, false},
		{"Show.Name.Stagione.2.Puntata.10.720p", "series", "Show Name", 2, 10, false},
		{"Show Name Stagione 3 COMPLETA ITA", "series", "Show Name", 3, 0, true},
		{"Show.Name.2160p.S02E10.HDR.DV.ATMOS", "series", "Show Name", 2, 10, false},
		{"Show.Name.S01E01.1080p", "series", "Show Name", 1, 1, false},
	}
	for _, tc := range cases {
		release := ParseRelease(tc.title, parserTestMagnet, "test")
		if release == nil || release.Kind != tc.kind || release.Series == nil || release.Season == nil || release.Episode == nil {
			t.Errorf("%q: not parsed as a series: %+v", tc.title, release)
			continue
		}
		name := *release.Series
		if name != tc.series {
			t.Errorf("%q: series = %q, want %q", tc.title, name, tc.series)
		}
		if *release.Season != tc.season || *release.Episode != tc.episode || release.IsPack != tc.pack {
			t.Errorf("%q: S%d E%d pack=%v, want S%d E%d pack=%v", tc.title, *release.Season, *release.Episode, release.IsPack, tc.season, tc.episode, tc.pack)
		}
	}
}

// A pack marked "IN CORSO n/m" holds only the first n episodes, not the whole
// season: reading it as complete would invent gaps up to the TMDB count and
// download the pack for nothing.
func TestParseInProgressPackBoundsTheRange(t *testing.T) {
	cases := []struct {
		title     string
		season    int64
		last      int64
		available int64
	}{
		{"Marshals: A Yellowstone Story - Stagione 2 (2026) [IN CORSO 02/18] 1080p H264 ITA ENG EAC3 5.1 MULTISUB", 2, 2, 2},
		{"Dark Matter - Stagione 2 (2026) [IN CORSO 08/10] 1080p H265 ITA ENG EAC3 5.1 Atmos MULTISUB", 2, 8, 8},
		// The forms the Italian sites actually use: the count sits in its own
		// brackets, and the total may be unknown.
		{"VisionQuest - Stagione 1 (2026) [IN CORSO][02/08] 1080p H264 ITA ENG EAC3 SUB ITA ENG", 1, 2, 2},
		{"Slow Horses - Stagione 6 (2026) [IN CORSO] [05/06] 1080p H264 ITA AC3 ENG EAC3 SUB ITA ENG", 6, 5, 5},
		{"Marshals: A Yellowstone Story - Stagione 2 (2026) [IN CORSO][02/??] 1080p H264 ITA ENG EAC3 SUB ITA ENG", 2, 2, 2},
	}
	for _, tc := range cases {
		release := ParseRelease(tc.title, parserTestMagnet, "test")
		if release == nil || release.Kind != "series" || release.Season == nil || *release.Season != tc.season {
			t.Fatalf("%q: not parsed as season %d: %+v", tc.title, tc.season, release)
		}
		if !release.IsPack || len(release.EpisodeRange) != int(tc.last) || release.EpisodeRange[len(release.EpisodeRange)-1] != tc.last {
			t.Fatalf("%q: range %v (pack=%v), want 1..%d", tc.title, release.EpisodeRange, release.IsPack, tc.last)
		}
		if release.InProgressEpisodes != tc.available {
			t.Fatalf("%q: declared episodes = %d, want %d", tc.title, release.InProgressEpisodes, tc.available)
		}
	}
}

func TestParseQualityNoFalsePositives(t *testing.T) {
	if got := ParseQuality("Show.Name.S01E01.1080p.WEBRip.x265.10bit").Audio; got != "unknown" {
		t.Errorf("x265.10bit must not yield audio %q", got)
	}
	if got := ParseQuality("Show.Name.2024.05.12.1080p.WEB").Audio; got != "unknown" {
		t.Errorf("date must not yield audio %q", got)
	}
	if got := ParseQuality("Show.S01E01.1080p.WEB-DL.DD5.1.H264").Audio; got != "ac3" && got != "5.1" {
		t.Errorf("real 5.1 audio lost: %q", got)
	}
	if got := ParseQuality("Capital.S01E01.WEB-DL").Resolution; got != "unknown" {
		t.Errorf("'Capital' must not imply 576p, got %q", got)
	}
	if got := ParseQuality("Show.S01E01.HDR.DV").Resolution; got != "unknown" {
		t.Errorf("HDR must not imply 720p, got %q", got)
	}
	if got := ParseQuality("Show.S01E01.HDTV.x264").Resolution; got != "720p" {
		t.Errorf("HDTV keeps 720p, got %q", got)
	}
	if got := ParseQuality("Show.S01E01.1080p.WEB-DL").Group; got != "unknown" {
		t.Errorf("WEB-DL is not a group, got %q", got)
	}
	if got := ParseQuality("Show.S01E01.1080p.WEB-DL.H264-GRP").Group; got != "grp" {
		t.Errorf("group lost, got %q", got)
	}
}

// A daily release is read as the day of the year. The components are bounded
// before they become int and are compared after the calendar normalises them:
// a title with a month or a day out of range stays a movie.
func TestParseDailyReleaseRefusesImpossibleDates(t *testing.T) {
	for _, title := range []string{
		"Show.Name.2024-13-45.1080p",
		"Show.Name.2024-05-32.1080p",
		"Show.Name.2024-00-10.1080p",
		"Show.Name.2024-05-00.1080p",
	} {
		release := ParseRelease(title, parserTestMagnet, "test")
		if release == nil || release.Kind == "series" {
			t.Errorf("%q must not be read as a series: %+v", title, release)
		}
	}
	release := ParseRelease("Show.Name.2024-05-12.1080p", parserTestMagnet, "test")
	if release == nil || release.Kind != "series" || release.Season == nil || *release.Season != 2024 ||
		release.Episode == nil || *release.Episode != 133 {
		t.Errorf("2024-05-12 must be S2024 day 133: %+v", release)
	}
}

func TestParseEpisodeKeyFourDigitSeason(t *testing.T) {
	key := ParseEpisodeKey("Show.Name.S2024E05.1080p")
	if key == nil || key.Season != 2024 || key.Episode != 5 {
		t.Errorf("unexpected key: %+v", key)
	}
}

// A title word that only starts like a subtitle marker ("Subspaziale", an
// Italian episode title) used to read as "sub" plus glued language chunks and
// swallow the ITA after it: the release looked English-only and was refused.
func TestParseQualityKeepsItalianAfterAWordStartingWithSub(t *testing.T) {
	cases := []struct {
		title    string
		audioITA bool
		subsITA  bool
	}{
		{"Series A S02E09 Subspaziale ITA ENG 1080p AMZN WEB-DL DDP 2.0 H264-GRUPPO", true, false},
		{"Series.A.S01E03.Subito.ITA.1080p.WEB-DL.x264-GRUPPO", true, false},
		{"Movie.2024.Submarine.ITA.ENG.1080p.BluRay.x264-GRUPPO", true, false},
		{"Series.A.S01E01.1080p.WEB-DL.ENG.SubIta.x264-GRUPPO", false, true},
		// Subtitle tags only: the ITA in them is not Italian audio.
		{"Series.A.S01E01.1080p.WEB-DL.ENG.Sub.Eng.Ita.x264-GRUPPO", false, false},
		{"Series.A.S01E01.1080p.WEB-DL.JPN.Subbed.ITA.x264-GRUPPO", false, false},
		{"Series A 2025 S01E04 1080p NF WEB DL iTALiAN SUBBED AAC2 0 H 264-GRUPPO", false, true},
	}
	has := func(values []string, want string) bool {
		for _, value := range values {
			if value == want {
				return true
			}
		}
		return false
	}
	for _, tc := range cases {
		quality := ParseQuality(tc.title)
		if got := has(quality.Languages, "ita"); got != tc.audioITA {
			t.Errorf("%q: Italian audio = %v (languages %v), want %v", tc.title, got, quality.Languages, tc.audioITA)
		}
		if got := has(quality.SubtitleLanguages, "ita"); tc.subsITA && !got {
			t.Errorf("%q: Italian subtitles = %v (subtitles %v), want %v", tc.title, got, quality.SubtitleLanguages, tc.subsITA)
		}
	}
}
