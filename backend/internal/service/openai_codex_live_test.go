package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type liveCodexAccounts struct{ schedulerTestOpenAIAccountRepo }

func (r liveCodexAccounts) ListByGroup(context.Context, int64) ([]Account, error) {
	return r.accounts, nil
}

type liveCodexTestCatalog struct {
	freeDepleted atomic.Bool
	downgraded   atomic.Bool
	usageStatus  atomic.Int32
	modelStatus  atomic.Int32
	modelCalls   atomic.Int32
	usageCalls   atomic.Int32
	empty        atomic.Bool
}

func newLiveCodexTestService(t *testing.T) (*OpenAIGatewayService, []Account, *liveCodexTestCatalog) {
	t.Helper()
	catalog := new(liveCodexTestCatalog)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("ChatGPT-Account-Id")
		if r.Method != "GET" || (id != "free" && id != "paid") || r.Header.Get("Authorization") != "Bearer token-"+id || r.Header.Get("If-None-Match") != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/codex/models":
			catalog.modelCalls.Add(1)
			if r.URL.Query().Get("client_version") == "" {
				t.Error("missing client version")
			}
			if code := catalog.modelStatus.Load(); code != 0 {
				w.WriteHeader(int(code))
				return
			}
			w.Header().Set("ETag", `"constant"`)
			if catalog.empty.Load() {
				_, _ = fmt.Fprint(w, `{"models":[]}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"meta":1,"models":[
				{"slug":"gpt-common","available_in_plans":["free","prolite"]},
				{"slug":"gpt-6.3-astra","available_in_plans":["prolite"]},
				{"slug":"gpt-%s","visibility":"hide"},
				{"slug":"gpt-internal","supported_in_api":false},
				{"slug":"gpt-none","available_in_plans":[]}
			]}`, id)
		case "/backend-api/wham/usage":
			catalog.usageCalls.Add(1)
			if code := catalog.usageStatus.Load(); code != 0 {
				w.WriteHeader(int(code))
				return
			}
			plan := "free"
			if id == "free" && catalog.freeDepleted.Load() {
				_, _ = fmt.Fprint(w, `{"plan_type":"free","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_after_seconds":300}}}`)
				return
			}
			if id == "paid" && !catalog.downgraded.Load() {
				plan = "prolite"
			}
			_, _ = fmt.Fprintf(w, `{"plan_type":%q}`, plan)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	modelURL, usageURL := chatgptCodexModelsURL, liveCodexUsageURL
	chatgptCodexModelsURL, liveCodexUsageURL = server.URL+"/backend-api/codex/models", server.URL+"/backend-api/wham/usage"
	t.Cleanup(func() { chatgptCodexModelsURL, liveCodexUsageURL = modelURL, usageURL })
	var accounts []Account
	for i, id := range []string{"free", "paid"} {
		accounts = append(accounts, Account{
			ID: int64(i + 1), GroupIDs: []int64{9}, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 2,
			Extra:       map[string]any{"openai_passthrough": true, "openai_oauth_responses_websockets_v2_enabled": true},
			Credentials: map[string]any{"access_token": "token-" + id, "chatgpt_account_id": id, "plan_type": "prolite"},
		})
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexLiveModels = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	s := &OpenAIGatewayService{
		accountRepo:        liveCodexAccounts{schedulerTestOpenAIAccountRepo{accounts: accounts}},
		cache:              &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:session": 1}},
		cfg:                cfg,
		rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("true"),
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
	return s, accounts, catalog
}

func TestLiveCodexRouting(t *testing.T) {
	s, accounts, catalog := newLiveCodexTestService(t)
	ctx := context.Background()
	group := &Group{ID: 9, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{1, 2}, KeepHiddenAutoModes: true}}
	merged, _, err := s.FetchPinnedCodexModelsManifest(ctx, group, CodexCanonicalClientVersion())
	require.NoError(t, err)
	for _, id := range []string{"gpt-common", "gpt-6.3-astra", "gpt-free", "gpt-paid"} {
		require.Contains(t, string(merged.Body), id)
	}
	list, err := s.FetchOpenAIModelsList(ctx, &accounts[0])
	require.NoError(t, err)
	require.NotContains(t, string(list.Body), "gpt-6.3-astra")
	require.NotContains(t, string(merged.Body), "gpt-internal")
	require.NotContains(t, string(merged.Body), "gpt-none")
	projected := accounts[0]
	projected.Credentials = nil
	require.True(t, s.liveCodexAllows(ctx, &projected, "gpt-free"))
	require.False(t, s.liveCodexAllows(ctx, &projected, "gpt-paid"))
	require.True(t, s.liveCodexAllows(ctx, &accounts[0], "gpt-image-2"))
	require.True(t, s.liveCodexAllows(ctx, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "custom"))
	require.NoError(t, s.getOpenAIWSStateStore().BindResponseAccount(ctx, group.ID, "resp_old", 1, time.Hour))
	selection, decision, err := s.SelectAccountWithScheduler(ctx, &group.ID, "resp_old", "session", "gpt-6.3-astra", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, int64(2), selection.Account.ID)
	require.False(t, decision.StickyPreviousHit)
	require.False(t, decision.StickySessionHit)
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	account, err := s.SelectAccountForModel(ctx, &group.ID, "", "gpt-free")
	require.NoError(t, err)
	require.Equal(t, int64(1), account.ID)
	_, err = s.SelectAccountForModel(ctx, &group.ID, "", "gpt-invented")
	require.Error(t, err)
	require.Equal(t, int32(2), catalog.modelCalls.Load())
	require.Equal(t, int32(2), catalog.usageCalls.Load())
}

func TestLiveCodexPlanRefreshAndForward(t *testing.T) {
	s, accounts, catalog := newLiveCodexTestService(t)
	ctx := context.Background()
	old, err := s.FetchCodexModelsManifest(ctx, &accounts[1], "", "")
	require.NoError(t, err)
	require.Contains(t, old.liveCodexIDs, "gpt-6.3-astra")
	catalog.downgraded.Store(true)
	expireCodexModelsManifestCache(s, time.Second)
	next, err := s.FetchCodexModelsManifest(ctx, &accounts[1], "", old.ETag)
	require.NoError(t, err)
	require.False(t, next.NotModified)
	require.NotEqual(t, old.ETag, next.ETag)
	require.NotContains(t, next.liveCodexIDs, "gpt-6.3-astra")
	for _, stream := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		_, err = s.Forward(ctx, c, &accounts[1], []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%t}`, stream)))
		require.ErrorAs(t, err, new(*UpstreamFailoverError))
		require.False(t, c.Writer.Written())
	}
	catalog.empty.Store(true)
	expireCodexModelsManifestCache(s, time.Second)
	require.False(t, s.liveCodexAllows(ctx, &accounts[1], "gpt-common"))
}

func TestLiveCodexOutagesAndIsolation(t *testing.T) {
	s, accounts, catalog := newLiveCodexTestService(t)
	ctx := context.Background()
	account := &accounts[1]
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !s.liveCodexAllows(ctx, account, "gpt-6.3-astra") {
				t.Error("expected entitlement")
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), catalog.modelCalls.Load())
	require.Equal(t, int32(1), catalog.usageCalls.Load())
	catalog.usageStatus.Store(503)
	expireCodexModelsManifestCache(s, time.Second)
	require.True(t, s.liveCodexAllows(ctx, account, "gpt-6.3-astra"))
	require.False(t, s.liveCodexAllows(ctx, &accounts[0], "gpt-6.3-astra"))
	expireCodexModelsManifestCache(s, openAIModelsCacheStaleTTL+time.Second)
	require.False(t, s.liveCodexAllows(ctx, account, "gpt-6.3-astra"))
	catalog.usageStatus.Store(0)
	require.True(t, s.liveCodexAllows(ctx, account, "gpt-6.3-astra"))
	catalog.modelStatus.Store(403)
	expireCodexModelsManifestCache(s, time.Second)
	require.False(t, s.liveCodexAllows(ctx, account, "gpt-6.3-astra"))
	catalog.modelStatus.Store(503)
	require.False(t, s.liveCodexAllows(ctx, account, "gpt-6.3-astra"))
}

func TestLiveCodexExplicitModelDenial(t *testing.T) {
	s, accounts, catalog := newLiveCodexTestService(t)
	ctx := context.Background()
	for i := range accounts {
		require.True(t, s.liveCodexAllows(ctx, &accounts[i], "gpt-common"))
	}
	require.False(t, s.rejectLiveCodexModel(&accounts[0], "gpt-common", 400, []byte(`{"error":{"code":"invalid_prompt"}}`)))
	require.True(t, s.rejectLiveCodexModel(&accounts[0], "gpt-common", 404, []byte(`{"error":{"code":"model_not_found"}}`)))
	require.False(t, s.liveCodexAllows(ctx, &accounts[0], "gpt-common"))
	require.True(t, s.liveCodexAllows(ctx, &accounts[0], "gpt-free"))
	require.True(t, s.liveCodexAllows(ctx, &accounts[1], "gpt-common"))
	account, err := s.SelectAccountForModel(ctx, nil, "session", "gpt-common")
	require.NoError(t, err)
	require.Equal(t, int64(2), account.ID)
	require.Equal(t, int32(2), catalog.modelCalls.Load())
	expireCodexModelsManifestCache(s, time.Second)
	require.True(t, s.liveCodexAllows(ctx, &accounts[0], "gpt-common"))
}
