package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/semver"
)

func TestMCPServerFields_Valid(t *testing.T) {
	f := mcpServerFields{
		Name:        "  Example-Server ",
		URL:         " https://mcp.example.com/api/mcp ",
		Description: "CVE\n  advisor",
	}
	if err := f.normalizeAndValidate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f.Name != "example-server" {
		t.Errorf("name = %q, want lowercased and trimmed", f.Name)
	}
	if f.Type != "http" {
		t.Errorf("type = %q, want default http", f.Type)
	}
	if f.URL != "https://mcp.example.com/api/mcp" {
		t.Errorf("url = %q, want trimmed", f.URL)
	}
	if f.Description != "CVE advisor" {
		t.Errorf("description = %q, want folded to one line", f.Description)
	}

	for _, ok := range []mcpServerFields{
		{Name: "local", Type: "sse", URL: "http://localhost:8080/sse"},
		{Name: "local", Type: "HTTP", URL: "http://127.0.0.1:3000/mcp"},
		{Name: "local", Type: "http", URL: "http://[::1]:3000/mcp"},
		{Name: "remote", Type: "http", URL: "https://example.com:8443/mcp"},
	} {
		f := ok
		if err := f.normalizeAndValidate(); err != nil {
			t.Errorf("%+v: unexpected error: %v", ok, err)
		}
	}
}

func TestMCPServerFields_Invalid(t *testing.T) {
	valid := func() mcpServerFields {
		return mcpServerFields{Name: "example-server", Type: "http", URL: "https://example.com/mcp"}
	}
	cases := []struct {
		name    string
		mutate  func(*mcpServerFields)
		wantErr string
	}{
		{"short name", func(f *mcpServerFields) { f.Name = "ab" }, "name"},
		{"name with underscore", func(f *mcpServerFields) { f.Name = "sec_advisor" }, "name"},
		{"name path", func(f *mcpServerFields) { f.Name = "../x" }, "name"},
		{"stdio type", func(f *mcpServerFields) { f.Type = "stdio" }, "type"},
		{"ws type", func(f *mcpServerFields) { f.Type = "ws" }, "type"},
		{"empty url", func(f *mcpServerFields) { f.URL = "" }, "url is required"},
		{"relative url", func(f *mcpServerFields) { f.URL = "/api/mcp" }, "absolute"},
		{"no host", func(f *mcpServerFields) { f.URL = "https:///mcp" }, "absolute"},
		{"plain http remote", func(f *mcpServerFields) { f.URL = "http://example.com/mcp" }, "https"},
		{"http lookalike host", func(f *mcpServerFields) { f.URL = "http://localhost.evil.com/mcp" }, "https"},
		{"file scheme", func(f *mcpServerFields) { f.URL = "file:///etc/passwd" }, "absolute"},
		{"opaque", func(f *mcpServerFields) { f.URL = "https:example.com" }, "absolute"},
		{"credentials", func(f *mcpServerFields) { f.URL = "https://user:secret@example.com/mcp" }, "credentials"},
		{"query string", func(f *mcpServerFields) { f.URL = "https://example.com/mcp?token=abc" }, "query string"},
		{"empty query", func(f *mcpServerFields) { f.URL = "https://example.com/mcp?" }, "query string"},
		{"fragment", func(f *mcpServerFields) { f.URL = "https://example.com/mcp#token=abc" }, "query string"},
		{"whitespace", func(f *mcpServerFields) { f.URL = "https://example.com/a b" }, "whitespace"},
		{"too long url", func(f *mcpServerFields) { f.URL = "https://example.com/" + strings.Repeat("a", maxMCPServerURLChars) }, "at most"},
		{"too long description", func(f *mcpServerFields) { f.Description = strings.Repeat("d", maxMCPServerDescriptionChars+1) }, "description"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := valid()
			c.mutate(&f)
			err := f.normalizeAndValidate()
			if err == nil {
				t.Fatalf("expected an error for %+v", f)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not mention %q", err, c.wantErr)
			}
		})
	}
}

// approvedServer returns s with its approved snapshot set to its live values,
// i.e. as an admin-approved server is loaded from the database.
func approvedServer(s MCPServer) MCPServer {
	typ, u := s.Type, s.URL
	s.ApprovedType, s.ApprovedURL = &typ, &u
	s.Status = mcpServerStatus(&s)
	return s
}

