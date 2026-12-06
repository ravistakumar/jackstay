package runner

import "github.com/ravistakumar/jackstay/workflow"

// capabilities is what each runner can do, by name. The engine decides
// from the journal alone, with no runner at hand, so it reads this table
// (CapabilitiesOf); each Runner's Capabilities returns its own row, and a
// test keeps the two equal.
var capabilities = map[string]Capabilities{
	// The fake reports whatever cost its script says.
	workflow.RunnerFake: {PresetSessionID: true, Resume: true, CostUSD: true},
	workflow.RunnerClaude: {PresetSessionID: true, Resume: true, NativeSandbox: true,
		CostUSD: true, BudgetCap: true},
	// Codex: a thread is resumable but its ID is only known once the agent
	// reports it; it sandboxes its own shell; it reports tokens but no
	// cost, and cannot cap its own spending.
	workflow.RunnerCodex: {Resume: true, NativeSandbox: true},
}

// CapabilitiesOf returns what the runner named name can do, and whether
// the name is known.
func CapabilitiesOf(name string) (Capabilities, bool) {
	c, ok := capabilities[name]
	return c, ok
}
