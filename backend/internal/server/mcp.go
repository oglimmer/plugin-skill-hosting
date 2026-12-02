package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

// userFromCtx pulls the *User stashed by tokenGateMiddleware. Tool handlers
// run with the http request context, so the value is reachable here.
func userFromCtx(ctx context.Context) *User {
	v, _ := ctx.Value(ctxUserKey).(*User)
	return v
}

func (a *App) mcpHandler() http.Handler {
	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "plugin-skill-hosting",
			Title:   "Plugin & Skill Hosting",
			Version: "0.1.0",
		},
		nil,
	)
	a.registerMCPTools(server)
	// Stateless: no session map kept across requests. All tools here are
	// stateless reads/writes against Postgres, so there is nothing worth
	// preserving per session — and stateful mode would otherwise return 404
	// "session not found" to every client whose session ID predates the last
	// backend restart, forcing them to manually reconnect after each deploy.
	return mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
}

// --- output shapes ---------------------------------------------------------

type mcpPluginSummary struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Version     string    `json:"version"`
	OwnerName   string    `json:"ownerName"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type mcpListPluginsOut struct {
	Plugins []mcpPluginSummary `json:"plugins"`
}

type mcpSkillSummary struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
	// PendingCheck marks a skill whose change waits for the security check
	// and that the caller may not read yet; its description is left out.
	PendingCheck bool `json:"pendingCheck,omitempty" jsonschema:"true when the skill has a change waiting for the security check; its description is withheld until it is published"`
}

type mcpPluginDetail struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	OwnerName   string   `json:"ownerName"`
	DisplayName string   `json:"displayName,omitempty"`
	AuthorName  string   `json:"authorName,omitempty"`
	AuthorEmail string   `json:"authorEmail,omitempty"`
	AuthorURL   string   `json:"authorUrl,omitempty"`
	License     string   `json:"license"`
	Homepage    string   `json:"homepage"`
	Keywords    []string `json:"keywords"`
	Types       string   `json:"types,omitempty" jsonschema:"the mod's type declarations file (plugin.json types)"`
	UserConfig  string   `json:"userConfig,omitempty" jsonschema:"the plugin's userConfig (the settings Claude Code asks for when the plugin is enabled) as JSON text, options in the order Claude Code asks; the same format update_plugin takes"`
	// UserConfigPendingHooksReview: userConfig above is the saved value, but
	// plugin.json still carries the one approved with the hooks.
	UserConfigPendingHooksReview bool              `json:"userConfigPendingHooksReview" jsonschema:"true when userConfig was changed on a plugin with published hooks: plugin.json keeps the approved userConfig until an admin approves the hooks again"`
	Skills                       []mcpSkillSummary `json:"skills"`
	Agents                       []mcpAgentSummary `json:"agents"`
	MCPServers                   []mcpServerDetail `json:"mcpServers"`
	Hooks                        *HooksSummary     `json:"hooks,omitempty" jsonschema:"set when the plugin ships hook files; see get_hooks"`
}

type mcpSkillFileBrief struct {
	Path      string `json:"path"`
	IsBinary  bool   `json:"isBinary"`
	SizeBytes int    `json:"sizeBytes"`
}

type mcpSkillDetail struct {
	Plugin      string              `json:"plugin"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Body        string              `json:"body"`
	Files       []mcpSkillFileBrief `json:"files"`
	// FileConflicts names files that are not published because another file
	// of the skill needs their path to be a folder (Skill.FileConflicts).
	FileConflicts []string `json:"fileConflicts,omitempty"`
}

type mcpListSkillFilesOut struct {
	Plugin string              `json:"plugin"`
	Skill  string              `json:"skill"`
	Files  []mcpSkillFileBrief `json:"files"`
}

type mcpSkillFileOut struct {
	Path      string `json:"path"`
	IsBinary  bool   `json:"isBinary"`
	SizeBytes int    `json:"sizeBytes"`
	Content   string `json:"content"`
}

type mcpStatusOut struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Version string `json:"version,omitempty"`
}

// --- input shapes ----------------------------------------------------------

type mcpEmptyIn struct{}

type mcpPluginRefIn struct {
	Plugin string `json:"plugin" jsonschema:"the plugin name (slug)"`
}

