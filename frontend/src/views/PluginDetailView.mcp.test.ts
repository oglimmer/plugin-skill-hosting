import { describe, it, expect, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/vue'
import { createPinia } from 'pinia'
import { createRouter, createMemoryHistory } from 'vue-router'
import { http, HttpResponse } from 'msw'
import { server } from '../test/server'
import { makeAuthConfig, makeJwt, makeMcpServer, makePlugin, makeUser } from '../test/factories'
import { useAuthStore } from '../stores/auth'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import PluginDetailView from './PluginDetailView.vue'
import type { McpServer } from '../types'

async function mountView(userId = 'u1', isAdmin = false) {
  const pinia = createPinia()
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/', component: { template: '<div>home</div>' } },
      { path: '/plugins/:name', component: PluginDetailView },
      { path: '/plugins/:name/:rest(.*)', component: { template: '<div>other</div>' } },
    ],
  })
  await router.push('/plugins/demo')
  await router.isReady()
  const auth = useAuthStore(pinia)
  auth.user = makeUser({ id: userId, isAdmin })
  render(
    { components: { PluginDetailView, ConfirmDialog }, template: '<PluginDetailView /><ConfirmDialog />' },
    { global: { plugins: [pinia, router] } },
  )
  await fireEvent.click(await screen.findByRole('tab', { name: /mcp servers/ }))
}

describe('PluginDetailView mcp servers tab', () => {
  // The "server side": the plugin GET returns whatever is in this list.
  let servers: McpServer[]

  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem('token', makeJwt(3600))
    servers = []
    server.use(
      http.get('/api/auth/config', () => HttpResponse.json(makeAuthConfig())),
      http.get('/api/plugins/demo/deleted-skills', () => HttpResponse.json([])),
      // makePlugin's owner is not u1/u2, so delete rights come from creatorship.
      http.get('/api/plugins/demo', () =>
        HttpResponse.json(makePlugin('demo', { ownerId: 'owner', mcpServers: servers }))),
    )
  })

  it('shows an empty state, then adds a server through the inline form', async () => {
    let posted: unknown
    server.use(
      http.post('/api/plugins/demo/mcp-servers', async ({ request }) => {
        posted = await request.json()
        const s = makeMcpServer('example-server', {
          url: 'https://mcp.example.com/api/mcp',
          createdBy: 'u1',
        })
        servers = [s]
        return HttpResponse.json(s)
      }),
    )
    await mountView()

    expect(screen.getByText('no mcp servers yet')).toBeInTheDocument()
    await fireEvent.click(screen.getByRole('button', { name: '+ new mcp server' }))
    const form = screen.getByRole('form', { name: 'mcp server form' })
    await fireEvent.update(within(form).getByLabelText('name'), 'example-server')
    await fireEvent.update(within(form).getByLabelText('url'), 'https://mcp.example.com/api/mcp')
    await fireEvent.click(within(form).getByRole('button', { name: 'save' }))

    await waitFor(() => expect(posted).toEqual({
      name: 'example-server',
      type: 'http',
      url: 'https://mcp.example.com/api/mcp',
      description: '',
    }))
    expect(await screen.findByText('https://mcp.example.com/api/mcp')).toBeInTheDocument()
    expect(screen.queryByRole('form', { name: 'mcp server form' })).toBeNull()
    expect(screen.getByRole('tab', { name: /mcp servers/ })).toHaveTextContent('[1]')
  })

  it('edits a server without sending its permanent name, and shows a server error inline', async () => {
    servers = [makeMcpServer('remote', { url: 'https://old.example.com/mcp' })]
    let put: unknown
    server.use(
      http.put('/api/plugins/demo/mcp-servers/remote', async ({ request }) => {
        put = await request.json()
        return HttpResponse.json({ error: 'url must use https://' }, { status: 400 })
      }),
    )
    await mountView()

    await fireEvent.click(await screen.findByRole('button', { name: 'edit remote' }))
    const form = screen.getByRole('form', { name: 'mcp server form' })
    expect(within(form).getByLabelText('name')).toBeDisabled()
    await fireEvent.update(within(form).getByLabelText('type'), 'sse')
    await fireEvent.update(within(form).getByLabelText('url'), 'https://new.example.com/sse')
    await fireEvent.click(within(form).getByRole('button', { name: 'save' }))

    await waitFor(() => expect(put).toEqual({
      type: 'sse',
      url: 'https://new.example.com/sse',
      description: '',
    }))
    expect(await within(form).findByText(/url must use https/)).toBeInTheDocument()
  })

  it('offers delete only to the creator and deletes after a confirmation', async () => {
    servers = [
      makeMcpServer('mine', { createdBy: 'u1' }),
      makeMcpServer('theirs', { createdBy: 'u2' }),
    ]
    let deleted = false
    server.use(
      http.delete('/api/plugins/demo/mcp-servers/mine', () => {
        deleted = true
        servers = servers.filter(s => s.name !== 'mine')
        return new HttpResponse(null, { status: 204 })
      }),
    )
    await mountView('u1')

    expect(await screen.findByRole('button', { name: 'delete mine' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'delete theirs' })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'delete mine' }))
    expect(deleted).toBe(false)
    await fireEvent.click(await screen.findByRole('button', { name: 'Delete server' }))

    await waitFor(() => expect(deleted).toBe(true))
    await waitFor(() => expect(screen.queryByRole('button', { name: 'edit mine' })).toBeNull())
    expect(screen.getByRole('button', { name: 'edit theirs' })).toBeInTheDocument()
  })

  it('shows a pending change with both urls and no approve button to a non-admin', async () => {
    servers = [makeMcpServer('remote', {
      type: 'sse',
      url: 'https://new.example.com/sse',
      status: 'pending',
      approvedType: 'http',
      approvedUrl: 'https://old.example.com/mcp',
    })]
    await mountView()

    expect(await screen.findByText('⏳ pending approval')).toBeInTheDocument()
    expect(screen.getByText('http https://old.example.com/mcp')).toBeInTheDocument()
    expect(screen.getByText('sse https://new.example.com/sse')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'approve remote' })).toBeNull()
  })

  it('lets an admin approve exactly the reviewed type and url after a confirmation', async () => {
    servers = [
      makeMcpServer('fresh', {
        url: 'https://fresh.example.com/mcp',
        status: 'pending',
        approvedType: undefined,
        approvedUrl: undefined,
      }),
      makeMcpServer('live'),
    ]
    let approved: unknown
    server.use(
      http.post('/api/plugins/demo/mcp-servers/fresh/approve', async ({ request }) => {
        approved = await request.json()
        servers = [makeMcpServer('fresh', { url: 'https://fresh.example.com/mcp' }), makeMcpServer('live')]
        return HttpResponse.json(servers[0])
      }),
    )
    await mountView('u1', true)

    // A never-approved server shows its url once, with the badge.
    expect(await screen.findByText('⏳ pending approval')).toBeInTheDocument()
    expect(screen.getByText('https://fresh.example.com/mcp')).toBeInTheDocument()
    // Only the pending server can be approved.
    expect(screen.queryByRole('button', { name: 'approve live' })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'approve fresh' }))
    expect(approved).toBeUndefined()
    await fireEvent.click(await screen.findByRole('button', { name: 'Approve and publish' }))

    await waitFor(() => expect(approved).toEqual({ type: 'http', url: 'https://fresh.example.com/mcp' }))
    await waitFor(() => expect(screen.queryByText('⏳ pending approval')).toBeNull())
  })
})
