package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// These are short-lived routing observations, independent of persistent account
// status. A delayed success must not erase a newer quota rejection; transport
// failures and model denials must not poison unrelated models or credentials.
type openAIRouteKey struct {
	id          int64
	kind, model string
}
type openAIRouteWindow struct {
	quota          *gatewayQuotaSnapshot
	started, until time.Time
}
type openAIRouteHealth struct {
	mu      sync.RWMutex
	windows map[openAIRouteKey]openAIRouteWindow
	sweep   time.Time
}

func (s *OpenAIGatewayService) fastOpenAIRouting(a *Account) bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIFastFailover && a != nil && a.Platform == PlatformOpenAI
}

func (h *openAIRouteHealth) store(key openAIRouteKey, started, until time.Time) {
	h.storeObservation(key, started, until, nil)
}

func (h *openAIRouteHealth) storeObservation(key openAIRouteKey, started, until time.Time, quota *gatewayQuotaSnapshot) {
	if key.id < 1 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.windows == nil {
		h.windows = make(map[openAIRouteKey]openAIRouteWindow)
	}
	old := h.windows[key]
	if started.Before(old.started) || (key.kind == "failure" && old.until.After(until)) {
		return
	}
	if now := time.Now(); !now.Before(h.sweep) {
		for k, entry := range h.windows {
			if now.After(entry.until) && now.Sub(entry.started) > 2*time.Minute && (entry.quota == nil || now.Sub(entry.started) > openAIQuotaHeadroomSnapshotStaleAfter) {
				delete(h.windows, k)
			}
		}
		h.sweep = now.Add(time.Minute)
	}
	h.windows[key] = openAIRouteWindow{started: started, until: until, quota: quota}
}

func codexQuotaKey(account *Account) openAIRouteKey {
	if account.IsShadow() {
		return openAIRouteKey{id: *account.ParentAccountID, kind: "spark"}
	}
	return openAIRouteKey{id: account.ID, kind: "codex"}
}

func (s *OpenAIGatewayService) observeCodexQuotaBody(id int64, started time.Time, data []byte) {
	var poll codexQuotaPoll
	if json.Unmarshal(data, &poll) == nil {
		s.observeCodexQuota(id, started, &poll)
	}
}

// The quota API may return only a weekly primary window. Neither missing
// percentages nor an expired reset timestamp imply exhaustion.
func (s *OpenAIGatewayService) observeCodexQuota(id int64, started time.Time, poll *codexQuotaPoll) {
	if s == nil || s.cfg == nil || poll == nil || id <= 0 {
		return
	}
	// A catalog refresh can return plan_type alone. It must update routing
	// metadata without clearing an earlier quota cooldown.
	if plan := strings.TrimSpace(poll.PlanType); plan != "" {
		s.openAIRouteHealth.storeObservation(openAIRouteKey{id: id, kind: "plan"}, started, time.Time{}, &gatewayQuotaSnapshot{plan: plan})
	}
	update := func(kind string, limits *codexPollLimits) {
		if limits == nil {
			return
		}
		now := time.Now()
		short, week := limits.windows(now)
		if short == nil && week == nil && limits.Allowed == nil && limits.Reached == nil {
			return
		}
		// Keep routing measurements separate from fast-failover cooldowns:
		// ranking may read a sample for longer than a failure is actionable.
		s.openAIRouteHealth.storeObservation(openAIRouteKey{id: id, kind: "rank:" + kind}, started, time.Time{}, &gatewayQuotaSnapshot{short: short, week: week})
		if !s.cfg.Gateway.OpenAIFastFailover {
			return
		}
		var until time.Time
		for _, w := range []*UsageProgress{short, week} {
			if w == nil || w.Utilization < 100 {
				continue
			}
			end := now.Add(time.Minute)
			if w.ResetsAt != nil {
				end = *w.ResetsAt
			}
			if end.After(now) && end.After(until) {
				until = end
			}
		}
		if until.IsZero() && ((limits.Reached != nil && *limits.Reached) || (limits.Allowed != nil && !*limits.Allowed)) {
			until = now.Add(time.Minute)
		}
		s.openAIRouteHealth.store(openAIRouteKey{id: id, kind: kind}, started, until)
	}
	update("codex", poll.Limits)
	for _, extra := range poll.Additional {
		if extra.Feature == "codex_bengalfox" {
			update("spark", extra.Limits)
			break
		}
	}
}

func (s *OpenAIGatewayService) openAIRouteUnavailable(a *Account, model string, now time.Time) bool {
	if !s.fastOpenAIRouting(a) || a.ID <= 0 {
		return false
	}
	h := &s.openAIRouteHealth
	h.mu.RLock()
	cooldown := h.windows[openAIRouteKey{id: a.ID, kind: "failure", model: strings.TrimSpace(model)}]
	accountBlock := h.windows[openAIRouteKey{id: a.ID, kind: "failure"}]
	quota := h.windows[codexQuotaKey(a)]
	h.mu.RUnlock()
	if cooldown.until.After(now) || accountBlock.until.After(now) {
		return true
	}
	if !a.IsOpenAIOAuth() || IsGPTImageGenerationModel(model) {
		return false
	}
	observed, _ := parseTime(fmt.Sprint(a.Extra["codex_usage_updated_at"]))
	if !quota.started.IsZero() && !observed.After(quota.started) {
		return quota.until.After(now)
	}
	// Already-persisted response headers can precede the first catalog fetch.
	for _, window := range []string{"5h", "7d"} {
		used, known := resolveOpenAIQuotaUtilization(a.Extra, window, now)
		if known && used >= 1 && (openAIQuotaWindowResetPending(a.Extra, window, now) ||
			(!observed.IsZero() && now.Sub(observed) < time.Minute)) {
			return true
		}
	}
	return false
}

