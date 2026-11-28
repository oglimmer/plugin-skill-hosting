import type {
  Agent,
  AgentInput,
  McpServer,
  McpServerInput,
  McpServerType,
  PluginHooks,
  HookVersion,
  AuthConfig,
  BackendBuildInfo,
  Plugin,
  Skill,
  SkillFile,
  SkillFileSummary,
  SkillVersion,
  User,
  UserSummary,
  ValidationReport,
  Finding,
  FindingFix,
  AuditResultsResponse,
  ExternalSyncStatus,
  ReconcileReport,
} from './types'

function token(): string | null {
  return localStorage.getItem('token')
}

// isJwtExpired decodes a JWT's payload and reports whether its `exp` claim is
// already in the past. Anything it can't confidently read as expired — a
// malformed token, a missing/non-numeric exp — returns false so the server
// stays the source of truth in ambiguous cases. This lets us treat a session
// as logged-out client-side before wasting a round-trip on a doomed request.
export function isJwtExpired(tok: string): boolean {
  const parts = tok.split('.')
  if (parts.length !== 3) return false
  try {
    const json = atob(parts[1].replace(/-/g, '+').replace(/_/g, '/'))
    const claims = JSON.parse(json) as { exp?: number }
    if (typeof claims.exp !== 'number') return false
    return claims.exp * 1000 <= Date.now()
  } catch {
    return false
  }
}

// ApiError carries the HTTP status alongside the message so callers can react
// to *what kind* of failure occurred — e.g. show a 404 error page for a
// missing plugin vs a 500 page for a server fault. Plain `errMsg(e)` still
// works on it since it extends Error.
export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
  }
}

// SLUG_RE mirrors the backend slug rule (app.go slugRe): a lowercase slug of
// 3–64 chars that starts and ends alphanumeric. Plain regex literal — no `u`/`v`
// flag — so it parses everywhere; the HTML `pattern` attribute is just a hint.
const SLUG_RE = /^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$/

// slugError returns a human-readable validation message for an invalid slug, or
// '' when the value is acceptable. Callers use it to give in-UI feedback before
// hitting the API, instead of relying on the browser's native pattern bubble.
export function slugError(value: string): string {
  if (SLUG_RE.test(value)) return ''
  return 'name must be a lowercase slug — 3–64 characters, letters/digits/hyphens, starting and ending with a letter or digit'
}

// MAX_DESCRIPTION_CHARS mirrors the Claude Code SDK's limit on the SKILL.md
// `description` frontmatter field. A skill over it is dropped from the
// marketplace sync without failing its plugin — it just silently never reaches
// users — so we stop it at the editor as well as in the API. String.length is
// the right counter here: it counts UTF-16 code units, exactly as the SDK does.
export const MAX_DESCRIPTION_CHARS = 1024

// descriptionError returns a human-readable validation message for a skill
// description, or '' when it is acceptable.
export function descriptionError(value: string): string {
  if (!value.trim()) return 'description is required'
  if (value.length > MAX_DESCRIPTION_CHARS) {
    return `description must be at most ${MAX_DESCRIPTION_CHARS} characters (currently ${value.length}) — the marketplace drops skills that exceed it`
  }
  return ''
}

export function errMsg(e: unknown, fallback = 'something went wrong'): string {
  if (e instanceof Error) return e.message || fallback
  if (typeof e === 'string') return e
  return fallback
}

// encodePath escapes each segment of a slash-separated file path.
function encodePath(path: string): string {
  return path.split('/').map(encodeURIComponent).join('/')
}

// errStatus pulls the HTTP status out of a caught error, or undefined if the
// failure didn't come from the API (e.g. a network error).
export function errStatus(e: unknown): number | undefined {
  return e instanceof ApiError ? e.status : undefined
}

