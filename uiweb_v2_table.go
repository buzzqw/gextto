package gextto

// uiweb_v2_table.go adds a generic, server-side table renderer to the v2 UI.
//
// The classic interface loads every list page from a JSON endpoint and builds
// the rows in JavaScript (uiTableSpec + renderTable). v2 keeps the same
// uiTableSpec definitions and the same endpoints, but fetches them on the
// server through the internal router and renders the rows with Go formatters.
// This is what lets a single implementation cover every list page (Serie TV,
// Film, Mancanti, Archivio, Blocklist, Fumetti) and the dashboard/health panels
// without duplicating data access.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
)

// v2PublicBase returns the scheme://host the browser used to reach Gextto, so a
// table can build client-facing links (e.g. the gx-torrent web page on another
// port) instead of server-side loopback URLs.
func v2PublicBase(r *http.Request) string {
	if r == nil {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

// v2InternalJSON calls one of the JSON APIs through the state's own router
// (same handlers, same validation) without a loopback network call and without
// re-implementing data access. TestInternalJSONPathsAreRegisteredRoutes keeps
// every literal path a registered route.
func v2InternalJSON(s *AppState, method, path string, query url.Values, jsonBody []byte) ([]byte, int) {
	return v2InternalJSONContext(context.Background(), s, method, path, query, jsonBody)
}

// v2InternalJSONContext is v2InternalJSON with a caller context: a background
// operation keeps the values (a search observer) and the cancellation of the
// request it belongs to.
func v2InternalJSONContext(ctx context.Context, s *AppState, method, path string, query url.Values, jsonBody []byte) ([]byte, int) {
	mux := s.internalMux.Load()
	if mux == nil {
		return []byte(`{"ok":false,"error":"v2 router not registered"}`), http.StatusInternalServerError
	}
	var body io.Reader
	if len(jsonBody) > 0 {
		body = bytes.NewReader(jsonBody)
	}
	request, err := http.NewRequestWithContext(ctx, method, path, body)
	if err != nil {
		return []byte(`{"ok":false,"error":"bad internal request"}`), http.StatusInternalServerError
	}
	if len(query) > 0 {
		request.URL.RawQuery = query.Encode()
	}
	if len(jsonBody) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := &v2Recorder{}
	mux.ServeHTTP(recorder, request)
	return recorder.buf.Bytes(), recorder.statusCode()
}

type v2Recorder struct {
	header http.Header
	buf    bytes.Buffer
	code   int
}

func (r *v2Recorder) Header() http.Header {
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}
func (r *v2Recorder) Write(b []byte) (int, error) { return r.buf.Write(b) }
func (r *v2Recorder) WriteHeader(code int)        { r.code = code }
func (r *v2Recorder) statusCode() int {
	if r.code == 0 {
		return http.StatusOK
	}
	return r.code
}

// v2Cell holds one already-formatted (escaped) table cell.
type v2Cell struct{ HTML template.HTML }

type v2TableRow struct {
	Cells   []v2Cell
	Actions template.HTML
	// Select is the value of the row's checkbox (selectable tables only).
	Select string
}

// v2RenderCache is the per-render memo of one table body.
//
// Every cell used to resolve the active language on its own — a SQLite read of
// the ui_language setting — and to walk its markup with a fresh HTML tokenizer;
// a page of 100 rows by 8 columns paid that about 900 times. The cache resolves
// the dictionary pair once and remembers the translated fragments together with
// the value-derived labels, so the pieces that repeat (badges, actions, sources,
// timestamps) are computed once per render.
//
// It is created inside v2TableDataFrom and goes away with the request: a
// language change or a translation edit is visible on the very next render,
// which a cache stored on AppState could delay. The nil cache is valid and means
// "no memoization", so the value-derived helpers keep working on their own.
type v2RenderCache struct {
	dict, eng  map[string]string
	fragments  map[template.HTML]template.HTML
	sources    map[string]string
	timestamps map[string]string
}

// v2NewRenderCache resolves the active language once for a whole table render.
func v2NewRenderCache(s *AppState) *v2RenderCache {
	dict, eng := v2Dictionaries(s)
	return &v2RenderCache{dict: dict, eng: eng}
}

// fragment translates a piece of markup built by Go, once per distinct input:
// the same badge or action HTML recurs row after row. With Italian active the
// dictionary is nil and the markup is returned untouched, exactly like
// v2TranslateFragment would.
func (c *v2RenderCache) fragment(fragment template.HTML) template.HTML {
	if c == nil || len(c.dict) == 0 {
		return fragment
	}
	if cached, ok := c.fragments[fragment]; ok {
		return cached
	}
	translated := template.HTML(v2TranslateHTML(string(fragment), c.dict, c.eng))
	if c.fragments == nil {
		c.fragments = make(map[template.HTML]template.HTML, 64)
	}
	c.fragments[fragment] = translated
	return translated
}

// sourceLabel is v2SourceLabel memoized by the raw value: a page usually draws
// the same handful of trackers over and over.
func (c *v2RenderCache) sourceLabel(value string) string {
	if c == nil {
		return v2SourceLabel(value)
	}
	if cached, ok := c.sources[value]; ok {
		return cached
	}
	label := v2SourceLabel(value)
	if c.sources == nil {
		c.sources = make(map[string]string, 16)
	}
	c.sources[value] = label
	return label
}

// compactDateTime is v2CompactDateTime memoized by the raw value.
func (c *v2RenderCache) compactDateTime(value string) string {
	if c == nil {
		return v2CompactDateTime(value)
	}
	if cached, ok := c.timestamps[value]; ok {
		return cached
	}
	label := v2CompactDateTime(value)
	if c.timestamps == nil {
		c.timestamps = make(map[string]string, 16)
	}
	c.timestamps[value] = label
	return label
}

// compactDate is v2CompactDate memoized through compactDateTime.
func (c *v2RenderCache) compactDate(value string) string {
	return v2CompactDateOf(c.compactDateTime(value))
}

type v2TableData struct {
	View       string
	BaseView   string
	FooterView string
	Title      string
	Class      string
	Empty      string
	Note       string
	Query      string
	Columns    []uiColumn
	Rows       []v2TableRow
	HasActions bool
	Search     bool
	Page       int
	Pages      int
	Prev       int
	Next       int
	Total      int
	Colspan    int
	// Layout is "cards" or "list" for the two library lists that have both
	// (empty elsewhere): Cards carries the poster cards when it is "cards", and
	// the two URLs are the switch links (the choice is remembered in a cookie).
	Layout         string
	LayoutListURL  string
	LayoutCardsURL string
	Cards          []v2CardItem
	// Refresh shows the "Aggiorna" button; Manual marks a table that must not
	// load automatically (the source health check is slow and on demand).
	Refresh       bool
	Manual        bool
	Filter        bool
	FilterQuery   string
	DayFilter     bool
	Today         bool
	Sort          string
	Dir           string
	FooterForm    *uiFormSection
	FooterActions []uiActionButton
	WebSearch     bool
	// Ed2kAvailable shows the archive's eD2k box (aMule integration on);
	// Ed2kSearch is the box ticked and Ed2k the results of that search.
	Ed2kAvailable bool
	Ed2kSearch    bool
	Ed2k          *v2Ed2kSearchView
	// SwarmAvailable shows the archive's seed/leech box (the engine can
	// scrape the DHT); Swarm is the box ticked, SwarmAuto a search small
	// enough to get the counts without it, and SwarmBatches the hashes of
	// the rows on screen, in the groups the page asks for.
	SwarmAvailable bool
	Swarm          bool
	SwarmAuto      bool
	SwarmBatches   []string
	SwarmShown     bool
	SwarmPrivate   bool
	Notice         *v2ActionNotice
	// SelectName and Bulk are set on the selectable library tables: each row
	// has a checkbox bound to the Bulk panel's form.
	SelectName string
	Bulk       *v2BulkPanel
}

type v2ActionNotice struct {
	Title   string
	Message string
	Error   bool
}

// v2SpecFor returns the table spec of a view. It covers the list pages via
// uiTableSpecFor and the on-demand panels (dashboard calendar, source health,
// providers, download history) by reusing the very same specs.
func v2SpecFor(s *AppState, view string) (uiTableSpec, bool) {
	if spec, ok := uiTableSpecFor(view); ok {
		return spec, true
	}
	switch view {
	case "dashboard-calendar":
		if panels := uiDashboardDataFrom(s).Panels; len(panels) > 0 {
			return panels[0].Table, true
		}
	case "health-sources":
		if panels := uiHealthDataFrom(s).Panels; len(panels) > 0 {
			return panels[0].Table, true
		}
	case "health-providers":
		if panels := uiHealthDataFrom(s).Panels; len(panels) > 1 {
			return panels[1].Table, true
		}
	case "downloads-history":
		if panels := uiDownloadsPageFor(s).Panels; len(panels) > 0 {
			return panels[0].Table, true
		}
	case "comics-downloads":
		if spec, ok := uiTableSpecFor("comics"); ok {
			return v2ComicsDownloadSpec(spec), true
		}
	}
	// Section-composed pages use stable view names such as integrations-t0
	// because one page can contain several tables. Resolve those names back to
	// the original section specs so sorting, pagination and row actions keep
	// working after an HTMX swap.
	if separator := strings.LastIndex(view, "-t"); separator > 0 {
		base := view[:separator]
		index, err := strconv.Atoi(view[separator+2:])
		if err == nil && index >= 0 {
			if page, ok := uiPanelsPageFor(base, s); ok {
				specs := make([]uiTableSpec, 0)
				var collect func([]uiPageSection)
				collect = func(sections []uiPageSection) {
					for _, section := range sections {
						if section.Kind == "table" {
							specs = append(specs, section.Table)
						}
						if section.Kind == "integration" {
							collect(section.Integration.Children)
						}
					}
				}
				collect(page.Sections)
				if index < len(specs) {
					return specs[index], true
				}
			}
		}
	}
	return uiTableSpec{}, false
}

// v2TableDataFrom builds a server-rendered table from a uiTableSpec.
func v2TableDataFrom(s *AppState, r *http.Request, view string, spec uiTableSpec) v2TableData {
	query := url.Values{}
	if spec.SearchParam != "" {
		if q := strings.TrimSpace(r.FormValue("q")); q != "" {
			query.Set(spec.SearchParam, q)
		}
	}
	page := 1
	if value, err := strconv.Atoi(r.FormValue("page")); err == nil && value > 0 {
		page = value
	}
	if spec.PageSize > 0 {
		query.Set("page", strconv.Itoa(page))
		query.Set("limit", strconv.Itoa(spec.PageSize))
	}
	// The Archive is paged by the server: a sort by score or date has to
	// order the whole result there, not just the 100 rows of a page.
	if spec.Endpoint == "/api/archive" {
		if key := r.FormValue("sort"); key == "quality_score" || key == "added_at" {
			query.Set("sort", key)
			query.Set("dir", r.FormValue("dir"))
		}
	}
	web := r.FormValue("web") == "1" || strings.EqualFold(r.FormValue("web"), "true")
	if web {
		query.Set("web", "1")
	}
	// Some rows link to a service on another port (the gx-torrent web page).
	// The internal dispatch loses the browser Host, so carry it along.
	if spec.Endpoint == "/api/providers/status" {
		if base := v2PublicBase(r); base != "" {
			query.Set("public_base", base)
		}
	}

	var columns []uiColumn
	if spec.ColumnsJSON != "" {
		_ = json.Unmarshal([]byte(spec.ColumnsJSON), &columns)
	}
	var actions []uiAction
	if spec.ActionsJSON != "" {
		_ = json.Unmarshal([]byte(spec.ActionsJSON), &actions)
	}

	data := v2TableData{
		View:       view,
		BaseView:   view,
		Title:      spec.Title,
		Class:      spec.Class,
		Empty:      spec.Empty,
		Note:       spec.Note,
		Query:      r.FormValue("q"),
		Columns:    columns,
		HasActions: len(actions) > 0,
		Search:     spec.Search,
		Page:       page,
		Pages:      1,
		Prev:       page - 1,
		Next:       page + 1,
		Colspan:    len(columns),
		Total:      0,
		WebSearch:  web,
	}
	if view == "archive" || strings.HasPrefix(view, "archive-") {
		cfg := latestConfig(s)
		data.Ed2kAvailable = ed2kEnabled(cfg)
		data.Ed2kSearch = data.Ed2kAvailable && (r.FormValue("ed2k") == "1" || strings.EqualFold(r.FormValue("ed2k"), "true"))
		if q := strings.TrimSpace(r.FormValue("q")); data.Ed2kSearch && q != "" && page == 1 {
			result := v2Ed2kSearchFor(r.Context(), cfg, q, nil)
			data.Ed2k = &result
		}
	}
	if data.HasActions {
		data.Colspan++
	}
	data.Manual = spec.ManualOnly
	data.Refresh = spec.Search || spec.PageSize > 0 || spec.ManualOnly || spec.RefreshHint != "" || spec.Filter || spec.DayFilter
	data.Filter = spec.Filter
	data.FilterQuery = r.FormValue("f")
	data.DayFilter = spec.DayFilter
	data.Today = spec.DayFilter && (r.FormValue("today") == "1" || strings.EqualFold(r.FormValue("today"), "true"))
	if data.Today {
		query.Set("day", "today")
	}
	data.FooterForm = spec.FooterForm
	data.FooterActions = spec.FooterActions
	data.FooterView = view
	if separator := strings.LastIndex(view, "-t"); separator > 0 {
		data.FooterView = view[:separator]
		data.BaseView = view[:separator]
	}

	// The panel, its form and the row checkboxes share the table's own view
	// id (series-t0 on the panels page), not the base view.
	data.Bulk = v2BulkPanelFor(s, data.View, spec)
	if data.Bulk != nil {
		data.SelectName = spec.SelectName
		data.Colspan++
	}

	// Manual tables (source health) must not load on their own: the check is
	// slow and is triggered explicitly by the Aggiorna button.
	if spec.ManualOnly && r.FormValue("load") != "1" {
		data.Empty = spec.Initial
		if data.Empty == "" {
			data.Empty = "Premi Aggiorna per caricare i dati."
		}
		return data
	}

	raw, status := v2InternalJSON(s, http.MethodGet, spec.Endpoint, query, nil)
	var payload any
	if status >= 400 || json.Unmarshal(raw, &payload) != nil {
		data.Empty = "Caricamento non riuscito."
		return data
	}

	items := v2TableItems(payload, spec.ItemsKey)
	if len(columns) == 0 && len(items) > 0 {
		columns = v2DeriveColumns(items[0])
		data.Columns = columns
		data.Colspan = len(columns)
		if data.HasActions {
			data.Colspan++
		}
		if data.SelectName != "" {
			data.Colspan++
		}
	}

	if filter := strings.ToLower(strings.TrimSpace(data.FilterQuery)); filter != "" {
		items = v2FilterItems(items, filter)
	}
	// Server-side sorting of the loaded rows (the classic client sorted in the
	// browser). The header is re-rendered with the current direction.
	data.Sort = r.FormValue("sort")
	data.Dir = r.FormValue("dir")
	if data.Dir != "desc" {
		data.Dir = "asc"
	}
	// The series library is always alphabetical: default to the name column when
	// no sort is active, instead of showing the raw configuration order.
	if data.Sort == "" && spec.ItemsKey == "series" {
		data.Sort = "name"
	}
	if column, ok := v2SortableColumn(columns, data.Sort); ok {
		v2SortItems(items, column, data.Dir)
	}

	if view == "archive" || strings.HasPrefix(view, "archive-") {
		total := len(items)
		if object, ok := payload.(map[string]any); ok {
			if value, ok := object["total"].(float64); ok {
				total = int(value)
			}
		}
		if extended := v2ArchiveSwarmPrepare(s, r, &data, columns, items, total); len(extended) != len(columns) {
			columns = extended
			data.Columns = columns
			data.Colspan++
		}
	}

	// One dictionary resolution for the whole body: the cache below is what
	// keeps the language read out of the per-cell work.
	var cache *v2RenderCache
	for _, item := range items {
		if cache == nil {
			cache = v2NewRenderCache(s)
		}
		row := v2TableRow{}
		if data.Bulk != nil {
			row.Select = v2SelectValue(item[spec.SelectKey])
		}
		for _, column := range columns {
			row.Cells = append(row.Cells, v2Cell{HTML: cache.fragment(v2FormatCellCached(item, column, cache))})
		}
		if data.HasActions {
			row.Actions = cache.fragment(v2RenderActions(view, item, actions, spec))
		}
		data.Rows = append(data.Rows, row)
	}

	if spec.PageSize > 0 {
		if object, ok := payload.(map[string]any); ok {
			if total, ok := object["total"].(float64); ok {
				data.Total = int(total)
			}
			if pages, ok := object["pages"].(float64); ok && pages > 0 {
				data.Pages = int(pages)
			}
			if current, ok := object["page"].(float64); ok && current > 0 {
				data.Page = int(current)
				data.Prev = data.Page - 1
				data.Next = data.Page + 1
			}
		}
	}
	if data.Total == 0 {
		data.Total = len(items)
	}
	if data.Pages < 1 {
		data.Pages = 1
	}
	// The Series and Movies lists can be read as posters: the cards come from
	// the same items (filter and sort already applied) and the choice is a
	// parameter remembered in a cookie, so the other pages keep it.
	if v2ViewHasLayouts(data.BaseView) {
		data.Layout = v2Layout(r)
		data.LayoutListURL = v2LayoutURL(r, data.BaseView, "list")
		data.LayoutCardsURL = v2LayoutURL(r, data.BaseView, "cards")
		if data.Layout == "cards" {
			data.Cards = v2LibraryCardsFrom(r.Context(), s, data.BaseView, items, columns)
		}
	}
	return data
}

// v2SelectValue is the checkbox value of a row: JSON numbers arrive as
// float64 and must keep their integer form (an id, never 1e+06).
func v2SelectValue(value any) string {
	switch typed := value.(type) {
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case string:
		return typed
	case nil:
		return ""
	}
	return fmt.Sprint(value)
}

// v2RenderTableBody writes a table body as an HTMX fragment: the poster cards
// when the library list is being read that way, the table otherwise.
func v2RenderTableBody(w http.ResponseWriter, r *http.Request, s *AppState, data v2TableData) {
	if data.Layout == "cards" {
		v2Render(w, http.StatusOK, "v2_library_cards", data, s)
		return
	}
	v2Render(w, http.StatusOK, "v2_table_body", data, s)
}

// v2TableItems extracts the row slice from the endpoint payload.
func v2TableItems(payload any, itemsKey string) []map[string]any {
	var list []any
	switch typed := payload.(type) {
	case []any:
		list = typed
	case map[string]any:
		if itemsKey == "" {
			return nil
		}
		if value, ok := typed[itemsKey].([]any); ok {
			list = value
		}
	}
	out := make([]map[string]any, 0, len(list))
	for _, entry := range list {
		switch typed := entry.(type) {
		case map[string]any:
			out = append(out, typed)
		}
	}
	return out
}

func v2SortableColumn(columns []uiColumn, key string) (uiColumn, bool) {
	for _, column := range columns {
		if column.Sortable && column.Key == key {
			return column, true
		}
	}
	return uiColumn{}, false
}

func v2ItemSortValue(item map[string]any, column uiColumn) any {
	switch column.Format {
	case "episodes":
		return v2Float(item["episodes_downloaded"])
	case "completion":
		total := v2Float(item["episodes_total"])
		if total > 0 {
			return v2Float(item["episodes_downloaded"]) / total
		}
		return 0.0
	}
	if column.Key == "" {
		return ""
	}
	return item[column.Key]
}

func v2Numeric(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		if parsed, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func v2SortItems(items []map[string]any, column uiColumn, dir string) {
	// The sort key of every row is computed once, not at each of the
	// N·log N comparisons (each lowered both strings again).
	type sortEntry struct {
		item    map[string]any
		number  float64
		numeric bool
		text    string
	}
	entries := make([]sortEntry, len(items))
	for i, item := range items {
		value := v2ItemSortValue(item, column)
		number, numeric := v2Numeric(value)
		entries[i] = sortEntry{item: item, number: number, numeric: numeric, text: strings.ToLower(v2String(value))}
	}
	compare := func(a, b *sortEntry) int {
		if a.numeric && b.numeric {
			switch {
			case a.number < b.number:
				return -1
			case a.number > b.number:
				return 1
			}
			return 0
		}
		// A number compared with a text compares as text, as before.
		return strings.Compare(a.text, b.text)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		compared := compare(&entries[i], &entries[j])
		if dir == "desc" {
			return compared > 0
		}
		return compared < 0
	})
	for i := range entries {
		items[i] = entries[i].item
	}
}

// v2FilterItems keeps the items with a value that contains the filter text
// (case-insensitive), mirroring the classic client-side row filter. filter is
// already lowered. The values are searched as they are: encoding every row as
// JSON at each keystroke cost one encoding per row, and matched the field
// names too (a filter equal to a column name kept every row) while missing
// "&", "<" and ">", which JSON escapes.
func v2FilterItems(items []map[string]any, filter string) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if v2ValueContains(item, filter) {
			out = append(out, item)
		}
	}
	return out
}

