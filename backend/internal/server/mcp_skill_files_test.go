package server

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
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

// TestMCPWriteSkillFilesAndUpload_Integration checks that write_skill_files and
// an upload link each publish several files as one plugin version, and that a
// failing batch writes nothing.
func TestMCPWriteSkillFilesAndUpload_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcp-batch-owner", false)

	const plugin = "mcp-batch-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"holds files"}`, owner))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plugin status = %d; body=%s", rec.Code, readBody(rec))
	}
	cs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, owner))
	call := func(tool string, args map[string]any) (*mcp.CallToolResult, string) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", tool, err)
		}
		return res, resultText(t, res)
	}
	version := func() string {
		t.Helper()
		var v string
		if err := pool.QueryRow(`SELECT version FROM plugins WHERE name = $1`, plugin).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	file := func(pth string) string {
		t.Helper()
		_, text := call("get_skill_file", map[string]any{"plugin": plugin, "skill": "demo", "path": pth})
		return text
	}

	if res, text := call("create_skill", map[string]any{
		"plugin": plugin, "name": "demo", "description": "a skill", "body": "body",
	}); res.IsError {
		t.Fatalf("create_skill: %s", text)
	}
	if res, text := call("upsert_skill_file", map[string]any{
		"plugin": plugin, "skill": "demo", "path": "old.md", "content": "old",
	}); res.IsError {
		t.Fatalf("upsert_skill_file: %s", text)
	}

	before := version()
	res, text := call("write_skill_files", map[string]any{"plugin": plugin, "skill": "demo", "files": []map[string]any{
		{"path": "assets/a.css", "content": ".a{}"},
		{"path": "assets/a.css", "content": ".dup{}"},
	}})
	if !res.IsError || !strings.Contains(text, "twice") {
		t.Fatalf("duplicate path: isError=%v text=%q", res.IsError, text)
	}
	res, text = call("write_skill_files", map[string]any{"plugin": plugin, "skill": "demo", "files": []map[string]any{
		{"path": "assets/a.css", "content": ".a{}"},
		{"path": "assets/a.css2", "edits": []map[string]string{{"oldText": "x", "newText": "y"}}},
	}})
	if !res.IsError || strings.Contains(file("assets/a.css"), ".a{}") {
		t.Fatalf("failing batch must write nothing: isError=%v text=%q", res.IsError, text)
	}
	if version() != before {
		t.Fatalf("failing batch bumped the version")
	}

	res, text = call("write_skill_files", map[string]any{"plugin": plugin, "skill": "demo", "files": []map[string]any{
		{"path": "assets/a.css", "content": ".a{}"},
		{"path": "assets/a.css", "delete": true, "content": "x"},
	}})
	if !res.IsError {
		t.Fatalf("two kinds in one change must fail: %q", text)
	}
	res, text = call("write_skill_files", map[string]any{"plugin": plugin, "skill": "demo", "files": []map[string]any{
		{"path": "assets/a.css", "content": ".a{}"},
		{"path": "index.html", "content": "hi-index"},
		{"path": "old.md", "delete": true},
	}})
	if res.IsError {
		t.Fatalf("write_skill_files: %s", text)
	}
	afterBatch := version()
	if afterBatch == before {
		t.Fatal("batch did not bump the version")
	}
	if !strings.Contains(file("index.html"), "hi-index") || !strings.Contains(file("old.md"), "not found") {
		t.Fatalf("batch result wrong: index=%q old=%q", file("index.html"), file("old.md"))
	}

	// Upload link: files are staged, then published by write_skill_files.
	res, text = call("create_skill_upload_url", map[string]any{"plugin": plugin, "skill": "demo"})
	if res.IsError {
		t.Fatalf("create_skill_upload_url: %s", text)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out mcpUploadURLOut
	if err := json.Unmarshal(raw, &out); err != nil || out.URL == "" {
		t.Fatalf("no url: %s", raw)
	}
	token := out.URL[strings.LastIndex(out.URL, "/")+1:]
	upload := func(files map[string]string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for name, content := range files {
			fw, _ := mw.CreateFormFile(name, "local")
			fw.Write([]byte(content))
		}
		mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/uploads/skill-files/"+token, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("token", token)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		app.handleSkillFileUpload(rec, req)
		return rec
	}
	// Two POSTs stage files; staging publishes nothing.
	if rec := upload(map[string]string{"index.html": "big-index", "assets/a.css": ".first{}"}); rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d; body=%s", rec.Code, readBody(rec))
	}
	rec = upload(map[string]string{"assets/a.css": ".big{}"})
	if rec.Code != http.StatusOK || !strings.Contains(readBody(rec), `"path":"index.html"`) {
		t.Fatalf("second upload status = %d; body=%s", rec.Code, readBody(rec))
	}
	if version() != afterBatch || strings.Contains(file("index.html"), "big-index") {
		t.Fatal("staging must not publish")
	}

	// Someone else's uploadId is refused.
	other := seedUser(t, pool, "mcp-batch-other", false)
	ocs := connectMCP(t, app, context.WithValue(context.Background(), ctxUserKey, other))
	ores, err := ocs.CallTool(context.Background(), &mcp.CallToolParams{Name: "write_skill_files", Arguments: map[string]any{
		"plugin": plugin, "skill": "demo", "uploadId": out.UploadID}})
	if err != nil || !ores.IsError {
		t.Fatalf("other user used the upload: err=%v", err)
	}

	// Publish staged files plus a delete as one version.
	res, text = call("write_skill_files", map[string]any{"plugin": plugin, "skill": "demo", "uploadId": out.UploadID,
		"files": []map[string]any{{"path": "assets/a.css2", "content": "x"}}})
	if res.IsError {
		t.Fatalf("write_skill_files with upload: %s", text)
	}
	if version() == afterBatch {
		t.Fatal("publishing the upload did not bump the version")
	}
	if !strings.Contains(file("index.html"), "big-index") || !strings.Contains(file("assets/a.css"), ".big{}") {
		t.Fatal("staged content not published")
	}
	if rec := upload(map[string]string{"x.md": "again"}); rec.Code != http.StatusNotFound {
		t.Fatalf("link after publish: status = %d", rec.Code)
	}
}

