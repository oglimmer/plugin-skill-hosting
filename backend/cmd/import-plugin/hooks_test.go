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
	for _, want := range []string{`"modules"`, "logo.png is binary", "bin/stop"} {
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
