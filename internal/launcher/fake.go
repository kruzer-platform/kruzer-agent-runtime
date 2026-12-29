// Package launcher starts the executions' Jobs.
package launcher

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// Fake starts nothing: its Jobs are rows of the table fake_jobs, so they survive the process as
// real ones would, and a test can plant, end or delete them. T10c replaces it with Kubernetes
// Jobs and drops the table.
type Fake struct{ pool *pgxpool.Pool }

// NewFake returns a launcher that keeps its Jobs in that database.
func NewFake(pool *pgxpool.Pool) *Fake { return &Fake{pool: pool} }

// Launch implements runs.Launcher.
func (f *Fake) Launch(ctx context.Context, run runs.Run) error {
	_, err := f.pool.Exec(ctx, `INSERT INTO fake_jobs (name, run_id, execution) VALUES ($1, $2, $3)`,
		runs.ExecutionID{RunID: run.ID, Number: run.Execution}.JobName(), run.ID, run.Execution)
	return err
}

// Jobs implements runs.Launcher.
func (f *Fake) Jobs(ctx context.Context) ([]runs.Job, error) {
	// Here and not in the migrations: the table is not part of the record.
	if _, err := f.pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS fake_jobs (
		name text PRIMARY KEY, run_id text NOT NULL, execution integer NOT NULL,
		finished boolean NOT NULL DEFAULT false)`); err != nil {
		return nil, err
	}
	rows, err := f.pool.Query(ctx, `SELECT name, run_id, execution, finished FROM fake_jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (runs.Job, error) {
		var j runs.Job
		err := row.Scan(&j.Name, &j.Execution.RunID, &j.Execution.Number, &j.Finished)
		return j, err
	})
}

// Delete implements runs.Launcher.
func (f *Fake) Delete(ctx context.Context, name string) error {
	_, err := f.pool.Exec(ctx, `DELETE FROM fake_jobs WHERE name = $1`, name)
	return err
}
