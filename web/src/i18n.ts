import { createI18n } from 'vue-i18n'
import publicZhCN from './locales/public.zh-CN'
import publicEnUS from './locales/public.en-US'

export type AppLocale = 'en-US' | 'zh-CN'

// 首屏仅内置公开状态页所需词典，管理后台与通知文案在进入后台时按需加载。
export const i18n = createI18n({
  legacy: false,
  locale: 'en-US',
  fallbackLocale: 'en-US',
  messages: { 'en-US': publicEnUS, 'zh-CN': publicZhCN },
})

const loadedAdminLocales = new Set<AppLocale>()
const loadingAdminLocales = new Map<AppLocale, Promise<void>>()
let adminLocaleActive = false

export function normalizeLocale(language?: string): AppLocale {
  if (language === 'zh-CN') return 'zh-CN'
  return 'en-US'
}

// 进入管理后台或登录页前加载当前语言的完整词典，避免后台文案缺失。
export async function ensureAdminLocale(language?: string): Promise<void> {
  adminLocaleActive = true
  const locale = normalizeLocale(language ?? i18n.global.locale.value)
  if (loadedAdminLocales.has(locale)) return
  const existing = loadingAdminLocales.get(locale)
  if (existing) {
    await existing
    return
  }
  const task = (async () => {
    const messages = locale === 'zh-CN'
      ? (await import('./locales/zh-CN')).default
      : (await import('./locales/en-US')).default
    i18n.global.setLocaleMessage(locale, messages)
    loadedAdminLocales.add(locale)
  })()
  loadingAdminLocales.set(locale, task)
  try {
    await task
  } finally {
    loadingAdminLocales.delete(locale)
  }
}

// 同步切换应用语言；若已处于后台上下文，先补齐目标语言的后台词典。
export async function setAppLocale(language?: string): Promise<AppLocale> {
  const locale = normalizeLocale(language)
  if (adminLocaleActive && !loadedAdminLocales.has(locale)) {
    await ensureAdminLocale(locale)
  }
  i18n.global.locale.value = locale
  document.documentElement.lang = locale
  return locale
}
