<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useResizeObserver } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import type { HeartbeatPoint } from '@/types'
import { dark } from '@/composables/useApp'
import {
  observeSharedIntersection,
  useSharedDocumentVisibility,
  useSharedPixelRatio,
  useSharedReducedMotion,
} from '@/composables/useBrowserState'
import { formatTime, latency } from '@/lib/format'
import {
  cancelHeartbeatLayout,
  cancelHeartbeatReveal,
  readHeartbeatPalette,
  scheduleHeartbeatLayout,
  scheduleHeartbeatReveal,
  type HeartbeatPalette,
} from '@/lib/heartbeat-layout'

const props = defineProps<{ beats: HeartbeatPoint[] }>()
const emit = defineEmits<{ capacity: [count: number] }>()
const { t } = useI18n()
const strip = ref<HTMLDivElement>()
const canvas = ref<HTMLCanvasElement>()
const activeIndex = ref<number>()
const inView = ref(false)
const visibility = useSharedDocumentVisibility()
const reducedMotion = useSharedReducedMotion()
const pixelRatio = useSharedPixelRatio()
const layout = shallowRef({ left: 0, width: 0, pixels: 0, height: 20, first: 0, bar: 0, gap: 0, count: 0 })
const slotCount = computed(() => layout.value.count)
const slots = computed(() => {
  const count = slotCount.value
  const recent = props.beats.slice(-count)
  if (!count) return []
  return [...Array<null>(Math.max(0, count - recent.length)).fill(null), ...recent]
})
const bitmap = document.createElement('canvas')
let palette: HeartbeatPalette = { up: '', down: '', empty: '' }
let previousGeometry = ''
let drawnSignature = ''
let drawnSlots: (HeartbeatPoint | null)[] = []
let introduced = false
let revealStart = 0
let revealProgress = 1

function measure() {
  if (!strip.value) return
  const rect = strip.value.getBoundingClientRect()
  const width = strip.value.offsetWidth
  if (!rect.width || !width) return
  const ratio = pixelRatio.value
  const colors = readHeartbeatPalette(strip.value)
  const geometry = [rect.left, rect.width, width, ratio, colors.up, colors.down, colors.empty].join(',')
  if (geometry === previousGeometry) return
  const scale = rect.width / width
  const unit = scale * ratio
  const start = Math.ceil(rect.left * ratio)
  const end = Math.floor(rect.right * ratio)
  const bar = Math.max(1, Math.round(3 * unit))
  const gap = bar
  const count = Math.max(0, Math.min(1000, Math.floor((end - start + gap) / (bar + gap))))
  const first = end - start - count * bar - Math.max(0, count - 1) * gap
  return () => {
    previousGeometry = geometry
    palette = colors
    const previousCount = layout.value.count
    // 画布边缘和细条都对齐物理像素；最新一条始终贴近右侧。
    layout.value = { left: (start / ratio - rect.left) / scale, width: (end - start) / unit, pixels: end - start, height: Math.max(1, Math.round(20 * unit)), first, bar, gap, count }
    activeIndex.value = undefined
    if (count !== previousCount) emit('capacity', count)
  }
}

function align() { scheduleHeartbeatLayout(measure) }
useResizeObserver(strip, align)
watch([pixelRatio, dark], align, { flush: 'post' })
observeSharedIntersection(strip, (visible) => { inView.value = visible })

function drawBar(context: CanvasRenderingContext2D, index: number, active = false) {
  const { first, bar, gap, height } = layout.value
  const beat = slots.value[index]
  let color = palette.empty
  if (beat?.status === 'up') color = palette.up
  if (beat?.status === 'down') color = palette.down
  const unit = height / 20
  let barHeight = 14 * unit
  if (active) barHeight *= 1.25
  context.fillStyle = color
  context.beginPath()
  context.roundRect(first + index * (bar + gap), (height - barHeight) / 2, bar, barHeight, unit)
  context.fill()
}

function paint() {
  const element = canvas.value
  const context = element?.getContext('2d')
  if (!context || !layout.value.pixels) return
  context.clearRect(0, 0, element!.width, element!.height)
  context.save()
  context.globalAlpha = revealProgress < 1 ? 0.5 : 1
  context.drawImage(bitmap, 0, 0)
  context.restore()
  if (revealProgress < 1) {
    const ease = 1 - (1 - revealProgress) ** 3
    const edge = -64 + (layout.value.width + 64) * ease
    const ratio = layout.value.pixels / layout.value.width
    context.save()
    context.beginPath()
    context.moveTo(0, 0)
    context.lineTo(edge * ratio, 0)
    context.lineTo((edge + 64) * ratio, bitmap.height)
    context.lineTo(0, bitmap.height)
    context.closePath()
    context.clip()
    context.drawImage(bitmap, 0, 0)
    context.restore()
  }
  if (activeIndex.value !== undefined) drawBar(context, activeIndex.value, true)
}

