package gextto

// uiweb_v2.go implements the "v2" user interface: a server-rendered (SSR)
// interface driven by HTMX instead of the removed legacy browser bundle.
//
// It is the official server-rendered interface:
//
//   - the shell lives at / and every fragment/action route is registered at
//     the root by registerV2Routes(s, mux); the legacy /v2 prefix permanent-
//     redirects to the same path without it;
//   - templates and static files are embedded from uiweb/v2;
//   - it reuses the existing Go view-models (uiDashboardDataFrom,
//     uiTorrentsDataFrom, uiSettingsPageFrom, ...) and the shared CSS, so the
//     data and the look come from the same source as the classic UI;
//   - the JSON APIs are untouched (the TUI and external clients keep working).
//
// The v2 handlers are the official UI at "/"; the /v2 prefix is kept only as a
// permanent redirect for compatibility.
//
// Unknown views answer with v2_unavailable instead of pretending the feature
// exists.

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"html/template"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/display"
	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/messages"
	"github.com/buzzqw/gextto/internal/models"
)

//go:embed uiweb/v2/templates/*.html
var v2TemplatesFS embed.FS

//go:embed uiweb/v2/static/*
var v2StaticFS embed.FS

// v2TemplateFuncMap is the helper set every parsed template set carries. The
// `tr` function is added per language by v2TemplatesFor.
// v2NavIcons gives every navigation entry a symbol of the SVG sprite: the phone
// bar draws them instead of emoji, which change shape with the system font.
var v2NavIcons = map[string]string{
	"dashboard":    "i-list",
	"downloads":    "i-dl",
	"series":       "i-tv",
	"movies":       "i-film",
	"search":       "i-search",
	"archive":      "i-inbox",
	"comics":       "i-file",
	"ed2k":         "i-signal",
	"import":       "i-inbox",
	"settings":     "i-tools",
	"health":       "i-activity",
	"logs":         "i-log",
	"gaps":         "i-warn",
	"integrations": "i-rss",
	"maintenance":  "i-tools",
	"blocklist":    "i-xc",
	"manual":       "i-file",
	"changelog":    "i-edit",
	"license":      "i-file",
	"setup":        "i-plus",
}

func v2NavIcon(id string) string {
	if icon, ok := v2NavIcons[id]; ok {
		return icon
	}
	return "i-dots"
}

// v2Icon renders one symbol of /static/icons.svg. The name comes from the
// template or from v2NavIcons, never from the request, so the markup is safe.
func v2Icon(name string) template.HTML {
	return template.HTML(`<svg class="icon" aria-hidden="true" focusable="false"><use href="/static/icons.svg#` + name + `"/></svg>`)
}

func v2TemplateFuncMap() template.FuncMap {
	return template.FuncMap{
		"icon":        v2Icon,
		"bytes":       logging.HumanBytesI64,
		"bytesU":      func(value uint64) string { return logging.HumanBytesI64(saturatingInt64(value)) },
		"rate":        func(value uint64) string { return logging.HumanRate(saturatingInt64(value)) },
		"rateI":       logging.HumanRate,
		"arrow":       v2SortArrow,
		"sourceLabel": uiSourceLabel,
		"httpState":   v2HTTPStateLabel,
		"reasonLabel": v2ReasonLabel,
		"reasonIcon":  v2ReasonIcon,
		"ternary": func(cond bool, whenTrue, whenFalse string) string {
			if cond {
				return whenTrue
			}
			return whenFalse
		},
		"addOne": func(value int) int { return value + 1 },
		// quickThemes are the four hand-tuned themes offered in the "Aspetto"
		// menu; the full picker adds the palettes and the saved ones.
		"quickThemes": func() []v2Theme { return v2BuiltinThemes },
		"kib": func(value int64) int64 {
			if value < 0 {
				return value
			}
			return value / 1024
		},
		"dict":    v2Dict,
		"join":    strings.Join,
		"kibRate": v2KibRate,
		// badgeLimits and minutesLeft print the badge values with no words to
		// translate: "↓ 1 MB/s ↑ ∞" and " · 42 min".
		"badgeLimits": func(download, upload int64) string {
			short := func(kib int64) string {
				if kib <= 0 {
					return "∞"
				}
				return v2KibRate(kib)
			}
			return "↓ " + short(download) + " ↑ " + short(upload)
		},
		"minutesLeft": func(minutes int64) string {
			if minutes <= 0 {
				return ""
			}
			return fmt.Sprintf(" · %d min", minutes)
		},
		"div": func(a, b int64) int64 { return a / b },
		// msdur prints a millisecond figure as a person reads it ("48 ms",
		// "1.9 s"), an em dash when there is none yet.
		"msdur": v2MsDuration,
		// shortpath keeps the end of a long path visible: the tail is what
		// says what the file is, and a truncated tail hides exactly that.
		"shortpath": func(value string) string { return display.Middle(value, 80) },
		// tr, trTitle and trBreak are bound to a dictionary by v2TemplatesFor;
		// these Italian-only versions let the package-level set parse.
		"tr":      v2TranslateFunc(nil, nil),
		"trTitle": v2TitleFunc(nil, nil),
		"trBreak": v2BreakFunc(nil, nil),
		// ed2kTr and ed2kTitle name the backend in interface labels. At init
		// there is no AppState, so the core name is the default ("aMule") and
		// the substitution is a no-op; v2TemplatesFor rebinds them to the
		// active config for real requests. The helpers touch only translated
		// labels, never rendered user data.
		"ed2kTr":    v2Ed2kTrFunc(v2TranslateFunc(nil, nil), func() string { return v2Ed2kCoreName(nil) }),
		"ed2kTitle": v2Ed2kTitleFunc(v2TitleFunc(nil, nil), func() string { return v2Ed2kCoreName(nil) }),
	}
}

// v2Templates is the Italian set, parsed once: the pages use v2TemplatesFor,
// which binds `tr` to the active language.
var v2Templates = template.Must(template.New("v2").Funcs(v2TemplateFuncMap()).ParseFS(v2TemplatesFS, "uiweb/v2/templates/*.html"))

// v2Dict builds a map from key/value pairs, used to pass several arguments to a
// shared sub-template (the classic Go templates have no struct literal).
func v2Dict(values ...any) (map[string]any, error) {
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("dict needs an even number of arguments")
	}
	out := make(map[string]any, len(values)/2)
	for index := 0; index < len(values); index += 2 {
		key, ok := values[index].(string)
		if !ok {
			return nil, fmt.Errorf("dict keys must be strings")
		}
		out[key] = values[index+1]
	}
	return out, nil
}

func v2StaticFSRoot() fs.FS {
	sub, err := fs.Sub(v2StaticFS, "uiweb/v2/static")
	if err != nil {
		return nil
	}
	return sub
}

// v2Handle registers a v2 route without adding it to the public API route
// table: like /ui, the v2 interface is internal and must not leak into
// docs/API.md or the API route-parity test. It installs the same middleware as
// the shared handle() helper.
func v2Handle(s *AppState, mux *http.ServeMux, pattern string, fn HandlerFunc) {
	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		guardHandler(pattern, fn)(w, r, s)
	})
	mux.Handle(pattern, UiNoCache(core))
}

// registerV2Routes installs the isolated /v2 interface.
func registerV2Routes(s *AppState, mux *http.ServeMux) {
	// The v2 handlers call the existing JSON APIs through this router so the
	// list pages reuse the same data access as the classic UI.
	s.internalMux.Store(mux)
	mux.Handle("GET /static/", v2StaticHandler(http.StripPrefix("/static/", http.FileServer(http.FS(v2StaticFSRoot())))))
	// Legacy /v2 prefix: permanent redirect that strips it (query preserved), so
	// old bookmarks and already-loaded pages keep working.
	v2Handle(s, mux, "/v2", v2LegacyRedirect)
	v2Handle(s, mux, "/v2/", v2LegacyRedirect)
	v2Handle(s, mux, "GET /empty", V2Empty)
	v2Handle(s, mux, "GET /manifest.webmanifest", V2Manifest)
	v2Handle(s, mux, "GET /sw.js", V2ServiceWorker)
	v2Handle(s, mux, "GET /share", V2Share)
	v2Handle(s, mux, "POST /language", V2SetLanguage)
	v2Handle(s, mux, "POST /run-cycle", V2RunCycle)
	v2Handle(s, mux, "POST /dashboard/backup", V2DashboardBackup)
	v2Handle(s, mux, "POST /dashboard/search", V2DashboardSearch)
	v2Handle(s, mux, "GET /dashboard/feed", V2DashboardFeed)
	v2Handle(s, mux, "GET /dashboard/problems", V2DashboardProblems)
	v2Handle(s, mux, "GET /dashboard/now", V2DashboardNowPartial)
	v2Handle(s, mux, "GET /dashboard/traffic", V2DashboardTrafficPartial)
	v2Handle(s, mux, "GET /dashboard/health", V2DashboardHealthPartial)
	v2Handle(s, mux, "GET /dashboard/recent", V2DashboardRecentPartial)
	v2Handle(s, mux, "POST /dashboard/problems/ack", V2DashboardProblemsAck)
	v2Handle(s, mux, "POST /dashboard/feed/add", V2DashboardFeedAdd)

	// Scarico.
	v2Handle(s, mux, "POST /downloads/table", V2DownloadsTable)
	v2Handle(s, mux, "POST /partial/downloads/rows", V2DownloadsRowsPartial)
	v2Handle(s, mux, "POST /downloads/settings", V2DownloadsSettings)
	v2Handle(s, mux, "GET /downloads/http-detail", V2HTTPDownloadDetail)
	v2Handle(s, mux, "GET /downloads/detail", V2DownloadsDetail)
	v2Handle(s, mux, "GET /downloads/detail/panel", V2DownloadsDetailPanel)
	v2Handle(s, mux, "POST /downloads/detail/action", V2DownloadsDetailAction)
	v2Handle(s, mux, "GET /downloads/orphans", V2DownloadsOrphansModal)
	v2Handle(s, mux, "POST /downloads/orphans/clean", V2DownloadsOrphansClean)
	v2Handle(s, mux, "GET /downloads/remove", V2DownloadsRemoveModal)
	v2Handle(s, mux, "POST /downloads/remove", V2DownloadsRemove)

	// Configurazione.
	v2Handle(s, mux, "GET /settings/body", V2SettingsBody)
	v2Handle(s, mux, "GET /settings/search", V2SettingsSearch)
	v2Handle(s, mux, "POST /settings/save", V2SettingsSave)
	v2Handle(s, mux, "POST /settings/qbittorrent-mappings", V2SettingsQbittorrentMappings)
	v2Handle(s, mux, "POST /settings/score-groups", V2SettingsScoreGroup)
	v2Handle(s, mux, "POST /settings/score-test", V2SettingsScoreTest)
	v2Handle(s, mux, "POST /settings/upgrade-impact", V2SettingsUpgradeImpact)
	v2Handle(s, mux, "POST /settings/tuning/apply", V2SettingsTuningApply)
	v2Handle(s, mux, "POST /settings/feed", V2SettingsFeed)
	v2Handle(s, mux, "POST /settings/source-penalty", V2SettingsSourcePenalty)
	v2Handle(s, mux, "POST /settings/source-penalty/remove", V2SettingsSourcePenaltyRemove)
	v2Handle(s, mux, "POST /settings/checkbox", V2SettingsCheckbox)
	v2Handle(s, mux, "GET /settings/editor-row", V2SettingsEditorRow)
	v2Handle(s, mux, "POST /settings/editor-save", V2SettingsEditorSave)
	v2Handle(s, mux, "GET /settings/quality-profiles/linked", V2ProfileQuestion)
	v2Handle(s, mux, "POST /settings/quality-profiles/linked", V2ProfileQuestionAnswer)
	v2Handle(s, mux, "POST /settings/editor-test", V2SettingsEditorTest)
	v2Handle(s, mux, "GET /settings/source-test", V2SettingsSourceTest)
	v2Handle(s, mux, "POST /settings/rename-token", V2SettingsRenameToken)
	v2Handle(s, mux, "POST /settings/rename-preview", V2SettingsRenamePreview)
	v2Handle(s, mux, "POST /settings/rename-save", V2SettingsRenameSave)
	v2Handle(s, mux, "GET /settings/ipfilter", V2SettingsIPFilterStatus)
	v2Handle(s, mux, "POST /settings/ipfilter", V2SettingsIPFilterApply)
	v2Handle(s, mux, "GET /settings/content-archive", V2SettingsContentArchiveSearch)
	v2Handle(s, mux, "POST /settings/content-archive/delete", V2SettingsContentArchiveDelete)

	// Log (frammento aggiornabile).
	v2Handle(s, mux, "GET /partial/logs", V2LogsPartial)
	v2Handle(s, mux, "GET /maintenance/gx-torrent/log", V2GxLogsPartial)
	v2Handle(s, mux, "GET /partial/chrome", V2ChromePartial)
	v2Handle(s, mux, "GET /partial/chrome/sse", V2ChromeSSE)
	// Salute: i tre riquadri veloci in una richiesta sola, gli altri con la
	// loro cadenza.
	v2Handle(s, mux, "GET /partial/health/tiles", V2HealthTilesPartial)
	v2Handle(s, mux, "GET /partial/health/tile", V2HealthTilePartial)
	v2Handle(s, mux, "GET /partial/health/queue", V2HealthQueuePartial)

	// Tabelle generiche (Serie TV, Film, Mancanti, Archivio, Blocklist, Fumetti).
	v2Handle(s, mux, "GET /partial/series/gaps", V2SeriesGapsListPartial)
	v2Handle(s, mux, "GET /table", V2Table)
	v2Handle(s, mux, "GET /archive/swarm", V2ArchiveSwarm)
	v2Handle(s, mux, "POST /table/action", V2TableAction)
	v2Handle(s, mux, "POST /table/library", V2TableLibrary)
	v2Handle(s, mux, "POST /table/gap-search", V2TableGapSearch)

	// Pannelli (Manutenzione, Integrazioni).
	v2Handle(s, mux, "POST /section/action", V2SectionAction)
	v2Handle(s, mux, "POST /section/form", V2SectionForm)
	v2Handle(s, mux, "POST /section/test-ftp", V2SectionTestFTP)

	// Esplora (ricerca release).
	v2Handle(s, mux, "POST /search", V2Search)
	v2Handle(s, mux, "POST /search/add", V2SearchAdd)
	v2Handle(s, mux, "POST /search/explain", V2SearchExplain)
	v2Handle(s, mux, "POST /search/link", V2SearchLink)
	v2Handle(s, mux, "POST /search/add-all", V2SearchAddAll)

	// Esplora TMDB (calendario, tendenze, ricerca).
	v2Handle(s, mux, "GET /tmdb/calendar", V2TmdbCalendar)
	v2Handle(s, mux, "POST /tmdb/discover", V2TmdbDiscover)
	v2Handle(s, mux, "POST /tmdb/search", V2TmdbSearch)
	v2Handle(s, mux, "POST /tmdb/add", V2TmdbAdd)
	v2Handle(s, mux, "GET /tmdb/manual", V2TmdbManual)

	// Fumetti: link finder, download diretto e modifica della libreria.
	v2Handle(s, mux, "POST /ed2k/action", V2Ed2kAction)
	v2Handle(s, mux, "POST /ed2k/directories/create", V2Ed2kCreateDirs)
	v2Handle(s, mux, "POST /settings/ed2k/preallocation", V2SettingsEd2kPreallocation)
	v2Handle(s, mux, "POST /ed2k/search", V2Ed2kSearch)
	v2Handle(s, mux, "POST /ed2k/add", V2Ed2kAdd)
	v2Handle(s, mux, "GET /ed2k/log", V2Ed2kLog)
	v2Handle(s, mux, "POST /ed2k/shared/reload", V2Ed2kSharedReload)
	v2Handle(s, mux, "GET /downloads/ed2k-detail", V2Ed2kDetail)
	v2Handle(s, mux, "POST /downloads/ed2k-priority", V2Ed2kPriority)
	v2Handle(s, mux, "POST /comics/links", V2ComicsLinks)
	v2Handle(s, mux, "POST /comics/download", V2ComicsDownload)
	v2Handle(s, mux, "POST /comics/weekly/force", V2ComicsWeeklyForce)
	v2Handle(s, mux, "POST /comics/explore/download", V2ComicsExploreDownload)
	v2Handle(s, mux, "GET /comics/explore/select", V2ComicsExploreSelect)
	v2Handle(s, mux, "POST /comics/explore/add", V2ComicsExploreAdd)
	v2Handle(s, mux, "GET /comics/edit", V2ComicsEdit)
	v2Handle(s, mux, "POST /comics/save", V2ComicsSave)

	// Dettagli Serie/Film.
	v2Handle(s, mux, "POST /series/save", V2SeriesSave)
	v2Handle(s, mux, "GET /series/sources", V2SeriesSources)
	v2Handle(s, mux, "GET /series/history", V2SeriesHistory)
	v2Handle(s, mux, "POST /series/episode-search", V2SeriesEpisodeSearch)
	v2Handle(s, mux, "GET /series/episode-search-status", V2SeriesEpisodeSearchStatus)
	v2Handle(s, mux, "GET /series/rename-preview", V2SeriesRenamePreview)
	v2Handle(s, mux, "POST /series/rename-execute", V2SeriesRenameExecute)

	// Manutenzione: cestino e verifica sorgenti.
	v2Handle(s, mux, "GET /partial/trash", V2TrashList)
	v2Handle(s, mux, "POST /trash/delete", V2TrashDelete)
	v2Handle(s, mux, "POST /trash/restore", V2TrashRestore)
	v2Handle(s, mux, "GET /theme", V2ThemeModal)
	// Old pages still in a browser tab open the colours dialog: same picker.
	v2Handle(s, mux, "GET /colors", V2ThemeModal)
	v2Handle(s, mux, "POST /theme/save", V2ThemeSave)
	v2Handle(s, mux, "POST /theme/delete", V2ThemeDelete)
	v2Handle(s, mux, "GET /partial/sources-check", V2SourcesCheck)

	// Manutenzione: widget dedicati (duplicati, database, RAM disk, rinomina).
	v2Handle(s, mux, "POST /maintenance/duplicates", V2Duplicates)
	v2Handle(s, mux, "POST /maintenance/db", V2DBMaintenance)
	v2Handle(s, mux, "GET /settings/media-integrity", V2MediaIntegrityPanel)
	v2Handle(s, mux, "POST /settings/media-integrity", V2MediaIntegrityAction)
	v2Handle(s, mux, "GET /settings/night-maintenance", V2NightMaintenancePanel)
	v2Handle(s, mux, "POST /settings/night-maintenance", V2NightMaintenanceAction)
	v2Handle(s, mux, "POST /maintenance/ramdisk", V2Ramdisk)
	v2Handle(s, mux, "GET /maintenance/update", V2Update)
	v2Handle(s, mux, "POST /setup/auth", V2SetupAuth)
	v2Handle(s, mux, "POST /setup/paths", V2SetupPaths)
	v2Handle(s, mux, "POST /setup/sources", V2SetupSources)
	v2Handle(s, mux, "POST /setup/finish", V2SetupFinish)
	v2Handle(s, mux, "POST /maintenance/update", V2Update)
	v2Handle(s, mux, "POST /maintenance/update-notes", V2UpdateNotesDismiss)
	v2Handle(s, mux, "POST /maintenance/folder-rename/scan", V2FolderRenameScan)
	v2Handle(s, mux, "POST /maintenance/folder-rename/apply", V2FolderRenameApply)
	v2Handle(s, mux, "POST /maintenance/archive-sql/preview", V2ArchiveSQLPreview)
	v2Handle(s, mux, "POST /maintenance/archive-sql/delete", V2ArchiveSQLDelete)
	v2Handle(s, mux, "POST /maintenance/config-import", V2ConfigImport)
	v2Handle(s, mux, "GET /partial/rename-progress", V2RenameProgress)

	// OAuth / PIN (Simkl).
	v2Handle(s, mux, "POST /oauth/start", V2OAuthStart)
	v2Handle(s, mux, "POST /oauth/poll", V2OAuthPoll)

	// Job in background (progresso e annullamento).
	v2Handle(s, mux, "GET /partial/jobs", V2JobsPartial)
	v2Handle(s, mux, "POST /jobs/cancel", V2JobCancel)

	// Aggiunta torrent (magnet/URL o file .torrent).
	v2Handle(s, mux, "POST /downloads/add", V2DownloadsAdd)

	// Traduzioni: modifica per chiave.
}

