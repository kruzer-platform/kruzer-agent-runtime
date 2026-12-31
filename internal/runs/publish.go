package runs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// publishWithin is how long a patch waits for GitHub. Then it is deleted, and its run fails.
	publishWithin = 24 * time.Hour
	// watchFor is how long the CI of a commit is followed.
	watchFor = time.Hour
	// MaxFixRounds is how many times an agent tries to fix the CI (phase 2 spec, §6).
	MaxFixRounds = 2
	// maxRequestShown characters of the request go in the pull request.
	maxRequestShown = 4000
	firstRetry      = 10 * time.Second
	lastRetry       = 10 * time.Minute
)

// Delivery is what an execution made for the runtime to publish. All of it is untrusted.
type Delivery struct {
	Patch   []byte
	Summary string
}

// Log is what a failed job of the CI said. Text is untrusted.
type Log struct {
	URL  string `json:"url"`
	Text string `json:"text"`
}

// Publication is a run whose result has to be published, or whose CI has to be followed.
type Publication struct {
	// Run has the start of its request, untrusted.
	Run Run
	// Execution is the one whose result this is.
	Execution int
	// Delivery is nil once it is published: what is left is to follow the CI.
	Delivery *Delivery
	// Base is the commit the patch applies on, and At when its execution ended.
	Base string
	At   time.Time
	// TokenHashes are of the result tokens of all the run's executions.
	TokenHashes [][]byte
	// Attempts that failed, with this one. Unfinished are the ones before this whose process ended in
	// the middle.
	Attempts, Unfinished int
	// Since is when it was published, and Expired says that it is time to give it up.
	Since   time.Time
	Expired bool
}

// RetryAfter is how long an attempt waits for the next one.
func RetryAfter(attempts int) time.Duration {
	return min(firstRetry<<min(max(attempts, 1)-1, 10), lastRetry)
}

// NextPublication takes the one that is due for longer, or returns false. It counts the attempt and
// puts it off before anybody works on it: if it ends the process, the others go first the next time.
func (s *Store) NextPublication(ctx context.Context) (p Publication, ok bool, err error) {
	var id string
	var summary *string
	var patch []byte
	err = s.pool.QueryRow(ctx, `WITH due AS (
			SELECT run_id FROM publications WHERE state IN ('publish', 'watch') AND next_at <= now()
			ORDER BY next_at LIMIT 1 FOR UPDATE SKIP LOCKED
		), p AS (
			UPDATE publications p SET attempts = attempts + 1, unfinished = unfinished + 1,
				next_at = now() + make_interval(secs => least($2 * 2 ^ least(attempts, 10), $3)) FROM due
			WHERE p.run_id = due.run_id RETURNING p.*
		)
		SELECT p.run_id::text, p.execution, p.patch, p.summary, p.attempts, p.unfinished - 1, p.deadline <= now(),
			p.deadline - make_interval(secs => $1), coalesce(e.base_commit, ''), e.finished_at,
			(SELECT array_agg(token_hash) FROM executions x WHERE x.run_id = p.run_id AND token_hash IS NOT NULL)
		FROM p JOIN executions e ON e.run_id = p.run_id AND e.number = p.execution`,
		watchFor.Seconds(), firstRetry.Seconds(), lastRetry.Seconds()).
		Scan(&id, &p.Execution, &patch, &summary, &p.Attempts, &p.Unfinished, &p.Expired, &p.Since, &p.Base, &p.At, &p.TokenHashes)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if summary != nil {
		p.Delivery = &Delivery{patch, *summary}
	}
	if p.Run, err = s.Get(ctx, id); err != nil {
		return p, false, err
	}
	err = s.pool.QueryRow(ctx, `SELECT left(request, $2) FROM runs WHERE id = $1`, id, maxRequestShown).Scan(&p.Run.Request)
	return p, err == nil, err
}

