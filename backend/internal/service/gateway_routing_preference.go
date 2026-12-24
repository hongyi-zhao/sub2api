package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// GatewayRoutingPreference is an administrator-only choice between already
// eligible peers. No credential, price table or billing multiplier belongs here.
type GatewayRoutingPreference struct {
	Mode        string               `json:"mode"`
	PreferredID int64                `json:"preferred_id,omitempty"`
	Order       []int64              `json:"order,omitempty"`
	Hints       []GatewayRoutingHint `json:"hints,omitempty"`
}

type GatewayRoutingHint struct {
	AccountID    int64    `json:"account_id"`
	Free         *bool    `json:"free,omitempty"`
	MarginalCost *float64 `json:"marginal_cost,omitempty"`
}

func (p *GatewayRoutingPreference) validate() error {
	switch p.Mode {
	case "":
		p.Mode = "default"
	case "default", "preferred", "sequential", "quota_balance", "earliest_reset", "earliest_expiry", "free_first", "lowest_cost":
	default:
		return errors.New("invalid upstream routing mode")
	}
	const maxID = 1<<53 - 1 // exact in the admin UI
	if p.PreferredID < 0 || p.PreferredID > maxID || (p.Mode == "preferred" && p.PreferredID == 0) {
		return errors.New("a valid preferred account ID is required")
	}
	seen := map[int64]bool{}
	for _, id := range p.Order {
		if id < 1 || id > maxID || seen[id] {
			return errors.New("upstream order requires distinct positive account IDs")
		}
		seen[id] = true
	}
	clear(seen)
	for _, hint := range p.Hints {
		if hint.AccountID < 1 || hint.AccountID > maxID || seen[hint.AccountID] {
			return errors.New("upstream hints require distinct positive account IDs")
		}
		seen[hint.AccountID] = true
		if cost := hint.MarginalCost; cost != nil && (math.IsNaN(*cost) || math.IsInf(*cost, 0) || *cost < 0) {
			return errors.New("marginal costs must be non-negative finite numbers")
		}
	}
	return nil
}

func parseGatewayRoutingPreference(raw string) GatewayRoutingPreference {
	var p GatewayRoutingPreference
	if raw == "" || json.Unmarshal([]byte(raw), &p) != nil || p.validate() != nil {
		return GatewayRoutingPreference{Mode: "default"}
	}
	return p
}

// Compile once per settings revision. No per-request settings fetch or
// upstream probe, and no reference to a mutable administrative request.
type gatewayRoutingPolicy struct {
	mode      string
	preferred int64
	order     map[int64]int
	free      map[int64]bool
	cost      map[int64]float64
}

func (p GatewayRoutingPreference) compile() *gatewayRoutingPolicy {
	if p.Mode == "" || p.Mode == "default" {
		return nil
	}
	policy := &gatewayRoutingPolicy{mode: p.Mode, preferred: p.PreferredID, order: map[int64]int{}, free: map[int64]bool{}, cost: map[int64]float64{}}
	for i, id := range p.Order {
		policy.order[id] = i
	}
	for _, h := range p.Hints {
		if h.Free != nil {
			policy.free[h.AccountID] = *h.Free
		}
		if h.MarginalCost != nil {
			policy.cost[h.AccountID] = *h.MarginalCost
		}
	}
	return policy
}

type gatewayQuotaSnapshot struct {
	short, week *UsageProgress
	plan        string
}

type gatewayRoutingOrder struct {
	policy *gatewayRoutingPolicy
	now    time.Time
	health *openAIRouteHealth
}

// Share the scheduler's settings TTL and write-through invalidation without
// cloning its unrelated weight overrides on every account selection.
func cachedRoutingPolicy(ctx context.Context, repo SettingRepository) *gatewayRoutingPolicy {
	if cached, ok := openAIAdvancedSchedulerSettingCache.Load().(*cachedOpenAIAdvancedSchedulerSetting); ok && cached != nil && time.Now().UnixNano() < cached.expiresAt {
		return cached.routing
	}
	if repo == nil {
		return nil
	}
	return schedulerRuntimeSettings(ctx, repo).routing
}

func (s *OpenAIGatewayService) gatewayRoutingOrder(ctx context.Context) gatewayRoutingOrder {
	return gatewayRoutingOrder{policy: cachedRoutingPolicy(ctx, s.openAIAdvancedSchedulerSettingRepo()), now: time.Now(), health: &s.openAIRouteHealth}
}

func (s *GatewayService) gatewayRoutingOrder(ctx context.Context) gatewayRoutingOrder {
	return routingOrderForSettings(ctx, s.settingService)
}

func routingOrderForSettings(ctx context.Context, settings *SettingService) gatewayRoutingOrder {
	if settings == nil || settings.settingRepo == nil {
		return gatewayRoutingOrder{}
	}
	return gatewayRoutingOrder{policy: cachedRoutingPolicy(ctx, settings.settingRepo), now: time.Now()}
}

