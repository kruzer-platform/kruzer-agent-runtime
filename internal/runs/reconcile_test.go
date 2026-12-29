package runs

import (
	"maps"
	"slices"
	"testing"
)

func TestCompare(t *testing.T) {
	running, over, leaving := state{Status: Running}, state{Status: Failed}, state{Status: Completed, Leaving: true}
	id := func(run string) ExecutionID { return ExecutionID{run, 1} }
	p := compare(
		map[ExecutionID]state{
			id("alive"): running, id("missing"): running, id("ended"): running, id("unsettled"): running, id("lost"): running,
			id("deadline"): running, id("half"): running, id("over"): over, id("expiring"): over, id("leaving"): leaving,
		},
		[]Job{
			{Name: "alive", Execution: id("alive")},
			{Name: "ended", Execution: id("ended"), Finished: true},
			{Name: "unsettled", Execution: id("unsettled"), Finished: true, Unsettled: true},
			{Name: "lost", Execution: id("lost"), Finished: true, End: ReasonNodeLost},
			{Name: "deadline", Execution: id("deadline"), Finished: true, End: ReasonDeadline},
			{Name: "half", Execution: id("half"), NoSecret: true},
			{Name: "over", Execution: id("over")},
			{Name: "expiring", Execution: id("expiring"), Finished: true},
			{Name: "leaving", Execution: id("leaving")},
			{Name: "unknown", Execution: id("nobody")},
			{Name: "unknown-ended", Execution: ExecutionID{}, Finished: true},
			{Name: "other-number", Execution: ExecutionID{"alive", 2}},
		})
	wantFail := map[ExecutionID]string{
		id("missing"): ReasonJobMissing, id("ended"): ReasonNoResult, id("deadline"): ReasonDeadline, id("half"): ReasonLaunch,
	}
	if !maps.Equal(p.fail, wantFail) {
		t.Errorf("fails %v, want %v", p.fail, wantFail)
	}
	if want := []ExecutionID{id("lost")}; !slices.Equal(p.relaunch, want) {
		t.Errorf("relaunches %v, want %v", p.relaunch, want)
	}
	if want := []string{"half", "over", "unknown", "unknown-ended", "other-number"}; !slices.Equal(p.remove, want) {
		t.Errorf("removes %v, want %v", p.remove, want)
	}
	if want := []string{"expiring", "leaving"}; !slices.Equal(p.release, want) {
		t.Errorf("releases %v, want %v", p.release, want)
	}
}
