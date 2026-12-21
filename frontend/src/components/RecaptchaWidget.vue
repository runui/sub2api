<template>
  <div v-if="siteKey" class="recaptcha-wrapper relative">
    <div
      v-if="loading"
      role="status"
      class="absolute inset-0 z-10 flex items-center justify-center rounded-lg border border-gray-200 bg-gray-50 text-sm text-gray-500 dark:border-dark-600 dark:bg-dark-700 dark:text-gray-400"
    >
      {{ t('auth.captchaLoading') }}
    </div>
    <div ref="containerRef" class="recaptcha-container"></div>
  </div>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'

interface RecaptchaRenderOptions {
  sitekey: string
  callback: (token: string) => void
  'expired-callback'?: () => void
  'error-callback'?: () => void
  theme?: 'light' | 'dark'
  size?: 'normal' | 'compact' | 'invisible'
}

interface RecaptchaAPI {
  ready: (callback: () => void) => void
  render: (container: HTMLElement, options: RecaptchaRenderOptions) => number
  reset: (widgetId?: number) => void
  remove: (widgetId?: number) => void
}

declare global {
  interface Window {
    grecaptcha?: RecaptchaAPI
  }
}

// Share one SDK load across widgets. Clear the promise after a failed load so
// a later mount can remove the stale script and retry cleanly.
let scriptPromise: Promise<RecaptchaAPI> | null = null
const scriptMarker = 'sub2apiRecaptcha'
const scriptLoadTimeoutMs = 10_000

const props = withDefaults(
  defineProps<{
    siteKey: string
    theme?: 'light' | 'dark'
    size?: 'normal' | 'compact' | 'invisible'
  }>(),
  {
    theme: 'light',
    size: 'normal'
  }
)

const emit = defineEmits<{
  verify: [token: string]
  expire: []
  error: []
}>()

const { t } = useI18n()
const loading = ref(true)
const containerRef = ref<HTMLElement | null>(null)
const widgetId = ref<number | null>(null)
let disposed = false

function loadScript(): Promise<RecaptchaAPI> {
  if (window.grecaptcha) {
    return waitForReady(window.grecaptcha)
  }
  if (scriptPromise) {
    return scriptPromise
  }

  scriptPromise = new Promise<RecaptchaAPI>((resolve, reject) => {
    const existingScript = document.querySelector<HTMLScriptElement>(
      'script[src*="www.google.com/recaptcha/api.js"]'
    )
    // Track scripts created by this component. A stale completed script can
    // otherwise remain in the document without firing load for a new listener.
    const existingScriptState = existingScript?.dataset[scriptMarker]
    const script =
      existingScript && existingScriptState !== 'loaded' && existingScriptState !== 'failed'
        ? existingScript
        : document.createElement('script')
    if (existingScript && script !== existingScript) {
      existingScript.remove()
    }
    script.dataset[scriptMarker] = 'loading'
    let settled = false
    let timeoutId: number | null = null

    const cleanup = (): void => {
      script.removeEventListener('load', finish)
      script.removeEventListener('error', handleScriptError)
      if (timeoutId !== null) {
        window.clearTimeout(timeoutId)
        timeoutId = null
      }
    }
    const fail = (error: Error = new Error('Failed to load Google reCAPTCHA script')): void => {
      if (settled) return
      settled = true
      cleanup()
      script.dataset[scriptMarker] = 'failed'
      script.remove()
      reject(error)
    }
    const handleScriptError = (): void => {
      fail()
    }
    const finish = (): void => {
      if (settled) return
      const api = window.grecaptcha
      if (!api) {
        fail(new Error('Google reCAPTCHA API is unavailable'))
        return
      }
      try {
        api.ready(() => {
          if (settled) return
          settled = true
          cleanup()
          script.dataset[scriptMarker] = 'loaded'
          resolve(api)
        })
      } catch (error) {
        fail(error instanceof Error ? error : new Error('Google reCAPTCHA API is unavailable'))
      }
    }

    script.addEventListener('load', finish, { once: true })
    script.addEventListener('error', handleScriptError, { once: true })
    timeoutId = window.setTimeout(() => {
      fail(new Error('Timed out while loading Google reCAPTCHA script'))
    }, scriptLoadTimeoutMs)

    if (script !== existingScript) {
      script.setAttribute('src', 'https://www.google.com/recaptcha/api.js?render=explicit')
      script.setAttribute('async', '')
      script.setAttribute('defer', '')
      document.head.appendChild(script)
    }
  }).catch((error) => {
    scriptPromise = null
    throw error
  })

  return scriptPromise
}

function waitForReady(api: RecaptchaAPI): Promise<RecaptchaAPI> {
  return new Promise((resolve, reject) => {
    try {
      api.ready(() => resolve(api))
    } catch (error) {
      reject(error)
    }
  })
}

async function renderWidget(): Promise<void> {
  if (!containerRef.value || !props.siteKey) {
    return
  }

  const grecaptcha = await loadScript()
  if (disposed || !containerRef.value) {
    return
  }
  if (widgetId.value !== null) {
    grecaptcha.remove(widgetId.value)
    widgetId.value = null
  }
  containerRef.value.innerHTML = ''
  widgetId.value = grecaptcha.render(containerRef.value, {
    sitekey: props.siteKey,
    theme: props.theme,
    size: props.size,
    callback: (token) => emit('verify', token),
    'expired-callback': () => emit('expire'),
    'error-callback': () => emit('error')
  })
}

function reset(): void {
  if (window.grecaptcha && widgetId.value !== null) {
    window.grecaptcha.reset(widgetId.value)
  }
}

defineExpose({ reset })

onMounted(async () => {
  if (!props.siteKey) {
    loading.value = false
    return
  }
  try {
    await renderWidget()
  } catch (error) {
    if (!disposed) {
      console.error('Failed to initialize Google reCAPTCHA:', error)
      emit('error')
    }
  } finally {
    if (!disposed) {
      loading.value = false
    }
  }
})

onUnmounted(() => {
  disposed = true
  if (window.grecaptcha && widgetId.value !== null) {
    try {
      window.grecaptcha.remove(widgetId.value)
    } catch {
      // Google can remove a widget while the page is being unloaded.
    }
  }
  widgetId.value = null
  containerRef.value?.replaceChildren()
})
</script>

<style scoped>
.recaptcha-wrapper {
  min-height: 78px;
}

.recaptcha-container {
  min-height: 78px;
}
</style>
