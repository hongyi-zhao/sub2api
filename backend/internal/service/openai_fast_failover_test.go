package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAIFastFailoverSkipsDepletedStickyAccount(t *testing.T) {
	s, accounts, catalog := newLiveCodexTestService(t)
	s.cfg.Gateway.OpenAIFastFailover = true
	catalog.freeDepleted.Store(true)
	ctx := context.Background()
	group := int64(9)
	require.NoError(t, s.getOpenAIWSStateStore().BindResponseAccount(ctx, group, "resp_old", 1, time.Hour))
	selected, decision, err := s.SelectAccountWithScheduler(ctx, &group, "resp_old", "session", "gpt-common", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	if selected.ReleaseFunc != nil {
		defer selected.ReleaseFunc()
	}
	require.Equal(t, int64(2), selected.Account.ID)
	require.False(t, decision.StickyPreviousHit)
	require.False(t, decision.StickySessionHit)
	now := time.Now()
	a := &accounts[0]
	require.True(t, s.openAIRouteUnavailable(a, "gpt-common", now))
	require.False(t, s.openAIRouteUnavailable(a, "gpt-common", now.Add(301*time.Second)))
	require.False(t, s.openAIRouteUnavailable(a, "gpt-image-2", now))
	s.observeCodexQuotaBody(a.ID, now.Add(-time.Minute), []byte(`{"rate_limit":{"allowed":true}}`))
	require.True(t, s.openAIRouteUnavailable(a, "gpt-common", now))
	s.observeCodexQuotaBody(a.ID, now, []byte(`{"rate_limit":{"allowed":true,"primary_window":{"used_percent":9}}}`))
	require.False(t, s.openAIRouteUnavailable(a, "gpt-common", now))
	s.observeCodexQuotaBody(a.ID, now.Add(time.Second), []byte(`{"rate_limit":{"allowed":false,"limit_reached":true}}`))
	require.True(t, s.openAIRouteUnavailable(a, "gpt-common", now))
	require.False(t, s.openAIRouteUnavailable(a, "gpt-common", now.Add(62*time.Second)))
}

func TestOpenAIFastFailoverCooldown(t *testing.T) {
	s := &OpenAIGatewayService{cfg: &config.Config{}}
	s.cfg.Gateway.OpenAIFastFailover = true
	now := time.Now()
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	b := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	e := &UpstreamFailoverError{StatusCode: 503, ResponseHeaders: http.Header{"Retry-After": {"45"}}, RetryableOnSameAccount: true}
	s.preferNextOpenAIAccount(a, e)
	require.False(t, e.RetryableOnSameAccount)
	s.recordOpenAIRouteFailure(a, "m", e, now)
	s.recordOpenAIRouteFailure(a, "m", &UpstreamFailoverError{StatusCode: 502}, now.Add(time.Second))
	require.True(t, s.openAIRouteUnavailable(a, "m", now.Add(44*time.Second)))
	require.False(t, s.openAIRouteUnavailable(a, "m", now.Add(45*time.Second)))
	require.False(t, s.openAIRouteUnavailable(a, "other", now))
	require.False(t, s.openAIRouteUnavailable(b, "m", now))
	e.StatusCode = 429
	e.ResponseHeaders.Set("Retry-After", "2")
	e.ResponseHeaders.Set("X-Codex-Primary-Used-Percent", "100")
	e.ResponseHeaders.Set("X-Codex-Primary-Window-Minutes", "300")
	e.ResponseHeaders.Set("X-Codex-Primary-Reset-After-Seconds", "120")
	s.recordOpenAIRouteFailure(b, "m", e, now)
	require.True(t, s.openAIRouteUnavailable(b, "other", now.Add(115*time.Second)))
	require.False(t, s.openAIRouteUnavailable(b, "m", now.Add(125*time.Second)))
	for _, code := range []int{401, 402, 408, 429, 502, 503, 504, 529} {
		require.True(t, s.shouldSwitchOpenAIPassthrough(b, code, nil))
		require.True(t, s.shouldFailoverOpenAIUpstreamResponse(a, code, "", nil))
	}
	for _, payload := range []string{`{"error":{"code":"invalid_prompt"}}`, `{"error":{"code":"content_policy_violation"}}`, `{"error":{"type":"invalid_request_error"}}`} {
		require.False(t, s.shouldSwitchOpenAIPassthrough(a, 503, []byte(payload)))
		require.False(t, s.shouldFailoverOpenAIUpstreamResponse(b, 503, "", []byte(payload)))
	}
	require.False(t, s.shouldSwitchOpenAIPassthrough(a, 403, []byte(`{"error":{"message":"request forbidden"}}`)))
	require.False(t, s.shouldSwitchOpenAIPassthrough(a, 413, nil))
	s.cfg.Gateway.OpenAIFastFailover = false
	require.False(t, s.openAIRouteUnavailable(a, "m", now))
	require.False(t, s.shouldSwitchOpenAIPassthrough(b, 503, nil))
}
