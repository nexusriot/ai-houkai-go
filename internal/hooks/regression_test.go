package hooks

import (
	"os"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

func (e *env) clearJobs() {
	e.t.Helper()
	for _, j := range e.jobs() {
		if err := j.Remove(); err != nil {
			e.t.Fatal(err)
		}
	}
}

// A compaction can come in the middle of a turn. The rest of the reply holds
// no user message, yet it belongs in the ingested transcript.
func TestTheReplyAfterACompactionIsIngested(t *testing.T) {
	e := newEnv(t)
	e.config("ingest_transcript = true\n")
	e.say(3, "message")
	e.quiet("pre-compact")
	e.clearJobs()

	f, err := os.OpenFile(e.transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"type": "assistant", "sessionId": "sess-1", "message": {"content": "the final answer"}}` + "\n")
	f.Close()
	e.quiet("stop")
	e.quiet("session-end")
	jobs := e.jobs()
	if len(jobs) != 1 || jobs[0].Kind != spool.KindTranscript {
		t.Errorf("queued %d job(s), want the transcript alone", len(jobs))
	}
}

func TestAnUnchangedTranscriptIsNotQueuedTwice(t *testing.T) {
	e := newEnv(t)
	e.config("ingest_transcript = true\n")
	e.say(3, "message")
	e.quiet("pre-compact")
	e.clearJobs()
	e.quiet("session-end")
	if jobs := e.jobs(); len(jobs) != 0 {
		t.Errorf("queued %d job(s) for nothing new", len(jobs))
	}
}

// A rewritten transcript passes the same message counts again.
func TestARewrittenTranscriptDoesNotReuseKeys(t *testing.T) {
	e := newEnv(t)
	e.say(30, "old")
	e.quiet("stop")
	e.write(e.transcript, "")
	e.say(10, "new")
	e.quiet("stop")
	e.say(20, "brand new")
	e.quiet("stop")
	points := e.checkpoints()
	if len(points) != 2 || !strings.Contains(points[1].Entry, "brand new 19") {
		t.Errorf("checkpoints: %s", e.keys())
	}
}
