package mvp

import "testing"

func TestDynamicEarlyCloseBeforeHoldingDeadline(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioNominal, ActionLong, 4)
	if countLoopbackCalls(rep, "ClosePosition") != 1 || countLoopbackCalls(rep, "SubmitEntry") != 1 {
		t.Fatal(rep.MutatingCalls)
	}
	for _, a := range rep.Actions {
		if a == "manage: the management decision was CLOSE" {
			return
		}
	}
	t.Fatal(rep.Actions)
}
