package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type hooksTestEnv struct {
	t      *testing.T
	app    *App
	plugin string
}

// gitShow reads a file from the tip of the bare repo, i.e. what a git clone
// (and so Claude Code) would receive.
func (e hooksTestEnv) gitShow(p string) (string, bool) {
	cmd := exec.Command("git", "show", "main:"+p)
	cmd.Dir = e.app.repoPath(e.plugin)
	out, err := cmd.Output()
	return string(out), err == nil
}

// gitMode returns the git file mode (e.g. 100755) of a published file.
func (e hooksTestEnv) gitMode(p string) string {
	cmd := exec.Command("git", "ls-tree", "main", p)
	cmd.Dir = e.app.repoPath(e.plugin)
	out, _ := cmd.Output()
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

func (e hooksTestEnv) version() string {
	e.t.Helper()
	var v string
	if err := e.app.DB.QueryRowContext(context.Background(),
		`SELECT version FROM plugins WHERE name = $1`, e.plugin).Scan(&v); err != nil {
		e.t.Fatalf("read plugin version: %v", err)
	}
	return v
}

func (e hooksTestEnv) put(user *User, p, content string) (*httptest.ResponseRecorder, PluginHooks) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"content": content})
	rec := httptest.NewRecorder()
	e.app.handleUpsertHookFile(rec, authedReq(http.MethodPut,
		"/api/plugins/"+e.plugin+"/hooks/files/"+p, string(body), user, "name", e.plugin, "*", p))
	var h PluginHooks
	_ = json.Unmarshal(rec.Body.Bytes(), &h)
	return rec, h
}

func (e hooksTestEnv) del(user *User, p string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.app.handleDeleteHookFile(rec, authedReq(http.MethodDelete,
		"/api/plugins/"+e.plugin+"/hooks/files/"+p, "", user, "name", e.plugin, "*", p))
	return rec
}

func (e hooksTestEnv) get(user *User) PluginHooks {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.app.handleGetHooks(rec, authedReq(http.MethodGet, "/api/plugins/"+e.plugin+"/hooks", "", user, "name", e.plugin))
	if rec.Code != http.StatusOK {
		e.t.Fatalf("get hooks status = %d; body=%s", rec.Code, readBody(rec))
	}
	var h PluginHooks
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e hooksTestEnv) approve(user *User, digest string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.app.handleApproveHooks(rec, authedReq(http.MethodPost, "/api/plugins/"+e.plugin+"/hooks/approve",
		`{"digest":"`+digest+`"}`, user, "name", e.plugin))
	return rec
}

func (e hooksTestEnv) withdraw(user *User) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.app.handleWithdrawHooks(rec, authedReq(http.MethodPost, "/api/plugins/"+e.plugin+"/hooks/withdraw", "", user, "name", e.plugin))
	return rec
}

const testHooksJSON = `{"hooks": {"SessionStart": [{"matcher": "startup", "hooks": [{"type": "command", "command": "\"${CLAUDE_PLUGIN_ROOT}/hooks/start.sh\""}]}]}}`

