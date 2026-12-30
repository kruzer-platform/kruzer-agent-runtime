package launcher

import (
	"strconv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// Labels of the Jobs and their pods. The first two are what kruzer-platform's network policies
// select by (platform/agents).
const (
	labelAgentRun  = "kruzer.io/agent-run"
	labelAgent     = "kruzer.io/agent"
	labelRun       = "kruzer.io/run"
	labelExecution = "kruzer.io/execution"
)

// What kruzer-platform has in the namespace agent-runs (platform/agents).
const (
	serviceAccount = "agent-sandbox"
	pullSecret     = "ghcr-pull"
	llmSecret      = "litellm-keys" // one key for each agent, by its name
	mcpSecret      = "mcp-agents"
	mcpSecretKey   = "token"
)

// user is the sandbox image's own.
const user = 65532

// job builds the Job of an execution (phase 2 plan, D9; docs/sandbox-image.md says what the
// image needs). The sandbox gets the key of its own agent and no other: nothing else checks
// which Secrets a pod mounts (kruzer-platform ADR 0025).
func (k *Kubernetes) job(t contract.Task) *batchv1.Job {
	name := runs.ExecutionID{RunID: t.RunID, Number: t.Execution}.JobName()
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "kruzer-agent-runtime",
		labelAgentRun:                  "true",
		labelAgent:                     t.Agent,
		labelRun:                       t.RunID,
		labelExecution:                 strconv.Itoa(t.Execution),
	}
	// Requests equal to the limits: a node short of memory or disk throws a sandbox out last.
	resources := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("1"),
		corev1.ResourceMemory:           resource.MustParse("1536Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("4Gi"),
	}
	volumes := []corev1.Volume{{Name: "task", VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: name, DefaultMode: new(int32(0o444))},
	}}}
	mounts := []corev1.VolumeMount{{Name: "task", MountPath: contract.Dir, ReadOnly: true}}
	for _, dir := range []struct{ name, path string }{{"work", "/work"}, {"home", "/home/agent"}, {"tmp", "/tmp"}} {
		volumes = append(volumes, corev1.Volume{Name: dir.name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		mounts = append(mounts, corev1.VolumeMount{Name: dir.name, MountPath: dir.path})
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			// Kubernetes never tries again: the runtime decides, and only once (D19).
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(int64(1800)),
			TTLSecondsAfterFinished: new(int32(3600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					ServiceAccountName:            serviceAccount,
					AutomountServiceAccountToken:  new(false),
					EnableServiceLinks:            new(false),
					TerminationGracePeriodSeconds: new(int64(30)), // the time to send the transcript
					ImagePullSecrets:              []corev1.LocalObjectReference{{Name: pullSecret}},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						RunAsUser:      new(int64(user)),
						RunAsGroup:     new(int64(user)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "sandbox",
						Image: k.Image, // no command and no arguments: the entrypoint reads the task
						Env: []corev1.EnvVar{
							{Name: contract.EnvLLMURL, Value: k.LLMURL},
							{Name: contract.EnvLLMKey, ValueFrom: fromSecret(llmSecret, t.Agent)},
							{Name: contract.EnvMCPURL, Value: k.MCPURL},
							{Name: contract.EnvMCPToken, ValueFrom: fromSecret(mcpSecret, mcpSecretKey)},
							// For the agent's own builds: they fit in the memory limit.
							{Name: "GOMEMLIMIT", Value: "1100MiB"},
							{Name: "GOFLAGS", Value: "-p=2"},
						},
						Resources:    corev1.ResourceRequirements{Requests: resources, Limits: resources},
						VolumeMounts: mounts,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: new(false),
							ReadOnlyRootFilesystem:   new(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

func fromSecret(name, key string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key,
	}}
}

// secret is what the execution finds in contract.Dir. It belongs to its Job, so it goes with it
// even if the runtime is not there to delete it before.
// reader is only for a private repo.
func (k *Kubernetes) secret(job *batchv1.Job, task []byte, token, reader string) *corev1.Secret {
	data := map[string][]byte{contract.TaskFile: task, contract.ResultTokenFile: []byte(token)}
	if reader != "" {
		data[contract.GitHubTokenFile] = []byte(reader)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: job.Name, Namespace: job.Namespace, Labels: job.Labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID}},
		},
		Immutable: new(true),
		Type:      corev1.SecretTypeOpaque,
		Data:      data,
	}
}
