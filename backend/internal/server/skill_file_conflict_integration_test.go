package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/semver"
)

// pluginEnv is one plugin on a plain app (no audit gate) for the tests of
// skill file paths and version bumps.
type pluginEnv struct {
	t      *testing.T
	app    *App
	pool   *sql.DB
	owner  *User
	admin  *User
	plugin string
}

func newPluginEnv(t *testing.T, name string) *pluginEnv {
	t.Helper()
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	e := &pluginEnv{
		t: t, app: app, pool: pool,
		owner:  seedUser(t, pool, name+"-owner", false),
		admin:  seedUser(t, pool, name+"-admin", true),
		plugin: name + "-plugin",
	}
	createPluginForMove(t, app, e.owner, e.plugin)
	return e
}

func (e *pluginEnv) do(h http.HandlerFunc, user *User, method, body string, params ...string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, authedReq(method, "/x", body, user, append([]string{"name", e.plugin}, params...)...))
	return rec
}

func (e *pluginEnv) mustStatus(rec *httptest.ResponseRecorder, want int, what string) {
	e.t.Helper()
	if rec.Code != want {
		e.t.Fatalf("%s: status %d, want %d; body=%s", what, rec.Code, want, readBody(rec))
	}
}

func (e *pluginEnv) createSkill(name string) {
	e.t.Helper()
	e.mustStatus(e.do(e.app.handleCreateSkill, e.owner, http.MethodPost,
		jsonBody(map[string]string{"name": name, "description": "a skill", "body": "body of " + name})),
		http.StatusOK, "create skill "+name)
}

func (e *pluginEnv) upsert(skill, path, content string) *httptest.ResponseRecorder {
	return e.do(e.app.handleUpsertSkillFile, e.owner, http.MethodPut,
		jsonBody(map[string]string{"content": content}), "skill", skill, "*", path)
}

func (e *pluginEnv) importZip(files map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "skill.zip")
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := fw.Write(buildZip(e.t, files)); err != nil {
		e.t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		e.t.Fatal(err)
	}
	r := authedReq(http.MethodPost, "/x", body.String(), e.owner, "name", e.plugin)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	e.app.handleImportSkill(rec, r)
	return rec
}

func (e *pluginEnv) dbVersion() string {
	e.t.Helper()
	var v string
	if err := e.pool.QueryRowContext(context.Background(),
		`SELECT version FROM plugins WHERE name = $1 AND deleted_at IS NULL`, e.plugin).Scan(&v); err != nil {
		e.t.Fatalf("read plugin version: %v", err)
	}
	return v
}

// gitObject runs git cat-file on main:<path> in the plugin's bare repo.
func (e *pluginEnv) gitObject(flag, path string) (string, bool) {
	cmd := exec.Command("git", "cat-file", flag, "main:"+path)
	cmd.Dir = e.app.repoPath(e.plugin)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err == nil
}

func (e *pluginEnv) gitVersion() string {
	out, ok := e.gitObject("-p", ".claude-plugin/plugin.json")
	if !ok {
		return ""
	}
	var m struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal([]byte(out), &m)
	return m.Version
}

func (e *pluginEnv) expectVersion(what, want string) {
	e.t.Helper()
	if got := e.dbVersion(); got != want {
		e.t.Errorf("%s: database version %s, want %s", what, got, want)
	}
	if got := e.gitVersion(); got != want {
		e.t.Errorf("%s: plugin.json version %s, want %s", what, got, want)
	}
}

func (e *pluginEnv) skillID(name string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRowContext(context.Background(), `
		SELECT s.id FROM skills s JOIN plugins p ON p.id = s.plugin_id
		WHERE p.name = $1 AND p.deleted_at IS NULL AND s.name = $2 AND s.deleted_at IS NULL`,
		e.plugin, name).Scan(&id); err != nil {
		e.t.Fatalf("skill id of %s: %v", name, err)
	}
	return id
}

// syncBuffer collects log output written from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	var b syncBuffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