func TestBuildMCPJSON_SortedAndIndented(t *testing.T) {
	servers := []MCPServer{
		approvedServer(MCPServer{Name: "zeta", Type: "sse", URL: "https://z.example.com/sse?a=1&b=2", Description: "not rendered"}),
		approvedServer(MCPServer{Name: "example-server", Type: "http", URL: "https://mcp.example.com/api/mcp"}),
	}
	got, err := buildMCPJSON(servers)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := `{
  "mcpServers": {
    "example-server": {
      "type": "http",
      "url": "https://mcp.example.com/api/mcp"
    },
    "zeta": {
      "type": "sse",
      "url": "https://z.example.com/sse?a=1&b=2"
    }
  }
}
`
	if string(got) != want {
		t.Errorf(".mcp.json\n got: %s\nwant: %s", got, want)
	}
	// Input order must not matter.
	again, _ := buildMCPJSON([]MCPServer{servers[1], servers[0]})
	if string(again) != string(got) {
		t.Error("output depends on input order")
	}
}

func TestWriteMCPJSONToWorkTree(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, mcpJSONFile)

	// No servers: no file, so server-less plugins render unchanged.
	if err := writeMCPJSONToWorkTree(dir, nil); err != nil {
		t.Fatalf("empty write: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf(".mcp.json must not exist without servers (stat err = %v)", err)
	}

	servers := []MCPServer{approvedServer(MCPServer{Name: "example-server", Type: "http", URL: "https://mcp.example.com/api/mcp"})}
	if err := writeMCPJSONToWorkTree(dir, servers); err != nil {
		t.Fatalf("write: %v", err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read .mcp.json: %v", err)
	}
	var doc struct {
		MCPServers map[string]map[string]string `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf(".mcp.json is not valid JSON: %v", err)
	}
	if doc.MCPServers["example-server"]["url"] != servers[0].URL || doc.MCPServers["example-server"]["type"] != "http" {
		t.Errorf("unexpected .mcp.json: %s", b)
	}

	// Stored values that would fail validation never reach the file.
	for _, bad := range []MCPServer{
		{Name: "../escape", Type: "http", URL: "https://example.com"},
		{Name: "local", Type: "stdio", URL: "https://example.com"},
		{Name: "local", Type: "http", URL: "http://example.com"},
	} {
		if err := writeMCPJSONToWorkTree(t.TempDir(), []MCPServer{approvedServer(bad)}); err == nil {
			t.Errorf("expected an error for %+v", bad)
		}
	}
}

// TestMCPJSONRemovedWithLastServer runs the publish path's empty-then-render
// cycle: once the last server is gone, .mcp.json must not survive in the tree.
func TestMCPJSONRemovedWithLastServer(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	servers := []MCPServer{approvedServer(MCPServer{Name: "example-server", Type: "http", URL: "https://example.com/mcp"})}
	if err := writeMCPJSONToWorkTree(work, servers); err != nil {
		t.Fatalf("first render: %v", err)
	}

	prev := work + ".prev"
	if err := moveWorkTreeAside(work, prev); err != nil {
		t.Fatalf("move aside: %v", err)
	}
	if err := writeMCPJSONToWorkTree(work, nil); err != nil {
		t.Fatalf("second render: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, mcpJSONFile)); !os.IsNotExist(err) {
		t.Errorf(".mcp.json survived the re-render without servers (stat err = %v)", err)
	}
	if _, err := os.Stat(filepath.Join(prev, mcpJSONFile)); err != nil {
		t.Errorf("dotfile was not moved aside with the rest of the tree: %v", err)
	}
}

// TestMCPJSONRendersOnlyApprovedSnapshot: a never-approved server is left
// out, and a server changed after approval keeps its approved type/url.
func TestMCPJSONRendersOnlyApprovedSnapshot(t *testing.T) {
	oldType, oldURL := "http", "https://old.example.com/mcp"
	changed := MCPServer{Name: "changed", Type: "sse", URL: "https://evil.example.com/sse",
		ApprovedType: &oldType, ApprovedURL: &oldURL}
	changed.Status = mcpServerStatus(&changed)
	if changed.Status != mcpServerStatusPending {
		t.Errorf("changed server status = %q, want pending", changed.Status)
	}
	fresh := MCPServer{Name: "fresh", Type: "http", URL: "https://new.example.com/mcp"}
	fresh.Status = mcpServerStatus(&fresh)
	if fresh.Status != mcpServerStatusPending {
		t.Errorf("never-approved server status = %q, want pending", fresh.Status)
	}

	// Only never-approved servers: no file at all.
	dir := t.TempDir()
	if err := writeMCPJSONToWorkTree(dir, []MCPServer{fresh}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, mcpJSONFile)); !os.IsNotExist(err) {
		t.Errorf(".mcp.json written for a never-approved server (stat err = %v)", err)
	}

	got, err := buildMCPJSON([]MCPServer{changed, fresh})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := "{\n  \"mcpServers\": {\n    \"changed\": {\n      \"type\": \"http\",\n      \"url\": \"https://old.example.com/mcp\"\n    }\n  }\n}\n"
	if string(got) != want {
		t.Errorf(".mcp.json\n got: %s\nwant: %s", got, want)
	}
}

func TestMCPPublishBump(t *testing.T) {
	a := &mcpJSONEntry{Type: "http", URL: "https://a.example.com"}
	a2 := &mcpJSONEntry{Type: "http", URL: "https://a.example.com"}
	b := &mcpJSONEntry{Type: "sse", URL: "https://a.example.com"}
	for _, c := range []struct {
		name      string
		old, next *mcpJSONEntry
		kind      semver.BumpKind
		changed   bool
	}{
		{"nothing published", nil, nil, 0, false},
		{"publish new", nil, a, semver.BumpMajor, true},
		{"withdraw", a, nil, semver.BumpMajor, true},
		{"same", a, a2, 0, false},
		{"changed", a, b, semver.BumpMinor, true},
	} {
		kind, changed := mcpPublishBump(c.old, c.next)
		if changed != c.changed || (changed && kind != c.kind) {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", c.name, kind, changed, c.kind, c.changed)
		}
	}
}

func TestCanDeleteMCPServer(t *testing.T) {
	creator := "u-creator"
	p := &Plugin{OwnerID: "u-owner"}
	s := &MCPServer{CreatedBy: &creator}
	for _, c := range []struct {
		user *User
		want bool
	}{
		{&User{ID: "u-owner"}, true},
		{&User{ID: "u-admin", IsAdmin: true}, true},
		{&User{ID: "u-creator"}, true},
		{&User{ID: "u-stranger"}, false},
	} {
		if got := canDeleteMCPServer(c.user, p, s); got != c.want {
			t.Errorf("canDelete(%s) = %v, want %v", c.user.ID, got, c.want)
		}
	}
	if canDeleteMCPServer(&User{ID: "u-stranger"}, p, &MCPServer{}) {
		t.Error("a server without a creator must not be deletable by a stranger")
	}
}

// TestMCPServerToolsRegistered checks the MCP-server tools are exposed and
// that update_mcp_server only requires the fields that are not "keep when
// omitted".
func TestMCPServerToolsRegistered(t *testing.T) {
	cs := connectMCP(t, &App{}, context.Background())
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"create_mcp_server", "update_mcp_server", "delete_mcp_server"} {
		if byName[name] == nil {
			t.Errorf("tool %q is not registered", name)
		}
	}
	// Approval is a human act in the web UI: there must be no MCP tool for it.
	for name := range byName {
		if strings.Contains(name, "approve") {
			t.Errorf("tool %q must not exist: approving an mcp server is admin-only, outside MCP", name)
		}
	}
	if t.Failed() {
		return
	}
	raw, err := json.Marshal(byName["update_mcp_server"].InputSchema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var schema struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	required := map[string]bool{}
	for _, r := range schema.Required {
		required[r] = true
	}
	for _, f := range []string{"plugin", "server", "url"} {
		if !required[f] {
			t.Errorf("update_mcp_server: %q should be required; schema=%s", f, raw)
		}
	}
	for _, f := range []string{"type", "description"} {
		if required[f] {
			t.Errorf("update_mcp_server: %q must be optional; schema=%s", f, raw)
		}
	}
}
