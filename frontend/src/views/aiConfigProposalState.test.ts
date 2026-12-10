import { describe, expect, it } from 'vitest'
import type { AiConfigProposalItem } from '@/api/developer'
import {
  buildApplyPayload,
  formatConfigValueForDisplay,
  isStructuredDiffProposal,
  matchesProposalFilter,
  resolveDefaultSelectedProposalIds,
  scopeLabel,
  severityLabel,
  toNormalizedJsonString
} from './aiConfigProposalState'

const sampleProposals: AiConfigProposalItem[] = [
  {
    id: 'prop-1',
    targetScope: 'system_settings',
    targetId: '1',
    targetName: '全局代理设置',
    fieldKey: 'streamHeadBufferEnabled',
    fieldLabel: '流式首包缓冲',
    currentValue: false,
    proposedValue: true,
    severity: 'critical',
    currentDrawback: '首包失败无法切换备用渠道',
    pros: ['支持无感切流'],
    cons: ['微小缓冲耗时']
  },
  {
    id: 'prop-2',
    targetScope: 'model_mapping',
    targetId: 'map-1',
    targetName: '映射: Relay / claude',
    fieldKey: 'maxConcurrency',
    fieldLabel: '单映射最大并发上限',
    currentValue: 0,
    proposedValue: 4,
    severity: 'recommended',
    currentDrawback: '不限并发易触发 429',
    pros: ['降低限流'],
    cons: ['突发请求需排队']
  },
  {
    id: 'prop-3',
    targetScope: 'model',
    targetId: 'model-1',
    targetName: '模型: claude',
    fieldKey: 'overrideReasoningEffort',
    fieldLabel: '思考等级覆盖',
    currentValue: '',
    proposedValue: 'medium',
    severity: 'optional',
    currentDrawback: '耗时偏高',
    pros: ['降低延迟'],
    cons: ['可能略微降低深度']
  },
  {
    id: 'prop-4',
    targetScope: 'compatibility_rules',
    targetId: 'model-1',
    targetName: '模型: claude',
    fieldKey: 'rules',
    fieldLabel: '协议兼容规则集',
    currentValue: [],
    proposedValue: [{ op: 'strip', target: 'frequency_penalty', scope: 'all' }],
    severity: 'critical',
    currentDrawback: '上游拒绝非法字段',
    pros: ['消除 400'],
    cons: ['不透传该字段']
  }
]

describe('aiConfigProposalState', () => {
  it('正确格式化各类配置项展示值', () => {
    expect(formatConfigValueForDisplay('streamHeadBufferEnabled', true)).toBe('开启 (true)')
    expect(formatConfigValueForDisplay('streamHeadBufferEnabled', false)).toBe('关闭 (false)')
    expect(formatConfigValueForDisplay('concurrencyMode', 0)).toContain('打满直接跳过')
    expect(formatConfigValueForDisplay('concurrencyMode', 1)).toContain('排队等待')
    expect(formatConfigValueForDisplay('maxConcurrency', 0)).toBe('0（不限并发）')
    expect(formatConfigValueForDisplay('maxConcurrency', 6)).toBe('6 并发')
    expect(formatConfigValueForDisplay('proxyRequestTimeoutSeconds', 120)).toBe('120 秒')
    expect(formatConfigValueForDisplay('circuitBreakerRecoveryMinutes', 2)).toBe('2 分钟')
    expect(formatConfigValueForDisplay('overrideReasoningEffort', '')).toBe('(未设置 / 默认)')
    expect(formatConfigValueForDisplay('rules', [])).toBe('[]（无规则）')
  })

  it('准确识别结构化 JSON Diff 字段并序列化', () => {
    expect(isStructuredDiffProposal(sampleProposals[0])).toBe(false)
    expect(isStructuredDiffProposal(sampleProposals[3])).toBe(true)
    expect(isStructuredDiffProposal({ targetScope: 'site', fieldKey: 'extraHeadersJson' })).toBe(true)
    expect(toNormalizedJsonString('')).toBe('{}')
    expect(toNormalizedJsonString('{"X-Test":"1"}')).toContain('"X-Test": "1"')
  })

  it('默认仅勾选 critical 与 recommended 项并正确构造提交载荷', () => {
    const defaults = resolveDefaultSelectedProposalIds(sampleProposals)
    expect(defaults).toEqual(['prop-1', 'prop-2', 'prop-4'])

    const payload = buildApplyPayload(sampleProposals, ['prop-1', 'prop-4'], '抓包配置优化')
    expect(payload.sourceSummary).toBe('抓包配置优化')
    expect(payload.items.map((x) => x.id)).toEqual(['prop-1', 'prop-4'])
  })

  it('正确映射作用域/等级文案及分类筛选', () => {
    expect(scopeLabel('system_settings')).toBe('全局代理设置')
    expect(scopeLabel('compatibility_rules')).toBe('协议兼容规则')
    expect(severityLabel('critical')).toBe('强烈推荐')
    expect(severityLabel('optional')).toBe('可选权衡')

    expect(matchesProposalFilter(sampleProposals[1], 'model_group')).toBe(true)
    expect(matchesProposalFilter(sampleProposals[2], 'model_group')).toBe(true)
    expect(matchesProposalFilter(sampleProposals[0], 'model_group')).toBe(false)
  })
})
