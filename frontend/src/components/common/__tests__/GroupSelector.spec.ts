import { mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import GroupSelector from '../GroupSelector.vue'

const authState = { isSimpleMode: false }

vi.mock('@/stores', () => ({ useAuthStore: () => authState }))
vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const groups = [
  { id: 1, name: 'Basic', platform: 'anthropic', status: 'active' },
  { id: 2, name: 'Composite', platform: 'composite', status: 'active' }
] as any

const mountSelector = (modelValue: number[] = []) => mount(GroupSelector, {
  props: { modelValue, groups },
  global: { stubs: { GroupBadge: { props: ['name'], template: '<span>{{ name }}</span>' }, Icon: true } }
})

describe('GroupSelector binding policy', () => {
  beforeEach(() => { authState.isSimpleMode = false })

  it('allows fal binding before enabling media, including video-only groups, and excludes subscriptions', async () => {
    const wrapper = mountSelector()
    await wrapper.setProps({
      platform: 'fal',
      groups: [
        { ...groups[0], name: 'Audio', platform: 'openai', subscription_type: 'standard', allow_image_generation: false },
        { ...groups[1], name: 'Video', subscription_type: 'standard', allow_image_generation: false, allow_video_generation: true },
        { ...groups[1], id: 3, name: 'Subscription', subscription_type: 'subscription', allow_image_generation: true }
      ]
    })
    expect(wrapper.text()).toContain('Audio')
    expect(wrapper.text()).toContain('Video')
    expect(wrapper.text()).not.toContain('Subscription')
    await wrapper.get('input[value="2"]').setValue(true)
    expect(wrapper.emitted('update:modelValue')).toEqual([[[2]]])
  })

  it('hides composite groups in simple mode and preserves basic groups', () => {
    authState.isSimpleMode = true
    const wrapper = mountSelector()
    expect(wrapper.text()).toContain('Basic')
    expect(wrapper.text()).not.toContain('Composite')
  })

  it('keeps composite groups available in advanced mode', () => {
    const wrapper = mountSelector()
    expect(wrapper.text()).toContain('Composite')
  })

  it('cleans hidden historical composite IDs while preserving visible selections', () => {
    authState.isSimpleMode = true
    const wrapper = mountSelector([1, 2])
    expect(wrapper.emitted('update:modelValue')).toEqual([[[1]]])
  })
})