// v2ValueContains reports whether value, or any value nested in it, contains
// filter once lowered.
func v2ValueContains(value any, filter string) bool {
	switch typed := value.(type) {
	case string:
		return v2ContainsFold(typed, filter)
	case float64:
		return strings.Contains(strconv.FormatFloat(typed, 'f', -1, 64), filter)
	case int:
		return strings.Contains(strconv.Itoa(typed), filter)
	case int64:
		return strings.Contains(strconv.FormatInt(typed, 10), filter)
	case []any:
		for _, entry := range typed {
			if v2ValueContains(entry, filter) {
				return true
			}
		}
	case map[string]any:
		for _, entry := range typed {
			if v2ValueContains(entry, filter) {
				return true
			}
		}
	case []map[string]any:
		for _, entry := range typed {
			if v2ValueContains(entry, filter) {
				return true
			}
		}
	}
	return false
}

// v2ContainsFold is strings.Contains(strings.ToLower(text), filter) without
// lowering a copy when text is plain ASCII lower case already.
func v2ContainsFold(text, filter string) bool {
	for i := 0; i < len(text); i++ {
		if c := text[i]; c >= 0x80 || ('A' <= c && c <= 'Z') {
			return strings.Contains(strings.ToLower(text), filter)
		}
	}
	return strings.Contains(text, filter)
}

