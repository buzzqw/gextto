package gextto

// uiweb_v2_settings_extras.go adds the structured settings editors to the v2
// Configurazione page: the RSS feed editor, the checkbox groups (web engines,
// content filters), the structured list editors (indexers, source filters,
// tag->folder rules, event hooks, watched folders), the rename composer and the
// translations editor. Each editor is a plain server-rendered form; HTMX only
// adds rows or re-renders the touched panel.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
)

// --- feeds ------------------------------------------------------------------

// v2FeedsFrom shows every stored line, comments included: a feed disabled with
// a leading '#' must stay visible so the operator can re-enable it.
func v2FeedsFrom(s *AppState) string {
	cfg := latestConfig(s)
	if cfg == nil {
		return ""
	}
	return strings.Join(feedLinesFromSetting(cfg.Settings["url"]), "\n")
}

// V2SettingsFeed saves the RSS feed list as the `url` setting (JSON array).
// A line starting with '#' is stored as well: it disables the source without
// deleting it.
func V2SettingsFeed(w http.ResponseWriter, r *http.Request, s *AppState) {
	feeds := feedSettingLines(r.FormValue("feeds"))
	encoded, _ := json.Marshal(feeds)
	if err := saveConfigSetting(s.cfg.DataDir, "url", string(encoded)); err != nil {
		v2SettingsRedirect(w, r, "sources")
		return
	}
	v2SettingsRedirect(w, r, "sources")
}

// v2SettingsTarget is the settings page URL of a tab. The tab comes from
// server-owned constants only, never from the request: the editor can derive
// it from a submitted form, so keep this boundary explicit.
func v2SettingsTarget(tab string) string {
	target := "/?view=settings"
	if canonical := uiSettingsCanonicalTab(tab); canonical != "" {
		target += "&tab=" + canonical
		tab = ""
	}
	switch tab {
	case "rules", "indexers", "torrents", "general":
		target += "&tab=" + tab
	}
	return target
}

func v2SettingsRedirect(w http.ResponseWriter, r *http.Request, tab string) {
	v2SettingsRedirectTo(w, r, v2SettingsTarget(tab))
}

// v2SettingsRedirectError goes back to the tab with a one-shot message: an
// editor that saved nothing must say so instead of looking like a success.
func v2SettingsRedirectError(w http.ResponseWriter, r *http.Request, tab, message string) {
	target := v2SettingsTarget(tab)
	if strings.TrimSpace(message) != "" {
		target += "&flash=" + url.QueryEscape(message) + "&flash_err=1"
	}
	v2SettingsRedirectTo(w, r, target)
}

func v2SettingsRedirectTo(w http.ResponseWriter, r *http.Request, target string) {
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	w.Header().Set("HX-Redirect", target)
	w.WriteHeader(http.StatusNoContent)
}

// --- checkbox groups --------------------------------------------------------

type v2CheckboxGroup struct {
	Key, Title, Hint  string
	Options           []uiCheckboxOption
	Custom            bool
	CustomPlaceholder string
	TestQuery         string
	TestKind          string
	TestLabel         string
	Status            string
	Error             bool
}

func v2CheckboxGroupsFrom(groups []uiCheckboxGroup) []v2CheckboxGroup {
	out := make([]v2CheckboxGroup, 0, len(groups))
	for _, group := range groups {
		out = append(out, v2CheckboxGroup{
			Key: group.Key, Title: group.Title, Hint: group.Hint,
			Options: group.Options, Custom: group.Custom, CustomPlaceholder: group.CustomPlaceholder,
			TestQuery: group.TestQuery, TestKind: group.TestKind, TestLabel: group.TestLabel,
		})
	}
	return out
}

type v2SourceTestItem struct {
	Name    string
	OK      bool
	Error   string
	Results int
}

type v2SourceTestView struct {
	Items   []v2SourceTestItem
	OKCount int
}

