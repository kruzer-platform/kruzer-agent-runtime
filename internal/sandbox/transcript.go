package sandbox

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

// noteRoom is kept free for the line that says how much was cut.
const noteRoom = 1 << 10

// transcript keeps what the harness printed, one JSON object per line. Over the limit it
// drops whole lines from the middle: the start and the end say the most.
type transcript struct {
	limit     int // contract.MaxTranscriptBytes, smaller in tests
	head      [][]byte
	headBytes int
	headFull  bool
	tail      [][]byte
	tailBytes int
	dropped   int
}

func newTranscript() *transcript { return &transcript{limit: contract.MaxTranscriptBytes} }

// add keeps a copy of the line.
func (t *transcript) add(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if v := jsontext.Value(line); v.Kind() != jsontext.KindBeginObject || !v.IsValid() {
		t.note("kruzer_text", "text", string(line))
		return
	}
	line = append(bytes.Clone(line), '\n')
	half := (t.limit - noteRoom) / 2
	if len(line) > half {
		t.dropped++ // alone it would push out everything else at the end
		return
	}
	if !t.headFull && t.headBytes+len(line) <= half {
		t.head = append(t.head, line)
		t.headBytes += len(line)
		return
	}
	t.headFull = true
	t.tail = append(t.tail, line)
	t.tailBytes += len(line)
	for t.tailBytes > half {
		t.tailBytes -= len(t.tail[0])
		t.tail[0] = nil
		t.tail = t.tail[1:]
		t.dropped++
	}
}

// note adds a line of the adapter's own. Its types start with kruzer_: the harness has none.
func (t *transcript) note(kind, key string, value any) {
	if line, err := noteLine(kind, key, value); err == nil {
		t.add(line)
	}
}

func noteLine(kind, key string, value any) ([]byte, error) {
	return json.Marshal(map[string]any{"type": kind, key: value}, jsontext.AllowInvalidUTF8(true), json.Deterministic(true))
}

// body is what is sent. Empty if there is nothing.
func (t *transcript) body() []byte {
	var out bytes.Buffer
	for _, l := range t.head {
		out.Write(l)
	}
	if t.dropped > 0 {
		if line, err := noteLine("kruzer_cut", "droppedLines", t.dropped); err == nil {
			out.Write(append(line, '\n'))
		}
	}
	for _, l := range t.tail {
		out.Write(l)
	}
	return out.Bytes()
}

// lines splits what is written to it into lines, and hands each one to use. A line over max
// is not kept in memory: overlong is called instead.
type lines struct {
	max      int
	use      func([]byte)
	overlong func()
	buf      []byte
	skipping bool
}

func (l *lines) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, found := bytes.Cut(p, []byte{'\n'})
		p = rest
		switch {
		case l.skipping:
		case len(l.buf)+len(part) > l.max:
			l.skipping, l.buf = true, nil
			l.overlong()
		default:
			l.buf = append(l.buf, part...)
		}
		if found {
			l.end()
		}
	}
	return n, nil
}

// end closes the current line. Call it once more after the last write.
func (l *lines) end() {
	if !l.skipping && len(l.buf) > 0 {
		l.use(l.buf)
	}
	l.skipping, l.buf = false, l.buf[:0]
}
