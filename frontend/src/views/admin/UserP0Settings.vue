<template>
  <section class="space-y-4 rounded-xl border border-gray-200 p-4 dark:border-dark-700">
    <div class="flex items-center justify-between gap-4">
      <h3 class="font-semibold text-gray-900 dark:text-white">{{ t('admin.riskControl.p0Title') }}</h3>
      <Toggle v-model="enabled" data-test="p0-toggle" :aria-label="t('admin.riskControl.p0Title')" />
    </div>
    <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskControl.p0Hint') }}</p>
    <template v-if="enabled">
      <div class="grid gap-4 sm:grid-cols-2">
        <label>
          <span class="input-label">{{ label('scope') }}</span>
          <select v-model="policy.scope" class="input" data-test="p0-scope">
            <option v-for="item in ['users','groups','all']" :key="item" :value="item">{{ label(item) }}</option>
          </select>
        </label>
        <label>
          <span class="input-label">{{ label('mode') }}</span>
          <select v-model="policy.mode" class="input" data-test="p0-mode">
            <option v-for="item in ['observe','block','limit']" :key="item" :value="item">{{ label(item) }}</option>
          </select>
        </label>
      </div>
      <label v-if="policy.scope === 'users'" class="block">
        <span class="input-label">{{ t('admin.riskControl.p0IDs') }}</span>
        <textarea v-model="ids" data-test="p0-users" rows="2" class="input" placeholder="101, 102" />
      </label>
      <div v-else-if="policy.scope === 'groups'" class="flex max-h-36 flex-wrap gap-3 overflow-auto">
        <label v-for="group in groups" :key="group.id" class="flex items-center gap-2 text-sm">
          <input v-model="policy.group_ids" type="checkbox" :value="group.id" />{{ group.name }}
        </label>
      </div>
      <p v-else class="text-sm text-amber-700 dark:text-amber-400">{{ label('allWarning') }}</p>
      <div class="grid gap-3 sm:grid-cols-3">
        <label v-for="item in detectors" :key="item" class="flex items-center gap-2 text-sm">
          <input v-model="policy[item]" type="checkbox" />{{ label(item) }}
        </label>
      </div>
      <div class="grid grid-cols-3 gap-3">
        <label v-for="level in levels" :key="level">
          <span class="input-label">{{ level.toUpperCase() }} · {{ label('threshold') }}</span>
          <input v-model.number="policy[level]" :data-test="level + '-threshold'" class="input" type="number" min="1" max="100" />
        </label>
      </div>
      <p class="rounded-lg bg-gray-50 p-3 text-xs leading-5 text-gray-600 dark:bg-dark-900 dark:text-gray-300">
        {{ label(policy.mode + 'Hint') }}
      </p>
      <label class="flex items-center gap-2 text-sm">
        <input v-model="policy.feishu" type="checkbox" />{{ label('feishu') }}
      </label>
      <p v-if="policy.feishu" class="break-all text-xs text-gray-500">{{ label('webhook') }}</p>
    </template>
    <details class="border-t border-gray-200 pt-3 text-sm dark:border-dark-700">
      <summary class="cursor-pointer font-medium">{{ label('events') }}</summary>
      <div class="mt-3 flex gap-2">
        <input v-model="lookup" class="input min-w-0" placeholder="User ID" inputmode="numeric" aria-label="User ID" />
        <button class="btn btn-secondary shrink-0" type="button" :disabled="busy || !valid" @click="query">{{ label('query') }}</button>
      </div>
      <p v-if="message" class="mt-2 text-gray-500">{{ label(message) }}</p>
      <div class="max-h-72 overflow-auto">
        <details v-for="(event, index) in events" :key="index" class="mt-3 rounded-lg bg-gray-50 p-3 dark:bg-dark-900">
          <summary class="cursor-pointer">
            <b>{{ event.level }} · {{ event.score }}</b> · {{ label(event.action + 'Action') }}
            · {{ new Date(event.time * 1000).toLocaleString() }} · #{{ event.user_id }}
          </summary>
          <p class="mt-2 break-all">{{ label(event.reason) }} · Key #{{ event.api_key_id }}</p>
          <div class="my-2 flex flex-wrap gap-2">
            <span v-for="(points, key) in event.points" :key="key" class="rounded bg-white px-2 py-1 dark:bg-dark-700">
              {{ label(String(key)) }} +{{ points }}
            </span>
          </div>
          <p class="text-xs leading-5">{{ label('windows') }} {{ event.stats.counts.join(' / ') }}</p>
          <p class="text-xs leading-5">{{ label('metrics') }} {{ event.stats.Repeats }} · {{ event.stats.Zero }}/{{ event.stats.Eligible }} · {{ event.stats.Linked }}/3 · {{ event.stats.Models }} · {{ event.stats.Output }}</p>
        </details>
      </div>
    </details>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'
import type { P0Event, P0Policy } from '@/api/admin/riskControl'

const { t } = useI18n()
const label = (key: string) => t('admin.riskControl.p0Labels.' + key)
const enabled = defineModel<boolean>('enabled', { required: true })
const ids = defineModel<string>('ids', { required: true })
const policy = defineModel<P0Policy>('policy', { required: true })
const props = defineProps<{ groups: { id: number; name: string }[]; loadEvents: (id: number) => Promise<P0Event[]> }>()
const detectors = ['intent', 'template', 'workflow', 'cache', 'output', 'history'] as const
const levels = ['p0', 'p1', 'p2'] as const
const lookup = ref('')
const valid = computed(() => /^[1-9]\d*$/.test(lookup.value) && Number.isSafeInteger(Number(lookup.value)))
const events = ref<P0Event[]>([])
const busy = ref(false)
const message = ref('')
watch(lookup, () => { events.value = []; message.value = '' })
async function query() {
  if (!valid.value || busy.value) return
  const id = lookup.value
  busy.value = true
  message.value = ''
  events.value = []
  try {
    const rows = await props.loadEvents(Number(id))
    if (id !== lookup.value) return
    events.value = rows
    if (!rows.length) message.value = 'empty'
  } catch {
    if (id === lookup.value) message.value = 'error'
  } finally {
    busy.value = false
  }
}
</script>
