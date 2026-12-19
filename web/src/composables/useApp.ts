import { computed, ref } from 'vue'
import { i18n, normalizeLocale, setAppLocale } from '@/i18n'
import type { Bootstrap } from '@/types'
import { request } from '@/lib/api'

export const bootstrap = ref<Bootstrap>()
export const timezone = ref('Asia/Singapore')
export const siteName = computed(() => bootstrap.value?.siteName || i18n.global.t('common.brand'))
export const dark = ref(false)
let bootstrapRequest: Promise<Bootstrap> | undefined
let bootstrapLoadedAt = 0
let inlineBootstrapConsumed = false

export function setTheme(value: boolean) {
  dark.value = value
  document.documentElement.classList.toggle('dark', value)
  try {
    localStorage.setItem('uptimenest-theme', value ? 'dark' : 'light')
  } catch {
    /* 浏览器禁用存储时仍允许当前会话切换。 */
  }
}

export function initTheme() {
  try {
    dark.value = localStorage.getItem('uptimenest-theme') === 'dark'
  } catch {
    dark.value = false
  }
  document.documentElement.classList.toggle('dark', dark.value)
}

// 消费服务端注入在 HTML 中的首屏引导数据，仅读取一次，后续显式刷新仍请求接口。
function consumeInlineBootstrap(): Bootstrap | undefined {
  if (inlineBootstrapConsumed) return undefined
  inlineBootstrapConsumed = true
  const script = document.getElementById('uptimenest-bootstrap')
  if (!script?.textContent) return undefined
  try {
    const parsed = JSON.parse(script.textContent) as Partial<Bootstrap>
    if (!parsed || typeof parsed !== 'object' || typeof parsed.timezone !== 'string') return undefined
    return parsed as Bootstrap
  } catch {
    return undefined
  }
}

function applyBootstrapSync(value: Bootstrap) {
  const language = normalizeLocale(value.language)
  i18n.global.locale.value = language
  document.documentElement.lang = language
  bootstrap.value = value
  timezone.value = value.timezone
  bootstrapLoadedAt = Date.now()
}

// 启动阶段同步应用内联引导配置，避免首次进入根路径时额外等待网络请求。
export function readInlineBootstrapSync(): Bootstrap | undefined {
  if (bootstrap.value) return bootstrap.value
  const inline = consumeInlineBootstrap()
  if (!inline) return undefined
  applyBootstrapSync(inline)
  return inline
}

export async function loadBootstrap(maxAge = 60000) {
  if (maxAge > 0 && !bootstrap.value) {
    const inline = readInlineBootstrapSync()
    if (inline) {
      await setAppLocale(inline.language)
      return inline
    }
  }
  if (bootstrap.value && Date.now() - bootstrapLoadedAt < maxAge) return bootstrap.value
  if (bootstrapRequest) return bootstrapRequest
  bootstrapRequest = (async () => {
    const value = await request<Bootstrap>('/public/bootstrap', { revalidate: true })
    await setAppLocale(value.language)
    bootstrap.value = value
    timezone.value = value.timezone
    bootstrapLoadedAt = Date.now()
    return value
  })()
  try { return await bootstrapRequest }
  finally { bootstrapRequest = undefined }
}