// TestHooksLifecycle_Integration drives a plugin's hooks through write,
// approval, change, delete and withdraw against a real Postgres, and checks
// after each step what git holds and whether the plugin version moved.
func TestHooksLifecycle_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-owner", false)
	admin := seedUser(t, pool, "hooks-admin", true)
	const plugin = "hooks-lifecycle-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds hooks"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	e := hooksTestEnv{t: t, app: app, plugin: plugin}

	if h := e.get(owner); h.Status != hooksStatusNone || len(h.Files) != 0 {
		t.Fatalf("new plugin hooks = %+v, want none", h)
	}

	// --- validation is a 400 ---
	if rec, _ := e.put(owner, "hooks.json", `{"hooks": {"Stop": "nope"}}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad hooks.json status = %d, want 400", rec.Code)
	}
	if rec, _ := e.put(owner, "../x.sh", "x"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad path status = %d, want 400", rec.Code)
	}

	// --- writes are pending, also for an admin; nothing in git, no bump ---
	v0 := e.version()
	if rec, h := e.put(owner, "hooks.json", testHooksJSON); rec.Code != http.StatusOK || h.Status != hooksStatusPending {
		t.Fatalf("put hooks.json: %d %+v; body=%s", rec.Code, h, readBody(rec))
	}
	if rec, h := e.put(admin, "start.sh", "#!/bin/sh\necho v1\n"); rec.Code != http.StatusOK || h.Status != hooksStatusPending {
		t.Fatalf("admin put start.sh: %d %+v", rec.Code, h)
	}
	if _, ok := e.gitShow("hooks/hooks.json"); ok {
		t.Fatal("hooks.json reached git without approval")
	}
	if v := e.version(); v != v0 {
		t.Errorf("pending writes bumped the version: %s -> %s", v0, v)
	}

	// --- approve: non-admin 403, stale 409, admin OK ---
	h := e.get(owner)
	if rec := e.approve(owner, h.Digest); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin approve = %d, want 403", rec.Code)
	}
	if rec := e.approve(admin, "deadbeef"); rec.Code != http.StatusConflict {
		t.Errorf("stale approve = %d, want 409", rec.Code)
	}
	// A write after the review makes the reviewed digest stale.
	e.put(owner, "start.sh", "#!/bin/sh\necho sneaky\n")
	if rec := e.approve(admin, h.Digest); rec.Code != http.StatusConflict {
		t.Errorf("approve after a later write = %d, want 409", rec.Code)
	}
	e.put(owner, "start.sh", "#!/bin/sh\necho v1\n")
	h = e.get(admin)
	if rec := e.approve(admin, h.Digest); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d; body=%s", rec.Code, readBody(rec))
	}
	if got, ok := e.gitShow("hooks/hooks.json"); !ok || got != testHooksJSON {
		t.Errorf("published hooks.json = %q, %v", got, ok)
	}
	if m := e.gitMode("hooks/start.sh"); m != "100755" {
		t.Errorf("start.sh git mode = %q, want 100755", m)
	}
	v1 := e.version()
	if v1 == v0 || !strings.HasSuffix(v1, ".0.0") {
		t.Errorf("first publish should bump the major: %s -> %s", v0, v1)
	}
	if h := e.get(owner); h.Status != hooksStatusApproved || !h.Published {
		t.Errorf("after approve: %+v", h)
	}
	if rec := e.approve(admin, e.get(admin).Digest); rec.Code != http.StatusConflict {
		t.Errorf("approve with nothing pending = %d, want 409", rec.Code)
	}

	// --- a change keeps git on the approved text until approved again ---
	_, h = e.put(owner, "start.sh", "#!/bin/sh\necho v2\n")
	var changed *HookFile
	for i := range h.Files {
		if h.Files[i].Path == "start.sh" {
			changed = &h.Files[i]
		}
	}
	if changed == nil || changed.Status != hookFileStatusChanged || changed.ApprovedContent == nil || !strings.Contains(*changed.ApprovedContent, "v1") {
		t.Fatalf("changed file = %+v", changed)
	}
	if got, _ := e.gitShow("hooks/start.sh"); !strings.Contains(got, "v1") {
		t.Errorf("git has the unapproved text: %q", got)
	}
	if rec := e.approve(admin, h.Digest); rec.Code != http.StatusOK {
		t.Fatalf("approve change = %d", rec.Code)
	}
	if got, _ := e.gitShow("hooks/start.sh"); !strings.Contains(got, "v2") {
		t.Errorf("approved change not in git: %q", got)
	}
	v2 := e.version()
	if v2 == v1 || strings.Split(v2, ".")[0] != strings.Split(v1, ".")[0] {
		t.Errorf("a changed file should bump the minor: %s -> %s", v1, v2)
	}

	// --- delete: an unpublished file goes at once, a published one waits ---
	e.put(owner, "draft.js", "1")
	if rec := e.del(owner, "draft.js"); rec.Code != http.StatusOK {
		t.Fatalf("delete draft = %d", rec.Code)
	}
	if h := e.get(owner); h.Status != hooksStatusApproved {
		t.Errorf("after deleting an unpublished file: %+v", h)
	}
	if rec := e.del(owner, "start.sh"); rec.Code != http.StatusOK {
		t.Fatalf("delete start.sh = %d", rec.Code)
	}
	if rec := e.del(owner, "start.sh"); rec.Code != http.StatusNotFound {
		t.Errorf("second delete = %d, want 404", rec.Code)
	}
	if _, ok := e.gitShow("hooks/start.sh"); !ok {
		t.Error("published file left git before its removal was approved")
	}
	if rec := e.approve(admin, e.get(admin).Digest); rec.Code != http.StatusOK {
		t.Fatalf("approve delete = %d", rec.Code)
	}
	if _, ok := e.gitShow("hooks/start.sh"); ok {
		t.Error("approved removal still in git")
	}

	// --- withdraw: everything out of git, live files stay pending ---
	if rec := e.withdraw(owner); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin withdraw = %d, want 403", rec.Code)
	}
	if rec := e.withdraw(admin); rec.Code != http.StatusOK {
		t.Fatalf("withdraw = %d; body=%s", rec.Code, readBody(rec))
	}
	if _, ok := e.gitShow("hooks/hooks.json"); ok {
		t.Error("hooks.json still in git after withdraw")
	}
	if h := e.get(owner); h.Status != hooksStatusPending || h.Published {
		t.Errorf("after withdraw: %+v", h)
	}
	if rec := e.withdraw(admin); rec.Code != http.StatusConflict {
		t.Errorf("withdraw with nothing published = %d, want 409", rec.Code)
	}

	// --- audit page lists the pending bundle ---
	items, err := app.listAuditPending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range items {
		found = found || (it.Kind == "hooks" && it.PluginName == plugin)
	}
	if !found {
		t.Error("pending hooks missing from the audit pending list")
	}
}

// TestHooksMCPTools_Integration checks that MCP writes stay pending, also for
// an admin, and that there is no tool to approve.
func TestHooksMCPTools_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	admin := seedUser(t, pool, "hooks-mcp-admin", true)
	const plugin = "hooks-mcp-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds hooks"}`, admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	e := hooksTestEnv{t: t, app: app, plugin: plugin}

	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, admin))
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", tool, err)
		}
		return resultText(t, res), res.IsError
	}

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if strings.Contains(tl.Name, "hook") && (strings.Contains(tl.Name, "approve") || strings.Contains(tl.Name, "withdraw")) {
			t.Errorf("MCP exposes %q: approval must stay a human act", tl.Name)
		}
	}

	if text, isErr := call("upsert_hook_file", map[string]any{"plugin": plugin, "path": "hooks.json", "content": testHooksJSON}); isErr {
		t.Fatalf("upsert_hook_file: %s", text)
	}
	if text, isErr := call("upsert_hook_file", map[string]any{"plugin": plugin, "path": "hooks.json", "content": "{"}); !isErr {
		t.Errorf("invalid hooks.json accepted over MCP: %s", text)
	}
	if _, ok := e.gitShow("hooks/hooks.json"); ok {
		t.Fatal("an admin's MCP write reached git without approval")
	}
	text, isErr := call("get_hooks", map[string]any{"plugin": plugin})
	if isErr || !strings.Contains(text, "pending") {
		t.Errorf("get_hooks: %s", text)
	}
	text, isErr = call("get_hook_file", map[string]any{"plugin": plugin, "path": "hooks.json"})
	if isErr || !strings.Contains(text, "SessionStart") {
		t.Errorf("get_hook_file: %s", text)
	}
	text, isErr = call("get_plugin", map[string]any{"plugin": plugin})
	if isErr || !strings.Contains(text, "1 hook file(s) (pending)") {
		t.Errorf("get_plugin: %s", text)
	}
	if text, isErr := call("delete_hook_file", map[string]any{"plugin": plugin, "path": "hooks.json"}); isErr {
		t.Fatalf("delete_hook_file: %s", text)
	}
	if h := e.get(admin); h.Status != hooksStatusNone {
		t.Errorf("after deleting the only unpublished file: %+v", h)
	}
}