// sourceTestEngines returns the checked engines the test must probe: known
// names, lowercased and without duplicates. A box that was ticked but not
// saved yet is included, so the test shows what the current selection would
// do, not only what is already stored.
func sourceTestEngines(values []string) []string {
	engines := knownWebEngines(values)
	out := make([]string, 0, len(engines))
	seen := make(map[string]bool, len(engines))
	for _, engine := range engines {
		if seen[engine] {
			continue
		}
		seen[engine] = true
		out = append(out, engine)
	}
	return out
}

func V2SettingsSourceTest(w http.ResponseWriter, r *http.Request, s *AppState) {
	query := url.Values{}
	query.Set("q", strings.TrimSpace(r.FormValue("q")))
	if kind := strings.TrimSpace(r.FormValue("kind")); kind != "" {
		query.Set("kind", kind)
	}
	// The button carries the checkboxes too: probe the current selection,
	// including boxes that have not been saved with «Salva» yet.
	query.Set("engines", strings.Join(sourceTestEngines(r.Form["value"]), ","))
	raw, status := v2InternalJSON(s, http.MethodGet, "/api/sources/health", query, nil)
	view := v2SourceTestView{}
	if status < 400 {
		var payload struct {
			Items []v2SourceTestItem `json:"items"`
		}
		if json.Unmarshal(raw, &payload) == nil {
			view.Items = payload.Items
			for _, item := range view.Items {
				if item.OK {
					view.OKCount++
				}
			}
		}
	} else {
		logging.Warn("Web engine test could not read the source health.")
	}
	// The count alone used to say only how many engines were probed. Say what
	// happened, which engines failed and why, both in the log and in the reply.
	if len(view.Items) > 0 {
		logging.Info("Web engine test finished: " + strconv.Itoa(view.OKCount) + " of " + strconv.Itoa(len(view.Items)) + " engines answered")
		failed := make([]string, 0, len(view.Items)-view.OKCount)
		for _, item := range view.Items {
			if item.OK {
				continue
			}
			reason := item.Error
			if reason == "" {
				reason = "no reason given"
			}
			failed = append(failed, item.Name+" ("+reason+")")
		}
		if len(failed) > 0 {
			logging.Warn("Web engine test could not use: " + strings.Join(failed, ", "))
		}
	} else if status < 400 {
		logging.Info("Web engine test had no engines to probe.")
	}
	v2Render(w, http.StatusOK, "v2_source_test_result", view, s)
}

// V2SettingsCheckbox saves a checkbox group immediately.
func V2SettingsCheckbox(w http.ResponseWriter, r *http.Request, s *AppState) {
	key := strings.TrimSpace(r.FormValue("key"))
	values := r.Form["value"]
	if custom := strings.TrimSpace(r.FormValue("custom")); custom != "" {
		values = append(values, custom)
	}
	if key != "" && settingKeyAllowed(key) {
		encoded, _ := json.Marshal(values)
		_ = saveConfigSetting(s.cfg.DataDir, key, string(encoded))
	}
	if r.Header.Get("HX-Request") == "" {
		v2SettingsRedirect(w, r, "sources")
		return
	}
	// Re-render the group with a status.
	cfg := latestConfig(s)
	group := v2CheckboxGroup{Key: key, Status: "salvato"}
	for _, candidate := range uiSourcesCheckboxGroups(cfg) {
		if candidate.Key == key {
			group = v2CheckboxGroup{Key: candidate.Key, Title: candidate.Title, Hint: candidate.Hint, Options: candidate.Options, Custom: candidate.Custom, CustomPlaceholder: candidate.CustomPlaceholder, Status: "salvato"}
			break
		}
	}
	templateName := "v2_checkbox_group"
	if key == "content_filters" {
		templateName = "v2_content_filter_section"
	}
	v2Render(w, http.StatusOK, templateName, group, s)
}

// --- list editors -----------------------------------------------------------

type v2ListFieldValue struct {
	Name, Label, Kind, Placeholder, Value, Tooltip string
	Options                                        []uiListFieldOption
	Wide                                           bool
	Browse                                         bool
}

type v2ListRow struct {
	Index  int
	Fields []v2ListFieldValue
}

type v2ListEditorView struct {
	Key, Title, Hint, View, Tab, Redirect string
	HasTest                               bool
	Rows                                  []v2ListRow
	NextIndex                             int
}

