package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestPluginManifestFields_Integration: displayName, author URL, keywords and
// userConfig go from the create/update API into the plugin.json that git
// serves, in order, and each manifest change bumps the version.
func TestPluginManifestFields_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "manifest-owner", false)
	other := seedUser(t, pool, "manifest-other", false)
	const plugin = "manifest-plugin"
	e := hooksTestEnv{t: t, app: app, plugin: plugin}

	body, _ := json.Marshal(map[string]any{
		"name": plugin, "description": "d", "displayName": "Manifest Plugin",
		"authorName": "Ann", "authorUrl": "https://ann.example", "keywords": []string{"lazy", "yagni"},
		"userConfig": json.RawMessage(ponytailUserConfig),
	})
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins", string(body), owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d; body=%s", rec.Code, readBody(rec))
	}
	manifest := func() map[string]json.RawMessage {
		t.Helper()
		out, ok := e.gitShow(".claude-plugin/plugin.json")
		if !ok {
			t.Fatal("no plugin.json in git")
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatal(err)
		}
		for k, v := range m {
			var buf bytes.Buffer
			_ = json.Compact(&buf, v)
			m[k] = buf.Bytes()
		}
		return m
	}
	m := manifest()
	if string(m["displayName"]) != `"Manifest Plugin"` || string(m["keywords"]) != `["lazy","yagni"]` {
		t.Errorf("manifest = %v", m)
	}
	if !strings.Contains(string(m["author"]), `"url":"https://ann.example"`) {
		t.Errorf("author = %s", m["author"])
	}
	uc := string(m["userConfig"])
	if i, j := strings.Index(uc, `"ledger"`), strings.Index(uc, `"sendNames"`); i < 0 || j < i {
		t.Errorf("userConfig missing or reordered: %s", uc)
	}

	// An invalid userConfig is refused and changes nothing.
	v0 := e.version()
	rec = httptest.NewRecorder()
	app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/"+plugin,
		`{"description":"d","authorName":"Ann","userConfig":{"k":{"type":"string"}}}`, owner, "name", plugin))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad userConfig status = %d; body=%s", rec.Code, readBody(rec))
	}
	if e.version() != v0 {
		t.Error("a refused update moved the version")
	}

	// An old client that sends only the original fields keeps the new ones.
	rec = httptest.NewRecorder()
	app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/"+plugin,
		`{"description":"d","authorName":"Ann","license":"MIT"}`, owner, "name", plugin))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d; body=%s", rec.Code, readBody(rec))
	}
	var got Plugin
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.DisplayName != "Manifest Plugin" || got.AuthorURL != "https://ann.example" || len(got.Keywords) != 2 || userConfigRaw(string(got.UserConfig)) == nil {
		t.Errorf("an update without the new fields cleared them: %+v", got)
	}
	v1 := e.version()
	if v1 == v0 || !strings.HasSuffix(v1, ".1") {
		t.Errorf("license change: version %s -> %s, want a patch bump", v0, v1)
	}
	// Saving the same values again is not a new version.
	app.handleUpdatePlugin(httptest.NewRecorder(), authedReq(http.MethodPut, "/api/plugins/"+plugin,
		`{"description":"d","authorName":"Ann","license":"MIT"}`, owner, "name", plugin))
	if e.version() != v1 {
		t.Errorf("an unchanged save moved the version %s -> %s", v1, e.version())
	}

	// MCP update_plugin: owner only; userConfig change is a minor bump.
	call := func(user *User, args map[string]any) (string, bool) {
		t.Helper()
		cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, user))
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "update_plugin", Arguments: args})
		if err != nil {
			t.Fatalf("update_plugin: protocol error: %v", err)
		}
		return resultText(t, res), res.IsError
	}
	// get_plugin over the real MCP stack keeps the option order.
	{
		cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_plugin", Arguments: map[string]any{"plugin": plugin}})
		if err != nil {
			t.Fatal(err)
		}
		text := resultText(t, res)
		if i, j := strings.Index(text, "webhookUrl"), strings.Index(text, "sendNames"); i < 0 || j < i {
			t.Errorf("get_plugin lost the userConfig order: %s", text)
		}
		if res.StructuredContent != nil {
			b, _ := json.Marshal(res.StructuredContent)
			if i, j := strings.Index(string(b), "webhookUrl"), strings.Index(string(b), "sendNames"); i < 0 || j < i {
				t.Errorf("structured get_plugin lost the userConfig order: %s", b)
			}
		}
	}
	if text, isErr := call(other, map[string]any{"plugin": plugin, "license": "GPL-3.0"}); !isErr {
		t.Errorf("a non-owner changed the plugin over MCP: %s", text)
	}
	if text, isErr := call(owner, map[string]any{"plugin": plugin, "userConfig": "{}"}); isErr {
		t.Fatalf("update_plugin: %s", text)
	}
	if _, ok := manifest()["userConfig"]; ok {
		t.Error(`userConfig "{}" should leave the key out of plugin.json`)
	}
	if v2 := e.version(); !strings.HasSuffix(v2, ".0") || v2 == v1 {
		t.Errorf("userConfig change: version %s -> %s, want a minor bump", v1, v2)
	}
}