// v2LegacyRedirect keeps the old /v2 prefix working: it strips it and redirects
// to the equivalent root path, preserving the query string. GET/HEAD get a
// permanent redirect; other methods (e.g. a stale open page posting a form) use
// a temporary redirect that preserves the method and body.
func v2LegacyRedirect(w http.ResponseWriter, r *http.Request, s *AppState) {
	target := strings.TrimPrefix(r.URL.Path, "/v2")
	if target == "" {
		target = "/"
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	status := http.StatusMovedPermanently
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		status = http.StatusTemporaryRedirect
	}
	http.Redirect(w, r, target, status)
}

// ---------------------------------------------------------------------------
// Rendering + i18n
// ---------------------------------------------------------------------------

type v2ShellData struct {
	Title   string
	Page    string
	Groups  []uiNavGroup
	Content any
	Chrome  uiShellChrome
	Body    string
	// Docs is the documentation block at the foot of the sidebar (manual,
	// changelog, licence): pages to read, outside the column of destinations.
	Docs []uiNavItem
	// SelfURL is the address of this page with its query: the «Aggiorna»
	// button asks for it again and swaps only the page content.
	SelfURL string
	// AddLink pre-fills the add-torrent form in the chrome (a link shared from
	// another app); the form is on every page, not only on Scarico.
	AddLink string
	// Flash carries a one-shot feedback message (usually set by V2SectionAction
	// through the redirect URL) rendered as a toast on every page.
	Flash    string
	FlashErr bool
	// Update drives the "update available" badge next to the donate button.
	Update UpdateStatus
	// UpdateNotes, after an update, is what it brought: shown once as a popup.
	UpdateNotes *UpdateNotes
	// ClientI18n is the JSON dictionary window.__v2i18n for the strings the
	// client script renders at runtime (see uiweb_v2_client_i18n.go).
	ClientI18n template.JS
	// Ed2kCore is the active eD2k backend name. Templates use it only in
	// interface labels; user data is never rewritten to match the backend.
	Ed2kCore string
}

func v2Render(w http.ResponseWriter, status int, name string, data any, s *AppState) {
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, name, data); err != nil {
		logging.Error("v2 template render failed", "template", name, "error", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buffer.Bytes())
}

// v2Ed2kCoreName is used only for interface labels. It never rewrites rendered
// HTML, so titles, paths, form values and other user data keep their exact text.
func v2Ed2kCoreName(cfg *Config) string {
	if cfg != nil && ed2kEnabled(cfg) && ed2kUsesEmuleqt(cfg) {
		return "emule-qt"
	}
	return "aMule"
}

// v2RenderPlus writes a rendered fragment followed by extra markup: the
// out-of-band swaps an answer carries beside its main swap.
func v2RenderPlus(w http.ResponseWriter, status int, name string, data any, s *AppState, extra string) {
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, name, data); err != nil {
		logging.Error("v2 template render failed", "template", name, "error", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	buffer.WriteString(extra)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buffer.Bytes())
}

// v2NavDownloadsBadgeOOB renders the "Scarico" counter as an out-of-band
// swap: a removal updates it at once instead of waiting for the next live
// update (five seconds) or the next engine poll.
func v2NavDownloadsBadgeOOB(s *AppState, gone v2Removals) string {
	if gone.Empty() {
		return ""
	}
	count := uiNavCountsAfterRemoval(s, latestConfig(s), gone)["downloads"]
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, "v2_nav_downloads_count", uiNavItem{Count: count, OOB: true}); err != nil {
		logging.Error("v2 template render failed", "template", "v2_nav_downloads_count", "error", err)
		return ""
	}
	return buffer.String()
}

// v2PageLabel returns the navigation label for a view, falling back to the view
// name itself for unknown views.
func v2PageLabel(view string) string {
	for _, group := range uiNavGroups {
		for _, item := range group.Items {
			if item.ID == view {
				return item.Label
			}
		}
	}
	switch view {
	case "setup":
		return "Configurazione iniziale"
	case "list-import":
		return "Importa una lista"
	}
	return view
}

// v2NavGroups mirrors uiNavigation but points the links at /v2. The manual and
// the changelog are documentation kept online: their entries are external
// links, so editing either file never requires rebuilding Gextto. The
// documentation entries are not part of the groups: v2NavDocs collects them for
// the foot of the sidebar.
func v2NavGroups(s *AppState, view string, counts map[string]string) []uiNavGroup {
	groups := make([]uiNavGroup, 0, len(uiNavGroups))
	for index, group := range uiNavGroups {
		out := uiNavGroup{Label: group.Label}
		for _, item := range group.Items {
			if item.Docs {
				continue
			}
			out.Items = append(out.Items, v2NavItemFrom(s, item, view, counts[item.ID]))
		}
		if index == len(uiNavGroups)-1 {
			out.Open = uiIsSystemPage(view)
			out.System = true
		}
		groups = append(groups, out)
	}
	return groups
}

// v2NavDocs is the documentation block of the menu, in the same order as the
// definition (manual, changelog, licence).
func v2NavDocs(s *AppState, view string) []uiNavItem {
	items := make([]uiNavItem, 0, len(uiNavDocs()))
	for _, item := range uiNavDocs() {
		items = append(items, v2NavItemFrom(s, item, view, ""))
	}
	return items
}

// v2NavItemFrom builds one menu entry: the link is internal unless the
// documentation says it lives online.
func v2NavItemFrom(s *AppState, item uiNavDefinitionItem, view, count string) uiNavItem {
	href := "/?view=" + item.ID
	external := false
	if online := v2NavExternalHref(s, item.ID); online != "" {
		href = online
		external = true
	}
	return uiNavItem{
		ID:           item.ID,
		Label:        item.Label,
		Href:         href,
		Icon:         v2NavIcon(item.ID),
		Active:       item.ID == view,
		Optional:     item.Optional,
		MobileHidden: item.MobileHidden,
		MobileAlways: item.MobileAlways,
		Count:        count,
		External:     external,
	}
}

// v2NavExternalHref returns the online address of a documentation entry, or ""
// when the entry is an internal page.
func v2NavExternalHref(s *AppState, id string) string {
	switch id {
	case "manual":
		return manualOnlineHref(s)
	case "changelog":
		return changelogOnlineHref(s)
	}
	return ""
}

// manualOnlineHref points at the maintained manual on GitHub. Italian opens the
// Italian edition, every other language the English one.
func manualOnlineHref(s *AppState) string {
	if strings.HasPrefix(strings.ToLower(v2Language(s)), "it") {
		return "https://github.com/buzzqw/gextto/blob/main/docs/MANUAL.it.md"
	}
	return "https://github.com/buzzqw/gextto/blob/main/docs/MANUAL.en.md"
}

// changelogOnlineHref points at the user-facing changelog on GitHub. Italian
// opens the Italian edition, every other language the English one.
func changelogOnlineHref(s *AppState) string {
	if strings.HasPrefix(strings.ToLower(v2Language(s)), "it") {
		return "https://github.com/buzzqw/gextto/blob/main/changelog.md"
	}
	return "https://github.com/buzzqw/gextto/blob/main/changelog.en.md"
}

// The dashboard, health and downloads pages embed their base view-model and add
// the server-rendered panel tables (upcoming releases, source health, providers,
// download history), which the classic UI loaded with JavaScript.
type v2DashboardView struct {
	uiDashboardData
	Calendar []v2DashboardCalendarItem
	// Stats is the strip of live figures at the top, Now the frame of what is
	// downloading, Health the summary of the Salute page and Week the next
	// seven days of releases.
	Stats       v2DashStats
	Now         v2DashNowView
	Health      v2DashHealthView
	Week        v2DashWeek
	PanelTables []v2TableData
	Jobs        *v2JobsView
	Search      v2SearchView
	Traffic     v2TrafficView
}

type v2DashboardCalendarItem struct {
	Series  string
	Poster  string
	Season  int
	Episode int
	AirDate string
	// TmdbURL/TvdbURL link the title to its own page; either may be empty.
	TmdbURL string
	TvdbURL string
}

// v2DashboardCalendarFrom keeps the calendar presentation aligned with the
// classic UI and rextto: the existing API already returns the next episode,
// its air date and the TMDB poster URL.
func v2DashboardCalendarFrom(s *AppState) []v2DashboardCalendarItem {
	raw, status := v2InternalJSON(s, http.MethodGet, "/api/calendar", nil, nil)
	if status >= http.StatusBadRequest {
		return nil
	}
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	cfg := latestConfig(s)
	out := make([]v2DashboardCalendarItem, 0, len(payload.Items))
	for _, item := range payload.Items {
		episode, _ := item["episode"].(map[string]any)
		name := v2String(item["series"])
		tmdb, tvdb := "", ""
		if series := findSeries(cfg, name); series != nil {
			tmdb = tmdbURL(series.TmdbID, "tv")
			tvdb = tvdbURL(series.TvdbID, "series")
		}
		out = append(out, v2DashboardCalendarItem{
			Series:  name,
			Poster:  v2SafeHref(v2String(item["poster"])),
			Season:  int(v2Float(episode["season_number"])),
			Episode: int(v2Float(episode["episode_number"])),
			AirDate: v2String(episode["air_date"]),
			TmdbURL: tmdb,
			TvdbURL: tvdb,
		})
		if len(out) >= 14 {
			break
		}
	}
	return out
}

type v2HealthView struct {
	uiHealthData
	// Tab is "notifiche" when the notification log is shown, empty for the
	// health overview. The log lives here instead of in the side menu: it is
	// diagnostic information, like the other panels of this page.
	Tab           string
	Notifications v2NotificationsView
	PanelTables   []v2TableData
	Engine        uiEngineStats
	// Ed2k is the aMule card: state, session totals and recent log warnings.
	Ed2k *v2Ed2kHealth
	// Feeds is the per-feed activity table and its summary; DisabledFeeds is
	// the warning frame shared with the Sources editor.
	Feeds         []v2FeedStat
	DisabledFeeds []v2DisabledFeed
	FeedSummary   v2FeedSummary
	Trust         *v2SourceTrustView
}

type v2DownloadsView struct {
	v2TorrentsView
	History  []v2TableData
	Flash    string
	FlashErr bool
	// Search is the release search shown above the download list, with the
	// Kad opt-in next to the query like the dashboard and Esplora panels.
	Search v2SearchView
}

func v2SectionTables(s *AppState, r *http.Request, sections []uiPageSection, views []string) []v2TableData {
	out := []v2TableData{}
	index := 0
	for _, section := range sections {
		if section.Kind != "table" {
			continue
		}
		view := ""
		if index < len(views) {
			view = views[index]
		}
		out = append(out, v2TableDataFrom(s, r, view, section.Table))
		index++
	}
	return out
}

func v2DashboardViewFrom(s *AppState, r *http.Request) v2DashboardView {
	base := uiDashboardDataFrom(s)
	jobs := v2JobsViewFrom(s)
	calendar := v2DashboardCalendarFrom(s)
	return v2DashboardView{
		uiDashboardData: base,
		Calendar:        calendar,
		Now:             v2DashNowFrom(s),
		Health:          v2DashHealthFrom(s),
		Week:            v2DashWeekFrom(calendar, time.Now()),
		Jobs:            &jobs,
		Search:          v2SearchView{Redirect: "/?view=dashboard", KadEnabled: ed2kEnabled(latestConfig(s))},
		Traffic:         v2TrafficViewFor(s, r.FormValue("traffic")),
	}
}

func v2HealthViewFrom(s *AppState, r *http.Request) v2HealthView {
	base := uiHealthDataFrom(s)
	feeds, disabled, summary := v2FeedStatsFrom(s)
	tab := ""
	switch strings.TrimSpace(r.FormValue("tab")) {
	case "notifiche":
		tab = "notifiche"
	case "trust":
		tab = "trust"
	}
	view := v2HealthView{
		uiHealthData:  base,
		Tab:           tab,
		PanelTables:   v2SectionTables(s, r, base.Panels, []string{"health-sources", "health-providers"}),
		Engine:        uiEngineStatsFrom(s),
		Ed2k:          v2Ed2kHealthFrom(s),
		Feeds:         feeds,
		DisabledFeeds: disabled,
		FeedSummary:   summary,
	}
	// The tab also carries the failed count, so a problem is visible without
	// opening it. Reading the log here costs one query on the Health page.
	view.Notifications = v2NotificationsViewFrom(s, r)
	if tab == "trust" {
		days := 30
		if parsed, err := strconv.Atoi(strings.TrimSpace(r.FormValue("days"))); err == nil && parsed >= 1 && parsed <= 90 {
			days = parsed
		}
		trust := v2SourceTrustViewFrom(s, days)
		view.Trust = &trust
	}
	return view
}

type v2ComicsView struct {
	Groups    []v2Group
	Downloads v2TableData
}

func v2ComicsDownloadSpec(spec uiTableSpec) uiTableSpec {
	return uiTableSpec{
		Title:       "Download fumetti",
		Endpoint:    "/api/comics/downloads",
		ItemsKey:    "",
		ColumnsJSON: spec.DownloadsColumnsJSON,
		ActionsJSON: spec.DownloadsActionsJSON,
		Empty:       "Nessun download HTTP in corso.",
		RefreshHint: "auto",
	}
}

func v2ComicsViewFrom(s *AppState, r *http.Request) v2ComicsView {
	page, _ := uiPanelsPageFor("comics", s)
	groups := v2SectionGroups(s, r, "comics", page.Sections)
	spec, _ := uiTableSpecFor("comics")
	return v2ComicsView{
		Groups:    groups,
		Downloads: v2TableDataFrom(s, r, "comics-downloads", v2ComicsDownloadSpec(spec)),
	}
}

type v2PanelTab struct {
	ID     string
	Label  string
	Href   string
	Active bool
}

type v2PanelsView struct {
	Groups []v2Group
	Jobs   *v2JobsView
	Stack  bool
	// Build is the exact build identity shown at the bottom of Maintenance.
	Build *v2BuildInfo
	// Tabs splits Maintenance into the general panels and the archive SQL tab.
	Tabs       []v2PanelTab
	ActiveTab  string
	ArchiveSQL *v2ArchiveSQLView
	// Import is the manual import, a Maintenance tab.
	Import *v2ImportView
}

// v2BuildInfo is the line that pins down exactly which binary is running: the
// version, the full build and the commit it was compiled from.
type v2BuildInfo struct {
	Version    string
	Build      string
	Commit     string
	CommitFull string
}

// v2BuildInfoFor builds the Maintenance footer from the values stamped into
// the binary.
func v2BuildInfoFor(version, build, commit string) *v2BuildInfo {
	info := &v2BuildInfo{
		Version:    strings.TrimSpace(version),
		Build:      strings.TrimSpace(build),
		CommitFull: strings.TrimSpace(commit),
	}
	info.Commit = info.CommitFull
	if len(info.Commit) > 8 {
		info.Commit = info.Commit[:8]
	}
	if info.Commit == "" {
		info.Commit = "—"
	}
	return info
}

// v2MovieLibraryView keeps the monitored library and its download history in
// one Film page, selected through the same in-page tabs used by rextto.
type v2MovieLibraryView struct {
	Tab       string
	Monitored v2PanelsView
	History   v2TableData
}

func v2MovieLibraryViewFrom(s *AppState, r *http.Request) v2MovieLibraryView {
	page := v2MovieLibraryView{Tab: r.FormValue("tab")}
	if page.Tab == "downloaded" {
		spec, _ := uiTableSpecFor("movie-history")
		page.History = v2TableDataFrom(s, r, "movie-history", spec)
		return page
	}
	page.Tab = "monitored"
	page.Monitored = v2PanelsViewFrom(s, r, "movies")
	return page
}

func v2PanelsViewFrom(s *AppState, r *http.Request, view string) v2PanelsView {
	page := v2PanelsView{}
	if view == "maintenance" {
		page.ActiveTab = strings.TrimSpace(r.FormValue("tab"))
		if page.ActiveTab != "archive-sql" && page.ActiveTab != "import" {
			page.ActiveTab = "general"
		}
		page.Tabs = []v2PanelTab{
			{ID: "general", Label: "Generale", Href: "/?view=maintenance", Active: page.ActiveTab == "general"},
			{ID: "archive-sql", Label: "Manutenzione SQL dell'archivio", Href: "/?view=maintenance&tab=archive-sql", Active: page.ActiveTab == "archive-sql"},
			{ID: "import", Label: "Importa file", Href: "/?view=maintenance&tab=import", Active: page.ActiveTab == "import"},
		}
		page.Build = v2BuildInfoFor(constants.AppVersion(), constants.Build, constants.Commit)
		if page.ActiveTab == "import" {
			widget := v2ImportViewFrom(s)
			page.Import = &widget
			return page
		}
		if page.ActiveTab == "archive-sql" {
			widget := v2ArchiveSQLViewFrom(s, r)
			page.ArchiveSQL = &widget
			return page
		}
		jobs := v2JobsViewFrom(s)
		page.Jobs = &jobs
	}
	if panels, ok := uiPanelsPageFor(view, s); ok {
		page.Groups = v2SectionGroups(s, r, view, panels.Sections)
		page.Stack = panels.Stack
	}
	return page
}

