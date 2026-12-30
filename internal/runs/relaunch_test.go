package runs_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

func TestALostNodeRelaunchesOnce(t *testing.T) {
	p := start(t, newDatabase(t), newCluster(), nil)
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return p.state(t, id) == "running//1" && p.cluster.token(id, 1) != "" })
	// These wait, and the relaunched run goes before them.
	others := []string{p.create(t, "2"), p.create(t, "3")}
	eventually(t, "one more runs", func() bool { return p.state(t, others...) == "running//1 queued//0" })

	p.cluster.end(t, id, 1, runs.ReasonNodeLost)
	eventually(t, "it runs again", func() bool { return p.state(t, id) == "running//2" && p.cluster.token(id, 2) != "" })
	if got := p.state(t, others...); got != "running//1 queued//0" {
		t.Errorf("the others: %s", got)
	}
	var cause string
	p.query(t, &cause, "SELECT string_agg(cause || '/' || status || '/' || coalesce(reason, ''), ' ' ORDER BY number) FROM executions WHERE run_id = $1", id)
	if cause != "request/failed/node_lost relaunch/running/" {
		t.Error(cause)
	}
	// A late answer of the first one is worth nothing, and the second has a token of its own.
	first, err := p.ByToken(brief(t), p.cluster.token(id, 1))
	second, err2 := p.ByToken(brief(t), p.cluster.token(id, 2))
	if err != nil || err2 != nil || first.Status != runs.Failed || first.Answered || second.Status != runs.Running || second.ID.Number != 2 {
		t.Errorf("%+v %v, %+v %v", first, err, second, err2)
	}

	p.cluster.end(t, id, 2, runs.ReasonNodeLost)
	eventually(t, "the second loss ends it", func() bool { return p.state(t, id) == "failed/node_lost/2" })
	eventually(t, "the queue moves", func() bool { return p.state(t, others...) == "running//1 running//1" })
}

func TestAFailureIsNotRelaunched(t *testing.T) {
	for end, want := range map[string]string{
		"":                  "failed/no_result/1",
		runs.ReasonDeadline: "failed/deadline/1",
		runs.ReasonEvicted:  "failed/evicted/1",
	} {
		p := start(t, newDatabase(t), newCluster(), nil)
		id := p.create(t, "1")
		eventually(t, "it runs", func() bool { return p.cluster.has(jobName(id, 1)) })
		p.cluster.end(t, id, 1, end)
		eventually(t, want, func() bool { return p.state(t, id) == want })
		time.Sleep(60 * time.Millisecond) // some more looks
		if got := p.state(t, id); got != want || p.jobs(t) != 1 {
			t.Errorf("%q: %s, %d Jobs", end, got, p.jobs(t))
		}
	}
}

func jobName(runID string, number int) string {
	return runs.ExecutionID{RunID: runID, Number: number}.JobName()
}

// After its result, a pod needs a moment to end by itself: its Job must not be deleted, or it
// would never be complete. Its Secret goes at once.
func TestAnAnsweredJobEndsByItself(t *testing.T) {
	p := start(t, newDatabase(t), newCluster(), nil)
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return p.cluster.has(jobName(id, 1)) })
	if ok, err := p.Answer(brief(t), runs.ExecutionID{RunID: id, Number: 1}, runs.Completed, "", nil); !ok || err != nil {
		t.Fatal(ok, err)
	}
	eventually(t, "its Secret goes", func() bool { return p.cluster.wasReleased(jobName(id, 1)) })
	time.Sleep(60 * time.Millisecond)
	if !p.cluster.has(jobName(id, 1)) {
		t.Fatal("its Job was deleted")
	}
	// But one that does not end is not left there.
	p.exec(t, "UPDATE executions SET finished_at = now() - interval '2 minutes'")
	eventually(t, "a Job that does not end is deleted", func() bool { return !p.cluster.has(jobName(id, 1)) })
}

// While it runs, and not only at the start.
func TestAJobThatAppearsLateIsDeleted(t *testing.T) {
	p := start(t, newDatabase(t), newCluster(), func(l runs.Launcher) runs.Launcher {
		return brokenLauncher{Launcher: l, launch: os.ErrDeadlineExceeded}
	})
	eventually(t, "started", p.engine.Started)
	id := p.create(t, "1")
	eventually(t, "given up", func() bool { return p.state(t, id) == "failed/launch/1" })
	p.cluster.plant(runs.Job{Name: jobName(id, 1), Execution: runs.ExecutionID{RunID: id, Number: 1}})
	eventually(t, "it is deleted", func() bool { return p.jobs(t) == 0 })
}

