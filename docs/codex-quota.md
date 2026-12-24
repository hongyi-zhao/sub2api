# Codex quota in the account list

These additions are maintained on `hongyi-zhao/sub2api` in the fork of
`Wei-Shaw/sub2api`. The official repository remains the upstream for releases.

In the account list, a percentage is the **remaining** allowance. Check the
time next to the quota before using the number. The visible list normally
checks active Codex accounts every 15 seconds. Selecting the refresh action
next to a timestamp checks just that account and restarts its timer. Repeated
clicks share a pending read. A failed read preserves the last success time.
A quota check does not redeem a reset or run a model request.

Polling pauses while the page is hidden or offline. A disabled account
stays inactive until enabled. An upstream cooldown can delay the next check.

See [Upstream account preferences](upstream-routing.md) for choosing among
eligible accounts by quota, reset time, expiry, plan, cost or account ID.

## Maintaining this branch

Use `origin` for the official project and `fork` for the personal repository.
Compare the full SHA of `hongyi-zhao/sub2api` with the published branch
before packaging. Build the frontend and the embedded server from the same
commit. Keep the current server running until the candidate passes its checks.

The polling cases live in [CodexQuotaPoll.spec.ts](../frontend/src/components/account/__tests__/CodexQuotaPoll.spec.ts).
From `frontend` with locked dependencies installed, run
`pnpm exec vitest run src/components/account/__tests__/CodexQuotaPoll.spec.ts`.