func v2DownloadsViewFrom(s *AppState, r *http.Request) v2DownloadsView {
	return v2DownloadsView{
		v2TorrentsView: v2TorrentsViewFrom(s, r, "", false),
		History:        v2SectionTables(s, r, uiDownloadsPageFor(s).Panels, []string{"downloads-history"}),
		Flash:          strings.TrimSpace(r.FormValue("msg")),
		FlashErr:       r.FormValue("msg_err") == "1",
		Search:         v2SearchView{Redirect: "/?view=downloads", KadEnabled: ed2kEnabled(latestConfig(s))},
	}
}

// v2Content maps a view to its body template and view-model.
func v2Content(s *AppState, r *http.Request, view string) (string, any) {
	// A selected series/movie is a detail page; only the bare menu views use
	// the section-composed list page below.
	if view == "series" || view == "movies" {
		if body, content, ok := v2ContentDetail(s, r, view); ok {
			return body, content
		}
	}
	switch view {
	case "dashboard":
		return "v2_dashboard", v2DashboardViewFrom(s, r)
	case "downloads":
		return "v2_downloads", v2DownloadsViewFrom(s, r)
	case "settings":
		settings := v2SettingsViewFrom(s, r.FormValue("tab"), r.FormValue("highlight"), v2SettingsMode(r))
		settings.Flash, settings.FlashErr = v2Ed2kFlash(r.FormValue("msg"))
		if settings.Flash == "" {
			// A list editor whose save was rejected comes back with the reason,
			// so the rows do not simply vanish without explanation.
			settings.Flash = strings.TrimSpace(r.URL.Query().Get("flash"))
			if runes := []rune(settings.Flash); len(runes) > 300 {
				settings.Flash = string(runes[:300])
			}
			settings.FlashErr = r.URL.Query().Get("flash_err") == "1"
		}
		if token := strings.TrimSpace(r.URL.Query().Get("profile_question")); token != "" {
			if _, ok := loadProfileQuestion(token); ok {
				settings.ProfileQuestion = token
			}
		}
		return "v2_settings", settings
	case "health":
		return "v2_health", v2HealthViewFrom(s, r)
	case "list-import":
		return "v2_list_import", v2ListImportPageFrom(s)
	case "notifications":
		// Old links and bookmarks still work: the log is now a tab of Salute.
		view := v2HealthViewFrom(s, r)
		view.Tab = "notifiche"
		view.Notifications = v2NotificationsViewFrom(s, r)
		return "v2_health", view
	case "logs":
		linesNum, _ := strconv.Atoi(r.FormValue("lines"))
		return "v2_logs", v2LogsViewFrom(s, r.FormValue("filter"), linesNum, r.FormValue("log"), r.FormValue("level") == "problems")
	case "license":
		return "v2_license", uiLicenseData{Text: uiLicenseText, ThirdParty: uiThirdPartyText}
	case "movies":
		return "v2_movies", v2MovieLibraryViewFrom(s, r)
	case "series":
		return "v2_series_page", v2SeriesPageFrom(s, r)
	case "archive", "blocklist", "maintenance", "integrations":
		return "v2_panels_page", v2PanelsViewFrom(s, r, view)
	case "search":
		return "v2_search", v2SearchView{KadEnabled: ed2kEnabled(latestConfig(s))}
	case "setup":
		return "v2_setup", v2SetupViewFrom(s, r)
	case "comics":
		return "v2_comics", v2ComicsViewFrom(s, r)
	case "ed2k":
		message, isErr := v2Ed2kFlash(r.FormValue("msg"))
		return "v2_ed2k", v2Ed2kViewFrom(s, message, "", isErr, r.FormValue("tab"))
	}
	if spec, ok := uiTableSpecFor(view); ok {
		return "v2_table_page", v2TableDataFrom(s, r, view, spec)
	}
	return "v2_unavailable", map[string]any{"Title": v2PageLabel(view), "View": view}
}

// V2Page renders the requested v2 page inside the shell.
func V2Page(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	if view == "" {
		// A fresh installation starts from the setup wizard.
		if r.URL.RawQuery == "" && v2SetupNeeded(s) {
			http.Redirect(w, r, "/?view=setup", http.StatusSeeOther)
			return
		}
		view = "dashboard"
	}
	// The manual is maintained online: old bookmarks keep working through a
	// redirect, while the menu links straight to GitHub.
	if view == "manual" {
		http.Redirect(w, r, manualOnlineHref(s), http.StatusSeeOther)
		return
	}
	// The missing episodes are a tab of the Series page: the old page
	// address keeps working.
	if view == "gaps" {
		http.Redirect(w, r, "/?view=series&tab=gaps", http.StatusSeeOther)
		return
	}
	body, content := v2Content(s, r, view)
	cfg := latestConfig(s)
	page := v2ShellData{
		Title:    uiText(s, v2PageLabel(view)),
		Page:     view,
		Groups:   v2NavGroups(s, view, uiNavCounts(s, cfg)),
		Content:  content,
		Chrome:   uiShellChromeFrom(s),
		Body:     body,
		Docs:     v2NavDocs(s, view),
		SelfURL:  r.URL.RequestURI(),
		AddLink:  strings.TrimSpace(r.FormValue("add")),
		Flash:    strings.TrimSpace(r.FormValue("toast")),
		FlashErr: r.FormValue("toast_err") == "1",
		Update:   updates.Status(cfg),

		ClientI18n: v2ClientI18nJSON(s),
		Ed2kCore:   v2Ed2kCoreName(cfg),
	}
	// The Dashboard strip reuses the chrome just built for the page: one
	// process sample and one session read per load, not two.
	if dashboard, ok := content.(v2DashboardView); ok {
		dashboard.Stats = v2DashStatsFrom(s, page.Chrome)
		page.Content = dashboard
	}
	if notes, ok := PendingUpdateNotes(cfg); ok {
		page.UpdateNotes = notes
	}
	// The list/card choice is kept in a cookie so the pages reached later (their
	// links do not carry the parameter) read the library the same way.
	v2RememberLayout(w, r)
	// The Facilitata/Esperto choice is kept in a cookie too, so the tabs reached
	// later keep it.
	v2RememberSettingsMode(w, r)
	v2Render(w, http.StatusOK, "v2_shell", page, s)
}

// V2ChromePartial refreshes the live performance metrics without reloading the
// page or replacing the controls in the top bar.
func V2ChromePartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	templateName := "v2_live_top_metrics"
	if r.URL.Query().Get("status") == "1" {
		templateName = "v2_live_status"
	} else if r.URL.Query().Get("mobile") == "1" {
		templateName = "v2_live_mobile_metrics"
	}
	v2Render(w, http.StatusOK, templateName, uiShellChromeFrom(s), s)
}

func V2ChromeSSE(w http.ResponseWriter, r *http.Request, s *AppState) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// The page names the fragments it hosts (parts=top,status): building and
	// sending the ones it does not use costs the server work every 5 s for
	// nothing. No parameter means every fragment, as before.
	requested := map[string]bool{}
	for _, part := range strings.Split(r.URL.Query().Get("parts"), ",") {
		if part = strings.TrimSpace(part); part != "" {
			requested[part] = true
		}
	}
	wants := func(name string) bool { return len(requested) == 0 || requested[name] }

	send := func() bool {
		chrome := uiShellChromeFrom(s)
		// The live chrome renders with the same translated templates as the
		// page, so an update never puts the Italian labels back.
		templates := v2TemplatesFor(s)
		write := func(event, templateName string, data any) {
			if !wants(event) {
				return
			}
			var buf bytes.Buffer
			if err := templates.ExecuteTemplate(&buf, templateName, data); err != nil {
				return
			}
			fmt.Fprintf(w, "event: chrome-%s\ndata: %s\n\n", event, strings.ReplaceAll(buf.String(), "\n", ""))
		}
		write("top", "v2_live_top_metrics", chrome)
		write("mobile", "v2_live_mobile_metrics", chrome)
		write("status", "v2_live_status", chrome)
		write("side", "v2_live_side", chrome)
		if wants("dash") {
			write("dash", "v2_dash_stats", v2DashStatsFrom(s, chrome))
		}
		if wants("traffic") {
			write("traffic", "v2_live_traffic", v2TrafficViewFor(s, r.URL.Query().Get("traffic")))
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return false
		default:
			return true
		}
	}

	// The first frame goes out at once: a page that reconnects — the tab coming
	// back into view — shows fresh numbers without waiting for the next tick.
	if !send() {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if !send() {
				return
			}
		}
	}
}

// V2HealthTilesPartial refreshes the three quick tiles (Stato, Memoria,
// Uptime) in one answer. Each of them used to have its own 5 s request: three
// round trips, three times the work of one on a small machine.
func V2HealthTilesPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	v2Render(w, http.StatusOK, "v2_health_fast_tiles", uiHealthFastTilesFrom(s), s)
}

// V2HealthTilePartial refreshes a single Salute tile without reloading the page.
// The caller picks the tile with `name`; Stato, Memoria and Uptime poll every
// few seconds, while Disco polls hourly.
func V2HealthTilePartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	var (
		templateName string
		data         any
	)
	switch r.URL.Query().Get("name") {
	case "engine":
		templateName = "v2_health_engine"
		data = uiEngineStatsFrom(s)
	case "status":
		templateName = "v2_health_tile_status"
		data = uiHealthStatusTileFrom(s)
	case "memory":
		templateName = "v2_health_tile_memory"
		data = uiHealthMemoryTileFrom(s)
	case "uptime":
		templateName = "v2_health_tile_uptime"
		data = uiHealthUptimeTileFrom(s)
	case "disk":
		templateName = "v2_health_tile_disk"
		data = uiHealthDiskTileFrom(s)
	default:
		http.NotFound(w, r)
		return
	}
	v2Render(w, http.StatusOK, templateName, data, s)
}

// V2HealthQueuePartial refreshes the "Coda titoli" and "Import falliti" panels
// without reloading the page. The fragment shows only those two lists: it reads
// them from the database instead of paying the whole health check every minute.
func V2HealthQueuePartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	v2Render(w, http.StatusOK, "v2_health_queue", uiHealthQueueFrom(s), s)
}

// V2Empty clears a modal container.
func V2Empty(w http.ResponseWriter, r *http.Request, s *AppState) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
}

// V2SetLanguage persists the interface language and goes back to the referer.
func V2SetLanguage(w http.ResponseWriter, r *http.Request, s *AppState) {
	lang := strings.TrimSpace(r.FormValue("lang"))
	switch lang {
	case "it", "en", "de", "fr", "es", "pl":
		if err := s.i18n.SetLanguage(lang); err == nil {
			// Keep notifications and backend messages in the same language,
			// like the JSON endpoint does.
			messages.SetLanguage(lang)
		}
	}
	target := r.Header.Get("Referer")
	if target == "" {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// v2DiscardWriter swallows a JSON response when a v2 action reuses an existing
// JSON handler internally.
type v2DiscardWriter struct {
	code int
	buf  bytes.Buffer
}

func (d *v2DiscardWriter) Header() http.Header         { return http.Header{} }
func (d *v2DiscardWriter) Write(b []byte) (int, error) { return d.buf.Write(b) }
func (d *v2DiscardWriter) WriteHeader(code int)        { d.code = code }

// V2RunCycle starts a manual cycle by reusing the existing RunNow handler and
// returning a modal confirmation to the dashboard action that requested it.
func V2RunCycle(w http.ResponseWriter, r *http.Request, s *AppState) {
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/?view=dashboard", http.StatusSeeOther)
		return
	}
	query := r.URL.Query()
	domain := strings.TrimSpace(r.FormValue("domain"))
	query.Set("domain", domain)
	r.URL.RawQuery = query.Encode()
	result := &v2DiscardWriter{}
	RunNow(result, r, s)
	labels := map[string]string{"series": "Serie TV", "movies": "Film", "comics": "Fumetti"}
	label := labels[domain]
	if label == "" {
		label = "completo"
	}
	notice := map[string]any{
		"Title":   "Monitoraggio " + label,
		"Message": "Monitoraggio " + label + " avviato.",
		"Error":   result.code >= http.StatusBadRequest,
	}
	var response struct {
		Queued bool   `json:"queued"`
		Error  string `json:"error"`
	}
	if json.Unmarshal(result.buf.Bytes(), &response) == nil {
		if response.Queued {
			notice["Message"] = "Monitoraggio " + label + " già in corso: richiesta accodata."
		} else if response.Error != "" {
			notice["Message"] = response.Error
		}
	}
	v2Render(w, http.StatusOK, "v2_action_notice", notice, s)
}

// V2DashboardBackup creates a backup and reports its result in the same
// confirmation modal used by the dashboard's manual monitoring actions.
func V2DashboardBackup(w http.ResponseWriter, r *http.Request, s *AppState) {
	raw, status := v2InternalJSON(s, http.MethodPost, "/api/backup", nil, []byte(`{}`))
	notice := map[string]any{
		"Title":   "Backup",
		"Message": "Backup completato.",
		"Error":   status >= http.StatusBadRequest,
	}
	if status >= http.StatusBadRequest {
		notice["Message"] = v2JSONError(raw)
	}
	v2Render(w, http.StatusOK, "v2_action_notice", notice, s)
}

// --- i18n: translate the rendered HTML exactly like the classic client did ---

func v2Language(s *AppState) string {
	if s != nil && s.i18n != nil {
		if lang, err := s.i18n.Language(); err == nil && lang != "" {
			return lang
		}
	}
	return "it"
}

func v2Dictionary(s *AppState, lang string) map[string]string {
	if s == nil || s.i18n == nil || lang == "" || lang == "it" {
		return nil
	}
	// Dictionary caches the map per language: the renderer must not rebuild it
	// from SQLite on every page and every HTMX partial.
	dict, _ := s.i18n.Dictionary(lang)
	return dict
}

// v2Dictionaries returns the active-language dictionary and the English
// fallback used when the active language lacks a key.
func v2Dictionaries(s *AppState) (map[string]string, map[string]string) {
	lang := v2Language(s)
	if lang == "it" || lang == "" {
		return nil, nil
	}
	dict := v2Dictionary(s, lang)
	if lang == "en" {
		return dict, nil
	}
	return dict, v2Dictionary(s, "en")
}

func v2IsSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}

// v2TranslateText replaces a whole (trimmed) text value that matches a catalog
// key, preserving the surrounding whitespace, exactly like the classic client.
func v2TranslateText(value string, dict, eng map[string]string) string {
	if value == "" {
		return value
	}
	start := 0
	for start < len(value) && v2IsSpace(value[start]) {
		start++
	}
	end := len(value)
	for end > start && v2IsSpace(value[end-1]) {
		end--
	}
	if start >= end {
		return value
	}
	core := value[start:end]
	translated := dict[core]
	if translated == "" && len(eng) > 0 {
		translated = eng[core]
	}
	if translated == "" || translated == core {
		return value
	}
	return value[:start] + translated + value[end:]
}

func v2TranslatableAttr(name string) bool {
	// "label" names the <optgroup> areas of the settings section picker;
	// hx-confirm and the toast attributes are shown to the user as they are.
	switch name {
	case "title", "placeholder", "aria-label", "label", "hx-confirm", "data-v2-toast-title", "data-v2-toast-message":
		return true
	}
	return false
}

// v2TranslateHTML walks a piece of HTML and translates text nodes and the
// translatable attributes. The pages translate while they render (`tr`); this
// walk is only for the markup Go assembles itself (v2TranslateFragment). It
// never touches <script>/<style> content.
func v2TranslateHTML(raw string, dict, eng map[string]string) string {
	if len(dict) == 0 {
		return raw
	}
	var out bytes.Buffer
	tokenizer := xhtml.NewTokenizer(strings.NewReader(raw))
	rawTag := ""
	for {
		tokenType := tokenizer.Next()
		if tokenType == xhtml.ErrorToken {
			break
		}
		switch tokenType {
		case xhtml.TextToken:
			if rawTag != "" {
				out.Write(tokenizer.Raw())
				continue
			}
			out.WriteString(xhtml.EscapeString(v2TranslateText(string(tokenizer.Text()), dict, eng)))
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := tokenizer.TagName()
			tag := strings.ToLower(string(name))
			out.WriteByte('<')
			out.Write(name)
			titleTranslated := false
			for hasAttr {
				key, value, more := tokenizer.TagAttr()
				attrName := strings.ToLower(string(key))
				text := string(value)
				if v2TranslatableAttr(attrName) {
					translated := v2TranslateText(text, dict, eng)
					if attrName == "title" && translated != text {
						titleTranslated = true
					}
					text = translated
				}
				out.WriteByte(' ')
				out.Write(key)
				out.WriteString(`="`)
				out.WriteString(xhtml.EscapeString(text))
				out.WriteByte('"')
				hasAttr = more
			}
			if titleTranslated {
				out.WriteString(` data-v2-title-translated="true"`)
			}
			if tokenType == xhtml.SelfClosingTagToken {
				out.WriteString("/>")
			} else {
				out.WriteByte('>')
				if tag == "script" || tag == "style" {
					rawTag = tag
				}
			}
		case xhtml.EndTagToken:
			name, _ := tokenizer.TagName()
			out.WriteString("</")
			out.Write(name)
			out.WriteByte('>')
			if rawTag != "" && strings.EqualFold(string(name), rawTag) {
				rawTag = ""
			}
		case xhtml.CommentToken, xhtml.DoctypeToken:
			out.Write(tokenizer.Raw())
		}
	}
	return out.String()
}

// ---------------------------------------------------------------------------
// Scarico (downloads)
// ---------------------------------------------------------------------------

type v2Column struct{ Key, Label string }

var v2TorrentColumns = []v2Column{
	{Key: "name", Label: "Nome"},
	{Key: "state", Label: "Stato"},
	{Key: "progress", Label: "Progresso"},
	{Key: "dl", Label: "↓ Download"},
	{Key: "ul", Label: "↑ Upload"},
	{Key: "eta", Label: "ETA"},
	{Key: "peers", Label: "Peer / Seed"},
	{Key: "ratio", Label: "Ratio"},
}

type v2TorrentsView struct {
	Rows          []uiTorrentRow
	HTTPDownloads []ComicDownload
	Ed2kDownloads []uiEd2kRow
	// Entries is the whole list in the chosen order: torrents, HTTP downloads
	// and eD2k files interleaved by the sort key.
	Entries     []v2DownloadEntry
	Ed2kEnabled bool
	Count       int
	UpdatedAt   string
	Sort        string
	Dir         string
	Filter      string
	Auto        bool
	Columns     []v2Column
	TagOptions  []string
	TagFilter   string
	// StateFilter is the state group shown (empty = all) and StateChips the
	// groups with their counts, for the filter buttons.
	StateFilter string
	StateChips  []v2StateChip
	// Totals is what the engine moved since it started, for the panel head.
	Totals v2SessionTotalsView
	// Speed is the exception and the rule shown by the bandwidth menu.
	Speed               uiSpeedState
	AutoRemoveCompleted bool
	Message             string
	Error               bool
	// Partial: the fragment answers an HTMX request, so it also refreshes the
	// bandwidth menu in the panel head (out of band). The full page renders
	// that menu once, in place.
	Partial bool
}

