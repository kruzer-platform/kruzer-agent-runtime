package runs

import (
	"maps"
	"slices"
	"testing"
)

func TestCompare(t *testing.T) {
	alive := ExecutionID{"alive", 2}
	ended := ExecutionID{"ended", 1}
	missing := ExecutionID{"missing", 1}
	over := ExecutionID{"over", 1}
	expiring := ExecutionID{"alive", 1}
	p := compare(
		map[ExecutionID]Status{alive: Running, ended: Running, missing: Running, over: Failed, expiring: Failed},
		[]Job{
			{Name: "alive-2", Execution: alive},
			{Name: "alive-1", Execution: expiring, Finished: true},
			{Name: "ended", Execution: ended, Finished: true},
			{Name: "over", Execution: over},
			{Name: "unknown", Execution: ExecutionID{"nobody", 1}},
			{Name: "unknown-ended", Execution: ExecutionID{"nobody", 2}, Finished: true},
			{Name: "other-number", Execution: ExecutionID{"alive", 3}},
		})
	wantFail := map[ExecutionID]string{ended: ReasonNoResult, missing: ReasonJobMissing}
	if !maps.Equal(p.fail, wantFail) {
		t.Errorf("fails %v, want %v", p.fail, wantFail)
	}
	if want := []string{"over", "unknown", "unknown-ended", "other-number"}; !slices.Equal(p.remove, want) {
		t.Errorf("removes %v, want %v", p.remove, want)
	}
}
