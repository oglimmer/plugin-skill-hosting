package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

// Plugin hooks. Claude Code loads hooks/hooks.json from the plugin root; its
// commands usually run scripts that ship next to it in hooks/. Every file in
// that folder is a HookFile (path relative to hooks/), and the config is the
// file with path "hooks.json".
//
// A hook runs a command on the machine of every user who installs the plugin.
// So the hook files are published only after a human admin approved them, as
// one bundle: the admin reviews the diff of all files and approves the exact
// state they saw, named by its digest. No write approves on its own, also not
// an admin's write: approval is always the separate approve action (REST only,
// no MCP tool, because the calling Claude may follow injected instructions).
// See migrations/0022_hook_files.sql for the storage.

const (
	hooksDir        = "hooks"
	hooksConfigPath = "hooks.json"

	maxHookFileBytes  = 512 * 1024      // 512 KB per file
	maxHookTotalBytes = 2 * 1024 * 1024 // 2 MB per plugin
	maxHookFileCount  = 50

	hookFileStatusApproved = "approved"
	hookFileStatusAdded    = "added"
	hookFileStatusChanged  = "changed"
	hookFileStatusDeleted  = "deleted"

	hooksStatusNone     = "none"
	hooksStatusApproved = "approved"
	hooksStatusPending  = "pending"
)

// HookFile is one file of a plugin's hooks/ folder.
type HookFile struct {
	Path string `json:"path"`
	// Status is derived: approved (published as is), added (never approved),
	// changed (published, but the live text differs), deleted (published, but
	// removed: it leaves git on the next approval).
	Status string `json:"status"`
	// Content is the live text; nil when Status is deleted.
	Content *string `json:"content,omitempty"`
	// ApprovedContent is the published text, set only when it differs from
	// Content (status changed or deleted), so a client can show the diff.
	ApprovedContent *string `json:"approvedContent,omitempty"`
	SizeBytes       int     `json:"sizeBytes"`
	// Executable files (they start with "#!") are written with mode 0755.
	Executable     bool       `json:"executable"`
	UpdatedAt      time.Time  `json:"updatedAt"`
	UpdatedByName  *string    `json:"updatedByName,omitempty"`
	ApprovedAt     *time.Time `json:"approvedAt,omitempty"`
	ApprovedByName *string    `json:"approvedByName,omitempty"`

	// approved is the published text, also when it equals Content.
	approved *string
}

// PluginHooks is a plugin's whole hook bundle.
type PluginHooks struct {
	// Status: none (no hook files), approved (git has exactly the live
	// files and userConfig) or pending (a change waits for an admin).
	Status string `json:"status"`
	// Digest names the live state: the files and the live userConfig (see
	// hooks_user_config.go). The approve call must send it back, so an admin
	// can only approve the state they reviewed.
	Digest string     `json:"digest"`
	Files  []HookFile `json:"files"`
	// Published reports whether git holds any hook file now.
	Published bool `json:"published"`
	// Modules are the mod modules the live hooks.json names (paths relative
	// to hooks/); MissingModules those of them that are not live files. A
	// bundle with a missing module cannot be approved.
	Modules        []string `json:"modules,omitempty"`
	MissingModules []string `json:"missingModules,omitempty"`
	// UserConfig is the plugin's userConfig as part of the bundle: what is
	// published with the hooks and what an approve would publish. Set when
	// the plugin has hook files.
	UserConfig *HooksUserConfigState `json:"userConfig,omitempty"`

	// Security scan (hook_audit.go), set by the REST/MCP read paths. Audit is
	// the newest verdict for exactly Digest; nil when that state was never
	// scanned. AuditRequired: approve needs a clean verdict for Digest unless
	// the admin overrides. AuditRunning: a scan is waiting or in flight.
	Audit          *AuditResult `json:"audit,omitempty"`
	AuditRequired  bool         `json:"auditRequired"`
	AuditRunning   bool         `json:"auditRunning"`
	AuditThreshold int          `json:"auditThreshold"`
}

// HooksSummary is how the plugin detail lists the hooks: enough for a tab
// count and a status badge.
type HooksSummary struct {
	Status string `json:"status"`
	Files  int    `json:"files"`
}

var (
	errHookFileNotFound    = errors.New("hook file not found")
	errHooksStale          = errors.New("the hooks changed since you loaded them: reload and review them again")
	errHooksNothingPending = errors.New("the hooks have no change waiting for approval")
	errHooksNotPublished   = errors.New("no hooks are published")
	errHooksModuleMissing  = errors.New("hooks.json names a mod module that is not in the hook files: add it before you approve")
)

