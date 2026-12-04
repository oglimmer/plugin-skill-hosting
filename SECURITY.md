# Security: login and access methods

This file describes how users and clients sign in, and which credential works
on which endpoint. Code: `backend/internal/server/auth.go`,
`backend/internal/server/oauth.go`, `backend/internal/server/oidc.go`,
`backend/internal/config/config.go`.

## Sign-in modes

The server runs in exactly one mode, set by `AUTH_MODE`:

| `AUTH_MODE` | Sign-in | Endpoints |
|---|---|---|
| `password` (default, dev) | Email + password | `POST /api/auth/register`, `POST /api/auth/login` |
| `oidc` (production) | Google / OIDC redirect | `GET /api/auth/oidc/login`, `/callback`, `/logout` |

Both modes issue the same session token.

## Credentials

| Credential | How you get it | Lifetime | Revoked by |
|---|---|---|---|
| **Session token** (HS256 JWT) | Password or OIDC sign-in | 30 days | "Sign out everywhere" |
| **API token** (random, one per user, stored hashed) | Profile page, `POST /api/me/token/regenerate` | No expiry | Regenerating it |
| **OAuth access token** (JWT, `typ=mcp_access`) | OAuth 2.1 flow, see below | 1 hour | "Sign out everywhere" |
| **OAuth refresh token** (random, stored hashed, rotated on use) | OAuth 2.1 flow | 30 days | Use (rotation) or expiry |

"Sign out everywhere" (`POST /api/me/sessions/revoke`) bumps the user's
`token_version`. Every JWT carries this version as `ver`. A JWT with an old
version is refused.

Note: "sign out everywhere" does not delete OAuth refresh tokens. An MCP client
with a refresh token can get a new access token after the revoke.

## Where each credential works

| Endpoint | Session token | API token | OAuth access token |
|---|---|---|---|
| UI (token kept in browser `localStorage`) | yes | no | no |
| `/api/*` | yes (Bearer) | yes (Bearer or Basic), **plain-user rights only** | **refused** |
| `/mcp` | yes | yes | yes |
| `/git`, `/marketplace.json` | yes | yes (Basic: password = token) | **refused** |

- Bearer: `Authorization: Bearer <token>`.
- Basic: any username, the token as password.
- The OAuth access token is refused outside `/mcp` before any DB lookup.
- On `/api` the API token never has admin rights, also for an admin. It is
  also refused for token regenerate and "sign out everywhere". See "Why the
  API token has no admin rights" below.
- `/mcp` answers 401 with a `Bearer` challenge (OAuth discovery). `/git` and
  `/marketplace.json` answer 401 with a `Basic` challenge.

## What each channel can do

✅ = yes. ❌ = no. 🔒 = admin only. 🔑 = API column: session token only, the
API token gets 403.

| Action | UI | API | MCP |
|---|---|---|---|
| List or read plugins | ✅ | ✅ | ✅ `list_plugins`, `get_plugin` |
| Change a plugin | ✅ | ✅ | ✅ `update_plugin` |
| Create, delete or restore a plugin | ✅ | ✅ | ❌ |
| Read, create or change a skill | ✅ | ✅ | ✅ |
| Delete, move, import or restore a skill, see its versions, revert it | ✅ | ✅ | ❌ |
| List, read, write or delete skill files | ✅ | ✅ | ✅ |
| Patch a skill file (replace text) | ❌ | ❌ | ✅ `patch_skill_file` |
| Write many files at once, upload big files | ❌ | ❌ | ✅ `write_skill_files`, `create_skill_upload_url` |
| List agents and MCP servers | ✅ | ✅ | ✅ in `get_plugin` |
| Read, create or change an agent | ✅ | ✅ | ✅ |
| Delete an agent | ✅ | ✅ | ❌ |
| Create, change or delete an MCP server | ✅ | ✅ | ✅ |
| Read hooks, write or delete hook files | ✅ | ✅ | ✅ |
| Hook history and restore | ✅ | ✅ | ❌ |
| 🔒 Approve MCP servers or hooks, withdraw hooks | ✅ | ✅ 🔑 | ❌ (on purpose) |
| 🔒 Lock a skill or agent, approve one past the audit | ✅ | ✅ 🔑 | ❌ |
| 🔒 Run audits, see audit results | ✅ | ✅ 🔑 | ❌ |
| 🔒 Manage users (approve, reject, promote, delete) | ✅ | ✅ 🔑 | ❌ |
| 🔒 External git: status, reconcile | ✅ | ✅ 🔑 | ❌ |
| 🔒 External git: sync-out | ❌ | ✅ 🔑 | ❌ |
| Validate a skill, get a fix for a finding | ✅ | ✅ | ❌ |
| Own API token, sign out everywhere | ✅ | ✅ 🔑 | ❌ |
| Theme | ✅ | ✅ | ❌ |
| Get the marketplace install command | ✅ | – | ✅ `get_marketplace_url`, prompt `setup_marketplace` |

Approvals that publish to every installer (MCP servers, hooks) are REST-only on
purpose: a human admin act, never an MCP tool.

An admin's MCP server write is published at once only with the session token.
With the API token or over MCP it is saved as pending and waits for an approve.

## Why the API token has no admin rights

The API token leaves the browser. It is in every marketplace URL, in the
client's saved marketplace config, and the MCP tool `get_marketplace_url`
returns it to the calling Claude. A Claude that follows injected instructions
could then call `/api` with it. So on `/api` the server treats the API token as
a plain user (`authMiddleware` clears the admin flag), and refuses it for token
regenerate and "sign out everywhere" (`requireSessionMiddleware`). Admin acts
need the browser session. On `/mcp` the token keeps the user's rights, but MCP
has no admin tools.

## OAuth 2.1 for MCP clients

OAuth is on only when `MCPOAuthClientID` is set.

1. The client finds the server through
   `/.well-known/oauth-authorization-server` and
   `/.well-known/oauth-protected-resource[/mcp]`.
2. The client opens `GET /oauth/authorize`. PKCE with `S256` is required. The
   redirect URI must pass the allow-list.
3. The user signs in:
   - `password` mode: a login form served by the backend (email + password).
   - `oidc` mode: redirect to the OIDC provider. The pending request lives
     10 minutes.
4. The auth code lives 10 minutes. The client swaps it at `POST /oauth/token`.
5. Grant types: `authorization_code`, `refresh_token`.

There is one fixed, confidential client: `MCPOAuthClientID` + client secret
(`client_secret_basic` or `client_secret_post`). Dynamic client registration
is not offered.

Expired OAuth rows (pending, codes, refresh tokens) are deleted every hour.

## Account state

- New accounts may need admin approval. A pending or rejected user gets 403
  everywhere except `GET /api/me` and `PUT /api/me/theme`.
- A refresh is refused when the account is not approved.
- Admin-only routes check `is_admin` on top of approval.
- In `oidc` mode, `AllowedGoogleWorkspaceDomains` limits which Google
  Workspace domains may sign in.

## Rate limits (per client IP)

| Endpoints | Limit |
|---|---|
| `/api/auth/*` (sign-in) | 60 / min |
| `/oauth/authorize`, `/oauth/token` | 60 / min |
| `/api/me/token/regenerate`, `/api/me/sessions/revoke` | 20 / min |
| `/api/uploads/skill-files/{token}` (the link is the credential) | 30 / min |

## Other credentials

- `/metrics` uses its own `MetricsToken`.
- `POST /api/uploads/skill-files/{token}`: one-time upload link made by the MCP
  tool `create_skill_upload_url`. The link itself is the credential.
