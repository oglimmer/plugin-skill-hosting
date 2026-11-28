package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The code point samples below are the contract with the frontend helper
// unsafeChar (frontend/src/userConfig.ts): several inside and just outside
// each range of unsafeRuneRanges. The frontend test asserts the same samples.
var (
	unsafeSamples = []rune{
		0x0000, 0x0007, 0x0009, 0x000A, 0x000D, 0x001F, // Cc C0
		0x007F, 0x0085, 0x009F, // DEL, C1
		0x00AD, 0x0600, 0x0605, 0x061C, 0x06DD, 0x070F, 0x0890, 0x0891, 0x08E2, 0x180E,
		0x200B, 0x200C, 0x200D, 0x200E, 0x200F,
		0x2028, 0x2029, // Zl, Zp
		0x202A, 0x202E, 0x2060, 0x2064, 0x2066, 0x2069, 0x206F,
		0xFEFF, 0xFFF9, 0xFFFB,
		0x110BD, 0x110CD, 0x13430, 0x1343F, 0x1BCA0, 0x1BCA3, 0x1D173, 0x1D17A,
		0xE0001, 0xE0020, 0xE007F,
	}
	safeSamples = []rune{
		0x0020, 0x007E, 0x00A0, 0x00AC, 0x00AE,
		0x05FF, 0x0606, 0x061B, 0x061D, 0x06DC, 0x06DE, 0x070E, 0x0710,
		0x088F, 0x0892, 0x08E1, 0x08E3, 0x180D, 0x180F,
		0x200A, 0x2010, 0x2027, 0x202F, 0x205F, 0x2065, 0x2070,
		0xFEFE, 0xFF00, 0xFFF8, 0xFFFC,
		0x110BC, 0x110BE, 0x110CC, 0x110CE, 0x1342F, 0x13440, 0x1BC9F, 0x1BCA4,
		0x1D172, 0x1D17B, 0xE0000, 0xE0002, 0xE001F, 0xE0080,
		0x00FC, 0x4E2D, 0x1F600, // ü, 中, 😀
	}
)

func TestUnsafeRuneSamples(t *testing.T) {
	for _, r := range unsafeSamples {
		if !isUnsafeRune(r) {
			t.Errorf("U+%04X should be refused", r)
		}
	}
	for _, r := range safeSamples {
		if isUnsafeRune(r) {
			t.Errorf("U+%04X should be accepted", r)
		}
	}
}

func ucOpt(fields string) string {
	return `{"k": {"type": "string", "title": "T", "description": "D"` + fields + `}}`
}

// M20: choices need a default among them or required: true.
func TestUserConfigChoicesNeedDefaultOrRequired(t *testing.T) {
	ok := []string{
		ucOpt(`, "options": ["a", "b"], "required": true`),
		ucOpt(`, "options": ["a", "b"], "default": "b"`),
		ucOpt(`, "options": ["a", "b"], "default": "a", "required": false`),
	}
	for _, c := range ok {
		if _, err := normalizeUserConfig(json.RawMessage(c)); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
	bad := map[string]string{
		ucOpt(`, "options": ["a", "b"]`):                              `userConfig.k: a field with "options" needs a "default" among them, or "required": true`,
		ucOpt(`, "options": ["a", "b"], "required": false`):           `needs a "default" among them`,
		ucOpt(`, "options": ["a", "b"], "default": null`):             `needs a "default" among them`,
		ucOpt(`, "options": ["a", "b"], "default": "c"`):              `userConfig.k: "default" must be one of "options"`,
		ucOpt(`, "options": ["a"], "default": "c", "required": true`): `must be one of "options"`,
	}
	for c, want := range bad {
		_, err := normalizeUserConfig(json.RawMessage(c))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", c, err, want)
		}
	}
	// The old rules (stored data) still accept choices without a default.
	if _, err := normalizeUserConfigRules(json.RawMessage(ucOpt(`, "options": ["a", "b"]`)), false); err != nil {
		t.Errorf("legacy rules: %v", err)
	}
}

