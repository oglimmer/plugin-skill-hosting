package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

// skillUploadTTL is how long a create_skill_upload_url upload lives.
const skillUploadTTL = time.Hour

// skillFileOp is one change in a batch: a write (Content set) or a delete.
type skillFileOp struct {
	Path    string
	Action  string // metrics label: upsert, patch, delete
	Delete  bool
	Content func(context.Context, *sql.Tx) ([]byte, bool, error) // runs after the skill row is locked
}

// writeSkillFiles applies ops to one skill in one transaction and publishes
// one new plugin version. If any op fails, nothing is written. p.Version holds
// the new version on success.
func (a *App) writeSkillFiles(ctx context.Context, user *User, p *Plugin, sk *Skill, ops []skillFileOp) error {
	if len(ops) == 0 {
		return errors.New("no files given")
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if seen[op.Path] {
			return fmt.Errorf("path %q is given twice", op.Path)
		}
		seen[op.Path] = true
	}

	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	paths, err := lockSkillFilePaths(ctx, tx, sk.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("skill %q not found", sk.Name)
	}
	if err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	totals := func() (total, count int64, err error) {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes),0)::bigint, COUNT(*)::bigint FROM skill_files WHERE skill_id = $1`, sk.ID).Scan(&total, &count)
		return
	}
	totalBefore, countBefore, err := totals()
	if err != nil {
		return fmt.Errorf("db error: %w", err)
	}

	for _, op := range ops {
		if op.Delete {
			res, err := tx.ExecContext(ctx, `DELETE FROM skill_files WHERE skill_id = $1 AND path = $2`, sk.ID, op.Path)
			if err != nil {
				return fmt.Errorf("db error: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("file %q not found", op.Path)
			}
			paths = slices.DeleteFunc(paths, func(e string) bool { return e == op.Path })
			continue
		}
		if c := findSkillPathClash(paths, op.Path); c != nil {
			return errors.New(c.errorWithExisting())
		}
		data, isBinary, err := op.Content(ctx, tx)
		if err != nil {
			return fmt.Errorf("%s: %w", op.Path, err)
		}
		if len(data) > maxSkillFileBytes {
			return fmt.Errorf("%s: file exceeds %d byte limit", op.Path, maxSkillFileBytes)
		}
		var contentText sql.NullString
		var contentBlob []byte
		if isBinary {
			contentBlob = data
		} else {
			contentText = sql.NullString{String: string(data), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO skill_files (skill_id, path, content_text, content_blob, is_binary, size_bytes)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (skill_id, path) DO UPDATE SET
				content_text = EXCLUDED.content_text,
				content_blob = EXCLUDED.content_blob,
				is_binary = EXCLUDED.is_binary,
				size_bytes = EXCLUDED.size_bytes,
				updated_at = now()
		`, sk.ID, op.Path, contentText, contentBlob, isBinary, len(data)); err != nil {
			return fmt.Errorf("db error: %w", err)
		}
		if !slices.Contains(paths, op.Path) {
			paths = append(paths, op.Path)
		}
	}

	// Only a batch that grows the skill is held to the caps, so a skill that is
	// already over a cap can still be changed or made smaller.
	total, count, err := totals()
	if err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	if total > maxSkillTotalBytes && total > totalBefore {
		return fmt.Errorf("skill total would exceed %d bytes", maxSkillTotalBytes)
	}
	if count > maxSkillFileCount && count > countBefore {
		return fmt.Errorf("skill exceeds file count limit (%d)", maxSkillFileCount)
	}

	if err := a.recordSkillVersion(ctx, tx, sk.ID, "update", sk.Name, sk.Description, sk.Body, sk.ExtraFrontmatter, user.ID); err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	if err := a.bumpAndPersistPluginVersion(ctx, tx, p, semver.BumpPatch); err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db error: %w", err)
	}
	committed = true

	if err := a.materializePluginDetached(p); err != nil {
		return fmt.Errorf("git materialize: %w", err)
	}
	for _, op := range ops {
		metrics.SkillFileMutationsTotal.WithLabelValues(op.Action, "success").Inc()
	}
	a.auditSkillOnChange(sk.ID)
	return nil
}

