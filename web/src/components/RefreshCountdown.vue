<script setup lang="ts">
import type { Ref } from 'vue'
import { useI18n } from 'vue-i18n'
import RefreshIcon from '@/components/RefreshIcon.vue'

// 接收包装后的 Ref 对象，避免父组件模板解包 ref 导致每秒重渲染整个状态页。
defineProps<{
  countdown: { seconds: Ref<number> }
  refreshing: boolean
}>()
defineEmits<{ refresh: [] }>()
const { t } = useI18n()
</script>

<template>
  <div class="pulse-refresh-controls">
    <span class="pulse-next-refresh pulse-mono" :title="t('status.refreshCountdown', { seconds: countdown.seconds.value })">
      {{ refreshing ? t('status.refreshing') : `${countdown.seconds.value}s` }}
    </span>
    <button
      class="pulse-refresh"
      type="button"
      :disabled="refreshing"
      :aria-label="t('common.refresh')"
      :title="t('common.refresh')"
      @click="$emit('refresh')"
    >
      <RefreshIcon :size="14" :refreshing="refreshing" />
    </button>
  </div>
</template>
