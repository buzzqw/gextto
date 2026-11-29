package gextto

// uiweb_v2_settings_extras_test.go covers the "Testa motori" action: it must
// probe the currently ticked boxes, report every engine with its outcome and
// say that the test does not save anything.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestSourceTestEnginesUsesTheCurrentSelection(t *testing.T) {
	got := sourceTestEngines([]string{"1337x", "", "TPB", "tpb", "retired-engine"})
	want := []string{"1337x", "tpb"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("checked engines = %q, want %q", got, want)
	}
}

func TestV2SourceTestResultShowsOutcomePerEngine(t *testing.T) {
	state := newTestAppState(t)
	recorder := httptest.NewRecorder()
	view := v2SourceTestView{
		Items: []v2SourceTestItem{
			{Name: "tpb", OK: true, Results: 12},
			{Name: "1337x", OK: false, Error: "context deadline exceeded"},
		},
		OKCount: 1,
	}
	v2Render(recorder, http.StatusOK, "v2_source_test_result", view, state)
	body := recorder.Body.String()
	for _, marker := range []string{
		"1 / 2", "tpb", "1337x", "12",
		"context deadline exceeded",
		"Il test non cambia le impostazioni: premi Salva per usare i motori spuntati.",
		`class="htx-status ok"`,
		`class="htx-status err"`,
	} {
		if !strings.Contains(body, marker) {
			t.Fatalf("test result missing %q: %s", marker, body)
		}
	}
}

func TestV2SourceTestSendsTheCheckedEngines(t *testing.T) {
	// No ticked boxes means no probe at all: the answer says so instead of
	// silently testing the engines saved in the config.
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/settings/source-test?q=1080p&kind=engine", nil)
	if code != http.StatusOK {
		t.Fatalf("source test -> %d", code)
	}
	if !strings.Contains(body, "Nessun motore selezionato") {
		t.Fatalf("an empty selection must be reported, got: %s", body)
	}

	// The button lives inside the checkbox form and includes it in the
	// request, so the boxes ticked but not saved travel with the query.
	raw, err := os.ReadFile("uiweb/v2/templates/settings.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `hx-get="/settings/source-test" hx-include="closest form"`) {
		t.Fatalf("the source test button must include the checked values")
	}
}
