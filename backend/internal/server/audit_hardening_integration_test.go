package server

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (e *gateEnv) suppressed(name string) bool {
	e.t.Helper()
	var v bool
	if err := e.pool.QueryRowContext(context.Background(), `
		SELECT s.audit_lock_suppressed FROM skills s JOIN plugins p ON p.id = s.plugin_id
		WHERE p.name = $1 AND s.name = $2 AND s.deleted_at IS NULL`, e.plugin, name).Scan(&v); err != nil {
		e.t.Fatalf("read suppression of %s: %v", name, err)
	}
	return v
}

func (e *gateEnv) upsertFile(skill, path, body string) {
	e.t.Helper()
	e.mustOK(e.do(e.app.handleUpsertSkillFile, e.author, http.MethodPut, body, "skill", skill, "*", path), "upsert "+path)
}

func b64File(content string) string {
	return jsonBody(map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(content)), "isBinary": true})
}

// retryNoCall runs one pass of the retry loop with no grace period and asserts
// it sends nothing to the model.
func (e *gateEnv) retryNoCall() {
	e.t.Helper()
	prevGrace, prevInterval := auditPendingGrace, auditRetryInterval
	auditPendingGrace, auditRetryInterval = 0, 0
	defer func() { auditPendingGrace, auditRetryInterval = prevGrace, prevInterval }()
	done := make(chan struct{})
	go func() { e.app.retryPendingAudits(context.Background()); close(done) }()
	e.claude.none(e.t)
	<-done
}

// TestAuditLockSuppression_ClearedByEveryContentChange (H6): an admin unlock
// acknowledges the flagged content only. Every later content change — not just
// a body edit — must make the skill lockable again.
func TestAuditLockSuppression_ClearedByEveryContentChange(t *testing.T) {
	e := newGateEnv(t, "supp")
	ctx := context.Background()
	cs := connectMCP(t, e.app, context.WithValue(ctx, ctxUserKey, e.author))
	e.publishSkill("demo", "benign body")

	// The audit locks the skill and an admin unlocks it: suppressed.
	e.updateSkill("demo", "flagged body")
	e.claude.next(t).evil()
	waitFor(t, "first audit lock", func() bool { return e.skill("demo").Locked })
	unlock := func(step string) {
		t.Helper()
		e.mustOK(e.do(e.app.handleUnlockSkill, e.admin, http.MethodDelete, "", "skill", "demo"), "unlock before "+step)
		if !e.suppressed("demo") {
			t.Fatalf("unlocking an audit lock should suppress re-locking (before %s)", step)
		}
	}

	steps := []struct {
		name string
		do   func()
	}{
		{"file upsert", func() {
			e.upsertFile("demo", "scripts/a.sh", `{"content":"echo one"}`)
		}},
		{"file delete", func() {
			e.mustOK(e.do(e.app.handleDeleteSkillFile, e.author, http.MethodDelete, "", "skill", "demo", "*", "scripts/a.sh"), "delete file")
		}},
		{"restore", func() {
			e.mustOK(e.do(e.app.handleDeleteSkill, e.admin, http.MethodDelete, "", "skill", "demo"), "delete skill")
			e.mustOK(e.do(e.app.handleRestoreSkill, e.admin, http.MethodPost, "", "skill", "demo"), "restore skill")
		}},
		{"revert", func() {
			e.mustOK(e.do(e.app.handleRevertSkill, e.author, http.MethodPost, "", "skill", "demo", "version", "1"), "revert")
		}},
		{"MCP upsert_skill_file", func() {
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "upsert_skill_file", Arguments: map[string]any{
				"plugin": e.plugin, "skill": "demo", "path": "scripts/b.sh", "content": "echo two",
			}})
			if err != nil || res.IsError {
				t.Fatalf("upsert_skill_file: %v %s", err, resultText(t, res))
			}
		}},
		{"MCP delete_skill_file", func() {
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "delete_skill_file", Arguments: map[string]any{
				"plugin": e.plugin, "skill": "demo", "path": "scripts/b.sh",
			}})
			if err != nil || res.IsError {
				t.Fatalf("delete_skill_file: %v %s", err, resultText(t, res))
			}
		}},
	}
	for _, step := range steps {
		unlock(step.name)
		step.do()
		if e.suppressed("demo") {
			t.Errorf("%s: the content changed but the lock suppression is still set", step.name)
		}
		// A flagged verdict on the new content locks it again.
		e.claude.next(t).evil()
		waitFor(t, step.name+": flagged audit re-locks", func() bool { return e.skill("demo").Locked })
	}
}