// v2ListEditorTab is the settings tab that shows a structured editor.
func v2ListEditorTab(key string) string {
	switch key {
	case "tag_dir_rules":
		return "rename"
	case "event_hooks":
		return "notify"
	case "seed_rules":
		return "seeding"
	case "quality_profiles":
		return "scores"
	}
	return "sources"
}

func v2ListEditorByKey(key string) (uiListEditor, bool) {
	if key == "indexers" {
		return uiIndexerEditor, true
	}
	for _, editor := range uiAdvancedEditors {
		switch editor.GetPath {
		case "/api/config/source-filters":
			if key == "source_filters" {
				return editor, true
			}
		case "/api/tag-dir-rules":
			if key == "tag_dir_rules" {
				return editor, true
			}
		case "/api/event-hooks":
			if key == "event_hooks" {
				return editor, true
			}
		case "/api/watched-folders":
			if key == "watched_folders" {
				return editor, true
			}
		case "/api/seed-rules":
			if key == "seed_rules" {
				return editor, true
			}
		case "/api/quality-profiles":
			if key == "quality_profiles" {
				return editor, true
			}
		}
	}
	return uiListEditor{}, false
}

func v2FieldValueString(value any, kind string) string {
	switch kind {
	case "bool":
		return ternaryString(v2Truthy(value), "true", "false")
	case "tags":
		if list, ok := value.([]any); ok {
			parts := make([]string, 0, len(list))
			for _, item := range list {
				parts = append(parts, v2String(item))
			}
			return strings.Join(parts, ", ")
		}
	}
	return v2String(value)
}

func ternaryString(cond bool, whenTrue, whenFalse string) string {
	if cond {
		return whenTrue
	}
	return whenFalse
}

func v2OptionsContain(options []uiListFieldOption, value string) bool {
	for _, option := range options {
		if option.Value == value {
			return true
		}
	}
	return false
}

func v2ListRowFrom(fields []uiListField, item map[string]any, index int) v2ListRow {
	row := v2ListRow{Index: index}
	for _, field := range fields {
		value := v2FieldValueString(item[field.Name], field.Kind)
		options := field.Options
		// A stored value the choices no longer offer (a free-text quality saved
		// before the field became a list, a legacy audio value) stays selected
		// as an extra choice: saving the row must not silently change it.
		if field.Kind == "select" && !v2OptionsContain(options, value) {
			options = append(append([]uiListFieldOption{}, options...), uiListFieldOption{Value: value, Label: value})
		}
		row.Fields = append(row.Fields, v2ListFieldValue{
			Name: field.Name, Label: field.Label, Kind: field.Kind, Tooltip: field.Tooltip,
			Placeholder: field.Placeholder, Options: options, Wide: field.Wide, Browse: field.Browse,
			Value: value,
		})
	}
	return row
}

func v2ListEditorViewFrom(s *AppState, editor uiListEditor, key, view, tab string) v2ListEditorView {
	items := []map[string]any{}
	if raw, status := v2InternalJSON(s, http.MethodGet, editor.GetPath, nil, nil); status < 400 {
		var payload any
		if json.Unmarshal(raw, &payload) == nil {
			if editor.Unwrap != "" {
				if object, ok := payload.(map[string]any); ok {
					payload = object[editor.Unwrap]
				}
			}
			if list, ok := payload.([]any); ok {
				for _, entry := range list {
					if object, ok := entry.(map[string]any); ok {
						items = append(items, object)
					}
				}
			}
		}
	}
	redirect := "/?view=" + view
	if tab != "" {
		redirect += "&tab=" + url.QueryEscape(tab)
	}
	view2 := v2ListEditorView{Key: key, Title: editor.Title, Hint: editor.Hint, View: view, Tab: tab, Redirect: redirect, HasTest: editor.TestEndpoint != ""}
	for index, item := range items {
		view2.Rows = append(view2.Rows, v2ListRowFrom(editor.Fields, item, index))
	}
	view2.NextIndex = len(view2.Rows)
	return view2
}

