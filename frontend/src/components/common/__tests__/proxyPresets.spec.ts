import { describe, expect, it } from 'vitest'
import type { Proxy } from '@/types'
import { deploymentProxies, matchesPreset } from '../proxyPresets'

describe('deployment proxy routing', () => {
  it('rejects credentials and reuses only a healthy exact proxy', () => {
    const page = document.implementation.createHTMLDocument()
    page.head.innerHTML = '<meta name="upstream-proxy-auto" content="socks5h://gateway.example:18080">' +
      '<meta name="upstream-proxy-http" content="http://alice:secret@example.org:3000">'
    const routes = deploymentProxies(page)
    expect(routes.map(r => r.id)).toEqual(['auto'])
    const route = routes[0].proxy
    const p = { ...route, status: 'active' } as Proxy
    expect(matchesPreset(p, route)).toBe(true)
    expect(matchesPreset({ ...p, fallback_mode: 'direct' }, route)).toBe(false)
    expect(matchesPreset({ ...p, username: 'user' }, route)).toBe(false)
    expect(matchesPreset({ ...p, expires_at: '2021-03-04' }, route)).toBe(false)
  })
})
