package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPDeleteSkillFile_Integration writes a supporting file over MCP, deletes
// it with delete_skill_file, and checks it is gone from the published repo.
func TestMCPDeleteSkillFile_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcp-file-owner", false)

	const plugin = "mcp-file-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds files"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}

	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", tool, err)
		}
		return resultText(t, res), res.IsError
	}
	published := func(path string) bool {
		cmd := exec.Command("git", "cat-file", "-e", "main:"+path)
		cmd.Dir = app.repoPath(plugin)
		return cmd.Run() == nil
	}

	if text, isErr := call("create_skill", map[string]any{
		"plugin": plugin, "name": "demo", "description": "a skill", "body": "body",
	}); isErr {
		t.Fatalf("create_skill: %s", text)
	}
	if text, isErr := call("upsert_skill_file", map[string]any{
		"plugin": plugin, "skill": "demo", "path": "scripts/run.sh", "content": "echo hi",
	}); isErr {
		t.Fatalf("upsert_skill_file: %s", text)
	}
	if !published("skills/demo/scripts/run.sh") {
		t.Fatal("file should be published before the delete")
	}

	text, isErr := call("delete_skill_file", map[string]any{
		"plugin": plugin, "skill": "demo", "path": "scripts/run.sh",
	})
	if isErr {
		t.Fatalf("delete_skill_file: %s", text)
	}
	if !strings.Contains(text, "deleted scripts/run.sh") {
		t.Errorf("unexpected result text: %q", text)
	}
	if published("skills/demo/scripts/run.sh") {
		t.Error("deleted file is still in the published repo")
	}
	if text, _ := call("list_skill_files", map[string]any{"plugin": plugin, "skill": "demo"}); !strings.Contains(text, "0 file(s)") {
		t.Errorf("list after delete: %q", text)
	}

	// Deleting again, or deleting SKILL.md, is a tool error.
	if text, isErr := call("delete_skill_file", map[string]any{
		"plugin": plugin, "skill": "demo", "path": "scripts/run.sh",
	}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("second delete: isError=%v text=%q", isErr, text)
	}
	if text, isErr := call("delete_skill_file", map[string]any{
		"plugin": plugin, "skill": "demo", "path": "SKILL.md",
	}); !isErr || !strings.Contains(text, "reserved") {
		t.Errorf("delete SKILL.md: isError=%v text=%q", isErr, text)
	}
}

// TestMCPPatchSkillFile_Integration patches a text file in place and checks a
// failing edit leaves the file unchanged.
func TestMCPPatchSkillFile_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcp-patch-owner", false)

	const plugin = "mcp-patch-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds files"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", tool, err)
		}
		return resultText(t, res), res.IsError
	}
	ref := map[string]any{"plugin": plugin, "skill": "demo", "path": "assets/a.css"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{k: v}
		for kk, vv := range ref {
			m[kk] = vv
		}
		return m
	}

	if text, isErr := call("create_skill", map[string]any{
		"plugin": plugin, "name": "demo", "description": "a skill", "body": "body",
	}); isErr {
		t.Fatalf("create_skill: %s", text)
	}
	if text, isErr := call("upsert_skill_file", with("content", ".a{}\n.b{}\n")); isErr {
		t.Fatalf("upsert_skill_file: %s", text)
	}
	if text, isErr := call("patch_skill_file", with("edits", []map[string]string{
		{"oldText": ".a{}", "newText": ".a{color:red}"},
		{"oldText": ".b{}\n", "newText": ".b{}\n.c{}\n"},
	})); isErr {
		t.Fatalf("patch_skill_file: %s", text)
	}
	if text, _ := call("get_skill_file", ref); !strings.Contains(text, ".a{color:red}\\n.b{}\\n.c{}\\n") && !strings.Contains(text, ".a{color:red}\n.b{}\n.c{}\n") {
		t.Errorf("after patch: %q", text)
	}

	// Second edit fails, so the first must not be written either.
	text, isErr := call("patch_skill_file", with("edits", []map[string]string{
		{"oldText": ".c{}", "newText": ".c{x}"},
		{"oldText": "missing", "newText": "y"},
	}))
	if !isErr || !strings.Contains(text, "not found") {
		t.Errorf("bad patch: isError=%v text=%q", isErr, text)
	}
	if text, _ := call("get_skill_file", ref); strings.Contains(text, ".c{x}") {
		t.Errorf("failed patch was partly written: %q", text)
	}
	if text, isErr := call("patch_skill_file", with("edits", []map[string]string{{"oldText": "{", "newText": "("}})); !isErr || !strings.Contains(text, "3 times") {
		t.Errorf("ambiguous patch: isError=%v text=%q", isErr, text)
	}
}