type mcpSkillRefIn struct {
	Plugin string `json:"plugin" jsonschema:"the plugin name (slug)"`
	Skill  string `json:"skill" jsonschema:"the skill name (slug) within the plugin"`
}

type mcpCreateSkillIn struct {
	Plugin      string `json:"plugin" jsonschema:"the plugin to add the skill to"`
	Name        string `json:"name" jsonschema:"skill slug (3-64 chars, lowercase, [a-z0-9-])"`
	Description string `json:"description" jsonschema:"one-line summary used to decide when to apply this skill"`
	Body        string `json:"body" jsonschema:"SKILL.md body markdown (no YAML frontmatter)"`
}

type mcpUpdateSkillIn struct {
	Plugin      string `json:"plugin"`
	Skill       string `json:"skill"`
	Description string `json:"description" jsonschema:"new one-line summary"`
	Body        string `json:"body" jsonschema:"new SKILL.md body markdown"`
}

type mcpSkillFileRefIn struct {
	Plugin string `json:"plugin"`
	Skill  string `json:"skill"`
	Path   string `json:"path" jsonschema:"file path: a bare filename at the skill root (e.g. config.json), or under a folder (e.g. scripts/, references/, assets/, or any custom folder name). SKILL.md is reserved."`
}

type mcpTextEdit struct {
	OldText string `json:"oldText" jsonschema:"exact text to replace; must occur exactly once in the file"`
	NewText string `json:"newText" jsonschema:"replacement text; empty deletes oldText"`
}

type mcpPatchSkillFileIn struct {
	Plugin string        `json:"plugin"`
	Skill  string        `json:"skill"`
	Path   string        `json:"path" jsonschema:"path of an existing text file in the skill"`
	Edits  []mcpTextEdit `json:"edits" jsonschema:"replacements, applied in order"`
}

type mcpUpsertSkillFileIn struct {
	Plugin   string `json:"plugin"`
	Skill    string `json:"skill"`
	Path     string `json:"path" jsonschema:"file path: a bare filename at the skill root (e.g. config.json), or under a folder (e.g. scripts/, references/, assets/, or any custom folder name). SKILL.md is reserved."`
	Content  string `json:"content" jsonschema:"raw UTF-8 text, or base64 bytes when isBinary is true"`
	IsBinary bool   `json:"isBinary,omitempty" jsonschema:"set true to send base64-encoded binary content"`
}

// --- helpers ---------------------------------------------------------------

func toolText(text string) []mcp.Content {
	return []mcp.Content{&mcp.TextContent{Text: text}}
}

func okResult[T any](text string, out T) (*mcp.CallToolResult, T, error) {
	// `out` is returned as StructuredContent by the SDK, but many MCP clients
	// surface only the text Content blocks to the model and ignore the
	// structured payload. The SDK embeds the JSON into a text block on its own
	// only when Content is left nil (see server.go); because we always set a
	// human-readable summary here, that fallback never fires and such clients
	// would see just the summary line (e.g. "5 plugin(s)") with none of the
	// data. So render both: the summary, then the indented JSON beneath it.
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return &mcp.CallToolResult{Content: toolText(text)}, out, nil
	}
	return &mcp.CallToolResult{Content: toolText(text + "\n\n" + string(body))}, out, nil
}

// instrumentMCP wraps a tool handler so each call records a count + duration
// labelled by tool name. Result label is success when the handler returns
// nil error, otherwise error.
func instrumentMCP[In any, Out any](
	name string,
	h func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error),
) func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		res, out, err := h(ctx, req, in)
		metrics.MCPToolCallDuration.WithLabelValues(name).Observe(time.Since(start).Seconds())
		metrics.MCPToolCallsTotal.WithLabelValues(name, metrics.ResultLabel(err)).Inc()
		return res, out, err
	}
}

// resolvePlugin loads an active plugin by name, normalising "not found" to a
// stable error string the LLM can act on.
func (a *App) resolvePlugin(ctx context.Context, name string) (*Plugin, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return nil, errors.New("plugin is required")
	}
	p, err := a.loadPluginByName(ctx, name)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("plugin %q not found", name)
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (a *App) resolveSkill(ctx context.Context, pluginID, name string) (*Skill, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return nil, errors.New("skill is required")
	}
	s, err := a.loadActiveSkill(ctx, pluginID, name)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("skill %q not found", name)
	}
	if err != nil {
		return nil, err
	}
	// A locked skill is withdrawn from MCP entirely — to every read and write
	// tool that routes through here it looks like it doesn't exist, matching how
	// it has already vanished from git.
	if s.Locked {
		return nil, fmt.Errorf("skill %q not found", name)
	}
	return s, nil
}

