import type { HeaderProfile } from '@/api/headerProfiles'

export type BuiltinHeaderPresetMeta = {
  key: string
  name: string
  description: string
}

export const BUILTIN_HEADER_PRESET_FALLBACKS: readonly BuiltinHeaderPresetMeta[] = [
  {
    key: 'ClaudeCode',
    name: 'Claude Code 官方命令行',
    description: 'Anthropic Claude Code CLI 客户端特征请求头'
  },
  {
    key: 'ClaudeCodeDesktop',
    name: 'Claude Code Desktop',
    description: 'Anthropic Claude Code Desktop 客户端特征请求头'
  },
  {
    key: 'CodexCli',
    name: 'Codex Desktop 官方客户端 (默认)',
    description: 'OpenAI Codex Desktop / CLI 客户端特征请求头'
  },
  {
    key: 'CodexVsCode',
    name: 'Codex VS Code 插件',
    description: 'OpenAI Codex VS Code 扩展特征请求头'
  },
  {
    key: 'Antigravity',
    name: 'Google Antigravity CLI',
    description: 'Google Antigravity CLI 客户端特征请求头'
  },
  {
    key: 'AntigravityDesktop',
    name: 'Antigravity Desktop',
    description: 'Google Antigravity Desktop 客户端特征请求头'
  },
  {
    key: 'Kimi',
    name: 'Kimi Code CLI (Moonshot)',
    description: 'Moonshot Kimi Code CLI 客户端特征请求头'
  },
  {
    key: 'ZCode',
    name: 'ZCode / GLM 客户端',
    description: '智谱 ZCode / GLM 客户端特征请求头'
  },
  {
    key: 'WorkBuddy',
    name: 'WorkBuddy 官方客户端',
    description: 'WorkBuddy CN 客户端特征（含 X-AITool-Rewrite-Channel: workbuddy）'
  },
  {
    key: 'WorkBuddyGlobal',
    name: 'WorkBuddy AI 国际版',
    description: 'WorkBuddy AI 国际版客户端特征（含 X-AITool-Rewrite-Channel: workbuddy-ai）'
  },
  {
    key: 'OpenCode',
    name: 'OpenCode CLI 终端',
    description: '通用 OpenCode CLI AI-SDK 客户端特征请求头'
  }
] as const

// 使用 type 别名而非 interface，以兼容 Naive UI SelectOption 的索引签名约束。
export type ClientEmulationOption = {
  label: string
  value: string
  isCustom?: boolean
}

export type QuickPickPresetItem = {
  key: string
  label: string
  shortLabel: string
  isBuiltIn: boolean
  description?: string
}

export type ModelPresetRecommendation = {
  recommendedKey: string
  preferredKey: string
  familyLabel: string
  reason: string
  fallbackUsed: boolean
  candidates: string[]
}

export type ExtraHeadersValidationResult =
  | {
      valid: true
      normalizedJson: string
      headers: Record<string, string>
    }
  | {
      valid: false
      error: string
    }

export type AutoPresetGroup = {
  clientEmulation: string
  familyLabel: string
  modelIds: string[]
  modelNames: string[]
}

export const THREE_LAYER_HEADER_PRECEDENCE = {
  title: '请求头三层优先级：站点默认 (Site) < 模型默认 (Model) < 站点映射覆盖 (Mapping)',
  steps: [
    '1. 站点默认（第 1 层）：作为该上游站点的兜底请求头方案与基础自定义请求头。',
    '2. 模型默认（第 2 层）：若模型设置非 None 的预设方案，将覆盖站点默认预设；自定义请求头按头名合并并覆盖站点同名键。',
    '3. 站点映射覆盖（第 3 层，最高）：映射设置非 None 的预设方案优先级最高；映射自定义请求头逐键覆盖模型与站点同名键。（Google 托管站自动强制 Antigravity，Codex 托管站无配置时兜底 CodexCli）'
  ]
} as const

function findProfileCaseInsensitive(profiles: HeaderProfile[], key: string): HeaderProfile | undefined {
  const exact = profiles.find((p) => p.key === key)
  if (exact) return exact
  const lower = key.toLowerCase()
  return profiles.find((p) => p.key.toLowerCase() === lower)
}

function findFallbackCaseInsensitive(key: string): BuiltinHeaderPresetMeta | undefined {
  const exact = BUILTIN_HEADER_PRESET_FALLBACKS.find((item) => item.key === key)
  if (exact) return exact
  const lower = key.toLowerCase()
  return BUILTIN_HEADER_PRESET_FALLBACKS.find((item) => item.key.toLowerCase() === lower)
}

