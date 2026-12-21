import { onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'
import type { AccountUsageInfo } from '@/types'

const period = 15_000

/** One clock per mounted Codex row. Desktop requests still share the parent's
 * batch; mobile rows begin at first intersection. No interval catches up missed
 * ticks or issues another request while a slow read is pending. */
export function useCodexQuotaPoll(
  accountID: Readonly<Ref<number | null>>,
  busy: Readonly<Ref<boolean>>,
  usage: Readonly<Ref<AccountUsageInfo | null>>,
  request: (force: boolean) => void
) {
  const countdown = ref(0)
  const canCheckNow = ref(false)
  const mounted = ref(false)
  let due = 0
  let blockedUntil = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  let paused = true

  function clear() {
    clearTimeout(timer)
    timer = undefined
  }
  function available() {
    return mounted.value && !!accountID.value && !document.hidden && navigator.onLine !== false
  }
  function tick() {
    clear()
    canCheckNow.value = false
    if (paused || !available()) return
    canCheckNow.value = !busy.value && Date.now() >= blockedUntil
    const remaining = Math.max(due, blockedUntil) - Date.now()
    countdown.value = Math.max(0, Math.ceil(remaining / 1000))
    if (remaining <= 0 && !busy.value) {
      refresh(false)
    } else if (remaining > 0) {
      timer = setTimeout(tick, Math.min(1000, remaining))
    }
  }
  function refresh(force = true) {
    if (paused || !available() || busy.value || Date.now() < blockedUntil) return
    due = Date.now() + period
    request(force)
    tick()
  }
  function suspend() {
    paused = true
    canCheckNow.value = false
    countdown.value = 0
    clear()
  }
  function resume() {
    if (!available()) return suspend()
    if (!paused) return
    paused = false
    due = 0
    tick()
  }
  watch(busy, tick, { flush: 'post' })
  watch(usage, snapshot => {
    const retry = snapshot?.codex_retry_after_seconds ?? 0
    if (retry > 0) {
      blockedUntil = Date.now() + retry * 1000
    } else if (!snapshot?.error_code) {
      blockedUntil = 0
    }
    if (retry > 0) tick()
  })
  watch([mounted, accountID], ([ready, id], _, onCleanup) => {
    if (!ready || !id) return
    due = blockedUntil = 0
    document.addEventListener('visibilitychange', resume)
    window.addEventListener('offline', suspend)
    window.addEventListener('online', resume)
    window.addEventListener('pagehide', suspend)
    window.addEventListener('pageshow', resume)
    onCleanup(() => {
      suspend()
      document.removeEventListener('visibilitychange', resume)
      window.removeEventListener('offline', suspend)
      window.removeEventListener('online', resume)
      window.removeEventListener('pagehide', suspend)
      window.removeEventListener('pageshow', resume)
    })
    resume()
  }, { flush: 'post' })
  onMounted(() => { mounted.value = true })
  onBeforeUnmount(suspend)
  return { countdown, refresh, canCheckNow }
}
