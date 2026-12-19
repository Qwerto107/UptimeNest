import { createRouter, createWebHistory } from 'vue-router'
import { request } from '@/lib/api'
import { ensureAdminLocale } from '@/i18n'
import { loadBootstrap, readInlineBootstrapSync } from '@/composables/useApp'
import StatusView from '@/views/StatusView.vue'
import type { Session } from '@/types'

export const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', component: () => import('@/views/HomeView.vue') },
    {
      // 公开状态页作为主要入口静态打包，避免首屏跳转后再发一轮路由分块请求。
      path: '/status/:slug',
      component: StatusView,
    },
    { path: '/admin/login', component: () => import('@/views/LoginView.vue') },
    {
      path: '/admin',
      component: () => import('@/layouts/AdminLayout.vue'),
      meta: { admin: true },
      children: [
        { path: '', redirect: '/admin/monitors' },
        {
          path: 'monitors',
          component: () => import('@/views/MonitorsView.vue'),
        },
        {
          path: 'monitors/:id',
          component: () => import('@/views/MonitorDetailView.vue'),
        },
        { path: 'groups', redirect: '/admin/monitors' },
        { path: 'panels', component: () => import('@/views/PanelsView.vue') },
        { path: 'notifications', component: () => import('@/views/NotificationsView.vue') },
        {
          path: 'settings',
          component: () => import('@/views/SettingsView.vue'),
        },
        { path: 'account', component: () => import('@/views/AccountView.vue') },
      ],
    },
    {
      path: '/:pathMatch(.*)*',
      component: () => import('@/views/NotFoundView.vue'),
    },
  ],
  scrollBehavior: () => ({ top: 0 }),
})

let sessionVerifiedAt = 0
const SESSION_CACHE_MS = 30_000

export function clearSessionCache() {
  sessionVerifiedAt = 0
}

router.beforeEach(async (to) => {
  if (to.path === '/') {
    // 优先使用服务端内联的引导数据完成 0 RTT 跳转，缺失时再回退接口请求。
    const inline = readInlineBootstrapSync()
    if (inline) {
      if (inline.entryPage === 'admin') return '/admin'
      if (inline.defaultPanel) return `/status/${encodeURIComponent(inline.defaultPanel)}`
      return true
    }
    try {
      const value = await loadBootstrap()
      if (value.entryPage === 'admin') return '/admin'
      if (value.defaultPanel) return `/status/${encodeURIComponent(value.defaultPanel)}`
    } catch {
      // 入口配置读取失败时，由首页保留错误提示和重试入口。
    }
    return true
  }
  const isAdminRoute = to.path.startsWith('/admin')
  if (isAdminRoute) {
    // 同步先读取内联引导语言，并行加载对应语言的后台完整词典。
    const inline = readInlineBootstrapSync()
    const localePromise = ensureAdminLocale(inline?.language)
    if (!to.meta.admin) {
      await localePromise
      return true
    }
    // 后台切页短时复用会话检查结果，避免每次跳转都串行阻塞一次 RTT；401 事件与登出会立即失效缓存。
    if (Date.now() - sessionVerifiedAt < SESSION_CACHE_MS) {
      await localePromise
      return true
    }
    try {
      const [session] = await Promise.all([
        request<Session>('/admin/session'),
        localePromise,
      ])
      if (!session.authenticated) {
        sessionVerifiedAt = 0
        return '/admin/login'
      }
      sessionVerifiedAt = Date.now()
    } catch {
      await localePromise
      sessionVerifiedAt = 0
      return '/admin/login'
    }
    return true
  }
  return true
})
