<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { ArrowLeft, Pencil, Copy, Pause, Play, Trash2 } from 'lucide-vue-next'
import type { Monitor, MonitorView, Group, Heartbeat, MonitorLog, Settings, LatencyHistory } from '@/types'
import { request, send } from '@/lib/api'
import { useResource } from '@/composables/useResource'
import { useHeartbeatCount } from '@/composables/useHeartbeatCount'
import { useAction, notify } from '@/composables/useFeedback'
import { percent, latency, formatTime } from '@/lib/format'
import LoadState from '@/components/LoadState.vue'
import EmptyState from '@/components/EmptyState.vue'
import HeartbeatStrip from '@/components/HeartbeatStrip.vue'
import LatencyHistoryChart from '@/components/LatencyHistoryChart.vue'
import AnimatedValue from '@/components/AnimatedValue.vue'
import StatusBadge from '@/components/StatusBadge.vue'
import ConnectionDetails from '@/components/ConnectionDetails.vue'
import MonitorEditor from '@/components/MonitorEditor.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
const { t } = useI18n()
const route = useRoute()
const id = Number(route.params.id)
const tab = ref<'heartbeats' | 'logs'>('heartbeats')
const editorOpen = ref(false)
const editorMonitor = ref<Monitor>()
const duplicating = ref(false)
const clearOpen = ref(false)
const { busy, run } = useAction()
const olderBeats = shallowRef<Heartbeat[]>([])
const olderLogs = shallowRef<MonitorLog[]>([])
const hasMoreBeats = ref(true)
const hasMoreLogs = ref(true)
// 详情页首屏按 160 条上限对齐后端缓存分桶，容器更宽时再按需补取。
const { heartbeatCount, resizeHeartbeat } = useHeartbeatCount(60, () => void refresh(), 160)
let cachedGroups: Group[] | null = null
let cachedRetentionDays: number | null = null
let loadMoreController: AbortController | null = null
const { data, loading, error, refresh } = useResource(async (signal) => {
  // 分组与保留天数极少变化，仅首次加载获取，避免每 15 秒轮询重复请求静态配置。
  const [monitor, beats, logs, groups, settings] = await Promise.all([
    request<MonitorView>(`/admin/monitors/${id}?heartbeatCount=${heartbeatCount.value}`, { signal }),
    request<Heartbeat[]>(`/admin/monitors/${id}/heartbeats`, { signal }),
    request<MonitorLog[]>(`/admin/monitors/${id}/logs`, { signal }),
    cachedGroups ? Promise.resolve(cachedGroups) : request<Group[]>('/admin/groups', { signal }),
    cachedRetentionDays !== null ? Promise.resolve(null) : request<Settings>('/admin/settings', { signal }),
  ])
  cachedGroups = groups
  if (settings) cachedRetentionDays = settings.retentionDays
  return {
    monitor,
    groups,
    beats,
    logs,
    retentionDays: cachedRetentionDays ?? 30,
  }
}, 15000)
const latencyRanges = ['1h', '3h', '6h', '12h', '24h', '3d', '1w'] as const
const latencyRange = ref<typeof latencyRanges[number]>('24h')
const { data: latencyData, loading: latencyLoading, refreshing: latencyRefreshing, error: latencyError, refresh: refreshLatency } = useResource(async (signal) => {
  const range = latencyRange.value
  const history = await request<LatencyHistory>(`/admin/monitors/${id}/latency?range=${range}`, { signal })
  return { range, history }
}, 60000)
// 切换范围时不显示上一档数据，复用资源的取消请求机制防止旧响应覆盖新范围。
const latencyHistory = computed(() => latencyData.value?.range === latencyRange.value ? latencyData.value.history : undefined)
watch(latencyRange, () => void refreshLatency())
watch(data, (value) => {
  if (!value) return
  // 清空后不足一页时，丢弃已缓存的更早记录，避免已删除历史重新出现。
  if (value.beats.length < 100) olderBeats.value = []
  if (value.logs.length < 100) olderLogs.value = []
})
// 自动刷新和向前分页可能重叠，按主键去重后再按时间排序。
function merge<T extends { id: number; time: number }>(recent: T[], older: T[]): T[] {
  const cutoff = Date.now() - (data.value?.retentionDays || 30) * 86400000
  return [...new Map([...older, ...recent].map((item) => [item.id, item])).values()]
    .filter((item) => item.time >= cutoff)
    .sort((a, b) => b.time - a.time || b.id - a.id)
}
const beats = computed(() => merge(data.value?.beats || [], olderBeats.value))
const logs = computed(() => merge(data.value?.logs || [], olderLogs.value))
const canLoadMore = computed(() => {
  if (tab.value === 'heartbeats')
    return hasMoreBeats.value && (data.value?.beats.length || 0) >= 100
  return hasMoreLogs.value && (data.value?.logs.length || 0) >= 100
})
async function loadMore() {
  loadMoreController?.abort()
  const controller = new AbortController()
  loadMoreController = controller
  await run(async () => {
    if (tab.value === 'heartbeats') {
      const before = beats.value.at(-1)
      if (!before) return
      const items = await request<Heartbeat[]>(
        `/admin/monitors/${id}/heartbeats?before=${before.id}&beforeTime=${before.time}`,
        { signal: controller.signal },
      )
      olderBeats.value = [...olderBeats.value, ...items]
      hasMoreBeats.value = items.length === 100
    } else {
      const before = logs.value.at(-1)
      if (!before) return
      const items = await request<MonitorLog[]>(
        `/admin/monitors/${id}/logs?before=${before.id}&beforeTime=${before.time}`,
        { signal: controller.signal },
      )
      olderLogs.value = [...olderLogs.value, ...items]
      hasMoreLogs.value = items.length === 100
    }
  })
}
onBeforeUnmount(() => loadMoreController?.abort())
async function edit(duplicate = false) {
  await run(async () => {
    editorMonitor.value = await request<Monitor>(`/admin/monitors/${id}/config`)
    duplicating.value = duplicate
    editorOpen.value = true
  })
}
async function toggle() {
  if (!data.value?.monitor) return
  const enabled = !data.value.monitor.enabled
  await run(async () => {
    await send(`/admin/monitors/${id}/enabled`, 'PUT', { enabled })
    notify(enabled ? t('monitor.enabledToast') : t('monitor.pausedToast'))
    await refresh()
  })
}
async function clearHistory() {
  const kind = tab.value
  await run(async () => {
    const result = await send<{ deleted: number }>(`/admin/monitors/${id}/${kind}`, 'DELETE')
    olderBeats.value = []
    olderLogs.value = []
    hasMoreBeats.value = true
    hasMoreLogs.value = true
    clearOpen.value = false
    notify(t('monitor.cleared', { count: result.deleted }))
    await Promise.all([refresh(), refreshLatency()])
  })
}
</script>
<template>
  <RouterLink to="/admin/monitors" class="back-link">
    <ArrowLeft :size="16" />
    {{ t('nav.monitors') }}
  </RouterLink>
  <LoadState :loading="loading" :error="error" :has-data="!!data" @retry="refresh" />
  <template v-if="data?.monitor">
    <div class="page-heading detail-heading">
      <div>
        <div class="flex flex-wrap items-center gap-3">
          <h1>{{ data.monitor.name }}</h1>
          <StatusBadge :status="data.monitor.summary.status" />
        </div>
        <p class="break-all">
          {{ data.monitor.target }}
          <template v-if="data.monitor.type === 'tcp' || data.monitor.type === 'grpc'">:{{ data.monitor.port }}</template>
        </p>
      </div>
      <div class="flex flex-wrap gap-2">
        <Button variant="outline" :disabled="busy" @click="toggle">
          <Pause v-if="data.monitor.enabled" />
          <Play v-else />
          {{ data.monitor.enabled ? t('monitor.pause') : t('monitor.start') }}
        </Button>
        <Button variant="outline" @click="edit(true)">
          <Copy />
          {{ t('monitor.duplicate') }}
        </Button>
        <Button @click="edit()">
          <Pencil />
          {{ t('common.edit') }}
        </Button>
      </div>
    </div>
    <section class="detail-summary">
      <div class="detail-stats">
        <div>
          <span>{{ t('status.uptimeShort') }}</span>
          <strong><AnimatedValue :value="percent(data.monitor.summary.uptime)" /></strong>
        </div>
        <div>
          <span>{{ t('monitor.latency') }}</span>
          <strong><AnimatedValue :value="latency(data.monitor.summary.latest?.latency)" /></strong>
        </div>
        <div>
          <span>{{ t('monitor.interval') }}</span>
          <strong>
            {{ data.monitor.interval }}
            <small>{{ t('common.seconds') }}</small>
          </strong>
        </div>
      </div>
      <HeartbeatStrip :beats="data.monitor.summary.heartbeats" @capacity="resizeHeartbeat" />
      <p class="field-hint mt-2">{{ t('status.heartbeatHint') }}</p>
      <LatencyHistoryChart :history="latencyHistory" :interval="data.monitor.interval" :loading="latencyLoading || (!latencyHistory && latencyRefreshing)">
        <template #controls>
          <div class="latency-ranges" role="group" :aria-label="t('status.latencyRange')">
            <button v-for="range in latencyRanges" :key="range" type="button" :aria-pressed="latencyRange === range" @click="latencyRange = range">{{ t(`status.latencyRanges.${range}`) }}</button>
          </div>
        </template>
      </LatencyHistoryChart>
      <div v-if="latencyError && !latencyRefreshing" class="flex flex-wrap items-center gap-2 text-sm text-destructive" role="alert">
        {{ latencyError }}
        <Button variant="outline" size="sm" @click="refreshLatency">{{ t('common.retry') }}</Button>
      </div>
      <ConnectionDetails :beat="data.monitor.summary.latest" />
      <p v-if="data.monitor.description" class="detail-description">
        {{ data.monitor.description }}
      </p>
      <div v-if="data.monitor.tags.length" class="mt-3 flex gap-1">
        <Badge v-for="tag in data.monitor.tags" :key="tag">{{ tag }}</Badge>
      </div>
    </section>
    <section class="history-section">
      <header class="history-header">
        <div class="history-tabs" role="tablist">
          <button
            id="tab-heartbeats"
            role="tab"
            :aria-selected="tab === 'heartbeats'"
            aria-controls="history-content"
            :class="{ active: tab === 'heartbeats' }"
            @click="tab = 'heartbeats'"
          >
            {{ t('monitor.heartbeats') }}
          </button>
          <button
            id="tab-logs"
            role="tab"
            :aria-selected="tab === 'logs'"
            aria-controls="history-content"
            :class="{ active: tab === 'logs' }"
            @click="tab = 'logs'"
          >
            {{ t('monitor.logs') }}
          </button>
        </div>
        <Button
          variant="ghost"
          size="sm"
          class="text-destructive"
          :disabled="busy"
          @click="clearOpen = true"
        >
          <Trash2 />
          {{ tab === 'heartbeats' ? t('monitor.clearHeartbeats') : t('monitor.clearLogs') }}
        </Button>
      </header>
      <p v-if="tab === 'logs'" class="history-hint">
        {{ t('monitor.logHint') }}
      </p>
      <div
        id="history-content"
        role="tabpanel"
        :aria-labelledby="`tab-${tab}`"
        class="history-content"
      >
        <EmptyState
          v-if="!(tab === 'heartbeats' ? beats.length : logs.length)"
          :title="t('common.empty')"
          :description="t('monitor.historyEmpty')"
        />
        <div v-else class="table-scroll">
          <table class="history-table">
            <thead>
              <tr>
                <th>{{ t('common.time') }}</th>
                <th>{{ t('common.status') }}</th>
                <th v-if="tab === 'heartbeats'">{{ t('monitor.latency') }}</th>
                <th>{{ t('monitor.result') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in tab === 'heartbeats' ? beats : logs" :key="item.id">
                <td class="tabular-nums whitespace-nowrap">
                  {{ formatTime(item.time) }}
                </td>
                <td><StatusBadge :status="item.status" /></td>
                <td v-if="tab === 'heartbeats'" class="tabular-nums whitespace-nowrap">
                  {{ latency((item as Heartbeat).latency) }}
                </td>
                <td class="history-message">{{ item.message }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <div v-if="canLoadMore" class="history-more">
          <Button variant="outline" :disabled="busy" @click="loadMore">
            {{ t('common.loadMore') }}
          </Button>
        </div>
      </div>
    </section>
    <MonitorEditor
      v-model:open="editorOpen"
      :monitor="editorMonitor"
      :duplicate="duplicating"
      :groups="data.groups"
      @saved="refresh"
    />
    <ConfirmDialog
      v-model:open="clearOpen"
      :title="t('monitor.clearTitle', { kind: t(`monitor.${tab}`) })"
      :description="
        t('monitor.clearDescription', {
          name: data.monitor.name,
          kind: t(`monitor.${tab}`),
        })
      "
      :busy="busy"
      @confirm="clearHistory"
    />
  </template>
</template>

<style scoped>
.latency-ranges {
  display: flex;
  flex-wrap: wrap;
  max-width: 100%;
  gap: 2px;
  padding: 3px;
  border: 1px solid var(--border);
  border-radius: 12px;
}
.latency-ranges button {
  min-height: 32px;
  padding: 4px 12px;
  border-radius: 8px;
  color: var(--muted-foreground);
  font-size: 14px;
  line-height: 20px;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  cursor: pointer;
}
.latency-ranges button:hover { color: var(--foreground); background: var(--muted); }
.latency-ranges button[aria-pressed='true'] { color: var(--foreground); background: var(--muted); }
.latency-ranges button:focus-visible { outline: 2px solid var(--ring); outline-offset: 2px; }
</style>
