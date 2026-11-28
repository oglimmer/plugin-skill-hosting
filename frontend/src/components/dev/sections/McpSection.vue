<script setup lang="ts">
import { useApiExamples } from '../useApiExamples'
const { origin, exampleToken } = useApiExamples()

const tools = [
  { name: 'list_plugins', desc: 'List all active plugins (name, description, version, owner, updatedAt).', mode: 'read' },
  { name: 'get_plugin', desc: "Read a plugin's metadata, the lists of its skills and agents (names + descriptions, no bodies), its MCP servers (name, type, url, approval status), and a summary of its hook files. userConfig is the saved value; userConfigPendingHooksReview is true while plugin.json still carries the userConfig approved with the hooks.", mode: 'read' },
  { name: 'get_skill', desc: "Read a skill's description, SKILL.md body, and the list of its supporting files.", mode: 'read' },
  { name: 'create_skill', desc: 'Add a new skill to a plugin. Bumps the plugin version and rewrites the git repo.', mode: 'write' },
  { name: 'update_skill', desc: "Replace a skill's description and body. Bumps the plugin version.", mode: 'write' },
  { name: 'list_skill_files', desc: 'List supporting files attached to a skill (paths + sizes, no content).', mode: 'read' },
  { name: 'get_skill_file', desc: 'Read one supporting file. Binary files are returned as base64 (isBinary=true).', mode: 'read' },
  { name: 'upsert_skill_file', desc: 'Write a supporting file at the skill root or in any folder (conventionally scripts/, references/, assets/). Bumps the plugin patch version.', mode: 'write' },
  { name: 'delete_skill_file', desc: 'Remove one supporting file from a skill. SKILL.md cannot be deleted. Bumps the plugin patch version.', mode: 'write' },
  { name: 'get_agent', desc: "Read a plugin agent (subagent): description, system prompt, model, tools and further frontmatter.", mode: 'read' },
  { name: 'create_agent', desc: 'Add a new agent to a plugin, published as agents/<name>.md. Claude Code exposes it as <plugin>:<name>. Bumps the plugin version.', mode: 'write' },
  { name: 'update_agent', desc: "Replace an agent's description and system prompt, and optionally its model, tools and further frontmatter. Bumps the plugin version.", mode: 'write' },
  { name: 'create_mcp_server', desc: 'Add a remote MCP server (http or sse, https URL) to a plugin. Unless you are an admin it stays pending and reaches .mcp.json only after an admin approves it in the web UI. The url may use ${user_config.KEY} only for a declared setting.', mode: 'write' },
  { name: 'update_mcp_server', desc: "Replace an MCP server's url, and optionally its type and description. A non-admin's type/url change waits for admin approval; .mcp.json keeps the approved values meanwhile.", mode: 'write' },
  { name: 'delete_mcp_server', desc: 'Permanently remove an MCP server from a plugin (plugin owner, admin, or its creator). Bumps the plugin version.', mode: 'write' },
  { name: 'get_hooks', desc: "List a plugin's hook files (its hooks/ folder; hooks.json is the hook config) and whether they are published or wait for approval. userConfig ({status, approved, live}, JSON text) shows the plugin settings, which are reviewed with the hooks.", mode: 'read' },
  { name: 'get_hook_file', desc: 'Read one hook file: the live text, and the published text when it differs.', mode: 'read' },
  { name: 'upsert_hook_file', desc: 'Create or replace a hook file (text only). Always pending, also for an admin: hooks are published only after an admin approves them in the web UI. A hook may only run and import files of hooks/ (${CLAUDE_PLUGIN_ROOT}/hooks/<file>, relative imports inside hooks/). Every ${user_config.KEY} in hooks.json must name a declared setting.', mode: 'write' },
  { name: 'delete_hook_file', desc: 'Remove a hook file. A published file stays in git until an admin approves the removal.', mode: 'write' },
]
</script>

<template>
  <section class="dev-section">
    <header class="section-head">
      <h2>MCP server</h2>
      <p class="section-lede">
        Speaks the
        <a href="https://modelcontextprotocol.io" target="_blank" rel="noopener">Model Context Protocol</a>
        over Streamable HTTP at <code>/mcp</code>. Plugins, skills and agents cannot be
        deleted from this surface; only a skill's supporting file, a hook file and a
        remote MCP server entry can.
      </p>
    </header>

    <h3>Connect from Claude Code</h3>
