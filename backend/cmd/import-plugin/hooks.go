package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// The marketplace publishes hooks from one config, hooks/hooks.json, and the
// files next to it in hooks/. A source plugin may instead name its configs in
// plugin.json ("hooks": "./x.json", a list of paths, or an inline object).
// collectHooks merges all of them into one hooks.json, the way Claude Code
// would load them together, and drops the config files it merged.

type hookUpload struct {
	path    string // relative to hooks/
	content string
}

// hookConfig is the part of a hooks config the marketplace keeps.
type hookConfig struct {
	Description string                       `json:"description,omitempty"`
	Hooks       map[string][]json.RawMessage `json:"hooks"`
	// Modules is the mod module ("./path", relative to hooks/hooks.json).
	Modules []string `json:"modules,omitempty"`
}

func importHooks(baseURL, token string, m *pluginManifest, pluginDir string) error {
	uploads, warnings, err := collectHooks(m, pluginDir)
	if err != nil {
		return fmt.Errorf("hooks: %w", err)
	}
	for _, w := range warnings {
		fmt.Printf("Warning: %s\n", w)
	}
	if len(uploads) == 0 {
		fmt.Println("No hooks found.")
		return nil
	}
	for _, u := range uploads {
		fmt.Printf("Uploading hook file %q...\n", "hooks/"+u.path)
		if err := putHookFile(baseURL, token, m.Name, u); err != nil {
			return fmt.Errorf("hook file %s: %w", u.path, err)
		}
	}
	fmt.Printf("Done. Uploaded %d hook file(s). They are NOT published yet: an admin must review and approve them on the plugin page (hooks tab).\n", len(uploads))
	return nil
}

