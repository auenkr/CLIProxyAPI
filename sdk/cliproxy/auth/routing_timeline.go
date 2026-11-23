package auth

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// TimelineBlock pins a provider's routing to a set of credentials during a
// one-off plan or a weekly window, subject to each credential's usage limits.
type TimelineBlock struct {
	Provider string
	Accounts []string
	Until    time.Time
	Weekly   *WeeklyTimelineWindow
	Strategy string
	// MaxUsage maps a quota window (QuotaWindowFiveHour, QuotaWindowWeekly) to the
	// used percentage at which a credential leaves the block. Missing or zero means no limit.
	MaxUsage map[string]float64
}

// WeeklyTimelineWindow represents a recurring wall-clock interval. An end at or
// before the start carries into the next day, with equal times spanning a full day.
type WeeklyTimelineWindow struct {
	days       [7]bool
	start, end int
	location   *time.Location
}

// NewWeeklyTimelineWindow parses weekdays, local times, and an IANA time zone.
func NewWeeklyTimelineWindow(days []int, start, end, zone string) (*WeeklyTimelineWindow, error) {
	if len(days) == 0 || zone == "" || zone == "Local" {
		return nil, fmt.Errorf("weekly routing requires days and a named time zone")
	}
	loc, errLocation := time.LoadLocation(zone)
	if errLocation != nil {
		return nil, errLocation
	}
	startTime, errStart := time.Parse("15:04", start)
	endTime, errEnd := time.Parse("15:04", end)
	if errStart != nil || errEnd != nil {
		return nil, fmt.Errorf("weekly routing times must use HH:MM")
	}
	window := &WeeklyTimelineWindow{
		start:    startTime.Hour()*60 + startTime.Minute(),
		end:      endTime.Hour()*60 + endTime.Minute(),
		location: loc,
	}
	for _, day := range days {
		if day < 0 || day >= len(window.days) {
			return nil, fmt.Errorf("invalid weekly routing day %d", day)
		}
		window.days[day] = true
	}
	return window, nil
}

func (w *WeeklyTimelineWindow) contains(now time.Time) bool {
	local := now.In(w.location)
	day := local.Weekday()
	minute := local.Hour()*60 + local.Minute()
	if w.start < w.end {
		return w.days[day] && minute >= w.start && minute < w.end
	}
	return (w.days[day] && minute >= w.start) || (w.days[(day+6)%7] && minute < w.end)
}

type timelinePlan struct {
	blocks   []TimelineBlock
	rotation RoundRobinSelector
}

var routingTimeline atomic.Pointer[timelinePlan]

// SetRoutingTimeline replaces the active routing timeline. Blocks keep their order.
func SetRoutingTimeline(blocks []TimelineBlock) {
	if len(blocks) == 0 {
		routingTimeline.Store(nil)
		return
	}
	copied := make([]TimelineBlock, len(blocks))
	for i, block := range blocks {
		block.Provider = strings.ToLower(strings.TrimSpace(block.Provider))
		block.Strategy = strings.ToLower(strings.TrimSpace(block.Strategy))
		block.Accounts = append([]string(nil), block.Accounts...)
		limits := make(map[string]float64, len(block.MaxUsage))
		for window, limit := range block.MaxUsage {
			if limit > 0 {
				limits[window] = limit
			}
		}
		block.MaxUsage = limits
		copied[i] = block
	}
	routingTimeline.Store(&timelinePlan{blocks: copied})
}

type quotaUsageEntry struct {
	used map[string]float64
	at   map[string]time.Time
}

var quotaUsage = struct {
	mu   sync.RWMutex
	data map[string]quotaUsageEntry
}{data: make(map[string]quotaUsageEntry)}

// SetQuotaUsage records used percentages (0-100) per quota window for an auth.
// Each window keeps whichever observation is newest.
func SetQuotaUsage(authID string, used map[string]float64, at time.Time) {
	if authID == "" || len(used) == 0 {
		return
	}
	quotaUsage.mu.Lock()
	defer quotaUsage.mu.Unlock()
	entry, ok := quotaUsage.data[authID]
	if !ok {
		entry = quotaUsageEntry{used: make(map[string]float64), at: make(map[string]time.Time)}
	}
	for window, value := range used {
		if prev, seen := entry.at[window]; seen && prev.After(at) {
			continue
		}
		entry.used[window] = value
		entry.at[window] = at
	}
	quotaUsage.data[authID] = entry
}