// TestSkillFilePathClash_REST_Integration: a path that would have to be a file
// and a folder at once, or that differs from an existing one only in letter
// case, is refused with 409 naming both paths.
func TestSkillFilePathClash_REST_Integration(t *testing.T) {
	e := newPluginEnv(t, "clash-rest")
	e.createSkill("docs")

	e.mustStatus(e.upsert("docs", "ref", "a file"), http.StatusOK, "upsert ref")
	rec := e.upsert("docs", "ref/x.md", "below")
	e.mustStatus(rec, http.StatusConflict, "upsert ref/x.md after ref")
	if got, want := errorOf(rec), `path "ref/x.md" conflicts with the existing file "ref": a path cannot be both a file and a folder`; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	// Writing the existing path again is a plain overwrite.
	e.mustStatus(e.upsert("docs", "ref", "new content"), http.StatusOK, "overwrite ref")

	e.mustStatus(e.upsert("docs", "deep/a/b.md", "x"), http.StatusOK, "upsert deep/a/b.md")
	rec = e.upsert("docs", "deep/a", "x")
	e.mustStatus(rec, http.StatusConflict, "upsert deep/a below a folder")
	if got, want := errorOf(rec), `path "deep/a" conflicts with the existing file "deep/a/b.md": a path cannot be both a file and a folder`; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}

	e.mustStatus(e.upsert("docs", "Notes.md", "x"), http.StatusOK, "upsert Notes.md")
	rec = e.upsert("docs", "notes.md", "x")
	e.mustStatus(rec, http.StatusConflict, "case-only clash")
	if got := errorOf(rec); !strings.Contains(got, `"notes.md"`) || !strings.Contains(got, `"Notes.md"`) ||
		!strings.Contains(got, "letter case") {
		t.Errorf("case clash error = %q", got)
	}

	e.mustStatus(e.upsert("docs", "Scripts/a.py", "x"), http.StatusOK, "upsert Scripts/a.py")
	rec = e.upsert("docs", "scripts/b.py", "x")
	e.mustStatus(rec, http.StatusConflict, "folder case clash")
	if got := errorOf(rec); !strings.Contains(got, `"scripts"`) || !strings.Contains(got, `"Scripts"`) {
		t.Errorf("folder case clash error = %q", got)
	}

	// The refused writes left nothing behind, and the plugin still publishes.
	var n int
	if err := e.pool.QueryRow(`SELECT COUNT(*) FROM skill_files WHERE skill_id = $1`, e.skillID("docs")).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("stored files = %d, want 4", n)
	}
	if typ, _ := e.gitObject("-t", "skills/docs/ref"); typ != "blob" {
		t.Errorf("skills/docs/ref is %q in git, want a file", typ)
	}
}

// TestSkillFilePathClash_MCPAndZip_Integration: the same rule over MCP (a
// tool error) and inside one uploaded zip (400).
func TestSkillFilePathClash_MCPAndZip_Integration(t *testing.T) {
	e := newPluginEnv(t, "clash-mcp")
	e.createSkill("tooling")
	ctx := context.Background()
	cs := connectMCP(t, e.app, context.WithValue(ctx, ctxUserKey, e.owner))
	call := func(path string) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "upsert_skill_file", Arguments: map[string]any{
			"plugin": e.plugin, "skill": "tooling", "path": path, "content": "x",
		}})
		if err != nil {
			t.Fatalf("upsert_skill_file: %v", err)
		}
		return resultText(t, res), res.IsError
	}
	if text, isErr := call("ref/x.md"); isErr {
		t.Fatalf("first upsert failed: %s", text)
	}
	text, isErr := call("ref")
	if !isErr || !strings.Contains(text, `path "ref" conflicts with the existing file "ref/x.md": a path cannot be both a file and a folder`) {
		t.Errorf("clashing MCP upsert = (error=%v) %s", isErr, text)
	}

	rec := e.importZip(map[string]string{
		"SKILL.md": "---\nname: zipped\ndescription: d\n---\nbody\n",
		"ref":      "a file",
		"ref/x.md": "below",
	})
	e.mustStatus(rec, http.StatusBadRequest, "zip with a clash")
	if got, want := errorOf(rec), `path "ref/x.md" conflicts with "ref" in the same archive: a path cannot be both a file and a folder`; got != want {
		t.Errorf("zip error = %q, want %q", got, want)
	}
	rec = e.importZip(map[string]string{
		"SKILL.md":       "---\nname: zipcase\ndescription: d\n---\nbody\n",
		"README.md":      "a",
		"docs/readme.md": "b",
		"Docs/x.md":      "c",
	})
	e.mustStatus(rec, http.StatusBadRequest, "zip with a folder case clash")
}

