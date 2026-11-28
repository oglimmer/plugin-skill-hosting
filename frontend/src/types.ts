export type UserStatus = 'approved' | 'pending' | 'rejected'

export interface User {
  id: string
  email: string
  username: string
  apiToken?: string
  status: UserStatus
  isAdmin: boolean
  // UI theme preference (see theme.ts). Server-persisted; may be absent on
  // legacy cached sessions, so treat it as optional client-side.
  theme?: string
}

export interface UserSummary {
  id: string
  username: string
  email: string
  status: UserStatus
  isAdmin: boolean
  createdAt: string
  approvedBy?: string
  approvedByName?: string
  approvedAt?: string
}

export interface Plugin {
  id: string
  ownerId: string
  ownerName?: string
  name: string
  description: string
  version: string
  // Human-readable name shown instead of the slug ('' when unset).
  displayName: string
  authorName: string
  authorEmail: string
  authorUrl: string
  homepage: string
  license: string
  keywords: string[]
  // The manifest's userConfig: the settings Claude Code asks the user for
  // when they enable the plugin, in the order it asks. {} when none.
  userConfig: UserConfig
  // True when the plugin has approved hooks and userConfig (the saved value)
  // differs from the userConfig approved with them: plugin.json keeps the
  // approved one until an admin approves the hooks again.
  userConfigPendingHooksReview?: boolean
  // A mod's type declarations: a hook file such as './hooks/band/types.d.ts'
  // ('' when unset). plugin.json names it only once that file is published.
  types: string
  createdAt: string
  updatedAt: string
  deletedAt?: string
  deletedBy?: string
  deletedByName?: string
  skills?: Skill[]
  agents?: Agent[]
  mcpServers?: McpServer[]
  // Set when the plugin ships hook files; the hooks tab loads the files.
  hooks?: HooksSummary
}

// McpServer is a remote MCP server a plugin ships. All of a plugin's servers
// are published together as .mcp.json at the plugin root, so installing the
// plugin configures them in Claude Code. Only remote servers exist: `type` is
// 'http' or 'sse' and `url` is https (http only for localhost). `description`
// is shown here only; it is not written to .mcp.json.
export interface McpServer {
  id: string
  pluginId: string
  name: string
  type: McpServerType
  url: string
  description: string
  createdAt: string
  updatedAt: string
  createdBy?: string
  createdByName?: string
  updatedBy?: string
  updatedByName?: string
  // Admin approval. Only the approved snapshot (approvedType/approvedUrl) is
  // written to .mcp.json. 'pending' means type/url were never approved or
  // changed since the last approval; git then keeps the approved values (or
  // leaves the server out when there are none) until an admin approves.
  status: 'approved' | 'pending'
  approvedType?: McpServerType
  approvedUrl?: string
  approvedAt?: string
  approvedBy?: string
  approvedByName?: string
}

export type McpServerType = 'http' | 'sse'

// Hooks: the files of the plugin's hooks/ folder. hooks.json is the Claude
// Code hook config, the other files are the scripts it runs. A hook runs a
// command on every installer's machine, so the files reach git only after an
// admin approved them, all together, as one reviewed state (the digest).
export interface HooksSummary {
  status: HooksStatus
  files: number
}

export type HooksStatus = 'none' | 'approved' | 'pending'

// approved: published as is. added: never approved. changed: published, but
// the live text differs. deleted: published, removed on the next approval.
export type HookFileStatus = 'approved' | 'added' | 'changed' | 'deleted'

export interface HookFile {
  path: string
  status: HookFileStatus
  // The live text; missing when status is 'deleted'.
  content?: string
  // The published text, set when it differs from content.
  approvedContent?: string
  sizeBytes: number
  executable: boolean
  updatedAt: string
  updatedByName?: string
  approvedAt?: string
  approvedByName?: string
}

export type UserConfigType = 'string' | 'number' | 'boolean' | 'directory' | 'file'

// One userConfig option, as in the Claude Code plugins reference. Hooks read
// its value as $CLAUDE_PLUGIN_OPTION_<KEY>, a mod module gets it in its
// options, MCP servers, skills and agents use ${user_config.KEY}.
export interface UserConfigOption {
  type: UserConfigType
  title: string
  description: string
  required?: boolean
  default?: string | number | boolean | string[]
  options?: string[]
  multiple?: boolean
  sensitive?: boolean
  min?: number
  max?: number
}

