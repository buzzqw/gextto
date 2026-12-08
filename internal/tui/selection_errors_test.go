package tui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A refresh that inserts a torrent above the selected HTTP row keeps the
// selection on that row, not on the position.
func TestRefreshKeepsTheSelectedHTTPRowWhenATorrentIsInserted(t *testing.T) {
	m := NewModel(NewTranslator("it"))
	m.Tab = TabTorrents
	m.SetTorrents([]Torrent{{Hash: "mmmm", Name: "Mike"}})
	m.SetHTTPDownloads([]ComicDownload{{ID: "http-1", Title: "Zulu comic", Status: "downloading"}})
	for index, row := range m.VisibleDownloads() {
		if row.HTTP != nil && row.HTTP.ID == "http-1" {
			m.Selected = index
		}
	}
	if row := m.SelectedDownload(); row.HTTP == nil {
		t.Fatalf("setup: the HTTP row is not selected: %+v", row)
	}
	m.SetTorrents([]Torrent{{Hash: "aaaa", Name: "Alfa"}, {Hash: "bbbb", Name: "Bravo"}, {Hash: "mmmm", Name: "Mike"}})
	if row := m.SelectedDownload(); row.HTTP == nil || row.HTTP.ID != "http-1" {
		t.Fatalf("after the refresh the selection moved to %+v", row)
	}
	// The same when the eD2k list is refreshed.
	m.SetEd2k(nil, nil)
	if row := m.SelectedDownload(); row.HTTP == nil || row.HTTP.ID != "http-1" {
		t.Fatalf("after the eD2k refresh the selection moved to %+v", row)
	}
}

// A failed backup list stays reported even when the endpoints read after it
// answer.
func TestMaintenanceFailureIsNotClearedByAnotherEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/backup/list":
			http.Error(w, "disk unavailable", http.StatusInternalServerError)
		case "/api/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case "/api/db/info":
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	_, failures := fetchMaintenance(context.Background(), NewClient(server.URL), true, nil)
	m := NewModel(NewTranslator("en"))
	for _, failure := range failures {
		m.SetFetchError(failure.Source, failure.Message)
	}
	found := false
	for _, failure := range m.FetchErrors {
		if failure.Source == "backups" && failure.Message != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the backup failure was cleared by a later endpoint: %+v", m.FetchErrors)
	}
	if label := m.Tr.T("errsrc.backups"); label == "errsrc.backups" || label == "" {
		t.Fatalf("the backup source has no label: %q", label)
	}
}
