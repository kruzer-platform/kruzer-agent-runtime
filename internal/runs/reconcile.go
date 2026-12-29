package runs

// state is what the record says of an execution, to compare it with its Job.
type state struct {
	Status Status
	// Leaving is true for a moment after its own result closed it: its pod is about to end by
	// itself, and its Job must end as complete.
	Leaving bool
}

// plan is what has to be done for the record and the Jobs to agree (phase 2 plan, D19).
type plan struct {
	fail     map[ExecutionID]string // execution → reason
	relaunch []ExecutionID
	remove   []string // Jobs
	release  []string // Jobs whose Secret is not needed any more
}

// compare looks for what the record and the Jobs do not agree on. executions has the state of
// every execution that is running or that a Job names.
//
//   - A running execution without a Job failed: nothing proves that its node was lost.
//   - One whose Job ended has no result, or it would not be running. If its node was lost it is
//     launched again; otherwise it failed.
//   - One whose Job has no Secret failed: the runtime ended while it was creating them.
//   - A Job of no execution, or that still runs for one that is over, is deleted. One that
//     ended is left to its own expiry.
func compare(executions map[ExecutionID]state, jobs []Job) plan {
	p := plan{fail: map[ExecutionID]string{}}
	seen := map[ExecutionID]bool{}
	for _, job := range jobs {
		x, known := executions[job.Execution]
		if !known {
			p.remove = append(p.remove, job.Name)
			continue
		}
		seen[job.Execution] = true
		switch {
		case x.Status != Running && !job.Finished && !x.Leaving:
			p.remove = append(p.remove, job.Name)
		case x.Status != Running:
			p.release = append(p.release, job.Name)
		case job.NoSecret:
			p.fail[job.Execution] = ReasonLaunch
			p.remove = append(p.remove, job.Name)
		case !job.Finished || job.Unsettled:
		case job.End == ReasonNodeLost:
			p.relaunch = append(p.relaunch, job.Execution)
		case job.End == "":
			p.fail[job.Execution] = ReasonNoResult
		default:
			p.fail[job.Execution] = job.End
		}
	}
	for id, x := range executions {
		if x.Status == Running && !seen[id] {
			p.fail[id] = ReasonJobMissing
		}
	}
	return p
}
