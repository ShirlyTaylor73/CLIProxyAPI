package helps

import (
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestCodexTurnStateTable(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	table := newCodexTurnStateTable(func() time.Time { return now })
	table.record("key", "auth-a", " state ", time.Minute)
	if !table.owned("key", "auth-a", "state") {
		t.Fatal("the issuing account does not own its state")
	}
	for name, owned := range map[string]bool{
		"other account": table.owned("key", "auth-b", "state"),
		"other API key": table.owned("other", "auth-a", "state"),
		"unknown state": table.owned("key", "auth-a", "unknown"),
		"empty state":   table.owned("key", "auth-a", ""),
		"empty account": table.owned("key", "", "state"),
	} {
		if owned {
			t.Errorf("%s: state is owned", name)
		}
	}
	now = now.Add(30 * time.Second)
	table.record("key", "auth-b", "state", time.Minute)
	if table.owned("key", "auth-a", "state") || !table.owned("key", "auth-b", "state") {
		t.Error("reissuing a state did not move it to the new account")
	}
	now = now.Add(time.Minute)
	if table.owned("key", "auth-b", "state") {
		t.Error("expired state is owned")
	}
	if len(table.entries) != 0 || table.order.Len() != 0 {
		t.Error("expired state was kept")
	}
}

func TestCodexTurnStateTableIsBounded(t *testing.T) {
	t.Parallel()
	table := newCodexTurnStateTable(time.Now)
	table.record("key", "auth", "first", time.Hour)
	table.record("key", "auth", "second", time.Hour)
	table.record("key", "auth", "first", time.Hour)
	for index := range codexTurnStateMaxEntries - 1 {
		table.record("key", "auth", fmt.Sprintf("state-%d", index), time.Hour)
	}
	if len(table.entries) != codexTurnStateMaxEntries || table.order.Len() != codexTurnStateMaxEntries {
		t.Fatalf("table holds %d entries, want %d", len(table.entries), codexTurnStateMaxEntries)
	}
	if table.owned("key", "auth", "second") || !table.owned("key", "auth", "first") {
		t.Error("the table did not evict the oldest state")
	}
}

func TestCodexTurnStateTTL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]time.Duration{"": time.Hour, "bad": time.Hour, "-1s": time.Hour, "30m": 30 * time.Minute} {
		if got := codexTurnStateTTL(&config.Config{Routing: config.RoutingConfig{SessionAffinityTTL: raw}}); got != want {
			t.Errorf("ttl(%q) = %v, want %v", raw, got, want)
		}
	}
	if got := codexTurnStateTTL(nil); got != time.Hour {
		t.Errorf("ttl(nil) = %v", got)
	}
}