// patchSkillFileContent returns the Content of a patch op: it reads the file
// under the skill row lock (so it sees earlier ops of the same batch) and
// applies the edits.
func patchSkillFileContent(skillID, pth string, edits []mcpTextEdit) func(context.Context, *sql.Tx) ([]byte, bool, error) {
	return func(ctx context.Context, tx *sql.Tx) ([]byte, bool, error) {
		if len(edits) == 0 {
			return nil, false, errors.New("edits is empty")
		}
		var text sql.NullString
		var isBinary bool
		err := tx.QueryRowContext(ctx, `SELECT content_text, is_binary FROM skill_files WHERE skill_id = $1 AND path = $2`, skillID, pth).Scan(&text, &isBinary)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, fmt.Errorf("file %q not found; create it with upsert_skill_file", pth)
		}
		if err != nil {
			return nil, false, fmt.Errorf("db error: %w", err)
		}
		if isBinary {
			return nil, false, fmt.Errorf("file %q is binary; patch works on text files only", pth)
		}
		out, err := applyTextEdits(text.String, edits)
		if err != nil {
			return nil, false, err
		}
		return []byte(out), false, nil
	}
}

// mcpWriteSkillFilesResult runs writeSkillFiles and wraps the outcome for MCP.
func (a *App) mcpWriteSkillFilesResult(ctx context.Context, user *User, p *Plugin, sk *Skill, ops []skillFileOp, did, msg string) (*mcp.CallToolResult, mcpStatusOut, error) {
	if err := a.writeSkillFiles(ctx, user, p, sk, ops); err != nil {
		return nil, mcpStatusOut{}, err
	}
	return okResult(
		fmt.Sprintf("%s in %s/%s (plugin now v%s)%s", did, p.Name, sk.Name, p.Version, a.publishNote()),
		mcpStatusOut{OK: true, Version: p.Version, Message: msg},
	)
}

type mcpSkillFileChange struct {
	Path     string        `json:"path" jsonschema:"file path in the skill, as for upsert_skill_file"`
	Content  *string       `json:"content,omitempty" jsonschema:"whole new content: raw UTF-8 text, or base64 when isBinary is true"`
	IsBinary bool          `json:"isBinary,omitempty" jsonschema:"set true when content is base64-encoded binary"`
	Edits    []mcpTextEdit `json:"edits,omitempty" jsonschema:"text replacements on an existing text file, as for patch_skill_file"`
	Delete   bool          `json:"delete,omitempty" jsonschema:"set true to remove the file"`
}

type mcpWriteSkillFilesIn struct {
	Plugin   string               `json:"plugin"`
	Skill    string               `json:"skill"`
	UploadID string               `json:"uploadId,omitempty" jsonschema:"publish the files staged with this create_skill_upload_url upload too"`
	Files    []mcpSkillFileChange `json:"files,omitempty" jsonschema:"the changes, applied in order after the staged files; each gives exactly one of content, edits or delete"`
}