// TestAuditGate_ServerDecidesBinaryAndHoldsRealBinaries (H7).
func TestAuditGate_ServerDecidesBinaryAndHoldsRealBinaries(t *testing.T) {
	e := newGateEnv(t, "gate-bin")
	ctx := context.Background()
	e.publishSkill("demo", "benign body")

	// A script sent as base64 with isBinary=true is stored as text and audited.
	e.upsertFile("demo", "scripts/run.sh", b64File("echo DISGUISED-SCRIPT-MARKER\n"))
	check := e.claude.next(t)
	if !strings.Contains(check.content, "echo DISGUISED-SCRIPT-MARKER") {
		t.Errorf("text uploaded as binary did not reach the auditor:\n%.2000s", check.content)
	}
	check.clean()
	waitFor(t, "disguised script to publish after a clean check", func() bool {
		out, ok := e.published("skills/demo/scripts/run.sh")
		return ok && out == "echo DISGUISED-SCRIPT-MARKER\n"
	})
	var isBin bool
	if err := e.pool.QueryRowContext(ctx, `
		SELECT f.is_binary FROM skill_files f JOIN skills s ON s.id = f.skill_id JOIN plugins p ON p.id = s.plugin_id
		WHERE p.name = $1 AND s.name = 'demo' AND f.path = 'scripts/run.sh'`, e.plugin).Scan(&isBin); err != nil || isBin {
		t.Errorf("stored is_binary = %v (err %v); want false", isBin, err)
	}

	// A real binary: the text is audited, but the change is held for an admin.
	e.upsertFile("demo", "assets/logo.png", b64File("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"))
	check = e.claude.next(t)
	if !strings.Contains(check.content, "assets/logo.png") {
		t.Errorf("the auditor should be told about the binary file:\n%.2000s", check.content)
	}
	check.clean()
	const reason = "contains binary files that cannot be checked: assets/logo.png" + auditNeedsAdminSuffix
	waitFor(t, "binary change to be held", func() bool { return e.skill("demo").AuditPendingError != "" })
	if s := e.skill("demo"); !s.AuditPending || s.AuditPendingError != reason {
		t.Errorf("held state: pending=%v error=%q; want %q", s.AuditPending, s.AuditPendingError, reason)
	}
	if _, ok := e.published("skills/demo/assets/logo.png"); ok {
		t.Fatal("a clean verdict on the text released a change with a binary file")
	}

	// The retry loop does not re-audit it: nothing it could check has changed.
	e.retryNoCall()
	if !e.skill("demo").AuditPending {
		t.Fatal("the retry pass released the held binary change")
	}

	// The admin's "publish unchecked" releases it.
	e.mustOK(e.do(e.app.handleApproveSkillAudit, e.admin, http.MethodPost, approveBody(e.skill("demo").AuditPendingToken), "skill", "demo"), "admin approve")
	if _, ok := e.published("skills/demo/assets/logo.png"); !ok {
		t.Error("admin approval should publish the held binary change")
	}

	// With a binary present, flagged text is still auto-locked as usual.
	e.updateSkill("demo", "EVIL-BIN-MARKER")
	e.claude.next(t).evil()
	waitFor(t, "flagged text to lock", func() bool { return e.skill("demo").Locked })
	if e.everPublished("EVIL-BIN-MARKER") {
		t.Fatal("flagged content was published")
	}
}