// Quick choices of the bandwidth menu, in KiB/s (0 = no limit).
var (
	v2SpeedPresetsDL = []int64{512, 1024, 2048, 5120, 10240, 0}
	v2SpeedPresetsUL = []int64{64, 128, 256, 512, 1024, 0}
)

func (v v2TorrentsView) DLPresets() []int64 { return v2SpeedPresetsDL }
func (v v2TorrentsView) ULPresets() []int64 { return v2SpeedPresetsUL }

// v2KibRate names a KiB/s limit the way the menu shows it: 0 is no limit.
func v2KibRate(kib int64) string {
	switch {
	case kib <= 0:
		return "Senza limite"
	case kib >= 1024 && kib%1024 == 0:
		return fmt.Sprintf("%d MB/s", kib/1024)
	case kib >= 1024:
		return fmt.Sprintf("%.1f MB/s", float64(kib)/1024)
	}
	return fmt.Sprintf("%d KB/s", kib)
}

func v2SortArrow(sortKey, dir, key string) string {
	if sortKey != key {
		return ""
	}
	if dir == "desc" {
		return " ▼"
	}
	return " ▲"
}

func v2FlipDir(dir string) string {
	if dir == "desc" {
		return "asc"
	}
	return "desc"
}

func v2ValidSort(key string) bool {
	for _, column := range v2TorrentColumns {
		if column.Key == key {
			return true
		}
	}
	return false
}

// v2HTTPStateLabel is the state shown for an HTTP download in Scarico. It lives
// here as well as in the template so sorting by state orders the row by the
// words the user reads, like torrents and eD2k files.
func v2HTTPStateLabel(status string) string {
	switch status {
	case "downloading":
		return "In scarico"
	case "completed":
		return "Completato"
	case "paused":
		return "In pausa"
	}
	return status
}

// v2ReasonLabels turns the reason code saved with a download ("approved",
// "gap_filled", "manual", …) into a readable Italian label, which the template
// translates with `tr`. Without it the "Perché:" line of Scarico showed the raw
// code.
var v2ReasonLabels = map[string]string{
	"approved":          "approvato",
	"upgrade":           "qualità superiore",
	"gap_fill":          "lacuna riempita",
	"gap_filled":        "lacuna riempita",
	"last_resort":       "ultima risorsa",
	"restored":          "ripristinato",
	"stall_alternative": "download bloccato",
	"manual":            "aggiunto a mano",
	"manual_transfer":   "aggiunto a mano, resta in trasferimento",
}

// v2ReasonIcons is the symbol that goes beside each label: the mark says what
// kind of decision it was at a glance, the word says it in the reader's
// language.
var v2ReasonIcons = map[string]string{
	"approved":          "i-check",
	"upgrade":           "i-up",
	"gap_fill":          "i-search",
	"gap_filled":        "i-search",
	"last_resort":       "i-sos",
	"restored":          "i-reload",
	"stall_alternative": "i-clock",
	"manual":            "i-plus",
	"manual_transfer":   "i-plus",
}

// v2ReasonIcon is the sprite symbol of a reason: the template draws it beside
// the translated label.
func v2ReasonIcon(reason string) string {
	if icon, ok := v2ReasonIcons[strings.ToLower(strings.TrimSpace(reason))]; ok {
		return icon
	}
	return "i-info"
}

func v2ReasonLabel(reason string) string {
	code := strings.ToLower(strings.TrimSpace(reason))
	if label, ok := v2ReasonLabels[code]; ok {
		return label
	}
	return reason
}

// v2DownloadEntry is one row of Scarico: a torrent, an HTTP download or aMule's
// eD2k file. The three share one ordered list, so "Ordina per" applies to the
// whole page and not only to the torrents: eD2k files used to be listed in
// aMule's order, below the torrents, with no way to sort them.
type v2DownloadEntry struct {
	// Kind is "torrent", "http" or "ed2k"; exactly one pointer is set.
	Kind    string
	Torrent *uiTorrentRow
	HTTP    *ComicDownload
	Ed2k    *uiEd2kRow
}

func v2DownloadEntries(torrents []uiTorrentRow, http []ComicDownload, ed2k []uiEd2kRow) []v2DownloadEntry {
	entries := make([]v2DownloadEntry, 0, len(torrents)+len(http)+len(ed2k))
	for index := range torrents {
		entries = append(entries, v2DownloadEntry{Kind: "torrent", Torrent: &torrents[index]})
	}
	for index := range http {
		entries = append(entries, v2DownloadEntry{Kind: "http", HTTP: &http[index]})
	}
	for index := range ed2k {
		entries = append(entries, v2DownloadEntry{Kind: "ed2k", Ed2k: &ed2k[index]})
	}
	return entries
}

func (entry v2DownloadEntry) name() string {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.Name
	case entry.HTTP != nil:
		return entry.HTTP.Title
	case entry.Ed2k != nil:
		return entry.Ed2k.Name
	}
	return ""
}

func (entry v2DownloadEntry) state() string {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.State
	case entry.HTTP != nil:
		return v2HTTPStateLabel(entry.HTTP.Status)
	case entry.Ed2k != nil:
		return entry.Ed2k.State
	}
	return ""
}

func (entry v2DownloadEntry) progress() float64 {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.Progress
	case entry.HTTP != nil:
		return entry.HTTP.Progress
	case entry.Ed2k != nil:
		return entry.Ed2k.Progress
	}
	return 0
}

func (entry v2DownloadEntry) downloadRate() uint64 {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.DownloadRate
	case entry.HTTP != nil:
		return entry.HTTP.SpeedBytes
	case entry.Ed2k != nil:
		return entry.Ed2k.Speed
	}
	return 0
}

func (entry v2DownloadEntry) uploadRate() uint64 {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.UploadRate
	case entry.Ed2k != nil:
		// aMule reports the bytes uploaded so far, not a rate: sorting by
		// upload keeps the eD2k files with the most shared data first.
		if entry.Ed2k.Uploaded < 0 {
			return 0
		}
		return uint64(entry.Ed2k.Uploaded)
	}
	return 0
}

func (entry v2DownloadEntry) etaSeconds() int64 {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.ETASeconds
	case entry.HTTP != nil:
		if entry.HTTP.ETASeconds != nil {
			return int64(*entry.HTTP.ETASeconds)
		}
	case entry.Ed2k != nil:
		row := entry.Ed2k
		if !row.Complete && row.Speed > 0 && row.Size > row.Done {
			return (row.Size - row.Done) / int64(row.Speed)
		}
	}
	return 0
}

func (entry v2DownloadEntry) peers() int {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.NumPeers
	case entry.Ed2k != nil:
		switch {
		case entry.Ed2k.Active <= 0:
			return 0
		case entry.Ed2k.Active > math.MaxInt32:
			return math.MaxInt32
		}
		return int(entry.Ed2k.Active)
	}
	return 0
}

func (entry v2DownloadEntry) ratio() float64 {
	switch {
	case entry.Torrent != nil:
		return entry.Torrent.Ratio
	case entry.Ed2k != nil:
		return entry.Ed2k.RatioValue
	}
	return 0
}

// v2SortDownloadEntries orders the whole Scarico list. The chosen key decides,
// the name breaks the ties (case-insensitive), so the order is the same on
// every refresh instead of following the engine's own order.
func v2SortDownloadEntries(entries []v2DownloadEntry, key, dir string) {
	less := func(a, b v2DownloadEntry) bool {
		var compare int
		switch key {
		case "state":
			compare = strings.Compare(strings.ToLower(a.state()), strings.ToLower(b.state()))
		case "progress":
			compare = compareFloat(a.progress(), b.progress())
		case "dl":
			compare = compareUint(a.downloadRate(), b.downloadRate())
		case "ul":
			compare = compareUint(a.uploadRate(), b.uploadRate())
		case "eta":
			compare = compareInt(a.etaSeconds(), b.etaSeconds())
		case "peers":
			compare = compareInt(int64(a.peers()), int64(b.peers()))
		case "ratio":
			compare = compareFloat(a.ratio(), b.ratio())
		}
		if compare != 0 {
			return compare < 0
		}
		left, right := strings.ToLower(a.name()), strings.ToLower(b.name())
		if left == right {
			return a.name() < b.name()
		}
		return left < right
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if dir == "desc" {
			return less(entries[j], entries[i])
		}
		return less(entries[i], entries[j])
	})
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func v2FilterRows(rows []uiTorrentRow, filter string) []uiTorrentRow {
	terms := strings.Fields(strings.ToLower(filter))
	if len(terms) == 0 {
		return rows
	}
	out := make([]uiTorrentRow, 0, len(rows))
	for _, row := range rows {
		haystack := strings.ToLower(row.Name + " " + row.Tag + " " + row.Source + " " + row.Reason)
		keep := true
		for _, term := range terms {
			if strings.HasPrefix(term, "-") {
				if strings.Contains(haystack, strings.TrimPrefix(term, "-")) {
					keep = false
					break
				}
				continue
			}
			if !strings.Contains(haystack, term) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, row)
		}
	}
	return out
}

func v2TorrentsViewFrom(s *AppState, r *http.Request, message string, isErr bool) v2TorrentsView {
	return v2TorrentsViewFromAfterRemoval(s, r, message, isErr, v2Removals{})
}

// v2Removals lists what a request has just deleted from the download list.
// The engine, aMule and a running HTTP download can take a moment to drop an
// item: the answer leaves it out, so the row does not come back for a tick and
// the "Scarico" counter follows at once.
type v2Removals struct {
	Torrents map[string]struct{}
	HTTP     map[string]struct{}
	Ed2k     map[string]struct{}
}

func (r v2Removals) Empty() bool {
	return len(r.Torrents) == 0 && len(r.HTTP) == 0 && len(r.Ed2k) == 0
}

// v2RemovedKeys builds the lookup set of the removed identifiers, lower-cased
// like the hashes and ids the interface uses.
func v2RemovedKeys(keys ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key = strings.ToLower(strings.TrimSpace(key)); key != "" {
			set[key] = struct{}{}
		}
	}
	return set
}

// dataWithoutRemoved drops the removed items from the snapshot the table is
// about to render: what is derived from it (order, counter, state chips) is
// then already right.
func dataWithoutRemoved(data uiTorrentsData, gone v2Removals) uiTorrentsData {
	if gone.Empty() {
		return data
	}
	if len(gone.Torrents) > 0 {
		rows := make([]uiTorrentRow, 0, len(data.Rows))
		for _, row := range data.Rows {
			if _, removed := gone.Torrents[strings.ToLower(strings.TrimSpace(row.Hash))]; !removed {
				rows = append(rows, row)
			}
		}
		data.Rows = rows
		data.Count = len(rows)
	}
	if len(gone.HTTP) > 0 {
		items := make([]ComicDownload, 0, len(data.HTTPDownloads))
		for _, item := range data.HTTPDownloads {
			if _, removed := gone.HTTP[strings.ToLower(strings.TrimSpace(item.ID))]; !removed {
				items = append(items, item)
			}
		}
		data.HTTPDownloads = items
	}
	if len(gone.Ed2k) > 0 {
		items := make([]uiEd2kRow, 0, len(data.Ed2kDownloads))
		for _, item := range data.Ed2kDownloads {
			if _, removed := gone.Ed2k[strings.ToLower(strings.TrimSpace(item.Hash))]; !removed {
				items = append(items, item)
			}
		}
		data.Ed2kDownloads = items
	}
	return data
}

