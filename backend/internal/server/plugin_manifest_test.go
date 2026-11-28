package server

import (
	"encoding/json"
	"strings"
	"testing"

	"marketplace/internal/semver"
)

// ponytailUserConfig is the userConfig of github.com/DietrichGebert/ponytail,
// a real plugin whose mod reads these values as its options.
const ponytailUserConfig = `{
  "ledger": {"type": "boolean", "title": "Task board", "description": "Write rows.", "default": true},
  "webhookUrl": {"type": "string", "title": "Webhook URL", "description": "Optional.", "default": ""},
  "webhookToken": {"type": "string", "title": "Webhook token", "sensitive": true, "description": "Bearer token."},
  "sendNames": {"type": "boolean", "title": "Send task names", "default": true, "description": "Send names."}
}`

func TestNormalizeUserConfigKeepsOrder(t *testing.T) {
	got, err := normalizeUserConfig(json.RawMessage(ponytailUserConfig))
	if err != nil {
		t.Fatal(err)
	}
	order := []string{`"ledger"`, `"webhookUrl"`, `"webhookToken"`, `"sendNames"`}
	last := -1
	for _, k := range order {
		i := strings.Index(got, k)
		if i <= last {
			t.Fatalf("option order lost: %s", got)
		}
		last = i
	}
	// Fields are written in a fixed order, so the same input always gives the same text.
	if !strings.Contains(got, `"sendNames":{"type":"boolean","title":"Send task names","description":"Send names.","default":true}`) {
		t.Errorf("unexpected normal form: %s", got)
	}
	again, err := normalizeUserConfig(json.RawMessage(got))
	if err != nil || again != got {
		t.Errorf("normal form is not stable: %v\n%s\n%s", err, got, again)
	}
}

func TestNormalizeUserConfigEmpty(t *testing.T) {
	for _, in := range []string{"", "null", "{}", " { } "} {
		got, err := normalizeUserConfig(json.RawMessage(in))
		if err != nil || got != "{}" {
			t.Errorf("normalizeUserConfig(%q) = %q, %v; want {}", in, got, err)
		}
	}
}

func TestNormalizeUserConfigValid(t *testing.T) {
	ok := []string{
		`{"n": {"type": "number", "title": "N", "description": "d", "min": 1, "max": 10, "default": 5}}`,
		`{"dir": {"type": "directory", "title": "D", "description": "d", "required": true}}`,
		`{"f": {"type": "file", "title": "F", "description": "d", "default": "~/x"}}`,
		`{"pick": {"type": "string", "title": "P", "description": "d", "options": ["a", "b"], "default": "b"}}`,
		`{"many": {"type": "string", "title": "M", "description": "d", "multiple": true, "default": ["x", "y"]}}`,
		`{"_k1": {"type": "string", "title": "K", "description": "d", "default": null}}`,
	}
	for _, c := range ok {
		if _, err := normalizeUserConfig(json.RawMessage(c)); err != nil {
			t.Errorf("normalizeUserConfig(%s) = %v, want nil", c, err)
		}
	}
}