// V2SettingsEditorRow returns one empty row (and advances the add button index).
func V2SettingsEditorRow(w http.ResponseWriter, r *http.Request, s *AppState) {
	var canonicalKey string
	switch r.FormValue("editor") {
	case "indexers":
		canonicalKey = "indexers"
	case "source_filters":
		canonicalKey = "source_filters"
	case "tag_dir_rules":
		canonicalKey = "tag_dir_rules"
	case "event_hooks":
		canonicalKey = "event_hooks"
	case "watched_folders":
		canonicalKey = "watched_folders"
	case "seed_rules":
		canonicalKey = "seed_rules"
	case "quality_profiles":
		canonicalKey = "quality_profiles"
	default:
		http.Error(w, "editor sconosciuto", http.StatusNotFound)
		return
	}
	editor, ok := v2ListEditorByKey(canonicalKey)
	if !ok {
		http.Error(w, "editor sconosciuto", http.StatusNotFound)
		return
	}
	index, _ := strconv.Atoi(r.FormValue("index"))
	if index < 0 {
		index = 0
	}
	viewName := "settings"
	if r.FormValue("view") == "settings" {
		viewName = "settings"
	}
	tabName := uiSettingsCanonicalTab(r.FormValue("tab"))
	switch {
	case tabName != "":
	case r.FormValue("tab") == "rules":
		tabName = "rules"
	case r.FormValue("tab") == "indexers":
		tabName = "indexers"
	default:
		tabName = v2ListEditorTab(canonicalKey)
	}
	view := v2ListEditorView{
		Key:       canonicalKey,
		View:      viewName,
		Tab:       tabName,
		NextIndex: index + 1,
		HasTest:   editor.TestEndpoint != "",
	}
	row := v2ListRowFrom(editor.Fields, map[string]any{}, index)
	var buffer bytes.Buffer
	if err := v2TemplatesFor(s).ExecuteTemplate(&buffer, "v2_list_row", map[string]any{"Editor": view, "Row": row}); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	addButton := fmt.Sprintf(`<button class="btn sm" type="button" id="v2-editor-%s-add" hx-swap-oob="true" hx-get="/settings/editor-row?editor=%s&amp;index=%d&amp;view=%s&amp;tab=%s" hx-target="#v2-editor-%s-rows" hx-swap="beforeend" data-v2-marks-dirty title="Aggiungi una nuova riga">Aggiungi riga</button>`,
		canonicalKey, canonicalKey, index+1, viewName, tabName, canonicalKey)
	// The out-of-band add button is built here, not by a template, so it is
	// translated on its own.
	body := buffer.String() + string(v2TranslateFragment(s, template.HTML(addButton)))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func V2SettingsEditorTest(w http.ResponseWriter, r *http.Request, s *AppState) {
	key := strings.TrimSpace(r.FormValue("editor"))
	editor, ok := v2ListEditorByKey(key)
	if !ok || editor.TestEndpoint == "" {
		http.Error(w, "test editor sconosciuto", http.StatusNotFound)
		return
	}
	index := strings.TrimSpace(r.FormValue("index"))
	values := map[string]any{}
	for _, field := range editor.Fields {
		// Convert by field kind (bool/number/tags) exactly like the save path,
		// otherwise a bool rendered as "true"/"false" becomes a JSON string and
		// an indexer's IndexerConfig rejects the body ("invalid request body").
		values[field.Name] = v2FieldRawValue(editor.Fields, field.Name, r.FormValue(field.Name+"__"+index))
	}
	body, _ := json.Marshal(values)
	raw, status := v2InternalJSON(s, http.MethodPost, editor.TestEndpoint, nil, body)
	okResult := false
	message := "Test non riuscito"
	if status < 400 {
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &payload) == nil {
			okResult = payload.OK
			if okResult {
				message = "OK"
			} else if payload.Error != "" {
				message = "Errore: " + payload.Error
			}
		}
	} else {
		message += ": " + v2JSONError(raw)
	}
	v2Render(w, http.StatusOK, "v2_list_test_result", map[string]any{"OK": okResult, "Message": message}, s)
}

