package gextto

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every field of the interface has a name a screen reader can read: it sits in
// a <label>, has a <label for> or carries aria-label(ledby). A placeholder or a
// title alone is not a name (axe: label-title-only), and a field added without
// one would only be caught on the pages the browser suite happens to visit.
func TestV2FormFieldsHaveALabel(t *testing.T) {
	files, err := filepath.Glob("uiweb/v2/templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("templates not found: %v", err)
	}
	field := regexp.MustCompile(`<(input|select|textarea)\b[^>]*>`)
	skip := regexp.MustCompile(`type="(hidden|submit|button|checkbox|radio)"|\shidden[\s>]`)
	id := regexp.MustCompile(`\bid="([^"]+)"`)
	checked := 0
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, match := range field.FindAllStringIndex(text, -1) {
			tag := text[match[0]:match[1]]
			if skip.MatchString(tag) {
				continue
			}
			checked++
			if strings.Contains(tag, "aria-label") {
				continue
			}
			before := text[:match[0]]
			if strings.LastIndex(before, "<label") > strings.LastIndex(before, "</label>") {
				continue
			}
			if m := id.FindStringSubmatch(tag); m != nil && strings.Contains(text, `for="`+m[1]+`"`) {
				continue
			}
			t.Errorf("%s:%d: a field without a label: %.120s", filepath.Base(path), strings.Count(before, "\n")+1, tag)
		}
	}
	if checked == 0 {
		t.Fatal("no field found: the pattern no longer matches the templates")
	}
}
