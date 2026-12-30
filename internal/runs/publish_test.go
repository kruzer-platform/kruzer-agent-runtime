package runs_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const head = "1111111111111111111111111111111111111111"

var delivery = &runs.Delivery{Patch: []byte("From \xff"), Summary: "Done"}

// left is how many publications there are, and how many patches or logs in them.
func (p *process) left(t *testing.T) (rows, texts int) {
	t.Helper()
	p.query(t, &rows, `SELECT count(*) FROM publications`)
	p.query(t, &texts, `SELECT count(patch) + count(summary) + count(logs) FROM publications`)
	return rows, texts
}

func (p *process) due(t *testing.T) runs.Publication {
	t.Helper()
	x, ok, err := p.NextPublication(brief(t))
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	return x
}

func (p *process) idle(t *testing.T) {
	t.Helper()
	if x, ok, err := p.NextPublication(brief(t)); ok || err != nil {
		t.Errorf("there is work: %+v %v", x, err)
	}
}

func must(t *testing.T) func(bool, error) {
	return func(ok bool, err error) {
		t.Helper()
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
}

func TestAPublicationFromItsPatchToItsEnd(t *testing.T) {
	p := alone(t)
	leader := p.lead(t)
	id := p.create(t, strings.Repeat("é", 5000))
	first := p.claim(t, leader, "token-1")
	must(t)(p.Answer(brief(t), first, runs.Completed, "", delivery))
	if got := p.state(t, id); got != "running//1" {
		t.Errorf("with something to publish: %s", got)
	}
	x := p.due(t)
	if x.Delivery == nil || string(x.Delivery.Patch) != "From \xff" || x.Delivery.Summary != "Done" || x.Base != strings.Repeat("0", 40) ||
		len(x.TokenHashes) != 1 || x.At.IsZero() || x.Expired || len([]rune(x.Run.Request)) != 4000 {
		t.Errorf("%+v", x)
	}
	// It waits, and is not forgotten.
	if err := p.Later(brief(t), x, 0, true); err != nil {
		t.Fatal(err)
	}
	if x = p.due(t); x.Attempts != 2 || x.Unfinished != 0 {
		t.Errorf("%d attempts, %d unfinished", x.Attempts, x.Unfinished)
	}
	if err := p.Later(brief(t), x, 1000000000000, true); err != nil {
		t.Fatal(err)
	}
	p.idle(t)

	must(t)(p.Published(brief(t), x, "agent/x", "https://pull", head))
	if rows, texts := p.left(t); rows != 1 || texts != 0 {
		t.Errorf("published, it still has %d texts", texts)
	}
	// What was read before is old.
	if ok, err := p.EndPublication(brief(t), x, runs.Failed, "late"); ok || err != nil {
		t.Error("an old step ended the run")
	}
	stale := x
	var minutes float64
	if p.query(t, &minutes, `SELECT (extract(epoch FROM deadline - now()) / 60)::float8 FROM publications`); minutes < 59 || minutes > 60 {
		t.Errorf("the CI has %f minutes", minutes)
	}
	for round := range 2 {
		x = p.due(t)
		if time.Since(x.Since) > time.Minute || x.Attempts != 1 {
			t.Errorf("since %v, %d attempts", x.Since, x.Attempts)
		}
		if x.Delivery != nil || x.Run.HeadCommit != head || x.Run.PullURL != "https://pull" || x.Run.Branch != "agent/x" || x.Run.FixRounds != round {
			t.Fatalf("%+v", x)
		}
		must(t)(p.Fix(brief(t), x, []runs.Log{{URL: "https://log", Text: "red"}}))
		p.idle(t)
		run, ok, err := leader.Claim(brief(t), 2)
		if !ok || err != nil || run.Execution != round+2 || run.HeadCommit != head || len(run.Logs) != 1 || run.Logs[0].Text != "red" {
			t.Fatalf("%+v %v", run, err)
		}
		var cause string
		if p.query(t, &cause, `SELECT cause FROM executions WHERE number = $1`, round+2); cause != "fix" {
			t.Errorf("cause %q", cause)
		}
		next := runs.ExecutionID{RunID: id, Number: round + 2}
		if err := leader.Open(brief(t), next, "token-"+strings.Repeat("x", round+2), head, contract.OutputPatch); err != nil {
			t.Fatal(err)
		}
		must(t)(p.Answer(brief(t), next, runs.Completed, "", delivery))
		// An old process still has the one of the first execution.
		if ok, err := p.EndPublication(brief(t), stale, runs.Failed, "late"); ok || err != nil {
			t.Error("an old process ended the run")
		}
		var hours float64
		if p.query(t, &hours, `SELECT (extract(epoch FROM deadline - now()) / 3600)::float8 FROM publications`); hours < 23.9 {
			t.Errorf("a fix round has %f hours", hours)
		}
		if x = p.due(t); x.Delivery == nil || x.Attempts != 1 || x.Base != head || len(x.TokenHashes) != round+2 {
			t.Fatalf("%+v", x)
		}
		must(t)(p.Published(brief(t), x, "agent/x", "https://pull", head))
	}
	x = p.due(t)
	if ok, err := p.Fix(brief(t), x, nil); ok || err != nil {
		t.Errorf("a third round: %v", err)
	}
	must(t)(p.EndPublication(brief(t), x, runs.Completed, "ci_red"))
	if got := p.state(t, id); got != "completed/ci_red/3" {
		t.Error(got)
	}
	if rows, _ := p.left(t); rows != 0 {
		t.Error("its publication is still there")
	}
}

// Whatever ends a run, nothing of what it made stays.
func TestNoPatchOutlastsItsRun(t *testing.T) {
	p := alone(t)
	leader := p.lead(t)
	// inFix is a run in the middle of a fix round.
	inFix := func() runs.ExecutionID {
		id := p.create(t, "1")
		must(t)(p.Answer(brief(t), p.claim(t, leader, runs.NewToken()), runs.Completed, "", delivery))
		must(t)(p.Published(brief(t), p.due(t), "agent/x", "https://pull", head))
		must(t)(p.Fix(brief(t), p.due(t), []runs.Log{{URL: "https://log", Text: "red"}}))
		p.claim(t, leader, runs.NewToken())
		return runs.ExecutionID{RunID: id, Number: 2}
	}
	for want, finish := range map[string]func(){
		"refused": func() {
			p.create(t, "1")
			must(t)(p.Answer(brief(t), p.claim(t, leader, runs.NewToken()), runs.Completed, "", delivery))
			must(t)(p.EndPublication(brief(t), p.due(t), runs.Failed, "patch_secret"))
		},
		"fix without a patch": func() {
			id := inFix()
			must(t)(p.Answer(brief(t), id, runs.Completed, "", nil))
			if got := p.state(t, id.RunID); got != "completed/ci_red/2" {
				t.Error(got)
			}
		},
		"incomplete fix": func() { must(t)(p.Answer(brief(t), inFix(), runs.Incomplete, "turn_limit", nil)) },
		"question":       func() { must(t)(p.Answer(brief(t), inFix(), runs.Question, "", nil)) },
		"no result":      func() { must(t)(p.Finish(brief(t), inFix(), runs.Failed, runs.ReasonNoResult)) },
		"node lost, twice": func() {
			id := inFix()
			if done, queued, err := p.Relaunch(brief(t), id); !done || !queued || err != nil {
				t.Fatal(done, queued, err)
			}
			run, ok, err := leader.Claim(brief(t), 2)
			if !ok || err != nil || len(run.Logs) != 1 || run.HeadCommit != head { // it is still a fix round
				t.Fatalf("%+v %v", run, err)
			}
			if done, queued, err := p.Relaunch(brief(t), runs.ExecutionID{RunID: id.RunID, Number: 3}); !done || queued || err != nil {
				t.Fatal(done, queued, err)
			}
		},
	} {
		finish()
		if rows, _ := p.left(t); rows != 0 {
			t.Fatalf("%s: %d publications are left", want, rows)
		}
	}
}

// One that ends the process does not go first again, nor for ever.
func TestAnUnfinishedPublicationWaits(t *testing.T) {
	p := alone(t)
	leader := p.lead(t)
	var ids []string
	for range 2 {
		ids = append(ids, p.create(t, "1"))
		must(t)(p.Answer(brief(t), p.claim(t, leader, runs.NewToken()), runs.Completed, "", delivery))
	}
	p.exec(t, `UPDATE publications SET next_at = now() - interval '1 minute' WHERE run_id = $1`, ids[1])
	if x := p.due(t); x.Run.ID != ids[1] {
		t.Error("the one that waits for longer does not go first")
	}
	if x := p.due(t); x.Run.ID != ids[0] {
		t.Error("the same one again")
	}
	p.idle(t)
	for n := 1; n < 4; n++ {
		p.exec(t, `UPDATE publications SET next_at = now() - interval '1 minute' WHERE run_id = $1`, ids[1])
		if x := p.due(t); x.Unfinished != n || x.Attempts != n+1 {
			t.Errorf("%d unfinished, %d attempts; want %d", x.Unfinished, x.Attempts, n)
		}
	}
	// One that ends well starts again.
	p.exec(t, `UPDATE publications SET next_at = now() - interval '1 minute' WHERE run_id = $1`, ids[1])
	if err := p.Later(brief(t), p.due(t), -time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if x := p.due(t); x.Unfinished != 0 || x.Attempts != 1 {
		t.Errorf("%d unfinished, %d attempts", x.Unfinished, x.Attempts)
	}
}

// If GitHub never takes it, its time ends all the same.
func TestAPublicationExpires(t *testing.T) {
	p := alone(t)
	leader := p.lead(t)
	p.create(t, "1")
	must(t)(p.Answer(brief(t), p.claim(t, leader, "token"), runs.Completed, "", delivery))
	var hours float64
	if p.query(t, &hours, `SELECT (extract(epoch FROM deadline - now()) / 3600)::float8 FROM publications`); hours < 23.9 || hours > 24 {
		t.Errorf("%f hours", hours)
	}
	p.exec(t, `UPDATE publications SET deadline = now() - interval '1 second'`)
	if !p.due(t).Expired {
		t.Error("it does not expire")
	}
}
