-- Plugin MCP servers
--
-- A plugin can ship MCP server definitions. Claude Code reads them from
-- .mcp.json at the plugin root and configures each server when the plugin is
-- installed. The file is rendered from this table:
--
--   {"mcpServers": {"<name>": {"type": "http", "url": "https://..."}}}
--
-- Only remote servers are allowed (type http or sse, an https URL). A stdio
-- server would run a command on the machine of every user who installs the
-- plugin, and request headers would put secrets into git, so neither has a
-- column. Remote servers that need auth use OAuth (/mcp in Claude Code).
--
-- description is for the web UI only; it is not rendered into .mcp.json.
--
-- Admin approval: a URL can point at a server whose tool descriptions
-- prompt-inject the Claude of every user who installs the plugin, and scanning
-- a bare URL says nothing about that. So .mcp.json is rendered only from the
-- approved snapshot (approved_type, approved_url), which only an admin sets:
-- by approving, or by creating/editing the server themselves. A server never
-- approved is left out; a server whose type/url changed after approval keeps
-- rendering the last approved values until it is approved again. The status
-- ("approved" when type/url equal the snapshot, else "pending") is derived,
-- not stored.
--
-- MCP servers are hard-deleted and carry no version history, like agents.

CREATE TABLE IF NOT EXISTS mcp_servers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plugin_id UUID NOT NULL REFERENCES plugins(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    type TEXT NOT NULL CHECK (type IN ('http', 'sse')),
    url TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
    -- Approved snapshot; both NULL when the server was never approved.
    approved_type TEXT CHECK (approved_type IS NULL OR approved_type IN ('http', 'sse')),
    approved_url TEXT,
    approved_at TIMESTAMPTZ,
    approved_by UUID REFERENCES users(id) ON DELETE SET NULL,
    CHECK ((approved_type IS NULL) = (approved_url IS NULL)),
    UNIQUE (plugin_id, name)
);

CREATE INDEX IF NOT EXISTS mcp_servers_plugin_idx ON mcp_servers(plugin_id);
