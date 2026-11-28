package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
	"marketplace/internal/skillvalidation"
)

// Security scan of plugin hooks. The audit model reads all hook files of a
// plugin as one bundle, in full: a payload hidden past a cut-off is exactly
// what a scan of hooks must not miss, so a bundle too large to read whole
// fails the scan instead of passing it. A verdict belongs to the digest of
// the state it read (see migrations/0023).
//
//   - After a change (with AUDIT_ON_CHANGE) the live state is scanned, so the
//     admin sees the verdict in the review. With that gate on, approve needs a
//     clean verdict for the reviewed digest; otherwise the admin must override.
//   - The scheduled sweep scans the published state of every plugin. A
//     flagged state is withdrawn from git, unless an admin approved that exact
//     state with an override.

const (
	auditKindHooks = "hooks"

	hookAuditScopePending   = "pending"
	hookAuditScopePublished = "published"

	// maxHookAuditBytes is the most text one hooks scan sends. Above it the
	// scan fails (fail closed) rather than reading part of the bundle.
	maxHookAuditBytes = 400 * 1024

	defaultHookAuditDelay = 20 * time.Second
)

// hookAuditFile is one file as the scan reads it.
type hookAuditFile struct {
	Path    string
	Content string
}

// liveHookFiles returns the live state (deleted files left out).
func liveHookFiles(files []HookFile) []hookAuditFile {
	var out []hookAuditFile
	for _, f := range files {
		if f.Content != nil {
			out = append(out, hookAuditFile{Path: f.Path, Content: *f.Content})
		}
	}
	return out
}

// publishedHookFiles returns the state git holds now.
func publishedHookFiles(files []HookFile) []hookAuditFile {
	var out []hookAuditFile
	for _, f := range files {
		if f.approved != nil {
			out = append(out, hookAuditFile{Path: f.Path, Content: *f.approved})
		}
	}
	return out
}

// bundleDigest is hooksBundleDigest of a plain file list (no deleted
// entries) and the userConfig published with it.
func bundleDigest(files []hookAuditFile, userConfig string) string {
	return hooksBundleDigest(hookFilesOf(files), userConfig)
}

func hookFilesOf(files []hookAuditFile) []HookFile {
	hf := make([]HookFile, len(files))
	for i := range files {
		c := files[i].Content
		hf[i] = HookFile{Path: files[i].Path, Content: &c}
	}
	return hf
}

// buildHooksAuditPromptMessage lists the plugin's userConfig (the values
// hooks and mod modules receive), then hooks.json, then every script, each in
// full. It returns an error when the bundle is too large to send.
func buildHooksAuditPromptMessage(pluginName string, files []hookAuditFile, userConfig string) (string, error) {
	sorted := append([]hookAuditFile(nil), files...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if (sorted[i].Path == hooksConfigPath) != (sorted[j].Path == hooksConfigPath) {
			return sorted[i].Path == hooksConfigPath
		}
		return sorted[i].Path < sorted[j].Path
	})
	total := len(userConfig)
	for _, f := range sorted {
		total += len(f.Content)
	}
	if total > maxHookAuditBytes {
		return "", fmt.Errorf("hook files too large to scan in full (%d bytes, limit %d)", total, maxHookAuditBytes)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Plugin: %s\n", pluginName)
	fmt.Fprintf(&sb, "\nPlugin settings (plugin.json userConfig, published together with these hooks; hooks get each value as $CLAUDE_PLUGIN_OPTION_<KEY> or ${user_config.KEY} in exec-form args, a mod module as its options; a default is the value when the user sets none):\n```\n%s\n```\n\n", userConfig)
	sb.WriteString("Hook files (paths relative to the plugin root; ${CLAUDE_PLUGIN_ROOT} is the plugin root):\n")
	if len(sorted) == 0 || sorted[0].Path != hooksConfigPath {
		sb.WriteString("\n(no hooks/hooks.json: no hook is configured)\n")
	}
	for _, f := range sorted {
		fmt.Fprintf(&sb, "\n# hooks/%s (%d bytes)\n```\n%s\n```\n", f.Path, len(f.Content), f.Content)
	}
	return sb.String(), nil
}

