export const WORKBUDDY_REWRITE_CHANNEL_HEADER = 'X-AITool-Rewrite-Channel'
export const WORKBUDDY_FORCE_STREAM_HEADER = 'X-AITool-Force-Stream'

export const VALID_WORKBUDDY_CHANNELS = [
  'workbuddy',
  'workbuddy-ai',
  'workbuddy-global',
  'workbuddy-cn'
] as const

export const WORKBUDDY_GLOBAL_CHANNELS = [
  'workbuddy-ai',
  'workbuddy-global'
] as const

export const WORKBUDDY_PRESET_KEYS = ['WorkBuddy', 'WorkBuddyGlobal'] as const

export type WorkBuddyGuardIssueCode =
  | 'profile_disabled'
  | 'invalid_json'
  | 'duplicate_header_key'
  | 'missing_rewrite_channel'
  | 'empty_rewrite_channel'
  | 'invalid_rewrite_channel'
  | 'channel_variant_mismatch'
  | 'missing_force_stream'
  | 'disabled_force_stream'
  | 'emulation_switched_away'
  | 'emulation_cleared_to_none'

export interface WorkBuddyGuardIssue {
  code: WorkBuddyGuardIssueCode
  severity: 'warning' | 'error'
  title: string
  message: string
}

export interface WorkBuddyGuardResult {
  hasWarnings: boolean
  hasErrors: boolean
  isWorkBuddyContext: boolean
  detectedChannel: string | null
  hasValidChannel: boolean
  hasForceStreamTrue: boolean
  issues: WorkBuddyGuardIssue[]
}

export type ParsedHeadersJsonResult =
  | {
      ok: true
      empty: true
      headers: Record<string, unknown>
    }
  | {
      ok: true
      empty: false
      headers: Record<string, unknown>
    }
  | {
      ok: false
      error: string
    }

export function normalizeEmulationKey(raw?: string | null): string {
  return (raw ?? '').trim().replace(/[-_]/g, '').toLowerCase()
}

export function isWorkBuddyPresetKey(key?: string | null): boolean {
  const normalized = normalizeEmulationKey(key)
  return normalized === 'workbuddy' || normalized === 'workbuddyglobal' || normalized === 'workbuddyai'
}

export function isWorkBuddyGlobalPresetKey(key?: string | null): boolean {
  const normalized = normalizeEmulationKey(key)
  return normalized === 'workbuddyglobal' || normalized === 'workbuddyai'
}

export function isValidWorkBuddyChannel(value?: string | null): boolean {
  if (typeof value !== 'string') return false
  const normalized = value.trim().toLowerCase()
  return (VALID_WORKBUDDY_CHANNELS as readonly string[]).includes(normalized)
}

export function parseHeadersJsonObject(raw?: string | null): ParsedHeadersJsonResult {
  const trimmed = (raw ?? '').trim()
  if (!trimmed) {
    return {
      ok: true,
      empty: true,
      headers: {}
    }
  }

  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch {
    return {
      ok: false,
      error: '请求头必须为合法的 JSON 对象'
    }
  }

  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
    return {
      ok: false,
      error: '请求头必须为合法的 JSON 对象'
    }
  }

  return {
    ok: true,
    empty: false,
    headers: parsed as Record<string, unknown>
  }
}

export function findHeaderEntriesCaseInsensitive(
  headers: Record<string, unknown>,
  targetName: string
): Array<{ key: string; value: unknown }> {
  const lowerTarget = targetName.toLowerCase()
  const matches: Array<{ key: string; value: unknown }> = []
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === lowerTarget) {
      matches.push({ key, value })
    }
  }
  return matches
}

