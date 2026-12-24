//go:build unit

package service

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func routingTestLimit(t *testing.T, advanced, raw string) *RateLimitService {
	t.Helper()
	limit := newOpenAIAdvancedSchedulerRateLimitService(advanced)
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	repo := limit.settingService.settingRepo.(*openAIAdvancedSchedulerSettingRepoStub)
	repo.values[SettingKeyGatewayRoutingPreference] = raw
	return limit
}

func TestOpenAIFastFailoverRoutingPreferenceActualSelections(t *testing.T) {
	for _, advanced := range []string{"false", "true"} {
		for _, tc := range []struct {
			name, raw string
			want      int64
		}{
			{"preferred", `{"mode":"preferred","preferred_id":2}`, 2},
			{"sequential", `{"mode":"sequential","order":[2,1]}`, 2},
			{"quota_balance", `{"mode":"quota_balance"}`, 2},
			{"earliest_reset", `{"mode":"earliest_reset"}`, 1},
			{"earliest_expiry", `{"mode":"earliest_expiry"}`, 2},
			{"free_first", `{"mode":"free_first"}`, 1},
			{"lowest_cost", `{"mode":"lowest_cost","hints":[{"account_id":1,"marginal_cost":0.3},{"account_id":2,"marginal_cost":0}]}`, 2},
		} {
			t.Run(advanced+"/"+tc.name, func(t *testing.T) {
				s, accounts, _ := newLiveCodexTestService(t)
				s.cfg.Gateway.OpenAIFastFailover = true
				s.cfg.Gateway.OpenAIWS.LBTopK = 1
				s.rateLimitService = routingTestLimit(t, advanced, tc.raw)
				now := time.Now()
				for i := range accounts {
					expires := now.Add(time.Duration(3-i) * time.Hour)
					accounts[i].ExpiresAt = &expires
					s.observeCodexQuotaBody(accounts[i].ID, now, []byte(fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":%d,"reset_after_seconds":%d},"secondary_window":{"used_percent":%d,"reset_after_seconds":1000}}}`, 90-80*i, 100+100*i, 30+10*i)))
				}
				group := int64(9)
				selectID := func(model, session string, excluded map[int64]struct{}) int64 {
					t.Helper()
					selection, _, err := s.SelectAccountWithScheduler(context.Background(), &group, "", session, model, excluded, OpenAIUpstreamTransportAny, false)
					require.NoError(t, err)
					if selection.ReleaseFunc != nil {
						selection.ReleaseFunc()
					}
					return selection.Account.ID
				}
				require.Equal(t, tc.want, selectID("gpt-common", "", nil))
				require.Equal(t, int64(1), selectID("gpt-common", "session", nil), "sticky session remains bound")
				require.Equal(t, 3-tc.want, selectID("gpt-common", "", map[int64]struct{}{tc.want: {}}), "excluded peer stays out")
				require.Equal(t, int64(1), selectID("gpt-free", "", nil), "account specific models stay isolated")
				require.Equal(t, int64(2), selectID("gpt-paid", "", nil))
				s.observeCodexQuotaBody(tc.want, time.Now(), []byte(`{"rate_limit":{"primary_window":{"used_percent":100,"reset_after_seconds":200}}}`))
				require.Equal(t, 3-tc.want, selectID("gpt-common", "", nil), "exhausted preference fails over")
			})
		}
	}
}

func TestOpenAIFastFailoverRoutingPreferenceAdvancedTiers(t *testing.T) {
	scheduler := &defaultOpenAIAccountScheduler{}
	candidate := func(id int64, priority, load int, score float64) openAIAccountCandidateScore {
		return openAIAccountCandidateScore{account: &Account{ID: id, Priority: priority}, loadInfo: &AccountLoadInfo{LoadRate: load}, score: score}
	}
	plan := openAIAccountLoadPlan{candidates: []openAIAccountCandidateScore{
		candidate(1, 1, 1, 100), candidate(2, 2, 1, 80), candidate(3, 1, 40, 10), candidate(4, 1, 100, 2),
	}, topK: 1}
	choose := func(id, stickyID int64) int64 {
		p := GatewayRoutingPreference{Mode: "preferred", PreferredID: id}
		plan.routing = gatewayRoutingOrder{policy: p.compile(), now: time.Now()}
		rows := scheduler.buildOpenAISelectionOrder(OpenAIAccountScheduleRequest{StickyWeighted: stickyID > 0, StickyAccountID: stickyID}, plan)
		require.Len(t, rows, 1)
		return rows[0].account.ID
	}
	require.Equal(t, int64(3), choose(3, 0), "eligible peer can replace original top candidate")
	require.Equal(t, int64(1), choose(3, 1), "weighted sticky is preserved")
	require.Equal(t, int64(1), choose(2, 0), "no crossing priorities")
	require.Equal(t, int64(1), choose(4, 0), "no promoting saturated workers")
}

func TestOpenAIFastFailoverRoutingPreferenceCommonGateway(t *testing.T) {
	for _, tc := range []struct {
		name            string
		restrict        bool
		priority        int
		preferred, want int64
	}{
		{"within-priority", false, 1, 2, 2},
		{"lower-priority", false, 2, 2, 1},
		{"restricted-model", true, 1, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLoadAwareRestrictionFixture(t, tc.restrict, nil, nil)
			f.svc.accountRepo.(*mockAccountRepoForPlatform).accounts[1].Priority = tc.priority
			f.svc.settingService = routingTestLimit(t, "false", fmt.Sprintf(`{"mode":"preferred","preferred_id":%d}`, tc.preferred)).settingService
			result, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "", "claude-fable-5-1", nil, "", 0)
			require.NoError(t, err)
			if result.ReleaseFunc != nil {
				result.ReleaseFunc()
			}
			require.Equal(t, tc.want, result.Account.ID)
		})
	}
}