func openAIModelDenied(status int, body []byte) bool {
	if status != 400 && status != 403 && status != 404 {
		return false
	}
	return isResponsesProbeModelUnavailable(status, body) ||
		isOpenAICompatibleModelNotFoundBody(body) ||
		(status == 403 && isResponsesProbeModelUnavailable(400, body))
}

// Do not reinterpret malformed input, policy responses, or account bindings as
// a capacity problem. A model rejection and a bad request can both be HTTP 400.
func (s *OpenAIGatewayService) openAIFastFailure(a *Account, status int, msg string, body []byte) (switchAccount, handled bool) {
	if !s.fastOpenAIRouting(a) {
		return false, false
	}
	if hit, _, _ := detectOpenAICyberPolicy(body); hit || isOpenAIContextWindowError(msg, body) {
		return false, true
	}
	code := openAIRouteErrorCode(body)
	switch code {
	case "content_policy_violation", "policy_violation", "safety_violation", "moderation_blocked", "invalid_request", "invalid_parameter", "invalid_prompt", "invalid_value", "unsupported_parameter", "invalid_json", "context_length_exceeded":
		return false, true
	case "insufficient_quota", "usage_limit_reached", "insufficient_balance", "billing_hard_limit_reached", "rate_limit_exceeded", "server_is_overloaded", "overloaded_error":
		return true, true
	}
	if openAIModelDenied(status, body) || isOpenAIHTTPUpstreamAccessStateError(status, msg, body) || isOpenAITransientProcessingError(status, msg, body) {
		return true, true
	}
	if status == http.StatusRequestEntityTooLarge || strings.EqualFold(gjson.GetBytes(body, "error.type").String(), "invalid_request_error") ||
		strings.EqualFold(gjson.GetBytes(body, "response.error.type").String(), "invalid_request_error") {
		return false, true
	}
	switch status {
	case 401, 402, 408, 429:
		return true, true
	case 403:
		switch code {
		case "insufficient_permissions", "permission_denied", "invalid_api_key", "missing_scope":
			return true, true
		}
		return false, true
	}
	if status >= 500 && status <= 599 {
		return true, true
	}
	if status >= 400 && status < 500 {
		return false, true
	}
	return false, false
}

func openAIRouteErrorCode(body []byte) string {
	code := firstNonEmpty(extractUpstreamErrorCode(body), gjson.GetBytes(body, "response.error.code").String(),
		gjson.GetBytes(body, "error.type").String(), gjson.GetBytes(body, "response.error.type").String())
	return strings.ToLower(strings.TrimSpace(code))
}

func (s *OpenAIGatewayService) shouldSwitchOpenAIPassthrough(a *Account, status int, body []byte) bool {
	if decision, handled := s.openAIFastFailure(a, status, "", body); handled {
		return decision
	}
	return shouldFailoverOpenAIPassthroughResponse(a, status, body)
}

func (s *OpenAIGatewayService) preferNextOpenAIAccount(a *Account, e *UpstreamFailoverError) {
	if !s.fastOpenAIRouting(a) || e == nil || e.BoundUpstreamPassthrough || e.ConnectionResetBeforeOutput || !e.ShouldRetryNextAccount() {
		return
	}
	if retry, handled := s.openAIFastFailure(a, e.StatusCode, "", e.ResponseBody); handled && retry {
		e.RetryableOnSameAccount = false
		e.SameAccountRetryDelay = 0
		e.SameAccountRetryDeadline = time.Time{}
	}
}

// The handler reports the original error only before selecting a replacement.
// Respect Retry-After without sleeping on the failed account. Never retry an
// already committed stream here: the handler owns that boundary and its budget.
func (s *OpenAIGatewayService) recordOpenAIRouteFailure(a *Account, model string, observed error, now time.Time) {
	var e *UpstreamFailoverError
	if !s.fastOpenAIRouting(a) || !errors.As(observed, &e) || e == nil || !e.ShouldRetryNextAccount() ||
		e.BoundUpstreamPassthrough || e.ConnectionResetBeforeOutput || e.IsCredentialFailure() {
		return
	}
	if retry, handled := s.openAIFastFailure(a, e.StatusCode, "", e.ResponseBody); !handled || !retry {
		return
	}
	model = strings.TrimSpace(model)
	delay := 5 * time.Second
	var quotaReset time.Time
	switch {
	case openAIModelDenied(e.StatusCode, e.ResponseBody):
		if model == "" {
			return
		}
		delay = time.Minute
	case e.StatusCode == 402 || e.StatusCode == 401:
		model = ""
		delay = 30 * time.Second
	case e.StatusCode == 429:
		delay = 15 * time.Second
		if disposition, reset := classifyOpenAIOAuth429(e.ResponseHeaders, e.ResponseBody); isOpenAIOAuthAccount(a) && !a.IsShadow() && disposition != openAIOAuth429Transient {
			model = ""
			if reset != nil && reset.After(now) {
				quotaReset = *reset
			}
		}
	}
	if retry, ok := parseUpstreamRetryAfterDelay(e.ResponseHeaders, e.ResponseBody); ok && retry > 0 {
		delay = retry
	}
	switch openAIRouteErrorCode(e.ResponseBody) {
	case "insufficient_quota", "usage_limit_reached", "insufficient_balance", "billing_hard_limit_reached":
		if !IsGPTImageGenerationModel(model) {
			model = ""
		}
	}
	if quotaReset.After(now.Add(delay)) {
		delay = quotaReset.Sub(now)
	}
	s.openAIRouteHealth.store(openAIRouteKey{id: a.ID, kind: "failure", model: model}, now, now.Add(delay))
}
