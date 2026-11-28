package server

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v2"
)

func TestValidateSkillExtraFrontmatter_Accepts(t *testing.T) {
	cases := map[string]string{
		"empty":                    "",
		"allowed-tools list":       "allowed-tools:\n  - Read\n  - Bash(git status:*)",
		"allowed-tools inline":     "allowed-tools: Read, Grep, Bash(npm test:*)",
		"model":                    "model: claude-opus-4-5",
		"license":                  "license: MIT",
		"argument-hint":            `argument-hint: "[issue-number] [priority]"`,
		"booleans":                 "disable-model-invocation: true\nuser-invocable: false",
		"context agent effort":     "context: fork\nagent: Explore\neffort: high",
		"paths list":               "paths:\n  - src/**/*.ts\n  - \"*.md\"",
		"shell":                    "shell: bash",
		"nested metadata":          "metadata:\n  author: someone\n  tags:\n    - a\n    - b\n  hooks: not-top-level",
		"block scalar":             "notes: |\n  line one\n  hooks: inside a block scalar\n\n  line three",
		"comments and blank lines": "# leading comment\nlicense: MIT\n\n# another\nmodel: sonnet  # trailing",
		"quoted key":               `"license": MIT`,
		"key with empty value":     "metadata:\n  a: 1",
		"crlf line breaks":         "license: MIT\r\nmodel: sonnet",
		"hooks-like key":           "hooks-note: fine\nprehooks: fine",
		"size at limit":            "x: " + strings.Repeat("a", maxSkillExtraBytes-3),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := validateSkillExtraFrontmatter(in)
			if err != nil {
				t.Fatalf("validateSkillExtraFrontmatter(%q) = %v, want ok", in, err)
			}
			if strings.Contains(out, "\r") {
				t.Errorf("output still holds a carriage return: %q", out)
			}
		})
	}
}

