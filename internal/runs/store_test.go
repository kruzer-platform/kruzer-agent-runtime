package runs_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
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
	dsn     string // for the queries that the runtime has no method for
	cluster *cluster
	engine  *runs.Engine
	stop    func()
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

// alone is a store without an engine.
func alone(t *testing.T) *process {
	t.Helper()
	dsn := newDatabase(t)
	return &process{Store: open(t, dsn), dsn: dsn}
}

func start(t *testing.T, dsn string, c *cluster, wrap func(runs.Launcher) runs.Launcher) *process {
	t.Helper()
	store := open(t, dsn)
	p := &process{Store: store, dsn: dsn, cluster: c}
	var l runs.Launcher = c
	if wrap != nil {
		l = wrap(l)
	}
	p.engine = runs.NewEngine(store, l, 2, slog.New(slog.DiscardHandler))
	p.engine.Every = 20 * time.Millisecond
	p.engine.StepTimeout = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.engine.Run(ctx); close(done) }()
	p.stop = func() { cancel(); <-done }
	t.Cleanup(p.stop)
	if wrap == nil {
		eventually(t, "started", p.engine.Started)
	}
	return p
}

func (p *process) create(t *testing.T, text string) string {
	t.Helper()
	run, err := p.Create(brief(t), runs.Request{Agent: "noop", Trigger: "api", Requester: "api", Repo: "a/b", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (p *process) conn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(brief(t), p.dsn)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func (p *process) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	conn := p.conn(t)
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(brief(t), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (p *process) query(t *testing.T, out any, sql string, args ...any) {
	t.Helper()
	conn := p.conn(t)
	defer func() { _ = conn.Close(context.Background()) }()
	if err := conn.QueryRow(brief(t), sql, args...).Scan(out); err != nil {
		t.Fatal(err)
	}
}

// brief is for one query: a stalled connection must name its test, not hang them all.
func brief(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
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
		r, err := p.Get(brief(t), id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s/%s/%d", r.Status, r.Reason, r.Execution))
	}
	return strings.Join(out, " ")
}

func (p *process) jobs(t *testing.T) int {
	t.Helper()
	jobs, err := p.cluster.Jobs(brief(t))
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs)
}

// Three runs at once: two run and one waits, also after a restart; it starts when one ends.
func TestQueueSurvivesARestart(t *testing.T) {
	dsn, c := newDatabase(t), newCluster()
	p := start(t, dsn, c, nil)
	ids := []string{p.create(t, "1"), p.create(t, "2"), p.create(t, "3")}
	const want = "running//1 running//1 queued//0"
	eventually(t, "two run, one waits", func() bool { return p.state(t, ids...) == want && p.jobs(t) == 2 })
	p.stop()

	p = start(t, dsn, c, nil)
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
	dsn, c := newDatabase(t), newCluster()
	p := start(t, dsn, c, nil)
	noJob, ended := p.create(t, "no job"), p.create(t, "ended")
	eventually(t, "both run", func() bool { return p.jobs(t) == 2 })
	waits := p.create(t, "waits")
	p.stop()

	_ = c.Delete(t.Context(), jobName(noJob, 1))
	c.end(t, ended, 1, "")
	c.plant(runs.Job{Name: "stranger", Execution: runs.ExecutionID{RunID: "not even a uuid", Number: 1}})

	p = start(t, dsn, c, nil)
	eventually(t, "the waiting run starts", func() bool { return p.state(t, waits) == "running//1" })
	if got, want := p.state(t, noJob, ended), "failed/job_missing/1 failed/no_result/1"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if c.has("stranger") {
		t.Error("the Job with no run is still there")
	}
}

// proxy stands between the runtime and Postgres, to lose what a network loses.
type proxy struct {
	dsn string
	// mute is the node of the database vanishing: its sessions end, and the runtime hears nothing
	// from the connections that were open. New ones work.
	mute func()
	// cutCommit closes the next connection that commits, after Postgres got the COMMIT.
	cutCommit atomic.Bool
	// closing it closes every connection.
	done chan struct{}
}

func newProxy(t *testing.T, dsn string) *proxy {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	target := u.Host
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	u.Host = l.Addr().String()
	var generation atomic.Int64
	p := &proxy{dsn: u.String(), done: make(chan struct{})}
	gone := make(chan struct{})
	p.mute = func() { generation.Add(1); close(gone) }
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			go func() { <-p.done; _ = client.Close(); _ = server.Close() }()
			born := generation.Load()
			if born == 0 {
				go func() { <-gone; _ = server.Close() }()
			}
			var cut atomic.Bool
			go func() { // to Postgres
				defer func() { _ = server.Close() }()
				buf := make([]byte, 64<<10)
				for {
					n, err := client.Read(buf)
					if err != nil {
						return
					}
					if bytes.Contains(bytes.ToLower(buf[:n]), []byte("commit")) && p.cutCommit.CompareAndSwap(true, false) {
						cut.Store(true)
					}
					if born == generation.Load() {
						_, _ = server.Write(buf[:n])
					}
				}
			}()
			go func() { // from Postgres
				buf := make([]byte, 64<<10)
				for {
					n, err := server.Read(buf)
					if born != generation.Load() {
						return // the runtime hears nothing, not even the end
					}
					if err != nil || cut.Load() {
						_ = client.Close()
						return
					}
					_, _ = client.Write(buf[:n])
				}
			}()
		}
	}()
	return p
}

// Postgres commits the claim, but the runtime never knows: nobody launched that run, and it must
// not keep its place.
func TestAClaimWhoseAnswerIsLostFreesItsPlace(t *testing.T) {
	dsn := newDatabase(t)
	px, c := newProxy(t, dsn), newCluster()
	start(t, px.dsn, c, nil)
	direct := &process{Store: open(t, dsn), dsn: dsn, cluster: c}
	id := direct.create(t, "1")
	px.cutCommit.Store(true)
	eventually(t, "the run is closed or runs", func() bool {
		s := direct.state(t, id)
		return s == "failed/job_missing/1" || (s == "running//1" && direct.jobs(t) == 1)
	})
	next := direct.create(t, "2")
	eventually(t, "the queue moves", func() bool { return direct.state(t, next) == "running//1" })
}

// The node of the database vanished without closing its connections.
func TestAMuteDatabaseDoesNotStopTheQueue(t *testing.T) {
	dsn := newDatabase(t)
	px := newProxy(t, dsn)
	start(t, px.dsn, newCluster(), nil)
	time.Sleep(100 * time.Millisecond)
	px.mute()
	direct := &process{Store: open(t, dsn)}
	id := direct.create(t, "1")
	eventually(t, "the run starts", func() bool { return direct.state(t, id) == "running//1" })
	close(px.done)
}

type brokenLauncher struct {
	runs.Launcher
	launch, jobs error
}

func (b brokenLauncher) Launch(ctx context.Context, task contract.Task, token string) error {
	// As a timeout: the Job is created, and the answer is an error.
	return errors.Join(b.Launcher.Launch(ctx, task, token), b.launch)
}

func (b brokenLauncher) Jobs(ctx context.Context) ([]runs.Job, error) {
	if b.jobs != nil {
		return nil, b.jobs
	}
	return b.Launcher.Jobs(ctx)
}

func TestAJobThatCannotBeCreatedFreesItsPlace(t *testing.T) {
	p := start(t, newDatabase(t), newCluster(), func(l runs.Launcher) runs.Launcher {
		return brokenLauncher{Launcher: l, launch: errors.New("refused")}
	})
	eventually(t, "started", p.engine.Started)
	ids := []string{p.create(t, "1"), p.create(t, "2"), p.create(t, "3")}
	eventually(t, "all fail", func() bool { return p.state(t, ids...) == "failed/launch/1 failed/launch/1 failed/launch/1" })
	if n := p.jobs(t); n != 0 {
		t.Errorf("%d Jobs still run, and nobody counts them", n)
	}
}

// Not being able to list the Jobs is not the same as having none.
func TestJobsThatCannotBeListedFailNoRun(t *testing.T) {
	dsn, c := newDatabase(t), newCluster()
	p := start(t, dsn, c, nil)
	id := p.create(t, "1")
	eventually(t, "it runs", func() bool { return p.state(t, id) == "running//1" })
	p.stop()
	p = start(t, dsn, c, func(l runs.Launcher) runs.Launcher { return brokenLauncher{Launcher: l, jobs: errors.New("timeout")} })
	time.Sleep(200 * time.Millisecond)
	if p.engine.Started() || p.engine.Ready(t.Context()) == nil {
		t.Error("it started without comparing")
	}
	if got := p.state(t, id); got != "running//1" {
		t.Error(got)
	}
}

// When a node is drained, the new pod starts before the old one ends: it must not touch a run
// whose Job the old one is still creating.
func TestOnlyOneRuntimeWorks(t *testing.T) {
	dsn, c := newDatabase(t), newCluster()
	launching, finish := make(chan struct{}, 1), make(chan struct{})
	closeOnce := sync.OnceFunc(func() { close(finish) })
	defer closeOnce() // before the cleanups, which wait for the old engine
	old := start(t, dsn, c, func(l runs.Launcher) runs.Launcher { return slowLauncher{l, launching, finish} })
	eventually(t, "started", old.engine.Started)
	id := old.create(t, "1")
	select {
	case <-launching:
	case <-time.After(15 * time.Second):
		t.Fatal("the first runtime launched nothing")
	}
	next := start(t, dsn, c, func(l runs.Launcher) runs.Launcher { return l })
	time.Sleep(200 * time.Millisecond)
	if err := next.engine.Ready(t.Context()); !errors.Is(err, runs.ErrStarting) {
		t.Errorf("the second runtime works too: %v", err)
	}
	if got := next.state(t, id); got != "running//1" {
		t.Error(got)
	}
	closeOnce()
	old.stop()
	eventually(t, "the second one takes over", next.engine.Started)
	if got := next.state(t, id); got != "running//1" || next.jobs(t) != 1 {
		t.Errorf("%s, %d Jobs", got, next.jobs(t))
	}
}

type slowLauncher struct {
	runs.Launcher
	launching, finish chan struct{}
}

func (l slowLauncher) Launch(ctx context.Context, task contract.Task, token string) error {
	l.launching <- struct{}{}
	<-l.finish
	return l.Launcher.Launch(ctx, task, token)
}

// switchable is a launcher whose API can go away.
type switchable struct {
	runs.Launcher
	off atomic.Bool
}

func (s *switchable) Jobs(ctx context.Context) ([]runs.Job, error) {
	if s.off.Load() {
		return nil, errors.New("connection refused")
	}
	return s.Launcher.Jobs(ctx)
}

func TestTheQueueHasALimit(t *testing.T) {
	p := alone(t)
	leader := p.lead(t)
	p.exec(t, `INSERT INTO runs (agent, trigger, requester, repo, request) SELECT 'noop', 'api', 'api', 'a/b', 'x' FROM generate_series(1, $1::int)`, runs.MaxQueued)
	req := runs.Request{Agent: "noop", Trigger: "api", Requester: "api", Repo: "a/b", Text: "x"}
	if _, err := p.Create(brief(t), req); !errors.Is(err, runs.ErrQueueFull) {
		t.Fatalf("one more run was accepted: %v", err)
	}
	if run, ok, err := leader.Claim(t.Context(), 2); !ok || err != nil || run.Request != "x" {
		t.Fatal(run, ok, err)
	}
	if _, err := p.Create(brief(t), req); err != nil {
		t.Fatal(err)
	}
	if list, err := p.List(t.Context(), 1); err != nil || len(list) != 1 || list[0].Request != "" {
		t.Fatalf("a list must not load the requests: %v %v", list, err)
	}
}

// lead prepares the schema and returns the right to claim, without an engine.
func (p *process) lead(t *testing.T) *runs.Leader {
	t.Helper()
	leader, err := p.Lead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(leader.Close)
	if err := errors.Join(p.Migrate(t.Context()), p.Migrate(t.Context())); err != nil { // the second changes nothing
		t.Fatal(err)
	}
	return leader
}

func TestMetrics(t *testing.T) {
	p := alone(t)
	m := runs.NewMetrics(p.Store, []string{"idle", "noop"})
	down := `
# HELP kruzer_runs_database_up 1 if the record of runs could be read; without it, the other run metrics are missing.
# TYPE kruzer_runs_database_up gauge
kruzer_runs_database_up 0
`
	if err := testutil.CollectAndCompare(m, strings.NewReader(down)); err != nil { // no tables yet
		t.Fatal(err)
	}
	leader := p.lead(t)
	quick, slow := p.create(t, "quick"), p.create(t, "slow")
	p.create(t, "runs")
	p.create(t, "waits")
	for range 3 {
		if _, _, err := leader.Claim(t.Context(), 3); err != nil {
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
