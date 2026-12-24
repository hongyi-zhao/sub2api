package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	cache "github.com/patrickmn/go-cache"
	"golang.org/x/sync/singleflight"
)

// Only cache fields used by the dashboard, not identity or response headers.
// A missing percentage is unknown, even if the window has a reset timestamp.
type codexPollWindow struct {
	Used       *float64 `json:"used_percent"`
	Seconds    int64    `json:"limit_window_seconds"`
	ResetAt    int64    `json:"reset_at"`
	ResetAfter int64    `json:"reset_after_seconds"`
}
type codexPollLimits struct {
	Allowed   *bool            `json:"allowed"`
	Reached   *bool            `json:"limit_reached"`
	Primary   *codexPollWindow `json:"primary_window"`
	Secondary *codexPollWindow `json:"secondary_window"`
}
type codexQuotaPoll struct {
	PlanType   string           `json:"plan_type"`
	Limits     *codexPollLimits `json:"rate_limit"`
	Additional []struct {
		Feature string           `json:"metered_feature"`
		Limits  *codexPollLimits `json:"rate_limit"`
	} `json:"additional_rate_limits"`
	Credits *OpenAICredits `json:"credits"`
	Resets  *struct {
		Count *int `json:"available_count"`
	} `json:"rate_limit_reset_credits"`
	failure string
	retry   time.Duration
}

func (p *codexQuotaPoll) recordError(status int, headers http.Header, body []byte) {
	p.retry, _ = parseUpstreamRetryAfterDelay(headers, body)
	switch status {
	case http.StatusUnauthorized:
		p.failure = "quota_unauthorized"
		if quotaTokenRevoked(body) {
			p.failure = "quota_revoked"
		}
	case http.StatusForbidden:
		p.failure = "quota_forbidden"
	case http.StatusTooManyRequests:
		p.failure = "quota_rate_limited"
	default:
		p.failure = errorCodeQuotaRefreshFailed
	}
}

func (p *codexPollLimits) windows(at time.Time) (short, week *UsageProgress) {
	if p == nil {
		return
	}
	for i, w := range []*codexPollWindow{p.Primary, p.Secondary} {
		if w == nil || w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.Seconds < 0 || w.Seconds > 7*86400 {
			continue
		}
		progress := &UsageProgress{Utilization: *w.Used, WindowSeconds: w.Seconds}
		var reset time.Time
		switch {
		case w.ResetAt > 0 && w.ResetAt <= 253402300799:
			reset = time.Unix(w.ResetAt, 0).UTC()
		case w.ResetAfter > 0 && w.ResetAfter <= 7*86400:
			reset = at.Add(time.Duration(w.ResetAfter) * time.Second)
		}
		if !reset.IsZero() {
			progress.ResetsAt = &reset
		}
		if w.Seconds == 7*86400 || (w.Seconds == 0 && i == 1) {
			week = progress
		} else {
			short = progress
		}
	}
	return
}

type codexQuotaObservation struct {
	short, week *UsageProgress
	seen        time.Time
}

type codexPollEntry struct {
	started, retryAt time.Time
	failure          string
	failures         int
	main, spark      codexQuotaObservation
	credits          *OpenAICredits
	resetCount       *int
}

func (entry *codexPollEntry) update(poll *codexQuotaPoll, now time.Time) {
	if poll.failure == "" {
		mainShort, mainWeek := poll.Limits.windows(now)
		var sparkShort, sparkWeek *UsageProgress
		for _, item := range poll.Additional {
			if item.Feature == "codex_bengalfox" {
				sparkShort, sparkWeek = item.Limits.windows(now)
				break
			}
		}
		if mainShort != nil || mainWeek != nil || sparkShort != nil || sparkWeek != nil {
			// Replace the whole window set. Free accounts may lose the short
			// window entirely, or receive a single weekly primary window.
			entry.main = codexQuotaObservation{mainShort, mainWeek, now}
			entry.spark = codexQuotaObservation{sparkShort, sparkWeek, now}
			entry.failure, entry.failures, entry.retryAt = "", 0, time.Time{}
			entry.credits, entry.resetCount = poll.Credits, nil
			if poll.Resets != nil {
				entry.resetCount = poll.Resets.Count
			}
			return
		}
		poll.failure = errorCodeQuotaRefreshFailed
	}
	entry.failure = poll.failure
	entry.failures++
	delay := 15 * time.Second
	switch poll.failure {
	case "quota_forbidden", "quota_unauthorized", "quota_revoked":
		delay = 5 * time.Minute
	case "quota_rate_limited":
		delay = time.Minute
	}
	delay = min(15*time.Minute, delay<<min(6, entry.failures-1))
	if poll.retry > delay {
		delay = poll.retry
	}
	entry.retryAt = now.Add(delay)
}

type codexQuotaPollCache struct {
	once    sync.Once
	entries *cache.Cache
	group   singleflight.Group
	limit   chan struct{}
}

