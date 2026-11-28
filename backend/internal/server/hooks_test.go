package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func strp(s string) *string { return &s }

func TestValidateHooksJSON(t *testing.T) {
	ok := []string{
		`{"hooks": {}}`,
		`{"description": "x", "hooks": {"SessionStart": [{"matcher": "startup", "hooks": [{"type": "command", "command": "node x.js", "timeout": 15, "statusMessage": "hi"}]}]}}`,
		`{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "prompt", "prompt": "check it"}]}]}}`,
		`{"hooks": {"Stop": [{"hooks": [{"type": "agent", "prompt": "verify"}]}]}}`,
		`{"hooks": {"PostToolUse": [{"matcher": "Edit", "hooks": [{"type": "http", "url": "https://hooks.example.com/x"}]}]}}`,
		`{"hooks": {"PostToolUse": [{"hooks": [{"type": "http", "url": "http://localhost:8080/x"}]}]}}`,
		`{"hooks": {"PostToolUse": [{"hooks": [{"type": "mcp_tool", "server": "lint", "tool": "check"}]}]}}`,
		`{"hooks": {}, "modules": ["./band/register.tsx"]}`,
		`{"description": "a mod", "modules": ["./register.js"]}`,
		`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "node", "args": ["x.js", "${user_config.level}"]}]}]}}`,
		`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "echo $CLAUDE_PLUGIN_OPTION_LEVEL"}]}]}}`,
	}
	for _, c := range ok {
		if err := validateHooksJSON(c); err != nil {
			t.Errorf("validateHooksJSON(%s) = %v, want nil", c, err)
		}
	}
	bad := map[string]string{
		`[]`:                                   "not a JSON object",
		`{"hooks": {}} {}`:                     "data after",
		`{"hooks": {}, "other": 1}`:            "unknown top-level key",
		`{"hooks": {}, "modules": []}`:         "exactly one path",
		`{"modules": ["./a.js", "./b.js"]}`:    "exactly one path",
		`{"modules": "./a.js"}`:                "must be a list",
		`{"modules": ["a.js"]}`:                `must start with "./"`,
		`{"modules": ["./../x.js"]}`:           "invalid path segment",
		`{"modules": ["./x.sh"]}`:              "must be a .js",
		`{"modules": ["./hooks.json"]}`:        "hooks.json itself",
		`{}`:                                   `needs a "hooks" object`,
		`{"hooks": []}`:                        "must map event names",
		`{"hooks": {"bad-event": []}}`:         "not a hook event name",
		`{"hooks": {"Stop": [{"hooks": []}]}}`: "has no hooks",
		`{"hooks": {"Stop": [{"matcher": "x", "hooks": [], "extra": 1}]}}`:                      "must be",
		`{"hooks": {"Stop": [{"hooks": [{"command": "x"}]}]}}`:                                  `"type" is required`,
		`{"hooks": {"Stop": [{"hooks": [{"type": "shell", "command": "x"}]}]}}`:                 "unknown type",
		`{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": " "}]}]}}`:               "non-empty",
		`{"hooks": {"Stop": [{"hooks": [{"type": "http", "url": "http://evil.example/"}]}]}}`:   "https",
		`{"hooks": {"Stop": [{"hooks": [{"type": "http", "url": "https://u:p@x.example/"}]}]}}`: "credentials",
		`{"description": 3, "hooks": {}}`:                                                       "description",
		`{"hooks": {"Stop": [{"hooks": [{"type": "mcp_tool", "server": "lint"}]}]}}`:            `non-empty "tool"`,
	}
	for c, want := range bad {
		err := validateHooksJSON(c)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("validateHooksJSON(%s) = %v, want error containing %q", c, err, want)
		}
	}
}