// M21: control, invisible and bidi characters in every userConfig text.
func TestUserConfigRefusesUnsafeCharacters(t *testing.T) {
	chars := []rune{'\n', 0x07, 0x200B, 0x202E, 0x2066, 0xFEFF, 0x2028}
	// Each text holds a marker word next to the character: the error must
	// name the field, not echo the text.
	const marker = "Hidden"
	for _, c := range chars {
		s := marker + string(c) + "x"
		js, _ := json.Marshal(s)
		cases := map[string]string{
			`{"k": {"type": "string", "title": ` + string(js) + `, "description": "D"}}`: `userConfig.k: "title" contains`,
			`{"k": {"type": "string", "title": "T", "description": ` + string(js) + `}}`: `userConfig.k: "description" contains`,
			ucOpt(`, "options": ["a", ` + string(js) + `], "required": true`):            `userConfig.k: choice 2 of "options" contains`,
			ucOpt(`, "default": ` + string(js)):                                          `userConfig.k: "default" contains`,
			ucOpt(`, "multiple": true, "default": ["a", "b", ` + string(js) + `]`):       `userConfig.k: item 3 of "default" contains`,
		}
		for in, want := range cases {
			_, err := normalizeUserConfig(json.RawMessage(in))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("U+%04X in %s: err = %v, want %q", c, in, err, want)
				continue
			}
			code := fmt.Sprintf("(U+%04X)", c)
			if !strings.Contains(err.Error(), code) {
				t.Errorf("U+%04X: error does not name the code point: %v", c, err)
			}
			if strings.Contains(err.Error(), marker) || strings.ContainsRune(err.Error(), c) {
				t.Errorf("U+%04X: error echoes the text: %q", c, err)
			}
		}
	}
}

// Plain Unicode is fine; an emoji ZWJ sequence is refused on purpose (U+200D
// is a format character, Claude Code refuses it), and the error says so.
func TestUserConfigUnicodeText(t *testing.T) {
	for _, s := range []string{"Größe ändern", "中文 设置", "日本語", "Tone 😀", "Ελληνικά", "עברית"} {
		js, _ := json.Marshal(s)
		in := `{"k": {"type": "string", "title": ` + string(js) + `, "description": ` + string(js) +
			`, "options": [` + string(js) + `], "default": ` + string(js) + `}}`
		if _, err := normalizeUserConfig(json.RawMessage(in)); err != nil {
			t.Errorf("%q refused: %v", s, err)
		}
	}
	family := "👨‍👩‍👧"
	js, _ := json.Marshal(family)
	_, err := normalizeUserConfig(json.RawMessage(ucOpt(`, "default": ` + string(js))))
	if err == nil || !strings.Contains(err.Error(), "(U+200D)") || !strings.Contains(err.Error(), "emoji sequences") {
		t.Errorf("ZWJ emoji sequence: err = %v, want a refusal that names the joiner", err)
	}
	// Leading/trailing whitespace of title and description is trimmed before
	// the check, as before; inside the text a line break is refused.
	if _, err := normalizeUserConfig(json.RawMessage(`{"k": {"type": "string", "title": "\nT\n", "description": "D"}}`)); err != nil {
		t.Errorf("trimmed title: %v", err)
	}
}

func TestDisplayNameRefusesUnsafeCharacters(t *testing.T) {
	m := pluginMeta{DisplayName: "My‮Tool", UserConfig: "{}"}
	err := validatePluginMeta(&m)
	if err == nil || !strings.Contains(err.Error(), "display name contains") || strings.Contains(err.Error(), "Tool") {
		t.Errorf("err = %v", err)
	}
	// A stored display name stays editable while it does not change.
	prev := pluginMeta{DisplayName: "My‮Tool", UserConfig: "{}"}
	m = prev
	m.Description = "new"
	if err := validatePluginMetaChange(&m, &prev); err != nil {
		t.Errorf("unchanged display name refused: %v", err)
	}
}