func (o gatewayRoutingOrder) observation(a *Account) openAIRouteWindow {
	if o.health == nil || !a.IsOpenAIOAuth() {
		return openAIRouteWindow{}
	}
	o.health.mu.RLock()
	key := codexQuotaKey(a)
	key.kind = "rank:" + key.kind
	if o.policy.mode == "free_first" {
		key.kind = "plan"
	}
	snapshot := o.health.windows[key]
	o.health.mu.RUnlock()
	if snapshot.started.Before(o.now.Add(-openAIQuotaHeadroomSnapshotStaleAfter)) {
		return openAIRouteWindow{}
	}
	return snapshot
}

// Lower sorts first. Infinity means unverified, never free or zero cost.
// Unknown peers retain the original order, as do equal observations.
func (o gatewayRoutingOrder) rank(a *Account) float64 {
	p := o.policy
	switch p.mode {
	case "preferred":
		if a.ID == p.preferred {
			return 0
		}
	case "sequential":
		if i, listed := p.order[a.ID]; listed {
			return float64(i - len(p.order))
		}
		return float64(a.ID)
	case "free_first":
		free, explicit := p.free[a.ID]
		if !explicit {
			plan := o.observation(a).quota
			if plan != nil && plan.plan != "" {
				free = strings.EqualFold(plan.plan, "free")
			} else {
				free = strings.EqualFold(strings.TrimSpace(a.GetCredential("plan_type")), "free")
			}
		}
		if free {
			return 0
		}
	case "lowest_cost":
		if cost, known := p.cost[a.ID]; known {
			return cost
		}
	case "earliest_expiry":
		var expires time.Time
		if a.ExpiresAt != nil && a.ExpiresAt.After(o.now) {
			expires = *a.ExpiresAt
		}
		// OAuth token expiry only triggers a refresh; it is not subscription expiry.
		if t, err := parseTime(a.GetCredential("subscription_expires_at")); err == nil && t.After(o.now) && (expires.IsZero() || t.Before(expires)) {
			expires = t
		}
		if !expires.IsZero() {
			return expires.Sub(o.now).Seconds()
		}
	case "quota_balance", "earliest_reset":
		return o.quotaRank(a)
	}
	return math.Inf(1)
}

func (o gatewayRoutingOrder) quotaRank(a *Account) float64 {
	// Minimum remaining fraction is equivalent to maximum utilization.
	peak, reset := -1.0, math.Inf(1)
	add := func(used, limit float64, at time.Time) {
		if !at.IsZero() {
			if !at.After(o.now) {
				return
			}
			reset = min(reset, at.Sub(o.now).Seconds())
		}
		if limit > 0 && used >= 0 && !math.IsInf(limit, 0) && !math.IsInf(used, 0) {
			peak = math.Max(peak, math.Min(1, used/limit))
		}
	}
	if a.IsOpenAIOAuth() {
		snapshot := o.observation(a)
		updated := a.getExtraTime("codex_usage_updated_at")
		if snapshot.quota != nil && !updated.After(snapshot.started) {
			for _, w := range []*UsageProgress{snapshot.quota.short, snapshot.quota.week} {
				if w == nil {
					continue
				}
				var at time.Time
				if w.ResetsAt != nil {
					at = *w.ResetsAt
				}
				add(w.Utilization, 100, at)
			}
		} else if openAICodexSnapshotIdentityTrusted(a) && !openAIQuotaHeadroomSnapshotStale(a.Extra, o.now) {
			short, week := openAICanonicalQuotaWindows(a.Extra, o.now)
			for i, w := range []openAICanonicalQuotaWindow{short, week} {
				at, _ := openAICodexWindowResetAt(a.Extra, []string{"5h", "7d"}[i])
				if w.hasUsed && !w.reset && w.usedPercent >= 0 && w.usedPercent <= 100 {
					add(w.usedPercent, 100, at)
				}
			}
		}
	}
	// Non-Codex providers expose native windows in the existing scheduling
	// snapshots. Only compare their percentages while the window is active.
	for _, window := range routingProviderWindows(a) {
		if window != nil && window.until != nil && window.usedPercent >= 0 && window.usedPercent <= 100 {
			add(window.usedPercent, 100, *window.until)
		}
	}
	if a.SupportsAccountQuota() {
		for _, dim := range []string{"quota", "quota_daily", "quota_weekly"} {
			limit, _ := resolveAccountExtraNumber(a.Extra, dim+"_limit")
			if limit <= 0 {
				continue
			}
			used, known := resolveAccountExtraNumber(a.Extra, dim+"_used")
			if !known {
				used = -1
			}
			at := a.getExtraTime(dim + "_reset_at")
			if dim != "quota" && at.IsZero() {
				start := a.getExtraTime(dim + "_start")
				if !start.IsZero() {
					if dim == "quota_daily" && a.GetQuotaDailyResetMode() != "fixed" {
						at = start.Add(24 * time.Hour)
					}
					if dim == "quota_weekly" && a.GetQuotaWeeklyResetMode() != "fixed" {
						at = start.Add(7 * 24 * time.Hour)
					}
				}
			}
			add(used, limit, at)
		}
	}
	if a.SessionWindowEnd != nil {
		add(-1, 0, *a.SessionWindowEnd)
	}
	if o.policy.mode == "earliest_reset" {
		return reset
	}
	if peak >= 0 {
		return peak
	}
	return math.Inf(1)
}