func TestOpenAIFastFailoverRoutingPreferenceMissingExpiredAndNested(t *testing.T) {
	now := time.Now().UTC()
	stale := now.Add(-9 * time.Hour).Format(time.RFC3339)
	later := now.Add(time.Hour).Format(time.RFC3339)
	a := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"expires_at": later, "subscription_expires_at": stale}, Extra: map[string]any{
		"codex_5h_used_percent": 92.0, "codex_5h_reset_at": stale, "codex_7d_used_percent": 0.0, "codex_7d_reset_at": later, "codex_usage_updated_at": now.Format(time.RFC3339),
	}}
	b := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{"quota_limit": 300.0, "quota_used": 10.0, "quota_daily_limit": 10.0, "quota_daily_used": 9.0, "quota_daily_reset_at": later}}
	c := &Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{"codex_usage_updated_at": stale, "codex_7d_used_percent": 0.0}}
	order := func(mode string) gatewayRoutingOrder {
		return gatewayRoutingOrder{policy: GatewayRoutingPreference{Mode: mode}.compile(), now: now}
	}
	quota := order("quota_balance")
	require.Equal(t, 0.0, quota.rank(a), "zero used is known and rolled windows do not count")
	require.Equal(t, 0.9, quota.rank(b))
	require.True(t, math.IsInf(quota.rank(c), 1))
	require.True(t, math.IsInf(order("earliest_expiry").rank(a), 1), "never prioritize by OAuth token expiry")
	require.True(t, math.IsInf(order("lowest_cost").rank(b), 1), "missing cost is unknown")
	require.InDelta(t, 3600, order("earliest_reset").rank(a), 1)
	require.Equal(t, 0, order("free_first").compare(a, b), "no plan is not free")
	rows := []*Account{a, c, b}
	order("sequential").rankAccounts(rows, false)
	require.Equal(t, []*Account{b, c, a}, rows)
	a.Credentials["subscription_expires_at"] = later
	require.InDelta(t, 3600, order("earliest_expiry").rank(a), 1)
}

