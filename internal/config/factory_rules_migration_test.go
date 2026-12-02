package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"account-pool-balancer/internal/rules"
)

// Only an unmodified list an older release shipped is upgraded to the
// current defaults; any administrator edit survives as it is.
func TestFactoryErrorRulesUpgradeOnlyShippedLists(t *testing.T) {
	for i, shipped := range shippedFactoryErrorLists() {
		// Round-trip through JSON, as a stored config is read.
		raw, _ := json.Marshal(shipped)
		var stored []rules.ErrorRule
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		c := Default()
		c.FactoryErrorRules = stored
		if err := c.normalizeFactory(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c.FactoryErrorRules, rules.DefaultFactoryErrorRules()) {
			t.Fatalf("shipped list %d not upgraded: %+v", i, c.FactoryErrorRules)
		}
		if r := rules.MatchError(c.FactoryErrorRules, 403, `{"code":"no_active_subscription","message":"x"}`, nil); r == nil || r.ID != "factory-no-subscription" {
			t.Fatalf("no_active_subscription not matched: %+v", r)
		}
		if r := rules.MatchError(c.FactoryErrorRules, 400, `{"error":{"code":"reasoning_effort_policy_rejected"}}`, nil); r == nil || r.ID != "factory-reasoning-effort-policy" {
			t.Fatalf("reasoning_effort_policy_rejected not matched: %+v", r)
		}
		if r := rules.MatchError(c.FactoryErrorRules, 403, `{"code":"content_policy_rejected"}`, nil); r == nil || r.ID != "factory-policy" {
			t.Fatalf("policy rule displaced: %+v", r)
		}
	}
	for name, edit := range map[string]func([]rules.ErrorRule) []rules.ErrorRule{
		"note":     func(rs []rules.ErrorRule) []rules.ErrorRule { rs[0].Note = "operator"; return rs },
		"disabled": func(rs []rules.ErrorRule) []rules.ErrorRule { rs[1].Disabled = true; return rs },
		"removed":  func(rs []rules.ErrorRule) []rules.ErrorRule { return rs[1:] },
		"empty":    func([]rules.ErrorRule) []rules.ErrorRule { return []rules.ErrorRule{} },
	} {
		c := Default()
		shipped := shippedFactoryErrorLists()
		c.FactoryErrorRules = edit(shipped[len(shipped)-1])
		before := slices.Clone(c.FactoryErrorRules)
		if err := c.normalizeFactory(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(c.FactoryErrorRules, before) {
			t.Fatalf("%s: administrator list replaced", name)
		}
	}
}
