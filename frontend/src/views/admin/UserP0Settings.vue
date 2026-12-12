<template>
  <section class="space-y-3 rounded-lg border border-gray-200 p-4 dark:border-dark-700">
    <div class="flex items-center justify-between gap-4">
      <h3 class="text-base font-semibold text-gray-900 dark:text-white">{{ t('admin.riskControl.p0Title') }}</h3>
      <Toggle v-model="enabled" data-test="p0-toggle" :aria-label="t('admin.riskControl.p0Title')" />
    </div>
    <p class="text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskControl.p0Hint') }}</p>
    <label v-if="enabled" class="block">
      <span class="input-label">{{ t('admin.riskControl.p0IDs') }}</span>
      <textarea v-model="ids" data-test="p0-users" rows="2" class="input mt-1" placeholder="101, 102" />
    </label>
  </section>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'

const { t } = useI18n()
const enabled = defineModel<boolean>('enabled', { required: true })
const ids = defineModel<string>('ids', { required: true })
</script>
