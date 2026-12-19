export interface HeartbeatPalette {
  up: string
  down: string
  empty: string
}

type Measurement = () => (() => void) | undefined
type RevealCallback = (time: number) => boolean

const pending = new Set<Measurement>()
let frame = 0
let batchPaletteCache = new Map<string, HeartbeatPalette>()

// 同一布局帧内相同主题域的心跳条共用配色读取结果，避免 20 行重复调用 getComputedStyle。
export function readHeartbeatPalette(element: HTMLElement): HeartbeatPalette {
  const scopeKey = element.closest('.pulse-page') ? 'pulse' : 'default'
  const cached = batchPaletteCache.get(scopeKey)
  if (cached) return cached
  const style = getComputedStyle(element)
  const palette: HeartbeatPalette = {
    up: style.getPropertyValue('--pulse-ok').trim() || style.getPropertyValue('--heartbeat').trim(),
    down: style.getPropertyValue('--pulse-down').trim() || style.getPropertyValue('--heartbeat-down').trim(),
    empty: style.getPropertyValue('--pulse-empty').trim() || style.getPropertyValue('--heartbeat-empty').trim(),
  }
  batchPaletteCache.set(scopeKey, palette)
  return palette
}

export function scheduleHeartbeatLayout(measure: Measurement) {
  pending.add(measure)
  if (frame) return
  frame = requestAnimationFrame(() => {
    frame = 0
    batchPaletteCache = new Map()
    const measurements = [...pending]
    pending.clear()
    // 全部心跳条先读取尺寸，再统一更新，避免各行交错读写触发重复布局。
    const updates = measurements.map((measure) => measure())
    batchPaletteCache = new Map()
    for (const update of updates) update?.()
  })
}

export function cancelHeartbeatLayout(measure: Measurement) {
  pending.delete(measure)
  if (!pending.size) {
    cancelAnimationFrame(frame)
    frame = 0
  }
}

// 多个心跳条复用单一 rAF 循环驱动入场动画，避免并发注册数十个独立动画帧。
const revealCallbacks = new Set<RevealCallback>()
let revealFrame = 0

function tickReveal(time: number) {
  revealFrame = 0
  for (const callback of [...revealCallbacks]) {
    if (!callback(time)) revealCallbacks.delete(callback)
  }
  if (revealCallbacks.size > 0) {
    revealFrame = requestAnimationFrame(tickReveal)
  }
}

export function scheduleHeartbeatReveal(callback: RevealCallback) {
  revealCallbacks.add(callback)
  if (!revealFrame) {
    revealFrame = requestAnimationFrame(tickReveal)
  }
}

export function cancelHeartbeatReveal(callback: RevealCallback) {
  revealCallbacks.delete(callback)
  if (!revealCallbacks.size && revealFrame) {
    cancelAnimationFrame(revealFrame)
    revealFrame = 0
  }
}