// hooksAuditBlock refuses an approve that needs an override: the scan of the
// reviewed state is missing, failed or flagged it.
type hooksAuditBlock struct{ msg string }

func (e *hooksAuditBlock) Error() string { return e.msg }

// hooksRefBlock refuses an approve of a bundle that references a file outside
// hooks/ (see hook_refs.go); no override: the bundle must be fixed.
type hooksRefBlock struct{ msg string }

func (e *hooksRefBlock) Error() string { return e.msg }

// hookStatus derives the status of one file from its two copies.
func hookStatus(live, approved *string) string {
	switch {
	case live == nil:
		return hookFileStatusDeleted
	case approved == nil:
		return hookFileStatusAdded
	case *live != *approved:
		return hookFileStatusChanged
	default:
		return hookFileStatusApproved
	}
}

func isExecutableHook(content string) bool { return strings.HasPrefix(content, "#!") }

// hooksDigest is a sha256 over the live state of every file, in path order.
// A deleted file counts as well, so approving a removal needs the digest too.
// It covers the files only; the bundle's digest (hooksBundleDigest) adds the
// userConfig.
func hooksDigest(files []HookFile) string {
	sorted := make([]HookFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		if f.Content == nil {
			h.Write([]byte("D"))
		} else {
			fmt.Fprintf(h, "F%d:", len(*f.Content))
			h.Write([]byte(*f.Content))
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// buildPluginHooks derives the bundle from its files and the plugin's two
// userConfig texts.
func buildPluginHooks(files []HookFile, uc hooksUserConfig) *PluginHooks {
	out := &PluginHooks{Status: hooksStatusNone, Files: files, Digest: hooksBundleDigest(files, uc.Live)}
	if len(files) > 0 {
		out.Status = hooksStatusApproved
		out.UserConfig = uc.state(files)
	}
	if uc.pending(files) {
		out.Status = hooksStatusPending
	}
	for _, f := range files {
		if f.Status != hookFileStatusApproved {
			out.Status = hooksStatusPending
		}
		if f.approved != nil {
			out.Published = true
		}
		if f.Path == hooksConfigPath && f.Content != nil {
			out.Modules = hookModulesOf(*f.Content)
		}
	}
	out.MissingModules = missingHookModules(files)
	return out
}

// --- validation ------------------------------------------------------------

var validHookFileSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// validateHookFilePath canonicalises a path relative to hooks/ and enforces
// the same structural rules as skill supporting files.
func validateHookFilePath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path is required")
	}
	if len(p) > 256 {
		return "", errors.New("path is too long (max 256 chars)")
	}
	cleaned := path.Clean(p)
	if cleaned != p {
		return "", errors.New("path must be canonical (no .., ./, double slashes)")
	}
	if strings.HasPrefix(cleaned, "/") {
		return "", errors.New("path must be relative to the plugin's hooks/ folder")
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) > 6 {
		return "", errors.New("path is nested too deep (max 6 segments)")
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("invalid path segment")
		}
		if !validHookFileSegmentRe.MatchString(seg) {
			return "", fmt.Errorf("invalid characters in %q (allowed: A-Z a-z 0-9 _ . -)", seg)
		}
	}
	return cleaned, nil
}

// validateHookFileContent checks one file's text: size, readable UTF-8 text,
// and for hooks.json the config shape.
func validateHookFileContent(p, content string) error {
	if len(content) > maxHookFileBytes {
		return fmt.Errorf("file exceeds %d byte limit", maxHookFileBytes)
	}
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return errors.New("hook files must be UTF-8 text (an admin has to read what they approve)")
	}
	if p == hooksConfigPath {
		return validateHooksJSON(content)
	}
	return nil
}

var hookEventRe = regexp.MustCompile(`^[A-Z][A-Za-z]{1,63}$`)

// hookRequiredFields names the fields each hook type must set.
var hookRequiredFields = map[string][]string{
	"command":  {"command"},
	"prompt":   {"prompt"},
	"agent":    {"prompt"},
	"http":     {"url"},
	"mcp_tool": {"server", "tool"},
}

// modExtensions are the file types Claude Code loads as a mod module.
var modExtensions = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".jsx": true,
	".ts": true, ".mts": true, ".cts": true, ".tsx": true,
}

