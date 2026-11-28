package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/db"
)

const (
	ucHooksJSON = `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "sh", "args": ["-c", "${user_config.cmd}"]}]}]}}`
	ucA         = `{"cmd":{"type":"string","title":"Command","description":"what the hook runs","default":"echo A"}}`
	ucB         = `{"cmd":{"type":"string","title":"Command","description":"what the hook runs","default":"echo B"}}`
	ucC         = `{"cmd":{"type":"string","title":"Command","description":"what the hook runs","default":"echo C"}}`
)

func newUCPlugin(t *testing.T, app *App, owner *User, plugin, userConfig string) hooksTestEnv {
	t.Helper()
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds hooks","userConfig":`+userConfig+`}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	return hooksTestEnv{t: t, app: app, plugin: plugin}
}

// setUserConfig changes the userConfig through PUT /api/plugins/{name}.
func (e hooksTestEnv) setUserConfig(user *User, userConfig string) Plugin {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/api/plugins/"+e.plugin,
		`{"description":"holds hooks","userConfig":`+userConfig+`}`, user, "name", e.plugin))
	if rec.Code != http.StatusOK {
		e.t.Fatalf("update plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	var p Plugin
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e hooksTestEnv) getPlugin(user *User) map[string]json.RawMessage {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.app.handleGetPlugin(rec, authedReq(http.MethodGet, "/api/plugins/"+e.plugin, "", user, "name", e.plugin))
	if rec.Code != http.StatusOK {
		e.t.Fatalf("get plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e hooksTestEnv) gitManifest() string {
	e.t.Helper()
	s, ok := e.gitShow(".claude-plugin/plugin.json")
	if !ok {
		e.t.Fatal("plugin.json not in git")
	}
	return s
}

func (e hooksTestEnv) snapshot() sql.NullString {
	e.t.Helper()
	var s sql.NullString
	if err := e.app.DB.QueryRowContext(context.Background(),
		`SELECT hooks_approved_user_config FROM plugins WHERE name = $1`, e.plugin).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// TestHooksUserConfigReview_Integration: userConfig is part of the reviewed
// hooks bundle. After approval, an owner's userConfig change is saved but
// git keeps the approved userConfig until an admin approves again.
func TestHooksUserConfigReview_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-uc-owner", false)
	admin := seedUser(t, pool, "hooks-uc-admin", true)
	e := newUCPlugin(t, app, owner, "hooks-uc-plugin", ucA)

	// Only pending hook files: nothing can read the values, so the live
	// userConfig is in git; the review lists it as part of the approve.
	e.put(owner, "hooks.json", ucHooksJSON)
	h := e.get(admin)
	if h.UserConfig == nil || h.UserConfig.Approved != nil || h.UserConfig.Status != hooksUserConfigChanged || *h.UserConfig.Live != ucA {
		t.Fatalf("never approved userConfig state = %+v", h.UserConfig)
	}
	if !strings.Contains(e.gitManifest(), "echo A") {
		t.Fatal("live userConfig not published while no hooks are")
	}
	e.mustOK(e.approve(admin, h.Digest), "approve A")
	if !strings.Contains(e.gitManifest(), "echo A") {
		t.Error("git plugin.json lost default A after approve")
	}
	if s := e.snapshot(); !s.Valid || s.String != ucA {
		t.Fatalf("snapshot after approve = %+v, want A", s)
	}
	hooksJSONBefore, _ := e.gitShow("hooks/hooks.json")
	v1 := e.version()
	approvedDigest := e.get(admin).Digest

	// The owner (not an admin) changes the default to B.
	p := e.setUserConfig(owner, ucB)
	if !p.UserConfigPendingHooksReview || !strings.Contains(string(p.UserConfig), "echo B") {
		t.Errorf("update response: pending=%v userConfig=%s", p.UserConfigPendingHooksReview, p.UserConfig)
	}
	if m := e.gitManifest(); !strings.Contains(m, "echo A") || strings.Contains(m, "echo B") {
		t.Errorf("unapproved userConfig reached git:\n%s", m)
	}
	if got, _ := e.gitShow("hooks/hooks.json"); got != hooksJSONBefore {
		t.Error("hooks.json in git changed")
	}
	if v := e.version(); v != v1 {
		t.Errorf("a held userConfig change bumped the version: %s -> %s", v1, v)
	}
	h = e.get(admin)
	if h.Status != hooksStatusPending || h.UserConfig == nil || h.UserConfig.Status != hooksUserConfigChanged ||
		h.UserConfig.Approved == nil || *h.UserConfig.Approved != ucA || *h.UserConfig.Live != ucB {
		t.Fatalf("hooks after the userConfig change: status=%s uc=%+v", h.Status, h.UserConfig)
	}
	for _, f := range h.Files {
		if f.Status != hookFileStatusApproved {
			t.Errorf("file %s turned %s; only the userConfig changed", f.Path, f.Status)
		}
	}
	gp := e.getPlugin(owner)
	if !strings.Contains(string(gp["userConfig"]), "echo B") || string(gp["userConfigPendingHooksReview"]) != "true" {
		t.Errorf("plugin GET: userConfig=%s pending=%s", gp["userConfig"], gp["userConfigPendingHooksReview"])
	}

	// The digest the admin approved before does not cover B.
	if rec := e.approve(admin, approvedDigest); rec.Code != http.StatusConflict {
		t.Errorf("approve with the old digest = %d, want 409", rec.Code)
	}
	e.mustOK(e.approve(admin, h.Digest), "approve B")
	if m := e.gitManifest(); !strings.Contains(m, "echo B") {
		t.Errorf("approved userConfig not in git:\n%s", m)
	}
	if s := e.snapshot(); !s.Valid || s.String != ucB {
		t.Errorf("snapshot after approve = %+v, want B", s)
	}
	v2 := e.version()
	if v2 == v1 || strings.Split(v2, ".")[0] != strings.Split(v1, ".")[0] {
		t.Errorf("approving a userConfig change should bump the minor: %s -> %s", v1, v2)
	}
	if h := e.get(admin); h.Status != hooksStatusApproved || h.UserConfig.Status != hooksUserConfigUnchanged {
		t.Errorf("after approve: %+v %+v", h, h.UserConfig)
	}
	if string(e.getPlugin(owner)["userConfigPendingHooksReview"]) != "false" {
		t.Error("plugin still reports a pending userConfig")
	}

	// A held change, then a withdraw: no hooks published, so the live
	// userConfig is published again and the snapshot is gone.
	e.setUserConfig(owner, ucC)
	e.mustOK(e.withdraw(admin), "withdraw")
	if m := e.gitManifest(); !strings.Contains(m, "echo C") {
		t.Errorf("live userConfig not published after withdraw:\n%s", m)
	}
	if s := e.snapshot(); s.Valid {
		t.Errorf("snapshot after withdraw = %q, want NULL", s.String)
	}
	// With nothing published a userConfig change is published at once again.
	before := e.version()
	if p := e.setUserConfig(owner, ucA); p.UserConfigPendingHooksReview {
		t.Error("userConfig reported held while no hooks are published")
	}
	if !strings.Contains(e.gitManifest(), "echo A") || e.version() == before {
		t.Error("userConfig change without published hooks was not published with a bump")
	}
	// The next approve snapshots what the admin reviewed.
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve again")
	if s := e.snapshot(); !s.Valid || s.String != ucA {
		t.Errorf("snapshot after re-approve = %+v, want A", s)
	}
}

// TestHooksUserConfigNoHooks_Integration: a plugin without hook files is
// unaffected: userConfig changes publish at once, the hooks state is none.
func TestHooksUserConfigNoHooks_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-uc-nohooks-owner", false)
	e := newUCPlugin(t, app, owner, "hooks-uc-nohooks", ucA)
	v0 := e.version()
	if p := e.setUserConfig(owner, ucB); p.UserConfigPendingHooksReview {
		t.Error("plugin without hooks reports a held userConfig")
	}
	if !strings.Contains(e.gitManifest(), "echo B") {
		t.Error("userConfig change not published")
	}
	if v := e.version(); v == v0 {
		t.Error("userConfig change did not bump the version")
	}
	h := e.get(owner)
	if h.Status != hooksStatusNone || h.UserConfig != nil || h.Digest != hooksDigest(nil) {
		t.Errorf("hooks state of a plugin without hooks: %+v", h)
	}
}

// TestHooksUserConfigScan_Integration: the scan reads the userConfig and its
// verdict is bound to the digest that covers it; a userConfig change needs a
// new verdict. The sweep scans the published state (with the approved
// userConfig) and does not withdraw because a held change is pending.
func TestHooksUserConfigScan_Integration(t *testing.T) {
	app, owner, admin := auditTestApp(t)
	ctx := context.Background()
	e := newUCPlugin(t, app, owner, "hooks-uc-scan", ucA)
	e.put(owner, "hooks.json", ucHooksJSON)
	app.Cfg.AuditOnChange = true
	p, err := app.loadPluginByName(ctx, e.plugin)
	if err != nil {
		t.Fatal(err)
	}
	app.runLiveHookAudit(ctx, p.ID)
	h := e.get(admin)
	if h.Audit == nil || h.Audit.RiskScore != 0 || h.Audit.Digest != h.Digest {
		t.Fatalf("clean verdict missing: %+v", h.Audit)
	}
	e.mustOK(e.approve(admin, h.Digest), "approve clean")

	// Changed while on-change scans are off: the clean verdict is for the
	// old digest and no longer counts.
	app.Cfg.AuditOnChange = false
	e.setUserConfig(owner, strings.Replace(ucA, "echo A", "EVIL", 1))
	app.Cfg.AuditOnChange = true
	h = e.get(admin)
	if h.Audit != nil {
		t.Fatalf("old verdict still shown for the new state: %+v", h.Audit)
	}
	rec := e.approve(admin, h.Digest)
	if body := readBody(rec); rec.Code != http.StatusConflict || !strings.Contains(body, "not finished") {
		t.Fatalf("approve without a verdict for the new digest = %d %s", rec.Code, body)
	}
	// The scan sees the userConfig: the fake model flags the EVIL default.
	app.runLiveHookAudit(ctx, p.ID)
	h = e.get(admin)
	if h.Audit == nil || h.Audit.RiskScore < 70 || h.Audit.Digest != h.Digest || h.Audit.Scope != hookAuditScopePending {
		t.Fatalf("userConfig not scanned for the new digest: %+v", h.Audit)
	}

	// The sweep scans what git holds (the approved userConfig): clean, kept.
	app.auditPublishedHooks(ctx, "manual")
	if _, ok := e.gitShow("hooks/hooks.json"); !ok {
		t.Fatal("sweep withdrew a clean published bundle because of a held userConfig change")
	}
	if m := e.gitManifest(); strings.Contains(m, "EVIL") {
		t.Fatal("held userConfig reached git")
	}
	// A userConfig write with on-change scans on schedules a scan itself.
	e.setUserConfig(owner, ucB)
	app.WaitOnChangeAudits()
	if h := e.get(admin); h.Audit == nil || h.Audit.Digest != h.Digest || h.Audit.RiskScore != 0 {
		t.Errorf("userConfig write did not schedule a scan of the new state: %+v", h.Audit)
	}
}

// TestHooksUserConfigMCP_Integration: get_hooks shows the userConfig state,
// get_plugin keeps the live text and flags the held change, update_plugin
// says the change is held.
func TestHooksUserConfigMCP_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-uc-mcp-owner", false)
	admin := seedUser(t, pool, "hooks-uc-mcp-admin", true)
	e := newUCPlugin(t, app, owner, "hooks-uc-mcp", ucA)
	e.put(owner, "hooks.json", ucHooksJSON)
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve")

	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	call := func(tool string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		text := resultText(t, res)
		if res.IsError {
			t.Fatalf("%s: %s", tool, text)
		}
		return text
	}
	text := call("update_plugin", map[string]any{"plugin": e.plugin, "userConfig": ucB})
	if !strings.Contains(text, "not published yet") {
		t.Errorf("update_plugin result does not say the change is held: %s", text)
	}
	text = call("get_plugin", map[string]any{"plugin": e.plugin})
	if !strings.Contains(text, `"userConfigPendingHooksReview": true`) || !strings.Contains(text, "echo B") {
		t.Errorf("get_plugin: %s", text)
	}
	text = call("get_hooks", map[string]any{"plugin": e.plugin})
	if !strings.Contains(text, "userConfig changed") || !strings.Contains(text, `"status": "changed"`) ||
		!strings.Contains(text, "echo A") || !strings.Contains(text, "echo B") {
		t.Errorf("get_hooks: %s", text)
	}
	if !strings.Contains(e.gitManifest(), "echo A") {
		t.Error("MCP userConfig change reached git")
	}
}

// TestHooksUserConfigMigration_Integration: the 0026 backfill grandfathers a
// published bundle's userConfig, and a later boot never overwrites a
// snapshot.
func TestHooksUserConfigMigration_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-uc-mig-owner", false)
	admin := seedUser(t, pool, "hooks-uc-mig-admin", true)
	pub := newUCPlugin(t, app, owner, "hooks-uc-mig-pub", ucA)
	pub.put(owner, "hooks.json", ucHooksJSON)
	pub.mustOK(pub.approve(admin, pub.get(admin).Digest), "approve")
	pending := newUCPlugin(t, app, owner, "hooks-uc-mig-pending", ucA)
	pending.put(owner, "hooks.json", ucHooksJSON)

	// As before the column existed.
	if _, err := pool.Exec(`UPDATE plugins SET hooks_approved_user_config = NULL WHERE name IN ($1, $2)`, pub.plugin, pending.plugin); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(pool); err != nil {
		t.Fatal(err)
	}
	if s := pub.snapshot(); !s.Valid || s.String != ucA {
		t.Errorf("backfill: snapshot = %+v, want the published userConfig", s)
	}
	if s := pending.snapshot(); s.Valid {
		t.Errorf("backfill snapshotted a plugin without published hooks: %q", s.String)
	}
	// A later change waits for review; the next boot must keep the snapshot.
	pub.setUserConfig(owner, ucB)
	if err := db.Migrate(pool); err != nil {
		t.Fatal(err)
	}
	if s := pub.snapshot(); !s.Valid || s.String != ucA {
		t.Errorf("second migration overwrote the snapshot: %+v", s)
	}
	if h := pub.get(admin); h.Status != hooksStatusPending {
		t.Errorf("held change no longer pending after the second migration: %s", h.Status)
	}
}

