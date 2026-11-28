package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"marketplace/internal/semver"
)

// dbVersion is the plugin's version as stored.
func (e *gateEnv) dbVersion() string {
	e.t.Helper()
	var v string
	if err := e.pool.QueryRowContext(context.Background(),
		`SELECT version FROM plugins WHERE name = $1`, e.plugin).Scan(&v); err != nil {
		e.t.Fatalf("read plugin version: %v", err)
	}
	return v
}

// gitVersion is the version in the published plugin.json.
func (e *gateEnv) gitVersion() string {
	out, ok := e.published(".claude-plugin/plugin.json")
	if !ok {
		return ""
	}
	var m struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal([]byte(out), &m)
	return m.Version
}

// expectVersion waits until both the database and the published plugin.json
// carry want. The git half can trail the database by a moment when a check's
// verdict triggered the publish.
func (e *gateEnv) expectVersion(what, want string) {
	e.t.Helper()
	waitFor(e.t, what+": version "+want+" in the database and in plugin.json", func() bool {
		return e.dbVersion() == want && e.gitVersion() == want
	})
}

// versionLess reports whether a < b as semver.
func versionLess(a, b string) bool {
	a1, a2, a3 := semver.Parse(a)
	b1, b2, b3 := semver.Parse(b)
	if a1 != b1 {
		return a1 < b1
	}
	if a2 != b2 {
		return a2 < b2
	}
	return a3 < b3
}

// TestStateChangesBumpVersion_Integration: every change of what git serves
// that is not a content write (lock, unlock, auto-lock, release by a clean
// verdict or by an admin) bumps the plugin version, so installed clients pull
// it. Clients only update when the version changes.
func TestStateChangesBumpVersion_Integration(t *testing.T) {
	e := newGateEnv(t, "bump-state")
	const md = "skills/demo/SKILL.md"

	// A second skill first, so adds and deletes of "demo" are not the
	// plugin's first skill (which the bump rules exempt).
	e.publishSkill("other", "other body")
	e.publishSkill("demo", "version one")
	v := e.dbVersion()
	e.expectVersion("after publish", v)

	// --- manual lock: major, like deleting the skill ---
	e.mustOK(e.do(e.app.handleLockSkill, e.admin, http.MethodPost, `{"reason":"review"}`, "skill", "demo"), "lock")
	want := semver.Bump(v, semver.BumpMajor)
	e.expectVersion("manual lock", want)
	if _, ok := e.published(md); ok {
		t.Fatal("a locked skill is still in git")
	}
	v = want

	// --- manual unlock: major, like adding it ---
	e.mustOK(e.do(e.app.handleUnlockSkill, e.admin, http.MethodDelete, "", "skill", "demo"), "unlock")
	want = semver.Bump(v, semver.BumpMajor)
	e.expectVersion("manual unlock", want)
	if _, ok := e.published(md); !ok {
		t.Fatal("an unlocked skill is not back in git")
	}
	v = want

	// A second unlock finds nothing to do, and bumps nothing.
	if rec := e.do(e.app.handleUnlockSkill, e.admin, http.MethodDelete, "", "skill", "demo"); rec.Code != http.StatusConflict {
		t.Errorf("unlock of an unlocked skill = %d, want 409", rec.Code)
	}
	if got := e.dbVersion(); got != v {
		t.Errorf("a refused unlock changed the version %s -> %s", v, got)
	}

	// --- release by a clean verdict: patch at release time ---
	e.updateSkill("demo", "version two")
	saved := e.dbVersion() // the save bumps too, as before
	if !versionLess(v, saved) {
		t.Errorf("the save did not bump: %s -> %s", v, saved)
	}
	e.claude.next(t).clean()
	want = semver.Bump(saved, semver.BumpPatch)
	e.expectVersion("release by a clean verdict", want)
	if out, _ := e.published(md); !strings.Contains(out, "version two") {
		t.Fatalf("the released content is not in git:\n%s", out)
	}
	v = want

	// --- release by an admin approve: patch at release time ---
	e.updateSkill("demo", "version three")
	e.claude.next(t).fail()
	waitFor(t, "hold", func() bool { return e.skill("demo").AuditPendingError != "" })
	saved = e.dbVersion()
	e.mustOK(e.do(e.app.handleApproveSkillAudit, e.admin, http.MethodPost,
		approveBody(e.skill("demo").AuditPendingToken), "skill", "demo"), "approve")
	want = semver.Bump(saved, semver.BumpPatch)
	e.expectVersion("release by an admin approve", want)
	if out, _ := e.published(md); !strings.Contains(out, "version three") {
		t.Fatalf("the approved content is not in git:\n%s", out)
	}
	v = want

	// --- auto-lock by a flagged verdict: major for the lock. The verdict
	// also settles the gate (a patch on top); the locked item stays out. ---
	e.updateSkill("demo", "EVIL-BUMP-MARKER")
	saved = e.dbVersion()
	e.claude.next(t).evil()
	waitFor(t, "auto-lock", func() bool { return e.skill("demo").Locked })
	want = semver.Bump(semver.Bump(saved, semver.BumpMajor), semver.BumpPatch)
	e.expectVersion("auto-lock", want)
	if _, ok := e.published(md); ok {
		t.Fatal("an auto-locked skill is still in git")
	}
	if !versionLess(v, want) {
		t.Errorf("auto-lock did not raise the version: %s -> %s", v, want)
	}

	// --- agents: lock and unlock bump the same way ---
	e.mustOK(e.do(e.app.handleCreateAgent, e.author, http.MethodPost,
		jsonBody(map[string]string{"name": "helper", "description": "helps", "body": "prompt one"})), "create agent")
	e.claude.next(t).clean()
	waitFor(t, "agent publish", func() bool { _, ok := e.published("agents/helper.md"); return ok })
	v = e.dbVersion()
	e.expectVersion("after agent publish", v)

	e.mustOK(e.do(e.app.handleLockAgent, e.admin, http.MethodPost, `{}`, "agent", "helper"), "lock agent")
	want = semver.Bump(v, semver.BumpMajor)
	e.expectVersion("agent lock", want)
	if _, ok := e.published("agents/helper.md"); ok {
		t.Fatal("a locked agent is still in git")
	}
	v = want
	e.mustOK(e.do(e.app.handleUnlockAgent, e.admin, http.MethodDelete, "", "agent", "helper"), "unlock agent")
	want = semver.Bump(v, semver.BumpMajor)
	e.expectVersion("agent unlock", want)
	if _, ok := e.published("agents/helper.md"); !ok {
		t.Fatal("an unlocked agent is not back in git")
	}
	v = want

	// Agent release by a clean verdict and by an admin approve.
	e.mustOK(e.do(e.app.handleUpdateAgent, e.author, http.MethodPut,
		jsonBody(map[string]string{"description": "helps", "body": "prompt two"}), "agent", "helper"), "update agent")
	saved = e.dbVersion()
	e.claude.next(t).clean()
	e.expectVersion("agent release by a clean verdict", semver.Bump(saved, semver.BumpPatch))

	e.mustOK(e.do(e.app.handleUpdateAgent, e.author, http.MethodPut,
		jsonBody(map[string]string{"description": "helps", "body": "prompt three"}), "agent", "helper"), "update agent")
	e.claude.next(t).fail()
	waitFor(t, "agent hold", func() bool { return e.agent("helper").AuditPendingError != "" })
	saved = e.dbVersion()
	e.mustOK(e.do(e.app.handleApproveAgentAudit, e.admin, http.MethodPost,
		approveBody(e.agent("helper").AuditPendingToken), "agent", "helper"), "approve agent")
	e.expectVersion("agent release by an admin approve", semver.Bump(saved, semver.BumpPatch))
	if out, _ := e.published("agents/helper.md"); !strings.Contains(out, "prompt three") {
		t.Fatalf("the approved agent is not in git:\n%s", out)
	}
}

