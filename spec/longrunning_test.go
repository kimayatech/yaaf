package spec

import "testing"

// An agent's defaults are saved with it, so turning the setting on must replace them.
func TestLongRunningDefaults(t *testing.T) {
	a := AgentSpec{}
	a.ApplyDefaults()
	a.Runtime.LongRunning = true
	a.ApplyDefaults()
	if b := a.Policies.Budgets; b.MaxTurnsPerRun != 1000 || b.SandboxTimeoutSec != 8*3600 {
		t.Errorf("%+v", b)
	}
	a.Runtime.LongRunning = false
	a.ApplyDefaults()
	if b := a.Policies.Budgets; b.MaxTurnsPerRun != 15 || b.SandboxTimeoutSec != 120 {
		t.Errorf("turned off again: %+v", b)
	}
	a.Runtime.LongRunning = true
	a.ApplyDefaults()
	a.Policies.Budgets.SandboxTimeoutSec = 600
	a.ApplyDefaults()
	if got := a.Policies.Budgets.SandboxTimeoutSec; got != 600 {
		t.Errorf("a limit that was set became %d", got)
	}
}

func TestLongRunningHarnesses(t *testing.T) {
	for harness, ok := range map[string]bool{
		HarnessClaudeAgentSDK: true, HarnessOpenAIAgents: true, HarnessPi: true, HarnessGoogleADK: true,
		HarnessAntigravitySDK: false, HarnessDemo: false,
	} {
		a := AgentSpec{Metadata: AgentMetadata{Name: "a"}, Runtime: RuntimeSpec{Harness: harness, Model: "m", LongRunning: true}}
		if err := a.Validate(); (err == nil) != ok {
			t.Errorf("%s: %v", harness, err)
		}
	}
}