func TestNormalizeUserConfigInvalid(t *testing.T) {
	bad := map[string]string{
		`[]`: "JSON object",
		`{"1x": {"type": "string", "title": "T", "description": "d"}}`:                                                           "must match",
		`{"a-b": {"type": "string", "title": "T", "description": "d"}}`:                                                          "must match",
		`{"k": {"type": "string", "title": "T", "description": "d"}, "K": {"type": "string", "title": "T", "description": "d"}}`: "twice",
		`{"k": {"type": "text", "title": "T", "description": "d"}}`:                                                              `"type"`,
		`{"k": {"type": "string", "description": "d"}}`:                                                                          `"title"`,
		`{"k": {"type": "string", "title": "T"}}`:                                                                                `"description"`,
		`{"k": {"type": "string", "title": "T", "description": "d", "secret": true}}`:                                            "unknown field",
		`{"k": {"type": "boolean", "title": "T", "description": "d", "multiple": true}}`:                                         `"multiple"`,
		`{"k": {"type": "string", "title": "T", "description": "d", "min": 1}}`:                                                  `"min"`,
		`{"k": {"type": "number", "title": "T", "description": "d", "min": 5, "max": 1}}`:                                        "greater",
		`{"k": {"type": "number", "title": "T", "description": "d", "max": 3, "default": 4}}`:                                    "outside",
		`{"k": {"type": "number", "title": "T", "description": "d", "default": "4"}}`:                                            "must be a number",
		`{"k": {"type": "boolean", "title": "T", "description": "d", "default": "yes"}}`:                                         "true or false",
		`{"k": {"type": "string", "title": "T", "description": "d", "default": 3}}`:                                              "must be a string",
		`{"k": {"type": "string", "title": "T", "description": "d", "default": ["a"]}}`:                                          `"multiple": true`,
		`{"k": {"type": "string", "title": "T", "description": "d", "sensitive": true, "default": "s"}}`:                         "sensitive",
		`{"k": {"type": "string", "title": "T", "description": "d", "options": []}}`:                                             "1 to",
		`{"k": {"type": "string", "title": "T", "description": "d", "options": ["a", "a"]}}`:                                     "twice",
		`{"k": {"type": "string", "title": "T", "description": "d", "options": ["a"], "default": "b"}}`:                          "one of",
		`{"k": {"type": "string", "title": "T", "description": "d", "options": ["a"], "multiple": true}}`:                        `"options"`,
		`{"k": {"type": "number", "title": "T", "description": "d", "options": ["a"]}}`:                                          `"options"`,
		`{"k": {"type": "string", "title": "T", "description": "d"}} {}`:                                                         "after",
	}
	for c, want := range bad {
		_, err := normalizeUserConfig(json.RawMessage(c))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("normalizeUserConfig(%s) = %v, want error containing %q", c, err, want)
		}
	}
}

