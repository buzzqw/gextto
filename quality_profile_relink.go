package gextto

// quality_profile_relink.go asks, after a quality profile is edited, whether
// the series and movies that share it should follow. A profile is copied into
// a title when it is chosen (titles do not store its id), so a title "shares"
// a profile when its values are exactly the profile's before the edit: the
// same rule the title page uses to preselect a profile. A title the operator
// customised by hand no longer has those values and is never touched.
//
// The question lives on the server for an hour, keyed by a random token, and
// carries the old values: the answer re-checks every title against them, so a
// title edited between the question and the answer is left alone.

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const profileQuestionTTL = time.Hour

// linkedProfileChange is one edited profile and the titles that had its old
// values when it was saved.
type linkedProfileChange struct {
	Old    QualityProfile
	Name   string
	Series []string
	Movies []linkedMovie
}

type linkedMovie struct {
	ID   int64
	Name string
}

type profileQuestion struct {
	Created time.Time
	Changes []linkedProfileChange
}

var profileQuestions = struct {
	sync.Mutex
	m map[string]profileQuestion
}{m: map[string]profileQuestion{}}

// profileValuesOf is a profile seen as the values it gives a title.
func profileValuesOf(profile QualityProfile) profileTitleValues {
	return profileTitleValues{Quality: profile.Quality, Qualities: profile.Qualities, Audio: profile.Audio,
		Language: profile.Language, Subtitle: profile.Subtitle, Exclude: profile.Exclude,
		DisableUpgrades: profile.DisableUpgrades}
}

// titlesUsingProfileValues lists the series and movies whose values are
// exactly the profile's, read as the title page reads them.
func titlesUsingProfileValues(cfg *Config, library []SeriesConfig, films []MovieConfig, profile QualityProfile) ([]string, []linkedMovie) {
	defaultLanguage := qualityProfileLanguage(cfg, "")
	only := []QualityProfile{profile}
	series := []string{}
	for _, item := range library {
		values := profileTitleValues{Quality: item.Quality, Qualities: item.Qualities,
			Audio:    audioPreferenceDisplay(item.Audio, item.AudioChannels),
			Language: item.Language, Subtitle: item.Subtitle, Exclude: item.Exclude, DisableUpgrades: item.DisableUpgrades}
		if matchingQualityProfile(only, values, defaultLanguage) == profile.ID {
			series = append(series, item.Name)
		}
	}
	movies := []linkedMovie{}
	for _, item := range films {
		values := profileTitleValues{Quality: item.Quality, Qualities: item.Qualities,
			Audio:    audioPreferenceDisplay(item.Audio, item.AudioChannels),
			Language: movieEffectiveLanguage(&item), Subtitle: item.Subtitle, Exclude: item.Exclude, DisableUpgrades: item.DisableUpgrades}
		if matchingQualityProfile(only, values, defaultLanguage) == profile.ID {
			movies = append(movies, linkedMovie{ID: item.ID, Name: item.Name})
		}
	}
	sort.Slice(series, func(i, j int) bool { return strings.ToLower(series[i]) < strings.ToLower(series[j]) })
	sort.Slice(movies, func(i, j int) bool { return strings.ToLower(movies[i].Name) < strings.ToLower(movies[j].Name) })
	return series, movies
}

// linkedProfileChanges compares the profiles before and after a save: for
// every profile whose values changed (a rename alone is not a change), the
// titles that had the old values. Removed and new profiles ask nothing.
func linkedProfileChanges(cfg *Config, previous, saved []QualityProfile) []linkedProfileChange {
	defaultLanguage := qualityProfileLanguage(cfg, "")
	changes := []linkedProfileChange{}
	for _, now := range saved {
		old, ok := qualityProfileExact(previous, now.ID)
		if !ok {
			continue
		}
		if matchingQualityProfile([]QualityProfile{now}, profileValuesOf(old), defaultLanguage) == now.ID {
			continue
		}
		series, movies := titlesUsingProfileValues(cfg, cfg.Series, cfg.Movies, old)
		if len(series) == 0 && len(movies) == 0 {
			continue
		}
		changes = append(changes, linkedProfileChange{Old: old, Name: now.Name, Series: series, Movies: movies})
	}
	return changes
}

// storeProfileQuestion keeps the question for the answer and returns its token.
func storeProfileQuestion(changes []linkedProfileChange) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	profileQuestions.Lock()
	defer profileQuestions.Unlock()
	for key, question := range profileQuestions.m {
		if time.Since(question.Created) > profileQuestionTTL {
			delete(profileQuestions.m, key)
		}
	}
	profileQuestions.m[token] = profileQuestion{Created: time.Now(), Changes: changes}
	return token
}

func loadProfileQuestion(token string) (profileQuestion, bool) {
	profileQuestions.Lock()
	defer profileQuestions.Unlock()
	question, ok := profileQuestions.m[token]
	if !ok || time.Since(question.Created) > profileQuestionTTL {
		return profileQuestion{}, false
	}
	return question, true
}

func dropProfileQuestion(token string) {
	profileQuestions.Lock()
	delete(profileQuestions.m, token)
	profileQuestions.Unlock()
}

