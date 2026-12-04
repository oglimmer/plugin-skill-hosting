package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAPITokenHasNoAdminRights_Integration: the API token leaves the browser
// (marketplace URLs, the MCP tool get_marketplace_url), so on /api it acts as
// a plain user even for an admin. Admin acts need the browser session.
func TestAPITokenHasNoAdminRights_Integration(t *testing.T) {
	pool := requireTestDB(t)
	app := newIntegrationApp(t, pool)
	app.Cfg.JWTSecret = "api-token-rights-test-secret-0123456789"
	h := NewRouter(app)
	admin := seedUser(t, pool, "tokrights-admin", true)

	const apiTok = "tokrights-api-token-0123456789abcdef"
	if _, err := pool.ExecContext(context.Background(),
		`UPDATE users SET api_token_hash = $1 WHERE id = $2`, sha256hex(apiTok), admin.ID); err != nil {
		t.Fatal(err)
	}
	session, err := app.issueToken(admin.ID, admin.TokenVersion)
	if err != nil {
		t.Fatal(err)
	}
	do := func(tok, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	want := func(rec *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if rec.Code != code {
			t.Fatalf("%s = %d, want %d; body=%s", what, rec.Code, code, readBody(rec))
		}
	}

	// Plain-user work still works with the API token.
	want(do(apiTok, http.MethodPost, "/api/plugins", `{"name":"tokrights-plugin","description":"d","version":"0.1.0"}`), 200, "create plugin by API token")
	base := "/api/plugins/tokrights-plugin"

	// An admin's MCP server write by API token is not published on its own.
	rec := do(apiTok, http.MethodPost, base+"/mcp-servers", `{"name":"srv","type":"http","url":"https://mcp.example.com/mcp"}`)
	want(rec, 200, "create mcp server by API token")
	var srv struct{ Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &srv); err != nil || srv.Status != "pending" {
		t.Fatalf("mcp server by API token: status %q (err %v), want pending", srv.Status, err)
	}

	// Admin acts: refused with the API token, allowed with the session.
	approve := `{"type":"http","url":"https://mcp.example.com/mcp"}`
	want(do(apiTok, http.MethodPost, base+"/mcp-servers/srv/approve", approve), 403, "approve by API token")
	want(do(apiTok, http.MethodGet, "/api/users", ""), 403, "list users by API token")
	want(do(session, http.MethodPost, base+"/mcp-servers/srv/approve", approve), 200, "approve by session")
	want(do(session, http.MethodGet, "/api/users", ""), 200, "list users by session")

	// The API token cannot replace itself or sign the owner out.
	want(do(apiTok, http.MethodPost, "/api/me/token/regenerate", ""), 403, "regenerate by API token")
	want(do(apiTok, http.MethodPost, "/api/me/sessions/revoke", ""), 403, "revoke by API token")
	want(do(session, http.MethodPost, "/api/me/token/regenerate", ""), 200, "regenerate by session")
}
