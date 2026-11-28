package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"marketplace/internal/semver"
)

// gitServe mounts the /git handler the way production does and returns the
// server's base URL.
func gitServe(t *testing.T, app *App) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(app.Cfg.DataDir, "repos"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Mount("/git", app.gitHandler())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

func (e *pluginEnv) pluginID() string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(`SELECT id FROM plugins WHERE name = $1 ORDER BY (deleted_at IS NULL) DESC, deleted_at DESC LIMIT 1`,
		e.plugin).Scan(&id); err != nil {
		e.t.Fatalf("plugin id: %v", err)
	}
	return id
}

func (e *pluginEnv) deletePlugin() {
	e.t.Helper()
	e.mustStatus(e.do(e.app.handleDeletePlugin, e.owner, http.MethodDelete, ""), http.StatusNoContent, "delete plugin")
}

func (e *pluginEnv) restorePlugin() *httptest.ResponseRecorder {
	return e.do(e.app.handleRestorePlugin, e.owner, http.MethodPost, "")
}

// statusOf GETs a raw URL (no path cleaning by the client) and returns the
// status code.
func statusOf(t *testing.T, rawURL string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

// TestPluginRestoreKeepsHistory_Integration: a soft delete parks the bare repo
// out of reach of /git; a restore brings it back so existing clones pull the
// restored state as a fast-forward, with a patch bump.
func TestPluginRestoreKeepsHistory_Integration(t *testing.T) {
	e := newPluginEnv(t, "restore-hist")
	base := gitServe(t, e.app)
	e.createSkill("kept")
	e.mustStatus(e.upsert("kept", "notes.md", "v1"), http.StatusOK, "upsert")
	id := e.pluginID()
	cloneURL := base + "/git/" + e.plugin + ".git"

	clone := filepath.Join(t.TempDir(), "clone")
	testGit(t, "", false, "clone", cloneURL, clone)
	oldTip, _ := testGit(t, clone, false, "rev-parse", "HEAD")
	oldTip = strings.TrimSpace(oldTip)
	versionAtDelete := e.dbVersion()

	e.deletePlugin()

	// Not cloneable any more, and nothing is served from the parked repo.
	if _, err := testGit(t, "", true, "clone", cloneURL, filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("a soft-deleted plugin is still cloneable")
	}
	parked := e.app.parkedRepoPath(id)
	if _, err := os.Stat(filepath.Join(parked, "HEAD")); err != nil {
		t.Fatalf("bare repo not parked at %s: %v", parked, err)
	}
	for _, p := range []string{
		"/git/" + e.plugin + ".git/info/refs?service=git-upload-pack",
		"/git/" + id + ".git/info/refs?service=git-upload-pack",
		"/git/../repos-deleted/" + id + ".git/info/refs?service=git-upload-pack",
		"/git/%2e%2e/repos-deleted/" + id + ".git/info/refs?service=git-upload-pack",
		"/git/..%2frepos-deleted%2f" + id + ".git/info/refs?service=git-upload-pack",
		"/git/repos-deleted/" + id + ".git/info/refs?service=git-upload-pack",
	} {
		if code := statusOf(t, base+p); code == http.StatusOK {
			t.Errorf("GET %s = 200, want it refused", p)
		}
	}
	if _, err := testGit(t, "", true, "clone", base+"/git/"+id+".git", filepath.Join(t.TempDir(), "byid")); err == nil {
		t.Error("the parked repo is cloneable by its id")
	}

	// A startup rematerialize ignores the soft-deleted plugin and the parked
	// directory.
	e.app.RematerializeAll(context.Background())
	if _, err := os.Stat(e.app.repoPath(e.plugin)); !os.IsNotExist(err) {
		t.Errorf("rematerialize brought a deleted plugin back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parked, "HEAD")); err != nil {
		t.Errorf("rematerialize touched the parked repo: %v", err)
	}
	// A setting missing from the parked repo is put back on restore.
	testGit(t, parked, false, "config", "--unset", "receive.denyNonFastForwards")

	rec := e.restorePlugin()
	e.mustStatus(rec, http.StatusOK, "restore")
	want := semver.Bump(versionAtDelete, semver.BumpPatch)
	e.expectVersion("restore", want)
	if _, err := os.Stat(parked); !os.IsNotExist(err) {
		t.Errorf("parked repo still there after restore: %v", err)
	}
	if out, _ := testGit(t, e.app.repoPath(e.plugin), false, "config", "receive.denyNonFastForwards"); strings.TrimSpace(out) != "true" {
		t.Errorf("restored repo lacks the hardening config: %q", out)
	}

	testGit(t, clone, false, "pull", "--ff-only")
	if _, err := testGit(t, clone, true, "merge-base", "--is-ancestor", oldTip, "HEAD"); err != nil {
		t.Errorf("the restored history does not contain the old tip %s", oldTip)
	}
	if b, err := os.ReadFile(filepath.Join(clone, ".claude-plugin", "plugin.json")); err != nil || !strings.Contains(string(b), `"version": "`+want+`"`) {
		t.Errorf("pulled plugin.json lacks version %s: %s %v", want, b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "skills", "kept", "notes.md")); string(b) != "v1" {
		t.Errorf("pulled skill file = %q", b)
	}
}

// TestPluginRestoreTakenName_Integration: while a new plugin holds the name,
// the old one cannot be restored (as before), and neither repo is touched.
// Bringing a parked repo back never overwrites a repo already under the name.
func TestPluginRestoreTakenName_Integration(t *testing.T) {
	e := newPluginEnv(t, "restore-taken")
	base := gitServe(t, e.app)
	e.createSkill("old-skill")
	oldID := e.pluginID()
	oldTip, _ := testGit(t, e.app.repoPath(e.plugin), false, "rev-parse", "main")
	e.deletePlugin()

	createPluginForMove(t, e.app, e.owner, e.plugin)
	newID := e.pluginID()
	if newID == oldID {
		t.Fatal("expected a new plugin row")
	}
	e.createSkill("new-skill")
	newTip, _ := testGit(t, e.app.repoPath(e.plugin), false, "rev-parse", "main")

	rec := e.restorePlugin()
	if rec.Code == http.StatusOK {
		t.Fatalf("restore over a taken name succeeded: %s", readBody(rec))
	}
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusConflict {
		t.Errorf("restore over a taken name: status %d; body=%s", rec.Code, readBody(rec))
	}

	// Bringing the old repo back by hand also refuses to overwrite.
	moved, err := e.app.unparkInternalRepo(context.Background(), oldID, e.plugin)
	if err != nil || moved {
		t.Errorf("unpark over an existing repo = %v, %v; want false, nil", moved, err)
	}
	if got, _ := testGit(t, e.app.parkedRepoPath(oldID), false, "rev-parse", "main"); got != oldTip {
		t.Errorf("parked repo changed: %s, want %s", got, oldTip)
	}
	if got, _ := testGit(t, e.app.repoPath(e.plugin), false, "rev-parse", "main"); got != newTip {
		t.Errorf("the new plugin's repo changed: %s, want %s", got, newTip)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	testGit(t, "", false, "clone", base+"/git/"+e.plugin+".git", clone)
	if _, err := os.Stat(filepath.Join(clone, "skills", "new-skill", "SKILL.md")); err != nil {
		t.Errorf("the served repo is not the new plugin's: %v", err)
	}
}

// TestPluginRestoreWithoutParkedRepo_Integration: a plugin deleted before
// parking existed (or on an ephemeral data dir) restores as it always did, in
// a new repo, still with the patch bump.
func TestPluginRestoreWithoutParkedRepo_Integration(t *testing.T) {
	e := newPluginEnv(t, "restore-nopark")
	base := gitServe(t, e.app)
	e.createSkill("only")
	id := e.pluginID()
	e.deletePlugin()
	if err := os.RemoveAll(e.app.parkedRepoPath(id)); err != nil {
		t.Fatal(err)
	}
	versionAtDelete := e.dbVersion0()

	e.mustStatus(e.restorePlugin(), http.StatusOK, "restore")
	e.expectVersion("restore", semver.Bump(versionAtDelete, semver.BumpPatch))
	clone := filepath.Join(t.TempDir(), "clone")
	testGit(t, "", false, "clone", base+"/git/"+e.plugin+".git", clone)
	if _, err := os.Stat(filepath.Join(clone, "skills", "only", "SKILL.md")); err != nil {
		t.Errorf("restored plugin lacks its skill: %v", err)
	}
}

// dbVersion0 reads the version of the plugin whatever its delete state.
func (e *pluginEnv) dbVersion0() string {
	e.t.Helper()
	var v string
	if err := e.pool.QueryRow(`SELECT version FROM plugins WHERE id = $1`, e.pluginID()).Scan(&v); err != nil {
		e.t.Fatalf("read plugin version: %v", err)
	}
	return v
}