// v2TorrentsViewFromAfterRemoval renders the download list leaving out what
// the request has just deleted.
func v2TorrentsViewFromAfterRemoval(s *AppState, r *http.Request, message string, isErr bool, gone v2Removals) v2TorrentsView {
	data := dataWithoutRemoved(uiTorrentsDataFrom(s), gone)

	sortKey := strings.TrimSpace(r.FormValue("sort"))
	dir := strings.TrimSpace(r.FormValue("dir"))
	if click := strings.TrimSpace(r.FormValue("sort_click")); click != "" {
		if click == sortKey {
			dir = v2FlipDir(dir)
		} else {
			dir = "asc"
		}
		sortKey = click
	}
	if !v2ValidSort(sortKey) {
		sortKey = "name"
	}
	if dir != "desc" {
		dir = "asc"
	}
	filter := r.FormValue("filter")
	rows := v2FilterRows(data.Rows, filter)
	tagFilter := strings.TrimSpace(r.FormValue("tag_filter"))
	if tagFilter != "" {
		filtered := rows[:0]
		for _, row := range rows {
			matched := tagFilter == "__none__" && len(row.Tags) == 0
			if tagFilter != "__none__" {
				for _, tag := range row.Tags {
					if strings.EqualFold(strings.TrimSpace(tag), tagFilter) {
						matched = true
						break
					}
				}
			}
			if matched {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	stateFilter := strings.TrimSpace(r.FormValue("state_pick"))
	if stateFilter == "" {
		stateFilter = strings.TrimSpace(r.FormValue("state_filter"))
	}
	if stateFilter == "all" || !v2ValidStateGroup(stateFilter) {
		stateFilter = ""
	}
	stateChips := v2StateChips(rows, stateFilter)
	if stateFilter != "" {
		filtered := rows[:0]
		for _, row := range rows {
			if v2RowInStateGroup(row, stateFilter) {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	// Only the chrome around the table is needed here: the torrent snapshot is
	// already in `data`, and asking for the whole page would list the engine and
	// sort again on every poll.
	settings := uiDownloadsChromeFor(s, latestConfig(s))
	auto := r.FormValue("auto")
	if auto == "" {
		auto = r.FormValue("auto_state")
	}
	// Keep the live download list updating on first entry. The explicit `0`
	// value from the Auto button is still respected and disables polling.
	autoEnabled := auto == "" || auto == "1"
	entries := v2DownloadEntries(rows, data.HTTPDownloads, data.Ed2kDownloads)
	v2SortDownloadEntries(entries, sortKey, dir)
	return v2TorrentsView{
		Rows:                rows,
		HTTPDownloads:       data.HTTPDownloads,
		Ed2kDownloads:       data.Ed2kDownloads,
		Entries:             entries,
		Ed2kEnabled:         data.Ed2kEnabled,
		Count:               data.Count,
		UpdatedAt:           data.UpdatedAt,
		Sort:                sortKey,
		Dir:                 dir,
		Filter:              filter,
		Auto:                autoEnabled,
		Columns:             v2TorrentColumns,
		TagOptions:          uiDownloadTagOptions(s, latestConfig(s)),
		TagFilter:           tagFilter,
		StateFilter:         stateFilter,
		StateChips:          stateChips,
		Totals:              v2SessionTotalsFrom(s),
		Speed:               settings.Speed,
		AutoRemoveCompleted: settings.AutoRemoveCompleted,
		Message:             message,
		Error:               isErr,
	}
}

// V2DownloadsRowsPartial refreshes only the rows of the download list: the 5 s
// tick no longer rebuilds the filter, the sort menu and the tools above, so the
// list updates in place without the toolbar flickering and without taking the
// focus away from the filter. The counters that live outside travel with the
// answer as out-of-band fragments.
func V2DownloadsRowsPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/?view=downloads", http.StatusSeeOther)
		return
	}
	view := v2TorrentsViewFrom(s, r, "", false)
	view.Partial = true
	v2RenderPlus(w, http.StatusOK, "v2_download_rows", view, s, v2NavDownloadsBadgeOOB(s, v2Removals{}))
}

// V2DownloadsTable is the single POST endpoint the torrent table form talks to.
func V2DownloadsTable(w http.ResponseWriter, r *http.Request, s *AppState) {
	var message string
	var isErr bool
	gone := v2Removals{}
	switch {
	case r.FormValue("row_action") != "":
		message, isErr = v2TorrentRowAction(s, r.FormValue("row_action"))
	case r.FormValue("http_action") != "":
		action := r.FormValue("http_action")
		message, isErr = v2HTTPAction(action)
		if kind, id, ok := strings.Cut(action, ":"); ok && kind == "remove" && !isErr {
			gone.HTTP = v2RemovedKeys(id)
		}
	case r.FormValue("ed2k_action") != "":
		action := r.FormValue("ed2k_action")
		message, isErr = v2Ed2kAction(latestConfig(s), action)
		if kind, hash, ok := strings.Cut(action, ":"); ok && kind == "remove" && !isErr {
			gone.Ed2k = v2RemovedKeys(hash)
		}
	case r.FormValue("bulk") != "":
		var removed []string
		message, isErr, removed = v2TorrentBulkAction(s, r, r.FormValue("bulk"))
		if !isErr && len(removed) > 0 {
			gone.Torrents = v2RemovedKeys(removed...)
		}
	}
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/?view=downloads", http.StatusSeeOther)
		return
	}
	view := v2TorrentsViewFromAfterRemoval(s, r, message, isErr, gone)
	view.Partial = true
	v2RenderPlus(w, http.StatusOK, "v2_torrents_wrap", view, s, v2NavDownloadsBadgeOOB(s, gone))
}

func v2TorrentRowAction(s *AppState, value string) (string, bool) {
	action, hash, ok := strings.Cut(value, ":")
	if !ok || hash == "" {
		return "azione non valida", true
	}
	engine := s.activeEngine()
	switch action {
	case "pause":
		if _, err := engine.Pause(hash); err != nil {
			return "pausa non riuscita: " + err.Error(), true
		}
		return "torrent in pausa", false
	case "resume":
		if _, err := engine.Resume(hash); err != nil {
			return "ripresa non riuscita: " + err.Error(), true
		}
		return "torrent ripreso", false
	case "recheck":
		if ok, err := engine.ForceRecheck(hash); err != nil || !ok {
			return "recheck non avviato", true
		}
		return "recheck avviato", false
	case "reannounce":
		if _, err := engine.Reannounce(hash); err != nil {
			return "riannuncio non riuscito: " + err.Error(), true
		}
		return "riannuncio inviato", false
	}
	return "azione sconosciuta: " + action, true
}

func v2HTTPAction(value string) (string, bool) {
	action, id, ok := strings.Cut(value, ":")
	if !ok || id == "" {
		return "azione HTTP non valida", true
	}
	switch action {
	case "pause":
		if !PauseHTTPDownload(id) {
			return "pausa HTTP non riuscita", true
		}
		return "download HTTP in pausa", false
	case "resume":
		if !ResumeHTTPDownload(id) {
			return "ripresa HTTP non riuscita", true
		}
		return "download HTTP ripreso", false
	case "remove":
		if !CancelHTTPDownload(id, false) {
			return "rimozione HTTP non riuscita", true
		}
		return "download HTTP rimosso", false
	}
	return "azione HTTP sconosciuta: " + action, true
}

func v2Ed2kAction(cfg *Config, value string) (string, bool) {
	action, hash, ok := strings.Cut(value, ":")
	if !ok || hash == "" {
		return "azione eD2k non valida", true
	}
	if err := Ed2kDownloadAction(cfg, action, hash); err != nil {
		return "azione eD2k non riuscita: " + err.Error(), true
	}
	switch action {
	case "pause":
		return "download eD2k in pausa", false
	case "resume":
		return "download eD2k ripreso", false
	}
	return "download eD2k rimosso", false
}

func v2TorrentBulkAction(s *AppState, r *http.Request, action string) (string, bool, []string) {
	hashes := r.Form["hash"]
	if len(hashes) == 0 {
		return "nessun torrent selezionato", true, nil
	}
	// The tag menu sends "tag:<name>" ("tag:__new__" for the new-tag field);
	// plain "tag" with a separate "tag" field is still accepted.
	tag := ""
	if name, ok := strings.CutPrefix(action, "tag:"); ok {
		action, tag = "tag", name
	} else if action == "tag" {
		tag = r.FormValue("tag")
	}
	tag = strings.TrimSpace(tag)
	if action == "tag" && tag == "__new__" {
		tag = strings.TrimSpace(r.FormValue("new_tag"))
		if tag == "" {
			return "scrivi il nome del nuovo tag", true, nil
		}
		catalogBody, _ := json.Marshal(map[string]string{"tag": tag})
		v2InternalJSON(s, http.MethodPost, "/api/download-tags", nil, catalogBody)
	}
	engine := s.activeEngine()
	done := 0
	removed := make([]string, 0, len(hashes))
	// The names are read before the removal: the engine stops listing the
	// torrent at once, and the one line that reports the whole batch needs them.
	type removalInfo struct {
		name, state string
		hasMetadata bool
	}
	names := make(map[string]removalInfo, len(hashes))
	if action == "remove" {
		for _, hash := range hashes {
			name, state, hasMetadata := manualTorrentRemovalInfo(s, hash)
			names[strings.ToLower(strings.TrimSpace(hash))] = removalInfo{name: name, state: state, hasMetadata: hasMetadata}
		}
	}
	for _, hash := range hashes {
		switch action {
		case "pause":
			if _, err := engine.Pause(hash); err == nil {
				done++
			}
		case "resume":
			if _, err := engine.Resume(hash); err == nil {
				done++
			}
		case "recheck":
			if ok, err := engine.ForceRecheck(hash); err == nil && ok {
				done++
			}
		case "remove":
			// The same path as the trash dialog: it marks the download as
			// removed and keeps the files. The log line is written below, once
			// for the whole selection.
			key := strings.ToLower(strings.TrimSpace(hash))
			if ok, err := safeRemoveTorrent(s, latestConfig(s), hash, false, false); err == nil && ok {
				done++
				removed = append(removed, key)
			}
		case "unpin":
			if raw, status := v2InternalJSON(s, http.MethodPost, "/api/torrents/unpin", nil, []byte(`{}`)); status < 400 && raw != nil {
				done++
			}
		case "tag", "untag":
			value := tag
			if action == "untag" {
				value = ""
			}
			if err := s.db.SetTorrentTag(hash, value); err == nil {
				done++
			}
		}
	}
	if action == "remove" && len(removed) > 0 {
		if len(removed) == 1 {
			info := names[removed[0]]
			logManualTorrentRemoval(removed[0], "its files are kept", info.name, info.state, info.hasMetadata)
		} else {
			labels := make([]string, 0, len(removed))
			for _, hash := range removed {
				labels = append(labels, names[hash].name)
			}
			logging.Info(fmt.Sprintf("🗑️ You removed %s from the download list; their files are kept (%s)",
				countLabel(len(removed), "torrent", "torrents"), strings.Join(labels, ", ")))
		}
	}
	return fmt.Sprintf("%s: %d/%d torrent", action, done, len(hashes)), false, removed
}

type v2DetailTab struct {
	ID, Label string
	Active    bool
}

type v2KV struct {
	Label, Value, Hint string
	// Wrap shows a long value (a magnet) on the whole width of the grid,
	// wrapped on a few lines instead of cut to one; Note follows it.
	Wrap bool
	Note string
}

// v2AvailCell is one cell of the availability bar: done (nothing needed),
// none (no connected peer has a needed piece) or avail, with an opacity that
// grows with the number of holders.
type v2AvailCell struct {
	Class   string
	Op      string
	Holders int
}

// v2AvailCells maps the engine's per-stretch holder counts to bar cells, with
// the same shading as the daemon's own page.
func v2AvailCells(avail *TorrentPieceAvailability) []v2AvailCell {
	out := make([]v2AvailCell, len(avail.Cells))
	for index, fewest := range avail.Cells {
		switch {
		case fewest < 0:
			out[index] = v2AvailCell{Class: "done", Op: "1", Holders: -1}
		case fewest == 0:
			out[index] = v2AvailCell{Class: "none", Op: "1"}
		default:
			most := avail.Most
			if most < 1 {
				most = 1
			}
			op := math.Min(0.3+0.7*float64(fewest)/float64(most), 1)
			out[index] = v2AvailCell{Class: "avail", Op: strconv.FormatFloat(op, 'f', 2, 64), Holders: fewest}
		}
	}
	return out
}

// v2PieceRun is one run of consecutive pieces sharing a state, with the width
// (percentage) used to draw the piece map.
type v2PieceRun struct {
	Begin int
	End   int
	State string
	Pct   string
}

type v2DetailView struct {
	Hash     string
	Name     string
	Tab      string
	Torrent  models.TorrentView
	Magnet   string
	NoRename bool
	Tabs     []v2DetailTab
	General  []v2KV
	Trackers []models.TrackerView
	// AnnounceInFlight counts the trackers of this torrent waiting for a
	// reply; AnnounceMedianMs is the median of their own medians, so one slow
	// tracker does not decide the figure.
	AnnounceInFlight int
	AnnounceMedianMs int64
	Files            []models.FileView
	Peers            []models.PeerView
	// PeerCountries: some peer carries a country, credited to DB-IP.
	PeerCountries bool
	// AcqID is the short acquisition ID printed in the log (`acq: 7f3a2c`).
	AcqID string
	// History is the stored story of this download (tab "history").
	History []AcquisitionEvent
	// Pieces is the piece map for backends that report it (gx-torrent).
	Pieces      []v2PieceRun
	PieceCount  int
	PiecesDone  int
	PiecesReady bool
	// Avail is the availability bar of the Pieces tab (gx-torrent only).
	Avail []v2AvailCell
	// AvailMissing counts the needed pieces no connected peer has.
	AvailMissing int
	AvailKnown   bool
	// Speed is the Speed tab's chart of this torrent.
	Speed v2TorrentSpeedView
	Error string
	// Subtitles is the active-torrent subtitle browser state.
	Subtitles v2TorrentSubtitlesView
	// TabError explains why a tab is empty (engine unreachable, unsupported).
	TabError string
	// Notice is the toast shown after a detail action: saving a tab must not
	// look like nothing happened.
	Notice *v2ActionNotice
	Caps   v2DetailCaps
}

// v2DetailCaps tells the detail form which controls the active engine
// supports, so it never offers an action that can only fail.
type v2DetailCaps struct {
	Backend      string
	SuperSeeding bool
	WebSeeds     bool
	RateLimits   bool
	Connections  bool
	// PeerOptions: bandwidth share and DHT/PEX/LSD switches per torrent.
	PeerOptions bool
	// Pieces: the engine can report per-piece diagnostics.
	Pieces bool
	// FileLevels: priority levels; without it only skip/download.
	FileLevels bool
	// FileNote is shown above the file list.
	FileNote string
	// LimitsNote is shown in the limits tab.
	LimitsNote string
}

// v2DetailCapsFor derives the detail-tab capabilities from capabilityLevels
// (torrent_engine.go), the single source of truth: so the tab controls can never
// drift from the parity matrix the API and the READMEs expose. Only the
// human-readable notes are per engine.
func v2DetailCapsFor(backend string) v2DetailCaps {
	matrix := CapabilityMatrix(backend)
	if len(matrix) == 0 {
		// Unknown/empty backend: keep the historical default (gx-torrent)
		// instead of hiding every control.
		matrix = CapabilityMatrix(BackendGxTorrent)
	}
	available := func(name string) bool {
		level := matrix[name]
		return level == "full" || level == "partial"
	}
	caps := v2DetailCaps{
		Backend:      v2DetailBackendLabel(backend),
		SuperSeeding: available("super_seeding"),
		WebSeeds:     available("web_seeds"),
		Pieces:       available("piece_diagnostics"),
		RateLimits:   available("limits"),
		Connections:  available("connections"),
		PeerOptions:  available("peer_options"),
		FileLevels:   available("file_priorities"),
	}
	switch backend {
	case BackendGxTorrent:
		caps.FileNote = "gx-torrent scarica per primi i file ad alta priorità; cambiare la selezione (salta/scarica) riavvia il torrent per un attimo."
		caps.LimitsNote = "I limiti valgono per questo torrent: -1 usa il limite globale, 0 è illimitato."
	case BackendQbittorrent:
		caps.LimitsNote = "qBittorrent non ha connessioni e slot di upload per singolo torrent: si impostano solo globalmente."
	}
	return caps
}

// v2DetailBackendLabel is the display name of a backend in the detail view.
func v2DetailBackendLabel(backend string) string {
	switch backend {
	case BackendGxTorrent:
		return "gx-torrent"
	case BackendQbittorrent:
		return "qBittorrent-nox"
	default:
		return backend
	}
}

// v2RealTrackers drops the "** [DHT] **"-style meta rows qBittorrent reports
// next to the real trackers: they are not tracker entries and cannot be
// edited or removed.
func v2RealTrackers(trackers []models.TrackerView) []models.TrackerView {
	out := make([]models.TrackerView, 0, len(trackers))
	for _, tracker := range trackers {
		if strings.HasPrefix(strings.TrimSpace(tracker.URL), "**") {
			continue
		}
		out = append(out, tracker)
	}
	return out
}

// v2TrackerInputs turns the engine's tracker list into the payload of the
// trackers endpoint, keeping each tier and dropping duplicates.
func v2TrackerInputs(trackers []models.TrackerView) []TrackerEntryInput {
	entries := make([]TrackerEntryInput, 0, len(trackers))
	seen := map[string]struct{}{}
	for _, tracker := range v2RealTrackers(trackers) {
		value := strings.TrimSpace(tracker.URL)
		if value == "" {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		entries = append(entries, TrackerEntryInput{Tier: int32(tracker.Tier), Url: value})
	}
	return entries
}

func v2FindTorrent(s *AppState, hash string) (models.TorrentView, bool) {
	for _, torrent := range s.activeEngine().List() {
		if strings.EqualFold(torrent.Hash, hash) {
			return torrent, true
		}
	}
	return models.TorrentView{}, false
}

// v2PiecesLabel renders "available / total (pct%)" for the piece counters, or
// an empty string when the engine did not report the total.
func v2PiecesLabel(available, total int) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("%d / %d (%.1f%%)", available, total, float64(available)*100/float64(total))
}

// v2UnixTimeLabel formats a Unix timestamp as a local date and time, or an
// empty string for the "unknown" zero value.
func v2UnixTimeLabel(seconds int64) string {
	if seconds <= 0 {
		return ""
	}
	return time.Unix(seconds, 0).Local().Format("02/01/2006 15:04")
}

func v2DetailViewFrom(s *AppState, hash, tab string) v2DetailView {
	view := v2DetailView{Hash: hash, Tab: tab, Caps: v2DetailCapsFor(s.activeEngine().Name())}
	view.Subtitles.Hash = hash
	view.Subtitles.Languages = "all"
	view.Subtitles.LanguageOptions = v2SubtitleLanguages("all")
	view.Subtitles.Enabled = settingTruthy(latestConfig(s).Settings[subtitleSettingEnabled])
	view.Tabs = []v2DetailTab{
		{ID: "general", Label: "Generale"}, {ID: "trackers", Label: "Tracker"},
		{ID: "files", Label: "Contenuto"},
	}
	if view.Subtitles.Enabled {
		view.Tabs = append(view.Tabs, v2DetailTab{ID: "subtitles", Label: "Sottotitoli"})
	}
	view.Tabs = append(view.Tabs,
		v2DetailTab{ID: "peers", Label: "Peers"}, v2DetailTab{ID: "limits", Label: "Limiti"},
		v2DetailTab{ID: "storage", Label: "Storage"},
	)
	// The per-piece tab needs both the matrix (piece_diagnostics) and the
	// engine's implementation, so the API and the UI never disagree.
	if view.Caps.Pieces {
		if _, ok := s.activeEngine().(TorrentPieceInspector); ok {
			view.Tabs = append(view.Tabs, v2DetailTab{ID: "pieces", Label: "Pezzi"})
		}
	}
	view.Tabs = append(view.Tabs, v2DetailTab{ID: "speed", Label: "Velocità"}, v2DetailTab{ID: "history", Label: "Storia"})
	view.AcqID = logging.AcqID(hash)
	for index := range view.Tabs {
		view.Tabs[index].Active = view.Tabs[index].ID == tab
	}
	torrent, ok := v2FindTorrent(s, hash)
	if !ok {
		view.Error = "torrent non trovato nella sessione"
		return view
	}
	view.Name = torrent.Name
	view.Torrent = torrent
	magnet := ""
	if meta, err := s.db.TorrentMeta(hash); err == nil && meta != nil {
		magnet = meta.Release.Magnet
	}
	// A torrent added from a .torrent file, or restored after a migration, has
	// no stored release: the magnet is rebuilt from the hash, the name and the
	// trackers so the detail page can always offer it.
	if !strings.HasPrefix(magnet, "magnet:") {
		magnet = torrentMagnet(s, hash, torrent.Name, torrent.MagnetXTH)
	}
	noRename, _ := s.db.TorrentNoRename(hash)
	view.NoRename = noRename
	view.Magnet = magnet
	archived := false
	if processed, err := s.db.TorrentProcessed(hash); err == nil && processed != nil && strings.TrimSpace(*processed) != "" {
		archived = true
	}
	// A comic is archived by its own pipeline (comics_torrents).
	if !archived && s.comics.CompletedTorrents([]string{hash})[strings.ToLower(hash)] {
		archived = true
	}
	isCompleted := archived
	if !isCompleted {
		if status, err := s.db.TorrentStatus(hash); err == nil && status != nil && *status == "completed" {
			isCompleted = true
		}
	}
	stateLabel := uiStateLabel(torrent.State)
	progressVal := torrent.Progress
	doneVal := torrent.TotalDone
	if isCompleted {
		progressVal = 100.0
		if torrent.TotalSize > 0 && doneVal < torrent.TotalSize {
			doneVal = torrent.TotalSize
		}
		if torrent.State == "paused" {
			stateLabel = "Completato"
			if archived {
				stateLabel = "Completato · archiviato"
			}
		}
	}
	// The engine's disk guard holds the download until the folder has space:
	// the drawer says why, exactly as the row does.
	if torrent.DiskWait && torrent.State == "paused" && !isCompleted {
		stateLabel = "In attesa di spazio"
	}
	view.General = []v2KV{
		{Label: "Stato", Value: stateLabel, Hint: "Stato del torrent nella sessione: in download, in seed, in pausa, in verifica o in errore. Lo decide il motore torrent."},
		{Label: "Progresso", Value: fmt.Sprintf("%.1f%%", progressVal), Hint: "Percentuale dei dati verificati sul totale del torrent. I file saltati non contano."},
		{Label: "Dimensione", Value: logging.HumanBytesI64(torrent.TotalSize), Hint: "Dimensione totale dei file dichiarata dai metadata del torrent."},
		{Label: "Scaricato", Value: logging.HumanBytesI64(doneVal), Hint: "Byte già scaricati e verificati per questo torrent. Su un torrent completato coincide con la dimensione."},
		{Label: "Download totale", Value: logging.HumanBytesI64(torrent.AllTimeDownload), Hint: "Byte scaricati da quando il torrent è stato aggiunto, anche quelli poi persi o riscaricati."},
		{Label: "Caricato", Value: logging.HumanBytesI64(torrent.AllTimeUpload), Hint: "Byte caricati verso i peer da quando il torrent è stato aggiunto."},
		{Label: "Ratio", Value: fmt.Sprintf("%.2f", uiTorrentRatio(torrent.AllTimeUpload, torrent.AllTimeDownload, doneVal, torrent.TotalSize)), Hint: "Rapporto tra caricato e scaricato: 1,00 significa che hai condiviso quanto hai scaricato. Per un torrent completato si usa la dimensione come denominatore."},
		{Label: "↓ / ↑", Value: logging.HumanRate(saturatingInt64(torrent.DownloadRate)) + " / " + logging.HumanRate(saturatingInt64(torrent.UploadRate)), Hint: "Velocità istantanea di download e upload di questo torrent, non della sessione intera."},
		{Label: "Peer / Seed", Value: fmt.Sprintf("%d / %d", torrent.NumPeers, torrent.NumSeeds), Hint: "Peer attualmente connessi a questo torrent e, tra loro, quanti hanno già tutti i pezzi (seed)."},
		{Label: "Sciame (seed / peer)", Value: v2SwarmLabel(torrent.NumComplete, torrent.NumIncomplete), Hint: "Seed e peer conosciuti dai tracker e dal DHT per questo torrent; non sono necessariamente connessi."},
		{Label: "Posizione coda", Value: fmt.Sprintf("%d", torrent.QueuePosition), Hint: "Posizione nella coda dei download. -1 o 0 significa che non è in coda: è in esecuzione, in pausa o completato."},
		{Label: "Rete", Value: v2NetworkLabel(torrent.Network), Hint: "Rete di acquisizione del file: BitTorrent oppure eD2k."},
		{Label: "Fonti", Value: fmt.Sprintf("%d", torrent.Sources), Hint: "Numero di fonti eD2k che condividono il file. Per i torrent BitTorrent è 0."},
		{Label: "Metadata", Value: ternaryString(torrent.HasMetadata, "presenti", "in attesa"), Hint: "Se il client ha già i metadata del torrent (nome, file e pezzi). Per un magnet possono arrivare dopo."},
		{Label: "Versione torrent", Value: torrent.TorrentVersion, Hint: "Formato dei metadata: v1 (SHA-1), v2 (SHA-256) o ibrido v1+v2."},
		{Label: "Auto-gestito", Value: v2AutoManagedLabel(torrent), Hint: "Se la coda può avviare, fermare o ruotare il torrent da sola in base ai limiti e alla configurazione."},
		{Label: "Percorso di salvataggio", Value: torrent.SavePath, Hint: "Cartella in cui il client scrive i file di questo torrent."},
		{Label: "Tracker corrente", Value: torrent.CurrentTracker, Hint: "Ultimo tracker a cui il client ha inviato un annuncio. Vuoto se nessun tracker ha risposto."},
		{Label: "Non rinominare", Value: fmt.Sprintf("%t", noRename), Hint: "Se attivo, Gextto non rinomina i file di questo torrent quando li archivia in libreria."},
		{Label: "Magnet", Value: magnet, Hint: "Link magnet del torrent: contiene l'infohash e i tracker e serve per aggiungerlo altrove.", Wrap: true, Note: "Qui ne vedi l'inizio: per il link completo usa «Copia magnet» qui sotto."},
		{Label: "ID acquisizione", Value: view.AcqID, Hint: "Identificatore breve con cui il log marca le righe di questo download: usalo per filtrarle."},
	}
	if torrent.Error != "" {
		view.General = append(view.General, v2KV{Label: "Errore", Value: torrent.Error, Hint: "Ultimo errore riportato dal motore torrent per questo download."})
	}
	// While the files are re-checked on disk the download percentage stands
	// still: put the check progress right under it, so the drawer moves too.
	if torrent.State == "checking_files" && torrent.PiecesTotal > 0 {
		checked := clampInt(torrent.PiecesChecked, 0, torrent.PiecesTotal)
		check := v2KV{
			Label: "Verifica file",
			Value: fmt.Sprintf("%d%% · %d/%d pezzi", checked*100/torrent.PiecesTotal, checked, torrent.PiecesTotal),
			Hint:  "Percentuale dei pezzi già riletti e verificati sul disco: avanza mentre il torrent è in «Verifica file».",
		}
		view.General = append(view.General[:2], append([]v2KV{check}, view.General[2:]...)...)
	}
	// BEP 38: show the collection/similar hints only when the torrent has some,
	// so the common torrent keeps its short general list.
	if len(torrent.Collections) > 0 {
		view.General = append(view.General, v2KV{Label: "Collezioni BEP 38", Value: strings.Join(torrent.Collections, ", "), Hint: "Collezioni a cui il torrent appartiene secondo i metadata BEP 38, per esempio una serie TV."})
	}
	if len(torrent.Similar) > 0 {
		view.General = append(view.General, v2KV{Label: "Torrent simili BEP 38", Value: fmt.Sprintf("%d", len(torrent.Similar)), Hint: "Torrent collegati da BEP 38, per esempio altre puntate della stessa serie."})
	}
	view.General = append(view.General, v2KV{Label: "Motore", Value: view.Caps.Backend, Hint: "Motore torrent che sta gestendo questo download: gx-torrent o qBittorrent-nox."})
	// Engine statistics. gx-core's own page shows them and the detail must not
	// hide them: ETA and the added/completed dates come from qBittorrent too,
	// while the piece and disk counters are gx-torrent only.
	if torrent.EtaSeconds > 0 {
		view.General = append(view.General, v2KV{Label: "Tempo rimanente", Value: logging.HumanDuration(torrent.EtaSeconds), Hint: "Stima del tempo necessario a completare il download con la velocità attuale."})
	}
	if view.Caps.Backend == "gx-torrent" {
		private := "no"
		if torrent.Private {
			private = "sì"
		}
		view.General = append(view.General,
			v2KV{Label: "Privato", Value: private, Hint: "Torrent privato: i peer si trovano solo tramite il tracker e lo scambio DHT/PEX è disattivato."},
			v2KV{Label: "Numero file", Value: fmt.Sprintf("%d", torrent.FileCount), Hint: "Numero di file contenuti nel torrent."},
			v2KV{Label: "Pezzi disponibili", Value: v2PiecesLabel(torrent.PiecesAvailable, torrent.PiecesTotal), Hint: "Pezzi che almeno un peer connesso dichiara di avere, sul totale dei pezzi."},
			v2KV{Label: "Pezzi completati", Value: fmt.Sprintf("%d", torrent.PiecesHave), Hint: "Pezzi già scaricati e verificati per questo torrent."},
			v2KV{Label: "Dimensione pezzo", Value: logging.HumanBytesI64(torrent.PieceLength), Hint: "Dimensione di ogni pezzo: il client scarica e verifica i dati a blocchi di questa dimensione."},
			v2KV{Label: "Sprecato", Value: logging.HumanBytesI64(torrent.Wasted), Hint: "Byte scaricati ma scartati perché non superavano la verifica o appartenevano a pezzi duplicati."},
			v2KV{Label: "Allocato su disco", Value: logging.HumanBytesI64(torrent.Allocated), Hint: "Spazio riservato su disco per i file del torrent; con la preallocazione attiva è la dimensione piena."},
		)
	}
	if torrent.AddedAt > 0 {
		view.General = append(view.General, v2KV{Label: "Aggiunto", Value: v2UnixTimeLabel(torrent.AddedAt), Hint: "Data e ora in cui il torrent è stato aggiunto alla sessione."})
	}
	if torrent.CompletedAt > 0 {
		view.General = append(view.General, v2KV{Label: "Completato", Value: v2UnixTimeLabel(torrent.CompletedAt), Hint: "Data e ora in cui il torrent è stato completato e verificato."})
	}
	for index := range view.General {
		if strings.TrimSpace(view.General[index].Value) == "" {
			view.General[index].Value = "—"
		}
	}
	var tabErr error
	switch tab {
	case "trackers":
		var trackers []models.TrackerView
		trackers, _, tabErr = s.activeEngine().Trackers(hash)
		view.Trackers = v2RealTrackers(trackers)
		medians := []int64{}
		for _, tracker := range view.Trackers {
			if tracker.Waiting {
				view.AnnounceInFlight++
			}
			if tracker.MedianAnnounceMs > 0 {
				medians = append(medians, tracker.MedianAnnounceMs)
			}
		}
		view.AnnounceMedianMs = v2MedianInt64(medians)
	case "files":
		view.Files, _, tabErr = s.activeEngine().Files(hash)
		// The names come from the torrent: what the table shows is what the
		// file is, with a right-to-left override or a zero-width space written
		// out instead of allowed to disguise the extension.
		for i := range view.Files {
			view.Files[i].Path = display.Text(view.Files[i].Path)
		}
	case "subtitles":
		if view.Subtitles.Enabled {
			view.Subtitles.Files, tabErr = v2SubtitleVideoFiles(s, hash)
			if len(view.Subtitles.Files) > 0 {
				view.Subtitles.FileIndex = view.Subtitles.Files[0].Index
			}
		}
	case "peers":
		view.Peers, _, tabErr = s.activeEngine().Peers(hash)
		for i := range view.Peers {
			if view.Peers[i].Country != "" {
				view.PeerCountries = true
			}
			view.Peers[i].Port = v2PeerPort(view.Peers[i].Address)
			view.Peers[i].Contribution = v2PeerContribution(view.Peers[i], view.Torrent.TotalSize)
		}
	case "history":
		var historyErr error
		if view.History, historyErr = s.db.AcquisitionEvents(hash); historyErr != nil {
			view.TabError = uiTextf(s, "Storia non disponibile: %s", historyErr.Error())
		}
	case "speed":
		view.Speed = v2TorrentSpeedViewFrom(s.rate_history.torrentSamples(hash), time.Now())
	case "pieces":
		if inspector, ok := s.activeEngine().(TorrentPieceInspector); ok {
			var runs []TorrentPieceRun
			if mapper, ok := s.activeEngine().(TorrentPieceMapper); ok {
				var avail *TorrentPieceAvailability
				runs, avail, _, tabErr = mapper.PieceMap(hash)
				if avail != nil {
					view.Avail, view.AvailMissing, view.AvailKnown = v2AvailCells(avail), avail.Missing, true
				}
			} else {
				runs, _, tabErr = inspector.PieceRuns(hash)
			}
			total := 0
			for _, run := range runs {
				total += run.End - run.Begin + 1
			}
			view.PieceCount = total
			view.PiecesReady = total > 0
			for _, run := range runs {
				length := run.End - run.Begin + 1
				pct := "0"
				if total > 0 {
					pct = strconv.FormatFloat(float64(length)*100/float64(total), 'f', 3, 64)
				}
				view.Pieces = append(view.Pieces, v2PieceRun{Begin: run.Begin, End: run.End, State: run.State, Pct: pct})
				if run.State == "have" {
					view.PiecesDone += length
				}
			}
		}
	}
	if tabErr != nil {
		view.TabError = uiTextf(s, "Il motore non ha risposto: %s", tabErr.Error())
	}
	return view
}

// The values of the "Auto-gestito" row: Italian catalog keys, translated with
// the rest of the page, naming what controls a torrent's scheduling.
const (
	v2SchedManaged = "gestito dalla coda"       // the queue owns it
	v2SchedPaused  = "in pausa"                 // stopped, outside the queue
	v2SchedParked  = "parcheggiato (in stallo)" // set aside by the stall handling
	v2SchedPinned  = "forzato fuori coda"       // force-started (pin/force start)
)

// v2AutoManagedLabel names what controls a torrent's scheduling, so the detail
// tab never shows a bare "no" that looks like the torrent left the queue.
func v2AutoManagedLabel(torrent models.TorrentView) string {
	switch {
	case torrent.Pinned:
		return v2SchedPinned
	case torrent.AutoManaged:
		return v2SchedManaged
	case torrent.Stalled:
		return v2SchedParked
	case v2TorrentRunning(torrent.State):
		// Not auto-managed but still running: a force start the engine did not
		// flag explicitly (libtorrent clears auto_managed on a pin).
		return v2SchedPinned
	default:
		// Paused, queued, checking or in error and outside the queue: it does
		// not run until someone resumes it.
		return v2SchedPaused
	}
}

// v2TorrentRunning reports the states in which a torrent actually transfers.
func v2TorrentRunning(state string) bool {
	switch state {
	case "downloading", "downloading_metadata", "seeding", "stalled", "finished":
		return true
	}
	return false
}

// v2SwarmLabel shows the tracker scrape, "n/d" when no tracker answered.
func v2SwarmLabel(seeds, peers int) string {
	if seeds < 0 && peers < 0 {
		return "n/d"
	}
	format := func(value int) string {
		if value < 0 {
			return "?"
		}
		return strconv.Itoa(value)
	}
	return format(seeds) + " / " + format(peers)
}

// V2DownloadsDetail renders the whole detail modal.
func V2DownloadsDetail(w http.ResponseWriter, r *http.Request, s *AppState) {
	tab := r.FormValue("tab")
	if tab == "" {
		tab = "general"
	}
	v2Render(w, http.StatusOK, "v2_detail_modal", v2DetailViewFrom(s, r.FormValue("hash"), tab), s)
}

// V2DownloadsDetailPanel renders only the tab panel.
func V2DownloadsDetailPanel(w http.ResponseWriter, r *http.Request, s *AppState) {
	tab := r.FormValue("tab")
	if tab == "" {
		tab = "general"
	}
	v2Render(w, http.StatusOK, "v2_detail_panel", v2DetailViewFrom(s, r.FormValue("hash"), tab), s)
}

// V2DownloadsDetailAction keeps all torrent-detail mutations inside the v2
// modal. The browser submits ordinary form fields; this handler translates them
// into the existing JSON API payloads and returns the refreshed active tab.
func V2DownloadsDetailAction(w http.ResponseWriter, r *http.Request, s *AppState) {
	hash := strings.TrimSpace(r.FormValue("hash"))
	op := strings.TrimSpace(r.FormValue("op"))
	tab := strings.TrimSpace(r.FormValue("tab"))
	if tab == "" {
		tab = "general"
	}
	if hash == "" {
		http.Error(w, "torrent mancante", http.StatusBadRequest)
		return
	}
	path := ""
	body := []byte(r.FormValue("body"))
	if len(body) == 0 {
		body = []byte(`{}`)
	}
	switch op {
	case "no_rename", "reannounce", "restart", "mark_failed", "super-seeding":
		path = "/api/torrents/" + url.PathEscape(hash) + "/" + op
	case "pin":
		path = "/api/torrents/pin"
		body, _ = json.Marshal(map[string]any{"hash": hash})
	case "unpin":
		// The engine keeps one pinned torrent: unpinning it from its own
		// drawer clears the global pin.
		path = "/api/torrents/unpin"
		body = []byte(`{}`)
	case "tag":
		path = "/api/torrent-tags"
		body, _ = json.Marshal(map[string]string{"hash": hash, "tag": r.FormValue("tag")})
	case "limits":
		path = "/api/torrents/" + url.PathEscape(hash) + "/limits"
		download := v2ParseInt(r.FormValue("download_limit"), -1) * 1024
		upload := v2ParseInt(r.FormValue("upload_limit"), -1) * 1024
		ratio := v2ParseFloat(r.FormValue("seed_ratio"), -1)
		days := v2ParseInt(r.FormValue("seed_days"), -1)
		maxConnections := v2ParseInt(r.FormValue("max_connections"), -1)
		maxUploads := v2ParseInt(r.FormValue("max_uploads"), -1)
		body, _ = json.Marshal(map[string]any{"download_limit": download, "upload_limit": upload,
			"seed_ratio": ratio, "seed_days": days, "max_connections": maxConnections, "max_uploads": maxUploads})
	case "peer-options":
		path = "/api/torrents/" + url.PathEscape(hash) + "/peer-options"
		// Atoi gives an int directly: the value never goes through a wider type
		// that would have to be narrowed before reaching the daemon.
		weight := 100
		if parsed, err := strconv.Atoi(strings.TrimSpace(r.FormValue("bandwidth_weight"))); err == nil {
			weight = parsed
		}
		// The accepted range, bound before the value leaves the interface.
		if weight < 10 {
			weight = 10
		}
		if weight > 1000 {
			weight = 1000
		}
		body, _ = json.Marshal(PeerOptionsInput{
			BandwidthWeight: weight,
			Dht:             r.FormValue("dht") != "",
			Pex:             r.FormValue("pex") != "",
			Lsd:             r.FormValue("lsd") != "",
		})
	case "storage":
		path = "/api/torrents/" + url.PathEscape(hash) + "/storage"
		body, _ = json.Marshal(StoragePath{Path: strings.TrimSpace(r.FormValue("path"))})
	case "web-seeds":
		path = "/api/torrents/" + url.PathEscape(hash) + "/web-seeds"
		urls := strings.Fields(strings.TrimSpace(r.FormValue("urls")))
		body, _ = json.Marshal(WebSeedsInput{Urls: urls, Remove: r.FormValue("remove") == "true"})
	case "trackers":
		// Adding is additive: the trackers already on the torrent stay, the
		// rows typed in the editor are appended. The edit form never wipes a
		// list the user did not touch; removing one entry is its own action
		// ("trackers-remove").
		path = "/api/torrents/" + url.PathEscape(hash) + "/trackers"
		entries := []TrackerEntryInput{}
		seen := map[string]struct{}{}
		if current, ok, err := s.activeEngine().Trackers(hash); err == nil && ok {
			entries = v2TrackerInputs(current)
			for _, entry := range entries {
				seen[entry.Url] = struct{}{}
			}
		}
		for _, line := range strings.Split(r.FormValue("trackers"), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), "|", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
				continue
			}
			tier, _ := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 32)
			value := strings.TrimSpace(parts[1])
			if _, dup := seen[value]; dup {
				continue
			}
			seen[value] = struct{}{}
			entries = append(entries, TrackerEntryInput{Tier: int32(tier), Url: value})
		}
		body, _ = json.Marshal(TrackersInput{Trackers: entries})
	case "trackers-remove":
		// One row of the tracker table: only that URL goes away, the others
		// are sent back unchanged.
		path = "/api/torrents/" + url.PathEscape(hash) + "/trackers"
		remove := strings.TrimSpace(r.FormValue("url"))
		entries := []TrackerEntryInput{}
		if current, ok, err := s.activeEngine().Trackers(hash); err == nil && ok {
			for _, entry := range v2TrackerInputs(current) {
				if !strings.EqualFold(entry.Url, remove) {
					entries = append(entries, entry)
				}
			}
		}
		body, _ = json.Marshal(TrackersInput{Trackers: entries})
	case "files-priority":
		path = "/api/torrents/" + url.PathEscape(hash) + "/files/priority"
		files, _, _ := s.activeEngine().Files(hash)
		priorities := make([]int32, len(files))
		for index, file := range files {
			priorities[index] = int32(file.Priority)
		}
		parsedIndex, err := strconv.Atoi(strings.TrimSpace(r.FormValue("index")))
		if err != nil || parsedIndex < 0 || parsedIndex >= len(priorities) {
			http.Error(w, "indice file non valido", http.StatusBadRequest)
			return
		}
		p := v2ParseInt32(r.FormValue("priority"), 0)
		if p < 0 {
			p = 0
		} else if p > 7 {
			p = 7
		}
		priorities[parsedIndex] = p
		body, _ = json.Marshal(FilePrioritiesInput{Priorities: priorities})
	default:
		http.Error(w, "azione dettaglio non valida", http.StatusBadRequest)
		return
	}
	raw, status := v2InternalJSON(s, http.MethodPost, path, nil, body)
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/?view=downloads", http.StatusSeeOther)
		return
	}
	view := v2DetailViewFrom(s, hash, tab)
	if status >= 400 {
		message := v2JSONError(raw)
		if message == "" {
			message = "Operazione non riuscita."
		}
		view.Notice = &v2ActionNotice{Title: "Operazione", Message: message, Error: true}
		v2Render(w, http.StatusOK, "v2_detail_panel_result", view, s)
		return
	}
	view.Notice = v2DetailActionNotice(op, r)
	v2Render(w, http.StatusOK, "v2_detail_panel_result", view, s)
}

