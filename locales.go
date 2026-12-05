package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

type NodeLabelMatch struct {
	MatchType  string `yaml:"matchType"`
	MatchValue string `yaml:"matchValue"`
}

type GPhotosLocale struct {
	SelectAllPhotosLabel            NodeLabelMatch `yaml:"selectAllPhotosLabel"`
	FileNameLabel                   NodeLabelMatch `yaml:"fileNameLabel"`
	DateLabel                       NodeLabelMatch `yaml:"dateLabel"`
	Today                           string         `yaml:"today"`
	Yesterday                       string         `yaml:"yesterday"`
	TimeLabel                       NodeLabelMatch `yaml:"timeLabel"`
	TzLabel                         NodeLabelMatch `yaml:"tzLabel"`
	ViewPreviousPhotoMatch          NodeLabelMatch `yaml:"viewPreviousPhotoMatch"`
	MoreOptionsLabel                NodeLabelMatch `yaml:"moreOptionsLabel"`
	DownloadLabel                   NodeLabelMatch `yaml:"downloadLabel"`
	DownloadOriginalLabel           NodeLabelMatch `yaml:"downloadOriginalLabel"`
	OpenInfoMatch                   NodeLabelMatch `yaml:"openInfoMatch"`
	VideoStillProcessingDialogLabel NodeLabelMatch `yaml:"videoStillProcessingDialogLabel"`
	VideoStillProcessingStatusText  string         `yaml:"videoStillProcessingStatusText"`
	NoWebpageFoundText              string         `yaml:"noWebpageFoundText"`
	ShortDayNames                   []string       `yaml:"shortDayNames"`
	LongDayNames                    []string       `yaml:"longDayNames"`
	ShortMonthNames                 []string       `yaml:"shortMonthNames"`
	NotNow                          string         `yaml:"notNow,omitempty"`
}

var locales map[string]GPhotosLocale = make(map[string]GPhotosLocale)

// embeddedLocales is the built-in locale table. GPHOTOS_LOCALE_FILE (or a
// locales.yaml next to the executable) overrides or extends it.
//
//go:embed locales.yaml
var embeddedLocales []byte

func parseLocales(data []byte) (map[string]GPhotosLocale, error) {
	var parsed map[string]GPhotosLocale
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// readLocalesFromYAML adds the locales of the user-provided file, if any, to locales.
// An entry of the file replaces the whole built-in entry of the same name (it is
// not merged field by field), so a locale must be complete: copy the built-in
// entry from locales.yaml and change what you need.
func readLocalesFromYAML() error {
	// If no filename is provided, use a default
	filename := os.Getenv("GPHOTOS_LOCALE_FILE")
	if filename == "" {
		filename = filepath.Join(filepath.Dir(os.Args[0]), "locales.yaml")
	}

	data, err := os.ReadFile(filename)
	if os.IsNotExist(err) && os.Getenv("GPHOTOS_LOCALE_FILE") == "" {
		return nil
	} else if err != nil {
		return fmt.Errorf("error reading locales YAML file: %w", err)
	}

	parsedLocales, err := parseLocales(data)
	if err != nil {
		return fmt.Errorf("error parsing locales YAML %s: %w", filename, err)
	}

	localeNames := make([]string, 0, len(parsedLocales))
	for name, locale := range parsedLocales {
		locales[name] = locale
		localeNames = append(localeNames, name)
		log.Debug().Msgf("Loaded locale %s with values\n%v", name, locale)
	}
	sort.Strings(localeNames)
	log.Info().Msgf("Loaded locales from %s: %s", filename, strings.Join(localeNames, ", "))

	return nil
}

func initLocales() error {
	builtin, err := parseLocales(embeddedLocales)
	if err != nil {
		return fmt.Errorf("error parsing built-in locales: %w", err)
	}
	for name, locale := range builtin {
		locales[name] = locale
	}

	return readLocalesFromYAML()
}

// matchLocale picks the entry of available for the locale the page reports:
// the exact name first (fr-FR, es-419), then the base language (fr-FR -> fr).
// Case and "_" versus "-" don't matter.
func matchLocale(pageLocale string, available map[string]GPhotosLocale) (string, bool) {
	name := strings.ReplaceAll(strings.TrimSpace(pageLocale), "_", "-")
	if name == "" {
		return "", false
	}
	find := func(want string) (string, bool) {
		if _, ok := available[want]; ok {
			return want, true
		}
		// deterministic among case variants
		var found []string
		for key := range available {
			if strings.EqualFold(key, want) {
				found = append(found, key)
			}
		}
		if len(found) == 0 {
			return "", false
		}
		sort.Strings(found)
		return found[0], true
	}
	if key, ok := find(name); ok {
		return key, true
	}
	if base, _, found := strings.Cut(name, "-"); found && base != "" {
		return find(base)
	}
	return "", false
}

func getAriaLabelSelector(matcher NodeLabelMatch) string {
	eq := "="
	if matcher.MatchType == "equals" {
		eq = "="
	} else if matcher.MatchType == "startsWith" {
		eq = "^="
	} else if matcher.MatchType == "contains" {
		eq = "*="
	} else if matcher.MatchType == "endsWith" {
		eq = "$="
	}
	return "[aria-label" + eq + cssString(matcher.MatchValue) + "]"
}

// cssString returns s as a quoted CSS string, for use as a value in an
// attribute selector such as [aria-label="..."].
func cssString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == 0:
			b.WriteRune('\uFFFD')
		case r < 0x20 || r == 0x7f:
			// hex escape; the trailing space ends it
			fmt.Fprintf(&b, "\\%x ", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// jsString returns s as a JavaScript string literal (double quoted, with quotes,
// backslashes and control characters escaped), for interpolating Go strings into scripts.
func jsString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		// json.Marshal cannot fail on a string
		panic(err)
	}
	return string(b)
}