// The new rules apply only when the userConfig changes.
func TestValidatePluginMetaChangeUserConfigCompat(t *testing.T) {
	stored := `{"pick":{"type":"string","title":"P","description":"d","options":["a","b"]},"n":{"type":"string","title":"N","description":"d"}}`
	prev := pluginMeta{UserConfig: stored}
	// Resent unchanged, also in another spelling of the same JSON.
	for _, in := range []string{stored, strings.ReplaceAll(stored, ",", ", ")} {
		m := prev
		m.UserConfig = in
		if err := validatePluginMetaChange(&m, &prev); err != nil {
			t.Errorf("unchanged userConfig refused: %v", err)
		}
	}
	// Another option changes: the whole userConfig must pass, so the bad
	// option is reported.
	m := prev
	m.UserConfig = strings.Replace(stored, `"title":"N"`, `"title":"N2"`, 1)
	if err := validatePluginMetaChange(&m, &prev); err == nil || !strings.Contains(err.Error(), "userConfig.pick:") {
		t.Errorf("changed userConfig with a bad option: err = %v", err)
	}
	m = prev
	m.UserConfig = strings.Replace(stored, `"options":["a","b"]`, `"options":["a","b"],"default":"a"`, 1)
	if err := validatePluginMetaChange(&m, &prev); err != nil {
		t.Errorf("fixed userConfig refused: %v", err)
	}
	// A new plugin gets the new rules.
	if err := validatePluginMeta(&pluginMeta{UserConfig: stored}); err == nil {
		t.Error("new plugin with choices and no default accepted")
	}
}

func TestUserConfigRefs(t *testing.T) {
	got := userConfigRefs("https://x.example/${user_config.tenant}/${user_config._a1}/${user_config.tenant}/${user_config.bad-key}/${user_config.}/${user_config.1x}/$user_config.y")
	if strings.Join(got, ",") != "tenant,_a1" {
		t.Errorf("refs = %v", got)
	}
	long := strings.Repeat("k", 65)
	if got := userConfigRefs("${user_config." + long + "}"); len(got) != 1 || got[0] != long {
		t.Errorf("an over-long key should read as a reference: %v", got)
	}
}

func TestCheckUserConfigRefs(t *testing.T) {
	live := `{"tenant":{"type":"string","title":"T","description":"d"},"tok":{"type":"string","title":"T","description":"d","sensitive":true}}`
	if err := checkUserConfigRefs("url", []string{"tenant", "tok"}, live); err != nil {
		t.Errorf("declared (a sensitive one too): %v", err)
	}
	err := checkUserConfigRefs("url", []string{"tenant", "gone"}, live)
	want := "url references ${user_config.gone}, which the plugin's settings (userConfig) do not declare: add the setting first"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v", err)
	}
	// Keys compare exactly.
	if err := checkUserConfigRefs("url", []string{"Tenant"}, live); err == nil {
		t.Error("a key in another case was accepted")
	}
	err = checkPublishedUserConfigRefs("url", []string{"tenant"}, live, "{}")
	want = `url references ${user_config.tenant}: the setting "tenant" is saved but not published yet: approve the plugin's hooks first`
	if err == nil || err.Error() != want {
		t.Errorf("published err = %v", err)
	}
	if err := checkPublishedUserConfigRefs("url", []string{"gone"}, live, live); err == nil || !strings.Contains(err.Error(), "do not declare") {
		t.Errorf("missing from live: %v", err)
	}
}

func TestHooksJSONUserConfigRefs(t *testing.T) {
	cfg := `{"description": "${user_config.d}", "hooks": {"Stop": [{"matcher": "x", "hooks": [
		{"type": "command", "command": "run", "args": ["a", "${user_config.level}"]},
		{"type": "http", "url": "https://h.example/${user_config.tenant}", "headers": {"X-T": "${user_config.level} ${user_config.tok}"}}]}]}}`
	refs := hooksJSONUserConfigRefs(cfg)
	var got []string
	for _, r := range refs {
		got = append(got, r.Key+"@"+r.Path)
	}
	want := "d@description,level@hooks.Stop[0].hooks[0].args[1],tok@hooks.Stop[0].hooks[1].headers.X-T,tenant@hooks.Stop[0].hooks[1].url"
	if strings.Join(got, ",") != want {
		t.Errorf("refs =\n%s\nwant\n%s", strings.Join(got, ","), want)
	}
	live := `{"d":{"type":"string","title":"T","description":"d"},"level":{"type":"string","title":"T","description":"d"},"tenant":{"type":"string","title":"T","description":"d"}}`
	err := checkHooksJSONUserConfigRefs(cfg, live)
	if err == nil || err.Error() != "hooks.json (hooks.Stop[0].hooks[1].headers.X-T) references ${user_config.tok}, which the plugin's settings (userConfig) do not declare: add the setting first" {
		t.Errorf("err = %v", err)
	}
	if hooksJSONUserConfigRefs("not json") != nil {
		t.Error("refs in text that does not parse")
	}
}

