package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const payloadConditionsFixture = `config-version: 8
requests:
  payload:
    default:
      - models:
          - name: "gpt-*"
            protocol: codex
            plan-types: [team, business]
        expires-at: 2027-01-31T00:00:00+08:00
        params:
          service_tier: priority
    filter:
      - models: [{name: "*"}]
        expires-at: "2027-01-31"
        params: [metadata]
`

func TestPayloadRuleConditionsRoundTrip(t *testing.T) {
	hook := logtest.NewGlobal()
	defer log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	cfg, errParse := ParseConfigBytes([]byte(payloadConditionsFixture))
	if errParse != nil {
		t.Fatal(errParse)
	}
	rule := cfg.Payload.Default[0]
	if !reflect.DeepEqual(rule.Models[0].PlanTypes, []string{"team", "business"}) || rule.ExpiresAt != "2027-01-31T00:00:00+08:00" {
		t.Fatalf("lost rule conditions: %#v", rule)
	}
	if len(cfg.Payload.Filter) != 1 || cfg.Payload.Filter[0].ExpiresAt != "2027-01-31" {
		t.Fatalf("a malformed expiry removed the rule: %#v", cfg.Payload.Filter)
	}
	var warned []string
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "expires-at") {
			section, _ := entry.Data["section"].(string)
			warned = append(warned, section)
		}
	}
	if !reflect.DeepEqual(warned, []string{"filter"}) {
		t.Errorf("warned about %v, want only the malformed filter rule", warned)
	}

	clone := cfg.CloneForRuntime()
	clone.Payload.Default[0].Models[0].PlanTypes[0] = "changed"
	if cfg.Payload.Default[0].Models[0].PlanTypes[0] != "team" {
		t.Error("the runtime clone shares plan types")
	}

	file := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(file, []byte(payloadConditionsFixture), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	for _, change := range []func(){
		func() {},
		func() { cfg.Payload.Default[0].ExpiresAt, cfg.Payload.Default[0].Models[0].PlanTypes = "", nil },
	} {
		change()
		if errSave := SaveConfigPreserveComments(file, cfg, true); errSave != nil {
			t.Fatal(errSave)
		}
		reloaded, errLoad := LoadConfig(file)
		if errLoad != nil {
			t.Fatal(errLoad)
		}
		got, want := reloaded.Payload.Default[0], cfg.Payload.Default[0]
		if got.ExpiresAt != want.ExpiresAt || !reflect.DeepEqual(got.Models[0].PlanTypes, want.Models[0].PlanTypes) || !reflect.DeepEqual(got.Params, want.Params) {
			t.Fatalf("save/load changed the rule: %#v, want %#v", got, want)
		}
		if got := reloaded.Payload.Filter[0].ExpiresAt; got != "2027-01-31" {
			t.Fatalf("save/load changed the malformed expiry to %q", got)
		}
	}
}