func v2DeriveColumns(item map[string]any) []uiColumn {
	columns := []uiColumn{}
	for key, value := range item {
		switch value.(type) {
		case nil, string, float64, bool:
			columns = append(columns, uiColumn{Key: key, Label: key})
		}
		if len(columns) >= 8 {
			break
		}
	}
	return columns
}

// ---------------------------------------------------------------------------
// Formatters (Go port of the classic client's fmt/format functions)
// ---------------------------------------------------------------------------

func v2Truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "", "0", "false", "no", "off":
			return false
		}
		return true
	case float64:
		return typed != 0
	}
	return true
}

func v2String(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, entry := range typed {
			parts = append(parts, v2String(entry))
		}
		return strings.Join(parts, ",")
	case map[string]any:
		for _, key := range []string{"name", "title", "label", "path"} {
			if text := v2String(typed[key]); text != "" {
				return text
			}
		}
		return "—"
	}
	return ""
}

func v2Float(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case string:
		parsed, _ := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed
	case bool:
		if typed {
			return 1
		}
		return 0
	}
	return 0
}

func v2HumanBytes(value any) string {
	n := v2Float(value)
	if n <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	index := 0
	for n >= 1024 && index < len(units)-1 {
		n /= 1024
		index++
	}
	if index == 0 {
		return strconv.FormatFloat(n, 'f', 0, 64) + " " + units[index]
	}
	return strconv.FormatFloat(n, 'f', 1, 64) + " " + units[index]
}

