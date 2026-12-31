package runs

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// lockLeader is the key of the advisory lock that the only working runtime holds.
const lockLeader = 7205001

// MaxQueued is how many runs may wait: each one can bring 1 MiB of text, and nobody waits for
// the hundredth.
const MaxQueued = 100

// Store is the record in Postgres.
type Store struct{ pool *pgxpool.Pool }

// Open prepares the connections; it does not need the database to answer yet. An empty dsn
// means the standard variables (PGHOST, PGUSER, PGPASSWORD, PGSSLROOTCERT…).
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 5
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.PingTimeout = 2 * time.Second // of an idle connection, before it is used
	cfg.ConnConfig.RuntimeParams["application_name"] = "kruzer-agent-runtime"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	// Postgres notices in 25 seconds that the runtime's node vanished, and frees its lock.
	cfg.ConnConfig.RuntimeParams["tcp_keepalives_idle"] = "10"
	cfg.ConnConfig.RuntimeParams["tcp_keepalives_interval"] = "5"
	cfg.ConnConfig.RuntimeParams["tcp_keepalives_count"] = "3"
	cfg.ConnConfig.RuntimeParams["tcp_user_timeout"] = "25000" // the same with an answer on its way
	// The CA is read again for each connection: CloudNativePG renews it, and a process that
	// kept the first one would lose its database when that one expires.
	cfg.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error {
		fresh, err := pgx.ParseConfig(dsn)
		if err != nil {
			return err
		}
		cc.TLSConfig, cc.Fallbacks = fresh.TLSConfig, fresh.Fallbacks
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool}, nil
}

// Close closes the connections.
func (s *Store) Close() { s.pool.Close() }

// Ping says whether the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies the migrations that are missing, all or none. Only the leader calls it.
func (s *Store) Migrate(ctx context.Context) error {
	files, err := fs.Glob(migrations, "migrations/*.sql") // sorted by name
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, file := range files {
			tag, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name) VALUES ($1) ON CONFLICT DO NOTHING", file)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, err := migrations.ReadFile(file)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
		}
		return nil
	})
}

// Without the request: it can be 1 MiB, and a list has many runs. Only Claim reads it.
const runColumns = `r.id::text, r.agent, r.trigger, r.requester, r.repo, r.status,
	coalesce(r.reason, ''), coalesce((SELECT max(number) FROM executions e WHERE e.run_id = r.id), 0),
	r.created_at, r.started_at, r.finished_at,
	coalesce(r.branch, ''), coalesce(r.pr_url, ''), coalesce(r.head_sha, ''), r.fix_rounds`

func scanRun(row pgx.CollectableRow) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.Agent, &r.Trigger, &r.Requester, &r.Repo, &r.Status,
		&r.Reason, &r.Execution, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
		&r.Branch, &r.PullURL, &r.HeadCommit, &r.FixRounds)
	return r, err
}

func one(rows pgx.Rows, err error) (Run, error) {
	if err != nil {
		return Run{}, err
	}
	run, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return run, err
}

// Create puts a run at the end of the queue, or returns ErrQueueFull.
func (s *Store) Create(ctx context.Context, req Request) (Run, error) {
	run, err := one(s.pool.Query(ctx, `INSERT INTO runs AS r (agent, trigger, requester, repo, request)
		SELECT $1, $2, $3, $4, $5 WHERE (SELECT count(*) FROM runs WHERE status = 'queued') < $6
		RETURNING `+runColumns,
		req.Agent, req.Trigger, req.Requester, req.Repo, req.Text, MaxQueued))
	if errors.Is(err, ErrNotFound) {
		return Run{}, ErrQueueFull
	}
	return run, err
}

// Get returns a run, or ErrNotFound. id must be a UUID.
func (s *Store) Get(ctx context.Context, id string) (Run, error) {
	return one(s.pool.Query(ctx, `SELECT `+runColumns+` FROM runs r WHERE r.id = $1`, id))
}

