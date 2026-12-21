package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type pollRepo struct{ *stubQuotaAccountRepo }

func (r pollRepo) GetByIDs(ctx context.Context, ids []int64) ([]*Account, error) {
	var out []*Account
	for _, id := range ids {
		a, err := r.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func newPollFixture(t *testing.T, handler http.HandlerFunc) (*AccountUsageService, pollRepo) {
	t.Helper()
	owner := &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"chatgpt_account_id": "test-owner"}}
	shadow := &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ParentAccountID: &owner.ID, QuotaDimension: QuotaDimensionSpark}
	peer := &Account{ID: 103, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"chatgpt_account_id": "test-peer"}}
	repo := pollRepo{&stubQuotaAccountRepo{accounts: map[int64]*Account{101: owner, 102: shadow, 103: peer}}}
	tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(owner): "test-owner-token", OpenAITokenCacheKey(peer): "test-peer-token"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), newQuotaRedirectingFactory(server), nil)
	return &AccountUsageService{accountRepo: repo, openAIQuotaService: quota}, repo
}

func TestCodexQuotaPollBatchIsolationAndCadence(t *testing.T) {
	var count atomic.Int32
	svc, repo := newPollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		switch r.Header.Get("ChatGPT-Account-ID") {
		case "test-owner":
			fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":4.5,"limit_window_seconds":10800,"reset_at":2100000000,"reset_after_seconds":50},"secondary_window":{"used_percent":50.1,"limit_window_seconds":604800}},"additional_rate_limits":[{"metered_feature":"codex_bengalfox","rate_limit":{"primary_window":{"used_percent":91.2,"limit_window_seconds":18000}}}],"credits":{"has_credits":true,"balance":"6.75"},"rate_limit_reset_credits":{"available_count":0}}`)
		case "test-peer":
			fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":32400}}}`)
		default:
			t.Error("wrong workspace")
		}
	})
	ctx := context.Background()
	rows, failures, err := svc.GetUsageBatch(ctx, []int64{101, 102, 103, 101}, false)
	require.NoError(t, err)
	require.Empty(t, failures)
	require.EqualValues(t, 2, count.Load())
	require.Equal(t, 4.5, rows[101].FiveHour.Utilization)
	require.EqualValues(t, 10800, rows[101].FiveHour.WindowSeconds)
	require.EqualValues(t, 2100000000, rows[101].FiveHour.ResetsAt.Unix())
	require.Equal(t, 50.1, rows[101].SevenDay.Utilization)
	require.Equal(t, "6.75", *rows[101].CodexCredits.Balance)
	require.Equal(t, 0, *rows[101].CodexResetCount)
	require.Equal(t, 91.2, rows[102].FiveHour.Utilization)
	require.Nil(t, rows[102].SevenDay)
	require.Nil(t, rows[103].FiveHour)
	require.Zero(t, rows[103].SevenDay.Utilization)
	require.NotNil(t, rows[103].SevenDay.ResetsAt)
	previous, err := svc.GetUsage(ctx, 101)
	require.NoError(t, err)
	monitored, err := svc.GetUsageForAccount(ctx, repo.accounts[101])
	require.NoError(t, err)
	require.Equal(t, previous.UpdatedAt, monitored.UpdatedAt)
	require.EqualValues(t, 2, count.Load())
	require.Equal(t, rows[101].UpdatedAt, previous.UpdatedAt)
	// Simulate a 13 s upstream response: the next tick is due 2 s after completion,
	// not 15 s later. Expire only the start time, leave successful timestamps alone.
	for key, item := range svc.codexPoll.entries.Items() {
		prior := item.Object.(codexPollEntry)
		prior.started = prior.started.Add(-15 * time.Second)
		require.Nil(t, prior.usage(repo.accounts[101], time.Now(), false).CodexCredits)
		svc.codexPoll.entries.SetDefault(key, prior)
	}
	fresh, err := svc.GetUsage(ctx, 101)
	require.NoError(t, err)
	require.EqualValues(t, 3, count.Load())
	require.NotNil(t, fresh.UpdatedAt)
	require.Zero(t, repo.extraUpdateCalls)
}