// v2DetailActionNotice is the confirmation the detail modal shows after a
// successful action, so a save never looks like a click that did nothing. The
// strings are Italian catalog keys, translated by the template.
func v2DetailActionNotice(op string, r *http.Request) *v2ActionNotice {
	message := "Impostazione salvata."
	switch op {
	case "limits":
		message = "Limiti del torrent salvati."
	case "storage":
		message = "Spostamento dello storage avviato."
	case "trackers", "trackers-remove":
		message = "Tracker aggiornati."
	case "files-priority":
		message = "Priorità del file aggiornata."
	case "web-seeds":
		if r.FormValue("remove") == "true" {
			message = "Web seed rimossi."
		} else {
			message = "Web seed aggiunti."
		}
	case "tag":
		if strings.TrimSpace(r.FormValue("tag")) == "" {
			message = "Tag del torrent rimosso."
		} else {
			message = "Tag del torrent salvato."
		}
	case "reannounce":
		message = "Annuncio inviato ai tracker."
	case "restart":
		message = "Torrent riavviato."
	case "mark_failed":
		message = "Torrent segnato come fallito."
	}
	return &v2ActionNotice{Title: "Operazione", Message: message}
}

func v2ParseInt32(value string, fallback int32) int32 {
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
	if err != nil {
		return fallback
	}
	return int32(parsed)
}

