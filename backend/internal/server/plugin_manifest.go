package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Plugin manifest metadata beyond name/description/version: display name,
// author URL, keywords and userConfig. These are rendered into
// .claude-plugin/plugin.json (see renderPluginInto). userConfig follows the
// Claude Code plugins reference ("User configuration"): Claude Code refuses
// to load a plugin whose userConfig has an unknown key, so it is validated
// strictly here, before it ever reaches git.

const (
	maxDisplayNameLen      = 100
	maxKeywords            = 20
	maxKeywordLen          = 50
	maxUserConfigOptions   = 32
	maxUserConfigTitle     = 100
	maxUserConfigDesc      = 1000
	maxUserConfigChoices   = 64
	maxUserConfigChoiceLen = 64
	maxUserConfigDefault   = 4096
)

var userConfigKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

var userConfigTypes = map[string]bool{
	"string": true, "number": true, "boolean": true, "directory": true, "file": true,
}

// userConfigOption is one entry of userConfig, with its fields in the order
// they are written back.
type userConfigOption struct {
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Required    *bool           `json:"required,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	Options     []string        `json:"options,omitempty"`
	Multiple    *bool           `json:"multiple,omitempty"`
	Sensitive   *bool           `json:"sensitive,omitempty"`
	Min         *float64        `json:"min,omitempty"`
	Max         *float64        `json:"max,omitempty"`
}

func boolVal(b *bool) bool { return b != nil && *b }

// normalizeUserConfig validates a userConfig object and returns it as compact
// JSON with the options in the order given. Empty input (or null) means no
// options and returns "{}".
func normalizeUserConfig(raw json.RawMessage) (string, error) {
	return normalizeUserConfigRules(raw, true)
}

// normalizeUserConfigRules is normalizeUserConfig; with strict false it skips
// the rules added later (choices need a default among them or required: true,
// no control/invisible/bidi characters in the texts), so a userConfig stored
// before them still normalizes. See validatePluginMetaChange.
func normalizeUserConfigRules(raw json.RawMessage, strict bool) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "{}", nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return "", errors.New("userConfig must be a JSON object of options")
	}
	var out bytes.Buffer
	out.WriteByte('{')
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("userConfig: %v", err)
		}
		key, _ := tok.(string)
		if !userConfigKeyRe.MatchString(key) {
			return "", fmt.Errorf("userConfig: key %q must match [A-Za-z_][A-Za-z0-9_]* (max 64 chars)", key)
		}
		if seen[strings.ToUpper(key)] {
			// Keys become CLAUDE_PLUGIN_OPTION_<KEY> in upper case, so two
			// keys that differ only in case would collide.
			return "", fmt.Errorf("userConfig: key %q is given twice (keys are compared without case)", key)
		}
		seen[strings.ToUpper(key)] = true
		if len(seen) > maxUserConfigOptions {
			return "", fmt.Errorf("userConfig: at most %d options", maxUserConfigOptions)
		}
		var entry json.RawMessage
		if err := dec.Decode(&entry); err != nil {
			return "", fmt.Errorf("userConfig.%s: %v", key, err)
		}
		opt, err := validateUserConfigOption(key, entry, strict)
		if err != nil {
			return "", err
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		kb, _ := json.Marshal(key)
		out.Write(kb)
		out.WriteByte(':')
		if err := encodeNoEscape(&out, opt); err != nil {
			return "", err
		}
	}
	if _, err := dec.Token(); err != nil {
		return "", fmt.Errorf("userConfig: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("userConfig has data after the JSON object")
	}
	out.WriteByte('}')
	return out.String(), nil
}

func encodeNoEscape(w *bytes.Buffer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	w.Truncate(w.Len() - 1) // Encode adds a newline
	return nil
}

func validateUserConfigOption(key string, entry json.RawMessage, strict bool) (*userConfigOption, error) {
	where := "userConfig." + key
	d := json.NewDecoder(bytes.NewReader(entry))
	d.DisallowUnknownFields()
	d.UseNumber()
	var o userConfigOption
	if err := d.Decode(&o); err != nil {
		return nil, fmt.Errorf("%s must be an option object (fields: type, title, description, required, default, options, multiple, sensitive, min, max): %v", where, err)
	}
	if !userConfigTypes[o.Type] {
		return nil, fmt.Errorf(`%s: "type" must be string, number, boolean, directory or file`, where)
	}
	o.Title = strings.TrimSpace(o.Title)
	o.Description = strings.TrimSpace(o.Description)
	if o.Title == "" || utf8.RuneCountInString(o.Title) > maxUserConfigTitle {
		return nil, fmt.Errorf(`%s: "title" is required (max %d chars)`, where, maxUserConfigTitle)
	}
	if o.Description == "" || utf8.RuneCountInString(o.Description) > maxUserConfigDesc {
		return nil, fmt.Errorf(`%s: "description" is required (max %d chars)`, where, maxUserConfigDesc)
	}
	if o.Multiple != nil && o.Type != "string" {
		return nil, fmt.Errorf(`%s: "multiple" is only for type string`, where)
	}
	if (o.Min != nil || o.Max != nil) && o.Type != "number" {
		return nil, fmt.Errorf(`%s: "min" and "max" are only for type number`, where)
	}
	if o.Min != nil && o.Max != nil && *o.Min > *o.Max {
		return nil, fmt.Errorf(`%s: "min" is greater than "max"`, where)
	}
	if o.Options != nil {
		if o.Type != "string" || boolVal(o.Multiple) || boolVal(o.Sensitive) {
			return nil, fmt.Errorf(`%s: "options" is only for type string, without "multiple" or "sensitive"`, where)
		}
		if len(o.Options) == 0 || len(o.Options) > maxUserConfigChoices {
			return nil, fmt.Errorf(`%s: "options" needs 1 to %d choices`, where, maxUserConfigChoices)
		}
		seen := map[string]bool{}
		for _, c := range o.Options {
			if n := utf8.RuneCountInString(c); n < 1 || n > maxUserConfigChoiceLen {
				return nil, fmt.Errorf(`%s: each choice in "options" must be 1 to %d chars`, where, maxUserConfigChoiceLen)
			}
			if seen[c] {
				return nil, fmt.Errorf(`%s: choice %q is given twice`, where, c)
			}
			seen[c] = true
		}
	}
	if len(o.Default) > 0 {
		if string(o.Default) == "null" {
			o.Default = nil
		} else if err := validateUserConfigDefault(where, &o); err != nil {
			return nil, err
		}
	}
	if strict {
		if err := checkUserConfigOptionStrict(where, &o); err != nil {
			return nil, err
		}
	}
	return &o, nil
}

// checkUserConfigOptionStrict applies the rules Claude Code enforces beyond
// the shape: no control, invisible or bidi characters in the texts (see
// unsafeRuneRanges), and choices need a default among them or required:
// true, else Claude Code refuses to load the plugin. o has passed the shape
// checks. A choice is named by its position, never echoed.
func checkUserConfigOptionStrict(where string, o *userConfigOption) error {
	if err := checkSafeText(`"title"`, o.Title); err != nil {
		return fmt.Errorf("%s: %v", where, err)
	}
	if err := checkSafeText(`"description"`, o.Description); err != nil {
		return fmt.Errorf("%s: %v", where, err)
	}
	for i, c := range o.Options {
		if err := checkSafeText(fmt.Sprintf(`choice %d of "options"`, i+1), c); err != nil {
			return fmt.Errorf("%s: %v", where, err)
		}
	}
	if len(o.Default) > 0 {
		var v any
		_ = json.Unmarshal(o.Default, &v)
		switch dv := v.(type) {
		case string:
			if err := checkSafeText(`"default"`, dv); err != nil {
				return fmt.Errorf("%s: %v", where, err)
			}
		case []any:
			for i, e := range dv {
				if s, ok := e.(string); ok {
					if err := checkSafeText(fmt.Sprintf(`item %d of "default"`, i+1), s); err != nil {
						return fmt.Errorf("%s: %v", where, err)
					}
				}
			}
		}
	}
	if o.Options != nil && len(o.Default) == 0 && !boolVal(o.Required) {
		// validateUserConfigDefault already holds a default to the choices.
		return fmt.Errorf(`%s: a field with "options" needs a "default" among them, or "required": true`, where)
	}
	return nil
}

func validateUserConfigDefault(where string, o *userConfigOption) error {
	if boolVal(o.Sensitive) {
		// A default is written into the plugin's git repo for everyone to read.
		return fmt.Errorf(`%s: a sensitive option cannot have a "default" (it would be public in git)`, where)
	}
	if len(o.Default) > maxUserConfigDefault {
		return fmt.Errorf(`%s: "default" is too long`, where)
	}
	var v any
	d := json.NewDecoder(bytes.NewReader(o.Default))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return fmt.Errorf(`%s: "default": %v`, where, err)
	}
	switch o.Type {
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf(`%s: "default" must be true or false`, where)
		}
	case "number":
		n, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf(`%s: "default" must be a number`, where)
		}
		f, err := n.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return fmt.Errorf(`%s: "default" must be a number`, where)
		}
		if (o.Min != nil && f < *o.Min) || (o.Max != nil && f > *o.Max) {
			return fmt.Errorf(`%s: "default" is outside min/max`, where)
		}
	default: // string, directory, file
		switch dv := v.(type) {
		case string:
			if o.Options != nil && !contains(o.Options, dv) {
				return fmt.Errorf(`%s: "default" must be one of "options"`, where)
			}
		case []any:
			if !boolVal(o.Multiple) {
				return fmt.Errorf(`%s: a list "default" needs "multiple": true`, where)
			}
			for _, e := range dv {
				if _, ok := e.(string); !ok {
					return fmt.Errorf(`%s: "default" must be a list of strings`, where)
				}
			}
		default:
			return fmt.Errorf(`%s: "default" must be a string`, where)
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// normalizeKeywords trims, drops empties and duplicates, and enforces limits.
func normalizeKeywords(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k == "" || seen[strings.ToLower(k)] {
			continue
		}
		if utf8.RuneCountInString(k) > maxKeywordLen {
			return nil, fmt.Errorf("keyword %q is too long (max %d chars)", k, maxKeywordLen)
		}
		seen[strings.ToLower(k)] = true
		out = append(out, k)
	}
	if len(out) > maxKeywords {
		return nil, fmt.Errorf("at most %d keywords", maxKeywords)
	}
	return out, nil
}

// validateOptionalURL accepts "" or an absolute http(s) URL without
// credentials; Claude Code rejects a homepage that does not parse as a URL.
func validateOptionalURL(field, v string) error {
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil ||
		!(strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http")) {
		return fmt.Errorf("%s must be an absolute http(s) URL without credentials", field)
	}
	return nil
}

// pluginMeta is the editable manifest metadata of a plugin, after validation.
type pluginMeta struct {
	Description string
	DisplayName string
	AuthorName  string
	AuthorEmail string
	AuthorURL   string
	Homepage    string
	License     string
	Keywords    []string
	UserConfig  string // normalized JSON object
	TypesPath   string // "./hooks/....d.ts" or ""
}

func (m *pluginMeta) trim() {
	m.Description = strings.TrimSpace(m.Description)
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	m.AuthorName = strings.TrimSpace(m.AuthorName)
	m.AuthorEmail = strings.TrimSpace(m.AuthorEmail)
	m.AuthorURL = strings.TrimSpace(m.AuthorURL)
	m.Homepage = strings.TrimSpace(m.Homepage)
	m.License = strings.TrimSpace(m.License)
}

// metaOf returns a plugin's stored metadata.
func metaOf(p *Plugin) pluginMeta {
	m := pluginMeta{
		Description: p.Description,
		DisplayName: p.DisplayName,
		AuthorName:  p.AuthorName,
		AuthorEmail: p.AuthorEmail,
		AuthorURL:   p.AuthorURL,
		Homepage:    p.Homepage,
		License:     p.License,
		Keywords:    p.Keywords,
		UserConfig:  string(p.UserConfig),
		TypesPath:   p.TypesPath,
	}
	m.trim()
	return m
}

// validatePluginMeta trims and checks every field of a new plugin.
func validatePluginMeta(m *pluginMeta) error { return validatePluginMetaChange(m, nil) }

// validatePluginMetaChange trims and normalizes m and checks it. With prev
// (the stored values) the author and URL rules apply only to what changes:
// plugins created before these rules existed must stay editable.
func validatePluginMetaChange(m *pluginMeta, prev *pluginMeta) error {
	m.trim()
	if prev == nil || m.DisplayName != prev.DisplayName {
		if utf8.RuneCountInString(m.DisplayName) > maxDisplayNameLen {
			return fmt.Errorf("display name is too long (max %d chars)", maxDisplayNameLen)
		}
		if err := checkSafeText("display name", m.DisplayName); err != nil {
			return err
		}
	}
	authorChanged := prev == nil || m.AuthorName != prev.AuthorName ||
		m.AuthorEmail != prev.AuthorEmail || m.AuthorURL != prev.AuthorURL
	if authorChanged && m.AuthorName == "" && m.AuthorURL != "" {
		// The manifest's author object needs a name (an email stands in for
		// it, see manifestAuthorOf; a bare URL does not).
		return errors.New("author name is required when an author URL is set")
	}
	if prev == nil || m.AuthorURL != prev.AuthorURL {
		if err := validateOptionalURL("author URL", m.AuthorURL); err != nil {
			return err
		}
	}
	if prev == nil || m.Homepage != prev.Homepage {
		if err := validateOptionalURL("homepage", m.Homepage); err != nil {
			return err
		}
	}
	kw, err := normalizeKeywords(m.Keywords)
	if err != nil {
		return err
	}
	m.Keywords = kw
	if m.UserConfig == "" {
		m.UserConfig = "{}"
	}
	// The rules added later (see normalizeUserConfigRules) apply only when
	// the userConfig changes: older clients send the stored userConfig back
	// with every save, and a plugin stored before the rules must stay
	// editable. A changed userConfig must pass them as a whole, so an option
	// that breaks them has to be fixed with the first change.
	uc, err := normalizeUserConfigRules(json.RawMessage(m.UserConfig), false)
	if err != nil {
		return err
	}
	if prev == nil || !sameUserConfig(uc, prev.UserConfig) {
		if _, err := normalizeUserConfig(json.RawMessage(uc)); err != nil {
			return err
		}
	}
	m.UserConfig = uc
	tp, err := normalizeTypesPath(m.TypesPath)
	if err != nil {
		return err
	}
	m.TypesPath = tp
	return nil
}

// normalizeTypesPath checks the manifest's "types": the .d.ts file that
// declares a mod's state ($.state) and the nouns it adds to $. Claude Code's
// validator refuses a mod that writes state its types do not declare. The
// marketplace only ships hook files, so the file must be one: "./hooks/...".
func normalizeTypesPath(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	rel, ok := strings.CutPrefix(v, "./"+hooksDir+"/")
	if !ok {
		return "", errors.New(`types must be a hook file, e.g. "./hooks/band/types.d.ts"`)
	}
	p, err := validateHookFilePath(rel)
	if err != nil {
		return "", fmt.Errorf("types: %v", err)
	}
	if !strings.HasSuffix(p, ".d.ts") {
		return "", errors.New(`types must name a .d.ts file`)
	}
	return "./" + hooksDir + "/" + p, nil
}

// publishedTypesPath returns the types path for plugin.json, or "" while that
// hook file is not published (a manifest naming a missing file is broken).
func publishedTypesPath(typesPath string, hookFiles []HookFile) string {
	rel, ok := strings.CutPrefix(typesPath, "./"+hooksDir+"/")
	if !ok {
		return ""
	}
	for _, f := range hookFiles {
		if f.Path == rel && f.approved != nil {
			return typesPath
		}
	}
	return ""
}

// userConfigRaw returns the stored userConfig for the manifest, or nil when
// the plugin has no options.
func userConfigRaw(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" {
		return nil
	}
	return json.RawMessage(s)
}

// manifestAuthorOf builds the manifest's author object. Claude Code requires
// author.name: without a name the email stands in for it, and without either
// there is no author.
func manifestAuthorOf(p *Plugin) *marketplaceAuthor {
	name := p.AuthorName
	if name == "" {
		name = p.AuthorEmail
	}
	if name == "" {
		return nil
	}
	return &marketplaceAuthor{Name: name, Email: p.AuthorEmail, URL: p.AuthorURL}
}

// parseKeywords reads the stored keywords column; bad data reads as none.
func parseKeywords(s string) []string {
	out := []string{}
	_ = json.Unmarshal([]byte(s), &out)
	if out == nil {
		out = []string{}
	}
	return out
}

func keywordsJSON(kw []string) string {
	if kw == nil {
		kw = []string{}
	}
	b, _ := json.Marshal(kw)
	return string(b)
}
