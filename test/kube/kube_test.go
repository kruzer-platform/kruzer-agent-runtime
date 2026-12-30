// Package kube tries the runtime's core (queue, launcher, results' port) against a real
// Kubernetes and a real Postgres, both thrown away. scripts/kube-check.sh starts them.
package kube

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/httpapi"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/launcher"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

const ns = "agent-runs"

func need(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skip("needs a Kubernetes: run make kube-check")
	}
	return v
}

func client(t *testing.T, kubeconfig string) *kubernetes.Clientset {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// anyRepo stands in for the GitHub App: every repo is a public service.
type anyRepo struct{}

func (anyRepo) Reader(_ context.Context, repo string) (github.Repo, string, error) {
	return github.Repo{Name: repo}, "", nil
}

// life is one life of the runtime, as cmd/server puts it together.
type life struct {
	store       *runs.Store
	transcripts *httpapi.Transcripts
	stop        func()
}

func begin(t *testing.T, git string, log *slog.Logger) *life {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	store, err := runs.Open(ctx, need(t, "KUBE_CHECK_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	def := agent.Definition{
		Name: "stub", Output: contract.OutputPatch, Model: "stub", Prompt: "x", Triggers: []agent.Trigger{agent.TriggerAPI},
		Tools: agent.Tools{Harness: []string{}, MCP: []string{}}, Limits: agent.Limits{MaxTurns: 1, TimeoutSeconds: 60},
	}
	// The runtime's own account, with the Role that it has in the platform.
	jobs := launcher.New(client(t, need(t, "KUBE_CHECK_RUNTIME_KUBECONFIG")), launcher.Config{
		Namespace: ns, Image: need(t, "KUBE_CHECK_IMAGE"), Agents: map[string]agent.Definition{"stub": def},
		LLMURL: "http://llm", MCPURL: "http://mcp", GitURL: git, GitHub: anyRepo{},
		ResultsURL: "http://" + need(t, "KUBE_CHECK_RESULTS_ADDR"),
	}, log)
	engine := runs.NewEngine(store, jobs, 5, log)
	engine.Every = time.Second
	if err := jobs.Watch(ctx, engine.Wake); err != nil {
		t.Fatal(err)
	}
	l := &life{store: store, transcripts: &httpapi.Transcripts{}}
	server := httpapi.New(nil, httpapi.NewResults(store, nil, l.transcripts, engine.Wake, log), engine.Ready, nil, log)
	listener, err := net.Listen("tcp", need(t, "KUBE_CHECK_LISTEN"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: server.ResultsHandler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(server.LimitConnections(listener)) }()
	done := make(chan struct{})
	go func() { engine.Run(ctx); close(done) }()
	l.stop = func() { cancel(); _ = srv.Close(); <-done; store.Close() }
	until(t, "the runtime is ready", 30*time.Second, func() bool { return engine.Ready(ctx) == nil })
	return l
}

func until(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > limit {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("%s: %s", what, time.Since(start).Round(100*time.Millisecond))
}

func (l *life) create(t *testing.T, mode string) runs.ExecutionID {
	t.Helper()
	run, err := l.store.Create(t.Context(), runs.Request{Agent: "stub", Trigger: "api", Requester: "api", Repo: "a/b", Text: mode})
	if err != nil {
		t.Fatal(err)
	}
	return runs.ExecutionID{RunID: run.ID, Number: 1}
}

func (l *life) state(id runs.ExecutionID) string {
	r, err := l.store.Get(context.Background(), id.RunID)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("%s/%s/%d", r.Status, r.Reason, r.Execution)
}

func TestTheRuntimeOnKubernetes(t *testing.T) {
	admin := client(t, need(t, "KUBE_CHECK_ADMIN_KUBECONFIG"))
	node := need(t, "KUBE_CHECK_NODE")
	ctx := t.Context()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, nil))
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "001e# service=git-upload-pack\n00000156%s HEAD\x00\n", strings.Repeat("1", 40))
	}))
	defer git.Close()

	l := begin(t, git.URL, log)
	defer func() { l.stop() }()
	done, exit, deadline, fill := l.create(t, "done"), l.create(t, "exit"), l.create(t, "wait-once"), l.create(t, "fill")
	running := func(id runs.ExecutionID) bool {
		pods, err := admin.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + id.JobName()})
		return err == nil && len(pods.Items) == 1 && pods.Items[0].Status.Phase == corev1.PodRunning
	}
	secretGone := func(id runs.ExecutionID) bool {
		_, err := admin.CoreV1().Secrets(ns).Get(ctx, id.JobName(), metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}
	patch := func(id runs.ExecutionID, body string) {
		if _, err := admin.BatchV1().Jobs(ns).Patch(ctx, id.JobName(), types.StrategicMergePatchType, []byte(body), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// The stub answers "harness" if its pod is locked down as it should.
	until(t, "a run ends with its result", time.Minute, func() bool { return l.state(done) == "failed/harness/1" })
	until(t, "its Job is Complete", 30*time.Second, func() bool {
		job, err := admin.BatchV1().Jobs(ns).Get(ctx, done.JobName(), metav1.GetOptions{})
		return err == nil && job.Status.Succeeded == 1
	})
	until(t, "its Secret is deleted before its Job", 10*time.Second, func() bool { return secretGone(done) })
	if l.transcripts.Get(done) == nil {
		t.Error("its transcript did not arrive")
	}
	until(t, "one that exits with an error fails", 30*time.Second, func() bool { return l.state(exit) == "failed/no_result/1" })

	// The TTL is an hour: made shorter by hand.
	patch(done, `{"spec":{"ttlSecondsAfterFinished":1}}`)
	until(t, "a finished Job goes with its TTL", 30*time.Second, func() bool {
		_, err := admin.BatchV1().Jobs(ns).Get(ctx, done.JobName(), metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})

	// Planted: a Job of nobody.
	wait := l.create(t, "wait") // it answers after 20 seconds
	until(t, "another one runs", time.Minute, func() bool { return running(wait) })
	stranger, err := admin.BatchV1().Jobs(ns).Get(ctx, wait.JobName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stranger.ObjectMeta = metav1.ObjectMeta{Name: "stranger", Namespace: ns}
	stranger.Spec.Selector, stranger.Spec.Template.Labels, stranger.Spec.Suspend = nil, nil, new(true)
	if _, err := admin.BatchV1().Jobs(ns).Create(ctx, stranger, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	until(t, "a Job of nobody is deleted", 15*time.Second, func() bool {
		_, err := admin.BatchV1().Jobs(ns).Get(ctx, "stranger", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})

	l.stop() // a restart in the middle of a run
	record, err := runs.Open(ctx, need(t, "KUBE_CHECK_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer record.Close()
	if got := (&life{store: record}).state(wait); got != "running//1" {
		t.Fatalf("it is not the middle of the run: %s", got)
	}
	l = begin(t, git.URL, log)
	until(t, "a run finishes after a restart", time.Minute, func() bool { return l.state(wait) == "failed/harness/1" })

	patch(deadline, `{"spec":{"activeDeadlineSeconds":1}}`)
	until(t, "one that reaches the time limit fails", time.Minute, func() bool { return l.state(deadline) == "failed/deadline/1" })
	until(t, "one evicted for its disk fails", 3*time.Minute, func() bool { return l.state(fill) == "failed/evicted/1" })

	lost := l.create(t, "wait-once")
	until(t, "the last one runs", time.Minute, func() bool { return running(lost) })
	if err := admin.CoreV1().Nodes().Delete(ctx, node, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	until(t, "a run whose node is deleted is launched again", 3*time.Minute, func() bool { return l.state(lost) == "running//2" })
	if out, err := exec.Command("docker", "restart", node).CombinedOutput(); err != nil { // #nosec G204 -- the script's own container; the node comes back
		t.Fatal(err, string(out))
	}
	until(t, "and it ends", 2*time.Minute, func() bool { return l.state(lost) == "failed/harness/2" })
	for _, id := range []runs.ExecutionID{exit, deadline, fill} {
		if got := l.state(id); !strings.HasSuffix(got, "/1") {
			t.Errorf("launched again: %s", got)
		}
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "a pod did not end by itself") {
			t.Log(line)
		}
	}
}
