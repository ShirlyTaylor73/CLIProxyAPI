package helps

import (
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// payloadRuleNow is the clock used to expire payload rules.
var payloadRuleNow = time.Now

// activePayloadRules drops the model entries that cannot apply to this attempt:
// those of expired rules and those limited to plans the selected account does
// not have. Rules keep their positions so diagnostics still name the configured
// index. The configuration itself is never modified.
func activePayloadRules(rules config.PayloadConfig, auth *cliproxyauth.Auth) config.PayloadConfig {
	now := payloadRuleNow()
	plan := ""
	if auth != nil {
		plan = strings.TrimSpace(auth.Attributes["plan_type"])
	}
	models := func(entries []config.PayloadModelRule, expiresAt string) []config.PayloadModelRule {
		return activePayloadModels(entries, expiresAt, plan, now)
	}
	for _, group := range []*[]config.PayloadRule{&rules.Default, &rules.DefaultRaw, &rules.Override, &rules.OverrideRaw} {
		*group = scopePayloadRules(*group, func(rule *config.PayloadRule) (*[]config.PayloadModelRule, string) {
			return &rule.Models, rule.ExpiresAt
		}, models)
	}
	rules.Replace = scopePayloadRules(rules.Replace, func(rule *config.PayloadReplaceRule) (*[]config.PayloadModelRule, string) {
		return &rule.Models, rule.ExpiresAt
	}, models)
	rules.Filter = scopePayloadRules(rules.Filter, func(rule *config.PayloadFilterRule) (*[]config.PayloadModelRule, string) {
		return &rule.Models, rule.ExpiresAt
	}, models)
	return rules
}

// scopePayloadRules copies the group only when a rule loses model entries.
func scopePayloadRules[T any](group []T, fields func(*T) (*[]config.PayloadModelRule, string), active func([]config.PayloadModelRule, string) []config.PayloadModelRule) []T {
	copied := false
	for i := range group {
		models, expiresAt := fields(&group[i])
		kept := active(*models, expiresAt)
		if len(kept) == len(*models) {
			continue
		}
		if !copied {
			group = slices.Clone(group)
			copied = true
		}
		models, _ = fields(&group[i])
		*models = kept
	}
	return group
}

func activePayloadModels(entries []config.PayloadModelRule, expiresAt, plan string, now time.Time) []config.PayloadModelRule {
	if expiresAt != "" {
		deadline, errParse := config.ParsePayloadRuleExpiry(expiresAt)
		// A malformed expiry must not turn a temporary rule into a permanent one.
		if errParse != nil || !now.Before(deadline) {
			return nil
		}
	}
	excluded := func(entry config.PayloadModelRule) bool {
		return len(entry.PlanTypes) != 0 && (plan == "" || !slices.ContainsFunc(entry.PlanTypes, func(allowed string) bool {
			return strings.EqualFold(strings.TrimSpace(allowed), plan)
		}))
	}
	if !slices.ContainsFunc(entries, excluded) {
		return entries
	}
	return slices.DeleteFunc(slices.Clone(entries), excluded)
}
