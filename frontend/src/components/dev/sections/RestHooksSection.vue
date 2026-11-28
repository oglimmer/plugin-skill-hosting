<script setup lang="ts">
import Endpoint from '../Endpoint.vue'
</script>

<template>
  <div class="dev-subsection">
    <header class="section-head">
      <h2>Hook endpoints</h2>
      <p class="section-lede">
        A plugin can ship Claude Code hooks. They are the files of the plugin's
        <code>hooks/</code> folder: <code>hooks/hooks.json</code> is the hook config, the
        other files are the scripts it runs (<code>${CLAUDE_PLUGIN_ROOT}/hooks/…</code>).
        A hook runs a command on the machine of every user who installs the plugin, so
        the files reach git only after an admin reviewed and approved them.
      </p>
    </header>

    <aside class="callout">
      <h4>Rules</h4>
      <ul class="dev-list">
        <li><strong>Approval for every write</strong> — saving or deleting a file never publishes it, also not for an admin and also not through MCP. Git keeps the last approved files until an admin approves the new state.</li>
        <li><strong>One bundle</strong> — all files are approved together. The approve call names the <code>digest</code> of the state the admin reviewed; if any file changed since, nothing is approved (<code>409</code>).</li>
        <li><strong>Text only</strong> — UTF-8 without NUL bytes, at most 512 KB per file, 2 MB and 50 files per plugin. A file that starts with <code>#!</code> is published with mode <code>0755</code>.</li>
        <li><strong>hooks.json</strong> — a JSON object with <code>hooks</code> (event name → array of <code>{"matcher", "hooks": [...]}</code>) and an optional <code>description</code>. Each hook needs a <code>type</code>: <code>command</code> (with <code>command</code>), <code>prompt</code> or <code>agent</code> (with <code>prompt</code>), or <code>http</code> (with an https <code>url</code>).</li>
        <li><strong>Paths</strong> — relative to <code>hooks/</code>, segments of <code>A-Z a-z 0-9 _ . -</code>, at most 6 deep.</li>
        <li><strong>Only files of hooks/</strong> — every <code>${CLAUDE_PLUGIN_ROOT}</code>, <code>$CLAUDE_PLUGIN_ROOT</code> or <code>process.env.CLAUDE_PLUGIN_ROOT</code> in any hook file must continue with <code>/hooks/&lt;file&gt;</code>, without a <code>..</code> segment; a bare reference (an argument, <code>cd "$CLAUDE_PLUGIN_ROOT"</code>) is refused. In <code>.js</code>/<code>.ts</code> files a relative <code>import</code>, <code>export … from</code>, <code>import('…')</code> or <code>require('…')</code> must stay inside <code>hooks/</code>; absolute paths and <code>file:</code> URLs are refused, packages and <code>node:</code> builtins are allowed. Checked on every write and restore (<code>400</code>) and at approve (<code>409</code>), with the file, line and reference in the message.</li>
        <li><strong>userConfig is part of the bundle</strong> — a hook can run the plugin's settings, so while hooks are published <code>plugin.json</code> carries the <code>userConfig</code> approved with them. A userConfig change (<code>PUT /api/plugins/{name}</code>) is saved but keeps the hooks <code>pending</code> until an admin approves again; the <code>digest</code> covers it. A userConfig change cannot remove an option that <code>hooks.json</code> (live or published) or an MCP server url still references as <code>${user_config.KEY}</code> (<code>409</code>).</li>
        <li><strong>Declared settings only</strong> — every <code>${user_config.KEY}</code> in a string of <code>hooks.json</code> must name an option of the plugin's userConfig: checked on write and restore (<code>400</code>) and at approve (<code>409</code>). Scripts and modules are not searched for <code>CLAUDE_PLUGIN_OPTION_&lt;KEY&gt;</code>.</li>
        <li><strong>Version</strong> — bumped only on approve and withdraw: <strong>major</strong> when hooks are first published or withdrawn, <strong>minor</strong> for any other approved change.</li>
        <li><strong>Security scan</strong> — the audit model reads all hook files in full. The GET returns the verdict for the current <code>digest</code> in <code>audit</code> (absent when not scanned), plus <code>auditRequired</code>, <code>auditRunning</code> and <code>auditThreshold</code>. With <code>auditRequired</code>, approve needs a clean verdict, else <code>override: true</code>. A flagged verdict always needs the override. The scheduled sweep withdraws a flagged published bundle, unless an admin approved that state with an override.</li>
        <li><strong>History</strong> — each approve and withdraw is a version. A restore copies a version into the saved files; it is pending like any write.</li>
      </ul>
    </aside>

    <Endpoint
      method="GET"
      path="/api/plugins/{name}/hooks"
      summary="Read all hook files with their live and published text."
    >
      <template #response>