export function buildClientEmulationOptions(
  profiles: HeaderProfile[],
  currentValue?: string | null
): ClientEmulationOption[] {
  const options: ClientEmulationOption[] = [
    { label: '无 (None - 标准API直连)', value: 'None' }
  ]

  if (profiles.length > 0) {
    const enabledSorted = [...profiles]
      .filter((p) => p.isEnabled)
      .sort((a, b) => a.sortOrder - b.sortOrder)
    for (const p of enabledSorted) {
      options.push({
        label: p.isBuiltIn ? `⚡ [系统] ${p.name}` : `💡 [自定义] ${p.name}`,
        value: p.key,
        isCustom: !p.isBuiltIn
      })
    }
  } else {
    for (const item of BUILTIN_HEADER_PRESET_FALLBACKS) {
      options.push({
        label: `⚡ [系统] ${item.name}`,
        value: item.key,
        isCustom: false
      })
    }
  }

  const trimmedCurrent = (currentValue ?? '').trim()
  if (trimmedCurrent && trimmedCurrent.toLowerCase() !== 'none') {
    const exactExists = options.some((opt) => opt.value === trimmedCurrent)
    if (!exactExists) {
      const caseMatched = options.find((opt) => opt.value.toLowerCase() === trimmedCurrent.toLowerCase())
      if (caseMatched) {
        options.push({
          label: `${caseMatched.label}（现值: ${trimmedCurrent}）`,
          value: trimmedCurrent,
          isCustom: caseMatched.isCustom
        })
      } else {
        options.push({
          label: `⚠️ ${trimmedCurrent}（已停用/未收录，保留现值）`,
          value: trimmedCurrent
        })
      }
    }
  }

  return options
}

type FamilyMatchRule = {
  familyLabel: string
  candidates: string[]
  description: string
}