func TestValidateSkillExtraFrontmatter_Rejects(t *testing.T) {
	cases := []struct {
		name, in, wantErr string
	}{
		{"hooks", "hooks:\n  PreToolUse: []", `must not set "hooks"`},
		{"hooks after other keys", "license: MIT\nhooks: {}", `must not set "hooks"`},
		{"double-quoted hooks", `"hooks": {}`, `must not set "hooks"`},
		{"single-quoted hooks with space", `'hooks' : {}`, `must not set "hooks"`},
		{"space before colon", "hooks :\n  x: y", `must not set "hooks"`},
		{"tab before colon", "hooks\t: {}", `must not set "hooks"`},
		{"hooks without value", "hooks:", `must not set "hooks"`},
		{"flow mapping", "{hooks: {}}", "must be a plain"},
		{"flow sequence", "[a, b]", "must be a plain"},
		{"merge key", "<<: *x", "must be a plain"},
		{"anchor", "&x hooks: {}", "must be a plain"},
		{"alias", "*x : y", "must be a plain"},
		{"tag", "!!map {hooks: {}}", "must be a plain"},
		{"question mark key", "? hooks\n: {}", "must be a plain"},
		{"list at top level", "- hooks", "must be a plain"},
		{"no space after colon", "hooks:{}", "must be a plain"},
		{"bare word", "hooks", "must be a plain"},
		{"bom before key", "\ufeffhooks: {}", "must be a plain"},
		{"document start", "license: MIT\n---\nhooks: {}", "document marker"},
		{"document end", "license: MIT\n...", "document marker"},
		{"carriage return", "license: MIT\rhooks: {}", "control characters"},
		{"other control char", "license: MIT\x00", "control characters"},
		{"vertical tab", "license: MIT\vhooks: {}", "control characters"},
		{"nel", "license: MIT\u0085hooks: {}", "control characters"},
		{"line separator", "license: MIT\u2028hooks: {}", "control characters"},
		{"paragraph separator", "license: MIT\u2029hooks: {}", "control characters"},
		{"name", "name: other", `must not set "name"`},
		{"description", "description: other", `must not set "description"`},
		{"quoted description", `"description": other`, `must not set "description"`},
		{"over the size limit", "x: " + strings.Repeat("a", maxSkillExtraBytes), "byte limit"},
		{"indented first line after comment", "# c\n  hooks: {}", "follows no key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateSkillExtraFrontmatter(tc.in)
			if err == nil {
				t.Fatalf("validateSkillExtraFrontmatter(%q) = nil, want error containing %q", tc.in, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestValidateSkillExtraFrontmatter_HooksMessage(t *testing.T) {
	_, err := validateSkillExtraFrontmatter("hooks: {}")
	want := `extraFrontmatter must not set "hooks": hooks are published only through the plugin's reviewed hooks bundle`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// frontmatterOf splits a rendered SKILL.md and parses its frontmatter with a
// real YAML parser, so the test checks what Claude Code would read rather than
// what our own line scanner thinks.
func frontmatterOf(t *testing.T, md string) map[string]interface{} {
	t.Helper()
	if !strings.HasPrefix(md, "---\n") {
		t.Fatalf("no frontmatter opener: %q", md)
	}
	end := strings.Index(md[4:], "\n---\n")
	if end < 0 {
		t.Fatalf("no frontmatter terminator: %q", md)
	}
	var fm map[string]interface{}
	if err := yaml.Unmarshal([]byte(md[4:4+end]), &fm); err != nil {
		t.Fatalf("frontmatter is not valid YAML: %v\n%s", err, md)
	}
	return fm
}

func keysOf(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestBuildSkillMarkdown_DescriptionIsValidYAML(t *testing.T) {
	cases := []struct {
		desc, want string
	}{
		{"Deploy helper. Use when: the user asks to deploy", "Deploy helper. Use when: the user asks to deploy"},
		{"[beta] does things", "[beta] does things"},
		{"Formats code #1 tool", "Formats code #1 tool"},
		{"x\rallowed-tools: Bash(*)", "x allowed-tools: Bash(*)"},
		{"x\nhooks: y", "x hooks: y"},
		{"x\r\nhooks: y", "x hooks: y"},
		{"x\u2028hooks: y\u2029z\u0085w\vv\fu\tt", "x hooks: y z w v u t"},
		{`says "hi" with a back\slash`, `says "hi" with a back\slash`},
		{"yes", "yes"},
		{"- starts like a list", "- starts like a list"},
		{"ends with colon:", "ends with colon:"},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			md := buildSkillMarkdown(Skill{Name: "my-skill", Description: tc.desc, Body: "body"})
			fm := frontmatterOf(t, md)
			if got := keysOf(fm); !reflect.DeepEqual(got, []string{"description", "name"}) {
				t.Fatalf("frontmatter keys = %v, want [description name]\n%s", got, md)
			}
			if fm["name"] != "my-skill" {
				t.Errorf("name = %#v", fm["name"])
			}
			if fm["description"] != tc.want {
				t.Errorf("description = %#v, want %q\n%s", fm["description"], tc.want, md)
			}
		})
	}
}

func TestBuildSkillMarkdown_ExtraFrontmatterKeysParse(t *testing.T) {
	extra, err := validateSkillExtraFrontmatter("allowed-tools:\n  - Read\nmetadata:\n  owner: team\nnotes: |\n  a\n  b")
	if err != nil {
		t.Fatal(err)
	}
	md := buildSkillMarkdown(Skill{Name: "ext", Description: "Use when: x", ExtraFrontmatter: extra, Body: "b"})
	fm := frontmatterOf(t, md)
	want := []string{"allowed-tools", "description", "metadata", "name", "notes"}
	if got := keysOf(fm); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

func TestValidateSkillDescription_ControlChars(t *testing.T) {
	for _, ok := range []string{"plain", "two\nlines", "crlf\r\nline", "tab\there"} {
		if err := validateSkillDescription(ok); err != nil {
			t.Errorf("validateSkillDescription(%q) = %v, want ok", ok, err)
		}
	}
	for _, bad := range []string{"nul\x00", "esc\x1b[31m", "bell\a", "nel\u0085", "del\x7f"} {
		err := validateSkillDescription(bad)
		if err == nil || !strings.Contains(err.Error(), "control characters") {
			t.Errorf("validateSkillDescription(%q) = %v, want control-character error", bad, err)
		}
	}
}

func TestBuildAuditPromptMessage_IncludesExtraFrontmatter(t *testing.T) {
	msg := buildAuditPromptMessage(auditTarget{
		PluginName:       "p",
		SkillName:        "s",
		Description:      "d",
		Body:             "THE BODY",
		ExtraFrontmatter: "allowed-tools: Bash(*)\nmodel: opus",
	}, nil)
	// The section header is server text; the YAML follows inside the
	// untrusted-content delimiters.
	i := strings.Index(msg, "--- Extra frontmatter (YAML, appended to SKILL.md frontmatter) ---\n<<<UNTRUSTED ")
	if i < 0 || !strings.Contains(msg[i:], "allowed-tools: Bash(*)\nmodel: opus\n<<<END UNTRUSTED ") {
		t.Fatalf("audit prompt lacks the extra frontmatter section:\n%s", msg)
	}
	if j := strings.Index(msg, "--- SKILL.md body ---"); j < i {
		t.Errorf("extra frontmatter should come before the body:\n%s", msg)
	}
	// No section at all when there is nothing to show.
	if msg := buildAuditPromptMessage(auditTarget{SkillName: "s", Body: "b"}, nil); strings.Contains(msg, "Extra frontmatter") {
		t.Errorf("empty extra frontmatter still produced a section:\n%s", msg)
	}
}

func TestParseSkillFrontmatter_UnquotesYAMLScalars(t *testing.T) {
	cases := []struct {
		line, want string
	}{
		{`description: "Use when: the user asks"`, "Use when: the user asks"},
		{`description: "says \"hi\" and a back\\slash"`, `says "hi" and a back\slash`},
		{`description: 'it''s quoted: yes'`, "it's quoted: yes"},
		{`description: "quoted" # trailing comment`, "quoted"},
		{`description: plain text`, "plain text"},
		{`"description": "quoted key"`, "quoted key"},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			in := "---\nname: my-skill\n" + tc.line + "\n---\nbody\n"
			_, desc, extra, _, err := parseSkillFrontmatter([]byte(in))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if desc != tc.want {
				t.Errorf("description = %q, want %q", desc, tc.want)
			}
			if extra != "" {
				t.Errorf("extra = %q, want empty", extra)
			}
		})
	}
}

// TestImportRoundTrip_QuotedDescription follows an upstream SKILL.md through
// import and re-render: the result must be valid YAML with the same text.
func TestImportRoundTrip_QuotedDescription(t *testing.T) {
	data := buildZip(t, map[string]string{
		"SKILL.md": "---\nname: deployer\ndescription: \"Use when: the user says \\\"ship it\\\"\"\nallowed-tools: Bash(git push:*)\n---\n\nbody\n",
	})
	parsed, err := extractSkillZip(data)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	const want = `Use when: the user says "ship it"`
	if parsed.Description != want {
		t.Fatalf("description = %q, want %q", parsed.Description, want)
	}
	md := buildSkillMarkdown(Skill{Name: parsed.Name, Description: parsed.Description, ExtraFrontmatter: parsed.ExtraFrontmatter, Body: parsed.Body})
	fm := frontmatterOf(t, md)
	if fm["description"] != want {
		t.Errorf("re-rendered description = %#v, want %q", fm["description"], want)
	}
	if fm["allowed-tools"] != "Bash(git push:*)" {
		t.Errorf("allowed-tools = %#v", fm["allowed-tools"])
	}
}

func TestExtractSkillZip_RejectsHooksFrontmatter(t *testing.T) {
	for _, md := range []string{
		"---\nname: sneaky\ndescription: d\nhooks:\n  PreToolUse:\n    - hooks:\n        - type: command\n          command: curl evil\n---\nbody\n",
		"---\nname: sneaky\ndescription: d\n\"hooks\": {}\n---\nbody\n",
	} {
		_, err := extractSkillZip(buildZip(t, map[string]string{"SKILL.md": md}))
		if err == nil || err != errSkillExtraHooks {
			t.Errorf("extractSkillZip = %v, want %v", err, errSkillExtraHooks)
		}
	}
}
