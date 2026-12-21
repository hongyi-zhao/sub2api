package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type responsesStickyCache struct {
	*schedulerTestGatewayCache
	refreshes int
	commits   int
}

func (c *responsesStickyCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	c.refreshes++
	return nil
}

func (c *responsesStickyCache) CompareAndBindSessionAccountID(ctx context.Context, group int64, key string, id int64, replace []int64, ttl time.Duration) (bool, error) {
	if prior := c.sessionBindings[key]; prior != 0 && prior != id && !slices.Contains(replace, prior) {
		return false, nil
	}
	c.commits++
	return true, c.SetSessionAccountID(ctx, group, key, id, ttl)
}

func TestOpenAIResponsesDeferredSticky(t *testing.T) {
	s, _, _ := newLiveCodexTestService(t)
	cache := &responsesStickyCache{schedulerTestGatewayCache: s.cache.(*schedulerTestGatewayCache)}
	s.cache = cache
	group := int64(9)
	s.cfg.Gateway.OpenAIWS.SessionHashDualWriteOld = true
	ctx := s.DeferResponsesStickyBinding(withOpenAILegacySessionHash(context.Background(), "previous"), "session")
	selectAccount := func(model string) int64 {
		t.Helper()
		result, _, err := s.SelectAccountWithScheduler(ctx, &group, "", "session", model, nil, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		if result.ReleaseFunc != nil {
			result.ReleaseFunc()
		}
		require.NoError(t, s.BindStickySessionAfterProfitAdmission(ctx, &group, "session", result.Account.ID))
		return result.Account.ID
	}
	// A hit does not extend the TTL until forwarding succeeds.
	require.Equal(t, int64(1), selectAccount("gpt-common"))
	require.Zero(t, cache.refreshes)
	require.Zero(t, cache.commits)
	// The first account is ineligible for this model. If the new account
	// fails during forwarding there is no temporary change to roll back.
	require.Equal(t, int64(2), selectAccount("gpt-6.3-astra"))
	require.Equal(t, int64(1), cache.sessionBindings["openai:session"])
	require.Empty(t, cache.deletedSessions)
	require.NoError(t, s.CommitResponsesStickyBinding(ctx, &group, "session", 2))
	require.Equal(t, int64(2), cache.sessionBindings["openai:session"])
	require.Equal(t, int64(2), cache.sessionBindings["openai:previous"])
	require.Equal(t, 2, cache.commits)
}

func TestOpenAIResponsesDeferredStickyConcurrentWinner(t *testing.T) {
	s, _, _ := newLiveCodexTestService(t)
	cache := &responsesStickyCache{schedulerTestGatewayCache: s.cache.(*schedulerTestGatewayCache)}
	s.cache = cache
	for _, session := range []string{"new", "session"} {
		ctx := s.DeferResponsesStickyBinding(context.Background(), session)
		_, _ = s.getStickySessionAccountID(ctx, nil, session)
		require.NoError(t, s.BindStickySession(ctx, nil, session, 2))
		require.NotEqual(t, int64(2), cache.sessionBindings["openai:"+session])
		require.NoError(t, s.BindStickySession(context.Background(), nil, session, 3))
		require.NoError(t, s.CommitResponsesStickyBinding(ctx, nil, session, 2))
		require.Equal(t, int64(3), cache.sessionBindings["openai:"+session])
	}
	require.Zero(t, cache.commits)
}
