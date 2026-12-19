import { ref } from 'vue'
import { useDebounceFn } from '@vueuse/core'

// 与后端分桶档位保持一致，确保每次请求直接命中缓存桶，避免二次序列化。
const HEARTBEAT_BUCKETS = [30, 60, 90, 160, 180, 360, 720, 1000] as const

function snapToBucket(count: number, maxCount: number, buckets: readonly number[]) {
  const target = Math.min(maxCount, Math.max(1, count))
  for (const bucket of buckets) {
    if (bucket >= target) return Math.min(maxCount, bucket)
  }
  return maxCount
}

// 同页按最宽的心跳条请求历史；延迟合并多行测量和连续缩放，避免重复请求。
export function useHeartbeatCount(
  initial: number,
  refresh: () => void,
  maxInitial = 1000,
  maxWidth?: number,
  buckets: readonly number[] = HEARTBEAT_BUCKETS,
) {
  // 首次请求按容器宽度上限估算并对齐后端分桶，避免宽屏过度拉取心跳记录。
  const ratio = window.devicePixelRatio || 1
  const size = Math.max(1, Math.round(3 * ratio))
  let effectiveWidth = window.innerWidth
  if (maxWidth && effectiveWidth > maxWidth) effectiveWidth = maxWidth
  const viewportCount = Math.ceil((effectiveWidth * ratio + size) / (size * 2))
  const initialCount = snapToBucket(Math.max(initial, viewportCount), maxInitial, buckets)
  const maxResizeCount = buckets[buckets.length - 1] ?? 1000
  const heartbeatCount = ref(initialCount)
  const refreshHistory = useDebounceFn(refresh, 250)
  function resizeHeartbeat(count: number) {
    if (count <= heartbeatCount.value) return
    const next = snapToBucket(count, maxResizeCount, buckets)
    if (next <= heartbeatCount.value) return
    heartbeatCount.value = next
    void refreshHistory()
  }
  return { heartbeatCount, resizeHeartbeat }
}
