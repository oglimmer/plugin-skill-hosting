import { describe, expect, it } from 'vitest'
import { emptyRow, envName, fromRows, rowErrors, toRows, unsafeChar, userConfigChanged } from './userConfig'
import type { UserConfig } from './types'

// The userConfig of github.com/DietrichGebert/ponytail.
const ponytail: UserConfig = {
  ledger: { type: 'boolean', title: 'Task board', description: 'Write rows.', default: true },
  webhookUrl: { type: 'string', title: 'Webhook URL', description: 'Optional.' },
  webhookToken: { type: 'string', title: 'Webhook token', description: 'Bearer token.', sensitive: true },
  sendNames: { type: 'boolean', title: 'Send task names', description: 'Send names.', default: true },
}

describe('userConfig rows', () => {
  it('round-trips a real plugin config in order', () => {
    const back = fromRows(toRows(ponytail))
    expect(back).toEqual(ponytail)
    expect(Object.keys(back)).toEqual(['ledger', 'webhookUrl', 'webhookToken', 'sendNames'])
  })

  it('round-trips numbers, choices and lists', () => {
    const cfg: UserConfig = {
      n: { type: 'number', title: 'N', description: 'd', min: 1, max: 10, default: 5 },
      pick: { type: 'string', title: 'P', description: 'd', options: ['a', 'b'], default: 'b' },
      many: { type: 'string', title: 'M', description: 'd', multiple: true, default: ['x', 'y'] },
      dir: { type: 'directory', title: 'D', description: 'd', required: true },
    }
    expect(fromRows(toRows(cfg))).toEqual(cfg)
  })

  it('drops fields the type does not allow and the default of a secret', () => {
    const r = { ...emptyRow(), key: 'tok', title: 'T', description: 'd', sensitive: true, choices: 'a\nb', defaultText: 'leak' }
    expect(fromRows([r])).toEqual({ tok: { type: 'string', title: 'T', description: 'd', sensitive: true } })
    const b = { ...emptyRow(), key: 'b', type: 'boolean' as const, title: 'T', description: 'd', multiple: true, min: '1' }
    expect(fromRows([b])).toEqual({ b: { type: 'boolean', title: 'T', description: 'd' } })
  })

  it('keeps a secret number or boolean, without a default', () => {
    // Claude Code keeps any secret value in the keychain, whatever its type.
    const r = { ...emptyRow(), key: 'n', type: 'number' as const, title: 'N', description: 'd', sensitive: true, defaultText: '3' }
    expect(fromRows([r])).toEqual({ n: { type: 'number', title: 'N', description: 'd', sensitive: true } })
    const b = { ...emptyRow(), key: 'b', type: 'boolean' as const, title: 'B', description: 'd', sensitive: true, defaultText: 'true' }
    expect(fromRows([b])).toEqual({ b: { type: 'boolean', title: 'B', description: 'd', sensitive: true } })
  })

  it('names the first problem', () => {
    const ok = { ...emptyRow(), key: 'k', title: 'T', description: 'd' }
    expect(() => fromRows([{ ...ok, key: '1x' }])).toThrow(/key must start/)
    expect(() => fromRows([ok, { ...ok, key: 'K' }])).toThrow(/used twice/)
    expect(() => fromRows([{ ...ok, title: ' ' }])).toThrow(/title is required/)
    expect(() => fromRows([{ ...ok, description: '' }])).toThrow(/description is required/)
    expect(() => fromRows([{ ...ok, type: 'number', defaultText: 'x' }])).toThrow(/must be a number/)
    expect(() => fromRows([{ ...ok, type: 'number', min: '5', max: '1' }])).toThrow(/greater than max/)
    expect(() => fromRows([{ ...ok, type: 'boolean', defaultText: 'yes' }])).toThrow(/true or false/)
    expect(() => fromRows([{ ...ok, choices: 'a', defaultText: 'b' }])).toThrow(/one of the choices/)
  })

  it('names the bad row', () => {
    const ok = { ...emptyRow(), key: 'k', title: 'T', description: 'd' }
    expect(rowErrors([ok, { ...ok, key: 'j', title: '' }])).toEqual(['', 'setting "j": a title is required'])
  })

  it('shows the env var a hook reads', () => {
    expect(envName('webhookUrl')).toBe('CLAUDE_PLUGIN_OPTION_WEBHOOKURL')
  })
})

// Every type and every field the editor normalises: what a plugin may store.
function wide(): UserConfig {
  return JSON.parse(`{
    "url": {"type": "string", "title": " Server URL ", "description": "where", "default": "  https://x  ", "required": false},
    "pick": {"type": "string", "title": "Pick", "description": "d", "options": [" a ", "b "], "default": " a ", "multiple": false},
    "many": {"type": "string", "title": "Many", "description": "d", "multiple": true, "default": []},
    "token": {"type": "string", "title": "Token", "description": "d", "sensitive": true},
    "limit": {"description": "d", "type": "number", "title": "Limit", "sensitive": true, "min": 1.5e3, "max": 2e3},
    "ratio": {"type": "number", "title": "Ratio", "description": "d", "default": 1.5e3, "x-extra": {"keep": [1, "me"]}},
    "flag": {"type": "boolean", "title": "Flag", "description": "d", "sensitive": true, "required": false},
    "dir": {"type": "directory", "title": "Dir", "description": "d", "required": true},
    "file": {"type": "file", "title": "File", "description": "d", "default": " ./a b "}
  }`) as UserConfig
}

