<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  observeSharedIntersection,
  useSharedDocumentVisibility,
  useSharedReducedMotion,
} from '@/composables/useBrowserState'
import type { MonitorStatus } from '@/types'

defineProps<{ status: MonitorStatus }>()
const signal = ref<HTMLElement>()
const visible = useSharedDocumentVisibility()
const reduced = useSharedReducedMotion()
const inView = ref(false)
observeSharedIntersection(signal, (intersecting) => { inView.value = intersecting })
const running = computed(() => visible.value === 'visible' && inView.value && reduced.value !== 'reduce')
</script>

<template>
  <span ref="signal" class="pulse-signal" :data-state="status" aria-hidden="true">
    <span v-if="status === 'up' || status === 'down'" class="pulse-signal-wave" :style="{ animationPlayState: running ? 'running' : 'paused' }" />
    <span class="pulse-signal-dot" />
  </span>
</template>