func TestNormalizeKeywords(t *testing.T) {
	got, err := normalizeKeywords([]string{" yagni ", "", "YAGNI", "lazy"})
	if err != nil || strings.Join(got, ",") != "yagni,lazy" {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := normalizeKeywords([]string{strings.Repeat("x", maxKeywordLen+1)}); err == nil {
		t.Error("long keyword accepted")
	}
	many := make([]string, maxKeywords+1)
	for i := range many {
		many[i] = "k" + strings.Repeat("x", i)
	}
	if _, err := normalizeKeywords(many); err == nil {
		t.Error("too many keywords accepted")
	}
}

func TestValidatePluginMeta(t *testing.T) {
	m := pluginMeta{Description: " d ", AuthorName: "Ann", AuthorURL: "https://ann.example", Homepage: "https://x.example"}
	if err := validatePluginMeta(&m); err != nil {
		t.Fatal(err)
	}
	if m.Description != "d" || m.UserConfig != "{}" || m.Keywords == nil {
		t.Errorf("not normalized: %+v", m)
	}
	bad := []pluginMeta{
		{AuthorURL: "https://ann.example"},          // url without a name
		{AuthorName: "A", AuthorURL: "ann.example"}, // not absolute
		{Homepage: "javascript:alert(1)"},           // not http(s)
		{Homepage: "https://u:p@x.example"},         // credentials
		{DisplayName: strings.Repeat("n", maxDisplayNameLen+1)},
		{UserConfig: `{"k": {}}`},
	}
	for i, b := range bad {
		if err := validatePluginMeta(&b); err == nil {
			t.Errorf("case %d accepted: %+v", i, b)
		}
	}
	// An email stands in for a missing author name.
	if err := validatePluginMeta(&pluginMeta{AuthorEmail: "a@x.example"}); err != nil {
		t.Errorf("email-only author: %v", err)
	}
}

// Values stored before the rules existed stay editable: only what changes is
// checked.
func TestValidatePluginMetaChangeKeepsOldValues(t *testing.T) {
	prev := pluginMeta{Homepage: "github.com/foo", UserConfig: "{}"}
	m := prev
	m.Description = "new"
	if err := validatePluginMetaChange(&m, &prev); err != nil {
		t.Errorf("unchanged old homepage refused: %v", err)
	}
	m.Homepage = "gitlab.com/foo"
	if err := validatePluginMetaChange(&m, &prev); err == nil {
		t.Error("a changed bad homepage was accepted")
	}
}

func TestMetaBumpKind(t *testing.T) {
	a := &App{}
	p := &Plugin{Name: "p", Description: "d", License: "MIT", Keywords: []string{}, UserConfig: json.RawMessage("{}")}
	same := metaOf(p)
	if _, changed := a.metaBumpKind(p, &same, nil); changed {
		t.Error("no change reported as change")
	}
	lic := same
	lic.License = "Apache-2.0"
	if kind, changed := a.metaBumpKind(p, &lic, nil); !changed || kind != semver.BumpPatch {
		t.Errorf("license change: %v %v, want patch", kind, changed)
	}
	uc := same
	uc.UserConfig, _ = normalizeUserConfig(json.RawMessage(ponytailUserConfig))
	if kind, changed := a.metaBumpKind(p, &uc, nil); !changed || kind != semver.BumpMinor {
		t.Errorf("userConfig change: %v %v, want minor", kind, changed)
	}
	// A types file that is not published is not in plugin.json: no change.
	ty := same
	ty.TypesPath = "./hooks/band/types.d.ts"
	files := []HookFile{{Path: "band/types.d.ts", Content: strp("x")}}
	if _, changed := a.metaBumpKind(p, &ty, files); changed {
		t.Error("an unpublished types file bumped the version")
	}
	files[0].approved = strp("x")
	if kind, changed := a.metaBumpKind(p, &ty, files); !changed || kind != semver.BumpPatch {
		t.Errorf("published types: %v %v, want patch", kind, changed)
	}
}

func TestManifestAuthorNeedsName(t *testing.T) {
	if manifestAuthorOf(&Plugin{}) != nil {
		t.Error("no author fields, but an author")
	}
	// Claude Code requires author.name: the email stands in for it.
	if b, _ := json.Marshal(manifestAuthorOf(&Plugin{AuthorEmail: "a@x.example"})); string(b) != `{"name":"a@x.example","email":"a@x.example"}` {
		t.Errorf("email-only author = %s", b)
	}
	a := manifestAuthorOf(&Plugin{AuthorName: "Ann", AuthorURL: "https://ann.example"})
	b, _ := json.Marshal(a)
	if string(b) != `{"name":"Ann","url":"https://ann.example"}` {
		t.Errorf("author = %s", b)
	}
}

func TestNormalizeTypesPath(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "",
		" ./hooks/band/types.d.ts ": "./hooks/band/types.d.ts",
	} {
		if got, err := normalizeTypesPath(in); err != nil || got != want {
			t.Errorf("normalizeTypesPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"types/index.d.ts", "./types/index.d.ts", "./hooks/x.ts", "./hooks/../x.d.ts", "./hooks//x.d.ts"} {
		if _, err := normalizeTypesPath(bad); err == nil {
			t.Errorf("normalizeTypesPath(%q) accepted", bad)
		}
	}
}

func TestPublishedTypesPath(t *testing.T) {
	files := []HookFile{{Path: "band/types.d.ts", Content: strp("x")}}
	if got := publishedTypesPath("./hooks/band/types.d.ts", files); got != "" {
		t.Errorf("unapproved file named in plugin.json: %q", got)
	}
	files[0].approved = strp("x")
	if got := publishedTypesPath("./hooks/band/types.d.ts", files); got != "./hooks/band/types.d.ts" {
		t.Errorf("approved file left out: %q", got)
	}
	if got := publishedTypesPath("", files); got != "" {
		t.Errorf("unset types rendered: %q", got)
	}
}

func TestUserConfigAnyKeepsOrder(t *testing.T) {
	raw := json.RawMessage(`{"zeta":{"type":"string","title":"Z","description":"d"},"alpha":{"type":"string","title":"A","description":"d"}}`)
	b, _ := json.Marshal(map[string]any{"userConfig": userConfigAny(raw)})
	if !strings.Contains(string(b), `{"zeta":`) {
		t.Errorf("order lost: %s", b)
	}
	if userConfigAny(json.RawMessage("{}")) != nil {
		t.Error("empty userConfig should be nil")
	}
}
