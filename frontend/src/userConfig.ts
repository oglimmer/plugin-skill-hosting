import type { UserConfig, UserConfigOption, UserConfigType } from './types'

// A userConfig option as the edit form holds it: every value as text, so a
// half-typed number or list does not get lost. fromRows turns the rows back
// into the userConfig object (in row order, which is the order Claude Code
// asks in); the server checks it again.
export interface UserConfigRow {
  key: string
  type: UserConfigType
  title: string
  description: string
  required: boolean
  sensitive: boolean
  multiple: boolean
  // String choices, one per line (only type string).
  choices: string
  // The default: text for string/directory/file/number, one item per line
  // for a multiple string, 'true'/'false' for boolean. '' = no default.
  defaultText: string
  min: string
  max: string
}

export const userConfigTypes: UserConfigType[] = ['string', 'number', 'boolean', 'directory', 'file']

const keyRe = /^[A-Za-z_][A-Za-z0-9_]{0,63}$/

export function emptyRow(): UserConfigRow {
  return {
    key: '',
    type: 'string',
    title: '',
    description: '',
    required: false,
    sensitive: false,
    multiple: false,
    choices: '',
    defaultText: '',
    min: '',
    max: '',
  }
}

export function toRows(cfg: UserConfig | undefined | null): UserConfigRow[] {
  return Object.entries(cfg ?? {}).map(([key, o]) => {
    let defaultText = ''
    if (Array.isArray(o.default)) defaultText = o.default.join('\n')
    else if (o.default !== undefined && o.default !== null) defaultText = String(o.default)
    return {
      key,
      type: o.type,
      title: o.title ?? '',
      description: o.description ?? '',
      required: !!o.required,
      sensitive: !!o.sensitive,
      multiple: !!o.multiple,
      choices: (o.options ?? []).join('\n'),
      defaultText,
      min: o.min === undefined ? '' : String(o.min),
      max: o.max === undefined ? '' : String(o.max),
    }
  })
}

function lines(s: string): string[] {
  return s.split('\n').map((l) => l.trim()).filter((l) => l !== '')
}

function num(s: string, what: string): number {
  const n = Number(s.trim())
  if (s.trim() === '' || !Number.isFinite(n)) throw new Error(`${what} must be a number`)
  return n
}

// fromRows builds the userConfig object, or throws an Error naming the first
// problem it finds.
export function fromRows(rows: UserConfigRow[]): UserConfig {
  const out: UserConfig = {}
  const seen = new Set<string>()
  for (const [i, r] of rows.entries()) {
    const key = r.key.trim()
    const where = key ? `setting "${key}"` : `setting ${i + 1}`
    if (!keyRe.test(key)) {
      throw new Error(`${where}: the key must start with a letter or _, then letters, digits or _`)
    }
    if (seen.has(key.toUpperCase())) throw new Error(`${where}: the key is used twice`)
    seen.add(key.toUpperCase())
    if (!r.title.trim()) throw new Error(`${where}: a title is required`)
    if (!r.description.trim()) throw new Error(`${where}: a description is required`)

    const o: UserConfigOption = { type: r.type, title: r.title.trim(), description: r.description.trim() }
    if (r.required) o.required = true
    const isString = r.type === 'string'
    // Only text types can be secret; the editor hides the box for the others,
    // so a flag left from an earlier type must not stick.
    const sensitive = r.sensitive && (isString || r.type === 'directory' || r.type === 'file')
    const choices = isString && !r.multiple && !sensitive ? lines(r.choices) : []
    if (choices.length) o.options = choices
    if (isString && r.multiple) o.multiple = true
    if (sensitive) o.sensitive = true
    if (r.type === 'number') {
      if (r.min.trim() !== '') o.min = num(r.min, `${where}: min`)
      if (r.max.trim() !== '') o.max = num(r.max, `${where}: max`)
      if (o.min !== undefined && o.max !== undefined && o.min > o.max) {
        throw new Error(`${where}: min is greater than max`)
      }
    }

    const d = r.defaultText
    if (d.trim() !== '' && !sensitive) {
      switch (r.type) {
        case 'boolean':
          if (d !== 'true' && d !== 'false') throw new Error(`${where}: the default must be true or false`)
          o.default = d === 'true'
          break
        case 'number':
          o.default = num(d, `${where}: the default`)
          break
        default:
          if (isString && r.multiple) o.default = lines(d)
          else {
            o.default = d.trim()
            if (choices.length && !choices.includes(o.default)) {
              throw new Error(`${where}: the default must be one of the choices`)
            }
          }
      }
    }
    out[key] = o
  }
  return out
}

// envName is how a hook script reads the option.
export function envName(key: string): string {
  return 'CLAUDE_PLUGIN_OPTION_' + key.toUpperCase()
}
