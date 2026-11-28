import type { UserConfig, UserConfigOption, UserConfigType } from './types'

// The fields of a row the editor has a control for.
export interface UserConfigRowFields {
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

// Where a row came from: the option as loaded (parsed JSON, untouched), its
// key and position, and the row fields as toRows made them. A row whose
// fields still equal `fields` was not edited and is saved as `option`.
export interface UserConfigRowOrigin {
  readonly key: string
  readonly index: number
  readonly option: Readonly<Record<string, unknown>>
  readonly fields: Readonly<UserConfigRowFields>
}

// A userConfig option as the edit form holds it: every value as text, so a
// half-typed number or list does not get lost. fromRows turns the rows back
// into the userConfig object (in row order, which is the order Claude Code
// asks in); the server checks it again. orig is set on rows loaded by toRows
// (absent on rows added in the editor).
export interface UserConfigRow extends UserConfigRowFields {
  orig?: UserConfigRowOrigin
}

export const userConfigTypes: UserConfigType[] = ['string', 'number', 'boolean', 'directory', 'file']

const keyRe = /^[A-Za-z_][A-Za-z0-9_]{0,63}$/

const rowFieldNames: (keyof UserConfigRowFields)[] = [
  'key', 'type', 'title', 'description', 'required', 'sensitive', 'multiple', 'choices', 'defaultText', 'min', 'max',
]

// The option fields the editor builds; any other field of a loaded option is
// kept as it was.
const managedFields = ['type', 'title', 'description', 'required', 'default', 'options', 'multiple', 'sensitive', 'min', 'max']

// Characters a userConfig text (option title, description, choice, string
// default) must not contain; see unsafeChar.
const unsafeCharRe = new RegExp(
  '[' +
    '\\u0000-\\u001F\\u007F-\\u009F' + // Cc
    '\\u00AD\\u0600-\\u0605\\u061C\\u06DD\\u070F\\u0890\\u0891\\u08E2\\u180E' + // Cf
    '\\u200B-\\u200F\\u202A-\\u202E\\u2060-\\u2064\\u2066-\\u206F\\uFEFF\\uFFF9-\\uFFFB' +
    '\\u{110BD}\\u{110CD}\\u{13430}-\\u{1343F}\\u{1BCA0}-\\u{1BCA3}\\u{1D173}-\\u{1D17A}\\u{E0001}\\u{E0020}-\\u{E007F}' +
    '\\u2028\\u2029' + // Zl, Zp
    ']',
  'u',
)

/**
 * unsafeChar returns the first code point in s that a userConfig text may not
 * contain, or null when s is fine. Claude Code refuses such text (it could
 * hide or reorder what the user is asked), so the editor does too. Applied to
 * an option's title, description, each choice in "options" and a string
 * default (each item of a list default).
 *
 * The refused set, by code point (inclusive ranges):
 * - controls (Unicode category Cc): U+0000–U+001F, U+007F–U+009F
 *   (this includes tab, line feed and carriage return);
 * - format characters (category Cf, Unicode 17): U+00AD, U+0600–U+0605,
 *   U+061C, U+06DD, U+070F, U+0890–U+0891, U+08E2, U+180E, U+200B–U+200F,
 *   U+202A–U+202E, U+2060–U+2064, U+2066–U+206F, U+FEFF, U+FFF9–U+FFFB,
 *   U+110BD, U+110CD, U+13430–U+1343F, U+1BCA0–U+1BCA3, U+1D173–U+1D17A,
 *   U+E0001, U+E0020–U+E007F. This covers the zero-width characters
 *   (U+200B–U+200D, U+2060, U+FEFF) and every bidirectional-formatting
 *   character (U+061C, U+200E, U+200F, U+202A–U+202E, U+2066–U+2069);
 * - the line and paragraph separators U+2028 (Zl) and U+2029 (Zp).
 * The list is spelled out instead of using \p{Cf} so that a server on an
 * older Unicode table refuses exactly the same set.
 */
export function unsafeChar(s: string): number | null {
  const m = unsafeCharRe.exec(s)
  return m ? (m[0].codePointAt(0) ?? null) : null
}

function codePoint(c: number): string {
  return 'U+' + c.toString(16).toUpperCase().padStart(4, '0')
}

function checkText(where: string, what: string, s: string) {
  const c = unsafeChar(s)
  if (c !== null) {
    throw new Error(`${where}: ${what} contains a control or invisible character (${codePoint(c)})`)
  }
}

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

function copyJSON<T>(v: T): T {
  return JSON.parse(JSON.stringify(v)) as T
}

export function toRows(cfg: UserConfig | undefined | null): UserConfigRow[] {
  return Object.entries(cfg ?? {}).map(([key, o], index) => {
    let defaultText = ''
    if (Array.isArray(o.default)) defaultText = o.default.join('\n')
    else if (o.default !== undefined && o.default !== null) defaultText = String(o.default)
    const fields: UserConfigRowFields = {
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
    const orig: UserConfigRowOrigin = Object.freeze({
      key,
      index,
      option: Object.freeze(copyJSON(o as unknown as Record<string, unknown>)),
      fields: Object.freeze({ ...fields }),
    })
    return { ...fields, orig }
  })
}

// rowEdited: the row was added in the editor, or one of its fields differs
// from what toRows loaded (a change typed back to the old value is no edit).
export function rowEdited(r: UserConfigRow): boolean {
  if (!r.orig) return true
  return rowFieldNames.some((n) => r[n] !== r.orig?.fields[n])
}

// userConfigChanged decides whether the editor changed the userConfig at
// all, on the row state: a row added, removed, moved or edited. `loaded` is
// the list toRows returned when the editor opened.
export function userConfigChanged(rows: UserConfigRow[], loaded: readonly UserConfigRow[]): boolean {
  if (rows.length !== loaded.length) return true
  return rows.some((r, i) => !r.orig || r.orig.index !== i || rowEdited(r))
}

function lines(s: string): string[] {
  return s.split('\n').map((l) => l.trim()).filter((l) => l !== '')
}

function num(s: string, what: string): number {
  const n = Number(s.trim())
  if (s.trim() === '' || !Number.isFinite(n)) throw new Error(`${what} must be a number`)
  return n
}

// build makes the option object from the row fields alone (trimmed, only
// the fields the type allows), or throws naming the problem.
function build(r: UserConfigRowFields, where: string): UserConfigOption {
  if (!r.title.trim()) throw new Error(`${where}: a title is required`)
  if (!r.description.trim()) throw new Error(`${where}: a description is required`)

  const o: UserConfigOption = { type: r.type, title: r.title.trim(), description: r.description.trim() }
  if (r.required) o.required = true
  const isString = r.type === 'string'
  // Any type can be secret (Claude Code keeps the value in the keychain);
  // a secret has no choices and no default.
  const sensitive = r.sensitive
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
  return o
}

function same(a: unknown, b: unknown): boolean {
  return JSON.stringify(a) === JSON.stringify(b)
}

// merge rebuilds an edited loaded option: a field the edit did not change
// (the new value equals what the loaded row gave) keeps its loaded value
// exactly (untrimmed text, explicit false, an empty list), and fields the
// editor has no control for stay. Field order follows the loaded option,
// new fields go after it. A changed type rebuilds every editor field.
function merge(orig: Readonly<Record<string, unknown>>, fresh: UserConfigOption, base: UserConfigOption | null, typeChanged: boolean): Record<string, unknown> {
  const f = fresh as unknown as Record<string, unknown>
  const b = base as unknown as Record<string, unknown> | null
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(orig)) {
    if (!managedFields.includes(k)) {
      out[k] = copyJSON(v)
    } else if (!typeChanged && b && (k in f ? k in b && same(f[k], b[k]) : !(k in b))) {
      out[k] = copyJSON(v)
    } else if (k in f) {
      out[k] = f[k]
    }
  }
  for (const [k, v] of Object.entries(f)) if (!(k in out) && !(k in orig)) out[k] = v
  // A value kept from the loaded option must still fit the edited ones.
  if (out.sensitive === true) {
    delete out.default
    delete out.options
  }
  if (out.multiple === true) delete out.options
  return out
}

// check refuses an option Claude Code would refuse (the server checks it
// again): unsafe characters, choices without a default among them or
// required: true, a secret with a default or choices.
function check(where: string, o: Record<string, unknown>) {
  if (typeof o.title === 'string') checkText(where, 'the title', o.title)
  if (typeof o.description === 'string') checkText(where, 'the description', o.description)
  const options = Array.isArray(o.options) ? (o.options as unknown[]) : null
  if (options) {
    const seen = new Set<string>()
    for (const [n, c] of options.entries()) {
      if (typeof c !== 'string' || c === '') throw new Error(`${where}: a choice is empty`)
      // Named by position: echoing it would show the hidden character's effect.
      checkText(where, `choice ${n + 1}`, c)
      if (seen.has(c)) throw new Error(`${where}: the choice "${c}" is given twice`)
      seen.add(c)
    }
  }
  if (o.sensitive === true && o.default !== undefined) {
    throw new Error(`${where}: a secret has no default (it would be public in git)`)
  }
  if (o.sensitive === true && options) throw new Error(`${where}: a secret has no choices`)
  if (typeof o.default === 'string') checkText(where, 'the default', o.default)
  if (Array.isArray(o.default)) {
    for (const d of o.default as unknown[]) if (typeof d === 'string') checkText(where, 'the default', d)
  }
  if (options) {
    const inChoices = typeof o.default === 'string' && options.includes(o.default)
    if (o.default !== undefined && !inChoices) throw new Error(`${where}: the default must be one of the choices`)
    if (!inChoices && o.required !== true) {
      throw new Error(`${where}: a field with options needs a default among them, or required: true`)
    }
  }
}

function where(r: UserConfigRow, i: number): string {
  const key = r.key.trim()
  return key && unsafeChar(key) === null ? `setting "${key}"` : `setting ${i + 1}`
}

function convertRow(r: UserConfigRow, i: number): Record<string, unknown> {
  const w = where(r, i)
  const key = r.key.trim()
  if (!keyRe.test(key)) {
    throw new Error(`${w}: the key must start with a letter or _, then letters, digits or _`)
  }
  let o: Record<string, unknown>
  if (r.orig && !rowEdited(r)) {
    o = copyJSON(r.orig.option as Record<string, unknown>)
  } else {
    const fresh = build(r, w)
    if (r.orig) {
      let base: UserConfigOption | null = null
      try {
        base = build(r.orig.fields, w)
      } catch {
        base = null
      }
      o = merge(r.orig.option, fresh, base, r.type !== r.orig.fields.type)
    } else {
      o = fresh as unknown as Record<string, unknown>
    }
  }
  check(w, o)
  return o
}

function convert(rows: UserConfigRow[]): { cfg: UserConfig; errors: string[] } {
  const cfg: UserConfig = {}
  const errors: string[] = rows.map(() => '')
  const seen = new Set<string>()
  for (const [i, r] of rows.entries()) {
    const key = r.key.trim()
    try {
      const o = convertRow(r, i)
      if (seen.has(key.toUpperCase())) throw new Error(`${where(r, i)}: the key is used twice`)
      seen.add(key.toUpperCase())
      cfg[key] = o as unknown as UserConfigOption
    } catch (e: unknown) {
      errors[i] = e instanceof Error ? e.message : String(e)
    }
  }
  return { cfg, errors }
}

// rowErrors returns one message per row ('' when the row is fine), for the
// editor to show on the row.
export function rowErrors(rows: UserConfigRow[]): string[] {
  return convert(rows).errors
}

// fromRows builds the userConfig object, or throws an Error naming the first
// problem it finds. A loaded row that was not edited gives back the option
// exactly as loaded; an edited one changes only what the edit changed.
export function fromRows(rows: UserConfigRow[]): UserConfig {
  const { cfg, errors } = convert(rows)
  const first = errors.find((e) => e !== '')
  if (first) throw new Error(first)
  return cfg
}

// envName is how a hook script reads the option.
export function envName(key: string): string {
  return 'CLAUDE_PLUGIN_OPTION_' + key.toUpperCase()
}
