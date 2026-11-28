<script setup lang="ts">
import { onMounted, onUnmounted, ref, computed, watch } from 'vue'
import { useRoute, useRouter, RouterLink } from 'vue-router'
import { storeToRefs } from 'pinia'
import { api, errMsg, errStatus } from '../api'
import type { Agent, McpServer, McpServerType, Skill, UserConfig } from '../types'
import ErrorAlert from '../components/ErrorAlert.vue'
import PluginHooksTab from '../components/PluginHooksTab.vue'
import UserConfigEditor from '../components/UserConfigEditor.vue'
import { envName, fromRows, rowErrors, toRows, userConfigChanged, type UserConfigRow } from '../userConfig'
import ErrorView from './ErrorView.vue'
import { useAuthStore } from '../stores/auth'
import { usePluginStore } from '../stores/plugins'
import { useConfirm } from '../composables/useConfirm'
import { usePrompt } from '../composables/usePrompt'

const { confirm } = useConfirm()
const { prompt } = usePrompt()

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const pluginStore = usePluginStore()
const { current: plugin } = storeToRefs(pluginStore)
const deletedSkills = ref<Skill[]>([])

// ─── Sortable skills table ──────────────────────────────────────────
type SkillSortKey = 'name' | 'description' | 'updatedAt'
const skillColumns: { key: SkillSortKey; label: string }[] = [
  { key: 'name', label: 'name' },
  { key: 'description', label: 'description' },
  { key: 'updatedAt', label: 'updated' },
]
const sortKey = ref<SkillSortKey>('name')
const sortAsc = ref(true)
function toggleSort(key: SkillSortKey) {
  if (sortKey.value === key) sortAsc.value = !sortAsc.value
  else { sortKey.value = key; sortAsc.value = true }
}
const search = ref('')

const sortedSkills = computed(() => {
  const key = sortKey.value
  const dir = sortAsc.value ? 1 : -1
  return [...(plugin.value?.skills ?? [])].sort((a, b) => {
    const av = (a[key] ?? '').toString()
    const bv = (b[key] ?? '').toString()
    return av.localeCompare(bv, undefined, { numeric: true, sensitivity: 'base' }) * dir
  })
})

// Search across every visible column, case-insensitive "contains". The
// updated column matches its displayed (formatted) text, not the raw ISO.
const visibleSkills = computed(() => {
  const q = search.value.trim().toLowerCase()
  if (!q) return sortedSkills.value
  return sortedSkills.value.filter((s) =>
    skillColumns.some((col) => {
      const raw = (s[col.key] ?? '').toString()
      const text = col.key === 'updatedAt' ? fmt(raw) : raw
      return text.toLowerCase().includes(q)
    }),
  )
})
const sortedAgents = computed(() =>
  [...(plugin.value?.agents ?? [])].sort((a, b) => a.name.localeCompare(b.name)),
)
const loading = ref(true)
const error = ref('')
// When the *initial load* fails (missing plugin, server error) we take over
// the whole view with a full-page ErrorView. In-page action errors (failed
// edit/delete) keep `loadErrorCode` null and surface as an inline alert so the
// loaded plugin stays on screen.
const loadErrorCode = ref<number | null>(null)
const copied = ref('')
type PluginTab = 'skills' | 'agents' | 'mcp' | 'hooks' | 'connect'
// ?tab=mcp / ?tab=hooks (used by the admin approval alerts and the audit page)
// opens a tab.
function tabFromQuery(tab: unknown): PluginTab {
  return tab === 'agents' || tab === 'mcp' || tab === 'hooks' || tab === 'connect' ? tab : 'skills'
}
const activeTab = ref<PluginTab>(tabFromQuery(route.query.tab))
// In enterprise mode the manual install command is tucked behind expert mode,
// since plugins are normally enabled fleet-wide via managed settings.
const expertMode = ref(false)

const editing = ref(false)
const saving = ref(false)
const editError = ref('')
const editForm = ref({
  description: '',
  displayName: '',
  authorName: '',
  authorEmail: '',
  authorUrl: '',
  homepage: '',
  license: '',
  // One per line in the form (a keyword may contain a comma); a list in the API.
  keywords: '',
  types: '',
})
const editUserConfig = ref<UserConfigRow[]>([])
// The rows as loaded when the form opened: userConfig is sent only when the
// editor's rows differ from these (see userConfigChanged), so saving other
// metadata never rewrites it.
let loadedUserConfig: UserConfigRow[] = []
// Set by a save the settings refused: the editor then marks each bad row,
// live while it is fixed.
const showUserConfigErrors = ref(false)
const userConfigErrors = computed(() => (showUserConfigErrors.value ? rowErrors(editUserConfig.value) : []))
const userConfigEntries = computed(() => Object.entries(plugin.value?.userConfig ?? {}))

const isOwner = computed(() =>
  !!(plugin.value && auth.user && plugin.value.ownerId === auth.user.id),
)
const isAdmin = computed(() => !!auth.user?.isAdmin)
// Owners manage their own plugins; admins can manage (edit/delete) any plugin.
const canManage = computed(() => isOwner.value || isAdmin.value)
const isAuthed = computed(() => !!auth.user)

const installCmd = computed(() => {
  if (!plugin.value) return ''
  const market = auth.marketplaceName
  return market
    ? `/plugin install ${plugin.value.name}@${market}`
    : `/plugin install ${plugin.value.name}`
})

function fmt(d?: string | null) {
  if (!d) return ''
  return new Date(d).toLocaleString()
}
function fmtDate(d?: string | null) {
  if (!d) return ''
  return new Date(d).toLocaleDateString()
}
function fmtTime(d?: string | null) {
  if (!d) return ''
  return new Date(d).toLocaleTimeString()
}

async function copy(text: string, label: string) {
  try {
    await navigator.clipboard.writeText(text)
    copied.value = label
    setTimeout(() => { if (copied.value === label) copied.value = '' }, 1500)
  } catch {}
}

async function load() {
  loading.value = true
  error.value = ''
  loadErrorCode.value = null
  try {
    const name = route.params.name as string
    await pluginStore.loadPlugin(name)
    deletedSkills.value = await api.listDeletedSkills(name)
  } catch (e: unknown) {
    error.value = errMsg(e)
    loadErrorCode.value = errStatus(e) ?? 500
  } finally {
    loading.value = false
  }
}

// After a hooks change: refresh the version and the tab count without the
// full-page loading state, so the hooks tab stays mounted.
async function reloadPluginQuietly() {
  if (!plugin.value) return
  try { await pluginStore.loadPlugin(plugin.value.name) } catch {}
}

