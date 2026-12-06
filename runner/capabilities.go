package runner

import "github.com/ravistakumar/jackstay/workflow"

// capabilities is what each runner can do, by name. The engine decides
// from the journal alone, with no runner at hand, so it reads this table
// (CapabilitiesOf); each Runner's Capabilities returns its own row, and a
// test keeps the two equal.
var capabilities = map[string]Capabilities{
	workflow.RunnerFake: {PresetSessionID: true, Resume: true},
	workflow.RunnerClaude: {PresetSessionID: true, Resume: true, NativeSandbox: true,
		CostUSD: true, BudgetCap: true},
	// The Codex adapter is not built yet (M2 task 6); its row is what the
	// spike found: a thread is resumable but its ID is only known once the
	// agent reports it, and it sandboxes its own shell.
	workflow.RunnerCodex: {Resume: true, NativeSandbox: true},
}

// CapabilitiesOf returns what the runner named name can do, and whether
// the name is known.
func CapabilitiesOf(name string) (Capabilities, bool) {
	c, ok := capabilities[name]
	return c, ok
}