// V2SettingsEditorSave saves a structured list editor.
func V2SettingsEditorSave(w http.ResponseWriter, r *http.Request, s *AppState) {
	key := r.FormValue("editor")
	editor, ok := v2ListEditorByKey(key)
	if !ok {
		v2SettingsRedirect(w, r, "sources")
		return
	}
	_ = r.ParseForm()
	rows := map[int]map[string]any{}
	for name, values := range r.Form {
		dataName, index, ok := v2SplitIndexedField(name)
		if !ok || len(values) == 0 {
			continue
		}
		if rows[index] == nil {
			rows[index] = map[string]any{}
		}
		rows[index][dataName] = v2FieldRawValue(editor.Fields, dataName, values[0])
	}
	indexes := make([]int, 0, len(rows))
	for index := range rows {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	items := make([]map[string]any, 0, len(indexes))
	for _, index := range indexes {
		items = append(items, rows[index])
	}
	encoded, _ := json.Marshal(items)
	var body []byte
	switch {
	case editor.PostKey != "":
		body, _ = json.Marshal(map[string]string{"key": editor.PostKey, "value": string(encoded)})
	case editor.Wrap != "":
		body, _ = json.Marshal(map[string]json.RawMessage{editor.Wrap: json.RawMessage(encoded)})
	default:
		body = encoded
	}
	raw, status := []byte(nil), 0
	// The profiles before the save: an edited profile asks whether the titles
	// that share it should follow (quality_profile_relink.go).
	var profilesBefore []QualityProfile
	if key == "quality_profiles" {
		profilesBefore = qualityProfilesFromConfig(latestConfig(s))
	}
	if strings.HasPrefix(editor.PostPath, "/api/") {
		raw, status = v2InternalJSON(s, http.MethodPost, editor.PostPath, nil, body)
	}
	tab := r.FormValue("tab")
	if tab == "" {
		if rawRedirect := r.FormValue("redirect"); strings.Contains(rawRedirect, "tab=") {
			if u, err := url.Parse(rawRedirect); err == nil {
				tab = u.Query().Get("tab")
			}
		}
	}
	switch {
	case uiSettingsCanonicalTab(tab) != "":
	case tab == "rules", tab == "indexers", tab == "torrents", tab == "general":
		// tabs of the pages that embed the same editors
	default:
		tab = v2ListEditorTab(key)
	}
	if status >= http.StatusBadRequest {
		// A rejected save must say so: a redirect alone looks like a success
		// and the rows vanish (a duplicate profile name, for example).
		message := v2JSONError(raw)
		if key == "quality_profiles" {
			message = v2QualityProfileEditorError(s, message)
		}
		v2SettingsRedirectError(w, r, tab, message)
		return
	}
	if key == "quality_profiles" {
		var saved struct {
			Items []QualityProfile `json:"items"`
		}
		if json.Unmarshal(raw, &saved) == nil {
			if changes := linkedProfileChanges(latestConfig(s), profilesBefore, saved.Items); len(changes) > 0 {
				if token := storeProfileQuestion(changes); token != "" {
					v2SettingsRedirectTo(w, r, v2SettingsTarget(tab)+"&profile_question="+token)
					return
				}
			}
		}
	}
	v2SettingsRedirect(w, r, tab)
}

// v2QualityProfileEditorError turns the API error into a message the profile
// editor can show. A repeated name is the mistake the rows can carry: the
// operator has to see which profile is the duplicate.
func v2QualityProfileEditorError(s *AppState, message string) string {
	if strings.HasPrefix(message, duplicateProfileNameError) {
		return uiText(s, "Nome del profilo già usato") + ": " +
			strings.TrimSpace(strings.TrimPrefix(message, duplicateProfileNameError))
	}
	return uiText(s, "Salvataggio non riuscito") + ": " + message
}

func v2SplitIndexedField(name string) (string, int, bool) {
	position := strings.LastIndex(name, "__")
	if position <= 0 {
		return "", 0, false
	}
	index, err := strconv.Atoi(name[position+2:])
	if err != nil {
		return "", 0, false
	}
	return name[:position], index, true
}

func v2FieldRawValue(fields []uiListField, name, value string) any {
	for _, field := range fields {
		if field.Name != name {
			continue
		}
		switch field.Kind {
		case "bool":
			return value == "true"
		case "id":
			if number, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && number > 0 {
				return number
			}
			return 0
		case "number":
			// An empty number is "not set" (null): a list whose records
			// distinguish "inherit" from 0 (the seed rules) keeps the
			// difference, and an int field decodes null as its zero value.
			trimmed := strings.TrimSpace(value)
			if trimmed == "" {
				return nil
			}
			if number, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return number
			}
			if number, err := strconv.ParseFloat(strings.ReplaceAll(trimmed, ",", "."), 64); err == nil {
				return number
			}
			return 0
		case "tags":
			items := []string{}
			for _, part := range strings.Split(value, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					items = append(items, trimmed)
				}
			}
			return items
		}
		return value
	}
	return value
}

