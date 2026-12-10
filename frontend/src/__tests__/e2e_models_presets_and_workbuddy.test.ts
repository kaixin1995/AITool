import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  createRenderer,
  defineComponent,
  nextTick,
  ssrContextKey,
  type App,
  type ComputedRef,
  type Ref
} from 'vue'
import ModelsView from '../views/ModelsView.vue'
import modelsViewTemplateRaw from '../views/ModelsView.vue?raw'
import HeaderProfilesTab from '../views/HeaderProfilesTab.vue'
import headerProfilesTemplateRaw from '../views/HeaderProfilesTab.vue?raw'
import * as modelsApi from '@/api/models'
import * as headerProfilesApi from '@/api/headerProfiles'
import * as compatApi from '@/api/compatibility'
import type {
  ApplyModelHeaderPresetPayload,
  ApplyModelHeaderPresetResult,
  HeaderPresetApplyMode,
  ModelDetail,
  ModelListItem,
  ModelListResponse,
  ModelPayload,
  ModelSiteMapping,
  ModelVendorCatalog
} from '@/api/models'
import type { HeaderProfile, HeaderProfilePayload } from '@/api/headerProfiles'
import {
  THREE_LAYER_HEADER_PRECEDENCE,
  buildClientEmulationOptions,
  buildQuickPickPresets,
  describeThreeLayerPrecedence,
  getPresetDisplayName,
  groupModelsForAutoPreset,
  parseExtraHeadersCount,
  recommendHeaderPresetForModel,
  summarizeExtraHeadersKeys,
  validateAndFormatExtraHeadersJson
} from '@/views/models/headerPresetState'
import {
  VALID_WORKBUDDY_CHANNELS,
  WORKBUDDY_FORCE_STREAM_HEADER,
  WORKBUDDY_REWRITE_CHANNEL_HEADER,
  isValidWorkBuddyChannel,
  isWorkBuddyAssociatedContext,
  isWorkBuddyPresetKey,
  validateHeaderProfileForWorkBuddy,
  validateModelOrMappingForWorkBuddy,
  type WorkBuddyGuardResult
} from '@/utils/workbuddyHeaderGuard'

/**
 * E2E Behavioral Test Suite for F7 (WorkBuddy Frontend Validation Guard) &
 * F10 (Model Library One-Click Header Presets).
 *
 * Integration Status:
 * - Directly imports & exercises ALL real M3 exports and SFCs:
 *   - `@/views/models/headerPresetState`
 *   - `@/utils/workbuddyHeaderGuard`
 *   - `@/api/models` (`applyModelHeaderPreset`, `ModelListItem.clientEmulation/extraHeadersJson`)
 *   - Headless real SFC mounting & `?raw` template wiring for `ModelsView.vue` & `HeaderProfilesTab.vue`
 * - Locked API Contract (`POST /api/admin/models/apply-header-preset`):
 *   strictly uses `modelIds: string[]` (GUID strings matching `ModelListItem.id`)
 *   and `items[].id: string`.
 */

// ---------------------------------------------------------------------------
// Hoisted UI & Router Mocks (Zero New Dependencies)
// ---------------------------------------------------------------------------

const uiMocks = vi.hoisted(() => ({
  message: {
    warning: vi.fn(),
    success: vi.fn(),
    error: vi.fn(),
    info: vi.fn()
  },
  dialog: {
    warning: vi.fn(),
    info: vi.fn(),
    error: vi.fn(),
    success: vi.fn()
  },
  routerPush: vi.fn(),
  routerReplace: vi.fn()
}))

vi.mock('vue-router', () => ({
  useRoute: () => ({ hash: '', query: {} }),
  useRouter: () => ({ push: uiMocks.routerPush, replace: uiMocks.routerReplace })
}))

vi.mock('naive-ui', () => ({
  NAlert: {},
  NButton: {},
  NButtonGroup: {},
  NCard: {},
  NCheckbox: {},
  NCode: {},
  NDivider: {},
  NDropdown: {},
  NEmpty: {},
  NForm: {},
  NFormItem: {},
  NGrid: {},
  NGridItem: {},
  NInput: {},
  NInputNumber: {},
  NModal: {},
  NPopconfirm: {},
  NPopselect: {},
  NSelect: {},
  NSpace: {},
  NSpin: {},
  NSwitch: {},
  NTabPane: {},
  NTabs: {},
  NTag: {},
  NTooltip: {},
  useMessage: () => uiMocks.message,
  useDialog: () => uiMocks.dialog
}))

vi.mock('@/api/models', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/models')>()),
  listModels: vi.fn(),
  createModel: vi.fn(),
  updateModel: vi.fn(),
  toggleModel: vi.fn(),
  deleteModel: vi.fn(),
  clearAllModels: vi.fn(),
  applyModelHeaderPreset: vi.fn(),
  getVendorCatalog: vi.fn(),
  saveVendorCatalog: vi.fn(),
  getModelDetail: vi.fn(),
  addModelMapping: vi.fn(),
  updateModelMapping: vi.fn(),
  updateMappingConcurrency: vi.fn(),
  deleteModelMapping: vi.fn()
}))

vi.mock('@/api/headerProfiles', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/headerProfiles')>()),
  getHeaderProfiles: vi.fn(),
  getHeaderProfile: vi.fn(),
  createHeaderProfile: vi.fn(),
  updateHeaderProfile: vi.fn(),
  deleteHeaderProfile: vi.fn(),
  previewHeaders: vi.fn(),
  aiFetchLatestVersion: vi.fn()
}))

vi.mock('@/api/compatibility', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/api/compatibility')>()),
  listProfiles: vi.fn()
}))

// ---------------------------------------------------------------------------
// Stateful In-Memory Backend Store (Mirrors SQLite + metadata.Cache Semantics)
// ---------------------------------------------------------------------------

interface StoredSite {
  id: string
  name: string
  clientEmulation: string
  extraHeadersJson: string
}

interface StoredModelRecord extends ModelListItem {
  clientEmulation: string
  extraHeadersJson: string
  vendorName: string
  siteMappings: ModelSiteMapping[]
}

interface DialogCallOptions {
  title?: string
  positiveText?: string
  negativeText?: string
  onPositiveClick?: () => unknown
  onNegativeClick?: () => unknown
}

const BUILT_IN_KEYS = new Map<string, string>([
  ['none', 'None'],
  ['claudecode', 'ClaudeCode'],
  ['claudecodedesktop', 'ClaudeCodeDesktop'],
  ['codexcli', 'CodexCli'],
  ['codexvscode', 'CodexVsCode'],
  ['opencode', 'OpenCode'],
  ['zcode', 'ZCode'],
  ['antigravity', 'Antigravity'],
  ['antigravitydesktop', 'AntigravityDesktop'],
  ['kimi', 'Kimi'],
  ['workbuddy', 'WorkBuddy'],
  ['workbuddyglobal', 'WorkBuddyGlobal']
])

function normalizePreservingCustom(raw?: string | null): string {
  const trimmed = (raw ?? '').trim()
  if (!trimmed) return 'None'
  const builtIn = BUILT_IN_KEYS.get(trimmed.toLowerCase())
  return builtIn ?? trimmed
}

function parseHeaderDict(jsonStr?: string | null): Record<string, string> {
  if (!jsonStr?.trim()) return {}
  const parsed: unknown = JSON.parse(jsonStr.trim())
  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
    throw new Error('请求头 JSON 必须是合法的对象')
  }
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(parsed)) {
    out[k] = String(v)
  }
  return out
}

function mergeHeaderJson(baseJson: string, patchJson: string): string {
  const base = parseHeaderDict(baseJson)
  const patch = parseHeaderDict(patchJson)
  return JSON.stringify({ ...base, ...patch })
}

const MODEL_IDS = {
  claude: '10000000-0000-0000-0000-000000000101',
  codex: '10000000-0000-0000-0000-000000000102',
  gemini: '10000000-0000-0000-0000-000000000103',
  glm: '10000000-0000-0000-0000-000000000104',
  kimi: '10000000-0000-0000-0000-000000000105',
  workbuddy: '10000000-0000-0000-0000-000000000106'
} as const

