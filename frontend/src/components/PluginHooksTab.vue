<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { api, errMsg, errStatus } from '../api'
import type { HookFile, HookFileStatus, HookVersion, PluginHooks } from '../types'
import DiffView from './DiffView.vue'
import ErrorAlert from './ErrorAlert.vue'
import { useConfirm } from '../composables/useConfirm'

// The hooks tab of the plugin page: the files of the plugin's hooks/ folder.
// Saving or deleting a file never publishes it. An admin reviews the diff of
// all pending files and approves that exact state (its digest); only then
// does git get the files.

const props = defineProps<{ pluginName: string; isAuthed: boolean; isAdmin: boolean }>()
// The plugin version and tab count change on approve/withdraw/write.
const emit = defineEmits<{ changed: [] }>()

const { confirm } = useConfirm()

const hooks = ref<PluginHooks | null>(null)
const loading = ref(true)
const error = ref('')

// reviewedDigest names the state of the hook files this admin has knowingly
// been shown: the first load, the result of their own actions in this tab, or
// a change they acknowledged. A background poll can swap in files someone
// else saved meanwhile; then the live digest differs, the review shows a
// warning and approve stays blocked until the admin acknowledges the new
// state. approve always sends reviewedDigest, never the live digest.
const reviewedDigest = ref('')
const changedSinceReview = computed(() => !!hooks.value && hooks.value.digest !== reviewedDigest.value)
function acknowledgeChange() {
  if (hooks.value) reviewedDigest.value = hooks.value.digest
}
// The state an action of this user returned: shown and reviewed as such.
function setReviewed(h: PluginHooks) {
  hooks.value = h
  reviewedDigest.value = h.digest
}

// refresh keeps the current error: it runs after a failed action, to show
// the state the action failed against. reviewed marks the loaded state as
// seen by the admin; a background poll or a refresh after a failure must not.
async function load(refresh = false, reviewed = !refresh) {
  loading.value = true
  if (!refresh) error.value = ''
  try {
    const h = await api.getHooks(props.pluginName)
    if (reviewed) setReviewed(h)
    else hooks.value = h
  } catch (e: unknown) {
    if (!refresh) error.value = errMsg(e)
  } finally {
    loading.value = false
  }
  loadVersions()
}
watch(() => props.pluginName, () => load(), { immediate: true })

// While a scan waits or runs, poll quietly until its verdict is in.
let pollTimer: ReturnType<typeof setTimeout> | undefined
watch(
  () => hooks.value?.auditRunning,
  (running) => {
    clearTimeout(pollTimer)
    if (running) pollTimer = setTimeout(() => load(true), 4000)
  },
)
onBeforeUnmount(() => clearTimeout(pollTimer))

// ─── Security scan ─────────────────────────────────────────────────
const audit = computed(() => hooks.value?.audit ?? null)
const auditFlagged = computed(
  () => !!audit.value && !audit.value.error && audit.value.riskScore >= (hooks.value?.auditThreshold ?? 70),
)
// Why a plain approve would be refused; '' when it would pass.
const auditBlock = computed(() => {
  const h = hooks.value
  if (!h) return ''
  if (auditFlagged.value) return `the security scan flagged these hooks (risk ${audit.value!.riskScore}).`
  if (!h.auditRequired) return ''
  if (!audit.value) return 'the security scan of these hooks has not finished.'
  if (audit.value.error) return `the security scan failed: ${audit.value.error}`
  return ''
})
const scanning = ref(false)
async function runScan() {
  scanning.value = true
  try {
    await api.runHooksAudit(props.pluginName)
    // A scan changes no content: a new digest here means someone else
    // changed the files, which the admin has not seen. Not reviewed.
    await load(true)
  } catch (e: unknown) {
    error.value = errMsg(e)
  } finally {
    scanning.value = false
  }
}