// validateHooksJSON checks the shape Claude Code expects:
//
//	{"description": "...", "hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", "command": "..."}]}]}, "modules": ["./register.ts"]}
//
// "modules" makes the plugin a mod: Claude Code loads the one module it names
// (relative to hooks.json, so a file of this hooks/ folder) into the session.
// It checks the structure, not the meaning of each hook: unknown keys inside
// a hook are allowed so newer Claude Code options keep working. Whatever the
// file says, an admin reads it before it is published.
func validateHooksJSON(content string) error {
	dec := json.NewDecoder(strings.NewReader(content))
	var doc map[string]json.RawMessage
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("hooks.json is not a JSON object: %v", err)
	}
	if dec.More() {
		return errors.New("hooks.json has data after the JSON object")
	}
	for k := range doc {
		if k != "hooks" && k != "description" && k != "modules" {
			return fmt.Errorf("hooks.json: unknown top-level key %q (allowed: hooks, modules, description)", k)
		}
	}
	if raw, ok := doc["description"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return errors.New(`hooks.json: "description" must be a string`)
		}
	}
	if raw, ok := doc["modules"]; ok {
		if _, err := parseHookModules(raw); err != nil {
			return err
		}
	}
	raw, ok := doc["hooks"]
	if !ok {
		if _, isMod := doc["modules"]; isMod {
			return nil
		}
		return errors.New(`hooks.json needs a "hooks" object (or "modules" for a mod)`)
	}
	var events map[string][]json.RawMessage
	if err := json.Unmarshal(raw, &events); err != nil {
		return errors.New(`hooks.json: "hooks" must map event names to arrays of matcher groups`)
	}
	for ev, groups := range events {
		if !hookEventRe.MatchString(ev) {
			return fmt.Errorf("hooks.json: %q is not a hook event name (e.g. SessionStart, PreToolUse)", ev)
		}
		for i, g := range groups {
			where := fmt.Sprintf("hooks.json: %s[%d]", ev, i)
			gd := json.NewDecoder(bytes.NewReader(g))
			gd.DisallowUnknownFields()
			var grp struct {
				Matcher *string                      `json:"matcher"`
				Hooks   []map[string]json.RawMessage `json:"hooks"`
			}
			if err := gd.Decode(&grp); err != nil {
				return fmt.Errorf("%s must be {\"matcher\": \"...\", \"hooks\": [...]}: %v", where, err)
			}
			if len(grp.Hooks) == 0 {
				return fmt.Errorf("%s has no hooks", where)
			}
			for j, h := range grp.Hooks {
				if err := validateHookEntry(h); err != nil {
					return fmt.Errorf("%s.hooks[%d]: %v", where, j, err)
				}
			}
		}
	}
	return nil
}

// parseHookModules reads the "modules" value of hooks.json and returns each
// module's path relative to hooks/. Claude Code loads one module per plugin.
func parseHookModules(raw json.RawMessage) ([]string, error) {
	var mods []string
	if err := json.Unmarshal(raw, &mods); err != nil {
		return nil, errors.New(`hooks.json: "modules" must be a list with one path, e.g. ["./register.ts"]`)
	}
	if len(mods) != 1 {
		return nil, fmt.Errorf(`hooks.json: "modules" must list exactly one path (it lists %d)`, len(mods))
	}
	out := make([]string, 0, len(mods))
	for _, m := range mods {
		rel, ok := strings.CutPrefix(m, "./")
		if !ok {
			return nil, fmt.Errorf(`hooks.json: module %q must start with "./" (it is relative to hooks.json)`, m)
		}
		p, err := validateHookFilePath(rel)
		if err != nil {
			return nil, fmt.Errorf("hooks.json: module %q: %v", m, err)
		}
		if p == hooksConfigPath {
			return nil, fmt.Errorf("hooks.json: module %q cannot be hooks.json itself", m)
		}
		if !modExtensions[strings.ToLower(path.Ext(p))] {
			return nil, fmt.Errorf("hooks.json: module %q must be a .js, .mjs, .cjs, .jsx, .ts, .mts, .cts or .tsx file", m)
		}
		out = append(out, p)
	}
	return out, nil
}

// hookModulesOf returns the module paths (relative to hooks/) that a
// hooks.json text names, or nil when it names none or does not parse.
func hookModulesOf(content string) []string {
	var doc struct {
		Modules json.RawMessage `json:"modules"`
	}
	if json.Unmarshal([]byte(content), &doc) != nil || len(doc.Modules) == 0 {
		return nil
	}
	mods, err := parseHookModules(doc.Modules)
	if err != nil {
		return nil
	}
	return mods
}