func TestOpenAIFastFailoverRoutingPreferenceNativeProviders(t *testing.T) {
	now := time.Now()
	soon := now.Add(time.Minute)
	quota := gatewayRoutingOrder{policy: GatewayRoutingPreference{Mode: "quota_balance"}.compile(), now: now}
	anthropic := &Account{Platform: PlatformAnthropic, SessionWindowEnd: &soon, Extra: map[string]any{
		"session_window_utilization": 0.25, "passive_usage_7d_utilization": 0.65, "passive_usage_7d_reset": now.Add(time.Hour),
	}}
	require.InDelta(t, 0.65, quota.rank(anthropic), 0.001)
	grok := &Account{Platform: PlatformGrok, Extra: map[string]any{"grok_sched_reset_at": soon}}
	require.True(t, math.IsInf(quota.rank(grok), 1))
	grok.Extra["grok_sched_utilization"] = 0
	require.Zero(t, quota.rank(grok))
	svc := &GeminiMessagesCompatService{rateLimitService: routingTestLimit(t, "false", `{"mode":"preferred","preferred_id":2}`)}
	accounts := []Account{{ID: 1, Platform: PlatformGemini, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}, {ID: 2, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}}
	selected := svc.selectBestGeminiAccount(context.Background(), accounts, "", nil, PlatformGemini, false)
	require.NotNil(t, selected)
	require.Equal(t, int64(2), selected.ID)
}

func TestOpenAIFastFailoverRoutingPreferenceConcurrentSamples(t *testing.T) {
	s := &OpenAIGatewayService{cfg: &config.Config{}}
	s.cfg.Gateway.OpenAIFastFailover = true
	now := time.Now()
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	order := gatewayRoutingOrder{policy: GatewayRoutingPreference{Mode: "quota_balance"}.compile(), now: now, health: &s.openAIRouteHealth}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			s.observeCodexQuotaBody(a.ID, now.Add(time.Duration(i)*time.Millisecond), []byte(`{"rate_limit":{"primary_window":{"used_percent":23}}}`))
		}
	}()
	for i := 0; i < 50; i++ {
		order.rank(a)
	}
	<-done
	s.observeCodexQuotaBody(a.ID, now.Add(-time.Minute), []byte(`{"rate_limit":{"primary_window":{"used_percent":98}}}`))
	require.Equal(t, 0.23, order.rank(a))
}

func TestOpenAIFastFailoverRoutingPreferenceSettings(t *testing.T) {
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	ctx := context.Background()
	repo := &settingUpdateRepoStub{}
	svc := NewSettingService(repo, &config.Config{})
	p := parseGatewayRoutingPreference(`{"mode":"lowest_cost","order":[2,1],"hints":[{"account_id":2,"free":false,"marginal_cost":0}]}`)
	require.NoError(t, svc.UpdateSettings(ctx, &SystemSettings{GatewayRoutingPreference: p}))
	require.Equal(t, "lowest_cost", schedulerRuntimeSettings(ctx, nil).routing.mode)
	stored, err := NewSettingService(&settingGetAllRepoStub{values: repo.updates}, &config.Config{}).GetAllSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, p, stored.GatewayRoutingPreference)
	for _, bad := range []GatewayRoutingPreference{
		{Mode: "unknown"}, {Mode: "preferred"}, {Mode: "sequential", Order: []int64{1, 1}}, {Mode: "sequential", Order: []int64{-1}},
		{Mode: "free_first", Hints: []GatewayRoutingHint{{AccountID: 1}, {AccountID: 1}}},
		{Mode: "lowest_cost", Hints: []GatewayRoutingHint{{AccountID: 1, MarginalCost: func() *float64 { v := -1.0; return &v }()}}},
	} {
		require.Error(t, svc.UpdateSettings(ctx, &SystemSettings{GatewayRoutingPreference: bad}))
	}
	require.NoError(t, svc.UpdateSettings(ctx, &SystemSettings{}))
	require.Nil(t, schedulerRuntimeSettings(ctx, nil).routing)
	require.Nil(t, parseGatewayRoutingPreference("invalid").compile())
}