// List returns the last runs, the newest first.
func (s *Store) List(ctx context.Context, limit int) ([]Run, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+runColumns+` FROM runs r ORDER BY r.created_at DESC, r.id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanRun)
}

// Leader is the right to work on the record: to repair it and to claim runs. It lasts as long
// as its connection, and Claim uses that same one: without it, there is no claim.
type Leader struct{ conn *pgxpool.Conn }

// Lead returns the right to work, or ErrNotLeader while another runtime has it: when a node is
// drained, the new pod can start before the old one ends.
func (s *Store) Lead(ctx context.Context) (*Leader, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	l := &Leader{conn}
	var ok bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockLeader).Scan(&ok); err != nil {
		l.Close()
		return nil, err
	}
	if !ok {
		conn.Release()
		return nil, ErrNotLeader
	}
	return l, nil
}

// Close gives the right back. The lock ends with the connection.
func (l *Leader) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.conn.Hijack().Close(ctx)
}

// Claim takes the oldest run that waits and opens its next execution, unless limit executions
// are already running. ok is false when there is nothing to start.
func (l *Leader) Claim(ctx context.Context, limit int) (run Run, ok bool, err error) {
	err = pgx.BeginFunc(ctx, l.conn, func(tx pgx.Tx) error {
		var id, request string
		err := tx.QueryRow(ctx, `UPDATE runs SET status = 'running', started_at = coalesce(started_at, now())
			WHERE id = (SELECT id FROM runs WHERE status = 'queued' ORDER BY created_at, id LIMIT 1)
			  AND (SELECT count(*) FROM executions WHERE status = 'running') < $1
			RETURNING id::text, request`, limit).Scan(&id, &request)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// The logs are there only in a fix round.
		var logs []byte
		if err := tx.QueryRow(ctx, `SELECT (SELECT logs FROM publications WHERE run_id = $1)`, id).Scan(&logs); err != nil {
			return err
		}
		cause := CauseRequest
		if logs != nil {
			cause = CauseFix
		}
		// Why it runs again is how its last execution ended.
		if _, err := tx.Exec(ctx, `INSERT INTO executions (run_id, number, cause)
			SELECT $1, coalesce(max(number), 0) + 1,
				CASE (array_agg(reason ORDER BY number DESC))[1] WHEN $2 THEN $3 ELSE $4 END
			FROM executions WHERE run_id = $1`, id, ReasonNodeLost, CauseRelaunch, cause); err != nil {
			return err
		}
		run, err = one(tx.Query(ctx, `SELECT `+runColumns+` FROM runs r WHERE r.id = $1`, id))
		if err != nil {
			return err
		}
		run.Request = request
		if logs != nil {
			err = json.Unmarshal(logs, &run.Logs)
		}
		ok = err == nil
		return err
	})
	return run, ok && err == nil, err
}

// GiveBack undoes a claim whose execution never got a token, so nobody can know of it.
func (l *Leader) GiveBack(ctx context.Context, id ExecutionID) error {
	return pgx.BeginFunc(ctx, l.conn, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM executions
			WHERE run_id = $1 AND number = $2 AND status = 'running' AND token_hash IS NULL`, id.RunID, id.Number)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE runs SET status = 'queued', started_at = CASE WHEN $2 = 1 THEN NULL ELSE started_at END
			WHERE id = $1`, id.RunID, id.Number)
		return err
	})
}

// Finish closes a running execution and its run, for the runtime's own reasons. It returns false,
// and changes nothing, if that execution is not running: the first to finish it wins.
func (s *Store) Finish(ctx context.Context, id ExecutionID, status Status, reason string) (bool, error) {
	return s.finish(ctx, id, status, reason, false, nil)
}

func (s *Store) finish(ctx context.Context, id ExecutionID, status Status, reason string, answered bool, d *Delivery) (bool, error) {
	done := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE executions SET status = $3, reason = nullif($4, ''), answered = $5, finished_at = now()
			WHERE run_id = $1 AND number = $2 AND status = 'running'`, id.RunID, id.Number, status, reason, answered)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		done = true
		if d != nil {
			return deliver(ctx, tx, id, d)
		}
		if status == Completed && reason == "" { // a fix round with nothing to publish leaves the CI red
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT $2 FROM publications WHERE run_id = $1 AND state = 'fix'), '')`,
				id.RunID, ReasonCIRed).Scan(&reason); err != nil {
				return err
			}
		}
		return closeRun(ctx, tx, id.RunID, status, reason)
	})
	return done && err == nil, err
}

// Relaunch closes a running execution whose node was lost, and puts its run back in the queue:
// being the oldest, it goes first. A run goes back only once: the second time it fails. done is
// false, and nothing changes, if that execution is not running.
func (s *Store) Relaunch(ctx context.Context, id ExecutionID) (done, queued bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE executions SET status = 'failed', reason = $3, finished_at = now()
			WHERE run_id = $1 AND number = $2 AND status = 'running'`, id.RunID, id.Number, ReasonNodeLost)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		done = true
		if err := tx.QueryRow(ctx, `UPDATE runs SET status = 'queued'
			WHERE id = $1 AND NOT EXISTS (SELECT FROM executions WHERE run_id = $1 AND cause = $2)
			RETURNING true`, id.RunID, CauseRelaunch).Scan(&queued); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return closeRun(ctx, tx, id.RunID, Failed, ReasonNodeLost)
	})
	return done && err == nil, queued && err == nil, err
}

// leaving is how long a pod has to end by itself after its result was accepted.
const leaving = 30 * time.Second

// executions returns the state of every running execution, and of the ones the Jobs name. It
// asks through the leader's own connection: an answer proves that nobody else is working.
func (l *Leader) executions(ctx context.Context, jobs []Job) (map[ExecutionID]state, error) {
	ids := make([]string, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.Execution.RunID)
	}
	// As text: a Job can carry any run id, and one that is not a UUID is just unknown.
	rows, err := l.conn.Query(ctx, `SELECT run_id::text, number, status,
			coalesce(answered AND finished_at > now() - make_interval(secs => $2), false)
		FROM executions WHERE status = 'running' OR run_id::text = ANY($1)`, ids, leaving.Seconds())
	if err != nil {
		return nil, err
	}
	out := map[ExecutionID]state{}
	var id ExecutionID
	var x state
	_, err = pgx.ForEachRow(rows, []any{&id.RunID, &id.Number, &x.Status, &x.Leaving}, func() error {
		out[id] = x
		return nil
	})
	return out, err
}
