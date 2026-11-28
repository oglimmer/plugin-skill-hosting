package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Integration tests for the userConfig rules of user_config_rules.go: the
// stricter option rules apply only to a changed userConfig, and
// ${user_config.KEY} references of MCP servers and hooks.json must name a
// declared option (review findings M20, M21, M22).

const (
	ucTenant      = `{"tenant":{"type":"string","title":"Tenant","description":"your tenant id"}}`
	ucTenantOther = `{"tenant":{"type":"string","title":"Tenant","description":"your tenant id"},"other":{"type":"string","title":"Other","description":"d"}}`
	ucOtherOnly   = `{"other":{"type":"string","title":"Other","description":"d"}}`
	tenantURL     = "https://mcp.example.com/${user_config.tenant}/mcp"
	goneURL       = "https://mcp.example.com/${user_config.gone}/mcp"
	goneURLMsg    = "url references ${user_config.gone}, which the plugin's settings (userConfig) do not declare: add the setting first"
)

// putUserConfig sends PUT /api/plugins/{name} with a userConfig and returns
// the response, whatever its status.
func putUserConfig(app *App, plugin string, user *User, userConfig string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/"+plugin,
		`{"description":"holds things","userConfig":`+userConfig+`}`, user, "name", plugin))
	return rec
}

func createMCPServerREST(app *App, plugin string, user *User, name, url string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"name": name, "url": url})
	rec := httptest.NewRecorder()
	app.handleCreateMCPServer(rec, authedReq(http.MethodPost, "/api/plugins/"+plugin+"/mcp-servers", string(body), user, "name", plugin))
	return rec
}

func updateMCPServerREST(app *App, plugin string, user *User, name, url string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"url": url})
	rec := httptest.NewRecorder()
	app.handleUpdateMCPServer(rec, authedReq(http.MethodPut, "/api/plugins/"+plugin+"/mcp-servers/"+name, string(body), user,
		"name", plugin, "server", name))
	return rec
}

func approveMCPServerREST(app *App, plugin string, admin *User, name, url string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"type": "http", "url": url})
	rec := httptest.NewRecorder()
	app.handleApproveMCPServer(rec, authedReq(http.MethodPost, "/api/plugins/"+plugin+"/mcp-servers/"+name+"/approve", string(body), admin,
		"name", plugin, "server", name))
	return rec
}

func callToolText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (bool, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res.IsError, resultText(t, res)
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, code int, contains, what string) {
	t.Helper()
	body := readBody(rec)
	if rec.Code != code || !strings.Contains(body, contains) {
		t.Errorf("%s = %d %s; want %d containing %q", what, rec.Code, body, code, contains)
	}
}

// TestUserConfigCompat_Integration: a stored userConfig that breaks the new
// rules (choices without a default, a bidi character) stays editable while
// it is sent back unchanged; changing it requires fixing it.
func TestUserConfigCompat_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "ucrules-compat-owner", false)
	const plugin = "ucrules-compat-plugin"
	if rec := putUserConfigCreate(app, plugin, owner); rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, readBody(rec))
	}
	// Written straight to the table, as before the rules.
	stored := `{"pick":{"type":"string","title":"Pick","description":"d","options":["a","b"]},` +
		`"name":{"type":"string","title":"Na‮me","description":"d"}}`
	if _, err := pool.Exec(`UPDATE plugins SET user_config = $1 WHERE name = $2`, stored, plugin); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putUserConfig(app, plugin, owner, stored), http.StatusOK, "", "resend unchanged")
	// The MCP twin resends it too.
	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	if isErr, text := callToolText(t, cs, "update_plugin", map[string]any{"plugin": plugin, "license": "MIT", "userConfig": stored}); isErr {
		t.Errorf("MCP resend unchanged: %s", text)
	}
	// Another change: the first bad option is reported.
	changed := strings.Replace(stored, `"description":"d"}}`, `"description":"d2"}}`, 1)
	wantStatus(t, putUserConfig(app, plugin, owner, changed), http.StatusBadRequest,
		`userConfig.pick: a field with \"options\" needs a \"default\" among them, or \"required\": true`, "change with bad choices")
	fixedPick := strings.Replace(changed, `"options":["a","b"]`, `"options":["a","b"],"required":true`, 1)
	wantStatus(t, putUserConfig(app, plugin, owner, fixedPick), http.StatusBadRequest,
		`userConfig.name: \"title\" contains a control, invisible or bidirectional-formatting character (U+202E)`, "change with bidi title")
	fixed := strings.Replace(fixedPick, `Na‮me`, `Name`, 1)
	wantStatus(t, putUserConfig(app, plugin, owner, fixed), http.StatusOK, "", "fixed")
}

