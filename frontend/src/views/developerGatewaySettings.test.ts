import { beforeEach, describe, expect, it, vi } from 'vitest'
import { httpGet, httpPost } from '@/api/http'
import { saveDeveloperGatewayFields, type DeveloperGatewaySettings } from './developerGatewaySettings'

vi.mock('@/api/http', () => ({ httpGet: vi.fn(), httpPost: vi.fn() }))
vi.mock('@/api/routes', () => ({
  getRouteEntries: vi.fn().mockResolvedValue([]),
  getRouteModels: vi.fn().mockResolvedValue([])
}))

function snapshot(changes: Partial<DeveloperGatewaySettings> = {}): DeveloperGatewaySettings {
  return {
    revision: 'initial',
    searchEndpoint: '',
    searchApiKey: '********',
    visionBridgeEnabled: false,
    visionRoute: '',
    visionTargetRoutes: [],
    visionPrompt: '',
    toolAllowedKeyIds: [],
    mcpServers: [],
    budgets: [{ keyId: 'key', tokenLimit: 123 }],
    keepAliveEnabled: true,
    ...changes
  }
}

function latest(settings: DeveloperGatewaySettings) {
  vi.mocked(httpGet).mockImplementation(async url => url.endsWith('/status') ? { configurationError: null } : settings)
}

beforeEach(() => {
  vi.resetAllMocks()
  vi.mocked(httpPost).mockImplementation(async (_url, body) => {
    const saved = body as DeveloperGatewaySettings
    return {
      configuration: {
        ...saved,
        revision: 'after-save',
        searchApiKey: saved.searchApiKey ? '********' : ''
      }
    }
  })
})

describe('developer gateway section saves', () => {
  it('preserves another page’s newer budget and stability settings', async () => {
    const current = snapshot({ revision: 'newer', budgets: [{ keyId: 'key', tokenLimit: 456 }], keepAliveEnabled: false })
    latest(current)
    await saveDeveloperGatewayFields(snapshot(), {
      visionBridgeEnabled: true,
      visionRoute: 'vision',
      visionTargetRoutes: ['deepseek-v3']
    })
    expect(httpPost).toHaveBeenCalledWith('/api/admin/gateway-enhancements', {
      ...current,
      visionBridgeEnabled: true,
      visionRoute: 'vision',
      visionTargetRoutes: ['deepseek-v3']
    }, { skipErrorNotify: true })
  })

  it('refuses concurrent changes within the edited section', async () => {
    latest(snapshot({ revision: 'newer', visionRoute: 'other-route' }))
    await expect(saveDeveloperGatewayFields(snapshot(), { visionRoute: 'my-route' })).rejects.toThrow('这部分配置已被其他页面修改')
    expect(httpPost).not.toHaveBeenCalled()
  })

  it.each(['', 'replacement'])('refuses a search secret change after the revision changed (%s)', async secret => {
    latest(snapshot({ revision: 'newer' }))
    await expect(saveDeveloperGatewayFields(snapshot(), { searchApiKey: secret })).rejects.toThrow('无法确认密钥是否变化')
    expect(httpPost).not.toHaveBeenCalled()
  })

  it('normalizes saved configuration so subsequent edits can be saved', async () => {
    latest(snapshot())
    const saved = await saveDeveloperGatewayFields(snapshot(), {
      visionBridgeEnabled: true,
      visionRoute: 'gpt-4o',
      visionTargetRoutes: ['deepseek-v3']
    })
    expect(saved.revision).toBe('after-save')
    latest(saved)
    await expect(saveDeveloperGatewayFields(saved, {
      visionPrompt: '请描述图片内容'
    })).resolves.toMatchObject({
      visionRoute: 'gpt-4o',
      visionPrompt: '请描述图片内容'
    })
  })
})
