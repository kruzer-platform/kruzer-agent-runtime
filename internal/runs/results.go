package runs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// NewToken returns the result token of one execution. The record only keeps its hash.
func NewToken() string { return rand.Text() }

func hashToken(token string) []byte {
	hash := sha256.Sum256([]byte(token))
	return hash[:]
}

// Sent is an execution as the results' port sees it.
type Sent struct {
	ID     ExecutionID
	Status Status
	// Answered is true if its own result closed it.
	Answered bool
	// Transcript is true if it already sent one.
	Transcript bool
	Output     contract.Output
	Agent      string
}

// Open gives a claimed execution its token, and writes down what its task says. Before this, the
// execution cannot send anything.
func (l *Leader) Open(ctx context.Context, id ExecutionID, token, baseCommit string, output contract.Output) error {
	tag, err := l.conn.Exec(ctx, `UPDATE executions SET token_hash = $3, base_commit = $4, output = $5
		WHERE run_id = $1 AND number = $2 AND status = 'running' AND token_hash IS NULL`,
		id.RunID, id.Number, hashToken(token), baseCommit, output)
	if err == nil && tag.RowsAffected() != 1 {
		return errors.New("the execution is not waiting for a token")
	}
	return err
}

// ByToken returns the execution a token belongs to, or ErrNotFound.
func (s *Store) ByToken(ctx context.Context, token string) (Sent, error) {
	var x Sent
	err := s.pool.QueryRow(ctx, `SELECT run_id::text, number, status, answered, transcript_at IS NOT NULL, output,
			(SELECT agent FROM runs WHERE id = run_id)
		FROM executions WHERE token_hash = $1`, hashToken(token)).
		Scan(&x.ID.RunID, &x.ID.Number, &x.Status, &x.Answered, &x.Transcript, &x.Output, &x.Agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return Sent{}, ErrNotFound
	}
	return x, err
}

// MarkTranscript writes down that a running execution sent its transcript. It returns false if
// it had already sent one, or is not running.
func (s *Store) MarkTranscript(ctx context.Context, id ExecutionID) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE executions SET transcript_at = now()
		WHERE run_id = $1 AND number = $2 AND status = 'running' AND transcript_at IS NULL`, id.RunID, id.Number)
	return err == nil && tag.RowsAffected() == 1, err
}

// Answer closes a running execution with its own result. As Finish, the first one wins. With a
// delivery, the run goes on until it is published and its CI ends.
func (s *Store) Answer(ctx context.Context, id ExecutionID, status Status, reason string, d *Delivery) (bool, error) {
	return s.finish(ctx, id, status, reason, true, d)
}
