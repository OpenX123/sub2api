<template>
  <section v-if="status" class="card p-5" data-test="periodic-probe">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <div class="flex flex-wrap items-center gap-2">
          <h2 class="text-base font-semibold text-gray-900 dark:text-white">{{ t('admin.riskControl.probe.title') }}</h2>
          <span class="rounded-md bg-gray-100 px-2 py-1 text-xs font-medium dark:bg-dark-700">{{ modeLabels[status.mode] }}</span>
          <span v-if="status.mode === 'cache'" class="inline-flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
            <span class="h-2 w-2 rounded-full" :class="status.ready ? 'bg-emerald-500' : 'bg-gray-400'" />
            {{ status.ready ? t('admin.riskControl.probe.ready') : t('admin.riskControl.probe.empty') }}
          </span>
        </div>
        <div class="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-sm text-gray-500 dark:text-gray-400">
          <span>{{ t('admin.riskControl.probe.scope', { user: status.user_id, key: status.key_id, group: status.group_id }) }}</span>
          <code>{{ status.model }}</code>
        </div>
      </div>
      <button type="button" class="btn btn-secondary" :disabled="busy" @click="load">{{ t('admin.riskControl.probe.refresh') }}</button>
    </div>

    <dl class="my-5 grid grid-cols-2 gap-4 rounded-lg bg-gray-50 p-4 dark:bg-dark-900 sm:grid-cols-4">
      <div v-for="entry in metrics" :key="entry.label">
        <dt class="text-xs text-gray-500 dark:text-gray-400">{{ entry.label }}</dt>
        <dd class="mt-1 font-semibold tabular-nums text-gray-900 dark:text-white">{{ entry.value }}</dd>
      </div>
    </dl>

    <form class="flex flex-wrap items-end gap-3" @submit.prevent="save(false)">
      <label class="w-full sm:w-48">
        <span class="input-label">{{ t('admin.riskControl.probe.mode') }}</span>
        <select v-model="mode" class="input" :disabled="busy">
          <option v-for="(label, value) in modeLabels" :key="value" :value="value">{{ label }}</option>
        </select>
      </label>
      <label class="w-full sm:w-40">
        <span class="input-label">{{ t('admin.riskControl.probe.ttl') }}</span>
        <input v-model.number="seconds" class="input" type="number" min="120" max="300" required :disabled="busy || mode !== 'cache'" />
      </label>
      <div class="flex flex-wrap gap-2 sm:ml-auto">
        <button type="button" class="btn btn-secondary" :disabled="busy || dirty" @click="save(true)">{{ t('admin.riskControl.probe.clear') }}</button>
        <button type="submit" class="btn btn-primary" :disabled="busy || !dirty">{{ t('admin.riskControl.probe.save') }}</button>
      </div>
    </form>
    <p class="mt-3 text-xs leading-5 text-gray-500 dark:text-gray-400">{{ t('admin.riskControl.probe.hint') }}</p>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import type { ProbeMode, ProbeStatus } from '@/api/admin/riskControl'
import { useAppStore } from '@/stores/app'

const { t } = useI18n()
const app = useAppStore()
const status = ref<ProbeStatus | null>(null)
const busy = ref(false)
const mode = ref<ProbeMode>('off')
const seconds = ref(300)
const dirty = computed(() => status.value !== null && (status.value.mode !== mode.value || status.value.seconds !== seconds.value))
const modeLabels = computed(() => ({
  cache: t('admin.riskControl.probe.cache'),
  observe: t('admin.riskControl.probe.observe'),
  off: t('admin.riskControl.probe.off')
}))
const metrics = computed(() => {
  const s = status.value
  return s ? [
    { label: t('admin.riskControl.probe.candidates'), value: s.candidates.toLocaleString() },
    { label: t('admin.riskControl.probe.verified'), value: s.verified.toLocaleString() },
    { label: t('admin.riskControl.probe.hits'), value: s.hits.toLocaleString() },
    { label: t('admin.riskControl.probe.last'), value: s.last_verified ? new Date(s.last_verified * 1000).toLocaleString() : '—' }
  ] : []
})

function sync(s: ProbeStatus | null) {
  status.value = s
  if (s) {
    mode.value = s.mode
    seconds.value = s.seconds
  }
}

async function load() {
  if (busy.value) return
  busy.value = true
  try {
    const s = await adminAPI.riskControl.getPeriodicProbe()
    if (dirty.value && s && status.value?.key_id === s.key_id) status.value = s
    else sync(s)
  } catch {
    app.showError(t('admin.riskControl.probe.loadError'))
  } finally {
    busy.value = false
  }
}

async function save(clear: boolean) {
  if (!status.value || busy.value) return
  busy.value = true
  const { user_id, key_id, group_id } = status.value
  try {
    const change = clear ? { clear: true as const } : { mode: mode.value, seconds: mode.value === 'cache' ? seconds.value : status.value.seconds }
    sync(await adminAPI.riskControl.updatePeriodicProbe({ user_id, key_id, group_id, ...change }))
    app.showSuccess(clear ? t('admin.riskControl.probe.cleared') : t('admin.riskControl.probe.saved'))
  } catch {
    app.showError(t('admin.riskControl.probe.error'))
  } finally {
    busy.value = false
  }
}

onMounted(load)
</script>
