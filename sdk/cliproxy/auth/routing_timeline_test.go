package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func resetTimelineState(t *testing.T) {
	t.Helper()
	SetRoutingTimeline(nil)
	quotaUsage.mu.Lock()
	quotaUsage.data = make(map[string]quotaUsageEntry)
	quotaUsage.mu.Unlock()
	t.Cleanup(func() { SetRoutingTimeline(nil) })
}

func TestTimelineDecision(t *testing.T) {
	resetTimelineState(t)
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	a := &Auth{ID: "a", Provider: "claude"}
	b := &Auth{ID: "b", Provider: "claude"}
	c := &Auth{ID: "c", Provider: "claude"}
	g := &Auth{ID: "g", Provider: "gemini"}

	if currentTimelineDecision(now) != nil {
		t.Fatal("empty timeline must not restrict routing")
	}

	SetRoutingTimeline([]TimelineBlock{
		{Provider: "Claude", Accounts: []string{"a"}, Until: now.Add(time.Hour), MaxUsage: map[string]float64{QuotaWindowFiveHour: 85}},
		{Provider: "claude", Accounts: []string{"b"}, Until: now.Add(2 * time.Hour)},
	})

	d := currentTimelineDecision(now)
	if !d.allows(a) || d.allows(b) || d.allows(c) || !d.allows(g) {
		t.Fatal("first block should own claude traffic and leave other providers alone")
	}

	// Usage limit ends the first block early and protects its account.
	SetQuotaUsage("a", map[string]float64{QuotaWindowFiveHour: 90}, now)
	d = currentTimelineDecision(now)
	if d.allows(a) || !d.allows(b) || d.allows(c) {
		t.Fatal("exhausted block should hand over to the next block")
	}

	// After the first deadline, the protection lifts with the block.
	d = currentTimelineDecision(now.Add(90 * time.Minute))
	if d.allows(a) || !d.allows(b) {
		t.Fatal("second block should be active")
	}

	// After the last block, routing is normal again.
	if currentTimelineDecision(now.Add(3*time.Hour)) != nil {
		t.Fatal("expired timeline must not restrict routing")
	}
}

func TestObserveQuotaUsageHeaders(t *testing.T) {
	resetTimelineState(t)
	now := time.Now()
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
	observeQuotaUsageHeaders("a", "claude", h, now)
	if got, _ := QuotaUsage("a", QuotaWindowFiveHour); got < 41.9 || got > 42.1 {
		t.Fatalf("claude 5h usage = %v", got)
	}

	h = http.Header{}
	h.Set("X-Codex-Secondary-Used-Percent", "77")
	h.Set("X-Codex-Secondary-Window-Minutes", "10080")
	observeQuotaUsageHeaders("x", "codex", h, now)
	if got, _ := QuotaUsage("x", QuotaWindowWeekly); got != 77 {
		t.Fatalf("codex weekly usage = %v", got)
	}

	// Older observations never overwrite newer ones.
	SetQuotaUsage("x", map[string]float64{QuotaWindowWeekly: 10}, now.Add(-time.Minute))
	if got, _ := QuotaUsage("x", QuotaWindowWeekly); got != 77 {
		t.Fatalf("stale sample overwrote usage: %v", got)
	}
}