// v2NetworkLabel names the acquisition network of a row. An empty Network is a
// torrent: that is what every row was before the multi-engine router existed.
func v2NetworkLabel(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "ed2k") {
		return "eD2k/Kad"
	}
	return "BitTorrent"
}

var v2SourceLabelReplacer = strings.NewReplacer("-", " ", "_", " ")

func v2SourceLabel(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return ""
	}
	candidate := raw
	host := raw
	if !strings.Contains(raw, "://") {
		host = "https://" + raw
	}
	if parsed, err := url.Parse(host); err == nil && parsed.Hostname() != "" {
		labels := strings.Split(strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www."), ".")
		filtered := labels[:0]
		for _, label := range labels {
			if label != "" {
				filtered = append(filtered, label)
			}
		}
		if len(filtered) >= 3 {
			lastTwo := filtered[len(filtered)-2] + "." + filtered[len(filtered)-1]
			switch lastTwo {
			case "co.uk", "com.au", "com.br", "co.jp", "co.nz", "com.mx", "net.au", "org.uk":
				if len(filtered) >= 4 {
					candidate = filtered[len(filtered)-3]
				} else {
					candidate = filtered[0]
				}
			default:
				candidate = filtered[len(filtered)-2]
			}
		} else if len(filtered) >= 2 {
			candidate = filtered[len(filtered)-2]
		} else if len(filtered) == 1 {
			candidate = filtered[0]
		}
	}
	candidate = strings.TrimSpace(v2SourceLabelReplacer.Replace(candidate))
	return candidate
}

func v2CompactDateTime(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return ""
	}
	// The database writes every timestamp as "YYYY-MM-DD HH:MM:SS" in UTC:
	// slicing it avoids three time.Parse attempts per cell. Any other shape
	// (fractional seconds, an explicit offset) keeps the layouts below, and so
	// does an impossible date, which time.Parse would reject as well.
	if parsed, ok := v2ParseDBDateTime(raw); ok {
		return parsed.Local().Format("02/01/2006 15:04")
	}
	normalized := strings.Replace(raw, " ", "T", 1)
	if !strings.HasSuffix(normalized, "Z") && !strings.ContainsAny(normalized, "+") {
		if !strings.Contains(normalized, "-") || strings.Count(normalized, "-") == 2 {
			normalized += "Z"
		}
	}
	layouts := []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, normalized); err == nil {
			return parsed.Local().Format("02/01/2006 15:04")
		}
	}
	return raw
}