func TestValidateHookFileContent(t *testing.T) {
	if err := validateHookFileContent("run.sh", "#!/bin/sh\necho hi\n"); err != nil {
		t.Errorf("script: %v", err)
	}
	if err := validateHookFileContent("bin", "a\x00b"); err == nil {
		t.Error("NUL byte accepted")
	}
	if err := validateHookFileContent("bin", string([]byte{0xff, 0xfe})); err == nil {
		t.Error("invalid UTF-8 accepted")
	}
	if err := validateHookFileContent("big.js", strings.Repeat("a", maxHookFileBytes+1)); err == nil {
		t.Error("oversize file accepted")
	}
	if err := validateHookFileContent(hooksConfigPath, "{"); err == nil {
		t.Error("broken hooks.json accepted")
	}
	// Only the root hooks.json is the config; a nested one is a plain file.
	if err := validateHookFileContent("copilot/hooks.json", "{"); err != nil {
		t.Errorf("nested hooks.json validated as config: %v", err)
	}
}

func TestValidateHookFilePath(t *testing.T) {
	for _, p := range []string{"hooks.json", "run.sh", "band/board.ts", "a/b/c/d/e/f.js"} {
		if got, err := validateHookFilePath(p); err != nil || got != p {
			t.Errorf("validateHookFilePath(%q) = %q, %v", p, got, err)
		}
	}
	for _, p := range []string{"", "/etc/x", "../x", "a/../b", "a//b", "./a", "a b", "a/b/c/d/e/f/g", "ü.js"} {
		if _, err := validateHookFilePath(p); err == nil {
			t.Errorf("validateHookFilePath(%q) accepted", p)
		}
	}
}

func TestHookStatusAndDigest(t *testing.T) {
	cases := []struct {
		live, approved *string
		want           string
	}{
		{strp("a"), nil, hookFileStatusAdded},
		{strp("a"), strp("a"), hookFileStatusApproved},
		{strp("a"), strp("b"), hookFileStatusChanged},
		{nil, strp("b"), hookFileStatusDeleted},
	}
	for _, c := range cases {
		if got := hookStatus(c.live, c.approved); got != c.want {
			t.Errorf("hookStatus = %q, want %q", got, c.want)
		}
	}

	a := []HookFile{{Path: "b.js", Content: strp("x")}, {Path: "a.js", Content: strp("y")}}
	b := []HookFile{{Path: "a.js", Content: strp("y")}, {Path: "b.js", Content: strp("x")}}
	if hooksDigest(a) != hooksDigest(b) {
		t.Error("digest depends on file order")
	}
	changed := []HookFile{{Path: "a.js", Content: strp("y")}, {Path: "b.js", Content: strp("x2")}}
	deleted := []HookFile{{Path: "a.js", Content: strp("y")}, {Path: "b.js"}}
	empty := []HookFile{{Path: "a.js", Content: strp("y")}, {Path: "b.js", Content: strp("")}}
	seen := map[string]bool{hooksDigest(a): true}
	for _, other := range [][]HookFile{changed, deleted, empty} {
		d := hooksDigest(other)
		if seen[d] {
			t.Errorf("digest collision for %+v", other)
		}
		seen[d] = true
	}
	// Moving bytes between path and content must not collide.
	if hooksDigest([]HookFile{{Path: "ab", Content: strp("c")}}) == hooksDigest([]HookFile{{Path: "a", Content: strp("bc")}}) {
		t.Error("digest ambiguous between path and content")
	}
}

func TestBuildPluginHooksStatus(t *testing.T) {
	if h := buildPluginHooks(nil, noUC); h.Status != hooksStatusNone || h.Published {
		t.Errorf("empty: %+v", h)
	}
	ok := HookFile{Path: "a", Content: strp("x"), approved: strp("x"), Status: hookFileStatusApproved}
	if h := buildPluginHooks([]HookFile{ok}, noUC); h.Status != hooksStatusApproved || !h.Published {
		t.Errorf("approved: %+v", h)
	}
	added := HookFile{Path: "b", Content: strp("x"), Status: hookFileStatusAdded}
	if h := buildPluginHooks([]HookFile{ok, added}, noUC); h.Status != hooksStatusPending {
		t.Errorf("pending: %+v", h)
	}
	if h := buildPluginHooks([]HookFile{added}, noUC); h.Published {
		t.Errorf("never approved counts as published: %+v", h)
	}
}