function matchFamilyByModelAndVendor(modelName: string, vendorName?: string | null): FamilyMatchRule {
  const name = modelName.trim()
  const vendor = (vendorName ?? '').trim().toLowerCase()

  if (/workbuddy[-_.]?(ai|global)/i.test(name)) {
    return {
      familyLabel: 'WorkBuddy AI（国际版）',
      candidates: ['WorkBuddyGlobal', 'WorkBuddy', 'OpenCode'],
      description: '含 X-AITool-Rewrite-Channel: workbuddy-ai 通道标识'
    }
  }
  if (/workbuddy|codebuddy|hunyuan/i.test(name)) {
    return {
      familyLabel: 'WorkBuddy / 腾讯混元',
      candidates: ['WorkBuddy', 'WorkBuddyGlobal', 'OpenCode'],
      description: '含 X-AITool-Rewrite-Channel: workbuddy 通道标识'
    }
  }
  if (/(?:^|[^a-z])claude|anthropic/i.test(name)) {
    return {
      familyLabel: 'Claude 系列',
      candidates: ['ClaudeCode', 'ClaudeCodeDesktop', 'WorkBuddy', 'OpenCode'],
      description: 'Anthropic 官方 CLI / Desktop 客户端特征'
    }
  }
  if (/(?:^|[/._-])(gpt|chatgpt|o[134](?=$|[^0-9a-z])|codex)/i.test(name) || /\bcodex\b/i.test(name)) {
    return {
      familyLabel: 'OpenAI / Codex 系列',
      candidates: ['CodexCli', 'CodexVsCode', 'OpenCode'],
      description: 'OpenAI / Codex Responses 官方客户端指纹'
    }
  }
  if (/(?:^|[/._-])(gemini|gemma|medgemma|paligemma|learnlm)/i.test(name)) {
    return {
      familyLabel: 'Gemini / Google 系列',
      candidates: ['Antigravity', 'AntigravityDesktop', 'OpenCode'],
      description: 'Google Antigravity CLI / Desktop 指纹'
    }
  }
  if (/(?:^|[/._-])(kimi|moonshot)/i.test(name)) {
    return {
      familyLabel: 'Kimi / Moonshot 系列',
      candidates: ['Kimi', 'OpenCode'],
      description: 'Moonshot Kimi Code CLI 特征'
    }
  }
  if (/(?:^|[/._-])(glm|zhipu|cogview|charglm)/i.test(name)) {
    return {
      familyLabel: '智谱 GLM 系列',
      candidates: ['ZCode', 'ClaudeCode', 'OpenCode'],
      description: '智谱 ZCode / GLM 客户端指纹'
    }
  }
  if (
    /(?:^|[/._-])(deepseek|qwen|qwq|qvq|minimax|abab|doubao|seed|grok|llama|codellama|mistral|codestral|mixtral)/i.test(
      name
    )
  ) {
    return {
      familyLabel: '通用开源 / 国产编程模型',
      candidates: ['OpenCode', 'ClaudeCode'],
      description: '通用 CLI AI-SDK 客户端特征'
    }
  }

  // 按厂商名兜底（对齐 model-vendor-catalog.default.json，兼容中英文及带后缀厂商名）
  if (/anthropic|claude/i.test(vendor)) {
    return {
      familyLabel: 'Claude 系列（按厂商匹配）',
      candidates: ['ClaudeCode', 'ClaudeCodeDesktop', 'WorkBuddy', 'OpenCode'],
      description: 'Anthropic 官方 CLI / Desktop 客户端特征'
    }
  }
  if (/openai|codex/i.test(vendor)) {
    return {
      familyLabel: 'OpenAI / Codex 系列（按厂商匹配）',
      candidates: ['CodexCli', 'CodexVsCode', 'OpenCode'],
      description: 'OpenAI / Codex Responses 官方客户端指纹'
    }
  }
  if (/google|gemini/i.test(vendor)) {
    return {
      familyLabel: 'Gemini / Google 系列（按厂商匹配）',
      candidates: ['Antigravity', 'AntigravityDesktop', 'OpenCode'],
      description: 'Google Antigravity CLI / Desktop 指纹'
    }
  }
  if (/月之暗面|moonshot|kimi/i.test(vendor)) {
    return {
      familyLabel: 'Kimi / Moonshot 系列（按厂商匹配）',
      candidates: ['Kimi', 'OpenCode'],
      description: 'Moonshot Kimi Code CLI 特征'
    }
  }
  if (/智谱|zhipu|glm/i.test(vendor)) {
    return {
      familyLabel: '智谱 GLM 系列（按厂商匹配）',
      candidates: ['ZCode', 'ClaudeCode', 'OpenCode'],
      description: '智谱 ZCode / GLM 客户端指纹'
    }
  }
  if (/腾讯|混元|hunyuan|tencent|workbuddy|codebuddy/i.test(vendor)) {
    return {
      familyLabel: 'WorkBuddy / 腾讯混元（按厂商匹配）',
      candidates: ['WorkBuddy', 'WorkBuddyGlobal', 'OpenCode'],
      description: '含 X-AITool-Rewrite-Channel: workbuddy 通道标识'
    }
  }
  if (
    [
      'deepseek',
      '阿里巴巴',
      'alibaba',
      'qwen',
      'minimax',
      '字节跳动',
      'bytedance',
      'doubao',
      'xai',
      'meta',
      'mistral',
      'cohere',
      'perplexity',
      'nvidia',
      'amazon',
      'aws',
      'bedrock',
      'microsoft',
      'azure',
      '百度',
      'baidu'
    ].some((kw) => vendor.includes(kw))
  ) {
    return {
      familyLabel: '通用开源 / 商业模型（按厂商匹配）',
      candidates: ['OpenCode', 'ClaudeCode'],
      description: '通用 CLI AI-SDK 客户端特征'
    }
  }

  return {
    familyLabel: '通用模型',
    candidates: ['OpenCode', 'ClaudeCode'],
    description: '通用 CLI 客户端特征'
  }
}

