package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpServerTestEnv bundles the helpers the MCP-server integration tests share.
type mcpServerTestEnv struct {
	t      *testing.T
	app    *App
	plugin string
}

// published reads .mcp.json from the tip of the bare repo, i.e. what a
// `git clone` (and so Claude Code) would receive.
func (e mcpServerTestEnv) published() (string, bool) {
	cmd := exec.Command("git", "show", "main:.mcp.json")
	cmd.Dir = e.app.repoPath(e.plugin)
	out, err := cmd.Output()
	return string(out), err == nil
}

func (e mcpServerTestEnv) version() string {
	e.t.Helper()
	var v string
	if err := e.app.DB.QueryRowContext(context.Background(),
		`SELECT version FROM plugins WHERE name = $1`, e.plugin).Scan(&v); err != nil {
		e.t.Fatalf("read plugin version: %v", err)
	}
	return v
}

func (e mcpServerTestEnv) approve(user *User, server, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.app.handleApproveMCPServer(rec, authedReq(http.MethodPost,
		"/api/plugins/"+e.plugin+"/mcp-servers/"+server+"/approve", body,
		user, "name", e.plugin, "server", server))
	return rec
}

func newMCPServerTestEnv(t *testing.T, app *App, owner *User, plugin string) mcpServerTestEnv {
	t.Helper()
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds mcp servers"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	return mcpServerTestEnv{t: t, app: app, plugin: plugin}
}