// --- rename composer --------------------------------------------------------

type v2RenameView struct {
	Format        string
	Template      string
	MovieTemplate string
	Formats       []uiFormOption
	Tokens        []uiRenameToken
	MovieTokens   []uiRenameToken
	Status        string
	Preview       string
	MoviePreview  string
	// PreviewOOB: the movie preview travels out of band in the answer to a
	// preview request, whose target is the episode preview.
	PreviewOOB bool
}

// V2SettingsRenamePreview recomputes the example file names (episode and
// movie) without touching the saved settings, so the composer shows a live
// preview while the user edits.
func V2SettingsRenamePreview(w http.ResponseWriter, r *http.Request, s *AppState) {
	view := v2RenameView{
		Format:        r.FormValue("format"),
		Template:      r.FormValue("template"),
		MovieTemplate: r.FormValue("movie_template"),
		PreviewOOB:    true,
	}
	view.Preview = v2RenameCompose(view.Format, view.Template)
	view.MoviePreview = v2RenameComposeMovie(view.Format, view.MovieTemplate)
	v2Render(w, http.StatusOK, "v2_rename_preview_code", view, s)
}

// v2RenameComposeMovie builds the sample movie file name with the same
// renderer the rename uses, so the preview and the real name cannot differ.
func v2RenameComposeMovie(format, template string) string {
	title, year := "Titolo Film", "2024"
	quality := models.Quality{Resolution: "2160p", Codec: "x265", Source: "webdl", Group: "GRP", HDR: "HDR10"}
	cfg := &Config{RenameFormat: format, RenameMovieTemplate: template}
	stem := cleanupFilename(sanitizeInvalid(movieNameStem(cfg, title, year, quality, "DDP5.1", "5.1", "ita")))
	return stem + ".mkv"
}

// v2RenameCompose builds the sample file name exactly like the classic client.
func v2RenameCompose(format, template string) string {
	series, title := "Nome Serie", "Titolo Episodio"
	res, codec, audio := "1080p", "x265", "DDP5.1"
	hdr, lang, channels := "HDR10", "ita", "5.1"
	source, group := "WEB-DL", "GRP"
	var stem string
	switch format {
	case "standard":
		stem = series + " - S01E02 - " + title + " [" + res + "][" + codec + "]"
	case "full", "completo":
		stem = series + " - S01E02 - " + title + " [" + res + "][" + audio + "][" + hdr + "][" + codec + "][" + lang + "]"
	case "custom":
		replacer := strings.NewReplacer(
			"{Serie}", series, "{Stagione}", "S01", "{Episodio}", "E02", "{Titolo}", title,
			"{Source}", source, "{Sorgente}", source, "{Gruppo}", group, "{Risoluzione}", res,
			"{VideoCodec}", codec, "{AudioCodec}", audio, "{Audio}", audio, "{Canali}", channels,
			"{HDR}", hdr, "{Lingue}", lang,
		)
		stem = replacer.Replace(template)
	default:
		stem = series + " - S01E02 - " + title
	}
	return stem + ".mkv"
}