func TestWriteHooksToWorkTree(t *testing.T) {
	dir := t.TempDir()
	files := []HookFile{
		{Path: "hooks.json", Content: strp(`{"hooks": {}}`), approved: strp(`{"hooks": {}}`)},
		{Path: "run.sh", Content: strp("#!/bin/sh\necho new\n"), approved: strp("#!/bin/sh\necho old\n")},
		{Path: "lib/x.js", Content: strp("module.exports = 1\n"), approved: strp("module.exports = 1\n")},
		{Path: "pending.js", Content: strp("evil()\n")},
		{Path: "gone.js", approved: strp("still published\n")},
	}
	if err := writeHooksToWorkTree(dir, files); err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(dir, "hooks", p))
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}
	if got := read("run.sh"); got != "#!/bin/sh\necho old\n" {
		t.Errorf("run.sh rendered the live text: %q", got)
	}
	if got := read("gone.js"); got != "still published\n" {
		t.Errorf("deleted-but-published file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks", "pending.js")); !os.IsNotExist(err) {
		t.Error("never approved file was rendered")
	}
	st, _ := os.Stat(filepath.Join(dir, "hooks", "run.sh"))
	if st.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode = %v, want 0755", st.Mode().Perm())
	}
	st, _ = os.Stat(filepath.Join(dir, "hooks", "lib", "x.js"))
	if st.Mode().Perm() != 0o644 {
		t.Errorf("x.js mode = %v, want 0644", st.Mode().Perm())
	}

	// A stored path that slipped past validation is refused, not written.
	bad := []HookFile{{Path: "../escape", approved: strp("x")}}
	if err := writeHooksToWorkTree(t.TempDir(), bad); err == nil {
		t.Error("invalid stored path rendered")
	}
}

func TestMissingHookModules(t *testing.T) {
	cfg := `{"hooks": {}, "modules": ["./band/register.tsx"]}`
	files := []HookFile{{Path: "hooks.json", Content: strp(cfg)}}
	if got := missingHookModules(files); len(got) != 1 || got[0] != "band/register.tsx" {
		t.Fatalf("missing = %v, want [band/register.tsx]", got)
	}
	files = append(files, HookFile{Path: "band/register.tsx", Content: strp("export const register = () => {}")})
	if got := missingHookModules(files); len(got) != 0 {
		t.Fatalf("missing = %v, want none", got)
	}
	// A module that is only left as a deleted file is missing.
	files[1].Content = nil
	if got := missingHookModules(files); len(got) != 1 {
		t.Fatalf("deleted module: missing = %v, want one", got)
	}
	h := buildPluginHooks(files, noUC)
	if len(h.Modules) != 1 || len(h.MissingModules) != 1 {
		t.Errorf("summary modules=%v missing=%v", h.Modules, h.MissingModules)
	}
}

// The ${user_config} rule is for new writes only: approved text from before
// the rule must still render, or the plugin could never publish again.
func TestShellUserConfigOnlyOnWrite(t *testing.T) {
	cfg := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "run ${user_config.x}"}]}]}}`
	if err := validateHookFileContent("hooks.json", cfg); err != nil {
		t.Errorf("stored text refused: %v", err)
	}
	if err := validateNewHookFileContent("hooks.json", cfg); err == nil || !strings.Contains(err.Error(), "CLAUDE_PLUGIN_OPTION") {
		t.Errorf("new write: %v, want the ${user_config} error", err)
	}
	exec := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "run", "args": ["${user_config.x}"]}]}]}}`
	if err := validateNewHookFileContent("hooks.json", exec); err != nil {
		t.Errorf("exec form refused: %v", err)
	}
	if err := validateNewHookFileContent("run.sh", "echo ${user_config.x}"); err != nil {
		t.Errorf("a script is not hooks.json: %v", err)
	}
}

// noUC is a plugin without userConfig options that never had hooks approved.
var noUC = hooksUserConfig{Live: "{}"}