// v2ParseDBDateTime reads the database timestamp format without the layout
// parser, rejecting exactly what time.Parse rejects: a field out of range, a
// day the month does not have, a non-digit where a digit belongs.
func v2ParseDBDateTime(raw string) (time.Time, bool) {
	if len(raw) != 19 || raw[4] != '-' || raw[7] != '-' || raw[10] != ' ' || raw[13] != ':' || raw[16] != ':' {
		return time.Time{}, false
	}
	year, okYear := v2ParseDigits(raw, 0, 4)
	month, okMonth := v2ParseDigits(raw, 5, 7)
	day, okDay := v2ParseDigits(raw, 8, 10)
	hour, okHour := v2ParseDigits(raw, 11, 13)
	minute, okMinute := v2ParseDigits(raw, 14, 16)
	second, okSecond := v2ParseDigits(raw, 17, 19)
	if !okYear || !okMonth || !okDay || !okHour || !okMinute || !okSecond {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || day > v2DaysInMonth(year, month) {
		return time.Time{}, false
	}
	if hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC), true
}

// v2ParseDigits reads an unsigned decimal field of raw[from:to].
func v2ParseDigits(raw string, from, to int) (int, bool) {
	value := 0
	for index := from; index < to; index++ {
		digit := raw[index]
		if digit < '0' || digit > '9' {
			return 0, false
		}
		value = value*10 + int(digit-'0')
	}
	return value, true
}