export type UserConfig = Record<string, UserConfigOption>

// The plugin's userConfig as part of the reviewed hooks bundle. approved and
// live are JSON text (option order as stored); approved is null while no
// hooks are published. changed: an approve publishes a different userConfig.
export interface HooksUserConfigState {
  status: 'unchanged' | 'changed'
  approved: string | null
  live: string | null
}

export interface PluginHooks {
  status: HooksStatus
  // Names the live state; approve must send it back.
  digest: string
  files: HookFile[]
  // Whether git holds any hook file now.
  published: boolean
  // The mod module hooks.json names (paths relative to hooks/), and those of
  // them that are not hook files (then approve is refused).
  modules?: string[]
  missingModules?: string[]
  // Set when the plugin has hook files: userConfig is reviewed with them.
  userConfig?: HooksUserConfigState
  // Security scan: the newest verdict for exactly `digest` (absent when that
  // state was never scanned). auditRequired: approve needs a clean verdict
  // unless the admin overrides. auditRunning: a scan is waiting or running.
  audit?: AuditResult
  auditRequired: boolean
  auditRunning: boolean
  auditThreshold: number
}

// HookVersion is one change of what git holds: an approval (with the
// published files), a withdraw, or a withdraw by the security scan.
export interface HookVersion {
  seq: number
  action: 'approve' | 'withdraw' | 'auto-withdraw'
  digest?: string
  pluginVersion: string
  auditOverride: boolean
  note?: string
  createdAt: string
  createdByName?: string
  fileCount: number
  sizeBytes: number
  files?: { path: string; content: string }[]
}

// McpServerInput is the create/update payload. `name` is only read on create
// (the name is permanent). On update, a left-out type or description keeps its
// stored value.
export interface McpServerInput {
  name?: string
  type?: McpServerType
  url: string
  description?: string
}

// Agent is a plugin-level subagent definition. It is published as
// agents/<name>.md at the plugin root, and Claude Code exposes it as the agent
// type "<plugin>:<name>". `body` is the subagent's system prompt.
export interface Agent {
  id: string
  pluginId: string
  name: string
  description: string
  body: string
  // `model` frontmatter: an alias (opus, sonnet, haiku, inherit) or a model id.
  // '' means not set.
  model: string
  // `tools` frontmatter: a comma-separated allowlist. '' means inherit all.
  tools: string
  // Any further frontmatter keys, as raw YAML.
  extraFrontmatter: string
  createdAt: string
  updatedAt: string
  createdBy?: string
  createdByName?: string
  updatedBy?: string
  updatedByName?: string
  // Lock state, same meaning as on Skill: a locked agent is withdrawn from git,
  // the external mirror and MCP, but stays visible here flagged as locked.
  locked: boolean
  lockedAt?: string
  lockedBy?: string
  lockedByName?: string
  lockSource?: 'admin' | 'audit'
  lockReason?: string
  // Audit gate state, same meaning as on Skill.
  auditPending?: boolean
  auditPendingAt?: string
  auditPendingError?: string
  auditPendingToken?: string
}

// AgentInput is the create/update payload. On update, a field left out keeps
// its stored value; '' clears it.
export interface AgentInput {
  name?: string
  description: string
  body: string
  model?: string
  tools?: string
  extraFrontmatter?: string
}

export interface Skill {
  id: string
  pluginId: string
  name: string
  description: string
  body: string
  extraFrontmatter: string
  createdAt: string
  updatedAt: string
  createdBy?: string
  createdByName?: string
  updatedBy?: string
  updatedByName?: string
  deletedAt?: string
  deletedBy?: string
  deletedByName?: string
  // Lock state. A locked skill is withdrawn from git, the external mirror, and
  // MCP, but stays visible here flagged as locked. `lockSource` is 'admin' or
  // 'audit'; `lockedByName` is the admin who locked it (absent for audit locks).
  locked: boolean
  lockedAt?: string
  lockedBy?: string
  lockedByName?: string
  lockSource?: 'admin' | 'audit'
  lockReason?: string
  // Audit gate. `auditPending` means the current content has not passed the
  // security check yet, so it is saved but not published: git still serves the
  // last published version. A non-empty `auditPendingError` means the check
  // itself failed and the change is held until a retry passes or an admin
  // approves it. `auditPendingToken` is present exactly when `auditPending`
  // is; it names the pending content and changes with every edit. An admin's
  // "publish unchecked" sends it back so the server approves only that content.
  auditPending?: boolean
  auditPendingAt?: string
  auditPendingError?: string
  auditPendingToken?: string
}