func putUserConfigCreate(app *App, plugin string, owner *User) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds things","userConfig":`+ucTenantOther+`}`, owner))
	return rec
}

// TestUserConfigRefsMCPServerSave_Integration: a server url may only
// reference declared options (REST and MCP, create and update).
func TestUserConfigRefsMCPServerSave_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "ucrules-mcpsave-owner", false)
	const plugin = "ucrules-mcpsave-plugin"
	if rec := putUserConfigCreate(app, plugin, owner); rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, readBody(rec))
	}
	wantStatus(t, createMCPServerREST(app, plugin, owner, "remote-api", goneURL), http.StatusBadRequest, goneURLMsg, "REST create, undeclared")
	wantStatus(t, createMCPServerREST(app, plugin, owner, "remote-api", tenantURL), http.StatusOK, `"status":"pending"`, "REST create, declared")
	wantStatus(t, updateMCPServerREST(app, plugin, owner, "remote-api", goneURL), http.StatusBadRequest, goneURLMsg, "REST update, undeclared")

	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	if isErr, text := callToolText(t, cs, "create_mcp_server", map[string]any{"plugin": plugin, "name": "mcp-made", "url": goneURL}); !isErr || !strings.Contains(text, goneURLMsg) {
		t.Errorf("MCP create, undeclared: isError=%v %s", isErr, text)
	}
	if isErr, text := callToolText(t, cs, "create_mcp_server", map[string]any{"plugin": plugin, "name": "mcp-made", "url": tenantURL}); isErr {
		t.Errorf("MCP create, declared: %s", text)
	}
	if isErr, text := callToolText(t, cs, "update_mcp_server", map[string]any{"plugin": plugin, "server": "mcp-made", "url": goneURL}); !isErr || !strings.Contains(text, goneURLMsg) {
		t.Errorf("MCP update, undeclared: isError=%v %s", isErr, text)
	}

	// A url that already dangles (stored before the rule) does not block a
	// description edit that keeps it.
	if _, err := pool.Exec(`UPDATE mcp_servers SET url = $1 WHERE name = 'mcp-made'`, goneURL); err != nil {
		t.Fatal(err)
	}
	if isErr, text := callToolText(t, cs, "update_mcp_server", map[string]any{"plugin": plugin, "server": "mcp-made", "url": goneURL, "description": "note"}); isErr {
		t.Errorf("description edit of a dangling url: %s", text)
	}
}

