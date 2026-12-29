package runs_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/launcher"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// newDatabase creates an empty database for one test. TEST_DATABASE_URL is set by make
// db-check, which CI runs too: without it these tests are skipped, because make verify only
// needs Go.
func newDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("needs a Postgres: run make db-check")
	}
	name := "test_" + strings.ToLower(rand.Text())
	exec := func(sql string) {
		conn, err := pgx.Connect(context.Background(), admin)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE DATABASE " + name)
	t.Cleanup(func() { exec("DROP DATABASE " + name + " WITH (FORCE)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// process is one life of the runtime: closing it and opening another one is a restart.
type process struct {
	*runs.Store
	fake   *launcher.Fake
	engine *runs.Engine
	stop   func()
}

func open(t *testing.T, dsn string) *runs.Store {
	t.Helper()
	store, err := runs.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func start(t *testing.T, dsn string, wrap func(runs.Launcher) runs.Launcher) *process {
	t.Helper()
	store := open(t, dsn)
	p := &process{Store: store, fake: launcher.NewFake(store.Pool())}
	var l runs.Launcher = p.fake
	if wrap != nil {
		l = wrap(l)
	}
	p.engine = runs.NewEngine(store, l, 2, slog.New(slog.DiscardHandler))
	p.engine.Every = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.engine.Run(ctx); close(done) }()
	p.stop = func() { cancel(); <-done }
	t.Cleanup(p.stop)
	return p
}

func (p *process) create(t *testing.T, text string) string {
	t.Helper()
	run, err := p.Create(t.Context(), runs.Request{Agent: "noop", Trigger: "api", Requester: "api", Repo: "a/b", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (p *process) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := p.Pool().Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// state is "status/reason/execution" of each run.
func (p *process) state(t *testing.T, ids ...string) string {
	t.Helper()
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		r, err := p.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s/%s/%d", r.Status, r.Reason, r.Execution))
	}
	return strings.Join(out, " ")
}

func (p *process) jobs(t *testing.T) int {
	t.Helper()
	jobs, err := p.fake.Jobs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs)
}

// Three runs at once: two run and one waits, also after a restart; it starts when one ends.
func TestQueueSurvivesARestart(t *testing.T) {
	dsn := newDatabase(t)
	p := start(t, dsn, nil)
	eventually(t, "started", p.engine.Started)
	ids := []string{p.create(t, "1"), p.create(t, "2"), p.create(t, "3")}
	const want = "running//1 running//1 queued//0"
	eventually(t, "two run, one waits", func() bool { return p.state(t, ids...) == want && p.jobs(t) == 2 })
	p.stop()

	p = start(t, dsn, nil)
	eventually(t, "started again", p.engine.Started)
	time.Sleep(100 * time.Millisecond) // several looks at the queue
	if got := p.state(t, ids...); got != want || p.jobs(t) != 2 {
		t.Fatalf("after the restart: %s, %d Jobs", got, p.jobs(t))
	}

	first := runs.ExecutionID{RunID: ids[0], Number: 1}
	if ok, err := p.Finish(t.Context(), first, runs.Completed, ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	eventually(t, "the third starts", func() bool { return p.state(t, ids...) == "completed//1 running//1 running//1" })
	// The first answer wins.
	if ok, err := p.Finish(t.Context(), first, runs.Failed, "late"); ok || err != nil {
		t.Fatal("a second result was accepted", err)
	}
	if got := p.state(t, ids[0]); got != "completed//1" {
		t.Fatal(got)
	}
}

func TestStartRepairsTheRecord(t *testing.T) {
	dsn := newDatabase(t)
	p := start(t, dsn, nil)
	eventually(t, "started", p.engine.Started)
	noJob, ended := p.create(t, "no job"), p.create(t, "ended")
	eventually(t, "both run", func() bool { return p.jobs(t) == 2 })
	waits := p.create(t, "waits")
	p.stop()

	p.exec(t, "DELETE FROM fake_jobs WHERE run_id = $1", noJob)
	p.exec(t, "UPDATE fake_jobs SET finished = true WHERE run_id = $1", ended)
	p.exec(t, "INSERT INTO fake_jobs VALUES ('stranger', 'not even a uuid', 1)")

	p = start(t, dsn, nil)
	eventually(t, "the waiting run starts", func() bool { return p.state(t, waits) == "running//1" })
	if got, want := p.state(t, noJob, ended), "failed/job_missing/1 failed/no_result/1"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	jobs, err := p.fake.Jobs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Name == "stranger" {
			t.Error("the Job with no run is still there")
		}
	}
}

type brokenLauncher struct {
	runs.Launcher
	launch, jobs error
}

func (b brokenLauncher) Launch(ctx context.Context, r runs.Run) error {
	if b.launch != nil {
		return b.launch
	}
	return b.Launcher.Launch(ctx, r)
}

func (b brokenLauncher) Jobs(ctx context.Context) ([]runs.Job, error) {
	if b.jobs != nil {
		return nil, b.jobs
	}
	return b.Launcher.Jobs(ctx)
}

func TestAJobThatCannotBeCreatedFreesItsPlace(t *testing.T) {
	p := start(t, newDatabase(t), func(l runs.Launcher) runs.Launcher {
		return brokenLauncher{Launcher: l, launch: errors.New("refused")}
	})
	eventually(t, "started", p.engine.Started)
	ids := []string{p.create(t, "1"), p.create(t, "2"), p.create(t, "3")}
	eventually(t, "all fail", func() bool { return p.state(t, ids...) == "failed/launch/1 failed/launch/1 failed/launch/1" })
}

// Not being able to list the Jobs is not the same as having none.
func TestJobsThatCannotBeListedFailNoRun(t *testing.T) {
	dsn := newDatabase(t)
	p := start(t, dsn, nil)
	eventually(t, "started", p.engine.Started)
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return p.state(t, id) == "running//1" })
	p.stop()
	p = start(t, dsn, func(l runs.Launcher) runs.Launcher { return brokenLauncher{Launcher: l, jobs: errors.New("timeout")} })
	time.Sleep(200 * time.Millisecond)
	if p.engine.Started() || p.engine.Ready(t.Context()) == nil {
		t.Error("it started without comparing")
	}
	if got := p.state(t, id); got != "running//1" {
		t.Error(got)
	}
}

func TestClaimsAtTheSameTimeRespectTheLimit(t *testing.T) {
	p := &process{Store: open(t, newDatabase(t))}
	if err := errors.Join(p.Migrate(t.Context()), p.Migrate(t.Context())); err != nil { // the second changes nothing
		t.Fatal(err)
	}
	for i := range 6 {
		p.create(t, fmt.Sprint(i))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	claimed := map[string]bool{}
	for range 5 {
		wg.Go(func() {
			run, ok, err := p.Claim(t.Context(), 2)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				claimed[run.ID] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(claimed) != 2 {
		t.Fatalf("%d claimed", len(claimed))
	}
}

func TestMetrics(t *testing.T) {
	p := &process{Store: open(t, newDatabase(t))}
	m := runs.NewMetrics(p.Store, []string{"idle", "noop"})
	down := `
# HELP kruzer_runs_database_up 1 if the record of runs could be read; without it, the other run metrics are missing.
# TYPE kruzer_runs_database_up gauge
kruzer_runs_database_up 0
`
	if err := testutil.CollectAndCompare(m, strings.NewReader(down)); err != nil { // no tables yet
		t.Fatal(err)
	}
	if err := p.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	quick, slow := p.create(t, "quick"), p.create(t, "slow")
	p.create(t, "runs")
	p.create(t, "waits")
	for range 3 {
		if _, _, err := p.Claim(t.Context(), 3); err != nil {
			t.Fatal(err)
		}
	}
	for id, status := range map[string]runs.Status{quick: runs.Completed, slow: runs.Failed} {
		if _, err := p.Finish(t.Context(), runs.ExecutionID{RunID: id, Number: 1}, status, ""); err != nil {
			t.Fatal(err)
		}
	}
	p.exec(t, "UPDATE runs SET finished_at = started_at + interval '45 seconds', fix_rounds = 2 WHERE id = $1", quick)
	p.exec(t, "UPDATE runs SET finished_at = started_at + interval '3 hours' WHERE id = $1", slow)
	p.exec(t, "INSERT INTO executions (run_id, number, cause, status) VALUES ($1, 2, 'relaunch', 'failed')", slow)

	want := `
# HELP kruzer_executions_running Executions running now.
# TYPE kruzer_executions_running gauge
kruzer_executions_running 1
# HELP kruzer_runs_queued Runs that wait for their turn.
# TYPE kruzer_runs_queued gauge
kruzer_runs_queued 1
# HELP kruzer_runs_total Runs that ended, by agent and final status.
# TYPE kruzer_runs_total counter
kruzer_runs_total{agent="idle",status="completed"} 0
kruzer_runs_total{agent="idle",status="failed"} 0
kruzer_runs_total{agent="idle",status="incomplete"} 0
kruzer_runs_total{agent="noop",status="completed"} 1
kruzer_runs_total{agent="noop",status="failed"} 1
kruzer_runs_total{agent="noop",status="incomplete"} 0
# HELP kruzer_run_fix_rounds_total Fix rounds after a red CI, by agent.
# TYPE kruzer_run_fix_rounds_total counter
kruzer_run_fix_rounds_total{agent="idle"} 0
kruzer_run_fix_rounds_total{agent="noop"} 2
# HELP kruzer_run_relaunches_total Executions launched again because their node was lost, by agent.
# TYPE kruzer_run_relaunches_total counter
kruzer_run_relaunches_total{agent="idle"} 0
kruzer_run_relaunches_total{agent="noop"} 1
`
	if err := testutil.CollectAndCompare(m, strings.NewReader(want), "kruzer_executions_running", "kruzer_runs_queued",
		"kruzer_runs_total", "kruzer_run_fix_rounds_total", "kruzer_run_relaunches_total"); err != nil {
		t.Error(err)
	}
	histogram := `
# HELP kruzer_run_duration_seconds From the start of a run's first execution to its end, by agent.
# TYPE kruzer_run_duration_seconds histogram
` + buckets("idle", 0, 0) + buckets("noop", 1, 45+3*3600, 30)
	if err := testutil.CollectAndCompare(m, strings.NewReader(histogram), "kruzer_run_duration_seconds"); err != nil {
		t.Error(err)
	}
}

// buckets writes a histogram whose buckets are n, but 0 in the empty ones and one more in +Inf
// when there is something: the run that is over every bucket.
func buckets(agent string, n int, sum int, empty ...int) string {
	var b strings.Builder
	for _, le := range []int{30, 60, 120, 300, 600, 900, 1200, 1800, 3600, 7200} {
		v := n
		for _, e := range empty {
			if e == le {
				v = 0
			}
		}
		fmt.Fprintf(&b, "kruzer_run_duration_seconds_bucket{agent=%q,le=\"%d\"} %d\n", agent, le, v)
	}
	fmt.Fprintf(&b, "kruzer_run_duration_seconds_bucket{agent=%q,le=\"+Inf\"} %d\n", agent, 2*n)
	fmt.Fprintf(&b, "kruzer_run_duration_seconds_sum{agent=%q} %d\nkruzer_run_duration_seconds_count{agent=%q} %d\n", agent, sum, agent, 2*n)
	return b.String()
}