export function isWorkBuddyRelatedHeaders(headers: Record<string, unknown>): boolean {
  if (findHeaderEntriesCaseInsensitive(headers, WORKBUDDY_REWRITE_CHANNEL_HEADER).length > 0) {
    return true
  }

  for (const entry of findHeaderEntriesCaseInsensitive(headers, 'X-CodeBuddy-Request')) {
    if (typeof entry.value === 'string' && entry.value.trim() !== '') {
      return true
    }
    if (typeof entry.value === 'number' || typeof entry.value === 'boolean') {
      return true
    }
  }

  for (const headerName of ['X-IDE-Type', 'X-IDE-Name']) {
    for (const entry of findHeaderEntriesCaseInsensitive(headers, headerName)) {
      if (typeof entry.value === 'string' && /workbuddy/i.test(entry.value)) {
        return true
      }
    }
  }

  for (const entry of findHeaderEntriesCaseInsensitive(headers, 'User-Agent')) {
    if (typeof entry.value === 'string' && /workbuddy(?:-ai)?\//i.test(entry.value)) {
      return true
    }
  }

  for (const entry of findHeaderEntriesCaseInsensitive(headers, 'X-Domain')) {
    if (
      typeof entry.value === 'string' &&
      /(?:workbuddy\.ai|codebuddy\.cn|copilot\.tencent\.com)/i.test(entry.value)
    ) {
      return true
    }
  }

  return false
}

export function isWorkBuddyAssociatedContext(input: {
  siteName?: string | null
  modelName?: string | null
  initialClientEmulation?: string | null
  clientEmulation?: string | null
  extraHeadersJson?: string | null
}): boolean {
  if (isWorkBuddyPresetKey(input.initialClientEmulation) || isWorkBuddyPresetKey(input.clientEmulation)) {
    return true
  }
  if (/workbuddy|codebuddy/i.test(input.siteName ?? '')) {
    return true
  }
  if (/workbuddy|codebuddy/i.test(input.modelName ?? '')) {
    return true
  }
  const parsed = parseHeadersJsonObject(input.extraHeadersJson)
  if (parsed.ok && !parsed.empty && isWorkBuddyRelatedHeaders(parsed.headers)) {
    return true
  }
  return false
}

function makeGuardResult(
  isWorkBuddyContext: boolean,
  detectedChannel: string | null,
  hasValidChannel: boolean,
  hasForceStreamTrue: boolean,
  issues: WorkBuddyGuardIssue[]
): WorkBuddyGuardResult {
  return {
    hasWarnings: issues.length > 0,
    hasErrors: issues.some((issue) => issue.severity === 'error'),
    isWorkBuddyContext,
    detectedChannel,
    hasValidChannel,
    hasForceStreamTrue,
    issues
  }
}