// applyLinkedProfileChanges gives the current values of each edited profile to
// the titles that still have its old values, and returns how many changed.
func applyLinkedProfileChanges(cfg *Config, changes []linkedProfileChange) ([]SeriesConfig, []MovieConfig, int, error) {
	series, movies := cfg.Series, cfg.Movies
	current := qualityProfilesFromConfig(cfg)
	total := 0
	for _, change := range changes {
		profile, ok := qualityProfileExact(current, change.Old.ID)
		if !ok {
			continue
		}
		stillSeries, stillMovies := titlesUsingProfileValues(cfg, series, movies, change.Old)
		wanted := map[string]bool{}
		for _, name := range change.Series {
			wanted[strings.ToLower(name)] = true
		}
		edit := LibraryBulkEdit{}
		for _, name := range stillSeries {
			if wanted[strings.ToLower(name)] {
				edit.Series = append(edit.Series, name)
			}
		}
		wantedMovies := map[int64]bool{}
		for _, movie := range change.Movies {
			wantedMovies[movie.ID] = true
		}
		for _, movie := range stillMovies {
			if wantedMovies[movie.ID] {
				edit.Movies = append(edit.Movies, movie.ID)
			}
		}
		if len(edit.Series) == 0 && len(edit.Movies) == 0 {
			continue
		}
		upgrade := profileUpgradeImprove
		if profile.DisableUpgrades {
			upgrade = profileUpgradeFreeze
		}
		qualities := append([]string(nil), profile.Qualities...)
		quality, audio, language, subtitle, exclude := profile.Quality, profile.Audio, profile.Language, profile.Subtitle, profile.Exclude
		edit.Quality, edit.Qualities, edit.Upgrade = &quality, &qualities, &upgrade
		edit.Audio, edit.Language, edit.Subtitle, edit.Exclude = &audio, &language, &subtitle, &exclude
		var changed int
		var err error
		series, movies, changed, err = ApplyLibraryBulkEdit(series, movies, edit)
		if err != nil {
			return nil, nil, 0, err
		}
		total += changed
	}
	return series, movies, total, nil
}

// v2ProfileQuestionView is the question shown after a profile edit.
type v2ProfileQuestionView struct {
	Token   string
	Tab     string
	Changes []v2ProfileQuestionChange
	Error   string
}

type v2ProfileQuestionChange struct {
	Name   string
	Count  string
	Series []string
	Movies []string
}

// V2ProfileQuestion is GET /settings/quality-profiles/linked?token=…: the
// question, rendered into the page's dialog.
func V2ProfileQuestion(w http.ResponseWriter, r *http.Request, s *AppState) {
	question, ok := loadProfileQuestion(strings.TrimSpace(r.FormValue("token")))
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	view := v2ProfileQuestionView{Token: r.FormValue("token"), Tab: uiSettingsCanonicalTab(r.FormValue("tab"))}
	for _, change := range question.Changes {
		item := v2ProfileQuestionChange{Name: change.Name, Series: change.Series}
		for _, movie := range change.Movies {
			item.Movies = append(item.Movies, movie.Name)
		}
		item.Count = v2ProfileTitleCount(s, len(change.Series), len(change.Movies))
		view.Changes = append(view.Changes, item)
	}
	v2Render(w, http.StatusOK, "v2_profile_question", view, s)
}

// v2ProfileTitleCount says "3 serie · 1 film" in the interface language.
func v2ProfileTitleCount(s *AppState, series, movies int) string {
	parts := []string{}
	if series == 1 {
		parts = append(parts, uiText(s, "1 serie"))
	} else if series > 1 {
		parts = append(parts, strings.ReplaceAll(uiText(s, "{n} serie"), "{n}", strconv.Itoa(series)))
	}
	if movies == 1 {
		parts = append(parts, uiText(s, "1 film"))
	} else if movies > 1 {
		parts = append(parts, strings.ReplaceAll(uiText(s, "{n} film"), "{n}", strconv.Itoa(movies)))
	}
	return strings.Join(parts, " · ")
}

// V2ProfileQuestionAnswer is POST /settings/quality-profiles/linked: "apply"
// updates the titles, anything else leaves them as they are.
func V2ProfileQuestionAnswer(w http.ResponseWriter, r *http.Request, s *AppState) {
	token := strings.TrimSpace(r.FormValue("token"))
	tab := r.FormValue("tab")
	if uiSettingsCanonicalTab(tab) == "" {
		tab = "scores"
	}
	question, ok := loadProfileQuestion(token)
	dropProfileQuestion(token)
	if r.FormValue("answer") != "apply" {
		v2SettingsRedirect(w, r, tab)
		return
	}
	if !ok {
		v2SettingsRedirectError(w, r, tab, uiText(s, "La domanda è scaduta: riapri il profilo e salvalo di nuovo."))
		return
	}
	cfg := latestConfig(s)
	series, movies, changed, err := applyLinkedProfileChanges(cfg, question.Changes)
	if err == nil && changed > 0 {
		err = SaveLibrary(cfg.DataDir, series, movies)
	}
	if err != nil {
		v2SettingsRedirectError(w, r, tab, uiText(s, "Salvataggio non riuscito")+": "+err.Error())
		return
	}
	message := strings.ReplaceAll(uiText(s, "Titoli aggiornati con il profilo: {n}"), "{n}", strconv.Itoa(changed))
	v2SettingsRedirectTo(w, r, v2SettingsTarget(tab)+"&flash="+url.QueryEscape(message))
}
