//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

// chatGPTSettingsRecorder 在 HTTP 传输层接住发往 chatgpt.com 的请求（不出网），一律回 200 {}，
// 并记下改训练数据共享设置（PATCH settings/account_user_setting）的次数。
type chatGPTSettingsRecorder struct {
	mu      sync.Mutex
	patches int
}

func (r *chatGPTSettingsRecorder) factory() PrivacyClientFactory {
	return func(string) (*req.Client, error) {
		c := req.C()
		c.GetTransport().WrapRoundTripFunc(func(http.RoundTripper) req.HttpRoundTripFunc {
			return func(rq *http.Request) (*http.Response, error) {
				if rq.Method == http.MethodPatch && strings.HasSuffix(rq.URL.Path, "/settings/account_user_setting") {
					r.mu.Lock()
					r.patches++
					r.mu.Unlock()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader("{}")),
					Request:    rq,
				}, nil
			}
		})
		return c, nil
	}
}

func (r *chatGPTSettingsRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.patches
}

func skipTrainingOptOutConfig(skip bool) *config.Config {
	return &config.Config{Gateway: config.GatewayConfig{OpenAIOAuthSkipTrainingOptOut: skip}}
}

func newOpenAIOAuthAccountForPrivacyTest() *Account {
	return &Account{
		ID:          1,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "access-token"},
	}
}

func TestEnrichTokenInfo_TrainingOptOutFollowsConfig(t *testing.T) {
	for _, tc := range []struct {
		name        string
		skip        bool
		wantPatches int
		wantMode    string
	}{
		{name: "default turns training off", skip: false, wantPatches: 1, wantMode: PrivacyModeTrainingOff},
		{name: "skip leaves the account setting untouched", skip: true, wantPatches: 0, wantMode: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &chatGPTSettingsRecorder{}
			svc := &OpenAIOAuthService{privacyClientFactory: rec.factory()}
			svc.SetSkipTrainingOptOut(tc.skip)

			info := &OpenAITokenInfo{AccessToken: "access-token", PlanType: "plus"}
			svc.enrichTokenInfo(context.Background(), info, "")

			require.Equal(t, tc.wantPatches, rec.count())
			require.Equal(t, tc.wantMode, info.PrivacyMode)
		})
	}
}

func TestProvideOpenAIOAuthService_ReadsSkipTrainingOptOut(t *testing.T) {
	require.True(t, ProvideOpenAIOAuthService(nil, nil, nil, skipTrainingOptOutConfig(true)).skipTrainingOptOut)
	require.False(t, ProvideOpenAIOAuthService(nil, nil, nil, skipTrainingOptOutConfig(false)).skipTrainingOptOut)
	require.False(t, ProvideOpenAIOAuthService(nil, nil, nil, nil).skipTrainingOptOut)
}

func TestAdminService_EnsureOpenAIPrivacy_SkipTrainingOptOut(t *testing.T) {
	rec := &chatGPTSettingsRecorder{}
	svc := &adminServiceImpl{
		cfg:                  skipTrainingOptOutConfig(true),
		accountRepo:          &mockAccountRepoForGemini{},
		privacyClientFactory: rec.factory(),
	}

	require.Empty(t, svc.EnsureOpenAIPrivacy(context.Background(), newOpenAIOAuthAccountForPrivacyTest()))
	require.Zero(t, rec.count())

	// 管理员手动触发的隐私设置不受该配置影响
	require.Equal(t, PrivacyModeTrainingOff, svc.ForceOpenAIPrivacy(context.Background(), newOpenAIOAuthAccountForPrivacyTest()))
	require.Equal(t, 1, rec.count())

	// 默认配置照旧关闭训练数据共享
	svc.cfg = skipTrainingOptOutConfig(false)
	require.Equal(t, PrivacyModeTrainingOff, svc.EnsureOpenAIPrivacy(context.Background(), newOpenAIOAuthAccountForPrivacyTest()))
	require.Equal(t, 2, rec.count())
}

func TestTokenRefreshService_EnsureOpenAIPrivacy_SkipTrainingOptOut(t *testing.T) {
	for _, tc := range []struct {
		name        string
		skip        bool
		wantPatches int
	}{
		{name: "default turns training off", skip: false, wantPatches: 1},
		{name: "skip leaves the account setting untouched", skip: true, wantPatches: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &chatGPTSettingsRecorder{}
			svc := NewTokenRefreshService(&mockAccountRepoForGemini{}, nil, nil, nil, nil, nil, nil, skipTrainingOptOutConfig(tc.skip), nil)
			svc.SetPrivacyDeps(rec.factory(), nil)

			svc.ensureOpenAIPrivacy(context.Background(), newOpenAIOAuthAccountForPrivacyTest())

			require.Equal(t, tc.wantPatches, rec.count())
		})
	}
}