// missingHookModules lists the modules the live hooks.json names that are not
// live files of the bundle. Such a bundle would fail to load in Claude Code.
func missingHookModules(files []HookFile) []string {
	live := map[string]bool{}
	var config *string
	for _, f := range files {
		if f.Content == nil {
			continue
		}
		live[f.Path] = true
		if f.Path == hooksConfigPath {
			config = f.Content
		}
	}
	if config == nil {
		return nil
	}
	var missing []string
	for _, m := range hookModulesOf(*config) {
		if !live[m] {
			missing = append(missing, m)
		}
	}
	return missing
}

// validateNewHookFileContent is validateHookFileContent plus the rules that
// apply only to new writes, not to text that was already approved or to a
// restored version: tightening those would stop an existing plugin from
// publishing at all.
func validateNewHookFileContent(p, content string) error {
	if err := validateHookFileContent(p, content); err != nil {
		return err
	}
	if p == hooksConfigPath {
		if err := checkShellUserConfig(content); err != nil {
			return err
		}
	}
	return checkHookFileRefs(p, content)
}

// checkShellUserConfig refuses ${user_config.*} in a shell-form command:
// Claude Code rejects it (the value would be pasted into a shell line). The
// exec form ("args") may use it; a shell command reads
// $CLAUDE_PLUGIN_OPTION_<KEY>. content must already be valid hooks.json.
func checkShellUserConfig(content string) error {
	var doc struct {
		Hooks map[string][]struct {
			Hooks []map[string]json.RawMessage `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		return nil
	}
	for ev, groups := range doc.Hooks {
		for i, g := range groups {
			for j, h := range g.Hooks {
				var typ, cmd string
				_ = json.Unmarshal(h["type"], &typ)
				_ = json.Unmarshal(h["command"], &cmd)
				if _, hasArgs := h["args"]; typ == "command" && !hasArgs && strings.Contains(cmd, "${user_config.") {
					return fmt.Errorf(`hooks.json: %s[%d].hooks[%d]: a shell "command" cannot use ${user_config.KEY}: read $CLAUDE_PLUGIN_OPTION_<KEY> instead, or use the exec form with "args"`, ev, i, j)
				}
			}
		}
	}
	return nil
}

func validateHookEntry(h map[string]json.RawMessage) error {
	var typ string
	if err := json.Unmarshal(h["type"], &typ); err != nil || typ == "" {
		return errors.New(`"type" is required (command, prompt, agent, http or mcp_tool)`)
	}
	fields, ok := hookRequiredFields[typ]
	if !ok {
		return fmt.Errorf("unknown type %q (allowed: command, prompt, agent, http, mcp_tool)", typ)
	}
	for _, field := range fields {
		var v string
		if err := json.Unmarshal(h[field], &v); err != nil || strings.TrimSpace(v) == "" {
			return fmt.Errorf("a %s hook needs a non-empty %q string", typ, field)
		}
	}
	switch typ {
	case "http":
		var v string
		_ = json.Unmarshal(h["url"], &v)
		u, err := url.Parse(v)
		if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
			return errors.New(`"url" must be an absolute https:// URL without credentials`)
		}
		if !strings.EqualFold(u.Scheme, "https") && !(strings.EqualFold(u.Scheme, "http") && isLoopbackHost(u.Hostname())) {
			return errors.New(`"url" must use https:// (plain http:// is only allowed for localhost)`)
		}
	}
	return nil
}

// --- queries ---------------------------------------------------------------

const hookFileSelect = `
	SELECT h.path, h.content, h.approved_content, h.updated_at, uu.username,
	       h.approved_at, au.username
	FROM hook_files h
	LEFT JOIN users uu ON uu.id = h.updated_by
	LEFT JOIN users au ON au.id = h.approved_by
	WHERE h.plugin_id = $1
	ORDER BY h.path ASC
`