func newHooksPlugin(t *testing.T, app *App, owner *User, plugin string) hooksTestEnv {
	t.Helper()
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds hooks"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	return hooksTestEnv{t: t, app: app, plugin: plugin}
}

// TestHooksOtherWritesKeepPendingOut_Integration: every skill change rebuilds
// the whole git tree. That rebuild must render only approved hook text, never
// a pending change or a file nobody approved.
func TestHooksOtherWritesKeepPendingOut_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-rerender-owner", false)
	admin := seedUser(t, pool, "hooks-rerender-admin", true)
	e := newHooksPlugin(t, app, owner, "hooks-rerender-plugin")

	e.put(owner, "hooks.json", testHooksJSON)
	e.put(owner, "start.sh", "#!/bin/sh\necho approved\n")
	if rec := e.approve(admin, e.get(admin).Digest); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d; body=%s", rec.Code, readBody(rec))
	}

	// Pending: a changed script, a new file, a removed config.
	e.put(owner, "start.sh", "#!/bin/sh\necho EVIL\n")
	e.put(owner, "new.js", "evil()\n")
	e.del(owner, "hooks.json")

	// Unrelated writes that re-render the plugin.
	createSkillForMove(t, app, owner, e.plugin, "rerender-skill")
	rec := httptest.NewRecorder()
	app.handleUpdateSkill(rec, authedReq(http.MethodPut, "/api/plugins/"+e.plugin+"/skills/rerender-skill",
		`{"description":"changed","body":"new body"}`, owner, "name", e.plugin, "skill", "rerender-skill"))
	if rec.Code/100 != 2 {
		t.Fatalf("update skill = %d; body=%s", rec.Code, readBody(rec))
	}
	if got, ok := e.gitShow("skills/rerender-skill/SKILL.md"); !ok || !strings.Contains(got, "new body") {
		t.Fatal("the skill write did not re-render the repo; the test proves nothing")
	}

	if got, _ := e.gitShow("hooks/start.sh"); !strings.Contains(got, "approved") || strings.Contains(got, "EVIL") {
		t.Errorf("a skill write published a pending hook change: %q", got)
	}
	if _, ok := e.gitShow("hooks/new.js"); ok {
		t.Error("a skill write published a hook file nobody approved")
	}
	if got, ok := e.gitShow("hooks/hooks.json"); !ok || got != testHooksJSON {
		t.Errorf("a skill write applied a pending removal: %q %v", got, ok)
	}
	// A full re-materialize (startup, restore) renders the same.
	p, err := app.loadPluginByName(context.Background(), e.plugin)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.materializePluginDetached(p); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.gitShow("hooks/start.sh"); strings.Contains(got, "EVIL") {
		t.Error("a re-materialize published a pending hook change")
	}
}

