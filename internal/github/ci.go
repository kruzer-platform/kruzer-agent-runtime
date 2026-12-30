package github

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// CI is how the workflows of a commit are.
type CI string

// The states of the CI.
const (
	CINone    CI = "none"    // no workflow has started
	CIRunning CI = "running" // one has not ended yet
	CIGreen   CI = "green"   // all ended well
	CIRed     CI = "red"     // one failed: its log may say what to fix
	CIStopped CI = "stopped" // one was cancelled, or waits for a person: there is nothing to fix
)

const (
	// maxLogs, of maxLogBytes each, travel in the task of a fix round: with the longest request and
	// prompt they still fit in contract.MaxTaskBytes.
	maxLogs     = 3
	maxLogBytes = 16 << 10
	// maxLogRead is how much of a log is looked at. The code under test writes it.
	maxLogRead = 64 << 20
	maxLine    = 4 << 10
	// windowBytes of a log, before an error: with its timestamps and colors, more than what is kept.
	windowBytes = 4 * maxLogBytes
)

type workflowRun struct {
	ID         int64  `json:"id"`
	WorkflowID int64  `json:"workflow_id"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Branch     string `json:"head_branch"`
	From       struct {
		ID int64 `json:"id"`
	} `json:"head_repository"`
}

// lastRuns returns the last run of each workflow that the run's own pull request started for a
// commit. Anybody can open another one with the same commit, from a fork and with the same branch's
// name: its runs say nothing of this one.
func (a *App) lastRuns(ctx context.Context, t Token, branch, sha string) ([]workflowRun, error) {
	query := url.Values{"head_sha": {sha}, "branch": {branch}, "event": {"pull_request"}, "per_page": {"100"}}
	var x struct {
		Total int           `json:"total_count"`
		Runs  []workflowRun `json:"workflow_runs"`
	}
	if err := a.call(ctx, http.MethodGet, "/repos/"+t.Repo.Name+"/actions/runs?"+query.Encode(), t.Value(), nil, &x); err != nil {
		return nil, fmt.Errorf("reading the CI: %w", err)
	}
	if x.Total > len(x.Runs) {
		return nil, errors.New("reading the CI: the commit has too many runs")
	}
	last := map[int64]workflowRun{}
	for _, run := range x.Runs {
		if run.HeadSHA == sha && run.Branch == branch && run.From.ID == t.Repo.ID && run.ID > last[run.WorkflowID].ID {
			last[run.WorkflowID] = run
		}
	}
	out := make([]workflowRun, 0, len(last))
	for _, run := range last {
		out = append(out, run)
	}
	slices.SortFunc(out, func(a, b workflowRun) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func failed(conclusion string) bool {
	return conclusion == "failure" || conclusion == "timed_out" || conclusion == "startup_failure"
}

// CI says how the workflows of a commit of a run's pull request are.
func (a *App) CI(ctx context.Context, t Token, branch, sha string) (CI, error) {
	runs, err := a.lastRuns(ctx, t, branch, sha)
	if err != nil {
		return "", err
	}
	state := CIGreen
	if len(runs) == 0 {
		state = CINone
	}
	for _, run := range runs {
		switch {
		case run.Status == "waiting": // for somebody to approve its deployment
			return CIStopped, nil
		case run.Status != "completed":
			return CIRunning, nil // the logs of a job are whole only at the end
		case failed(run.Conclusion):
			state = CIRed
		case run.Conclusion == "success", run.Conclusion == "neutral", run.Conclusion == "skipped":
		case state != CIRed:
			state = CIStopped
		}
	}
	return state, nil
}

// Log is the end of a failed job's log. Text is untrusted: the agent's own code wrote it.
type Log struct{ URL, Text string }

// FailedLogs returns the logs of the jobs that failed for a commit.
func (a *App) FailedLogs(ctx context.Context, t Token, branch, sha string) ([]Log, error) {
	runs, err := a.lastRuns(ctx, t, branch, sha)
	if err != nil {
		return nil, err
	}
	var logs []Log
	for _, run := range runs {
		if !failed(run.Conclusion) {
			continue
		}
		var x struct {
			Jobs []struct {
				ID         int64  `json:"id"`
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		if err := a.call(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100", t.Repo.Name, run.ID), t.Value(), nil, &x); err != nil {
			return nil, fmt.Errorf("reading the CI's jobs: %w", err)
		}
		for _, job := range x.Jobs {
			if !failed(job.Conclusion) || len(logs) == maxLogs {
				continue
			}
			text, err := a.jobLog(ctx, t, job.ID)
			if err != nil {
				return nil, fmt.Errorf("reading a job's log: %w", err)
			}
			if text != "" {
				logs = append(logs, Log{fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", t.Repo.Name, run.ID, job.ID), text})
			}
		}
	}
	return logs, nil
}

// jobLog follows by hand GitHub's redirect to where the log is, so that the token does not go there.
func (a *App) jobLog(ctx context.Context, t Token, job int64) (string, error) {
	res, err := a.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/actions/jobs/%d/logs", t.Repo.Name, job), t.Value(), nil)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	switch res.StatusCode {
	case http.StatusFound:
	case http.StatusNotFound, http.StatusGone: // it never ran, or its log expired
		return "", nil
	default:
		return "", &statusError{res.StatusCode}
	}
	where, err := res.Location()
	if err != nil || where.Scheme != "https" && !strings.HasPrefix(a.APIURL, "http://") {
		return "", errors.New("GitHub did not say where the log is")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, where.String(), nil)
	if err != nil {
		return "", errors.New("GitHub did not say where the log is")
	}
	res, err = a.logs.Do(req)
	if err != nil {
		return "", unavailable(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: the log answered HTTP %d", ErrUnavailable, res.StatusCode)
	}
	body := &io.LimitedReader{R: res.Body, N: maxLogRead + 1}
	text, err := errorsOfLog(body)
	if err != nil {
		return "", unavailable(err)
	}
	if body.N == 0 {
		text = "The log is over " + strconv.Itoa(maxLogRead>>20) + " MiB, and its end was not read. This is from its start:\n" + text[min(len(text), 200):]
	}
	return text, nil
}

var (
	stampPattern  = regexp.MustCompile(`^\x{FEFF}?\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z `)
	escapePattern = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?|.)`)
)