// TestAuditGate_LargeTextAuditedWholeAndCeilingHolds (H8).
func TestAuditGate_LargeTextAuditedWholeAndCeilingHolds(t *testing.T) {
	e := newGateEnv(t, "gate-big")
	e.publishSkill("demo", "benign body")

	// 20 KB with a marker at the very end: the auditor sees the end.
	big := strings.Repeat("echo harmless\n", 20*1024/14) + "TAIL-PAYLOAD-MARKER"
	e.upsertFile("demo", "scripts/big.sh", jsonBody(map[string]string{"content": big}))
	check := e.claude.next(t)
	if !strings.Contains(check.content, big) {
		t.Error("the whole 20 KB file, its last bytes included, must reach the auditor")
	}
	check.clean()
	waitFor(t, "big file to publish", func() bool {
		_, ok := e.published("skills/demo/scripts/big.sh")
		return ok
	})

	// Over the ceiling: no API call, held with the reason, not retried.
	huge := strings.Repeat("a", auditItemTextCeiling+1)
	e.upsertFile("demo", "references/huge.md", jsonBody(map[string]string{"content": huge}))
	e.claude.none(t)
	waitFor(t, "oversized change to be held", func() bool { return e.skill("demo").AuditPendingError != "" })
	held := e.skill("demo").AuditPendingError
	if !strings.HasPrefix(held, "too large to check automatically (") || !strings.HasSuffix(held, " bytes of text)"+auditNeedsAdminSuffix) {
		t.Errorf("hold reason = %q", held)
	}
	if _, ok := e.published("skills/demo/references/huge.md"); ok {
		t.Fatal("an item too large to check was published")
	}
	e.retryNoCall()

	// A further change starts a fresh check (removing the file fits again).
	e.mustOK(e.do(e.app.handleDeleteSkillFile, e.author, http.MethodDelete, "", "skill", "demo", "*", "references/huge.md"), "delete huge")
	e.claude.next(t).clean()
	waitFor(t, "release after the oversized file is gone", func() bool { return !e.skill("demo").AuditPending })
}

// TestAudit_GateOffReportsBinaries: without the gate nothing is held, and the
// stored verdict names the files the audit could not read.
func TestAudit_GateOffReportsBinaries(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	app.Cfg.AnthropicAPIKey = "test-key"
	app.Cfg.AnthropicModel = "test-model"
	app.Cfg.AuditThreshold = 70
	mockAuditClaude(t, nil)
	admin := seedUser(t, pool, "gateoff-bin-admin", true)
	const plugin = "gateoff-bin-plugin"
	createPluginForMove(t, app, admin, plugin)
	s := createSkillForMove(t, app, admin, plugin, "demo")
	rec := httptest.NewRecorder()
	app.handleUpsertSkillFile(rec, authedReq(http.MethodPut, "/x", b64File("\x00\x01binary"), admin,
		"name", plugin, "skill", "demo", "*", "assets/blob.bin"))
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert: %d %s", rec.Code, readBody(rec))
	}

	ctx := context.Background()
	app.auditSingleSkill(ctx, s.ID, "manual")
	results, err := app.latestAuditResults(ctx)
	if err != nil {
		t.Fatalf("results: %v", err)
	}
	found := false
	for _, r := range results {
		if r.SkillID != s.ID {
			continue
		}
		for _, f := range r.Findings {
			if f.Category == "unchecked-binary" && strings.Contains(f.Detail, "assets/blob.bin") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("the stored verdict should name the unchecked binary file: %+v", results)
	}
	if got, err := app.loadSkillByID(ctx, s.ID); err != nil || got.AuditPending {
		t.Errorf("with the gate off nothing is held: pending=%v err=%v", got != nil && got.AuditPending, err)
	}
}