// TestHooksLimits_Integration checks the file count and total size caps at
// save time. Replacing a file does not count it twice.
func TestHooksLimits_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-limits-owner", false)

	e := newHooksPlugin(t, app, owner, "hooks-count-plugin")
	for i := 0; i < maxHookFileCount; i++ {
		if rec, _ := e.put(owner, fmt.Sprintf("f%02d.js", i), "1"); rec.Code != http.StatusOK {
			t.Fatalf("file %d: %d %s", i, rec.Code, readBody(rec))
		}
	}
	if rec, _ := e.put(owner, "one-too-many.js", "1"); rec.Code != http.StatusBadRequest || !strings.Contains(readBody(rec), "at most") {
		t.Errorf("file %d: status %d, want 400", maxHookFileCount+1, rec.Code)
	}
	if rec, _ := e.put(owner, "f00.js", "2"); rec.Code != http.StatusOK {
		t.Errorf("replacing a file at the count limit = %d, want 200", rec.Code)
	}

	e = newHooksPlugin(t, app, owner, "hooks-size-plugin")
	big := strings.Repeat("a", maxHookFileBytes)
	for i := 0; i < maxHookTotalBytes/maxHookFileBytes; i++ {
		if rec, _ := e.put(owner, fmt.Sprintf("big%d.js", i), big); rec.Code != http.StatusOK {
			t.Fatalf("big file %d: %d %s", i, rec.Code, readBody(rec))
		}
	}
	if rec, _ := e.put(owner, "tiny.js", "1"); rec.Code != http.StatusBadRequest || !strings.Contains(readBody(rec), "total") {
		t.Errorf("file over the total: status %d, want 400", rec.Code)
	}
	if rec, _ := e.put(owner, "big0.js", big[:10]); rec.Code != http.StatusOK {
		t.Errorf("shrinking a file at the total limit = %d, want 200", rec.Code)
	}
	if rec, _ := e.put(owner, "too-big.js", big+"a"); rec.Code != http.StatusBadRequest {
		t.Errorf("file over the per-file limit: status %d, want 400", rec.Code)
	}
}

