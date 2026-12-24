# Upstream account preferences

Open **Admin → Settings → Gateway → Scheduling → Upstream account preference**.
Choose a mode and save settings. In Chinese the control is **系统设置 → 网关服务 → 网关调度设置 → 上游账号调度偏好**.
The initial mode keeps the existing scheduler. Choose it again to stop using
preferences without changing accounts, prices or permissions.

Preferences only rank eligible accounts at the same priority. A model or
channel restriction, cooldown, explicit exclusion or lack of capacity still
applies. An eligible sticky session keeps its account. A retry that excludes a
failed account may select another account for the same model. Each provider
retains its existing retry rules.

| Mode | How eligible peers are ordered |
| --- | --- |
| `default` | Keep the existing order. |
| `preferred` | Try the supplied account ID first when eligible. Keep all fallback accounts. |
| `sequential` | Keep selecting the first available ID from the ordered list. Append unlisted IDs in ascending order. A recovered account resumes its place for new selections. |
| `quota_balance` | Compare the smallest remaining fraction across each account’s active windows. Prefer the highest fraction. An account with 80% short-term and 25% weekly remaining ranks below one with 50% and 60%. |
| `earliest_reset` | Prefer the nearest known future reset across active quota or session windows. |
| `earliest_expiry` | Prefer the earliest future account or subscription expiry. Ignore access token lifetimes. |
| `free_first` | Prefer a confirmed free plan. A manual plan hint overrides an observed or stored plan. |
| `lowest_cost` | Compare administrator-supplied marginal costs in a common unit. Zero is a valid value. A blank cost is unknown. |

Ties retain the underlying selection behavior. A known quota, reset, expiry
or cost precedes a missing value. If no peer has that information, the
scheduler keeps its original order. Free-plan preference gives no advantage
to unknown plans. Account names are suggestions only. Any accessible account
can be specified by its numeric ID.

## Coverage and data

Both OpenAI schedulers, the shared gateway selection paths, and Gemini
Messages compatibility selection apply preferences. The OpenAI experimental
scheduler keeps separate subscription and compact-capability pools, weighted
sticky placement, capacity tiers and the original Top-K probe budget. An
eligible peer can take a slot from another peer of equal priority. Existing
weights still resolve ties. Provider-specific paths that bypass these
selectors retain their own ordering.

Codex uses the latest existing quota or response-header observations,
separating ordinary and Spark windows. Observations older than eight hours
and expired windows are ignored. The scheduler also uses configured account
quota counters and active native windows where available, including
Anthropic, Grok and supported coding-plan providers. These comparisons issue
no additional upstream requests. Missing information never establishes
eligibility. Prices and billing multipliers are unchanged.

## Admin API

The administrator settings GET and PUT support `gateway_routing_preference`.
Omit it to keep the current choice. Supply the complete preference to replace
it. A saved update refreshes the process cache. Other replicas use the
existing scheduler settings cache lifetime of five seconds.

```json
{
  "gateway_routing_preference": {
    "mode": "sequential",
    "preferred_id": 7,
    "order": [7, 4, 1],
    "hints": [
      {"account_id": 7, "free": false, "marginal_cost": 0.2},
      {"account_id": 4, "free": true, "marginal_cost": 0}
    ]
  }
}
```

The selection examples in `gateway_routing_preference_test.go` use local
upstreams. Run `go test -tags unit -run RoutingPreference ./internal/service ./internal/handler/admin`
from `backend`. In `frontend` run `pnpm exec vitest run src/views/admin/__tests__/SettingsView.spec.ts`.