<pre>{
  "status":    "pending",     // none | approved | pending
  "digest":    "9f2c…",       // names the live state; send it to approve
  "published": true,          // git holds hook files now
  "userConfig": {             // set when the plugin has hook files
    "status":   "changed",    // unchanged | changed
    "approved": "{\"cmd\":{…}}", // JSON text published with the hooks; null when none are
    "live":     "{\"cmd\":{…}}"  // the saved userConfig (JSON text)
  },
  "files": [
    {
      "path":            "on-start.sh",
      "status":          "changed",   // approved | added | changed | deleted
      "content":         "#!/bin/sh\necho new\n",  // live text; absent when deleted
      "approvedContent": "#!/bin/sh\necho old\n",  // published text, when it differs
      "sizeBytes":       20,
      "executable":      true,
      "updatedAt":       "…",
      "updatedByName":   "alice",
      "approvedAt":      "…",
      "approvedByName":  "admin"
    }
  ]
}</pre>
        <p>
          <code>GET /api/plugins/{name}</code> includes a summary as
          <code>hooks: {"status", "files"}</code> when the plugin has hook files. Its
          <code>userConfig</code> is the saved value; <code>userConfigPendingHooksReview: true</code>
          says that <code>plugin.json</code> still carries the userConfig approved with the hooks.
        </p>
      </template>
    </Endpoint>

    <Endpoint
      method="PUT"
      path="/api/plugins/{name}/hooks/files/{path}"
      summary="Create or replace one hook file. It stays pending until an admin approves."
    >
      <template #request>
<pre>{ "content": "{\"hooks\": {\"SessionStart\": [...]}}" }</pre>
      </template>
      <template #response>
        <p><code>200 OK</code> with the hooks object (as <code>GET</code>).</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — invalid path, not text, too large, an invalid <code>hooks.json</code>, a reference to a file outside <code>hooks/</code>, or a <code>${user_config.KEY}</code> the userConfig does not declare</li>
          <li><code>404</code> — plugin not found</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="DELETE"
      path="/api/plugins/{name}/hooks/files/{path}"
      summary="Delete one hook file. A published file stays in git until the removal is approved."
    >
      <template #response>
        <p><code>200 OK</code> with the hooks object.</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>404</code> — plugin or file not found</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/hooks/approve"
      summary="Publish the reviewed state of all hook files. Admin-only; there is no MCP tool for this."
    >
      <template #request>
<pre>{ "digest": "9f2c…",    // from the GET you reviewed
  "override": false }   // true: approve although the scan is missing, failed or flagged it</pre>
      </template>
      <template #response>
        <p><code>200 OK</code> with the hooks object (<code>status: "approved"</code>).</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — no digest</li>
          <li><code>403</code> — caller is not an admin</li>
          <li><code>409</code> — the files or the userConfig changed since that GET, nothing is pending, a hook file references a file outside <code>hooks/</code>, <code>hooks.json</code> references an undeclared setting, or the scan blocks it and <code>override</code> is not set</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/hooks/withdraw"
      summary="Take every hook file out of git at once. Admin-only."
    >
      <template #response>
        <p>
          <code>200 OK</code> with the hooks object. The files stay saved and show as
          pending, so they can be approved again.
        </p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>403</code> — caller is not an admin</li>
          <li><code>409</code> — no hooks are published</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/hooks/audit"
      summary="Run the security scan of the saved hook files now. Admin-only; needs ANTHROPIC_API_KEY."
    >
      <template #response>
        <p><code>202 Accepted</code>. Poll the GET: <code>auditRunning</code> is true until the verdict is in.</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>400</code> — Claude API not configured</li>
          <li><code>403</code> — caller is not an admin</li>
        </ul>
      </template>
    </Endpoint>

    <Endpoint
      method="GET"
      path="/api/plugins/{name}/hooks/versions"
      summary="The hook history, newest first: one entry per approve, withdraw or withdraw by the scan."
    >
      <template #response>
<pre>[{ "seq": 2, "action": "approve", "pluginVersion": "1.1.0", "auditOverride": false,
   "createdAt": "…", "createdByName": "admin", "fileCount": 3, "sizeBytes": 2048 }]</pre>
        <p><code>GET …/hooks/versions/{seq}</code> returns one entry with its <code>files</code> (<code>path</code>, <code>content</code>).</p>
      </template>
    </Endpoint>

    <Endpoint
      method="POST"
      path="/api/plugins/{name}/hooks/versions/{seq}/restore"
      summary="Copy an approved version into the saved files. Files the version does not have are deleted. Nothing is published."
    >
      <template #response>
        <p><code>200 OK</code> with the hooks object, now pending.</p>
      </template>
      <template #errors>
        <ul class="dev-list">
          <li><code>404</code> — no such version</li>
          <li><code>409</code> — the version is a withdraw (it has no files)</li>
        </ul>
      </template>
    </Endpoint>
  </div>
</template>