function createInMemoryAdminBackend() {
  const sites: StoredSite[] = [
    {
      id: 'site-anthropic-1',
      name: 'Anthropic Relay',
      clientEmulation: 'ClaudeCode',
      extraHeadersJson: '{"X-Layer":"site","X-Site-Only":"1"}'
    },
    {
      id: 'site-workbuddy-1',
      name: 'WorkBuddy CN Relay',
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: '{"X-Site-Relay":"wb-cn"}'
    }
  ]

  const headerProfiles: HeaderProfile[] = [
    {
      id: 'hp-claude',
      key: 'ClaudeCode',
      name: 'Claude Code 官方命令行',
      description: 'Claude CLI',
      headersJson: JSON.stringify({
        'User-Agent': 'claude-cli/2.1.241 (external, claude-vscode, agent-sdk/0.3.241)',
        'anthropic-beta': 'claude-code-20250219,context-1m-2025-08-07'
      }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 1,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-claude-desktop',
      key: 'ClaudeCodeDesktop',
      name: 'Claude Code Desktop',
      description: 'Claude Desktop',
      headersJson: JSON.stringify({
        'User-Agent': 'claude-cli/2.1.326 (external, local-agent, agent-sdk/0.3.326)',
        'Anthropic-Beta':
          'claude-code-20250219,advanced-tool-use-2025-11-20,context-1m-2025-08-07,context-management-2025-06-27'
      }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 2,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-codex',
      key: 'CodexCli',
      name: 'Codex Desktop 官方客户端 (默认)',
      description: null,
      headersJson: JSON.stringify({ 'User-Agent': 'Codex Desktop/0.153.3', Originator: 'Codex Desktop' }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 3,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-antigravity',
      key: 'Antigravity',
      name: 'Google Antigravity CLI',
      description: null,
      headersJson: JSON.stringify({ 'User-Agent': 'antigravity/cli/1.5.14' }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 4,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-zcode',
      key: 'ZCode',
      name: 'ZCode / GLM 客户端',
      description: null,
      headersJson: JSON.stringify({ 'User-Agent': 'ZCode/3.9.1', 'x-zcode-agent': 'glm' }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 5,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-kimi',
      key: 'Kimi',
      name: 'Kimi Code CLI (Moonshot)',
      description: null,
      headersJson: JSON.stringify({ 'User-Agent': 'KimiCLI/1.49.0', 'X-Msh-Platform': 'kimi_cli' }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 6,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-workbuddy',
      key: 'WorkBuddy',
      name: 'WorkBuddy 官方客户端',
      description: 'WorkBuddy CN',
      headersJson: JSON.stringify({
        'User-Agent': 'WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0',
        'X-AITool-Rewrite-Channel': 'workbuddy',
        'X-AITool-Force-Stream': 'true'
      }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 7,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-workbuddy-global',
      key: 'WorkBuddyGlobal',
      name: 'WorkBuddy AI 国际版',
      description: 'WorkBuddy Global',
      headersJson: JSON.stringify({
        'User-Agent': 'WorkBuddy/5.9.3 workbuddy-ai/5.9.3 CLI/2.165.0',
        'X-AITool-Rewrite-Channel': 'workbuddy-ai',
        'X-AITool-Force-Stream': 'true'
      }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 8,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-opencode',
      key: 'OpenCode',
      name: 'OpenCode CLI 终端',
      description: null,
      headersJson: JSON.stringify({ 'User-Agent': 'opencode/1.18.18' }),
      isBuiltIn: true,
      isEnabled: true,
      sortOrder: 9,
      createdAt: '2026-12-01T00:00:00Z'
    },
    {
      id: 'hp-custom-1',
      key: 'my-custom-profile',
      name: 'My Custom Profile',
      description: 'User custom client headers',
      headersJson: JSON.stringify({
        'User-Agent': 'my-custom-client/2.0.0',
        'X-Custom-Client': 'enabled'
      }),
      isBuiltIn: false,
      isEnabled: true,
      sortOrder: 20,
      createdAt: '2026-12-01T00:00:00Z'
    }
  ]

  const models: StoredModelRecord[] = [
    {
      id: MODEL_IDS.claude,
      modelName: 'claude-sonnet-4-5',
      displayName: 'claude-sonnet-4-5',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 1,
      clientEmulation: 'None',
      extraHeadersJson: '',
      vendorName: 'Anthropic',
      siteMappings: [
        {
          mappingId: 'map-claude-1',
          siteId: 'site-anthropic-1',
          siteName: 'Anthropic Relay',
          remoteModelName: 'claude-sonnet-4-5',
          isEnabled: true,
          maxConcurrency: 0,
          clientEmulation: 'None',
          extraHeadersJson: '{"X-Layer":"mapping"}',
          overrideReasoningEffort: ''
        }
      ]
    },
    {
      id: MODEL_IDS.codex,
      modelName: 'gpt-5.3-codex',
      displayName: 'gpt-5.3-codex',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 0,
      clientEmulation: 'None',
      extraHeadersJson: '',
      vendorName: 'OpenAI',
      siteMappings: []
    },
    {
      id: MODEL_IDS.gemini,
      modelName: 'gemini-2.5-pro',
      displayName: 'gemini-2.5-pro',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 0,
      clientEmulation: 'None',
      extraHeadersJson: '',
      vendorName: 'Google',
      siteMappings: []
    },
    {
      id: MODEL_IDS.glm,
      modelName: 'glm-4.7',
      displayName: 'glm-4.7',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 0,
      clientEmulation: 'None',
      extraHeadersJson: '',
      vendorName: 'Zhipu',
      siteMappings: []
    },
    {
      id: MODEL_IDS.kimi,
      modelName: 'kimi-k2',
      displayName: 'kimi-k2',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 0,
      clientEmulation: 'None',
      extraHeadersJson: '',
      vendorName: 'Moonshot',
      siteMappings: []
    },
    {
      id: MODEL_IDS.workbuddy,
      modelName: 'workbuddy-assistant',
      displayName: 'workbuddy-assistant',
      isEnabled: true,
      overrideReasoningEffort: '',
      compatibilityProfileId: null,
      siteCount: 1,
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy"}',
      vendorName: 'WorkBuddy',
      siteMappings: [
        {
          mappingId: 'map-wb-1',
          siteId: 'site-workbuddy-1',
          siteName: 'WorkBuddy CN Relay',
          remoteModelName: 'workbuddy-assistant',
          isEnabled: true,
          maxConcurrency: 0,
          clientEmulation: 'WorkBuddy',
          extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy","X-AITool-Force-Stream":"true"}',
          overrideReasoningEffort: ''
        }
      ]
    }
  ]

  const vendorCatalog: ModelVendorCatalog = {
    vendors: [
      { vendorName: 'Anthropic', iconSvgBody: '', headerBackground: '#fff7ed', sortOrder: 1 },
      { vendorName: 'OpenAI', iconSvgBody: '', headerBackground: '#eff6ff', sortOrder: 2 },
      { vendorName: 'Google', iconSvgBody: '', headerBackground: '#ecfeff', sortOrder: 3 },
      { vendorName: 'Zhipu', iconSvgBody: '', headerBackground: '#f5f3ff', sortOrder: 4 },
      { vendorName: 'Moonshot', iconSvgBody: '', headerBackground: '#f0fdf4', sortOrder: 5 },
      { vendorName: 'WorkBuddy', iconSvgBody: '', headerBackground: '#fef2f2', sortOrder: 6 }
    ],
    rules: []
  }

  let nextProfileSeq = 100
  let nextModelSeq = 200
  let nextMappingSeq = 300

  function listModels(): ModelListResponse {
    const groups = new Map<string, ModelListItem[]>()
    for (const m of models) {
      const list = groups.get(m.vendorName) ?? []
      list.push({
        id: m.id,
        modelName: m.modelName,
        displayName: m.displayName,
        isEnabled: m.isEnabled,
        overrideReasoningEffort: m.overrideReasoningEffort,
        compatibilityProfileId: m.compatibilityProfileId,
        siteCount: m.siteMappings.length,
        clientEmulation: m.clientEmulation,
        extraHeadersJson: m.extraHeadersJson
      })
      groups.set(m.vendorName, list)
    }
    return {
      vendorGroups: vendorCatalog.vendors
        .filter((v) => (groups.get(v.vendorName)?.length ?? 0) > 0)
        .map((v) => ({
          vendorName: v.vendorName,
          iconSvgBody: v.iconSvgBody,
          headerBackground: v.headerBackground,
          models: groups.get(v.vendorName) ?? []
        }))
    }
  }

  function getModelDetail(id: string): ModelDetail {
    const record = models.find((m) => m.id === id)
    if (!record) throw new Error(`Model not found: ${id}`)
    return {
      id: record.id,
      modelName: record.modelName,
      displayName: record.displayName,
      isEnabled: record.isEnabled,
      overrideReasoningEffort: record.overrideReasoningEffort,
      compatibilityProfileId: record.compatibilityProfileId,
      clientEmulation: record.clientEmulation,
      extraHeadersJson: record.extraHeadersJson,
      siteMappings: structuredClone(record.siteMappings),
      availableSites: sites.map((s) => ({ id: s.id, name: s.name }))
    }
  }

  function createModel(payload: ModelPayload): { id: string } {
    const id = `10000000-0000-0000-0000-000000000${++nextModelSeq}`
    models.push({
      id,
      modelName: payload.modelName,
      displayName: payload.displayName ?? payload.modelName,
      isEnabled: payload.isEnabled ?? true,
      overrideReasoningEffort: payload.overrideReasoningEffort ?? '',
      compatibilityProfileId: payload.compatibilityProfileId ?? null,
      siteCount: 0,
      clientEmulation: normalizePreservingCustom(payload.clientEmulation),
      extraHeadersJson: payload.extraHeadersJson ?? '',
      vendorName: 'Anthropic',
      siteMappings: []
    })
    return { id }
  }

  function updateModel(id: string, payload: ModelPayload): void {
    const record = models.find((m) => m.id === id)
    if (!record) throw new Error(`Model not found: ${id}`)
    if (payload.extraHeadersJson?.trim()) {
      parseHeaderDict(payload.extraHeadersJson)
    }
    record.modelName = payload.modelName
    record.displayName = payload.displayName ?? payload.modelName
    record.isEnabled = payload.isEnabled ?? record.isEnabled
    record.overrideReasoningEffort = payload.overrideReasoningEffort ?? ''
    record.compatibilityProfileId = payload.compatibilityProfileId ?? null
    record.clientEmulation = normalizePreservingCustom(payload.clientEmulation)
    record.extraHeadersJson = payload.extraHeadersJson ?? ''
  }

  function addModelMapping(
    id: string,
    siteId: string,
    remoteModelName: string,
    maxConcurrency = 0,
    clientEmulation = 'None',
    extraHeadersJson?: string,
    egressProxyUrl?: string,
    isEnabled = true
  ): void {
    const record = models.find((m) => m.id === id)
    const site = sites.find((s) => s.id === siteId)
    if (!record || !site) throw new Error('Invalid model or site')
    if (extraHeadersJson?.trim()) parseHeaderDict(extraHeadersJson)
    record.siteMappings.push({
      mappingId: `map-${++nextMappingSeq}`,
      siteId,
      siteName: site.name,
      remoteModelName,
      isEnabled,
      maxConcurrency,
      clientEmulation: normalizePreservingCustom(clientEmulation),
      extraHeadersJson: extraHeadersJson ?? '',
      egressProxyUrl: egressProxyUrl ?? '',
      overrideReasoningEffort: ''
    })
    record.siteCount = record.siteMappings.length
  }

  function updateModelMapping(
    mappingId: string,
    payload: modelsApi.UpdateMappingPayload
  ): ModelSiteMapping {
    for (const record of models) {
      const target = record.siteMappings.find((m) => m.mappingId === mappingId)
      if (target) {
        if (payload.extraHeadersJson?.trim()) parseHeaderDict(payload.extraHeadersJson)
        if (payload.remoteModelName !== undefined) target.remoteModelName = payload.remoteModelName
        if (payload.isEnabled !== undefined) target.isEnabled = payload.isEnabled
        if (payload.maxConcurrency !== undefined) target.maxConcurrency = payload.maxConcurrency
        if (payload.clientEmulation !== undefined) {
          target.clientEmulation = normalizePreservingCustom(payload.clientEmulation)
        }
        if (payload.extraHeadersJson !== undefined) target.extraHeadersJson = payload.extraHeadersJson
        if (payload.egressProxyUrl !== undefined) target.egressProxyUrl = payload.egressProxyUrl
        if (payload.overrideReasoningEffort !== undefined) {
          target.overrideReasoningEffort = payload.overrideReasoningEffort
        }
        return structuredClone(target)
      }
    }
    throw new Error(`Mapping not found: ${mappingId}`)
  }

  function applyHeaderPreset(req: ApplyModelHeaderPresetPayload): ApplyModelHeaderPresetResult {
    if (!req.modelIds || req.modelIds.length === 0) {
      throw new Error('modelIds cannot be empty')
    }
    const mode: HeaderPresetApplyMode = req.applyMode ?? 'replace_emulation_merge_headers'
    if (req.extraHeadersJson?.trim()) {
      parseHeaderDict(req.extraHeadersJson)
    }

    const updated: ApplyModelHeaderPresetResult['items'] = []
    for (const id of req.modelIds) {
      const record = models.find((m) => m.id === id)
      if (!record) throw new Error(`Model not found: ${id}`)

      if (mode === 'replace' || mode === 'replace_emulation_merge_headers') {
        record.clientEmulation = normalizePreservingCustom(req.clientEmulation)
      }
      if (req.extraHeadersJson !== undefined) {
        if (mode === 'replace') {
          record.extraHeadersJson = req.extraHeadersJson
        } else {
          record.extraHeadersJson = req.extraHeadersJson.trim()
            ? mergeHeaderJson(record.extraHeadersJson, req.extraHeadersJson)
            : record.extraHeadersJson
        }
      }
      updated.push({
        id: record.id,
        modelName: record.modelName,
        clientEmulation: record.clientEmulation,
        extraHeadersJson: record.extraHeadersJson
      })
    }
    return { updatedCount: updated.length, items: updated }
  }

  /**
   * Mirrors `metadata.Cache.ResolveClientEmulation` & `MergeExtraHeaders`
   * 3-layer precedence: `Sites` -> `ModelLibraryItems` -> `SiteModelMappings`.
   */
  function resolveEffectiveLayerState(modelId: string, mappingId?: string): {
    clientEmulation: string
    mergedHeaders: Record<string, string>
  } {
    const model = models.find((m) => m.id === modelId)
    if (!model) throw new Error(`Model not found: ${modelId}`)
    const mapping = mappingId ? model.siteMappings.find((m) => m.mappingId === mappingId) : undefined
    const site = mapping ? sites.find((s) => s.id === mapping.siteId) : undefined

    let effectiveEmulation = 'None'
    if (site && site.clientEmulation !== 'None') effectiveEmulation = site.clientEmulation
    if (model.clientEmulation !== 'None') effectiveEmulation = model.clientEmulation
    if (mapping && mapping.clientEmulation && mapping.clientEmulation !== 'None') {
      effectiveEmulation = mapping.clientEmulation
    }

    const mergedHeaders = {
      ...parseHeaderDict(site?.extraHeadersJson),
      ...parseHeaderDict(model.extraHeadersJson),
      ...parseHeaderDict(mapping?.extraHeadersJson)
    }

    return { clientEmulation: effectiveEmulation, mergedHeaders }
  }

  function getHeaderProfiles(): HeaderProfile[] {
    return structuredClone(headerProfiles)
  }

  function createHeaderProfile(payload: HeaderProfilePayload): { id: string; key: string } {
    const id = `hp-custom-${++nextProfileSeq}`
    headerProfiles.push({
      id,
      key: payload.key,
      name: payload.name,
      description: payload.description ?? null,
      headersJson: payload.headersJson ?? null,
      isBuiltIn: false,
      isEnabled: payload.isEnabled,
      sortOrder: payload.sortOrder,
      createdAt: '2026-12-03T00:00:00Z'
    })
    return { id, key: payload.key }
  }

  function updateHeaderProfile(id: string, payload: HeaderProfilePayload): void {
    const target = headerProfiles.find((p) => p.id === id)
    if (!target) throw new Error(`HeaderProfile not found: ${id}`)
    if (payload.headersJson?.trim()) parseHeaderDict(payload.headersJson)
    target.key = payload.key
    target.name = payload.name
    target.description = payload.description ?? null
    target.headersJson = payload.headersJson ?? null
    target.isEnabled = payload.isEnabled
    target.sortOrder = payload.sortOrder
    target.updatedAt = '2026-12-03T01:00:00Z'
  }

  return {
    sites,
    models,
    headerProfiles,
    vendorCatalog,
    listModels,
    getModelDetail,
    createModel,
    updateModel,
    addModelMapping,
    updateModelMapping,
    applyHeaderPreset,
    resolveEffectiveLayerState,
    getHeaderProfiles,
    createHeaderProfile,
    updateHeaderProfile
  }
}

// ---------------------------------------------------------------------------
// Headless Vue 3 SFC Mount Harness (Matches RoutesView / OAuthView Pattern)
// ---------------------------------------------------------------------------

interface ModelsViewSetup {
  loading: Ref<boolean>
  vendorGroups: Ref<modelsApi.ModelVendorGroup[]>
  headerProfiles: Ref<HeaderProfile[]>
  clientEmulationOptions: ComputedRef<Array<{ label: string; value: string }>>
  selectedModelIds: Ref<string[]>
  batchTargetEmulation: Ref<string>
  batchApplyMode: Ref<HeaderPresetApplyMode>
  batchApplyingPreset: Ref<boolean>
  singleApplyingModelId: Ref<string | null>
  modelWorkbuddyGuard: ComputedRef<WorkBuddyGuardResult>
  mappingWorkbuddyGuardMap: ComputedRef<Record<string, WorkBuddyGuardResult>>
  showModal: Ref<boolean>
  activeEditorTab: Ref<string>
  editingId: Ref<string | null>
  form: ModelPayload
  saving: Ref<boolean>
  modelDetail: Ref<ModelDetail | null>
  newMappingSiteId: Ref<string | null>
  newMappingRemoteName: Ref<string>
  newMappingClientEmulation: Ref<string>
  newMappingExtraHeadersJson: Ref<string>
  mappingUpdating: Ref<Record<string, boolean>>
  loadModels(): Promise<void>
  toggleModelSelection(modelId: string, checked: boolean): void
  toggleAllVisibleSelection(checked: boolean): void
  openCreate(): void
  openEdit(model: ModelListItem): Promise<void>
  handleQuickMatchInForm(): void
  handleFormatFormExtraHeaders(): void
  handleApplySingleModelPreset(model: ModelListItem, explicitKey?: string): void
  handleBatchApplyHeaderPreset(useAllVisibleIfNoneSelected?: boolean): void
  handleSave(): Promise<void>
  handleAddMapping(): Promise<void>
  handleSaveMapping(mapping: ModelSiteMapping): Promise<void>
}

interface HeaderProfilesTabSetup {
  loading: Ref<boolean>
  profiles: Ref<HeaderProfile[]>
  workbuddyGuard: ComputedRef<WorkBuddyGuardResult>
  showModal: Ref<boolean>
  isEditing: Ref<boolean>
  currentId: Ref<string | null>
  isCurrentBuiltIn: Ref<boolean>
  modalSubmitting: Ref<boolean>
  formModel: Ref<HeaderProfilePayload>
  loadProfiles(): Promise<void>
  openCreateModal(): void
  openEditModal(profile: HeaderProfile): void
  cloneProfile(profile: HeaderProfile): void
  handleSave(): Promise<void>
}

const renderer = createRenderer<object, object>({
  patchProp: () => {},
  insert: () => {},
  remove: () => {},
  createElement: () => ({}),
  createText: () => ({}),
  createComment: () => ({}),
  setText: () => {},
  setElementText: () => {},
  parentNode: () => null,
  nextSibling: () => null
})

let activeApp: App | undefined

async function flushAsync(): Promise<void> {
  for (let i = 0; i < 20; i++) await Promise.resolve()
  await nextTick()
}

async function mountModelsView(): Promise<ModelsViewSetup> {
  let setupState!: ModelsViewSetup
  const component = ModelsView as unknown as {
    setup(props: object, context: { expose: () => void }): ModelsViewSetup
  }
  activeApp = renderer.createApp(
    defineComponent({
      setup() {
        setupState = component.setup({}, { expose: () => {} })
        return () => null
      }
    })
  )
  activeApp.provide(ssrContextKey, {})
  activeApp.mount({})
  await flushAsync()
  return setupState
}

async function mountHeaderProfilesTab(): Promise<HeaderProfilesTabSetup> {
  let setupState!: HeaderProfilesTabSetup
  const component = HeaderProfilesTab as unknown as {
    setup(props: object, context: { expose: () => void }): HeaderProfilesTabSetup
  }
  activeApp = renderer.createApp(
    defineComponent({
      setup() {
        setupState = component.setup({}, { expose: () => {} })
        return () => null
      }
    })
  )
  activeApp.provide(ssrContextKey, {})
  activeApp.mount({})
  await flushAsync()
  return setupState
}

// ---------------------------------------------------------------------------
// Global Test Setup
// ---------------------------------------------------------------------------

let backend: ReturnType<typeof createInMemoryAdminBackend>

beforeEach(() => {
  vi.clearAllMocks()
  backend = createInMemoryAdminBackend()

  vi.mocked(modelsApi.listModels).mockImplementation(async () => backend.listModels())
  vi.mocked(modelsApi.getModelDetail).mockImplementation(async (id) => backend.getModelDetail(id))
  vi.mocked(modelsApi.createModel).mockImplementation(async (payload) => backend.createModel(payload))
  vi.mocked(modelsApi.updateModel).mockImplementation(async (id, payload) => backend.updateModel(id, payload))
  vi.mocked(modelsApi.applyModelHeaderPreset).mockImplementation(async (payload) =>
    backend.applyHeaderPreset(payload)
  )
  vi.mocked(modelsApi.addModelMapping).mockImplementation(
    async (id, siteId, remoteModelName, maxConcurrency, clientEmulation, extraHeadersJson, egressProxyUrl, isEnabled) =>
      backend.addModelMapping(
        id,
        siteId,
        remoteModelName,
        maxConcurrency,
        clientEmulation,
        extraHeadersJson,
        egressProxyUrl,
        isEnabled
      )
  )
  vi.mocked(modelsApi.updateModelMapping).mockImplementation(async (mappingId, payload) =>
    backend.updateModelMapping(mappingId, payload)
  )
  vi.mocked(modelsApi.getVendorCatalog).mockImplementation(async () => structuredClone(backend.vendorCatalog))
  vi.mocked(compatApi.listProfiles).mockResolvedValue([])

  vi.mocked(headerProfilesApi.getHeaderProfiles).mockImplementation(async () => backend.getHeaderProfiles())
  vi.mocked(headerProfilesApi.createHeaderProfile).mockImplementation(async (payload) =>
    backend.createHeaderProfile(payload)
  )
  vi.mocked(headerProfilesApi.updateHeaderProfile).mockImplementation(async (id, payload) =>
    backend.updateHeaderProfile(id, payload)
  )
})

afterEach(() => {
  activeApp?.unmount()
  activeApp = undefined
})

// ---------------------------------------------------------------------------
// Suite 1 (F10 Tiers 1–4): Real `headerPresetState.ts` + `applyModelHeaderPreset` API
// ---------------------------------------------------------------------------

describe('F10 E2E — headerPresetState matching, custom preservation, 3-layer precedence & applyModelHeaderPreset', () => {
  it('[Tier 1] matches representative AI model families and falls back safely for unknown models', () => {
    const profiles = backend.getHeaderProfiles()

    expect(recommendHeaderPresetForModel({ modelName: 'claude-sonnet-4-5', profiles }).recommendedKey).toBe(
      'ClaudeCode'
    )
    expect(recommendHeaderPresetForModel({ modelName: 'gpt-5.3-codex', profiles }).recommendedKey).toBe('CodexCli')
    expect(recommendHeaderPresetForModel({ modelName: 'gemini-2.5-pro', profiles }).recommendedKey).toBe(
      'Antigravity'
    )
    expect(recommendHeaderPresetForModel({ modelName: 'glm-4.7', profiles }).recommendedKey).toBe('ZCode')
    expect(recommendHeaderPresetForModel({ modelName: 'kimi-k2', profiles }).recommendedKey).toBe('Kimi')
    expect(recommendHeaderPresetForModel({ modelName: 'workbuddy-assistant', profiles }).recommendedKey).toBe(
      'WorkBuddy'
    )
    expect(recommendHeaderPresetForModel({ modelName: 'workbuddy-ai-pro', profiles }).recommendedKey).toBe(
      'WorkBuddyGlobal'
    )

    const unknown = recommendHeaderPresetForModel({ modelName: 'totally-unknown-model', profiles })
    expect(unknown.recommendedKey).toBe('OpenCode')

    const onlyCustom = profiles.map((p) => ({
      ...p,
      isEnabled: p.key === 'my-custom-profile'
    }))
    const customFallback = recommendHeaderPresetForModel({ modelName: 'claude-sonnet-4-5', profiles: onlyCustom })
    expect(customFallback.recommendedKey).toBe('my-custom-profile')
    expect(customFallback.fallbackUsed).toBe(true)
  })

  it('[Tier 2] preserves custom profile keys in options, builds quick-pick items & describes 3-layer precedence', () => {
    const profiles = backend.getHeaderProfiles()

    const options = buildClientEmulationOptions(profiles, 'my-disabled-custom-key')
    expect(options.some((o) => o.value === 'my-custom-profile' && o.isCustom === true)).toBe(true)
    expect(options.some((o) => o.value === 'my-disabled-custom-key')).toBe(true)

    const quickPicks = buildQuickPickPresets(profiles)
    expect(quickPicks.some((q) => q.key === 'WorkBuddy' && q.shortLabel === 'WorkBuddy CN')).toBe(true)
    expect(quickPicks.some((q) => q.key === 'WorkBuddyGlobal' && q.shortLabel === 'WorkBuddy AI')).toBe(true)
    expect(quickPicks.some((q) => q.key === 'my-custom-profile' && !q.isBuiltIn)).toBe(true)

    expect(getPresetDisplayName('my-custom-profile', profiles)).toBe('My Custom Profile')
    expect(getPresetDisplayName('None', profiles)).toBe('未配置')

    expect(THREE_LAYER_HEADER_PRECEDENCE.title).toContain('站点默认 (Site) < 模型默认 (Model) < 站点映射覆盖 (Mapping)')
    const precedenceSummary = describeThreeLayerPrecedence({
      siteEmulation: 'ClaudeCode',
      modelEmulation: 'my-custom-profile',
      mappingEmulation: 'None'
    })
    expect(precedenceSummary).toContain('my-custom-profile（来自模型默认）')
  })

  it('[Tier 3] executes batch auto-preset grouping + applyModelHeaderPreset with GUID string[] and reloads updated models', async () => {
    const profiles = backend.getHeaderProfiles()
    const initialList = await modelsApi.listModels()
    const flatModels = initialList.vendorGroups.flatMap((g) =>
      g.models.map((m) => ({ id: m.id, modelName: m.modelName, vendorName: g.vendorName }))
    )

    const groups = groupModelsForAutoPreset(flatModels, profiles)
    const claudeGroup = groups.find((g) => g.clientEmulation === 'ClaudeCode')
    expect(claudeGroup?.modelIds).toEqual([MODEL_IDS.claude])

    await modelsApi.updateModel(MODEL_IDS.claude, {
      modelName: 'claude-sonnet-4-5',
      clientEmulation: 'None',
      extraHeadersJson: '{"X-Existing":"keep","X-Override":"old"}'
    })

    const applied = await modelsApi.applyModelHeaderPreset({
      modelIds: [MODEL_IDS.claude, MODEL_IDS.codex],
      clientEmulation: 'my-custom-profile',
      extraHeadersJson: '{"X-Override":"new","X-Added":"1"}',
      applyMode: 'replace_emulation_merge_headers'
    })

    expect(applied.updatedCount).toBe(2)
    expect(applied.items.map((item) => item.id)).toEqual([MODEL_IDS.claude, MODEL_IDS.codex])
    expect(applied.items[0].clientEmulation).toBe('my-custom-profile')
    expect(JSON.parse(applied.items[0].extraHeadersJson)).toEqual({
      'X-Existing': 'keep',
      'X-Override': 'new',
      'X-Added': '1'
    })

    const reloaded = await modelsApi.listModels()
    const reloadedClaude = reloaded.vendorGroups
      .flatMap((g) => g.models)
      .find((m) => m.id === MODEL_IDS.claude)
    expect(reloadedClaude?.clientEmulation).toBe('my-custom-profile')
    expect(parseExtraHeadersCount(reloadedClaude?.extraHeadersJson)).toBe(3)
    expect(summarizeExtraHeadersKeys(reloadedClaude?.extraHeadersJson)).toEqual([
      'X-Existing',
      'X-Override',
      'X-Added'
    ])
  })

  it('[Tier 4] validates extraHeadersJson syntax, illegal header names/values & empty batch modelIds', async () => {
    expect(validateAndFormatExtraHeadersJson('').valid).toBe(true)
    expect(validateAndFormatExtraHeadersJson('{bad').valid).toBe(false)
    expect(validateAndFormatExtraHeadersJson('["array"]').valid).toBe(false)
    expect(validateAndFormatExtraHeadersJson('{"Invalid Header":"1"}').valid).toBe(false)
    expect(validateAndFormatExtraHeadersJson('{"X-Num":123}').valid).toBe(false)
    expect(validateAndFormatExtraHeadersJson('{"X-Ctrl":"abc\\u0007"}').valid).toBe(false)

    await expect(
      modelsApi.applyModelHeaderPreset({
        modelIds: [],
        clientEmulation: 'ClaudeCode'
      })
    ).rejects.toThrow('modelIds cannot be empty')
  })
})

// ---------------------------------------------------------------------------
// Suite 2 (F7 Tiers 1–4): Real `workbuddyHeaderGuard.ts` Contract & Edge Cases
// ---------------------------------------------------------------------------

describe('F7 E2E — workbuddyHeaderGuard validation across all 4 channels, case-insensitivity & edge cases', () => {
  it('[Tier 1] accepts all 4 valid X-AITool-Rewrite-Channel values case-insensitively and checks Force-Stream', () => {
    expect(VALID_WORKBUDDY_CHANNELS).toEqual(['workbuddy', 'workbuddy-ai', 'workbuddy-global', 'workbuddy-cn'])

    for (const channel of ['workbuddy', 'WORKBUDDY', 'workbuddy-cn', 'WorkBuddy-CN']) {
      expect(isValidWorkBuddyChannel(channel)).toBe(true)
      const res = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isBuiltIn: true,
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: channel,
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'TRUE'
        })
      })
      expect(res.hasValidChannel).toBe(true)
      expect(res.hasForceStreamTrue).toBe(true)
      expect(res.issues).toEqual([])
    }

    for (const globalChannel of ['workbuddy-ai', 'WorkBuddy-AI', 'workbuddy-global', 'WORKBUDDY-GLOBAL']) {
      expect(isValidWorkBuddyChannel(globalChannel)).toBe(true)
      const res = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddyGlobal',
        isBuiltIn: true,
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: globalChannel,
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(res.hasValidChannel).toBe(true)
      expect(res.hasForceStreamTrue).toBe(true)
      expect(res.issues).toEqual([])
    }
  })

  it('[Tier 2/3] flags disabled WorkBuddy profile, missing/empty/invalid channel, missing force-stream & variant mismatch', () => {
    const disabledProfile = validateHeaderProfileForWorkBuddy({
      key: 'WorkBuddy',
      isBuiltIn: true,
      isEnabled: false,
      headersJson: JSON.stringify({
        'X-AITool-Rewrite-Channel': 'workbuddy',
        'X-AITool-Force-Stream': 'true'
      })
    })
    expect(disabledProfile.hasWarnings).toBe(true)
    expect(disabledProfile.issues.map((i) => i.code)).toContain('profile_disabled')

    const missingChannelAndStream = validateHeaderProfileForWorkBuddy({
      key: 'WorkBuddyGlobal',
      isBuiltIn: true,
      isEnabled: true,
      headersJson: JSON.stringify({ 'User-Agent': 'WorkBuddy/5.9.3' })
    })
    expect(missingChannelAndStream.hasValidChannel).toBe(false)
    expect(missingChannelAndStream.hasForceStreamTrue).toBe(false)
    expect(missingChannelAndStream.issues.map((i) => i.code)).toEqual(
      expect.arrayContaining(['missing_rewrite_channel', 'missing_force_stream'])
    )

    const invalidChannel = validateHeaderProfileForWorkBuddy({
      key: 'WorkBuddy',
      isBuiltIn: true,
      isEnabled: true,
      headersJson: JSON.stringify({
        'X-AITool-Rewrite-Channel': 'wrong-channel',
        'X-AITool-Force-Stream': 'false'
      })
    })
    expect(invalidChannel.hasValidChannel).toBe(false)
    expect(invalidChannel.issues.map((i) => i.code)).toEqual(
      expect.arrayContaining(['invalid_rewrite_channel', 'disabled_force_stream'])
    )

    const variantMismatch = validateHeaderProfileForWorkBuddy({
      key: 'WorkBuddyGlobal',
      isBuiltIn: true,
      isEnabled: true,
      headersJson: JSON.stringify({
        'X-AITool-Rewrite-Channel': 'workbuddy',
        'X-AITool-Force-Stream': 'true'
      })
    })
    expect(variantMismatch.issues.map((i) => i.code)).toContain('channel_variant_mismatch')
  })

  it('[Tier 3/4] detects WorkBuddy context switching, clearing to None, malformed JSON & duplicate header casing', () => {
    expect(isWorkBuddyPresetKey('WorkBuddy')).toBe(true)
    expect(isWorkBuddyPresetKey('workbuddy-global')).toBe(true)
    expect(isWorkBuddyPresetKey('ClaudeCode')).toBe(false)

    expect(
      isWorkBuddyAssociatedContext({
        siteName: 'WorkBuddy CN Relay',
        clientEmulation: 'None'
      })
    ).toBe(true)

    const switchedAway = validateModelOrMappingForWorkBuddy({
      scope: 'mapping',
      siteName: 'WorkBuddy CN Relay',
      initialClientEmulation: 'WorkBuddy',
      clientEmulation: 'ClaudeCode',
      extraHeadersJson: ''
    })
    expect(switchedAway.hasWarnings).toBe(true)
    expect(switchedAway.issues.map((i) => i.code)).toContain('emulation_switched_away')

    const switchedWithExplicitChannel = validateModelOrMappingForWorkBuddy({
      scope: 'mapping',
      siteName: 'WorkBuddy CN Relay',
      initialClientEmulation: 'WorkBuddy',
      clientEmulation: 'my-custom-profile',
      extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy-cn"}'
    })
    expect(switchedWithExplicitChannel.hasValidChannel).toBe(true)
    expect(switchedWithExplicitChannel.issues.map((i) => i.code)).not.toContain('emulation_switched_away')

    const clearedToNone = validateModelOrMappingForWorkBuddy({
      scope: 'model',
      modelName: 'workbuddy-assistant',
      initialClientEmulation: 'WorkBuddy',
      clientEmulation: 'None',
      extraHeadersJson: ''
    })
    expect(clearedToNone.issues.map((i) => i.code)).toContain('emulation_cleared_to_none')

    const malformed = validateModelOrMappingForWorkBuddy({
      scope: 'model',
      modelName: 'workbuddy-assistant',
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: '{bad-json'
    })
    expect(malformed.hasErrors).toBe(true)
    expect(malformed.issues.map((i) => i.code)).toContain('invalid_json')

    const duplicateCase = validateModelOrMappingForWorkBuddy({
      scope: 'model',
      modelName: 'workbuddy-assistant',
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy","x-aitool-rewrite-channel":"workbuddy-cn"}'
    })
    expect(duplicateCase.issues.map((i) => i.code)).toContain('duplicate_header_key')
  })
})

// ---------------------------------------------------------------------------
// Suite 3: `ModelsView.vue` Real SFC E2E Flow (F10 One-Click + F7 Guard)
// ---------------------------------------------------------------------------

describe('Active E2E — ModelsView.vue one-click presets, batch apply, WorkBuddy guard & error handling', () => {
  it('loads models + header profiles including custom key and WorkBuddy presets on mount', async () => {
    const view = await mountModelsView()

    expect(modelsApi.listModels).toHaveBeenCalledTimes(1)
    expect(headerProfilesApi.getHeaderProfiles).toHaveBeenCalledTimes(1)
    expect(view.vendorGroups.value.length).toBeGreaterThanOrEqual(5)

    const optionValues = view.clientEmulationOptions.value.map((o) => o.value)
    expect(optionValues).toContain('None')
    expect(optionValues).toContain('ClaudeCode')
    expect(optionValues).toContain('WorkBuddy')
    expect(optionValues).toContain('WorkBuddyGlobal')
    expect(optionValues).toContain('my-custom-profile')
  })

  it('[F10 Tier 2/3] applies single-model one-click preset (auto & custom key) and updates gallery state', async () => {
    const view = await mountModelsView()
    const claudeModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.claude)!

    // Auto-match claude-sonnet-4-5 -> ClaudeCode
    view.handleApplySingleModelPreset(claudeModel)
    await flushAsync()

    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.claude],
      clientEmulation: 'ClaudeCode',
      applyMode: 'replace_emulation_merge_headers'
    })
    expect(claudeModel.clientEmulation).toBe('ClaudeCode')

    // Apply explicit custom key and verify preservation
    view.handleApplySingleModelPreset(claudeModel, 'my-custom-profile')
    await flushAsync()

    expect(modelsApi.applyModelHeaderPreset).toHaveBeenLastCalledWith({
      modelIds: [MODEL_IDS.claude],
      clientEmulation: 'my-custom-profile',
      applyMode: 'replace_emulation_merge_headers'
    })
    expect(claudeModel.clientEmulation).toBe('my-custom-profile')
  })

  it('[F10 Tier 3] executes batch auto-match apply across selected GUID modelIds and refreshes vendorGroups', async () => {
    const view = await mountModelsView()

    // Empty selection triggers warning and does not open dialog or call API
    view.handleBatchApplyHeaderPreset(false)
    expect(uiMocks.message.warning).toHaveBeenCalledWith('请先勾选需要配置请求头的模型')
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()

    vi.clearAllMocks()
    view.toggleModelSelection(MODEL_IDS.claude, true)
    view.toggleModelSelection(MODEL_IDS.codex, true)
    view.toggleModelSelection(MODEL_IDS.gemini, true)
    view.batchTargetEmulation.value = 'auto'
    view.batchApplyMode.value = 'replace_emulation_merge_headers'

    view.handleBatchApplyHeaderPreset(false)
    expect(uiMocks.dialog.info).toHaveBeenCalledTimes(1)
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()

    const dialogOpts = uiMocks.dialog.info.mock.calls[0][0] as DialogCallOptions
    await dialogOpts.onPositiveClick?.()
    await flushAsync()

    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledTimes(3)
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.claude],
      clientEmulation: 'ClaudeCode',
      applyMode: 'replace_emulation_merge_headers'
    })
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.codex],
      clientEmulation: 'CodexCli',
      applyMode: 'replace_emulation_merge_headers'
    })
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.gemini],
      clientEmulation: 'Antigravity',
      applyMode: 'replace_emulation_merge_headers'
    })

    const reloadedModels = view.vendorGroups.value.flatMap((g) => g.models)
    expect(reloadedModels.find((m) => m.id === MODEL_IDS.claude)?.clientEmulation).toBe('ClaudeCode')
    expect(reloadedModels.find((m) => m.id === MODEL_IDS.codex)?.clientEmulation).toBe('CodexCli')
    expect(reloadedModels.find((m) => m.id === MODEL_IDS.gemini)?.clientEmulation).toBe('Antigravity')
  })

  it('[F10 Tier 3] persists custom clientEmulation key, quick-match, format JSON & 3-layer isolation in edit modal', async () => {
    const view = await mountModelsView()
    const codexModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.codex)!
    await view.openEdit(codexModel)
    await flushAsync()

    // Quick-match in form recommends CodexCli
    view.handleQuickMatchInForm()
    expect(view.form.clientEmulation).toBe('CodexCli')

    // Switch to custom profile + model-level extraHeadersJson and format
    view.form.clientEmulation = 'my-custom-profile'
    view.form.extraHeadersJson = '{"X-Layer":"model","X-Custom-Tag":"v1"}'
    view.handleFormatFormExtraHeaders()
    expect(view.form.extraHeadersJson).toContain('\n')

    await view.handleSave()
    await flushAsync()

    expect(modelsApi.updateModel).toHaveBeenCalledWith(
      MODEL_IDS.codex,
      expect.objectContaining({
        clientEmulation: 'my-custom-profile'
      })
    )
    expect(view.showModal.value).toBe(false)
    expect(uiMocks.message.success).toHaveBeenCalledWith('模型已更新')

    // Verify 3-layer backend precedence on claude model (Site -> Model -> Mapping)
    await modelsApi.updateModel(MODEL_IDS.claude, {
      modelName: 'claude-sonnet-4-5',
      clientEmulation: 'my-custom-profile',
      extraHeadersJson: '{"X-Layer":"model","X-Custom-Tag":"v1"}'
    })
    const effective = backend.resolveEffectiveLayerState(MODEL_IDS.claude, 'map-claude-1')
    expect(effective.clientEmulation).toBe('my-custom-profile')
    expect(effective.mergedHeaders).toEqual({
      'X-Layer': 'mapping',
      'X-Site-Only': '1',
      'X-Custom-Tag': 'v1'
    })
  })

  it('[F7 Tier 3/4] warns & confirms via useDialog().warning when switching WorkBuddy model away or clearing channel; cancel aborts save', async () => {
    const view = await mountModelsView()
    const wbModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.workbuddy)!
    await view.openEdit(wbModel)
    await flushAsync()

    // Clear WorkBuddy model extraHeadersJson channel and switch emulation away to ClaudeCode
    view.form.extraHeadersJson = '{}'
    view.form.clientEmulation = 'ClaudeCode'
    expect(view.modelWorkbuddyGuard.value.hasWarnings).toBe(true)

    await view.handleSave()
    await flushAsync()

    expect(uiMocks.dialog.warning).toHaveBeenCalledTimes(1)
    expect(modelsApi.updateModel).not.toHaveBeenCalled()
    expect(view.showModal.value).toBe(true)

    // User cancels -> store remains WorkBuddy
    expect(backend.models.find((m) => m.id === MODEL_IDS.workbuddy)?.clientEmulation).toBe('WorkBuddy')

    // User confirms -> updateModel proceeds
    const confirmOpts = uiMocks.dialog.warning.mock.calls[0][0] as DialogCallOptions
    await confirmOpts.onPositiveClick?.()
    await flushAsync()
    expect(modelsApi.updateModel).toHaveBeenCalledWith(
      MODEL_IDS.workbuddy,
      expect.objectContaining({ clientEmulation: 'ClaudeCode' })
    )
    expect(view.showModal.value).toBe(false)
  })

  it('[F7 Tier 3] preserves WorkBuddy mapping emulation and valid X-AITool-Rewrite-Channel through handleSaveMapping', async () => {
    const view = await mountModelsView()
    const wbModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.workbuddy)!
    await view.openEdit(wbModel)
    await flushAsync()

    const mapping = view.modelDetail.value?.siteMappings[0]
    expect(mapping).toBeDefined()
    expect(mapping?.clientEmulation).toBe('WorkBuddy')
    expect(view.mappingWorkbuddyGuardMap.value[mapping!.mappingId]?.hasWarnings).toBe(false)

    mapping!.extraHeadersJson = '{"X-AITool-Rewrite-Channel":"workbuddy-cn","X-AITool-Force-Stream":"true"}'
    await view.handleSaveMapping(mapping!)
    await flushAsync()

    expect(modelsApi.updateModelMapping).toHaveBeenCalledWith(
      'map-wb-1',
      expect.objectContaining({
        clientEmulation: 'WorkBuddy',
        extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy-cn","X-AITool-Force-Stream":"true"}'
      })
    )
  })

  it('[T3-08 F7+F9] intercepts switching WorkBuddy model to non-WorkBuddy preset via dialog.warning in both single & batch apply; cancel aborts & confirm invokes applyModelHeaderPreset', async () => {
    const view = await mountModelsView()
    const getWbModel = () => view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.workbuddy)!

    // Part A: Single-model one-click preset switch (WorkBuddy -> ClaudeCode without explicit X-AITool-Rewrite-Channel)
    const wbModel = getWbModel()
    wbModel.extraHeadersJson = ''
    await modelsApi.updateModel(MODEL_IDS.workbuddy, {
      modelName: wbModel.modelName,
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: ''
    })
    vi.clearAllMocks()

    view.handleApplySingleModelPreset(wbModel, 'ClaudeCode')
    await flushAsync()

    expect(uiMocks.dialog.warning).toHaveBeenCalledTimes(1)
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()
    expect(wbModel.clientEmulation).toBe('WorkBuddy')

    // Simulate cancel (negative click) -> API remains uncalled
    const singleOpts = uiMocks.dialog.warning.mock.calls[0][0] as DialogCallOptions
    singleOpts.onNegativeClick?.()
    await flushAsync()
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()
    expect(wbModel.clientEmulation).toBe('WorkBuddy')

    // Simulate confirm -> applyModelHeaderPreset is invoked and updates model
    await singleOpts.onPositiveClick?.()
    await flushAsync()
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledTimes(1)
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.workbuddy],
      clientEmulation: 'ClaudeCode',
      applyMode: 'replace_emulation_merge_headers'
    })
    expect(wbModel.clientEmulation).toBe('ClaudeCode')

    // Part B: Batch apply header preset (WorkBuddy with explicit channel -> ClaudeCode under 'replace' mode)
    await modelsApi.updateModel(MODEL_IDS.workbuddy, {
      modelName: wbModel.modelName,
      clientEmulation: 'WorkBuddy',
      extraHeadersJson: '{"X-AITool-Rewrite-Channel":"workbuddy"}'
    })
    await view.loadModels()
    await flushAsync()
    vi.clearAllMocks()

    view.toggleModelSelection(MODEL_IDS.workbuddy, true)
    view.batchTargetEmulation.value = 'ClaudeCode'
    view.batchApplyMode.value = 'replace'

    view.handleBatchApplyHeaderPreset(false)
    await flushAsync()

    expect(uiMocks.dialog.warning).toHaveBeenCalledTimes(1)
    expect(uiMocks.dialog.info).not.toHaveBeenCalled()
    const batchOpts = uiMocks.dialog.warning.mock.calls[0][0] as DialogCallOptions
    expect(batchOpts.title).toContain('WorkBuddy')
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()

    // Cancel aborts batch apply
    batchOpts.onNegativeClick?.()
    await flushAsync()
    expect(modelsApi.applyModelHeaderPreset).not.toHaveBeenCalled()
    expect(getWbModel().clientEmulation).toBe('WorkBuddy')

    // Confirm proceeds with batch applyModelHeaderPreset
    await batchOpts.onPositiveClick?.()
    await flushAsync()
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledTimes(1)
    expect(modelsApi.applyModelHeaderPreset).toHaveBeenCalledWith({
      modelIds: [MODEL_IDS.workbuddy],
      clientEmulation: 'ClaudeCode',
      applyMode: 'replace'
    })
    expect(getWbModel().clientEmulation).toBe('ClaudeCode')
  })

  it('[Tier 4] rejects malformed/non-object extraHeadersJson before API call and resets loading state on API errors', async () => {
    const view = await mountModelsView()
    const claudeModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.claude)!
    await view.openEdit(claudeModel)
    await flushAsync()

    view.form.extraHeadersJson = '{invalid-json'
    await view.handleSave()
    expect(modelsApi.updateModel).not.toHaveBeenCalled()
    expect(uiMocks.message.warning).toHaveBeenCalled()

    vi.clearAllMocks()
    view.form.extraHeadersJson = '["not-an-object"]'
    await view.handleSave()
    expect(modelsApi.updateModel).not.toHaveBeenCalled()
    expect(uiMocks.message.warning).toHaveBeenCalled()

    vi.clearAllMocks()
    const mapping = view.modelDetail.value!.siteMappings[0]
    mapping.extraHeadersJson = '{bad'
    await view.handleSaveMapping(mapping)
    expect(modelsApi.updateModelMapping).not.toHaveBeenCalled()
    expect(uiMocks.message.warning).toHaveBeenCalled()

    // Mapping save failure resets mappingUpdating flag and reports error
    vi.clearAllMocks()
    mapping.extraHeadersJson = '{"X-Valid":"1"}'
    vi.mocked(modelsApi.updateModelMapping).mockRejectedValueOnce(new Error('映射保存失败 500'))
    await view.handleSaveMapping(mapping)
    expect(view.mappingUpdating.value[mapping.mappingId]).toBe(false)
    expect(uiMocks.message.error).toHaveBeenCalledWith('映射保存失败 500')

    // Single preset API error resets singleApplyingModelId without mutating card emulation
    vi.clearAllMocks()
    vi.mocked(modelsApi.applyModelHeaderPreset).mockRejectedValueOnce(new Error('批量接口失败 400'))
    view.handleApplySingleModelPreset(claudeModel, 'ClaudeCode')
    await flushAsync()
    expect(view.singleApplyingModelId.value).toBeNull()
    expect(uiMocks.message.error).toHaveBeenCalledWith('批量接口失败 400')
    expect(claudeModel.clientEmulation).toBe('None')
  })

  it('[Tier 4] recovers cleanly from handleSave (update/create/WorkBuddy confirm) & batch apply API failures without unhandled rejections', async () => {
    const view = await mountModelsView()
    const claudeModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.claude)!
    await view.openEdit(claudeModel)
    await flushAsync()

    // 1. Direct updateModel failure inside handleSave -> executeSaveModel catches, surfaces message.error & resets saving
    vi.clearAllMocks()
    view.form.extraHeadersJson = '{"X-Valid":"1"}'
    vi.mocked(modelsApi.updateModel).mockRejectedValueOnce(new Error('保存模型接口 500'))
    await expect(view.handleSave()).resolves.toBeUndefined()
    await flushAsync()
    expect(view.saving.value).toBe(false)
    expect(view.showModal.value).toBe(true)
    expect(uiMocks.message.error).toHaveBeenCalledWith('保存模型接口 500')

    // 2. Create model failure inside handleSave -> createModel rejected -> message.error & saving resets
    vi.clearAllMocks()
    view.openCreate()
    view.form.modelName = 'claude-new-fail'
    vi.mocked(modelsApi.createModel).mockRejectedValueOnce(new Error('模型名已存在 409'))
    await expect(view.handleSave()).resolves.toBeUndefined()
    await flushAsync()
    expect(view.saving.value).toBe(false)
    expect(view.showModal.value).toBe(true)
    expect(uiMocks.message.error).toHaveBeenCalledWith('模型名已存在 409')

    // 3. WorkBuddy warning dialog confirm path API failure -> message.error & saving resets cleanly
    vi.clearAllMocks()
    const wbModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.workbuddy)!
    await view.openEdit(wbModel)
    await flushAsync()
    view.form.extraHeadersJson = '{}'
    view.form.clientEmulation = 'ClaudeCode'
    await expect(view.handleSave()).resolves.toBeUndefined()
    expect(uiMocks.dialog.warning).toHaveBeenCalledTimes(1)

    vi.mocked(modelsApi.updateModel).mockRejectedValueOnce(new Error('WorkBuddy 保存失败 502'))
    const confirmOpts = uiMocks.dialog.warning.mock.calls[0][0] as DialogCallOptions
    await expect(confirmOpts.onPositiveClick?.()).resolves.toBeUndefined()
    await flushAsync()
    expect(view.saving.value).toBe(false)
    expect(view.showModal.value).toBe(true)
    expect(uiMocks.message.error).toHaveBeenCalledWith('WorkBuddy 保存失败 502')

    // 4. Batch apply preset failure resets batchApplyingPreset without unhandled rejection
    vi.clearAllMocks()
    view.showModal.value = false
    view.toggleModelSelection(MODEL_IDS.claude, true)
    view.batchTargetEmulation.value = 'ClaudeCode'
    view.handleBatchApplyHeaderPreset(false)
    expect(uiMocks.dialog.info).toHaveBeenCalledTimes(1)

    vi.mocked(modelsApi.applyModelHeaderPreset).mockRejectedValueOnce(new Error('批量配置超时 504'))
    const batchOpts = uiMocks.dialog.info.mock.calls[0][0] as DialogCallOptions
    await expect(batchOpts.onPositiveClick?.()).resolves.toBeUndefined()
    await flushAsync()
    expect(view.batchApplyingPreset.value).toBe(false)
    expect(uiMocks.message.error).toHaveBeenCalledWith('批量配置超时 504')
  })

  it('[F-03 / M-05 Tier 3] normalizes legacy "default" sentinel to "None" in openEdit/detail and reloads partial batch apply success', async () => {
    const view = await mountModelsView()

    // 1. Legacy "default" / "DEFAULT" sentinel in model & siteMappings normalizes to "None" without stale warning option
    const claudeRecord = backend.models.find((m) => m.id === MODEL_IDS.claude)!
    claudeRecord.clientEmulation = 'default'
    claudeRecord.siteMappings[0].clientEmulation = 'DEFAULT'
    await view.loadModels()
    await flushAsync()

    const legacyModel = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.claude)!
    await view.openEdit(legacyModel)
    await flushAsync()

    expect(view.form.clientEmulation).toBe('None')
    expect(view.modelDetail.value?.siteMappings[0].clientEmulation).toBe('None')
    expect(view.clientEmulationOptions.value.some((o) => o.value.toLowerCase() === 'default')).toBe(false)
    expect(view.clientEmulationOptions.value.some((o) => o.label.includes('保留现值'))).toBe(false)

    // 2. Partial batch apply (group 1 succeeds, group 2 fails) triggers loadModels() so card reflects group 1 update
    vi.clearAllMocks()
    view.showModal.value = false
    claudeRecord.clientEmulation = 'None'
    await view.loadModels()
    await flushAsync()
    vi.clearAllMocks()

    view.toggleModelSelection(MODEL_IDS.claude, true)
    view.toggleModelSelection(MODEL_IDS.codex, true)
    view.batchTargetEmulation.value = 'auto'
    view.handleBatchApplyHeaderPreset(false)
    expect(uiMocks.dialog.info).toHaveBeenCalledTimes(1)

    const partialSpy = vi
      .mocked(modelsApi.applyModelHeaderPreset)
      .mockImplementationOnce(async (payload) => backend.applyHeaderPreset(payload))
      .mockRejectedValueOnce(new Error('第二组应用失败 500'))

    const batchOpts = uiMocks.dialog.info.mock.calls[0][0] as DialogCallOptions
    await expect(batchOpts.onPositiveClick?.()).resolves.toBeUndefined()
    await flushAsync()

    expect(partialSpy).toHaveBeenCalledTimes(2)
    expect(view.batchApplyingPreset.value).toBe(false)
    expect(uiMocks.message.error).toHaveBeenCalledWith('第二组应用失败 500')
    expect(modelsApi.listModels).toHaveBeenCalledTimes(1)

    const refreshedClaude = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.claude)!
    const refreshedCodex = view.vendorGroups.value.flatMap((g) => g.models).find((m) => m.id === MODEL_IDS.codex)!
    expect(refreshedClaude.clientEmulation).toBe('ClaudeCode')
    expect(refreshedCodex.clientEmulation).toBe('None')
  })
})

