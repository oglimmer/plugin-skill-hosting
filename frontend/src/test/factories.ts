import type { Agent, AuthConfig, McpServer, Plugin, Skill, User } from '../types'

// Minimal valid fixtures with sensible defaults; pass overrides for the fields
// a given test cares about. Keeping these here means a shape change in types.ts
// surfaces as one compile error per builder, not scattered across every test.

export function makeUser(overrides: Partial<User> = {}): User {
  return {
    id: 'u1',
    email: 'alice@example.com',
    username: 'alice',
    status: 'approved',
    isAdmin: false,
    theme: 'light',
    ...overrides,
  }
}

export function makePlugin(name = 'demo', overrides: Partial<Plugin> = {}): Plugin {
  return {
    id: `p-${name}`,
    ownerId: 'u1',
    ownerName: 'alice',
    name,
    description: `desc for ${name}`,
    version: '0.1.0',
    authorName: '',
    authorEmail: '',
    homepage: '',
    license: 'MIT',
    displayName: '',
    authorUrl: '',
    keywords: [],
    userConfig: {},
    types: '',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

export function makeSkill(name = 'a-skill', overrides: Partial<Skill> = {}): Skill {
  return {
    id: `s-${name}`,
    pluginId: 'p-demo',
    name,
    description: `desc for ${name}`,
    body: '# body',
    extraFrontmatter: '',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    locked: false,
    // Like the server: a pending item carries a token naming its content.
    ...(overrides.auditPending ? { auditPendingToken: `tok-${name}` } : {}),
    ...overrides,
  }
}

export function makeAgent(name = 'an-agent', overrides: Partial<Agent> = {}): Agent {
  return {
    id: `a-${name}`,
    pluginId: 'p-demo',
    name,
    description: `desc for ${name}`,
    body: 'You are an agent.',
    model: '',
    tools: '',
    extraFrontmatter: '',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    locked: false,
    // Like the server: a pending item carries a token naming its content.
    ...(overrides.auditPending ? { auditPendingToken: `tok-${name}` } : {}),
    ...overrides,
  }
}

export function makeMcpServer(name = 'a-server', overrides: Partial<McpServer> = {}): McpServer {
  return {
    id: `m-${name}`,
    pluginId: 'p-demo',
    name,
    type: 'http',
    url: `https://${name}.example.com/mcp`,
    description: '',
    status: 'approved',
    approvedType: 'http',
    approvedUrl: `https://${name}.example.com/mcp`,
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

export function makeAuthConfig(overrides: Partial<AuthConfig> = {}): AuthConfig {
  return {
    mode: 'password',
    marketplaceName: 'test-market',
    defaultLicense: 'MIT',
    userApprovalRequired: false,
    enterpriseMode: false,
    ...overrides,
  }
}

// makeJwt builds a structurally-valid (unsigned) JWT whose exp is `secondsFromNow`
// in the future (or past, if negative). api.ts only base64-decodes the payload to
// read `exp`, so the signature is irrelevant here.
export function makeJwt(secondsFromNow = 3600): string {
  const header = btoa(JSON.stringify({ alg: 'none', typ: 'JWT' }))
  const exp = Math.floor(Date.now() / 1000) + secondsFromNow
  const payload = btoa(JSON.stringify({ sub: 'u1', exp }))
  return `${header}.${payload}.sig`
}