export function recommendHeaderPresetForModel(input: {
  modelName: string
  vendorName?: string | null
  profiles?: HeaderProfile[]
}): ModelPresetRecommendation {
  const rule = matchFamilyByModelAndVendor(input.modelName, input.vendorName)
  const preferredKey = rule.candidates[0] ?? 'OpenCode'
  const profiles = input.profiles ?? []

  if (profiles.length === 0) {
    return {
      recommendedKey: preferredKey,
      preferredKey,
      familyLabel: rule.familyLabel,
      reason: `识别为「${rule.familyLabel}」，推荐 ${preferredKey}（${rule.description}）`,
      fallbackUsed: false,
      candidates: [...rule.candidates]
    }
  }

  const enabledSorted = [...profiles]
    .filter((p) => p.isEnabled)
    .sort((a, b) => a.sortOrder - b.sortOrder)

  for (const candidate of rule.candidates) {
    const matched = findProfileCaseInsensitive(enabledSorted, candidate)
    if (matched) {
      const isPreferred = matched.key.toLowerCase() === preferredKey.toLowerCase()
      return {
        recommendedKey: matched.key,
        preferredKey,
        familyLabel: rule.familyLabel,
        reason: isPreferred
          ? `识别为「${rule.familyLabel}」，推荐 ${matched.name}（${rule.description}）`
          : `识别为「${rule.familyLabel}」，首选方案 ${preferredKey} 未启用，已回退为 ${matched.name}`,
        fallbackUsed: !isPreferred,
        candidates: [...rule.candidates]
      }
    }
  }

  const openCode = findProfileCaseInsensitive(enabledSorted, 'OpenCode')
  if (openCode) {
    return {
      recommendedKey: openCode.key,
      preferredKey,
      familyLabel: rule.familyLabel,
      reason: `识别为「${rule.familyLabel}」，首选方案 ${preferredKey} 未启用，已回退为 ${openCode.name}`,
      fallbackUsed: true,
      candidates: [...rule.candidates]
    }
  }

  const firstBuiltIn = enabledSorted.find((p) => p.isBuiltIn)
  if (firstBuiltIn) {
    return {
      recommendedKey: firstBuiltIn.key,
      preferredKey,
      familyLabel: rule.familyLabel,
      reason: `首选方案 ${preferredKey} 及备选均未启用，已回退为已启用内置方案 ${firstBuiltIn.name}`,
      fallbackUsed: true,
      candidates: [...rule.candidates]
    }
  }

  const firstCustom = enabledSorted.find((p) => !p.isBuiltIn)
  if (firstCustom) {
    return {
      recommendedKey: firstCustom.key,
      preferredKey,
      familyLabel: rule.familyLabel,
      reason: `首选内置方案 ${preferredKey} 未启用，已回退为已启用自定义方案 ${firstCustom.name}`,
      fallbackUsed: true,
      candidates: [...rule.candidates]
    }
  }

  return {
    recommendedKey: 'None',
    preferredKey,
    familyLabel: rule.familyLabel,
    reason: `首选方案 ${preferredKey} 未启用且当前无可用请求头方案，已回退为 None`,
    fallbackUsed: true,
    candidates: [...rule.candidates]
  }
}

const CORE_QUICK_PICK_KEYS = [
  'ClaudeCode',
  'ClaudeCodeDesktop',
  'CodexCli',
  'CodexVsCode',
  'Antigravity',
  'AntigravityDesktop',
  'Kimi',
  'ZCode',
  'WorkBuddy',
  'WorkBuddyGlobal',
  'OpenCode'
] as const

const SHORT_PRESET_LABELS: Record<string, string> = {
  ClaudeCode: 'Claude Code',
  ClaudeCodeDesktop: 'Claude Desktop',
  CodexCli: 'Codex CLI',
  CodexVsCode: 'Codex VS Code',
  Antigravity: 'Antigravity',
  AntigravityDesktop: 'Antigravity Desktop',
  Kimi: 'Kimi CLI',
  ZCode: 'ZCode / GLM',
  WorkBuddy: 'WorkBuddy CN',
  WorkBuddyGlobal: 'WorkBuddy AI',
  OpenCode: 'OpenCode CLI'
}

export function buildQuickPickPresets(profiles: HeaderProfile[]): QuickPickPresetItem[] {
  if (profiles.length === 0) {
    return BUILTIN_HEADER_PRESET_FALLBACKS.map((item) => ({
      key: item.key,
      label: item.name,
      shortLabel: SHORT_PRESET_LABELS[item.key] ?? item.key,
      isBuiltIn: true,
      description: item.description
    }))
  }

  const enabled = [...profiles].filter((p) => p.isEnabled)
  const items: QuickPickPresetItem[] = []
  const seenKeys = new Set<string>()

  for (const key of CORE_QUICK_PICK_KEYS) {
    const found = findProfileCaseInsensitive(enabled, key)
    if (found) {
      seenKeys.add(found.key.toLowerCase())
      items.push({
        key: found.key,
        label: found.name,
        shortLabel: SHORT_PRESET_LABELS[key] ?? found.name,
        isBuiltIn: found.isBuiltIn,
        description: found.description ?? undefined
      })
    }
  }

  const remainingSorted = enabled
    .filter((p) => !seenKeys.has(p.key.toLowerCase()))
    .sort((a, b) => a.sortOrder - b.sortOrder)

  for (const p of remainingSorted) {
    seenKeys.add(p.key.toLowerCase())
    items.push({
      key: p.key,
      label: p.name,
      shortLabel: p.isBuiltIn ? (SHORT_PRESET_LABELS[p.key] ?? p.name) : `自定义: ${p.name}`,
      isBuiltIn: p.isBuiltIn,
      description: p.description ?? undefined
    })
  }

  return items
}

