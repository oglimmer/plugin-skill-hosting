package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"marketplace/internal/metrics"
)

// Version history of plugin hooks: one version per change of what git holds
// (approve, withdraw, automatic withdraw by the scan). An approve version
// keeps a copy of the published files, so it can be viewed and restored. A
// restore only changes the live files: it is a pending change like any write
// and needs an approval to reach git again. A version does not keep the
// userConfig (its digest covers it, so the history names the exact state); a
// restore leaves the live userConfig as it is.

const (
	hookVersionApprove      = "approve"
	hookVersionWithdraw     = "withdraw"
	hookVersionAutoWithdraw = "auto-withdraw"
)

var errHookVersionNotFound = errors.New("hook version not found")
var errHookVersionNoFiles = errors.New("this version has no files to restore (it is a withdraw)")

// HookVersion is one entry of a plugin's hook history.
type HookVersion struct {
	Seq           int               `json:"seq"`
	Action        string            `json:"action"` // approve | withdraw | auto-withdraw
	Digest        string            `json:"digest,omitempty"`
	PluginVersion string            `json:"pluginVersion"`
	AuditOverride bool              `json:"auditOverride"`
	Note          string            `json:"note,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
	CreatedByName *string           `json:"createdByName,omitempty"`
	FileCount     int               `json:"fileCount"`
	SizeBytes     int               `json:"sizeBytes"`
	Files         []HookVersionFile `json:"files,omitempty"`
}

type HookVersionFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// clearHookApprovals takes every file out of git: removed files go, the
// rest keeps its live text and shows as pending. The userConfig snapshot goes
// too: with no hooks published, plugin.json carries the live userConfig, and
// the next approve snapshots whatever the admin then reviews.
func clearHookApprovals(ctx context.Context, tx *sql.Tx, pluginID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM hook_files WHERE plugin_id = $1 AND content IS NULL`, pluginID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE hook_files SET approved_content = NULL, approved_at = NULL, approved_by = NULL
		WHERE plugin_id = $1
	`, pluginID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE plugins SET hooks_approved_user_config = NULL WHERE id = $1`, pluginID)
	return err
}