// The Jobs' API can be away for minutes. The runs wait, and the runtime stays ready: the
// sandboxes send their results to it.
func TestWithoutTheJobsAPIRunsWait(t *testing.T) {
	broken := &switchable{}
	p := start(t, newDatabase(t), newCluster(), func(l runs.Launcher) runs.Launcher { broken.Launcher = l; return broken })
	eventually(t, "started", p.engine.Started)
	broken.off.Store(true)
	time.Sleep(60 * time.Millisecond)
	id := p.create(t, "1")
	time.Sleep(100 * time.Millisecond)
	if err := p.engine.Ready(brief(t)); err != nil || p.state(t, id) != "queued//0" {
		t.Errorf("%v, %s", err, p.state(t, id))
	}
	broken.off.Store(false)
	eventually(t, "it runs", func() bool { return p.state(t, id) == "running//1" })
}

// GitHub does not answer: the run waits in the queue, and keeps its only relaunch.
func TestARunThatCannotStartNowWaits(t *testing.T) {
	p := start(t, newDatabase(t), newCluster(), nil)
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return p.cluster.has(jobName(id, 1)) })
	later := func(v bool) { p.cluster.mu.Lock(); p.cluster.later = v; p.cluster.mu.Unlock() }
	later(true)
	next := p.create(t, "2")
	p.cluster.end(t, id, 1, runs.ReasonNodeLost)
	eventually(t, "it is back in the queue", func() bool { return p.state(t, id) == "queued//1" })
	time.Sleep(100 * time.Millisecond) // several tries
	later(false)
	eventually(t, "both run", func() bool { return p.state(t, id, next) == "running//2 running//1" })
	var causes string
	p.query(t, &causes, "SELECT string_agg(cause, ' ' ORDER BY number) FROM executions WHERE run_id = $1", id)
	if causes != "request relaunch" {
		t.Error(causes)
	}
}

// A repo where no agent works ends the run, with its own reason and without a Job.
func TestARunOnARepoThatIsNotAllowedFails(t *testing.T) {
	c := newCluster()
	c.refused = true
	p := start(t, newDatabase(t), c, nil)
	id := p.create(t, "1")
	eventually(t, "it fails", func() bool { return p.state(t, id) == "failed/repo_not_allowed/1" })
	if p.jobs(t) != 0 {
		t.Errorf("%d Jobs", p.jobs(t))
	}
}

// What was asked for before there was a real launcher must not start a sandbox.
func TestTheMigrationClosesWhatTheFakeLauncherLeft(t *testing.T) {
	dsn := newDatabase(t)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	old := "CREATE TABLE schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());"
	for _, file := range []string{"migrations/0001_runs.sql", "migrations/0002_results.sql"} {
		sql, err := os.ReadFile(file) // #nosec G304 -- fixed names
		if err != nil {
			t.Fatal(err)
		}
		old += string(sql) + ";INSERT INTO schema_migrations (name) VALUES ('" + file + "');"
	}
	if _, err := conn.Exec(t.Context(), old+`
		CREATE TABLE fake_jobs (name text PRIMARY KEY);
		INSERT INTO runs (id, agent, trigger, requester, repo, request, status, started_at) VALUES
			('00000000-0000-0000-0000-000000000001', 'noop', 'api', 'api', 'a/b', 'x', 'running', now()),
			('00000000-0000-0000-0000-000000000002', 'noop', 'api', 'api', 'a/b', 'x', 'queued', NULL),
			('00000000-0000-0000-0000-000000000003', 'noop', 'api', 'api', 'a/b', 'x', 'completed', now());
		INSERT INTO executions (run_id, number, cause) VALUES ('00000000-0000-0000-0000-000000000001', 1, 'request')`); err != nil {
		t.Fatal(err)
	}
	p := start(t, dsn, newCluster(), nil)
	after := p.create(t, "after")
	eventually(t, "a new run starts", func() bool { return p.state(t, after) == "running//1" })
	const id = "00000000-0000-0000-0000-00000000000"
	if got, want := p.state(t, id+"1", id+"2", id+"3"), "failed/fake_launcher/1 failed/fake_launcher/0 completed//0"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if p.jobs(t) != 1 {
		t.Errorf("%d Jobs", p.jobs(t))
	}
	var left int
	p.query(t, &left, "SELECT count(*) FROM pg_tables WHERE tablename = 'fake_jobs'")
	if left != 0 {
		t.Error("fake_jobs is still there")
	}
}

// GitHub can take almost a whole step: the Job then has another one.
func TestASlowPreparationIsNotAFailure(t *testing.T) {
	c := newCluster()
	p := start(t, newDatabase(t), c, nil)
	c.mu.Lock()
	c.slow = 600 * time.Millisecond // of 1 s
	c.mu.Unlock()
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return c.has(jobName(id, 1)) })
}
