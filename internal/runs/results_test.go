package runs_test

import (
	"errors"
	"testing"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// claim starts the oldest run by hand, with a token.
func (p *process) claim(t *testing.T, leader *runs.Leader, token string) runs.ExecutionID {
	t.Helper()
	run, ok, err := leader.Claim(brief(t), 10)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	id := runs.ExecutionID{RunID: run.ID, Number: run.Execution}
	if err := leader.Open(brief(t), id, token, "0000000000000000000000000000000000000000", contract.OutputPatch); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestATokenIsForOneExecution(t *testing.T) {
	p := &process{Store: open(t, newDatabase(t))}
	leader := p.lead(t)
	p.create(t, "1")
	p.create(t, "2")
	one, two := runs.NewToken(), runs.NewToken()
	first, second := p.claim(t, leader, one), p.claim(t, leader, two)

	for token, id := range map[string]runs.ExecutionID{one: first, two: second} {
		if x, err := p.ByToken(brief(t), token); err != nil || x != (runs.Sent{ID: id, Status: runs.Running, Output: contract.OutputPatch}) {
			t.Errorf("%+v %v", x, err)
		}
	}
	for _, token := range []string{"", "x", one + "x"} {
		if _, err := p.ByToken(brief(t), token); !errors.Is(err, runs.ErrNotFound) {
			t.Errorf("a token nobody has: %v", err)
		}
	}
	if err := leader.Open(brief(t), first, "another", "", contract.OutputPatch); err == nil {
		t.Error("an execution got a second token")
	}
	var stored int
	p.query(t, &stored, "SELECT count(*) FROM executions e WHERE e::text LIKE '%' || $1 || '%'", one)
	if stored != 0 {
		t.Error("the token itself is in the database")
	}
}

func TestTheFirstAnswerWins(t *testing.T) {
	p := &process{Store: open(t, newDatabase(t))}
	leader := p.lead(t)
	p.create(t, "answers")
	p.create(t, "is closed by the runtime")
	one, two := runs.NewToken(), runs.NewToken()
	answers, closed := p.claim(t, leader, one), p.claim(t, leader, two)

	for _, want := range []bool{true, false} {
		if ok, err := p.MarkTranscript(brief(t), answers); ok != want || err != nil {
			t.Errorf("transcript: %v %v", ok, err)
		}
	}
	for _, want := range []bool{true, false} {
		if ok, err := p.Answer(brief(t), answers, runs.Incomplete, "turn_limit"); ok != want || err != nil {
			t.Errorf("result: %v %v", ok, err)
		}
	}
	if x, err := p.ByToken(brief(t), one); err != nil || !x.Answered || !x.Transcript || x.Status != runs.Incomplete {
		t.Errorf("%+v %v", x, err)
	}

	if ok, err := p.Finish(brief(t), closed, runs.Failed, runs.ReasonNoResult); !ok || err != nil {
		t.Fatal(ok, err)
	}
	late, err := p.Answer(brief(t), closed, runs.Completed, "")
	transcript, err2 := p.MarkTranscript(brief(t), closed)
	if late || transcript || err != nil || err2 != nil {
		t.Errorf("accepted after it was closed: %v %v %v %v", late, transcript, err, err2)
	}
	if x, err := p.ByToken(brief(t), two); err != nil || x.Answered || x.Status != runs.Failed {
		t.Errorf("%+v %v", x, err)
	}
	if got, want := p.state(t, answers.RunID, closed.RunID), "incomplete/turn_limit/1 failed/no_result/1"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
