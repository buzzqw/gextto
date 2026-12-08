package gextto

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The «Importa una lista» page linked from Integrations renders: it used to fall
// into the "not available" branch of the shell and answer with a template error.
func TestListImportPageRenders(t *testing.T) {
	state := newTestAppState(t)
	server := httptest.NewServer(Router(state))
	t.Cleanup(server.Close)
	code, body := v2Request(t, server, http.MethodGet, "/?view=list-import", nil)
	if code != http.StatusOK || strings.Contains(body, "template error") || !strings.Contains(body, `action="/list-import/preview"`) && !strings.Contains(body, `/list-import/preview`) {
		t.Fatalf("list import page: %d %.300s", code, body)
	}
	if !strings.Contains(body, "<title>Gextto · Importa una lista</title>") {
		t.Fatal("the browser tab must name the page, not its internal id")
	}
}