// state is what the row of p says, to change it only if it still does.
func (p Publication) state() string {
	if p.Delivery != nil {
		return "publish"
	}
	return "watch"
}

// whileItIs runs f if nothing changed since p was read. It returns false if something did.
func (s *Store) whileItIs(ctx context.Context, p Publication, f func(pgx.Tx) error) (bool, error) {
	done := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `SELECT FROM publications WHERE run_id = $1 AND execution = $2 AND state = $3 FOR UPDATE`,
			p.Run.ID, p.Execution, p.state())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		done = true
		return f(tx)
	})
	return done && err == nil, err
}

// Published writes down where a publication is, and deletes its patch. Now its CI has to end.
func (s *Store) Published(ctx context.Context, p Publication, branch, pullURL, commit string) (bool, error) {
	return s.whileItIs(ctx, p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE runs SET branch = $2, pr_url = $3, head_sha = $4 WHERE id = $1`, p.Run.ID, branch, pullURL, commit); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE publications SET state = 'watch', patch = NULL, summary = NULL, attempts = 0, unfinished = 0,
			next_at = now(), deadline = now() + make_interval(secs => $2) WHERE run_id = $1`, p.Run.ID, watchFor.Seconds())
		return err
	})
}

// Later leaves a publication for later. If it did not fail, its attempts start again.
func (s *Store) Later(ctx context.Context, p Publication, wait time.Duration, failed bool) error {
	_, err := s.whileItIs(ctx, p, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE publications SET next_at = now() + make_interval(secs => $2),
			unfinished = 0, attempts = CASE WHEN $3 THEN attempts ELSE 0 END WHERE run_id = $1`, p.Run.ID, wait.Seconds(), failed)
		return err
	})
	return err
}

// Fix puts a run back in the queue, to fix what its CI says. It returns false if it had all its
// rounds, or if something changed.
func (s *Store) Fix(ctx context.Context, p Publication, logs []Log) (bool, error) {
	data, err := json.Marshal(logs)
	if err != nil {
		return false, err
	}
	again := false
	done, err := s.whileItIs(ctx, p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE runs SET status = 'queued', fix_rounds = fix_rounds + 1 WHERE id = $1 AND fix_rounds < $2`, p.Run.ID, MaxFixRounds)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		again = true
		_, err = tx.Exec(ctx, `UPDATE publications SET state = 'fix', logs = $2 WHERE run_id = $1`, p.Run.ID, data)
		return err
	})
	return done && again, err
}

// EndPublication closes the run, and deletes what was left of its publication.
func (s *Store) EndPublication(ctx context.Context, p Publication, status Status, reason string) (bool, error) {
	return s.whileItIs(ctx, p, func(tx pgx.Tx) error { return closeRun(ctx, tx, p.Run.ID, status, reason) })
}

// closeRun ends a run, or leaves it waiting for an answer. Whatever it had to publish goes: every
// end of a run comes through here.
func closeRun(ctx context.Context, tx pgx.Tx, id string, status Status, reason string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM publications WHERE run_id = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE runs SET status = $2, reason = nullif($3, ''),
		finished_at = CASE WHEN $2 = 'question' THEN NULL ELSE now() END WHERE id = $1`, id, status, reason)
	return err
}

// deliver keeps what an execution made until it is published. Its run goes on.
func deliver(ctx context.Context, tx pgx.Tx, id ExecutionID, d *Delivery) error {
	_, err := tx.Exec(ctx, `INSERT INTO publications (run_id, execution, state, patch, summary, deadline)
		VALUES ($1, $2, 'publish', $3, $4, now() + make_interval(secs => $5))
		ON CONFLICT (run_id) DO UPDATE SET execution = excluded.execution, state = 'publish', patch = excluded.patch,
			summary = excluded.summary, logs = NULL, attempts = 0, unfinished = 0, next_at = now(), deadline = excluded.deadline`,
		id.RunID, id.Number, d.Patch, d.Summary, publishWithin.Seconds())
	return err
}
