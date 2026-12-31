<template>
  <section class="mb-3 space-y-3 rounded-lg border border-gray-200 p-3 text-xs dark:border-dark-600">
    <h4 class="break-all font-mono font-medium">{{ endpoint }}</h4>
    <p class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.falScope') }}</p>
    <p v-if="busy" role="status">{{ t('common.loading') }}</p>
    <p v-if="error" class="break-words text-red-600" role="alert">{{ error }}</p>
    <template v-if="preview && profile">
      <div class="space-y-1 break-all rounded bg-gray-50 p-2 font-mono dark:bg-dark-700">
        <template v-if="profile.output === 'image'">
          <div v-if="!profile.image_field || profile.image_optional">/v1/images/generations</div>
          <div v-if="profile.image_field">/v1/images/edits</div>
          <div v-if="profile.output_formats?.length">output_format · {{ profile.output_formats.join(', ') }}</div>
        </template>
        <div>{{ profile.output === 'video' ? '/v1/videos/generations' : `/v1/media/${profile.output}/generations` }}</div>
        <div>{{ inputs.join(' + ') }} → {{ profile.result_path }}.url</div>
        <div v-if="profile.duration_encoding">duration · {{ profile.duration_encoding }}</div>
        <div v-if="profile.fixed">{{ JSON.stringify(profile.fixed) }}</div>
      </div>
      <p v-if="profile.output === 'image'" class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.falImagesHint') }}</p>
      <label class="block">{{ t('admin.accounts.falPromptLimit') }} ({{ profile.options.max_prompt_chars }})
        <input v-model.number="limit" class="input mt-1" type="number" :min="profile.min_prompt_chars || 1" :max="profile.options.max_prompt_chars" />
      </label>
      <p v-if="fields.some(key => key !== 'image_sizes')" class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.falDefaults') }}</p>
      <div v-for="field in fields" :key="field" class="space-y-1">
        <label class="block">{{ t(`admin.accounts.falFields.${field}`) }}
          <input v-model="values[field]" class="input mt-1" @keydown.enter.prevent />
        </label>
        <p v-if="field === 'image_sizes'" class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.falSizesHint') }}</p>
        <div class="break-words text-gray-500">{{ profile.options[field]?.join(', ') }}</div>
      </div>
    </template>
    <div class="flex flex-wrap gap-2">
      <button v-if="preview" class="btn btn-primary btn-sm" type="button" :disabled="busy" data-testid="save-fal-profile" @click="save">{{ t('common.save') }}</button>
      <button class="btn btn-secondary btn-sm" type="button" @click="emit('close')">{{ t('common.cancel') }}</button>
      <button v-if="imported" class="btn btn-secondary btn-sm text-red-600" type="button" :disabled="busy" @click="remove">{{ t('admin.accounts.falRemove') }}</button>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { accountsAPI, type FalProfileOptions, type FalProfilePreview } from '@/api/admin/accounts'
import { extractApiErrorMessage } from '@/utils/apiError'
import { useAppStore } from '@/stores/app'

const props = defineProps<{ accountId: number; endpoint: string; imported: boolean }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const { t } = useI18n()
const app = useAppStore()
const busy = ref(false)
const error = ref('')
const preview = ref<FalProfilePreview>()
const profile = computed(() => preview.value?.profile)
const limit = ref(0)
const keys = ['durations', 'resolutions', 'aspect_ratios', 'image_sizes'] as const
const fields = computed(() => keys.filter(key => profile.value?.options[key]?.length))
const values = ref({ durations: '', resolutions: '', aspect_ratios: '', image_sizes: '' })
const inputs = computed(() => {
  const p = profile.value
  if (!p) return []
  return [p.prompt_field, p.image_array ? `[${p.image_field}]` : p.image_field, p.video_field].filter(Boolean)
})

async function run(action: () => Promise<void>) {
  busy.value = true
  error.value = ''
  try {
    await action()
  } catch (err) {
    error.value = extractApiErrorMessage(err, t('admin.accounts.syncUpstreamModelsFailed'))
  } finally {
    busy.value = false
  }
}

onMounted(() => run(async () => {
  const result = await accountsAPI.previewFalProfile(props.accountId, props.endpoint)
  preview.value = result
  const options = result.saved ?? result.profile.options
  limit.value = options.max_prompt_chars
  for (const key of keys) values.value[key] = options[key]?.join(', ') ?? ''
}))

function save() {
  const result = preview.value
  if (!result) return
  const options: FalProfileOptions = { max_prompt_chars: limit.value }
  for (const field of fields.value) {
    // Older profiles only have the pinned default. Keep that restriction
    // until the administrator explicitly enables more sizes and prices them.
    if (field === 'image_sizes' && !values.value[field].trim()) continue
    const list = values.value[field].split(/[,，]/).map(s => s.trim())
    const allowed = result.profile.options[field]?.map(String)
    if (new Set(list).size !== list.length || list.some(v => !allowed?.includes(v))) {
      error.value = t('admin.accounts.falInvalid')
      return
    }
    if (field === 'durations') options.durations = list.map(Number)
    else options[field] = list
  }
  void run(async () => {
    await accountsAPI.saveFalProfile(props.accountId, props.endpoint, result.version, options)
    app.showSuccess(t('admin.accounts.falSaved'))
    emit('changed')
  })
}

function remove() {
  if (!window.confirm(t('admin.accounts.falConfirmRemove', { endpoint: props.endpoint }))) return
  void run(async () => {
    await accountsAPI.deleteFalProfile(props.accountId, props.endpoint)
    emit('changed')
  })
}
</script>
