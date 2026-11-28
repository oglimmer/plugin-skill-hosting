package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"marketplace/internal/db"
	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

type createPluginReq struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Version     string          `json:"version"`
	DisplayName string          `json:"displayName"`
	AuthorName  string          `json:"authorName"`
	AuthorEmail string          `json:"authorEmail"`
	AuthorURL   string          `json:"authorUrl"`
	Homepage    string          `json:"homepage"`
	License     string          `json:"license"`
	Keywords    []string        `json:"keywords"`
	UserConfig  json.RawMessage `json:"userConfig"`
	Types       string          `json:"types"`
}

// updatePluginReq: description, author name/email, homepage and license are
// always replaced (older clients send exactly these). The newer fields are
// optional: a field left out keeps its current value.
type updatePluginReq struct {
	Description string          `json:"description"`
	AuthorName  string          `json:"authorName"`
	AuthorEmail string          `json:"authorEmail"`
	Homepage    string          `json:"homepage"`
	License     string          `json:"license"`
	DisplayName *string         `json:"displayName"`
	AuthorURL   *string         `json:"authorUrl"`
	Keywords    *[]string       `json:"keywords"`
	UserConfig  json.RawMessage `json:"userConfig"`
	Types       *string         `json:"types"`
}

// pluginSelectColumns lists every column queryPlugins expects, including the
// deleted-by user join used by the restore UI.
const pluginSelectColumns = `p.id, p.owner_id, u.username, p.name, p.description, p.version,
		       p.author_name, p.author_email, p.homepage, p.license,
		       p.display_name, p.author_url, p.keywords, p.user_config, p.types_path,
		       p.hooks_approved_user_config,
		       EXISTS (SELECT 1 FROM hook_files h WHERE h.plugin_id = p.id AND h.approved_content IS NOT NULL),
		       p.created_at, p.updated_at,
		       p.deleted_at, p.deleted_by, du.username`

const pluginFromJoin = `FROM plugins p
		JOIN users u ON u.id = p.owner_id
		LEFT JOIN users du ON du.id = p.deleted_by`

func (a *App) queryPlugins(ctx context.Context, where string, args ...interface{}) ([]Plugin, error) {
	q := `SELECT ` + pluginSelectColumns + ` ` + pluginFromJoin
	if where != "" {
		q += ` ` + where
	}
	rows, err := a.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plugins := []Plugin{}
	for rows.Next() {
		var p Plugin
		var deletedAt sql.NullTime
		var deletedBy, deletedByName sql.NullString
		var keywords, userConfig string
		var approvedUserConfig sql.NullString
		var hooksArePublished bool
		if err := rows.Scan(&p.ID, &p.OwnerID, &p.OwnerName, &p.Name, &p.Description, &p.Version,
			&p.AuthorName, &p.AuthorEmail, &p.Homepage, &p.License,
			&p.DisplayName, &p.AuthorURL, &keywords, &userConfig, &p.TypesPath,
			&approvedUserConfig, &hooksArePublished,
			&p.CreatedAt, &p.UpdatedAt,
			&deletedAt, &deletedBy, &deletedByName); err != nil {
			return nil, err
		}
		p.Keywords = parseKeywords(keywords)
		p.UserConfig = json.RawMessage(storedUserConfig(userConfig))
		if approvedUserConfig.Valid {
			s := storedUserConfig(approvedUserConfig.String)
			p.hooksApprovedUserConfig = &s
		}
		p.UserConfigPendingHooksReview = hooksArePublished && p.hooksApprovedUserConfig != nil &&
			*p.hooksApprovedUserConfig != string(p.UserConfig)
		if deletedAt.Valid {
			t := deletedAt.Time
			p.DeletedAt = &t
		}
		if deletedBy.Valid {
			v := deletedBy.String
			p.DeletedBy = &v
		}
		if deletedByName.Valid {
			v := deletedByName.String
			p.DeletedByName = &v
		}
		plugins = append(plugins, p)
	}
	return plugins, rows.Err()
}

func (a *App) handleListPlugins(w http.ResponseWriter, r *http.Request) {
	plugins, err := a.queryPlugins(r.Context(),
		`WHERE p.deleted_at IS NULL ORDER BY p.updated_at DESC`)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, plugins)
}