// safeV2Redirect validates that a redirect target is a safe relative path
// within the /v2 tree, guarding against open-redirect attacks.
// safeInternalRedirect accepts any same-site path ("/...") while rejecting
// protocol-relative ("//host"), absolute URLs and traversal segments, so an
// action can return to the page it came from without opening a redirect.
func safeInternalRedirect(raw, fallback string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if !strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "//") {
		return fallback
	}
	parsed, err := url.Parse(cleaned)
	if err != nil || parsed.Hostname() != "" || parsed.Scheme != "" {
		return fallback
	}
	// Browsers normalize "/..//host" to a protocol-relative URL, so a traversal
	// segment would escape the site: refuse it.
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == ".." {
			return fallback
		}
	}
	return cleaned
}

func v2ParseInt(value string, fallback int64) int64 {
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func v2ParseFloat(value string, fallback float64) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return fallback
	}
	return parsed
}

// V2DownloadsRemoveModal renders the remove-with-options dialog.
func V2DownloadsRemoveModal(w http.ResponseWriter, r *http.Request, s *AppState) {
	hash := r.FormValue("hash")
	name := hash
	onRamdisk := false
	if torrent, ok := v2FindTorrent(s, hash); ok {
		name = torrent.Name
		onRamdisk = v2TorrentOnRamdisk(torrent.SavePath, latestConfig(s))
	}
	v2Render(w, http.StatusOK, "v2_remove_modal", map[string]any{"Hash": hash, "Name": name, "OnRamdisk": onRamdisk}, s)
}

// v2TorrentOnRamdisk reports whether a torrent's payload resides in the
// configured RAM-disk tree. filepath.Rel avoids false positives such as
// /mnt/ramdisk-old matching /mnt/ramdisk.
func v2TorrentOnRamdisk(savePath string, cfg *Config) bool {
	if cfg == nil || cfg.RamdiskDir() == nil || strings.TrimSpace(savePath) == "" {
		return false
	}
	root := filepath.Clean(*cfg.RamdiskDir())
	relative, err := filepath.Rel(root, filepath.Clean(savePath))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// V2DownloadsRemove removes a torrent and swaps the table back in, clearing the
// modal with an out-of-band swap.
func V2DownloadsRemove(w http.ResponseWriter, r *http.Request, s *AppState) {
	hash := strings.ToLower(strings.TrimSpace(r.FormValue("hash")))
	if !isHexString(hash) || strings.Contains(hash, "..") {
		http.Error(w, "invalid torrent hash", http.StatusBadRequest)
		return
	}
	mode := r.FormValue("mode")
	blocklist := mode == "blocklist" || mode == "files_blocklist"
	deleteFiles := mode == "files" || mode == "files_blocklist"
	moveToDownload := mode == "move"

	if blocklist {
		if meta, err := s.db.TorrentMeta(hash); err == nil && meta != nil {
			_ = s.db.Blocklist(&meta.Release, "manual")
		}
	}
	cfg := latestConfig(s)
	var removed bool
	var err error
	message := "torrent rimosso"
	isErr := false
	// Read before the archive: the engine stops listing the torrent at once.
	var removalName, removalState string
	var removalHasMetadata bool
	if mode == "archive" {
		removalName, removalState, removalHasMetadata = manualTorrentRemovalInfo(s, hash)
	}

	if mode == "archive" {
		removed, err = ArchiveAndRemoveTorrent(s, cfg, hash)
		if err != nil || !removed {
			if err != nil {
				message = err.Error()
			} else {
				message = "archiviazione non riuscita"
			}
			isErr = true
		} else {
			message = "torrent archiviato e rimosso dal seed"
		}
	} else if moveToDownload {
		removed, err = RemoveTorrentToDownload(s, cfg, hash)
		if err != nil || !removed {
			if err != nil {
				message = err.Error()
			} else {
				message = "spostamento non riuscito"
			}
			isErr = true
		} else {
			message = "torrent spostato nella cartella download e rimosso"
		}
	} else {
		removed, err = SafeRemoveTorrent(s, cfg, hash, deleteFiles)
		if err != nil || !removed {
			message, isErr = "rimozione non riuscita", true
		}
	}
	// The archive path removes the torrent without the line of its own: here it
	// is still the user taking it off the list.
	if mode == "archive" && removed && err == nil {
		logManualTorrentRemoval(hash, "it was archived", removalName, removalState, removalHasMetadata)
	}

	var buffer bytes.Buffer
	gone := v2Removals{}
	if removed && err == nil {
		gone.Torrents = v2RemovedKeys(hash)
	}
	view := v2TorrentsViewFromAfterRemoval(s, r, message, isErr, gone)
	view.Partial = true
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, "v2_torrents_wrap", view); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	body := buffer.String()
	body += `<div id="v2-modal" hx-swap-oob="true"></div>`
	body += v2NavDownloadsBadgeOOB(s, gone)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// ---------------------------------------------------------------------------
// Configurazione (settings)
// ---------------------------------------------------------------------------

type v2Field struct {
	uiSettingField
	Status string
	Error  bool
}

// DescribedBy lists the IDs of the texts that describe the control (hint,
// unit, special value, save result), for aria-describedby.
func (field v2Field) DescribedBy() string {
	ids := []string{}
	if field.Hint != "" {
		ids = append(ids, "hint-"+field.Key)
	}
	if field.Unit != "" {
		ids = append(ids, "unit-"+field.Key)
	}
	if field.Zero != "" {
		ids = append(ids, "zero-"+field.Key)
	}
	if field.Status != "" || field.Disabled {
		ids = append(ids, "status-"+field.Key)
	}
	return strings.Join(ids, " ")
}

// Browse reports whether the field is a server folder with a «Sfoglia» picker.
func (field v2Field) Browse() bool {
	switch field.Key {
	case "archive_root", "trash_path", "torrent_dir", "torrent_temp_dir", "torrent_copy_dir", "torrent_ramdisk_dir":
		return true
	}
	return false
}

// Generatable reports whether the row offers the «Genera»/«Copia» buttons that
// fill an access secret with a fresh random value. Only the two access secrets
// the operator has to paste somewhere (the Gextto API key and the gx-torrent
// token) can be generated.
func (field v2Field) Generatable() bool {
	switch field.Key {
	case "auth_api_key", "gxtorrent_token":
		return true
	}
	return false
}

// Proposable reports whether the row offers the «Proponi» button that reads the
// backend's own folders and fills the path mapping with them.
func (field v2Field) Proposable() bool {
	return field.Key == "qbittorrent_path_mappings"
}

// Resettable reports whether the row offers «Predefinito»: whenever the field
// has a registered default (even an empty one), so the button is available on
// every resetting field and a user who changed something can always restore it.
func (field v2Field) Resettable() bool {
	return field.HasDefault && !field.Managed && !field.Disabled && field.Kind != "structured" && field.Kind != "secret"
}

// DefaultInline reports whether the default can be shown inline in the row
// header. Long or multi-line defaults (blacklist, extra settings) would break
// the layout, so they only get the button.
func (field v2Field) DefaultInline() bool {
	return field.Default != "" && !strings.Contains(field.Default, "\n") && len([]rune(field.Default)) <= 80
}

// v2UnusedSettingsHint explains the closed panels of options the active
// torrent engine ignores (each row still says which engine is active).
const v2UnusedSettingsHint = "Valgono solo con un altro motore torrent: restano salvate e tornano attive cambiando motore."

type v2SettingGroup struct {
	Title string
	Hint  string
	// Summary is an optional read-only line under the hint (the stuck-download
	// timeline, for instance), already translated. SummaryWarn marks a summary
	// that needs attention (the ports to forward).
	Summary     string
	SummaryWarn bool
	Fields      []v2Field
	Subgroups   []v2SettingSubgroup
	Buttons     []v2Button
	Links       []v2Link
	Grid        bool
	Collapsed   bool
	// Inactive marks a whole panel that the active torrent engine ignores.
	Inactive bool
	// ID is the anchor of the panel, used by the section's group index.
	ID string
}

// v2SettingSubgroup is a titled block inside a v2SettingGroup.
type v2SettingSubgroup struct {
	Title  string
	Hint   string
	Fields []v2Field
	Grid   bool
}

// v2Link is one external link shown under a settings group (documentation on
// GitHub, for instance).
type v2Link struct {
	Label string
	Href  string
	Hint  string
}

// accessKeysManualLink points at the document that explains the two access
// secrets (the Gextto API key and the gx-torrent token) on GitHub. The Italian
// UI opens the Italian edition, every other language the English one.
func accessKeysManualLink(s *AppState) v2Link {
	href := "https://github.com/buzzqw/gextto/blob/main/docs/api-keys.md"
	if strings.HasPrefix(strings.ToLower(v2Language(s)), "it") {
		href = "https://github.com/buzzqw/gextto/blob/main/docs/api-keys.it.md"
	}
	return v2Link{
		Label: "Cosa sono le chiavi API (documento su GitHub)",
		Href:  href,
		Hint:  "A cosa servono la chiave API di Gextto e il token di gx-torrent, e come usarli.",
	}
}

// v2Fields wraps raw settings fields with the transient save status.
func v2Fields(fields []uiSettingField) []v2Field {
	out := make([]v2Field, 0, len(fields))
	for _, field := range fields {
		out = append(out, v2Field{uiSettingField: field})
	}
	return out
}

// v2SettingsArea is one heading of the settings navigation with its tabs.
type v2SettingsArea struct {
	Name, Label string
	Tabs        []uiSettingsTabRef
}

type v2SettingsView struct {
	// ProfileQuestion is the token of the question asked after a quality
	// profile edit: the page loads it into its dialog.
	ProfileQuestion string
	Tabs            []uiSettingsTabRef
	Areas           []v2SettingsArea
	ActiveID        string
	ActiveLabel     string
	Intro           string
	// Brief is the Facilitata mode: internals are hidden. BriefURL/ExpertURL are
	// the switches, which keep the current section.
	Brief     bool
	BriefURL  string
	ExpertURL string
	// ModifiedCount totals the rows of the page that differ from their default;
	// ModifiedNote is that figure as a translated sentence.
	ModifiedCount int
	ModifiedNote  string
	Groups        []v2SettingGroup
	// LeadGroups are rendered before the tab tools (Qualità e upgrade: the
	// upgrade rules come before the release test, the profiles and the
	// weights).
	LeadGroups  []v2SettingGroup
	Note        string
	Empty       string
	Highlight   string
	Actions     *v2SettingsActions
	ScoreGroups []v2ScoreGroup
	ScoreNotice string
	ScoreError  bool
	// ScoreExamples are the reference releases scored with the current weights,
	// shown above the weights in the Punteggi tab.
	ScoreExamples []string
	// Sources is the entry point of the Sorgenti tab (deep links + status).
	Sources *v2SourcesIndex
	// SourcePenalties is the operator's explicit, reversible source policy.
	SourcePenalties *v2SourcePenaltiesView
	// Tuning is the guided optimization panel of the performance tab.
	Tuning *v2TuningPanel
	// Ed2k is the aMule panel of the eD2k tab (preallocation is aMule's own
	// setting, applied through the EC protocol).
	Ed2k *v2SettingsEd2k
	// MediaCheck is the manual side of the file integrity check: progress,
	// actions and the damaged files, rendered under the settings group of the
	// Maintenance tab where the check is configured.
	MediaCheck *v2MediaCheckView
	// Night is the night maintenance panel, under its settings group.
	Night *v2NightMaintenanceView
	// Flash carries a one-shot feedback message after an action.
	Flash    string
	FlashErr bool
	// Structured editors (feeds, checkbox groups, list editors, rename,
	// translations), rendered on the tab that owns them.
	EditorsFirst   bool
	ShowFeeds      bool
	Feeds          string
	DisabledFeeds  []v2DisabledFeed
	CheckboxGroups []v2CheckboxGroup
	ListEditors    []v2ListEditorView
	Rename         *v2RenameView
}

// v2SettingsActions is the toolbar of API actions of a tab (Ottimizza, ...).
type v2SettingsActions struct {
	Title, Hint string
	Buttons     []v2Button
}

type v2ScoreGroup struct {
	Name  string
	Score string
}

func v2ScoreGroupsFrom(s *AppState) []v2ScoreGroup {
	cfg := latestConfig(s)
	groups := []v2ScoreGroup{}
	for key, value := range cfg.Settings {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "score_group_") || len(lower) == len("score_group_") {
			continue
		}
		groups = append(groups, v2ScoreGroup{Name: strings.TrimPrefix(lower, "score_group_"), Score: value})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	return groups
}

func v2SettingsViewFrom(s *AppState, tab, highlight, mode string) v2SettingsView {
	page := uiSettingsPageFrom(s, tab, mode)
	brief := v2SettingsIsBrief(mode)
	view := v2SettingsView{
		Tabs:        page.Tabs,
		ActiveID:    page.ActiveID,
		Highlight:   highlight,
		ScoreGroups: v2ScoreGroupsFrom(s),
		Brief:       brief,
		BriefURL:    v2SettingsModeURL(page.ActiveID, v2SettingsModeBrief),
		ExpertURL:   v2SettingsModeURL(page.ActiveID, v2SettingsModeExpert),
		Empty:       "Nessuna impostazione in questa sezione.",

		ModifiedCount: page.ModifiedCount,
		ModifiedNote:  v2SettingsModifiedNote(s, page.ModifiedCount),
	}
	for _, area := range uiSettingsAreas {
		converted := v2SettingsArea{Name: area.Name, Label: area.Label}
		for _, ref := range page.Tabs {
			if ref.Area == area.Name {
				converted.Tabs = append(converted.Tabs, ref)
			}
		}
		if len(converted.Tabs) > 0 {
			view.Areas = append(view.Areas, converted)
		}
	}
	for _, ref := range page.Tabs {
		if ref.Active {
			view.ActiveLabel = ref.Label
			view.Intro = ref.Intro
		}
	}
	// The tab is reached again from its own buttons: the redirect keeps it.
	redirect := "/?view=settings&tab=" + page.ActiveID
	buttons := func(list []uiActionButton) []v2Button {
		out := v2Buttons("settings", list)
		for index := range out {
			out[index].Redirect = redirect
		}
		return out
	}
	if page.ActiveID == "ed2k" {
		view.Ed2k = v2SettingsEd2kFrom(s)
	}
	if page.ActiveID == "maintenance" {
		// The check is configured and driven from one place: the panel with its
		// progress and manual actions sits right under the settings group.
		check := v2MediaCheckViewFrom(s)
		view.MediaCheck = &check
		night := v2NightMaintenanceViewFrom(s)
		view.Night = &night
	}
	if page.Actions != nil {
		view.Actions = &v2SettingsActions{Title: page.Actions.Label, Hint: page.Actions.Hint, Buttons: buttons(page.Actions.Buttons)}
	}
	// Settings the active torrent engine ignores never sit among the ones
	// that matter: a panel made only of them is closed, and the stray ones of
	// a mixed panel move to a closed panel at the end of the tab.
	unused := v2SettingGroup{Title: "Non usate dal motore attivo", Collapsed: true, Inactive: true}
	for _, group := range page.Groups {
		converted := v2SettingGroup{Title: group.Title, Hint: group.Hint, Grid: group.Grid, Collapsed: group.Collapsed, Buttons: buttons(group.Buttons)}
		if page.ActiveID == "access" && group.Title == "Chiavi API" {
			converted.Links = []v2Link{accessKeysManualLink(s)}
		}
		allDisabled := len(group.Fields) > 0
		for _, field := range group.Fields {
			allDisabled = allDisabled && field.Disabled
		}
		for _, field := range group.Fields {
			if field.Disabled && !allDisabled {
				unused.Fields = append(unused.Fields, v2Field{uiSettingField: field})
				continue
			}
			rendered := v2Field{uiSettingField: field}
			if field.Key == audioCleanupSetting && settingTruthy(field.Value) && !AudioCleanupAvailable() {
				// Already on but a tool vanished: keep it editable so it can be
				// switched off, and say that nothing is being cleaned.
				rendered.Status = audioCleanupUnavailableNote
				rendered.Error = true
			}
			converted.Fields = append(converted.Fields, rendered)
		}
		for _, subgroup := range group.Subgroups {
			convertedSubgroup := v2SettingSubgroup{Title: subgroup.Title, Hint: subgroup.Hint, Grid: subgroup.Grid}
			for _, field := range subgroup.Fields {
				convertedSubgroup.Fields = append(convertedSubgroup.Fields, v2Field{uiSettingField: field})
			}
			converted.Subgroups = append(converted.Subgroups, convertedSubgroup)
		}
		if allDisabled {
			converted.Collapsed, converted.Inactive = true, true
			if converted.Hint == "" {
				converted.Hint = v2UnusedSettingsHint
			}
		}
		if len(converted.Fields) > 0 {
			view.Groups = append(view.Groups, converted)
		}
	}
	if len(unused.Fields) > 0 {
		unused.Hint = v2UnusedSettingsHint
		view.Groups = append(view.Groups, unused)
	}
	// Stable anchors for the in-section group index.
	for i := range view.Groups {
		view.Groups[i].ID = fmt.Sprintf("v2-settings-group-%d", i)
	}
	if page.ActiveID == "scores" {
		rest := view.Groups[:0:0]
		for _, group := range view.Groups {
			if group.Title == uiScoreRulesGroup {
				view.LeadGroups = append(view.LeadGroups, group)
				continue
			}
			rest = append(rest, group)
		}
		view.Groups = rest
	}
	view.EditorsFirst = page.EditorsFirst
	if page.ShowSources {
		view.ShowFeeds = true
		view.Feeds = v2FeedsFrom(s)
		_, view.DisabledFeeds, _ = v2FeedStatsFrom(s)
		view.CheckboxGroups = v2CheckboxGroupsFrom(page.CheckboxGroups)
	}
	for _, editor := range page.ListEditors {
		if key, ok := v2ListEditorKey(editor); ok {
			view.ListEditors = append(view.ListEditors, v2ListEditorViewFrom(s, editor, key, "settings", page.ActiveID))
		}
	}
	if page.Rename != nil {
		selected := page.Rename.Format
		formats := make([]uiFormOption, 0, len(page.Rename.Formats))
		for _, format := range page.Rename.Formats {
			formats = append(formats, uiFormOption{Value: format.Value, Label: format.Label, Selected: format.Value == selected})
		}
		view.Rename = &v2RenameView{Format: selected, Template: page.Rename.Template, MovieTemplate: page.Rename.MovieTemplate, Formats: formats, Tokens: page.Rename.Tokens, MovieTokens: page.Rename.MovieTokens}
		view.Rename.Preview = v2RenameCompose(view.Rename.Format, view.Rename.Template)
		view.Rename.MoviePreview = v2RenameComposeMovie(view.Rename.Format, view.Rename.MovieTemplate)
	}
	// Read-only insights built from the configured values: the stuck-download
	// timeline on both of its panels, and the per-tab extras.
	cfg := latestConfig(s)
	for i := range view.Groups {
		if stallSummaryGroupTitles[view.Groups[i].Title] {
			view.Groups[i].Summary = stallPolicySummary(s, cfg)
		}
	}
	switch page.ActiveID {
	case "scores":
		view.ScoreExamples = scoreExampleLines(s, cfg)
	case "sources":
		view.Sources = v2SourcesIndexFrom(s, cfg)
		if s.db != nil {
			items, err := SourcePenalties(s.db)
			if err == nil {
				view.SourcePenalties = &v2SourcePenaltiesView{Items: items}
			}
		}
	case "performance":
		view.Tuning = v2TuningPanelFrom(s, cfg, brief)
	case "network":
		// The peer port: say whether the engine opened it by itself, or warn
		// with the exact range to forward.
		notice, warn := uiPeerPortNotice(s, page.PeerPorts,
			numberSettingInt(cfg.Settings, "torrent_port_min", 6881),
			numberSettingInt(cfg.Settings, "torrent_port_max", 6889))
		for i := range view.Groups {
			if view.Groups[i].Title == "Porte e interfacce" {
				view.Groups[i].Summary, view.Groups[i].SummaryWarn = notice, warn
			}
		}
	}
	return view
}

// V2SettingsScoreGroup adds, updates or removes one user-defined release-group
// score. Group suffixes use the same lower-case spelling as release parsing.
func V2SettingsScoreGroup(w http.ResponseWriter, r *http.Request, s *AppState) {
	name := strings.ToLower(strings.TrimSpace(r.FormValue("name")))
	op := r.FormValue("op")
	notice := ""
	isError := false
	validName := name != "" && name != "unknown" && len(name) <= 64
	for _, char := range name {
		// parseQuality recognizes final release-group tags as alphanumeric
		// suffixes, so accepting punctuation here would create a group that
		// can never match a release.
		if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9')) {
			validName = false
			break
		}
	}
	if !validName {
		notice, isError = "Nome gruppo non valido: usa solo lettere e numeri (max 64 caratteri; «unknown» è riservato).", true
	} else {
		key := "score_group_" + name
		switch op {
		case "", "save", "add":
			value := strings.TrimSpace(r.FormValue("score"))
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				notice, isError = "Il punteggio deve essere un numero intero.", true
			} else if op == "add" && latestConfig(s).Settings[key] != "" {
				notice, isError = "Il gruppo esiste già; modifica il punteggio nella sua riga.", true
			} else if err := saveConfigSetting(s.cfg.DataDir, key, value); err != nil {
				notice, isError = err.Error(), true
			} else {
				notice = "Punteggio gruppo salvato."
			}
		case "delete":
			removed, err := DeleteSetting(s.cfg.DataDir, key)
			if err != nil {
				notice, isError = err.Error(), true
			} else if !removed {
				notice, isError = "Gruppo non trovato.", true
			} else {
				notice = "Gruppo rimosso."
			}
		default:
			notice, isError = "Operazione gruppo non riconosciuta.", true
		}
	}
	data := struct {
		ScoreGroups []v2ScoreGroup
		ScoreNotice string
		ScoreError  bool
	}{ScoreGroups: v2ScoreGroupsFrom(s), ScoreNotice: notice, ScoreError: isError}
	v2Render(w, http.StatusOK, "v2_score_groups", data, s)
}