// TestSkillFilePathClash_Concurrent_Integration: two concurrent writes of
// clashing paths to one skill: the skill row lock serializes the check, so
// exactly one of them is stored.
func TestSkillFilePathClash_Concurrent_Integration(t *testing.T) {
	e := newPluginEnv(t, "clash-race")
	for round := 0; round < 5; round++ {
		skill := fmt.Sprintf("race-%d", round)
		e.createSkill(skill)
		paths := []string{"c", "c/inner.md"}
		codes := make([]int, len(paths))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, p := range paths {
			wg.Add(1)
			go func(i int, p string) {
				defer wg.Done()
				<-start
				codes[i] = e.upsert(skill, p, "x").Code
			}(i, p)
		}
		close(start)
		wg.Wait()
		ok, conflict := 0, 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				ok++
			case http.StatusConflict:
				conflict++
			}
		}
		if ok != 1 || conflict != 1 {
			t.Fatalf("round %d: statuses %v, want one 200 and one 409", round, codes)
		}
		var n int
		if err := e.pool.QueryRow(`SELECT COUNT(*) FROM skill_files WHERE skill_id = $1`, e.skillID(skill)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("round %d: %d files stored, want 1", round, n)
		}
	}
}

// TestSkillFilePathClash_StoredRowsRender_Integration covers rows stored
// before the check existed: the clash must not stop the plugin from
// publishing. The shorter path is left out with a WARN, everything else is
// published, later edits and an admin lock still reach git, and the skill
// reports the conflict.
func TestSkillFilePathClash_StoredRowsRender_Integration(t *testing.T) {
	e := newPluginEnv(t, "clash-stored")
	e.createSkill("legacy")
	e.createSkill("clean")
	logs := captureLog(t)

	legacyID := e.skillID("legacy")
	for _, f := range []struct{ path, content string }{
		{"ref", "the shorter path"}, {"ref/x.md", "below"}, {"keep.md", "kept"},
	} {
		if _, err := e.pool.Exec(`
			INSERT INTO skill_files (skill_id, path, content_text, is_binary, size_bytes)
			VALUES ($1, $2, $3, false, $4)`, legacyID, f.path, f.content, len(f.content)); err != nil {
			t.Fatalf("insert %s: %v", f.path, err)
		}
	}

	// An edit of another skill re-renders the whole plugin.
	before := e.dbVersion()
	e.mustStatus(e.do(e.app.handleUpdateSkill, e.owner, http.MethodPut,
		jsonBody(map[string]string{"description": "a skill", "body": "edited body"}), "skill", "clean"),
		http.StatusNoContent, "edit after a stored clash")
	if out, _ := e.gitObject("-p", "skills/clean/SKILL.md"); !strings.Contains(out, "edited body") {
		t.Errorf("the edit did not reach git: %q", out)
	}
	if typ, _ := e.gitObject("-t", "skills/legacy/ref"); typ != "tree" {
		t.Errorf("skills/legacy/ref is %q, want the folder", typ)
	}
	if out, _ := e.gitObject("-p", "skills/legacy/ref/x.md"); out != "below" {
		t.Errorf("skills/legacy/ref/x.md = %q", out)
	}
	if out, _ := e.gitObject("-p", "skills/legacy/keep.md"); out != "kept" {
		t.Errorf("skills/legacy/keep.md = %q", out)
	}
	if want := fmt.Sprintf(`WARN: plugin %q skill "legacy": file "ref" not published: it conflicts with "ref/x.md"`, e.plugin); !strings.Contains(logs.String(), want) {
		t.Errorf("WARN missing; want %q in log:\n%s", want, logs.String())
	}

	// The skill API objects name the file left out.
	rec := e.do(e.app.handleGetPlugin, e.owner, http.MethodGet, "")
	e.mustStatus(rec, http.StatusOK, "get plugin")
	var got Plugin
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, s := range got.Skills {
		switch s.Name {
		case "legacy":
			if len(s.FileConflicts) != 1 || s.FileConflicts[0] != "ref" {
				t.Errorf("legacy fileConflicts = %v, want [ref]", s.FileConflicts)
			}
		case "clean":
			if s.FileConflicts != nil {
				t.Errorf("clean fileConflicts = %v, want none", s.FileConflicts)
			}
		}
	}
	if !strings.Contains(rec.Body.String(), `"fileConflicts":["ref"]`) {
		t.Errorf("JSON lacks the conflict list: %s", rec.Body.String())
	}
	cs := connectMCP(t, e.app, context.WithValue(context.Background(), ctxUserKey, e.owner))
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_skill",
		Arguments: map[string]any{"plugin": e.plugin, "skill": "legacy"}})
	if err != nil || res.IsError {
		t.Fatalf("get_skill: %v %v", err, res)
	}
	if text := resultText(t, res); !strings.Contains(text, "fileConflicts") {
		t.Errorf("get_skill lacks fileConflicts: %s", text)
	}

	// A file write that does not clash still works on such a skill, but a
	// revert to a snapshot holding the clash is refused.
	e.mustStatus(e.upsert("legacy", "more.md", "x"), http.StatusOK, "unrelated upsert on a skill with a clash")
	var snap int
	if err := e.pool.QueryRow(`SELECT MAX(version) FROM skill_versions WHERE skill_id = $1`, legacyID).Scan(&snap); err != nil {
		t.Fatal(err)
	}
	rec = e.do(e.app.handleRevertSkill, e.owner, http.MethodPost, "", "skill", "legacy", "version", fmt.Sprint(snap))
	e.mustStatus(rec, http.StatusConflict, "revert to a snapshot with a clash")
	if got := errorOf(rec); !strings.HasPrefix(got, `cannot revert: path "ref/x.md" conflicts with "ref" in that version`) {
		t.Errorf("revert error = %q", got)
	}

	// An admin lock of the broken skill still publishes (and withdraws it).
	v := e.dbVersion()
	if rec := e.do(e.app.handleLockSkill, e.admin, http.MethodPost, `{"reason":"review"}`, "skill", "legacy"); rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("lock: status %d; body=%s", rec.Code, readBody(rec))
	}
	e.expectVersion("lock", semver.Bump(v, semver.BumpMajor))
	if _, ok := e.gitObject("-t", "skills/legacy/SKILL.md"); ok {
		t.Error("the locked skill is still in git")
	}
	if before == e.dbVersion() {
		t.Error("version did not move")
	}
}