// ---------------------------------------------------------------------------
// Suite 4: `HeaderProfilesTab.vue` Real SFC E2E Flow (F7 Guard + NAlert)
// ---------------------------------------------------------------------------

describe('Active E2E — HeaderProfilesTab.vue WorkBuddy NAlert, dialog guard & negative validation', () => {
  it('[F7 Tier 2/3] renders WorkBuddy NAlert in template and saves valid WorkBuddy CN channel update without warning dialog', async () => {
    expect(headerProfilesTemplateRaw).toContain('workbuddyGuard.hasWarnings')
    expect(headerProfilesTemplateRaw).toContain('WorkBuddy 渠道防呆警告')
    const tab = await mountHeaderProfilesTab()

    expect(headerProfilesApi.getHeaderProfiles).toHaveBeenCalledTimes(1)
    const wb = tab.profiles.value.find((p) => p.key === 'WorkBuddy')
    const wbGlobal = tab.profiles.value.find((p) => p.key === 'WorkBuddyGlobal')
    expect(wb).toBeDefined()
    expect(wbGlobal).toBeDefined()

    tab.openEditModal(wb!)
    expect(tab.showModal.value).toBe(true)
    expect(tab.isCurrentBuiltIn.value).toBe(true)

    // Updating WorkBuddy CN preset to another valid CN channel ('workbuddy-cn') passes cleanly with zero guard warnings
    tab.formModel.value.headersJson = JSON.stringify({
      'User-Agent': 'WorkBuddy/5.9.3',
      'X-AITool-Rewrite-Channel': 'workbuddy-cn',
      'X-AITool-Force-Stream': 'true'
    })
    expect(tab.workbuddyGuard.value.hasWarnings).toBe(false)

    await tab.handleSave()
    await flushAsync()

    expect(uiMocks.dialog.warning).not.toHaveBeenCalled()
    expect(headerProfilesApi.updateHeaderProfile).toHaveBeenCalledWith(
      'hp-workbuddy',
      expect.objectContaining({
        key: 'WorkBuddy',
        isEnabled: true
      })
    )
    expect(tab.showModal.value).toBe(false)
    expect(uiMocks.message.success).toHaveBeenCalledWith('请求头方案已更新')
    expect(tab.profiles.value.find((p) => p.key === 'WorkBuddy')?.headersJson).toContain('workbuddy-cn')
  })

  it('[F7 Tier 3] warns and blocks save on dialog cancel when disabling WorkBuddy or removing X-AITool-Rewrite-Channel, then saves once fixed', async () => {
    const tab = await mountHeaderProfilesTab()
    const wb = tab.profiles.value.find((p) => p.key === 'WorkBuddy')!
    tab.openEditModal(wb)

    // Strip X-AITool-Rewrite-Channel & disable profile
    tab.formModel.value.isEnabled = false
    tab.formModel.value.headersJson = JSON.stringify({ 'User-Agent': 'WorkBuddy/5.9.3' })
    expect(tab.workbuddyGuard.value.hasWarnings).toBe(true)
    expect(tab.workbuddyGuard.value.issues.map((i) => i.code)).toEqual(
      expect.arrayContaining(['profile_disabled', 'missing_rewrite_channel', 'missing_force_stream'])
    )

    // Cancel confirmation -> updateHeaderProfile NOT called
    await tab.handleSave()
    expect(uiMocks.dialog.warning).toHaveBeenCalledTimes(1)
    expect(headerProfilesApi.updateHeaderProfile).not.toHaveBeenCalled()
    expect(tab.showModal.value).toBe(true)

    // Fix all issues -> saves cleanly without dialog
    vi.clearAllMocks()
    tab.formModel.value.isEnabled = true
    tab.formModel.value.headersJson = JSON.stringify({
      'User-Agent': 'WorkBuddy/5.9.3',
      'X-AITool-Rewrite-Channel': 'WorkBuddy',
      'X-AITool-Force-Stream': 'true'
    })
    expect(tab.workbuddyGuard.value.hasWarnings).toBe(false)

    await tab.handleSave()
    await flushAsync()
    expect(uiMocks.dialog.warning).not.toHaveBeenCalled()
    expect(headerProfilesApi.updateHeaderProfile).toHaveBeenCalledTimes(1)
    expect(tab.showModal.value).toBe(false)
  })

  it('[F7 Tier 2] clones WorkBuddyGlobal into a custom editable profile and persists via createHeaderProfile', async () => {
    const tab = await mountHeaderProfilesTab()
    const wbGlobal = tab.profiles.value.find((p) => p.key === 'WorkBuddyGlobal')!

    tab.cloneProfile(wbGlobal)
    expect(tab.isEditing.value).toBe(false)
    expect(tab.isCurrentBuiltIn.value).toBe(false)
    expect(tab.formModel.value.key).toBe('WorkBuddyGlobal_copy')

    await tab.handleSave()
    await flushAsync()

    expect(headerProfilesApi.createHeaderProfile).toHaveBeenCalledWith(
      expect.objectContaining({
        key: 'WorkBuddyGlobal_copy',
        isEnabled: true
      })
    )
    expect(tab.profiles.value.some((p) => p.key === 'WorkBuddyGlobal_copy')).toBe(true)
  })

  it('[Tier 4] blocks empty key/name and invalid/non-object JSON, and resets modalSubmitting on API failure', async () => {
    const tab = await mountHeaderProfilesTab()
    const wb = tab.profiles.value.find((p) => p.key === 'WorkBuddy')!
    tab.openEditModal(wb)

    tab.formModel.value.name = '   '
    await tab.handleSave()
    expect(headerProfilesApi.updateHeaderProfile).not.toHaveBeenCalled()
    expect(uiMocks.message.warning).toHaveBeenCalledWith('请输入方案名称')

    vi.clearAllMocks()
    tab.formModel.value.name = 'WorkBuddy 官方客户端'
    tab.formModel.value.headersJson = '{"X-AITool-Rewrite-Channel": '
    await tab.handleSave()
    expect(headerProfilesApi.updateHeaderProfile).not.toHaveBeenCalled()
    expect(uiMocks.message.error).toHaveBeenCalledWith('请求头 JSON 格式不合法，请检查括号与引号')

    vi.clearAllMocks()
    tab.formModel.value.headersJson = '["array-not-allowed"]'
    await tab.handleSave()
    expect(headerProfilesApi.updateHeaderProfile).not.toHaveBeenCalled()
    expect(uiMocks.message.error).toHaveBeenCalledWith('请求头 JSON 必须为合法的对象格式，例如 {"User-Agent": "..."}')

    vi.clearAllMocks()
    const originalHeaders = backend.headerProfiles.find((p) => p.key === 'WorkBuddy')?.headersJson
    tab.formModel.value.headersJson = '{"X-AITool-Rewrite-Channel":"workbuddy","X-AITool-Force-Stream":"true"}'
    vi.mocked(headerProfilesApi.updateHeaderProfile).mockRejectedValueOnce(new Error('保存冲突 409'))

    await tab.handleSave()
    expect(tab.modalSubmitting.value).toBe(false)
    expect(tab.showModal.value).toBe(true)
    expect(uiMocks.message.error).toHaveBeenCalledWith('保存冲突 409')
    expect(backend.headerProfiles.find((p) => p.key === 'WorkBuddy')?.headersJson).toBe(originalHeaders)
  })
})