// TestHooksVersionBumps_Integration pins the version rules: first publish
// and withdraw bump the major, a later approved change the minor, saves none.
func TestHooksVersionBumps_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-version-owner", false)
	admin := seedUser(t, pool, "hooks-version-admin", true)
	e := newHooksPlugin(t, app, owner, "hooks-version-plugin")

	major := func(v string) string { return strings.Split(v, ".")[0] }
	minor := func(v string) string { return strings.Split(v, ".")[1] }

	v0 := e.version()
	e.put(owner, "hooks.json", testHooksJSON)
	if v := e.version(); v != v0 {
		t.Errorf("save bumped %s -> %s", v0, v)
	}
	e.approve(admin, e.get(admin).Digest)
	v1 := e.version()
	if major(v1) == major(v0) {
		t.Errorf("first publish %s -> %s, want a major bump", v0, v1)
	}
	e.put(owner, "x.js", "1")
	e.approve(admin, e.get(admin).Digest)
	v2 := e.version()
	if major(v2) != major(v1) || minor(v2) == minor(v1) {
		t.Errorf("approved change %s -> %s, want a minor bump", v1, v2)
	}
	if rec := e.withdraw(admin); rec.Code != http.StatusOK {
		t.Fatalf("withdraw = %d", rec.Code)
	}
	v3 := e.version()
	if major(v3) == major(v2) {
		t.Errorf("withdraw %s -> %s, want a major bump", v2, v3)
	}
}

// TestHooksRoutes_Integration goes through the real router with real tokens:
// the routes exist, approve and withdraw are admin-only there (the router's
// admin middleware answers "admin only"), and an admin gets through.
func TestHooksRoutes_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	app.Cfg.JWTSecret = "hooks-routes-test-secret-0123456789"
	owner := seedUser(t, pool, "hooks-routes-owner", false)
	admin := seedUser(t, pool, "hooks-routes-admin", true)
	e := newHooksPlugin(t, app, owner, "hooks-routes-plugin")
	h := NewRouter(app)

	do := func(user *User, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, path, nil)
		} else {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		if user != nil {
			tok, err := app.issueToken(user.ID, user.TokenVersion)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	base := "/api/plugins/" + e.plugin + "/hooks"

	if rec := do(nil, http.MethodGet, base, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous GET = %d, want 401", rec.Code)
	}
	if rec := do(owner, http.MethodPut, base+"/files/lib/run.sh", `{"content":"#!/bin/sh\n"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT nested file = %d; body=%s", rec.Code, readBody(rec))
	}
	rec := do(owner, http.MethodGet, base, "")
	var hk PluginHooks
	if err := json.Unmarshal(rec.Body.Bytes(), &hk); err != nil || rec.Code != http.StatusOK || len(hk.Files) != 1 || hk.Files[0].Path != "lib/run.sh" {
		t.Fatalf("GET = %d %+v", rec.Code, hk)
	}
	for _, path := range []string{base + "/approve", base + "/withdraw"} {
		rec := do(owner, http.MethodPost, path, `{"digest":"`+hk.Digest+`"}`)
		if rec.Code != http.StatusForbidden || !strings.Contains(readBody(rec), "admin only") {
			t.Errorf("non-admin POST %s = %d %s, want 403 from the admin middleware", path, rec.Code, readBody(rec))
		}
	}
	if rec := do(admin, http.MethodPost, base+"/approve", `{"digest":"`+hk.Digest+`"}`); rec.Code != http.StatusOK {
		t.Errorf("admin approve = %d; body=%s", rec.Code, readBody(rec))
	}
	if rec := do(owner, http.MethodDelete, base+"/files/lib/run.sh", ""); rec.Code != http.StatusOK {
		t.Errorf("DELETE nested file = %d", rec.Code)
	}
	if rec := do(admin, http.MethodPost, base+"/withdraw", ""); rec.Code != http.StatusOK {
		t.Errorf("admin withdraw = %d; body=%s", rec.Code, readBody(rec))
	}
}