// With the audit gate on, a skill or agent with a pending or held change is
// kept out of git because the check may yet flag it. Its stored content is
// that unchecked change, so the MCP read tools hand it out only to the user
// who made the change (the item's updated_by; created_by for an item never
// updated) and to admins: the author's own workflow (create, add files, read
// back while the check runs) keeps working, and nobody else's Claude is given
// content that may be harmful. Write tools are not restricted, and their
// results never echo stored content. With the gate off nothing is pending.

// mayReadPending reports whether user may read the content of a pending item
// last changed by updatedBy (or created by createdBy when never updated).
func mayReadPending(user *User, updatedBy, createdBy *string) bool {
	if user == nil {
		return false
	}
	if user.IsAdmin {
		return true
	}
	by := updatedBy
	if by == nil {
		by = createdBy
	}
	return by != nil && *by == user.ID
}

// errPendingCheck is the read tools' answer for a pending item the caller may
// not read. Unlike a locked item it is not hidden: the web UI lists it.
func errPendingCheck(noun, name string) error {
	return fmt.Errorf("%s %q has a change that is waiting for the security check and is not published yet; try again later", noun, name)
}

// resolveReadableSkill is resolveSkill for the read tools: it also refuses a
// pending skill to everyone but its author and admins.
func (a *App) resolveReadableSkill(ctx context.Context, user *User, pluginID, name string) (*Skill, error) {
	s, err := a.resolveSkill(ctx, pluginID, name)
	if err != nil {
		return nil, err
	}
	if s.AuditPending && !mayReadPending(user, s.UpdatedBy, s.CreatedBy) {
		return nil, errPendingCheck("skill", s.Name)
	}
	return s, nil
}

// --- tools -----------------------------------------------------------------

func (a *App) registerMCPTools(s *mcp.Server) {
	a.addToolListPlugins(s)
	a.addToolGetPlugin(s)
	a.addToolUpdatePlugin(s)
	a.addToolGetSkill(s)
	a.addToolCreateSkill(s)
	a.addToolUpdateSkill(s)
	a.addToolListSkillFiles(s)
	a.addToolGetSkillFile(s)
	a.addToolUpsertSkillFile(s)
	a.addToolPatchSkillFile(s)
	a.addToolDeleteSkillFile(s)
	a.addToolGetAgent(s)
	a.addToolCreateAgent(s)
	a.addToolUpdateAgent(s)
	a.addToolCreateMCPServer(s)
	a.addToolUpdateMCPServer(s)
	a.addToolDeleteMCPServer(s)
	a.registerHookTools(s)
	a.addToolGetMarketplaceURL(s)
	a.addPromptSetupMarketplace(s)
}

func (a *App) addToolListPlugins(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_plugins",
		Title:       "List plugins",
		Description: "List all active plugins in the marketplace.",
	}, instrumentMCP("list_plugins", func(ctx context.Context, _ *mcp.CallToolRequest, _ mcpEmptyIn) (*mcp.CallToolResult, mcpListPluginsOut, error) {
		var zero mcpListPluginsOut
		if userFromCtx(ctx) == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		plugins, err := a.queryPlugins(ctx,
			`WHERE p.deleted_at IS NULL ORDER BY p.updated_at DESC`)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpListPluginsOut{Plugins: make([]mcpPluginSummary, 0, len(plugins))}
		for _, p := range plugins {
			out.Plugins = append(out.Plugins, mcpPluginSummary{
				Name:        p.Name,
				Description: p.Description,
				Version:     p.Version,
				OwnerName:   p.OwnerName,
				UpdatedAt:   p.UpdatedAt,
			})
		}
		return okResult(fmt.Sprintf("%d plugin(s)", len(out.Plugins)), out)
	}))
}

