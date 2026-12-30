// Package launcher starts the executions' Jobs in Kubernetes, and says how they ended.
package launcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/agent"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/github"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// settleTime is how long a Job that ended waits for the proof of why, before it counts as an
// agent's failure: the pod can disappear right after, and the news of it comes by another way.
const settleTime = 3 * time.Second

// Config is what the launcher needs to know of the platform.
type Config struct {
	Namespace string // of the sandboxes
	Image     string // of the sandbox, with the runtime's own tag
	Agents    map[string]agent.Definition
	// LLMURL and MCPURL are the sandbox's, as in the contract.
	LLMURL, MCPURL string
	// ResultsURL is how a sandbox reaches the results' port, without a path.
	ResultsURL string
	// GitURL is https://github.com, but for the tests.
	GitURL string
	GitHub GitHub
}

// GitHub says on which repos agents work.
type GitHub interface {
	// Reader returns the repo and, if it is private, a token that only reads it. Its errors are
	// github.ErrNotAllowed, github.ErrUnavailable or any other.
	Reader(ctx context.Context, repo string) (github.Repo, string, error)
}

// Kubernetes implements runs.Launcher.
type Kubernetes struct {
	Config
	client kubernetes.Interface
	git    *http.Client
	log    *slog.Logger
	settle time.Duration

	mu   sync.Mutex
	jobs map[string]*memory // by the Job's name
}

// memory is what the launcher remembers of a Job while it exists.
type memory struct {
	end      string    // what its pod proved, when it was seen
	ended    time.Time // when it was first seen finished
	looked   bool      // its pods were asked for, once it was finished
	secret   bool      // its Secret was created
	reader   string    // the token that clones its repo, from Prepare to Launch
	released bool      // its Secret was deleted
}

// New returns a launcher. It needs Watch to know that a node was lost.
func New(client kubernetes.Interface, c Config, log *slog.Logger) *Kubernetes {
	return &Kubernetes{
		Config: c, client: client, log: log, settle: settleTime,
		git:  &http.Client{Timeout: 4 * time.Second, CheckRedirect: sameHost},
		jobs: map[string]*memory{},
	}
}

// remember calls f with what is known of a Job, alone.
func (k *Kubernetes) remember(name string, f func(*memory)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.jobs[name] == nil {
		k.jobs[name] = &memory{}
	}
	f(k.jobs[name])
}

// Watch follows the pods until ctx is done, and calls wake when a Job may have ended. The proof
// that a node was lost is in the pod, which Kubernetes deletes soon after.
func (k *Kubernetes) Watch(ctx context.Context, wake func()) error {
	factory := informers.NewSharedInformerFactoryWithOptions(k.client, 0, informers.WithNamespace(k.Namespace))
	seePod := func(obj any) {
		if gone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = gone.Obj
		}
		if pod, ok := obj.(*corev1.Pod); ok && k.see(pod) {
			wake()
		}
	}
	seeJob := func(obj any) {
		if job, ok := obj.(*batchv1.Job); ok && finished(job) {
			wake()
		}
	}
	_, err := factory.Core().V1().Pods().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: seePod, UpdateFunc: func(_, now any) { seePod(now) }, DeleteFunc: seePod,
	})
	_, err2 := factory.Batch().V1().Jobs().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: seeJob, UpdateFunc: func(_, now any) { seeJob(now) },
	})
	if err := errors.Join(err, err2); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	return nil
}

// see remembers why a pod ended, if the pod proves it. It says whether that is news.
func (k *Kubernetes) see(pod *corev1.Pod) (news bool) {
	job, end := pod.Labels[batchv1.JobNameLabel], podEnd(pod)
	if job == "" || end == "" {
		return false
	}
	k.remember(job, func(m *memory) { news, m.end = m.end != end, end })
	if news {
		conditions := make([]string, 0, len(pod.Status.Conditions))
		for _, c := range pod.Status.Conditions {
			conditions = append(conditions, fmt.Sprintf("%s=%s/%s", c.Type, c.Status, c.Reason))
		}
		k.log.Warn("a pod did not end by itself", "job", job, "end", end, "phase", pod.Status.Phase, "reason", pod.Status.Reason,
			"message", pod.Status.Message, "conditions", conditions, "node", pod.Spec.NodeName)
	}
	return news
}

// Reasons that the kubelet and the pod garbage collector write, and k8s.io/api has no names for.
const (
	collectedReason = "DeletionByPodGC" // of the condition: the pod's node does not exist
	shutdownReason  = "Terminated"      // of the pod: its node is shutting down
	evictedReason   = "Evicted"         // of the pod: the node threw it out, for its disk or memory
)

// podEnd says what a pod proves about its end: ReasonNodeLost, ReasonEvicted or nothing. A lost
// node needs a positive proof (phase 2 plan, D19), because an agent can cause everything else:
// an eviction for memory or disk has the same condition as a node that shuts down.
func podEnd(pod *corev1.Pod) string {
	if pod.Status.Reason == evictedReason {
		return runs.ReasonEvicted
	}
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.DisruptionTarget || c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Reason == collectedReason || c.Reason == corev1.PodReasonTerminationByKubelet && pod.Status.Reason == shutdownReason {
			return runs.ReasonNodeLost
		}
	}
	return ""
}

