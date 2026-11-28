package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketplace/internal/metrics"
)

// --- shapes ----------------------------------------------------------------

// mcpServerDetail is how get_plugin lists a plugin's MCP servers. A server is
// a few short fields, so there is no separate get tool: the listing is the
// full definition. Type/URL are the live (latest saved) values; Status says
// whether they are published. PublishedType/PublishedURL are set when the
// published values differ from the live ones (a pending change to a server
// that was approved before).
type mcpServerDetail struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	URL           string `json:"url"`
	Description   string `json:"description,omitempty"`
	Status        string `json:"status" jsonschema:"approved (published in .mcp.json) or pending (waiting for an admin)"`
	PublishedType string `json:"publishedType,omitempty"`
	PublishedURL  string `json:"publishedUrl,omitempty"`
}

type mcpCreateMCPServerIn struct {
	Plugin      string `json:"plugin" jsonschema:"the plugin to add the MCP server to"`
	Name        string `json:"name" jsonschema:"server name (3-64 chars, lowercase, [a-z0-9-]); the key in the plugin's .mcp.json"`
	Type        string `json:"type,omitempty" jsonschema:"transport: http (default) or sse; only remote servers are supported"`
	URL         string `json:"url" jsonschema:"absolute https:// URL of the remote MCP server (http:// only for localhost); no credentials. May use ${user_config.KEY} for an option the plugin's userConfig declares"`
	Description string `json:"description,omitempty" jsonschema:"optional note shown in the web UI; not written to .mcp.json"`
}

type mcpUpdateMCPServerIn struct {
	Plugin      string  `json:"plugin"`
	Server      string  `json:"server" jsonschema:"the MCP server name within the plugin"`
	URL         string  `json:"url" jsonschema:"new absolute https:// URL (http:// only for localhost); no credentials"`
	Type        *string `json:"type,omitempty" jsonschema:"new transport (http or sse); omit to keep the current value"`
	Description *string `json:"description,omitempty" jsonschema:"new description; omit to keep the current value, send an empty string to clear it"`
}

type mcpMCPServerRefIn struct {
	Plugin string `json:"plugin" jsonschema:"the plugin name (slug)"`
	Server string `json:"server" jsonschema:"the MCP server name within the plugin"`
}

// --- helpers ---------------------------------------------------------------

func (a *App) resolveMCPServer(ctx context.Context, pluginID, name string) (*MCPServer, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return nil, errors.New("server is required")
	}
	s, err := a.loadMCPServer(ctx, pluginID, name)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("mcp server %q not found", name)
	}
	if err != nil {
		return nil, fmt.Errorf("db error: %w", err)
	}
	return s, nil
}

func toMCPServerDetail(s *MCPServer) mcpServerDetail {
	d := mcpServerDetail{Name: s.Name, Type: s.Type, URL: s.URL, Description: s.Description, Status: s.Status}
	if pub, ok := s.published(); ok && s.Status == mcpServerStatusPending {
		d.PublishedType, d.PublishedURL = pub.Type, pub.URL
	}
	return d
}

// mcpServerWriteNote describes where a written server stands for the tool
// result: published, or waiting for an admin.
func mcpServerWriteNote(s *MCPServer) string {
	if s.Status == mcpServerStatusApproved {
		return "published in .mcp.json"
	}
	if pub, ok := s.published(); ok {
		return fmt.Sprintf("%s; .mcp.json keeps %s %s until then", mcpServerPendingNote, pub.Type, pub.URL)
	}
	return mcpServerPendingNote
}

// --- tools -----------------------------------------------------------------