// TestFirstSkillBumpsPatch_Integration: adding the first skill to a plugin
// bumps the patch (a client that installed the empty plugin must pull it),
// later skills the major, over REST, MCP and the zip import alike.
func TestFirstSkillBumpsPatch_Integration(t *testing.T) {
	e := newPluginEnv(t, "first-skill")
	v := e.dbVersion()
	e.createSkill("one")
	e.expectVersion("first skill over REST", semver.Bump(v, semver.BumpPatch))
	v = e.dbVersion()
	e.createSkill("two")
	e.expectVersion("second skill over REST", semver.Bump(v, semver.BumpMajor))

	// MCP, on a second plugin of the same owner.
	m := &pluginEnv{t: t, app: e.app, pool: e.pool, owner: e.owner, admin: e.admin, plugin: "first-skill-mcp"}
	createPluginForMove(t, e.app, e.owner, m.plugin)
	cs := connectMCP(t, e.app, context.WithValue(context.Background(), ctxUserKey, e.owner))
	create := func(name string) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "create_skill", Arguments: map[string]any{
			"plugin": m.plugin, "name": name, "description": "d", "body": "b",
		}})
		if err != nil || res.IsError {
			t.Fatalf("create_skill %s: %v %s", name, err, resultText(t, res))
		}
	}
	v = m.dbVersion()
	create("one")
	m.expectVersion("first skill over MCP", semver.Bump(v, semver.BumpPatch))
	v = m.dbVersion()
	create("two")
	m.expectVersion("second skill over MCP", semver.Bump(v, semver.BumpMajor))

	// Zip import, on a third plugin.
	z := &pluginEnv{t: t, app: e.app, pool: e.pool, owner: e.owner, admin: e.admin, plugin: "first-skill-zip"}
	createPluginForMove(t, e.app, e.owner, z.plugin)
	v = z.dbVersion()
	z.mustStatus(z.importZip(map[string]string{"SKILL.md": "---\nname: one\ndescription: d\n---\nbody\n"}),
		http.StatusOK, "first import")
	z.expectVersion("first skill by import", semver.Bump(v, semver.BumpPatch))
	v = z.dbVersion()
	z.mustStatus(z.importZip(map[string]string{"SKILL.md": "---\nname: two\ndescription: d\n---\nbody\n"}),
		http.StatusOK, "second import")
	z.expectVersion("second skill by import", semver.Bump(v, semver.BumpMajor))
}