// auditHookBundle asks the model for a verdict on files. Any failure is in
// the result's Error, never a clean score.
func (a *App) auditHookBundle(ctx context.Context, pluginID, pluginName string, files []hookAuditFile, userConfig string) AuditResult {
	res := AuditResult{
		Kind:       auditKindHooks,
		PluginID:   pluginID,
		PluginName: pluginName,
		Model:      a.Cfg.AnthropicModel,
		RiskLevel:  "low",
		Categories: []string{},
		Findings:   []skillvalidation.AuditFinding{},
		Digest:     bundleDigest(files, userConfig),
	}
	msg, err := buildHooksAuditPromptMessage(pluginName, files, userConfig)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	callCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	raw, err := a.callClaude(callCtx, skillvalidation.HooksSecurityAuditSystemPrompt, msg, auditMaxTokens)
	if err != nil {
		metrics.SkillAuditTotal.WithLabelValues("error").Inc()
		res.Error = err.Error()
		return res
	}
	report, err := skillvalidation.ParseAudit(raw)
	if err != nil {
		metrics.SkillAuditTotal.WithLabelValues("error").Inc()
		logClaudeParseFailure("hooks-audit", raw, err)
		res.Error = "could not parse audit response: " + err.Error()
		return res
	}
	metrics.SkillAuditTotal.WithLabelValues("success").Inc()
	res.RiskScore = report.RiskScore
	res.RiskLevel = report.RiskLevel
	res.Categories = report.Categories
	res.Summary = report.Summary
	res.Findings = report.Findings
	return res
}

func (a *App) hookVerdictFlagged(r *AuditResult) bool {
	return r != nil && r.Error == "" && r.RiskScore >= a.Cfg.AuditThreshold
}

