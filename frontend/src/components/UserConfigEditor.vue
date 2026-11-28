<script setup lang="ts">
// Edits a plugin's userConfig: the settings Claude Code asks the user for
// when they enable the plugin. v-model is the list of rows (see
// userConfig.ts); the parent turns them into the object on save.
import { emptyRow, envName, userConfigTypes, type UserConfigRow } from '../userConfig'

const rows = defineModel<UserConfigRow[]>({ required: true })
// One message per row ('' = fine), shown on the row; see rowErrors.
defineProps<{ errors?: string[] }>()

function add() {
  rows.value = [...rows.value, emptyRow()]
}

function remove(i: number) {
  rows.value = rows.value.filter((_, j) => j !== i)
}

function move(i: number, d: -1 | 1) {
  const j = i + d
  if (j < 0 || j >= rows.value.length) return
  const next = [...rows.value]
  ;[next[i], next[j]] = [next[j], next[i]]
  rows.value = next
}
</script>

<template>
  <div class="uc" aria-label="settings editor">
    <p class="uc-hint">
      claude code asks for these when a user enables the plugin, in this order. hooks read a value as
      <code>$CLAUDE_PLUGIN_OPTION_&lt;KEY&gt;</code>, a mod module gets it in its options, MCP servers,
      skills and agents use <code>${user_config.KEY}</code>. a <em>secret</em> value stays in the user's
      keychain and never reaches this server.
    </p>

    <fieldset v-for="(r, i) in rows" :key="i" class="uc-row">
      <legend class="uc-row__legend">
        setting {{ i + 1 }}<span v-if="r.key"> · <code>{{ envName(r.key) }}</code></span>
      </legend>
      <div class="uc-grid">
        <label class="uc-field">
          <span class="uc-label">key</span>
          <input v-model="r.key" class="uc-input" placeholder="apiUrl" spellcheck="false" />
        </label>
        <label class="uc-field uc-field--narrow">
          <span class="uc-label">type</span>
          <select v-model="r.type" class="uc-input">
            <option v-for="t in userConfigTypes" :key="t" :value="t">{{ t }}</option>
          </select>
        </label>
        <label class="uc-field">
          <span class="uc-label">title</span>
          <input v-model="r.title" class="uc-input" placeholder="API URL" />
        </label>
      </div>
      <label class="uc-field">
        <span class="uc-label">description</span>
        <input v-model="r.description" class="uc-input" placeholder="what the value is for" />
      </label>

      <div class="uc-checks">
        <label><input v-model="r.required" type="checkbox" /> required</label>
        <label><input v-model="r.sensitive" type="checkbox" /> secret</label>
        <label v-if="r.type === 'string'"><input v-model="r.multiple" type="checkbox" /> list of values</label>
      </div>

      <div class="uc-grid">
        <label v-if="r.type === 'string' && !r.multiple && !r.sensitive" class="uc-field">
          <span class="uc-label">choices (one per line, optional)</span>
          <textarea v-model="r.choices" class="uc-input" rows="2" spellcheck="false"></textarea>
        </label>
        <template v-if="r.type === 'number'">
          <label class="uc-field uc-field--narrow">
            <span class="uc-label">min</span>
            <input v-model="r.min" class="uc-input" inputmode="decimal" />
          </label>
          <label class="uc-field uc-field--narrow">
            <span class="uc-label">max</span>
            <input v-model="r.max" class="uc-input" inputmode="decimal" />
          </label>
        </template>
        <label v-if="!r.sensitive" class="uc-field">
          <span class="uc-label">default{{ r.type === 'string' && r.multiple ? ' (one per line)' : '' }}</span>
          <select v-if="r.type === 'boolean'" v-model="r.defaultText" class="uc-input">
            <option value="">none</option>
            <option value="true">true</option>
            <option value="false">false</option>
          </select>
          <textarea
            v-else-if="r.type === 'string' && r.multiple"
            v-model="r.defaultText"
            class="uc-input"
            rows="2"
            spellcheck="false"
          ></textarea>
          <input v-else v-model="r.defaultText" class="uc-input" spellcheck="false" />
        </label>
        <p v-else class="uc-hint uc-hint--inline">a secret has no default: it would be public in git.</p>
      </div>

      <p v-if="errors?.[i]" class="uc-error" role="alert" :aria-label="`setting ${i + 1} problem`">{{ errors?.[i] }}</p>

      <div class="uc-actions">
        <button type="button" class="uc-btn" :disabled="i === 0" aria-label="move up" @click="move(i, -1)">↑</button>
        <button type="button" class="uc-btn" :disabled="i === rows.length - 1" aria-label="move down" @click="move(i, 1)">↓</button>
        <button type="button" class="uc-btn uc-btn--danger" @click="remove(i)">remove</button>
      </div>
    </fieldset>

    <button type="button" class="uc-btn" @click="add">+ add setting</button>
  </div>
</template>

<style scoped>
.uc { margin-top: 6px; }
.uc-hint {
  margin: 0 0 10px;
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--muted);
}
.uc-hint--inline { align-self: end; margin: 0; }
.uc-row {
  margin: 0 0 12px;
  padding: 10px 12px 12px;
  border: 1px solid var(--border);
  min-width: 0;
}
.uc-row__legend {
  padding: 0 6px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  color: var(--text-soft);
}
.uc-row__legend code { text-transform: none; letter-spacing: 0; }
.uc-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
}
.uc-field {
  display: block;
  flex: 1 1 180px;
  min-width: 0;
  margin-top: 8px;
}
.uc-field--narrow { flex: 0 1 120px; }
.uc-label {
  display: block;
  margin: 0 0 4px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  color: var(--text-soft);
}
.uc-input {
  width: 100%;
  background: var(--bg-2);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 6px 10px;
  font-family: var(--mono);
  font-size: 12.5px;
  outline: none;
}
.uc-input:focus { border-color: var(--accent); }
.uc-checks {
  display: flex;
  flex-wrap: wrap;
  gap: 16px;
  margin-top: 10px;
  font-family: var(--mono);
  font-size: 12px;
  color: var(--text-soft);
}
.uc-error {
  margin: 10px 0 0;
  font-family: var(--mono);
  font-size: 12px;
  color: var(--rust);
}
.uc-actions {
  display: flex;
  gap: 6px;
  margin-top: 10px;
}
.uc-btn {
  background: transparent;
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 4px 10px;
  font-family: var(--mono);
  font-size: 11.5px;
  cursor: pointer;
}
.uc-btn:hover { color: var(--accent); border-color: var(--accent); }
.uc-btn:disabled { opacity: 0.35; cursor: not-allowed; }
.uc-btn--danger { color: var(--rust); }
</style>