// stagedUploadOps loads the files of an upload that belongs to user and skill
// and is not expired, as upsert ops.
func (a *App) stagedUploadOps(ctx context.Context, user *User, skillID, uploadID string) ([]skillFileOp, error) {
	gone := fmt.Errorf("upload %q not found or expired; make a new one with create_skill_upload_url", uploadID)
	var ok bool
	err := a.DB.QueryRowContext(ctx,
		`SELECT true FROM skill_uploads WHERE id::text = $1 AND user_id = $2 AND skill_id = $3 AND expires_at > now()`,
		uploadID, user.ID, skillID).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, gone
	}
	if err != nil {
		return nil, fmt.Errorf("db error: %w", err)
	}
	rows, err := a.DB.QueryContext(ctx,
		`SELECT path, content, is_binary FROM skill_upload_files WHERE upload_id::text = $1 ORDER BY path`, uploadID)
	if err != nil {
		return nil, fmt.Errorf("db error: %w", err)
	}
	defer rows.Close()
	var ops []skillFileOp
	for rows.Next() {
		var pth string
		var data []byte
		var isBinary bool
		if err := rows.Scan(&pth, &data, &isBinary); err != nil {
			return nil, fmt.Errorf("db error: %w", err)
		}
		ops = append(ops, skillFileOp{Path: pth, Action: "upsert", Content: func(context.Context, *sql.Tx) ([]byte, bool, error) {
			return data, isBinary, nil
		}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db error: %w", err)
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("upload %q has no files yet; upload them with curl first", uploadID)
	}
	return ops, nil
}

func (a *App) addToolWriteSkillFiles(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "write_skill_files",
		Title: "Write several skill files",
		Description: "Change several supporting files of one skill as one new plugin version. " +
			"Per file in files, give the whole content, text edits (as patch_skill_file) or delete. " +
			"With uploadId, the files staged by a create_skill_upload_url upload are written too (before files), and the upload is then removed. " +
			"If any change fails, nothing is written. Use it so related changes are published together.",
	}, instrumentMCP("write_skill_files", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWriteSkillFilesIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		sk, err := a.resolveSkill(ctx, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		var ops []skillFileOp
		if in.UploadID != "" {
			if ops, err = a.stagedUploadOps(ctx, user, sk.ID, in.UploadID); err != nil {
				return nil, zero, err
			}
		}
		for i, f := range in.Files {
			pth, err := validateSkillFilePath(f.Path)
			if err != nil {
				return nil, zero, fmt.Errorf("file %d: %w", i+1, err)
			}
			kinds := 0
			for _, set := range []bool{f.Content != nil, len(f.Edits) > 0, f.Delete} {
				if set {
					kinds++
				}
			}
			if kinds != 1 {
				return nil, zero, fmt.Errorf("file %d (%s): give exactly one of content, edits or delete", i+1, pth)
			}
			switch {
			case f.Delete:
				ops = append(ops, skillFileOp{Path: pth, Action: "delete", Delete: true})
			case f.Content != nil:
				isBin := f.IsBinary
				data, isBinary, err := decodeFileContent(&skillFileUpsertReq{Content: *f.Content, IsBinary: &isBin})
				if err != nil {
					return nil, zero, fmt.Errorf("file %d (%s): %w", i+1, pth, err)
				}
				ops = append(ops, skillFileOp{Path: pth, Action: "upsert", Content: func(context.Context, *sql.Tx) ([]byte, bool, error) {
					return data, isBinary, nil
				}})
			default:
				ops = append(ops, skillFileOp{Path: pth, Action: "patch", Content: patchSkillFileContent(sk.ID, pth, f.Edits)})
			}
		}
		if err := a.writeSkillFiles(ctx, user, p, sk, ops); err != nil {
			return nil, zero, err
		}
		if in.UploadID != "" {
			// Published; drop the staged copy. A failure here only leaves it to expire.
			_, _ = a.DB.ExecContext(ctx, `DELETE FROM skill_uploads WHERE id::text = $1`, in.UploadID)
		}
		return okResult(
			fmt.Sprintf("changed %d file(s) in %s/%s (plugin now v%s)%s", len(ops), p.Name, sk.Name, p.Version, a.publishNote()),
			mcpStatusOut{OK: true, Version: p.Version, Message: "files written"},
		)
	}))
}