function keyOrder(cfg: UserConfig): string[][] {
  return Object.entries(cfg).map(([k, o]) => [k, ...Object.keys(o)])
}

describe('userConfig round trip', () => {
  it('gives back an unedited userConfig exactly', () => {
    const cfg = wide()
    const back = fromRows(toRows(cfg))
    expect(back).toEqual(cfg)
    expect(keyOrder(back)).toEqual(keyOrder(cfg))
    expect(JSON.stringify(back)).toBe(JSON.stringify(cfg))
  })

  it('an edit changes only that option, and only what was edited', () => {
    const cfg = wide()
    const rows = toRows(cfg)
    rows[0].description = 'where it runs'
    rows[4].max = '3000'
    const back = fromRows(rows)
    const want = wide()
    want.url.description = 'where it runs'
    want.limit.max = 3000
    expect(JSON.stringify(back)).toBe(JSON.stringify(want))
  })

  it('a change of type rebuilds the option but keeps unknown fields', () => {
    const rows = toRows(wide())
    rows[5].type = 'string'
    rows[5].defaultText = 'x'
    expect(fromRows(rows).ratio).toEqual({ type: 'string', title: 'Ratio', description: 'd', default: 'x', 'x-extra': { keep: [1, 'me'] } })
  })

  it('turning an option secret drops its default and choices', () => {
    const rows = toRows(wide())
    rows[1].sensitive = true
    rows[1].required = true
    expect(fromRows(rows).pick).toEqual({ type: 'string', title: 'Pick', description: 'd', multiple: false, required: true, sensitive: true })
  })

  it('detects a change on the rows, not on the JSON', () => {
    const loaded = toRows(wide())
    const rows = [...loaded]
    expect(userConfigChanged(rows, loaded)).toBe(false)
    rows[2].title = 'Many!'
    expect(userConfigChanged(rows, loaded)).toBe(true)
    rows[2].title = 'Many'
    expect(userConfigChanged(rows, loaded)).toBe(false)
    expect(userConfigChanged([rows[1], rows[0], ...rows.slice(2)], loaded)).toBe(true)
    expect(userConfigChanged(rows.slice(1), loaded)).toBe(true)
    expect(userConfigChanged([...rows, emptyRow()], loaded)).toBe(true)
    expect(userConfigChanged([...rows.slice(0, -1), emptyRow()], loaded)).toBe(true)
  })
})

describe('userConfig checks', () => {
  const pick = { ...emptyRow(), key: 'p', title: 'P', description: 'd', choices: 'a\nb' }

  it('choices need a default among them or required', () => {
    expect(() => fromRows([pick])).toThrow('setting "p": a field with options needs a default among them, or required: true')
    expect(fromRows([{ ...pick, required: true }]).p).toEqual({ type: 'string', title: 'P', description: 'd', required: true, options: ['a', 'b'] })
    expect(fromRows([{ ...pick, defaultText: 'b' }]).p.default).toBe('b')
    expect(() => fromRows([{ ...pick, defaultText: 'c' }])).toThrow(/one of the choices/)
  })

  it('refuses a loaded option with choices but neither default nor required once it is sent', () => {
    const rows = toRows({ p: { type: 'string', title: 'P', description: 'd', options: ['a'] } })
    expect(rowErrors(rows)[0]).toMatch(/needs a default among them/)
  })

  it.each([
    ['\n', 'U+000A'],
    ['\u202E', 'U+202E'],
    ['\u200B', 'U+200B'],
  ])('refuses %j in a choice, title, description and default', (bad, code) => {
    const c = bad
    const msg = (field: string) => `${field} contains a control or invisible character (${code})`
    // A choice is one per line, so a line feed splits it: set the others.
    if (c !== '\n') expect(() => fromRows([{ ...pick, choices: `a${c}\nb`, required: true }])).toThrow(msg('choice 1'))
    const ok = { ...emptyRow(), key: 'k', title: 'T', description: 'd' }
    expect(() => fromRows([{ ...ok, title: `T${c}x` }])).toThrow(msg('the title'))
    expect(() => fromRows([{ ...ok, description: `d${c}x` }])).toThrow(msg('the description'))
    expect(() => fromRows([{ ...ok, defaultText: `v${c}x` }])).toThrow(msg('the default'))
    // And in a stored option the editor did not touch.
    const rows = toRows({ k: { type: 'string', title: 'T', description: 'd', options: [`a${c}`, 'b'], default: 'b' } })
    expect(rowErrors(rows)[0]).toContain(msg('choice 1'))
  })

  it('unsafeChar names the code point', () => {
    expect(unsafeChar('plain text, ümlaut 日本')).toBeNull()
    for (const c of [0x00, 0x1f, 0x7f, 0x9f, 0xad, 0x61c, 0x200b, 0x200d, 0x200e, 0x200f, 0x202a, 0x202e, 0x2028, 0x2029, 0x2060, 0x2066, 0x2069, 0xfeff, 0xe0001]) {
      expect(unsafeChar(`a${String.fromCodePoint(c)}b`)).toBe(c)
    }
  })
})