// TestHooksModule_Integration: a mod (hooks.json "modules") cannot be
// approved until its module is a hook file, and then ships to git as is.
func TestHooksModule_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	admin := seedUser(t, pool, "mod-admin", true)
	e := newHooksPlugin(t, app, admin, "mod-plugin")

	cfg := `{"hooks": {}, "modules": ["./band/register.tsx"]}`
	if rec, _ := e.put(admin, "hooks.json", cfg); rec.Code != http.StatusOK {
		t.Fatalf("put hooks.json status = %d; body=%s", rec.Code, readBody(rec))
	}
	h := e.get(admin)
	if len(h.MissingModules) != 1 || h.MissingModules[0] != "band/register.tsx" {
		t.Fatalf("missing modules = %v", h.MissingModules)
	}
	rec := e.approve(admin, h.Digest)
	if rec.Code != http.StatusConflict || !strings.Contains(readBody(rec), "band/register.tsx") {
		t.Fatalf("approve without the module: status = %d; body=%s", rec.Code, readBody(rec))
	}

	if rec, _ := e.put(admin, "band/register.tsx", "export const register = (on, options) => {}\n"); rec.Code != http.StatusOK {
		t.Fatalf("put module status = %d; body=%s", rec.Code, readBody(rec))
	}
	if rec, _ := e.put(admin, "band/types.d.ts", "export type Band = {}\n"); rec.Code != http.StatusOK {
		t.Fatalf("put types status = %d; body=%s", rec.Code, readBody(rec))
	}
	rec = httptest.NewRecorder()
	app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/mod-plugin",
		`{"description":"holds hooks","types":"./hooks/band/types.d.ts"}`, admin, "name", "mod-plugin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("set types status = %d; body=%s", rec.Code, readBody(rec))
	}
	if out, _ := e.gitShow(".claude-plugin/plugin.json"); strings.Contains(out, `"types"`) {
		t.Errorf("plugin.json names a types file that is not published yet:\n%s", out)
	}
	h = e.get(admin)
	if len(h.MissingModules) != 0 || len(h.Modules) != 1 {
		t.Fatalf("modules = %v, missing = %v", h.Modules, h.MissingModules)
	}
	if rec := e.approve(admin, h.Digest); rec.Code != http.StatusOK {
		t.Fatalf("approve status = %d; body=%s", rec.Code, readBody(rec))
	}
	if out, ok := e.gitShow("hooks/hooks.json"); !ok || !strings.Contains(out, `"modules"`) {
		t.Errorf("hooks.json in git = %q", out)
	}
	if _, ok := e.gitShow("hooks/band/register.tsx"); !ok {
		t.Error("module not in git")
	}
	if out, _ := e.gitShow(".claude-plugin/plugin.json"); !strings.Contains(out, `"types": "./hooks/band/types.d.ts"`) {
		t.Errorf("plugin.json misses the published types file:\n%s", out)
	}
}

// TestUpdatePluginMetaStale_Integration: a save that started from an old copy
// of the plugin must not move the version back or drop newer values, and a
// plugin with values from before the stricter rules stays editable.
func TestUpdatePluginMetaStale_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "stale-owner", false)
	e := newHooksPlugin(t, app, owner, "stale-plugin")
	stale, err := app.loadPluginByName(context.Background(), "stale-plugin")
	if err != nil {
		t.Fatal(err)
	}

	// Meanwhile another writer bumps the version and sets a keyword.
	if _, err := pool.Exec(`UPDATE plugins SET version = '5.0.0', keywords = '["fresh"]' WHERE id = $1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	updated, err := app.updatePluginMeta(context.Background(), stale, nil, func(cur *Plugin) pluginMeta {
		m := metaOf(cur)
		m.License = "MIT"
		return m
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != "5.0.1" {
		t.Errorf("version = %s, want 5.0.1 (bumped from the current row, not the stale copy)", updated.Version)
	}
	if len(updated.Keywords) != 1 || updated.Keywords[0] != "fresh" {
		t.Errorf("keywords = %v: a concurrent change was lost", updated.Keywords)
	}

	// Old rows: an email-only author and a homepage without a scheme.
	if _, err := pool.Exec(`UPDATE plugins SET author_name = '', author_email = 'a@x.example', homepage = 'github.com/foo' WHERE id = $1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/stale-plugin",
		`{"description":"edited","authorEmail":"a@x.example","homepage":"github.com/foo","license":"MIT"}`, owner, "name", "stale-plugin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("editing an old plugin: status = %d; body=%s", rec.Code, readBody(rec))
	}
	if out, _ := e.gitShow(".claude-plugin/plugin.json"); !strings.Contains(out, `"email": "a@x.example"`) {
		t.Errorf("email-only author dropped from plugin.json:\n%s", out)
	}
}
