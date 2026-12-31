import { describe, expect, it } from 'vitest'
import { compositeRouteTargets } from '@/constants/platforms'

describe('GroupsView Composite route options', () => {
  it('offers Kimi, Zhipu GLM, and DeepSeek as route targets', () => {
    expect(compositeRouteTargets('any').map((option) => option.value)).toEqual(
      expect.arrayContaining(['kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go'])
    )
  })

  it('limits fal to images and videos and preserves the native media providers', () => {
    expect(compositeRouteTargets('images').map(({ value }) => value)).toEqual(['openai', 'grok', 'fal'])
    expect(compositeRouteTargets('videos').map(({ value }) => value)).toEqual(['grok', 'fal'])
    for (const endpoint of ['any', 'responses', 'messages', 'gemini'] as const) {
      expect(compositeRouteTargets(endpoint).map(({ value }) => value)).not.toContain('fal')
    }
  })
})
