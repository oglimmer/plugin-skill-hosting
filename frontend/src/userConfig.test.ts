import { describe, expect, it } from 'vitest'
import { emptyRow, envName, fromRows, toRows } from './userConfig'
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

  it('drops a secret flag left from a text type', () => {
    const r = { ...emptyRow(), key: 'n', type: 'number' as const, title: 'N', description: 'd', sensitive: true, defaultText: '3' }
    expect(fromRows([r])).toEqual({ n: { type: 'number', title: 'N', description: 'd', default: 3 } })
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

  it('shows the env var a hook reads', () => {
    expect(envName('webhookUrl')).toBe('CLAUDE_PLUGIN_OPTION_WEBHOOKURL')
  })
})