// insertHookVersion appends a version inside tx. The caller holds the plugin
// row lock, so the next seq cannot race. files is the published bundle after
// the change (nil for a withdraw).
func insertHookVersion(ctx context.Context, tx *sql.Tx, pluginID, action, digest, pluginVersion string,
	override bool, note string, user *User, files []hookAuditFile) error {
	var createdBy any
	if user != nil {
		createdBy = user.ID
	}
	var id string
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO hook_versions (plugin_id, seq, action, digest, plugin_version, audit_override, note, created_by)
		VALUES ($1, (SELECT COALESCE(MAX(seq), 0) + 1 FROM hook_versions WHERE plugin_id = $1), $2, $3, $4, $5, $6, $7)
		RETURNING id
	`, pluginID, action, digest, pluginVersion, override, note, createdBy).Scan(&id); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO hook_version_files (version_id, path, content) VALUES ($1, $2, $3)`,
			id, f.Path, f.Content); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) listHookVersions(ctx context.Context, pluginID string) ([]HookVersion, error) {
	rows, err := a.DB.QueryContext(ctx, `
		SELECT v.seq, v.action, v.digest, v.plugin_version, v.audit_override, v.note, v.created_at, u.username,
		       (SELECT COUNT(*) FROM hook_version_files f WHERE f.version_id = v.id),
		       (SELECT COALESCE(SUM(octet_length(f.content)), 0) FROM hook_version_files f WHERE f.version_id = v.id)
		FROM hook_versions v
		LEFT JOIN users u ON u.id = v.created_by
		WHERE v.plugin_id = $1
		ORDER BY v.seq DESC
	`, pluginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HookVersion{}
	for rows.Next() {
		var v HookVersion
		var by sql.NullString
		if err := rows.Scan(&v.Seq, &v.Action, &v.Digest, &v.PluginVersion, &v.AuditOverride, &v.Note,
			&v.CreatedAt, &by, &v.FileCount, &v.SizeBytes); err != nil {
			return nil, err
		}
		v.CreatedByName = nullStringPtr(by)
		out = append(out, v)
	}
	return out, rows.Err()
}

func (a *App) loadHookVersion(ctx context.Context, pluginID string, seq int) (*HookVersion, error) {
	versions, err := a.listHookVersions(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	for i := range versions {
		if versions[i].Seq != seq {
			continue
		}
		v := versions[i]
		rows, err := a.DB.QueryContext(ctx, `
			SELECT f.path, f.content FROM hook_version_files f
			JOIN hook_versions v ON v.id = f.version_id
			WHERE v.plugin_id = $1 AND v.seq = $2 ORDER BY f.path
		`, pluginID, seq)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		v.Files = []HookVersionFile{}
		for rows.Next() {
			var f HookVersionFile
			if err := rows.Scan(&f.Path, &f.Content); err != nil {
				return nil, err
			}
			v.Files = append(v.Files, f)
		}
		return &v, rows.Err()
	}
	return nil, errHookVersionNotFound
}

// restoreHookVersion makes the live files equal to an approved version. Files
// the version does not have are deleted (pending removal when published).
// Like upsertHookFile it reports whether the bundle turned pending.
func (a *App) restoreHookVersion(ctx context.Context, plugin *Plugin, seq int, user *User) (bool, error) {
	v, err := a.loadHookVersion(ctx, plugin.ID, seq)
	if err != nil {
		return false, err
	}
	if v.Action != hookVersionApprove || len(v.Files) == 0 {
		return false, errHookVersionNoFiles
	}
	for _, f := range v.Files {
		// The rules may have changed since the version was approved.
		if _, err := validateHookFilePath(f.Path); err != nil {
			return false, &hookLimitError{fmt.Sprintf("version %d: %s: %v", seq, f.Path, err)}
		}
		if err := validateHookFileContent(f.Path, f.Content); err != nil {
			return false, &hookLimitError{fmt.Sprintf("version %d: %s: %v", seq, f.Path, err)}
		}
		// A version approved before the outside-hooks/ rule may break it;
		// restoring it would only produce a bundle that cannot be approved.
		if err := checkHookFileRefs(f.Path, f.Content); err != nil {
			return false, &hookLimitError{fmt.Sprintf("version %d: %v", seq, err)}
		}
	}

	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPluginRow(ctx, tx, plugin.ID); err != nil {
		return false, err
	}
	files, err := queryHookFiles(ctx, tx, plugin.ID)
	if err != nil {
		return false, err
	}
	uc, err := loadHooksUserConfig(ctx, tx, plugin.ID)
	if err != nil {
		return false, err
	}
	// The version may reference an option the settings have dropped since.
	for _, f := range v.Files {
		if f.Path == hooksConfigPath {
			if err := checkHooksJSONUserConfigRefs(f.Content, uc.Live); err != nil {
				return false, &hookLimitError{fmt.Sprintf("version %d: %v", seq, err)}
			}
		}
	}
	wasPending := hooksBundlePending(files, uc)
	keep := map[string]bool{}
	for _, f := range v.Files {
		keep[f.Path] = true
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO hook_files (plugin_id, path, content, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $4)
			ON CONFLICT (plugin_id, path) DO UPDATE
			SET content = EXCLUDED.content, updated_at = now(), updated_by = EXCLUDED.updated_by
			WHERE hook_files.content IS DISTINCT FROM EXCLUDED.content
		`, plugin.ID, f.Path, f.Content, user.ID); err != nil {
			return false, err
		}
	}
	for _, f := range files {
		if keep[f.Path] || f.Content == nil {
			continue
		}
		if f.approved == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM hook_files WHERE plugin_id = $1 AND path = $2`, plugin.ID, f.Path)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE hook_files SET content = NULL, updated_at = now(), updated_by = $3 WHERE plugin_id = $1 AND path = $2`, plugin.ID, f.Path, user.ID)
		}
		if err != nil {
			return false, err
		}
	}
	if err := a.touchPluginUpdatedAt(ctx, tx, plugin.ID); err != nil {
		return false, err
	}
	after, err := queryHookFiles(ctx, tx, plugin.ID)
	if err != nil {
		return false, err
	}
	nowPending := hooksBundlePending(after, uc)
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return !wasPending && nowPending, nil
}

// --- REST handlers ---------------------------------------------------------

func (a *App) handleListHookVersions(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	versions, err := a.listHookVersions(r.Context(), p.ID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, versions)
}

func hookVersionSeqParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	seq, err := strconv.Atoi(chi.URLParam(r, "seq"))
	if err != nil || seq < 1 {
		writeErr(w, http.StatusBadRequest, "version must be a positive number")
		return 0, false
	}
	return seq, true
}

func (a *App) handleGetHookVersion(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	seq, ok := hookVersionSeqParam(w, r)
	if !ok {
		return
	}
	v, err := a.loadHookVersion(r.Context(), p.ID, seq)
	if errors.Is(err, errHookVersionNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleRestoreHookVersion copies an approved version into the live files.
// The result is pending: it needs a new approval.
func (a *App) handleRestoreHookVersion(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	seq, ok := hookVersionSeqParam(w, r)
	if !ok {
		return
	}
	becamePending, err := a.restoreHookVersion(r.Context(), p, seq, user)
	var limitErr *hookLimitError
	switch {
	case errors.As(err, &limitErr):
		writeErr(w, http.StatusBadRequest, limitErr.Error())
		return
	case errors.Is(err, errHookVersionNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, errHookVersionNoFiles):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		serverErr(w, r, err, "could not restore the hook version")
		return
	}
	metrics.HookMutationsTotal.WithLabelValues("restore", "success").Inc()
	a.afterHookWrite(p, user, "(restored version "+strconv.Itoa(seq)+")", becamePending)
	a.handleGetHooks(w, r)
}
