# Plugin Marketplace Hosting

A self-hosted, **token-gated** Claude Code plugin marketplace built for **organizations to share and collaborate on plugins and skills**. Instead of every engineer collecting their own private skills, your team publishes them to a shared marketplace that any Claude Code user in the org can install with one command:

```
/plugin marketplace add https://_:<api-token>@your-host/marketplace.json
```

Anyone in the organization can sign in, create a plugin, author skills via the web UI (or via MCP from inside Claude), and the moment they hit save the new version is available to every other user's Claude Code — no review queue, no packaging step, no redeploy. The model is deliberately collaborative: plugins are visible to everyone, skill edit history is preserved, and soft-deletes mean nothing is ever truly lost.

The same per-user token also unlocks a built-in **MCP server** at `/mcp` so Claude (or any MCP-aware client) can read plugins and create / modify skills directly — useful for evolving a shared skill from inside an editing session instead of bouncing back to the web UI.

Every endpoint that exposes plugin data — `marketplace.json`, the git smart-HTTP repos, `/mcp`, and the read APIs — requires a valid token. The token is generated per user and shown on the front page. Anyone holding the token can clone repos, drive the MCP server, and read the marketplace as that user, so distribute it like any other org credential.

## How it works

When a Claude Code user adds a marketplace, two things happen:

1. **`GET /marketplace.json`** — Claude Code fetches a JSON file describing all plugins. This service generates that JSON from Postgres on every request. Each plugin entry has a `source` pointing at a git URL hosted by this same service.

2. **`git clone /git/<plugin-name>.git`** — when the user installs or updates a plugin, Claude Code clones the bare git repo served by the backend. The repo contains:
   - `.claude-plugin/plugin.json` — plugin manifest
   - `skills/<skill-name>/SKILL.md` — one file per skill, with YAML frontmatter
   - `skills/<skill-name>/{scripts,references,assets}/…` — optional supporting files for multi-file skills
   - `agents/<agent-name>.md` — one file per plugin agent (subagent); Claude Code exposes it as the agent type `<plugin>:<agent-name>`
   - `.mcp.json` — the plugin's remote MCP servers (only when it has any); Claude Code configures them when the plugin is installed
   - `README.md`