func (a *App) addToolGetPlugin(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_plugin",
		Title:       "Get plugin",
		Description: "Read a plugin's metadata, the lists of its skills and agents (names + descriptions, no bodies), its MCP servers (name, type, url, description), and a summary of its hook files (see get_hooks).",
	}, instrumentMCP("get_plugin", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpPluginRefIn) (*mcp.CallToolResult, mcpPluginDetail, error) {
		var zero mcpPluginDetail
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		skills, err := a.loadSkillsForPlugin(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpPluginDetail{
			Name:        p.Name,
			Description: p.Description,
			Version:     p.Version,
			OwnerName:   p.OwnerName,
			DisplayName: p.DisplayName,
			AuthorName:  p.AuthorName,
			AuthorEmail: p.AuthorEmail,
			AuthorURL:   p.AuthorURL,
			License:     p.License,
			Homepage:    p.Homepage,
			Keywords:    p.Keywords,
			Types:       p.TypesPath,
			UserConfig:  userConfigAny(p.UserConfig),

			UserConfigPendingHooksReview: p.UserConfigPendingHooksReview,
			Skills:                       make([]mcpSkillSummary, 0, len(skills)),
			Agents:                       []mcpAgentSummary{},
			MCPServers:                   []mcpServerDetail{},
		}
		for _, sk := range skills {
			// Locked skills are hidden from MCP listings too, consistent with
			// resolveSkill rejecting them on direct access.
			if sk.Locked {
				continue
			}
			sum := mcpSkillSummary{Name: sk.Name, Description: sk.Description, UpdatedAt: sk.UpdatedAt}
			// The stored description of a pending skill is part of the
			// unchecked change: withhold it like get_skill withholds the body.
			if sk.AuditPending && !mayReadPending(user, sk.UpdatedBy, sk.CreatedBy) {
				sum.Description, sum.PendingCheck = "", true
			}
			out.Skills = append(out.Skills, sum)
		}
		agents, err := a.loadAgentsForPlugin(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		for _, ag := range agents {
			// Locked agents are hidden from MCP listings, like locked skills.
			if ag.Locked {
				continue
			}
			sum := mcpAgentSummary{Name: ag.Name, Description: ag.Description, Model: ag.Model, UpdatedAt: ag.UpdatedAt}
			if ag.AuditPending && !mayReadPending(user, ag.UpdatedBy, ag.CreatedBy) {
				sum.Description, sum.Model, sum.PendingCheck = "", "", true
			}
			out.Agents = append(out.Agents, sum)
		}
		mcpServers, err := a.loadMCPServersForPlugin(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		for i := range mcpServers {
			out.MCPServers = append(out.MCPServers, toMCPServerDetail(&mcpServers[i]))
		}
		hooks, err := a.loadHooksSummary(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out.Hooks = hooks
		hookNote := ""
		if hooks != nil {
			hookNote = fmt.Sprintf(", %d hook file(s) (%s)", hooks.Files, hooks.Status)
		}
		if p.UserConfigPendingHooksReview {
			hookNote += "; " + userConfigHeldNote
		}
		return okResult(fmt.Sprintf("plugin %q v%s, %d skill(s), %d agent(s), %d mcp server(s)%s",
			p.Name, p.Version, len(out.Skills), len(out.Agents), len(out.MCPServers), hookNote), out)
	}))
}

func (a *App) addToolGetSkill(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_skill",
		Title:       "Get skill",
		Description: "Read a skill's description, SKILL.md body, and the list of its supporting files.",
	}, instrumentMCP("get_skill", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSkillRefIn) (*mcp.CallToolResult, mcpSkillDetail, error) {
		var zero mcpSkillDetail
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		sk, err := a.resolveReadableSkill(ctx, user, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		files, err := a.loadSkillFileSummaries(ctx, sk.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpSkillDetail{
			Plugin:        p.Name,
			Name:          sk.Name,
			Description:   sk.Description,
			Body:          sk.Body,
			Files:         make([]mcpSkillFileBrief, 0, len(files)),
			FileConflicts: sk.FileConflicts,
		}
		for _, f := range files {
			out.Files = append(out.Files, mcpSkillFileBrief{Path: f.Path, IsBinary: f.IsBinary, SizeBytes: f.SizeBytes})
		}
		return okResult(fmt.Sprintf("skill %q in %q (%d file(s))", sk.Name, p.Name, len(files)), out)
	}))
}

