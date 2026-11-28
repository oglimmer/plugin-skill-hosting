package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/metrics"
)

// MCP tools for plugin hooks. They read and write the live hook files only.
// There is deliberately no approve or withdraw tool: publishing a hook runs
// a command on every installer's machine, so it stays a human act in the web
// UI. A write through these tools is always pending, also for an admin.

type mcpHookFileBrief struct {
	Path      string `json:"path" jsonschema:"path relative to the plugin's hooks/ folder"`
	Status    string `json:"status" jsonschema:"approved, added, changed or deleted (deleted = leaves git on the next approval)"`
	SizeBytes int    `json:"sizeBytes"`
}

type mcpHooksOut struct {
	Plugin string             `json:"plugin"`
	Status string             `json:"status" jsonschema:"none, approved (published as is) or pending (waits for an admin)"`
	Files  []mcpHookFileBrief `json:"files"`
	// UserConfig is part of the reviewed bundle; texts, not objects, so the
	// option order survives (see userConfigAny).
	UserConfig *HooksUserConfigState `json:"userConfig,omitempty" jsonschema:"set when the plugin has hook files: the plugin's userConfig is reviewed with the hooks. status unchanged or changed; approved is the userConfig published with the hooks (JSON text, null while none are published), live the saved one (JSON text). A changed userConfig keeps the hooks pending"`
}

type mcpHookFileOut struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Content string `json:"content" jsonschema:"the live (latest saved) text; empty when the file is deleted"`
	// PublishedContent is set when git holds a different text.
	PublishedContent *string `json:"publishedContent,omitempty" jsonschema:"the text git holds now, set when it differs from content"`
}

type mcpHookFileRefIn struct {
	Plugin string `json:"plugin" jsonschema:"the plugin name (slug)"`
	Path   string `json:"path" jsonschema:"file path relative to the plugin's hooks/ folder, e.g. hooks.json or scripts/on-start.sh"`
}

type mcpUpsertHookFileIn struct {
	Plugin  string `json:"plugin" jsonschema:"the plugin name (slug)"`
	Path    string `json:"path" jsonschema:"file path relative to the plugin's hooks/ folder; hooks.json is the hook config"`
	Content string `json:"content" jsonschema:"the full UTF-8 text of the file (binary files are not supported)"`
}

func (a *App) registerHookTools(s *mcp.Server) {
	a.addToolGetHooks(s)
	a.addToolGetHookFile(s)
	a.addToolUpsertHookFile(s)
	a.addToolDeleteHookFile(s)
}

func (a *App) addToolGetHooks(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "get_hooks",
		Title: "Get hooks",
		Description: "List a plugin's hook files (the files of its hooks/ folder, with hooks/hooks.json as the Claude Code hook config) " +
			"and whether they are published or wait for admin approval. The plugin's userConfig is part of the reviewed bundle: " +
			"userConfig shows the published and the saved userConfig. Hook files may only run and import files of hooks/.",
	}, instrumentMCP("get_hooks", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpPluginRefIn) (*mcp.CallToolResult, mcpHooksOut, error) {
		var zero mcpHooksOut
		if userFromCtx(ctx) == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		h, err := a.loadPluginHooks(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		out := mcpHooksOut{Plugin: p.Name, Status: h.Status, Files: make([]mcpHookFileBrief, 0, len(h.Files)), UserConfig: h.UserConfig}
		for _, f := range h.Files {
			out.Files = append(out.Files, mcpHookFileBrief{Path: f.Path, Status: f.Status, SizeBytes: f.SizeBytes})
		}
		ucNote := ""
		if h.UserConfig != nil && h.UserConfig.Status == hooksUserConfigChanged {
			ucNote = ", userConfig changed"
		}
		return okResult(fmt.Sprintf("plugin %q: %d hook file(s), %s%s", p.Name, len(out.Files), h.Status, ucNote), out)
	}))
}

func (a *App) addToolGetHookFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_hook_file",
		Title:       "Get hook file",
		Description: "Read one file of a plugin's hooks/ folder: its live text, and the published text when that differs.",
	}, instrumentMCP("get_hook_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpHookFileRefIn) (*mcp.CallToolResult, mcpHookFileOut, error) {
		var zero mcpHookFileOut
		if userFromCtx(ctx) == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		h, err := a.loadPluginHooks(ctx, p.ID)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		for _, f := range h.Files {
			if f.Path != in.Path {
				continue
			}
			out := mcpHookFileOut{Path: f.Path, Status: f.Status, PublishedContent: f.ApprovedContent}
			if f.Content != nil {
				out.Content = *f.Content
			}
			return okResult(fmt.Sprintf("hooks/%s in %q (%s)", f.Path, p.Name, f.Status), out)
		}
		return nil, zero, fmt.Errorf("hook file %q not found", in.Path)
	}))
}

func (a *App) addToolUpsertHookFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "upsert_hook_file",
		Title: "Write hook file",
		Description: "Create or replace a file in a plugin's hooks/ folder. hooks.json is the Claude Code hook config " +
			`({"hooks": {"SessionStart": [{"matcher": "startup", "hooks": [{"type": "command", "command": "node \"${CLAUDE_PLUGIN_ROOT}/hooks/start.js\""}]}]}}); ` +
			"other files are the scripts it runs (text only; a file starting with #! is published as executable). " +
			"A hook may only run and import files of hooks/: every ${CLAUDE_PLUGIN_ROOT} must continue with /hooks/<file> (no ..), and a module's relative imports must stay inside hooks/. " +
			"Every ${user_config.KEY} in hooks.json must name an option of the plugin's userConfig (add the setting first). " +
			"The change stays pending, also for an admin caller: hooks are published only after an admin reviews and approves them in the web UI.",
	}, instrumentMCP("upsert_hook_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpsertHookFileIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		pth, err := validateHookFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}
		if err := validateNewHookFileContent(pth, in.Content); err != nil {
			return nil, zero, err
		}
		becamePending, err := a.upsertHookFile(ctx, p, pth, in.Content, user)
		var limitErr *hookLimitError
		var refErr *userConfigRefError
		if errors.As(err, &limitErr) || errors.As(err, &refErr) {
			return nil, zero, err
		}
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		metrics.HookMutationsTotal.WithLabelValues("upsert", "success").Inc()
		a.afterHookWrite(p, user, pth, becamePending)
		return okResult(
			fmt.Sprintf("saved hooks/%s in %q: %s", pth, p.Name, hooksPendingNote),
			mcpStatusOut{OK: true, Version: p.Version, Message: "hook file saved: " + hooksPendingNote},
		)
	}))
}

func (a *App) addToolDeleteHookFile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "delete_hook_file",
		Title: "Delete hook file",
		Description: "Remove a file from a plugin's hooks/ folder. A file that was never published is gone at once; " +
			"a published file stays in git until an admin approves the removal in the web UI.",
	}, instrumentMCP("delete_hook_file", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpHookFileRefIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		pth, err := validateHookFilePath(in.Path)
		if err != nil {
			return nil, zero, err
		}
		becamePending, err := a.deleteHookFile(ctx, p, pth)
		if errors.Is(err, errHookFileNotFound) {
			return nil, zero, fmt.Errorf("hook file %q not found", pth)
		}
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		metrics.HookMutationsTotal.WithLabelValues("delete", "success").Inc()
		a.afterHookWrite(p, user, pth, becamePending)
		return okResult(
			fmt.Sprintf("deleted hooks/%s in %q", pth, p.Name),
			mcpStatusOut{OK: true, Version: p.Version, Message: "hook file deleted"},
		)
	}))
}