// handleListDeletedPlugins returns soft-deleted plugins owned by the caller,
// used to drive the restore UI.
func (a *App) handleListDeletedPlugins(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	plugins, err := a.queryPlugins(r.Context(),
		`WHERE p.deleted_at IS NOT NULL AND p.owner_id = $1 ORDER BY p.deleted_at DESC`, user.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, plugins)
}

// loadPluginByName returns a plugin that is currently active (not soft-deleted).
// All write paths and the public-facing GET use this so deleted plugins are
// invisible without an explicit restore.
func (a *App) loadPluginByName(ctx context.Context, name string) (*Plugin, error) {
	plugins, err := a.queryPlugins(ctx, `WHERE p.name = $1 AND p.deleted_at IS NULL`, name)
	if err != nil {
		return nil, err
	}
	if len(plugins) == 0 {
		return nil, sql.ErrNoRows
	}
	return &plugins[0], nil
}

// loadPluginByNameAny returns a plugin regardless of soft-delete state. Used by
// the restore endpoint to locate the row before un-deleting it.
func (a *App) loadPluginByNameAny(ctx context.Context, name string) (*Plugin, error) {
	plugins, err := a.queryPlugins(ctx,
		`WHERE p.name = $1 ORDER BY (p.deleted_at IS NULL) DESC, p.deleted_at DESC LIMIT 1`, name)
	if err != nil {
		return nil, err
	}
	if len(plugins) == 0 {
		return nil, sql.ErrNoRows
	}
	return &plugins[0], nil
}

// loadActivePluginOrRespond fetches the plugin named by the URL :name param.
// If the plugin is missing or the DB fails it writes the matching HTTP error
// and returns nil; the caller bails out on a nil result.
func (a *App) loadActivePluginOrRespond(w http.ResponseWriter, r *http.Request) *Plugin {
	p, err := a.loadPluginByName(r.Context(), chi.URLParam(r, "name"))
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "plugin not found")
		return nil
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return nil
	}
	return p
}

// bumpAndPersistPluginVersion bumps p.Version in-memory and writes the new
// value (plus updated_at) to the row via exec, which may be a *sql.DB or a
// *sql.Tx — callers that batch this with other writes pass the transaction so
// the bump commits atomically with them. The in-memory bump is what
// materializePlugin reads when it regenerates the git repo.
func (a *App) bumpAndPersistPluginVersion(ctx context.Context, exec db.Exec, p *Plugin, kind semver.BumpKind) error {
	p.Version = semver.Bump(p.Version, kind)
	_, err := exec.ExecContext(ctx,
		`UPDATE plugins SET version = $1, updated_at = now() WHERE id = $2`, p.Version, p.ID)
	return err
}

// touchPluginUpdatedAt advances the plugin's updated_at without changing the
// version. Used when a change does not alter what git serves (a pending hook
// edit, say) but the listing-sort timestamp should still reflect the
// activity. exec may be a transaction.
func (a *App) touchPluginUpdatedAt(ctx context.Context, exec db.Exec, pluginID string) error {
	_, err := exec.ExecContext(ctx,
		`UPDATE plugins SET updated_at = now() WHERE id = $1`, pluginID)
	return err
}