func (a *App) addToolCreateSkill(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_skill",
		Title:       "Create skill",
		Description: "Add a new skill to a plugin. Bumps the plugin version and rewrites the git repo.",
	}, instrumentMCP("create_skill", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateSkillIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}

		name := strings.TrimSpace(strings.ToLower(in.Name))
		if !slugRe.MatchString(name) {
			return nil, zero, errors.New("name must be 3-64 chars, lowercase, [a-z0-9-]")
		}
		if err := validateSkillDescription(in.Description); err != nil {
			return nil, zero, err
		}

		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}

		tx, err := a.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		priorSkillCount, err := a.pluginSkillCount(ctx, tx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		var id string
		err = tx.QueryRowContext(ctx, `
			INSERT INTO skills (plugin_id, name, description, body, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $5) RETURNING id
		`, p.ID, name, in.Description, in.Body, user.ID).Scan(&id)
		if err != nil {
			if isUniqueViolation(err) {
				return nil, zero, errors.New("skill with that name already exists")
			}
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := a.recordSkillVersion(ctx, tx, id, "create", name, in.Description, in.Body, "", user.ID); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := a.bumpAndPersistPluginVersion(ctx, tx, p, skillAddBumpKind(priorSkillCount)); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed = true

		if err := a.materializePluginDetached(p); err != nil {
			return nil, zero, fmt.Errorf("git materialize: %w", err)
		}
		metrics.SkillMutationsTotal.WithLabelValues("create", "success").Inc()
		a.auditSkillOnChange(id)
		return okResult(
			fmt.Sprintf("created skill %q in %q (plugin now v%s)%s", name, p.Name, p.Version, a.publishNote()),
			mcpStatusOut{OK: true, Version: p.Version, Message: "skill created"},
		)
	}))
}

func (a *App) addToolUpdateSkill(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "update_skill",
		Title:       "Update skill",
		Description: "Replace a skill's description and SKILL.md body. Bumps the plugin version and rewrites the git repo.",
	}, instrumentMCP("update_skill", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateSkillIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		if err := validateSkillDescription(in.Description); err != nil {
			return nil, zero, err
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		existing, err := a.resolveSkill(ctx, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		tx, err := a.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		if _, err := tx.ExecContext(ctx, `
			UPDATE skills SET description = $1, body = $2, updated_at = now(), updated_by = $3
			WHERE id = $4
		`, in.Description, in.Body, user.ID, existing.ID); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := a.recordSkillVersion(ctx, tx, existing.ID, "update", existing.Name, in.Description, in.Body, existing.ExtraFrontmatter, user.ID); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := a.bumpAndPersistPluginVersion(ctx, tx, p, semver.BumpKindForSizeChange(len(existing.Body), len(in.Body))); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed = true

		if err := a.materializePluginDetached(p); err != nil {
			return nil, zero, fmt.Errorf("git materialize: %w", err)
		}
		metrics.SkillMutationsTotal.WithLabelValues("update", "success").Inc()
		a.auditSkillOnChange(existing.ID)
		return okResult(
			fmt.Sprintf("updated skill %q in %q (plugin now v%s)%s", existing.Name, p.Name, p.Version, a.publishNote()),
			mcpStatusOut{OK: true, Version: p.Version, Message: "skill updated"},
		)
	}))
}

func (a *App) addToolListSkillFiles(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_skill_files",
		Title:       "List skill files",
		Description: "List supporting files attached to a skill (paths + sizes, no content).",
	}, instrumentMCP("list_skill_files", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSkillRefIn) (*mcp.CallToolResult, mcpListSkillFilesOut, error) {
		var zero mcpListSkillFilesOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		sk, err := a.resolveReadableSkill(ctx, user, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		files, err := a.loadSkillFileSummaries(ctx, sk.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpListSkillFilesOut{
			Plugin: p.Name,
			Skill:  sk.Name,
			Files:  make([]mcpSkillFileBrief, 0, len(files)),
		}
		for _, f := range files {
			out.Files = append(out.Files, mcpSkillFileBrief{Path: f.Path, IsBinary: f.IsBinary, SizeBytes: f.SizeBytes})
		}
		return okResult(fmt.Sprintf("%d file(s) in %s/%s", len(files), p.Name, sk.Name), out)
	}))
}

