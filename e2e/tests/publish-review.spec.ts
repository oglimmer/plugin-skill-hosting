import { test, expect, type APIRequestContext, type Page } from '@playwright/test'
import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, existsSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { login, type Creds } from './helpers'

// The review flows: what a plain user writes (hooks, MCP servers, settings,
// skills under the audit gate) reaches git only after an admin approves it in
// the UI. Content is set up through the API; the human acts (approve, publish
// unchecked) go through the real buttons; the result is checked in a real
// git clone, as Claude Code would fetch it.

// Same account as auth.spec: the first one registered on the stack is the admin.
const admin: Creds = { email: 'admin@e2e.test', username: 'e2eadmin', password: 'supersecret123' }
const author: Creds = { email: 'hooker@e2e.test', username: 'e2ehooker', password: 'supersecret123' }
const plugin = 'review-flow-plugin'
const baseURL = process.env.E2E_BASE_URL || 'http://localhost:8080'
// Set when the stack runs with the audit gate (see the last test).
const gateOn = process.env.AUDIT_ON_CHANGE === 'true'

// Register, or log in if the account exists. Returns the session JWT.
async function session(request: APIRequestContext, c: Creds): Promise<string> {
  let res = await request.post('/api/auth/register', { data: c })
  if (!res.ok()) res = await request.post('/api/auth/login', { data: { email: c.email, password: c.password } })
  expect(res.ok(), await res.text()).toBeTruthy()
  return (await res.json()).token
}

function api(request: APIRequestContext, jwt: string) {
  const headers = { Authorization: `Bearer ${jwt}` }
  return {
    get: (p: string) => request.get(`/api${p}`, { headers }),
    post: (p: string, data?: unknown) => request.post(`/api${p}`, { headers, data }),
    put: (p: string, data: unknown) => request.put(`/api${p}`, { headers, data }),
    del: (p: string) => request.delete(`/api${p}`, { headers }),
  }
}

// Clone the plugin repo with the user's API token and return a reader for it.
async function clone(request: APIRequestContext, jwt: string) {
  const token = (await (await api(request, jwt).get('/me')).json()).apiToken
  const url = new URL(`/git/${plugin}.git`, baseURL)
  url.username = '_'
  url.password = token
  const dir = mkdtempSync(join(tmpdir(), 'e2e-clone-'))
  execFileSync('git', ['clone', '-q', url.toString(), dir])
  const read = (f: string) => (existsSync(join(dir, f)) ? readFileSync(join(dir, f), 'utf8') : null)
  const result = { has: (f: string) => existsSync(join(dir, f)), read }
  return { ...result, done: () => rmSync(dir, { recursive: true, force: true }) }
}

async function inGit(request: APIRequestContext, jwt: string, check: (r: { has: (f: string) => boolean; read: (f: string) => string | null }) => void) {
  const c = await clone(request, jwt)
  try { check(c) } finally { c.done() }
}

// Click a button, then the confirm dialog's button.
async function confirmVia(page: Page, button: ReturnType<Page['getByRole']>, label: RegExp) {
  await button.click()
  await page.getByRole('dialog').getByRole('button', { name: label }).click()
  await expect(page.getByRole('dialog')).toBeHidden()
}

const hooksJson = JSON.stringify({
  hooks: { SessionStart: [{ hooks: [{ type: 'command', command: '${CLAUDE_PLUGIN_ROOT}/hooks/start.sh' }] }] },
})
const settings = (title: string) => ({ api_url: { type: 'string', title, description: 'Where to call', default: 'https://example.com' } })