// TestUserConfigRefsMCPApprove_Integration: the approve checks the
// published userConfig. While hooks are published, a new setting waits for
// the hooks review, and so does a server that references it.
func TestUserConfigRefsMCPApprove_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "ucrules-approve-owner", false)
	admin := seedUser(t, pool, "ucrules-approve-admin", true)
	e := newUCPlugin(t, app, owner, "ucrules-approve-plugin", ucA)
	e.put(owner, "hooks.json", ucHooksJSON)
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve hooks")

	withTenant := `{"cmd":{"type":"string","title":"Command","description":"what the hook runs","default":"echo A"},` +
		`"tenant":{"type":"string","title":"Tenant","description":"your tenant id"}}`
	if p := e.setUserConfig(owner, withTenant); !p.UserConfigPendingHooksReview {
		t.Fatal("the new setting is not waiting for the hooks review")
	}
	wantStatus(t, createMCPServerREST(app, e.plugin, owner, "remote-api", tenantURL), http.StatusOK, `"status":"pending"`, "save with a held setting")
	wantStatus(t, approveMCPServerREST(app, e.plugin, admin, "remote-api", tenantURL), http.StatusConflict,
		`url references ${user_config.tenant}: the setting \"tenant\" is saved but not published yet: approve the plugin's hooks first`, "approve before the hooks")
	// An admin's REST create would approve at once; with a held setting it
	// is saved pending instead.
	wantStatus(t, createMCPServerREST(app, e.plugin, admin, "admin-api", tenantURL), http.StatusOK, `"status":"pending"`, "admin create with a held setting")
	if _, ok := (mcpServerTestEnv{t: t, app: app, plugin: e.plugin}).published(); ok {
		t.Fatal(".mcp.json published before the setting")
	}

	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve hooks with the new setting")
	wantStatus(t, approveMCPServerREST(app, e.plugin, admin, "remote-api", tenantURL), http.StatusOK, `"status":"approved"`, "approve after the hooks")
	mcpJSON, ok := (mcpServerTestEnv{t: t, app: app, plugin: e.plugin}).published()
	if !ok || !strings.Contains(mcpJSON, "${user_config.tenant}") {
		t.Fatalf(".mcp.json = %q", mcpJSON)
	}
	var manifest struct {
		UserConfig map[string]json.RawMessage `json:"userConfig"`
	}
	if err := json.Unmarshal([]byte(e.gitManifest()), &manifest); err != nil || manifest.UserConfig["tenant"] == nil {
		t.Errorf("git plugin.json does not declare tenant: %v\n%s", err, e.gitManifest())
	}

	// A key missing from the live userConfig (stored data) is refused too.
	if _, err := pool.Exec(`UPDATE mcp_servers SET url = $1 WHERE name = 'admin-api'`, goneURL); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, approveMCPServerREST(app, e.plugin, admin, "admin-api", goneURL), http.StatusConflict, goneURLMsg, "approve of an undeclared key")
}