func (a *App) storeHookAuditResult(ctx context.Context, digest, scope string, res AuditResult) error {
	cats, err := json.Marshal(res.Categories)
	if err != nil {
		return err
	}
	finds, err := json.Marshal(res.Findings)
	if err != nil {
		return err
	}
	_, err = a.DB.ExecContext(ctx, `
		INSERT INTO hook_audit_results
			(plugin_id, digest, scope, model, risk_score, risk_level, categories, summary, findings, error, alerted)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, res.PluginID, digest, scope, res.Model, res.RiskScore, res.RiskLevel, string(cats), res.Summary,
		string(finds), res.Error, a.hookVerdictFlagged(&res))
	return err
}

const hookAuditSelect = `
	SELECT r.plugin_id, p.name, r.digest, r.scope, r.audited_at, r.model,
	       r.risk_score, r.risk_level, r.categories, r.summary, r.findings, r.error
	FROM hook_audit_results r
	JOIN plugins p ON p.id = r.plugin_id
`

func scanHookAudit(scan func(dest ...any) error) (AuditResult, error) {
	r := AuditResult{Kind: auditKindHooks}
	var cats, finds []byte
	err := scan(&r.PluginID, &r.PluginName, &r.Digest, &r.Scope, &r.AuditedAt, &r.Model,
		&r.RiskScore, &r.RiskLevel, &cats, &r.Summary, &finds, &r.Error)
	decodeAuditJSON(&r, cats, finds)
	return r, err
}

// latestHookAudit returns the newest verdict for exactly this digest, or nil.
// q is the DB or a transaction.
func latestHookAudit(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}, pluginID, digest string) (*AuditResult, error) {
	r, err := scanHookAudit(q.QueryRowContext(ctx, hookAuditSelect+`
		WHERE r.plugin_id = $1 AND r.digest = $2 ORDER BY r.audited_at DESC LIMIT 1`, pluginID, digest).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// latestHookAuditResults is the newest verdict per plugin, for the audit page.
func (a *App) latestHookAuditResults(ctx context.Context) ([]AuditResult, error) {
	rows, err := a.DB.QueryContext(ctx, `
		SELECT DISTINCT ON (r.plugin_id) r.plugin_id, p.name, r.digest, r.scope, r.audited_at, r.model,
		       r.risk_score, r.risk_level, r.categories, r.summary, r.findings, r.error
		FROM hook_audit_results r
		JOIN plugins p ON p.id = r.plugin_id
		WHERE p.deleted_at IS NULL AND EXISTS (SELECT 1 FROM hook_files h WHERE h.plugin_id = r.plugin_id)
		ORDER BY r.plugin_id, r.audited_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditResult{}
	for rows.Next() {
		r, err := scanHookAudit(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- scheduling ------------------------------------------------------------

func (a *App) hookAuditWait() time.Duration {
	if a.hookAuditDelay > 0 {
		return a.hookAuditDelay
	}
	return defaultHookAuditDelay
}

// hookAuditOnChange schedules a scan of a plugin's live hooks after a write.
// No-op unless on-change auditing is on.
func (a *App) hookAuditOnChange(pluginID string) {
	if !a.auditOnChangeEnabled() {
		return
	}
	a.scheduleHookAudit(pluginID, a.hookAuditWait())
}

// scheduleHookAudit runs one scan of the plugin's live hooks after delay. A
// scan that is still waiting is pushed back instead of adding a second one,
// so an import of many files gets one scan of the final state.
func (a *App) scheduleHookAudit(pluginID string, delay time.Duration) {
	a.hookAuditMu.Lock()
	defer a.hookAuditMu.Unlock()
	if a.hookAuditTimers == nil {
		a.hookAuditTimers = map[string]*time.Timer{}
	}
	if t, ok := a.hookAuditTimers[pluginID]; ok && t.Stop() {
		// The waiting scan will not run: release its slot.
		a.onChangeAudits.Done()
	}
	a.hookAuditRunning.Store(pluginID, true)
	a.onChangeAudits.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		defer a.onChangeAudits.Done()
		a.hookAuditMu.Lock()
		if a.hookAuditTimers[pluginID] == timer {
			delete(a.hookAuditTimers, pluginID)
		}
		a.hookAuditMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		a.runLiveHookAudit(ctx, pluginID)
		a.hookAuditMu.Lock()
		if _, waiting := a.hookAuditTimers[pluginID]; !waiting {
			a.hookAuditRunning.Delete(pluginID)
		}
		a.hookAuditMu.Unlock()
	})
	a.hookAuditTimers[pluginID] = timer
}

func (a *App) hookAuditBusy(pluginID string) bool {
	_, ok := a.hookAuditRunning.Load(pluginID)
	return ok
}

func (a *App) loadActivePluginByID(ctx context.Context, id string) (*Plugin, error) {
	ps, err := a.queryPlugins(ctx, `WHERE p.deleted_at IS NULL AND p.id = $1`, id)
	if err != nil {
		return nil, err
	}
	if len(ps) == 0 {
		return nil, sql.ErrNoRows
	}
	return &ps[0], nil
}

// runLiveHookAudit scans the live hook files and stores the verdict for
// their digest. A flagged verdict alerts the admins; the files are not
// published anyway until an admin approves.
func (a *App) runLiveHookAudit(ctx context.Context, pluginID string) {
	p, err := a.loadActivePluginByID(ctx, pluginID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("ERROR: hooks audit: load plugin %s: %v", pluginID, err)
		}
		return
	}
	files, err := queryHookFiles(ctx, a.DB, p.ID)
	if err != nil {
		log.Printf("ERROR: hooks audit: load hook files of %q: %v", p.Name, err)
		return
	}
	live := liveHookFiles(files)
	if len(live) == 0 {
		return
	}
	uc, err := loadHooksUserConfig(ctx, a.DB, p.ID)
	if err != nil {
		log.Printf("ERROR: hooks audit: load userConfig of %q: %v", p.Name, err)
		return
	}
	scope := hookAuditScopePending
	if !hooksBundlePending(files, uc) {
		scope = hookAuditScopePublished
	}
	res := a.auditHookBundle(ctx, p.ID, p.Name, live, uc.Live)
	res.Scope = scope
	// The verdict belongs to the state the approve call names: the live
	// digest, which also counts deleted files and the live userConfig.
	digest := hooksBundleDigest(files, uc.Live)
	res.Digest = digest
	if err := a.storeHookAuditResult(ctx, digest, scope, res); err != nil {
		log.Printf("ERROR: hooks audit: store result for %q: %v", p.Name, err)
	}
	metrics.SkillAuditRunsTotal.WithLabelValues("on-change").Inc()
	switch {
	case res.Error != "":
		log.Printf("hooks audit (on-change): scan of %q failed: %s", p.Name, res.Error)
	case a.hookVerdictFlagged(&res):
		log.Printf("hooks audit (on-change): %q flagged (risk %d)", p.Name, res.RiskScore)
		a.sendAuditAlert([]AuditResult{res})
	}
}

// auditPublishedHooks is the hooks part of the scheduled sweep. It returns
// the flagged verdicts for the sweep's alert.
func (a *App) auditPublishedHooks(ctx context.Context, trigger string) []AuditResult {
	plugins, err := a.queryPlugins(ctx, `WHERE p.deleted_at IS NULL AND EXISTS (
		SELECT 1 FROM hook_files h WHERE h.plugin_id = p.id AND h.approved_content IS NOT NULL)`)
	if err != nil {
		log.Printf("ERROR: hooks audit (%s): load plugins: %v", trigger, err)
		return nil
	}
	var flagged []AuditResult
	for i := range plugins {
		if ctx.Err() != nil {
			return flagged
		}
		p := &plugins[i]
		files, err := queryHookFiles(ctx, a.DB, p.ID)
		if err != nil {
			log.Printf("ERROR: hooks audit (%s): load hook files of %q: %v", trigger, p.Name, err)
			continue
		}
		published := publishedHookFiles(files)
		if len(published) == 0 {
			continue
		}
		uc, err := loadHooksUserConfig(ctx, a.DB, p.ID)
		if err != nil {
			log.Printf("ERROR: hooks audit (%s): load userConfig of %q: %v", trigger, p.Name, err)
			continue
		}
		// The published state: the approved files with the userConfig
		// plugin.json carries next to them.
		pubUC := uc.published(files)
		digest := bundleDigest(published, pubUC)
		res := a.auditHookBundle(ctx, p.ID, p.Name, published, pubUC)
		res.Scope = hookAuditScopePublished
		if err := a.storeHookAuditResult(ctx, digest, hookAuditScopePublished, res); err != nil {
			log.Printf("ERROR: hooks audit (%s): store result for %q: %v", trigger, p.Name, err)
		}
		if res.Error == "" {
			metrics.SkillAuditRiskScore.WithLabelValues(p.Name, "hooks", res.RiskLevel).Set(float64(res.RiskScore))
		}
		if !a.hookVerdictFlagged(&res) {
			continue
		}
		flagged = append(flagged, res)
		reason := res.Summary
		if reason == "" {
			reason = fmt.Sprintf("risk score %d (%s)", res.RiskScore, res.RiskLevel)
		}
		withdrawn, err := a.autoWithdrawHooks(ctx, p, digest, "withdrawn by the security audit: "+reason)
		if err != nil {
			log.Printf("ERROR: hooks audit (%s): auto-withdraw %q: %v", trigger, p.Name, err)
			continue
		}
		if withdrawn {
			log.Printf("hooks audit (%s): withdrew the hooks of %q (risk %d)", trigger, p.Name, res.RiskScore)
			a.republishHooks(p)
		}
	}
	return flagged
}

// autoWithdrawHooks takes the hooks out of git after a flagged sweep verdict,
// but only while git still holds exactly the scanned digest, and not when an
// admin approved that state with an override.
func (a *App) autoWithdrawHooks(ctx context.Context, plugin *Plugin, digest, note string) (bool, error) {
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
	published := publishedHookFiles(files)
	if bundleDigest(published, uc.published(files)) != digest {
		return false, nil // git changed since the scan; the next sweep decides
	}
	// Versions approved before the userConfig was part of the digest name
	// the files alone. The newest approve of either digest decides, so an
	// override recorded then still holds, and a later approve without
	// override of the same files is not shadowed by it.
	legacy := hooksDigest(hookFilesOf(published))
	var override bool
	err = tx.QueryRowContext(ctx, `
		SELECT audit_override FROM hook_versions
		WHERE plugin_id = $1 AND action = 'approve' AND digest IN ($2, $3)
		ORDER BY seq DESC LIMIT 1`, plugin.ID, digest, legacy).Scan(&override)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if override {
		return false, nil
	}
	if err := clearHookApprovals(ctx, tx, plugin.ID); err != nil {
		return false, err
	}
	bumped := *plugin
	if err := a.bumpAndPersistPluginVersion(ctx, tx, &bumped, semver.BumpMajor); err != nil {
		return false, err
	}
	if err := insertHookVersion(ctx, tx, plugin.ID, hookVersionAutoWithdraw, "", bumped.Version, false, note, nil, nil); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	plugin.Version = bumped.Version
	return true, nil
}

// handleRunHookAudit starts a scan of the live hooks now. Admin-only; works
// without AUDIT_ON_CHANGE, but needs the model.
func (a *App) handleRunHookAudit(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil || !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "only an admin can start a hooks scan")
		return
	}
	if strings.TrimSpace(a.Cfg.AnthropicAPIKey) == "" {
		writeErr(w, http.StatusBadRequest, "Claude API not configured (set ANTHROPIC_API_KEY)")
		return
	}
	p := a.loadActivePluginOrRespond(w, r)
	if p == nil {
		return
	}
	a.scheduleHookAudit(p.ID, time.Millisecond)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}
