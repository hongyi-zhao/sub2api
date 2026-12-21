import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AccountUsageCell from '../AccountUsageCell.vue'
import AccountStatusIndicator from '../AccountStatusIndicator.vue'
import { codexQuotaMessage } from '@/utils/codexQuota'
import type { Account } from '@/types'

const { getUsage } = vi.hoisted(() => ({ getUsage: vi.fn() }))
vi.mock('@/api/admin', () => ({ adminAPI: { accounts: { getUsage } } }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string, args?: object) => key + (args ? JSON.stringify(args) : '') })
}))

const account = { id: 71, platform: 'openai', type: 'oauth', status: 'active' } as Account
const usage = {
  source: 'active', updated_at: '2026-01-01T10:06:05Z',
  five_hour: { utilization: 4.375, window_seconds: 10800, resets_at: '2026-01-01T12:00:00Z' },
  seven_day: { utilization: 20, resets_at: '2026-01-08T10:00:00Z' }
}
const mountCell = () => mount(AccountUsageCell, {
  props: { account },
  global: { stubs: { OpenAIQuotaResetCell: true } }
})
let hidden = false
let online = true

beforeEach(() => {
  hidden = false
  online = true
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-01-01T10:06:05Z'))
  vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden)
  vi.spyOn(navigator, 'onLine', 'get').mockImplementation(() => online)
  getUsage.mockReset().mockResolvedValue(usage)
})
afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
})

describe('Codex dashboard quota', () => {
  it('uses remaining percentages and request starts, with one slow read at a time', async () => {
    const starts: number[] = []
    getUsage.mockImplementation(() => {
      starts.push(Date.now())
      return new Promise(resolve => setTimeout(() => resolve(usage), starts.length === 2 ? 19_000 : 3_000))
    })
    const cell = mountCell()
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(3000)
    expect(cell.text()).toContain('3h')
    expect(cell.text()).toContain('95.625%')
    expect(cell.text()).toContain('80%')
    expect(cell.text()).toContain('quotaReset')
    expect(cell.text()).toContain('"seconds":12')
    expect(cell.get('time').attributes('datetime')).toBe(usage.updated_at)
    expect(cell.find('button').exists()).toBe(false)
    await vi.advanceTimersByTimeAsync(12_000)
    expect(starts[1] - starts[0]).toBe(15_000)
    expect(cell.get('time').attributes('datetime')).toBe(usage.updated_at)
    await vi.advanceTimersByTimeAsync(18_999)
    expect(getUsage).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(1)
    expect(starts[2] - starts[1]).toBe(19_000)
    cell.unmount()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getUsage).toHaveBeenCalledTimes(3)
  })

  it('skips inactive rows, resumes on enable and keeps temporary cooldowns distinct', async () => {
    const cell = mount(AccountUsageCell, {
      props: { account: { ...account, status: 'inactive' as const } },
      global: { stubs: { OpenAIQuotaResetCell: true } }
    })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(45_000)
    expect(getUsage).not.toHaveBeenCalled()
    await cell.setProps({ account: { ...account, overload_until: '2026-01-01T11:06:05Z' } })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(1)
    await cell.setProps({ account: { ...account, status: 'inactive' } })
    await cell.setProps({ manualRefreshToken: 2 })
    await vi.advanceTimersByTimeAsync(45_000)
    expect(getUsage).toHaveBeenCalledTimes(1)
    await cell.setProps({ account })
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(2)
    cell.unmount()
  })

  it('pauses hidden or offline and coalesces resume events', async () => {
    hidden = true
    const cell = mountCell()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getUsage).not.toHaveBeenCalled()
    hidden = false
    document.dispatchEvent(new Event('visibilitychange'))
    window.dispatchEvent(new Event('pageshow'))
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(1)
    online = false
    window.dispatchEvent(new Event('offline'))
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getUsage).toHaveBeenCalledTimes(1)
    online = true
    window.dispatchEvent(new Event('online'))
    await flushPromises()
    expect(getUsage).toHaveBeenCalledTimes(2)
    hidden = true
    document.dispatchEvent(new Event('visibilitychange'))
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getUsage).toHaveBeenCalledTimes(2)
    cell.unmount()
  })

  it.each(['quota_revoked','quota_unauthorized','quota_forbidden','quota_rate_limited'])('respects backoff %s', async code => {
    getUsage.mockResolvedValueOnce({ ...usage, error_code: code, codex_retry_after_seconds: 75 })
    const cell = mountCell()
    await flushPromises()
    expect(cell.text().includes('needsReauth')).toBe(code === 'quota_revoked')
    await cell.setProps({ manualRefreshToken: 1 })
    await vi.advanceTimersByTimeAsync(74_999)
    expect(getUsage).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(getUsage).toHaveBeenCalledTimes(2)
    expect(cell.find('[role="alert"]').exists()).toBe(false)
    cell.unmount()
  })

  it('expires overload independently of list refresh and keeps upstream bodies out of the tooltip', async () => {
    const row = { ...account, overload_until: '2026-01-01T10:06:07Z' }
    const wrapper = mount(AccountStatusIndicator, { props: { account: row } })
    expect(wrapper.text()).toContain('529')
    await vi.advanceTimersByTimeAsync(3000)
    expect(wrapper.text()).not.toContain('529')
    const message = '{"error":{"message":"overloaded","headers":{"cookie":"private"}}}'
    await wrapper.setProps({ account: { ...row, status: 'error', error_message: message } })
    expect(wrapper.text()).toContain('quotaBusy')
    expect(wrapper.html()).not.toContain('private')
    expect(wrapper.props('account').error_message).toBe(message)
    expect(codexQuotaMessage('Token revoked (401)', k => k)).toBe('Token revoked (401)')
    expect(codexQuotaMessage('HTTP 403\nAuthorization: private', k => k)).toContain('quotaForbidden')
    wrapper.unmount()
  })
})
