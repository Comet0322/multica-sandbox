package manager_test

import (
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

func TestOverridesFileFormat(t *testing.T) {
	t.Parallel()
	raw := strings.Join([]string{
		`zero: {hold_timeout: 0}`,
		`old: {rule: person-issue, placement: task, max_lifetime: 1h, quota: 1}`,
		`json: {"quota": 2, "hold_timeout": "90s"}`,
		`empty:`,
		`unitless: {hold_timeout: 5}`,
		`shared: {guarantee: 2, weight: 3}`,
		`weightless: {weight: 0}`,
		`lender: {guarantee: 2, lending_limit: 1}`,
		`overlent: {guarantee: 1, lending_limit: 2}`,
		`unguaranteed: {lending_limit: 1}`,
		`negative: {guarantee: 1, lending_limit: -1}`,
	}, "\n")
	got, problems, err := manager.ParseWorkspaceOverrides([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if o := got["zero"]; o.HoldTimeout == nil || *o.HoldTimeout != 0 {
		t.Errorf("a bare 0 should mean zero, as in the environment: %+v", o)
	}
	if o := got["json"]; o.Quota == nil || *o.Quota != 2 || o.HoldTimeout == nil || *o.HoldTimeout != 90*time.Second {
		t.Errorf("JSON entry: %+v", o)
	}
	if o, ok := got["old"]; !ok || o.Quota == nil || *o.Quota != 1 || strings.Join(o.Ignored, ",") != "rule,placement,max_lifetime" {
		t.Errorf("removed settings are read and named, the others applied: %+v %v", o, ok)
	}
	if o, ok := got["empty"]; !ok || o.Quota != nil || o.HoldTimeout != nil || o.Guarantee != nil || o.Weight != nil || o.Ignored != nil {
		t.Errorf("an empty entry overrides nothing: %+v %v", o, ok)
	}
	if o := got["shared"]; o.Guarantee == nil || *o.Guarantee != 2 || o.Weight == nil || *o.Weight != 3 {
		t.Errorf("guarantee and weight: %+v", o)
	}
	if o := got["lender"]; o.LendingLimit == nil || *o.LendingLimit != 1 {
		t.Errorf("lending limit: %+v", o)
	}
	if o := got["empty"]; o.LendingLimit != nil {
		t.Errorf("an empty entry lends nothing: %+v", o)
	}
	for _, slug := range []string{"overlent", "unguaranteed", "negative"} {
		if err := problems[slug]; err == nil || !strings.Contains(err.Error(), "lending_limit") {
			t.Errorf("%s: want a lending_limit problem, got %v", slug, err)
		}
	}
	if err := problems["weightless"]; err == nil || !strings.Contains(err.Error(), "weight") {
		t.Errorf("want a weight problem, got %v", err)
	}
	if err := problems["unitless"]; err == nil || !strings.Contains(err.Error(), "missing unit") || strings.Contains(err.Error(), "\n") {
		t.Errorf("want a one-line missing-unit problem, got %v", err)
	}
}
