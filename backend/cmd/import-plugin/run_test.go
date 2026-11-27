package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recorded struct {
	method, path, auth string
	body               string
}

// fakeServer records every request and answers 200, or 409 on plugin create
// when exists is set.
func fakeServer(t *testing.T, exists bool) (*httptest.Server, func() []recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), string(b)})
		mu.Unlock()
		if exists && r.Method == http.MethodPost && r.URL.Path == "/api/plugins" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"plugin name already taken"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recorded {
		mu.Lock()
		defer mu.Unlock()
		return append([]recorded(nil), reqs...)
	}
}

func testPluginDir(t *testing.T) string {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".claude-plugin/plugin.json": `{"name": "demo", "description": "d", "hooks": "./hooks/extra.json"}`,
		"skills/one/SKILL.md":        "---\nname: one\ndescription: x\n---\nbody\n",
		"hooks/extra.json":           `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "x"}]}]}}`,
		"hooks/lib/run.sh":           "#!/bin/sh\necho hi\n",
	})
	return dir
}

func TestRunImportsSkillsThenHooks(t *testing.T) {
	srv, reqs := fakeServer(t, false)
	if err := run(srv.URL, "tok", testPluginDir(t), false); err != nil {
		t.Fatal(err)
	}
	got := reqs()
	var seq []string
	for _, r := range got {
		seq = append(seq, r.method+" "+r.path)
		if r.auth != "Bearer tok" {
			t.Errorf("%s %s: auth = %q", r.method, r.path, r.auth)
		}
	}
	want := []string{
		"POST /api/plugins",
		"POST /api/plugins/demo/skills/import",
		"PUT /api/plugins/demo/hooks/files/lib/run.sh",
		"PUT /api/plugins/demo/hooks/files/hooks.json",
	}
	if strings.Join(seq, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(seq, "\n"), strings.Join(want, "\n"))
	}
	var body struct{ Content string }
	if err := json.Unmarshal([]byte(got[3].body), &body); err != nil || !strings.Contains(body.Content, `"Stop"`) {
		t.Errorf("hooks.json body = %q (%v)", got[3].body, err)
	}
	if err := json.Unmarshal([]byte(got[2].body), &body); err != nil || body.Content != "#!/bin/sh\necho hi\n" {
		t.Errorf("run.sh body = %q", got[2].body)
	}
}

func TestRunHooksOnlySkipsCreateAndSkills(t *testing.T) {
	srv, reqs := fakeServer(t, true) // the plugin exists: a create would fail
	if err := run(srv.URL, "tok", testPluginDir(t), true); err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs() {
		if !strings.HasPrefix(r.path, "/api/plugins/demo/hooks/files/") || r.method != http.MethodPut {
			t.Errorf("--hooks-only sent %s %s", r.method, r.path)
		}
	}
	if n := len(reqs()); n != 2 {
		t.Errorf("--hooks-only sent %d requests, want 2", n)
	}
}

func TestRunStopsWhenPluginExists(t *testing.T) {
	srv, reqs := fakeServer(t, true)
	err := run(srv.URL, "tok", testPluginDir(t), false)
	if err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Fatalf("err = %v, want the 409 message", err)
	}
	if n := len(reqs()); n != 1 {
		t.Errorf("sent %d requests after the failed create, want only the create", n-1)
	}
}
