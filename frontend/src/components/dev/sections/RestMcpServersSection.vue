<script setup lang="ts">
import Endpoint from '../Endpoint.vue'
</script>

<template>
  <div class="dev-subsection">
    <header class="section-head">
      <h2>MCP server endpoints</h2>
      <p class="section-lede">
        A plugin can ship remote MCP servers. All of a plugin's servers are published
        together as <code>.mcp.json</code> at the plugin root, so installing the plugin
        configures them in Claude Code. Users who need to sign in to a server do so with
        OAuth through <code>/mcp</code> in Claude Code. A server reaches
        <code>.mcp.json</code> only after an admin approves it.
      </p>
    </header>

    <aside class="callout">
      <h4>Rules</h4>
      <ul class="dev-list">
        <li><strong>Remote only</strong> — <code>type</code> is <code>http</code> (default) or <code>sse</code>. There are no stdio servers: they would run a command on every installing user's machine.</li>
        <li><strong>https URL</strong> — <code>url</code> must be an absolute <code>https://</code> URL; plain <code>http://</code> is accepted only for <code>localhost</code> / <code>127.0.0.1</code> / <code>::1</code>. Credentials, query strings and fragments are refused.</li>
        <li><strong>Settings references</strong> — the url may use <code>${user_config.KEY}</code> (in the path; not in the host), but only for an option the plugin's userConfig declares; anything else is refused with <code>400</code> ("add the setting first"). The approve also needs the option in the <em>published</em> <code>plugin.json</code>: while a new setting waits for the hooks review the approve is refused with <code>409</code> (and an admin's create or edit stays pending).</li>
        <li><strong>No headers, no env</strong> — the file is published to git, so it must not hold secrets.</li>
        <li><strong>Admin approval</strong> — <code>.mcp.json</code> is rendered only from each server's approved type/url. A non-admin's new server, or a non-admin's change of type/url, is <code>pending</code>: a new server is left out, a changed one keeps its last approved values. An admin's create, or a type/url an admin sets, is approved at once; an admin edit that keeps someone else's pending type/url does not approve it. Description edits need no approval.</li>
        <li><strong>Version</strong> — bumped only when <code>.mcp.json</code> changes: <strong>major</strong> when a server is published or withdrawn, <strong>minor</strong> when a published type/url changes.</li>
        <li><strong>No history</strong> — a delete is permanent.</li>
      </ul>
    </aside>

    <p>The published file, for a plugin with one server:</p>
<pre>{
  "mcpServers": {
    "example-server": {
      "type": "http",
      "url": "https://example-server.example.com/api/mcp"
    }
  }
}</pre>

    <Endpoint
      method="GET"
      path="/api/plugins/{name}/mcp-servers"
      summary="List a plugin's MCP servers, ordered by name."
    >
      <template #response>
        <p>
          <code>200 OK</code> with an array of MCP server objects. The same array is
          included as <code>mcpServers</code> in <code>GET /api/plugins/{name}</code>.
        </p>
      </template>
    </Endpoint>

    <Endpoint
      method="GET"
      path="/api/plugins/{name}/mcp-servers/{server}"
      summary="Read one MCP server."
    >
      <template #response>
<pre>{
  "id":            "…",
  "pluginId":      "…",
  "name":          "example-server",
  "type":          "http",
  "url":           "https://example-server.example.com/api/mcp",
  "description":   "CVE advisor",   // shown in the UI only, not published
  "status":        "pending",       // approved | pending
  "approvedType":  "http",          // the published snapshot; absent if never approved
  "approvedUrl":   "https://example-server.example.com/mcp",
  "approvedAt":    "…",
  "approvedByName": "admin",
  "createdAt":     "…",
  "updatedAt":     "…",
  "createdByName": "alice",
  "updatedByName": "alice"
}</pre>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>404</code> — plugin or server not found</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/mcp-servers"
      summary="Add an MCP server to a plugin. Pending until an admin approves it, unless an admin adds it."
    >
      <template #request>
<pre>{
  "name":        "example-server",                              // slug, required
  "type":        "http",                                     // optional: http (default) | sse
  "url":         "https://example-server.example.com/api/mcp",  // required
  "description": "CVE advisor"                               // optional
}</pre>
      </template>
      <template #response>
        <p><code>200 OK</code> with the created MCP server object.</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — invalid name, type or url, or the url references a setting the plugin does not declare</li>
          <li><code>404</code> — plugin not found</li>
          <li><code>409</code> — a server with that name already exists in the plugin</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="PUT"
      path="/api/plugins/{name}/mcp-servers/{server}"
      summary="Replace a server's url, type and description. The name cannot change."
    >
      <template #request>
<pre>{
  "url":         "...",   // required
  "type":        "sse",   // optional: omit to keep
  "description": "..."    // optional: omit to keep, "" to clear
}</pre>
      </template>
      <template #response>
        <p><code>200 OK</code> with the updated MCP server object.</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — validation failed (same rules as create)</li>
          <li><code>404</code> — plugin or server not found</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/mcp-servers/{server}/approve"
      summary="Publish the server's current type and url in .mcp.json. Admin-only; there is no MCP tool for this."
    >
      <template #request>
<pre>{
  "type": "http",                                     // the values you reviewed
  "url":  "https://example-server.example.com/api/mcp"
}</pre>
        <p>
          The body must name the type and url the admin reviewed. If the server was
          changed since, nothing is approved.
        </p>
      </template>
      <template #response>
        <p><code>200 OK</code> with the server object (<code>status: "approved"</code>).</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — body does not name a type and url</li>
          <li><code>403</code> — caller is not an admin</li>
          <li><code>404</code> — plugin or server not found</li>
          <li><code>409</code> — the server changed since it was loaded, nothing is pending, or the url references a setting that is not declared or not published yet (approve the plugin's hooks first)</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="DELETE"
      path="/api/plugins/{name}/mcp-servers/{server}"
      summary="Delete an MCP server permanently. Bumps the plugin major."
    >
      <template #response>
        <p>
          <code>204 No Content</code>. When it was the last published server,
          <code>.mcp.json</code> is removed from the repo.
        </p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>403</code> — caller is not the plugin owner, an admin, or the server's creator</li>
          <li><code>404</code> — plugin or server not found</li>
        </ul>
      </template>
    </Endpoint>
  </div>
</template>
