package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/metrics"
)

// update_plugin: the MCP twin of PUT /api/plugins/{name}. Every field is
// optional; a field left out keeps its value.
type mcpUpdatePluginIn struct {
	Plugin      string    `json:"plugin" jsonschema:"the plugin name (slug)"`
	Description *string   `json:"description,omitempty" jsonschema:"one-line description of the plugin"`
	DisplayName *string   `json:"displayName,omitempty" jsonschema:"human-readable name shown instead of the slug; empty clears it"`
	AuthorName  *string   `json:"authorName,omitempty" jsonschema:"author name (required when an author email or URL is set)"`
	AuthorEmail *string   `json:"authorEmail,omitempty"`
	AuthorURL   *string   `json:"authorUrl,omitempty" jsonschema:"author website, an absolute http(s) URL"`
	Homepage    *string   `json:"homepage,omitempty" jsonschema:"plugin homepage, an absolute http(s) URL"`
	License     *string   `json:"license,omitempty" jsonschema:"SPDX license id, e.g. MIT"`
	Keywords    *[]string `json:"keywords,omitempty" jsonschema:"search keywords (replaces the list)"`
	Types       *string   `json:"types,omitempty" jsonschema:"a mod's type declarations file, a hook file like ./hooks/band/types.d.ts (declares its $.state); empty clears it. plugin.json names it only once that hook file is published"`
	UserConfig  *string   `json:"userConfig,omitempty" jsonschema:"the whole userConfig object as JSON text (replaces it; \"{}\" removes every option). Each option: {\"type\": \"string|number|boolean|directory|file\", \"title\": \"...\", \"description\": \"...\", optional required, default, options (string choices; then a default among them or required: true), multiple, sensitive, min, max}. Hooks read a value as $CLAUDE_PLUGIN_OPTION_<KEY>, mod modules get it in their options, MCP servers/skills/agents use ${user_config.KEY}. A sensitive option cannot have a default. Texts must not contain control, invisible or bidi characters. An option still referenced by an MCP server url or hooks.json cannot be removed."`
}

func (a *App) addToolUpdatePlugin(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "update_plugin",
		Title: "Update plugin",
		Description: "Change a plugin's metadata in .claude-plugin/plugin.json: description, display name, author (name, email, url), homepage, license, keywords, types (a mod's .d.ts) and userConfig (the settings Claude Code asks the user for when they enable the plugin). " +
			"Only the plugin owner or an admin. Fields left out keep their value. Bumps the version when plugin.json changes (minor for a userConfig change, else patch) and rewrites the git repo. " +
			"userConfig is part of the reviewed hooks bundle: on a plugin with published hooks a userConfig change is saved but not published until an admin approves the hooks again (the result says so).",
	}, instrumentMCP("update_plugin", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdatePluginIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		if p.OwnerID != user.ID && !user.IsAdmin {
			return nil, zero, errors.New("only the plugin owner or an admin can change the plugin's metadata")
		}
		merge := func(cur *Plugin) pluginMeta {
			m := metaOf(cur)
			set := func(dst *string, v *string) {
				if v != nil {
					*dst = *v
				}
			}
			set(&m.Description, in.Description)
			set(&m.DisplayName, in.DisplayName)
			set(&m.AuthorName, in.AuthorName)
			set(&m.AuthorEmail, in.AuthorEmail)
			set(&m.AuthorURL, in.AuthorURL)
			set(&m.Homepage, in.Homepage)
			set(&m.License, in.License)
			set(&m.UserConfig, in.UserConfig)
			set(&m.TypesPath, in.Types)
			if in.Keywords != nil {
				m.Keywords = *in.Keywords
			}
			return m
		}
		updated, err := a.updatePluginMeta(ctx, p, user, merge)
		if err != nil {
			return nil, zero, err
		}
		metrics.PluginMutationsTotal.WithLabelValues("update", "success").Inc()
		note := ""
		if updated.UserConfigPendingHooksReview {
			note = " — " + userConfigHeldNote
		}
		return okResult(
			fmt.Sprintf("updated plugin %q (now v%s)%s", updated.Name, updated.Version, note),
			mcpStatusOut{OK: true, Version: updated.Version, Message: "plugin updated" + note},
		)
	}))
}

// userConfigHeldNote tells a caller that the saved userConfig is not in
// plugin.json yet: it waits for the hooks review.
const userConfigHeldNote = "userConfig saved, not published yet: this plugin has approved hooks, so plugin.json keeps the approved userConfig until an admin approves the hooks again"

// userConfigAny returns the stored userConfig for an MCP result as JSON
// text, "" when the plugin has no options. Text, not an object: the MCP SDK
// round-trips structured output through a Go map, which sorts the keys and
// would lose the order Claude Code asks in.
func userConfigAny(raw json.RawMessage) string {
	if userConfigRaw(string(raw)) == nil || !json.Valid(raw) {
		return ""
	}
	return string(raw)
}