// TestMCPSkillExtraFrontmatter_Integration sets disable-model-invocation over
// MCP and checks that update_skill keeps it when the field is omitted.
func TestMCPSkillExtraFrontmatter_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	owner := seedUser(t, pool, "mcp-fm-owner", false)

	const plugin = "mcp-fm-plugin"
	rec := httptest.NewRecorder()
	app.handleCreatePlugin(rec, authedReq(http.MethodPost, "/api/plugins",
		`{"name":"`+plugin+`","description":"fm"}`, owner))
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
	skillMD := func() string {
		out, err := exec.Command("git", "-C", app.repoPath(plugin), "show", "main:skills/demo/SKILL.md").Output()
		if err != nil {
			t.Fatalf("git show: %v", err)
		}
		return string(out)
	}

	if text, isErr := call("create_skill", map[string]any{
		"plugin": plugin, "name": "demo", "description": "d", "body": "b",
	}); isErr {
		t.Fatalf("create_skill: %s", text)
	}
	if text, isErr := call("update_skill", map[string]any{
		"plugin": plugin, "skill": "demo", "description": "d", "body": "b",
		"extraFrontmatter": "disable-model-invocation: true",
	}); isErr {
		t.Fatalf("update_skill: %s", text)
	}
	if !strings.Contains(skillMD(), "\ndisable-model-invocation: true\n---") {
		t.Fatalf("flag not published:\n%s", skillMD())
	}
	if text, isErr := call("update_skill", map[string]any{
		"plugin": plugin, "skill": "demo", "description": "d2", "body": "b2",
	}); isErr {
		t.Fatalf("update_skill without field: %s", text)
	}
	if !strings.Contains(skillMD(), "disable-model-invocation: true") {
		t.Errorf("omitted extraFrontmatter must keep the value:\n%s", skillMD())
	}
	if text, isErr := call("update_skill", map[string]any{
		"plugin": plugin, "skill": "demo", "description": "d", "body": "b",
		"extraFrontmatter": "hooks: {}",
	}); !isErr {
		t.Errorf("hooks must be refused: %s", text)
	}
}
