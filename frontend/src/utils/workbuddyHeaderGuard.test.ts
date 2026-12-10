import { describe, expect, it } from 'vitest'
import {
  WORKBUDDY_FORCE_STREAM_HEADER,
  WORKBUDDY_REWRITE_CHANNEL_HEADER,
  isValidWorkBuddyChannel,
  isWorkBuddyAssociatedContext,
  isWorkBuddyPresetKey,
  validateHeaderProfileForWorkBuddy,
  validateModelOrMappingForWorkBuddy
} from './workbuddyHeaderGuard'

describe('workbuddyHeaderGuard', () => {
  describe('基础判断函数', () => {
    it('大小写不敏感识别 4 个合法 WorkBuddy 通道值', () => {
      expect(isValidWorkBuddyChannel('workbuddy')).toBe(true)
      expect(isValidWorkBuddyChannel('WorkBuddy')).toBe(true)
      expect(isValidWorkBuddyChannel(' workbuddy-ai ')).toBe(true)
      expect(isValidWorkBuddyChannel('WORKBUDDY-GLOBAL')).toBe(true)
      expect(isValidWorkBuddyChannel('workbuddy-cn')).toBe(true)

      expect(isValidWorkBuddyChannel('')).toBe(false)
      expect(isValidWorkBuddyChannel(null)).toBe(false)
      expect(isValidWorkBuddyChannel(undefined)).toBe(false)
      expect(isValidWorkBuddyChannel('claude')).toBe(false)
      expect(isValidWorkBuddyChannel('workbuddy-test')).toBe(false)
    })

    it('归一化匹配 WorkBuddy 与 WorkBuddyGlobal 预设键名', () => {
      expect(isWorkBuddyPresetKey('WorkBuddy')).toBe(true)
      expect(isWorkBuddyPresetKey('workbuddy-global')).toBe(true)
      expect(isWorkBuddyPresetKey('WorkBuddyAI')).toBe(true)
      expect(isWorkBuddyPresetKey('ClaudeCode')).toBe(false)
    })

    it('基于站点名、模型名、预设及扩展头识别 WorkBuddy 上下文', () => {
      expect(isWorkBuddyAssociatedContext({ siteName: 'WorkBuddy AI（国际版） 账号' })).toBe(true)
      expect(isWorkBuddyAssociatedContext({ siteName: 'CodeBuddy CN' })).toBe(true)
      expect(isWorkBuddyAssociatedContext({ modelName: 'hunyuan-workbuddy' })).toBe(true)
      expect(
        isWorkBuddyAssociatedContext({
          extraHeadersJson: JSON.stringify({ 'x-codebuddy-request': '1' })
        })
      ).toBe(true)
      expect(isWorkBuddyAssociatedContext({ siteName: 'OpenAI Official', clientEmulation: 'CodexCli' })).toBe(false)
    })
  })

  describe('validateHeaderProfileForWorkBuddy', () => {
    it('合法的 WorkBuddy 与 WorkBuddyGlobal 默认配置不产生警告', () => {
      const cnResult = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isBuiltIn: true,
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true',
          'User-Agent': 'WorkBuddy/5.9.3'
        })
      })
      expect(cnResult.hasWarnings).toBe(false)
      expect(cnResult.hasValidChannel).toBe(true)
      expect(cnResult.hasForceStreamTrue).toBe(true)
      expect(cnResult.issues).toEqual([])

      const globalResult = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddyGlobal',
        isBuiltIn: true,
        isEnabled: true,
        headersJson: JSON.stringify({
          'x-aitool-rewrite-channel': 'WORKBUDDY-AI',
          'x-aitool-force-stream': 'TRUE'
        })
      })
      expect(globalResult.hasWarnings).toBe(false)
      expect(globalResult.detectedChannel).toBe('workbuddy-ai')

      const numericForceStreamResult = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isBuiltIn: true,
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy',
          [WORKBUDDY_FORCE_STREAM_HEADER]: '1'
        })
      })
      expect(numericForceStreamResult.hasWarnings).toBe(false)
      expect(numericForceStreamResult.hasForceStreamTrue).toBe(true)
    })

    it('禁用 WorkBuddy 或 WorkBuddyGlobal 时报 profile_disabled', () => {
      const res = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isBuiltIn: true,
        isEnabled: false,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(res.hasWarnings).toBe(true)
      expect(res.issues.some((i) => i.code === 'profile_disabled')).toBe(true)
    })

    it('检测缺失、空值与非法 X-AITool-Rewrite-Channel', () => {
      const missing = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({ [WORKBUDDY_FORCE_STREAM_HEADER]: 'true' })
      })
      expect(missing.issues.some((i) => i.code === 'missing_rewrite_channel')).toBe(true)

      const empty = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: '   ',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(empty.issues.some((i) => i.code === 'empty_rewrite_channel')).toBe(true)

      const invalid = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'unknown-channel',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(invalid.issues.some((i) => i.code === 'invalid_rewrite_channel')).toBe(true)
    })

    it('检测 WorkBuddy 与 WorkBuddyGlobal 渠道变体混用', () => {
      const globalWithCn = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddyGlobal',
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(globalWithCn.issues.some((i) => i.code === 'channel_variant_mismatch')).toBe(true)

      const cnWithGlobal = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy-global',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'true'
        })
      })
      expect(cnWithGlobal.issues.some((i) => i.code === 'channel_variant_mismatch')).toBe(true)
    })

    it('检测缺失或非 true 的 X-AITool-Force-Stream 及重复大小写键与非法 JSON', () => {
      const missingStream = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({ [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy' })
      })
      expect(missingStream.issues.some((i) => i.code === 'missing_force_stream')).toBe(true)

      const disabledStream = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: JSON.stringify({
          [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy',
          [WORKBUDDY_FORCE_STREAM_HEADER]: 'false'
        })
      })
      expect(disabledStream.issues.some((i) => i.code === 'disabled_force_stream')).toBe(true)

      const dupKeys = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson:
          '{"X-AITool-Rewrite-Channel":"workbuddy","x-aitool-rewrite-channel":"bad","X-AITool-Force-Stream":"true"}'
      })
      expect(dupKeys.issues.some((i) => i.code === 'duplicate_header_key')).toBe(true)

      const badJson = validateHeaderProfileForWorkBuddy({
        key: 'WorkBuddy',
        isEnabled: true,
        headersJson: '[]'
      })
      expect(badJson.issues.some((i) => i.code === 'invalid_json')).toBe(true)
    })

    it('非 WorkBuddy 方案正常无告警，但显式填入非法 X-AITool-Rewrite-Channel 时仍触发告警', () => {
      const normal = validateHeaderProfileForWorkBuddy({
        key: 'ClaudeCode',
        isEnabled: true,
        headersJson: JSON.stringify({ 'User-Agent': 'claude-cli/2.1.0' })
      })
      expect(normal.hasWarnings).toBe(false)

      const badExplicit = validateHeaderProfileForWorkBuddy({
        key: 'MyCustom',
        isBuiltIn: false,
        isEnabled: true,
        headersJson: JSON.stringify({ [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'invalid-wb' })
      })
      expect(badExplicit.hasWarnings).toBe(true)
      expect(badExplicit.issues.some((i) => i.code === 'invalid_rewrite_channel')).toBe(true)
    })
  })

  describe('validateModelOrMappingForWorkBuddy', () => {
    it('校验 extraHeadersJson 中的 X-AITool-Rewrite-Channel 空值与非法值', () => {
      const emptyChannel = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        clientEmulation: 'WorkBuddy',
        extraHeadersJson: JSON.stringify({ [WORKBUDDY_REWRITE_CHANNEL_HEADER]: '' })
      })
      expect(emptyChannel.issues.some((i) => i.code === 'empty_rewrite_channel')).toBe(true)

      const invalidChannel = validateModelOrMappingForWorkBuddy({
        scope: 'model',
        clientEmulation: 'None',
        extraHeadersJson: JSON.stringify({ [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'bad-channel' })
      })
      expect(invalidChannel.issues.some((i) => i.code === 'invalid_rewrite_channel')).toBe(true)

      const validCaseInsensitive = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        clientEmulation: 'None',
        initialClientEmulation: 'WorkBuddy',
        extraHeadersJson: JSON.stringify({ 'x-aitool-rewrite-channel': 'workbuddy-cn' })
      })
      expect(validCaseInsensitive.hasWarnings).toBe(false)
    })

    it('将 WorkBuddy 映射或关联站点切换为其他方案或 None 时给出防呆警告，保留合法通道头时不误报', () => {
      const switchedAway = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        siteName: 'WorkBuddy AI（国际版） 账号',
        initialClientEmulation: 'WorkBuddyGlobal',
        clientEmulation: 'ClaudeCode',
        extraHeadersJson: ''
      })
      expect(switchedAway.issues.some((i) => i.code === 'emulation_switched_away')).toBe(true)

      const clearedToNone = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        siteName: 'WorkBuddy 账号',
        initialClientEmulation: 'WorkBuddy',
        clientEmulation: 'None',
        extraHeadersJson: ''
      })
      expect(clearedToNone.issues.some((i) => i.code === 'emulation_cleared_to_none')).toBe(true)

      const retainedChannelHeader = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        siteName: 'WorkBuddy 账号',
        initialClientEmulation: 'WorkBuddy',
        clientEmulation: 'ClaudeCode',
        extraHeadersJson: JSON.stringify({ [WORKBUDDY_REWRITE_CHANNEL_HEADER]: 'workbuddy' })
      })
      expect(retainedChannelHeader.hasWarnings).toBe(false)
    })

    it('WorkBuddy 上下文中禁用 X-AITool-Force-Stream 时触发警告，设为 "1" 时合法放行', () => {
      const disabledForce = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        clientEmulation: 'WorkBuddy',
        extraHeadersJson: JSON.stringify({ [WORKBUDDY_FORCE_STREAM_HEADER]: 'false' })
      })
      expect(disabledForce.issues.some((i) => i.code === 'disabled_force_stream')).toBe(true)

      const enabledByOne = validateModelOrMappingForWorkBuddy({
        scope: 'mapping',
        clientEmulation: 'WorkBuddy',
        extraHeadersJson: JSON.stringify({ [WORKBUDDY_FORCE_STREAM_HEADER]: '1' })
      })
      expect(enabledByOne.hasWarnings).toBe(false)
      expect(enabledByOne.hasForceStreamTrue).toBe(true)
    })
  })
})