func (a *App) handleGetPlugin(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	skills, err := a.loadSkillsForPlugin(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	p.Skills = skills
	agents, err := a.loadAgentsForPlugin(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	p.Agents = agents
	mcpServers, err := a.loadMCPServersForPlugin(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	p.MCPServers = mcpServers
	hooks, err := a.loadHooksSummary(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	p.Hooks = hooks
	writeJSON(w, http.StatusOK, p)
}

// initialPluginVersion returns the auto-managed starting version for a newly
// created plugin. The first plugin a user creates stays at 0.1.0; every
// subsequent plugin starts with the major bumped to 1.0.0.
func (a *App) initialPluginVersion(ctx context.Context, ownerID string) (string, error) {
	var existing int
	if err := a.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM plugins WHERE owner_id = $1`, ownerID).Scan(&existing); err != nil {
		return "", err
	}
	if existing == 0 {
		return "0.1.0", nil
	}
	return "1.0.0", nil
}

func (a *App) handleCreatePlugin(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var req createPluginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(strings.ToLower(req.Name))
	if !slugRe.MatchString(req.Name) {
		writeErr(w, http.StatusBadRequest, "name must be 3-64 chars, lowercase, [a-z0-9-]")
		return
	}

	meta := pluginMeta{
		Description: req.Description,
		DisplayName: req.DisplayName,
		AuthorName:  req.AuthorName,
		AuthorEmail: req.AuthorEmail,
		AuthorURL:   req.AuthorURL,
		Homepage:    req.Homepage,
		License:     req.License,
		Keywords:    req.Keywords,
		UserConfig:  string(req.UserConfig),
		TypesPath:   req.Types,
	}
	if err := validatePluginMeta(&meta); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	version, err := a.initialPluginVersion(r.Context(), user.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}

	var id string
	err = a.DB.QueryRowContext(r.Context(), `
		INSERT INTO plugins (owner_id, name, description, version, author_name, author_email, homepage, license,
		                     display_name, author_url, keywords, user_config, types_path)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING id
	`, user.ID, req.Name, meta.Description, version, meta.AuthorName, meta.AuthorEmail, meta.Homepage, meta.License,
		meta.DisplayName, meta.AuthorURL, keywordsJSON(meta.Keywords), meta.UserConfig, meta.TypesPath).Scan(&id)
	if err != nil {
		respondDBOrConflict(w, r, err, "plugin name already taken")
		return
	}

	p, _ := a.loadPluginByName(r.Context(), req.Name)
	if p != nil {
		if err := a.materializePluginDetached(p); err != nil {
			writeErr(w, http.StatusInternalServerError, "git materialize: "+err.Error())
			return
		}
	}
	metrics.PluginMutationsTotal.WithLabelValues("create", "success").Inc()
	writeJSON(w, http.StatusOK, p)
}

// handleUpdatePlugin lets the owner change the editable metadata fields
// (everything except name). The plugin's git repo is re-materialized so the
// generated marketplace.json and README pick up the new values immediately.
func (a *App) handleUpdatePlugin(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	if p.OwnerID != user.ID && !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "not your plugin")
		return
	}
	var req updatePluginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	updated, err := a.updatePluginMeta(r.Context(), p, user, req.toMeta)
	var bad *badRequestError
	if errors.As(err, &bad) {
		writeErr(w, http.StatusBadRequest, bad.msg)
		return
	}
	var refErr *userConfigRefError
	if errors.As(err, &refErr) {
		writeErr(w, http.StatusConflict, refErr.msg)
		return
	}
	if err != nil {
		serverErr(w, r, err, "update plugin")
		return
	}
	skills, err := a.loadSkillsForPlugin(r.Context(), updated.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	updated.Skills = skills
	agents, err := a.loadAgentsForPlugin(r.Context(), updated.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	updated.Agents = agents
	mcpServers, err := a.loadMCPServersForPlugin(r.Context(), updated.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	updated.MCPServers = mcpServers
	hooks, err := a.loadHooksSummary(r.Context(), updated.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	updated.Hooks = hooks
	metrics.PluginMutationsTotal.WithLabelValues("update", "success").Inc()
	writeJSON(w, http.StatusOK, updated)
}

// handleDeletePlugin soft-deletes the plugin: the row stays in the database but
// the plugin is hidden from listings, the marketplace feed, and `git clone`
// (the bare repo is moved out of the served directory and brought back, with
// its history, on restore; see parkInternalRepo).
func (a *App) handleDeletePlugin(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	if p.OwnerID != user.ID && !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "not your plugin")
		return
	}
	if _, err := a.DB.ExecContext(r.Context(), `
		UPDATE plugins SET deleted_at = now(), deleted_by = $1, updated_at = now()
		WHERE id = $2
	`, user.ID, p.ID); err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	a.removeRepo(p)
	metrics.PluginMutationsTotal.WithLabelValues("delete", "success").Inc()
	w.WriteHeader(http.StatusNoContent)
}

// handleRestorePlugin un-deletes a soft-deleted plugin owned by the caller and
// re-materializes its git repo on top of the history parked at delete time
// (unparkInternalRepo). Fails if another active plugin already uses the same
// name (covered by the partial unique index); the parked history then stays
// parked and the other plugin's repo is untouched.
//
// The restore bumps the patch version: a client that still has the plugin
// installed holds the version it had at delete time, and only pulls the
// restored state (and any change made while the plugin was gone) when the
// version moves.
func (a *App) handleRestorePlugin(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	name := chi.URLParam(r, "name")
	p, err := a.loadPluginByNameAny(r.Context(), name)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "plugin not found")
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if p.OwnerID != user.ID {
		writeErr(w, http.StatusForbidden, "not your plugin")
		return
	}
	if p.DeletedAt == nil {
		writeErr(w, http.StatusBadRequest, "plugin is not deleted")
		return
	}
	if err := a.undeletePlugin(r.Context(), p.ID); err != nil {
		respondDBOrConflict(w, r, err, "an active plugin with that name already exists")
		return
	}
	if _, err := a.unparkInternalRepo(r.Context(), p.ID, name); err != nil {
		// The materialize below still publishes the plugin, in a new repo.
		log.Printf("WARN: restore plugin %q: bring back its git history: %v", name, err)
	}

	restored, err := a.loadPluginByName(r.Context(), name)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if err := a.materializePluginDetached(restored); err != nil {
		writeErr(w, http.StatusInternalServerError, "git materialize: "+err.Error())
		return
	}
	metrics.PluginMutationsTotal.WithLabelValues("restore", "success").Inc()
	writeJSON(w, http.StatusOK, restored)
}

// undeletePlugin clears the soft delete and bumps the patch version in one
// transaction under the plugin row lock, reading the version after the lock
// like the bumps in item_state.go.
func (a *App) undeletePlugin(ctx context.Context, pluginID string) error {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPluginRow(ctx, tx, pluginID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE plugins SET deleted_at = NULL, deleted_by = NULL, updated_at = now()
		WHERE id = $1 AND deleted_at IS NOT NULL
	`, pluginID)
	if changed, err := rowsChanged(res, err); err != nil || !changed {
		// Restored by a concurrent request meanwhile: nothing to bump.
		return err
	}
	if err := a.bumpLockedPluginVersion(ctx, tx, pluginID, semver.BumpPatch); err != nil {
		return err
	}
	return tx.Commit()
}

// toMeta merges the request onto the plugin's current values: the newer,
// optional fields keep their value when left out.
func (req updatePluginReq) toMeta(p *Plugin) pluginMeta {
	m := metaOf(p)
	m.Description = req.Description
	m.AuthorName = req.AuthorName
	m.AuthorEmail = req.AuthorEmail
	m.Homepage = req.Homepage
	m.License = req.License
	if req.Types != nil {
		m.TypesPath = *req.Types
	}
	if req.DisplayName != nil {
		m.DisplayName = *req.DisplayName
	}
	if req.AuthorURL != nil {
		m.AuthorURL = *req.AuthorURL
	}
	if req.Keywords != nil {
		m.Keywords = *req.Keywords
	}
	if req.UserConfig != nil {
		m.UserConfig = string(req.UserConfig)
	}
	return m
}

// badRequestError is a validation failure the caller reports as a 400.
type badRequestError struct{ msg string }

func (e *badRequestError) Error() string { return e.msg }

// updatePluginMeta stores the plugin's manifest metadata. merge builds the new
// values from the plugin's current row, which is read under the plugin row
// lock (like hook approve/withdraw take it), so a concurrent version bump or
// edit is never overwritten with stale values. The version is bumped only
// when the published plugin.json changes (Claude Code only updates an
// installed plugin when its version changes): minor for a userConfig change,
// which asks users for new settings, else patch. A userConfig change on a
// plugin with published hooks is saved but not published: it waits for the
// hooks review (hooks_user_config.go), so it bumps nothing now; the approve's
// bump covers it. A userConfig change that removes an option still
// referenced by an MCP server or hooks.json fails with *userConfigRefError
// (a 409). by is the caller, named in the admins' alert. Shared by REST and
// MCP.
func (a *App) updatePluginMeta(ctx context.Context, p *Plugin, by *User, merge func(cur *Plugin) pluginMeta) (*Plugin, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPluginRow(ctx, tx, p.ID); err != nil {
		return nil, err
	}
	// Read after the lock: every writer that holds it has committed.
	cur, err := a.loadPluginByName(ctx, p.Name)
	if err != nil {
		return nil, err
	}
	prev := metaOf(cur)
	m := merge(cur)
	if err := validatePluginMetaChange(&m, &prev); err != nil {
		return nil, &badRequestError{err.Error()}
	}
	if m.Description == "" {
		return nil, &badRequestError{"description is required"}
	}
	hookFiles, err := queryHookFiles(ctx, tx, cur.ID)
	if err != nil {
		return nil, err
	}
	if m.UserConfig != prev.UserConfig {
		// An option still referenced as ${user_config.KEY} by an MCP server
		// or hooks.json cannot go: Claude Code would drop that server or
		// pass the literal text to the hook. MCP server writes take the
		// plugin row lock too, so the list cannot change under this check.
		servers, err := a.loadMCPServersForPlugin(ctx, cur.ID)
		if err != nil {
			return nil, err
		}
		if err := checkRemovedUserConfigKeys(prev.UserConfig, m.UserConfig, userConfigUsesOf(servers, hookFiles)); err != nil {
			return nil, err
		}
	}
	kind, changed := a.metaBumpKind(cur, &m, hookFiles)
	ucBefore := hooksUserConfigOf(cur)
	ucAfter := hooksUserConfig{Live: m.UserConfig, Approved: ucBefore.Approved}
	ucChanged := len(hookFiles) > 0 && ucAfter.Live != ucBefore.Live
	becamePending := !hooksBundlePending(hookFiles, ucBefore) && hooksBundlePending(hookFiles, ucAfter)
	if _, err := tx.ExecContext(ctx, `
		UPDATE plugins
		   SET description = $1,
		       author_name = $2, author_email = $3,
		       homepage = $4, license = $5,
		       display_name = $6, author_url = $7, keywords = $8, user_config = $9,
		       types_path = $10,
		       updated_at = now()
		 WHERE id = $11
	`, m.Description, m.AuthorName, m.AuthorEmail, m.Homepage, m.License,
		m.DisplayName, m.AuthorURL, keywordsJSON(m.Keywords), m.UserConfig, m.TypesPath, cur.ID); err != nil {
		return nil, err
	}
	if changed {
		if err := a.bumpAndPersistPluginVersion(ctx, tx, cur, kind); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updated, err := a.loadPluginByName(ctx, p.Name)
	if err != nil {
		return nil, err
	}
	if err := a.materializePluginDetached(updated); err != nil {
		return nil, fmt.Errorf("git materialize: %w", err)
	}
	// The userConfig is part of the hooks bundle: a change is a new state to
	// scan and, once it waits for approval, to alert the admins about.
	if ucChanged {
		if becamePending && by != nil {
			a.alertHooksPending(updated, by, "(plugin settings: userConfig)")
		}
		a.hookAuditOnChange(updated.ID)
	}
	return updated, nil
}

// metaBumpKind reports whether m changes the published plugin.json, and how
// much. It compares the rendered manifests, so a value that is not rendered
// (a types file that is not published yet) or only differs in spaces is no
// change.
func (a *App) metaBumpKind(cur *Plugin, m *pluginMeta, hookFiles []HookFile) (semver.BumpKind, bool) {
	next := *cur
	next.Description, next.DisplayName = m.Description, m.DisplayName
	next.AuthorName, next.AuthorEmail, next.AuthorURL = m.AuthorName, m.AuthorEmail, m.AuthorURL
	next.Homepage, next.License, next.Keywords = m.Homepage, m.License, m.Keywords
	next.UserConfig, next.TypesPath = json.RawMessage(m.UserConfig), m.TypesPath
	before, after := a.manifestOf(cur, hookFiles), a.manifestOf(&next, hookFiles)
	if !bytes.Equal(before.UserConfig, after.UserConfig) {
		return semver.BumpMinor, true
	}
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	return semver.BumpPatch, !bytes.Equal(b1, b2)
}
