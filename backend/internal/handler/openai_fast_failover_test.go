package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type fastFailoverUpstream struct {
	service.HTTPUpstream
	status  int
	failure string
	allFail bool
	ids     []int64
	models  []string
}

func (u *fastFailoverUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.ids = append(u.ids, id)
	u.models = append(u.models, gjson.GetBytes(raw, "model").String())
	status, body := u.status, u.failure
	headers := http.Header{"Content-Type": {"application/json"}, "Retry-After": {"60"}}
	if id != 1 && !u.allFail {
		status = 200
		body = `{"id":"resp_healthy","object":"response","model":"gpt-5.2","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
	} else if status == 200 {
		headers.Set("Content-Type", "text/event-stream")
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestOpenAIFastFailoverResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	one, two := []int64{1}, []int64{1, 2}
	partial := "data: " + `{"type":"response.output_text.delta","delta":"once"}` + "\n\n" +
		"data: " + `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"rate limited"}}}` + "\n\n"
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    []int64
		allFail bool
	}{
		{"overloaded", 503, `{"error":{"message":"busy"}}`, two, false},
		{"quota", 429, `{"error":{"code":"insufficient_quota"}}`, two, false},
		{"quota-type", 400, `{"error":{"type":"insufficient_quota"}}`, two, false},
		{"request-too-large", 413, `{"error":{"message":"payload too large"}}`, one, false},
		{"model", 403, `{"error":{"code":"model_not_available"}}`, two, false},
		{"missing-model", 404, `{"error":{"code":"model_not_found"}}`, two, false},
		{"invalid", 400, `{"error":{"type":"invalid_request_error","message":"malformed input"}}`, one, false},
		{"policy", 403, `{"error":{"code":"content_policy_violation"}}`, one, false},
		{"invalid-wrapped", 503, `{"error":{"type":"invalid_request_error","message":"invalid input"}}`, one, false},
		{"limit", 502, `{"error":{"message":"temporary upstream failure"}}`, two, true},
		{"no-replay", 200, partial, one, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			cfg.Gateway.MaxAccountSwitches = 1
			cfg.Gateway.OpenAIFastFailover = true
			group := int64(10)
			repo := &openAIWSFailoverHandlerAccountRepoStub{}
			for i := 1; i <= 3; i++ {
				repo.accounts = append(repo.accounts, service.Account{
					ID: int64(i), Name: fmt.Sprintf("pool-%d", i), Priority: i,
					Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true,
					Credentials: map[string]any{"api_key": "test", "base_url": "https://api.example.test",
						"pool_mode": true, "pool_mode_retry_count": float64(2), "pool_mode_retry_status_codes": []any{float64(tc.status)}},
					Extra: map[string]any{"openai_passthrough": true},
				})
			}
			upstream := &fastFailoverUpstream{status: tc.status, failure: tc.body, allFail: tc.allFail}
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			send := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				body := fmt.Sprintf(`{"model":"gpt-5.2","input":"hello","stream":%t}`, tc.status == 200)
				c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
					ID: 1803, GroupID: &group, User: &service.User{ID: 1703, Status: service.StatusActive},
					Group: &service.Group{ID: group, Platform: service.PlatformOpenAI, Status: service.StatusActive},
				})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1703})
				handler.Responses(c)
				return rec
			}
			rec := send()
			require.Equal(t, tc.want, upstream.ids, rec.Body.String())
			for _, model := range upstream.models {
				require.Equal(t, "gpt-5.2", model)
			}
			switch {
			case tc.allFail:
				require.GreaterOrEqual(t, rec.Code, 400)
			case tc.status == 200:
				require.Equal(t, 1, strings.Count(rec.Body.String(), "once"))
			case len(tc.want) == 2:
				require.Equal(t, 200, rec.Code)
				require.Equal(t, "resp_healthy", gjson.GetBytes(rec.Body.Bytes(), "id").String())
				require.Equal(t, 200, send().Code)
				require.Equal(t, []int64{1, 2, 2}, upstream.ids)
			default:
				require.GreaterOrEqual(t, rec.Code, 400)
			}
		})
	}
}
