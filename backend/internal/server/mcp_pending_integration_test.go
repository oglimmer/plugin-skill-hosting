package server

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPReadsOfPendingContent_Integration: with the gate on, the content of a
// skill or agent whose change waits for the check is readable over MCP only by
// the user who made the change and by admins. Everyone else gets a clear tool
// error, and get_plugin does not leak the pending description. Write tools
// keep working for everyone and do not echo the stored content.
func TestMCPReadsOfPendingContent_Integration(t *testing.T) {
	e := newGateEnv(t, "mcp-pending")
	other := seedUser(t, e.pool, "mcp-pending-other", false)
	ctx := context.Background()
	author := connectMCP(t, e.app, context.WithValue(ctx, ctxUserKey, e.author))
	peer := connectMCP(t, e.app, context.WithValue(ctx, ctxUserKey, other))
	admin := connectMCP(t, e.app, context.WithValue(ctx, ctxUserKey, e.admin))

	call := func(cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return resultText(t, res), res.IsError
	}
	mustOK := func(cs *mcp.ClientSession, tool string, args map[string]any) string {
		t.Helper()
		text, isErr := call(cs, tool, args)
		if isErr {
			t.Fatalf("%s failed: %s", tool, text)
		}
		return text
	}

	// --- the author's workflow: create, add a file, read back while checked ---
	mustOK(author, "create_skill", map[string]any{
		"plugin": e.plugin, "name": "secret", "description": "PENDING-DESC-MARKER", "body": "PENDING-BODY-MARKER",
	})
	check := e.claude.next(t)
	mustOK(author, "upsert_skill_file", map[string]any{
		"plugin": e.plugin, "skill": "secret", "path": "scripts/run.sh", "content": "echo PENDING-FILE-MARKER",
	})
	fileCheck := e.claude.next(t)
	// At most a few audit requests run at once, so answer each check once a
	// newer write has made it stale; a stale verdict releases nothing.
	check.clean()

	skillRef := map[string]any{"plugin": e.plugin, "skill": "secret"}
	fileRef := map[string]any{"plugin": e.plugin, "skill": "secret", "path": "scripts/run.sh"}
	readers := map[string]*mcp.ClientSession{"author": author, "admin": admin}
	for who, cs := range readers {
		if text := mustOK(cs, "get_skill", skillRef); !strings.Contains(text, "PENDING-BODY-MARKER") {
			t.Errorf("%s: get_skill of a pending skill lacks the body: %s", who, text)
		}
		if text := mustOK(cs, "list_skill_files", skillRef); !strings.Contains(text, "scripts/run.sh") {
			t.Errorf("%s: list_skill_files lacks the file: %s", who, text)
		}
		if text := mustOK(cs, "get_skill_file", fileRef); !strings.Contains(text, "PENDING-FILE-MARKER") {
			t.Errorf("%s: get_skill_file lacks the content: %s", who, text)
		}
		if text := mustOK(cs, "get_plugin", map[string]any{"plugin": e.plugin}); !strings.Contains(text, "PENDING-DESC-MARKER") {
			t.Errorf("%s: get_plugin should show the description to the author/admin: %s", who, text)
		}
	}

	// --- another user: a tool error naming the check, no content ---
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{{"get_skill", skillRef}, {"list_skill_files", skillRef}, {"get_skill_file", fileRef}} {
		text, isErr := call(peer, tc.tool, tc.args)
		if !isErr || !strings.Contains(text, "waiting for the security check") {
			t.Errorf("other user: %s = (error=%v) %s, want the pending-check error", tc.tool, isErr, text)
		}
		if strings.Contains(text, "PENDING-") {
			t.Errorf("other user: %s leaked pending content: %s", tc.tool, text)
		}
	}
	text := mustOK(peer, "get_plugin", map[string]any{"plugin": e.plugin})
	if strings.Contains(text, "PENDING-") {
		t.Errorf("other user: get_plugin leaked pending text: %s", text)
	}
	if !strings.Contains(text, `"secret"`) || !strings.Contains(text, `"pendingCheck": true`) {
		t.Errorf("other user: get_plugin should list the skill by name, marked pendingCheck: %s", text)
	}

	// --- write tools still work for the other user, and do not echo the
	// author's pending content ---
	text = mustOK(peer, "upsert_skill_file", map[string]any{
		"plugin": e.plugin, "skill": "secret", "path": "references/notes.md", "content": "peer notes",
	})
	if strings.Contains(text, "PENDING-") {
		t.Errorf("upsert_skill_file echoed pending content: %s", text)
	}
	peerCheck := e.claude.next(t)
	fileCheck.clean()
	// The pending change is now (also) the other user's: they may read it,
	// and the author, whose content it no longer is alone, may not.
	if text := mustOK(peer, "get_skill", skillRef); !strings.Contains(text, "references/notes.md") {
		t.Errorf("the user who made the latest change cannot read it: %s", text)
	}
	if _, isErr := call(author, "get_skill", skillRef); !isErr {
		t.Error("after another user's change, the earlier author still reads the pending skill")
	}
	text = mustOK(peer, "delete_skill_file", map[string]any{
		"plugin": e.plugin, "skill": "secret", "path": "references/notes.md",
	})
	if strings.Contains(text, "PENDING-") {
		t.Errorf("delete_skill_file echoed pending content: %s", text)
	}
	lastCheck := e.claude.next(t)
	peerCheck.clean()
	text = mustOK(author, "update_skill", map[string]any{
		"plugin": e.plugin, "skill": "secret", "description": "PENDING-DESC-MARKER", "body": "PENDING-BODY-MARKER two",
	})
	if !strings.Contains(text, "not published yet") {
		t.Errorf("update_skill should say the change is not live: %s", text)
	}
	finalCheck := e.claude.next(t)
	lastCheck.clean()

	// --- agents: the same rule ---
	mustOK(author, "create_agent", map[string]any{
		"plugin": e.plugin, "name": "spy", "description": "PENDING-AGENT-DESC", "body": "PENDING-AGENT-BODY", "model": "opus",
	})
	agentCheck := e.claude.next(t)
	agentRef := map[string]any{"plugin": e.plugin, "agent": "spy"}
	for who, cs := range readers {
		if text := mustOK(cs, "get_agent", agentRef); !strings.Contains(text, "PENDING-AGENT-BODY") {
			t.Errorf("%s: get_agent lacks the body: %s", who, text)
		}
	}
	text, isErr := call(peer, "get_agent", agentRef)
	if !isErr || !strings.Contains(text, `agent "spy" has a change that is waiting for the security check`) || strings.Contains(text, "PENDING-") {
		t.Errorf("other user: get_agent = (error=%v) %s", isErr, text)
	}
	text = mustOK(peer, "get_plugin", map[string]any{"plugin": e.plugin})
	if strings.Contains(text, "PENDING-") || !strings.Contains(text, `"spy"`) {
		t.Errorf("other user: get_plugin agent entry: %s", text)
	}
	text = mustOK(peer, "update_agent", map[string]any{
		"plugin": e.plugin, "agent": "spy", "description": "peer description", "body": "peer body",
	})
	if strings.Contains(text, "PENDING-") || strings.Contains(text, "opus") {
		t.Errorf("update_agent echoed the author's pending content: %s", text)
	}
	peerAgentCheck := e.claude.next(t)
	agentCheck.clean()

	// --- after release everyone reads it ---
	if !e.skill("secret").AuditPending || !e.agent("spy").AuditPending {
		t.Fatal("a stale verdict released a newer change")
	}
	finalCheck.clean()
	peerAgentCheck.clean()
	waitFor(t, "release", func() bool { return !e.skill("secret").AuditPending && !e.agent("spy").AuditPending })
	if text := mustOK(peer, "get_skill", skillRef); !strings.Contains(text, "PENDING-BODY-MARKER two") {
		t.Errorf("after release the other user cannot read the skill: %s", text)
	}
	if text := mustOK(peer, "get_skill_file", fileRef); !strings.Contains(text, "PENDING-FILE-MARKER") {
		t.Errorf("after release the other user cannot read the file: %s", text)
	}
	if text := mustOK(peer, "get_agent", agentRef); !strings.Contains(text, "peer body") {
		t.Errorf("after release the other user cannot read the agent: %s", text)
	}
	if text := mustOK(peer, "get_plugin", map[string]any{"plugin": e.plugin}); strings.Contains(text, "pendingCheck") ||
		!strings.Contains(text, "PENDING-DESC-MARKER") {
		t.Errorf("after release get_plugin should show the description: %s", text)
	}

	// --- locked stays hidden, for everyone, as before ---
	e.mustOK(e.do(e.app.handleLockSkill, e.admin, "POST", `{}`, "skill", "secret"), "lock")
	for who, cs := range map[string]*mcp.ClientSession{"author": author, "peer": peer, "admin": admin} {
		text, isErr := call(cs, "get_skill", skillRef)
		if !isErr || !strings.Contains(text, `skill "secret" not found`) {
			t.Errorf("%s: get_skill of a locked skill = (error=%v) %s", who, isErr, text)
		}
		if text := mustOK(cs, "get_plugin", map[string]any{"plugin": e.plugin}); strings.Contains(text, `"secret"`) {
			t.Errorf("%s: get_plugin lists a locked skill: %s", who, text)
		}
	}
}