export interface SkillVersion {
  id: string
  skillId: string
  version: number
  action: 'create' | 'update' | 'delete' | 'restore' | 'revert'
  name: string
  description: string
  body: string
  extraFrontmatter: string
  editedBy?: string
  editedByName?: string
  editedAt: string
}

export interface SkillFileSummary {
  path: string
  isBinary: boolean
  sizeBytes: number
  updatedAt: string
}

export interface SkillFile extends SkillFileSummary {
  content: string // raw text when !isBinary, base64 when isBinary
}

export type AuthMode = 'password' | 'oidc'

export interface AuthConfig {
  mode: AuthMode
  marketplaceName: string
  defaultLicense: string
  userApprovalRequired: boolean
  // When true the deployment is configured for enterprise team rollout, so the
  // connect UI leads with managed-settings guidance and tucks the per-user
  // personal-token setup behind an "expert mode" toggle.
  enterpriseMode: boolean
}

export interface BackendBuildInfo {
  name: string
  version: string
  gitCommit: string
  buildTime: string
}

export type FindingSeverity = 'problem' | 'warning' | 'info'

export interface Finding {
  severity: FindingSeverity
  title: string
  detail: string
}

export interface ValidationReport {
  summary: string
  findings: Finding[]
  suggestedDescription?: string
}

// FindingFix is a minimal patch produced by the per-finding fix endpoint.
// Only the fields the model decided to change are present — missing keys mean
// "do not touch this field". An empty string IS a value (e.g. clearing
// extraFrontmatter), so we distinguish missing from empty.
export interface FindingFix {
  name?: string
  description?: string
  body?: string
  extraFrontmatter?: string
  note?: string
}

export type RiskLevel = 'low' | 'medium' | 'high' | 'critical'
export type AuditSeverity = 'critical' | 'high' | 'medium' | 'low'

export interface AuditFinding {
  category: string
  severity: AuditSeverity
  detail: string
}

// AuditResult is the latest stored security-audit verdict for one skill or one
// agent. `kind` says which: a skill result carries skillId/skillName, an agent
// result carries agentId/agentName.
export interface AuditResult {
  kind: 'skill' | 'agent' | 'hooks'
  skillId?: string
  pluginName: string
  skillName?: string
  agentId?: string
  agentName?: string
  auditedAt: string
  model: string
  riskScore: number
  riskLevel: RiskLevel
  categories: string[]
  summary: string
  findings: AuditFinding[]
  error?: string
  // Hooks results: the digest of the files read and which state was read.
  pluginId?: string
  digest?: string
  scope?: 'pending' | 'published'
}

// AuditPendingItem is one change that is saved but not published yet because
// the audit gate has not released it. `error` is set when its check failed.
// Kinds 'mcp-server' and 'hooks' wait for admin approval (not audited); a
// 'hooks' item stands for all of one plugin's hook files.
export interface AuditPendingItem {
  kind: 'skill' | 'agent' | 'mcp-server' | 'hooks'
  pluginName: string
  name: string
  since: string
  error?: string
}

export interface AuditResultsResponse {
  enabled: boolean
  threshold: number
  running: boolean
  results: AuditResult[]
  // gate: changes are published only after they pass the security check.
  gate?: boolean
  pending?: AuditPendingItem[]
}

export interface ExternalSyncStatus {
  remoteUrl: string
  branch: string
  inSync: boolean
  missing: string[]
  outOfDate: string[]
  extra: string[]
}

export interface ReconcileReport {
  pushed: string[]
  removed: string[]
  errors?: Record<string, string>
}