// TestHooksOutsideRefs_Integration: hook files may not run or import files
// outside hooks/. REST and MCP writes are refused; a bundle stored before the
// rule cannot be approved, but an approved one stays published.
func TestHooksOutsideRefs_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "hooks-refs-owner", false)
	admin := seedUser(t, pool, "hooks-refs-admin", true)
	e := newHooksPlugin(t, app, owner, "hooks-refs-plugin")
	ctx := context.Background()

	outside := `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "bash \"${CLAUDE_PLUGIN_ROOT}/skills/x/scripts/run.sh\""}]}]}}`
	rec, _ := e.put(owner, "hooks.json", outside)
	if body := readBody(rec); rec.Code != http.StatusBadRequest || !strings.Contains(body, "hooks/hooks.json line 1") ||
		!strings.Contains(body, "points outside hooks/") {
		t.Errorf("REST write of an outside reference = %d %s", rec.Code, body)
	}
	if rec, _ := e.put(owner, "band/a.ts", "import x from '../../skills/x/a.js'\n"); rec.Code != http.StatusBadRequest ||
		!strings.Contains(readBody(rec), "outside hooks/") {
		t.Errorf("REST write of an outside import = %d", rec.Code)
	}

	cs := connectMCP(t, app, context.WithValue(ctx, ctxUserKey, owner))
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "upsert_hook_file",
		Arguments: map[string]any{"plugin": e.plugin, "path": "run.sh", "content": "#!/bin/sh\ncd \"$CLAUDE_PLUGIN_ROOT\" && ./skills/x.sh\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if text := resultText(t, res); !res.IsError || !strings.Contains(text, "hooks/run.sh line 2") {
		t.Errorf("MCP write of a bare root reference: isError=%v %s", res.IsError, text)
	}

	// Stored before the rule (written straight to the table).
	p, err := app.loadPluginByName(ctx, e.plugin)
	if err != nil {
		t.Fatal(err)
	}
	e.put(owner, "hooks.json", testHooksJSON)
	if _, err := pool.Exec(`INSERT INTO hook_files (plugin_id, path, content) VALUES ($1, 'start.sh', $2)`,
		p.ID, "#!/bin/sh\nexec \"${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh\"\n"); err != nil {
		t.Fatal(err)
	}
	rec = e.approve(admin, e.get(admin).Digest)
	if body := readBody(rec); rec.Code != http.StatusConflict || !strings.Contains(body, "hooks/start.sh line 2") {
		t.Fatalf("approve of a stored outside reference = %d %s", rec.Code, body)
	}
	if _, ok := e.gitShow("hooks/start.sh"); ok {
		t.Fatal("refused bundle reached git")
	}

	// Already approved before the rule: stays published (no auto-withdraw),
	// but a restore of that version is refused.
	if _, err := pool.Exec(`UPDATE hook_files SET content = $2 WHERE plugin_id = $1 AND path = 'start.sh'`,
		p.ID, "#!/bin/sh\necho fine\n"); err != nil {
		t.Fatal(err)
	}
	e.mustOK(e.approve(admin, e.get(admin).Digest), "approve fixed bundle")
	legacy := "#!/bin/sh\nexec \"${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh\"\n"
	if _, err := pool.Exec(`UPDATE hook_files SET content = $2, approved_content = $2 WHERE plugin_id = $1 AND path = 'start.sh'`,
		p.ID, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE hook_version_files SET content = $1 WHERE path = 'start.sh' AND version_id IN
		(SELECT id FROM hook_versions WHERE plugin_id = $2)`, legacy, p.ID); err != nil {
		t.Fatal(err)
	}
	app.republishHooks(p)
	if got, ok := e.gitShow("hooks/start.sh"); !ok || !strings.Contains(got, "skills/x/run.sh") {
		t.Error("an approved bundle was withdrawn by the new rule")
	}
	e.put(owner, "start.sh", "#!/bin/sh\necho other\n")
	rec = e.restore(owner, 1)
	if body := readBody(rec); rec.Code != http.StatusBadRequest || !strings.Contains(body, "points outside hooks/") {
		t.Errorf("restore of a version with an outside reference = %d %s", rec.Code, body)
	}
}