describe('Active E2E — ModelsView.vue <template> M3 UI Bindings (F10 + F7)', () => {
  it('[Tier 2] renders model card preset badge, model-level extraHeadersJson editor, 3-layer precedence hint, one-click buttons & WorkBuddy NAlert', () => {
    expect(modelsViewTemplateRaw).toContain('handleBatchApplyHeaderPreset(false)')
    expect(modelsViewTemplateRaw).toContain('handleBatchApplyHeaderPreset(true)')
    expect(modelsViewTemplateRaw).toContain('handleApplySingleModelPreset(model)')
    expect(modelsViewTemplateRaw).toContain('getPresetDisplayName(model.clientEmulation, headerProfiles)')
    expect(modelsViewTemplateRaw).toContain('parseExtraHeadersCount(model.extraHeadersJson)')
    expect(modelsViewTemplateRaw).toContain('THREE_LAYER_HEADER_PRECEDENCE.title')
    expect(modelsViewTemplateRaw).toContain('describeThreeLayerPrecedence({ modelEmulation: form.clientEmulation })')
    expect(modelsViewTemplateRaw).toContain('v-model:value="form.extraHeadersJson"')
    expect(modelsViewTemplateRaw).toContain('v-if="modelWorkbuddyGuard.hasWarnings"')
    expect(modelsViewTemplateRaw).toContain('WorkBuddy 渠道防呆警告')
  })
})