export function validateHeaderProfileForWorkBuddy(input: {
  key?: string | null
  isBuiltIn?: boolean
  isEnabled: boolean
  headersJson?: string | null
}): WorkBuddyGuardResult {
  const isPreset = isWorkBuddyPresetKey(input.key)
  const isGlobalPreset = isWorkBuddyGlobalPresetKey(input.key)
  const parsed = parseHeadersJsonObject(input.headersJson)
  const issues: WorkBuddyGuardIssue[] = []

  if (isPreset && !input.isEnabled) {
    issues.push({
      code: 'profile_disabled',
      severity: 'warning',
      title: 'WorkBuddy 预设方案被禁用',
      message: `禁用 ${input.key} 后，已绑定该预设的 WorkBuddy CN / AI 站点与模型映射将无法自动注入 X-AITool-Rewrite-Channel，可能导致工具协议重写失效。`
    })
  }

  if (!parsed.ok) {
    if (isPreset) {
      issues.push({
        code: 'invalid_json',
        severity: 'error',
        title: 'WorkBuddy 请求头 JSON 无效',
        message: `${parsed.error}，网关将无法解析 X-AITool-Rewrite-Channel 与 X-AITool-Force-Stream。`
      })
    }
    return makeGuardResult(isPreset, null, false, false, issues)
  }

  const headers = parsed.headers
  const relatedHeaders = isWorkBuddyRelatedHeaders(headers)
  const channelEntries = findHeaderEntriesCaseInsensitive(headers, WORKBUDDY_REWRITE_CHANNEL_HEADER)
  const forceStreamEntries = findHeaderEntriesCaseInsensitive(headers, WORKBUDDY_FORCE_STREAM_HEADER)

  const isContext = isPreset || relatedHeaders

  if (!isContext) {
    return makeGuardResult(false, null, false, false, issues)
  }

  let detectedChannel: string | null = null
  let hasValidChannel = false

  if (channelEntries.length > 1) {
    issues.push({
      code: 'duplicate_header_key',
      severity: 'warning',
      title: '存在重复的大小写变体请求头',
      message: `检测到 ${channelEntries.length} 个不同大小写的 ${WORKBUDDY_REWRITE_CHANNEL_HEADER} 键，网关合并时覆盖顺序不确定，请只保留唯一键名。`
    })
  }

  if (channelEntries.length === 0) {
    if (isPreset || relatedHeaders) {
      issues.push({
        code: 'missing_rewrite_channel',
        severity: 'warning',
        title: `缺少 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}`,
        message: `WorkBuddy 工具协议适配强依赖 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}（合法值：${VALID_WORKBUDDY_CHANNELS.join(', ')}）。缺少该请求头可能导致仅靠站点特征兜底或工具调用异常。`
      })
    }
  } else {
    const primary = channelEntries[channelEntries.length - 1]
    const rawVal = typeof primary.value === 'string' ? primary.value.trim() : ''
    if (typeof primary.value !== 'string' || rawVal === '') {
      issues.push({
        code: 'empty_rewrite_channel',
        severity: 'warning',
        title: `${WORKBUDDY_REWRITE_CHANNEL_HEADER} 为空`,
        message: `${WORKBUDDY_REWRITE_CHANNEL_HEADER} 的值不能为空，必须设为 ${VALID_WORKBUDDY_CHANNELS.join(' / ')} 之一。`
      })
    } else if (!isValidWorkBuddyChannel(rawVal)) {
      detectedChannel = rawVal
      issues.push({
        code: 'invalid_rewrite_channel',
        severity: 'warning',
        title: `${WORKBUDDY_REWRITE_CHANNEL_HEADER} 取值无效`,
        message: `当前值 "${rawVal}" 不被 WorkBuddy 渠道适配器识别，合法值仅限：${VALID_WORKBUDDY_CHANNELS.join(', ')}。`
      })
    } else {
      detectedChannel = rawVal.toLowerCase()
      hasValidChannel = true

      if (isPreset) {
        const isGlobalChannel = (WORKBUDDY_GLOBAL_CHANNELS as readonly string[]).includes(detectedChannel)
        if (isGlobalPreset && !isGlobalChannel) {
          issues.push({
            code: 'channel_variant_mismatch',
            severity: 'warning',
            title: 'WorkBuddy 国际版渠道值不匹配',
            message: `${input.key} 为国际版预设，建议将 ${WORKBUDDY_REWRITE_CHANNEL_HEADER} 设为 workbuddy-ai 或 workbuddy-global（当前为 "${detectedChannel}"），否则国际版 growthEvent 注入不会生效。`
          })
        } else if (!isGlobalPreset && isGlobalChannel) {
          issues.push({
            code: 'channel_variant_mismatch',
            severity: 'warning',
            title: 'WorkBuddy 国内版渠道值不匹配',
            message: `${input.key} 为国内版预设，建议将 ${WORKBUDDY_REWRITE_CHANNEL_HEADER} 设为 workbuddy 或 workbuddy-cn（当前为 "${detectedChannel}"）。`
          })
        }
      }
    }
  }

  let hasForceStreamTrue = false
  if (forceStreamEntries.length > 1) {
    issues.push({
      code: 'duplicate_header_key',
      severity: 'warning',
      title: '存在重复的大小写变体请求头',
      message: `检测到 ${forceStreamEntries.length} 个不同大小写的 ${WORKBUDDY_FORCE_STREAM_HEADER} 键，请只保留唯一键名。`
    })
  }

  if (forceStreamEntries.length === 0) {
    issues.push({
      code: 'missing_force_stream',
      severity: 'warning',
      title: `缺少 ${WORKBUDDY_FORCE_STREAM_HEADER}`,
      message: `WorkBuddy 预设建议保留 "${WORKBUDDY_FORCE_STREAM_HEADER}": "true"，以确保上游强制走流式协议解析。`
    })
  } else {
    const primaryForce = forceStreamEntries[forceStreamEntries.length - 1]
    const normalizedForce = typeof primaryForce.value === 'string' ? primaryForce.value.trim().toLowerCase() : ''
    if (normalizedForce === 'true' || normalizedForce === '1') {
      hasForceStreamTrue = true
    } else {
      issues.push({
        code: 'disabled_force_stream',
        severity: 'warning',
        title: `${WORKBUDDY_FORCE_STREAM_HEADER} 未启用`,
        message: `${WORKBUDDY_FORCE_STREAM_HEADER} 当前不是 "true" 或 "1"，可能影响 WorkBuddy 流式响应兼容处理。`
      })
    }
  }

  return makeGuardResult(isContext, detectedChannel, hasValidChannel, hasForceStreamTrue, issues)
}

