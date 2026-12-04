<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { TabsRoot, TabsList, TabsTrigger, TabsContent } from 'reka-ui'
import type { Monitor, Group, WebSocketOptions, GRPCOptions } from '@/types'
import { send } from '@/lib/api'
import { defaultHTTPOptions } from '@/lib/http'
import { groupChoices } from '@/lib/groups'
import HTTPOptionsEditor from '@/components/HTTPOptionsEditor.vue'
import HTTPAuthenticationEditor from '@/components/HTTPAuthenticationEditor.vue'
import WebSocketOptionsEditor from '@/components/WebSocketOptionsEditor.vue'
import GRPCOptionsEditor from '@/components/GRPCOptionsEditor.vue'
import MonitorAlertsEditor from '@/components/MonitorAlertsEditor.vue'
import { defaultAlerts } from '@/lib/notifications'
import { useAction, notify } from '@/composables/useFeedback'
import { useMotion } from '@/composables/useMotion'
import Modal from '@/components/Modal.vue'
import Field from '@/components/Field.vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { Switch } from '@/components/ui/switch'
import { Select } from '@/components/ui/select'
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ monitor?: Monitor | null; groups: Group[]; duplicate?: boolean; initialGroupId?: number }>()
const emit = defineEmits<{ saved: [] }>()
const { t } = useI18n()
const groupOptions = computed(() => groupChoices(props.groups))
const { busy, run } = useAction()
function defaultWebSocketOptions(): WebSocketOptions {
  return { mode: 'handshake', connectIP: '', origin: '', subprotocols: [], headers: '' }
}
function defaultGRPCOptions(): GRPCOptions {
  return { security: 'tls', serviceName: '', metadata: '', caCert: '' }
}
function defaults(): Monitor {
  return {
    id: 0,
    name: '',
    type: 'http',
    target: '',
    hideAddress: false,
    port: 443,
    dnsRecord: 'A',
    dnsServer: '',
    expected: '',
    interval: 60,
    retries: 2,
    retryInterval: 10,
    timeout: 10,
    invert: false,
    description: '',
    tags: [],
    groupId: props.initialGroupId ?? 0,
    enabled: true,
    certExpiryWarningDays: null,
    http: defaultHTTPOptions(),
    websocket: defaultWebSocketOptions(),
    grpc: defaultGRPCOptions(),
    alerts: defaultAlerts(),
  }
}
const form = reactive<Monitor>(defaults())
const configured = ref<string[]>([])
const clearSecrets = ref<string[]>([])
const retainedSecrets = computed(() => configured.value.filter((field) => !clearSecrets.value.includes(field)))
function toggleSecret(field: string) {
  clearSecrets.value = clearSecrets.value.includes(field)
    ? clearSecrets.value.filter((value) => value !== field)
    : [...clearSecrets.value, field]
}
const secretLabels: Record<string, string> = {
  'http.auth.password': 'http.password',
  'http.auth.clientSecret': 'http.clientSecret',
  'http.auth.clientKey': 'http.clientKey',
  'http.headers': 'http.headers',
  'http.body': 'http.body',
  'websocket.headers': 'http.headers',
  'grpc.metadata': 'grpc.metadata',
}
const certificateAvailable = computed(() => (form.type === 'http' && form.target.startsWith('https://')) || (form.type === 'websocket' && form.target.startsWith('wss://')) || (form.type === 'grpc' && (form.grpc?.security ?? 'tls') === 'tls'))
const certExpiryWarningDays = computed({
  get: () => form.certExpiryWarningDays ?? '',
  // 空输入保留继承语义，不能转换成代表关闭高亮的 0。
  set: (value: string | number) => { form.certExpiryWarningDays = value === '' ? null : Number(value) },
})
const tags = ref('')
const tab = ref('basics')
const tabScroll = ref<HTMLElement>()
const { animate, reducedMotion } = useMotion()
let ghost: HTMLElement | undefined
watch(tab, async (_, previous) => {
  ghost?.remove()
  if (reducedMotion.value === 'reduce' || !tabScroll.value) return
  const panel = tabScroll.value.querySelector<HTMLElement>(`[data-editor-panel="${previous}"]`)
  if (!panel || !panel.getBoundingClientRect().height) return
  // 旧内容只作无交互的淡出快照，真实表单保持挂载，不丢弃未保存的输入。
  const snapshot = panel.cloneNode(true) as HTMLElement
  snapshot.inert = true
  snapshot.setAttribute('aria-hidden', 'true')
  snapshot.removeAttribute('id')
  snapshot.removeAttribute('role')
  snapshot.removeAttribute('data-editor-panel')
  for (const child of snapshot.querySelectorAll('[id]')) child.removeAttribute('id')
  for (const control of snapshot.querySelectorAll<HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement | HTMLButtonElement>('input, select, textarea, button')) control.disabled = true
  const rect = panel.getBoundingClientRect()
  const parent = tabScroll.value.getBoundingClientRect()
  Object.assign(snapshot.style, { position: 'absolute', left: `${rect.left - parent.left}px`, top: `${rect.top - parent.top + tabScroll.value.scrollTop}px`, width: `${rect.width}px`, pointerEvents: 'none' })
  tabScroll.value.append(snapshot)
  ghost = snapshot
  await nextTick()
  if (!snapshot.isConnected || !open.value) { snapshot.remove(); return }
  const current = tabScroll.value?.querySelector<HTMLElement>(`[data-editor-panel="${tab.value}"]`)
  animate(current, [{ opacity: 0 }, { opacity: 1 }], 180)
  const animation = animate(snapshot, [{ opacity: 1 }, { opacity: 0 }], 180)
  if (animation) void animation.finished.catch(() => {}).finally(() => snapshot.remove())
  else snapshot.remove()
})
onBeforeUnmount(() => ghost?.remove())
watch(
  () => form.type,
  (type) => {
    if (type !== 'http' && (tab.value === 'http' || tab.value === 'auth')) tab.value = 'basics'
    if (type !== 'websocket' && tab.value === 'websocket') tab.value = 'basics'
    if (type !== 'grpc' && tab.value === 'grpc') tab.value = 'basics'
  },
)
watch(open, (value) => {
  if (!value) {
    // 弹窗关闭后及时清理敏感凭据，避免明文密码、密钥和自定义头滞留在常驻组件内存中。
    form.http = defaultHTTPOptions()
    form.websocket = defaultWebSocketOptions()
    form.grpc = defaultGRPCOptions()
    configured.value = []
    clearSecrets.value = []
    return
  }
  tab.value = 'basics'
  const next = props.monitor || defaults()
  configured.value = [...(next.configured || [])]
  clearSecrets.value = []
  // 逐字段复制，避免把列表接口的 summary 等只读数据发送到配置接口。
  for (const key of Object.keys(defaults()) as (keyof Monitor)[]) {
    if (key === 'http' || key === 'websocket' || key === 'grpc' || key === 'alerts') continue
    const value = next[key]
    if (Array.isArray(value)) Object.assign(form, { [key]: [...value] })
    else Object.assign(form, { [key]: value })
  }
  const httpDefaults = defaultHTTPOptions()
  form.http = {
    ...httpDefaults,
    ...next.http,
    validStatusCodes: [...(next.http?.validStatusCodes || httpDefaults.validStatusCodes)],
    auth: { ...httpDefaults.auth, ...next.http?.auth },
  }
  form.websocket = {
    ...defaultWebSocketOptions(),
    ...next.websocket,
    subprotocols: [...(next.websocket?.subprotocols || [])],
  }
  form.alerts = JSON.parse(JSON.stringify(next.alerts || defaultAlerts()))
  form.grpc = { ...defaultGRPCOptions(), ...next.grpc }
  if (form.alerts) form.alerts.service.failureThreshold ||= 1
  if (props.duplicate && props.monitor) {
    // 副本使用新增接口；按后端的 200 字节上限预留名称后缀，避免截断 Unicode 字符。
    form.id = 0
    const suffix = t('monitor.copyNameSuffix')
    const encoder = new TextEncoder()
    let name = ''
    for (const character of next.name) {
      if (encoder.encode(name + character + suffix).length > 200) break
      name += character
    }
    form.name = name + suffix
  }
  tags.value = next.tags.join(', ')
})
async function submit(event: Event) {
  if (busy.value) return
  const element = event.currentTarget as HTMLFormElement
  const invalid = element.querySelector<HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement>(
    'input:invalid, select:invalid, textarea:invalid',
  )
  if (invalid) {
    // 隐藏页签也保留配置；校验失败时先切到对应页签，再定位具体字段。
    const panel = invalid.closest<HTMLElement>('[data-editor-panel]')
    tab.value = panel?.dataset.editorPanel || 'basics'
    await nextTick()
    invalid.focus()
    invalid.reportValidity()
    return
  }
  await run(async () => {
    const payload = {
      ...form,
      clearSecrets: clearSecrets.value,
      copyFrom: props.duplicate ? props.monitor?.id : undefined,
      port: Number(form.port),
      groupId: Number(form.groupId),
      interval: Number(form.interval),
      retries: Number(form.retries),
      retryInterval: Number(form.retryInterval),
      timeout: Number(form.timeout),
      tags: tags.value
        .split(/[,，]/)
        .map((v) => v.trim())
        .filter(Boolean),
    }
    if (payload.http)
      payload.http = { ...payload.http, maxRedirects: Number(payload.http.maxRedirects) }
    if (form.type !== 'http') delete payload.http
    if (form.type !== 'websocket') delete payload.websocket
    if (form.type !== 'grpc') delete payload.grpc
    const path = '/admin/monitors' + (form.id ? `/${form.id}` : '')
    await send(path, form.id ? 'PUT' : 'POST', payload)
    notify(t('common.saved'))
    open.value = false
    emit('saved')
  })
}
</script>
<template>
  <Modal
    v-model:open="open"
    :title="duplicate ? t('monitor.duplicate') : monitor ? t('monitor.edit') : t('monitor.add')"
    :description="t('monitor.privateHint')"
    wide
    :busy="busy"
  >
    <form class="editor-form monitor-editor-form" novalidate @submit.prevent="submit">
      <TabsRoot v-model="tab" class="monitor-editor-tabs">
        <TabsList class="editor-tabs" :aria-label="t('monitor.editorTabs')">
          <TabsTrigger value="basics" class="editor-tab">{{ t('monitor.basics') }}</TabsTrigger>
          <TabsTrigger v-if="form.type === 'http'" value="http" class="editor-tab">
            {{ t('http.options') }}
          </TabsTrigger>
          <TabsTrigger v-if="form.type === 'websocket'" value="websocket" class="editor-tab">{{ t('websocket.options') }}</TabsTrigger>
          <TabsTrigger v-if="form.type === 'grpc'" value="grpc" class="editor-tab">{{ t('grpc.options') }}</TabsTrigger>
          <TabsTrigger value="probe" class="editor-tab">{{ t('monitor.advanced') }}</TabsTrigger>
          <TabsTrigger v-if="form.type === 'http'" value="auth" class="editor-tab">
            {{ t('http.authentication') }}
          </TabsTrigger>
          <TabsTrigger value="alerts" class="editor-tab">{{ t('notification.alerts') }}</TabsTrigger>
        </TabsList>
        <div ref="tabScroll" class="editor-tab-scroll">
          <TabsContent value="alerts" force-mount v-show="tab === 'alerts'" data-editor-panel="alerts">
            <MonitorAlertsEditor :model-value="form.alerts" :active="open" :busy="busy" :certificate-available="certificateAvailable" @update:model-value="form.alerts = $event" />
          </TabsContent>
          <TabsContent
            value="basics"
            force-mount
            v-show="tab === 'basics'"
            data-editor-panel="basics"
          >
            <fieldset :disabled="busy" class="form-section">
              <legend>{{ t('monitor.basics') }}</legend>
              <div class="form-grid">
                <Field id="monitor-name" :label="t('common.name')" required>
                  <Input
                    id="monitor-name"
                    v-model="form.name"
                    required
                    maxlength="200"
                    :placeholder="t('monitor.nameExample')"
                  />
                </Field>
                <Field id="monitor-type" :label="t('monitor.type')">
                  <Select
                    id="monitor-type"
                    v-model="form.type"
                    :disabled="busy"
                    :options="(['http', 'websocket', 'grpc', 'tcp', 'ping', 'dns'] as const).map((kind) => ({ value: kind, label: t(`monitor.${kind}`) }))"
                  />
                </Field>
                <Field
                  id="monitor-target"
                  :label="form.type === 'http' || form.type === 'websocket' ? t('monitor.target') : t('monitor.host')"
                  :hint="form.type === 'ping' ? t('monitor.pingHint') : undefined"
                  required
                  class="col-span-full"
                >
                  <Input
                    id="monitor-target"
                    v-model="form.target"
                    required
                    :type="form.type === 'http' || form.type === 'websocket' ? 'url' : 'text'"
                    :placeholder="
                      form.type === 'websocket' ? t('websocket.targetExample') : form.type === 'http' ? t('monitor.targetExample') : t('monitor.hostExample')
                    "
                  />
                </Field>
                <div class="toggle-row col-span-full">
                  <div>
                    <label for="monitor-hide-address">{{ t('monitor.hideAddress') }}</label>
                    <p>{{ t('monitor.hideAddressHint') }}</p>
                  </div>
                  <Switch id="monitor-hide-address" v-model="form.hideAddress" />
                </div>
                <Field
                  v-if="form.type === 'tcp' || form.type === 'grpc'"
                  id="monitor-port"
                  :label="t('monitor.port')"
                  required
                >
                  <Input
                    id="monitor-port"
                    v-model.number="form.port"
                    type="number"
                    min="1"
                    max="65535"
                    required
                  />
                </Field>
                <template v-if="form.type === 'dns'">
                  <Field id="dns-record" :label="t('monitor.dnsRecord')">
                    <Select
                      id="dns-record"
                      v-model="form.dnsRecord"
                      :disabled="busy"
                      :options="['A', 'AAAA', 'CNAME', 'MX', 'NS', 'TXT'].map((kind) => ({ value: kind, label: kind }))"
                    />
                  </Field>
                  <Field
                    id="dns-server"
                    :label="t('monitor.dnsServer')"
                    :hint="t('monitor.dnsServerHint')"
                  >
                    <Input
                      id="dns-server"
                      v-model="form.dnsServer"
                      :placeholder="t('monitor.dnsExample')"
                    />
                  </Field>
                  <Field
                    id="dns-expected"
                    :label="t('monitor.expected')"
                    :hint="t('monitor.expectedHint')"
                    class="col-span-full"
                  >
                    <Input id="dns-expected" v-model="form.expected" />
                  </Field>
                </template>
                <Field id="monitor-group" :label="t('monitor.group')">
                  <Select
                    id="monitor-group"
                    v-model="form.groupId"
                    :disabled="busy"
                    :options="[{ value: 0, label: t('common.ungrouped') }, ...groupOptions.map((group) => ({ value: group.id, label: group.label }))]"
                  />
                </Field>
                <Field id="monitor-tags" :label="t('monitor.tags')" :hint="t('monitor.tagsHint')">
                  <Input id="monitor-tags" v-model="tags" />
                </Field>
                <Field
                  id="monitor-description"
                  :label="t('common.description')"
                  class="col-span-full"
                >
                  <Textarea id="monitor-description" v-model="form.description" maxlength="4000" />
                </Field>
              </div>
            </fieldset>
          </TabsContent>
          <TabsContent
            v-if="form.type === 'http' && form.http"
            value="http"
            force-mount
            v-show="tab === 'http'"
            data-editor-panel="http"
          >
            <HTTPOptionsEditor v-model="form.http" :busy="busy" :configured="retainedSecrets" />
          </TabsContent>
          <TabsContent value="probe" force-mount v-show="tab === 'probe'" data-editor-panel="probe">
            <fieldset :disabled="busy" class="form-section">
              <legend>{{ t('monitor.advanced') }}</legend>
              <div class="form-grid">
                <Field
                  id="monitor-interval"
                  :label="`${t('monitor.interval')} (${t('common.seconds')})`"
                  :hint="t('monitor.intervalHint', { min: form.type === 'ping' ? 1 : 5 })"
                >
                  <Input
                    id="monitor-interval"
                    v-model.number="form.interval"
                    type="number"
                    :min="form.type === 'ping' ? 1 : 5"
                    max="86400"
                    required
                  />
                </Field>
                <Field
                  id="monitor-timeout"
                  :label="`${t('monitor.timeout')} (${t('common.seconds')})`"
                >
                  <Input
                    id="monitor-timeout"
                    v-model.number="form.timeout"
                    type="number"
                    min="1"
                    max="120"
                    required
                  />
                </Field>
                <Field
                  id="monitor-retries"
                  :label="t('monitor.retries')"
                  :hint="t('monitor.retriesHint')"
                >
                  <Input
                    id="monitor-retries"
                    v-model.number="form.retries"
                    type="number"
                    min="0"
                    max="10"
                    required
                  />
                </Field>
                <Field
                  id="monitor-retry-interval"
                  :label="`${t('monitor.retryInterval')} (${t('common.seconds')})`"
                >
                  <Input
                    id="monitor-retry-interval"
                    v-model.number="form.retryInterval"
                    type="number"
                    min="1"
                    max="3600"
                    required
                  />
                </Field>
                <Field v-if="certificateAvailable" id="monitor-cert-expiry-warning" :label="t('settings.certExpiryWarning')" :hint="t('monitor.certExpiryWarningHint')" class="col-span-full">
                  <Input id="monitor-cert-expiry-warning" v-model.number="certExpiryWarningDays" type="number" min="0" max="3650" step="1" :placeholder="t('monitor.inheritCertExpiryWarning')" />
                </Field>
              </div>
              <div class="toggle-row">
                <div>
                  <label for="monitor-invert">{{ t('monitor.invert') }}</label>
                  <p>{{ t('monitor.invertHint') }}</p>
                </div>
                <Switch id="monitor-invert" v-model="form.invert" />
              </div>
              <div class="toggle-row">
                <div>
                  <label for="monitor-enabled">{{ t('monitor.start') }}</label>
                  <p>{{ t('monitor.activeHint') }}</p>
                </div>
                <Switch id="monitor-enabled" v-model="form.enabled" />
              </div>
            </fieldset>
          </TabsContent>
          <TabsContent v-if="form.type === 'websocket' && form.websocket" value="websocket" force-mount v-show="tab === 'websocket'" data-editor-panel="websocket">
            <WebSocketOptionsEditor v-model="form.websocket" :busy="busy" :configured="retainedSecrets" />
          </TabsContent>
          <TabsContent v-if="form.type === 'grpc' && form.grpc" value="grpc" force-mount v-show="tab === 'grpc'" data-editor-panel="grpc">
            <GRPCOptionsEditor v-model="form.grpc" :busy="busy" :configured="retainedSecrets" />
          </TabsContent>
          <TabsContent
            v-if="form.type === 'http' && form.http"
            value="auth"
            force-mount
            v-show="tab === 'auth'"
            data-editor-panel="auth"
          >
            <HTTPAuthenticationEditor v-model="form.http" :busy="busy" :configured="retainedSecrets" />
          </TabsContent>
          <fieldset v-if="configured.length" class="form-section monitor-editor-secrets" :disabled="busy">
            <legend>{{ t('monitorSecrets.title') }}</legend>
            <p class="field-hint">{{ t('monitorSecrets.hint') }}</p>
            <div class="flex flex-wrap gap-2">
              <Button
                v-for="field in configured"
                :key="field"
                type="button"
                size="sm"
                variant="outline"
                :aria-pressed="clearSecrets.includes(field)"
                @click="toggleSecret(field)"
              >
                {{ t(clearSecrets.includes(field) ? 'monitorSecrets.undoClear' : 'monitorSecrets.clear', { field: t(secretLabels[field] || field) }) }}
              </Button>
            </div>
          </fieldset>
        </div>
      </TabsRoot>
      <div class="form-actions">
        <Button type="button" variant="outline" :disabled="busy" @click="open = false">
          {{ t('common.cancel') }}
        </Button>
        <Button type="submit" :disabled="busy">
          {{ busy ? t('common.saving') : t('common.save') }}
        </Button>
      </div>
    </form>
  </Modal>
</template>