// Launch implements runs.Launcher. The Job goes first, because the Secret belongs to it; its pod
// waits a moment for the Secret.
func (k *Kubernetes) Launch(ctx context.Context, task contract.Task, token string) error {
	data, err := task.Encode()
	if err != nil {
		return fmt.Errorf("the task breaks the contract: %w", err)
	}
	reader := ""
	k.remember(runs.ExecutionID{RunID: task.RunID, Number: task.Execution}.JobName(), func(m *memory) { reader, m.reader = m.reader, "" })
	job, err := k.client.BatchV1().Jobs(k.Namespace).Create(ctx, k.job(task), metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating the Job: %w", err)
	}
	if _, err := k.client.CoreV1().Secrets(k.Namespace).Create(ctx, k.secret(job, data, token, reader), metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("creating its Secret: %w", err)
	}
	k.remember(job.Name, func(m *memory) { m.secret = true })
	return nil
}

// Jobs implements runs.Launcher. It returns every Job of the namespace, whoever created it: only
// the runtime launches there. It asks the API and not the watch, which can be late.
func (k *Kubernetes) Jobs(ctx context.Context) ([]runs.Job, error) {
	list, err := k.client.BatchV1().Jobs(k.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]runs.Job, 0, len(list.Items))
	alive := map[string]bool{}
	for i := range list.Items {
		job := &list.Items[i]
		alive[job.Name] = true
		j := runs.Job{Name: job.Name, Execution: executionOf(job), Finished: finished(job)}
		if j.Finished {
			if j.End, j.Unsettled, err = k.end(ctx, job); err != nil {
				return nil, err
			}
		} else if j.NoSecret, err = k.noSecret(ctx, job.Name); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	maps.DeleteFunc(k.jobs, func(name string, _ *memory) bool { return !alive[name] })
	return out, nil
}

// executionOf returns the execution a Job says it is of, or none if its name is another one's.
func executionOf(job *batchv1.Job) runs.ExecutionID {
	number, err := strconv.Atoi(job.Labels[labelExecution])
	id := runs.ExecutionID{RunID: job.Labels[labelRun], Number: number}
	if err != nil || id.JobName() != job.Name {
		return runs.ExecutionID{}
	}
	return id
}

func condition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	i := slices.IndexFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == t && c.Status == corev1.ConditionTrue
	})
	if i < 0 {
		return nil
	}
	return &job.Status.Conditions[i]
}

func finished(job *batchv1.Job) bool {
	return condition(job, batchv1.JobComplete) != nil || condition(job, batchv1.JobFailed) != nil
}

// end returns why a finished Job ended, and whether the proof may still be on its way.
func (k *Kubernetes) end(ctx context.Context, job *batchv1.Job) (reason string, unsettled bool, err error) {
	if c := condition(job, batchv1.JobFailed); c != nil && c.Reason == batchv1.JobReasonDeadlineExceeded {
		return runs.ReasonDeadline, false, nil
	}
	looked := false
	k.remember(job.Name, func(m *memory) {
		if m.ended.IsZero() {
			m.ended = time.Now()
		}
		reason, unsettled, looked = m.end, m.end == "" && time.Since(m.ended) < k.settle, m.looked
	})
	if reason != "" || unsettled || looked || condition(job, batchv1.JobComplete) != nil {
		return reason, unsettled, nil
	}
	// The watch can be far behind after an outage of the API: before giving the proof up, ask.
	pods, err := k.client.CoreV1().Pods(k.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + job.Name})
	if err != nil {
		return "", false, err
	}
	for i := range pods.Items {
		k.see(&pods.Items[i])
	}
	k.remember(job.Name, func(m *memory) { m.looked, reason = true, m.end })
	return reason, false, nil
}

// noSecret says whether the Secret of a Job that has not ended is missing: the runtime ended
// between the two creations. It asks once for each Job that this process did not launch.
func (k *Kubernetes) noSecret(ctx context.Context, name string) (bool, error) {
	known := false
	k.remember(name, func(m *memory) { known = m.secret || m.released })
	if known {
		return false, nil
	}
	_, err := k.client.CoreV1().Secrets(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err == nil {
		k.remember(name, func(m *memory) { m.secret = true })
	}
	return false, err
}

// Delete implements runs.Launcher. Its pods and its Secret go with it.
func (k *Kubernetes) Delete(ctx context.Context, name string) error {
	err := k.client.BatchV1().Jobs(k.Namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: new(metav1.DeletePropagationBackground)})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Release implements runs.Launcher: its result token is worth nothing any more, and the Job stays an
// hour. The token that reads a private repo ends by itself, an hour after it was made.
func (k *Kubernetes) Release(ctx context.Context, name string) error {
	done := false
	k.remember(name, func(m *memory) { done = m.released })
	if done {
		return nil
	}
	err := k.client.CoreV1().Secrets(k.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	k.remember(name, func(m *memory) { m.released = true })
	return nil
}

// Received returns the secrets that the Job of an agent gets besides its own tokens: what must never
// be published. It reads the same ones as job.
func (k *Kubernetes) Received(ctx context.Context, agent string) ([]string, error) {
	var out []string
	for _, from := range []struct{ secret, key string }{{llmSecret, agent}, {mcpSecret, mcpSecretKey}} {
		secret, err := k.client.CoreV1().Secrets(k.Namespace).Get(ctx, from.secret, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		value := strings.TrimSpace(string(secret.Data[from.key]))
		if value == "" {
			return nil, fmt.Errorf("the Secret %s has no value for %s", from.secret, from.key)
		}
		out = append(out, value)
	}
	return out, nil
}