// TestMCPServerLifecycle_Integration drives a plugin MCP server through
// create, approval, update and delete against a real Postgres, and checks
// after each write what the published git repo holds and whether the plugin
// version moved.
func TestMCPServerLifecycle_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcpsrv-owner", false)
	other := seedUser(t, pool, "mcpsrv-other", false)
	admin := seedUser(t, pool, "mcpsrv-admin", true)
	const plugin = "mcp-server-lifecycle-plugin"
	e := newMCPServerTestEnv(t, app, owner, plugin)
	base := "/api/plugins/" + plugin + "/mcp-servers"
	const secURL = "https://mcp.example.com/api/mcp"

	if _, ok := e.published(); ok {
		t.Fatal(".mcp.json is published for a plugin without mcp servers")
	}

	// --- validation failure is a 400 ---
	for _, body := range []string{
		`{"name":"example-server","type":"stdio","url":"https://example.com/mcp"}`,
		`{"name":"example-server","url":"http://example.com/mcp"}`,
	} {
		rec := httptest.NewRecorder()
		app.handleCreateMCPServer(rec, authedReq(http.MethodPost, base, body, owner, "name", plugin))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create %s status = %d, want 400; body=%s", body, rec.Code, readBody(rec))
		}
	}

	// --- non-admin create: saved, pending, not in git, no bump ---
	v0 := e.version()
	rec := httptest.NewRecorder()
	app.handleCreateMCPServer(rec, authedReq(http.MethodPost, base,
		`{"name":"example-server","type":"http","url":"`+secURL+`","description":"CVE advisor"}`,
		other, "name", plugin))
	if rec.Code != http.StatusOK {
		t.Fatalf("create mcp server status = %d, want 200; body=%s", rec.Code, readBody(rec))
	}
	var srv MCPServer
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if srv.Status != "pending" || srv.ApprovedURL != nil {
		t.Errorf("non-admin create: status=%q approvedUrl=%v, want pending / nil", srv.Status, srv.ApprovedURL)
	}
	if srv.CreatedByName == nil || *srv.CreatedByName != other.Username {
		t.Errorf("createdByName = %v, want %s", srv.CreatedByName, other.Username)
	}
	if _, ok := e.published(); ok {
		t.Error(".mcp.json published for a server nobody approved")
	}
	if v := e.version(); v != v0 {
		t.Errorf("pending create bumped the version: %s -> %s", v0, v)
	}

	// --- duplicate is a 409 ---
	rec = httptest.NewRecorder()
	app.handleCreateMCPServer(rec, authedReq(http.MethodPost, base,
		`{"name":"example-server","url":"https://other.example.com/mcp"}`, owner, "name", plugin))
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate create status = %d, want 409; body=%s", rec.Code, readBody(rec))
	}

	// --- approve: non-admin 403, stale 409, admin OK ---
	approveBody := `{"type":"http","url":"` + secURL + `"}`
	if rec := e.approve(owner, "example-server", approveBody); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin approve status = %d, want 403; body=%s", rec.Code, readBody(rec))
	}
	if rec := e.approve(admin, "example-server", `{"type":"http","url":"https://something-else.example.com/mcp"}`); rec.Code != http.StatusConflict {
		t.Errorf("stale approve status = %d, want 409; body=%s", rec.Code, readBody(rec))
	}
	if rec := e.approve(admin, "example-server", `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("approve without type/url status = %d, want 400", rec.Code)
	}
	if _, ok := e.published(); ok {
		t.Error(".mcp.json published by a refused approve")
	}
	rec = e.approve(admin, "example-server", approveBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin approve status = %d, want 200; body=%s", rec.Code, readBody(rec))
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if srv.Status != "approved" || srv.ApprovedByName == nil || *srv.ApprovedByName != admin.Username {
		t.Errorf("approved server = status %q by %v", srv.Status, srv.ApprovedByName)
	}
	v1 := e.version()
	if v1 == v0 {
		t.Errorf("approve did not bump the version (still %s)", v1)
	}
	js, ok := e.published()
	want := "{\n  \"mcpServers\": {\n    \"example-server\": {\n      \"type\": \"http\",\n      \"url\": \"" + secURL + "\"\n    }\n  }\n}\n"
	if !ok || js != want {
		t.Errorf("published .mcp.json after approve\n got: %q\nwant: %q", js, want)
	}
	if rec := e.approve(admin, "example-server", approveBody); rec.Code != http.StatusConflict {
		t.Errorf("approve with nothing pending status = %d, want 409", rec.Code)
	}

	// --- non-admin update of type/url: pending, git keeps the approved URL ---
	rec = httptest.NewRecorder()
	app.handleUpdateMCPServer(rec, authedReq(http.MethodPut, base+"/example-server",
		`{"type":"sse","url":"https://example-server.example.com/sse"}`,
		other, "name", plugin, "server", "example-server"))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, want 200; body=%s", rec.Code, readBody(rec))
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if srv.Status != "pending" || srv.ApprovedURL == nil || *srv.ApprovedURL != secURL || srv.Description != "CVE advisor" {
		t.Errorf("after non-admin update: %+v", srv)
	}
	if js, _ := e.published(); js != want {
		t.Errorf("a pending edit changed the published .mcp.json: %q", js)
	}
	if v := e.version(); v != v1 {
		t.Errorf("pending edit bumped the version: %s -> %s", v1, v)
	}

	// --- plugin detail shows the pending state ---
	rec = httptest.NewRecorder()
	app.handleGetPlugin(rec, authedReq(http.MethodGet, "/api/plugins/"+plugin, "", owner, "name", plugin))
	var detail Plugin
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if len(detail.MCPServers) != 1 || detail.MCPServers[0].Status != "pending" {
		t.Errorf("plugin detail mcpServers = %+v, want one pending server", detail.MCPServers)
	}
	// ...and the admin pending list carries it.
	pendingList, err := app.listAuditPending(context.Background())
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	listed := false
	for _, it := range pendingList {
		if it.Kind == "mcp-server" && it.PluginName == plugin && it.Name == "example-server" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("pending mcp server missing from the admin pending list: %+v", pendingList)
	}

	// --- admin edits only the description: the pending url stays pending ---
	rec = httptest.NewRecorder()
	app.handleUpdateMCPServer(rec, authedReq(http.MethodPut, base+"/example-server",
		`{"type":"sse","url":"https://example-server.example.com/sse","description":"CVE advisor (admin)"}`,
		admin, "name", plugin, "server", "example-server"))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin description edit status = %d; body=%s", rec.Code, readBody(rec))
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if srv.Status != "pending" || srv.ApprovedURL == nil || *srv.ApprovedURL != secURL {
		t.Errorf("admin description edit approved a pending url: %+v", srv)
	}
	if js, _ := e.published(); js != want {
		t.Errorf("admin description edit changed the published .mcp.json: %q", js)
	}
	if v := e.version(); v != v1 {
		t.Errorf("admin description edit bumped the version: %s -> %s", v1, v)
	}

	// --- admin changes only the type: the pending url is kept, so nothing is
	// approved (each field is checked on its own) ---
	rec = httptest.NewRecorder()
	app.handleUpdateMCPServer(rec, authedReq(http.MethodPut, base+"/example-server",
		`{"type":"http","url":"https://example-server.example.com/sse"}`,
		admin, "name", plugin, "server", "example-server"))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin type-only edit status = %d; body=%s", rec.Code, readBody(rec))
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if srv.Status != "pending" || srv.ApprovedURL == nil || *srv.ApprovedURL != secURL {
		t.Errorf("admin type-only edit approved someone else's pending url: %+v", srv)
	}
	if js, _ := e.published(); js != want {
		t.Errorf("admin type-only edit changed the published .mcp.json: %q", js)
	}
	if v := e.version(); v != v1 {
		t.Errorf("admin type-only edit bumped the version: %s -> %s", v1, v)
	}

	// --- REST path is case-insensitive in the server name, like the MCP tools ---
	rec = httptest.NewRecorder()
	app.handleGetMCPServer(rec, authedReq(http.MethodGet, base+"/Example-Server", "", owner, "name", plugin, "server", "Example-Server"))
	if rec.Code != http.StatusOK {
		t.Errorf("get with mixed-case name status = %d, want 200", rec.Code)
	}

	// --- admin approves the change: bump, new URL live ---
	rec = e.approve(admin, "example-server", `{"type":"http","url":"https://example-server.example.com/sse"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve change status = %d; body=%s", rec.Code, readBody(rec))
	}
	v2 := e.version()
	if v2 == v1 {
		t.Error("approving a changed url did not bump the version")
	}
	if js, _ := e.published(); !strings.Contains(js, `"url": "https://example-server.example.com/sse"`) || !strings.Contains(js, `"type": "http"`) {
		t.Errorf("published .mcp.json after approving the change: %q", js)
	}

	// --- description-only edit by a non-admin: stays approved, no bump ---
	rec = httptest.NewRecorder()
	app.handleUpdateMCPServer(rec, authedReq(http.MethodPut, base+"/example-server",
		`{"url":"https://example-server.example.com/sse","description":"new text"}`,
		other, "name", plugin, "server", "example-server"))
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if rec.Code != http.StatusOK || srv.Status != "approved" || srv.Description != "new text" {
		t.Errorf("description edit: code=%d server=%+v", rec.Code, srv)
	}
	if v := e.version(); v != v2 {
		t.Errorf("description-only edit bumped the version: %s -> %s", v2, v)
	}

	// --- admin create: approved at once and published ---
	rec = httptest.NewRecorder()
	app.handleCreateMCPServer(rec, authedReq(http.MethodPost, base,
		`{"name":"admin-tool","url":"https://admin-tool.example.com/mcp"}`, admin, "name", plugin))
	_ = json.Unmarshal(rec.Body.Bytes(), &srv)
	if rec.Code != http.StatusOK || srv.Status != "approved" {
		t.Fatalf("admin create: code=%d server=%+v", rec.Code, srv)
	}
	if js, _ := e.published(); !strings.Contains(js, `"admin-tool"`) {
		t.Errorf("admin-created server not published: %q", js)
	}
	if v := e.version(); v == v2 {
		t.Error("admin create did not bump the version")
	}

	// --- get / list ---
	rec = httptest.NewRecorder()
	app.handleGetMCPServer(rec, authedReq(http.MethodGet, base+"/nope", "", owner, "name", plugin, "server", "nope"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("get missing status = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	app.handleListMCPServers(rec, authedReq(http.MethodGet, base, "", owner, "name", plugin))
	var list []MCPServer
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 2 {
		t.Errorf("list length = %d, want 2", len(list))
	}

	// --- delete: a stranger is refused, the creator and an admin are allowed ---
	stranger := seedUser(t, pool, "mcpsrv-stranger", false)
	rec = httptest.NewRecorder()
	app.handleDeleteMCPServer(rec, authedReq(http.MethodDelete, base+"/example-server", "",
		stranger, "name", plugin, "server", "example-server"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stranger delete status = %d, want 403; body=%s", rec.Code, readBody(rec))
	}
	rec = httptest.NewRecorder()
	app.handleDeleteMCPServer(rec, authedReq(http.MethodDelete, base+"/example-server", "",
		other, "name", plugin, "server", "example-server"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("creator delete status = %d, want 204; body=%s", rec.Code, readBody(rec))
	}
	if js, _ := e.published(); strings.Contains(js, "example-server") {
		t.Errorf("deleted server still published: %q", js)
	}
	rec = httptest.NewRecorder()
	app.handleDeleteMCPServer(rec, authedReq(http.MethodDelete, base+"/admin-tool", "",
		admin, "name", plugin, "server", "admin-tool"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete status = %d, want 204; body=%s", rec.Code, readBody(rec))
	}
	if _, ok := e.published(); ok {
		t.Error(".mcp.json is still published after the last mcp server was deleted")
	}
	if _, err := os.Stat(filepath.Join(app.workPath(plugin), mcpJSONFile)); !os.IsNotExist(err) {
		t.Errorf(".mcp.json still in the work tree after the last server was deleted (err = %v)", err)
	}

	// --- deleting a never-approved server changes nothing in git ---
	rec = httptest.NewRecorder()
	app.handleCreateMCPServer(rec, authedReq(http.MethodPost, base,
		`{"name":"never-approved","url":"https://x.example.com/mcp"}`, other, "name", plugin))
	if rec.Code != http.StatusOK {
		t.Fatalf("create pending status = %d; body=%s", rec.Code, readBody(rec))
	}
	vBefore := e.version()
	rec = httptest.NewRecorder()
	app.handleDeleteMCPServer(rec, authedReq(http.MethodDelete, base+"/never-approved", "",
		other, "name", plugin, "server", "never-approved"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete pending status = %d; body=%s", rec.Code, readBody(rec))
	}
	if v := e.version(); v != vBefore {
		t.Errorf("deleting an unpublished server bumped the version: %s -> %s", vBefore, v)
	}
}

// TestMCPServerTools_Integration drives MCP servers through the MCP tools: a
// non-admin's server stays pending (and the tool says so) until an admin
// approves it over REST.
func TestMCPServerTools_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcp-mcpsrv-owner", false)
	stranger := seedUser(t, pool, "mcp-mcpsrv-stranger", false)
	admin := seedUser(t, pool, "mcp-mcpsrv-admin", true)
	const plugin = "mcp-mcpsrv-plugin"
	e := newMCPServerTestEnv(t, app, owner, plugin)
	const secURL = "https://mcp.example.com/api/mcp"

	callAs := func(user *User) func(tool string, args map[string]any) (string, bool) {
		cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, user))
		return func(tool string, args map[string]any) (string, bool) {
			t.Helper()
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil {
				t.Fatalf("%s: protocol error: %v", tool, err)
			}
			return resultText(t, res), res.IsError
		}
	}
	call := callAs(owner)
	strangerCall := callAs(stranger)
	adminCall := callAs(admin)

	if text, isErr := call("create_mcp_server", map[string]any{
		"plugin": plugin, "name": "local-tool", "type": "stdio", "url": "https://example.com",
	}); !isErr || !strings.Contains(text, "type must be") {
		t.Errorf("create stdio: isError=%v text=%q", isErr, text)
	}

	text, isErr := call("create_mcp_server", map[string]any{
		"plugin": plugin, "name": "example-server", "url": secURL, "description": "CVE advisor",
	})
	if isErr {
		t.Fatalf("create_mcp_server failed: %s", text)
	}
	if !strings.Contains(text, "pending admin approval, not published yet") {
		t.Errorf("non-admin create result should say it is pending: %q", text)
	}
	if _, ok := e.published(); ok {
		t.Error(".mcp.json published from a non-admin MCP create")
	}
	if text, isErr := call("create_mcp_server", map[string]any{
		"plugin": plugin, "name": "example-server", "url": "https://example.com/mcp",
	}); !isErr || !strings.Contains(text, "already exists") {
		t.Errorf("duplicate create: isError=%v text=%q", isErr, text)
	}
	if text, _ := call("get_plugin", map[string]any{"plugin": plugin}); !strings.Contains(text, "1 mcp server(s)") ||
		!strings.Contains(text, `"status": "pending"`) {
		t.Errorf("get_plugin does not list the pending mcp server: %q", text)
	}

	if rec := e.approve(admin, "example-server", `{"type":"http","url":"`+secURL+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("approve status = %d; body=%s", rec.Code, readBody(rec))
	}

	// A non-admin URL change stays pending; get_plugin shows both URLs.
	if text, isErr := call("update_mcp_server", map[string]any{
		"plugin": plugin, "server": "example-server", "url": "https://example-server.example.com/api/mcp",
	}); isErr || !strings.Contains(text, "pending admin approval") || !strings.Contains(text, secURL) {
		t.Errorf("non-admin update: isError=%v text=%q", isErr, text)
	}
	if text, _ := call("get_plugin", map[string]any{"plugin": plugin}); !strings.Contains(text, `"publishedUrl": "`+secURL+`"`) {
		t.Errorf("get_plugin should show the published url of a pending change: %q", text)
	}
	if js, _ := e.published(); !strings.Contains(js, secURL) {
		t.Errorf("pending update changed .mcp.json: %q", js)
	}

	// An admin's update that only repeats someone else's pending url is no
	// approval: it stays pending (approval is the human approve action, not MCP).
	if text, isErr := adminCall("update_mcp_server", map[string]any{
		"plugin": plugin, "server": "example-server", "url": "https://example-server.example.com/api/mcp",
	}); isErr || !strings.Contains(text, "pending admin approval") {
		t.Errorf("admin repeat of pending url: isError=%v text=%q", isErr, text)
	}
	if js, _ := e.published(); !strings.Contains(js, secURL) {
		t.Errorf("admin repeat of a pending url changed .mcp.json: %q", js)
	}

	// Over MCP even an admin's own url is not approved: the calling Claude may
	// follow injected instructions, so approval stays a human act in the web UI.
	if text, isErr := adminCall("update_mcp_server", map[string]any{
		"plugin": plugin, "server": "example-server", "url": "https://example-server.example.com/api/mcp2",
	}); isErr || !strings.Contains(text, "pending admin approval") {
		t.Errorf("admin MCP update: isError=%v text=%q", isErr, text)
	}
	if js, _ := e.published(); !strings.Contains(js, secURL) || strings.Contains(js, "mcp2") {
		t.Errorf("admin MCP update changed .mcp.json: %q", js)
	}
	vBeforeAdminCreate := e.version()
	if text, isErr := adminCall("create_mcp_server", map[string]any{
		"plugin": plugin, "name": "admin-tool", "url": "https://admin-tool.example.com/mcp",
	}); isErr || !strings.Contains(text, "pending admin approval") {
		t.Errorf("admin MCP create: isError=%v text=%q", isErr, text)
	}
	if js, _ := e.published(); strings.Contains(js, "admin-tool") {
		t.Errorf("admin MCP create was published without approval: %q", js)
	}
	if v := e.version(); v != vBeforeAdminCreate {
		t.Errorf("admin MCP create bumped the version: %s -> %s", vBeforeAdminCreate, v)
	}

	if text, isErr := strangerCall("delete_mcp_server", map[string]any{"plugin": plugin, "server": "example-server"}); !isErr ||
		!strings.Contains(text, "only the plugin owner") {
		t.Errorf("stranger delete: isError=%v text=%q", isErr, text)
	}
	if text, isErr := call("delete_mcp_server", map[string]any{"plugin": plugin, "server": "example-server"}); isErr {
		t.Fatalf("delete_mcp_server failed: %s", text)
	}
	if _, ok := e.published(); ok {
		t.Error(".mcp.json is still published after delete_mcp_server")
	}
}
