package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var hostileStrings = []string{
	"Plus d'options",
	"Alle foto's van",
	`say "hi"`,
	`back\slash`,
	`both \" and '`,
	`ends with backslash\`,
	"line\nbreak",
	"</script> & \u2028",
	"Télécharger l'original",
}

func TestJsString(t *testing.T) {
	tests := map[string]string{
		"Plus d'options":  `"Plus d'options"`,
		"Alle foto's van": `"Alle foto's van"`,
		`say "hi"`:        `"say \"hi\""`,
		`back\slash`:      `"back\\slash"`,
		"a\nb":            `"a\nb"`,
	}
	for in, want := range tests {
		if got := jsString(in); got != want {
			t.Errorf("jsString(%q) = %s, want %s", in, got, want)
		}
	}
}

// With node available, check that the literal evaluates back to the original string.
func TestJsStringRoundTripInNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	for _, in := range hostileStrings {
		out, err := exec.Command(node, "-e", "process.stdout.write("+jsString(in)+")").CombinedOutput()
		if err != nil {
			t.Errorf("node failed on jsString(%q) = %s: %v: %s", in, jsString(in), err, out)
			continue
		}
		if string(out) != in {
			t.Errorf("round trip of %q gave %q", in, out)
		}
	}
}

func TestCssString(t *testing.T) {
	tests := map[string]string{
		"Plus d'options":  `"Plus d'options"`,
		"Alle foto's van": `"Alle foto's van"`,
		`say "hi"`:        `"say \"hi\""`,
		`back\slash`:      `"back\\slash"`,
		`ends\`:           `"ends\\"`,
		"a\nb":            `"a\a b"`,
	}
	for in, want := range tests {
		if got := cssString(in); got != want {
			t.Errorf("cssString(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestGetAriaLabelSelector(t *testing.T) {
	tests := []struct {
		m    NodeLabelMatch
		want string
	}{
		{NodeLabelMatch{"equals", "More options"}, `[aria-label="More options"]`},
		{NodeLabelMatch{"equals", "Plus d'options"}, `[aria-label="Plus d'options"]`},
		{NodeLabelMatch{"startsWith", "Alle foto's van"}, `[aria-label^="Alle foto's van"]`},
		{NodeLabelMatch{"contains", `a "b" \ c`}, `[aria-label*="a \"b\" \\ c"]`},
		{NodeLabelMatch{"endsWith", `x"]`}, `[aria-label$="x\"]"]`},
	}
	for _, tt := range tests {
		if got := getAriaLabelSelector(tt.m); got != tt.want {
			t.Errorf("getAriaLabelSelector(%v) = %s, want %s", tt.m, got, tt.want)
		}
	}
}

// A selector built from a label with an apostrophe must survive being put in a script.
func TestSelectorInScript(t *testing.T) {
	sel := getAriaLabelSelector(NodeLabelMatch{"equals", "Plus d'options"})
	script := `document.querySelector(` + jsString(sel) + `)`
	if !strings.Contains(script, `querySelector("[aria-label=\"Plus d'options\"]")`) {
		t.Errorf("unexpected script %s", script)
	}
}

func TestGetContentOfFirstVisibleNodeScript(t *testing.T) {
	sel := getAriaLabelSelector(NodeLabelMatch{"startsWith", "Alle foto's van"})
	got := getContentOfFirstVisibleNodeScript(sel, "AF1QipTEST_id-1")
	want := `[...document.querySelectorAll("[data-p*=\"AF1QipTEST_id-1\"] [aria-label^=\"Alle foto's van\"]")]`
	if !strings.HasPrefix(got, want) {
		t.Errorf("script = %s\nwant prefix %s", got, want)
	}
}

func TestGetPhotoNodeSelector(t *testing.T) {
	s := &Session{albumPath: `/album/AF1Qip"TEST`}
	want := `a[href^="./album/AF1Qip\"TEST/photo/"]`
	if got := s.getPhotoNodeSelector(); got != want {
		t.Errorf("getPhotoNodeSelector() = %s, want %s", got, want)
	}
	s = &Session{}
	if got := s.getPhotoNodeSelector(); got != `a[href^="./photo/"]` {
		t.Errorf("getPhotoNodeSelector() = %s", got)
	}
}

