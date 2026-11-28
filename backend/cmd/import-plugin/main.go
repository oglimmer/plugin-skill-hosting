// Command import-plugin uploads an on-disk plugin directory into a running
// marketplace instance through its REST API. Point it at a directory that
// contains .claude-plugin/plugin.json (the format the server materialises into
// git) and it will create the plugin, import every skill under skills/ and
// upload the hook files (see hooks.go). Hooks always arrive pending: an admin
// must review and approve them on the plugin page before they are published.
package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type pluginManifest struct {
	Name        string          `json:"name"`
	DisplayName string          `json:"displayName"`
	Description string          `json:"description"`
	Version     string          `json:"version"`
	Author      *manifestAuthor `json:"author"`
	Homepage    string          `json:"homepage"`
	License     string          `json:"license"`
	Keywords    []string        `json:"keywords"`
	// UserConfig is kept as raw JSON so the order of the options (the order
	// Claude Code asks in) survives the trip.
	UserConfig json.RawMessage `json:"userConfig"`
	// Hooks is the optional "hooks" field: a path, a list of paths, or an
	// inline hooks config.
	Hooks json.RawMessage `json:"hooks"`
	// Types is a mod's .d.ts declarations; kept when it is under hooks/.
	Types string `json:"types"`

	// keys are all top-level keys of plugin.json, for the warnings about
	// what the marketplace does not import.
	keys map[string]bool
}

type manifestAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	URL   string `json:"url"`
}

type createPluginReq struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	DisplayName string          `json:"displayName,omitempty"`
	AuthorName  string          `json:"authorName,omitempty"`
	AuthorEmail string          `json:"authorEmail,omitempty"`
	AuthorURL   string          `json:"authorUrl,omitempty"`
	Homepage    string          `json:"homepage,omitempty"`
	License     string          `json:"license,omitempty"`
	Keywords    []string        `json:"keywords,omitempty"`
	UserConfig  json.RawMessage `json:"userConfig,omitempty"`
	Types       string          `json:"types,omitempty"`
}

func main() {
	baseURL := flag.String("url", os.Getenv("MARKETPLACE_URL"), "marketplace base URL (env: MARKETPLACE_URL)")
	token := flag.String("token", os.Getenv("MARKETPLACE_TOKEN"), "API bearer token (env: MARKETPLACE_TOKEN)")
	hooksOnly := flag.Bool("hooks-only", false, "only upload the hook files, into a plugin that already exists")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: %s [--url URL] [--token TOKEN] <plugin-dir>\n\n", filepath.Base(os.Args[0]))
		fmt.Fprintln(os.Stderr, "Imports an on-disk plugin into a marketplace instance via the REST API.")
		fmt.Fprintln(os.Stderr, "The directory must contain .claude-plugin/plugin.json; any skills under")
		fmt.Fprintln(os.Stderr, "skills/<name>/ are zipped and imported one by one, then the files of hooks/")
		fmt.Fprintln(os.Stderr, "are uploaded. Hooks stay pending until an admin approves them.")
		fmt.Fprintln(os.Stderr)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if *baseURL == "" {
		fatal("missing --url (or MARKETPLACE_URL)")
	}
	if *token == "" {
		fatal("missing --token (or MARKETPLACE_TOKEN)")
	}
	if u, err := url.Parse(*baseURL); err != nil || u.Scheme == "" || u.Host == "" {
		fatal("invalid --url %q", *baseURL)
	}
	if err := run(strings.TrimRight(*baseURL, "/"), *token, flag.Arg(0), *hooksOnly); err != nil {
		fatal("%v", err)
	}
}

func run(baseURL, token, pluginDir string, hooksOnly bool) error {
	manifest, err := readManifest(pluginDir)
	if err != nil {
		return fmt.Errorf("read plugin manifest: %w", err)
	}
	if strings.TrimSpace(manifest.Name) == "" {
		return errors.New("plugin.json is missing 'name'")
	}

	req := createPluginReq{
		Name:        manifest.Name,
		Description: manifest.Description,
		DisplayName: manifest.DisplayName,
		Homepage:    manifest.Homepage,
		License:     manifest.License,
		Keywords:    manifest.Keywords,
		UserConfig:  manifest.UserConfig,
	}
	if manifest.Author != nil {
		req.AuthorName = manifest.Author.Name
		req.AuthorEmail = manifest.Author.Email
		req.AuthorURL = manifest.Author.URL
	}

	if t := strings.TrimSpace(manifest.Types); t != "" {
		if strings.HasPrefix(t, "./hooks/") && strings.HasSuffix(t, ".d.ts") && !strings.Contains(t, "..") {
			req.Types = t
		} else {
			fmt.Printf("Warning: plugin.json \"types\" %q is not imported: it must be a .d.ts file under hooks/\n", t)
		}
	}
	for _, w := range unsupportedWarnings(manifest, pluginDir) {
		fmt.Printf("Warning: %s\n", w)
	}

	if hooksOnly {
		return importHooks(baseURL, token, manifest, pluginDir)
	}

	fmt.Printf("Creating plugin %q...\n", manifest.Name)
	if err := createPlugin(baseURL, token, req); err != nil {
		return fmt.Errorf("create plugin: %w", err)
	}

	skillDirs, err := listSkillDirs(pluginDir)
	if err != nil {
		return fmt.Errorf("list skills: %w", err)
	}
	if len(skillDirs) == 0 {
		fmt.Println("No skills/ subdirectories found.")
	}
	for _, sd := range skillDirs {
		name := filepath.Base(sd)
		fmt.Printf("Importing skill %q...\n", name)
		buf, err := zipSkillDir(sd)
		if err != nil {
			return fmt.Errorf("zip skill %s: %w", name, err)
		}
		if err := importSkill(baseURL, token, manifest.Name, buf); err != nil {
			return fmt.Errorf("import skill %s: %w", name, err)
		}
	}
	fmt.Printf("Imported %d skill(s).\n", len(skillDirs))
	return importHooks(baseURL, token, manifest, pluginDir)
}

