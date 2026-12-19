package gextto

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	internalutils "github.com/buzzqw/gextto/internal/utils"
)

// uiweb_pages.go defines the data-driven list pages and action pages of the new
// UI. They reuse the existing JSON APIs from the browser (small generic client)
// so every list keeps exactly the same data as before, and every action keeps
// the same endpoint and payload.

type uiColumn struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Format string `json:"format,omitempty"`
	// Sortable renders a clickable header that sorts the client-side table.
	Sortable bool `json:"sortable,omitempty"`
	// Break puts the heading on two lines at its first space: a two-word
	// heading in a narrow panel would otherwise widen its column.
	Break bool `json:"break,omitempty"`
}

type uiAction struct {
	Label   string `json:"label"`
	Class   string `json:"class,omitempty"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Body    string `json:"body,omitempty"`
	Confirm string `json:"confirm,omitempty"`
	// Kind selects a client-side action instead of a plain API call:
	// "library-toggle" (enable/disable) or "library-remove" (delete), both
	// implemented as a read-modify-write of /api/config/library.
	Kind string `json:"kind,omitempty"`
	// Icon, when set, is shown instead of the label (which becomes the tooltip
	// and the accessible name): compact action columns on dense tables.
	Icon string `json:"icon,omitempty"`
	// ToastTitle/ToastMessage announce a slow action as soon as it starts.
	ToastTitle   string `json:"toast_title,omitempty"`
	ToastMessage string `json:"toast_message,omitempty"`
}

type uiTableSpec struct {
	Title       string
	Class       string
	Endpoint    string
	ItemsKey    string
	ColumnsJSON string
	ActionsJSON string
	Empty       string
	Note        string
	Search      bool
	SearchParam string
	SearchHint  string
	Query       string
	PageSize    int
	RefreshHint string
	// ManualOnly leaves the table idle until the user presses Aggiorna.
	ManualOnly bool
	Initial    string
	// Filter adds a client-side text filter over the rendered rows.
	Filter bool
	// DayFilter adds an "Oggi" switch that limits the server-side results to
	// the current local day (used by the download history).
	DayFilter bool
	// Comics enables the extra panels of the comics page (download queue and
	// GetComics link finder) and the columns/actions of the queue table.
	Comics               bool
	DownloadsColumnsJSON string
	DownloadsActionsJSON string
	FooterForm           *uiFormSection
	FooterActions        []uiActionButton
	// SelectName adds a checkbox to each row, submitted as SelectName with
	// the row's SelectKey value, and the "Edit selected" panel above the
	// table (the library bulk editor).
	SelectName string
	SelectKey  string
}

type uiActionButton struct {
	Label   string
	Class   string
	Method  string
	Path    string
	Body    string
	Confirm string
	Hint    string
	// ToastTitle/ToastMessage are shown the moment the request starts, so a
	// slow action (a backup, an archive check) says it is working before the
	// result arrives.
	ToastTitle   string
	ToastMessage string
}

type uiActionSection struct {
	Label   string
	Hint    string
	Buttons []uiActionButton
}

// uiSettingField is one editable setting in the new settings page.
type uiSettingField struct {
	Key   string
	Label string
	Value string
	Kind  string // text|bool|area|secret|tags|select
	// Placeholder is the default value shown greyed out when the setting is
	// still unset, so the form mirrors rextto/extto instead of looking empty.
	Placeholder string
	// Managed marks a field the automatic optimization controls: it renders
	// read-only with the value "Auto" (like rextto) instead of an editable box.
	Managed bool
	// OriginLabel/OriginTitle show where a value came from in Esperto:
	// "gestito dal sistema" (the guided tuning) or "impostato da te" (a manual
	// save), with the reason as a tooltip. Empty when the origin is unknown.
	OriginLabel string
	OriginTitle string
	// Disabled marks a field that does not apply to the selected torrent
	// engine: it renders read-only with an explanation, so the page never
	// suggests a control has an effect when the active engine ignores it.
	Disabled     bool
	DisabledNote string
	// DisabledEngine is the active engine named by DisabledNote, so the page
	// can render the note as a translatable sentence plus the engine name.
	DisabledEngine string
	// Blocked marks a field that cannot be changed in this environment, for
	// example a feature whose external tools are missing. Unlike Disabled it
	// stays in its own section and explains what is missing.
	Blocked     bool
	BlockedNote string
	// Options is set for Kind=="select" and Kind=="langcombo": a fixed list to
	// choose from. Custom marks a langcombo whose value is not in the list: the
	// free-text field is shown with the stored code.
	Options []uiFormOption
	Custom  bool
	// Week is set for Kind=="week": the per-day bandwidth schedule rows.
	Week []uiWeekRow
	// Hint is the descriptive tooltip shown on the label (ported from rextto).
	Hint string
	// BoolValue, TrueValue and FalseValue are set only for Kind=="bool": they
	// keep the original spelling (yes/no, 1/0, on/off, true/false) so saving the
	// select never turns a "yes" into a "true" that strict readers would reject.
	BoolValue  bool
	TrueValue  string
	FalseValue string
	// TagJSON is set for Kind=="tags": the value was a JSON array of scalars and
	// must be saved back as a JSON array (otherwise comma separated).
	TagJSON bool
	// Unit, Zero and DependsOn come from uiSettingMetaByKey: the suffix of the
	// control, the meaning of the special value and the controlling switch.
	Unit      string
	Zero      string
	DependsOn string
	// Hidden hides a row whose controlling switch is off.
	Hidden bool
	// Default is the documented default in the field's own spelling (empty
	// when there is none worth restoring); Modified marks a saved value that
	// differs from it.
	Default  string
	Modified bool
	// HasDefault is true when the key has a registered default, even an empty
	// one: it drives the «Predefinito» action, which may reset the field to
	// empty (e.g. no schedule, no extra settings).
	HasDefault bool
	// Step is the step of a number control ("1" for integers, "any" otherwise).
	Step string
}

// uiBoolPairs maps the boolean spellings accepted by the backend to their pair,
// so the settings select preserves the value style the daemon already reads.
func uiBoolValues(value string) (bool, string, string) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes":
		return true, "yes", "no"
	case "no":
		return false, "yes", "no"
	case "1":
		return true, "1", "0"
	case "0":
		return false, "1", "0"
	case "on":
		return true, "on", "off"
	case "off":
		return false, "on", "off"
	case "true":
		return true, "true", "false"
	case "false":
		return false, "true", "false"
	}
	return false, "true", "false"
}

type uiSettingsTabRef struct {
	ID     string
	Label  string
	Area   string
	Intro  string
	Active bool
	Count  int
	// Modified counts the rows of the section that differ from their default:
	// the navigation marks a section where something was chosen.
	Modified int
}

type uiSettingsPage struct {
	Tabs     []uiSettingsTabRef
	ActiveID string
	Fields   []uiSettingField
	Groups   []uiSettingGroup
	// PeerPorts is the engine's port-mapping status, read for the network tab so
	// the pages can tell whether the ports are open automatically.
	PeerPorts       uiPeerPortStatus
	ShowSources     bool
	ShowEditors     bool
	ListEditors     []uiListEditor
	SearchIndexJSON string
	// Actions is an optional toolbar of API buttons shown at the top of the
	// tab (e.g. Ottimizza on the performance tab).
	Actions *uiActionSection
	// EditorsFirst renders the structured editors (the feed editor) before the
	// plain fields, the order extto/rextto use on the Sorgenti tab.
	EditorsFirst bool
	// CheckboxGroups edits JSON-array settings as checkbox lists (Motori web,
	// Filtri contenuto) instead of textareas.
	CheckboxGroups []uiCheckboxGroup
	// FieldsGrid renders the group fields as a two-column grid of compact
	// fields (Punteggi), like rextto's score editor.
	FieldsGrid bool
	// Rename is the rename-composition editor of the Rinomina tab.
	Rename *uiRenameEditor
	// ModifiedCount totals the rows of the page that differ from their default.
	ModifiedCount int
}

// uiRenameEditor composes the file-rename format: a preset, a custom template,
// the placeholders and a live preview.
type uiRenameEditor struct {
	Format        string
	Template      string
	MovieTemplate string
	Formats       []uiFormOption
	Tokens        []uiRenameToken
	MovieTokens   []uiRenameToken
}

// uiRenameToken is one placeholder button of the rename editor.
type uiRenameToken struct {
	Token string
	Label string
}

// uiSettingGroup is one titled block of settings rows. rextto groups the fields
// of a tab into labelled panels instead of a grid of cards.
// uiSettingSubgroup is a titled block inside a macro-card. It is used by the
// score editor to keep resolution, codec, source, audio groups and upgrade
// thresholds readable inside the Video, Audio and Upgrade cards.
type uiSettingSubgroup struct {
	Title  string
	Hint   string
	Fields []uiSettingField
	Grid   bool
}

type uiSettingGroup struct {
	Title     string
	Hint      string
	Fields    []uiSettingField
	Subgroups []uiSettingSubgroup
	// Buttons are optional API actions rendered inside the group panel (the
	// qBittorrent-nox tile, for example).
	Buttons []uiActionButton
	// Grid renders the fields as a compact two-column grid (score weights).
	Grid bool
	// Collapsed renders the group closed: expert options, and the panels of
	// a torrent engine that is not the active one.
	Collapsed bool
}

// uiCheckboxOption is one checkbox of a uiCheckboxGroup.
type uiCheckboxOption struct {
	Value    string
	Label    string
	Selected bool
}

// uiCheckboxGroup edits a JSON-array setting as a list of checkboxes (Motori
// web, Filtri contenuto) instead of a raw textarea, exactly like rextto. Every
// change is saved immediately; when Custom is set the panel also offers an
// input to add a custom value.
type uiCheckboxGroup struct {
	Key               string
	Title             string
	Hint              string
	Options           []uiCheckboxOption
	Custom            bool
	CustomPlaceholder string
	// TestQuery, when set, shows a "test the selected values" toolbar: the
	// button queries /api/sources/health with this default term and reports
	// which sources responded. TestKind filters the health request and results
	// by `kind`.
	TestQuery string
	TestKind  string
	TestLabel string
}

// uiWebsearchEngines are the web search engines rextto exposes for gap filling.
var uiWebsearchEngines = []uiCheckboxOption{
	{Value: "tpb", Label: "The Pirate Bay"},
	{Value: "1337x", Label: "1337x"},
	{Value: "knaben", Label: "Knaben"},
	{Value: "nyaa", Label: "Nyaa"},
	{Value: "eztv", Label: "EZTV"},
	{Value: "btdig", Label: "BTDig"},
	{Value: "limetorrents", Label: "LimeTorrents"},
	{Value: "torrentscsv", Label: "TorrentsCSV"},
}

// uiContentFilterOptions are the script/keyword filters rextto offers.
var uiContentFilterOptions = []uiCheckboxOption{
	{Value: "[non-latino]", Label: "Non latino (cirillico, arabo, CJK…)"},
	{Value: "[cjk]", Label: "CJK (cinese, giapponese, coreano)"},
	{Value: "[cirillico]", Label: "Cirillico"},
	{Value: "[arabo]", Label: "Arabo"},
	{Value: "[ebraico]", Label: "Ebraico"},
	{Value: "[thai]", Label: "Thai"},
	{Value: "[porno]", Label: "Porno / contenuti per adulti"},
	{Value: "[musica]", Label: "Musica (mp3, flac, wav…)"},
}

// uiListField describes one column of a structured list editor.
// uiListFieldOption is one choice of a select field.
type uiListFieldOption struct {
	Value string
	Label string
}

type uiListField struct {
	Name        string
	Label       string
	Kind        string // text | number | bool | tags | secret | select | combo (suggestions + free text) | id (hidden record id)
	Placeholder string
	// Tooltip explains what the field does; it is rendered as a title on the
	// label and translated in every catalog. It must say something the label
	// does not already say.
	Tooltip string
	// Options are the choices of a select field.
	Options []uiListFieldOption
	// Wide gives the field two grid tracks on wide screens (URLs, API keys).
	Wide bool
	// Browse adds the server folder picker («Sfoglia») to a path field.
	Browse bool
}

// uiListEditor edits a list of structured records with real form rows, so the
// interface never shows raw JSON. GetPath/Unwrap load the list; PostPath plus
// Wrap (or PostKey for a setting) save it back.
type uiListEditor struct {
	Title    string
	Hint     string
	GetPath  string
	PostPath string
	Unwrap   string
	Wrap     string
	// PostKey, when set, saves the list as the JSON value of that setting
	// through /api/config/settings (used for the indexers).
	PostKey string
	// TestEndpoint, when set, renders a per-row "Testa" button that POSTs the
	// row's fields to that endpoint.
	TestEndpoint string
	Fields       []uiListField
}

var uiIndexerEditor = uiListEditor{
	Title:        "Indexer Torznab",
	Hint:         "Jackett, Prowlarr, indexarr o altri indexer Torznab. L'URL è la base (Gextto aggiunge il percorso Torznab).",
	GetPath:      "/api/config",
	Unwrap:       "indexers",
	PostPath:     "/api/config/settings",
	PostKey:      "indexers",
	TestEndpoint: "/api/indexer/test",
	Fields: []uiListField{
		{Name: "name", Label: "Nome", Kind: "text", Placeholder: "jackett / prowlarr / indexarr"},
		{Name: "url", Label: "URL base", Kind: "text", Placeholder: "http://127.0.0.1:9117", Wide: true},
		{Name: "api_key", Label: "API key", Kind: "secret", Wide: true},
		{Name: "manager", Label: "Tipo", Kind: "select", Options: []uiListFieldOption{
			{Value: "", Label: "Rilevato automaticamente"},
			{Value: "prowlarr", Label: "Prowlarr"},
			{Value: "jackett", Label: "Jackett"},
			{Value: "indexarr", Label: "indexarr"},
		}},
		{Name: "enabled", Label: "Attivo", Kind: "bool"},
	},
}

var uiAdvancedEditors = []uiListEditor{
	{
		Title: "Filtri per sorgente", Hint: "Parole chiave da accettare o scartare per una sorgente.",
		GetPath: "/api/config/source-filters", Unwrap: "filters", PostPath: "/api/config/source-filters", Wrap: "filters",
		Fields: []uiListField{
			{Name: "source", Label: "Sorgente", Kind: "text"},
			{Name: "keywords", Label: "Parole chiave", Kind: "tags", Placeholder: "separate da virgola"},
			{Name: "enabled", Label: "Attivo", Kind: "bool"},
		},
	},
	{
		Title: "Regole tag → cartella", Hint: "Associa un tag del torrent a una cartella temporanea e finale.",
		GetPath: "/api/tag-dir-rules", Unwrap: "items", PostPath: "/api/tag-dir-rules",
		Fields: []uiListField{
			{Name: "tag", Label: "Tag", Kind: "text"},
			{Name: "temp_dir", Label: "Cartella temporanea", Kind: "text"},
			{Name: "final_dir", Label: "Cartella finale", Kind: "text"},
		},
	},
	{
		Title: "Hook eventi", Hint: "Esegue un programma su determinati eventi.",
		GetPath: "/api/event-hooks", Unwrap: "items", PostPath: "/api/event-hooks",
		Fields: []uiListField{
			{Name: "name", Label: "Nome", Kind: "text"},
			{Name: "enabled", Label: "Attivo", Kind: "bool"},
			{Name: "events", Label: "Eventi", Kind: "tags", Placeholder: "vuoto = tutti"},
			{Name: "program", Label: "Programma", Kind: "text"},
			{Name: "args", Label: "Argomenti", Kind: "text"},
			{Name: "timeout_secs", Label: "Timeout (s)", Kind: "number"},
		},
	},
	{
		Title: "Regole di seed", Hint: "Limiti di seed per sorgente (indexer) e categoria, come i limiti per categoria di qBittorrent: vale la prima regola che corrisponde. Un campo vuoto usa il limite globale, 0 toglie il limite.",
		GetPath: "/api/seed-rules", Unwrap: "items", PostPath: "/api/seed-rules",
		Fields: []uiListField{
			{Name: "name", Label: "Nome", Kind: "text"},
			{Name: "source", Label: "Sorgente", Kind: "text", Placeholder: "es. mircrew (vuoto = tutte)"},
			{Name: "cross_seed", Label: "Cross-seed", Kind: "bool", Tooltip: "Consenti di seminare una copia identica già in libreria, senza scaricarla di nuovo"},
			{Name: "category", Label: "Categoria", Kind: "select", Options: []uiListFieldOption{
				{Value: "", Label: "Tutte"},
				{Value: "series", Label: "Serie TV"},
				{Value: "movie", Label: "Film"},
				{Value: "comic", Label: "Fumetti"},
				{Value: "other", Label: "Altro"},
			}},
			{Name: "ratio", Label: "Ratio", Kind: "number", Placeholder: "vuoto = globale"},
			{Name: "seed_days", Label: "Giorni di seed", Kind: "number", Placeholder: "vuoto = globale"},
			{Name: "idle_minutes", Label: "Inattivo per (minuti)", Kind: "number", Placeholder: "vuoto = globale"},
		},
	},
	{
		Title: "Profili di qualità", Hint: "Un nome per ogni combinazione di qualità accettate, audio minimo, lingua, sottotitoli ed esclusioni. Le qualità accettate sono anche il tetto dell'upgrade: dentro puoi prendere REPACK, PROPER e sorgente, codec, HDR o audio migliori, oppure scegli «Non sostituire mai». Sono modelli: scegliendo un profilo quando aggiungi una serie o un film, i suoi valori vengono copiati nel titolo e restano modificabili. La stessa lista è quella che vede Jellyseerr (/api/v3/qualityprofile). Le combinazioni già presenti nella libreria vengono aggiunte da sole finché non salvi la lista; se togli tutti i profili, vengono rigenerate dalla libreria.",
		GetPath: "/api/quality-profiles", Unwrap: "items", PostPath: "/api/quality-profiles",
		Fields: []uiListField{
			// The id travels with the row: renaming a profile keeps its number,
			// which is what a request manager (Jellyseerr) remembers.
			{Name: "id", Kind: "id"},
			{Name: "name", Label: "Nome", Kind: "text", Wide: true,
				Tooltip: "Compare nei menu delle serie e dei film e nella lista che Jellyseerr legge. Cambiando il nome il numero del profilo resta lo stesso."},
			{Name: "qualities", Label: "Qualità accettate", Kind: "text", Placeholder: "es. 720p, 1080p, 2160p", Wide: true,
				Tooltip: "Scrivi le risoluzioni accettate separate da virgola (720p, 1080p, 2160p). Vanno bene anche 720p+ per «da 720p in su», 480p-1080p per un intervallo, o vuoto per accettare tutto. Una release fuori dall'elenco non viene presa, e l'elenco è anche il tetto degli upgrade."},
			{Name: "upgrade", Label: "Upgrade", Kind: "select", Options: uiProfileUpgradeOptions,
				Tooltip: "Con «Migliora» una copia migliore sostituisce quella in archivio entro le qualità accettate, inclusi REPACK, PROPER e sorgente, codec, HDR o audio superiori. Con «Non sostituire mai» nessun file archiviato viene toccato; la soglia globale di stop resta attiva in entrambi i casi."},
			{Name: "audio", Label: "Audio minimo", Kind: "select", Options: uiAudioPresetOptions,
				Tooltip: "Una release con una traccia audio di livello inferiore al preset viene scartata. «Qualsiasi» non pone alcun limite."},
			{Name: "language", Label: "Lingua", Kind: "combo", Placeholder: "es. ita", Options: uiLanguagePresetOptions,
				Tooltip: "Lingua dell'audio richiesta, per esempio ita o ita,eng. Scrivi any per non porre limiti: se lasci vuoto vale invece la lingua predefinita di Gextto."},
			{Name: "subtitle", Label: "Sottotitoli", Kind: "combo", Placeholder: "vuoto = nessuno", Options: uiLanguagePresetOptions,
				Tooltip: "Sottotitoli preferiti della release, per esempio ita. Vuoto non impone nulla e any ha lo stesso effetto."},
			{Name: "exclude", Label: "Esclusioni", Kind: "text", Wide: true,
				Tooltip: "Parole che fanno scartare una release, separate da virgola (per esempio cam, ts). Si aggiungono a quelle già impostate sul singolo titolo."},
		},
	},
	{
		Title: "Cartelle osservate", Hint: "I .torrent trovati in queste cartelle vengono scaricati: il file viene letto e il suo contenuto aggiunto automaticamente alla sessione.",
		GetPath: "/api/watched-folders", Unwrap: "items", PostPath: "/api/watched-folders",
		Fields: []uiListField{
			{Name: "path", Label: "Cartella", Kind: "text", Browse: true, Wide: true},
			{Name: "enabled", Label: "Attiva", Kind: "bool"},
			{Name: "recursive", Label: "Ricorsiva", Kind: "bool"},
			{Name: "delete_after", Label: "Elimina dopo", Kind: "bool"},
		},
	},
}

// uiQualityPresetOptions are the resolutions Gextto recognises, offered by the
// profile editor as a value, a minimum («+») or a range.
var uiQualityPresetOptions = []uiListFieldOption{
	{Value: "", Label: "Qualsiasi"},
	{Value: "360p", Label: "360p"},
	{Value: "480p", Label: "480p"},
	{Value: "576p", Label: "576p"},
	{Value: "720p", Label: "720p"},
	{Value: "720p+", Label: "720p+"},
	{Value: "720p-1080p", Label: "720p-1080p"},
	{Value: "1080p", Label: "1080p"},
	{Value: "1080p+", Label: "1080p+"},
	{Value: "2160p", Label: "2160p 4K"},
	{Value: "2160p+", Label: "2160p+ 4K+"},
}

// uiProfileUpgradeOptions is the only upgrade choice left in a profile:
// improve inside the accepted qualities, or never replace an archived file.
var uiProfileUpgradeOptions = []uiListFieldOption{
	{Value: "improve", Label: "Migliora tra le qualità accettate"},
	{Value: "freeze", Label: "Non sostituire mai"},
}

// uiLanguagePresetOptions are the usual audio/subtitle language choices of the
// profile editor: suggestions of a field that also takes any other code (fre,
// spa, ita,eng,fre, ...). «multi» is not offered: it names a release with
// several audio tracks, not a language, and a title asks for the languages it
// wants (ita, ita,eng, any for no requirement).
var uiLanguagePresetOptions = []uiListFieldOption{
	{Value: "ita", Label: "Italiano"},
	{Value: "eng", Label: "Inglese"},
	{Value: "ita,eng", Label: "Italiano + Inglese"},
	{Value: "any", Label: "Qualsiasi"},
}

// uiAudioPresetOptions are the minimum-audio presets of the title forms
// (v2_audio_options), from the lowest to the highest.
var uiAudioPresetOptions = []uiListFieldOption{
	{Value: "", Label: "Qualsiasi"},
	{Value: "compressed-5.1", Label: "AAC / Opus 5.1+"},
	{Value: "standard-5.1", Label: "AC3 / 5.1"},
	{Value: "standard-7.1", Label: "AC3 7.1"},
	{Value: "high-5.1", Label: "DTS / DD+ 5.1+"},
	{Value: "high-7.1", Label: "DTS / DD+ 7.1"},
	{Value: "lossless-5.1", Label: "Lossless 5.1+ (TrueHD / DTS-HD)"},
	{Value: "lossless-7.1", Label: "Lossless 7.1 (TrueHD / DTS-HD)"},
}

type uiSearchEntry struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Tab   string `json:"tab"`
	Terms string `json:"terms,omitempty"`
}

// gxAutoManagedKey lists the settings the gx-torrent daemon controls by itself
// when self-management (gxtorrent_auto) is on: cache sizing and queue/slot
// tuning. They render as "Auto" instead of an editable value.
func gxAutoManagedKey(key string) bool {
	switch key {
	case "torrent_active_downloads", "torrent_active_seeds", "torrent_active_limit",
		"torrent_dont_count_slow_torrents",
		"torrent_dynamic_queue", "torrent_dynamic_queue_min", "torrent_dynamic_queue_max",
		"torrent_cache_size", "torrent_cache_expiry":
		return true
	}
	return false
}

// uiSettingsPageFrom builds one settings tab from the curated settings index
// and the live values. Legacy or dedicated-page-only keys are intentionally not
// copied into a catch-all tab. Only the active tab is rendered, which keeps the
// page small and usable on mobile.
func uiSettingsPageFrom(s *AppState, activeTab, mode string) uiSettingsPage {
	cfg := latestConfig(s)
	brief := v2SettingsIsBrief(mode)

	labels := map[string]string{}
	order := []string{}
	for _, tab := range uiSettingsTabs {
		labels[tab.ID] = tab.Label
		order = append(order, tab.ID)
	}
	fieldsByTab := map[string][]uiSettingField{}
	activeBackend := uiActiveTorrentBackend(cfg)
	origins, originsErr := SettingOrigins(s.cfg.DataDir)
	// The score weights lead the Qualità e upgrade tab; its other settings
	// (upgrade thresholds) follow them. In Facilitata the weights are internals
	// and stay in Esperto.
	if !brief {
		for _, def := range uiScoreSettingDefs {
			fieldsByTab["scores"] = append(fieldsByTab["scores"], uiSettingFieldFor(def.Key, def.Label, cfg.Settings[def.Key]))
		}
	}
	for _, def := range uiSettingsIndex {
		if _, ok := labels[def.Tab]; !ok {
			continue
		}
		if brief && !uiEssentialKeys[def.Key] {
			continue
		}
		value := ""
		if raw, present := cfg.Settings[def.Key]; present {
			value = raw
		}
		if def.Key == speedModeSetting {
			// Not stored: read from the switches it writes.
			value = speedModeOf(cfg)
		}
		field := uiSettingFieldFor(def.Key, def.Label, value)
		if def.Key == audioCleanupSetting && !settingTruthy(value) && !AudioCleanupAvailable() {
			// Off and missing tools: the switch cannot be turned on, and the row
			// says why. It stays in its section (Blocked, not Disabled).
			field.Blocked = true
			field.BlockedNote = audioCleanupUnavailableNote
		}
		// An unsaved per-day schedule shows the single window it replaces.
		if field.Kind == "week" && strings.TrimSpace(value) == "" {
			field.Week = uiWeekRowsFrom(speedScheduleWeek(cfg))
		}
		if !uiBackendAllows(uiSettingAllowedBackends(def.Key), activeBackend) {
			field.Disabled = true
			field.DisabledNote = uiTextf(s, "Non attivo con il motore «%s».", uiBackendLabel(activeBackend))
			field.DisabledEngine = uiBackendLabel(activeBackend)
		}
		// With gx-torrent self-management on, the daemon owns the cache and the
		// queue tuning: show those settings as "Auto" (managed) instead of
		// editable. Turning gxtorrent_auto off makes them editable again.
		if activeBackend == BackendGxTorrent && settingsBool(cfg, settingGxtorrentAuto, true) && gxAutoManagedKey(def.Key) {
			field.Managed = true
		}
		// The settings the guided tuning owns by itself (the connections per
		// torrent) render as "Auto" too, so they do not look like a number the
		// user has to pick. A value the user set by hand stays editable.
		if settingsBool(cfg, settingAutotuneAdaptive, true) && autoInternalTuningKeys[def.Key] {
			if originsErr != nil || origins[def.Key].Origin != OriginManual {
				field.Managed = true
			}
		}
		fieldsByTab[def.Tab] = append(fieldsByTab[def.Tab], field)
	}

	// Structured settings are edited with real forms (feed lines, indexer rows,
	// JSON editors turned into list editors); they are never repeated as raw
	// values.
	structured := map[string]struct{}{
		"url": {}, "indexers": {}, "source_filters": {},
		"tag_dir_rules": {}, "event_hooks": {}, "watched_folders": {}, "quality_profiles": {},
		seedRulesKey: {},
		// Edited as checkbox groups (see uiSourcesCheckboxGroups).
		"websearch_engines": {}, "content_filters": {},
		// Edited by the rename-composition editor (see uiRenameEditor).
		"rename_format": {}, "rename_template": {}, "rename_movie_template": {},
	}
	indexed := map[string]struct{}{}
	for _, def := range uiSettingsIndex {
		indexed[def.Key] = struct{}{}
	}
	// Unknown/score-override settings are Esperto only: in Facilitata the user
	// sees the curated limits, not the raw keys.
	keys := make([]string, 0, len(cfg.Settings))
	if !brief {
		for key := range cfg.Settings {
			// Legacy score_bonus_ita is not a supported scoring rule: language is
			// intentionally excluded from the quality score, so don't expose it as
			// an editable override in the Punteggi tab.
			if strings.EqualFold(key, "score_bonus_ita") {
				continue
			}
			if _, ok := indexed[key]; ok {
				continue
			}
			if _, ok := structured[key]; ok {
				continue
			}
			// Internal markers and settings with a dedicated editor are not repeated.
			if strings.HasPrefix(key, "_") || key == "download_tags" {
				continue
			}
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			// Unknown settings are normally legacy keys or values edited by a
			// dedicated page (backup, integrations, runtime controls, ...). Do not
			// expose them in a catch-all "Altro" tab: that made obsolete settings
			// such as aMule and aria2 look supported and duplicated current controls.
			// Quality score overrides are the one intentional exception; they are
			// grouped in the Punteggi tab and edited by ScoreEditor.
			if strings.HasPrefix(strings.ToLower(key), "score") {
				if uiScoreSettingKeys[key] || uiDeprecatedScoreSettingKeys[key] {
					continue
				}
				// Custom release groups have their own add/edit/delete interface in
				// the v2 score editor; don't expose them as anonymous key/value rows.
				if strings.HasPrefix(strings.ToLower(key), "score_group_") {
					continue
				}
				fieldsByTab["scores"] = append(fieldsByTab["scores"], uiSettingFieldFor(key, uiSettingAutoLabel(key), cfg.Settings[key]))
			}
		}
	}

	// These tabs always render even with no scalar field: they host structured
	// editors or the guided panels (performance shows the Gestione automatica
	// card in Facilitata, with every internal hidden).
	special := map[string]bool{"sources": true, "scores": true, "system": true, "performance": true}
	tabs := make([]uiSettingsTabRef, 0, len(order))
	for _, tab := range uiSettingsTabs {
		fields := fieldsByTab[tab.ID]
		if len(fields) == 0 && !special[tab.ID] {
			continue
		}
		// The essential rows of every panel come first, the internals after:
		// a limit the user must own is read before the tuning of a subsystem.
		fields = uiSettingsOrderFields(tab.ID, fields)
		fieldsByTab[tab.ID] = fields
		modified := 0
		for _, field := range fields {
			if field.Modified {
				modified++
			}
		}
		tabs = append(tabs, uiSettingsTabRef{ID: tab.ID, Label: tab.Label, Area: tab.Area, Intro: tab.Intro, Count: len(fields), Modified: modified})
	}
	if len(tabs) == 0 {
		tabs = append(tabs, uiSettingsTabRef{ID: "daemon", Label: "Daemon"})
	}

	active := uiSettingsCanonicalTab(activeTab)
	valid := false
	for _, tab := range tabs {
		if tab.ID == active {
			valid = true
			break
		}
	}
	if !valid {
		active = tabs[0].ID
		for _, tab := range tabs {
			if tab.ID == "daemon" {
				active = "daemon"
				break
			}
		}
	}
	for index := range tabs {
		tabs[index].Active = tabs[index].ID == active
	}

	page := uiSettingsPage{
		Tabs:     tabs,
		ActiveID: active,
		Fields:   fieldsByTab[active],
	}
	for _, ref := range tabs {
		page.ModifiedCount += ref.Modified
	}
	// The peer port: on the network tab, read the engine's mapping so the panel
	// can say whether it is open automatically, and in Facilitata drop the two
	// port rows when it is (nothing left to choose).
	if active == "network" {
		page.PeerPorts = uiPeerPortStatusFrom(activeEngineStats(s))
		if brief && page.PeerPorts.Auto {
			filtered := page.Fields[:0:0]
			for _, field := range page.Fields {
				if uiPeerPortKey(field.Key) {
					continue
				}
				filtered = append(filtered, field)
			}
			page.Fields = filtered
		}
	}
	// In Esperto each value says where it came from: the guided tuning ("gestito
	// dal sistema") or the user ("impostato da te"). In Facilitata the internals
	// are hidden and the limits are the user's, so the badge would only add noise.
	if !brief {
		if originsErr == nil {
			for index := range page.Fields {
				provenance, ok := origins[page.Fields[index].Key]
				if !ok {
					continue
				}
				switch provenance.Origin {
				case OriginAuto:
					page.Fields[index].OriginLabel = uiText(s, "gestito dal sistema")
				case OriginManual:
					page.Fields[index].OriginLabel = uiText(s, "impostato da te")
				}
				page.Fields[index].OriginTitle = strings.TrimSpace(provenance.Detail)
			}
		}
	}
	// The transfer backend is a fixed choice: render it as a select instead of
	// a free-text box.
	if active == "backend" {
		for index := range page.Fields {
			if page.Fields[index].Key == "torrent_backend" {
				page.Fields[index].Kind = "select"
				page.Fields[index].Options = uiTorrentBackendOptions(page.Fields[index].Value)
			}
		}
	}
	if active == "rename" {
		page.Rename = uiRenameEditorFrom(cfg)
	}
	uiHideDependentFields(page.Fields)
	page.Groups = uiSettingsGroups(active, page.Fields)
	if active == "backend" {
		// The binary path is not appended: the sentence stays translatable and
		// «Stato qBittorrent-nox» shows where the binary is installed.
		hint := "Scegli il motore dalla tendina «Motore torrent». Il binario gestito è scaricato e aggiornato da Gextto."
		qbittorrentButtons := []uiActionButton{
			{Label: "Installa / Ottimizza qBittorrent-nox", Class: "primary", Method: "POST", Path: "/api/torrent-backend/qbittorrent/update", Body: "{}", Hint: "Scarica o aggiorna qBittorrent-nox nella cartella dell'app e imposta le opzioni ottimali (URL locale, utente admin, gestione automatica)."},
			{Label: "Stato qBittorrent-nox", Method: "GET", Path: "/api/torrent-backend/qbittorrent/update", Body: "{}", Hint: "Mostra dove è installato qBittorrent-nox e se c'è un aggiornamento."},
			{Label: "Test connessione", Method: "POST", Path: "/api/torrent-backend/test", Body: "{}", Hint: "Verifica la connessione al qBittorrent-nox configurato."},
		}
		engineButtons := []uiActionButton{
			{Label: "Applica motore", Class: "primary", Method: "POST", Path: "/api/torrent-backend", Body: "{}", Hint: "Verifica il motore configurato e indica se serve un riavvio."},
		}
		for index := range page.Groups {
			switch {
			case strings.HasPrefix(page.Groups[index].Title, "qBittorrent"):
				page.Groups[index].Hint = hint
				page.Groups[index].Buttons = qbittorrentButtons
			case page.Groups[index].Title == "Motore torrent":
				page.Groups[index].Hint = "Dopo aver cambiato motore salva la scelta e premi «Applica motore»: Gextto verifica il motore e indica se serve un riavvio."
				page.Groups[index].Buttons = engineButtons
			}
		}
	}
	page.ShowSources = active == "sources"
	page.ListEditors = uiSettingsTabEditors(active)
	page.ShowEditors = len(page.ListEditors) > 0
	switch active {
	case "sources":
		// The Indexer Torznab editor and FlareSolverr live only in Integrazioni
		// (as in extto); here we keep the feed and the web-search/filter
		// settings, so the same form is not shown twice.
		page.EditorsFirst = true
		page.CheckboxGroups = uiSourcesCheckboxGroups(cfg)
	case "network":
		for index := range page.Groups {
			if page.Groups[index].Title == "Porte e interfacce" {
				page.Groups[index].Hint = "Porta peer usata dal motore torrent. «Test porte» verifica che sia in ascolto e inoltrata dal router (disponibile con gx-torrent)."
				page.Groups[index].Buttons = []uiActionButton{
					{Label: "Test porte", Method: "POST", Path: "/api/torrent-backend/portcheck", Body: "{}", Hint: "Controlla che la porta peer sia in ascolto e che il router la inoltri."},
				}
			}
		}
	case "notify":
		page.Actions = &uiActionSection{
			Label: "Prova le notifiche",
			Hint:  "Invia un messaggio di prova su tutti i canali configurati e mostra subito l'esito.",
			Buttons: []uiActionButton{
				{Label: "Invia notifica di test", Class: "primary", Method: "POST", Path: "/api/test-notification", Body: "{}", Hint: "Un provider lento o irraggiungibile fa fallire il test: controlla URL, token e log."},
			},
		}
	case "performance":
		page.Actions = &uiActionSection{
			Label: "Ottimizzazione",
			Hint:  "Ottimizza calcola cache e buffer in base alla RAM e adatta la coda dinamica durante il funzionamento. Con l'ottimizzazione continua attiva i campi Download attivi, Seed attivi, Limite torrent attivi e Cache disco sono gestiti automaticamente (Auto).",
			Buttons: []uiActionButton{
				{Label: "Ottimizza", Class: "primary", Method: "POST", Path: "/api/torrents/optimize_settings", Body: "{}", Hint: "Applica una base sicura e suggerisce cache e buffer in base alla RAM."},
			},
		}
	case "maintenance":
		// The check is configured and driven in the same place: the options
		// here and, right below them, the panel with progress, actions and the
		// damaged files.
		for index := range page.Groups {
			if page.Groups[index].Title == "Controllo integrità file" {
				page.Groups[index].Hint = "Il controllo gira in secondo piano, un file alla volta. Sotto le opzioni trovi l'avanzamento, i file danneggiati con Riscarica e i pulsanti per avviarlo, interromperlo o ricominciare da capo a mano."
			}
		}
	}

	entries := make([]uiSearchEntry, 0, len(cfg.Settings))
	for _, def := range uiSettingsIndex {
		entries = append(entries, uiSearchEntry{Key: def.Key, Label: def.Label, Tab: def.Tab, Terms: uiSettingSearchTerms[def.Key]})
	}
	for _, def := range uiScoreSettingDefs {
		entries = append(entries, uiSearchEntry{Key: def.Key, Label: def.Label, Tab: def.Tab})
	}
	for _, key := range keys {
		if strings.HasPrefix(strings.ToLower(key), "score") && !uiDeprecatedScoreSettingKeys[key] {
			entries = append(entries, uiSearchEntry{Key: key, Label: uiSettingAutoLabel(key), Tab: "scores"})
		}
	}
	// Special editors have no single setting key: point the search at their tab.
	entries = append(entries, uiSettingsEditorSearchEntries...)
	page.SearchIndexJSON = uiJSON(entries)
	return page
}

// uiSettingsOrderFields puts the essential rows of each panel first, keeping
// the panels in the order the index declares: "where data goes" and "the speed
// limit" are read before the cache sizing of a subsystem.
func uiSettingsOrderFields(tab string, fields []uiSettingField) []uiSettingField {
	order := []string{}
	members := map[string][]uiSettingField{}
	for _, field := range fields {
		title := uiSettingGroupTitle(tab, field.Key)
		if _, ok := members[title]; !ok {
			order = append(order, title)
		}
		members[title] = append(members[title], field)
	}
	out := make([]uiSettingField, 0, len(fields))
	for _, title := range order {
		essential := make([]uiSettingField, 0, len(members[title]))
		rest := []uiSettingField{}
		for _, field := range members[title] {
			if uiEssentialKeys[field.Key] {
				essential = append(essential, field)
				continue
			}
			rest = append(rest, field)
		}
		out = append(out, essential...)
		out = append(out, rest...)
	}
	return out
}

// uiSettingsGroups splits the fields of a tab into the titled panels rextto
// uses, keeping the order the fields arrive in, both of the groups and of the
// rows inside them.
func uiSettingsGroups(tab string, fields []uiSettingField) []uiSettingGroup {
	if len(fields) == 0 {
		return nil
	}
	order := []string{}
	grouped := map[string][]uiSettingField{}
	for _, field := range fields {
		title := uiSettingGroupTitle(tab, field.Key)
		if _, ok := grouped[title]; !ok {
			order = append(order, title)
		}
		grouped[title] = append(grouped[title], field)
	}
	if tab == "scores" {
		// The upgrade rules lead the tab and the weights follow, whatever the
		// order of the fields: most people only need the rules.
		sort.SliceStable(order, func(i, j int) bool {
			return uiScoreGroupRank(order[i]) < uiScoreGroupRank(order[j])
		})
	}
	groups := make([]uiSettingGroup, 0, len(order))
	for _, title := range order {
		group := uiSettingGroup{Title: title, Fields: grouped[title], Collapsed: uiCollapsedSettingGroups[title]}
		// The score weights read best as a compact two-column grid. Each macro
		// card keeps its logical subgroups (4K/FHD/HD/SD, Codec video, Sorgente,
		// HDR/DV; audio codec groups; release fixes) so collapsing the page into
		// macro-cards does not hide the previous grouping. The weights are
		// closed by default: they are a detail, the upgrade rules are not.
		if tab == "scores" && len(grouped[title]) > 0 {
			group.Hint = uiScoreGroupHint(title)
			if _, weights := uiScoreGroupTitle(grouped[title][0].Key); weights {
				group.Grid = true
				group.Collapsed = true
				group.Subgroups = uiScoreSubgroups(grouped[title])
			}
		}
		groups = append(groups, group)
	}
	return groups
}

// uiScoreGroupRank orders the panels of the Qualità e upgrade tab: upgrade
// rules first, then the video, audio and release weights.
func uiScoreGroupRank(title string) int {
	for index, known := range []string{uiScoreRulesGroup, "Video", "Audio", "Correzioni release"} {
		if title == known {
			return index
		}
	}
	return 10
}

// uiScoreRulesGroup is the panel of the upgrade rules (thresholds and the
// replacement switch), the first one of the Qualità e upgrade tab.
const uiScoreRulesGroup = "Upgrade e sostituzione"

// uiSourcesCheckboxGroups builds the two checkbox editors of the Sorgenti tab
// (Motori web, Filtri contenuto) from the stored JSON arrays.
func uiSourcesCheckboxGroups(cfg *Config) []uiCheckboxGroup {
	engines := uiCheckboxGroup{
		Key:       "websearch_engines",
		Title:     "Motori web",
		Hint:      "Spunta i motori di ricerca da usare per i gap.",
		TestQuery: "1080p",
		TestKind:  "engine",
		TestLabel: "Testa motori",
	}
	for _, option := range uiWebsearchEngines {
		option.Selected = settingListContains(cfg, "websearch_engines", option.Value)
		engines.Options = append(engines.Options, option)
	}

	filters := uiCheckboxGroup{
		Key:               "content_filters",
		Title:             "Filtri contenuto esclusi",
		Hint:              "Le release che contengono queste parole o script (es. [non-latino], [porno]) vengono escluse. Le modifiche si salvano subito.",
		Custom:            true,
		CustomPlaceholder: "Filtro personalizzato",
	}
	known := map[string]bool{}
	for _, option := range uiContentFilterOptions {
		option.Selected = settingListContains(cfg, "content_filters", option.Value)
		known[strings.ToLower(option.Value)] = true
		filters.Options = append(filters.Options, option)
	}
	// Custom filters already stored (not one of the presets) stay visible and
	// removable like the preset ones.
	for _, value := range settingList(cfg, "content_filters") {
		if known[strings.ToLower(value)] {
			continue
		}
		filters.Options = append(filters.Options, uiCheckboxOption{Value: value, Label: value, Selected: true})
	}
	return []uiCheckboxGroup{engines, filters}
}

// settingList parses a JSON-array setting into its string items.
func settingList(cfg *Config, key string) []string {
	if cfg == nil {
		return nil
	}
	items, ok := uiJSONScalarList(cfg.Settings[key])
	if !ok {
		return nil
	}
	return items
}

// settingListContains reports whether a JSON-array setting contains a value.
func settingListContains(cfg *Config, key, value string) bool {
	for _, item := range settingList(cfg, key) {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return true
		}
	}
	return false
}

// uiSettingAutoLabel prettifies the label of a setting that is not in the
// curated index (score weights, internal keys) so a raw key is never shown as
// the field name.
func uiSettingAutoLabel(key string) string {
	for _, prefix := range []string{"score_res_", "score_source_", "score_codec_", "score_audio_", "score_channels_", "score_bonus_"} {
		if strings.HasPrefix(key, prefix) {
			return strings.TrimPrefix(key, prefix)
		}
	}
	if strings.HasPrefix(key, "score_group_") {
		return "Gruppo " + strings.TrimPrefix(key, "score_group_")
	}
	return key
}

// uiSettingGroupTitle assigns a setting to a labelled group. A tab large enough
// to need sub-groups (Velocità e rete, Code e prestazioni) uses them; the others
// render a single panel with the tab name.
func uiSettingGroupTitle(tab, key string) string {
	if group := uiSettingGroupByKey[key]; group != "" {
		return group
	}
	// Only the score weights are not in the curated index (user-saved score
	// overrides included): they are grouped by their prefix.
	if tab == "scores" {
		if title, ok := uiScoreGroupTitle(key); ok {
			return title
		}
		return "Punteggi qualità"
	}
	return "Impostazioni"
}

// uiScoreGroupTitle returns the panel of a score weight from its prefix.
func uiScoreGroupTitle(key string) (string, bool) {
	lowered := strings.ToLower(key)
	switch {
	case strings.HasPrefix(lowered, "score_res_"), strings.HasPrefix(lowered, "score_source_"),
		strings.HasPrefix(lowered, "score_codec_"):
		return "Video", true
	case lowered == "score_bonus_dv", lowered == "score_bonus_hdr":
		return "Video", true
	case strings.HasPrefix(lowered, "score_audio_"), strings.HasPrefix(lowered, "score_channels_"):
		return "Audio", true
	case lowered == "score_bonus_proper", lowered == "score_bonus_repack", lowered == "score_bonus_real":
		return "Correzioni release", true
	case strings.HasPrefix(lowered, "score_bonus_"):
		return "Bonus", true
	case strings.HasPrefix(lowered, "score_group_"):
		return "Gruppi custom", true
	}
	return "", false
}

// uiScoreSubgroups groups the fields of one score macro-card into the titled
// blocks shown inside it, preserving field order.
func uiScoreSubgroups(fields []uiSettingField) []uiSettingSubgroup {
	order := []string{}
	grouped := map[string][]uiSettingField{}
	for _, field := range fields {
		title := uiScoreSubgroupTitle(field.Key)
		if _, ok := grouped[title]; !ok {
			order = append(order, title)
		}
		grouped[title] = append(grouped[title], field)
	}
	// A card with a single block needs no inner title.
	if len(order) < 2 {
		return nil
	}
	subgroups := make([]uiSettingSubgroup, 0, len(order))
	for _, title := range order {
		subgroups = append(subgroups, uiSettingSubgroup{Title: title, Fields: grouped[title], Grid: true})
	}
	return subgroups
}

// uiScoreSubgroupTitle maps a score key to the block inside its macro-card.
func uiScoreSubgroupTitle(key string) string {
	lowered := strings.ToLower(key)
	switch {
	case lowered == "score_res_2160p":
		return "4K"
	case lowered == "score_res_1080p":
		return "Full HD"
	case lowered == "score_res_720p":
		return "HD"
	case lowered == "score_res_360p", lowered == "score_res_480p", lowered == "score_res_576p":
		return "SD"
	case strings.HasPrefix(lowered, "score_codec_"):
		return "Codec video"
	case strings.HasPrefix(lowered, "score_source_"):
		return "Sorgente"
	case lowered == "score_bonus_dv", lowered == "score_bonus_hdr":
		return "HDR / Dolby Vision"
	case lowered == "score_audio_lossless":
		return "Lossless"
	case lowered == "score_audio_high":
		return "DTS / DD+"
	case lowered == "score_audio_standard":
		return "AC3 / 5.1"
	case lowered == "score_audio_compressed":
		return "AAC / Opus"
	case lowered == "score_audio_mp3":
		return "MP3"
	case lowered == "score_audio_objects", strings.HasPrefix(lowered, "score_channels_"):
		return "Canali e oggetti"
	case lowered == "score_bonus_proper", lowered == "score_bonus_repack", lowered == "score_bonus_real":
		return "Correzioni"
	}
	return "Altre impostazioni"
}

// uiScoreGroupHint explains the panels of the score editor.
func uiScoreGroupHint(title string) string {
	switch title {
	case "Video":
		return "Pesi per risoluzione, sorgente, codec video e HDR/Dolby Vision."
	case "Audio":
		return "Pesi per codec audio, canali e audio a oggetti."
	case "Correzioni release":
		return "Pesi per le correzioni PROPER, REPACK e REAL. I bonus per release group sono nel pannello Gruppi custom."
	case uiScoreRulesGroup:
		return "Quando una release migliore sostituisce quella in libreria. Conta solo la qualità: dimensione, sottotitoli e salute dello swarm aiutano a scegliere tra release equivalenti, ma da soli non fanno mai riscaricare."
	}
	return ""
}

// uiCollapsedSettingGroups are panels closed by default: rarely needed knobs.
var uiCollapsedSettingGroups = map[string]bool{"Per esperti": true}

// uiHideDependentFields hides the rows whose controlling switch is off. A
// switch that is managed or not used by the active engine never hides
// anything: its own value is not what decides.
func uiHideDependentFields(fields []uiSettingField) {
	parents := map[string]uiSettingField{}
	for _, field := range fields {
		parents[field.Key] = field
	}
	for index := range fields {
		// "key=a|b" depends on a choice: shown while the choice is a or b.
		parentKey, values, onChoice := strings.Cut(fields[index].DependsOn, "=")
		parent, ok := parents[parentKey]
		if !ok || parent.Managed || parent.Disabled {
			continue
		}
		if onChoice {
			fields[index].Hidden = !slices.Contains(strings.Split(values, "|"), parent.Value)
			continue
		}
		if parent.Kind != "bool" {
			continue
		}
		fields[index].Hidden = !parent.BoolValue
	}
	// A row whose controlling row is hidden is hidden too: the emule-qt
	// address depends on the eD2k core, which depends on eD2k being on.
	for changed := true; changed; {
		changed = false
		hidden := map[string]bool{}
		for _, field := range fields {
			hidden[field.Key] = field.Hidden
		}
		for index := range fields {
			parentKey, _, _ := strings.Cut(fields[index].DependsOn, "=")
			if !fields[index].Hidden && parentKey != "" && hidden[parentKey] {
				fields[index].Hidden, changed = true, true
			}
		}
	}
	// The schedule switch is set by «Come si decide la velocità»: its row
	// stays in the page (API and older links), never shown.
	for index := range fields {
		if fields[index].Key == "torrent_sched_enabled" {
			fields[index].Hidden, fields[index].DependsOn = true, ""
		}
	}
	// The single speed window is edited through the per-day table (which
	// shows its values until saved): its rows stay in the page, never shown.
	for index := range fields {
		if uiSchedSingleWindowKeys[fields[index].Key] {
			fields[index].Hidden, fields[index].DependsOn = true, ""
		}
	}
}

// uiSchedSingleWindowKeys are the older single-window speed schedule
// settings, superseded in the page by libtorrent_sched_week. They are still
// read as the fallback of an unsaved per-day schedule (speedScheduleWeek).
var uiSchedSingleWindowKeys = map[string]bool{
	"torrent_sched_start": true, "torrent_sched_end": true, "torrent_sched_days": true,
	"torrent_sched_dl_limit": true, "torrent_sched_ul_limit": true,
}

// uiSettingsTabEditors returns the structured list editors shown on a tab.
func uiSettingsTabEditors(tab string) []uiListEditor {
	paths := map[string][]string{
		"sources": {"/api/config/source-filters", "/api/watched-folders"},
		"scores":  {"/api/quality-profiles"},
		"rename":  {"/api/tag-dir-rules"},
		"notify":  {"/api/event-hooks"},
		"seeding": {"/api/seed-rules"},
	}[tab]
	editors := []uiListEditor{}
	for _, path := range paths {
		for _, editor := range uiAdvancedEditors {
			if editor.GetPath == path {
				editors = append(editors, editor)
			}
		}
	}
	return editors
}

// uiSettingsEditorSearchEntries point the settings search at the structured
// editors, which have no single setting key.
var uiSettingsEditorSearchEntries = []uiSearchEntry{
	// The indexer/manager editor lives in the Integrazioni page; the result
	// opens the Sorgenti tab, whose entry point links to it.
	{Key: "", Label: "Indexer e manager", Tab: "sources", Terms: "prowlarr jackett indexarr torznab indexer manager sorgenti fonti"},
	{Key: "", Label: "Feed RSS", Tab: "sources"},
	{Key: "", Label: "Motori web", Tab: "sources"},
	{Key: "", Label: "Filtri contenuto esclusi", Tab: "sources"},
	{Key: "", Label: "Filtri per sorgente", Tab: "sources"},
	{Key: "", Label: "Cartelle osservate", Tab: "sources"},
	{Key: "", Label: "Profili di qualità", Tab: "scores", Terms: "profilo qualità jellyseerr sonarr radarr"},
	{Key: "", Label: "Gruppi custom", Tab: "scores"},
	{Key: "", Label: "Composizione del nome", Tab: "rename"},
	{Key: "", Label: "Regole tag → cartella", Tab: "rename"},
	{Key: "", Label: "Hook eventi", Tab: "notify"},
	{Key: "", Label: "Regole di seed", Tab: "seeding", Terms: "ratio seed tracker privato indexer categoria inattivo"},
}

// uiSettingCapability ties an option to the engine capability it configures
// (capabilityLevels): the option is active only with the engines whose level is
// not "none". TestSettingCapabilitiesFollowTheMatrix keeps the two aligned.
var uiSettingCapability = map[string]string{
	"torrent_holepunch":                   "holepunch",
	"torrent_max_connections_per_torrent": "connections",
	"torrent_connections_auto":            "connections",
	"torrent_ramdisk_enabled":             "ramdisk",
	"torrent_ramdisk_dir":                 "ramdisk",
	"torrent_ramdisk_threshold_gb":        "ramdisk",
	"torrent_ramdisk_margin_gb":           "ramdisk",
	"torrent_ramdisk_min_free_bytes":      "ramdisk",
}

// uiSettingGxTorrentOnly lists the transfer options only gx-torrent reads:
// Gextto pushes them to its daemon (start arguments or queue policy), while
// qBittorrent keeps its own network, protocol, queue and cache configuration.
// With qBittorrent active they are shown as not active instead of as controls
// that silently do nothing.
var uiSettingGxTorrentOnly = map[string]bool{
	"torrent_port_min": true, "torrent_port_max": true,
	"torrent_listen_interfaces": true, "torrent_outgoing_interface": true,
	"torrent_dht": true, "torrent_pex": true, "torrent_lsd": true,
	"torrent_upnp": true, "torrent_natpmp": true, "torrent_utp": true,
	"torrent_limit_lan_peers":              true,
	"torrent_seeding_outgoing_connections": true,
	"torrent_upload_trading_share":         true, "torrent_client_filter": true, "torrent_client_filter_list": true,
	"torrent_tracker_list": true, "torrent_tracker_list_url": true,
	"torrent_peer_country": true, "torrent_geoip_file": true,
	"torrent_dht_bootstrap_nodes": true, "torrent_encryption": true,
	"torrent_apply_ip_filter": true, "torrent_ipfilter_url": true, "torrent_banned_ips": true,
	"torrent_dynamic_queue": true, "torrent_dynamic_queue_min": true, "torrent_dynamic_queue_max": true,
	"torrent_dont_count_slow_torrents": true, "torrent_active_seeds": true, "torrent_active_limit": true,
	"torrent_preallocate": true, "torrent_cache_size": true, "torrent_cache_expiry": true,
}

// uiSettingAllowedBackends lists the torrent engines a setting applies to. A
// nil/empty result means every engine.
func uiSettingAllowedBackends(key string) []string {
	switch {
	case strings.HasPrefix(key, "qbittorrent_"):
		return []string{BackendQbittorrent}
	case strings.HasPrefix(key, "gxtorrent_"), uiSettingGxTorrentOnly[key]:
		return []string{BackendGxTorrent}
	}
	if capability, ok := uiSettingCapability[key]; ok {
		allowed := []string{}
		for _, backend := range []string{BackendGxTorrent, BackendQbittorrent} {
			if level := capabilityLevels[backend][capability]; level != "" && level != "none" {
				allowed = append(allowed, backend)
			}
		}
		return allowed
	}
	return nil
}

func uiBackendAllows(allowed []string, backend string) bool {
	// nil is "every engine"; an empty, non-nil list is "no engine" (a
	// capability no engine has).
	if allowed == nil {
		return true
	}
	for _, candidate := range allowed {
		if candidate == backend {
			return true
		}
	}
	return false
}

// uiActiveTorrentBackend returns the configured transfer backend, defaulting to
// gx-torrent.
func uiActiveTorrentBackend(cfg *Config) string {
	return TorrentBackendName(cfg)
}

// uiRenameEditorFrom builds the rename-composition editor of the Rinomina tab.
func uiRenameEditorFrom(cfg *Config) *uiRenameEditor {
	format := strings.TrimSpace(cfg.RenameFormat)
	if format == "" {
		format = defaultRenameFormatValue
	}
	template := cfg.RenameTemplate
	if strings.TrimSpace(template) == "" {
		template = defaultRenameTemplateValue
	}
	movieTemplate := cfg.RenameMovieTemplate
	if strings.TrimSpace(movieTemplate) == "" {
		movieTemplate = defaultRenameMovieTemplateValue
	}
	return &uiRenameEditor{
		Format:        format,
		Template:      template,
		MovieTemplate: movieTemplate,
		MovieTokens: []uiRenameToken{
			{Token: "{Titolo}", Label: "Titolo"},
			{Token: "{Anno}", Label: "Anno"},
			{Token: "{Source}", Label: "Sorgente"},
			{Token: "{Gruppo}", Label: "Gruppo"},
			{Token: "{Risoluzione}", Label: "Risoluzione"},
			{Token: "{VideoCodec}", Label: "Video codec"},
			{Token: "{Audio}", Label: "Audio"},
			{Token: "{AudioCodec}", Label: "Audio codec"},
			{Token: "{Canali}", Label: "Canali"},
			{Token: "{HDR}", Label: "HDR"},
			{Token: "{Lingue}", Label: "Lingue"},
		},
		Formats: []uiFormOption{
			{Value: "base", Label: "Base", Selected: format == "base"},
			{Value: "standard", Label: "Standard", Selected: format == "standard"},
			{Value: "full", Label: "Completo", Selected: format == "full" || format == "completo"},
			{Value: "custom", Label: "Personalizzato", Selected: format == "custom"},
		},
		Tokens: []uiRenameToken{
			{Token: "{Serie}", Label: "Serie"},
			{Token: "{Stagione}", Label: "Stagione"},
			{Token: "{Episodio}", Label: "Episodio"},
			{Token: "{Titolo}", Label: "Titolo"},
			{Token: "{Source}", Label: "Sorgente"},
			{Token: "{Gruppo}", Label: "Gruppo"},
			{Token: "{Risoluzione}", Label: "Risoluzione"},
			{Token: "{VideoCodec}", Label: "Video codec"},
			{Token: "{Audio}", Label: "Audio"},
			{Token: "{AudioCodec}", Label: "Audio codec"},
			{Token: "{Canali}", Label: "Canali"},
			{Token: "{HDR}", Label: "HDR"},
			{Token: "{Lingue}", Label: "Lingue"},
		},
	}
}

// uiTorrentBackendOptions is the combo list of the transfer engines.
func uiTorrentBackendOptions(value string) []uiFormOption {
	value = strings.TrimSpace(value)
	if value == "" {
		value = DefaultTorrentBackend
	}
	if !isKnownTorrentBackend(strings.ToLower(value)) {
		// A removed or unknown backend is normalised to gx-torrent at runtime
		// (TorrentBackendName); show the same here.
		value = BackendGxTorrent
	}
	options := []uiFormOption{
		{Value: BackendQbittorrent, Label: uiBackendLabel(BackendQbittorrent), Selected: value == BackendQbittorrent},
		{Value: BackendGxTorrent, Label: "gx-torrent (predefinito)", Selected: value == BackendGxTorrent},
	}
	if value != BackendQbittorrent && value != BackendGxTorrent {
		options = append([]uiFormOption{{Value: value, Label: value + " (non valido)", Selected: true}}, options...)
		for index := 1; index < len(options); index++ {
			options[index].Selected = false
		}
	}
	return options
}

// uiSettingFieldFor builds the editable field of a setting from its stored
// value ("" when never saved), then applies the presentation metadata.
func uiSettingFieldFor(key, label, value string) uiSettingField {
	field := uiSettingFieldBase(key, label, value)
	uiApplySettingMeta(&field, value)
	// A scaled unit (seconds stored, hours shown) is converted for the page; the
	// save path converts it back to the stored unit.
	if uiSettingMetaByKey[key].Scale > 1 {
		field.Value = uiSettingDisplayNumber(key, field.Value)
		field.Default = uiSettingDisplayNumber(key, field.Default)
	}
	return field
}

// uiApplySettingMeta sets the unit, special-value note, dependency, control
// type and default of a field. stored is the raw saved value ("" if unset).
func uiApplySettingMeta(field *uiSettingField, stored string) {
	meta := uiSettingMetaByKey[field.Key]
	field.Unit, field.Zero, field.DependsOn = meta.Unit, meta.Zero, meta.DependsOn
	def, hasDefault := uiSettingDefaults[field.Key]
	// Secrets and structured values never expose a default. List-like controls
	// (tags, area: e.g. blacklist, extra settings) keep their raw kind but still
	// get the default, so «Predefinito» works there too.
	refineKind := true
	switch field.Kind {
	case "secret", "structured":
		return
	case "tags", "area":
		refineKind = false
	}
	if refineKind {
		switch meta.Kind {
		case "time":
			field.Kind = "time"
		case "days":
			field.Kind = "days"
			field.Options = uiDaysOptions(field.Value)
		case "week":
			field.Kind = "week"
			field.Week = uiWeekRows(field.Value)
		case "url":
			if field.Kind == "text" {
				field.Kind = "url"
			}
		case "select":
			selected := strings.TrimSpace(field.Value)
			options := make([]uiFormOption, 0, len(meta.Options)+1)
			found := false
			for _, option := range meta.Options {
				option.Selected = option.Value == selected
				found = found || option.Selected
				options = append(options, option)
			}
			if selected != "" && !found {
				options = append([]uiFormOption{{Value: selected, Label: selected + " (personalizzata)", Selected: true}}, options...)
			}
			field.Kind, field.Options = "select", options
		case "langcombo":
			// A native dropdown with an «Other language…» entry that reveals a
			// free-text field, so any ISO 639 code can be typed.
			selected := strings.TrimSpace(field.Value)
			options := make([]uiFormOption, 0, len(meta.Options)+1)
			found := false
			for _, option := range meta.Options {
				option.Selected = option.Value == selected
				found = found || option.Selected
				options = append(options, option)
			}
			options = append(options, uiFormOption{Value: "__custom__", Label: "Altra lingua…", Selected: !found})
			field.Kind, field.Options = "langcombo", options
			field.Custom = !found
		}
		// The stored value alone cannot tell a boolean or a number when the key
		// was never saved or uses another spelling ("1"): the default can.
		if field.Kind == "text" {
			defLower := strings.ToLower(strings.TrimSpace(def))
			switch {
			case uiIsBoolSpelling(defLower) && !uiIsNumber(defLower) && (strings.TrimSpace(field.Value) == "" || uiIsBoolSpelling(field.Value)):
				field.Kind = "bool"
				field.BoolValue, field.TrueValue, field.FalseValue = uiBoolValues(field.Value)
			case uiIsNumber(def) && (strings.TrimSpace(field.Value) == "" || uiIsNumber(field.Value)):
				field.Kind = "number"
			}
		}
		if field.Kind == "number" && field.Step == "" {
			field.Step = "any"
			if uiScoreSettingKeys[field.Key] {
				field.Step = "1"
			}
		}
	}
	// uiSettingNoPrefill keeps list/JSON values out of the textarea so an
	// accidental Save cannot overwrite the stored structure. It must not hide
	// the deliberate «Predefinito» action though: the default is exposed on the
	// row and only applied when the user clicks the button. Secrets never get a
	// default; a registered empty default is a real value ("no override"), so it
	// resets the field to empty.
	if !hasDefault || uiSettingIsSecret(field.Key) {
		return
	}
	field.HasDefault = true
	if def == "" {
		if strings.TrimSpace(stored) != "" {
			field.Modified = true
		}
		return
	}
	field.Default = def
	if field.Kind == "bool" {
		defBool, _, _ := uiBoolValues(def)
		field.Default = field.FalseValue
		if defBool {
			field.Default = field.TrueValue
		}
	}
	if strings.TrimSpace(stored) != "" && !uiSettingSameValue(*field, stored, def) {
		field.Modified = true
	}
}

func uiSettingFieldBase(key, label, value string) uiSettingField {
	// Mirror rextto/extto: when the key was never saved, show the documented
	// default instead of an empty control. Secrets and list-like values keep the
	// default only as a placeholder so they are never written by accident.
	// A yes/no setting saved as a one-item JSON list (["true"], written by an old
	// list editor) is still one yes/no value: unwrap it, or the list rule below
	// would turn the switch or combo into a one-value-per-line text area.
	if def := strings.TrimSpace(uiSettingDefaults[key]); uiIsBoolSpelling(def) && !uiIsNumber(def) {
		if items, ok := uiJSONScalarList(value); ok && len(items) == 1 && uiIsBoolSpelling(items[0]) {
			value = items[0]
		}
	}
	placeholder := ""
	if strings.TrimSpace(value) == "" {
		if def := uiSettingDefault(key); def != "" {
			placeholder = def
			if !uiSettingIsSecret(key) && !uiSettingNoPrefill[key] {
				value = def
			}
		}
	}
	field := uiSettingField{
		Key:         key,
		Label:       label,
		Value:       value,
		Placeholder: placeholder,
		Kind:        uiSettingKind(key, value),
		Hint:        uiSettingTooltip(key),
	}
	if key == "active" {
		// A two-choice combo instead of a switch: it says "Attivo / Non attivo",
		// so the user reads what the cycle is doing instead of guessing a toggle.
		on := settingTruthy(value)
		field.Kind = "select"
		field.Options = []uiFormOption{
			{Value: "true", Label: "Attivo", Selected: on},
			{Value: "false", Label: "Non attivo", Selected: !on},
		}
	}
	if key == "cleanup_action" {
		selected := strings.TrimSpace(value)
		if selected != "delete" {
			selected = "move"
		}
		field.Kind = "select"
		field.Options = []uiFormOption{
			{Value: "move", Label: "Sposta nel trash", Selected: selected == "move"},
			{Value: "delete", Label: "Elimina definitivamente", Selected: selected == "delete"},
		}
	}
	if key == "torrent_encryption" {
		selected := strings.TrimSpace(value)
		if selected != "0" && selected != "2" {
			selected = "1"
		}
		field.Kind = "select"
		field.Options = []uiFormOption{
			{Value: "0", Label: "Disattivata", Selected: selected == "0"},
			{Value: "1", Label: "Attivata", Selected: selected == "1"},
			{Value: "2", Label: "Forzata", Selected: selected == "2"},
		}
	}
	if key == "torrent_outgoing_interface" {
		selected := strings.TrimSpace(value)
		field.Kind = "select"
		field.Options = []uiFormOption{{
			Value: "", Label: "Auto (interfaccia predefinita)", Selected: selected == "",
		}}
		found := false
		for _, iface := range internalutils.NetworkInterfaces() {
			if iface.Name == selected {
				found = true
			}
			label := iface.Name
			if iface.Kind != "" {
				label += " · " + iface.Kind
			}
			if iface.IP != "" {
				label += " · " + iface.IP
			}
			field.Options = append(field.Options, uiFormOption{Value: iface.Name, Label: label, Selected: iface.Name == selected})
		}
		if selected != "" && !found {
			field.Options = append([]uiFormOption{{
				Value: selected, Label: selected + " (non rilevata)", Selected: true,
			}}, field.Options...)
		}
	}
	if key == "tvdb_language" || key == "tmdb_language" || key == "default_language" {
		field.Kind = "select"
		field.Options = uiLanguageOptions(key, strings.TrimSpace(value))
	}
	if items, ok := uiJSONScalarList(value); ok {
		field.Kind = "tags"
		field.TagJSON = true
		field.Value = strings.Join(items, "\n")
		return field
	}
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			switch parsed.(type) {
			case map[string]any, []any:
				// A structured object (or array of objects) is never shown as
				// raw JSON; it is edited through its dedicated editor.
				field.Kind = "structured"
				return field
			}
		}
	}
	if field.Kind == "bool" {
		field.BoolValue, field.TrueValue, field.FalseValue = uiBoolValues(value)
	}
	return field
}

func uiLanguageOptions(key, selected string) []uiFormOption {
	type languageOption struct {
		Value string
		Label string
	}
	var options []languageOption
	if key == "tmdb_language" {
		options = []languageOption{
			{Value: "it-IT", Label: "Italiano"},
			{Value: "en-US", Label: "Inglese (USA)"},
			{Value: "en-GB", Label: "Inglese (Regno Unito)"},
			{Value: "es-ES", Label: "Spagnolo"},
			{Value: "fr-FR", Label: "Francese"},
			{Value: "de-DE", Label: "Tedesco"},
			{Value: "pt-PT", Label: "Portoghese"},
			{Value: "pt-BR", Label: "Portoghese (Brasile)"},
			{Value: "ja-JP", Label: "Giapponese"},
			{Value: "ko-KR", Label: "Coreano"},
			{Value: "zh-CN", Label: "Cinese"},
			{Value: "ru-RU", Label: "Russo"},
		}
	} else {
		options = []languageOption{
			{Value: "ita", Label: "Italiano"},
			{Value: "eng", Label: "Inglese"},
			{Value: "spa", Label: "Spagnolo"},
			{Value: "fra", Label: "Francese"},
			{Value: "deu", Label: "Tedesco"},
			{Value: "por", Label: "Portoghese"},
			{Value: "jpn", Label: "Giapponese"},
			{Value: "kor", Label: "Coreano"},
			{Value: "zho", Label: "Cinese"},
			{Value: "rus", Label: "Russo"},
		}
	}
	result := make([]uiFormOption, 0, len(options)+1)
	found := false
	for _, option := range options {
		isSelected := option.Value == selected
		if isSelected {
			found = true
		}
		result = append(result, uiFormOption{Value: option.Value, Label: option.Label, Selected: isSelected})
	}
	if selected != "" && !found {
		result = append([]uiFormOption{{Value: selected, Label: selected + " (personalizzata)", Selected: true}}, result...)
	}
	return result
}

// uiJSONScalarList reports whether value is a JSON array of scalars and returns
// its items as strings.
func uiJSONScalarList(value string) ([]string, bool) {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false
	}
	var items []any
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch typed := item.(type) {
		case string:
			out = append(out, typed)
		case float64:
			out = append(out, strconv.FormatFloat(typed, 'f', -1, 64))
		case bool:
			out = append(out, strconv.FormatBool(typed))
		default:
			return nil, false
		}
	}
	return out, true
}

// uiSettingIsSecret reports whether a setting key must never be rendered in
// clear nor prefilled with a default.
func uiSettingIsSecret(key string) bool {
	lowered := strings.ToLower(key)
	for _, secret := range []string{"password", "token", "api_key", "secret"} {
		if strings.Contains(lowered, secret) {
			return true
		}
	}
	// A proxy URL can embed credentials; a PIN is a credential too.
	return strings.HasSuffix(lowered, "_proxy") || strings.HasSuffix(lowered, "_pin")
}

func uiSettingKind(key, value string) string {
	lowered := strings.ToLower(key)
	if uiSettingIsSecret(key) {
		return "secret"
	}
	if uiScoreSettingKeys[key] {
		return "number"
	}
	// A structured value (e.g. the `indexers` JSON) can embed credentials even
	// when its key does not: never render those in clear.
	loweredValue := strings.ToLower(value)
	for _, secret := range []string{`"api_key"`, `"password"`, `"token"`, `"secret"`} {
		if strings.Contains(loweredValue, secret) {
			return "secret"
		}
	}
	for _, area := range []string{"mappings", "extra_settings", "blacklist", "content_filters", "dht_bootstrap_nodes"} {
		if strings.Contains(lowered, area) {
			return "area"
		}
	}
	if strings.Contains(value, "\n") {
		return "area"
	}
	if value == "true" || value == "false" || value == "yes" || value == "no" {
		return "bool"
	}
	return "text"
}

func uiJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// uiTableSpecFor returns the table definition of a list page.
func uiTableSpecFor(view string) (uiTableSpec, bool) {
	switch view {
	case "series":
		return uiTableSpec{
			Title:    "Serie monitorate",
			Class:    "series-table",
			Endpoint: "/api/config/library",
			ItemsKey: "series",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "name", Label: "Nome", Format: "series_link", Sortable: true},
				{Key: "seasons", Label: "Stagioni"},
				{Key: "quality", Label: "Qualità"},
				{Key: "language", Label: "Lingua"},
				{Key: "", Label: "Ep.", Format: "episodes"},
				{Key: "", Label: "Complet.", Format: "completion"},
				{Key: "last_downloaded_at", Label: "Ultimo"},
				{Key: "", Label: "Stato", Format: "series_status"},
			}),
			ActionsJSON: uiJSON([]uiAction{
				{Label: "Pausa", Kind: "library-toggle", Method: "POST", Path: "", Body: `{"enabled":false}`, Confirm: ""},
				{Label: "Elimina", Class: "danger", Kind: "library-remove", Method: "POST", Path: "", Body: "{}", Confirm: "Eliminare questa serie dalla libreria?"},
			}),
			Empty:      "Nessuna serie monitorata.",
			Filter:     true,
			SelectName: "series",
			SelectKey:  "name",
		}, true
	case "movies":
		return uiTableSpec{
			Title:    "Film monitorati",
			Class:    "movie-table",
			Endpoint: "/api/config/library",
			ItemsKey: "movies",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "name", Label: "Nome", Format: "movie_link", Sortable: true},
				{Key: "year", Label: "Anno", Format: "number", Sortable: true},
				{Key: "quality", Label: "Qualità", Sortable: true},
				{Key: "language", Label: "Lingua", Sortable: true},
				{Key: "enabled", Label: "Stato", Format: "movie_status"},
			}),
			ActionsJSON: uiJSON([]uiAction{
				{Label: "Pausa", Kind: "library-toggle", Method: "POST", Path: "", Body: `{"enabled":false}`},
				{Label: "Elimina", Class: "danger", Kind: "library-remove", Method: "POST", Path: "", Body: "{}", Confirm: "Eliminare questo film dalla libreria?"},
			}),
			Empty:      "Nessun film monitorizzato.",
			Filter:     true,
			SelectName: "movie",
			SelectKey:  "id",
		}, true
	case "movie-history":
		return uiTableSpec{
			Title:    "Film scaricati",
			Class:    "movie-history-table",
			Endpoint: "/api/movies/history",
			ItemsKey: "items",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "name", Label: "Titolo", Format: "truncate", Sortable: true},
				{Key: "year", Label: "Anno", Format: "number", Sortable: true},
				{Key: "quality_score", Label: "Punteggio", Format: "number", Sortable: true},
				{Key: "size_bytes", Label: "Dimensione", Format: "bytes", Sortable: true},
				{Key: "downloaded_at", Label: "Scaricato", Format: "datetime", Sortable: true},
			}),
			Empty:  "Nessun film scaricato.",
			Filter: true,
		}, true
	case "gaps":
		return uiTableSpec{
			Title:    "Episodi mancanti",
			Endpoint: "/api/gaps",
			ItemsKey: "items",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "series", Label: "Serie"},
				{Key: "season", Label: "Stagione", Format: "number"},
				{Key: "episode", Label: "Episodio", Format: "number"},
				{Key: "air_date", Label: "Data"},
			}),
			ActionsJSON: uiJSON([]uiAction{
				{Label: "Cerca", Kind: "gap-search", Class: "primary", Method: "POST", Path: "", Body: "{}"},
				{Label: "Ignora", Method: "POST", Path: "/api/episodes/{series}/{season}/{episode}/ignore", Body: `{"ignored":true,"reason":"ui"}`, Confirm: "Ignorare questo episodio mancante?"},
			}),
			Empty: "Nessun episodio mancante.",
		}, true
	case "archive":
		return uiTableSpec{
			Title:    "Archivio",
			Class:    "archive-table",
			Endpoint: "/api/archive",
			ItemsKey: "items",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "title", Label: "Titolo", Format: "truncate"},
				{Key: "source", Label: "Sorgente", Format: "source"},
				{Key: "quality_score", Label: "Punteggio", Format: "number", Sortable: true},
				{Key: "added_at", Label: "Aggiunto", Format: "date", Sortable: true},
			}),
			Empty:       "Archivio vuoto.",
			Search:      true,
			SearchParam: "q",
			PageSize:    100,
		}, true
	case "blocklist":
		return uiTableSpec{
			Title:    "Blocklist",
			Endpoint: "/api/blocklist",
			ItemsKey: "items",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "title", Label: "Titolo"},
				{Key: "reason", Label: "Motivo", Format: "block_reason"},
				{Key: "kind", Label: "Tipo"},
				{Key: "created_at", Label: "Aggiunto"},
				{Key: "expires_at", Label: "Scade", Format: "expiry"},
			}),
			ActionsJSON: uiJSON([]uiAction{
				{Label: "Rimuovi", Class: "danger", Method: "POST", Path: "/api/blocklist/{hash}/remove", Body: "{}", Confirm: "Rimuovere questa voce dalla blocklist?"},
			}),
			Empty: "Blocklist vuota.",
		}, true
	case "comics":
		return uiTableSpec{
			Title:    "Fumetti",
			Endpoint: "/api/comics",
			ItemsKey: "",
			ColumnsJSON: uiJSON([]uiColumn{
				{Key: "title", Label: "Titolo"},
				{Key: "publisher", Label: "Editore"},
				{Key: "from_date", Label: "Dal"},
				{Key: "enabled", Label: "Attivo", Format: "bool"},
				{Key: "latest_downloaded_title", Label: "Ultimo scaricato"},
				{Key: "tag_url", Label: "Sorgente", Format: "getcomics"},
			}),
			ActionsJSON: uiJSON([]uiAction{
				{Label: "Modifica", Kind: "comic-edit", Method: "POST", Path: "/api/comics", Body: "{}"},
				{Label: "Attiva", Method: "POST", Path: "/api/comics/{id}/enabled", Body: `{"enabled":true}`},
				{Label: "Disattiva", Method: "POST", Path: "/api/comics/{id}/enabled", Body: `{"enabled":false}`},
				{Label: "Elimina", Class: "danger", Method: "DELETE", Path: "/api/comics/{id}", Body: "{}", Confirm: "Eliminare questo fumetto monitorizzato?"},
			}),
			Empty:  "Nessun fumetto monitorizzato.",
			Comics: true,
			DownloadsColumnsJSON: uiJSON([]uiColumn{
				{Key: "title", Label: "Titolo"},
				{Key: "method", Label: "Metodo"},
				{Key: "status", Label: "Stato"},
				{Key: "progress", Label: "Avanzamento", Format: "percent"},
				{Key: "downloaded_bytes", Label: "Scaricato", Format: "bytes"},
				{Key: "speed_bytes", Label: "Velocità", Format: "rate"},
				{Key: "tag", Label: "Tag"},
			}),
			DownloadsActionsJSON: uiJSON([]uiAction{
				{Label: "Pausa", Method: "POST", Path: "/api/comics/downloads/{id}/pause", Body: "{}"},
				{Label: "Riprendi", Method: "POST", Path: "/api/comics/downloads/{id}/resume", Body: "{}"},
				{Label: "Rimuovi", Class: "danger", Method: "POST", Path: "/api/comics/downloads/{id}/remove", Body: "{}", Confirm: "Rimuovere questo download?"},
			}),
		}, true
	default:
		return uiTableSpec{}, false
	}
}

// Maintenance and Integrations are rendered as panels pages
// (uiMaintenanceSections / uiIntegrationSections); the old action-page builders
// were superseded and removed.
