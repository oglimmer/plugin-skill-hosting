package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A plugin that names two configs in plugin.json (like ponytail) gets one
// merged hooks.json; the named configs are not uploaded again, binaries are
// skipped, and hooks.json comes last.
func TestCollectHooksMergesManifestConfigs(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"hooks/a.json":   `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "node \"${CLAUDE_PLUGIN_ROOT}/hooks/start.js\""}]}]}}`,
		"hooks/b.json":   `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "x"}]}], "Stop": [{"hooks": [{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/bin/stop"}]}]}, "modules": ["./m.tsx"]}`,
		"hooks/start.js": "console.log(1)\n",
		"hooks/lib/x.js": "module.exports = 1\n",
		"hooks/logo.png": "\x89PNG\x00\x00",
	})
	m := &pluginManifest{Name: "p", Hooks: json.RawMessage(`["./hooks/a.json", "./hooks/b.json"]`)}
	uploads, warnings, err := collectHooks(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, u := range uploads {
		paths = append(paths, u.path)
	}
	if got := strings.Join(paths, ","); got != "lib/x.js,start.js,hooks.json" {
		t.Fatalf("uploads = %s", got)
	}
	var cfg hookConfig
	if err := json.Unmarshal([]byte(uploads[2].content), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Hooks["SessionStart"]) != 2 || len(cfg.Hooks["Stop"]) != 1 {
		t.Errorf("merged hooks = %v", cfg.Hooks)
	}
	all := strings.Join(warnings, "\n")
	for _, want := range []string{"module ./m.tsx is not a file", "logo.png is binary", "bin/stop"} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings miss %q:\n%s", want, all)
		}
	}
}

// A plain hooks/hooks.json is uploaded as written.
func TestCollectHooksKeepsDefaultConfig(t *testing.T) {
	dir := t.TempDir()
	raw := "{\n  \"hooks\": {}\n}\n"
	writeFiles(t, dir, map[string]string{"hooks/hooks.json": raw, "hooks/run.sh": "#!/bin/sh\n"})
	uploads, warnings, err := collectHooks(&pluginManifest{Name: "p"}, dir)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("err=%v warnings=%v", err, warnings)
	}
	// An empty "hooks" map is not worth uploading; only the script ships.
	if len(uploads) != 1 || uploads[0].path != "run.sh" {
		t.Fatalf("uploads = %+v", uploads)
	}

	writeFiles(t, dir, map[string]string{"hooks/hooks.json": `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "x"}]}]}}`})
	uploads, _, _ = collectHooks(&pluginManifest{Name: "p"}, dir)
	if uploads[len(uploads)-1].path != "hooks.json" || !strings.Contains(uploads[len(uploads)-1].content, `"Stop"`) {
		t.Fatalf("uploads = %+v", uploads)
	}
}

func TestCollectHooksNone(t *testing.T) {
	uploads, warnings, err := collectHooks(&pluginManifest{Name: "p"}, t.TempDir())
	if err != nil || len(uploads) != 0 || len(warnings) != 0 {
		t.Fatalf("uploads=%v warnings=%v err=%v", uploads, warnings, err)
	}
}

func TestManifestHookRefsRejectsEscape(t *testing.T) {
	if _, _, err := manifestHookRefs(json.RawMessage(`"../x.json"`)); err == nil {
		t.Error("path outside the plugin accepted")
	}
}

// ponytail names its mod in a second config next to the default one; the
// module survives the merge, rebased onto hooks/, and plugin.json's
// userConfig and author URL reach the create request.
func TestCollectHooksKeepsModule(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"hooks/claude-hooks.json": `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "node x.js"}]}]}}`,
		"hooks/claude-band.json":  `{"hooks": {}, "modules": ["./band/register.tsx"]}`,
		"hooks/band/register.tsx": "export const register = () => {}\n",
		"config/mod.json":         `{"modules": ["../hooks/band/register.tsx"]}`,
		"config/outside.json":     `{"modules": ["./m.ts"]}`,
	})
	m := &pluginManifest{Name: "p", Hooks: json.RawMessage(`["./hooks/claude-hooks.json", "./hooks/claude-band.json", "./config/mod.json", "./config/outside.json"]`)}
	uploads, warnings, err := collectHooks(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	var cfg hookConfig
	for _, u := range uploads {
		if u.path == "hooks.json" {
			if err := json.Unmarshal([]byte(u.content), &cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(cfg.Modules) != 1 || cfg.Modules[0] != "./band/register.tsx" {
		t.Errorf("modules = %v, want [./band/register.tsx]", cfg.Modules)
	}
	if len(cfg.Hooks["SessionStart"]) != 1 {
		t.Errorf("hooks = %v", cfg.Hooks)
	}
	all := strings.Join(warnings, "\n")
	if !strings.Contains(all, "outside hooks/") {
		t.Errorf("warnings miss the outside module:\n%s", all)
	}
	if strings.Contains(all, "second module") {
		t.Errorf("the same module named twice is not a second module:\n%s", all)
	}
}

func TestCollectHooksInlineBareEventMap(t *testing.T) {
	dir := t.TempDir()
	m := &pluginManifest{Name: "p", Hooks: json.RawMessage(`{"Stop": [{"hooks": [{"type": "command", "command": "x"}]}]}`)}
	uploads, warnings, err := collectHooks(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(uploads) != 1 || !strings.Contains(uploads[0].content, `"Stop"`) {
		t.Fatalf("uploads = %+v, warnings = %v", uploads, warnings)
	}
}

func TestUnsupportedWarnings(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".claude-plugin/plugin.json": `{"name": "p", "outputStyles": "./styles", "lspServers": {}}`,
		"agents/a.md":                "---\nname: a\n---\n",
		".mcp.json":                  `{"mcpServers": {}}`,
	})
	m, err := readManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(unsupportedWarnings(m, dir), "\n")
	for _, want := range []string{`"outputStyles"`, `"lspServers"`, "agents/", ".mcp.json"} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings miss %q:\n%s", want, all)
		}
	}
}

// A part named in plugin.json and present at its default place is warned
// about once, not twice.
func TestUnsupportedWarningsOncePerPart(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".claude-plugin/plugin.json": `{"name": "p", "mcpServers": "./.mcp.json", "outputStyles": "./output-styles", "lspServers": "./.lsp.json"}`,
		".mcp.json":                  `{"mcpServers": {}}`,
		"output-styles/s.md":         "x",
		".lsp.json":                  `{}`,
	})
	m, err := readManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if w := unsupportedWarnings(m, dir); len(w) != 3 {
		t.Errorf("want 3 warnings (one per part), got %d:\n%s", len(w), strings.Join(w, "\n"))
	}
}
