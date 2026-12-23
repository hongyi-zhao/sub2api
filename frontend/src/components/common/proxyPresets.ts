import type { Proxy, ProxyProtocol } from '@/types'

export function deploymentProxies(page: Document) {
  return ['auto', 'http', 'socks5'].flatMap(id => {
    const raw = page.querySelector('meta[name="upstream-proxy-' + id + '"]')?.getAttribute('content')
    if (!raw || !/^(?:https?|socks5h?):\/\/[\w.-]+:\d+$/.test(raw)) return []
    try {
      const url = new URL(raw)
      const port = Number(raw.slice(raw.lastIndexOf(':') + 1))
      if (!port || port > 65535) return []
      const protocol = url.protocol.slice(0, -1) as ProxyProtocol
      const proxy = { name: 'upstream-route-' + protocol + '-' + port, protocol, host: url.hostname,
        port, fallback_mode: 'none' as const }
      return [{ id, proxy }]
    } catch {
      return []
    }
  })
}

export function matchesPreset(p: Proxy, route: ReturnType<typeof deploymentProxies>[number]['proxy']) {
  return p.protocol === route.protocol && p.host === route.host && p.port === route.port &&
    !p.username && !p.password && p.fallback_mode === 'none' && p.status === 'active' &&
    (!p.expires_at || Date.parse(p.expires_at) > Date.now())
}
