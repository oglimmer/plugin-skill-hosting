package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// restSkillJSON returns one skill's JSON object as GET /api/plugins/:name
// serves it.
func (e *gateEnv) restSkillJSON(name string) string {
	e.t.Helper()
	rec := e.do(e.app.handleGetPlugin, e.author, http.MethodGet, "")
	e.mustOK(rec, "get plugin")
	var p struct {
		Skills []json.RawMessage `json:"skills"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		e.t.Fatalf("decode plugin: %v", err)
	}
	for _, raw := range p.Skills {
		var s struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &s) == nil && s.Name == name {
			return string(raw)
		}
	}
	e.t.Fatalf("skill %s not in GET plugin", name)
	return ""
}

// TestAuditApproveIsBoundToReviewedToken_Integration: an admin's "publish
// unchecked" carries the auditPendingToken the admin saw, and publishes only
// that content. A later save by the author makes the old token useless.
func TestAuditApproveIsBoundToReviewedToken_Integration(t *testing.T) {
	e := newGateEnv(t, "approve-token")
	const md = "skills/demo/SKILL.md"
	e.publishSkill("demo", "version one")

	// --- the token is in the JSON only while the skill is pending ---
	if raw := e.restSkillJSON("demo"); strings.Contains(raw, "auditPendingToken") {
		t.Errorf("a published skill must not carry auditPendingToken: %s", raw)
	}

	e.updateSkill("demo", "version two reviewed")
	e.claude.next(t).fail()
	waitFor(t, "hold", func() bool { return e.skill("demo").AuditPendingError != "" })
	var got struct {
		AuditPending      bool   `json:"auditPending"`
		AuditPendingToken string `json:"auditPendingToken"`
	}
	if err := json.Unmarshal([]byte(e.restSkillJSON("demo")), &got); err != nil {
		t.Fatalf("decode skill: %v", err)
	}
	if !got.AuditPending || !isUUID(got.AuditPendingToken) {
		t.Fatalf("a pending skill must carry its token: %+v", got)
	}
	reviewed := got.AuditPendingToken

	approve := func(body string) *httptest.ResponseRecorder {
		return e.do(e.app.handleApproveSkillAudit, e.admin, http.MethodPost, body, "skill", "demo")
	}
	stillHeld := func(what string) {
		t.Helper()
		if !e.skill("demo").AuditPending {
			t.Fatalf("%s released the change", what)
		}
	}

	// --- no body, empty token, garbage: 400, nothing released ---
	for _, body := range []string{"", "{}", `{"token":""}`, "not json", `{"token":"not-a-uuid"}`,
		`{"token":"'; DROP TABLE skills; --"}`, `{"token":42}`, strings.Repeat("x", 8<<10)} {
		rec := approve(body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("approve with body %.40q = %d, want 400; body=%s", body, rec.Code, readBody(rec))
		}
		stillHeld("a bad approve body")
	}

	// --- a well-formed but wrong token: 409, nothing released ---
	rec := approve(approveBody("00000000-0000-0000-0000-000000000000"))
	if rec.Code != http.StatusConflict || !strings.Contains(readBody(rec), "changed since you reviewed it") {
		t.Errorf("approve with a wrong token = %d %s, want 409", rec.Code, readBody(rec))
	}
	stillHeld("a wrong token")

	// --- the author saves again: the reviewed token no longer publishes ---
	e.updateSkill("demo", "version three UNSEEN-MARKER")
	e.claude.next(t).fail()
	waitFor(t, "second hold", func() bool { return e.skill("demo").AuditPendingError != "" })
	rec = approve(approveBody(reviewed))
	if rec.Code != http.StatusConflict {
		t.Fatalf("approve with the token of older content = %d, want 409; body=%s", rec.Code, readBody(rec))
	}
	if e.everPublished("UNSEEN-MARKER") {
		t.Fatal("content the admin never reviewed was published")
	}
	stillHeld("a stale token")

	// --- the current token publishes ---
	current := e.skill("demo").AuditPendingToken
	if current == reviewed {
		t.Fatal("the token did not change with the content")
	}
	e.mustOK(approve(approveBody(strings.ToUpper(current))), "approve with the current token")
	if out, _ := e.published(md); !strings.Contains(out, "UNSEEN-MARKER") {
		t.Fatalf("the approved content is not in git:\n%s", out)
	}
	if s := e.skill("demo"); s.AuditPending || s.AuditPendingToken != "" {
		t.Errorf("after approve: pending=%v token=%q", s.AuditPending, s.AuditPendingToken)
	}
	// Nothing pending any more: the spent token gives 409.
	if rec := approve(approveBody(current)); rec.Code != http.StatusConflict {
		t.Errorf("approve with a spent token = %d, want 409", rec.Code)
	}

	// --- agents: same contract ---
	e.mustOK(e.do(e.app.handleCreateAgent, e.author, http.MethodPost,
		jsonBody(map[string]string{"name": "helper", "description": "helps", "body": "agent one"})), "create agent")
	e.claude.next(t).fail()
	waitFor(t, "agent hold", func() bool { return e.agent("helper").AuditPendingError != "" })
	rec = e.do(e.app.handleGetAgent, e.author, http.MethodGet, "", "agent", "helper")
	if !strings.Contains(readBody(rec), `"auditPendingToken":"`+e.agent("helper").AuditPendingToken+`"`) {
		t.Errorf("a pending agent must carry its token: %s", readBody(rec))
	}
	approveAgent := func(body string) *httptest.ResponseRecorder {
		return e.do(e.app.handleApproveAgentAudit, e.admin, http.MethodPost, body, "agent", "helper")
	}
	if rec := approveAgent(""); rec.Code != http.StatusBadRequest {
		t.Errorf("agent approve without a body = %d, want 400", rec.Code)
	}
	if rec := approveAgent(approveBody("11111111-1111-1111-1111-111111111111")); rec.Code != http.StatusConflict {
		t.Errorf("agent approve with a wrong token = %d, want 409", rec.Code)
	}
	if _, ok := e.published("agents/helper.md"); ok {
		t.Fatal("a refused approve published the agent")
	}
	e.mustOK(approveAgent(approveBody(e.agent("helper").AuditPendingToken)), "agent approve")
	if _, ok := e.published("agents/helper.md"); !ok {
		t.Error("the approved agent is not in git")
	}
	rec = e.do(e.app.handleGetAgent, e.author, http.MethodGet, "", "agent", "helper")
	if strings.Contains(readBody(rec), "auditPendingToken") {
		t.Errorf("a published agent must not carry auditPendingToken: %s", readBody(rec))
	}
}

// TestAuditApproveRoutesAdminOnly_Integration: through the real router a
// normal user still gets 403 from the approve endpoints, token or not.
func TestAuditApproveRoutesAdminOnly_Integration(t *testing.T) {
	e := newGateEnv(t, "approve-routes")
	e.app.Cfg.JWTSecret = "approve-routes-test-secret-0123456789"
	h := NewRouter(e.app)
	e.createSkill("demo", "body")
	e.claude.next(t).fail()
	waitFor(t, "hold", func() bool { return e.skill("demo").AuditPendingError != "" })
	e.mustOK(e.do(e.app.handleCreateAgent, e.author, http.MethodPost,
		jsonBody(map[string]string{"name": "helper", "description": "helps", "body": "agent body"})), "create agent")
	e.claude.next(t).fail()
	waitFor(t, "agent hold", func() bool { return e.agent("helper").AuditPendingError != "" })

	do := func(user *User, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		tok, err := e.app.issueToken(user.ID, user.TokenVersion)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	base := "/api/plugins/" + e.plugin
	skillPath := base + "/skills/demo/audit-approve"
	agentPath := base + "/agents/helper/audit-approve"
	if rec := do(e.author, skillPath, approveBody(e.skill("demo").AuditPendingToken)); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin skill approve = %d, want 403", rec.Code)
	}
	if rec := do(e.author, agentPath, approveBody(e.agent("helper").AuditPendingToken)); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin agent approve = %d, want 403", rec.Code)
	}
	if !e.skill("demo").AuditPending || !e.agent("helper").AuditPending {
		t.Fatal("a refused approve released a change")
	}
	if rec := do(e.admin, skillPath, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("admin skill approve without body = %d, want 400; body=%s", rec.Code, readBody(rec))
	}
	if rec := do(e.admin, skillPath, approveBody(e.skill("demo").AuditPendingToken)); rec.Code != http.StatusOK {
		t.Errorf("admin skill approve = %d; body=%s", rec.Code, readBody(rec))
	}
	if rec := do(e.admin, agentPath, approveBody(e.agent("helper").AuditPendingToken)); rec.Code != http.StatusOK {
		t.Errorf("admin agent approve = %d; body=%s", rec.Code, readBody(rec))
	}
}
