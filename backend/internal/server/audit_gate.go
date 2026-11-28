package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"marketplace/internal/db"
	"marketplace/internal/semver"
)

// The audit gate: check first, publish after.
//
// With on-change auditing enabled (AUDIT_ON_CHANGE=true; config refuses it
// without an API key), a new
// or changed skill/agent is stored but not published until the security audit
// has passed it:
//
//  1. The write marks the item "audit pending" in the same transaction as the
//     content change (markContentChanged).
//  2. Rendering (renderPluginInto) never renders a pending item from the
//     database. It carries the last published copy over instead, so git, the
//     external mirror and Claude Code keep the old version — or nothing, for a
//     new item. Everything else in the plugin publishes as usual.
//  3. The audit runs in the background. A clean verdict clears the pending
//     state, bumps the plugin patch version (the save already bumped it, but
//     a client that updated in between got that version without the content)
//     and re-publishes the plugin; a harmful one locks the item, which bumps
//     the major version.
//  4. If the check itself fails (the model API is down, the reply cannot be
//     parsed) the item stays pending — it is held, fail closed. A retry loop
//     tries again, admins are alerted once, and an admin can approve the change
//     by hand — the change they reviewed, named by its pending token. A
//     change no check can pass (binary files, more text than
//     auditItemTextCeiling) is held the same way but not retried: it waits
//     for an admin or a further change.
//
// With the gate off nothing is ever marked pending and publishing is immediate,
// exactly as before.

var (
	// auditPendingGrace is how long an item must have been pending before the
	// retry loop touches it. The on-change audit normally settles an item well
	// inside this window; the loop is for what that missed (a restart mid-check,
	// a failed check).
	auditPendingGrace = 2 * time.Minute
	// auditRetryInterval is the minimum gap between two check attempts for the
	// same item, so an API outage is not hammered.
	auditRetryInterval = 5 * time.Minute
	// auditRetryTick is how often the retry loop looks for work.
	auditRetryTick = time.Minute
)

// auditGateEnabled reports whether changes are held back until audited. It is
// the same condition as on-change auditing: without the audit there is nothing
// that could ever release a pending item. A missing API key never turns it off
// (config refuses to start in that case), so nothing is ever released because
// the key is missing.
func (a *App) auditGateEnabled() bool {
	return a.auditOnChangeEnabled()
}

// auditTable maps an audit kind to its table. The result is a constant, never
// user input, so it is safe to splice into SQL.
func auditTable(kind string) string {
	if kind == auditKindAgent {
		return "agents"
	}
	return "skills"
}

