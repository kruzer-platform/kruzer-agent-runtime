package runs

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
)

// durationBuckets, in seconds: a Job lives 30 minutes at most, and a run may have several.
var durationBuckets = []float64{30, 60, 120, 300, 600, 900, 1200, 1800, 3600, 7200}

// finals are the statuses a run ends with.
var finals = []Status{Completed, Incomplete, Failed}

// Metrics reads the run metrics from the record at every scrape, so a restart loses none: a run
// that the start itself fails would otherwise be born as a 1, which increase() does not see.
type Metrics struct {
	store  *Store
	agents []string

	up, runs, duration, fixRounds, relaunches, queued, running *prometheus.Desc
}

// NewMetrics returns the collector. Every agent has its series from the start, at 0.
func NewMetrics(store *Store, agents []string) *Metrics {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc("kruzer_"+name, help, labels, nil)
	}
	return &Metrics{
		store: store, agents: agents,
		up:         desc("runs_database_up", "1 if the record of runs could be read; without it, the other run metrics are missing."),
		runs:       desc("runs_total", "Runs that ended, by agent and final status.", "agent", "status"),
		duration:   desc("run_duration_seconds", "From the start of a run's first execution to its end, by agent.", "agent"),
		fixRounds:  desc("run_fix_rounds_total", "Fix rounds after a red CI, by agent.", "agent"),
		relaunches: desc("run_relaunches_total", "Executions launched again because their node was lost, by agent.", "agent"),
		queued:     desc("runs_queued", "Runs that wait for their turn."),
		running:    desc("executions_running", "Executions running now."),
	}
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{m.up, m.runs, m.duration, m.fixRounds, m.relaunches, m.queued, m.running} {
		ch <- d
	}
}

type agentStats struct {
	ended      map[Status]float64
	count      uint64
	seconds    float64
	buckets    map[float64]uint64
	fixRounds  float64
	relaunches float64
}

func newAgentStats() *agentStats {
	return &agentStats{ended: map[Status]float64{}, buckets: map[float64]uint64{}}
}

type stats struct {
	agents          map[string]*agentStats
	queued, running float64
}

// Collect implements prometheus.Collector.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gauge := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	st, err := m.read(ctx)
	if err != nil {
		gauge(m.up, 0)
		return
	}
	gauge(m.up, 1)
	gauge(m.queued, st.queued)
	gauge(m.running, st.running)
	for name, a := range st.agents {
		for _, status := range finals {
			ch <- prometheus.MustNewConstMetric(m.runs, prometheus.CounterValue, a.ended[status], name, string(status))
		}
		ch <- prometheus.MustNewConstMetric(m.fixRounds, prometheus.CounterValue, a.fixRounds, name)
		ch <- prometheus.MustNewConstMetric(m.relaunches, prometheus.CounterValue, a.relaunches, name)
		ch <- prometheus.MustNewConstHistogram(m.duration, a.count, a.seconds, a.buckets, name)
	}
}

func (m *Metrics) read(ctx context.Context) (stats, error) {
	st := stats{agents: map[string]*agentStats{}}
	for _, name := range m.agents {
		st.agents[name] = newAgentStats()
	}
	agent := func(name string) *agentStats { // the record can have agents that are gone
		if st.agents[name] == nil {
			st.agents[name] = newAgentStats()
		}
		return st.agents[name]
	}
	// One snapshot for the three queries.
	err := pgx.BeginTxFunc(ctx, m.store.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs WHERE status = 'queued'),
			(SELECT count(*) FROM executions WHERE status = 'running')`).Scan(&st.queued, &st.running); err != nil {
			return err
		}

		// Seconds per finished run, into the first bucket that holds them.
		rows, err := tx.Query(ctx, `SELECT agent, status, width, count(*), sum(seconds) FROM (
				SELECT agent, status, seconds, (SELECT min(b) FROM unnest($1::float8[]) b WHERE seconds <= b) AS width
				FROM (SELECT agent, status, extract(epoch FROM finished_at - started_at)::float8 AS seconds
				      FROM runs WHERE finished_at IS NOT NULL) ended) placed
			GROUP BY agent, status, width`, durationBuckets)
		if err != nil {
			return err
		}
		var name string
		var status Status
		var width, seconds *float64
		var n int64
		if _, err := pgx.ForEachRow(rows, []any{&name, &status, &width, &n, &seconds}, func() error {
			if n < 0 || !slices.Contains(finals, status) {
				return fmt.Errorf("unexpected row: %s %s %d", name, status, n)
			}
			a := agent(name)
			a.ended[status] += float64(n)
			if seconds == nil {
				return nil
			}
			a.count += uint64(n)
			a.seconds += *seconds
			if width != nil {
				a.buckets[*width] += uint64(n)
			}
			return nil
		}); err != nil {
			return err
		}

		rows, err = tx.Query(ctx, `SELECT agent, sum(fix_rounds)::float8, sum((SELECT count(*) FROM executions e
				WHERE e.run_id = r.id AND e.cause = $1))::float8 FROM runs r GROUP BY agent`, CauseRelaunch)
		if err != nil {
			return err
		}
		var fixes, relaunches float64
		_, err = pgx.ForEachRow(rows, []any{&name, &fixes, &relaunches}, func() error {
			a := agent(name)
			a.fixRounds, a.relaunches = fixes, relaunches
			return nil
		})
		return err
	})
	if err != nil {
		return stats{}, err
	}
	// Prometheus wants each bucket with everything below it.
	for _, a := range st.agents {
		var below uint64
		for _, b := range durationBuckets {
			below += a.buckets[b]
			a.buckets[b] = below
		}
	}
	return st, nil
}