// V2SettingsRenameToken appends a placeholder to the rename template.
func V2SettingsRenameToken(w http.ResponseWriter, r *http.Request, s *AppState) {
	editor := uiRenameEditorFrom(latestConfig(s))
	template := r.FormValue("template")
	movieTemplate := r.FormValue("movie_template")
	if token := r.FormValue("token"); token != "" {
		if r.FormValue("target") == "movie" {
			movieTemplate += token
		} else {
			template += token
		}
	}
	selected := r.FormValue("format")
	formats := make([]uiFormOption, 0, len(editor.Formats))
	for _, format := range editor.Formats {
		formats = append(formats, uiFormOption{Value: format.Value, Label: format.Label, Selected: format.Value == selected})
	}
	view := v2RenameView{Format: selected, Template: template, MovieTemplate: movieTemplate, Formats: formats, Tokens: editor.Tokens, MovieTokens: editor.MovieTokens}
	view.Preview = v2RenameCompose(view.Format, view.Template)
	view.MoviePreview = v2RenameComposeMovie(view.Format, view.MovieTemplate)
	v2Render(w, http.StatusOK, "v2_rename_editor", view, s)
}

// V2SettingsRenameSave saves the rename format and template.
func V2SettingsRenameSave(w http.ResponseWriter, r *http.Request, s *AppState) {
	if key := strings.TrimSpace(r.FormValue("format")); key != "" {
		_ = saveConfigSetting(s.cfg.DataDir, "rename_format", key)
	}
	_ = saveConfigSetting(s.cfg.DataDir, "rename_template", r.FormValue("template"))
	if r.Form.Has("movie_template") {
		_ = saveConfigSetting(s.cfg.DataDir, "rename_movie_template", r.FormValue("movie_template"))
	}
	v2SettingsRedirect(w, r, "rename")
}

// --- content-filter archive cleanup ----------------------------------------

type v2ContentArchiveResults struct {
	Query   string
	Filters []string
	Items   []ArchiveEntry
	Total   int64
	Notice  string
	Error   bool
}

func v2ContentArchiveFilters(r *http.Request) []string {
	wanted := map[string]bool{}
	for _, raw := range r.Form["filter"] {
		wanted[strings.ToLower(strings.TrimSpace(raw))] = true
	}
	filters := []string{}
	for _, option := range uiContentFilterOptions {
		key := strings.ToLower(option.Value)
		if wanted[key] {
			filters = append(filters, option.Value)
			delete(wanted, key)
		}
	}
	return filters
}

func v2ContentArchiveResultsFrom(s *AppState, query string, filters []string, notice string, isError bool) v2ContentArchiveResults {
	result := v2ContentArchiveResults{Query: query, Filters: append([]string(nil), filters...), Notice: notice, Error: isError}
	if s.archive == nil {
		return result
	}
	if strings.TrimSpace(query) == "" && len(filters) == 0 {
		if result.Notice == "" {
			result.Notice = "Inserisci parole oppure seleziona uno o più pre-filtri."
		}
		return result
	}
	var page *ArchivePage
	var err error
	if len(filters) > 0 {
		page, err = s.archive.BrowseContentFilteredPage(query, filters, 1, 100)
	} else {
		page, err = s.archive.BrowsePage(query, 1, 100)
	}
	if err != nil {
		result.Notice = err.Error()
		result.Error = true
		return result
	}
	result.Items = page.Items
	result.Total = page.Total
	return result
}

// V2SettingsContentArchiveSearch searches archived releases by title for the
// cleanup panel shown with content filters.
func V2SettingsContentArchiveSearch(w http.ResponseWriter, r *http.Request, s *AppState) {
	if s.archive == nil {
		http.Error(w, "archivio non disponibile", http.StatusInternalServerError)
		return
	}
	query := strings.TrimSpace(r.FormValue("q"))
	filters := v2ContentArchiveFilters(r)
	v2Render(w, http.StatusOK, "v2_content_archive_results", v2ContentArchiveResultsFrom(s, query, filters, "", false), s)
}

