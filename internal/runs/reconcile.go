package runs

// plan is what the start has to repair (phase 2 plan, D19).
type plan struct {
	fail   map[ExecutionID]string // execution → reason
	remove []string               // Jobs
}

// compare looks for what the table and the Jobs do not agree on. executions has the status of
// every execution that is running or that a Job names.
//
//   - A running execution without a Job failed: nothing proves that its node was lost.
//   - One whose Job ended has no result, or it would not be running: it failed too. T10c
//     relaunches it if there is evidence that the node was lost.
//   - A Job of no execution, or that still runs for one that is over, is deleted. One that
//     ended is left to its own expiry.
func compare(executions map[ExecutionID]Status, jobs []Job) plan {
	p := plan{fail: map[ExecutionID]string{}}
	seen := map[ExecutionID]bool{}
	for _, job := range jobs {
		status, known := executions[job.Execution]
		switch {
		case !known, status != Running && !job.Finished:
			p.remove = append(p.remove, job.Name)
		case status == Running && job.Finished:
			p.fail[job.Execution] = ReasonNoResult
		}
		if known {
			seen[job.Execution] = true
		}
	}
	for id, status := range executions {
		if status == Running && !seen[id] {
			p.fail[id] = ReasonJobMissing
		}
	}
	return p
}