type mcpUploadURLOut struct {
	UploadID  string `json:"uploadId"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
	Example   string `json:"example"`
}

func (a *App) addToolCreateSkillUploadURL(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "create_skill_upload_url",
		Title: "Create skill file upload link",
		Description: "Get a link to stage supporting files of one skill with curl, so large files do not pass through a tool call. " +
			"POST multipart form data; each form field name is the file's path in the skill, each value a local file: " +
			"curl -fsS -F 'references/index.html=@./index.html' -F 'assets/site.css=@./site.css' <url>. " +
			"You may POST several times; a path sent again replaces the staged file. The reply lists all staged files with sizes. " +
			"Staging publishes nothing: call write_skill_files with the uploadId (and any other edits or deletes) to publish all as one version. " +
			"The link works for 1 hour and acts as you. Keep it private.",
	}, instrumentMCP("create_skill_upload_url", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSkillRefIn) (*mcp.CallToolResult, mcpUploadURLOut, error) {
		var zero mcpUploadURLOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		sk, err := a.resolveSkill(ctx, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		token, err := randHex(32)
		if err != nil {
			return nil, zero, err
		}
		expires := time.Now().Add(skillUploadTTL)
		// Housekeeping: uploads are short-lived, so drop the dead ones here.
		if _, err := a.DB.ExecContext(ctx, `DELETE FROM skill_uploads WHERE expires_at < now()`); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		var id string
		if err := a.DB.QueryRowContext(ctx,
			`INSERT INTO skill_uploads (token_hash, user_id, skill_id, expires_at) VALUES ($1, $2, $3, $4) RETURNING id::text`,
			sha256hex(token), user.ID, sk.ID, expires).Scan(&id); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		u := strings.TrimRight(a.Cfg.PublicBaseURL, "/") + "/api/uploads/skill-files/" + token
		out := mcpUploadURLOut{
			UploadID:  id,
			URL:       u,
			ExpiresAt: expires.UTC().Format(time.RFC3339),
			Example:   "curl -fsS -F 'references/index.html=@./index.html' " + u,
		}
		return okResult(fmt.Sprintf("upload %s for %s/%s, link valid until %s; stage files with curl, then call write_skill_files with this uploadId", id, p.Name, sk.Name, out.ExpiresAt), out)
	}))
}

type stagedFileOut struct {
	Path      string `json:"path"`
	SizeBytes int    `json:"sizeBytes"`
	IsBinary  bool   `json:"isBinary"`
}

// handleSkillFileUpload takes a multipart POST to a create_skill_upload_url
// link and stages the files. It publishes nothing. The link is the
// credential: no session or API token is needed.
func (a *App) handleSkillFileUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Check the link before reading a large body, so a bad link costs nothing.
	var uploadID, userID string
	err := a.DB.QueryRowContext(ctx,
		`SELECT id::text, user_id::text FROM skill_uploads WHERE token_hash = $1 AND expires_at > now()`,
		sha256hex(chi.URLParam(r, "token"))).Scan(&uploadID, &userID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "upload link unknown, published or expired; get a new one with create_skill_upload_url")
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if user, err := a.userByID(ctx, userID); err != nil || user.Status != UserStatusApproved {
		writeErr(w, http.StatusForbidden, "account not approved")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSkillImportZipBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "send multipart/form-data, each field name a file path: "+err.Error())
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	if len(r.MultipartForm.File) == 0 {
		writeErr(w, http.StatusBadRequest, "no files in the upload")
		return
	}

	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	defer func() { _ = tx.Rollback() }()
	for name, fhs := range r.MultipartForm.File {
		pth, err := validateSkillFilePath(name)
		if err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s: %v", name, err))
			return
		}
		if len(fhs) != 1 {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s: give one file per path", name))
			return
		}
		f, err := fhs[0].Open()
		if err != nil {
			serverErr(w, r, err, "read upload")
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, maxSkillFileBytes+1))
		_ = f.Close()
		if err != nil {
			serverErr(w, r, err, "read upload")
			return
		}
		if len(data) > maxSkillFileBytes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s: file exceeds %d byte limit", pth, maxSkillFileBytes))
			return
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO skill_upload_files (upload_id, path, content, is_binary, size_bytes)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (upload_id, path) DO UPDATE SET
				content = EXCLUDED.content, is_binary = EXCLUDED.is_binary, size_bytes = EXCLUDED.size_bytes
		`, uploadID, pth, data, !isTextContent(data), len(data)); err != nil {
			serverErr(w, r, err, "db error")
			return
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT path, size_bytes, is_binary FROM skill_upload_files WHERE upload_id = $1 ORDER BY path`, uploadID)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	staged := []stagedFileOut{}
	total := 0
	for rows.Next() {
		var f stagedFileOut
		if err := rows.Scan(&f.Path, &f.SizeBytes, &f.IsBinary); err != nil {
			rows.Close()
			serverErr(w, r, err, "db error")
			return
		}
		total += f.SizeBytes
		staged = append(staged, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	if total > maxSkillTotalBytes || len(staged) > maxSkillFileCount {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("staged files would exceed the skill limits (%d bytes, %d files)", maxSkillTotalBytes, maxSkillFileCount))
		return
	}
	if err := tx.Commit(); err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uploadId": uploadID,
		"staged":   staged,
		"next":     "nothing is published yet: call write_skill_files with this uploadId",
	})
}
