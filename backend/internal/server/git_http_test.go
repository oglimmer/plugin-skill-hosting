package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sosedoff/gitkit"

	"marketplace/internal/config"
)

// testGit runs git with a fixed identity and no prompts, failing the test on
// error unless allowFail is set.
func testGit(t *testing.T, dir string, allowFail bool, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@local",
		"GIT_CONFIG_NOSYSTEM=1",
		"HOME="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil && !allowFail {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), err
}

// seedCommit commits a file in a scratch work tree and pushes it locally into
// bare, the same way the server publishes.
func seedCommit(t *testing.T, work, bare, file, content string) string {
	t.Helper()
	if _, err := os.Stat(filepath.Join(work, ".git")); err != nil {
		testGit(t, "", false, "init", "-b", "main", work)
		testGit(t, work, false, "remote", "add", "origin", bare)
	}
	if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, false, "add", "-A")
	testGit(t, work, false, "commit", "-m", "add "+file)
	testGit(t, work, false, "push", "origin", "HEAD:refs/heads/main")
	out, _ := testGit(t, work, false, "rev-parse", "HEAD")
	return strings.TrimSpace(out)
}

func refsOf(t *testing.T, bare string) string {
	t.Helper()
	out, _ := testGit(t, bare, false, "for-each-ref", "--format=%(refname) %(objectname)")
	return out
}

type gitHTTPEnv struct {
	app  *App
	srv  *httptest.Server
	bare string
	seed string // server-side work tree used to publish
	tip  string
}

func newGitHTTPEnv(t *testing.T) *gitHTTPEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	a := &App{Cfg: config.Config{DataDir: t.TempDir()}}
	if err := a.ensureBareRepo(context.Background(), "alpha"); err != nil {
		t.Fatal(err)
	}
	bare := a.repoPath("alpha")
	seed := filepath.Join(t.TempDir(), "seed")
	tip := seedCommit(t, seed, bare, "a.txt", "one\n")

	r := chi.NewRouter()
	r.Mount("/git", a.gitHandler())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &gitHTTPEnv{app: a, srv: srv, bare: bare, seed: seed, tip: tip}
}

func (e *gitHTTPEnv) cloneURL() string { return e.srv.URL + "/git/alpha.git" }

func TestGitHTTP_CloneAndFetch(t *testing.T) {
	e := newGitHTTPEnv(t)
	for _, proto := range []string{"0", "2"} {
		t.Run("protocol v"+proto, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "clone")
			testGit(t, "", false, "-c", "protocol.version="+proto, "clone", e.cloneURL(), dst)
			head, _ := testGit(t, dst, false, "rev-parse", "HEAD")
			if strings.TrimSpace(head) != e.tip {
				t.Fatalf("clone HEAD = %s, want %s", head, e.tip)
			}

			next := seedCommit(t, e.seed, e.bare, "b"+proto+".txt", "two\n")
			e.tip = next
			testGit(t, dst, false, "-c", "protocol.version="+proto, "fetch", "origin")
			got, _ := testGit(t, dst, false, "rev-parse", "origin/main")
			if strings.TrimSpace(got) != next {
				t.Fatalf("fetched origin/main = %s, want %s", got, next)
			}
			testGit(t, dst, false, "-c", "protocol.version="+proto, "pull", "--ff-only")
			got, _ = testGit(t, dst, false, "rev-parse", "HEAD")
			if strings.TrimSpace(got) != next {
				t.Fatalf("pulled HEAD = %s, want %s", got, next)
			}
		})
	}
}