// TestConcurrentStateBumps_Integration: bumps that race each other each start
// from the version the other one left, so the plugin ends with two distinct,
// increasing versions and git shows the last one.
func TestConcurrentStateBumps_Integration(t *testing.T) {
	e := newGateEnv(t, "bump-race")
	e.publishSkill("first", "first body")
	e.publishSkill("second", "second body")
	e.publishSkill("third", "third body")

	// --- two locks on different skills of one plugin, in parallel ---
	v := e.dbVersion()
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, name := range []string{"first", "second"} {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			e.app.handleLockSkill(rec, authedReq(http.MethodPost, "/x", `{}`, e.admin, "name", e.plugin, "skill", name))
			codes[i] = rec.Code
		}(i, name)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("parallel lock %d = %d", i, c)
		}
	}
	want := semver.Bump(semver.Bump(v, semver.BumpMajor), semver.BumpMajor)
	e.expectVersion("two parallel locks", want)

	// --- a lock racing a metadata update ---
	v = e.dbVersion()
	wg.Add(2)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		e.app.handleLockSkill(rec, authedReq(http.MethodPost, "/x", `{}`, e.admin, "name", e.plugin, "skill", "third"))
		codes[0] = rec.Code
	}()
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		e.app.handleUpdatePlugin(rec, authedReq(http.MethodPut, "/x", `{"description":"raced description"}`, e.admin, "name", e.plugin))
		codes[1] = rec.Code
	}()
	wg.Wait()
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("lock = %d, metadata update = %d", codes[0], codes[1])
	}
	// The order decides the exact result: major then patch, or patch then major.
	majorFirst := semver.Bump(semver.Bump(v, semver.BumpMajor), semver.BumpPatch)
	patchFirst := semver.Bump(semver.Bump(v, semver.BumpPatch), semver.BumpMajor)
	waitFor(t, "both bumps in the database and in plugin.json", func() bool {
		got := e.dbVersion()
		return (got == majorFirst || got == patchFirst) && e.gitVersion() == got
	})
	if out, _ := e.published("README.md"); !strings.Contains(out, "raced description") {
		t.Errorf("the metadata update is not in git; README:\n%s", out)
	}
}