func TestCodexQuotaPollErrorsKeepObservation(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
		retry      int
	}{
		{503, `{"error":{"message":"overloaded","headers":{"authorization":"private"}}}`, errorCodeQuotaRefreshFailed, 15},
		{401, `{"error":{"code":"token_revoked"}}`, "quota_revoked", 300},
		{401, `{"error":{"code":"expired"}}`, "quota_unauthorized", 300},
		{403, `{"error":{"code":"denied"}}`, "quota_forbidden", 300},
		{429, `{"error":{"headers":{"retry-after":"184","cookie":"private"}}}`, "quota_rate_limited", 184},
		{200, `{"rate_limit":{"primary_window":{"reset_after_seconds":123}}}`, errorCodeQuotaRefreshFailed, 15},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var count atomic.Int32
			svc, repo := newPollFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if count.Add(1) == 1 {
					fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":27}}}`)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			ctx := context.Background()
			first, err := svc.GetUsage(ctx, 101)
			require.NoError(t, err)
			require.NotNil(t, first.UpdatedAt)
			for i := 0; i < 3; i++ {
				row, err := svc.GetUsage(ctx, 101, true)
				require.NoError(t, err)
				require.Equal(t, tc.code, row.ErrorCode)
				require.Equal(t, tc.code == "quota_revoked", row.NeedsReauth)
				require.InDelta(t, tc.retry, row.CodexRetryAfter, 1)
				require.Equal(t, first.UpdatedAt, row.UpdatedAt)
				require.Equal(t, 27., row.FiveHour.Utilization)
				b, _ := json.Marshal(row)
				require.NotContains(t, string(b), "private")
				require.NotContains(t, string(b), "headers")
			}
			require.EqualValues(t, 2, count.Load())
			require.Zero(t, repo.extraUpdateCalls)
			require.Equal(t, StatusActive, repo.accounts[101].Status)
		})
	}
}

func TestCodexQuotaPollInactiveParentAndResume(t *testing.T) {
	var count atomic.Int32
	svc, repo := newPollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":27}}}`)
	})
	ctx := context.Background()
	owner := repo.accounts[101]
	for _, status := range []string{"inactive", StatusDisabled} {
		owner.Status = status
		rows, failures, err := svc.GetUsageBatch(ctx, []int64{101, 102}, true)
		require.NoError(t, err)
		require.Empty(t, failures)
		require.Equal(t, "passive", rows[101].Source)
		require.Equal(t, "passive", rows[102].Source)
		require.Empty(t, rows[101].ErrorCode)
		require.Zero(t, count.Load())
	}
	owner.Status = StatusActive
	cooldown := time.Now().Add(time.Minute)
	owner.OverloadUntil = &cooldown
	row, err := svc.GetUsage(ctx, owner.ID)
	require.NoError(t, err)
	require.Equal(t, "active", row.Source)
	require.EqualValues(t, 1, count.Load())
}

func TestCodexQuotaPollCheckNowIsScopedAndReadOnly(t *testing.T) {
	var owner, peer atomic.Int32
	svc, repo := newPollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var count int32
		switch r.Header.Get("ChatGPT-Account-ID") {
		case "test-owner":
			count = owner.Add(1)
		case "test-peer":
			count = peer.Add(1)
		default:
			t.Error("unexpected account")
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d}},"rate_limit_reset_credits":{"available_count":2}}`, count)
	})
	ctx := context.Background()
	rows, failures, err := svc.GetUsageBatch(ctx, []int64{101, 103}, false)
	require.NoError(t, err)
	require.Empty(t, failures)
	require.Equal(t, 1., rows[101].FiveHour.Utilization)
	require.Equal(t, 1., rows[103].FiveHour.Utilization)
	first := rows[101].UpdatedAt
	rows, failures, err = svc.GetUsageBatch(ctx, []int64{101}, true)
	require.NoError(t, err)
	require.Empty(t, failures)
	require.Len(t, rows, 1)
	require.Equal(t, 2., rows[101].FiveHour.Utilization)
	require.True(t, rows[101].UpdatedAt.After(*first))
	require.Equal(t, 2, *rows[101].CodexResetCount)
	fresh, err := svc.GetUsage(ctx, 101, true)
	require.NoError(t, err)
	require.Equal(t, 3., fresh.FiveHour.Utilization)
	cached, err := svc.GetUsage(ctx, 101, false)
	require.NoError(t, err)
	require.Equal(t, fresh.UpdatedAt, cached.UpdatedAt)
	require.Equal(t, 3., cached.FiveHour.Utilization)
	require.EqualValues(t, 3, owner.Load())
	require.EqualValues(t, 1, peer.Load())
	require.Zero(t, repo.extraUpdateCalls)
}

func TestCodexQuotaPollSingleflight(t *testing.T) {
	var count atomic.Int32
	svc, _ := newPollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		time.Sleep(40 * time.Millisecond)
		fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":27}}}`)
	})
	svc.usageLogRepo = &usageBatchLogRepoStub{}
	rows := make(chan *UsageInfo, 16)
	for i := 0; i < cap(rows); i++ {
		go func(force bool) { u, _ := svc.GetUsage(context.Background(), 101, force); rows <- u }(i%2 == 0)
	}
	for i := 0; i < cap(rows); i++ {
		row := <-rows
		require.NotNil(t, row)
		require.Equal(t, 27., row.FiveHour.Utilization)
		require.NotNil(t, row.FiveHour.WindowStats)
	}
	require.EqualValues(t, 1, count.Load())
}