// Cache hits and duplicate requests must still pass the per-account permission
// check. A Spark shadow shares its owner's GET, but uses a different dimension.
func (s *AccountUsageService) getAccountRowUsage(ctx context.Context, account *Account, force bool) (*UsageInfo, error) {
	if account == nil || !account.IsOpenAIOAuth() {
		return s.getUsageForAccount(ctx, account, force)
	}
	if err := scopedAccountAccess(ctx, s.accountRepo, account, "accounts.usage.read", true); err != nil {
		return nil, err
	}
	owner := account
	if account.IsShadow() {
		var err error
		owner, err = resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil || owner == nil || !owner.IsOpenAIOAuth() || owner.IsShadow() {
			return nil, infraerrors.NotFound("OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "quota source unavailable")
		}
	}
	// A stale list or an enabled shadow must not poll an inactive credential
	// owner. Cooldowns and temporary scheduling limits are not an opt-out.
	if codexPollPaused(account) || codexPollPaused(owner) {
		now := time.Now()
		usage := &UsageInfo{Source: "passive"}
		applyExtraToUsage(usage, account.Extra, now)
		for _, window := range []*UsageProgress{usage.FiveHour, usage.SevenDay} {
			if window != nil && window.ResetsAt != nil && !window.ResetsAt.After(now) {
				window.UtilizationUnknown = true
			}
		}
		s.addCodexWindowStats(ctx, account, usage, now)
		return usage, nil
	}
	c := &s.codexPoll
	c.once.Do(func() {
		c.entries = cache.New(24*time.Hour, 10*time.Minute)
		c.limit = make(chan struct{}, 6)
	})
	// Fingerprint a credential generation; never retain a bearer in cache keys.
	key := fmt.Sprintf("%d:%x", owner.ID, sha256.Sum256([]byte(owner.GetChatGPTAccountID()+"\x00"+owner.GetCredential("organization_id")+"\x00"+owner.GetOpenAIAccessToken())))
	render := func(entry codexPollEntry) *UsageInfo {
		now := time.Now()
		usage := entry.usage(account, now, adminaccess.RestrictedFromContext(ctx) == nil)
		s.addCodexWindowStats(ctx, account, usage, now)
		return usage
	}
	// Keep ordinary cache hits outside singleflight. A concurrent "Check now"
	// can share a running upstream read, but must never join a cache-only hit.
	requestedAt := time.Now()
	if prior, ok := c.entries.Get(key); ok {
		entry := prior.(codexPollEntry)
		if requestedAt.Before(entry.retryAt) || (!force && requestedAt.Sub(entry.started) < 12*time.Second) {
			return render(entry), nil
		}
	}
	ch := c.group.DoChan(key, func() (any, error) {
		var entry codexPollEntry
		if prior, ok := c.entries.Get(key); ok {
			entry = prior.(codexPollEntry)
			// A read may have finished while this caller was joining the group.
			if time.Now().Before(entry.retryAt) || !entry.started.Before(requestedAt) {
				return entry, nil
			}
		}
		select {
		case c.limit <- struct{}{}:
			defer func() { <-c.limit }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		entry.started = time.Now()
		var poll codexQuotaPoll
		if s.openAIQuotaService == nil {
			poll.failure = errorCodeQuotaRefreshFailed
		} else {
			// A closing tab should not cancel other waiters. Bound the entire
			// read, including token acquisition, and never trigger auto-reset.
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openaiQuotaUpstreamTimeout)
			defer cancel()
			_, err := s.openAIQuotaService.fetchQuota(WithScopedAdminAccountOperation(readCtx, "accounts.usage.read"), owner.ID, false, &poll)
			if err != nil && poll.failure == "" {
				poll.failure = errorCodeQuotaRefreshFailed
				if infraerrors.Reason(err) == "OPENAI_QUOTA_MISSING_ACCOUNT_ID" {
					poll.failure = "quota_unauthorized"
				}
				slog.Warn("openai_quota_poll_unavailable", "account_id", owner.ID, "reason", infraerrors.Reason(err))
			}
		}
		entry.update(&poll, time.Now().UTC())
		c.entries.SetDefault(key, entry)
		return entry, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-ch:
		if result.Err != nil {
			return nil, result.Err
		}
		return render(result.Val.(codexPollEntry)), nil
	}
}

func codexPollPaused(a *Account) bool {
	return a.Status == "inactive" || a.Status == StatusDisabled || a.IsSyntheticUITest()
}

func (entry *codexPollEntry) usage(account *Account, now time.Time, showCredits bool) *UsageInfo {
	obs := entry.main
	if account.IsShadow() {
		obs = entry.spark
	}
	out := &UsageInfo{Source: "passive", ErrorCode: entry.failure}
	if obs.short != nil || obs.week != nil {
		out.UpdatedAt = &obs.seen
		// Local stats are specific to the caller's account; never attach them to
		// the shared immutable observation.
		clone := func(src *UsageProgress) *UsageProgress {
			if src == nil {
				return nil
			}
			progress := *src
			if progress.ResetsAt != nil {
				progress.RemainingSeconds = max(0, int(progress.ResetsAt.Sub(now).Seconds()))
			}
			return &progress
		}
		out.FiveHour, out.SevenDay = clone(obs.short), clone(obs.week)
		if showCredits {
			out.CodexCredits, out.CodexResetCount = entry.credits, entry.resetCount
		}
		if entry.failure == "" {
			out.Source = "active"
		}
	} else {
		// A persisted header observation is a fallback, never a fresh read.
		applyExtraToUsage(out, account.Extra, now)
		out.ErrorCode = errorCodeQuotaRefreshFailed
		if entry.failure != "" {
			out.ErrorCode = entry.failure
		}
		for _, w := range []*UsageProgress{out.FiveHour, out.SevenDay} {
			if w != nil && w.ResetsAt != nil && !w.ResetsAt.After(now) {
				w.UtilizationUnknown = true
			}
		}
	}
	if out.ErrorCode != "" {
		out.Error = "Could not refresh Codex quota"
		out.NeedsReauth = out.ErrorCode == "quota_revoked"
		out.CodexRetryAfter = max(0, int(math.Ceil(entry.retryAt.Sub(now).Seconds())))
	}
	return out
}
