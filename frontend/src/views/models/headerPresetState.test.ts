import { describe, expect, it } from 'vitest'
import type { HeaderProfile } from '@/api/headerProfiles'
import {
  BUILTIN_HEADER_PRESET_FALLBACKS,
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
} from './headerPresetState'

function makeProfile(overrides: Partial<HeaderProfile>): HeaderProfile {
  return {
    id: overrides.id ?? 'id-1',
    key: overrides.key ?? 'CustomKey',
    name: overrides.name ?? 'Custom Name',
    description: overrides.description ?? null,
    headersJson: overrides.headersJson ?? '{}',
    isBuiltIn: overrides.isBuiltIn ?? true,
    isEnabled: overrides.isEnabled ?? true,
    sortOrder: overrides.sortOrder ?? 10,
    createdAt: overrides.createdAt ?? '2026-01-01T00:00:00Z',
    updatedAt: overrides.updatedAt ?? null
  }
}

describe('headerPresetState', () => {
  it('BUILTIN_HEADER_PRESET_FALLBACKS 覆盖全部 11 个内置预设', () => {
    const keys = BUILTIN_HEADER_PRESET_FALLBACKS.map((item) => item.key)
    expect(keys).toEqual([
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
    ])
  })

  describe('buildClientEmulationOptions', () => {
    it('profiles 为空时回退为全部 11 个内置方案并保留 None', () => {
      const options = buildClientEmulationOptions([])
      expect(options[0]).toEqual({ label: '无 (None - 标准API直连)', value: 'None' })
      expect(options).toHaveLength(12)
      expect(options.some((o) => o.value === 'ClaudeCodeDesktop')).toBe(true)
      expect(options.some((o) => o.value === 'WorkBuddyGlobal')).toBe(true)
    })

    it('按 sortOrder 过滤已启用方案并保留自定义方案标记', () => {
      const profiles: HeaderProfile[] = [
        makeProfile({ key: 'MyCustom', name: '我的自定义客户端', isBuiltIn: false, isEnabled: true, sortOrder: 2 }),
        makeProfile({ key: 'DisabledCustom', name: '已停用自定义', isBuiltIn: false, isEnabled: false, sortOrder: 1 }),
        makeProfile({ key: 'ClaudeCode', name: 'Claude Code CLI', isBuiltIn: true, isEnabled: true, sortOrder: 1 })
      ]
      const options = buildClientEmulationOptions(profiles)
      expect(options.map((o) => o.value)).toEqual(['None', 'ClaudeCode', 'MyCustom'])
      expect(options[1].label).toContain('[系统]')
      expect(options[2].label).toContain('[自定义]')
      expect(options[2].isCustom).toBe(true)
    })

    it('当 currentValue 对应方案已停用或未收录时保留现值选项', () => {
      const profiles: HeaderProfile[] = [
        makeProfile({ key: 'ClaudeCode', name: 'Claude Code CLI', isBuiltIn: true, isEnabled: false, sortOrder: 1 }),
        makeProfile({ key: 'OpenCode', name: 'OpenCode CLI', isBuiltIn: true, isEnabled: true, sortOrder: 2 })
      ]
      const options = buildClientEmulationOptions(profiles, 'ClaudeCode')
      expect(options.some((o) => o.value === 'ClaudeCode' && o.label.includes('保留现值'))).toBe(true)

      const customDeleted = buildClientEmulationOptions(profiles, 'LegacyCustomHeader')
      expect(customDeleted.some((o) => o.value === 'LegacyCustomHeader' && o.label.includes('保留现值'))).toBe(true)
    })

    it('当 currentValue 与已启用方案存在大小写差异时保留精确值选项，不丢失 NSelect 选中态', () => {
      const profiles: HeaderProfile[] = [
        makeProfile({ key: 'WorkBuddy', name: 'WorkBuddy 官方客户端', isBuiltIn: true, isEnabled: true, sortOrder: 1 })
      ]
      const options = buildClientEmulationOptions(profiles, 'workbuddy')
      expect(options.some((o) => o.value === 'WorkBuddy')).toBe(true)
      expect(options.some((o) => o.value === 'workbuddy')).toBe(true)
      expect(options.find((o) => o.value === 'workbuddy')?.label).not.toContain('已停用')

      const lowercaseNone = buildClientEmulationOptions(profiles, 'none')
      expect(lowercaseNone.some((o) => o.value === 'none')).toBe(false)
    })
  })

  describe('recommendHeaderPresetForModel', () => {
    it('按 AI 模型名称精准匹配 Claude / OpenAI / Gemini / Kimi / GLM / WorkBuddy / DeepSeek', () => {
      expect(recommendHeaderPresetForModel({ modelName: 'claude-sonnet-4-5' }).recommendedKey).toBe('ClaudeCode')
      expect(recommendHeaderPresetForModel({ modelName: 'gpt-5-codex' }).recommendedKey).toBe('CodexCli')
      expect(recommendHeaderPresetForModel({ modelName: 'o3-mini' }).recommendedKey).toBe('CodexCli')
      expect(recommendHeaderPresetForModel({ modelName: 'gemini-2.5-pro' }).recommendedKey).toBe('Antigravity')
      expect(recommendHeaderPresetForModel({ modelName: 'kimi-k2-0711-preview' }).recommendedKey).toBe('Kimi')
      expect(recommendHeaderPresetForModel({ modelName: 'glm-4.5-air' }).recommendedKey).toBe('ZCode')
      expect(recommendHeaderPresetForModel({ modelName: 'workbuddy-cn-pro' }).recommendedKey).toBe('WorkBuddy')
      expect(recommendHeaderPresetForModel({ modelName: 'workbuddy-ai-global' }).recommendedKey).toBe('WorkBuddyGlobal')
      expect(recommendHeaderPresetForModel({ modelName: 'deepseek-r1' }).recommendedKey).toBe('OpenCode')
      expect(recommendHeaderPresetForModel({ modelName: 'qwen3-coder-plus' }).recommendedKey).toBe('OpenCode')
    })

    it('模型名未命中时按 vendorName 兜底匹配', () => {
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-1', vendorName: 'Anthropic' }).recommendedKey).toBe('ClaudeCode')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-2', vendorName: 'OpenAI' }).recommendedKey).toBe('CodexCli')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-3', vendorName: 'Google' }).recommendedKey).toBe('Antigravity')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-4', vendorName: '月之暗面' }).recommendedKey).toBe('Kimi')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-5', vendorName: '智谱' }).recommendedKey).toBe('ZCode')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-6', vendorName: '腾讯混元' }).recommendedKey).toBe('WorkBuddy')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-7', vendorName: 'Zhipu AI' }).recommendedKey).toBe('ZCode')
      expect(recommendHeaderPresetForModel({ modelName: 'custom-model-8', vendorName: 'Moonshot AI' }).recommendedKey).toBe('Kimi')
    })

    it('支持带网关/厂商前缀或非空格分隔的模型 ID', () => {
      expect(recommendHeaderPresetForModel({ modelName: 'models/gemini-2.5-pro' }).recommendedKey).toBe('Antigravity')
      expect(recommendHeaderPresetForModel({ modelName: 'openai/gpt-5-codex' }).recommendedKey).toBe('CodexCli')
      expect(recommendHeaderPresetForModel({ modelName: 'zhipu/glm-4.7' }).recommendedKey).toBe('ZCode')
      expect(recommendHeaderPresetForModel({ modelName: 'moonshot/kimi-k2' }).recommendedKey).toBe('Kimi')
      expect(recommendHeaderPresetForModel({ modelName: 'bedrock-claude3' }).recommendedKey).toBe('ClaudeCode')
      expect(recommendHeaderPresetForModel({ modelName: 'workbuddy/claude-sonnet-4' }).recommendedKey).toBe('WorkBuddy')
      expect(recommendHeaderPresetForModel({ modelName: 'workbuddy-ai/claude-sonnet-4' }).recommendedKey).toBe(
        'WorkBuddyGlobal'
      )
      expect(recommendHeaderPresetForModel({ modelName: 'codebuddy/gpt-5' }).recommendedKey).toBe('WorkBuddy')
    })

    it('首选方案被禁用时沿候选链降级，全部内置禁用时可回退至已启用自定义方案或 None', () => {
      const profiles: HeaderProfile[] = [
        makeProfile({ key: 'ClaudeCode', name: 'Claude Code', isEnabled: false, sortOrder: 1 }),
        makeProfile({ key: 'ClaudeCodeDesktop', name: 'Claude Desktop', isEnabled: true, sortOrder: 2 })
      ]
      const rec = recommendHeaderPresetForModel({ modelName: 'claude-3-7-sonnet', profiles })
      expect(rec.recommendedKey).toBe('ClaudeCodeDesktop')
      expect(rec.preferredKey).toBe('ClaudeCode')
      expect(rec.fallbackUsed).toBe(true)
      expect(rec.reason).toContain('未启用')

      const customOnly: HeaderProfile[] = [
        makeProfile({ key: 'ClaudeCode', isEnabled: false, isBuiltIn: true }),
        makeProfile({ key: 'MyCustomClient', name: '自定义方案', isEnabled: true, isBuiltIn: false, sortOrder: 5 })
      ]
      const recCustom = recommendHeaderPresetForModel({ modelName: 'claude-3-5-sonnet', profiles: customOnly })
      expect(recCustom.recommendedKey).toBe('MyCustomClient')
      expect(recCustom.fallbackUsed).toBe(true)

      const allDisabled: HeaderProfile[] = [
        makeProfile({ key: 'ClaudeCode', isEnabled: false, isBuiltIn: true }),
        makeProfile({ key: 'OpenCode', isEnabled: false, isBuiltIn: true })
      ]
      const recNone = recommendHeaderPresetForModel({ modelName: 'claude-3-5-sonnet', profiles: allDisabled })
      expect(recNone.recommendedKey).toBe('None')
      expect(recNone.fallbackUsed).toBe(true)
    })
  })

  describe('buildQuickPickPresets & getPresetDisplayName', () => {
    it('过滤已禁用方案并追加已启用的自定义方案', () => {
      const profiles: HeaderProfile[] = [
        makeProfile({ key: 'ClaudeCode', name: 'Claude Code 官方命令行', isBuiltIn: true, isEnabled: true, sortOrder: 1 }),
        makeProfile({ key: 'Kimi', name: 'Kimi CLI', isBuiltIn: true, isEnabled: false, sortOrder: 2 }),
        makeProfile({ key: 'CorpProxy', name: '企业专属仿真', isBuiltIn: false, isEnabled: true, sortOrder: 99 })
      ]
      const picks = buildQuickPickPresets(profiles)
      expect(picks.map((p) => p.key)).toEqual(['ClaudeCode', 'CorpProxy'])
      expect(picks[1].isBuiltIn).toBe(false)
      expect(getPresetDisplayName('CorpProxy', profiles)).toBe('企业专属仿真')
      expect(getPresetDisplayName('None', profiles)).toBe('未配置')
      expect(getPresetDisplayName('WorkBuddyGlobal', [])).toBe('WorkBuddy AI 国际版')
    })
  })

  describe('validateAndFormatExtraHeadersJson & 键名统计', () => {
    it('允许空字符串并返回空对象', () => {
      expect(validateAndFormatExtraHeadersJson('   ')).toEqual({
        valid: true,
        normalizedJson: '',
        headers: {}
      })
    })

    it('合法 JSON 对象返回格式化字符串及键列表', () => {
      const res = validateAndFormatExtraHeadersJson('{"X-Custom":"1","User-Agent":"MyApp/1.0"}')
      expect(res.valid).toBe(true)
      if (res.valid) {
        expect(res.headers).toEqual({ 'X-Custom': '1', 'User-Agent': 'MyApp/1.0' })
        expect(res.normalizedJson).toContain('\n  "X-Custom": "1"')
      }
      expect(parseExtraHeadersCount('{"a":"1","b":"2"}')).toBe(2)
      expect(summarizeExtraHeadersKeys('{"a":"1","b":"2"}')).toEqual(['a', 'b'])
      expect(parseExtraHeadersCount('[]')).toBe(0)
    })

    it('拦截非法 JSON、数组、非字符串值、非法请求头名与控制字符', () => {
      expect(validateAndFormatExtraHeadersJson('{bad').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('["a"]').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('123').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"": "v"}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"Bad Header": "v"}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"Bad:Header": "v"}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"X-Num": 123}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"X-Ctrl": "abc\\ndef"}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"X-Ctrl-CR": "abc\\rdef"}').valid).toBe(false)
      expect(validateAndFormatExtraHeadersJson('{"X-Tab": "abc\\tdef"}').valid).toBe(true)
    })

    it('安全保留 "__proto__" 等键名且不触发原型污染，与 parseExtraHeadersCount 保持一致', () => {
      const raw = '{"__proto__": "evil", "X-Real": "1"}'
      const res = validateAndFormatExtraHeadersJson(raw)
      expect(res.valid).toBe(true)
      if (res.valid) {
        expect(Object.prototype.hasOwnProperty.call(res.headers, '__proto__')).toBe(true)
        expect(Object.keys(res.headers)).toEqual(['__proto__', 'X-Real'])
        expect(parseExtraHeadersCount(raw)).toBe(2)
        expect(parseExtraHeadersCount(res.normalizedJson)).toBe(2)
        expect(summarizeExtraHeadersKeys(res.normalizedJson)).toEqual(['__proto__', 'X-Real'])
        expect((Object.prototype as Record<string, unknown>).evil).toBeUndefined()
        expect(Object.getPrototypeOf(res.headers)).toBe(Object.prototype)
      }
    })
  })

  describe('groupModelsForAutoPreset & describeThreeLayerPrecedence', () => {
    it('将多模型按推荐预设分桶用于批量一键配头', () => {
      const groups = groupModelsForAutoPreset(
        [
          { id: 'm1', modelName: 'claude-sonnet-4-5', vendorName: 'Anthropic' },
          { id: 'm2', modelName: 'claude-opus-4-1', vendorName: 'Anthropic' },
          { id: 'm3', modelName: 'gpt-5', vendorName: 'OpenAI' },
          { id: 'm4', modelName: 'gemini-2.5-pro', vendorName: 'Google' }
        ],
        []
      )
      expect(groups).toEqual([
        {
          clientEmulation: 'ClaudeCode',
          familyLabel: 'Claude 系列',
          modelIds: ['m1', 'm2'],
          modelNames: ['claude-sonnet-4-5', 'claude-opus-4-1']
        },
        {
          clientEmulation: 'CodexCli',
          familyLabel: 'OpenAI / Codex 系列',
          modelIds: ['m3'],
          modelNames: ['gpt-5']
        },
        {
          clientEmulation: 'Antigravity',
          familyLabel: 'Gemini / Google 系列',
          modelIds: ['m4'],
          modelNames: ['gemini-2.5-pro']
        }
      ])
    })

    it('生成清晰的三层优先级说明文本', () => {
      expect(THREE_LAYER_HEADER_PRECEDENCE.title).toContain('站点默认 (Site) < 模型默认 (Model) < 站点映射覆盖 (Mapping)')
      const text = describeThreeLayerPrecedence({
        siteEmulation: 'OpenCode',
        modelEmulation: 'ClaudeCode',
        mappingEmulation: 'WorkBuddy'
      })
      expect(text).toContain('站点默认 (OpenCode) < 模型默认 (ClaudeCode) < 站点映射覆盖 (WorkBuddy)')
      expect(text).toContain('WorkBuddy（来自站点映射覆盖）')
    })
  })
})