func TestCheckRemovedUserConfigKeys(t *testing.T) {
	before := `{"tenant":{"type":"string","title":"T","description":"d"},"other":{"type":"string","title":"T","description":"d"}}`
	afterNoTenant := `{"other":{"type":"string","title":"T","description":"d"}}`
	servers := []MCPServer{{Name: "remote-api", URL: "https://x.example/${user_config.tenant}"}}
	uses := userConfigUsesOf(servers, nil)
	err := checkRemovedUserConfigKeys(before, afterNoTenant, uses)
	if err == nil || err.Error() != `setting "tenant" is still used by MCP server "remote-api" (url); change or delete that first` {
		t.Errorf("err = %v", err)
	}
	if err := checkRemovedUserConfigKeys(before, "{}", uses); err == nil {
		t.Error("clearing every option was accepted")
	}
	// Removing an unreferenced option is fine.
	if err := checkRemovedUserConfigKeys(before, `{"tenant":{"type":"string","title":"T","description":"d"}}`, uses); err != nil {
		t.Errorf("unreferenced removal: %v", err)
	}
	// A reference that was dangling before does not block a change.
	dangling := userConfigUsesOf([]MCPServer{{Name: "old", URL: "https://x.example/${user_config.gone}"}}, nil)
	if err := checkRemovedUserConfigKeys(before, afterNoTenant, dangling); err != nil {
		t.Errorf("dangling reference blocked: %v", err)
	}
	// The published url and both texts of hooks.json count.
	pub := "https://x.example/${user_config.tenant}"
	uses = userConfigUsesOf([]MCPServer{{Name: "remote-api", URL: "https://x.example/", ApprovedURL: &pub}}, nil)
	if err := checkRemovedUserConfigKeys(before, afterNoTenant, uses); err == nil || !strings.Contains(err.Error(), "(published url)") {
		t.Errorf("published url: %v", err)
	}
	hooksRef := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "run", "args": ["${user_config.tenant}"]}]}]}}`
	plain := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "run"}]}]}}`
	uses = userConfigUsesOf(nil, []HookFile{{Path: hooksConfigPath, Content: strp(plain), approved: strp(hooksRef)}})
	if err := checkRemovedUserConfigKeys(before, afterNoTenant, uses); err == nil || !strings.Contains(err.Error(), "the published hooks/hooks.json") {
		t.Errorf("approved hooks.json: %v", err)
	}
	uses = userConfigUsesOf(nil, []HookFile{{Path: hooksConfigPath, Content: strp(hooksRef)}})
	if err := checkRemovedUserConfigKeys(before, afterNoTenant, uses); err == nil ||
		err.Error() != `setting "tenant" is still used by hooks/hooks.json (hooks.Stop[0].hooks[0].args[0]); change or delete that first` {
		t.Errorf("live hooks.json: %v", err)
	}
}

// A reference may sit in the url path; Go's URL parser refuses it in the
// host, so validateMCPServerURL does as well (unchanged behaviour).
func TestMCPServerURLWithUserConfigRef(t *testing.T) {
	if err := validateMCPServerURL("https://api.example.com/${user_config.tenant}/mcp"); err != nil {
		t.Errorf("reference in the path: %v", err)
	}
	if err := validateMCPServerURL("https://${user_config.tenant}.example.com/mcp"); err == nil {
		t.Error("a reference in the host was accepted; this test documents that it is refused")
	}
}