test.describe.serial('publish review', () => {
  test('a plain user\'s hooks, MCP server and settings wait for an admin', async ({ request }) => {
    await session(request, admin) // make sure the admin exists first when this file runs alone
    const a = api(request, await session(request, author))

    expect((await a.post('/plugins', { name: plugin, description: 'review flows', version: '0.1.0', userConfig: settings('API URL') })).ok()).toBeTruthy()
    expect((await a.post(`/plugins/${plugin}/agents`, { name: 'helper', description: 'Helps', body: 'You help.' })).ok()).toBeTruthy()
    expect((await a.post(`/plugins/${plugin}/mcp-servers`, { name: 'review-api', type: 'http', url: 'https://mcp.example.com/mcp' })).ok()).toBeTruthy()
    expect((await a.put(`/plugins/${plugin}/hooks/files/hooks.json`, { content: hooksJson })).ok()).toBeTruthy()
    expect((await a.put(`/plugins/${plugin}/hooks/files/start.sh`, { content: '#!/bin/sh\necho started\n' })).ok()).toBeTruthy()

    // The author cannot approve their own work.
    const digest = (await (await a.get(`/plugins/${plugin}/hooks`)).json()).digest
    expect((await a.post(`/plugins/${plugin}/hooks/approve`, { digest })).status()).toBe(403)
    expect((await a.post(`/plugins/${plugin}/mcp-servers/review-api/approve`, { type: 'http', url: 'https://mcp.example.com/mcp' })).status()).toBe(403)

    await inGit(request, await session(request, author), (g) => {
      expect(g.has('agents/helper.md')).toBe(!gateOn) // held for its check when the gate is on
      expect(g.has('hooks/hooks.json')).toBe(false)
      expect(g.read('.mcp.json') ?? '').not.toContain('review-api')
    })
  })

  test('admin approves the MCP server and the hooks in the UI; both reach git', async ({ page, request }) => {
    await login(page, admin)
    await page.goto(`/plugins/${plugin}`)

    await page.getByRole('tab', { name: /^mcp servers/ }).click()
    await confirmVia(page, page.getByRole('button', { name: 'approve review-api' }), /^Approve and publish$/)
    await expect(page.getByRole('button', { name: 'approve review-api' })).toBeHidden()

    await page.getByRole('tab', { name: /^hooks/ }).click()
    // "approve anyway" when the audit gate is on and the scan has no clean verdict.
    await confirmVia(page, page.getByRole('button', { name: /^approve (and publish|anyway)$/ }), /^Approve (and publish|anyway)$/)
    await expect(page.getByText('pending approval')).toBeHidden()

    await inGit(request, await session(request, author), (g) => {
      expect(g.read('hooks/hooks.json')).toBe(hooksJson)
      expect(g.has('hooks/start.sh')).toBe(true)
      expect(JSON.parse(g.read('.mcp.json')!).mcpServers['review-api'].url).toBe('https://mcp.example.com/mcp')
      expect(JSON.parse(g.read('.claude-plugin/plugin.json')!).userConfig.api_url.title).toBe('API URL')
    })
  })

  test('a settings change on a plugin with hooks waits for the hooks review', async ({ page, request }) => {
    const a = api(request, await session(request, author))
    const res = await a.put(`/plugins/${plugin}`, {
      description: 'review flows', authorName: '', authorEmail: '', homepage: '', license: '', userConfig: settings('API URL v2'),
    })
    expect(res.ok(), await res.text()).toBeTruthy()
    expect((await (await a.get(`/plugins/${plugin}`)).json()).userConfigPendingHooksReview).toBe(true)
    await inGit(request, await session(request, author), (g) => {
      expect(JSON.parse(g.read('.claude-plugin/plugin.json')!).userConfig.api_url.title).toBe('API URL')
    })

    await login(page, admin)
    await page.goto(`/plugins/${plugin}`)
    await page.getByRole('tab', { name: /^hooks/ }).click()
    await confirmVia(page, page.getByRole('button', { name: /^approve (and publish|anyway)$/ }), /^Approve (and publish|anyway)$/)
    await expect(page.getByText('pending approval')).toBeHidden()

    await inGit(request, await session(request, author), (g) => {
      expect(JSON.parse(g.read('.claude-plugin/plugin.json')!).userConfig.api_url.title).toBe('API URL v2')
    })
  })

  test('withdraw removes the hooks; delete hides the repo; the owner restores it', async ({ request }) => {
    const adm = api(request, await session(request, admin))
    const jwt = await session(request, author)

    expect((await adm.post(`/plugins/${plugin}/hooks/withdraw`)).ok()).toBeTruthy()
    await inGit(request, jwt, (g) => expect(g.has('hooks/hooks.json')).toBe(false))

    expect((await adm.del(`/plugins/${plugin}`)).status()).toBe(204)
    const token = (await (await api(request, jwt).get('/me')).json()).apiToken
    const refs = await request.get(`/git/${plugin}.git/info/refs?service=git-upload-pack`, {
      headers: { Authorization: `Bearer ${token}` },
    })
    expect(refs.status()).toBe(404)

    // Restore is owner-only, also after an admin delete.
    expect((await adm.post(`/plugins/${plugin}/restore`)).status()).toBe(403)
    expect((await api(request, jwt).post(`/plugins/${plugin}/restore`)).ok()).toBeTruthy()
    await inGit(request, jwt, (g) => {
      expect(g.has('agents/helper.md')).toBe(!gateOn)
      expect(g.read('.mcp.json') ?? '').toContain('review-api')
    })
  })

  // The gate needs AUDIT_ON_CHANGE=true and an ANTHROPIC_API_KEY on the backend
  // (compose.yml forwards both). A key that fails every check is enough: the
  // skill is then held, which is the case "publish unchecked" exists for.
  test('audit gate: a held skill reaches git only through "publish unchecked"', async ({ page, request }) => {
    test.skip(!gateOn, 'needs AUDIT_ON_CHANGE=true and ANTHROPIC_API_KEY on the backend')

    const a = api(request, await session(request, author))
    expect((await a.post(`/plugins/${plugin}/skills`, { name: 'gated', description: 'Gated skill', body: '# Gated' })).ok()).toBeTruthy()
    const skill = (await (await a.get(`/plugins/${plugin}`)).json()).skills.find((s: { name: string }) => s.name === 'gated')
    expect(skill.auditPending).toBe(true)
    await inGit(request, await session(request, author), (g) => expect(g.has('skills/gated/SKILL.md')).toBe(false))

    await login(page, admin)
    await page.goto(`/plugins/${plugin}`)
    await confirmVia(page, page.getByRole('button', { name: 'publish unchecked' }), /publish/i)
    await expect(page.getByRole('button', { name: 'publish unchecked' })).toBeHidden()

    await inGit(request, await session(request, author), (g) => expect(g.has('skills/gated/SKILL.md')).toBe(true))
  })
})
