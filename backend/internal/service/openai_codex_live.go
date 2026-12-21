package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Keep both URLs fixed in production. Tests replace them with the same isolated
// HTTP server so no real account can be reached by a regression test.
var liveCodexUsageURL = chatGPTUsageURL

type liveCodexContextKey struct{}

func (s *OpenAIGatewayService) liveCodexEnabled(account *Account) bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAICodexLiveModels &&
		account != nil && account.IsOpenAIOAuth() && !account.IsOpenAIAgentIdentity()
}

func (s *OpenAIGatewayService) withLiveCodexRouting(ctx context.Context) context.Context {
	if ctx == nil || s == nil || s.cfg == nil || !s.cfg.Gateway.OpenAICodexLiveModels || ctx.Value(liveCodexContextKey{}) == s {
		return ctx
	}
	return context.WithValue(ctx, liveCodexContextKey{}, s)
}

// Native passthrough can ignore administrator model mappings but must still
// satisfy the account's actual entitlement. The image API is a separate catalog.
func (s *OpenAIGatewayService) liveCodexAllows(ctx context.Context, account *Account, model string) bool {
	model = strings.TrimSpace(model)
	if s.openAIRouteUnavailable(account, model, time.Now()) {
		return false
	}
	if !s.liveCodexEnabled(account) || model == "" || IsGPTImageGenerationModel(model) {
		return true
	}
	// Scheduler metadata deliberately omits access tokens and proxy details.
	// Resolve the selected identity through the same full-account cache used by
	// the forwarder; never put those credentials into the scheduling snapshot.
	if (account.GetOpenAIAccessToken() == "" && !account.IsShadow()) || (account.ProxyID != nil && account.Proxy == nil) {
		id := account.ID
		var err error
		switch {
		case s.schedulerSnapshot != nil:
			account, err = s.schedulerSnapshot.GetAccount(ctx, id)
		case s.accountRepo != nil:
			account, err = s.accountRepo.GetByID(ctx, id)
		default:
			return false
		}
		if err != nil || !s.liveCodexEnabled(account) || account.ID != id || (account.ProxyID != nil && account.Proxy == nil) {
			return false
		}
	}
	version := CodexCanonicalClientVersion()
	if s.settingService != nil {
		version = s.settingService.GetOpenAICodexClientVersion(ctx)
	}
	manifest, err := s.FetchCodexModelsManifest(ctx, account, version, "")
	if err != nil || manifest == nil {
		return false
	}
	_, allowed := manifest.liveCodexIDs[model]
	return allowed && !s.openAIRouteUnavailable(account, model, time.Now())
}

func invalidLiveCodexCatalog(reason string) error {
	return &codexModelsManifestUpstreamError{
		err:       fmt.Errorf("invalid live Codex catalog: %s", reason),
		retryable: true,
	}
}

// A cached models ETag alone says nothing about a changed subscription.
// Re-evaluate plan_type and models as a single transaction on each refresh.
func (s *OpenAIGatewayService) liveCodexManifest(ctx context.Context, request openAIModelsRequest, body []byte) (*OpenAIModelsResponse, error) {
	request.url = liveCodexUsageURL
	started := time.Now()
	usage, err := s.fetchOpenAIModelsUpstream(ctx, request, "")
	if err != nil {
		return nil, err
	}
	var entitlement struct {
		Plan string `json:"plan_type"`
	}
	if json.Unmarshal(usage.Body, &entitlement) != nil || strings.TrimSpace(entitlement.Plan) == "" {
		return nil, invalidLiveCodexCatalog("missing plan_type")
	}
	s.observeCodexQuotaBody(request.credentialAccountID, started, usage.Body)
	return liveCodexFilter(body, strings.TrimSpace(entitlement.Plan), request.accountID, "")
}

func liveCodexFilter(body []byte, plan string, accountID int64, rejected string) (*OpenAIModelsResponse, error) {
	envelope, models, err := modelCatalogEntries(body, "models")
	if err != nil {
		return nil, invalidLiveCodexCatalog("missing models")
	}
	ids := make(map[string]struct{}, len(models))
	kept := make([]json.RawMessage, 0, len(models))
	for _, raw := range models {
		var model struct {
			Slug  string   `json:"slug"`
			Plans []string `json:"available_in_plans"`
			API   *bool    `json:"supported_in_api"`
		}
		if json.Unmarshal(raw, &model) != nil || strings.TrimSpace(model.Slug) == "" {
			return nil, invalidLiveCodexCatalog("invalid model")
		}
		if model.Slug == rejected || (model.API != nil && !*model.API) {
			continue
		}
		// An absent plan restriction belongs to the authenticated catalog.
		// An explicit empty list does not grant access. "hide" affects UI only.
		allowed := model.Plans == nil || rejected != "" // on rejection, the input is already plan-filtered
		for _, p := range model.Plans {
			if strings.EqualFold(strings.TrimSpace(p), plan) {
				allowed = true
				break
			}
		}
		if allowed {
			ids[model.Slug] = struct{}{}
			kept = append(kept, raw)
		}
	}
	envelope["models"], err = json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	filtered, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	return &OpenAIModelsResponse{
		Body: filtered, ETag: codexModelsManifestBodyETag(filtered), liveCodexIDs: ids, liveCodexAccountID: accountID,
	}, nil
}

// An explicit access denial can arrive between plan refreshes. Drop exactly
// that model from this account's cached catalogs until the next refresh.
// Keep unrelated requests and in-flight readers on immutable snapshots.
func (s *OpenAIGatewayService) rejectLiveCodexModel(account *Account, model string, status int, body []byte) bool {
	if model == "" || IsGPTImageGenerationModel(model) ||
		(status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusForbidden) {
		return false
	}
	if hit, _, _ := detectOpenAICyberPolicy(body); hit {
		return false
	}
	if !openAIModelDenied(status, body) {
		return false
	}
	if !s.liveCodexEnabled(account) {
		return s.fastOpenAIRouting(account)
	}
	c := &s.openAIModelsCache
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if entry.manifest.liveCodexAccountID != account.ID {
			continue
		}
		if _, ok := entry.manifest.liveCodexIDs[model]; !ok {
			continue
		}
		next, err := liveCodexFilter(entry.manifest.Body, "", account.ID, model)
		if err != nil {
			delete(c.entries, key)
			continue
		}
		entry.manifest = next
		c.entries[key] = entry
	}
	return true
}

// Preserve a verified pair only on temporary failures, never on auth/permission
// errors. A short retry window cannot extend the original absolute expiry.
func (c *openAIModelsCache) liveCodexFallback(key string, err error, now time.Time) *OpenAIModelsResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil
	}
	var upstream *codexModelsManifestUpstreamError
	if !now.Before(entry.staleUntil) || !errors.As(err, &upstream) || !upstream.retryable ||
		upstream.statusCode == http.StatusUnauthorized || upstream.statusCode == http.StatusForbidden {
		delete(c.entries, key)
		return nil
	}
	entry.expiresAt = now.Add(5 * time.Second)
	c.entries[key] = entry
	return entry.manifest
}