func TestWeeklyTimelineWindow(t *testing.T) {
	window, err := NewWeeklyTimelineWindow([]int{int(time.Sunday)}, "22:00", "02:00", "Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at   string
		want bool
	}{
		{"2026-11-22T16:29:59Z", false},
		{"2026-11-22T16:30:00Z", true},
		{"2026-11-22T20:29:59Z", true},
		{"2026-11-22T20:30:00Z", false},
		{"2026-11-29T16:30:00Z", true},
	} {
		at, err := time.Parse(time.RFC3339, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		if got := window.contains(at); got != tc.want {
			t.Errorf("contains(%s) = %v, want %v", tc.at, got, tc.want)
		}
	}
}

func TestWeeklyTimelinePrecedence(t *testing.T) {
	resetTimelineState(t)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	weekly, err := NewWeeklyTimelineWindow([]int{int(time.Monday)}, "09:00", "17:00", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	SetRoutingTimeline([]TimelineBlock{
		{Provider: "gemini", Accounts: []string{"weekly"}, Weekly: weekly, MaxUsage: map[string]float64{QuotaWindowWeekly: 90}},
		{Provider: "gemini", Accounts: []string{"once"}, Until: now.Add(time.Hour), MaxUsage: map[string]float64{QuotaWindowWeekly: 90}},
		{Provider: "gemini", Accounts: []string{"backup"}, Weekly: weekly},
	})
	assertActive := func(at time.Time, want string) {
		t.Helper()
		active, _ := ActiveTimelineAccounts(at)
		if ids := active["gemini"]; len(ids) != 1 || ids[0] != want {
			t.Fatalf("active at %v = %v, want %q", at, ids, want)
		}
	}
	assertActive(now, "once")
	SetQuotaUsage("once", map[string]float64{QuotaWindowWeekly: 95}, now)
	assertActive(now, "weekly")
	assertActive(now.Add(time.Hour), "weekly")
	SetQuotaUsage("weekly", map[string]float64{QuotaWindowWeekly: 95}, now)
	assertActive(now.Add(time.Hour), "backup")
	if decision := currentTimelineDecision(now.Add(5 * time.Hour)); decision != nil {
		t.Fatalf("expected normal routing outside the window, got %+v", decision)
	}
}

func TestTimelineBlockStrategyAtRequestEntryPoints(t *testing.T) {
	resetTimelineState(t)
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.executors["gemini"] = schedulerTestExecutor{}
	manager.auths["a"] = &Auth{ID: "a", Provider: "gemini"}
	manager.auths["b"] = &Auth{ID: "b", Provider: "gemini"}
	manager.auths["c"] = &Auth{ID: "c", Provider: "gemini"}

	ctx := context.Background()
	opts := cliproxyexecutor.Options{}
	block := TimelineBlock{
		Provider: "gemini", Accounts: []string{"b", "a"}, Until: time.Now().Add(time.Hour), Strategy: " Fill-First ",
	}
	SetRoutingTimeline([]TimelineBlock{block})
	wantID := func(got *Auth, err error, want string) {
		t.Helper()
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("picked %v, error %v, want %q", got, err, want)
		}
	}
	got, _, err := manager.pickNext(ctx, "gemini", "", opts, nil)
	wantID(got, err, "b")
	got, _, _, err = manager.pickNextMixed(ctx, []string{"gemini"}, "", opts, map[string]struct{}{"b": {}})
	wantID(got, err, "a")

	block.Strategy = "round-robin"
	SetRoutingTimeline([]TimelineBlock{block})
	got, _, _, err = manager.pickNextMixed(ctx, []string{"gemini"}, "", opts, nil)
	wantID(got, err, "a")
	got, _, err = manager.pickNext(ctx, "gemini", "", opts, nil)
	wantID(got, err, "b")
}

func TestTimelineRoundRobinPreservesSessionBinding(t *testing.T) {
	resetTimelineState(t)
	selector := NewSessionAffinitySelector(&FillFirstSelector{})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.executors["gemini"] = schedulerTestExecutor{}
	manager.auths["a"] = &Auth{ID: "a", Provider: "gemini"}
	manager.auths["b"] = &Auth{ID: "b", Provider: "gemini"}
	SetRoutingTimeline([]TimelineBlock{{
		Provider: "gemini", Accounts: []string{"b", "a"},
		Until: time.Now().Add(time.Hour), Strategy: "round-robin",
	}})

	for _, tc := range []struct{ session, want string }{{"one", "a"}, {"two", "b"}, {"one", "a"}} {
		opts := cliproxyexecutor.Options{Headers: http.Header{"Session-Id": {tc.session}}}
		picked, _, err := manager.pickNext(context.Background(), "gemini", "", opts, nil)
		if err != nil || picked == nil || picked.ID != tc.want {
			t.Fatalf("session %s picked %v, error %v, want %q", tc.session, picked, err, tc.want)
		}
	}
}

func TestWeeklyTimelineWindowFullDayCrossesWeek(t *testing.T) {
	window, err := NewWeeklyTimelineWindow([]int{int(time.Saturday)}, "14:00", "14:00", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
	if window.contains(start.Add(-time.Minute)) || !window.contains(start) ||
		!window.contains(start.Add(23*time.Hour)) || window.contains(start.Add(24*time.Hour)) {
		t.Fatal("a full-day Saturday window must end on Sunday at its start time")
	}
}

func TestTimelineBlockStrategyPreservesMixedProviderRouting(t *testing.T) {
	resetTimelineState(t)
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.executors["gemini"] = schedulerTestExecutor{}
	manager.executors["claude"] = schedulerTestExecutor{}
	manager.auths["a"] = &Auth{ID: "a", Provider: "gemini"}
	manager.auths["b"] = &Auth{ID: "b", Provider: "gemini"}
	manager.auths["c"] = &Auth{ID: "c", Provider: "claude"}
	SetRoutingTimeline([]TimelineBlock{{
		Provider: "gemini", Accounts: []string{"b", "a"},
		Until: time.Now().Add(time.Hour), Strategy: "fill-first",
	}})

	ctx := context.Background()
	providers := []string{"gemini", "claude"}
	opts := cliproxyexecutor.Options{}
	counts := make(map[string]int)
	for range 6 {
		_, _, provider, err := manager.pickNextMixed(ctx, providers, "", opts, nil)
		if err != nil {
			t.Fatal(err)
		}
		counts[provider]++
	}
	if counts["gemini"] != 4 || counts["claude"] != 2 {
		t.Fatalf("mixed route selected %v, want 4 gemini and 2 claude picks", counts)
	}
	picked, _, _, err := manager.pickNextMixed(ctx, providers, "", opts, map[string]struct{}{"c": {}})
	if err != nil || picked == nil || picked.ID != "b" {
		t.Fatalf("single ready provider picked %v, error %v, want b", picked, err)
	}
}
