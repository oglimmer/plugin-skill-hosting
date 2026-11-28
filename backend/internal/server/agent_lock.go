package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"marketplace/internal/semver"
)

// Agent locks follow the skill lock contract (see skill_lock.go): a locked
// agent is withdrawn from git, the external mirror and MCP, but stays visible —
// flagged as locked — in the web UI. A lock is set by an admin or automatically
// by the security audit; only an admin can set or clear one. Like a skill lock,
// locking and unlocking bump the plugin major version (itemStateChange).

// rejectIfAgentLocked writes a 403 and returns true when the agent is locked.
func rejectIfAgentLocked(w http.ResponseWriter, ag *Agent) bool {
	if ag.Locked {
		writeErr(w, http.StatusForbidden,
			"agent is locked — an admin must unlock it before it can be changed")
		return true
	}
	return false
}

// handleLockAgent locks an agent (admin-only), bumps the plugin version and
// re-materializes the plugin so the agent drops out of git, the external mirror
// and installed clients.
func (a *App) handleLockAgent(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	ag := a.loadAgentOrRespond(w, r, p.ID)
	if ag == nil {
		return
	}

	// Reason is optional; an empty body is fine.
	var req lockSkillReq
	_ = json.NewDecoder(r.Body).Decode(&req)
	reason := strings.TrimSpace(req.Reason)

	pluginID, _, err := a.itemStateChange(r.Context(), auditKindAgent, ag.ID, semver.BumpMajor, func(tx *sql.Tx) (bool, error) {
		return rowsChanged(tx.ExecContext(r.Context(), `
			UPDATE agents
			SET locked_at = now(), locked_by = $1, lock_source = 'admin',
			    lock_reason = $2, audit_lock_suppressed = FALSE
			WHERE id = $3
		`, user.ID, reason, ag.ID))
	})
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if _, err := a.materializePluginByID(pluginID); err != nil {
		writeErr(w, http.StatusInternalServerError, "git materialize: "+err.Error())
		return
	}
	a.respondWithAgent(w, r, ag.PluginID, ag.Name)
}

// handleUnlockAgent clears a lock (admin-only). Unlocking an audit lock sets
// audit_lock_suppressed, so a later audit does not lock the same content again:
// the admin unlock is an acknowledgement. Any later edit clears that flag
// (markContentChanged).
func (a *App) handleUnlockAgent(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	ag := a.loadAgentOrRespond(w, r, p.ID)
	if ag == nil {
		return
	}
	if !ag.Locked {
		writeErr(w, http.StatusConflict, "agent is not locked")
		return
	}

	wasAudit := ag.LockSource != nil && *ag.LockSource == "audit"
	pluginID, changed, err := a.itemStateChange(r.Context(), auditKindAgent, ag.ID, semver.BumpMajor, func(tx *sql.Tx) (bool, error) {
		return rowsChanged(tx.ExecContext(r.Context(), `
			UPDATE agents
			SET locked_at = NULL, locked_by = NULL, lock_source = NULL, lock_reason = '',
			    audit_lock_suppressed = (audit_lock_suppressed OR $1)
			WHERE id = $2 AND locked_at IS NOT NULL
		`, wasAudit, ag.ID))
	})
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if !changed {
		// Another admin unlocked it in the meantime.
		writeErr(w, http.StatusConflict, "agent is not locked")
		return
	}
	if _, err := a.materializePluginByID(pluginID); err != nil {
		writeErr(w, http.StatusInternalServerError, "git materialize: "+err.Error())
		return
	}
	a.respondWithAgent(w, r, ag.PluginID, ag.Name)
}

func (a *App) respondWithAgent(w http.ResponseWriter, r *http.Request, pluginID, name string) {
	ag, err := a.loadAgent(r.Context(), pluginID, name)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, ag)
}