func TestGitHTTP_PushRefused(t *testing.T) {
	e := newGitHTTPEnv(t)
	dst := filepath.Join(t.TempDir(), "clone")
	testGit(t, "", false, "clone", e.cloneURL(), dst)
	before := refsOf(t, e.bare)

	if err := os.WriteFile(filepath.Join(dst, "evil.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, dst, false, "add", "-A")
	testGit(t, dst, false, "commit", "-m", "evil")

	cases := map[string][]string{
		"plain push":  {"push", "origin", "HEAD:refs/heads/main"},
		"force push":  {"push", "--force", "origin", "HEAD:refs/heads/main"},
		"new branch":  {"push", "origin", "HEAD:refs/heads/evil"},
		"delete main": {"push", "origin", ":refs/heads/main"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if out, err := testGit(t, dst, true, args...); err == nil {
				t.Fatalf("push succeeded, want refusal:\n%s", out)
			}
			if after := refsOf(t, e.bare); after != before {
				t.Fatalf("bare refs changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}

	// A force push of unrelated history, which would discard published commits.
	testGit(t, dst, false, "checkout", "--orphan", "rewrite")
	testGit(t, dst, false, "commit", "-m", "rewritten history")
	if out, err := testGit(t, dst, true, "push", "--force", "origin", "HEAD:refs/heads/main"); err == nil {
		t.Fatalf("force push of rewritten history succeeded:\n%s", out)
	}
	if after := refsOf(t, e.bare); after != before {
		t.Fatalf("bare refs changed after force push:\nbefore %s\nafter  %s", before, after)
	}
}

func TestGitHTTP_ReceivePackEndpointsForbidden(t *testing.T) {
	e := newGitHTTPEnv(t)
	check := func(method, path string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(""))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s = %d, want 403", method, path, resp.StatusCode)
		}
		if !strings.Contains(string(body), "read-only") {
			t.Fatalf("%s %s body = %q, want read-only message", method, path, body)
		}
	}
	check(http.MethodGet, "/git/alpha.git/info/refs?service=git-receive-pack")
	check(http.MethodPost, "/git/alpha.git/git-receive-pack")
}

// rawGet sends a request line verbatim over a TCP connection so that neither
// net/url nor the client cleans or re-escapes the path.
func rawGet(t *testing.T, srv *httptest.Server, target string) int {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, u.Host)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestGitHTTP_PathTraversalAndOtherPathsRefused(t *testing.T) {
	e := newGitHTTPEnv(t)
	// A git repo next to repos/, as the server's work trees are.
	work := filepath.Join(e.app.Cfg.DataDir, "work", "alpha")
	testGit(t, "", false, "init", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "w.txt"), []byte("w\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, work, false, "add", "-A")
	testGit(t, work, false, "commit", "-m", "work tree")

	// Premise: gitkit on its own does serve that repo through the raw path.
	bareKit := gitkit.New(gitkit.Config{Dir: filepath.Join(e.app.Cfg.DataDir, "repos")})
	unfiltered := httptest.NewServer(http.StripPrefix("/git", bareKit))
	defer unfiltered.Close()
	if code := rawGet(t, unfiltered, "/git/../work/alpha/.git/info/refs?service=git-upload-pack"); code != http.StatusOK {
		t.Fatalf("premise: unfiltered gitkit traversal = %d, want 200", code)
	}

	// Sanity: the allowed request itself passes on the same raw channel.
	if code := rawGet(t, e.srv, "/git/alpha.git/info/refs?service=git-upload-pack"); code != http.StatusOK {
		t.Fatalf("allowed info/refs = %d, want 200", code)
	}

	refused := []string{
		"/git/../work/alpha/.git/info/refs?service=git-upload-pack",
		"/git/%2e%2e/work/alpha/.git/info/refs?service=git-upload-pack",
		"/git/%2E%2E/work/alpha/.git/info/refs?service=git-upload-pack",
		"/git/..%2fwork%2falpha%2f.git/info/refs?service=git-upload-pack",
		"/git//alpha.git/info/refs?service=git-upload-pack",
		"/git/alpha.git//info/refs?service=git-upload-pack",
		"/git/alpha%2egit/info/refs?service=git-upload-pack",
		"/git/alpha.git/info/refs",
		"/git/alpha.git/info/refs?service=git-upload-pack&x=1",
		"/git/alpha.git/info/refs?service=git-upload-pack-x",
		"/git/alpha.git/HEAD",
		"/git/alpha.git/objects/info/packs",
		"/git/alpha.git/config",
		"/git/alpha.git/git-upload-pack",
	}
	for _, target := range refused {
		if code := rawGet(t, e.srv, target); code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", target, code)
		}
	}

	// Opaque keeps the path exactly as written through the Go client too.
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL, nil)
	req.URL.Opaque = "/git/../work/alpha/.git/info/refs"
	req.URL.RawQuery = "service=git-upload-pack"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("opaque traversal = %d, want 403", resp.StatusCode)
	}
}

func TestEnsureBareRepo_RejectsLocalForcePush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	a := &App{Cfg: config.Config{DataDir: t.TempDir()}}
	if err := a.ensureBareRepo(context.Background(), "alpha"); err != nil {
		t.Fatal(err)
	}
	bare := a.repoPath("alpha")
	work := filepath.Join(t.TempDir(), "w")
	seedCommit(t, work, bare, "a.txt", "1\n")
	seedCommit(t, work, bare, "b.txt", "2\n")
	before := refsOf(t, bare)

	testGit(t, work, false, "reset", "--hard", "HEAD~1")
	if out, err := testGit(t, work, true, "push", "--force", "origin", "HEAD:refs/heads/main"); err == nil {
		t.Fatalf("local force push succeeded:\n%s", out)
	}
	if out, err := testGit(t, work, true, "push", "origin", ":refs/heads/main"); err == nil {
		t.Fatalf("local delete of main succeeded:\n%s", out)
	}
	if after := refsOf(t, bare); after != before {
		t.Fatalf("bare refs changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestHardenExistingBareRepos(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	a := &App{Cfg: config.Config{DataDir: t.TempDir()}}
	bare := a.repoPath("legacy")
	// Created the old way, without the receive.* settings.
	testGit(t, "", false, "init", "--bare", "-b", "main", bare)
	if out, _ := testGit(t, bare, true, "config", "--get", "receive.denyNonFastForwards"); strings.TrimSpace(out) != "" {
		t.Fatalf("precondition: setting already present: %q", out)
	}

	a.hardenExistingBareRepos(context.Background())

	for _, kv := range bareRepoHardening {
		out, _ := testGit(t, bare, false, "config", "--get", kv[0])
		if strings.TrimSpace(out) != kv[1] {
			t.Errorf("%s = %q, want %q", kv[0], strings.TrimSpace(out), kv[1])
		}
	}
}
