import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import RecaptchaWidget from '../RecaptchaWidget.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key })
}))

const scriptSelector = 'script[src*="www.google.com/recaptcha/api.js"]'
let wrapper: VueWrapper | undefined

function installSDK() {
  const render = vi.fn(() => 1)
  window.grecaptcha = {
    ready: (callback) => callback(),
    render,
    reset: vi.fn(),
    remove: vi.fn()
  }
  return render
}

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  delete window.grecaptcha
  document.querySelectorAll(scriptSelector).forEach((script) => script.remove())
  vi.restoreAllMocks()
})

describe('RecaptchaWidget', () => {
  it('renders an already loaded v2 checkbox and forwards the token', async () => {
    const render = installSDK()
    wrapper = mount(RecaptchaWidget, { props: { siteKey: 'site-key' } })
    await flushPromises()

    const container = wrapper.get('.recaptcha-container').element
    expect(render).toHaveBeenCalledWith(
      container,
      expect.objectContaining({ sitekey: 'site-key', size: 'normal' })
    )
    expect(wrapper.find('[role="status"]').exists()).toBe(false)

    const options = render.mock.calls[0]?.[1] as { callback: (token: string) => void }
    options.callback('verified-token')
    expect(wrapper.emitted('verify')).toEqual([['verified-token']])
  })

  it('loads the Google SDK when it is not present', async () => {
    wrapper = mount(RecaptchaWidget, { props: { siteKey: 'site-key' } })

    expect(wrapper.get('[role="status"]').text()).toBe('auth.captchaLoading')
    const script = document.querySelector<HTMLScriptElement>(scriptSelector)
    expect(script).not.toBeNull()

    const render = installSDK()
    script?.dispatchEvent(new Event('load'))
    await flushPromises()

    expect(render).toHaveBeenCalledOnce()
    expect(wrapper.find('[role="status"]').exists()).toBe(false)
  })

  it('ends loading and reports an SDK load failure', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {})
    wrapper = mount(RecaptchaWidget, { props: { siteKey: 'site-key' } })

    document.querySelector(scriptSelector)?.dispatchEvent(new Event('error'))
    await flushPromises()

    expect(wrapper.find('[role="status"]').exists()).toBe(false)
    expect(wrapper.emitted('error')).toEqual([[]])
  })

  it('does not render or load the SDK without a site key', async () => {
    wrapper = mount(RecaptchaWidget, { props: { siteKey: '' } })
    await flushPromises()

    expect(wrapper.find('.recaptcha-wrapper').exists()).toBe(false)
    expect(document.querySelector(scriptSelector)).toBeNull()
  })
})
