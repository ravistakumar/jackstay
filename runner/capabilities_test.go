package runner

import (
	"testing"

	"github.com/ravistakumar/jackstay/workflow"
)

// CapabilitiesOf is the table the engine decides with, so it must say what
// each runner says of itself.
func TestCapabilitiesOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		want Capabilities
		ok   bool
	}{
		{workflow.RunnerFake, Capabilities{PresetSessionID: true, Resume: true, CostUSD: true}, true},
		{workflow.RunnerClaude, Capabilities{PresetSessionID: true, Resume: true, NativeSandbox: true, CostUSD: true, BudgetCap: true}, true},
		{workflow.RunnerCodex, Capabilities{Resume: true, NativeSandbox: true}, true},
		{"cursor", Capabilities{}, false},
	} {
		got, ok := CapabilitiesOf(tc.name)
		if got != tc.want || ok != tc.ok {
			t.Errorf("CapabilitiesOf(%q) = %+v, %v; want %+v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	for _, r := range []Runner{NewFake("/bin/jackstay", nil), NewClaude("/bin/jackstay"), NewCodex("/bin/jackstay")} {
		if want, _ := CapabilitiesOf(r.Name()); r.Capabilities() != want {
			t.Errorf("%s: Capabilities() = %+v, the table says %+v", r.Name(), r.Capabilities(), want)
		}
	}
}
