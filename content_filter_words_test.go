package gextto

import (
	"strings"
	"testing"
)

// The word-based content filters answer exactly as the regular expressions
// they replace on the hot path.
func TestContentFilterWordsMatchTheRegularExpressions(t *testing.T) {
	titles := []string{
		"Some.Band.Discography.1990-2020.FLAC",
		"Artist - Album (2019) [MP3 320 kbps]",
		"Artist - Album 2019 24bit 96kHz",
		"Artist - Album 2019 16 bits",
		"Movie.2019.1080p.BluRay.FLAC.5.1.x264-GRP",
		"Series.S01E02.WEB-DL.AAC",
		"Series 1x02 hdtv mp3",
		"Clip.XXX.720p",
		"Documentary.About.Pornography.History.2020",
		"Hardcore.Henry.2015.1080p",
		"An Erotica Story",
		"Pornò Antico",
		"Some_Title_onlyfans_pack",
		"Classic.10bit.HEVC.Movie",
		"mp3320kbps",
		"",
	}
	for _, title := range titles {
		normalized := strings.ToLower(titleIsContentFilteredReplacer.Replace(title))
		wantMusic := musicFilterRe.MatchString(normalized) && !musicFilterVideoRe.MatchString(normalized)
		if got := isMusicRelease(normalized); got != wantMusic {
			t.Errorf("%q: music = %v, the regular expression says %v", title, got, wantMusic)
		}
		if got, want := isAdultRelease(normalized), adultFilterRe.MatchString(normalized); got != want {
			t.Errorf("%q: adult = %v, the regular expression says %v", title, got, want)
		}
	}
}