func (a *App) addToolCreateMCPServer(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "create_mcp_server",
		Title: "Create MCP server",
		Description: "Add a remote MCP server (type http or sse, https URL) to a plugin. It is published in .mcp.json at the plugin root, " +
			"so installing the plugin configures the server in Claude Code; users authenticate via /mcp (OAuth). " +
			"stdio servers and headers are not supported. The server stays pending, also for an admin caller: " +
			"it is published only after an admin approves it in the web UI. Publishing bumps the plugin version.",
	}, instrumentMCP("create_mcp_server", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateMCPServerIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		f := mcpServerFields{Name: in.Name, Type: in.Type, URL: in.URL, Description: in.Description}
		if err := f.normalizeAndValidate(); err != nil {
			return nil, zero, err
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		// approve=false: an MCP call never approves, even for an admin. The
		// calling Claude may follow injected instructions, and approval is a
		// human act in the web UI.
		published, err := a.insertMCPServer(ctx, p, f, user, false)
		if err != nil {
			var refErr *userConfigRefError
			if errors.Is(err, errMCPServerExists) || errors.As(err, &refErr) {
				return nil, zero, err
			}
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		metrics.MCPServerMutationsTotal.WithLabelValues("create", "success").Inc()
		created, err := a.afterMCPServerWrite(ctx, p, f.Name, user, nil, published)
		if err != nil {
			return nil, zero, err
		}
		note := mcpServerWriteNote(created)
		return okResult(
			fmt.Sprintf("created mcp server %q (%s %s) in %q: %s (plugin v%s)", f.Name, f.Type, f.URL, p.Name, note, p.Version),
			mcpStatusOut{OK: true, Version: p.Version, Message: "mcp server created: " + note},
		)
	}))
}

func (a *App) addToolUpdateMCPServer(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "update_mcp_server",
		Title: "Update MCP server",
		Description: "Replace a plugin MCP server's URL, and optionally its type and description. " +
			"A new type or url stays pending, also for an admin caller, until an admin approves it in the web UI; " +
			".mcp.json keeps the last approved values meanwhile. Publishing bumps the plugin version.",
	}, instrumentMCP("update_mcp_server", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateMCPServerIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		existing, err := a.resolveMCPServer(ctx, p.ID, in.Server)
		if err != nil {
			return nil, zero, err
		}
		f := mcpServerFields{Name: existing.Name, Type: existing.Type, URL: in.URL, Description: existing.Description}
		if in.Type != nil {
			f.Type = *in.Type
		}
		if in.Description != nil {
			f.Description = *in.Description
		}
		if err := f.normalizeAndValidate(); err != nil {
			return nil, zero, err
		}
		published, err := a.updateMCPServerRow(ctx, p, existing, f, user, false) // never approves, see create
		var refErr *userConfigRefError
		if errors.As(err, &refErr) {
			return nil, zero, err
		}
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		metrics.MCPServerMutationsTotal.WithLabelValues("update", "success").Inc()
		updated, err := a.afterMCPServerWrite(ctx, p, existing.Name, user,
			&mcpJSONEntry{Type: existing.Type, URL: existing.URL}, published)
		if err != nil {
			return nil, zero, err
		}
		note := mcpServerWriteNote(updated)
		return okResult(
			fmt.Sprintf("updated mcp server %q in %q: %s (plugin v%s)", existing.Name, p.Name, note, p.Version),
			mcpStatusOut{OK: true, Version: p.Version, Message: "mcp server updated: " + note},
		)
	}))
}

func (a *App) addToolDeleteMCPServer(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "delete_mcp_server",
		Title: "Delete MCP server",
		Description: "Permanently remove an MCP server from a plugin (no undo). Allowed for the plugin owner, an admin, " +
			"or the user who created the server. When the server was published, bumps the plugin version and rewrites the git repo.",
	}, instrumentMCP("delete_mcp_server", func(ctx context.Context, _ *mcp.CallToolRequest, in mcpMCPServerRefIn) (*mcp.CallToolResult, mcpStatusOut, error) {
		var zero mcpStatusOut
		user := userFromCtx(ctx)
		if user == nil {
			return nil, zero, errors.New("unauthenticated")
		}
		p, err := a.resolvePlugin(ctx, in.Plugin)
		if err != nil {
			return nil, zero, err
		}
		existing, err := a.resolveMCPServer(ctx, p.ID, in.Server)
		if err != nil {
			return nil, zero, err
		}
		if !canDeleteMCPServer(user, p, existing) {
			return nil, zero, errors.New(errMCPServerDeleteForbidden)
		}
		published, err := a.deleteMCPServerRow(ctx, p, existing)
		if err != nil {
			return nil, zero, fmt.Errorf("db error: %w", err)
		}
		if published {
			a.republishMCPServers(p)
		}
		metrics.MCPServerMutationsTotal.WithLabelValues("delete", "success").Inc()
		return okResult(
			fmt.Sprintf("deleted mcp server %q from %q (plugin now v%s)", existing.Name, p.Name, p.Version),
			mcpStatusOut{OK: true, Version: p.Version, Message: "mcp server deleted"},
		)
	}))
}
