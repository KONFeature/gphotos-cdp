package main

import (
	"os/exec"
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
