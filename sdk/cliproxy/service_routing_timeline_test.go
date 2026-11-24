package cliproxy

import (
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestApplyRoutingTimelinePauseAndResume(t *testing.T) {
	cfg, err := internalconfig.ParseConfigBytes([]byte(`routing:
  strategy: fill-first
  timeline:
    - provider: claude
      accounts: [scheduled-account]
      until: "2030-01-01T03:00:00Z"
`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { applyRoutingTimeline(nil) })
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, paused := range []bool{false, true, false} {
		cfg.Routing.TimelinePaused = paused
		applyRoutingTimeline(cfg)
		active, protected := coreauth.ActiveTimelineAccounts(now)
		if paused {
			if len(active) != 0 || len(protected) != 0 {
				t.Fatalf("paused timeline still affects routing: active=%v protected=%v", active, protected)
			}
		} else if ids := active["claude"]; len(ids) != 1 || ids[0] != "scheduled-account" {
			t.Fatalf("expected original schedule to be active, got %v", active)
		}
		if cfg.Routing.Strategy != "fill-first" || len(cfg.Routing.Timeline) != 1 {
			t.Fatal("pausing or resuming changed the default strategy or saved schedule")
		}
	}
}