export function validateModelOrMappingForWorkBuddy(input: {
  scope: 'model' | 'mapping'
  clientEmulation?: string | null
  initialClientEmulation?: string | null
  modelClientEmulation?: string | null
  extraHeadersJson?: string | null
  siteName?: string | null
  modelName?: string | null
}): WorkBuddyGuardResult {
  const issues: WorkBuddyGuardIssue[] = []
  const parsed = parseHeadersJsonObject(input.extraHeadersJson)

  let detectedChannel: string | null = null
  let hasValidChannel = false
  let hasForceStreamTrue = false
  let headersRelated = false

  if (!parsed.ok) {
    const basicContext =
      isWorkBuddyPresetKey(input.clientEmulation) ||
      isWorkBuddyPresetKey(input.initialClientEmulation) ||
      /workbuddy|codebuddy/i.test(input.siteName ?? '') ||
      /workbuddy|codebuddy/i.test(input.modelName ?? '')

    if ((input.extraHeadersJson ?? '').trim() !== '') {
      issues.push({
        code: 'invalid_json',
        severity: 'error',
        title: '扩展请求头 JSON 格式无效',
        message: parsed.error
      })
    }
    return makeGuardResult(basicContext, null, false, false, issues)
  }

  const headers = parsed.headers
  headersRelated = isWorkBuddyRelatedHeaders(headers)

  const channelEntries = findHeaderEntriesCaseInsensitive(headers, WORKBUDDY_REWRITE_CHANNEL_HEADER)
  if (channelEntries.length > 1) {
    issues.push({
      code: 'duplicate_header_key',
      severity: 'warning',
      title: '扩展请求头包含重复键名',
      message: `检测到 ${channelEntries.length} 个不同大小写的 ${WORKBUDDY_REWRITE_CHANNEL_HEADER} 键，请只保留唯一键名。`
    })
  }

  if (channelEntries.length > 0) {
    const primary = channelEntries[channelEntries.length - 1]
    const rawVal = typeof primary.value === 'string' ? primary.value.trim() : ''
    if (typeof primary.value !== 'string' || rawVal === '') {
      issues.push({
        code: 'empty_rewrite_channel',
        severity: 'warning',
        title: `${WORKBUDDY_REWRITE_CHANNEL_HEADER} 值为空`,
        message: `扩展请求头中设置了空的 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}，会覆盖并抹除下层预设的 WorkBuddy 通道标识；请填写 ${VALID_WORKBUDDY_CHANNELS.join(' / ')} 或删除该键。`
      })
    } else if (!isValidWorkBuddyChannel(rawVal)) {
      detectedChannel = rawVal
      issues.push({
        code: 'invalid_rewrite_channel',
        severity: 'warning',
        title: `${WORKBUDDY_REWRITE_CHANNEL_HEADER} 取值无效`,
        message: `扩展请求头中的 "${rawVal}" 不是合法的 WorkBuddy 通道值，合法值为：${VALID_WORKBUDDY_CHANNELS.join(', ')}。`
      })
    } else {
      detectedChannel = rawVal.toLowerCase()
      hasValidChannel = true
    }
  }

  const contextWithoutHeaders =
    isWorkBuddyPresetKey(input.clientEmulation) ||
    isWorkBuddyPresetKey(input.initialClientEmulation) ||
    /workbuddy|codebuddy/i.test(input.siteName ?? '') ||
    /workbuddy|codebuddy/i.test(input.modelName ?? '')

  const isContext = contextWithoutHeaders || headersRelated

  const forceStreamEntries = findHeaderEntriesCaseInsensitive(headers, WORKBUDDY_FORCE_STREAM_HEADER)
  if (forceStreamEntries.length > 1) {
    issues.push({
      code: 'duplicate_header_key',
      severity: 'warning',
      title: '扩展请求头包含重复键名',
      message: `检测到 ${forceStreamEntries.length} 个不同大小写的 ${WORKBUDDY_FORCE_STREAM_HEADER} 键，请只保留唯一键名。`
    })
  }

  if (forceStreamEntries.length > 0) {
    const primaryForce = forceStreamEntries[forceStreamEntries.length - 1]
    const normalizedForce = typeof primaryForce.value === 'string' ? primaryForce.value.trim().toLowerCase() : ''
    if (normalizedForce === 'true' || normalizedForce === '1') {
      hasForceStreamTrue = true
    } else if (isContext) {
      issues.push({
        code: 'disabled_force_stream',
        severity: 'warning',
        title: `${WORKBUDDY_FORCE_STREAM_HEADER} 未启用`,
        message: `在 WorkBuddy 上下文中将 ${WORKBUDDY_FORCE_STREAM_HEADER} 设为非 "true"/"1" 值，可能导致上游流式处理异常。`
      })
    }
  }

  // 检测从 WorkBuddy 方案切换走或清空为 None
  const wasWorkBuddy =
    input.scope === 'mapping'
      ? isWorkBuddyPresetKey(input.initialClientEmulation) || /workbuddy|codebuddy/i.test(input.siteName ?? '')
      : isWorkBuddyPresetKey(input.initialClientEmulation) || /workbuddy|codebuddy/i.test(input.modelName ?? '')

  if (wasWorkBuddy && !isWorkBuddyPresetKey(input.clientEmulation) && !hasValidChannel) {
    const target = (input.clientEmulation ?? 'None').trim()
    if (target !== '' && target.toLowerCase() !== 'none') {
      issues.push({
        code: 'emulation_switched_away',
        severity: 'warning',
        title: '正在将 WorkBuddy 关联配置切换为其他请求头方案',
        message: `当前目标方案为 "${target}"，将覆盖客户端指纹头并丢失 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}。若需继续使用 WorkBuddy 工具适配，请保留 WorkBuddy / WorkBuddyGlobal 或在扩展请求头中显式配置 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}。`
      })
    } else if (isWorkBuddyPresetKey(input.initialClientEmulation)) {
      issues.push({
        code: 'emulation_cleared_to_none',
        severity: 'warning',
        title: '已清除 WorkBuddy 请求头预设',
        message: `已将请求头方案从 "${input.initialClientEmulation}" 改为 None，当前层级将不再注入 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}（若下层或模型层未配置 WorkBuddy 预设，将仅依赖后端特征识别兜底）。`
      })
    } else if (
      input.scope === 'mapping' &&
      /workbuddy|codebuddy/i.test(input.siteName ?? '') &&
      !isWorkBuddyPresetKey(input.modelClientEmulation)
    ) {
      issues.push({
        code: 'emulation_cleared_to_none',
        severity: 'warning',
        title: 'WorkBuddy 站点映射未指定 WorkBuddy 预设',
        message: `站点「${input.siteName}」疑似 WorkBuddy 渠道，但当前映射与模型默认均未选择 WorkBuddy / WorkBuddyGlobal，也未在扩展请求头中指定 ${WORKBUDDY_REWRITE_CHANNEL_HEADER}。`
      })
    }
  }

  return makeGuardResult(isContext, detectedChannel, hasValidChannel, hasForceStreamTrue, issues)
}
