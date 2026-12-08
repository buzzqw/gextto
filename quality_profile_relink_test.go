package gextto

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Editing a profile asks whether the titles that share it should follow: the
// question lists the titles that had exactly the old values, a title edited by
// hand is left out, and the answer "apply" gives the listed titles the new
// values while "keep" changes nothing.
func TestQualityProfileEditAsksToUpdateTheTitlesThatShareIt(t *testing.T) {
	for _, answer := range []string{"apply", "keep"} {
		t.Run(answer, func(t *testing.T) {
			state := newTestAppState(t)
			if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey,
				`[{"id":1,"name":"Default","language":"ita"},{"id":11,"name":"HD · ita","qualities":["720p","1080p"],"language":"ita"}]`); err != nil {
				t.Fatal(err)
			}
			series := []SeriesConfig{
				{Name: "Shared Show", Qualities: []string{"720p", "1080p"}, Language: "ita", Enabled: true},
				{Name: "Custom Show", Qualities: []string{"720p", "1080p"}, Language: "ita", Exclude: "spinoff", Enabled: true},
			}
			movies := []MovieConfig{{ID: 7, Name: "Shared Movie", Qualities: []string{"720p", "1080p"}, Language: "ita", Enabled: true}}
			if err := SaveLibrary(state.cfg.DataDir, series, movies); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(Router(state))
			t.Cleanup(server.Close)

			// The profile now accepts 1080p only and excludes a word.
			form := url.Values{"editor": {"quality_profiles"}, "tab": {"scores"},
				"id__0": {"1"}, "name__0": {"Default"}, "language__0": {"ita"},
				"id__1": {"11"}, "name__1": {"HD · ita"}, "qualities__1": {"1080p"}, "language__1": {"ita"}, "exclude__1": {"cam"}}
			target := postEditorSave(t, server, form)
			if !strings.Contains(target, "profile_question=") {
				t.Fatalf("an edited profile shared by titles must ask: %q", target)
			}
			token := strings.SplitN(target, "profile_question=", 2)[1]
			if code, body := v2Request(t, server, http.MethodGet, target, nil); code != http.StatusOK ||
				!strings.Contains(body, "/settings/quality-profiles/linked?token="+token) {
				t.Fatalf("the page must load the question: %d", code)
			}
			code, body := v2Request(t, server, http.MethodGet, "/settings/quality-profiles/linked?token="+token+"&tab=scores", nil)
			if code != http.StatusOK || !strings.Contains(body, `role="alertdialog"`) ||
				!strings.Contains(body, "Shared Show") || !strings.Contains(body, "Shared Movie") || strings.Contains(body, "Custom Show") {
				t.Fatalf("the question must list the sharing titles only: %d %s", code, body)
			}
			if code, body := v2Request(t, server, http.MethodPost, "/settings/quality-profiles/linked",
				url.Values{"token": {token}, "tab": {"scores"}, "answer": {answer}}); code >= 400 {
				t.Fatalf("answer -> %d %s", code, body)
			}
			cfg := latestConfig(state)
			byName := map[string]SeriesConfig{}
			for _, item := range cfg.Series {
				byName[item.Name] = item
			}
			shared, custom, movie := byName["Shared Show"], byName["Custom Show"], cfg.Movies[0]
			if strings.Join(custom.Qualities, ",") != "720p,1080p" || custom.Exclude != "spinoff" {
				t.Fatalf("a title customised by hand was touched: %+v", custom)
			}
			updated := strings.Join(shared.Qualities, ",") == "1080p" && shared.Exclude == "cam" &&
				strings.Join(movie.Qualities, ",") == "1080p" && movie.Exclude == "cam"
			if answer == "apply" && !updated {
				t.Fatalf("the sharing titles did not follow: %+v %+v", shared, movie)
			}
			if answer == "keep" && strings.Join(shared.Qualities, ",") != "720p,1080p" {
				t.Fatalf("keep changed a title: %+v", shared)
			}
			// The question is answered once.
			if _, ok := loadProfileQuestion(token); ok {
				t.Fatal("the answered question is still pending")
			}
		})
	}
}

// A rename alone, or an edit no title shares, saves without asking.
func TestQualityProfileEditWithoutSharingTitlesAsksNothing(t *testing.T) {
	state := newTestAppState(t)
	if err := SaveSetting(state.cfg.DataDir, qualityProfilesKey,
		`[{"id":1,"name":"Default","language":"ita"},{"id":11,"name":"HD · ita","qualities":["720p","1080p"],"language":"ita"}]`); err != nil {
		t.Fatal(err)
	}
	if err := SaveLibrary(state.cfg.DataDir, []SeriesConfig{{Name: "Shared Show", Qualities: []string{"720p", "1080p"}, Language: "ita", Enabled: true}}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	rename := url.Values{"editor": {"quality_profiles"}, "tab": {"scores"},
		"id__0": {"1"}, "name__0": {"Default"}, "language__0": {"ita"},
		"id__1": {"11"}, "name__1": {"HD renamed"}, "qualities__1": {"720p,1080p"}, "language__1": {"ita"}}
	if target := postEditorSave(t, server, rename); strings.Contains(target, "profile_question=") {
		t.Fatalf("a rename must not ask: %q", target)
	}
	unshared := url.Values{"editor": {"quality_profiles"}, "tab": {"scores"},
		"id__0": {"1"}, "name__0": {"Default"}, "language__0": {"eng"},
		"id__1": {"11"}, "name__1": {"HD renamed"}, "qualities__1": {"720p,1080p"}, "language__1": {"ita"}}
	if target := postEditorSave(t, server, unshared); strings.Contains(target, "profile_question=") {
		t.Fatalf("a profile no title shares must not ask: %q", target)
	}
}

func postEditorSave(t *testing.T, server *httptest.Server, form url.Values) string {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/settings/editor-save", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("HX-Request", "true")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode >= 400 {
		t.Fatalf("save -> %d", response.StatusCode)
	}
	return response.Header.Get("HX-Redirect")
}

// A title with the accepted qualities but no legacy expression still matches
// the profile it came from: the release check reads only the list.
func TestMatchingQualityProfileIgnoresTheLegacyExpressionBesideAList(t *testing.T) {
	profile := QualityProfile{ID: 6, Name: "HD", Quality: "720p-1080p", Qualities: []string{"720p", "1080p"}, Language: "ita"}
	title := profileTitleValues{Qualities: []string{"720p", "1080p"}, Language: "ita"}
	if got := matchingQualityProfile([]QualityProfile{profile}, title, "ita"); got != 6 {
		t.Fatalf("matching = %d, want the profile 6", got)
	}
}
