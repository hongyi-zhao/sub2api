//go:build unit

package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpdateSettingsRoutingPreferenceRoundTrip(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, nil)
	key := service.SettingKeyGatewayRoutingPreference
	get := func() service.GatewayRoutingPreference {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings", nil)
		h.GetSettings(c)
		require.Equal(t, http.StatusOK, rec.Code)
		var response struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		var value service.GatewayRoutingPreference
		require.NoError(t, json.Unmarshal(response.Data[key], &value))
		return value
	}
	require.Equal(t, "default", get().Mode)
	choice := service.GatewayRoutingPreference{Mode: "preferred", PreferredID: 7}
	rec := doUpdateSettings(t, h, map[string]any{key: choice}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, choice, get())
	before := repo.values[key]
	require.Equal(t, http.StatusOK, doUpdateSettings(t, h, map[string]any{"site_name": "Example"}, nil).Code)
	require.Equal(t, before, repo.values[key], "older clients may omit the preference")
	require.Equal(t, http.StatusBadRequest, doUpdateSettings(t, h, map[string]any{key: map[string]any{"mode": "sequential", "order": []int{2, 2}}}, nil).Code)
	require.Equal(t, choice, get())
	require.Equal(t, http.StatusOK, doUpdateSettings(t, h, map[string]any{key: map[string]any{"mode": "default"}}, nil).Code)
	require.Equal(t, "default", get().Mode)
}