func v2DaysInMonth(year, month int) int {
	switch month {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

func v2CompactDate(value string) string {
	return v2CompactDateOf(v2CompactDateTime(value))
}

// v2CompactDateOf keeps the day of an already compacted timestamp.
func v2CompactDateOf(compact string) string {
	if fields := strings.Fields(compact); len(fields) > 0 {
		return fields[0]
	}
	return compact
}

func v2FolderLabel(path string) string {
	value := strings.TrimRight(strings.TrimSpace(path), `/\`)
	if value == "" {
		return ""
	}
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	lower := strings.ToLower(last)
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".m4v", ".ts", ".mov", ".wmv", ".flv", ".srt", ".nfo", ".jpg", ".jpeg", ".png", ".webp"} {
		if strings.HasSuffix(lower, ext) {
			if len(parts) >= 2 {
				return parts[len(parts)-2]
			}
			return last
		}
	}
	return last
}

func v2SafeHref(value string) string {
	href := strings.TrimSpace(value)
	lower := strings.ToLower(href)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "magnet:") {
		return ""
	}
	return href
}

// v2FormatCell formats one cell. It stands on its own (tests and the library
// cards call it with a single item); the table body uses v2FormatCellCached so
// the value-derived labels are remembered for the whole render.
func v2FormatCell(item map[string]any, column uiColumn) template.HTML {
	return v2FormatCellCached(item, column, nil)
}

func v2FormatCellCached(item map[string]any, column uiColumn, cache *v2RenderCache) template.HTML {
	var raw any
	if column.Key == "" {
		raw = item
	} else {
		raw = item[column.Key]
	}
	switch column.Format {
	case "episodes":
		value := v2String(item["episodes_downloaded"]) + "/" + v2String(item["episodes_total"])
		if v2String(item["episodes_downloaded"]) == "" {
			value = "0/0"
		}
		return template.HTML(stdhtml.EscapeString(value))
	case "completion":
		total := v2Float(item["episodes_total"])
		done := v2Float(item["episodes_downloaded"])
		if total <= 0 {
			return template.HTML(`<span class="muted">—</span>`)
		}
		percent := done / total * 100
		label := strconv.FormatFloat(percent, 'f', 0, 64) + "%"
		complete := ""
		if done >= total {
			complete = ` data-complete="1"`
		}
		// The bar says at a glance how much of the title is complete; the
		// percentage stays beside it. A native <progress> carries the same value
		// to assistive technology and needs no inline width, so the bar follows
		// the theme. aria-label names the measure; the visible number is the
		// same value in words and must not be read twice.
		return template.HTML(`<span class="pbar"` + complete + `><progress class="pbar-track" value="` +
			strconv.FormatFloat(done, 'f', -1, 64) + `" max="` + strconv.FormatFloat(total, 'f', -1, 64) +
			`" aria-label="Episodi archiviati"></progress><span class="pbar-value" aria-hidden="true">` +
			stdhtml.EscapeString(label) + `</span></span>`)
	case "enabled":
		if v2Truthy(item["enabled"]) {
			return "attiva"
		}
		return "in pausa"
	case "movie_status":
		// The monitored-movies list adds a check when a copy is already in the
		// library: the tooltip carries its path, or the archived title when the
		// move was not recorded, so the list says at a glance what is done.
		status := "in pausa"
		if v2Truthy(item["enabled"]) {
			status = "attiva"
		}
		where := strings.TrimSpace(v2String(item["downloaded_path"]))
		if where == "" {
			where = strings.TrimSpace(v2String(item["downloaded_title"]))
		}
		if where == "" {
			return template.HTML(stdhtml.EscapeString(status))
		}
		return template.HTML(stdhtml.EscapeString(status) + ` <span class="badge ok" role="img" aria-label="` + stdhtml.EscapeString("Scaricato") + `" title="` + stdhtml.EscapeString(where) + `">✓</span>`)
	case "block_reason":
		// The blocklist stores a code the program writes; the column says in
		// words why the release was blocked, in the reader's language.
		return template.HTML(stdhtml.EscapeString(blocklistReasonLabel(v2String(raw))))
	case "nas_tag":
		hasNAS := strings.TrimSpace(v2String(item["processed_path"])) != ""
		tag := strings.TrimSpace(v2String(item["tag"]))
		html := ""
		if hasNAS {
			html += `<span class="badge ok">NAS</span>`
		}
		if tag != "" {
			if html != "" {
				html += " "
			}
			html += `<span class="badge">` + stdhtml.EscapeString(tag) + `</span>`
		}
		if html == "" {
			html = `<span class="muted">—</span>`
		}
		return template.HTML(html)
	case "series_status":
		total := v2Float(item["episodes_total"])
		done := v2Float(item["episodes_downloaded"])
		complete := total > 0 && done >= total
		// The verdict combines the operator's choice, the announced next
		// episode, TMDB/TVDB and TVmaze (series_end_status.go).
		state := v2String(item["series_end_state"])
		ended := state == seriesEndEnded
		enabled := v2Truthy(item["enabled"])
		switch {
		case ended && complete:
			return template.HTML(`<span class="badge ok" title="Serie terminata e completa">` + string(v2Icon("i-check")) + ` ✓✓</span>`)
		case ended:
			return template.HTML(`<span class="badge" title="Serie terminata: mancano ancora episodi">` + string(v2Icon("i-check")) + ` terminata</span>`)
		case state == seriesEndUncertain:
			return template.HTML(`<span class="badge warn" title="Nessuna puntata annunciata: TVmaze attende la decisione sul rinnovo">` + string(v2Icon("i-warn")) + ` rinnovo incerto</span>`)
		case complete:
			return `<span class="badge" title="Al passo con gli episodi pubblicati">✓ in pari</span>`
		}
		class := ""
		label := "in pausa"
		if enabled {
			class = "ok"
			label = "attiva"
		}
		html := `<span class="badge ` + class + `">` + label + `</span>`
		if !enabled {
			html += ` <span class="badge" title="Serie in pausa">in pausa</span>`
		}
		return template.HTML(html)
	case "status_badge":
		if item["ok"] != false {
			return `<span class="badge ok">ok</span>`
		}
		return `<span class="badge err">errore</span>`
	case "source_detail":
		detail := ""
		switch {
		case v2String(item["error"]) != "":
			detail = v2String(item["error"])
		case item["status"] != nil:
			detail = "HTTP " + v2String(item["status"])
		case item["results"] != nil:
			detail = v2String(item["results"]) + " risultati"
		}
		if detail == "" {
			detail = "—"
		}
		return template.HTML(`<span class="cell-truncate" title="` + stdhtml.EscapeString(detail) + `">` + stdhtml.EscapeString(detail) + `</span>`)
	case "source":
		return template.HTML(`<span class="source-label" title="` + stdhtml.EscapeString(v2String(raw)) + `">` + stdhtml.EscapeString(cache.sourceLabel(v2String(raw))) + `</span>`)
	case "datetime":
		return template.HTML(`<span title="` + stdhtml.EscapeString(v2String(raw)) + `">` + stdhtml.EscapeString(cache.compactDateTime(v2String(raw))) + `</span>`)
	case "truncate":
		return template.HTML(`<span class="cell-truncate" title="` + stdhtml.EscapeString(v2String(raw)) + `">` + stdhtml.EscapeString(v2String(raw)) + `</span>`)
	case "swarm":
		return template.HTML(v2SwarmCell(raw))
	case "folder":
		full := v2String(raw)
		if full == "" {
			return ""
		}
		return template.HTML(`<span title="` + stdhtml.EscapeString(full) + `">` + stdhtml.EscapeString(v2FolderLabel(full)) + `</span>`)
	case "provider_link":
		name := v2String(item[column.Key])
		href := v2SafeHref(v2String(item["url"]))
		if href == "" {
			return template.HTML(stdhtml.EscapeString(name))
		}
		return template.HTML(`<a href="` + stdhtml.EscapeString(href) + `" target="_blank" rel="noopener" title="Apri il sito del provider">` + stdhtml.EscapeString(name) + `</a>`)
	case "series_link":
		name := v2String(item[column.Key])
		return template.HTML(`<a href="/?view=series&amp;series=` + url.QueryEscape(name) + `" title="Apri il dettaglio della serie">` + stdhtml.EscapeString(name) + `</a>`)
	case "movie_link":
		name := v2String(item[column.Key])
		return template.HTML(`<a href="/?view=movies&amp;movie=` + url.QueryEscape(v2String(item["id"])) + `" title="Apri il dettaglio del film">` + stdhtml.EscapeString(name) + `</a>`)
	case "url", "getcomics":
		href := v2String(raw)
		if href == "" {
			return ""
		}
		if column.Format == "getcomics" && strings.HasPrefix(href, "/") {
			href = "https://getcomics.org" + href
		}
		href = v2SafeHref(href)
		if href == "" {
			return ""
		}
		return template.HTML(`<a href="` + stdhtml.EscapeString(href) + `" target="_blank" rel="noopener">apri</a>`)
	}
	return template.HTML(stdhtml.EscapeString(v2FmtCached(raw, column.Format, cache)))
}

// blocklistReasonLabel says in words why a release sits in the blocklist. The
// code is what the program writes; the sentence is translated like any other
// text of a table cell, and an unknown code is shown as it is, so a new reason
// is visible instead of silently empty.
func blocklistReasonLabel(code string) string {
	switch strings.TrimSpace(code) {
	case "manual":
		return "bloccata a mano"
	case "manual_failed":
		return "download fallito rimosso a mano"
	case "dead_swarm":
		return "nessuno la condivideva"
	case "stalled_ed2k":
		return "il download eD2k non riceveva dati"
	case "corrupt_file":
		return "il file scaricato era danneggiato"
	case "pack_inspection_useless":
		return "il pack non contiene puntate che servono"
	case "season_pack_identity_mismatch":
		return "il pack non contiene la stagione che promette"
	case "movie_identity_mismatch":
		return "il download non è il film che promette"
	case "in_progress_pack_incomplete":
		return "il pack è incompleto"
	case "dead_magnet":
		return "il magnet non funzionava"
	case "unsafe_payload":
		return "il contenuto non è sicuro"
	case "":
		return "motivo non registrato"
	default:
		return code
	}
}

// v2Fmt formats a plain value for a column. The table body goes through
// v2FmtCached; this wrapper keeps the no-memoization behaviour in one place.
func v2Fmt(value any, format string) string {
	return v2FmtCached(value, format, nil)
}

func v2FmtCached(value any, format string, cache *v2RenderCache) string {
	switch format {
	case "bool":
		if v2Truthy(value) {
			return "Sì"
		}
		return "No"
	case "bytes":
		return v2HumanBytes(value)
	case "rate":
		return v2HumanBytes(value) + "/s"
	case "percent":
		return strconv.FormatFloat(v2Float(value), 'f', 1, 64) + "%"
	case "source":
		return cache.sourceLabel(v2String(value))
	case "datetime":
		return cache.compactDateTime(v2String(value))
	case "date":
		return cache.compactDate(v2String(value))
	case "expiry":
		// An empty expiry is a block that stays: the operator blocklists a
		// release by hand, or the behaviour is set to permanent.
		raw := strings.TrimSpace(v2String(value))
		if raw == "" {
			return "per sempre"
		}
		return cache.compactDate(raw)
	}
	return v2String(value)
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

func v2RenderActions(view string, item map[string]any, actions []uiAction, spec uiTableSpec) template.HTML {
	var out strings.Builder
	for _, action := range actions {
		out.WriteString(v2RenderAction(view, item, action, spec))
		out.WriteString(" ")
	}
	return template.HTML(out.String())
}

// v2ActionInner is the content of an action button: the icon when the action
// sets one (with the label as tooltip and accessible name), otherwise the
// label. The icon is a symbol of /static/icons.svg, drawn in the button's own
// colour; the boolean reports whether it replaced the text.
func v2ActionInner(action uiAction) (inner, extra, class string, iconic bool) {
	class = "btn sm"
	if action.Icon == "" {
		return stdhtml.EscapeString(action.Label), "", class, false
	}
	label := stdhtml.EscapeString(action.Label)
	return string(v2Icon(action.Icon)), ` title="` + label + `" aria-label="` + label + `"`, class + " icon", true
}

func v2RenderAction(view string, item map[string]any, action uiAction, spec uiTableSpec) string {
	switch action.Kind {
	case "library-toggle", "library-remove":
		scope := "series"
		if spec.ItemsKey == "movies" {
			scope = "movies"
		}
		name := v2String(item["name"])
		mode := "toggle"
		label := action.Label
		class := action.Class
		confirm := ""
		if action.Kind == "library-remove" {
			mode = "remove"
			confirm = action.Confirm
		} else if !v2Truthy(item["enabled"]) {
			label = "Attiva"
		} else if label == "" {
			label = "Pausa"
		}
		attrs := `hx-post="/table/library" hx-vals='{"view":"` + view + `","scope":"` + scope + `","name":"` + templateEscapeJSAttr(name) + `","mode":"` + mode + `"}' hx-include="#v2-table-panel-` + view + ` form.toolbar" hx-target="#v2-table-body-` + view + `" hx-swap="outerHTML"`
		if confirm != "" {
			attrs += ` hx-confirm="` + stdhtml.EscapeString(confirm) + `"`
		}
		return `<button class="btn sm ` + stdhtml.EscapeString(class) + `" type="button" ` + attrs + `>` + stdhtml.EscapeString(label) + `</button>`
	case "gap-search":
		series := v2String(item["series"])
		season := v2String(item["season"])
		episode := v2String(item["episode"])
		vals := `{"view":"` + view + `","series":"` + templateEscapeJSAttr(series) + `","season":"` + templateEscapeJSAttr(season) + `","episode":"` + templateEscapeJSAttr(episode) + `"}`
		return `<button class="btn sm ` + stdhtml.EscapeString(action.Class) + `" type="button" hx-post="/table/gap-search" hx-vals='` + vals + `' hx-include="#v2-table-panel-` + view + ` form.toolbar" hx-target="#v2-table-body-` + view + `" hx-swap="outerHTML">` + stdhtml.EscapeString(action.Label) + `</button>`
	case "comic-edit":
		id := v2String(item["id"])
		return `<button class="btn sm" type="button" hx-get="/comics/edit?id=` + url.QueryEscape(id) + `" hx-target="#v2-modal" hx-swap="innerHTML" title="Modifica il fumetto monitorato">` + stdhtml.EscapeString(action.Label) + `</button>`
	case "release-explain":
		release := item
		if nested, ok := item["release"].(map[string]any); ok {
			release = nested
		}
		encoded, _ := json.Marshal(release)
		escapedJSON := strings.ReplaceAll(stdhtml.EscapeString(string(encoded)), `"`, "&#34;")
		inner, extra, class, _ := v2ActionInner(action)
		return `<form method="post" action="/search/explain" hx-post="/search/explain" hx-target="#v2-modal" hx-swap="innerHTML" class="inline"><input type="hidden" name="release" value="` + escapedJSON + `" /><button class="` + class + `" type="submit"` + extra + `>` + inner + `</button></form>`
	case "copy-magnet":
		magnet := strings.TrimSpace(v2String(item["magnet"]))
		disabled := ""
		if magnet == "" {
			disabled = " disabled"
		}
		inner, extra, class, iconic := v2ActionInner(action)
		if !iconic {
			extra = ` title="Copia il magnet negli appunti"`
		}
		return `<button class="` + class + `" type="button" data-v2-copy="` + stdhtml.EscapeString(magnet) + `"` + disabled + extra + `>` + inner + `</button>`
	case "comic-weekly-force":
		magnet := strings.TrimSpace(v2String(item["magnet"]))
		torrent := strings.TrimSpace(v2String(item["torrent_url"]))
		disabled := ""
		if magnet == "" && torrent == "" {
			disabled = " disabled"
		}
		return `<form hx-post="/comics/weekly/force" hx-target="#v2-toast-region" hx-swap="innerHTML" class="inline"><input type="hidden" name="date" value="` + stdhtml.EscapeString(v2String(item["pack_date"])) + `"><input type="hidden" name="magnet" value="` + stdhtml.EscapeString(magnet) + `"><input type="hidden" name="torrent" value="` + stdhtml.EscapeString(torrent) + `"><button class="btn sm" type="submit" title="Scarica di nuovo questo Weekly Pack"` + disabled + `>` + stdhtml.EscapeString(action.Label) + `</button></form>`
	}

	path := v2Substitute(action.Path, item, true)
	body := v2Substitute(action.Body, item, false)
	if body == "" {
		body = "{}"
	}
	vals := `{"view":"` + view + `","path":"` + templateEscapeJSAttr(path) + `","method":"` + stdhtml.EscapeString(action.Method) + `","body":"` + templateEscapeJSAttr(body) + `"}`
	attrs := `hx-post="/table/action" hx-vals='` + vals + `' hx-include="#v2-table-panel-` + view + ` form.toolbar" hx-target="#v2-table-body-` + view + `" hx-swap="outerHTML"`
	if action.Confirm != "" {
		attrs += ` hx-confirm="` + stdhtml.EscapeString(action.Confirm) + `"`
	}
	if action.ToastMessage != "" {
		title := action.ToastTitle
		if title == "" {
			title = "Operazione"
		}
		attrs += ` data-v2-toast-title="` + stdhtml.EscapeString(title) + `" data-v2-toast-message="` + stdhtml.EscapeString(action.ToastMessage) + `"`
	}
	attrs += ` hx-disabled-elt="this"`
	inner, extra, class, _ := v2ActionInner(action)
	if action.Class != "" {
		class += " " + stdhtml.EscapeString(action.Class)
	}
	return `<button class="` + class + `" type="button" ` + attrs + extra + `>` + inner + `</button>`
}

// v2Substitute replaces {key} placeholders with the row value (URL-escaped for
// paths, JSON-escaped for bodies), mirroring the classic client.
func v2Substitute(templateText string, item map[string]any, pathMode bool) string {
	if !strings.Contains(templateText, "{") {
		return templateText
	}
	var out strings.Builder
	for i := 0; i < len(templateText); i++ {
		if templateText[i] != '{' {
			out.WriteByte(templateText[i])
			continue
		}
		end := strings.IndexByte(templateText[i:], '}')
		if end < 0 {
			out.WriteString(templateText[i:])
			break
		}
		key := templateText[i+1 : i+end]
		if !v2IsValidPlaceholder(key) {
			out.WriteByte('{')
			continue
		}
		value := v2String(item[key])
		if pathMode {
			out.WriteString(url.PathEscape(value))
		} else {
			encoded, _ := json.Marshal(value)
			text := string(encoded)
			if len(text) >= 2 {
				text = text[1 : len(text)-1]
			}
			out.WriteString(text)
		}
		i += end
	}
	return out.String()
}

func v2IsValidPlaceholder(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// V2Table renders only the table body (search, pagination, actions).
func V2Table(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := strings.TrimSpace(r.FormValue("view"))
	spec, ok := v2SpecFor(s, view)
	if !ok {
		http.Error(w, "tabella sconosciuta", http.StatusNotFound)
		return
	}
	v2RenderTableBody(w, r, s, v2TableDataFrom(s, r, view, spec))
}

// V2TableAction forwards a generic table action to the existing JSON API and
// returns the refreshed table body.
func V2TableAction(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := strings.TrimSpace(r.FormValue("view"))
	spec, ok := v2SpecFor(s, view)
	if !ok {
		http.Error(w, "tabella sconosciuta", http.StatusNotFound)
		return
	}
	path := strings.TrimSpace(r.FormValue("path"))
	method := strings.ToUpper(strings.TrimSpace(r.FormValue("method")))
	if method == "" {
		method = http.MethodPost
	}
	body := []byte(r.FormValue("body"))
	var notice *v2ActionNotice
	// Only allow the daemon's own API paths: never let the form reach arbitrary
	// URLs (the value is client-controlled).
	if strings.HasPrefix(path, "/api/") {
		raw, status := v2InternalJSON(s, method, path, nil, body)
		switch {
		case strings.HasPrefix(path, "/api/archive/batch-download"):
			if status >= 200 && status < 300 {
				var res struct {
					Accepted int   `json:"accepted"`
					Rejected []any `json:"rejected"`
				}
				_ = json.Unmarshal(raw, &res)
				if res.Accepted > 0 {
					notice = &v2ActionNotice{Title: "Download", Message: "Torrent aggiunto ai download con successo."}
				} else {
					notice = &v2ActionNotice{Title: "Download", Message: "Torrent non avviato o già presente nei download.", Error: true}
				}
			} else {
				notice = &v2ActionNotice{Title: "Download non riuscito", Message: "Impossibile avviare il download del torrent.", Error: true}
			}
		case strings.HasPrefix(path, "/api/archive/delete"):
			if status >= 200 && status < 300 {
				notice = &v2ActionNotice{Title: "Archivio", Message: "Elemento rimosso dall'archivio."}
			} else {
				notice = &v2ActionNotice{Title: "Archivio", Message: "Impossibile rimuovere l'elemento.", Error: true}
			}
		case strings.HasPrefix(path, "/api/blocklist/"):
			if status >= 200 && status < 300 {
				notice = &v2ActionNotice{Title: "Blocklist", Message: "Elemento rimosso dalla blocklist."}
			}
		case path == "/api/backup/verify":
			if status >= 200 && status < 300 {
				notice = &v2ActionNotice{Title: "Backup", Message: "Backup verificato: lo ZIP è leggibile e i file interni sono integri."}
			}
		default:
			if status >= 400 {
				notice = &v2ActionNotice{Title: "Errore", Message: "Operazione non riuscita.", Error: true}
			}
		}
	}
	data := v2TableDataFrom(s, r, view, spec)
	data.Notice = notice
	v2RenderTableBody(w, r, s, data)
}

// V2TableLibrary toggles or removes a series/movie, mirroring the classic
// read-modify-write of /api/config/library.
func V2TableLibrary(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := strings.TrimSpace(r.FormValue("view"))
	scope := strings.TrimSpace(r.FormValue("scope"))
	name := r.FormValue("name")
	mode := strings.TrimSpace(r.FormValue("mode"))

	// Each change goes through the per-item endpoints: rewriting the whole
	// library from /api/config/library would drop the fields that view does
	// not carry (tvdb_id, disable_upgrades) and persist computed ignored seasons.
	cfg := latestConfig(s)
	if scope == "movies" {
		for _, movie := range cfg.Movies {
			if movie.Name != name {
				continue
			}
			path := "/api/movies/" + strconv.FormatInt(movie.ID, 10)
			if mode == "remove" {
				v2InternalJSON(s, http.MethodDelete, path, nil, nil)
			} else {
				movies := append([]MovieConfig(nil), cfg.Movies...)
				for index := range movies {
					if movies[index].ID == movie.ID {
						movies[index].Enabled = !movies[index].Enabled
					}
				}
				if err := SaveLibrary(s.cfg.DataDir, cfg.Series, movies); err != nil {
					logging.Warn("library toggle failed", "movie", name, "error", err)
				}
			}
			break
		}
	} else if series := findSeries(cfg, name); series != nil {
		path := "/api/series/" + url.PathEscape(series.Name)
		if mode == "remove" {
			v2InternalJSON(s, http.MethodDelete, path, nil, nil)
		} else {
			body, _ := json.Marshal(map[string]any{"enabled": !series.Enabled})
			v2InternalJSON(s, http.MethodPost, path, nil, body)
		}
	}
	if spec, ok := v2SpecFor(s, view); ok {
		v2RenderTableBody(w, r, s, v2TableDataFrom(s, r, view, spec))
		return
	}
	w.WriteHeader(http.StatusOK)
}

// V2TableGapSearch starts a manual search for a missing episode.
func V2TableGapSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := strings.TrimSpace(r.FormValue("view"))
	series := url.PathEscape(r.FormValue("series"))
	season := url.PathEscape(r.FormValue("season"))
	episode := url.PathEscape(r.FormValue("episode"))
	if series != "" && season != "" && episode != "" {
		v2InternalJSON(s, http.MethodPost, "/api/episodes/"+series+"/"+season+"/"+episode+"/search", nil, []byte("{}"))
	}
	if spec, ok := v2SpecFor(s, view); ok {
		v2RenderTableBody(w, r, s, v2TableDataFrom(s, r, view, spec))
		return
	}
	w.WriteHeader(http.StatusOK)
}

var templateEscapeJSAttrReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `'`, `&#39;`, "<", `\u003c`, ">", `\u003e`, "&", `\u0026`)

// templateEscapeJSAttr escapes a value for use inside a single-quoted
// hx-vals JSON attribute. Backslash and double quote are escaped for the JSON
// string, while the apostrophe becomes the HTML entity &#39;: a backslash does
// not escape a quote in HTML, so `\'` would terminate the attribute and drop
// the whole hx-vals payload (for example a title containing "l'Agente").
func templateEscapeJSAttr(value string) string {
	replacer := templateEscapeJSAttrReplacer
	return replacer.Replace(value)
}