func routingProviderWindows(a *Account) []*accountSchedulingThresholdCandidate {
	switch a.Platform {
	case PlatformAnthropic:
		var windows []*accountSchedulingThresholdCandidate
		for _, spec := range []struct {
			key string
			end *time.Time
		}{
			{"session_window_utilization", a.SessionWindowEnd},
			{"passive_usage_7d_utilization", parseSchedulingResetAt(a.Extra["passive_usage_7d_reset"])},
		} {
			if _, ok := resolveAccountExtraNumber(a.Extra, spec.key); ok {
				windows = append(windows, &accountSchedulingThresholdCandidate{usedPercent: utilizationAsPercent(a.Extra[spec.key]), until: spec.end})
			}
		}
		return windows
	case PlatformGrok:
		if _, ok := resolveAccountExtraNumber(a.Extra, "grok_sched_utilization"); ok {
			return grokThresholdCandidates(a)
		}
	case PlatformOllamaCloud:
		return ollamaCloudThresholdCandidates(a)
	case PlatformKimi, PlatformZhipu, PlatformMiniMax, PlatformOpenCodeGo, PlatformCommandCode:
		return cnProviderThresholdCandidates(a, a.Platform)
	}
	return nil
}

type routingTier struct {
	priority  int
	compact   int
	saturated bool
}

// Preserve each priority's exact slots even when another scheduler interleaves
// them. Capture each rank once before sorting so a concurrent quota update cannot
// invalidate the comparator. Stickiness is resolved before this function.
func rankRoutingPeers[T any](o gatewayRoutingOrder, rows []T, describe func(T) (*Account, routingTier)) {
	if o.policy == nil || len(rows) < 2 {
		return
	}
	type entry struct {
		item T
		rank float64
	}
	type group struct {
		slots []int
		peers []entry
	}
	groups := map[routingTier]*group{}
	for i, row := range rows {
		a, tier := describe(row)
		tier.priority = a.Priority
		g := groups[tier]
		if g == nil {
			g = &group{}
			groups[tier] = g
		}
		g.slots = append(g.slots, i)
		g.peers = append(g.peers, entry{row, o.rank(a)})
	}
	for _, g := range groups {
		slices.SortStableFunc(g.peers, func(a, b entry) int { return cmp.Compare(a.rank, b.rank) })
		for i, slot := range g.slots {
			rows[slot] = g.peers[i].item
		}
	}
}

func (o gatewayRoutingOrder) rankAdvanced(rows []openAIAccountCandidateScore, sticky bool) {
	if sticky && len(rows) > 0 {
		rows = rows[1:]
	}
	rankRoutingPeers(o, rows, func(row openAIAccountCandidateScore) (*Account, routingTier) {
		return row.account, routingTier{saturated: row.loadInfo != nil && row.loadInfo.LoadRate >= 100}
	})
}

func (o gatewayRoutingOrder) rankAccounts(rows []*Account, compact bool) {
	rankRoutingPeers(o, rows, func(a *Account) (*Account, routingTier) {
		tier := routingTier{}
		if compact {
			tier.compact = openAICompactSupportTier(a)
		}
		return a, tier
	})
}

func (o gatewayRoutingOrder) rankAvailable(rows []accountWithLoad) {
	rankRoutingPeers(o, rows, func(row accountWithLoad) (*Account, routingTier) {
		return row.account, routingTier{}
	})
}

func (o gatewayRoutingOrder) bestPeers(rows []accountWithLoad) []accountWithLoad {
	if o.policy == nil || len(rows) < 2 {
		return rows
	}
	best := math.Inf(1)
	peers := make([]accountWithLoad, 0, len(rows))
	for _, row := range rows {
		value := o.rank(row.account)
		if value < best {
			best = value
			peers = peers[:0]
		}
		if value == best {
			peers = append(peers, row)
		}
	}
	return peers
}

func (o gatewayRoutingOrder) compare(a, b *Account) int {
	if c := cmp.Compare(a.Priority, b.Priority); c != 0 || o.policy == nil {
		return c
	}
	return cmp.Compare(o.rank(a), o.rank(b))
}