async function request<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers = new Headers(opts.headers)
  headers.set('Content-Type', 'application/json')
  const t = token()
  if (t) {
    // Bail before the network call once the token is past its exp — the server
    // would only answer 401 anyway, and short-circuiting lets callers/guards
    // react to an expired session uniformly.
    if (isJwtExpired(t)) throw new ApiError(401, 'session expired')
    headers.set('Authorization', `Bearer ${t}`)
  }
  const res = await fetch(path, { ...opts, headers })
  if (!res.ok) {
    let msg = res.statusText
    try {
      const data = await res.json()
      if (data && data.error) msg = data.error
    } catch {}
    throw new ApiError(res.status, msg)
  }
  if (res.status === 204) return undefined as T
  return res.json() as Promise<T>
}

export const api = {
  version: () => request<BackendBuildInfo>('/api/version'),
  authConfig: () => request<AuthConfig>('/api/auth/config'),
  register: (email: string, username: string, password: string) =>
    request<{ token: string; user: User }>('/api/auth/register', {
      method: 'POST',
      body: JSON.stringify({ email, username, password }),
    }),
  login: (email: string, password: string) =>
    request<{ token: string; user: User }>('/api/auth/login', {
      method: 'POST',
      body: JSON.stringify({ email, password }),
    }),
  me: () => request<User>('/api/me'),
  setTheme: (theme: string) =>
    request<{ theme: string }>('/api/me/theme', {
      method: 'PUT',
      body: JSON.stringify({ theme }),
    }),
  regenerateToken: () =>
    request<{ apiToken: string }>('/api/me/token/regenerate', { method: 'POST' }),
  revokeSessions: () =>
    request<void>('/api/me/sessions/revoke', { method: 'POST' }),
  listUsers: () => request<UserSummary[]>('/api/users'),
  approveUser: (id: string) =>
    request<void>(`/api/users/${id}/approve`, { method: 'POST' }),
  rejectUser: (id: string) =>
    request<void>(`/api/users/${id}/reject`, { method: 'POST' }),
  deleteUser: (id: string) =>
    request<void>(`/api/users/${id}`, { method: 'DELETE' }),
  promoteUser: (id: string) =>
    request<void>(`/api/users/${id}/promote`, { method: 'POST' }),
  demoteUser: (id: string) =>
    request<void>(`/api/users/${id}/demote`, { method: 'POST' }),
  listAuditResults: () => request<AuditResultsResponse>('/api/audit/results'),
  runAudit: () => request<{ status: string }>('/api/audit/run', { method: 'POST' }),
  externalGitStatus: () => request<ExternalSyncStatus>('/api/external-git/status'),
  externalGitReconcile: () =>
    request<ReconcileReport>('/api/external-git/reconcile', { method: 'POST' }),
  listPlugins: () => request<Plugin[]>('/api/plugins'),
  getPlugin: (name: string) => request<Plugin>(`/api/plugins/${name}`),
  createPlugin: (data: Partial<Plugin>) =>
    request<Plugin>('/api/plugins', { method: 'POST', body: JSON.stringify(data) }),
  updatePlugin: (name: string, data: Partial<Plugin>) =>
    request<Plugin>(`/api/plugins/${name}`, { method: 'PUT', body: JSON.stringify(data) }),
  deletePlugin: (name: string) =>
    request<void>(`/api/plugins/${name}`, { method: 'DELETE' }),
  listDeletedPlugins: () => request<Plugin[]>('/api/me/deleted-plugins'),
  restorePlugin: (name: string) =>
    request<Plugin>(`/api/plugins/${name}/restore`, { method: 'POST' }),
  createSkill: (pluginName: string, data: Partial<Skill>) =>
    request<Skill>(`/api/plugins/${pluginName}/skills`, {
      method: 'POST',
      body: JSON.stringify(data),
    }),
  importSkill: async (pluginName: string, zip: File): Promise<Skill> => {
    const form = new FormData()
    form.append('file', zip)
    const headers = new Headers()
    const t = token()
    if (t) {
      if (isJwtExpired(t)) throw new ApiError(401, 'session expired')
      headers.set('Authorization', `Bearer ${t}`)
    }
    const res = await fetch(`/api/plugins/${pluginName}/skills/import`, {
      method: 'POST',
      headers,
      body: form,
    })
    if (!res.ok) {
      let msg = res.statusText
      try {
        const data = await res.json()
        if (data && data.error) msg = data.error
      } catch {}
      throw new ApiError(res.status, msg)
    }
    return res.json() as Promise<Skill>
  },
  updateSkill: (pluginName: string, skillName: string, data: Partial<Skill>) =>
    request<void>(`/api/plugins/${pluginName}/skills/${skillName}`, {
      method: 'PUT',
      body: JSON.stringify(data),
    }),
  deleteSkill: (pluginName: string, skillName: string) =>
    request<void>(`/api/plugins/${pluginName}/skills/${skillName}`, {
      method: 'DELETE',
    }),
  moveSkill: (pluginName: string, skillName: string, targetPlugin: string) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/move`, {
      method: 'POST',
      body: JSON.stringify({ targetPlugin }),
    }),
  // Admin-only. Locking withdraws the skill from git, the external mirror, and
  // MCP; unlocking restores it. The server returns the updated skill.
  lockSkill: (pluginName: string, skillName: string, reason: string) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/lock`, {
      method: 'POST',
      body: JSON.stringify({ reason }),
    }),
  unlockSkill: (pluginName: string, skillName: string) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/lock`, {
      method: 'DELETE',
    }),
  listDeletedSkills: (pluginName: string) =>
    request<Skill[]>(`/api/plugins/${pluginName}/deleted-skills`),
  restoreSkill: (pluginName: string, skillName: string) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/restore`, {
      method: 'POST',
    }),
  skillVersions: (pluginName: string, skillName: string) =>
    request<SkillVersion[]>(`/api/plugins/${pluginName}/skills/${skillName}/versions`),
  revertSkill: (pluginName: string, skillName: string, version: number) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/revert/${version}`, {
      method: 'POST',
    }),
  createAgent: (pluginName: string, data: AgentInput) =>
    request<Agent>(`/api/plugins/${pluginName}/agents`, {
      method: 'POST',
      body: JSON.stringify(data),
    }),
  updateAgent: (pluginName: string, agentName: string, data: AgentInput) =>
    request<Agent>(`/api/plugins/${pluginName}/agents/${agentName}`, {
      method: 'PUT',
      body: JSON.stringify(data),
    }),
  // Permanent: agents have no restore. The server allows it for the plugin
  // owner, an admin, or the agent's creator.
  deleteAgent: (pluginName: string, agentName: string) =>
    request<void>(`/api/plugins/${pluginName}/agents/${agentName}`, {
      method: 'DELETE',
    }),
  createMcpServer: (pluginName: string, data: McpServerInput) =>
    request<McpServer>(`/api/plugins/${pluginName}/mcp-servers`, {
      method: 'POST',
      body: JSON.stringify(data),
    }),
  updateMcpServer: (pluginName: string, serverName: string, data: McpServerInput) =>
    request<McpServer>(`/api/plugins/${pluginName}/mcp-servers/${serverName}`, {
      method: 'PUT',
      body: JSON.stringify(data),
    }),
  // Admin-only. `reviewed` is the type/url the admin looked at; the server
  // answers 409 if the server changed since, instead of approving unseen values.
  approveMcpServer: (pluginName: string, serverName: string, reviewed: { type: McpServerType; url: string }) =>
    request<McpServer>(`/api/plugins/${pluginName}/mcp-servers/${serverName}/approve`, {
      method: 'POST',
      body: JSON.stringify(reviewed),
    }),
  // Permanent, like deleteAgent: allowed for the plugin owner, an admin, or
  // the server's creator.
  deleteMcpServer: (pluginName: string, serverName: string) =>
    request<void>(`/api/plugins/${pluginName}/mcp-servers/${serverName}`, {
      method: 'DELETE',
    }),
  // Hooks. Saving or deleting a file never publishes it; approve (admin)
  // publishes the reviewed state, named by its digest (409 when it changed).
  getHooks: (pluginName: string) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks`),
  putHookFile: (pluginName: string, path: string, content: string) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks/files/${encodePath(path)}`, {
      method: 'PUT',
      body: JSON.stringify({ content }),
    }),
  deleteHookFile: (pluginName: string, path: string) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks/files/${encodePath(path)}`, {
      method: 'DELETE',
    }),
  // override: approve although the security scan of this digest is
  // missing, failed or flagged it (recorded in the history).
  approveHooks: (pluginName: string, digest: string, override = false) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks/approve`, {
      method: 'POST',
      body: JSON.stringify({ digest, override }),
    }),
  // Admin: scan the saved hook files now.
  runHooksAudit: (pluginName: string) =>
    request<{ status: string }>(`/api/plugins/${pluginName}/hooks/audit`, { method: 'POST' }),
  listHookVersions: (pluginName: string) =>
    request<HookVersion[]>(`/api/plugins/${pluginName}/hooks/versions`),
  getHookVersion: (pluginName: string, seq: number) =>
    request<HookVersion>(`/api/plugins/${pluginName}/hooks/versions/${seq}`),
  // Copies an approved version into the saved files. Pending: needs approval.
  restoreHookVersion: (pluginName: string, seq: number) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks/versions/${seq}/restore`, { method: 'POST' }),
  // Admin-only emergency switch: takes every hook file out of git.
  withdrawHooks: (pluginName: string) =>
    request<PluginHooks>(`/api/plugins/${pluginName}/hooks/withdraw`, {
      method: 'POST',
    }),
  // Admin-only override for the audit gate: publish a pending or held change
  // without a passed security check. `token` is the item's auditPendingToken
  // as the admin saw it: the server answers 409 when the pending content
  // changed since, so an approve never covers content the admin did not see.
  approveSkillAudit: (pluginName: string, skillName: string, token: string) =>
    request<Skill>(`/api/plugins/${pluginName}/skills/${skillName}/audit-approve`, {
      method: 'POST',
      body: JSON.stringify({ token }),
    }),
  approveAgentAudit: (pluginName: string, agentName: string, token: string) =>
    request<Agent>(`/api/plugins/${pluginName}/agents/${agentName}/audit-approve`, {
      method: 'POST',
      body: JSON.stringify({ token }),
    }),
  // Admin-only, same contract as lockSkill / unlockSkill.
  lockAgent: (pluginName: string, agentName: string, reason: string) =>
    request<Agent>(`/api/plugins/${pluginName}/agents/${agentName}/lock`, {
      method: 'POST',
      body: JSON.stringify({ reason }),
    }),
  unlockAgent: (pluginName: string, agentName: string) =>
    request<Agent>(`/api/plugins/${pluginName}/agents/${agentName}/lock`, {
      method: 'DELETE',
    }),
  validateSkill: (data: {
    pluginName?: string
    skillName?: string
    name: string
    description: string
    body: string
    files?: SkillFileSummary[]
  }) =>
    request<ValidationReport>(`/api/skills/validate`, {
      method: 'POST',
      body: JSON.stringify(data),
    }),
  fixFinding: (data: {
    pluginName?: string
    skillName?: string
    name: string
    description: string
    body: string
    extraFrontmatter?: string
    files?: SkillFileSummary[]
    finding: Finding
  }) =>
    request<FindingFix>(`/api/skills/finding-fix`, {
      method: 'POST',
      body: JSON.stringify(data),
    }),
  listSkillFiles: (pluginName: string, skillName: string) =>
    request<SkillFileSummary[]>(
      `/api/plugins/${pluginName}/skills/${skillName}/files`,
    ),
  getSkillFile: (pluginName: string, skillName: string, path: string) =>
    request<SkillFile>(
      `/api/plugins/${pluginName}/skills/${skillName}/files/${path}`,
    ),
  putSkillFile: (
    pluginName: string,
    skillName: string,
    path: string,
    data: { content: string; isBinary: boolean },
  ) =>
    request<SkillFile>(
      `/api/plugins/${pluginName}/skills/${skillName}/files/${path}`,
      { method: 'PUT', body: JSON.stringify(data) },
    ),
  deleteSkillFile: (pluginName: string, skillName: string, path: string) =>
    request<void>(
      `/api/plugins/${pluginName}/skills/${skillName}/files/${path}`,
      { method: 'DELETE' },
    ),
}