// ─── History ───────────────────────────────────────────────────────
const versions = ref<HookVersion[]>([])
const openVersion = ref<HookVersion | null>(null)
async function loadVersions() {
  try {
    versions.value = await api.listHookVersions(props.pluginName)
  } catch {
    versions.value = []
  }
}
async function toggleVersion(v: HookVersion) {
  if (openVersion.value?.seq === v.seq) {
    openVersion.value = null
    return
  }
  try {
    openVersion.value = await api.getHookVersion(props.pluginName, v.seq)
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}
const actionLabel: Record<HookVersion['action'], string> = {
  approve: 'approved',
  withdraw: 'withdrawn',
  'auto-withdraw': 'withdrawn by scan',
}
async function restore(v: HookVersion) {
  const ok = await confirm({
    title: `Restore version ${v.seq}`,
    message: `Replace the saved hook files with version ${v.seq} (plugin ${v.pluginVersion})? Files that version does not have are deleted. Nothing is published: an admin must approve the restored files again.`,
    confirmLabel: 'Restore',
  })
  if (!ok) return
  try {
    setReviewed(await api.restoreHookVersion(props.pluginName, v.seq))
    openVersion.value = null
    emit('changed')
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

const files = computed(() => hooks.value?.files ?? [])
const pendingFiles = computed(() => files.value.filter((f) => f.status !== 'approved'))

// The plugin's userConfig is part of the reviewed bundle: a hook can run its
// values. A change shows in the review as one more entry, diffed as
// pretty-printed JSON in the stored option order (JSON.parse keeps it: the
// keys are identifiers, never array-index-like).
const userConfigChanged = computed(() => hooks.value?.userConfig?.status === 'changed')
function prettyUserConfig(text: string | null | undefined): string {
  if (!text || text === '{}') return ''
  try {
    return JSON.stringify(JSON.parse(text), null, 2) + '\n'
  } catch {
    return text
  }
}
const userConfigOld = computed(() => prettyUserConfig(hooks.value?.userConfig?.approved))
const userConfigNew = computed(() => prettyUserConfig(hooks.value?.userConfig?.live))
const hasPendingChanges = computed(() => pendingFiles.value.length > 0 || userConfigChanged.value)
const pendingTitle = computed(() => {
  const parts: string[] = []
  const n = pendingFiles.value.length
  if (n) parts.push(`${n} file${n === 1 ? '' : 's'}`)
  if (userConfigChanged.value) parts.push('plugin settings')
  return parts.join(' + ')
})
const hasConfig = computed(() => files.value.some((f) => f.path === 'hooks.json' && f.status !== 'deleted'))

const statusLabel: Record<HookFileStatus, string> = {
  approved: 'published',
  added: 'new — not published',
  changed: 'changed — not published',
  deleted: 'deleted — still published',
}

function fmtSize(n: number): string {
  return n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`
}
function fmt(d?: string | null) {
  return d ? new Date(d).toLocaleString() : ''
}

// ─── View one file ─────────────────────────────────────────────────
const viewing = ref<string | null>(null)
const viewed = computed(() => files.value.find((f) => f.path === viewing.value) ?? null)
function toggleView(f: HookFile) {
  viewing.value = viewing.value === f.path ? null : f.path
}

// ─── Add / edit ────────────────────────────────────────────────────
// editing is null (closed), '' (adding) or the path being edited.
const editing = ref<string | null>(null)
const form = ref({ path: '', content: '' })
const saving = ref(false)
const formError = ref('')

const configTemplate = `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "\\"\${CLAUDE_PLUGIN_ROOT}/hooks/on-start.sh\\""
          }
        ]
      }
    ]
  }
}
`

function startAdd() {
  form.value = hasConfig.value ? { path: '', content: '' } : { path: 'hooks.json', content: configTemplate }
  formError.value = ''
  editing.value = ''
}
function startEdit(f: HookFile) {
  form.value = { path: f.path, content: f.content ?? f.approvedContent ?? '' }
  formError.value = ''
  editing.value = f.path
}
function cancelEdit() {
  editing.value = null
  formError.value = ''
}

async function save() {
  const path = form.value.path.trim()
  if (!path) {
    formError.value = 'path is required'
    return
  }
  saving.value = true
  formError.value = ''
  try {
    setReviewed(await api.putHookFile(props.pluginName, path, form.value.content))
    editing.value = null
    emit('changed')
  } catch (e: unknown) {
    formError.value = errMsg(e)
  } finally {
    saving.value = false
  }
}

async function remove(f: HookFile) {
  const published = f.status !== 'added'
  const ok = await confirm({
    title: `Delete hooks/${f.path}`,
    message: published
      ? 'The file stays in git until an admin approves the removal.'
      : 'The file was never published, so it is gone at once.',
    confirmLabel: 'Delete file',
    danger: true,
  })
  if (!ok) return
  try {
    setReviewed(await api.deleteHookFile(props.pluginName, f.path))
    if (viewing.value === f.path) viewing.value = null
    emit('changed')
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

// ─── Admin: approve / withdraw ─────────────────────────────────────
async function approve() {
  if (!hooks.value || changedSinceReview.value) return
  // The digest of the state the admin reviewed; captured before the dialog,
  // so a poll that lands while it is open cannot change what is approved.
  const digest = reviewedDigest.value
  const entries = pendingFiles.value.map((f) => `  ${f.status}: hooks/${f.path}`)
  if (userConfigChanged.value) entries.push('  changed: plugin settings (userConfig)')
  const list = entries.join('\n')
  const block = auditBlock.value
  const ok = await confirm({
    title: block ? 'Approve without a clean scan' : 'Approve and publish the hooks',
    message:
      `Publish this state of the hook files and plugin settings?\n\n${list}\n\n` +
      (block ? `Warning: ${block} The override is recorded in the history.\n\n` : '') +
      'Hooks run commands on the computer of every user who installs this plugin. Approve only if you read every change above and trust it.',
    confirmLabel: block ? 'Approve anyway' : 'Approve and publish',
    danger: !!block,
  })
  if (!ok) return
  try {
    setReviewed(await api.approveHooks(props.pluginName, digest, !!block))
    emit('changed')
  } catch (e: unknown) {
    // 409: the files changed after the admin reviewed them. Show the new
    // state and the warning; the admin has to review it again.
    const stale = errStatus(e) === 409
    error.value = stale ? `${errMsg(e)} — the review below is updated` : errMsg(e)
    await load(true)
    if (stale) reviewedDigest.value = ''
  }
}

async function withdraw() {
  const ok = await confirm({
    title: 'Withdraw all hooks',
    message: 'This removes every hook file from git now. Users stop running the hooks on their next plugin update. The files stay here and can be approved again.',
    confirmLabel: 'Withdraw hooks',
    danger: true,
  })
  if (!ok) return
  try {
    setReviewed(await api.withdrawHooks(props.pluginName))
    emit('changed')
  } catch (e: unknown) {
    error.value = errMsg(e)
    await load(true)
  }
}
</script>

<template>
  <div class="hk">
    <div class="hk-toolbar">
      <span v-if="files.length" class="hk-toolbar__count">
        {{ files.length }} file{{ files.length === 1 ? '' : 's' }}
      </span>
      <span v-if="hooks?.status === 'pending'" class="hk-badge hk-badge--pending">⏳ pending approval</span>
      <span v-else-if="hooks?.status === 'approved'" class="hk-badge">published</span>
      <span class="hk-spacer"></span>
      <button
        v-if="isAuthed && editing === null"
        type="button"
        class="hk-btn hk-btn--primary"
        @click="startAdd"
      >+ new hook file</button>
      <button
        v-if="isAdmin && hooks?.published"
        type="button"
        class="hk-btn hk-btn--danger"
        @click="withdraw"
      >withdraw all</button>
    </div>

    <p class="hk-warn">
      hooks run commands on the computer of every user who installs this plugin.
      the files are published in <code>hooks/</code> at the plugin root only after an admin
      reviewed and approved them — also when an admin writes them.
    </p>

    <p v-if="hooks?.modules?.length" class="hk-mod" aria-label="mod module">
      this plugin is a <strong>mod</strong>: <code>hooks.json</code> names the module
      <code v-for="m in hooks.modules" :key="m">hooks/{{ m }}</code>. claude code loads it into every
      session, with the plugin's settings (<code>userConfig</code>) as its options. review it and every
      file it imports like a script.
    </p>
    <p v-if="hooks?.missingModules?.length" class="hk-warn hk-warn--bad" role="alert">
      <code>hooks.json</code> names
      <code v-for="m in hooks.missingModules" :key="m">hooks/{{ m }}</code>, but that file is not here.
      add it before an admin can approve the hooks.
    </p>

    <ErrorAlert :message="error" />

    <form
      v-if="editing !== null"
      class="hk-block"
      aria-label="hook file form"
      @submit.prevent="save"
    >
      <header class="hk-block__title">{{ editing === '' ? 'new hook file' : `edit hooks/${editing}` }}</header>
      <label class="hk-label" for="hook-path">path</label>
      <input
        id="hook-path"
        v-model="form.path"
        class="hk-input"
        :disabled="editing !== ''"
        placeholder="hooks.json or scripts/on-start.sh"
        required
      />
      <p class="hk-hint">
        relative to <code>hooks/</code>. <code>hooks.json</code> is the hook config; other files are the
        scripts it runs (<code>${CLAUDE_PLUGIN_ROOT}/hooks/…</code>). a mod adds
        <code>"modules": ["./register.ts"]</code> to <code>hooks.json</code> and ships that module here.
        text only; a file starting with <code>#!</code> is published as executable.
      </p>
      <label class="hk-label" for="hook-content">content</label>
      <textarea id="hook-content" v-model="form.content" class="hk-input hk-textarea" rows="18" spellcheck="false"></textarea>
      <ErrorAlert :message="formError" />
      <div class="hk-actions">
        <button type="button" class="hk-btn" :disabled="saving" @click="cancelEdit">cancel</button>
        <button type="submit" class="hk-btn hk-btn--primary" :disabled="saving">
          {{ saving ? 'saving…' : 'save' }}
        </button>
      </div>
    </form>

    <p v-if="loading && !hooks" class="hk-hint">loading…</p>
    <div v-else-if="files.length === 0" class="hk-empty">
      <p class="hk-empty__line"><span class="hk-empty__prompt">$</span> no hooks yet</p>
      <p class="hk-hint">
        start with <code>hooks.json</code>, the claude code hook config. installing the plugin
        turns the hooks on once an admin approved them.
      </p>
    </div>

    <table v-else class="hk-table">
      <thead>
        <tr>
          <th>path</th>
          <th>state</th>
          <th>size</th>
          <th>updated</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="f in files" :key="f.path">
          <td class="hk-table__path">
            <code>hooks/{{ f.path }}</code>
            <span v-if="f.executable" class="hk-exec" title="starts with #!: published with mode 0755">exec</span>
          </td>
          <td>
            <span :class="['hk-badge', { 'hk-badge--pending': f.status !== 'approved' }]">{{ statusLabel[f.status] }}</span>
          </td>
          <td class="hk-table__muted">{{ fmtSize(f.sizeBytes) }}</td>
          <td class="hk-table__muted">
            {{ fmt(f.updatedAt) }}<template v-if="f.updatedByName"> · {{ f.updatedByName }}</template>
          </td>
          <td class="hk-table__act">
            <button type="button" class="hk-btn" :aria-label="`view ${f.path}`" @click="toggleView(f)">
              {{ viewing === f.path ? 'hide' : 'view' }}
            </button>
            <template v-if="isAuthed">
              <button type="button" class="hk-btn" :aria-label="`edit ${f.path}`" @click="startEdit(f)">edit</button>
              <button
                v-if="f.status !== 'deleted'"
                type="button"
                class="hk-btn hk-btn--danger"
                :aria-label="`delete ${f.path}`"
                @click="remove(f)"
              >delete</button>
            </template>
          </td>
        </tr>
      </tbody>
    </table>

    <div v-if="viewed" class="hk-block" aria-label="hook file content">
      <header class="hk-block__title">hooks/{{ viewed.path }}</header>
      <pre class="hk-pre">{{ viewed.content ?? viewed.approvedContent }}</pre>
    </div>

    <section v-if="hasPendingChanges" class="hk-block hk-review" aria-label="pending hook changes">
      <header class="hk-block__title">pending changes — {{ pendingTitle }}</header>
      <div v-if="changedSinceReview" class="hk-warn hk-warn--bad hk-stale" role="alert" aria-label="hook files changed">
        <p class="hk-stale__text">
          The hook files changed since you opened this page. Review the changes again before you approve.
        </p>
        <button type="button" class="hk-btn" @click="acknowledgeChange">I have reviewed the new state</button>
      </div>
      <p class="hk-hint">
        git keeps the published files until an admin approves. the diff shows the published text (−)
        against the saved text (+).
      </p>
      <div v-for="f in pendingFiles" :key="f.path" class="hk-diff">
        <p class="hk-diff__head"><code>hooks/{{ f.path }}</code> <span class="hk-badge hk-badge--pending">{{ f.status }}</span></p>
        <DiffView :old-text="f.approvedContent ?? ''" :new-text="f.content ?? ''" mode="unified" />
      </div>
      <div v-if="userConfigChanged" class="hk-diff" aria-label="plugin settings change">
        <p class="hk-diff__head">
          plugin settings (<code>userConfig</code>) <span class="hk-badge hk-badge--pending">changed</span>
        </p>
        <p class="hk-hint">
          hooks get these values ($CLAUDE_PLUGIN_OPTION_&lt;KEY&gt;, <code>${user_config.KEY}</code>, a mod's options),
          so plugin.json keeps the approved settings until the hooks are approved again.
        </p>
        <DiffView :old-text="userConfigOld" :new-text="userConfigNew" mode="unified" />
      </div>
      <div class="hk-scan" aria-label="security scan">
        <p class="hk-diff__head">
          security scan
          <span v-if="hooks?.auditRunning" class="hk-badge hk-badge--pending">running…</span>
          <span v-else-if="!audit" class="hk-badge">not scanned</span>
          <span v-else-if="audit.error" class="hk-badge hk-badge--bad">failed</span>
          <span v-else :class="['hk-badge', { 'hk-badge--bad': auditFlagged }]">
            risk {{ audit.riskScore }} · {{ audit.riskLevel }}
          </span>
          <button
            v-if="isAdmin && !hooks?.auditRunning"
            type="button"
            class="hk-btn hk-scan__run"
            :disabled="scanning"
            @click="runScan"
          >{{ audit ? 'scan again' : 'scan now' }}</button>
        </p>
        <p v-if="audit?.error" class="hk-hint">{{ audit.error }}</p>
        <p v-else-if="audit?.summary" class="hk-hint">{{ audit.summary }}</p>
        <ul v-if="audit && audit.findings.length" class="hk-findings">
          <li v-for="(f, i) in audit.findings" :key="i">
            <span class="hk-badge hk-badge--bad">{{ f.severity }}</span> {{ f.category }}: {{ f.detail }}
          </li>
        </ul>
        <p v-if="auditBlock && isAdmin" class="hk-hint hk-scan__block">{{ auditBlock }} you can still approve, as an override.</p>
      </div>
      <div class="hk-actions">
        <button
          v-if="isAdmin"
          type="button"
          :class="['hk-btn', auditBlock ? 'hk-btn--danger' : 'hk-btn--primary']"
          :disabled="!!hooks?.missingModules?.length || changedSinceReview"
          :title="
            hooks?.missingModules?.length
              ? 'a module named in hooks.json is missing'
              : changedSinceReview
                ? 'the hook files changed: review them again first'
                : undefined
          "
          @click="approve"
        >{{ auditBlock ? 'approve anyway' : 'approve and publish' }}</button>
        <span v-else class="hk-hint">an admin must review and approve these changes.</span>
      </div>
    </section>

    <section v-if="versions.length" class="hk-block" aria-label="hook history">
      <header class="hk-block__title">history</header>
      <table class="hk-table">
        <tbody>
          <tr v-for="v in versions" :key="v.seq">
            <td class="hk-table__muted">#{{ v.seq }}</td>
            <td>
              <span :class="['hk-badge', { 'hk-badge--bad': v.action !== 'approve' || v.auditOverride }]">
                {{ actionLabel[v.action] }}<template v-if="v.auditOverride"> · override</template>
              </span>
            </td>
            <td class="hk-table__muted">v{{ v.pluginVersion }}</td>
            <td class="hk-table__muted">
              {{ fmt(v.createdAt) }} · {{ v.createdByName ?? (v.action === 'auto-withdraw' ? 'security scan' : '—') }}
            </td>
            <td class="hk-table__act">
              <template v-if="v.action === 'approve'">
                <button type="button" class="hk-btn" :aria-label="`view version ${v.seq}`" @click="toggleVersion(v)">
                  {{ openVersion?.seq === v.seq ? 'hide' : `${v.fileCount} files` }}
                </button>
                <button
                  v-if="isAuthed"
                  type="button"
                  class="hk-btn"
                  :aria-label="`restore version ${v.seq}`"
                  @click="restore(v)"
                >restore</button>
              </template>
              <span v-else-if="v.note" class="hk-hint">{{ v.note }}</span>
            </td>
          </tr>
        </tbody>
      </table>
      <div v-if="openVersion" aria-label="hook version files">
        <p v-if="openVersion.note" class="hk-hint">{{ openVersion.note }}</p>
        <div v-for="f in openVersion.files" :key="f.path" class="hk-diff">
          <p class="hk-diff__head"><code>hooks/{{ f.path }}</code></p>
          <pre class="hk-pre">{{ f.content }}</pre>
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.hk-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin: 0 0 12px;
}
.hk-toolbar__count {
  font-family: var(--mono);
  font-size: 11px;
  color: var(--muted);
  letter-spacing: 0.08em;
}
.hk-spacer { flex: 1; }
.hk-warn {
  margin: 0 0 18px;
  padding: 8px 12px;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--text-soft);
  border-left: 2px solid var(--rust);
  background: rgb(var(--rust-rgb) / 0.06);
}
.hk-btn {
  background: transparent;
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 6px 12px;
  margin: 0;
  font-family: var(--mono);
  font-size: 11.5px;
  font-weight: 500;
  text-transform: lowercase;
  line-height: 1.5;
  cursor: pointer;
}
.hk-btn::before { display: none; content: none; }
.hk-btn:hover { background: transparent; color: var(--accent); border-color: var(--accent); transform: none; }
.hk-btn:disabled { opacity: 0.35; cursor: not-allowed; }
.hk-btn--primary { background: var(--accent); border-color: var(--accent); font-weight: 700; }
.hk-btn--primary:hover { color: var(--bg); background: var(--text); border-color: var(--text); }
.hk-btn--danger { color: var(--rust); border-color: rgb(var(--rust-rgb) / 0.5); }
.hk-btn--danger:hover { color: var(--text); background: var(--rust); border-color: var(--rust); }
.hk-mod {
  margin: 0 0 18px;
  padding: 8px 12px;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--text-soft);
  border-left: 2px solid var(--accent);
  background: var(--bg-2);
}
.hk-mod code + code::before,
.hk-warn code + code::before { content: ', '; }
.hk-warn--bad { color: var(--rust); }
.hk-stale { margin-bottom: 12px; }
.hk-stale__text { margin: 0 0 8px; }
.hk-badge {
  display: inline-flex;
  padding: 1px 7px;
  font-family: var(--mono);
  font-size: 9.5px;
  font-weight: 700;
  letter-spacing: 0.14em;
  text-transform: uppercase;
  color: var(--muted);
  border: 1px solid var(--border);
  white-space: nowrap;
}
.hk-badge--pending { color: var(--accent-2); }
.hk-badge--bad { color: var(--rust); border-color: rgb(var(--rust-rgb) / 0.5); }
.hk-scan { margin: 18px 0 0; }
.hk-scan__run { margin-left: 8px; padding: 2px 8px; }
.hk-scan__block { color: var(--rust); }
.hk-findings { margin: 6px 0 0; padding-left: 18px; font-size: 12px; line-height: 1.55; }
.hk-exec {
  margin-left: 6px;
  font-family: var(--mono);
  font-size: 9.5px;
  color: var(--muted);
  border: 1px dashed var(--border);
  padding: 0 5px;
}
.hk-block {
  margin: 0 0 24px;
  padding: 0 0 0 16px;
  border-left: 2px solid var(--border);
}
.hk-block__title {
  margin-bottom: 8px;
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 700;
  letter-spacing: 0.28em;
  text-transform: uppercase;
  color: var(--accent);
}
.hk-review { border-left-color: var(--accent-2); }
.hk-label {
  display: block;
  margin: 14px 0 6px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--text-soft);
}
.hk-input {
  width: 100%;
  box-sizing: border-box;
  background: var(--bg-2);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 8px 12px;
  font-family: var(--mono);
  font-size: 13px;
  outline: none;
}
.hk-input:focus { border-color: var(--accent); }
.hk-textarea { resize: vertical; line-height: 1.5; tab-size: 2; }
.hk-hint {
  margin: 4px 0 0;
  font-size: 11.5px;
  color: var(--muted);
  line-height: 1.5;
}
.hk-actions {
  display: flex;
  gap: 6px;
  align-items: center;
  margin-top: 14px;
}
.hk-empty { margin: 12px 0 24px; }
.hk-empty__line { margin: 0; font-family: var(--mono); font-size: 13px; color: var(--text-soft); }
.hk-empty__prompt { color: var(--accent); margin-right: 6px; }
.hk-table {
  width: 100%;
  border-collapse: collapse;
  margin: 0 0 24px;
  font-size: 12.5px;
}
.hk-table th {
  text-align: left;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--muted);
  padding: 6px 8px;
  border-bottom: 1px solid var(--border);
}
.hk-table td {
  padding: 8px;
  border-bottom: 1px solid var(--border);
  vertical-align: middle;
}
.hk-table__path code { font-size: 12.5px; word-break: break-all; }
.hk-table__muted { color: var(--muted); font-size: 11.5px; white-space: nowrap; }
.hk-table__act { white-space: nowrap; text-align: right; }
.hk-table__act .hk-btn + .hk-btn { margin-left: 4px; }
.hk-pre {
  margin: 0;
  padding: 12px 14px;
  max-height: 480px;
  overflow: auto;
  background: var(--bg);
  border: 1px solid var(--border);
  font-family: var(--mono);
  font-size: 12px;
  line-height: 1.5;
  white-space: pre;
}
.hk-diff { margin: 14px 0 0; }
.hk-diff__head { margin: 0 0 6px; font-size: 12.5px; }
@media (max-width: 640px) {
  .hk-table th:nth-child(3), .hk-table td:nth-child(3),
  .hk-table th:nth-child(4), .hk-table td:nth-child(4) { display: none; }
  .hk-table__act { white-space: normal; }
}
</style>