func readManifest(pluginDir string) (*pluginManifest, error) {
	p := filepath.Join(pluginDir, ".claude-plugin", "plugin.json")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var m pluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(data, &top)
	m.keys = map[string]bool{}
	for k := range top {
		m.keys[k] = true
	}
	return &m, nil
}

// unsupportedWarnings names the parts of a plugin that this tool does not
// bring over, so nobody believes an import is complete when it is not.
func unsupportedWarnings(m *pluginManifest, pluginDir string) []string {
	var out []string
	notImported := map[string]string{
		"agents":       "plugin agents (create them on the plugin page or with the MCP create_agent tool)",
		"mcpServers":   "MCP servers (add remote servers on the plugin page or with create_mcp_server; stdio servers are not supported)",
		"commands":     "slash commands (turn them into skills)",
		"outputStyles": "output styles",
		"lspServers":   "LSP servers",
		"channels":     "channels",
		"workflows":    "workflows",
		"experimental": "experimental components (themes, monitors, evals)",
		"dependencies": "plugin dependencies",
		"engines":      "the Claude Code version range",
		"skills":       "extra skill folders (only skills/ is imported)",
	}
	keys := make([]string, 0, len(notImported))
	for k := range notImported {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m.keys[k] {
			out = append(out, fmt.Sprintf("plugin.json %q is not imported: %s", k, notImported[k]))
		}
	}
	// Default locations; key is the plugin.json field that names the same
	// part (then the warning above already covers it).
	defaults := []struct{ path, key, what string }{
		{"agents", "agents", "agents/ is not imported: create the agents on the plugin page or with the MCP create_agent tool"},
		{".mcp.json", "mcpServers", ".mcp.json is not imported: add remote MCP servers on the plugin page or with create_mcp_server"},
		{"commands", "commands", "commands/ is not imported: turn the commands into skills"},
		{"output-styles", "outputStyles", "output-styles/ is not imported"},
		{".lsp.json", "lspServers", ".lsp.json is not imported"},
		{"workflows", "workflows", "workflows/ is not imported"},
	}
	for _, d := range defaults {
		if _, err := os.Stat(filepath.Join(pluginDir, d.path)); err == nil && !m.keys[d.key] {
			out = append(out, d.what)
		}
	}
	return out
}

func listSkillDirs(pluginDir string) ([]string, error) {
	skillsRoot := filepath.Join(pluginDir, "skills")
	entries, err := os.ReadDir(skillsRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(skillsRoot, e.Name()))
		}
	}
	return out, nil
}

func zipSkillDir(dir string) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	walkErr := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, f)
		f.Close()
		return copyErr
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

func createPlugin(baseURL, token string, req createPluginReq) error {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequest(http.MethodPost, baseURL+"/api/plugins", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	return doRequest(httpReq)
}

func importSkill(baseURL, token, pluginName string, zipBuf *bytes.Buffer) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "skill.zip")
	if err != nil {
		return err
	}
	if _, err := io.Copy(fw, zipBuf); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	httpReq, err := http.NewRequest(http.MethodPost,
		baseURL+"/api/plugins/"+url.PathEscape(pluginName)+"/skills/import", &body)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	return doRequest(httpReq)
}

func doRequest(req *http.Request) error {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		var parsed struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &parsed) == nil && parsed.Error != "" {
			return fmt.Errorf("server returned %d: %s", resp.StatusCode, parsed.Error)
		}
		return fmt.Errorf("server returned %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

func fatal(format string, args ...any) {
	fmt.Fprintln(os.Stderr, "import-plugin: "+fmt.Sprintf(format, args...))
	os.Exit(1)
}
