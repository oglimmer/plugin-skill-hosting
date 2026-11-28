package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

// MCPServer is a remote MCP server a plugin ships. All of a plugin's servers
// are rendered into one .mcp.json at the plugin root, which Claude Code reads
// on install to configure them.
//
// Only remote servers exist here (type http or sse, an https URL). A stdio
// server would run a command on every installing user's machine, and headers
// would put secrets into git; servers that need auth use OAuth instead.
type MCPServer struct {
	ID       string `json:"id"`
	PluginID string `json:"pluginId"`
	Name     string `json:"name"`
	// Type is the transport: "http" (streamable HTTP) or "sse".
	Type string `json:"type"`
	URL  string `json:"url"`
	// Description is shown in the web UI only; it is not rendered.
	Description   string    `json:"description"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	CreatedBy     *string   `json:"createdBy,omitempty"`
	CreatedByName *string   `json:"createdByName,omitempty"`
	UpdatedBy     *string   `json:"updatedBy,omitempty"`
	UpdatedByName *string   `json:"updatedByName,omitempty"`

	// Admin approval. Only the approved snapshot (ApprovedType/ApprovedURL)
	// is rendered into .mcp.json: a URL can point at a server whose tool
	// descriptions prompt-inject every installer's Claude, so a human admin
	// has to approve each type/url before it reaches git. Both are nil when
	// the server was never approved. Status is derived: "approved" when the
	// live type/url equal the snapshot, otherwise "pending".
	Status         string     `json:"status"`
	ApprovedType   *string    `json:"approvedType,omitempty"`
	ApprovedURL    *string    `json:"approvedUrl,omitempty"`
	ApprovedAt     *time.Time `json:"approvedAt,omitempty"`
	ApprovedBy     *string    `json:"approvedBy,omitempty"`
	ApprovedByName *string    `json:"approvedByName,omitempty"`
}

const (
	mcpServerStatusApproved = "approved"
	mcpServerStatusPending  = "pending"
)

// published returns the approved snapshot that .mcp.json renders, and false
// when the server was never approved.
func (s *MCPServer) published() (mcpJSONEntry, bool) {
	if s.ApprovedType == nil || s.ApprovedURL == nil {
		return mcpJSONEntry{}, false
	}
	return mcpJSONEntry{Type: *s.ApprovedType, URL: *s.ApprovedURL}, true
}

// mcpServerStatus derives the approval status from the live values and the
// approved snapshot.
func mcpServerStatus(s *MCPServer) string {
	if pub, ok := s.published(); ok && pub.Type == s.Type && pub.URL == s.URL {
		return mcpServerStatusApproved
	}
	return mcpServerStatusPending
}

const (
	maxMCPServerURLChars         = 2048
	maxMCPServerDescriptionChars = 1024
	// mcpJSONFile is the file Claude Code reads plugin MCP servers from.
	mcpJSONFile = ".mcp.json"
)

// mcpServerTypes are the allowed transports. stdio is deliberately missing.
var mcpServerTypes = map[string]bool{"http": true, "sse": true}

// errMCPServerExists is returned by insertMCPServer on a (plugin, name) collision.
var errMCPServerExists = errors.New("mcp server with that name already exists")

// mcpServerFields is the editable content of an MCP server, shared by the REST
// and MCP write paths so both validate and store exactly the same way.
type mcpServerFields struct {
	Name        string
	Type        string
	URL         string
	Description string
}

// normalizeAndValidate trims the fields and checks every rule. The returned
// error text is safe to hand straight back to the caller.
func (f *mcpServerFields) normalizeAndValidate() error {
	f.Name = strings.TrimSpace(strings.ToLower(f.Name))
	if !slugRe.MatchString(f.Name) {
		return errors.New("mcp server name must be 3-64 chars, lowercase, [a-z0-9-]")
	}

	f.Type = strings.TrimSpace(strings.ToLower(f.Type))
	if f.Type == "" {
		f.Type = "http"
	}
	if !mcpServerTypes[f.Type] {
		return errors.New(`type must be "http" or "sse" (only remote MCP servers are supported)`)
	}

	f.URL = strings.TrimSpace(f.URL)
	if err := validateMCPServerURL(f.URL); err != nil {
		return err
	}

	// The description is a single line in the UI: fold line breaks to spaces.
	f.Description = strings.TrimSpace(strings.Join(strings.Fields(f.Description), " "))
	if n := descriptionLen(f.Description); n > maxMCPServerDescriptionChars {
		return fmt.Errorf("description must be at most %d characters (got %d)", maxMCPServerDescriptionChars, n)
	}
	if hasControlChars(f.Description) {
		return errors.New("description must not contain control characters")
	}
	return nil
}

// validateMCPServerURL accepts an absolute https URL, or plain http for a
// loopback host (localhost, 127.0.0.1, ::1) for local development. Credentials,
// query strings and fragments are refused because the URL is published to git
// and a token in them would leak to every user.
func validateMCPServerURL(raw string) error {
	if raw == "" {
		return errors.New("url is required")
	}
	if len(raw) > maxMCPServerURLChars {
		return fmt.Errorf("url must be at most %d characters", maxMCPServerURLChars)
	}
	if hasControlChars(raw) || strings.ContainsAny(raw, " \t") {
		return errors.New("url must not contain whitespace or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Opaque != "" {
		return errors.New("url must be an absolute https:// URL")
	}
	if u.User != nil {
		return errors.New("url must not contain credentials: it is published to git (use OAuth instead)")
	}
	if strings.ContainsAny(raw, "?#") {
		return errors.New("url must not contain a query string or fragment: it is published to git (use OAuth instead)")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return errors.New("url must use https:// (plain http:// is only allowed for localhost)")
	default:
		return errors.New("url must be an absolute https:// URL")
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// mcpJSONEntry is one server in .mcp.json.
type mcpJSONEntry struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// buildMCPJSON renders the .mcp.json content from the approved snapshots.
// Servers that were never approved are left out. encoding/json writes map
// keys in sorted order, so the output is deterministic.
func buildMCPJSON(servers []MCPServer) ([]byte, error) {
	doc := struct {
		MCPServers map[string]mcpJSONEntry `json:"mcpServers"`
	}{MCPServers: make(map[string]mcpJSONEntry, len(servers))}
	for i := range servers {
		if pub, ok := servers[i].published(); ok {
			doc.MCPServers[servers[i].Name] = pub
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil { // Encode ends with a newline
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeMCPJSONToWorkTree writes targetDir/.mcp.json from the servers' approved
// snapshots. With no approved server it writes nothing, so a plugin without
// (approved) MCP servers renders exactly as before. The caller hands in an
// emptied tree (see publishWorkTree / externalSync.pushPlugin), so a file from
// an earlier render disappears once the last approved server is gone.
func writeMCPJSONToWorkTree(targetDir string, servers []MCPServer) error {
	published := 0
	for i := range servers {
		s := &servers[i]
		pub, ok := s.published()
		if !ok {
			continue
		}
		published++
		// Defence in depth: values were validated on write, but they end up
		// in a config file every installing user's Claude Code loads.
		f := mcpServerFields{Name: s.Name, Type: pub.Type, URL: pub.URL}
		if err := f.normalizeAndValidate(); err != nil || f.Name != s.Name || f.Type != pub.Type || f.URL != pub.URL {
			return fmt.Errorf("mcp server %q has invalid stored values", s.Name)
		}
	}
	if published == 0 {
		return nil
	}
	b, err := buildMCPJSON(servers)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(targetDir, mcpJSONFile), b, 0o644)
}

// --- queries ---------------------------------------------------------------

const mcpServerSelect = `
	SELECT m.id, m.plugin_id, m.name, m.type, m.url, m.description,
	       m.created_at, m.updated_at,
	       m.created_by, cu.username,
	       m.updated_by, uu.username,
	       m.approved_type, m.approved_url, m.approved_at,
	       m.approved_by, au.username
	FROM mcp_servers m
	LEFT JOIN users cu ON cu.id = m.created_by
	LEFT JOIN users uu ON uu.id = m.updated_by
	LEFT JOIN users au ON au.id = m.approved_by
`

func (a *App) queryMCPServers(ctx context.Context, where string, args ...interface{}) ([]MCPServer, error) {
	rows, err := a.DB.QueryContext(ctx, mcpServerSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	servers := []MCPServer{}
	for rows.Next() {
		var s MCPServer
		var createdBy, createdByName, updatedBy, updatedByName sql.NullString
		var approvedType, approvedURL, approvedBy, approvedByName sql.NullString
		var approvedAt sql.NullTime
		if err := rows.Scan(&s.ID, &s.PluginID, &s.Name, &s.Type, &s.URL, &s.Description,
			&s.CreatedAt, &s.UpdatedAt,
			&createdBy, &createdByName,
			&updatedBy, &updatedByName,
			&approvedType, &approvedURL, &approvedAt,
			&approvedBy, &approvedByName); err != nil {
			return nil, err
		}
		s.CreatedBy = nullStringPtr(createdBy)
		s.CreatedByName = nullStringPtr(createdByName)
		s.UpdatedBy = nullStringPtr(updatedBy)
		s.UpdatedByName = nullStringPtr(updatedByName)
		s.ApprovedType = nullStringPtr(approvedType)
		s.ApprovedURL = nullStringPtr(approvedURL)
		if approvedAt.Valid {
			t := approvedAt.Time
			s.ApprovedAt = &t
		}
		s.ApprovedBy = nullStringPtr(approvedBy)
		s.ApprovedByName = nullStringPtr(approvedByName)
		s.Status = mcpServerStatus(&s)
		servers = append(servers, s)
	}
	return servers, rows.Err()
}

// loadMCPServersForPlugin returns a plugin's MCP servers ordered by name.
func (a *App) loadMCPServersForPlugin(ctx context.Context, pluginID string) ([]MCPServer, error) {
	return a.queryMCPServers(ctx, `WHERE m.plugin_id = $1 ORDER BY m.name ASC`, pluginID)
}

// loadMCPServer fetches one MCP server by (plugin, name), or sql.ErrNoRows.
func (a *App) loadMCPServer(ctx context.Context, pluginID, name string) (*MCPServer, error) {
	servers, err := a.queryMCPServers(ctx, `WHERE m.plugin_id = $1 AND m.name = $2`, pluginID, name)
	if err != nil {
		return nil, err
	}
	if len(servers) == 0 {
		return nil, sql.ErrNoRows
	}
	return &servers[0], nil
}

// --- writes ----------------------------------------------------------------
//
// The plugin version is bumped only when the rendered .mcp.json changes, i.e.
// when an approved snapshot is added, changed or removed: adding or removing
// a published server bumps the major (same rule as agents and skills),
// changing a published type/url bumps the minor. A pending write by a
// non-admin, or a description edit, changes nothing in git and bumps nothing.
//
// Writes by an admin are approved at once: the snapshot is set to the new live
// values in the same statement. Each write returns whether the published
// state changed, so callers re-materialize the git repo only then.

// mcpPublishBump picks the bump for a change of the published snapshot from
// old (nil = not published) to next (nil = not published). ok is false when
// nothing published changes.
func mcpPublishBump(old, next *mcpJSONEntry) (semver.BumpKind, bool) {
	switch {
	case old == nil && next == nil:
		return 0, false
	case old == nil || next == nil:
		return semver.BumpMajor, true
	case *old == *next:
		return 0, false
	default:
		return semver.BumpMinor, true
	}
}

func publishedPtr(s *MCPServer) *mcpJSONEntry {
	if pub, ok := s.published(); ok {
		return &pub
	}
	return nil
}

// loadUserConfigAndHooks reads a plugin's userConfig texts and hook files in
// tx, which holds the plugin row lock.
func loadUserConfigAndHooks(ctx context.Context, tx *sql.Tx, pluginID string) (hooksUserConfig, []HookFile, error) {
	uc, err := loadHooksUserConfig(ctx, tx, pluginID)
	if err != nil {
		return hooksUserConfig{}, nil, err
	}
	files, err := queryHookFiles(ctx, tx, pluginID)
	if err != nil {
		return hooksUserConfig{}, nil, err
	}
	return uc, files, nil
}

// checkMCPServerUserConfigRefs is the save-time check of a server url: every
// ${user_config.KEY} must name an option of the live userConfig (else a
// *userConfigRefError, a 400). It takes the plugin row lock in tx first, the
// lock updatePluginMeta holds while it checks that no referenced option is
// removed. approve is the caller's wish to publish the url at once (an
// admin's REST write); it comes back false when the url references a key
// that the published plugin.json does not declare yet (a settings change
// that waits for the hooks review), so the server is saved pending instead
// and the approve action explains why it has to wait.
//
// A sensitive option may be referenced: the plugins reference allows
// ${user_config.KEY} in a remote server's url and only limits sensitive
// values in skill and agent content. The value is substituted on the
// user's machine and never reaches git.
func checkMCPServerUserConfigRefs(ctx context.Context, tx *sql.Tx, pluginID, rawURL string, approve bool) (bool, error) {
	if err := lockPluginRow(ctx, tx, pluginID); err != nil {
		return false, err
	}
	refs := userConfigRefs(rawURL)
	if len(refs) == 0 {
		return approve, nil
	}
	uc, files, err := loadUserConfigAndHooks(ctx, tx, pluginID)
	if err != nil {
		return false, err
	}
	if err := checkUserConfigRefs("url", refs, uc.Live); err != nil {
		return false, err
	}
	if approve && checkPublishedUserConfigRefs("url", refs, uc.Live, uc.published(files)) != nil {
		approve = false
	}
	return approve, nil
}

// bumpForPublishChange bumps and persists the plugin version inside tx when
// the published snapshot changes. It updates p.Version only via the returned
// copy, so the caller applies it after a successful commit.
func (a *App) bumpForPublishChange(ctx context.Context, tx *sql.Tx, p *Plugin, old, next *mcpJSONEntry) (string, bool, error) {
	kind, changed := mcpPublishBump(old, next)
	if !changed {
		return p.Version, false, nil
	}
	bumped := *p
	if err := a.bumpAndPersistPluginVersion(ctx, tx, &bumped, kind); err != nil {
		return "", false, err
	}
	return bumped.Version, true, nil
}

// insertMCPServer stores a new MCP server. f must already be validated. With
// approve the server is approved at once, otherwise it is pending. Only the
// REST path of an admin passes approve: an MCP tool call never approves, even
// for an admin, because the calling Claude may act on injected instructions.
// It reports whether the published .mcp.json changed.
func (a *App) insertMCPServer(ctx context.Context, p *Plugin, f mcpServerFields, user *User, approve bool) (bool, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if approve, err = checkMCPServerUserConfigRefs(ctx, tx, p.ID, f.URL, approve); err != nil {
		return false, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mcp_servers (plugin_id, name, type, url, description, created_by, updated_by,
		                         approved_type, approved_url, approved_at, approved_by)
		VALUES ($1, $2, $3, $4, $5, $6, $6,
		        CASE WHEN $7 THEN $3 END, CASE WHEN $7 THEN $4 END,
		        CASE WHEN $7 THEN now() END, CASE WHEN $7 THEN $6::uuid END)
	`, p.ID, f.Name, f.Type, f.URL, f.Description, user.ID, approve); err != nil {
		if isUniqueViolation(err) {
			return false, errMCPServerExists
		}
		return false, err
	}
	var next *mcpJSONEntry
	if approve {
		next = &mcpJSONEntry{Type: f.Type, URL: f.URL}
	}
	version, changed, err := a.bumpForPublishChange(ctx, tx, p, nil, next)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	p.Version = version
	return changed, nil
}

