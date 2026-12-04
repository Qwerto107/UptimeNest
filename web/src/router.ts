import { createRouter, createWebHistory } from 'vue-router'
import { request } from '@/lib/api'
import { loadBootstrap } from '@/composables/useApp'
import type { Session } from '@/types'

export const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', component: () => import('@/views/HomeView.vue') },
    {
      path: '/status/:slug',
      component: () => import('@/views/StatusView.vue'),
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
    // 确认路由前解析入口，避免先显示首页标题栏再跳转到状态页。
    try {
      const value = await loadBootstrap()
      if (value.entryPage === 'admin') return '/admin'
      if (value.defaultPanel) return `/status/${encodeURIComponent(value.defaultPanel)}`
    } catch {
      // 入口配置读取失败时，由首页保留错误提示和重试入口。
    }
    return true
  }
  if (!to.meta.admin) return true
  // 后台切页短时复用会话检查结果，避免每次跳转都串行阻塞一次 RTT；401 事件与登出会立即失效缓存。
  if (Date.now() - sessionVerifiedAt < SESSION_CACHE_MS) return true
  try {
    const session = await request<Session>('/admin/session')
    if (!session.authenticated) {
      sessionVerifiedAt = 0
      return '/admin/login'
    }
    sessionVerifiedAt = Date.now()
  } catch {
    sessionVerifiedAt = 0
    return '/admin/login'
  }
  return true
})