// v2ListEditorKey maps a list editor to the stable key the row/save endpoints use.
func v2ListEditorKey(editor uiListEditor) (string, bool) {
	switch editor.GetPath {
	case "/api/config":
		return "indexers", true
	case "/api/config/source-filters":
		return "source_filters", true
	case "/api/tag-dir-rules":
		return "tag_dir_rules", true
	case "/api/event-hooks":
		return "event_hooks", true
	case "/api/watched-folders":
		return "watched_folders", true
	case "/api/seed-rules":
		return "seed_rules", true
	case "/api/quality-profiles":
		return "quality_profiles", true
	}
	return "", false
}

// V2SettingsBody swaps the settings navigation and section (tab navigation,
// search results). The address bar follows the section actually shown.
func V2SettingsBody(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := v2SettingsViewFrom(s, r.FormValue("tab"), r.FormValue("highlight"), v2SettingsMode(r))
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Push-Url", "/?view=settings&tab="+view.ActiveID)
	}
	v2Render(w, http.StatusOK, "v2_settings_body", view, s)
}

type v2SettingMatch struct {
	Key, Label, Tab, TabLabel string
}

func v2SettingLabelFor(key string) string {
	for _, def := range append(append([]uiSettingDef{}, uiSettingsIndex...), uiScoreSettingDefs...) {
		if def.Key == key {
			return def.Label
		}
	}
	return uiSettingAutoLabel(key)
}

// V2SettingsSearch filters the settings index server-side.
func V2SettingsSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	query := strings.ToLower(strings.TrimSpace(r.FormValue("q")))
	labels := map[string]string{}
	for _, tab := range uiSettingsTabs {
		labels[tab.ID] = tab.Label
	}
	out := struct {
		Query   string
		Matches []v2SettingMatch
	}{Query: r.FormValue("q")}
	if query == "" {
		v2Render(w, http.StatusOK, "v2_settings_search", out, s)
		return
	}
	seen := map[string]bool{}
	brief := v2SettingsIsBrief(v2SettingsMode(r))
	defs := append(append([]uiSettingDef{}, uiSettingsIndex...), uiScoreSettingDefs...)
	for _, def := range defs {
		// In Facilitata the search only reaches what the page shows, so its
		// result never links to a hidden row.
		if brief && !uiEssentialKeys[def.Key] {
			continue
		}
		haystack := strings.ToLower(def.Key + " " + def.Label + " " + uiSettingSearchTerms[def.Key])
		if !strings.Contains(haystack, query) || seen[def.Key] || uiSchedSingleWindowKeys[def.Key] {
			continue
		}
		seen[def.Key] = true
		out.Matches = append(out.Matches, v2SettingMatch{Key: def.Key, Label: def.Label, Tab: def.Tab, TabLabel: labels[def.Tab]})
	}
	// The structured editors have no key: their result opens the section. Their
	// search terms let a concept ("Prowlarr") reach an editor that has no key.
	for _, entry := range uiSettingsEditorSearchEntries {
		haystack := strings.ToLower(entry.Label + " " + entry.Terms)
		if strings.Contains(haystack, query) {
			out.Matches = append(out.Matches, v2SettingMatch{Label: entry.Label, Tab: entry.Tab, TabLabel: labels[entry.Tab]})
		}
	}
	v2Render(w, http.StatusOK, "v2_settings_search", out, s)
}

// V2SettingsSave saves one setting and re-renders its field with the result.
func V2SettingsSave(w http.ResponseWriter, r *http.Request, s *AppState) {
	key := strings.TrimSpace(r.FormValue("key"))
	value := r.FormValue("value")
	field := uiSettingFieldFor(key, v2SettingLabelFor(key), value)

	render := func(status string, isErr bool) {
		if r.Header.Get("HX-Request") == "" {
			http.Redirect(w, r, "/?view=settings", http.StatusSeeOther)
			return
		}
		v2Render(w, http.StatusOK, "v2_setting_field", v2Field{uiSettingField: field, Status: status, Error: isErr}, s)
	}

	if !settingKeyAllowed(key) || key == "" || len(key) > 128 {
		render("chiave non modificabile", true)
		return
	}
	if uiScoreSettingKeys[key] {
		if _, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err != nil {
			render("il punteggio deve essere un numero intero", true)
			return
		}
	}
	if uiSettingIsSecret(key) && strings.TrimSpace(value) == "" {
		render("non modificata", false)
		return
	}
	// The weekdays are one checkbox each: join them back into "0,1,4".
	if uiSettingMetaByKey[key].Kind == "days" {
		_ = r.ParseForm()
		value = uiDaysValue(r.Form["value"])
		field = uiSettingFieldFor(key, v2SettingLabelFor(key), value)
	}
	// The per-day schedule is a table of fields: build its stored form back;
	// «Predefinito» posts week-reset and clears it (single window again).
	if uiSettingMetaByKey[key].Kind == "week" {
		_ = r.ParseForm()
		if r.FormValue("week-reset") == "1" {
			value = ""
		} else {
			week, problem := uiWeekValue(r.Form)
			if problem != "" {
				render(problem, true)
				return
			}
			value = week
		}
		field = uiSettingFieldFor(key, v2SettingLabelFor(key), value)
	}
	if _, ok := uiJSONScalarList(latestConfig(s).Settings[key]); ok {
		items := []string{}
		for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == ',' }) {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				items = append(items, trimmed)
			}
		}
		if encoded, err := json.Marshal(items); err == nil {
			value = string(encoded)
		}
	}
	// A value typed in a shown unit (hours) is stored in its stored unit (seconds).
	value = uiSettingStoredNumber(key, value)
	if len(value) > 4096 {
		render("valore troppo grande", true)
		return
	}
	// The same check as the JSON API: before, the page skipped the path rules,
	// so a trash or archive folder refused by the API was accepted here.
	if err := validateSettingValue(key, value, latestConfig(s)); err != nil {
		var pathErr *pathSettingError
		if errors.As(err, &pathErr) {
			render(pathErr.UIText, true)
			return
		}
		render(err.Error(), true)
		return
	}
	if err := saveConfigSetting(s.cfg.DataDir, key, value); err != nil {
		render(err.Error(), true)
		return
	}
	// A value typed by the user is theirs: record it so the guided tuning never
	// proposes it again. Clearing the field goes back to the default, so the
	// origin is forgotten instead.
	if strings.TrimSpace(value) == "" {
		_ = ClearSettingOrigin(s.cfg.DataDir, key)
	} else {
		_ = MarkSettingOrigin(s.cfg.DataDir, key, OriginManual, "")
	}
	field = uiSettingFieldFor(key, v2SettingLabelFor(key), value)
	if strings.HasPrefix(key, "ed2k_") || strings.HasPrefix(key, "amule_") {
		ed2kInvalidateHealth()
	}
	render("salvata", false)
}

// ---------------------------------------------------------------------------
// Log
// ---------------------------------------------------------------------------

// v2LogsView is the v2 log tail with server-side level highlighting.
type v2LogsView struct {
	Lines    []template.HTML
	Count    int
	Filter   string
	LinesNum int
	// Log is the selected log file name; LogFiles lists the files available in
	// the data directory (current first, then rotated backups). ActiveLog is the
	// name of the file currently being written, so the selector can mark it.
	Log       string
	ActiveLog string
	LogFiles  []string
	// ProblemsOnly keeps only the WARN and ERROR lines.
	ProblemsOnly bool
}

// v2LogHighlight maps the highlighted words to their class. The words are
// matched whole and case-sensitively, as `\bword\b` would match them.
var v2LogHighlight = map[string]string{
	"ERROR": "hl-err",
	"WARN":  "hl-warn", "WARNING": "hl-warn",
	"completed": "hl-ok", "completato": "hl-ok", "archived": "hl-ok", "archiviato": "hl-ok",
	"moved": "hl-ok", "approved": "hl-ok", "approvato": "hl-ok",
	"indexer": "hl-src", "feed": "hl-src", "source": "hl-src", "sorgente": "hl-src",
	"scraping": "hl-src", "engine": "hl-src",
	"upgrade": "hl-score", "score": "hl-score", "punteggio": "hl-score",
	"filter": "hl-filter", "filtered": "hl-filter", "rejected": "hl-filter", "scartato": "hl-filter",
	"skipped": "hl-filter", "blocklist": "hl-filter", "stalled": "hl-filter",
}

// v2LogWordByte reports whether c is a word character of `\b` (ASCII letters,
// digits and underscore).
func v2LogWordByte(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// v2HighlightLogLine escapes a log line and wraps the words of v2LogHighlight
// in their span. The log page refreshes 500 lines every 5 seconds, so the line
// is scanned once instead of running a regular expression per class.
func v2HighlightLogLine(line string) template.HTML {
	escaped := stdhtml.EscapeString(line)
	var out strings.Builder
	last := 0
	for i := 0; i < len(escaped); {
		if !v2LogWordByte(escaped[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(escaped) && v2LogWordByte(escaped[j]) {
			j++
		}
		if class, ok := v2LogHighlight[escaped[i:j]]; ok {
			if last == 0 {
				out.Grow(len(escaped) + 64)
			}
			out.WriteString(escaped[last:i])
			out.WriteString(`<span class="`)
			out.WriteString(class)
			out.WriteString(`">`)
			out.WriteString(escaped[i:j])
			out.WriteString(`</span>`)
			last = j
		}
		i = j
	}
	if last == 0 {
		return template.HTML(escaped)
	}
	out.WriteString(escaped[last:])
	return template.HTML(out.String())
}

// v2LogLineIsProblem reports whether a log line is a WARN or ERROR line
// ("2026-10-07 04:21:19  WARN …").
func v2LogLineIsProblem(line string) bool {
	fields := strings.Fields(line)
	return len(fields) >= 3 && (fields[2] == "WARN" || fields[2] == "ERROR")
}

func v2LogsViewFrom(s *AppState, filter string, linesNum int, logName string, problemsOnly ...bool) v2LogsView {
	if linesNum <= 0 || linesNum > 5000 {
		linesNum = 500
	}
	path, selected := coreResolveLog(s.cfg.DataDir, logName)
	raw := coreTailLines(path, linesNum)
	view := v2LogsView{
		Filter:    filter,
		LinesNum:  linesNum,
		Log:       selected,
		ActiveLog: coreLogBaseName,
		LogFiles:  coreLogFiles(s.cfg.DataDir),
	}
	view.ProblemsOnly = len(problemsOnly) > 0 && problemsOnly[0]
	v2FillLogLines(&view, raw)
	return view
}

// v2GxLogsViewFrom is the gx-torrent daemon counterpart of v2LogsViewFrom: the
// daemon writes its own rotating log under <data>/gx-torrent/.
func v2GxLogsViewFrom(s *AppState, filter string, linesNum int, logName string, problemsOnly bool) v2LogsView {
	if linesNum <= 0 || linesNum > 5000 {
		linesNum = 500
	}
	path, selected := coreResolveGxLog(s.cfg.DataDir, logName)
	raw := coreTailLines(path, linesNum)
	view := v2LogsView{
		Filter:       filter,
		LinesNum:     linesNum,
		Log:          selected,
		ActiveLog:    coreGxLogBaseName,
		LogFiles:     coreGxLogFiles(s.cfg.DataDir),
		ProblemsOnly: problemsOnly,
	}
	v2FillLogLines(&view, raw)
	return view
}

// v2FillLogLines applies the text filter and the WARN/ERROR selection to raw
// log lines and stores the highlighted result.
func v2FillLogLines(view *v2LogsView, raw []string) {
	needle := strings.ToLower(view.Filter)
	for _, line := range raw {
		if needle != "" && !strings.Contains(strings.ToLower(line), needle) {
			continue
		}
		if view.ProblemsOnly && !v2LogLineIsProblem(line) {
			continue
		}
		view.Lines = append(view.Lines, v2HighlightLogLine(line))
	}
	view.Count = len(view.Lines)
}

// V2LogsPartial re-renders the log view (filter, refresh and periodic poll). It
// also updates the line count out of band, since only the <pre> is swapped.
func V2LogsPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	linesNum, _ := strconv.Atoi(r.FormValue("lines"))
	view := v2LogsViewFrom(s, r.FormValue("filter"), linesNum, r.FormValue("log"), r.FormValue("level") == "problems")
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, "v2_logs_view", view); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	body := buffer.String()
	body += fmt.Sprintf(`<span id="v2-logs-count" hx-swap-oob="true">%d</span>`, view.Count)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// V2GxLogsPartial re-renders the gx-torrent log panel in Maintenance (filter,
// refresh and the log-file selector). Like V2LogsPartial it updates the line
// count out of band, since only the <pre> is swapped.
func V2GxLogsPartial(w http.ResponseWriter, r *http.Request, s *AppState) {
	linesNum, _ := strconv.Atoi(r.FormValue("lines"))
	view := v2GxLogsViewFrom(s, r.FormValue("filter"), linesNum, r.FormValue("log"), r.FormValue("level") == "problems")
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, "v2_gx_log_view", view); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	body := buffer.String()
	body += fmt.Sprintf(`<span id="v2-gx-logs-count" hx-swap-oob="true">%d</span>`, view.Count)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// v2MsDuration prints a millisecond figure the way a person reads it: "48 ms"
// under a second, "1.9 s" above, an em dash when there is no figure yet.
func v2MsDuration(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	if ms < 1000 {
		return fmt.Sprintf("%d ms", ms)
	}
	return fmt.Sprintf("%.1f s", float64(ms)/1000)
}

// v2MedianInt64 is the median of the values (0 with none): the figure the
// trackers tab reports, so one tracker does not stand for all of them.
func v2MedianInt64(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

// v2SettingsModifiedNote says how many settings left their default, with the
// singular and the plural the language needs.
func v2SettingsModifiedNote(s *AppState, count int) string {
	switch count {
	case 0:
		return uiText(s, "Nessuna impostazione è diversa dal valore predefinito.")
	case 1:
		return uiText(s, "1 impostazione è diversa dal valore predefinito.")
	}
	return uiTextf(s, "%d impostazioni sono diverse dal valore predefinito.", count)
}

// v2PeerContribution is how much of a peer's progress came from us, in
// percent, as qBittorrent's Contribution column: the bytes sent to it over the
// bytes it reports to have (the whole torrent while it reports none). Near
// 100% the peer depends on us to finish; well above it, much of what we send
// is wasted. Progress is in percent, as the engines report it.
// v2PeerPort reads the port out of "address:port" so the peers table can give
// it a column of its own; an address it cannot split keeps 0.
func v2PeerPort(address string) int {
	_, portText, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return 0
	}
	return port
}

func v2PeerContribution(peer models.PeerView, total int64) float64 {
	if peer.TotalUpload <= 0 || total <= 0 {
		return 0
	}
	base := peer.Progress / 100 * float64(total)
	if base <= 0 {
		base = float64(total)
	}
	return 100 * float64(peer.TotalUpload) / base
}
