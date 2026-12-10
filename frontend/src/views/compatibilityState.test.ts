import { describe, expect, it } from 'vitest'
import { parseCompatibilityRules, serializeCompatibilityRules } from './compatibilityState'

describe('Compatibility 页面状态', () => {
  it('只接受规则数组 JSON', () => {
    expect(parseCompatibilityRules('{"op":"strip"}')).toEqual([])
    expect(parseCompatibilityRules('invalid')).toEqual([])
    expect(parseCompatibilityRules('[{"op":"strip","target":"metadata"}]')).toEqual([
      expect.objectContaining({ op: 'strip', target: 'metadata', scope: 'all' })
    ])
  })

  it('序列化结构化规则并保留操作字段', () => {
    expect(JSON.parse(serializeCompatibilityRules([{
      op: 'rename',
      from: 'old',
      to: 'new',
      scope: 'bridge'
    }]))).toEqual([{ op: 'rename', from: 'old', to: 'new', scope: 'bridge' }])
  })

  it('支持解析与序列化虚拟化扩展规则操作码', () => {
    const parsed = parseCompatibilityRules(JSON.stringify([
      { op: 'sanitize_schema', value: 'flatten', scope: 'all' },
      { op: 'sanitize_prompt', value: 'official_framing', scope: 'bridge' },
      { op: 'virtualize_tools', value: 'text_bridge', scope: 'passthrough' },
      { op: 'virtualize_tools' }
    ]))
    expect(parsed).toEqual([
      expect.objectContaining({ op: 'sanitize_schema', value: 'flatten', scope: 'all' }),
      expect.objectContaining({ op: 'sanitize_prompt', value: 'official_framing', scope: 'bridge' }),
      expect.objectContaining({ op: 'virtualize_tools', value: 'text_bridge', scope: 'passthrough' }),
      expect.objectContaining({ op: 'virtualize_tools', value: 'official_shadow', scope: 'all' })
    ])
    expect(JSON.parse(serializeCompatibilityRules(parsed.slice(0, 3)))).toEqual([
      { op: 'sanitize_schema', value: 'flatten', scope: 'all' },
      { op: 'sanitize_prompt', value: 'official_framing', scope: 'bridge' },
      { op: 'virtualize_tools', value: 'text_bridge', scope: 'passthrough' }
    ])
  })
})