func (a *App) addToolGetSkillFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_skill_file",
		Title:       "Get skill file",
		Description: "Read one supporting file from a skill. Binary files are returned as base64 (isBinary=true).",
	}, instrumentMCP("get_skill_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSkillFileRefIn) (*mcp.CallToolResult, mcpSkillFileOut, error) {
		var zero mcpSkillFileOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		sk, err := a.resolveReadableSkill(ctx, user, p.ID, in.Skill)
		if err != nil {
			return nil, zero, err
		}
		pth, err := validateSkillFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}
		f, err := a.loadSingleSkillFile(ctx, sk.ID, pth)
		if err == sql.ErrNoRows {
			return nil, zero, fmt.Errorf("file %q not found", pth)
		}
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpSkillFileOut{
			Path:      f.Path,
			IsBinary:  f.IsBinary,
			SizeBytes: f.SizeBytes,
			Content:   f.Content,
		}
		return okResult(fmt.Sprintf("%s (%d bytes)", f.Path, f.SizeBytes), out)
	}))
}

func (a *App) addToolUpsertSkillFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "upsert_skill_file",
		Title:       "Create or update skill file",
		Description: "Write a supporting file. Files may live at the skill root (bare filename, e.g. config.json) or under a folder; conventional folders are scripts/, references/, and assets/, but arbitrary folder names are also accepted. SKILL.md is reserved. Bumps the plugin patch version and rewrites the git repo. To change part of a large text file, use patch_skill_file instead.",
	}, instrumentMCP("upsert_skill_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpsertSkillFileIn) (*mcp.CallToolResult, mcpStatusOut, error) {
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
		pth, err := validateSkillFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}

		isBin := in.IsBinary
		req := skillFileUpsertReq{Content: in.Content, IsBinary: &isBin}
		data, isBinary, err := decodeFileContent(&req)
		if err != nil {
			return nil, zero, err
		}
		return a.mcpWriteSkillFile(ctx, user, p, sk, pth, "upsert", func(context.Context, *sql.Tx) ([]byte, bool, error) {
			return data, isBinary, nil
		})
	}))
}

func (a *App) addToolPatchSkillFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "patch_skill_file",
		Title:       "Patch skill file",
		Description: "Change an existing text supporting file by replacing text, without sending the whole file. Edits apply in order; each oldText must occur exactly once in the file as it stands when that edit applies (add surrounding text to make it unique). To append, replace the file's last lines with themselves plus the new text. If any edit fails, nothing is written. Bumps the plugin patch version and rewrites the git repo once.",
	}, instrumentMCP("patch_skill_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpPatchSkillFileIn) (*mcp.CallToolResult, mcpStatusOut, error) {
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
		pth, err := validateSkillFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}
		if len(in.Edits) == 0 {
			return nil, zero, errors.New("edits is empty")
		}
		return a.mcpWriteSkillFile(ctx, user, p, sk, pth, "patch", func(ctx context.Context, tx *sql.Tx) ([]byte, bool, error) {
			// Read under the skill row lock, so no other write lands between this read and the write.
			var text sql.NullString
			var isBinary bool
			err := tx.QueryRowContext(ctx, `SELECT content_text, is_binary FROM skill_files WHERE skill_id = $1 AND path = $2`, sk.ID, pth).Scan(&text, &isBinary)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, false, fmt.Errorf("file %q not found; create it with upsert_skill_file", pth)
			}
			if err != nil {
				return nil, false, fmt.Errorf("db error: %w", err)
			}
			if isBinary {
				return nil, false, fmt.Errorf("file %q is binary; patch works on text files only", pth)
			}
			out, err := applyTextEdits(text.String, in.Edits)
			if err != nil {
				return nil, false, err
			}
			return []byte(out), false, nil
		})
	}))
}

// applyTextEdits applies each edit in order. Each OldText must occur exactly once.
func applyTextEdits(s string, edits []mcpTextEdit) (string, error) {
	for i, e := range edits {
		if e.OldText == "" {
			return "", fmt.Errorf("edit %d: oldText is empty", i+1)
		}
		switch n := strings.Count(s, e.OldText); n {
		case 1:
			s = strings.Replace(s, e.OldText, e.NewText, 1)
		case 0:
			return "", fmt.Errorf("edit %d: oldText not found; nothing written", i+1)
		default:
			return "", fmt.Errorf("edit %d: oldText occurs %d times, must be unique; nothing written", i+1, n)
		}
	}
	return s, nil
}

