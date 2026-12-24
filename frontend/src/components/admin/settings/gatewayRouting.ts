export const routingModes = [
  'default', 'preferred', 'sequential', 'quota_balance', 'earliest_reset',
  'earliest_expiry', 'free_first', 'lowest_cost'
] as const

type RoutingMode = typeof routingModes[number]

export interface GatewayRoutingPreference {
  mode: RoutingMode
  preferred_id?: number
  order?: number[]
  hints?: { account_id: number; free?: boolean; marginal_cost?: number }[]
}

export interface GatewayRoutingDraft {
  mode: RoutingMode
  preferred: string
  order: string
  hints: { account: string; plan: 'auto' | 'free' | 'paid'; cost: string }[]
}

export function routingDraft(value?: GatewayRoutingPreference): GatewayRoutingDraft {
  return {
    mode: value?.mode ?? 'default',
    preferred: value?.preferred_id?.toString() ?? '',
    order: value?.order?.join(', ') ?? '',
    hints: (value?.hints ?? []).map(h => ({
      account: String(h.account_id),
      plan: h.free == null ? 'auto' : h.free ? 'free' : 'paid',
      cost: h.marginal_cost?.toString() ?? ''
    }))
  }
}

function validID(text: string): boolean {
  return /^[1-9]\d*$/.test(text) && Number.isSafeInteger(Number(text))
}

// Keep IDs and costs as text while editing. Empty fields are unknown, whereas
// an explicit zero marginal cost is meaningful. Never coerce one into the other.
export function routingPayload(draft: GatewayRoutingDraft): GatewayRoutingPreference | 'invalidID' | 'invalidOrder' | 'invalidHint' {
  const payload: GatewayRoutingPreference = { mode: draft.mode }
  const preferred = draft.preferred.trim()
  if (draft.mode === 'preferred' && !validID(preferred)) return 'invalidID'
  if (validID(preferred)) payload.preferred_id = Number(preferred)
  if (draft.order.trim()) {
    const ids = draft.order.trim().split(/[,，\s]+/)
    if (!ids.every(validID) || new Set(ids).size !== ids.length) return 'invalidOrder'
    payload.order = ids.map(Number)
  }
  const ids = new Set<number>()
  for (const hint of draft.hints) {
    const account = hint.account.trim()
    const raw = hint.cost.trim()
    if (!raw && hint.plan === 'auto' && !account) continue
    const id = Number(account)
    if (!validID(account) || ids.has(id)) return 'invalidHint'
    ids.add(id)
    if (raw && (!/^(?:\d+\.?\d*|\.\d+)(?:e[+-]?\d+)?$/i.test(raw) || !Number.isFinite(Number(raw)))) {
      return 'invalidHint'
    }
    if (raw || hint.plan !== 'auto') {
      payload.hints ??= []
      payload.hints.push({
        account_id: id,
        ...(hint.plan !== 'auto' && { free: hint.plan === 'free' }),
        ...(raw && { marginal_cost: Number(raw) })
      })
    }
  }
  return payload
}