function sameDrawnSlots(next: (HeartbeatPoint | null)[]) {
  if (next.length !== drawnSlots.length) return false
  for (let index = 0; index < next.length; index++) {
    const prevBeat = drawnSlots[index]
    const nextBeat = next[index]
    if (!prevBeat && !nextBeat) continue
    if (!prevBeat || !nextBeat) return false
    if (prevBeat.time !== nextBeat.time || prevBeat.status !== nextBeat.status) return false
  }
  return true
}

function rebuild() {
  const element = canvas.value
  const { pixels, height, first, bar, gap } = layout.value
  if (!element || !pixels) return
  const nextSlots = slots.value
  const signature = `${pixels},${height},${first},${bar},${gap},${palette.up},${palette.down},${palette.empty}`
  // 几何尺寸、主题配色与每格心跳状态均未变化时跳过重绘，避免轮询触发整页画布重画。
  if (signature === drawnSignature && sameDrawnSlots(nextSlots)) return
  // 仅在物理像素尺寸变化时重设画布宽高，避免轮询反复销毁重建画布显存。
  if (bitmap.width !== pixels || bitmap.height !== height) {
    bitmap.width = pixels
    bitmap.height = height
  }
  if (element.width !== pixels || element.height !== height) {
    element.width = pixels
    element.height = height
  }
  const context = bitmap.getContext('2d')
  if (!context) return
  context.clearRect(0, 0, pixels, height)
  for (let index = 0; index < nextSlots.length; index++) drawBar(context, index)
  drawnSignature = signature
  drawnSlots = nextSlots
  paint()
}
watch([layout, () => props.beats], rebuild, { flush: 'post' })
watch(activeIndex, paint, { flush: 'post' })

function stepReveal(time: number) {
  const duration = Math.min(520, Math.max(320, slotCount.value * 3 + 120))
  revealProgress = Math.max(0, Math.min(1, (time - revealStart) / duration))
  paint()
  return revealProgress < 1
}

function stopIntro() {
  cancelHeartbeatReveal(stepReveal)
  revealProgress = 1
  paint()
}

watch([slotCount, inView, visibility, reducedMotion], ([count, visible, pageVisibility, motion]) => {
  if (motion === 'reduce') { introduced = true; stopIntro(); return }
  if (!visible || pageVisibility !== 'visible') { stopIntro(); return }
  if (!count || introduced) return
  introduced = true
  revealStart = performance.now() + 40
  revealProgress = 0
  paint()
  scheduleHeartbeatReveal(stepReveal)
}, { flush: 'post' })

function selectPoint(event: PointerEvent) {
  const { pixels, width, first, bar, gap, count } = layout.value
  if (!count || !width) return
  // 指针坐标直接换算为记录索引，不扫描元素，也不在移动时重新测量布局。
  const x = event.offsetX * pixels / width
  activeIndex.value = Math.max(0, Math.min(count - 1, Math.floor((x - first + gap / 2) / (bar + gap))))
}
function clearPoint(event: PointerEvent) {
  if (event.pointerType !== 'touch') activeIndex.value = undefined
}
const activeLabel = computed(() => {
  if (activeIndex.value === undefined) return ''
  const beat = slots.value[activeIndex.value]
  if (!beat) return t('common.noData')
  return t('status.heartbeatPoint', { time: formatTime(beat.time), status: t(`state.${beat.status}`), latency: latency(beat.latency) })
})
const tooltipStyle = computed(() => {
  const index = activeIndex.value ?? 0
  const { left, pixels, width, first, bar, gap, count } = layout.value
  const ratio = pixels / width
  let x = first + index * (bar + gap) + bar / 2
  let shift = '-50%'
  if (index < 12) { x -= bar / 2; shift = '0%' }
  else if (index >= count - 12) { x += bar / 2; shift = '-100%' }
  return { left: `${left + x / ratio}px`, '--tooltip-x': shift }
})
function dismissOutside(event: PointerEvent) {
  if (!strip.value?.contains(event.target as Node)) activeIndex.value = undefined
}
// 仅在提示浮层打开时监听外部点击，避免页面上数十个心跳条重复绑定全局事件。
watch(() => activeIndex.value !== undefined, (open) => {
  if (open) document.addEventListener('pointerdown', dismissOutside)
  else document.removeEventListener('pointerdown', dismissOutside)
})
onBeforeUnmount(() => {
  document.removeEventListener('pointerdown', dismissOutside)
  cancelHeartbeatLayout(measure)
  cancelHeartbeatReveal(stepReveal)
})
</script>

<template>
  <div ref="strip" class="heartbeat-strip" role="img" :aria-label="t('status.heartbeat', { count: slotCount })">
    <canvas ref="canvas" class="heartbeat-canvas" :style="{ left: `${layout.left}px`, width: `${layout.width}px` }" aria-hidden="true" @pointermove="selectPoint" @pointerdown="selectPoint" @pointerleave="clearPoint" @pointercancel="activeIndex = undefined" />
    <span v-if="activeIndex !== undefined" class="heartbeat-tooltip" :style="tooltipStyle">{{ activeLabel }}</span>
  </div>
</template>
