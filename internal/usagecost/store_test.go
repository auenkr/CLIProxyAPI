package usagecost

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func record(provider, model string, at time.Time) coreusage.Record {
	return coreusage.Record{
		Provider: provider, Model: model, RequestedAt: at,
		Detail: coreusage.Detail{TokenBreakdown: coreusage.TokenBreakdown{
			SchemaVersion: coreusage.TokenAccountingSchemaVersion,
			TotalTokens:   4_000_000,
			Input:         coreusage.TokenInputBreakdown{TotalTokens: 3_000_000, UncachedTokens: 1_000_000, CacheReadTokens: 2_000_000},
			Output:        coreusage.TokenOutputBreakdown{TotalTokens: 1_000_000, NonReasoningTokens: 600_000, ReasoningTokens: 400_000},
		}},
	}
}

func TestQueryPricesByModel(t *testing.T) {
	s := New("", NewPricer(map[string]Price{"custom-x": {Input: 2, Output: 4}}))
	now := time.Now()
	s.HandleUsage(context.Background(), record("claude", "claude-sonnet-5-5", now))
	s.HandleUsage(context.Background(), record("codex", "custom-x-1", now))
	s.HandleUsage(context.Background(), record("other", "mystery", now))

	r := s.Query(now.Add(-time.Hour), nil)
	if len(r.Models) != 3 || len(r.Hourly) != 1 {
		t.Fatalf("models=%d hourly=%d", len(r.Models), len(r.Hourly))
	}
	// sonnet 5.5: 1*2 + 2*0.1 + 1*10 = 12.2
	if got := r.Models[0].Costs.Total; math.Abs(got-12.2) > 1e-9 || r.Models[0].Model != "claude-sonnet-5-5" {
		t.Fatalf("sonnet cost = %v (%s)", got, r.Models[0].Model)
	}
	// custom: 1*2 + 1*4 = 6
	if got := r.Models[1].Costs.Total; math.Abs(got-6) > 1e-9 {
		t.Fatalf("custom cost = %v", got)
	}
	if r.Unpriced != 4_000_000 || r.Models[2].Priced {
		t.Fatalf("unpriced=%d priced=%v", r.Unpriced, r.Models[2].Priced)
	}
}

func TestPersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-cost.state")
	s := New(path, NewPricer(nil))
	now := time.Now()
	s.HandleUsage(context.Background(), record("claude", "claude-haiku-5", now))
	s.flush()
	r := New(path, NewPricer(nil)).Query(now.Add(-time.Hour), nil)
	if r.Requests != 1 || r.Tokens.Total() != 4_000_000 {
		t.Fatalf("restored %+v", r.Tokens)
	}
}

func TestQueryGroupsByAPIKeyName(t *testing.T) {
	s := New("", NewPricer(nil))
	now := time.Now()
	named := record("claude", "claude-haiku-5", now)
	named.APIKey = "sk-team"
	s.HandleUsage(context.Background(), named)
	s.HandleUsage(context.Background(), named)
	anon := record("claude", "claude-haiku-5", now)
	anon.APIKey = "sk-other"
	s.HandleUsage(context.Background(), anon)

	r := s.Query(now.Add(-time.Hour), map[string]string{KeyFingerprint("sk-team"): "Team"})
	if len(r.APIKeys) != 2 || r.APIKeys[0].Name != "Team" || r.APIKeys[0].Requests != 2 {
		t.Fatalf("api keys = %+v", r.APIKeys)
	}
	if r.APIKeys[1].Name != "" || r.APIKeys[1].Fingerprint != KeyFingerprint("sk-other")[:8] {
		t.Fatalf("unnamed row = %+v", r.APIKeys[1])
	}
}

func TestFilteredHourlyUsage(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 35, 0, 0, time.UTC)
	s := New("", NewPricer(nil))
	s.now = func() time.Time { return now }
	for _, pair := range [][2]string{{"claude", "team"}, {"codex", "team"}, {"claude", ""}} {
		r := record(pair[0], "claude-sonnet-5-5", now)
		r.APIKey = pair[1]
		s.HandleUsage(context.Background(), r)
	}
	fp := KeyFingerprint("team")
	report := s.QueryFiltered(now.Add(-time.Hour), map[string]string{fp: "Team"}, "claude", fp[:8])
	if report.Requests != 1 || len(report.Models) != 1 || len(report.Providers) != 1 || len(report.APIKeys) != 1 || len(report.Hourly) != 1 || report.Hourly[0].TokensByProvider["claude"] != report.Tokens.Total() || report.Tokens.Total() != 4_000_000 || report.Hourly[0].Total != report.Costs.Total || report.CacheSavings <= 0 {
		t.Fatalf("incorrect filtered report: %+v", report)
	}
	if len(report.ProviderOptions) != 2 || len(report.KeyOptions) != 2 || report.KeyOptions[fp[:8]] != "Team" {
		t.Fatalf("missing filter options: %+v", report)
	}
	if empty := s.QueryFiltered(now.Add(-time.Hour), nil, "codex", "none"); empty.Requests != 0 || len(empty.Hourly) != 0 || len(empty.ProviderOptions) != 2 {
		t.Fatalf("incorrect empty report: %+v", empty)
	}
}