func collectHooks(m *pluginManifest, pluginDir string) ([]hookUpload, []string, error) {
	hooksRoot := filepath.Join(pluginDir, "hooks")
	var warnings []string
	merged := hookConfig{Hooks: map[string][]json.RawMessage{}}
	sources := 0
	mergedFiles := map[string]bool{} // absolute paths of config files folded into hooks.json
	var rawDefault []byte            // hooks/hooks.json as written, when it is the only source
	rebased := false                 // a module path had to be rewritten

	// baseDir is the directory a config's module paths are relative to.
	addConfig := func(data []byte, from, baseDir string) error {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(data, &top); err != nil {
			return fmt.Errorf("%s is not a JSON object: %w", from, err)
		}
		for k := range top {
			if k != "hooks" && k != "description" && k != "modules" {
				warnings = append(warnings, fmt.Sprintf("%s: key %q is not supported by the marketplace and is dropped", from, k))
			}
		}
		var c hookConfig
		if err := json.Unmarshal(data, &c); err != nil {
			return fmt.Errorf("%s: %w", from, err)
		}
		if merged.Description == "" {
			merged.Description = c.Description
		}
		for _, mod := range c.Modules {
			// Rebase the module onto hooks/, where the merged hooks.json lives.
			abs := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(mod)))
			rel, err := filepath.Rel(hooksRoot, abs)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				warnings = append(warnings, fmt.Sprintf("%s: module %q is outside hooks/ and is dropped (only files under hooks/ are uploaded)", from, mod))
				continue
			}
			ref := "./" + filepath.ToSlash(rel)
			switch {
			case len(merged.Modules) == 0:
				merged.Modules = []string{ref}
			case merged.Modules[0] != ref:
				warnings = append(warnings, fmt.Sprintf("%s: a second module %q is dropped (Claude Code loads one module per plugin)", from, mod))
			}
			if ref != mod || baseDir != hooksRoot {
				rebased = true
			}
		}
		for ev, groups := range c.Hooks {
			merged.Hooks[ev] = append(merged.Hooks[ev], groups...)
		}
		sources++
		return nil
	}

	defaultPath := filepath.Join(hooksRoot, "hooks.json")
	if data, err := os.ReadFile(defaultPath); err == nil {
		if err := addConfig(data, "hooks/hooks.json", hooksRoot); err != nil {
			return nil, nil, err
		}
		rawDefault = data
		mergedFiles[defaultPath] = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	refs, inline, err := manifestHookRefs(m.Hooks)
	if err != nil {
		return nil, nil, err
	}
	if inline != nil {
		// An inline "hooks" object in plugin.json is the bare event map;
		// a hooks file wraps it in {"hooks": ...}. Accept both.
		var top map[string]json.RawMessage
		if json.Unmarshal(inline, &top) == nil {
			if _, wrapped := top["hooks"]; !wrapped {
				inline = []byte(`{"hooks": ` + string(inline) + `}`)
			}
		}
		if err := addConfig(inline, `plugin.json "hooks"`, pluginDir); err != nil {
			return nil, nil, err
		}
	}
	for _, ref := range refs {
		abs := filepath.Join(pluginDir, filepath.FromSlash(ref))
		if mergedFiles[abs] {
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, nil, fmt.Errorf("plugin.json names hooks file %q: %w", ref, err)
		}
		if err := addConfig(data, ref, filepath.Dir(abs)); err != nil {
			return nil, nil, err
		}
		mergedFiles[abs] = true
	}

	var uploads []hookUpload
	if sources > 0 && (len(merged.Hooks) > 0 || len(merged.Modules) > 0) {
		content := string(rawDefault)
		if sources > 1 || rawDefault == nil || len(warnings) > 0 || rebased {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err := enc.Encode(merged); err != nil {
				return nil, nil, err
			}
			content = buf.String()
		}
		uploads = append(uploads, hookUpload{path: "hooks.json", content: content})
		warnings = append(warnings, commandPathWarnings(merged)...)
		for _, mod := range merged.Modules {
			if _, err := os.Stat(filepath.Join(hooksRoot, filepath.FromSlash(strings.TrimPrefix(mod, "./")))); err != nil {
				warnings = append(warnings, fmt.Sprintf("module %s is not a file under hooks/: an admin cannot approve the hooks until it is uploaded", mod))
			}
		}
	}

	// Every other file under hooks/ ships too: the commands run them.
	err = filepath.WalkDir(hooksRoot, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && p == hooksRoot {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		if d.IsDir() || mergedFiles[p] {
			return nil
		}
		rel, err := filepath.Rel(hooksRoot, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			warnings = append(warnings, fmt.Sprintf("hooks/%s is binary and is skipped (hook files must be text)", rel))
			return nil
		}
		uploads = append(uploads, hookUpload{path: rel, content: string(data)})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(uploads, func(i, j int) bool {
		// hooks.json last, so the scripts it runs are in place when it lands.
		if (uploads[i].path == "hooks.json") != (uploads[j].path == "hooks.json") {
			return uploads[j].path == "hooks.json"
		}
		return uploads[i].path < uploads[j].path
	})
	return uploads, warnings, nil
}

// manifestHookRefs reads plugin.json's "hooks": a path, a list of paths, or
// an inline config object.
func manifestHookRefs(raw json.RawMessage) (refs []string, inline []byte, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, err
		}
		refs = []string{s}
	case '[':
		if err := json.Unmarshal(raw, &refs); err != nil {
			return nil, nil, fmt.Errorf(`plugin.json "hooks" must be a path, a list of paths or an object: %w`, err)
		}
	case '{':
		return nil, raw, nil
	default:
		return nil, nil, errors.New(`plugin.json "hooks" must be a path, a list of paths or an object`)
	}
	for i, r := range refs {
		refs[i] = strings.TrimPrefix(filepath.ToSlash(r), "./")
		if strings.HasPrefix(refs[i], "/") || strings.HasPrefix(refs[i], "../") {
			return nil, nil, fmt.Errorf(`plugin.json "hooks" path %q is outside the plugin`, r)
		}
	}
	return refs, nil, nil
}

// commandPathWarnings flags commands that use files outside hooks/: only the
// hooks/ folder is uploaded, so those files are missing on the marketplace.
func commandPathWarnings(c hookConfig) []string {
	var out []string
	for ev, groups := range c.Hooks {
		for _, g := range groups {
			var grp struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			}
			_ = json.Unmarshal(g, &grp)
			for _, h := range grp.Hooks {
				for _, marker := range []string{"${CLAUDE_PLUGIN_ROOT}/", "$CLAUDE_PLUGIN_ROOT/"} {
					idx := strings.Index(h.Command, marker)
					if idx >= 0 && !strings.HasPrefix(h.Command[idx+len(marker):], "hooks/") {
						out = append(out, fmt.Sprintf("%s hook runs %q: only files under hooks/ are uploaded", ev, h.Command))
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func putHookFile(baseURL, token, pluginName string, u hookUpload) error {
	segs := strings.Split(u.path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	body, _ := json.Marshal(map[string]string{"content": u.content})
	req, err := http.NewRequest(http.MethodPut,
		baseURL+"/api/plugins/"+url.PathEscape(pluginName)+"/hooks/files/"+strings.Join(segs, "/"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return doRequest(req)
}