// errorsOfLog returns the lines before the last error of a job, and before its first one if they are
// apart: the first can be the cause, and a cleanup that also failed the last. Without any, it
// returns the end. Only what is kept is cleaned: the code under test decides how long the log is.
func errorsOfLog(r io.Reader) (string, error) {
	lines := bufio.NewReaderSize(r, maxLine)
	var first, window, after []byte // window ends in the last error, and after is what came later
	apart := 0                      // bytes between both errors
	for {
		line, err := lines.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return "", err
		}
		after = append(after, line...)
		if first != nil {
			apart += len(line)
		}
		if bytes.Contains(line, []byte("##[error]")) {
			window = lastBytes(append(window, after...))
			after = after[:0]
			if first == nil {
				first = bytes.Clone(window[max(0, len(window)-windowBytes):])
			}
		}
		after = lastBytes(after)
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if first == nil {
		return cleanEnd(after, maxLogBytes), nil
	}
	if apart < maxLogBytes/2 {
		return cleanEnd(window, maxLogBytes), nil
	}
	const between = "\n[...]\n"
	return cleanEnd(first, maxLogBytes/2-len(between)) + between + cleanEnd(window, maxLogBytes/2), nil
}

// lastBytes keeps at least the last windowBytes, without moving them each time.
func lastBytes(b []byte) []byte {
	if len(b) > 4*windowBytes {
		b = append(b[:0], b[len(b)-windowBytes:]...)
	}
	return b
}

// cleanEnd returns the last bytes of a part of a log, clean.
func cleanEnd(raw []byte, limit int) string {
	raw = raw[max(0, len(raw)-windowBytes):]
	var out []byte
	for line := range bytes.Lines(raw) {
		out = append(out, cleanLine(line)...)
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(out[max(0, len(out)-limit):]), ""))
}

// cleanLine leaves the text of a line: no timestamp, no colors, and nothing that a person would not
// see but a model would.
func cleanLine(line []byte) []byte {
	line = stampPattern.ReplaceAll(bytes.ToValidUTF8(line, []byte("?")), nil)
	line = escapePattern.ReplaceAll(line, nil)
	return bytes.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return -1
		}
		return r
	}, line)
}