// QuotaUsage returns the latest known used percentage for an auth's quota window.
func QuotaUsage(authID, window string) (float64, bool) {
	quotaUsage.mu.RLock()
	defer quotaUsage.mu.RUnlock()
	value, ok := quotaUsage.data[authID].used[window]
	return value, ok
}

// QuotaResets returns a copy of the known reset instants per quota window for an auth.
func QuotaResets(authID string) map[string]time.Time {
	quotaResets.mu.RLock()
	defer quotaResets.mu.RUnlock()
	copied := make(map[string]time.Time, len(quotaResets.data[authID]))
	for window, at := range quotaResets.data[authID] {
		copied[window] = at
	}
	return copied
}

// ActiveTimelineAccounts reports, per provider, the credential IDs the timeline currently
// routes to, and the credentials held back because they reached their usage limit.
func ActiveTimelineAccounts(now time.Time) (active map[string][]string, protected []string) {
	active = make(map[string][]string)
	decision := currentTimelineDecision(now)
	if decision == nil {
		return active, nil
	}
	for provider, ids := range decision.active {
		for id := range ids {
			active[provider] = append(active[provider], id)
		}
	}
	for id := range decision.protected {
		protected = append(protected, id)
	}
	return active, protected
}

// observeQuotaUsageHeaders feeds live utilization from upstream response headers.
func observeQuotaUsageHeaders(authID, provider string, headers http.Header, at time.Time) {
	if len(headers) == 0 {
		return
	}
	used := make(map[string]float64)
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		// Anthropic reports utilization as a 0-1 fraction.
		for header, window := range map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": QuotaWindowFiveHour,
			"Anthropic-Ratelimit-Unified-7d-Utilization": QuotaWindowWeekly,
		} {
			if value, ok := parseUsageNumber(headers.Get(header)); ok {
				used[window] = value * 100
			}
		}
	case "codex":
		for _, prefix := range []string{"X-Codex-Primary-", "X-Codex-Secondary-"} {
			value, okValue := parseUsageNumber(headers.Get(prefix + "Used-Percent"))
			minutes, okMinutes := parseUsageNumber(headers.Get(prefix + "Window-Minutes"))
			if !okValue || !okMinutes {
				continue
			}
			switch int(minutes) {
			case 300:
				used[QuotaWindowFiveHour] = value
			case 10080:
				used[QuotaWindowWeekly] = value
			}
		}
	}
	SetQuotaUsage(authID, used, at)
}

func parseUsageNumber(raw string) (float64, bool) {
	value, errParse := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return value, errParse == nil && value >= 0
}

// timelineDecision is the timeline evaluated once per request.
type timelineDecision struct {
	// active maps a provider to the credential IDs its current block allows.
	active   map[string]map[string]struct{}
	modes    map[string]TimelineBlock
	rotation *RoundRobinSelector
	// protected holds credentials that reached their block's usage limit and must stay idle
	// until that block ends, so normal routing cannot drain the reserved balance.
	protected map[string]struct{}
}

func (b TimelineBlock) overLimit(authID string) bool {
	for window, limit := range b.MaxUsage {
		if used, ok := QuotaUsage(authID, window); ok && used >= limit {
			return true
		}
	}
	return false
}