// mcpWriteSkillFile writes one supporting file and publishes the plugin.
// content runs inside the transaction after the skill row is locked.
func (a *App) mcpWriteSkillFile(ctx context.Context, user *User, p *Plugin, sk *Skill, pth, action string,
	content func(context.Context, *sql.Tx) ([]byte, bool, error)) (*mcp.CallToolResult, mcpStatusOut, error) {
	var zero mcpStatusOut

	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	existingPaths, err := lockSkillFilePaths(ctx, tx, sk.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, zero, fmt.Errorf("skill %q not found", sk.Name)
	}
	if err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	if c := findSkillPathClash(existingPaths, pth); c != nil {
		return nil, zero, errors.New(c.errorWithExisting())
	}

	data, isBinary, err := content(ctx, tx)
	if err != nil {
		return nil, zero, err
	}
	if len(data) > maxSkillFileBytes {
		return nil, zero, fmt.Errorf("file exceeds %d byte limit", maxSkillFileBytes)
	}
	priorTotal, priorCount, err := a.skillTotalBytes(ctx, sk.ID, pth)
	if err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	if priorTotal+len(data) > maxSkillTotalBytes {
		return nil, zero, fmt.Errorf("skill total would exceed %d bytes", maxSkillTotalBytes)
	}
	if !slices.Contains(existingPaths, pth) && priorCount+1 > maxSkillFileCount {
		return nil, zero, fmt.Errorf("skill exceeds file count limit (%d)", maxSkillFileCount)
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
	`, sk.ID, pth, contentText, contentBlob, isBinary, len(data)); err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	if err := a.recordSkillVersion(ctx, tx, sk.ID, "update", sk.Name, sk.Description, sk.Body, sk.ExtraFrontmatter, user.ID); err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	if err := a.bumpAndPersistPluginVersion(ctx, tx, p, semver.BumpPatch); err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zero, fmt.Errorf("db error: %w", err)
	}
	committed = true

	if err := a.materializePluginDetached(p); err != nil {
		return nil, zero, fmt.Errorf("git materialize: %w", err)
	}
	metrics.SkillFileMutationsTotal.WithLabelValues(action, "success").Inc()
	a.auditSkillOnChange(sk.ID)
	return okResult(
		fmt.Sprintf("wrote %s to %s/%s (plugin now v%s)%s", pth, p.Name, sk.Name, p.Version, a.publishNote()),
		mcpStatusOut{OK: true, Version: p.Version, Message: "file written"},
	)
}

func (a *App) addToolDeleteSkillFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_skill_file",
		Title:       "Delete skill file",
		Description: "Remove one supporting file from a skill. SKILL.md cannot be deleted this way. The file stays in the skill's version history. Bumps the plugin patch version and rewrites the git repo.",
	}, instrumentMCP("delete_skill_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSkillFileRefIn) (*mcp.CallToolResult, mcpStatusOut, error) {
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
		pth, err := validateSkillFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}

		tx, err := a.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		res, err := tx.ExecContext(ctx,
			`DELETE FROM skill_files WHERE skill_id = $1 AND path = $2`, sk.ID, pth)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, zero, fmt.Errorf("file %q not found", pth)
		}
		if err := a.recordSkillVersion(ctx, tx, sk.ID, "update", sk.Name, sk.Description, sk.Body, sk.ExtraFrontmatter, user.ID); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := a.bumpAndPersistPluginVersion(ctx, tx, p, semver.BumpPatch); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		committed = true

		if err := a.materializePluginDetached(p); err != nil {
			return nil, zero, fmt.Errorf("git materialize: %w", err)
		}
		metrics.SkillFileMutationsTotal.WithLabelValues("delete", "success").Inc()
		a.auditSkillOnChange(sk.ID)
		return okResult(
			fmt.Sprintf("deleted %s from %s/%s (plugin now v%s)%s", pth, p.Name, sk.Name, p.Version, a.publishNote()),
			mcpStatusOut{OK: true, Version: p.Version, Message: "file deleted"},
		)
	}))
}
