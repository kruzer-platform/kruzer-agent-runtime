package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Waits between tries: they double from the first to the longest.
const (
	firstWait   = time.Second
	longestWait = 30 * time.Second
	// tryTimeout is for one POST: the largest body is 8 MiB, inside the cluster.
	tryTimeout = 30 * time.Second
)

// What the runtime answered, when it is not going to be asked again.
var (
	errRefused      = errors.New("the runtime refused the body")
	errUnauthorized = errors.New("the runtime does not know the token")
	errUnexpected   = errors.New("unexpected answer from the runtime")
)

// sender does the two POSTs of the contract.
type sender struct {
	client *http.Client
	token  string
	log    *slog.Logger
	wait   func(context.Context, time.Duration) error // a field, so that tests do not wait
}

func newSender(token string, log *slog.Logger) *sender {
	return &sender{
		client: &http.Client{
			Timeout: tryTimeout,
			// No proxy from the environment, and no redirects: the token goes to the task's URL
			// and nowhere else.
			Transport:     &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		token: token, log: log, wait: sleep,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// post sends the body until the runtime decides (nil if it has it, 204 or 409) or ctx ends.
func (s *sender) post(ctx context.Context, what, url, contentType string, body []byte) error {
	wait := firstWait
	for try := 1; ; try++ {
		code, answer, err := s.try(ctx, url, contentType, body)
		log := s.log.With("what", what, "try", try, "bytes", len(body))
		switch {
		case err != nil:
			log.Warn("no answer from the runtime", "error", err)
		case code == http.StatusNoContent, code == http.StatusConflict:
			log.Info("sent", "status", code)
			return nil
		case code == http.StatusTooManyRequests, code >= 500:
			log.Warn("the runtime cannot take it now", "status", code)
		default:
			log.Error("not accepted", "status", code, "answer", answer)
			return fmt.Errorf("%w: HTTP %d", kind(code), code)
		}
		if err := s.wait(ctx, wait); err != nil {
			return fmt.Errorf("sending the %s, after %d tries: %w", what, try, err)
		}
		wait = min(2*wait, longestWait)
	}
}

func kind(code int) error {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return errRefused
	case http.StatusUnauthorized:
		return errUnauthorized
	}
	return errUnexpected
}

func (s *sender) try(ctx context.Context, url, contentType string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", contentType)
	res, err := s.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = res.Body.Close() }()
	// The status decides; the start of the body only helps whoever reads the log.
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 500))
	return res.StatusCode, clean(string(answer), 500), nil
}