func TestEmbeddedLocales(t *testing.T) {
	parsed, err := parseLocales(embeddedLocales)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"en", "es", "es-419", "nl", "fr"} {
		if _, ok := parsed[name]; !ok {
			t.Errorf("built-in locales are missing %s", name)
		}
	}
	if got := parsed["fr"].MoreOptionsLabel.MatchValue; got != "Plus d'options" {
		t.Errorf("fr more options label = %q", got)
	}
	if len(parsed["fr"].ShortMonthNames) != 12 {
		t.Errorf("fr short month names = %v", parsed["fr"].ShortMonthNames)
	}
}

func TestMatchLocale(t *testing.T) {
	available := map[string]GPhotosLocale{"en": {}, "es": {}, "es-419": {}, "fr": {}, "nl": {}, "pt": {}}
	tests := []struct {
		page string
		want string
		ok   bool
	}{
		{"fr", "fr", true},
		{"fr-FR", "fr", true},
		{"fr_CA", "fr", true},
		{"FR", "fr", true},
		{"pt-BR", "pt", true},
		{"es", "es", true},
		{"es-419", "es-419", true},
		{"es-ES", "es", true},
		{"en-GB", "en", true},
		{"de-DE", "", false},
		{"unknown", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := matchLocale(tt.page, available)
		if got != tt.want || ok != tt.ok {
			t.Errorf("matchLocale(%q) = %q, %v; want %q, %v", tt.page, got, ok, tt.want, tt.ok)
		}
	}

	// without a more specific entry, es-419 falls back to es; with one it is exact
	if got, _ := matchLocale("es-419", map[string]GPhotosLocale{"es": {}}); got != "es" {
		t.Errorf("es-419 without a dedicated entry = %q, want es", got)
	}
	// exact beats base language
	if got, _ := matchLocale("pt-BR", map[string]GPhotosLocale{"pt": {}, "pt-BR": {}}); got != "pt-BR" {
		t.Errorf("exact match should win, got %q", got)
	}
}

func resetLocales(t *testing.T) {
	t.Helper()
	locales = make(map[string]GPhotosLocale)
	t.Cleanup(func() { locales = make(map[string]GPhotosLocale) })
}

func TestInitLocalesFileOverridesAndExtends(t *testing.T) {
	resetLocales(t)
	file := filepath.Join(t.TempDir(), "extra.yaml")
	content := "fr:\n  moreOptionsLabel:\n    matchType: equals\n    matchValue: \"Autres options\"\nde:\n  today: \"Heute\"\n"
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPHOTOS_LOCALE_FILE", file)
	if err := initLocales(); err != nil {
		t.Fatal(err)
	}
	if got := locales["fr"].MoreOptionsLabel.MatchValue; got != "Autres options" {
		t.Errorf("file should override fr, got %q", got)
	}
	if locales["de"].Today != "Heute" {
		t.Errorf("file should add de, got %+v", locales["de"])
	}
	if locales["en"].Today != "Today" || locales["nl"].SelectAllPhotosLabel.MatchValue != "Alle foto's van" {
		t.Errorf("built-in locales should remain")
	}
}

func TestInitLocalesBuiltinOnly(t *testing.T) {
	resetLocales(t)
	t.Setenv("GPHOTOS_LOCALE_FILE", "")
	if err := initLocales(); err != nil {
		t.Fatal(err)
	}
	if _, ok := locales["fr"]; !ok {
		t.Errorf("fr should be built in")
	}
}

func TestInitLocalesMissingFileIsAnError(t *testing.T) {
	resetLocales(t)
	t.Setenv("GPHOTOS_LOCALE_FILE", filepath.Join(t.TempDir(), "nope.yaml"))
	if err := initLocales(); err == nil {
		t.Errorf("expected an error for an explicit missing file")
	}
}
