package httpapi

import (
	"slices"
	"sync"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/runs"
)

// maxTranscripts are kept in memory: 8 MiB each at most, and the pod's memory limit counts on it.
const maxTranscripts = 4

// Transcripts keeps the last ones in memory, until T10f stores them in a bucket. They are
// untrusted and nothing removed the secrets from them: they never go to the log or to an answer.
type Transcripts struct {
	mu   sync.Mutex
	kept []transcript
}

type transcript struct {
	id   runs.ExecutionID
	data []byte
}

// put keeps one, instead of the oldest if there is no place.
func (t *Transcripts) put(id runs.ExecutionID, data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.kept = slices.DeleteFunc(t.kept, func(k transcript) bool { return k.id == id })
	if len(t.kept) == maxTranscripts {
		t.kept = slices.Delete(t.kept, 0, 1)
	}
	t.kept = append(t.kept, transcript{id, data})
}

// Get returns the transcript of an execution, or nil.
func (t *Transcripts) Get(id runs.ExecutionID) []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range t.kept {
		if k.id == id {
			return k.data
		}
	}
	return nil
}