// V2SettingsContentArchiveDelete deletes one row, selected rows, or all archive
// rows matching the active title query, then returns the refreshed results.
func V2SettingsContentArchiveDelete(w http.ResponseWriter, r *http.Request, s *AppState) {
	if s.archive == nil {
		http.Error(w, "archivio non disponibile", http.StatusInternalServerError)
		return
	}
	query := strings.TrimSpace(r.FormValue("q"))
	filters := v2ContentArchiveFilters(r)
	ids := make([]int64, 0, len(r.Form["id"]))
	for _, raw := range r.Form["id"] {
		id, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || id <= 0 {
			continue
		}
		ids = append(ids, id)
	}
	action := "selected"
	var requested any = len(ids)
	switch {
	case r.FormValue("delete_all") == "1":
		action = "all_matching"
		requested = "all matching"
	case r.FormValue("delete_id") != "":
		action = "single"
		requested = 1
	}
	logging.Info("archive content deletion started", "action", action, "requested", requested, "query", query, "filters", filters)
	removed := 0
	var err error
	switch {
	case r.FormValue("delete_all") == "1":
		if len(filters) > 0 {
			removed, err = s.archive.DeleteContentFiltered(query, filters)
		} else {
			removed, err = s.archive.DeleteMatching(query)
		}
	case r.FormValue("delete_id") != "":
		var id int64
		id, err = strconv.ParseInt(r.FormValue("delete_id"), 10, 64)
		if err == nil {
			removed, err = s.archive.DeleteIDs([]int64{id})
		}
	default:
		removed, err = s.archive.DeleteIDs(ids)
	}
	notice := fmt.Sprintf("%d voci eliminate.", removed)
	if err != nil {
		notice = err.Error()
		logging.Error("archive content deletion failed", "action", action, "deleted", removed, "error", err)
	} else {
		logging.Info("archive content deletion completed", "action", action, "deleted", removed, "query", query)
	}
	v2Render(w, http.StatusOK, "v2_content_archive_results", v2ContentArchiveResultsFrom(s, query, filters, notice, err != nil), s)
}

// V2SettingsIPFilterApply loads the configured IP filter (downloading the URL if
// needed) and reports the result in place, from the network settings tab.
func V2SettingsIPFilterApply(w http.ResponseWriter, r *http.Request, s *AppState) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	rules, path, err := applyIPFilter(r.Context(), s)
	if err != nil {
		fmt.Fprintf(w, `<span class="muted">Filtro IP non applicato: %s</span>`, html.EscapeString(err.Error()))
		return
	}
	fmt.Fprintf(w, `<span class="muted">Filtro IP attivo: %d regole · %s</span>`,
		rules, html.EscapeString(path))
}

// V2SettingsIPFilterStatus reports the configured filter and whether it is
// already on disk, shown when the network tab opens.
func V2SettingsIPFilterStatus(w http.ResponseWriter, r *http.Request, s *AppState) {
	cfg := latestConfig(s)
	target := strings.TrimSpace(cfg.Transfer.IpFilterPath)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	switch {
	case target == "":
		fmt.Fprint(w, `<span class="muted">Nessun filtro IP configurato: incolla un URL o un file qui sotto e premi «Carica / aggiorna ora».</span>`)
	case strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://"):
		local := filepath.Join(cfg.DataDir, "ipfilter.dat")
		if info, statErr := os.Stat(local); statErr == nil {
			fmt.Fprintf(w, `<span class="muted">URL configurato · file locale %s, aggiornato %s</span>`,
				logging.HumanBytesI64(info.Size()), info.ModTime().Format("02/01 15:04"))
		} else {
			fmt.Fprint(w, `<span class="muted">URL configurato · file non ancora scaricato: premi «Carica / aggiorna ora».</span>`)
		}
	default:
		if info, statErr := os.Stat(target); statErr == nil {
			fmt.Fprintf(w, `<span class="muted">File locale %s (%s)</span>`,
				html.EscapeString(target), logging.HumanBytesI64(info.Size()))
		} else {
			fmt.Fprintf(w, `<span class="muted">File configurato ma non trovato: %s</span>`, html.EscapeString(target))
		}
	}
}