// updateMCPServerRow replaces a server's type, url and description. f must
// already be validated; its Name is ignored because the name is permanent.
// With approve (the REST path of an admin) the edit is approved at once, but
// only when it keeps no unreviewed value: see below. Every other edit leaves
// the last approved snapshot in place (pending if type/url differ from it).
func (a *App) updateMCPServerRow(ctx context.Context, p *Plugin, existing *MCPServer, f mcpServerFields, user *User, approve bool) (bool, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	// The plugin row lock comes first (as in every MCP server write and in
	// updatePluginMeta), so the userConfig cannot change under the
	// reference check below.
	if err := lockPluginRow(ctx, tx, p.ID); err != nil {
		return false, err
	}
	// Lock the row and read the snapshot inside the transaction, so the bump
	// is computed from the state this write replaces.
	var old *mcpJSONEntry
	var oldType, oldURL sql.NullString
	var liveType, liveURL string
	if err := tx.QueryRowContext(ctx,
		`SELECT type, url, approved_type, approved_url FROM mcp_servers WHERE id = $1 FOR UPDATE`, existing.ID,
	).Scan(&liveType, &liveURL, &oldType, &oldURL); err != nil {
		return false, err
	}
	if oldType.Valid && oldURL.Valid {
		old = &mcpJSONEntry{Type: oldType.String, URL: oldURL.String}
	}
	// An unchanged url is not checked again: a reference that was already
	// dangling must not block a type or description edit. An admin's edit
	// that keeps the url publishes no url it did not publish before (a
	// pending url is kept pending, see below).
	if f.URL != liveURL {
		if approve, err = checkMCPServerUserConfigRefs(ctx, tx, p.ID, f.URL, approve); err != nil {
			return false, err
		}
	}

	// An admin's edit approves only values the admin typed in. A field is
	// unreviewed when its live value differs from the approved one (or was
	// never approved). If the edit keeps any unreviewed field as is, e.g. the
	// admin changes only the type and keeps someone else's pending url, the
	// server stays pending: the admin must use the approve action, which
	// shows the risk. Each field is checked on its own.
	keepsPendingType := f.Type == liveType && (old == nil || old.Type != liveType)
	keepsPendingURL := f.URL == liveURL && (old == nil || old.URL != liveURL)

	next := old
	if approve && !keepsPendingType && !keepsPendingURL {
		next = &mcpJSONEntry{Type: f.Type, URL: f.URL}
		_, err = tx.ExecContext(ctx, `
			UPDATE mcp_servers SET type = $1, url = $2, description = $3,
			                       updated_at = now(), updated_by = $4,
			                       approved_type = $1, approved_url = $2,
			                       approved_at = CASE WHEN approved_type IS DISTINCT FROM $1 OR approved_url IS DISTINCT FROM $2
			                                          THEN now() ELSE approved_at END,
			                       approved_by = CASE WHEN approved_type IS DISTINCT FROM $1 OR approved_url IS DISTINCT FROM $2
			                                          THEN $4::uuid ELSE approved_by END
			WHERE id = $5
		`, f.Type, f.URL, f.Description, user.ID, existing.ID)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE mcp_servers SET type = $1, url = $2, description = $3,
			                       updated_at = now(), updated_by = $4
			WHERE id = $5
		`, f.Type, f.URL, f.Description, user.ID, existing.ID)
	}
	if err != nil {
		return false, err
	}
	version, changed, err := a.bumpForPublishChange(ctx, tx, p, old, next)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	p.Version = version
	return changed, nil
}

// errMCPServerStale is returned by approveMCPServerRow when the live type/url
// no longer match what the admin approved.
var errMCPServerStale = errors.New("the mcp server changed since you loaded it: reload and review it again")

// errMCPServerNothingPending is returned when there is nothing to approve.
var errMCPServerNothingPending = errors.New("the mcp server has no change waiting for approval")

// approveMCPServerRow copies the live type/url into the approved snapshot, but
// only if they still equal what the admin saw (expType/expURL) and every
// ${user_config.KEY} of the url is declared in the published and the live
// userConfig (else a *userConfigRefError, a 409). It reports whether the
// published .mcp.json changed.
func (a *App) approveMCPServerRow(ctx context.Context, p *Plugin, id, expType, expURL string, user *User) (bool, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockPluginRow(ctx, tx, p.ID); err != nil {
		return false, err
	}
	var liveType, liveURL string
	var oldType, oldURL sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT type, url, approved_type, approved_url FROM mcp_servers WHERE id = $1 FOR UPDATE`, id,
	).Scan(&liveType, &liveURL, &oldType, &oldURL); err != nil {
		return false, err
	}
	if liveType != expType || liveURL != expURL {
		return false, errMCPServerStale
	}
	var old *mcpJSONEntry
	if oldType.Valid && oldURL.Valid {
		old = &mcpJSONEntry{Type: oldType.String, URL: oldURL.String}
	}
	next := &mcpJSONEntry{Type: liveType, URL: liveURL}
	if old != nil && *old == *next {
		return false, errMCPServerNothingPending
	}
	// The url goes into .mcp.json next to the plugin.json that is published
	// now: every key it references must be declared there, and in the live
	// userConfig (else the next settings publish would drop it).
	if refs := userConfigRefs(liveURL); len(refs) > 0 {
		uc, files, err := loadUserConfigAndHooks(ctx, tx, p.ID)
		if err != nil {
			return false, err
		}
		if err := checkPublishedUserConfigRefs("url", refs, uc.Live, uc.published(files)); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mcp_servers SET approved_type = type, approved_url = url,
		                       approved_at = now(), approved_by = $1
		WHERE id = $2
	`, user.ID, id); err != nil {
		return false, err
	}
	version, changed, err := a.bumpForPublishChange(ctx, tx, p, old, next)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	p.Version = version
	return changed, nil
}

// deleteMCPServerRow removes an MCP server permanently. It reports whether
// the published .mcp.json changed (only when the server had been approved).
func (a *App) deleteMCPServerRow(ctx context.Context, p *Plugin, existing *MCPServer) (bool, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var oldType, oldURL sql.NullString
	if err := tx.QueryRowContext(ctx,
		`DELETE FROM mcp_servers WHERE id = $1 RETURNING approved_type, approved_url`, existing.ID,
	).Scan(&oldType, &oldURL); err != nil {
		return false, err
	}
	var old *mcpJSONEntry
	if oldType.Valid && oldURL.Valid {
		old = &mcpJSONEntry{Type: oldType.String, URL: oldURL.String}
	}
	version, changed, err := a.bumpForPublishChange(ctx, tx, p, old, nil)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	p.Version = version
	return changed, nil
}

// canDeleteMCPServer reports whether user may delete the server: the plugin
// owner, an admin, or the user who created it (same rule as agents).
func canDeleteMCPServer(user *User, p *Plugin, s *MCPServer) bool {
	isCreator := s.CreatedBy != nil && *s.CreatedBy == user.ID
	return p.OwnerID == user.ID || user.IsAdmin || isCreator
}

const errMCPServerDeleteForbidden = "only the plugin owner, an admin, or the mcp server's creator can delete it"

// mcpServerPendingNote is appended to write results when the server waits
// for an admin.
const mcpServerPendingNote = "pending admin approval, not published yet"

// alertMCPServerPending tells the audit alert recipients that a server is
// waiting for approval. It reuses the audit alert channel (AUDIT_ALERT_EMAILS
// over SMTP); without it the message is only logged.
func (a *App) alertMCPServerPending(p *Plugin, s *MCPServer, by *User) {
	subject := fmt.Sprintf("[%s] MCP server %s/%s waits for approval", a.Cfg.MarketplaceName, p.Name, s.Name)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s added or changed the MCP server %q in plugin %q on %s.\n\n", by.Username, s.Name, p.Name, a.Cfg.MarketplaceName)
	fmt.Fprintf(&sb, "Type: %s\nURL:  %s\n", s.Type, s.URL)
	if pub, ok := s.published(); ok {
		fmt.Fprintf(&sb, "\nPublished now: %s %s (stays live until the change is approved)\n", pub.Type, pub.URL)
	}
	sb.WriteString("\nThe server is NOT published until an admin approves it on the plugin page.\n")
	sb.WriteString("Only approve a server you trust: its tool descriptions reach the Claude of every user who installs the plugin.\n")
	if base := strings.TrimRight(a.Cfg.PublicBaseURL, "/"); base != "" {
		fmt.Fprintf(&sb, "\n%s/plugins/%s?tab=mcp\n", base, p.Name)
	}
	body := sb.String()
	if !a.Email.Configured() || len(a.Cfg.AuditAlertEmails) == 0 {
		log.Printf("mcp server pending approval (email not sent — %s):\n%s",
			emailDisabledReason(a.Email.Configured(), len(a.Cfg.AuditAlertEmails)), body)
		return
	}
	go func() {
		if err := a.Email.Send(a.Cfg.AuditAlertEmails, subject, body); err != nil {
			log.Printf("ERROR: mcp server approval alert: %v\nalert body:\n%s", err, body)
		}
	}()
}

// republishMCPServers rebuilds the plugin's git repo after a committed change
// of the published .mcp.json. The change is already saved in the database
// (the source of truth), so a git failure is logged, not returned: returning
// it would tell the client the write failed, and a retry would then hit
// "already exists" or repeat the edit. The next publish of the plugin renders
// the saved state again.
func (a *App) republishMCPServers(p *Plugin) {
	if err := a.materializePluginDetached(p); err != nil {
		log.Printf("ERROR: git materialize after mcp server change in plugin %q (saved in the database; the next publish retries): %v", p.Name, err)
	}
}

// afterMCPServerWrite runs the common tail of a create/update: re-publish when
// the published state changed, and alert admins when the write left a new
// type/url waiting for approval. It returns the reloaded server.
func (a *App) afterMCPServerWrite(ctx context.Context, p *Plugin, name string, user *User, prevLive *mcpJSONEntry, published bool) (*MCPServer, error) {
	if published {
		a.republishMCPServers(p)
	}
	s, err := a.loadMCPServer(ctx, p.ID, name)
	if err != nil {
		return nil, err
	}
	live := mcpJSONEntry{Type: s.Type, URL: s.URL}
	if s.Status == mcpServerStatusPending && (prevLive == nil || *prevLive != live) {
		a.alertMCPServerPending(p, s, user)
	}
	return s, nil
}

// --- REST handlers ---------------------------------------------------------

// mcpServerReq is the create/update payload. On update, omitting type or
// description keeps the stored value; url is always required.
type mcpServerReq struct {
	Name        string  `json:"name"`
	Type        *string `json:"type,omitempty"`
	URL         string  `json:"url"`
	Description *string `json:"description,omitempty"`
}

// mcpServerApproveReq names the exact type/url the admin reviewed.
type mcpServerApproveReq struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// loadMCPServerOrRespond fetches the server named by the URL :server param
// inside the given plugin. On a miss or DB failure it writes the HTTP error
// and returns nil.
func (a *App) loadMCPServerOrRespond(w http.ResponseWriter, r *http.Request, pluginID string) *MCPServer {
	// Normalized like the MCP tools (resolveMCPServer): names are lowercase.
	name := strings.TrimSpace(strings.ToLower(chi.URLParam(r, "server")))
	s, err := a.loadMCPServer(r.Context(), pluginID, name)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "mcp server not found")
		return nil
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return nil
	}
	return s
}

func (a *App) handleListMCPServers(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	servers, err := a.loadMCPServersForPlugin(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, servers)
}

func (a *App) handleGetMCPServer(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	s := a.loadMCPServerOrRespond(w, r, p.ID)
	if s == nil {
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (a *App) handleCreateMCPServer(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	var req mcpServerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	f := mcpServerFields{Name: req.Name, URL: req.URL}
	if req.Type != nil {
		f.Type = *req.Type
	}
	if req.Description != nil {
		f.Description = *req.Description
	}
	if err := f.normalizeAndValidate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	published, err := a.insertMCPServer(r.Context(), p, f, user, user.IsAdmin)
	if err != nil {
		if errors.Is(err, errMCPServerExists) {
			writeErr(w, http.StatusConflict, errMCPServerExists.Error())
			return
		}
		var refErr *userConfigRefError
		if errors.As(err, &refErr) {
			writeErr(w, http.StatusBadRequest, refErr.msg)
			return
		}
		serverErr(w, r, err, "db error")
		return
	}
	metrics.MCPServerMutationsTotal.WithLabelValues("create", "success").Inc()
	s, err := a.afterMCPServerWrite(r.Context(), p, f.Name, user, nil, published)
	if err != nil {
		serverErr(w, r, err, "could not publish mcp server")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (a *App) handleUpdateMCPServer(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	var req mcpServerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	existing := a.loadMCPServerOrRespond(w, r, p.ID)
	if existing == nil {
		return
	}

	f := mcpServerFields{
		Name:        existing.Name,
		Type:        existing.Type,
		URL:         req.URL,
		Description: existing.Description,
	}
	if req.Type != nil {
		f.Type = *req.Type
	}
	if req.Description != nil {
		f.Description = *req.Description
	}
	if err := f.normalizeAndValidate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	published, err := a.updateMCPServerRow(r.Context(), p, existing, f, user, user.IsAdmin)
	var refErr *userConfigRefError
	if errors.As(err, &refErr) {
		writeErr(w, http.StatusBadRequest, refErr.msg)
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	metrics.MCPServerMutationsTotal.WithLabelValues("update", "success").Inc()
	prevLive := &mcpJSONEntry{Type: existing.Type, URL: existing.URL}
	s, err := a.afterMCPServerWrite(r.Context(), p, existing.Name, user, prevLive, published)
	if err != nil {
		serverErr(w, r, err, "could not publish mcp server")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// handleApproveMCPServer publishes a server's current type/url. Admin-only.
// The body names the type/url the admin reviewed; if the server changed in
// the meantime the request fails with 409 instead of approving unseen values.
func (a *App) handleApproveMCPServer(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil || !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "only an admin can approve an mcp server")
		return
	}
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	var req mcpServerApproveReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Type == "" || req.URL == "" {
		writeErr(w, http.StatusBadRequest, "body must name the reviewed type and url: {\"type\": \"...\", \"url\": \"...\"}")
		return
	}
	existing := a.loadMCPServerOrRespond(w, r, p.ID)
	if existing == nil {
		return
	}
	published, err := a.approveMCPServerRow(r.Context(), p, existing.ID, req.Type, req.URL, user)
	var refErr *userConfigRefError
	switch {
	case errors.Is(err, errMCPServerStale), errors.Is(err, errMCPServerNothingPending), errors.As(err, &refErr):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, sql.ErrNoRows):
		writeErr(w, http.StatusNotFound, "mcp server not found")
		return
	case err != nil:
		serverErr(w, r, err, "db error")
		return
	}
	if published {
		a.republishMCPServers(p)
	}
	metrics.MCPServerMutationsTotal.WithLabelValues("approve", "success").Inc()
	s, err := a.loadMCPServer(r.Context(), p.ID, existing.Name)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// handleDeleteMCPServer removes an MCP server for good. Because there is no
// undo, it is limited to the plugin owner, an admin, or the server's creator.
func (a *App) handleDeleteMCPServer(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	existing := a.loadMCPServerOrRespond(w, r, p.ID)
	if existing == nil {
		return
	}
	if !canDeleteMCPServer(user, p, existing) {
		writeErr(w, http.StatusForbidden, errMCPServerDeleteForbidden)
		return
	}

	published, err := a.deleteMCPServerRow(r.Context(), p, existing)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if published {
		a.republishMCPServers(p)
	}
	metrics.MCPServerMutationsTotal.WithLabelValues("delete", "success").Inc()
	w.WriteHeader(http.StatusNoContent)
}