// TestUserConfigRefsHooks_Integration: hooks.json may only reference
// declared options: saves (REST, MCP), restore and approve.
func TestUserConfigRefsHooks_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "ucrules-hooks-owner", false)
	admin := seedUser(t, pool, "ucrules-hooks-admin", true)
	e := newUCPlugin(t, app, owner, "ucrules-hooks-plugin", ucA)
	ctx := context.Background()

	gone := `{"hooks": {"Stop": [{"hooks": [{"type": "http", "url": "https://h.example/x", "headers": {"X-T": "${user_config.gone}"}}]}]}}`
	goneMsg := "hooks.json (hooks.Stop[0].hooks[0].headers.X-T) references ${user_config.gone}, which the plugin's settings (userConfig) do not declare: add the setting first"
	rec, _ := e.put(owner, "hooks.json", gone)
	wantStatus(t, rec, http.StatusBadRequest, goneMsg, "REST save, undeclared")
	cs := connectMCP(t, app, context.WithValue(ctx, ctxUserKey, owner))
	if isErr, text := callToolText(t, cs, "upsert_hook_file", map[string]any{"plugin": e.plugin, "path": "hooks.json", "content": gone}); !isErr || !strings.Contains(text, goneMsg) {
		t.Errorf("MCP save, undeclared: isError=%v %s", isErr, text)
	}
	if isErr, text := callToolText(t, cs, "upsert_hook_file", map[string]any{"plugin": e.plugin, "path": "hooks.json", "content": ucHooksJSON}); isErr {
		t.Fatalf("MCP save, declared: %s", text)
	}
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve v1")

	// v2 drops the reference; then the setting can go, and v1 cannot come back.
	plain := `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "sh", "args": ["-c", "echo hi"]}]}]}}`
	e.put(owner, "hooks.json", plain)
	wantStatus(t, putUserConfig(app, e.plugin, owner, "{}"), http.StatusConflict,
		`setting \"cmd\" is still used by the published hooks/hooks.json (hooks.SessionStart[0].hooks[0].args[1]); change or delete that first`, "remove while the published hooks use it")
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve v2")
	wantStatus(t, putUserConfig(app, e.plugin, owner, "{}"), http.StatusOK, "", "remove after the hooks stopped using it")
	var v1 int
	for _, v := range e.versions(owner) {
		if v.Action == hookVersionApprove && (v1 == 0 || v.Seq < v1) {
			v1 = v.Seq
		}
	}
	wantStatus(t, e.restore(owner, v1), http.StatusBadRequest, "references ${user_config.cmd}, which the plugin's settings (userConfig) do not declare", "restore of v1")

	// A live hooks.json with a dangling reference (stored data) cannot be approved.
	p, err := app.loadPluginByName(ctx, e.plugin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE hook_files SET content = $1 WHERE plugin_id = $2 AND path = 'hooks.json'`, gone, p.ID); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.approve(admin, e.get(admin).Digest), http.StatusConflict, goneMsg, "approve of a dangling reference")
}

// TestUserConfigRefsRemoval_Integration: a userConfig change may not remove
// an option an MCP server or hooks.json still references (REST and MCP); an
// unreferenced option may go, and a reference that already dangled does not
// block an unrelated change.
func TestUserConfigRefsRemoval_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "ucrules-remove-owner", false)
	const plugin = "ucrules-remove-plugin"
	if rec := putUserConfigCreate(app, plugin, owner); rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, readBody(rec))
	}
	wantStatus(t, createMCPServerREST(app, plugin, owner, "remote-api", tenantURL), http.StatusOK, "", "create server")

	usedMsg := `setting \"tenant\" is still used by MCP server \"remote-api\" (url); change or delete that first`
	wantStatus(t, putUserConfig(app, plugin, owner, ucOtherOnly), http.StatusConflict, usedMsg, "remove a referenced option")
	wantStatus(t, putUserConfig(app, plugin, owner, "{}"), http.StatusConflict, usedMsg, "clear every option")
	wantStatus(t, putUserConfig(app, plugin, owner, "null"), http.StatusConflict, usedMsg, "clear with null")
	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	if isErr, text := callToolText(t, cs, "update_plugin", map[string]any{"plugin": plugin, "userConfig": ucOtherOnly}); !isErr ||
		!strings.Contains(text, `setting "tenant" is still used by MCP server "remote-api" (url)`) {
		t.Errorf("MCP removal: isError=%v %s", isErr, text)
	}
	wantStatus(t, putUserConfig(app, plugin, owner, ucTenant), http.StatusOK, "", "remove an unreferenced option")

	// hooks.json references count as well.
	e := hooksTestEnv{t: t, app: app, plugin: plugin}
	hooksRef := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "run", "args": ["${user_config.tenant}"]}]}]}}`
	if rec, _ := e.put(owner, "hooks.json", hooksRef); rec.Code != http.StatusOK {
		t.Fatalf("save hooks.json = %d %s", rec.Code, readBody(rec))
	}
	if _, err := pool.Exec(`DELETE FROM mcp_servers WHERE name = 'remote-api'`); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, putUserConfig(app, plugin, owner, "{}"), http.StatusConflict,
		`setting \"tenant\" is still used by hooks/hooks.json (hooks.Stop[0].hooks[0].args[0])`, "remove an option hooks.json uses")
	if rec := e.del(owner, "hooks.json"); rec.Code != http.StatusOK {
		t.Fatalf("delete hooks.json = %d", rec.Code)
	}

	// A dangling reference (stored data) does not block an unrelated edit.
	wantStatus(t, createMCPServerREST(app, plugin, owner, "old-api", "https://mcp.example.com/mcp"), http.StatusOK, "", "create old-api")
	if _, err := pool.Exec(`UPDATE mcp_servers SET url = $1 WHERE name = 'old-api'`, goneURL); err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(ucTenant, `"your tenant id"`, `"the tenant id"`, 1)
	wantStatus(t, putUserConfig(app, plugin, owner, edited), http.StatusOK, "", "unrelated edit with a dangling reference")
	wantStatus(t, putUserConfig(app, plugin, owner, "{}"), http.StatusOK, "", "remove the last, unreferenced option")
}