<pre>claude mcp add --transport http skill-host {{ origin }}/mcp \
  -H "Authorization: Bearer {{ exampleToken }}"</pre>

    <h3>JSON config (Claude Desktop and other MCP clients)</h3>
<pre>{
  "mcpServers": {
    "skill-host": {
      "type": "http",
      "url":  "{{ origin }}/mcp",
      "headers": { "Authorization": "Bearer {{ exampleToken }}" }
    }
  }
}</pre>

    <h3>OAuth 2.1 (optional)</h3>
    <p>
      Clients that perform OAuth discovery instead of accepting a static bearer
      header — Claude.ai's remote MCP connector being the headline case — are
      supported when the operator sets <code>MCP_OAUTH_CLIENT_ID</code> /
      <code>MCP_OAUTH_CLIENT_SECRET</code> on the backend. Point the client at
      <code>{{ origin }}/mcp</code> and it will discover the endpoints below
      automatically.
    </p>
    <ul class="dev-list">
      <li><code>GET /.well-known/oauth-authorization-server</code> — RFC 8414 metadata.</li>
      <li><code>GET</code> / <code>POST /oauth/authorize</code> — login form (password mode) or IdP redirect (OIDC mode).</li>
      <li><code>POST /oauth/token</code> — authorization-code exchange and refresh-token rotation.</li>
    </ul>
    <p class="muted">
      Authorization Code + PKCE-S256 only; exact-match redirect URIs; 1-hour access
      tokens; 30-day rotating refresh tokens. See the
      <a href="#auth">Authentication</a> section for the full contract.
    </p>

    <p class="muted">
      <strong>Locked skills are invisible here.</strong> A skill locked by an admin or
      the <a href="#audit">security audit</a> is omitted from <code>list_plugins</code>
      and <code>get_plugin</code> skill lists, and <code>get_skill</code> /
      <code>get_skill_file</code> return "not found" for it — only the web UI shows it
      (flagged locked, read-only).
    </p>

    <p class="muted">
      <strong>Unchecked changes are readable only by their author.</strong> When the
      <a href="#audit">publish gate</a> is on, the content of a skill or agent whose
      change waits for the security check (or is held) is readable over MCP only by
      the user who made that change and by admins. For everyone else
      <code>get_skill</code>, <code>list_skill_files</code>, <code>get_skill_file</code>
      and <code>get_agent</code> return an error saying the change is waiting for the
      security check, and <code>get_plugin</code> lists the item without its
      description, marked <code>"pendingCheck": true</code>. Write tools keep working
      for everyone.
    </p>

    <p class="muted">
      <strong>Writes may not be live at once.</strong> When the
      <a href="#audit">publish gate</a> is on, a write tool saves the change and
      its result says "not published yet": the change goes live after the security
      check passes. Read tools return the saved content either way.
    </p>

    <h3>Tools</h3>
    <div class="tool-grid">
      <div v-for="t in tools" :key="t.name" class="tool" :class="`tool--${t.mode}`">
        <div class="tool-head">
          <code>{{ t.name }}</code>
          <span class="tool-mode">{{ t.mode }}</span>
        </div>
        <p>{{ t.desc }}</p>
      </div>
    </div>
  </section>
</template>

<style scoped>
.tool-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
  gap: 12px;
  margin-top: 12px;
}
.tool {
  border: 1px solid var(--border-soft);
  border-left-width: 3px;
  padding: 12px 14px;
  background: var(--bg-2);
}
.tool--read  { border-left-color: var(--blue); }
.tool--write { border-left-color: var(--accent); }

.tool-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 6px;
}
.tool-head code {
  font-family: var(--mono);
  font-size: 13px;
  color: var(--text);
}
.tool-mode {
  font-family: var(--mono);
  font-size: 10px;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  color: var(--text-soft);
  border: 1px solid var(--border);
  padding: 1px 6px;
  border-radius: 999px;
}
.tool p { margin: 0; font-size: 13px; color: var(--text-soft); line-height: 1.45; }
</style>