async function restoreSkill(name: string) {
  if (!plugin.value) return
  try {
    await api.restoreSkill(plugin.value.name, name)
    await load()
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

// lockTitle composes the hover tooltip for a locked skill or agent: how it was
// locked, by whom, and why.
function lockTitle(s: Skill | Agent): string {
  if (!s.locked) return ''
  const who = s.lockSource === 'audit' ? 'security audit' : (s.lockedByName || 'an admin')
  const parts = [`locked by ${who}`]
  if (s.lockReason) parts.push(s.lockReason)
  return parts.join(' — ')
}

// Admin-only. Locking withdraws the skill from git, the external mirror, and
// MCP; it stays visible here marked as locked. Unlocking restores it.
async function lockSkill(name: string) {
  if (!plugin.value) return
  const reason = await prompt({
    title: `Lock skill "${name}"`,
    message: 'Locking withdraws this skill from git, the external mirror, and MCP. It stays visible here, marked as locked. Add an optional reason:',
    placeholder: 'e.g. under security review',
    confirmLabel: 'Lock skill',
  })
  if (reason === null) return
  try {
    await api.lockSkill(plugin.value.name, name, reason)
    await load()
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

async function unlockSkill(name: string) {
  if (!plugin.value) return
  const ok = await confirm({
    title: `Unlock skill "${name}"`,
    message: 'This restores the skill to git, the external mirror, and MCP. If the audit locked it automatically, future audit runs will not re-lock it.',
    confirmLabel: 'Unlock',
  })
  if (!ok) return
  try {
    await api.unlockSkill(plugin.value.name, name)
    await load()
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

// ─── Audit gate ─────────────────────────────────────────────────────
// A pending item is saved but not published until its security check passes.
// "checking" resolves on its own within seconds, so the page polls quietly
// while anything is in that state. "held" means the check failed: it stays
// until a retry passes or an admin publishes it, so it is not polled for.
function pendingTitle(it: Skill | Agent): string {
  if (it.auditPendingError) {
    return `the security check failed, so this change is not published: ${it.auditPendingError}`
  }
  return 'saved — not published yet. it goes live when the security check passes. the last published version stays live until then.'
}
const hasChecking = computed(() => {
  const items: (Skill | Agent)[] = [...(plugin.value?.skills ?? []), ...(plugin.value?.agents ?? [])]
  return items.some(it => it.auditPending && !it.auditPendingError)
})
let pollTimer: ReturnType<typeof setTimeout> | undefined
function schedulePoll() {
  clearTimeout(pollTimer)
  if (!hasChecking.value) return
  pollTimer = setTimeout(async () => {
    try {
      // A quiet refresh: no loading state, and a failure just stops the poll.
      await pluginStore.loadPlugin(route.params.name as string)
    } catch {
      return
    }
    schedulePoll()
  }, 4000)
}
watch(hasChecking, schedulePoll)
onUnmounted(() => clearTimeout(pollTimer))

// Admin-only: publish a pending or held change without a passed check.
// The approve is pinned to the pending content as rendered when the admin
// clicked (its auditPendingToken, read before the dialog and never again):
// if the item changes while the dialog is open, the server answers 409.
const noTokenHint = 'the server sends no token for this pending change, so it cannot be published unchecked from here'
async function approvePending(kind: 'skill' | 'agent', it: Skill | Agent) {
  if (!plugin.value) return
  const pluginName = plugin.value.name
  const name = it.name
  const token = it.auditPendingToken
  if (!token) return
  const editPath = `/plugins/${pluginName}/${kind}s/${name}/edit`
  const ok = await confirm({
    title: `Publish ${kind} "${name}" without a security check`,
    message:
      'This change has not passed the security check. Publishing it puts the content in git and in front of every user of this plugin. Only do this if you have read the change yourself.\n\n' +
      `Read the pending content first: open the ${kind} (click its name in the list, or go to ${editPath}). Only the version on the page when you clicked is published; if it changes meanwhile, publishing is refused.`,
    confirmLabel: 'Publish unchecked',
    danger: true,
  })
  if (!ok) return
  try {
    if (kind === 'skill') await api.approveSkillAudit(pluginName, name, token)
    else await api.approveAgentAudit(pluginName, name, token)
    await load()
  } catch (e: unknown) {
    if (errStatus(e) === 409) {
      // The pending content changed after the page showed it: show the new
      // state and make the admin read it, never retry on their behalf.
      await load()
      error.value = `This ${kind} changed after you opened the page. Open it and read the new version before publishing.`
      return
    }
    error.value = errMsg(e)
  }
}

// Admin-only, same behaviour as for skills.
async function lockAgent(name: string) {
  if (!plugin.value) return
  const reason = await prompt({
    title: `Lock agent "${name}"`,
    message: 'Locking withdraws this agent from git, the external mirror, and MCP. It stays visible here, marked as locked. Add an optional reason:',
    placeholder: 'e.g. under security review',
    confirmLabel: 'Lock agent',
  })
  if (reason === null) return
  try {
    await api.lockAgent(plugin.value.name, name, reason)
    await load()
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

async function unlockAgent(name: string) {
  if (!plugin.value) return
  const ok = await confirm({
    title: `Unlock agent "${name}"`,
    message: 'This restores the agent to git, the external mirror, and MCP. If the audit locked it automatically, future audit runs will not re-lock it until it is edited.',
    confirmLabel: 'Unlock',
  })
  if (!ok) return
  try {
    await api.unlockAgent(plugin.value.name, name)
    await load()
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

// ─── MCP servers ────────────────────────────────────────────────────
// Remote MCP servers shipped in the plugin's .mcp.json. One inline form serves
// both add and edit: mcpEditing is null (closed), '' (adding) or the name of
// the server being edited.
const sortedMcpServers = computed(() =>
  [...(plugin.value?.mcpServers ?? [])].sort((a, b) => a.name.localeCompare(b.name)),
)
const mcpEditing = ref<string | null>(null)
const mcpSaving = ref(false)
const mcpError = ref('')
const mcpForm = ref<{ name: string; type: McpServerType; url: string; description: string }>({
  name: '', type: 'http', url: '', description: '',
})

function startAddMcpServer() {
  mcpForm.value = { name: '', type: 'http', url: '', description: '' }
  mcpError.value = ''
  mcpEditing.value = ''
}

function startEditMcpServer(s: McpServer) {
  mcpForm.value = { name: s.name, type: s.type, url: s.url, description: s.description }
  mcpError.value = ''
  mcpEditing.value = s.name
}

// Admin edit form only: true when saving would keep a type or url that no
// admin has approved yet. The server then stays pending (same rule as the
// backend's updateMCPServerRow), so the admin must use approve instead.
const mcpEditKeepsPending = computed(() => {
  if (!isAdmin.value || !mcpEditing.value) return false
  const s = plugin.value?.mcpServers?.find((x) => x.name === mcpEditing.value)
  if (!s || s.status !== 'pending') return false
  const f = mcpForm.value
  const keepsType = f.type === s.type && s.approvedType !== s.type
  const keepsUrl = f.url.trim() === s.url && s.approvedUrl !== s.url
  return keepsType || keepsUrl
})

function cancelMcpEdit() {
  mcpEditing.value = null
  mcpError.value = ''
}

// Same rule as the server: owner, admin, or the server's creator.
function canDeleteMcpServer(s: McpServer): boolean {
  return isOwner.value || isAdmin.value || (!!auth.user && s.createdBy === auth.user.id)
}

async function saveMcpServer() {
  if (!plugin.value || mcpEditing.value === null) return
  mcpError.value = ''
  mcpSaving.value = true
  const f = mcpForm.value
  try {
    if (mcpEditing.value === '') {
      await api.createMcpServer(plugin.value.name, {
        name: f.name, type: f.type, url: f.url, description: f.description,
      })
    } else {
      await api.updateMcpServer(plugin.value.name, mcpEditing.value, {
        type: f.type, url: f.url, description: f.description,
      })
    }
    mcpEditing.value = null
    await pluginStore.loadPlugin(plugin.value.name)
  } catch (e: unknown) {
    mcpError.value = errMsg(e)
  } finally {
    mcpSaving.value = false
  }
}

// The published (approved) URL differs from the saved one: a change waits.
function mcpChangePending(s: McpServer): boolean {
  return s.status === 'pending' && !!s.approvedUrl
}

// Admin-only. Approval publishes the URL to everyone who installs the plugin,
// so the dialog shows exactly what gets published, and the request names it
// so the server refuses if it changed in the meantime.
async function approveMcpServer(s: McpServer) {
  if (!plugin.value) return
  const before = s.approvedUrl ? `\n\nCurrently published: ${s.approvedType} ${s.approvedUrl}` : ''
  const ok = await confirm({
    title: `Approve MCP server "${s.name}"`,
    message: `Publish ${s.type} ${s.url} in this plugin's .mcp.json?${before}\n\nThe server's tool descriptions reach the Claude of every user who installs the plugin. Only approve a server you trust.`,
    confirmLabel: 'Approve and publish',
  })
  if (!ok) return
  try {
    await api.approveMcpServer(plugin.value.name, s.name, { type: s.type, url: s.url })
    await pluginStore.loadPlugin(plugin.value.name)
  } catch (e: unknown) {
    error.value = errMsg(e)
    // A 409 means it changed under us: show the current state.
    try { await pluginStore.loadPlugin(plugin.value.name) } catch {}
  }
}

async function deleteMcpServer(name: string) {
  if (!plugin.value) return
  const ok = await confirm({
    title: `Delete MCP server "${name}"`,
    message: 'This removes the server from the plugin\'s .mcp.json, so Claude Code stops configuring it on the next plugin update. There is no undo.',
    confirmLabel: 'Delete server',
    danger: true,
  })
  if (!ok) return
  try {
    await api.deleteMcpServer(plugin.value.name, name)
    if (mcpEditing.value === name) mcpEditing.value = null
    await pluginStore.loadPlugin(plugin.value.name)
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

function startEdit() {
  if (!plugin.value) return
  editForm.value = {
    description: plugin.value.description ?? '',
    displayName: plugin.value.displayName ?? '',
    authorName: plugin.value.authorName ?? '',
    authorEmail: plugin.value.authorEmail ?? '',
    authorUrl: plugin.value.authorUrl ?? '',
    homepage: plugin.value.homepage ?? '',
    license: plugin.value.license ?? '',
    keywords: (plugin.value.keywords ?? []).join('\n'),
    types: plugin.value.types ?? '',
  }
  editUserConfig.value = toRows(plugin.value.userConfig)
  loadedUserConfig = [...editUserConfig.value]
  showUserConfigErrors.value = false
  editError.value = ''
  editing.value = true
  // Switch to the tab that holds the form so it isn't hidden.
  activeTab.value = 'connect'
}

function cancelEdit() {
  editing.value = false
  editError.value = ''
}

async function saveEdit() {
  if (!plugin.value) return
  editError.value = ''
  let userConfig: UserConfig | undefined
  if (userConfigChanged(editUserConfig.value, loadedUserConfig)) {
    try {
      userConfig = fromRows(editUserConfig.value)
    } catch (e: unknown) {
      showUserConfigErrors.value = true
      editError.value = `settings: ${errMsg(e)}`
      return
    }
  }
  saving.value = true
  try {
    const { keywords, ...fields } = editForm.value
    await pluginStore.updatePlugin(plugin.value.name, {
      ...fields,
      keywords: keywords.split('\n').map((k) => k.trim()).filter((k) => k !== ''),
      // Left out when the editor was not changed: the server keeps it.
      ...(userConfig === undefined ? {} : { userConfig }),
    })
    editing.value = false
  } catch (e: unknown) {
    editError.value = errMsg(e)
  } finally {
    saving.value = false
  }
}

async function deletePlugin() {
  if (!plugin.value) return
  const ok = await confirm({
    title: 'Delete plugin',
    message: `Delete plugin "${plugin.value.name}"? It will be hidden from the marketplace and \`git clone\` will stop serving it. You can restore it later from the Plugins page.`,
    confirmLabel: 'Delete plugin',
    danger: true,
  })
  if (!ok) return
  try {
    await pluginStore.deletePlugin(plugin.value.name)
    router.push('/')
  } catch (e: unknown) {
    error.value = errMsg(e)
  }
}

onMounted(() => {
  load()
  auth.ensureMode()
})
// Vue Router reuses this component when only :name changes (e.g. navigating
// from /plugins/a to /plugins/b), so onMounted won't fire again — reload
// explicitly when the route param changes to avoid showing the prior plugin.
watch(() => route.params.name, load)
// The component is reused, so a ?tab= link followed while the view is open
// (same or other plugin) must switch the tab too.
watch(() => route.query.tab, (tab) => {
  if (tab !== undefined) activeTab.value = tabFromQuery(tab)
})
</script>

<template>
  <p v-if="loading" class="pd-loading">loading…</p>
  <ErrorView
    v-else-if="loadErrorCode !== null"
    :code="loadErrorCode"
    :title="loadErrorCode === 404 ? 'Plugin not found' : undefined"
    :details="error"
  />

  <div v-else-if="plugin" class="pd">
    <ErrorAlert v-if="error" :message="error" />
    <!-- Identity bar -->
    <header class="pd-bar">
      <div class="pd-bar__id">
        <span class="pd-bar__kind">PLUGIN</span>
        <span class="pd-bar__divider"></span>
        <code class="pd-bar__path">{{ plugin.name }}</code>
        <span class="pd-bar__ver">v{{ plugin.version }}</span>
      </div>
      <div class="pd-bar__actions">
        <button
          v-if="canManage && !editing"
          type="button"
          class="pd-btn"
          @click="startEdit"
        >edit metadata</button>
        <button
          v-if="canManage"
          type="button"
          class="pd-btn pd-btn--danger"
          @click="deletePlugin"
        >delete plugin</button>
      </div>
    </header>

    <p v-if="plugin.description" class="pd-desc">{{ plugin.description }}</p>

    <!-- Tabs -->
    <nav class="pd-tabs" role="tablist">
      <button
        type="button"
        class="pd-tab"
        role="tab"
        :class="{ 'pd-tab--active': activeTab === 'skills' }"
        :aria-selected="activeTab === 'skills'"
        @click="activeTab = 'skills'"
      >
        skills
        <span class="pd-tab__count">[{{ plugin.skills?.length ?? 0 }}]</span>
      </button>
      <button
        type="button"
        class="pd-tab"
        role="tab"
        :class="{ 'pd-tab--active': activeTab === 'agents' }"
        :aria-selected="activeTab === 'agents'"
        @click="activeTab = 'agents'"
      >
        agents
        <span class="pd-tab__count">[{{ plugin.agents?.length ?? 0 }}]</span>
      </button>
      <button
        type="button"
        class="pd-tab"
        role="tab"
        :class="{ 'pd-tab--active': activeTab === 'mcp' }"
        :aria-selected="activeTab === 'mcp'"
        @click="activeTab = 'mcp'"
      >
        mcp servers
        <span class="pd-tab__count">[{{ plugin.mcpServers?.length ?? 0 }}]</span>
      </button>
      <button
        type="button"
        class="pd-tab"
        role="tab"
        :class="{ 'pd-tab--active': activeTab === 'hooks' }"
        :aria-selected="activeTab === 'hooks'"
        @click="activeTab = 'hooks'"
      >
        hooks
        <span class="pd-tab__count">[{{ plugin.hooks?.files ?? 0 }}]</span>
      </button>
      <button
        type="button"
        class="pd-tab"
        role="tab"
        :class="{ 'pd-tab--active': activeTab === 'connect' }"
        :aria-selected="activeTab === 'connect'"
        @click="activeTab = 'connect'"
      >connect &amp; meta</button>
    </nav>

    <!-- SKILLS tab -->
    <section v-show="activeTab === 'skills'" role="tabpanel">
      <div class="pd-toolbar">
        <span class="pd-toolbar__count" v-if="plugin.skills?.length">
          {{ plugin.skills.length }} skill{{ plugin.skills.length === 1 ? '' : 's' }}
        </span>
        <span class="spacer"></span>
        <RouterLink
          v-if="isAuthed"
          :to="`/plugins/${plugin.name}/skills/new`"
          class="pd-btn pd-btn--primary"
        >+ new skill</RouterLink>
      </div>

      <div v-if="!plugin.skills || plugin.skills.length === 0" class="pd-empty">
        <p class="pd-empty__line">
          <span class="pd-empty__prompt">$</span>
          no skills yet
        </p>
        <p class="pd-empty__hint" v-if="isAuthed">
          add one above to start populating this plugin.
        </p>
      </div>

      <template v-else>
        <div class="pd-search">
          <input
            v-model="search"
            type="search"
            class="pd-search__input"
            placeholder="search skills…"
            aria-label="search skills"
          />
          <span v-if="search" class="pd-search__count">{{ visibleSkills.length }} / {{ plugin.skills.length }}</span>
        </div>

        <table class="pd-table">
          <thead>
            <tr>
              <th
                v-for="col in skillColumns"
                :key="col.key"
                class="pd-th pd-th--sortable"
                :aria-sort="sortKey === col.key ? (sortAsc ? 'ascending' : 'descending') : 'none'"
                @click="toggleSort(col.key)"
              >
                <span class="pd-th__label">{{ col.label }}</span>
                <span class="pd-th__arrow" :class="{ 'pd-th__arrow--active': sortKey === col.key }" aria-hidden="true">{{ sortKey === col.key ? (sortAsc ? '▲' : '▼') : '↕' }}</span>
              </th>
              <th v-if="isAdmin" class="pd-th pd-th--admin">lock</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="s in visibleSkills" :key="s.id" :class="{ 'pd-row--locked': s.locked }">
              <td class="pd-table__name">
                <RouterLink
                  v-if="isAuthed"
                  :to="`/plugins/${plugin.name}/skills/${s.name}/edit`"
                >{{ s.name }}</RouterLink>
                <span v-else>{{ s.name }}</span>
                <span v-if="s.locked" class="pd-lock" :title="lockTitle(s)">
                  🔒 locked<span v-if="s.lockSource === 'audit'" class="pd-lock__src"> · audit</span>
                </span>
                <span
                  v-else-if="s.auditPending"
                  class="pd-pending"
                  :class="{ 'pd-pending--held': s.auditPendingError }"
                  :title="pendingTitle(s)"
                >{{ s.auditPendingError ? '⏸ held · check failed' : '⏳ checking · not live yet' }}</span>
              </td>
              <td class="pd-table__desc">{{ s.description }}</td>
              <td class="pd-table__when">
                <span class="pd-table__when-date">{{ fmtDate(s.updatedAt) }}</span>
                <span class="pd-table__when-time">{{ fmtTime(s.updatedAt) }}</span>
              </td>
              <td v-if="isAdmin" class="pd-table__act">
                <button
                  v-if="s.auditPending && !s.locked"
                  type="button"
                  class="pd-btn pd-btn--danger"
                  :disabled="!s.auditPendingToken"
                  :title="s.auditPendingToken ? undefined : noTokenHint"
                  @click="approvePending('skill', s)"
                >publish unchecked</button>
                <button
                  v-if="!s.locked"
                  type="button"
                  class="pd-btn"
                  @click="lockSkill(s.name)"
                >lock</button>
                <button
                  v-else
                  type="button"
                  class="pd-btn pd-btn--unlock"
                  @click="unlockSkill(s.name)"
                >unlock</button>
              </td>
            </tr>
            <tr v-if="visibleSkills.length === 0">
              <td :colspan="isAdmin ? skillColumns.length + 1 : skillColumns.length" class="pd-table__none">no skills match “{{ search }}”</td>
            </tr>
          </tbody>
        </table>
      </template>

      <details v-if="deletedSkills.length > 0" class="pd-disclosure">
        <summary class="pd-disclosure__head">
          <span class="pd-disclosure__toggle" aria-hidden="true"></span>
          <span class="pd-disclosure__title">deleted skills</span>
          <span class="pd-disclosure__count">{{ deletedSkills.length }}</span>
          <span class="spacer"></span>
          <span class="pd-disclosure__hint" aria-hidden="true">
            <span class="pd-disclosure__hint-open">expand</span>
            <span class="pd-disclosure__hint-close">collapse</span>
            <span class="pd-disclosure__chev">▸</span>
          </span>
        </summary>
        <p class="pd-disclosure__note">
          soft-deleted · restore to bring them back into the plugin.
        </p>
        <table class="pd-table pd-table--nested">
          <thead>
            <tr>
              <th>name</th>
              <th>description</th>
              <th>deleted</th>
              <th v-if="isAuthed"></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="s in deletedSkills" :key="s.id">
              <td>{{ s.name }}</td>
              <td class="pd-table__desc">{{ s.description }}</td>
              <td class="pd-table__when">
                <span>{{ s.deletedByName || '—' }}</span>
                <span class="pd-table__when-time">· {{ fmt(s.deletedAt) }}</span>
              </td>
              <td v-if="isAuthed" class="pd-table__act">
                <button type="button" class="pd-btn" @click="restoreSkill(s.name)">restore</button>
              </td>
            </tr>
          </tbody>
        </table>
      </details>
    </section>

    <!-- AGENTS tab -->
    <section v-show="activeTab === 'agents'" role="tabpanel">
      <div class="pd-toolbar">
        <span class="pd-toolbar__count" v-if="plugin.agents?.length">
          {{ plugin.agents.length }} agent{{ plugin.agents.length === 1 ? '' : 's' }}
        </span>
        <span class="spacer"></span>
        <RouterLink
          v-if="isAuthed"
          :to="`/plugins/${plugin.name}/agents/new`"
          class="pd-btn pd-btn--primary"
        >+ new agent</RouterLink>
      </div>

      <div v-if="sortedAgents.length === 0" class="pd-empty">
        <p class="pd-empty__line">
          <span class="pd-empty__prompt">$</span>
          no agents yet
        </p>
        <p class="pd-empty__hint">
          an agent is a subagent that ships with this plugin. claude code
          exposes it as the agent type <code>{{ plugin.name }}:&lt;agent-name&gt;</code>.
        </p>
      </div>

      <table v-else class="pd-table">
        <thead>
          <tr>
            <th>name</th>
            <th>description</th>
            <th>model</th>
            <th>updated</th>
            <th v-if="isAdmin" class="pd-th pd-th--admin">lock</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="ag in sortedAgents" :key="ag.id" :class="{ 'pd-row--locked': ag.locked }">
            <td class="pd-table__name">
              <RouterLink
                v-if="isAuthed"
                :to="`/plugins/${plugin.name}/agents/${ag.name}/edit`"
              >{{ ag.name }}</RouterLink>
              <span v-else>{{ ag.name }}</span>
              <span v-if="ag.locked" class="pd-lock" :title="lockTitle(ag)">
                🔒 locked<span v-if="ag.lockSource === 'audit'" class="pd-lock__src"> · audit</span>
              </span>
              <span
                v-else-if="ag.auditPending"
                class="pd-pending"
                :class="{ 'pd-pending--held': ag.auditPendingError }"
                :title="pendingTitle(ag)"
              >{{ ag.auditPendingError ? '⏸ held · check failed' : '⏳ checking · not live yet' }}</span>
              <code class="pd-agent-type">{{ plugin.name }}:{{ ag.name }}</code>
            </td>
            <td class="pd-table__desc">{{ ag.description }}</td>
            <td class="pd-table__when">{{ ag.model || 'default' }}</td>
            <td class="pd-table__when">
              <span class="pd-table__when-date">{{ fmtDate(ag.updatedAt) }}</span>
              <span class="pd-table__when-time">{{ fmtTime(ag.updatedAt) }}</span>
            </td>
            <td v-if="isAdmin" class="pd-table__act">
              <button
                v-if="ag.auditPending && !ag.locked"
                type="button"
                class="pd-btn pd-btn--danger"
                :disabled="!ag.auditPendingToken"
                :title="ag.auditPendingToken ? undefined : noTokenHint"
                @click="approvePending('agent', ag)"
              >publish unchecked</button>
              <button
                v-if="!ag.locked"
                type="button"
                class="pd-btn"
                @click="lockAgent(ag.name)"
              >lock</button>
              <button
                v-else
                type="button"
                class="pd-btn pd-btn--unlock"
                @click="unlockAgent(ag.name)"
              >unlock</button>
            </td>
          </tr>
        </tbody>
      </table>
    </section>

    <!-- MCP SERVERS tab -->
    <section v-show="activeTab === 'mcp'" role="tabpanel">
      <div class="pd-toolbar">
        <span class="pd-toolbar__count" v-if="sortedMcpServers.length">
          {{ sortedMcpServers.length }} server{{ sortedMcpServers.length === 1 ? '' : 's' }}
        </span>
        <span class="spacer"></span>
        <button
          v-if="isAuthed && mcpEditing === null"
          type="button"
          class="pd-btn pd-btn--primary"
          @click="startAddMcpServer"
        >+ new mcp server</button>
      </div>

      <form
        v-if="mcpEditing !== null"
        class="pd-form pd-block"
        aria-label="mcp server form"
        @submit.prevent="saveMcpServer"
      >
        <header class="pd-block__head">
          <span class="pd-block__title">{{ mcpEditing === '' ? 'new mcp server' : `edit ${mcpEditing}` }}</span>
        </header>
        <div class="pd-field-row">
          <div class="pd-field">
            <label class="pd-field__label" for="mcp-name">name</label>
            <input
              id="mcp-name"
              v-model="mcpForm.name"
              class="pd-field__input"
              :disabled="mcpEditing !== ''"
              placeholder="example-server"
              required
            />
            <p class="pd-field__hint">lowercase, [a-z0-9-]; permanent</p>
          </div>
          <div class="pd-field pd-field--narrow">
            <label class="pd-field__label" for="mcp-type">type</label>
            <select id="mcp-type" v-model="mcpForm.type" class="pd-field__input">
              <option value="http">http</option>
              <option value="sse">sse</option>
            </select>
          </div>
        </div>
        <div class="pd-field">
          <label class="pd-field__label" for="mcp-url">url</label>
          <input
            id="mcp-url"
            v-model="mcpForm.url"
            type="url"
            class="pd-field__input"
            placeholder="https://example.com/api/mcp"
            required
          />
          <p class="pd-field__hint">https only (http just for localhost); no credentials, query or fragment — users sign in via /mcp</p>
          <p v-if="!isAdmin" class="pd-field__hint">a new server or a changed type/url is published only after an admin approves it</p>
          <p v-else-if="mcpEditKeepsPending" class="pd-field__hint">this keeps a type/url that is not approved yet: saving does not publish it — use approve in the list</p>
        </div>
        <div class="pd-field">
          <label class="pd-field__label" for="mcp-description">description</label>
          <input
            id="mcp-description"
            v-model="mcpForm.description"
            class="pd-field__input"
            placeholder="optional — shown here only"
          />
        </div>

        <ErrorAlert :message="mcpError" />

        <div class="pd-form__actions">
          <button type="button" class="pd-btn" :disabled="mcpSaving" @click="cancelMcpEdit">cancel</button>
          <button type="submit" class="pd-btn pd-btn--primary" :disabled="mcpSaving">
            {{ mcpSaving ? 'saving…' : 'save' }}
          </button>
        </div>
      </form>

      <div v-if="sortedMcpServers.length === 0" class="pd-empty">
        <p class="pd-empty__line">
          <span class="pd-empty__prompt">$</span>
          no mcp servers yet
        </p>
        <p class="pd-empty__hint">
          a remote mcp server listed here is published in the plugin's <code>.mcp.json</code>
          once an admin approves it, so installing the plugin configures it in claude code.
        </p>
      </div>

      <table v-else class="pd-table">
        <thead>
          <tr>
            <th>name</th>
            <th>type</th>
            <th>url</th>
            <th>updated</th>
            <th v-if="isAuthed"></th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="s in sortedMcpServers" :key="s.id">
            <td class="pd-table__name">
              {{ s.name }}
              <span
                v-if="s.status === 'pending'"
                class="pd-pending"
                :title="mcpChangePending(s)
                  ? 'this change is not published yet: .mcp.json keeps the approved url until an admin approves the change'
                  : 'not published yet: the server reaches .mcp.json only after an admin approves it'"
              >⏳ pending approval</span>
              <span v-if="s.description" class="pd-agent-type">{{ s.description }}</span>
            </td>
            <td class="pd-table__when">{{ s.type }}</td>
            <td class="pd-table__desc">
              <template v-if="mcpChangePending(s)">
                <span class="pd-mcp-url"><span class="pd-mcp-url__label">published</span> <code>{{ s.approvedType }} {{ s.approvedUrl }}</code></span>
                <span class="pd-mcp-url"><span class="pd-mcp-url__label">pending</span> <code>{{ s.type }} {{ s.url }}</code></span>
              </template>
              <code v-else>{{ s.url }}</code>
            </td>
            <td class="pd-table__when">
              <span class="pd-table__when-date">{{ fmtDate(s.updatedAt) }}</span>
              <span class="pd-table__when-time">{{ fmtTime(s.updatedAt) }}</span>
            </td>
            <td v-if="isAuthed" class="pd-table__act">
              <button
                v-if="isAdmin && s.status === 'pending'"
                type="button"
                class="pd-btn pd-btn--primary"
                :aria-label="`approve ${s.name}`"
                @click="approveMcpServer(s)"
              >approve</button>
              <button
                type="button"
                class="pd-btn"
                :aria-label="`edit ${s.name}`"
                @click="startEditMcpServer(s)"
              >edit</button>
              <button
                v-if="canDeleteMcpServer(s)"
                type="button"
                class="pd-btn pd-btn--danger"
                :aria-label="`delete ${s.name}`"
                @click="deleteMcpServer(s.name)"
              >delete</button>
            </td>
          </tr>
        </tbody>
      </table>
    </section>

    <!-- HOOKS tab -->
    <section v-if="activeTab === 'hooks'" role="tabpanel">
      <PluginHooksTab
        :plugin-name="plugin.name"
        :is-authed="isAuthed"
        :is-admin="isAdmin"
        @changed="reloadPluginQuietly"
      />
    </section>

    <!-- CONNECT & META tab -->
    <section v-show="activeTab === 'connect'" role="tabpanel">
      <!-- ENTERPRISE: plugins ship via managed settings; manual install is expert-only -->
      <div v-if="auth.enterpriseMode && !expertMode" class="pd-block">
        <header class="pd-block__head">
          <span class="pd-block__title">install</span>
        </header>
        <p class="pd-block__body">
          this plugin is rolled out to your team automatically through claude code
          managed settings — there's nothing to install by hand. see the
          <RouterLink to="/">Plugins page</RouterLink> for the team setup snippets.
        </p>
        <div class="pd-code-actions">
          <button type="button" class="pd-btn" @click="expertMode = true">
            expert mode — show manual install command →
          </button>
        </div>
      </div>

      <div v-else class="pd-block">
        <header class="pd-block__head">
          <span class="pd-block__title">install command</span>
        </header>
        <p class="pd-block__body">
          make sure you've added the marketplace first (see the Plugins page).
        </p>
        <div class="pd-code">
          <pre>{{ installCmd }}</pre>
        </div>
        <div class="pd-code-actions">
          <button type="button" class="pd-btn" @click="copy(installCmd, 'cmd')">
            {{ copied === 'cmd' ? '✓ copied' : 'copy command' }}
          </button>
          <button
            v-if="auth.enterpriseMode"
            type="button"
            class="pd-btn"
            @click="expertMode = false"
          >← team setup</button>
        </div>
      </div>

      <div class="pd-block">
        <header class="pd-block__head">
          <span class="pd-block__title">metadata</span>
          <span v-if="editing" class="pd-block__editing">· editing</span>
        </header>

        <dl v-if="!editing" class="pd-meta">
          <template v-if="plugin.displayName">
            <dt>display name</dt>
            <dd>{{ plugin.displayName }}</dd>
          </template>
          <dt>owner</dt>
          <dd>{{ plugin.ownerName }}</dd>
          <template v-if="plugin.authorName">
            <dt>author</dt>
            <dd>
              <a v-if="plugin.authorUrl" :href="plugin.authorUrl" target="_blank" rel="noopener noreferrer">{{ plugin.authorName }} ↗</a>
              <template v-else>{{ plugin.authorName }}</template>
            </dd>
          </template>
          <template v-if="plugin.authorEmail">
            <dt>email</dt>
            <dd><a :href="`mailto:${plugin.authorEmail}`">{{ plugin.authorEmail }}</a></dd>
          </template>
          <template v-if="plugin.homepage">
            <dt>homepage</dt>
            <dd><a :href="plugin.homepage" target="_blank" rel="noopener noreferrer">{{ plugin.homepage }} ↗</a></dd>
          </template>
          <template v-if="plugin.license">
            <dt>license</dt>
            <dd>{{ plugin.license }}</dd>
          </template>
          <template v-if="plugin.types">
            <dt>mod types</dt>
            <dd><code>{{ plugin.types }}</code></dd>
          </template>
          <template v-if="plugin.keywords?.length">
            <dt>keywords</dt>
            <dd>{{ plugin.keywords.join(', ') }}</dd>
          </template>
          <template v-if="userConfigEntries.length || plugin.userConfigPendingHooksReview">
            <dt>settings</dt>
            <dd>
              <span v-if="!userConfigEntries.length" class="pd-meta__dim">none</span>
              <ul v-else class="pd-settings" aria-label="settings">
                <li v-for="[key, o] in userConfigEntries" :key="key">
                  <code>{{ key }}</code>
                  <span class="pd-meta__dim"> · {{ o.type }}{{ o.multiple ? ' list' : '' }}{{ o.sensitive ? ' · secret' : '' }}{{ o.required ? ' · required' : '' }}</span>
                  — {{ o.title }}
                  <span v-if="o.default !== undefined" class="pd-meta__dim"> (default {{ Array.isArray(o.default) ? o.default.join(', ') : o.default }})</span>
                  <div class="pd-meta__dim pd-settings__env">{{ o.description }} · <code>${{ envName(key) }}</code></div>
                </li>
              </ul>
              <p v-if="plugin.userConfigPendingHooksReview" class="pd-form__note" role="status" aria-label="settings not published">
                These settings are saved but not published yet: this plugin has approved hooks, and an admin must approve the hooks again.
              </p>
            </dd>
          </template>
          <dt>updated</dt>
          <dd class="pd-meta__dim">{{ fmt(plugin.updatedAt) }}</dd>
        </dl>

        <form v-else class="pd-form" @submit.prevent="saveEdit">
          <p class="pd-form__readonly">
            <span class="pd-form__readonly-label">name</span>
            <code>{{ plugin.name }}</code>
            <span class="pd-form__readonly-hint">slug is permanent — used in URLs and /plugin install</span>
          </p>

          <div class="pd-field">
            <label class="pd-field__label">description</label>
            <input v-model="editForm.description" class="pd-field__input" required />
          </div>

          <div class="pd-field">
            <label class="pd-field__label" for="pd-display-name">display name</label>
            <input id="pd-display-name" v-model="editForm.displayName" class="pd-field__input" :placeholder="plugin.name" maxlength="100" />
          </div>

          <div class="pd-field">
            <label class="pd-field__label">license</label>
            <input v-model="editForm.license" class="pd-field__input" placeholder="MIT" />
          </div>

          <div class="pd-field-row">
            <div class="pd-field">
              <label class="pd-field__label">author name</label>
              <input v-model="editForm.authorName" class="pd-field__input" />
            </div>
            <div class="pd-field">
              <label class="pd-field__label">author email</label>
              <input v-model="editForm.authorEmail" type="email" class="pd-field__input" />
            </div>
          </div>

          <div class="pd-field">
            <label class="pd-field__label" for="pd-author-url">author url</label>
            <input id="pd-author-url" v-model="editForm.authorUrl" type="url" class="pd-field__input" placeholder="https://github.com/you" />
          </div>

          <div class="pd-field">
            <label class="pd-field__label">homepage</label>
            <input v-model="editForm.homepage" type="url" class="pd-field__input" placeholder="https://example.com" />
          </div>

          <div class="pd-field">
            <label class="pd-field__label" for="pd-keywords">keywords</label>
            <textarea id="pd-keywords" v-model="editForm.keywords" class="pd-field__input" rows="3" placeholder="yagni&#10;refactoring" spellcheck="false"></textarea>
            <p class="pd-field__hint">one per line, up to 20.</p>
          </div>

          <div class="pd-field">
            <label class="pd-field__label" for="pd-types">mod types (optional)</label>
            <input id="pd-types" v-model="editForm.types" class="pd-field__input" placeholder="./hooks/band/types.d.ts" spellcheck="false" />
            <p class="pd-field__hint">
              for a mod: the <code>.d.ts</code> hook file that declares its <code>$.state</code>. claude code's validator
              refuses a mod whose state is not declared. plugin.json names it once the file is published.
            </p>
          </div>

          <div class="pd-field">
            <span class="pd-field__label">settings (userConfig)</span>
            <UserConfigEditor v-model="editUserConfig" :errors="userConfigErrors" />
            <p v-if="plugin.userConfigPendingHooksReview" class="pd-form__note" role="status">
              These settings are saved but not published yet: this plugin has approved hooks, and an admin must approve the hooks again.
            </p>
          </div>
          <p class="pd-form__note">
            version is managed automatically — it bumps as skills change.
          </p>

          <ErrorAlert :message="editError" />

          <div class="pd-form__actions">
            <button type="button" class="pd-btn" :disabled="saving" @click="cancelEdit">cancel</button>
            <button type="submit" class="pd-btn pd-btn--primary" :disabled="saving">
              {{ saving ? 'saving…' : 'save' }}
            </button>
          </div>
        </form>
      </div>
    </section>
  </div>
</template>

<style scoped>
.pd {
  margin-top: -16px;
}

.pd-loading {
  font-family: var(--mono);
  font-size: 12.5px;
  color: var(--muted);
  margin: 0;
}

/* ─── Identity bar (matches skill edit) ─────────────────────────── */
.pd-bar {
  display: flex;
  align-items: center;
  gap: 16px;
  flex-wrap: wrap;
  padding: 14px 16px;
  margin: 0 -16px 0;
  background: var(--bg);
  border-top: 1px solid var(--border-soft);
  border-bottom: 1px solid var(--border);
}
.pd-bar__id {
  display: inline-flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  flex: 1 1 auto;
}
.pd-bar__kind {
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 700;
  letter-spacing: 0.28em;
  color: var(--accent);
  padding: 3px 8px;
  border: 1px solid var(--accent);
  background: transparent;
}
.pd-bar__divider {
  width: 1px;
  height: 16px;
  background: var(--border);
}
.pd-bar__path {
  font-family: var(--mono);
  font-size: 14px;
  color: var(--text);
  background: transparent;
  border: 0;
  padding: 0;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.pd-bar__ver {
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 600;
  letter-spacing: 0.06em;
  color: var(--accent-2);
  padding: 2px 9px;
  border: 1px solid var(--border);
  background: var(--bg-2);
}
.pd-bar__actions {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.pd-desc {
  margin: 14px 0 22px;
  font-family: var(--mono);
  font-size: 13.5px;
  line-height: 1.6;
  color: var(--text-soft);
  max-width: 72ch;
}

/* ─── Flat buttons ─────────────────────────────────────────────── */
.pd-btn {
  background: transparent;
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 6px 12px;
  margin: 0;
  font-family: var(--mono);
  font-size: 11.5px;
  font-weight: 500;
  letter-spacing: 0.02em;
  text-transform: lowercase;
  line-height: 1.5;
  cursor: pointer;
  text-decoration: none;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  transition: border-color 0.12s ease, color 0.12s ease, background 0.12s ease;
}
.pd-btn::before { display: none; content: none; }
.pd-btn:hover {
  background: transparent;
  color: var(--accent);
  border-color: var(--accent);
  transform: none;
}
.pd-btn:active { transform: none; }
.pd-btn:disabled,
.pd-btn:disabled:hover {
  opacity: 0.35;
  cursor: not-allowed;
  color: var(--text-soft);
  border-color: var(--border);
}
.pd-btn--primary {
  color: var(--text);
  background: var(--accent);
  border-color: var(--accent);
  font-weight: 700;
}
.pd-btn--primary:hover {
  color: var(--bg);
  background: var(--text);
  border-color: var(--text);
}
.pd-btn--danger {
  color: var(--rust);
  border-color: rgb(var(--rust-rgb) / 0.5);
}
.pd-btn--danger:hover {
  color: var(--text);
  background: var(--rust);
  border-color: var(--rust);
}

/* ─── Tabs ─────────────────────────────────────────────────────── */
.pd-tabs {
  display: flex;
  gap: 0;
  margin: 0 0 20px;
  border-bottom: 1px solid var(--border);
}
.pd-tab {
  background: transparent;
  color: var(--text-soft);
  border: 0;
  border-bottom: 2px solid transparent;
  border-radius: 0;
  padding: 12px 18px;
  margin-bottom: -1px;
  font-family: var(--mono);
  font-size: 12px;
  font-weight: 500;
  letter-spacing: 0.02em;
  text-transform: none;
  line-height: 1.4;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 8px;
  transition: color 0.12s ease, border-color 0.12s ease;
}
.pd-tab::before { display: none; content: none; }
.pd-tab:hover { color: var(--text); transform: none; background: transparent; }
.pd-tab--active {
  color: var(--text);
  border-bottom-color: var(--accent);
}
.pd-tab__count {
  font-size: 10.5px;
  color: var(--muted);
  letter-spacing: 0;
}

/* ─── Toolbar (above skills table) ─────────────────────────────── */
.pd-toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  margin: 0 0 12px;
  flex-wrap: wrap;
}
.pd-toolbar__count {
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--muted);
}

/* ─── Empty state ──────────────────────────────────────────────── */
.pd-empty {
  padding: 22px 24px;
  border: 1px dashed var(--border);
  background: var(--bg-2);
}
.pd-empty__line {
  margin: 0 0 6px;
  font-family: var(--mono);
  font-size: 14px;
  color: var(--text);
  letter-spacing: 0.02em;
}
.pd-empty__prompt {
  color: var(--accent);
  margin-right: 8px;
  font-weight: 700;
}
.pd-empty__hint {
  margin: 0;
  font-size: 12px;
  color: var(--muted);
}

/* ─── Search ───────────────────────────────────────────────────── */
.pd-search {
  display: flex;
  align-items: center;
  gap: 12px;
  margin: 0 0 14px;
}
.pd-search__input {
  flex: 1 1 280px;
  min-width: 0;
  background: var(--bg);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 7px 11px;
  font-family: var(--mono);
  font-size: 12.5px;
  outline: none;
  transition: border-color 0.15s ease;
}
.pd-search__input:focus { border-color: var(--accent); }
.pd-search__input::placeholder { color: var(--muted); }
.pd-search__count {
  flex: 0 0 auto;
  font-family: var(--mono);
  font-size: 10.5px;
  letter-spacing: 0.08em;
  color: var(--muted);
}
.pd-table__none {
  color: var(--muted);
  font-style: italic;
  text-align: center;
}

/* ─── Tables (matches portal page) ─────────────────────────────── */
.pd-table {
  width: 100%;
  border-collapse: collapse;
  border: 1px solid var(--border);
  background: var(--bg-2);
  margin: 0 0 24px;
  font-family: var(--mono);
}
.pd-table th {
  text-align: left;
  padding: 9px 14px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--muted);
  border-bottom: 1px solid var(--border);
  background: var(--bg);
}
.pd-th--sortable {
  cursor: pointer;
  user-select: none;
  white-space: nowrap;
  transition: color 0.12s ease, background 0.12s ease;
}
.pd-th--sortable:hover {
  color: var(--text);
  background: rgb(var(--accent-rgb) / 0.05);
}
.pd-th__arrow {
  margin-left: 6px;
  font-size: 9px;
  color: var(--border);
  letter-spacing: 0;
}
.pd-th__arrow--active { color: var(--accent); }
.pd-table td {
  padding: 11px 14px;
  border-bottom: 1px solid var(--border-soft);
  font-size: 13px;
  color: var(--text);
  vertical-align: top;
}
.pd-table tbody tr:last-child td { border-bottom: 0; }
.pd-table tbody tr {
  transition: background 0.12s ease;
}
.pd-table tbody tr:hover {
  background: rgb(var(--accent-rgb) / 0.04);
}
.pd-table__name {
  width: 25%;
  overflow-wrap: anywhere;
}
.pd-table__name a {
  color: var(--text);
  border-bottom: 1px solid var(--accent);
  padding-bottom: 1px;
  font-weight: 600;
  transition: color 0.12s ease;
}
.pd-table__name a:hover { color: var(--accent); }
.pd-agent-type {
  display: block;
  margin-top: 4px;
  padding: 0;
  border: 0;
  background: transparent;
  font-family: var(--mono);
  font-size: 10.5px;
  color: var(--muted);
}
.pd-lock {
  display: inline-flex;
  align-items: center;
  margin-left: 8px;
  padding: 1px 7px;
  font-family: var(--mono);
  font-size: 9.5px;
  font-weight: 700;
  letter-spacing: 0.14em;
  text-transform: uppercase;
  color: var(--rust);
  border: 1px solid rgb(var(--rust-rgb) / 0.5);
  background: rgb(var(--rust-rgb) / 0.06);
  white-space: nowrap;
  vertical-align: middle;
}
.pd-lock__src { color: var(--muted); font-weight: 500; }
.pd-pending {
  display: inline-flex;
  align-items: center;
  margin-left: 8px;
  padding: 1px 7px;
  font-family: var(--mono);
  font-size: 9.5px;
  font-weight: 700;
  letter-spacing: 0.14em;
  text-transform: uppercase;
  color: var(--accent-2);
  border: 1px solid var(--border);
  background: var(--bg);
  white-space: nowrap;
  vertical-align: middle;
}
.pd-pending--held {
  color: var(--rust);
  border-color: rgb(var(--rust-rgb) / 0.5);
  background: rgb(var(--rust-rgb) / 0.06);
}
.pd-mcp-url { display: block; }
.pd-mcp-url + .pd-mcp-url { margin-top: 4px; }
.pd-mcp-url__label {
  font-family: var(--mono);
  font-size: 9.5px;
  letter-spacing: 0.14em;
  text-transform: uppercase;
  color: var(--muted);
}
.pd-row--locked { background: rgb(var(--rust-rgb) / 0.03); }
.pd-row--locked .pd-table__desc { color: var(--muted); }
.pd-th--admin { text-align: right; white-space: nowrap; }
.pd-btn--unlock { color: var(--accent); border-color: rgb(var(--accent-rgb) / 0.5); }
.pd-btn--unlock:hover { color: var(--bg); background: var(--accent); border-color: var(--accent); }
.pd-table__desc { color: var(--text-soft); }
.pd-table__when {
  color: var(--muted);
  font-size: 11.5px;
  white-space: nowrap;
}
.pd-table__when-date { display: block; }
.pd-table__when-time { display: block; font-size: 10.5px; opacity: 0.8; }
.pd-table__act { text-align: right; width: 1%; white-space: nowrap; }
.pd-table--nested { margin: 0; }

/* ─── Disclosure ───────────────────────────────────────────────── */
.pd-disclosure {
  margin-top: 14px;
}
.pd-disclosure__head {
  cursor: pointer;
  list-style: none;
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 9px 12px;
  border: 1px solid var(--border);
  background: var(--bg-2);
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 700;
  letter-spacing: 0.28em;
  text-transform: uppercase;
  color: var(--text-soft);
  transition: color 0.15s ease, border-color 0.15s ease, background 0.15s ease;
  user-select: none;
}
.pd-disclosure__head::-webkit-details-marker { display: none; }
.pd-disclosure__toggle {
  display: inline-grid;
  place-items: center;
  width: 18px;
  height: 18px;
  border: 1px solid var(--border);
  color: var(--accent);
  font-size: 13px;
  font-weight: 700;
  letter-spacing: 0;
  line-height: 1;
  flex: 0 0 auto;
  transition: border-color 0.15s ease;
}
.pd-disclosure:not([open]) > .pd-disclosure__head .pd-disclosure__toggle::before { content: '+'; }
.pd-disclosure[open] > .pd-disclosure__head .pd-disclosure__toggle::before { content: '−'; }
.pd-disclosure__title { letter-spacing: inherit; flex: 0 0 auto; }
.pd-disclosure__count {
  font-family: var(--mono);
  font-size: 10.5px;
  letter-spacing: 0.08em;
  text-transform: lowercase;
  color: var(--muted);
  font-weight: 500;
}
.pd-disclosure__hint {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 500;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  color: var(--muted);
}
.pd-disclosure__hint-open,
.pd-disclosure__hint-close { display: none; }
.pd-disclosure:not([open]) > .pd-disclosure__head .pd-disclosure__hint-open { display: inline; }
.pd-disclosure[open] > .pd-disclosure__head .pd-disclosure__hint-close { display: inline; }
.pd-disclosure__chev {
  display: inline-block;
  color: var(--accent);
  font-size: 12px;
  transition: transform 0.18s ease;
  letter-spacing: 0;
}
.pd-disclosure[open] > .pd-disclosure__head .pd-disclosure__chev { transform: rotate(90deg); }
.pd-disclosure__head:hover {
  color: var(--text);
  border-color: var(--accent);
  background: rgb(var(--accent-rgb) / 0.04);
}
.pd-disclosure__head:hover .pd-disclosure__toggle { border-color: var(--accent); }
.pd-disclosure__head:hover .pd-disclosure__hint { color: var(--text-soft); }
.pd-disclosure[open] > .pd-disclosure__head {
  color: var(--text);
  border-bottom-color: var(--accent);
  margin-bottom: 12px;
}
.pd-disclosure__note {
  margin: 0 0 10px;
  font-size: 11.5px;
  color: var(--muted);
}

/* ─── Connect blocks ───────────────────────────────────────────── */
.pd-block {
  margin: 0 0 28px;
  padding: 0 0 0 16px;
  border-left: 2px solid var(--border);
}
.pd-block__head { margin-bottom: 8px; }
.pd-block__title {
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 700;
  letter-spacing: 0.28em;
  text-transform: uppercase;
  color: var(--accent);
}
.pd-block__body {
  margin: 0 0 12px;
  font-size: 12.5px;
  color: var(--text-soft);
  line-height: 1.55;
}

/* ─── Code block ───────────────────────────────────────────────── */
.pd-code {
  margin: 0 0 8px;
}
.pd-code pre {
  margin: 0;
  padding: 12px 14px 12px 22px;
  background: var(--bg);
  border: 1px solid var(--border);
  border-left: 2px solid var(--accent);
  border-radius: 0;
  font-family: var(--mono);
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--text);
  white-space: pre-wrap;
  word-break: break-all;
}
.pd-code pre::before { content: none; }
.pd-code-actions {
  display: flex;
  gap: 6px;
  flex-wrap: wrap;
}

/* ─── Metadata list ────────────────────────────────────────────── */
.pd-meta {
  display: grid;
  grid-template-columns: 110px 1fr;
  gap: 6px 18px;
  margin: 0;
  font-family: var(--mono);
  font-size: 13px;
}
.pd-meta dt {
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--muted);
  padding-top: 3px;
}
.pd-meta dd {
  margin: 0;
  color: var(--text);
  word-break: break-word;
}
.pd-meta dd a {
  color: var(--text);
  border-bottom: 1px solid var(--accent);
  padding-bottom: 1px;
  transition: color 0.12s ease;
}
.pd-meta dd a:hover { color: var(--accent); }
.pd-meta__dim { color: var(--muted); }
.pd-settings { margin: 0; padding: 0; list-style: none; }
.pd-settings li + li { margin-top: 6px; }
.pd-settings__env { font-size: 11.5px; }

/* ─── Edit form ────────────────────────────────────────────────── */
.pd-block__editing {
  font-family: var(--mono);
  font-size: 10.5px;
  font-weight: 500;
  letter-spacing: 0.18em;
  text-transform: uppercase;
  color: var(--accent-2);
  margin-left: 8px;
}
.pd-form { display: block; }
.pd-form__readonly {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 10px;
  margin: 0 0 4px;
  font-family: var(--mono);
  font-size: 12px;
}
.pd-form__readonly-label {
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--muted);
}
.pd-form__readonly code {
  font-size: 12.5px;
  color: var(--text);
  background: var(--bg-2);
  border: 1px dashed var(--border);
  padding: 2px 8px;
}
.pd-form__readonly-hint {
  font-size: 11px;
  color: var(--muted);
}
.pd-field {
  display: block;
  margin-top: 18px;
  flex: 1 1 200px;
  min-width: 0;
}
.pd-field__label {
  display: block;
  margin: 0 0 6px;
  font-family: var(--mono);
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.22em;
  text-transform: uppercase;
  color: var(--text-soft);
}
.pd-field__input {
  width: 100%;
  background: var(--bg-2);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: 0;
  padding: 8px 12px;
  font-family: var(--mono);
  font-size: 13px;
  outline: none;
  transition: border-color 0.15s ease;
}
.pd-field__input:focus { border-color: var(--accent); }
.pd-field__input::placeholder { color: var(--muted); }
.pd-field__hint {
  margin: 4px 0 0;
  font-size: 11px;
  color: var(--muted);
  letter-spacing: 0.02em;
}
.pd-field--narrow { flex: 0 0 120px; }
.pd-field-row {
  display: flex;
  gap: 14px;
  flex-wrap: wrap;
  margin-top: 0;
}
.pd-form__actions {
  display: flex;
  gap: 6px;
  margin-top: 18px;
}
.pd-form__note {
  margin: 16px 0 0;
  padding: 8px 12px;
  font-size: 11.5px;
  color: var(--muted);
  background: var(--bg-2);
  border-left: 2px solid var(--border);
  line-height: 1.5;
}
@media (max-width: 720px) {
  .pd-field-row { gap: 8px; }
}

@media (max-width: 720px) {
  .pd-bar { padding: 12px; }
  .pd-tab { padding: 10px 12px; }
  .pd-block { padding-left: 12px; }
  .pd-code pre { padding: 10px 12px 10px 18px; font-size: 12px; }
  .pd-meta { grid-template-columns: 90px 1fr; gap: 6px 12px; }
}
</style>
