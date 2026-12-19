import { effectScope, onScopeDispose, watch, type Ref } from 'vue'
import { useDevicePixelRatio, useDocumentVisibility, usePreferredReducedMotion } from '@vueuse/core'

// 跨组件共享页面级浏览器状态，避免 20 个监控行重复注册数十个全局监听器和观察器。
let sharedScope: ReturnType<typeof effectScope> | undefined
let sharedVisibility: ReturnType<typeof useDocumentVisibility> | undefined
let sharedReducedMotion: ReturnType<typeof usePreferredReducedMotion> | undefined
let sharedPixelRatio: Ref<number> | undefined

function ensureSharedState() {
  if (sharedScope) return
  sharedScope = effectScope(true)
  sharedScope.run(() => {
    sharedVisibility = useDocumentVisibility()
    sharedReducedMotion = usePreferredReducedMotion()
    sharedPixelRatio = useDevicePixelRatio().pixelRatio
  })
}

export function useSharedDocumentVisibility() {
  ensureSharedState()
  return sharedVisibility!
}

export function useSharedReducedMotion() {
  ensureSharedState()
  return sharedReducedMotion!
}

export function useSharedPixelRatio() {
  ensureSharedState()
  return sharedPixelRatio!
}

let sharedIntersectionObserver: IntersectionObserver | undefined
const intersectionCallbacks = new WeakMap<Element, Set<(visible: boolean) => void>>()

function getIntersectionObserver() {
  if (sharedIntersectionObserver) return sharedIntersectionObserver
  if (typeof IntersectionObserver === 'undefined') return undefined
  sharedIntersectionObserver = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      const listeners = intersectionCallbacks.get(entry.target)
      if (!listeners) continue
      const visible = entry.isIntersecting
      for (const listener of listeners) listener(visible)
    }
  })
  return sharedIntersectionObserver
}

// 多个组件复用同一个 IntersectionObserver 实例，卸载时自动解绑目标元素。
export function observeSharedIntersection(
  target: Ref<Element | null | undefined>,
  callback: (visible: boolean) => void,
) {
  let observed: Element | null | undefined

  function unobserveCurrent() {
    if (!observed) return
    const listeners = intersectionCallbacks.get(observed)
    if (listeners) {
      listeners.delete(callback)
      if (listeners.size === 0) {
        intersectionCallbacks.delete(observed)
        sharedIntersectionObserver?.unobserve(observed)
      }
    }
    observed = undefined
  }

  watch(
    target,
    (element) => {
      if (element === observed) return
      unobserveCurrent()
      if (!element) return
      const observer = getIntersectionObserver()
      if (!observer) {
        callback(true)
        return
      }
      let listeners = intersectionCallbacks.get(element)
      if (!listeners) {
        listeners = new Set()
        intersectionCallbacks.set(element, listeners)
        observer.observe(element)
      }
      listeners.add(callback)
      observed = element
    },
    { immediate: true, flush: 'post' },
  )

  onScopeDispose(unobserveCurrent)
}