func currentTimelineDecision(now time.Time) *timelineDecision {
	plan := routingTimeline.Load()
	if plan == nil {
		return nil
	}
	decision := &timelineDecision{
		active:    make(map[string]map[string]struct{}),
		protected: make(map[string]struct{}),
		modes:     make(map[string]TimelineBlock),
		rotation:  &plan.rotation,
	}
	// One-off blocks keep their existing ordered handoff and quota protection.
	for _, block := range plan.blocks {
		if block.Weekly == nil && block.Provider != "" && block.Until.After(now) {
			decision.protect(block)
		}
	}
	for _, block := range plan.blocks {
		if block.Weekly == nil && block.Provider != "" && block.Until.After(now) {
			decision.claim(block)
		}
	}
	// An earlier applicable block owns the provider. A later weekly block can
	// take over if all accounts in the earlier block are held.
	for _, block := range plan.blocks {
		if block.Weekly == nil || block.Provider == "" || decision.active[block.Provider] != nil {
			continue
		}
		if block.Weekly.location != nil && block.Weekly.contains(now) {
			decision.protect(block)
			decision.claim(block)
		}
	}
	if len(decision.active) == 0 && len(decision.protected) == 0 {
		return nil
	}
	return decision
}

func (d *timelineDecision) protect(block TimelineBlock) {
	for _, id := range block.Accounts {
		if block.overLimit(id) {
			d.protected[id] = struct{}{}
		}
	}
}

func (d *timelineDecision) claim(block TimelineBlock) {
	if d.active[block.Provider] != nil {
		return
	}
	usable := make(map[string]struct{}, len(block.Accounts))
	for _, id := range block.Accounts {
		if _, held := d.protected[id]; !held {
			usable[id] = struct{}{}
		}
	}
	if len(usable) > 0 {
		d.active[block.Provider] = usable
		switch block.Strategy {
		case "round-robin", "fill-first":
			d.modes[canonicalSchedulingProvider(block.Provider)] = block
		}
	}
}

func (d *timelineDecision) hasMode(providers []string) bool {
	if d != nil {
		for _, provider := range providers {
			if _, ok := d.modes[canonicalSchedulingProvider(provider)]; ok {
				return true
			}
		}
	}
	return false
}

type timelineFallbackKey struct{}

func pickWithTimeline(ctx context.Context, selector Selector, decision *timelineDecision, providers []string, provider, model string, opts cliproxyexecutor.Options, candidates []*Auth) (*Auth, error) {
	if decision.hasMode(providers) {
		if _, sticky := selector.(*SessionAffinitySelector); sticky {
			ctx = context.WithValue(ctx, timelineFallbackKey{}, decision)
		} else if picked := decision.pick(ctx, model, candidates); picked != nil {
			return picked, nil
		}
	}
	return selector.Pick(ctx, provider, selectionArgForSelector(selector, model), opts, candidates)
}

// pick applies the block's strategy within a single provider. When several
// providers share the highest tier, the proxy selector owns their distribution.
func (d *timelineDecision) pick(ctx context.Context, model string, candidates []*Auth) *Auth {
	candidates = highestPriorityAuths(candidates)
	if len(candidates) == 0 || len(d.modes) == 0 {
		return nil
	}
	provider := canonicalSchedulingProvider(executorKeyFromAuth(candidates[0]))
	block, scheduled := d.modes[provider]
	if !scheduled {
		return nil
	}
	for _, candidate := range candidates {
		if canonicalSchedulingProvider(executorKeyFromAuth(candidate)) != provider {
			return nil
		}
	}
	transportProvider := provider
	if providerPrefersWebsocketTransport(provider) {
		transportProvider = "codex"
	}
	candidates = preferCodexWebsocketAuths(ctx, transportProvider, candidates)
	if block.Strategy == "round-robin" {
		selectorCtx := selectorContextForAvailableAuths(ctx, d.rotation, model)
		picked, _ := d.rotation.Pick(selectorCtx, provider, model, cliproxyexecutor.Options{}, candidates)
		return picked
	}
	for _, id := range block.Accounts {
		for _, candidate := range candidates {
			if candidate.ID == id {
				return candidate
			}
		}
	}
	return nil
}

func (d *timelineDecision) allows(auth *Auth) bool {
	if d == nil || auth == nil {
		return true
	}
	if _, protected := d.protected[auth.ID]; protected {
		return false
	}
	allowed, ok := d.active[strings.ToLower(strings.TrimSpace(auth.Provider))]
	if !ok {
		return true
	}
	_, member := allowed[auth.ID]
	return member
}