export function getPresetDisplayName(key: string | undefined | null, profiles: HeaderProfile[]): string {
  const trimmed = (key ?? '').trim()
  if (!trimmed || trimmed.toLowerCase() === 'none') {
    return '未配置'
  }
  const fromProfiles = findProfileCaseInsensitive(profiles, trimmed)
  if (fromProfiles) {
    return fromProfiles.name
  }
  const fromFallback = findFallbackCaseInsensitive(trimmed)
  if (fromFallback) {
    return fromFallback.name
  }
  return trimmed
}

export function validateAndFormatExtraHeadersJson(raw: string): ExtraHeadersValidationResult {
  const trimmed = raw.trim()
  if (!trimmed) {
    return {
      valid: true,
      normalizedJson: '',
      headers: {}
    }
  }

  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch {
    return {
      valid: false,
      error: 'JSON 格式无效，请检查括号与引号'
    }
  }

  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
    return {
      valid: false,
      error: '自定义请求头必须是合法的 JSON 对象，例如 {"X-Custom": "value"}'
    }
  }

  const normalizedHeaders: Record<string, string> = {}
  for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
    if (key.trim() === '') {
      return {
        valid: false,
        error: '自定义请求头名称不能为空'
      }
    }
    if (/[\s:\x00-\x1f\x7f]/.test(key)) {
      return {
        valid: false,
        error: `请求头名称 "${key}" 含非法字符（不允许空格、冒号或控制字符）`
      }
    }
    if (typeof value !== 'string') {
      return {
        valid: false,
        error: `请求头 "${key}" 的值必须为字符串`
      }
    }
    if (/[\x00-\x08\x0a-\x1f\x7f]/.test(value)) {
      return {
        valid: false,
        error: `请求头 "${key}" 的值含禁用控制字符`
      }
    }
    Object.defineProperty(normalizedHeaders, key, {
      value,
      enumerable: true,
      writable: true,
      configurable: true
    })
  }

  return {
    valid: true,
    normalizedJson: JSON.stringify(normalizedHeaders, null, 2),
    headers: normalizedHeaders
  }
}

export function parseExtraHeadersCount(raw?: string | null): number {
  return summarizeExtraHeadersKeys(raw).length
}

export function summarizeExtraHeadersKeys(raw?: string | null): string[] {
  const trimmed = (raw ?? '').trim()
  if (!trimmed) return []
  try {
    const parsed = JSON.parse(trimmed)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      return []
    }
    return Object.keys(parsed as Record<string, unknown>)
  } catch {
    return []
  }
}

export function describeThreeLayerPrecedence(input?: {
  siteEmulation?: string | null
  modelEmulation?: string | null
  mappingEmulation?: string | null
}): string {
  const site = (input?.siteEmulation ?? '').trim() || 'None'
  const model = (input?.modelEmulation ?? '').trim() || 'None'
  const mapping = (input?.mappingEmulation ?? '').trim() || 'None'

  const effective =
    mapping.toLowerCase() !== 'none'
      ? `${mapping}（来自站点映射覆盖）`
      : model.toLowerCase() !== 'none'
        ? `${model}（来自模型默认）`
        : site.toLowerCase() !== 'none'
          ? `${site}（来自站点默认）`
          : 'None（按标准请求直连，托管站除外）'

  return `优先级：站点默认 (${site}) < 模型默认 (${model}) < 站点映射覆盖 (${mapping})；当前推断生效：${effective}`
}

export function groupModelsForAutoPreset(
  models: Array<{ id: string; modelName: string; vendorName?: string }>,
  profiles: HeaderProfile[]
): AutoPresetGroup[] {
  const buckets = new Map<string, AutoPresetGroup>()

  for (const model of models) {
    const rec = recommendHeaderPresetForModel({
      modelName: model.modelName,
      vendorName: model.vendorName,
      profiles
    })
    const key = rec.recommendedKey
    let bucket = buckets.get(key)
    if (!bucket) {
      bucket = {
        clientEmulation: key,
        familyLabel: rec.familyLabel,
        modelIds: [],
        modelNames: []
      }
      buckets.set(key, bucket)
    }
    bucket.modelIds.push(model.id)
    bucket.modelNames.push(model.modelName)
  }

  return Array.from(buckets.values())
}