The backend keeps Postgres as the source of truth. Whenever you create, edit, or delete a plugin/skill via the API (or via MCP), it **materialises** the plugin into a working tree (seeded from the existing bare history when present), commits, and fast-forward pushes to a bare repo on disk under `/data/repos/<plugin>.git`. That bare repo is served via git smart HTTP using [`gitkit`](https://github.com/sosedoff/gitkit). The backend only lets clone/fetch requests through to it (`info/refs?service=git-upload-pack` and `git-upload-pack`); every push and any other git path is refused with 403.

Independently, **`/mcp`** exposes a Model Context Protocol server (Streamable HTTP transport) bound to the same per-user token. Tools cover read-only access to plugins and full create/update access to skills and their supporting files — every write goes through the same materialise-and-commit pipeline, so MCP edits show up in the git repo and the marketplace immediately. See [§MCP server](#mcp-server) below.

Plugin and skill versions are managed automatically: the first plugin a user creates starts at `0.1.0`, every subsequent plugin starts at `1.0.0`, and edits bump major / minor / patch based on the kind of change (the plugin's first skill → patch, so a client that installed the still-empty plugin gets it; any later skill add or delete → major; large body edits → minor; small edits and file uploads → patch). Anything else that changes what git serves bumps too, because Claude Code only pulls a plugin again when its version changes: locking a skill or agent (manually or by the security audit) bumps the major like a delete, unlocking it the major like an add, and publishing a change the [audit gate](#skill-security-audit-optional) held back bumps the patch at the moment it goes live. Deletes are **soft** — both plugins and skills can be restored — and a restored plugin keeps its git history (the bare repo is set aside, unserved, while the plugin is deleted) and bumps the patch, so existing clones simply pull it again. Every skill edit snapshots the description, body, and file tree into a versions table so you can revert to any earlier point.

## Stack

- **Backend**: Go 1.26 + chi + lib/pq + JWT (golang-jwt) + bcrypt + gitkit + the official [`modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk) for the MCP server
- **Frontend**: Vue 3 + Vite + Pinia + vue-router (TypeScript)
- **Database**: Postgres 16
- **Reverse proxy**: nginx (in the frontend container) — proxies `/api`, `/git`, `/mcp`, `/marketplace.json` to the backend
- **Optional**: an `ANTHROPIC_API_KEY` enables the in-app skill validator (POST `/api/skills/validate`) which runs a skill body through the Anthropic API for static review, and powers the scheduled [skill security audit](#skill-security-audit-optional)

## Authentication

The backend supports two **sign-in** modes, picked at startup via `AUTH_MODE`:

- `password` (default): the built-in email/username/password flow with bcrypt + JWT. **Development only.**
- `oidc`: server-side OpenID Connect Authorization Code flow. Users are auto-provisioned in the local `users` table on first login (matched by `(issuer, sub)`, then by verified `email`).

> [!IMPORTANT]
> **`password` mode is for local development only. All production deployments MUST set `AUTH_MODE=oidc`.**
>
> The built-in password flow deliberately omits hardening that a public deployment requires — there is no login rate limiting / brute-force protection, no account lockout, and self-service registration (`/auth/register`) is open to anyone who can reach the server. It exists so the stack runs end-to-end on a laptop without standing up an IdP. Running it on a public, internet-facing instance is unsupported and unsafe. The backend logs a startup `WARN` when it boots in `password` mode as a reminder.
>
> Note: this dev-vs-prod split covers the *password sign-in flow only*. The session/token layer that both modes share (the 30-day browser JWT, the long-lived API token, the OAuth/MCP path) has its own hardening backlog tracked in [`docs/security-hardening-plan.md`](docs/security-hardening-plan.md).

Inside the SPA, sessions ride on a JWT in `localStorage` sent as `Authorization: Bearer <jwt>`.

In addition, every user is issued a long-lived **API token** at registration. This token gates `/marketplace.json`, `/git/<plugin>.git/...`, `/mcp`, and the read-only plugin APIs. It is accepted via:

- `Authorization: Bearer <api-token>` — for API calls and MCP calls
- HTTP Basic Auth where the **password** is the token (username can be anything, e.g. `_`) — for `git clone` and Claude Code's marketplace fetch

Unauthenticated `/marketplace.json` and `/git/...` answer with `WWW-Authenticate: Basic` so `git clone` and `curl` prompt for credentials. Unauthenticated `/mcp` answers with `WWW-Authenticate: Bearer realm="plugin-marketplace"` so MCP clients pick the bearer flow rather than fall back to OAuth discovery.

The token is shown on the home page after sign-in and can be regenerated from there.

The frontend calls `GET /api/auth/config` on load to learn which sign-in mode is active and renders either the password form or the "Sign in with SSO" button.

### OIDC config

Set on the backend container:

| Var | Required | Default |
| --- | --- | --- |
| `AUTH_MODE` | yes (set to `oidc`) | `password` |
| `OIDC_ISSUER_URL` | yes | — |
| `OIDC_CLIENT_ID` | yes | — |
| `OIDC_CLIENT_SECRET` | yes | — |
| `OIDC_REDIRECT_URL` | no | `${PUBLIC_BASE_URL}/api/auth/oidc/callback` |
| `OIDC_SCOPES` | no | `openid email profile` |
| `OIDC_GOOGLE_WORKSPACE_DOMAINS` | no | — |

Register `${PUBLIC_BASE_URL}/api/auth/oidc/callback` as an allowed redirect URI in your IdP. After a successful exchange the backend redirects the browser to `${PUBLIC_BASE_URL}/auth/callback#token=…&user=…` (the SPA reads the hash and stores the session).

### Google Workspace restriction

When the IdP is Google, you can pin sign-in to one or more Google Workspace domains via `OIDC_GOOGLE_WORKSPACE_DOMAINS` (comma-separated, e.g. `yourcompany.com,subsidiary.com`). The check has two parts:

- **UI hint** — if exactly one domain is configured, the backend appends `hd=<domain>` to the Google authorisation URL so the account chooser pre-filters to that workspace. With multiple domains the hint is omitted (Google only honours a single value); backend validation still applies.
- **Authoritative check** — after the ID token is verified, the backend reads the `hd` claim and rejects sign-ins whose domain is not in the allowlist. Rejections respond `HTTP 401` with `{"error":"workspace domain not allowed"}` and write a `WARN` audit log line containing the rejected `hd`, email, sub, and issuer. The error message is intentionally generic and does not leak the configured domains.

If the list is empty, no restriction is applied and a startup warning is logged. The check is also a no-op for non-Google issuers, so generic OIDC providers (Keycloak, Auth0 dev tenants, etc.) used for local testing are unaffected.

### OAuth 2.1 for MCP (optional)

Some MCP clients — Claude.ai's remote MCP connector being the headline one — don't accept a static bearer header; they perform OAuth discovery and run an Authorization Code + PKCE flow. To support those clients, the backend can expose an OAuth 2.1 authorization server scoped to `/mcp`. It's disabled by default; set the two client-credential vars to turn it on:

| Var | Required | Default |
| --- | --- | --- |
| `MCP_OAUTH_CLIENT_ID` | yes (enables OAuth) | — |
| `MCP_OAUTH_CLIENT_SECRET` | yes (enables OAuth) | — |
| `MCP_OAUTH_REDIRECT_URIS` | no | `https://claude.ai/api/mcp/auth_callback` |

When enabled, these endpoints come online:

- `GET /.well-known/oauth-authorization-server` — RFC 8414 metadata document so clients can discover the rest.
- `GET /.well-known/oauth-protected-resource` (and the `/mcp`-suffixed variant) — RFC 9728 metadata naming the authorization server that protects `/mcp`. The `/mcp` 401 challenge points clients here.
- `GET /oauth/authorize` and `POST /oauth/authorize` — the authorization endpoint. In `AUTH_MODE=password` it renders a built-in login form; in `AUTH_MODE=oidc` it redirects through the configured OIDC provider and resumes once the user is back.
- `POST /oauth/token` — exchanges an authorization code for an access + refresh token, and rotates refresh tokens.

The flow is OAuth 2.1 strict:

- **PKCE with S256 is required** — `plain` and unencoded challenges are rejected.
- **`redirect_uri` must be an exact match** against `MCP_OAUTH_REDIRECT_URIS` (no prefix or wildcard matching).
- **Confidential client only** — a single client is configured per deployment via the env vars; there is no Dynamic Client Registration. The client must authenticate at the token endpoint via HTTP Basic or `client_secret_post`.
- **Tokens** — access tokens are HS256 JWTs valid for 1 hour (signed with the same `JWT_SECRET` as session tokens). They carry a `typ: mcp_access` claim that confines them to the `/mcp` endpoint: the regular `/api` and `/git`/`marketplace.json` gates reject them, so a Claude-held OAuth token can't be replayed against the API (e.g. to regenerate the user's long-lived API token). Refresh tokens are opaque, valid for 30 days, and rotated on each use. Both auth codes and refresh tokens are stored as SHA-256 hashes; a background sweep deletes expired rows every hour.
- **User status is enforced at issuance and on refresh** — pending or rejected users are turned away with `access_denied` / `invalid_grant`.

Once the env vars are set, point a Claude.ai remote MCP connector at `https://<your-host>/mcp` and it will discover the OAuth endpoints automatically — no token to paste. Existing static-bearer clients continue to work unchanged.

## MCP server

`/mcp` is a Streamable HTTP MCP endpoint authenticated by the same per-user API token. The home page renders a copy-paste setup card with the token pre-filled. The server announces itself as `plugin-skill-hosting`; the MCP server name your client uses is up to you (the home page suggests `MARKETPLACE_NAME`).

For MCP clients that prefer OAuth discovery over a static bearer header (Claude.ai's connector being the main one), see [§OAuth 2.1 for MCP](#oauth-21-for-mcp-optional) above.

One-line install for Claude Code:

```
claude mcp add --transport http <server-name> https://your-host/mcp \
  -H "Authorization: Bearer <api-token>"
```

JSON config snippet for Claude Desktop and other MCP clients (paste under `mcpServers`):

```json
{
  "mcpServers": {
    "<server-name>": {
      "type": "http",
      "url": "https://your-host/mcp",
      "headers": { "Authorization": "Bearer <api-token>" }
    }
  }
}
```

Tools exposed:

| Tool | Mode | Purpose |
| --- | --- | --- |
| `list_plugins` | read | List all active plugins |
| `get_plugin` | read | Plugin metadata (incl. display name, author, keywords, the saved `userConfig`) + skill list + agent list + MCP servers (name, type, url) + hooks summary; `userConfigPendingHooksReview: true` while `plugin.json` still carries the `userConfig` approved with the hooks |
| `update_plugin` | write | Change a plugin's metadata: description, display name, author (name, email, url), homepage, license, keywords, `userConfig`. Owner or admin only; fields left out keep their value. On a plugin with published hooks a `userConfig` change is saved but held for the hooks review, and the result says so |
| `get_skill` | read | A skill's description, SKILL.md body, and file list |
| `list_skill_files` | read | Paths + sizes of supporting files |
| `get_skill_file` | read | One file's content; binary returned as base64 |
| `create_skill` | write | Add a new skill to a plugin |
| `update_skill` | write | Replace a skill's description and body, and optionally its `extraFrontmatter` (e.g. `disable-model-invocation: true`) |
| `upsert_skill_file` | write | Create or overwrite a supporting file at the skill root or in any folder (conventionally `scripts/`, `references/`, `assets/`); `SKILL.md` is reserved |
| `delete_skill_file` | write | Remove a supporting file from a skill (kept in version history) |
| `get_agent` | read | A plugin agent's description, system prompt, model, tools, and further frontmatter |
| `create_agent` | write | Add a new agent (subagent) to a plugin, published as `agents/<name>.md` |
| `update_agent` | write | Replace an agent's description and system prompt; optionally its model, tools, and further frontmatter |
| `create_mcp_server` | write | Add a remote MCP server (http/sse, https URL) to a plugin; published in `.mcp.json` only after an admin approves it in the web UI (also when an admin calls the tool) |
| `update_mcp_server` | write | Replace an MCP server's url; optionally its type and description. A type/url change waits for admin approval (also when an admin calls the tool) |
| `delete_mcp_server` | write | Remove an MCP server permanently (plugin owner, admin, or its creator) |
| `get_hooks` | read | A plugin's hook files (its `hooks/` folder) with their status (approved, added, changed, deleted), and `userConfig` (`{status, approved, live}`, JSON text): the plugin settings reviewed with the hooks |
| `get_hook_file` | read | One hook file's live text, and the published text when it differs |
| `upsert_hook_file` | write | Create or replace a hook file (text only); always pending, also when an admin calls the tool. Refused when it runs or imports a file outside `hooks/` |
| `delete_hook_file` | write | Remove a hook file; a published file stays in git until an admin approves the removal |
| `get_marketplace_url` | read | The caller's personal marketplace URL and the `claude plugin marketplace add` command for it |

The server also exposes one prompt, `setup_marketplace`, which asks the client to call `get_marketplace_url` and run the command.

### Quick setup via MCP

Once the MCP server is connected (directly, or through an MCP portal that signs users in with OAuth), a user can skip the home page entirely: ask Claude Code to "set up the skills marketplace". Claude calls `get_marketplace_url` and runs the returned `claude plugin marketplace add '<url>'`. The marketplace URL and how it authenticates are unchanged — it is the same per-user URL the home page shows.

> [!NOTE]
> The URL carries the user's API token, so it ends up in the conversation transcript, and anyone holding an MCP session can obtain the long-lived API token through this tool. MCP sign-in is the same SSO that already shows the token on the home page, so this gives a legitimate user nothing new.

Plugins cannot be created or deleted over MCP (no `create_plugin` / `delete_plugin`; `update_plugin` only edits metadata), and **plugins, skills and agents cannot be deleted via MCP** — those deletes stay behind the web UI. Three things can be deleted over MCP: a skill's supporting file (`delete_skill_file`), a hook file (`delete_hook_file`, published only after an admin approves the removal) and a remote MCP server entry (`delete_mcp_server`, permanent). Every write tool runs the same code path as the corresponding REST handler: it bumps the plugin version, snapshots a new skill version row, and re-materialises the bare git repo, so changes are visible to `git clone` and `marketplace.json` immediately.

**Locked skills are invisible over MCP.** A skill locked by an admin or the [security audit](#skill-security-audit-optional) is omitted from `list_plugins` and `get_plugin` skill lists, and `get_skill` / `get_skill_file` return "not found" for it — only the web UI shows it (flagged locked, read-only).

**Unchecked changes are readable only by their author.** With the audit gate on (`AUDIT_ON_CHANGE=true`), a skill or agent whose change waits for the security check (or is held) is not published yet. Its content is readable over MCP only by the user who made that change (the item's last editor, or its creator if never edited) and by admins: `get_skill`, `list_skill_files`, `get_skill_file` and `get_agent` return the error `skill "<name>" has a change that is waiting for the security check and is not published yet; try again later` (or `agent "<name>" …`) to everyone else. `get_plugin` still lists the item by name, but for other users without its description (and an agent's model), marked `"pendingCheck": true`. Write tools keep working for every user and only report status, never the stored content. Once the change is published, everyone reads it again.

Behind a reverse proxy, the `/mcp` location needs response buffering off and long read/send timeouts because the MCP transport keeps a long-lived SSE GET stream open. Both `frontend/nginx.conf` (for Compose) and the helm chart's ingress annotations (`nginx.ingress.kubernetes.io/proxy-buffering`, `proxy-read-timeout`, `proxy-send-timeout`) already set those.

## External git mirror (optional)

The whole marketplace can be one-way mirrored to a single git repo on GitHub, GitLab, or any other server that speaks git-over-HTTPS. Each plugin lands at `plugins/<name>/` in the external repo; everything else (per-plugin clone URLs served from `/git/...`, marketplace.json, the database) keeps working as before. Sync is **outbound only**: edits made directly in the external repo are NOT pulled back into the marketplace and will be overwritten on the next push.

Set on the backend container:

| Var | Required | Default |
| --- | --- | --- |
| `EXTERNAL_GIT_REMOTE_URL` | yes (enables sync) | — |
| `EXTERNAL_GIT_TOKEN` | yes for HTTPS remotes | — |
| `EXTERNAL_GIT_BRANCH` | no | `main` |
| `EXTERNAL_GIT_USERNAME` | no | `oauth2` for GitLab remotes, `x-access-token` otherwise |
| `EXTERNAL_GIT_PROVIDER` | no | detected from host (`github` / `gitlab`) |

Mechanics:

- On startup the backend clones the remote into `/data/external/marketplace`. If the remote has no branch yet it initialises one with an initial commit.
- Every plugin create / update / restore re-renders `plugins/<name>/` in the clone, commits as `marketplace <marketplace@local>`, and pushes. Every plugin delete removes the subtree, commits, and pushes.
- A single mutex serialises all external-repo operations, so concurrent edits can't race on the working tree.
- Push rejections (remote moved between fetch and push) trigger one automatic refresh-and-retry. Other failures log a `WARN` and the internal materialize still succeeds — the database is the source of truth.
- The configured token is embedded in the URL only for fetch/push; `git remote -v` and log output use the credential-free URL (and a regex scrubs anything that slips through).

A GitHub-hosted mirror is the simplest case: create a private repo, generate a fine-grained PAT with `Contents: read & write` scoped to that repo, then point the backend at it:

```bash
EXTERNAL_GIT_REMOTE_URL=https://github.com/your-org/marketplace-mirror.git \
EXTERNAL_GIT_TOKEN=ghp_xxx \
docker compose up
```

#### GitLab.com

GitLab works the same way. Steps for a GitLab.com mirror:

1. Create an empty project, e.g. `your-group/marketplace-mirror`. Subgroups work too (`your-group/sub/marketplace-mirror`).
2. Create the identity that pushes. Use a **service account** (Group → Settings → Service accounts). It works on every tier, including Free, and its token can be set to never expire.
   - On Premium / Ultimate a project or group access token also works. Note that those tokens always expire (365 days max).
   - Personal access tokens also work, but they always expire and are tied to a person.
   - Deploy tokens do **not** work: they cannot push.
3. Add the service account to the project with the **Maintainer** role. GitLab protects the default branch by default, and only Maintainers can push to a protected branch. With the Developer role every push is rejected. (Alternative: keep Developer and add the account to "Allowed to push and merge" under Settings → Repository → Protected branches.)
4. Create a token for the service account with the `write_repository` scope. To make it non-expiring, a group Owner must first clear "Require expiration dates for service accounts" in the group settings, then leave the expiry date empty.
5. Point the backend at the project:

   ```bash
   EXTERNAL_GIT_REMOTE_URL=https://gitlab.com/your-group/marketplace-mirror.git \
   EXTERNAL_GIT_TOKEN=glpat-xxx \
   docker compose up
   ```

Notes:

- The token username defaults to `oauth2` for GitLab remotes. GitLab.com accepts any non-empty username with a token, so an explicit `EXTERNAL_GIT_USERNAME` also works.
- Self-hosted GitLab is detected when a host label is `gitlab` (e.g. `gitlab.example.com`). For any other host name set `EXTERNAL_GIT_PROVIDER=gitlab`.
- **Token expiry breaks the sync quietly.** Push failures only log a `WARN`, and if the token is invalid at startup, sync is disabled for that process. If your token expires, put a renewal in the calendar and check the Git mirror admin page after each rotation.

#### Installing from the GitLab mirror

The generated `.claude-plugin/marketplace.json` points at the mirror repo, so users can run:

```
/plugin marketplace add https://gitlab.com/your-group/marketplace-mirror.git
```

Use the full URL; the `owner/repo` shorthand always means github.com.

For a **private** project, Claude Code runs git without prompts, so every user needs a stored git credential for gitlab.com before they add the marketplace. A token in an environment variable alone is not enough. Any git credential helper works (Git Credential Manager, the GitLab CLI, or on macOS the `osxkeychain` helper). Example with the macOS keychain, using a personal access token with `read_repository` as the password:

```bash
git config --global credential.helper osxkeychain
git ls-remote https://gitlab.com/your-group/marketplace-mirror.git   # enter username + token once; the helper stores them
```

Without a stored credential, `/plugin marketplace add` fails, and background auto-update fails without a visible message.

### One-shot bootstrap

When you enable the feature on an already-populated marketplace, `POST /api/external-git/sync-out` re-materializes every active plugin in the DB, which pushes each one's `plugins/<name>/` subtree to the external repo. Use it once to seed the remote. Idempotent. Returns `{ "syncedPlugins": [...], "errors": {...} }`. Requires an admin's session token: the API token never has admin rights (see `SECURITY.md`). Copy it from the browser after you sign in: dev tools, `localStorage.token`.

```bash
TOKEN=<an admin's session token>
curl -X POST -H "Authorization: Bearer $TOKEN" https://<your-host>/api/external-git/sync-out | jq
```

### Using the external repo as a standalone marketplace

If the external remote is hosted on **GitHub or GitLab**, the backend additionally writes a `.claude-plugin/marketplace.json` at the repo root on every push. The file lists every active plugin with a `github` (or `gitlab`) source pointing at its `plugins/<name>/` subdirectory, so the repo can be added to Claude Code directly without going through the marketplace server:

```
/plugin marketplace add https://github.com/<owner>/<repo>
/plugin install <plugin-name>
```

For a **private** repo, Claude Code will need credentials with read access — same as cloning the repo locally. The PAT used by the backend for sync is server-side only; it isn't shared with Claude Code clients.

For other git hosts (self-hosted Gitea, Bitbucket, raw `git+ssh`), no `marketplace.json` is generated — Claude Code's marketplace schema doesn't currently support a generic "git URL + subpath" source type. You can still use the repo as a backup/audit trail; just install plugins via the marketplace server's URL as before.

## Skill security audit (optional)

A scheduled background job re-evaluates **every skill for harmful or malicious behavior** — data exfiltration, destructive actions, malicious code, credential harvesting, prompt injection, deception, and supply-chain risk — using the Anthropic API. It stores a risk verdict per skill, retains history, and emails configured recipients when a skill crosses a risk threshold. Admins review results in the web UI under `/audit`.

The job is **on by default** but is a no-op without `ANTHROPIC_API_KEY` (it logs a warning and stays idle). Set `AUDIT_ENABLED=false` to turn it off entirely. Configure on the backend container:

| Var | Required | Default |
| --- | --- | --- |
| `AUDIT_ENABLED` | no (set to `false` to disable) | `true` |
| `AUDIT_INTERVAL` | no | `24h` (Go duration; `168h` = weekly) |
| `AUDIT_ON_CHANGE` | no (set to `true` to enable; needs `ANTHROPIC_API_KEY`, the server refuses to start without one) | `false` |
| `AUDIT_ALERT_THRESHOLD` | no | `70` (risk score 0–100) |
| `AUDIT_ALERT_EMAILS` | for alerts | — (comma-separated recipients) |
| `SMTP_HOST` | for email | — (empty disables email) |
| `SMTP_PORT` | no | `587` |
| `SMTP_USERNAME` | no | — (omit to skip SMTP AUTH) |
| `SMTP_PASSWORD` | no | — (supply via the application secret) |
| `SMTP_FROM` | for email | — |
| `SMTP_USE_TLS` | no | `true` (STARTTLS after connecting) |

Mechanics:

- One audit per skill, on `AUDIT_INTERVAL` (one Claude call, or several for a large skill — see below). On startup the sweep runs immediately only if the most recent stored audit is older than one interval (or none exists), so frequent restarts don't re-audit on every launch.
- **On-change auditing with a publish gate** (`AUDIT_ON_CHANGE=true`, off by default) checks a *single* skill or agent the moment it is created or changed — its `SKILL.md`, metadata, any attached file, a restore or a revert — and **publishes the change only after the check passes**. It is independent of `AUDIT_ENABLED`: you can run it with the scheduled sweep off, or both together. It needs `ANTHROPIC_API_KEY`: with `AUDIT_ON_CHANGE=true` and no key the server **refuses to start** (a gate that cannot check anything would otherwise publish every change unchecked). How the gate behaves:
  - The write request returns at once; the change is saved and marked `auditPending`. The check runs in the background.
  - Until the check passes, git, the external mirror, and so Claude Code keep the **last published version** (a brand-new item is simply absent). Everything else in the plugin publishes as usual.
  - A clean verdict publishes the change. A verdict at or above the threshold locks the item (see below), so harmful content never reaches git.
  - **Fail closed:** if the check itself fails (the model API is down, the reply cannot be parsed or has no valid `riskScore`), the change is **held** — it stays unpublished, `AUDIT_ALERT_EMAILS` gets one alert, and the check is retried every few minutes. An admin can publish a held change by hand (`POST …/audit-approve`, or "publish unchecked" on the plugin page). An API outage therefore pauses publishing of changed items until it ends.
  - **Held for an admin:** a change no automatic check can pass is held too, with the reason shown on the plugin page and the audit page, and it is *not* retried: a skill that contains a binary file (`contains binary files that cannot be checked: … — an admin must publish this change`; the text is still checked first, and flagged text is locked as usual), or one with more text than the audit reads (`too large to check automatically (N bytes of text) — an admin must publish this change`; no API call is made). It stays held until an admin publishes it or the content changes again.
  - A verdict only counts for the content it was started for: saving again while a check runs starts a new check, and the older verdict cannot publish the newer content.
  - Turning `AUDIT_ON_CHANGE` off publishes immediately again; anything still held is released at the next startup. A missing API key never releases anything (see above: the server does not start).
  - Version numbers still bump at save time, and **again (patch) when the change is published** — by a clean verdict or an admin approve. A client that updated between the save and the check got the save's version with the old content; the release bump makes it pull again.
  - An admin approve is bound to what the admin reviewed: a pending skill or agent carries `auditPendingToken` in its JSON (it changes with every content change), and `POST …/audit-approve` must send it back as `{"token": "…"}`. If the author saved again in between, the approve answers `409` and publishes nothing.
  - Over MCP, the content of an item with a pending or held change (`get_skill`, `list_skill_files`, `get_skill_file`, `get_agent`) is readable only by the user who made that change and by admins; everyone else gets a tool error saying the change waits for the security check (see [§MCP server](#mcp-server)).
- Each call scores the skill `0–100` (`low`/`medium`/`high`/`critical`), with threat categories, a one-line summary, and per-finding details. The server recomputes the level from the score, so the model can't under-report severity. The reply must be exactly one JSON object with a numeric `riskScore` between 0 and 100; anything else (no score, a string, out of range, two objects, trailing text) counts as a failed check, never as a clean one.
- The content under audit is untrusted: every piece of it (description, frontmatter, body, each file, agent fields) is wrapped in delimiters carrying a random per-request nonce, and the auditor is told that everything inside is data, and that text inside which addresses the auditor, claims a verdict or tries to close the delimiter is itself a sign of an attack. Content that contains the nonce fails the check.
- **Unlike the skill validator**, the audit sends supporting-file *contents* (scripts, references) to the model — malicious payloads typically hide there rather than in `SKILL.md`. All text is audited in full, nothing is cut: when a skill does not fit one request (about 150 KB of text), it is split over several requests, each with the skill's name, description and frontmatter, and a file larger than one request is sent in consecutive overlapping parts. The verdict is the highest score of all parts, findings are merged, and if any part fails the whole check fails. Above 2 MB of text per item the audit does not run (with the gate on, the change is held for an admin, see above). The requests of one item run one after another, and at most 3 audit requests run at once across the server. Note that this means skill file contents leave your infrastructure on each run.
- **The server decides what is binary**, not the uploader: a file whose bytes are valid UTF-8 without a NUL byte is stored and audited as text, even when it was uploaded as base64 with `isBinary=true` (REST, MCP and zip import alike; the published bytes are the same). Real binary files cannot be checked: they are listed by path and size, named in an `unchecked-binary` finding, and with the gate on a change that contains one is held for an admin.
- Skills scoring at or above `AUDIT_ALERT_THRESHOLD` trigger a single batched alert email per sweep. When SMTP is unconfigured (or no recipients are set) the alert is written to the logs instead, never dropped.
- A skill scoring at or above the threshold is also **auto-locked**: withdrawn from the git repo, the external mirror, and the MCP server, but kept visible (read-only, flagged locked) in the web UI. The lock bumps the plugin's major version, so clients that installed the skill drop it on their next update. An admin unlocks it with `DELETE /api/plugins/:name/skills/:skill/lock`, which acknowledges the finding so later sweeps won't re-lock it until the skill's content next changes — any change: body or metadata edit, supporting-file upload or delete (REST or MCP), restore, or revert. Admins can also lock a skill manually with `POST .../lock`. See [§API surface](#api-surface). Withdrawn from git means removed from the current tree (what a fresh clone or an update checks out); earlier commits keep it in the repository history, which anyone with clone access can still read, so a leaked secret must be rotated, not just deleted.
- The same signal is also published on `/metrics` for alerting that doesn't depend on SMTP: `psh_skill_audit_flagged_skills` (skills at/above the threshold as of the last sweep — alert on `> 0`), `psh_skill_audit_risk_score{plugin,skill,level}` (latest per-skill score, repopulated each sweep), and `psh_skill_audit_last_run_timestamp_seconds` (so a stalled sweep is detectable via `time() - metric > 2 * interval`).
- **Plugin agents are audited too**, on the same schedule and on change, with the same threshold, alert, and auto-lock. An agent has no supporting files, so the audit sends its frontmatter values (model, tools, further keys) and its system prompt body. In `GET /api/audit/results` an agent verdict has `"kind": "agent"` with `agentId` / `agentName`; on `/metrics` its `skill` label is `agent:<name>`.
- A failed audit for one skill (API error, unparseable output) is recorded with its error and skipped — the sweep continues. Overlapping sweeps are prevented; a manual trigger while one is running returns `409`.

Under Helm, set the `audit` and `smtp` blocks in `values.yaml`; `SMTP_PASSWORD` goes into the application secret alongside the other optional keys.

## Run locally with Docker Compose

```bash
cp .env.example .env
docker compose up --build
```

Then open <http://localhost:8080>:

1. Sign up — your API token is generated and shown on the home page
2. Create a plugin (e.g. `my-tools`)
3. Open it and add a skill (e.g. `summarize`) with a description and Markdown body
4. Copy the marketplace command from the home page — it includes your token, e.g.
   `/plugin marketplace add http://_:<token>@localhost:8080/marketplace.json`
5. From any Claude Code project run:
   ```
   /plugin marketplace add http://_:<token>@localhost:8080/marketplace.json
   /plugin install my-tools
   ```

Without the token, every `marketplace.json` and `/git/...` request gets a `401 Unauthorized`.

> **Note** — for Claude Code to clone from your host, the URL in `marketplace.json` must be reachable from the user's machine. For local testing, `http://localhost:8080` works only from your machine. For other users, set `PUBLIC_BASE_URL` in `.env` to a reachable URL (e.g. an ngrok tunnel or a public DNS name).

## Deploy to Kubernetes with Helm

A chart lives at [`helm/plugin-skill-hosting/`](helm/plugin-skill-hosting/README.md) — see its README for prerequisites, the full values reference, sealing the application secret, and ingress / PVC gotchas.

Two product-level points worth knowing before you read the chart docs:

- `publicBaseURL` must be **HTTPS** — Claude Code rejects `http://` plugin sources, and the URL is embedded in `marketplace.json`.
- The chart deploys backend + frontend + Postgres + ingress, but **does not create** the application `Secret` itself — you supply one out-of-band (plain `Secret`, `SealedSecret`, ExternalSecrets, …) named to match `psh.secretName`. Postgres can be turned off (`postgres.enabled=false`) to use an external DB; in that case `DATABASE_URL` belongs in that secret instead of `POSTGRES_PASSWORD`.

### Deploy via ArgoCD

A starter ArgoCD `Application` manifest lives at [`helm/argocd/plugin-skill-hosting-app.yaml`](helm/argocd/plugin-skill-hosting-app.yaml). It points at this repo's chart on `master`, sets `backend.image.tag=latest` / `frontend.image.tag=latest`, and is annotated for [argocd-image-updater](https://argocd-image-updater.readthedocs.io/) (digest strategy) so new pushes of `:latest` roll out automatically.

```bash
# Apply both Argo CD Applications and the SealedSecret in one go. The
# chart's Application syncs the workloads; the secret-only Application
# (prune=false) keeps the SealedSecret reconciled from git in the default
# namespace. The SealedSecret manifest itself is in this directory so the
# secret-only Application can find it.
kubectl apply -f helm/argocd/
```

On a fresh cluster both Applications register concurrently. The chart's pods may briefly `CrashLoopBackOff` until the secret-only Application creates the SealedSecret and the sealed-secrets controller materializes the underlying Secret — Argo CD self-heals from there.

### Build and push images

Images live at `ghcr.io/oglimmer/plugin-skill-hosting-{backend,frontend}`.

**Releasing a new version** — `oglimmer.sh release` bumps `frontend/package.json`, commits, creates an annotated git tag, and pushes both to `origin`. The tag push triggers the GitHub Actions `release` workflow (`.github/workflows/release.yml`), which builds multi-arch (`linux/amd64` + `linux/arm64`) images, pushes them to ghcr.io tagged as both `:v<version>` and `:latest`, and creates a GitHub Release with auto-generated notes.

```bash
./oglimmer.sh release            # interactive semver bump → tag → CI builds images
./oglimmer.sh release --bump minor  # non-interactive
```

**Local builds** push `:latest` directly to ghcr.io and optionally restart the in-cluster deployments. Authenticate once with a GitHub PAT that has `write:packages` scope:

```bash
echo YOUR_PAT | docker login ghcr.io -u oglimmer --password-stdin
```

Then use `oglimmer.sh` as before:

```bash
./oglimmer.sh build              # build + push both images, restart both deployments
./oglimmer.sh build -b           # backend only
./oglimmer.sh build -f --no-push # frontend, local only
```

Override the registry with `--registries my-registry.com` or `DEFAULT_REGISTRIES_ENV=...`.

## Run for development (no Docker)

Backend:
```bash
cd backend
# Need a Postgres running on localhost:5432 (db=marketplace, user=marketplace, pw=marketplace)
DATABASE_URL=postgres://marketplace:marketplace@localhost:5432/marketplace?sslmode=disable \
JWT_SECRET=dev-secret-please-32-chars-minimum \
DATA_DIR=./data \
PUBLIC_BASE_URL=http://localhost:8080 \
go run .
```

Frontend:
```bash
cd frontend
npm install
npm run dev    # http://localhost:5173 with proxy to backend
```

## Tests

Backend (pure unit tests, no DB needed):
```bash
cd backend && go test ./...
```

Frontend (Vitest + Testing Library, jsdom):
```bash
cd frontend && npm test           # one-shot
cd frontend && npm run test:watch # watch mode
```

## API surface

Public:
- `GET /api/auth/config` → `{ mode: "password" | "oidc", marketplaceName, defaultLicense }`
- `POST /api/auth/register` `{email, username, password}` → `{token, user}` *(only when `AUTH_MODE=password`)*
- `POST /api/auth/login` `{email, password}` → `{token, user}` *(only when `AUTH_MODE=password`)*
- `GET  /api/auth/oidc/login` → 302 to IdP *(only when `AUTH_MODE=oidc`)*
- `GET  /api/auth/oidc/callback` → 302 to `${PUBLIC_BASE_URL}/auth/callback#token=…&user=…` *(only when `AUTH_MODE=oidc`)*
- `GET  /healthz` — always `200 ok`; used by the liveness and startup probes
- `GET  /readyz` — `200 ok` when ready, `503 Rematerializing` while startup re-materialization is in progress; used by the readiness probe

Token-gated (Bearer JWT or API token; HTTP Basic with token as password is also accepted on the marketplace + git endpoints; Bearer-only on `/mcp`):

*Marketplace + git*
- `GET /marketplace.json` — the marketplace document. URLs inside embed the requesting user's token as Basic-Auth credentials so subsequent `git clone` works.
- `GET /git/<plugin>.git/info/refs?service=git-upload-pack`, `POST /git/<plugin>.git/git-upload-pack` — git smart HTTP (clone-only; push and all other paths get 403). On unauthenticated requests responds with `WWW-Authenticate: Basic` so `git clone` prompts.
- `POST/GET/DELETE /mcp` — Streamable HTTP MCP server. See [§MCP server](#mcp-server) for tools and config.

*User*
- `GET /api/me` — returns the user incl. `apiToken`
- `POST /api/me/token/regenerate` → `{ apiToken }` (invalidates the previous token)
- `GET /api/me/deleted-plugins` — soft-deleted plugins owned by the caller (drives the restore UI)

*Admin*
- `POST /api/external-git/sync-out` — re-materialize every DB plugin into the external repo (one-shot bootstrap when enabling sync on a populated DB)
- `GET /api/audit/results` — latest security-audit verdict per skill and agent (risk score, level, categories, findings), ordered by risk descending; also `gate` (publish gate on/off) and `pending` (changes saved but not published yet)
- `POST /api/audit/run` — trigger an on-demand audit sweep in the background (`202`; `409` if one is already running)

*Plugins*
- `GET /api/plugins` — list all active plugins
- `GET /api/plugins/:name` — plugin + its active skills; `userConfig` is the saved value, `userConfigPendingHooksReview` is `true` while `plugin.json` still carries the `userConfig` approved with the plugin's hooks
- `PUT /api/plugins/:name` — change the metadata (owner or admin); on a plugin with published hooks a `userConfig` change is saved but held for the hooks review (no bump until the approve)
- `POST /api/plugins` — version is assigned automatically (no `version` field needed)
- `DELETE /api/plugins/:name` — soft-delete (owner only); the bare repo stops being served and is kept aside under `/data/repos-deleted/<plugin-id>.git`
- `POST /api/plugins/:name/restore` — un-soft-delete (owner only); moves the kept repo back, re-materialises on top of its history, and bumps the patch version

*Skills*
- `POST /api/plugins/:name/skills` `{name, description, body, extraFrontmatter?}`
- `PUT  /api/plugins/:name/skills/:skill` `{description, body, extraFrontmatter?}` (omitting `extraFrontmatter` keeps the stored value)
- `DELETE /api/plugins/:name/skills/:skill` — soft-delete
- `POST /api/plugins/:name/skills/:skill/lock` `{reason?}` — lock a skill (admin only); withdraws it from git, the external mirror, and MCP while leaving it read-only in the UI, and bumps the plugin's major version so installed clients drop it. Auto-applied by the audit when a skill crosses the threshold. A locked skill rejects content writes with `403`, except that an admin may still **delete** it outright (removal can't republish withdrawn content). Withdrawn (here and for agents and hooks) means removed from the current tree; earlier commits still hold it in the git history.
- `DELETE /api/plugins/:name/skills/:skill/lock` — unlock a skill (admin only); restores it to git/MCP and bumps the plugin's major version; `409` if it is not locked. Unlocking an audit lock suppresses re-locking until the skill's content next changes (any edit, file change, restore or revert).
- `POST /api/plugins/:name/skills/:skill/audit-approve`, `POST /api/plugins/:name/agents/:agent/audit-approve` `{token}` — publish a pending or held change without a passed security check (admin only). `token` is the item's `auditPendingToken` as the admin saw it (skills and agents carry it in their JSON exactly while `auditPending` is true); only that content is published, with a patch bump. `400` if the body or token is missing or malformed, `409` if the content changed since it was reviewed (another token) or nothing is pending
- `GET /api/plugins/:name/agents`, `GET /api/plugins/:name/agents/:agent` — list / read plugin agents (subagents)
- `POST /api/plugins/:name/agents` `{name, description, body, model?, tools?, extraFrontmatter?}` — create an agent; published as `agents/<name>.md`
- `PUT /api/plugins/:name/agents/:agent` `{description, body, model?, tools?, extraFrontmatter?}` — update an agent (omitted optional fields keep their value)
- `DELETE /api/plugins/:name/agents/:agent` — delete an agent permanently (plugin owner, admin, or the agent's creator; admin only while locked)
- `POST` / `DELETE /api/plugins/:name/agents/:agent/lock` — lock / unlock an agent (admin only), same behavior as the skill lock
- `GET /api/plugins/:name/mcp-servers`, `GET /api/plugins/:name/mcp-servers/:server` — list / read the plugin's remote MCP servers
- `POST /api/plugins/:name/mcp-servers` `{name, type?, url, description?}` — add an MCP server (`type` `http` (default) or `sse`); published in `.mcp.json` at once when an admin adds it, otherwise after admin approval
- `PUT /api/plugins/:name/mcp-servers/:server` `{url, type?, description?}` — update an MCP server (omitted optional fields keep their value)
- `DELETE /api/plugins/:name/mcp-servers/:server` — delete an MCP server permanently (plugin owner, admin, or the server's creator)
- `POST /api/plugins/:name/mcp-servers/:server/approve` `{type, url}` — publish the server's current type/url in `.mcp.json` (admin only); `409` if the server changed since the admin loaded it, nothing is pending, or its url references a setting that is not declared or not published yet. Non-admin creates and type/url edits stay `pending` until then
- `GET /api/plugins/:name/hooks` — all hook files with their live and published text, the bundle `status` (`none` | `approved` | `pending`), the `digest` of the live state (files and `userConfig`), and, when the plugin has hook files, `userConfig: {status: "unchanged"|"changed", approved, live}` (JSON text; `approved` is `null` while no hooks are published)
- `PUT /api/plugins/:name/hooks/files/<path>` `{content}` — create or replace a hook file (text only; max 512 KB per file, 2 MB / 50 files per plugin). Never published by itself, also not for an admin. `400` when it runs or imports a file outside `hooks/` (see [§Hooks](#hooks))
- `DELETE /api/plugins/:name/hooks/files/<path>` — delete a hook file; a published one stays in git until the removal is approved
- `POST /api/plugins/:name/hooks/approve` `{digest, override?}` — publish the reviewed state of all hook files and the plugin's `userConfig` (admin only); `409` if any file or the `userConfig` changed since that state, nothing is pending, the mod module named in `hooks.json` is missing, a hook file runs or imports a file outside `hooks/`, or, unless `override` is `true`, the scan of that state flagged it or (only when the hooks audit is required, i.e. `AUDIT_ON_CHANGE=true`) is missing or failed
- `POST /api/plugins/:name/hooks/withdraw` — take every hook file out of git at once (admin only); the files stay saved as pending
- `POST /api/plugins/:name/hooks/audit` — run the security scan of the saved hook files now (admin only; needs `ANTHROPIC_API_KEY`); `202`
- `GET /api/plugins/:name/hooks/versions` — the hook history: one entry per approve, withdraw, or withdraw by the scan
- `GET /api/plugins/:name/hooks/versions/:seq` — one version, with the files it published
- `POST /api/plugins/:name/hooks/versions/:seq/restore` — copy an approved version into the saved files; the result is pending and needs a new approval
- `GET /api/plugins/:name/deleted-skills` — list soft-deleted skills for the restore UI
- `POST /api/plugins/:name/skills/:skill/restore` — un-soft-delete
- `GET /api/plugins/:name/skills/:skill/versions` — full edit history (newest first)
- `POST /api/plugins/:name/skills/:skill/revert/:version` — restore description + body + file tree from a snapshot

*Skill files (multi-file skills)*
- `GET /api/plugins/:name/skills/:skill/files` — list paths/sizes (no content)
- `GET /api/plugins/:name/skills/:skill/files/<path>` — fetch one file (binary as base64)
- `PUT /api/plugins/:name/skills/:skill/files/<path>` `{content, isBinary?}` — create or update; max 10 MB per file, 100 MB / 50 files per skill; the path may be a root file or sit in any folder (conventionally `scripts/`, `references/`, `assets/`), max 6 segments of `A-Z a-z 0-9 _ . -`, and `SKILL.md` is reserved
- `DELETE /api/plugins/:name/skills/:skill/files/<path>`

*Validator*
- `POST /api/skills/validate` `{description, body, files?}` — runs the skill through the Anthropic API for static review. Requires `ANTHROPIC_API_KEY` on the backend; controlled by `ANTHROPIC_MODEL` (default `claude-sonnet-4-6`).

## Plugin layout produced

For a plugin `my-tools` with two skills `foo` and `bar`:

```
my-tools/
├── .claude-plugin/
│   └── plugin.json          # name, displayName, description, version, author, homepage, license, keywords, userConfig, types
├── skills/
│   ├── foo/
│   │   └── SKILL.md         # frontmatter (name, description) + body
│   └── bar/
│       └── SKILL.md
└── README.md
```

A plugin can also ship **agents** (subagents). Each one is rendered to `agents/<name>.md` at the plugin root, and Claude Code exposes it as the agent type `<plugin>:<name>` (for example `subagent_type: "my-tools:worker"`):

```markdown
---
name: worker
description: When Claude should hand a task to this agent
model: opus            # optional: opus | sonnet | haiku | inherit | a model id
tools: Read, Edit      # optional: comma-separated allowlist; omit to inherit all tools
---

You are a worker. (The body is the agent's system prompt.)
```

Agents are managed on the plugin page ("agents" tab), through `/api/plugins/{name}/agents`, and through the MCP tools `get_agent` / `create_agent` / `update_agent`. Creating or deleting an agent bumps the plugin major; editing one bumps minor or patch. Unlike skills, agents have no version history and no soft-delete: a delete is permanent. Like skills, agents are covered by the security audit (scheduled and on-change) and can be locked by an admin or by the audit; a locked agent is withdrawn from git, the external mirror, and MCP. Withdrawn from git means removed from the current tree (what a fresh clone or an update checks out); earlier commits keep it in the repository history, which anyone with clone access can still read, so a leaked secret must be rotated, not just deleted.

`SKILL.md` shape:
```markdown
---
name: foo
description: One-line summary Claude uses to decide when to apply this skill
---

## Instructions

…body markdown…
```

Further frontmatter keys (`allowed-tools`, `model`, `license`, `metadata`, …) go into the skill's `extraFrontmatter`: raw YAML appended after `name` and `description`. Every line at column 0 must be a plain `key: value` entry or a comment, and `name`, `description` and **`hooks`** are refused (`400`): hooks reach users' machines only through the plugin's reviewed hooks bundle (see [§Hooks](#hooks)), the zip import refuses a `SKILL.md` that sets them too. A skill saved before this rule whose `extraFrontmatter` breaks it is withdrawn from git and the external mirror until it is edited (removed from the current tree; earlier commits keep it in the history); its API object then carries `"frontmatterInvalid": true` and a `frontmatterError`. The extra frontmatter is also part of what the security audit reads.

### MCP servers

A plugin can also ship **remote MCP servers**. All of them are rendered into one `.mcp.json` at the plugin root, so installing the plugin configures the servers in Claude Code. Users who must sign in to a server do so with OAuth through `/mcp` in Claude Code:

```json
{
  "mcpServers": {
    "example-server": {
      "type": "http",
      "url": "https://mcp.example.com/api/mcp"
    }
  }
}
```

Only remote servers are supported: `type` is `http` or `sse`, and `url` must be an absolute `https://` URL (plain `http://` only for `localhost` / `127.0.0.1` / `::1`, and never with credentials, a query string or a fragment in it). There are no stdio servers, because they would run a command on the machine of every user who installs the plugin, and no `headers` or `env`, because the file is published to git and must not hold secrets. The file is written only when the plugin has at least one server, with servers sorted by name; deleting the last server removes it. An optional description per server is shown in the web UI only.

**Settings in the url.** The url may use `${user_config.KEY}` in its path (Claude Code fills in the user's value; a sensitive option is allowed too, the reference does not forbid it), but only for an option the plugin's [settings](#plugin-settings-userconfig) declare: Claude Code drops a server that references an undeclared one. A save that references an undeclared option is refused with `400` ("add the setting first"); the approve checks again against the `plugin.json` that is published at that moment and refuses with `409` while the option is saved but still waits for the hooks review ("approve the plugin's hooks first"). An admin's create or edit in that state is saved pending instead of approved.

**Admin approval.** A URL can point at a server whose tool descriptions prompt-inject the Claude of every user who installs the plugin, and scanning a bare URL tells you nothing about that. So `.mcp.json` is rendered only from each server's **approved** type and url, which only an admin sets:

- A server created by a non-admin is saved as **pending** and left out of `.mcp.json` until an admin approves it.
- When a non-admin changes the type or url of an approved server, it becomes pending again and `.mcp.json` keeps the last approved values until an admin approves the change. Changing it back to the approved values ends the pending state. Description-only edits need no approval.
- A server an admin creates in the web UI or REST API, or a type/url an admin sets there, is approved at once. An admin edit that keeps any type or url not approved yet does not approve it, for example a description edit, or a type change that keeps someone else's pending url: use the approve action. Each field is checked on its own.
- Writes through the MCP tools are never approved at once, also not for an admin: the calling Claude may follow injected instructions, so approval stays a human act in the web UI.
- Admins approve on the plugin page ("approve" on the "mcp servers" tab) or with `POST /api/plugins/{name}/mcp-servers/{server}/approve` `{type, url}`. The body names the values the admin reviewed; if the server changed since, the request fails with `409`. There is deliberately **no MCP tool** for approving. To reject, delete the server or let its editor revert the change.
- Pending servers are listed in the "Waiting to publish" section of the admin audit page, and when SMTP and `AUDIT_ALERT_EMAILS` are configured the alert recipients get an email for each new pending type/url (otherwise it is only logged).

The plugin version is bumped only when `.mcp.json` actually changes: publishing or withdrawing a server bumps the major, changing a published type/url the minor. A pending edit or a description edit bumps nothing. A pending server never reaches git; a server that was published and is then deleted or changed is removed from the current tree (what a fresh clone or an update checks out); earlier commits keep it in the repository history, which anyone with clone access can still read, so a leaked secret must be rotated, not just deleted.

MCP servers are managed on the plugin page ("mcp servers" tab), through `/api/plugins/{name}/mcp-servers`, and through the MCP tools `create_mcp_server` / `update_mcp_server` / `delete_mcp_server` (`get_plugin` lists them with their `status`). Like agents, servers have no version history: a delete is permanent and is allowed for the plugin owner, an admin, or the server's creator.

### Plugin settings (`userConfig`)

A plugin can declare **settings** that Claude Code asks the user for when they enable the plugin. They are written to `plugin.json` as `userConfig`, in the order they were entered (the order Claude Code asks in). Edit them on the plugin page ("connect" tab → edit → settings), with `PUT /api/plugins/{name}` (`"userConfig": {...}`), or with the MCP tool `update_plugin`.

```json
"userConfig": {
  "apiUrl":   { "type": "string",  "title": "API URL", "description": "Where to send results", "default": "https://api.example.com" },
  "apiToken": { "type": "string",  "title": "API token", "description": "Your personal token", "sensitive": true },
  "retries":  { "type": "number",  "title": "Retries", "description": "How often to retry", "min": 0, "max": 5, "default": 2 },
  "verbose":  { "type": "boolean", "title": "Verbose", "description": "Log more", "default": false }
}
```

- Types: `string`, `number`, `boolean`, `directory`, `file`. `title` and `description` are required; optional are `required`, `default`, `options` (string choices), `multiple` (a list of strings), `sensitive`, `min`/`max` (numbers).
- The server checks every option strictly before it reaches git, because Claude Code does not load a plugin whose `userConfig` has an unknown or wrong field. Keys match `[A-Za-z_][A-Za-z0-9_]*` and must differ in more than case.
- An option with `options` needs a `default` that is one of them, or `required: true`. Titles, descriptions, choices, string defaults (and the display name) must not contain control, invisible or bidirectional-formatting characters (Unicode Cc and Cf, U+2028, U+2029; this includes the zero-width joiner of emoji sequences); errors name the option and field, not the text. These two rules apply when the `userConfig` changes: a stored one that breaks them can be sent back unchanged, but the first change has to fix it.
- An option that an MCP server url or `hooks.json` (saved or published) still references as `${user_config.KEY}` cannot be removed or renamed (`409`, naming the option and where it is used). A reference that was already dangling does not block other changes.
- A `sensitive` value is kept in the user's keychain by Claude Code and never reaches this server. A sensitive option cannot have a `default`: it would be public in git.
- How the values arrive: hooks read `$CLAUDE_PLUGIN_OPTION_<KEY>` (key in upper case); a mod module gets them as its `options`; MCP servers, skills, agents and exec-form hook `args` use `${user_config.KEY}`. A shell-form hook `command` cannot use `${user_config.KEY}` (Claude Code refuses it), so `hooks.json` with that is rejected. Every `${user_config.KEY}` in `hooks.json` and in an MCP server url must name a declared option.
- A `userConfig` change bumps the plugin minor; any other change to the published `plugin.json` (description, author, license, …) bumps the patch, so installed copies pick it up.
- **Reviewed with the hooks.** A hook can run a setting's value (`${user_config.KEY}` in exec-form `args`, `$CLAUDE_PLUGIN_OPTION_<KEY>` in a script, a mod's options filled with the defaults), so on a plugin with **published hooks** the `userConfig` is part of the reviewed hooks bundle. A change is saved (the plugin page, `GET /api/plugins/{name}` and `get_plugin` show the saved value, with `userConfigPendingHooksReview: true`), but `plugin.json` keeps the `userConfig` approved with the hooks, the hooks turn pending, and nothing is bumped until an admin approves the hooks again (that approve's bump covers it). The review on the "hooks" tab shows the settings diff. After a withdraw no hooks are published, so the saved `userConfig` is published again. A plugin without published hooks publishes `userConfig` changes at once, as above.

### Hooks

A plugin can also ship **Claude Code hooks**. They are the files of the plugin's `hooks/` folder: `hooks/hooks.json` is the hook config that Claude Code loads, the other files are the scripts it runs:

```json
{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [{ "type": "command", "command": "\"${CLAUDE_PLUGIN_ROOT}/hooks/on-start.sh\"" }]
      }
    ]
  }
}
```

A hook runs a command on the machine of every user who installs the plugin, so hooks are gated harder than anything else:

- **Every write is pending.** Saving or deleting a hook file never publishes it: not for a non-admin, not for an admin in the web UI or REST, not through MCP. Git keeps the last approved files meanwhile; a file that was never approved is left out.
- **One reviewed bundle.** An admin approves all hook files together on the plugin page ("hooks" tab), which shows the diff of every pending file. The approve call names the `digest` of the state the admin saw, so a file changed after the review is never approved unseen (`409`). There is deliberately no MCP tool for approving.
- **Withdraw.** An admin can take every hook file out of git at once (`POST .../hooks/withdraw`), for example when a hook turns out to be harmful. The files stay saved as pending. Withdrawn (here, by the scan, or by an approved removal) means removed from the current tree (what a fresh clone or an update checks out); earlier commits keep it in the repository history, which anyone with clone access can still read, so a leaked secret must be rotated, not just deleted.
- **Text only.** An admin has to be able to read what they approve: UTF-8 text, max 512 KB per file, 2 MB and 50 files per plugin. A file that starts with `#!` is published with mode `0755`. `hooks.json` is checked for the hook config shape (event → matcher groups → hooks of type `command`, `prompt`, `agent`, `http` or `mcp_tool`; `http` needs an https URL, `mcp_tool` a `server` and a `tool`).
- **Mod types.** A mod declares its `$.state` in a `.d.ts` file, named by `types` in `plugin.json`; Claude Code's validator refuses a mod whose state is not declared. Ship the file as a hook file and set the plugin's "mod types" (edit form, `"types"` in `PUT /api/plugins/{name}`, or `update_plugin`) to its path, e.g. `./hooks/band/types.d.ts`. `plugin.json` names it only once that hook file is published.
- **Only files of `hooks/`.** The rest of the plugin (skill scripts, say) can change without the hooks review, so hook files may only run and import files of `hooks/`. In every hook file, each `${CLAUDE_PLUGIN_ROOT}`, `$CLAUDE_PLUGIN_ROOT` or `process.env.CLAUDE_PLUGIN_ROOT` must continue with `/hooks/<file>` (the form `"${CLAUDE_PLUGIN_ROOT}"/hooks/x.sh` counts) and that path may not contain `..`; any other use of the variable (an argument, `cd "$CLAUDE_PLUGIN_ROOT"`, `${CLAUDE_PLUGIN_ROOT:-…}`) is refused, because its path cannot be checked. In `.js`, `.mjs`, `.cjs`, `.jsx`, `.ts`, `.mts`, `.cts` and `.tsx` files, a relative `import … from`, `export … from`, `import('…')` or `require('…')` must resolve inside `hooks/`; absolute paths, `file:` and other URL specifiers are refused, packages and `node:` builtins are allowed. Writes (REST, MCP, the import CLI) and restores are refused with `400`, approve with `409`, naming the file, line and reference; a bundle approved before this rule stays published until its next change. This guards the obvious cases only (a script can build a path at run time), so the security scan also treats running or importing anything outside `hooks/` as a finding. `${CLAUDE_PLUGIN_DATA}` is not affected.
- **userConfig.** The plugin's settings are reviewed with the hooks: while hooks are published, `plugin.json` carries the `userConfig` approved with them, and a changed `userConfig` keeps the hooks pending (see [§Plugin settings](#plugin-settings-userconfig)). The digest, the scan and the review cover it. Every `${user_config.KEY}` in a string of `hooks.json` must name an option of the saved `userConfig`: writes and restores are refused with `400`, approve with `409`. Scripts and modules are not searched for `$CLAUDE_PLUGIN_OPTION_<KEY>`.
- **Mods.** `hooks.json` may name a module: `{"hooks": {...}, "modules": ["./band/register.tsx"]}` (one path, relative to `hooks.json`; `.js`, `.mjs`, `.cjs`, `.jsx`, `.ts`, `.mts`, `.cts` or `.tsx`). That makes the plugin a [mod](https://code.claude.com/docs/en/plugins/mods/overview): Claude Code loads the module and the files it imports into every session and passes it the plugin's `userConfig` values. The module and its imports are hook files, so they go through the same review and scan. Approve is refused while the module named in `hooks.json` is not one of the hook files.
- Pending hooks are listed in the "Waiting to publish" section of the admin audit page, and when SMTP and `AUDIT_ALERT_EMAILS` are configured the alert recipients get an email when a plugin's hooks turn pending (once per review, not per file).

The plugin version is bumped only on approve and withdraw: the first publish and a withdraw bump the major, any other approved change (also a `userConfig`-only change) the minor.

**Security scan.** The security audit (same model and threshold as for skills) reads all hook files of a plugin as one bundle, in full, together with the plugin's `userConfig`; a bundle over 400 KB fails the scan instead of being cut. A verdict belongs to the digest of the exact state it read, so a `userConfig` change needs a new verdict. (Verdicts stored before the digest covered `userConfig` name the files alone: a plugin's current state shows as not scanned until its next scan.)

- With `AUDIT_ON_CHANGE=true`, each write schedules a scan of the saved files (one scan per burst of writes, about 20 s after the last one). The verdict and its findings show in the review on the "hooks" tab. Approve then needs a clean verdict for the reviewed digest. When the scan is missing, failed or flagged the state, the admin can still approve with an explicit override; it is recorded in the history.
- Without `AUDIT_ON_CHANGE`, an admin can start a scan with "scan now". A flagged verdict always needs the override.
- The scheduled sweep (`AUDIT_ENABLED=true`) also scans the published hooks of every plugin. A flagged bundle is withdrawn from git and the admins are alerted, unless an admin approved that exact state with an override.
- Hook verdicts are listed on the admin audit page next to skills and agents.

**History.** Every approve, withdraw and withdraw by the scan is one version (with the plugin version it made). An approve version keeps a copy of the files it published (its digest also covers the `userConfig`, which is not copied). The "hooks" tab lists the history; a version can be viewed and restored. A restore only changes the saved files, not the `userConfig`: they are pending and need a new approval.

## Importing an existing plugin

A small Go CLI at [`backend/cmd/import-plugin`](backend/cmd/import-plugin) uploads an on-disk plugin directory into a running marketplace via the REST API. It accepts any directory that follows the layout above — including the output of `git clone` against another instance — so it works for one-off migrations between servers or for seeding a fresh marketplace from a local checkout.

```bash
cd backend
go build -o import-plugin ./cmd/import-plugin

MARKETPLACE_URL=https://your-host \
MARKETPLACE_TOKEN=<copy-from-the-home-page> \
./import-plugin ./path/to/my-plugin
```

What it does:

1. Reads `<dir>/.claude-plugin/plugin.json` and `POST`s the metadata (name, display name, description, author with url, homepage, license, keywords, `userConfig`) to `/api/plugins`. The server assigns the version. Parts of the plugin it does not import (agents, `.mcp.json`, commands, output styles, LSP servers, …) are named in a warning.
2. For each `skills/<name>/` subdirectory, zips it in memory and `POST`s to `/api/plugins/{name}/skills/import` — the same endpoint the web UI's "Import skill" button uses, so the server handles SKILL.md parsing, supporting-file validation, binary detection, and the version snapshot.
3. Uploads every text file under `hooks/` to `PUT /api/plugins/{name}/hooks/files/<path>`, `hooks.json` last. When `plugin.json` names hook configs in its `hooks` field (a path, a list of paths, or an inline object), they are merged into one `hooks/hooks.json`; the merged config files are not uploaded again. A mod's `modules` entry is kept and its path rebased onto `hooks/` (a module outside `hooks/` is dropped with a warning). Binary files, and keys the marketplace does not support, are skipped with a warning. The hooks stay pending until an admin approves them.
4. The plugin's bare git repo is materialised after the last skill lands, so `git clone` and the marketplace feed pick up the new entry immediately.

The tool is intentionally not idempotent: if a plugin with the same name already exists, the create call fails with `409 plugin name already taken` and the importer aborts before touching any skills. Delete the existing plugin (or rename the incoming one) and re-run, or use `--hooks-only` to add hooks to it.

`--url` / `--token` flags override the env vars if both are set. `--hooks-only` skips the plugin create and the skills, and only uploads the hook files into a plugin that already exists.

## What this is *not*

- A SaaS product with clear tenant separation — it is a single-tenant sharing platform for one organization, with no isolation between users
- User/Password has no email verification, password reset as it's only for dev testing
- No SKILL.md frontmatter beyond `name` and `description` (no `allowed-tools`, `arguments`, etc.)
- A plugin may contain skills, agents, remote MCP servers and hooks only — no commands, output styles, or local (stdio) MCP servers as plugin contents. (This service also *exposes* its own MCP server at `/mcp` so clients can edit plugins; that is separate from the MCP servers a plugin ships.)
- The `import-plugin` CLI imports skills and hooks only; an `agents/` folder or `.mcp.json` in the source plugin is not imported.

Each of these is straightforward to add later — the data model and API leave room.

## Trying it without Docker, end-to-end smoke test

Once both backend and Postgres are running and you have a plugin called `my-tools` with one skill, you should be able to:

```bash
TOKEN=<copy-from-the-home-page>
curl -s -u _:$TOKEN http://localhost:8080/marketplace.json | jq .
git clone http://_:$TOKEN@localhost:8080/git/my-tools.git
ls my-tools/.claude-plugin/plugin.json my-tools/skills/*/SKILL.md
```

Without the token, both requests return `401 Unauthorized`.

If both work, Claude Code will be able to install the plugin via:

```
/plugin marketplace add http://_:$TOKEN@localhost:8080/marketplace.json
```
