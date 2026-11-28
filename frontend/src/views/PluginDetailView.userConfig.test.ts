import { describe, it, expect, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/vue'
import { createPinia } from 'pinia'
import { createRouter, createMemoryHistory } from 'vue-router'
import { http, HttpResponse } from 'msw'
import { server } from '../test/server'
import { makeAuthConfig, makeJwt, makePlugin, makeUser } from '../test/factories'
import { useAuthStore } from '../stores/auth'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import PluginDetailView from './PluginDetailView.vue'
import type { Plugin, UserConfig } from '../types'

// The stored userConfig as the API returns it: fields the editor would
// normalise (explicit false, untrimmed text, an empty list, a secret number).
const storedUC = `{
  "url": {"type": "string", "title": "Server URL", "description": "where", "default": "  https://x  ", "required": false},
  "mode": {"type": "string", "title": "Mode", "description": "d", "options": [" fast ", "slow"], "default": " fast "},
  "many": {"type": "string", "title": "Many", "description": "d", "multiple": true, "default": []},
  "limit": {"type": "number", "title": "Limit", "description": "d", "sensitive": true, "min": 1.5e3},
  "flag": {"type": "boolean", "title": "Flag", "description": "d", "sensitive": true}
}`

async function mountView() {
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
  auth.user = makeUser({ id: 'u1' })
  render(
    { components: { PluginDetailView, ConfirmDialog }, template: '<PluginDetailView /><ConfirmDialog />' },
    { global: { plugins: [pinia, router] } },
  )
  await fireEvent.click(await screen.findByRole('button', { name: 'edit metadata' }))
}

function descInputs(): HTMLInputElement[] {
  return screen.getAllByPlaceholderText('what the value is for') as HTMLInputElement[]
}

function secretBoxes(): HTMLInputElement[] {
  return screen.getAllByRole('checkbox', { name: 'secret' }) as HTMLInputElement[]
}

describe('PluginDetailView userConfig editing', () => {
  let stored: UserConfig
  let puts: Record<string, unknown>[]

  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem('token', makeJwt(3600))
    stored = JSON.parse(storedUC) as UserConfig
    puts = []
    server.use(
      http.get('/api/auth/config', () => HttpResponse.json(makeAuthConfig())),
      http.get('/api/plugins/demo/deleted-skills', () => HttpResponse.json([])),
      http.get('/api/plugins/demo', () => HttpResponse.json(makePlugin('demo', { userConfig: stored }))),
      http.put('/api/plugins/demo', async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>
        puts.push(body)
        return HttpResponse.json(makePlugin('demo', { ...(body as Partial<Plugin>), userConfig: stored }))
      }),
    )
  })

  async function save() {
    await fireEvent.click(screen.getByRole('button', { name: 'save' }))
  }

  it('a save that changed only the license sends no userConfig', async () => {
    await mountView()
    await fireEvent.update(screen.getByPlaceholderText('MIT'), 'Apache-2.0')
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    expect(puts[0].license).toBe('Apache-2.0')
    expect('userConfig' in puts[0]).toBe(false)
  })

  it('an edit typed back to the old value is no change', async () => {
    await mountView()
    await fireEvent.update(descInputs()[0], 'elsewhere')
    await fireEvent.update(descInputs()[0], 'where')
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    expect('userConfig' in puts[0]).toBe(false)
  })

  it('changing one option sends a userConfig that differs only in that option', async () => {
    await mountView()
    await fireEvent.update(descInputs()[2], 'a list')
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    const want = JSON.parse(storedUC) as UserConfig
    want.many.description = 'a list'
    expect(JSON.stringify(puts[0].userConfig)).toBe(JSON.stringify(want))
  })

  it('moving an option counts as a change', async () => {
    await mountView()
    await fireEvent.click(screen.getAllByRole('button', { name: 'move down' })[0])
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    const uc = puts[0].userConfig as UserConfig
    expect(Object.keys(uc)).toEqual(['mode', 'url', 'many', 'limit', 'flag'])
    expect(uc).toEqual(JSON.parse(storedUC))
  })

  it('offers the secret box for number and boolean and keeps it', async () => {
    await mountView()
    // One per row, whatever the type; the number and boolean rows are ticked.
    expect(secretBoxes().map((b) => b.checked)).toEqual([false, false, false, true, true])
    await fireEvent.update(descInputs()[4], 'on or off')
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    const uc = puts[0].userConfig as UserConfig
    expect(uc.limit).toEqual({ type: 'number', title: 'Limit', description: 'd', sensitive: true, min: 1500 })
    expect(uc.flag).toEqual({ type: 'boolean', title: 'Flag', description: 'on or off', sensitive: true })
  })

  it('a secret has no default field, for a number too', async () => {
    stored = { n: { type: 'number', title: 'N', description: 'd', default: 3 } }
    await mountView()
    expect(screen.getAllByText(/^default/)).toHaveLength(1)
    await fireEvent.click(secretBoxes()[0])
    expect(screen.queryByText(/^default/)).toBeNull()
    expect(screen.getByText('a secret has no default: it would be public in git.')).toBeInTheDocument()
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    expect((puts[0].userConfig as UserConfig).n).toEqual({ type: 'number', title: 'N', description: 'd', sensitive: true })
  })

  it('refuses choices without a default or required, on the row, until fixed', async () => {
    stored = {
      ok: { type: 'string', title: 'OK', description: 'd' },
      pick: { type: 'string', title: 'Pick', description: 'd', options: ['a', 'b'], default: 'a' },
    }
    await mountView()
    const choices = screen.getAllByRole('textbox').find((t) => (t as HTMLTextAreaElement).value === 'a\nb')!
    // Clear the default: the choices then need required.
    const defaults = screen.getAllByDisplayValue('a')
    await fireEvent.update(defaults[0], '')
    await save()
    const err = await screen.findByLabelText('setting 2 problem')
    expect(err).toHaveTextContent('setting "pick": a field with options needs a default among them, or required: true')
    expect(screen.queryByLabelText('setting 1 problem')).toBeNull()
    expect(puts).toHaveLength(0)

    // A default outside the choices is refused too.
    await fireEvent.update(defaults[0], 'c')
    expect(screen.getByLabelText('setting 2 problem')).toHaveTextContent('the default must be one of the choices')
    await save()
    expect(puts).toHaveLength(0)

    // required: true is enough.
    await fireEvent.update(defaults[0], '')
    await fireEvent.click(screen.getAllByRole('checkbox', { name: 'required' })[1])
    expect(screen.queryByLabelText('setting 2 problem')).toBeNull()
    expect(choices).toBeInTheDocument()
    await save()
    await waitFor(() => expect(puts).toHaveLength(1))
    expect((puts[0].userConfig as UserConfig).pick).toEqual({ type: 'string', title: 'Pick', description: 'd', options: ['a', 'b'], required: true })
  })

  it.each([
    ['a choice', '‮'],
    ['a choice', '​'],
    ['the title', '\u0007'],
    ['the description', '‮'],
    ['the default', '​'],
  ])('refuses a hidden character in %s (%j)', async (field, c) => {
    stored = { k: { type: 'string', title: 'T', description: 'd', options: ['a', 'b'], default: 'a' } }
    await mountView()
    if (field === 'a choice') {
      const choices = screen.getAllByRole('textbox').find((t) => (t as HTMLTextAreaElement).value === 'a\nb')!
      await fireEvent.update(choices, `a\nb${c}`)
    } else if (field === 'the title') {
      await fireEvent.update(screen.getByDisplayValue('T'), `T${c}x`)
    } else if (field === 'the description') {
      await fireEvent.update(descInputs()[0], `d${c}x`)
    } else {
      // A default with the character, and the choices removed so it may stand.
      const choices = screen.getAllByRole('textbox').find((t) => (t as HTMLTextAreaElement).value === 'a\nb')!
      await fireEvent.update(choices, '')
      await fireEvent.update(screen.getByDisplayValue('a'), `a${c}`)
    }
    await save()
    const err = await screen.findByLabelText('setting 1 problem')
    expect(err.textContent).toMatch(/contains a control or invisible character \(U\+[0-9A-F]{4}\)/)
    expect(err.textContent).toContain(field === 'a choice' ? 'choice 2' : field)
    expect(puts).toHaveLength(0)
  })
})