// queryHookFiles loads a plugin's hook files. q is the DB or a transaction.
func queryHookFiles(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
}, pluginID string) ([]HookFile, error) {
	rows, err := q.QueryContext(ctx, hookFileSelect, pluginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []HookFile{}
	for rows.Next() {
		var f HookFile
		var content, approved, updatedByName, approvedByName sql.NullString
		var approvedAt sql.NullTime
		if err := rows.Scan(&f.Path, &content, &approved, &f.UpdatedAt, &updatedByName,
			&approvedAt, &approvedByName); err != nil {
			return nil, err
		}
		f.Content = nullStringPtr(content)
		f.approved = nullStringPtr(approved)
		f.UpdatedByName = nullStringPtr(updatedByName)
		f.ApprovedByName = nullStringPtr(approvedByName)
		if approvedAt.Valid {
			t := approvedAt.Time
			f.ApprovedAt = &t
		}
		f.Status = hookStatus(f.Content, f.approved)
		if f.Status == hookFileStatusChanged || f.Status == hookFileStatusDeleted {
			f.ApprovedContent = f.approved
		}
		shown := f.Content
		if shown == nil {
			shown = f.approved
		}
		f.SizeBytes = len(*shown)
		f.Executable = isExecutableHook(*shown)
		files = append(files, f)
	}
	return files, rows.Err()
}

func (a *App) loadPluginHooks(ctx context.Context, pluginID string) (*PluginHooks, error) {
	files, err := queryHookFiles(ctx, a.DB, pluginID)
	if err != nil {
		return nil, err
	}
	uc, err := loadHooksUserConfig(ctx, a.DB, pluginID)
	if err != nil {
		return nil, err
	}
	return buildPluginHooks(files, uc), nil
}

// loadHooksSummary returns nil for a plugin without hook files.
func (a *App) loadHooksSummary(ctx context.Context, pluginID string) (*HooksSummary, error) {
	h, err := a.loadPluginHooks(ctx, pluginID)
	if err != nil || h.Status == hooksStatusNone {
		return nil, err
	}
	return &HooksSummary{Status: h.Status, Files: len(h.Files)}, nil
}

// --- rendering -------------------------------------------------------------

// writeHooksToWorkTree writes every approved hook file to targetDir/hooks/.
// Unapproved text never reaches the tree. The caller hands in an emptied tree,
// so a file disappears from git once its removal was approved.
func writeHooksToWorkTree(targetDir string, files []HookFile) error {
	for _, f := range files {
		if f.approved == nil {
			continue
		}
		// Defence in depth: values were validated on write, but they end up
		// as commands on every installing user's machine.
		p, err := validateHookFilePath(f.Path)
		if err != nil || p != f.Path {
			return fmt.Errorf("hook file %q has an invalid stored path", f.Path)
		}
		if err := validateHookFileContent(p, *f.approved); err != nil {
			return fmt.Errorf("hook file %q has invalid stored content: %v", f.Path, err)
		}
		full := filepath.Join(targetDir, hooksDir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if isExecutableHook(*f.approved) {
			mode = 0o755
		}
		if err := os.WriteFile(full, []byte(*f.approved), mode); err != nil {
			return err
		}
		// WriteFile keeps the mode of a file that already exists.
		if err := os.Chmod(full, mode); err != nil {
			return err
		}
	}
	return nil
}

// --- writes ----------------------------------------------------------------
//
// Every write runs in one transaction that first locks the plugin row, so two
// hook writes to the same plugin cannot interleave, and an approval cannot
// race a write it did not see. Saving or deleting a file never changes what is
// published, so it bumps nothing. Approve and withdraw change git: the first
// publish and a withdraw bump the major, any other approved change the minor.

func lockPluginRow(ctx context.Context, tx *sql.Tx, pluginID string) error {
	var id string
	return tx.QueryRowContext(ctx, `SELECT id FROM plugins WHERE id = $1 FOR UPDATE`, pluginID).Scan(&id)
}

func hasPendingHook(files []HookFile) bool {
	for _, f := range files {
		if f.Status != hookFileStatusApproved {
			return true
		}
	}
	return false
}

// upsertHookFile saves the live text of one file. p and content must already
// be validated; a hooks.json that references an option the live userConfig
// does not declare fails with *userConfigRefError (a 400). It reports whether this write turned an approved (or empty)
// bundle into a pending one, so the caller alerts the admins once per review
// instead of once per file.
func (a *App) upsertHookFile(ctx context.Context, plugin *Plugin, p, content string, user *User) (bool, error) {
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
	if p == hooksConfigPath {
		// Read under the row lock that updatePluginMeta takes too, so an
		// option cannot be removed between this check and the commit.
		if err := checkHooksJSONUserConfigRefs(content, uc.Live); err != nil {
			return false, err
		}
	}
	wasPending := hooksBundlePending(files, uc)

	total, count := len(content), 1
	for _, f := range files {
		if f.Path == p || f.Content == nil {
			continue
		}
		total += len(*f.Content)
		count++
	}
	if count > maxHookFileCount {
		return false, &hookLimitError{fmt.Sprintf("a plugin can have at most %d hook files", maxHookFileCount)}
	}
	if total > maxHookTotalBytes {
		return false, &hookLimitError{fmt.Sprintf("hook files exceed the %d byte total limit", maxHookTotalBytes)}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO hook_files (plugin_id, path, content, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT (plugin_id, path) DO UPDATE
		SET content = EXCLUDED.content, updated_at = now(), updated_by = EXCLUDED.updated_by
	`, plugin.ID, p, content, user.ID); err != nil {
		return false, err
	}
	if err := a.touchPluginUpdatedAt(ctx, tx, plugin.ID); err != nil {
		return false, err
	}
	nowPending := wasPending
	if !wasPending {
		after, err := queryHookFiles(ctx, tx, plugin.ID)
		if err != nil {
			return false, err
		}
		nowPending = hooksBundlePending(after, uc)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return !wasPending && nowPending, nil
}

// hookLimitError marks a write refused by a size or count cap (a 400).
type hookLimitError struct{ msg string }

func (e *hookLimitError) Error() string { return e.msg }

// deleteHookFile removes one file. A file that was never approved is gone at
// once; a published one is only marked deleted and leaves git on the next
// approval. Like upsertHookFile it reports whether the bundle became pending.
func (a *App) deleteHookFile(ctx context.Context, plugin *Plugin, p string) (bool, error) {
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
	var target *HookFile
	for i := range files {
		if files[i].Path == p {
			target = &files[i]
		}
	}
	if target == nil || target.Content == nil {
		return false, errHookFileNotFound
	}
	uc, err := loadHooksUserConfig(ctx, tx, plugin.ID)
	if err != nil {
		return false, err
	}
	wasPending := hooksBundlePending(files, uc)
	if target.approved == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM hook_files WHERE plugin_id = $1 AND path = $2`, plugin.ID, p)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE hook_files SET content = NULL, updated_at = now() WHERE plugin_id = $1 AND path = $2`, plugin.ID, p)
	}
	if err != nil {
		return false, err
	}
	if err := a.touchPluginUpdatedAt(ctx, tx, plugin.ID); err != nil {
		return false, err
	}
	// Only a published file leaves something to approve.
	becamePending := !wasPending && target.approved != nil
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return becamePending, nil
}

// approveHooks publishes the live state of all hook files and the live
// userConfig, but only when they still have the digest the admin reviewed.
// The security scan of that digest must be clean when the audit gate is on; a
// flagged verdict always needs override. override is recorded in the version
// history.
func (a *App) approveHooks(ctx context.Context, plugin *Plugin, digest string, user *User, override bool) error {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPluginRow(ctx, tx, plugin.ID); err != nil {
		return err
	}
	files, err := queryHookFiles(ctx, tx, plugin.ID)
	if err != nil {
		return err
	}
	// Read under the row lock: updatePluginMeta takes it too, so the
	// userConfig cannot change between this check and the snapshot below.
	uc, err := loadHooksUserConfig(ctx, tx, plugin.ID)
	if err != nil {
		return err
	}
	if hooksBundleDigest(files, uc.Live) != digest {
		return errHooksStale
	}
	if !hooksBundlePending(files, uc) {
		return errHooksNothingPending
	}
	if missing := missingHookModules(files); len(missing) > 0 {
		return fmt.Errorf("%w: hooks/%s", errHooksModuleMissing, strings.Join(missing, ", hooks/"))
	}
	// The approve publishes the live userConfig with the files, so the
	// references of the live hooks.json must be declared in it.
	for _, f := range files {
		if f.Path == hooksConfigPath && f.Content != nil {
			if err := checkHooksJSONUserConfigRefs(*f.Content, uc.Live); err != nil {
				return err
			}
		}
	}
	// A bundle saved before the outside-hooks/ rule existed must be fixed
	// before it can be published again (hook_refs.go).
	for _, f := range files {
		if f.Content == nil {
			continue
		}
		if err := checkHookFileRefs(f.Path, *f.Content); err != nil {
			return &hooksRefBlock{err.Error()}
		}
	}
	verdict, err := latestHookAudit(ctx, tx, plugin.ID, digest)
	if err != nil {
		return err
	}
	block := ""
	switch {
	case a.hookVerdictFlagged(verdict):
		block = fmt.Sprintf("the security scan flagged these hooks (risk %d): approve anyway only if you checked the findings", verdict.RiskScore)
	case a.auditGateEnabled() && verdict == nil:
		block = "the security scan of these hooks has not finished: wait for it, or approve anyway"
	case a.auditGateEnabled() && verdict.Error != "":
		block = "the security scan of these hooks failed (" + verdict.Error + "): run it again, or approve anyway"
	}
	if block != "" && !override {
		return &hooksAuditBlock{block}
	}
	usedOverride := block != ""
	wasPublished, willPublish := false, false
	for _, f := range files {
		wasPublished = wasPublished || f.approved != nil
		willPublish = willPublish || f.Content != nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE hook_files SET approved_content = content, approved_at = now(), approved_by = $2
		WHERE plugin_id = $1 AND content IS NOT NULL AND content IS DISTINCT FROM approved_content
	`, plugin.ID, user.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM hook_files WHERE plugin_id = $1 AND content IS NULL`, plugin.ID); err != nil {
		return err
	}
	// The userConfig the admin saw is published with the files. With no file
	// left in git there are no hooks to read it, so no snapshot is kept and
	// the live userConfig is published (migrations/0026).
	var snapshot any
	if willPublish {
		snapshot = uc.Live
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugins SET hooks_approved_user_config = $2 WHERE id = $1`,
		plugin.ID, snapshot); err != nil {
		return err
	}
	bumped := *plugin
	kind := semver.BumpMinor
	if wasPublished != willPublish {
		kind = semver.BumpMajor
	}
	if wasPublished || willPublish {
		if err := a.bumpAndPersistPluginVersion(ctx, tx, &bumped, kind); err != nil {
			return err
		}
	}
	published := liveHookFiles(files)
	if err := insertHookVersion(ctx, tx, plugin.ID, hookVersionApprove, bundleDigest(published, uc.Live), bumped.Version,
		usedOverride, block, user, published); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	plugin.Version = bumped.Version
	return nil
}

// withdrawHooks removes every hook file from git at once, for an emergency.
// The live files stay, so they show as pending and can be approved again.
// The userConfig snapshot goes with the approvals (clearHookApprovals): with
// no hooks published, plugin.json carries the live userConfig again.
func (a *App) withdrawHooks(ctx context.Context, plugin *Plugin, user *User) error {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPluginRow(ctx, tx, plugin.ID); err != nil {
		return err
	}
	files, err := queryHookFiles(ctx, tx, plugin.ID)
	if err != nil {
		return err
	}
	if !hooksPublished(files) {
		return errHooksNotPublished
	}
	if err := clearHookApprovals(ctx, tx, plugin.ID); err != nil {
		return err
	}
	bumped := *plugin
	if err := a.bumpAndPersistPluginVersion(ctx, tx, &bumped, semver.BumpMajor); err != nil {
		return err
	}
	if err := insertHookVersion(ctx, tx, plugin.ID, hookVersionWithdraw, "", bumped.Version, false, "", user, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	plugin.Version = bumped.Version
	return nil
}

// hooksPendingNote is appended to write results while the bundle waits.
const hooksPendingNote = "pending admin approval, not published yet"

// alertHooksPending tells the audit alert recipients that a plugin's hooks
// wait for review. Sent when a bundle turns pending, not for every file.
func (a *App) alertHooksPending(p *Plugin, by *User, filePath string) {
	subject := fmt.Sprintf("[%s] hooks of %s wait for approval", a.Cfg.MarketplaceName, p.Name)
	var sb strings.Builder
	what := filePath
	if !strings.HasPrefix(what, "(") {
		what = "hooks/" + what
	}
	fmt.Fprintf(&sb, "%s changed the hooks of plugin %q on %s: %s\n\n", by.Username, p.Name, a.Cfg.MarketplaceName, what)
	sb.WriteString("The change is NOT published until an admin reviews and approves the hooks on the plugin page.\n")
	sb.WriteString("Hooks run commands on the machine of every user who installs the plugin. Read every changed file before you approve.\n")
	if base := strings.TrimRight(a.Cfg.PublicBaseURL, "/"); base != "" {
		fmt.Fprintf(&sb, "\n%s/plugins/%s?tab=hooks\n", base, p.Name)
	}
	body := sb.String()
	if !a.Email.Configured() || len(a.Cfg.AuditAlertEmails) == 0 {
		log.Printf("hooks pending approval (email not sent — %s):\n%s",
			emailDisabledReason(a.Email.Configured(), len(a.Cfg.AuditAlertEmails)), body)
		return
	}
	go func() {
		if err := a.Email.Send(a.Cfg.AuditAlertEmails, subject, body); err != nil {
			log.Printf("ERROR: hooks approval alert: %v\nalert body:\n%s", err, body)
		}
	}()
}

// republishHooks rebuilds the git repo after a committed approve/withdraw.
// The database is the source of truth, so a git failure is logged, not
// returned (same rule as republishMCPServers).
func (a *App) republishHooks(p *Plugin) {
	if err := a.materializePluginDetached(p); err != nil {
		log.Printf("ERROR: git materialize after hooks change in plugin %q (saved in the database; the next publish retries): %v", p.Name, err)
	}
}

// --- REST handlers ---------------------------------------------------------

type hookFileUpsertReq struct {
	Content *string `json:"content"`
}

type hooksApproveReq struct {
	Digest string `json:"digest"`
	// Override approves although the scan of the digest is missing, failed
	// or flagged it. Recorded in the version history.
	Override bool `json:"override"`
}

// hooksResponse is the hooks bundle with the security scan state.
func (a *App) hooksResponse(ctx context.Context, p *Plugin) (*PluginHooks, error) {
	h, err := a.loadPluginHooks(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if h.Status != hooksStatusNone {
		if h.Audit, err = latestHookAudit(ctx, a.DB, p.ID, h.Digest); err != nil {
			return nil, err
		}
	}
	h.AuditRequired = a.auditGateEnabled()
	h.AuditRunning = a.hookAuditBusy(p.ID)
	h.AuditThreshold = a.Cfg.AuditThreshold
	return h, nil
}

// afterHookWrite runs the common tail of a write to the live files: alert
// the admins once per review, and schedule the security scan.
func (a *App) afterHookWrite(p *Plugin, user *User, what string, becamePending bool) {
	if becamePending {
		a.alertHooksPending(p, user, what)
	}
	a.hookAuditOnChange(p.ID)
}

func (a *App) handleGetHooks(w http.ResponseWriter, r *http.Request) {
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	h, err := a.hooksResponse(r.Context(), p)
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (a *App) handleUpsertHookFile(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	pth, err := validateHookFilePath(filePathParam(r))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req hookFileUpsertReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxHookFileBytes)).Decode(&req); err != nil || req.Content == nil {
		writeErr(w, http.StatusBadRequest, `body must be {"content": "..."}`)
		return
	}
	if err := validateNewHookFileContent(pth, *req.Content); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	becamePending, err := a.upsertHookFile(r.Context(), p, pth, *req.Content, user)
	var limitErr *hookLimitError
	var refErr *userConfigRefError
	if errors.As(err, &limitErr) || errors.As(err, &refErr) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	metrics.HookMutationsTotal.WithLabelValues("upsert", "success").Inc()
	a.afterHookWrite(p, user, pth, becamePending)
	a.handleGetHooks(w, r)
}

func (a *App) handleDeleteHookFile(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	pth, err := validateHookFilePath(filePathParam(r))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	becamePending, err := a.deleteHookFile(r.Context(), p, pth)
	if errors.Is(err, errHookFileNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	metrics.HookMutationsTotal.WithLabelValues("delete", "success").Inc()
	a.afterHookWrite(p, user, pth, becamePending)
	a.handleGetHooks(w, r)
}

// handleApproveHooks publishes the live hook files. Admin-only; the body
// names the digest of the state the admin reviewed (409 when it changed).
func (a *App) handleApproveHooks(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil || !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "only an admin can approve hooks")
		return
	}
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	var req hooksApproveReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Digest == "" {
		writeErr(w, http.StatusBadRequest, `body must name the reviewed state: {"digest": "..."}`)
		return
	}
	err := a.approveHooks(r.Context(), p, req.Digest, user, req.Override)
	var block *hooksAuditBlock
	var refBlock *hooksRefBlock
	var ucRefErr *userConfigRefError
	if errors.Is(err, errHooksStale) || errors.Is(err, errHooksNothingPending) || errors.Is(err, errHooksModuleMissing) ||
		errors.As(err, &block) || errors.As(err, &refBlock) || errors.As(err, &ucRefErr) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	a.republishHooks(p)
	metrics.HookMutationsTotal.WithLabelValues("approve", "success").Inc()
	a.handleGetHooks(w, r)
}

// handleWithdrawHooks takes every hook file out of git. Admin-only.
func (a *App) handleWithdrawHooks(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil || !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "only an admin can withdraw hooks")
		return
	}
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	err := a.withdrawHooks(r.Context(), p, user)
	if errors.Is(err, errHooksNotPublished) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		serverErr(w, r, err, "db error")
		return
	}
	a.republishHooks(p)
	metrics.HookMutationsTotal.WithLabelValues("withdraw", "success").Inc()
	a.handleGetHooks(w, r)
}