// markContentChanged is called for every write that changes what a skill or
// agent says (create, edit, supporting file, restore, revert), in the same
// transaction as the content write. It is the one place for the bookkeeping
// every such write needs, so a new write path cannot forget part of it:
//
//   - It clears audit_lock_suppressed. An admin unlock acknowledges the
//     content the audit flagged, not whatever the item says later; new content
//     must be lockable again.
//   - With the gate on, it flags the item as not yet audited. Marking after
//     the commit would leave a window in which a concurrent materialize
//     publishes the new content. A fresh token is written every time, which
//     invalidates any check still running against the previous content, and
//     the hold reason of the previous content is cleared.
func (a *App) markContentChanged(ctx context.Context, tx db.Exec, kind, id string) error {
	if !a.auditGateEnabled() {
		_, err := tx.ExecContext(ctx, `
			UPDATE `+auditTable(kind)+` SET audit_lock_suppressed = FALSE WHERE id = $1
		`, id)
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE `+auditTable(kind)+`
		SET audit_lock_suppressed = FALSE,
		    audit_pending_token = gen_random_uuid(), audit_pending_at = now(), audit_pending_error = ''
		WHERE id = $1
	`, id)
	return err
}

// clearAuditPending releases the item behind t for publishing, but only if the
// token t was loaded with is still current. It reports whether it did: false
// means the content changed while the check ran, and a newer check owns it.
func (a *App) clearAuditPending(ctx context.Context, t auditTarget) (bool, error) {
	_, cleared, err := a.releaseAuditPending(ctx, t.Kind, t.itemID(), t.PendingToken)
	return cleared, err
}

// releaseAuditPending clears the pending state of one item if its token is
// still token, and bumps the plugin patch version in the same transaction. The
// version was already bumped when the change was saved, but a client that
// updated between the save and now got that version without the content (git
// still served the old copy), and would never pull again. It returns the id
// of the plugin that holds the item and whether it released anything.
func (a *App) releaseAuditPending(ctx context.Context, kind, id, token string) (string, bool, error) {
	return a.itemStateChange(ctx, kind, id, semver.BumpPatch, func(tx *sql.Tx) (bool, error) {
		return rowsChanged(tx.ExecContext(ctx, `
			UPDATE `+auditTable(kind)+`
			SET audit_pending_token = NULL, audit_pending_at = NULL, audit_pending_error = ''
			WHERE id = $1 AND audit_pending_token = $2::uuid
		`, id, token))
	})
}

// setAuditPendingError records why the last check attempt failed, turning a
// pending item into a visibly held one.
func (a *App) setAuditPendingError(ctx context.Context, t auditTarget, msg string) error {
	_, err := a.DB.ExecContext(ctx, `
		UPDATE `+auditTable(t.Kind)+`
		SET audit_pending_error = $1
		WHERE id = $2 AND audit_pending_token = $3::uuid
	`, msg, t.itemID(), t.PendingToken)
	return err
}

// alertAuditHold tells the admins, once per held change, that a change could
// not be checked and is therefore not published.
func (a *App) alertAuditHold(t auditTarget, checkErr string) {
	if _, seen := a.auditHoldAlerted.LoadOrStore(t.PendingToken, struct{}{}); seen {
		return
	}
	subject := fmt.Sprintf("[%s] Skill audit: a change to %s is held", a.Cfg.MarketplaceName, t.label())
	var sb strings.Builder
	fmt.Fprintf(&sb, "A change to %s on %s could not be security-checked, so it is NOT published.\n\n", t.label(), a.Cfg.MarketplaceName)
	fmt.Fprintf(&sb, "Reason: %s\n\n", checkErr)
	if strings.HasSuffix(checkErr, auditNeedsAdminSuffix) {
		sb.WriteString("The last published version stays live. No automatic check can pass this change, so it is not retried.\n")
	} else {
		sb.WriteString("The last published version stays live. The check is retried automatically.\n")
	}
	sb.WriteString("An admin can publish the change without a check on the plugin page.\n")
	if base := strings.TrimRight(a.Cfg.PublicBaseURL, "/"); base != "" {
		fmt.Fprintf(&sb, "\n%s/plugins/%s\n", base, t.PluginName)
	}
	body := sb.String()

	if !a.Email.Configured() || len(a.Cfg.AuditAlertEmails) == 0 {
		log.Printf("skill audit hold (email not sent — %s):\n%s",
			emailDisabledReason(a.Email.Configured(), len(a.Cfg.AuditAlertEmails)), body)
		return
	}
	if err := a.Email.Send(a.Cfg.AuditAlertEmails, subject, body); err != nil {
		log.Printf("ERROR: skill audit: send hold alert: %v\nalert body:\n%s", err, body)
	}
}

// StartAuditGate starts the background half of the gate. With the gate on, a
// loop re-checks items that are still pending after auditPendingGrace — the
// ones whose on-change check was lost to a restart or failed. With the gate
// off, it releases anything left pending from a time when it was on, so
// switching the feature off can never strand a change unpublished.
func (a *App) StartAuditGate(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		if !a.auditGateEnabled() {
			a.releaseAllAuditPending(ctx)
			return
		}
		log.Printf("audit gate enabled: changes to skills and agents are published only after the security check passes")
		ticker := time.NewTicker(auditRetryTick)
		defer ticker.Stop()
		for {
			a.retryPendingAudits(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// retryPendingAudits runs one pass of the retry loop: every item that has been
// pending longer than the grace period, and was not attempted recently, is
// checked again. Sequential on purpose — this is the slow path.
func (a *App) retryPendingAudits(ctx context.Context) {
	cutoff := time.Now().Add(-auditPendingGrace)
	skills, err := a.loadPendingSkillAuditTargets(ctx, cutoff)
	if err != nil {
		log.Printf("ERROR: audit gate: load pending skills: %v", err)
		return
	}
	agents, err := a.loadPendingAgentAuditTargets(ctx, cutoff)
	if err != nil {
		log.Printf("ERROR: audit gate: load pending agents: %v", err)
		return
	}
	for _, t := range append(skills, agents...) {
		if ctx.Err() != nil {
			return
		}
		if last, ok := a.auditAttempts.Load(t.key()); ok && time.Since(last.(time.Time)) < auditRetryInterval {
			continue
		}
		a.auditSingleTarget(ctx, t, "retry")
	}
}

// releaseAllAuditPending clears every pending marker and re-publishes the
// affected plugins, with a patch bump each (in the same transaction) so
// installed clients pull the released content. Used at startup when the gate
// is off.
func (a *App) releaseAllAuditPending(ctx context.Context) {
	pluginIDs, err := a.releaseAllAuditPendingRows(ctx)
	if err != nil {
		log.Printf("ERROR: audit gate: release pending changes: %v", err)
		return
	}
	if len(pluginIDs) == 0 {
		return
	}
	log.Printf("audit gate is off: releasing held changes in %d plugin(s)", len(pluginIDs))
	for _, id := range pluginIDs {
		if _, err := a.materializePluginByID(id); err != nil {
			log.Printf("ERROR: audit gate: publish plugin %s after release: %v", id, err)
		}
	}
}

// releaseAllAuditPendingRows is the database half of releaseAllAuditPending:
// one transaction that clears every pending marker and bumps the plugins that
// held one. It returns those plugins' ids.
func (a *App) releaseAllAuditPendingRows(ctx context.Context) ([]string, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	seen := map[string]struct{}{}
	var ids []string
	for _, table := range []string{"skills", "agents"} {
		rows, err := tx.QueryContext(ctx, `
			UPDATE `+table+`
			SET audit_pending_token = NULL, audit_pending_at = NULL, audit_pending_error = ''
			WHERE audit_pending_token IS NOT NULL
			RETURNING plugin_id
		`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if err := a.bumpPluginsLocked(ctx, tx, ids, semver.BumpPatch); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// maxAuditApproveBodyBytes caps the approve request body; it only carries a
// token.
const maxAuditApproveBodyBytes = 4 << 10

// auditApproveReq is the body of the audit-approve endpoints. Token is the
// item's auditPendingToken as the admin saw it when they reviewed the change.
type auditApproveReq struct {
	Token string `json:"token"`
}

// errAuditApproveNoBody is the 400 for a missing or unusable approve body.
const errAuditApproveNoBody = `send {"token": "<auditPendingToken>"}: the auditPendingToken of the change you reviewed`

// readAuditApproveToken reads and checks the approve body. On failure it
// writes a 400 and returns false.
func readAuditApproveToken(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req auditApproveReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuditApproveBodyBytes)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body: "+errAuditApproveNoBody)
		return "", false
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		writeErr(w, http.StatusBadRequest, "token is required: "+errAuditApproveNoBody)
		return "", false
	}
	// A token is a uuid. Checking the shape here keeps junk out of the
	// ::uuid cast, which would otherwise fail as a database error.
	if !isUUID(token) {
		writeErr(w, http.StatusBadRequest, "token is not a valid auditPendingToken: "+errAuditApproveNoBody)
		return "", false
	}
	return strings.ToLower(token), true
}

// handleApproveSkillAudit publishes a skill's pending change without waiting
// for the security check. Admin-only (gated in the router).
func (a *App) handleApproveSkillAudit(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	s := a.loadActiveSkillOrRespond(w, r, p.ID)
	if s == nil {
		return
	}
	if !a.approveOrRespond(w, r, auditKindSkill, s.ID, "skill") {
		return
	}
	log.Printf("audit gate: admin %s approved pending skill %s/%s without a check", currentUser(r).Username, p.Name, s.Name)
	if updated, err := a.loadSkillByID(r.Context(), s.ID); err == nil {
		writeJSON(w, http.StatusOK, updated)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleApproveAgentAudit is handleApproveSkillAudit for an agent.
func (a *App) handleApproveAgentAudit(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	ag := a.loadAgentOrRespond(w, r, p.ID)
	if ag == nil {
		return
	}
	if !a.approveOrRespond(w, r, auditKindAgent, ag.ID, "agent") {
		return
	}
	log.Printf("audit gate: admin %s approved pending agent %s/%s without a check", currentUser(r).Username, p.Name, ag.Name)
	a.respondWithAgent(w, r, p.ID, ag.Name)
}

// approveOrRespond is the admin override: it publishes the pending change the
// admin reviewed without a passed check. The approve is bound to that change:
// the token from the request must still be the item's pending token, compared
// in the same UPDATE that releases it, so content saved after the admin read
// it is never published by this click. The release bumps the plugin patch
// version, and the plugin is re-published from its fresh row. On failure it
// writes the HTTP error and returns false.
func (a *App) approveOrRespond(w http.ResponseWriter, r *http.Request, kind, id, noun string) bool {
	token, ok := readAuditApproveToken(w, r)
	if !ok {
		return false
	}
	pluginID, released, err := a.releaseAuditPending(r.Context(), kind, id, token)
	if err != nil {
		serverErr(w, r, err, "db error")
		return false
	}
	if !released {
		var pending bool
		if err := a.DB.QueryRowContext(r.Context(),
			`SELECT audit_pending_token IS NOT NULL FROM `+auditTable(kind)+` WHERE id = $1`, id).Scan(&pending); err == nil && pending {
			writeErr(w, http.StatusConflict, noun+" changed since you reviewed it: reload and review the new change before publishing it")
		} else {
			writeErr(w, http.StatusConflict, noun+" has no pending change any more (it changed since you reviewed it): reload the page")
		}
		return false
	}
	if _, err := a.materializePluginByID(pluginID); err != nil {
		writeErr(w, http.StatusInternalServerError, "git materialize: "+err.Error())
		return false
	}
	return true
}

// publishNote is appended to MCP write results so the caller knows the change
// is saved but not live yet. Empty while the gate is off.
func (a *App) publishNote() string {
	if !a.auditGateEnabled() {
		return ""
	}
	return " — saved, not published yet: it goes live after the security check passes"
}

// AuditPendingItem is one saved-but-unpublished change, for the admin audit view.
type AuditPendingItem struct {
	Kind       string    `json:"kind"` // "skill", "agent", "mcp-server" or "hooks"
	PluginName string    `json:"pluginName"`
	Name       string    `json:"name"`
	Since      time.Time `json:"since"`
	// Error is non-empty when the last check attempt failed: the change is held.
	Error string `json:"error,omitempty"`
}

// listAuditPending returns every change waiting on the audit gate, oldest
// first. MCP servers waiting for admin approval are listed too (kind
// "mcp-server"): they are not audited, but the admin view is where admins look
// for unpublished changes. Their Since is the last edit.
func (a *App) listAuditPending(ctx context.Context) ([]AuditPendingItem, error) {
	rows, err := a.DB.QueryContext(ctx, `
		SELECT 'skill', p.name, s.name, s.audit_pending_at, s.audit_pending_error
		FROM skills s JOIN plugins p ON p.id = s.plugin_id
		WHERE s.audit_pending_token IS NOT NULL AND s.deleted_at IS NULL AND p.deleted_at IS NULL
		UNION ALL
		SELECT 'agent', p.name, g.name, g.audit_pending_at, g.audit_pending_error
		FROM agents g JOIN plugins p ON p.id = g.plugin_id
		WHERE g.audit_pending_token IS NOT NULL AND p.deleted_at IS NULL
		UNION ALL
		SELECT 'mcp-server', p.name, m.name, m.updated_at, ''
		FROM mcp_servers m JOIN plugins p ON p.id = m.plugin_id
		WHERE p.deleted_at IS NULL
		  AND (m.approved_url IS NULL OR m.approved_url <> m.url OR m.approved_type <> m.type)
		UNION ALL
		SELECT 'hooks', p.name, 'hooks', MAX(h.updated_at), ''
		FROM hook_files h JOIN plugins p ON p.id = h.plugin_id
		WHERE p.deleted_at IS NULL AND h.content IS DISTINCT FROM h.approved_content
		GROUP BY p.name
		ORDER BY 4
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditPendingItem{}
	for rows.Next() {
		var it AuditPendingItem
		if err := rows.Scan(&it.Kind, &it.PluginName, &it.Name, &it.Since, &it.Error); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
