//go:build linux

package host

// The real-environment acceptance of the host: the one-shot codemode
// instances run on the real runtime of the codemode package (no double),
// a run cancelled while its script is in flight ends with the Close of the
// instance returned before the run finishes, and a script that tries to
// write in the background writes nothing.
//
// In a certified run (FILEVERSION_CERTIFY=1) every prerequisite these
// tests name is required; outside it the same tests run, because the
// codemode runtime needs nothing from the machine. The confined shell of a
// certified deployment is certified in the storage core's confinement
// tests, which own the staging fixture.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// integrationRecorder orders the events of one run across the instance
// and the run itself, and keeps the instances the host built.
type integrationRecorder struct {
	mu        sync.Mutex
	events    []string
	instances []codemodeInstance
}

func (r *integrationRecorder) note(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *integrationRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *integrationRecorder) built() []codemodeInstance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.instances)
}

// integrationInstance is the real instance behind a Close that is
// recorded when it has returned.
type integrationInstance struct {
	codemodeInstance
	recorder *integrationRecorder
}

func (i integrationInstance) Close() {
	i.codemodeInstance.Close()
	i.recorder.note("close-returned")
}

func (i integrationInstance) Run(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	i.recorder.note("script-entered")
	return i.codemodeInstance.Run(ctx, args)
}

func recordInstances(t *testing.T, recorder *integrationRecorder) {
	t.Helper()
	original := newCodemodeInstance
	newCodemodeInstance = func(ctx context.Context, adapter *Codemode, parent *writeGate, domain Domain) (codemodeInstance, error) {
		instance, err := original(ctx, adapter, parent, domain)
		if err != nil {
			return nil, err
		}
		wrapped := integrationInstance{codemodeInstance: instance, recorder: recorder}
		recorder.mu.Lock()
		recorder.instances = append(recorder.instances, wrapped)
		recorder.mu.Unlock()
		recorder.note("instance-built")
		return wrapped, nil
	}
	t.Cleanup(func() { newCodemodeInstance = original })
}

// joinBound bounds the wait for a run to finish; a run that does not
// finish inside it is a failure, never an ordering device.
const joinBound = 60 * time.Second

// TestCertifCodemodeCloseJoins runs the real one-shot codemode: a script
// that calls a tool of the run writes once; a run cancelled while its
// script waits ends with the Close of the instance returned before the run
// finishes, with no live run left; a script that schedules a write in the
// background writes nothing.
func TestCertifCodemodeCloseJoins(t *testing.T) {
	t.Run("one-shot", func(t *testing.T) {
		f := newCodemodeFixture(t)
		recorder := &integrationRecorder{}
		recordInstances(t, recorder)
		f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
		run := f.startRun(t)
		ctx, cancel := context.WithTimeout(t.Context(), joinBound)
		defer cancel()
		if _, err := run.Run(ctx); err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		events := recorder.recorded()
		want := []string{"instance-built", "script-entered", "close-returned"}
		if !slices.Equal(events, want) {
			t.Fatalf("the events of the instance came as %v, want %v", events, want)
		}
		if executed := f.inner.executed(); executed != 1 {
			t.Fatalf("the inner tool ran %d times, want 1", executed)
		}
		if content := f.content(t, "a.txt"); content != "inner" {
			t.Fatalf("a.txt holds %q, want the write of the script", content)
		}
	})
	t.Run("cancel-joins-before-post", func(t *testing.T) {
		f := newCodemodeFixture(t)
		recorder := &integrationRecorder{}
		recordInstances(t, recorder)
		// The approval of the inner call is the event that proves the
		// script is in flight; the script then waits for a promise that
		// never settles.
		entered := make(chan struct{})
		f.approval = func(info tool.ToolInfo, _ json.RawMessage) bool {
			if info.Name == "inner_write" {
				closeOnce(entered)
			}
			return true
		}
		f.plan([]llm.ToolUseBlock{codemodeCall(`await tools["inner_write"]({"path":"a.txt"}); await new Promise(() => {}); return "never";`)})
		run := f.startRun(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := run.Run(ctx)
			recorder.note("run-finished")
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(joinBound):
			t.Fatal("the script never reached the inner call")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled run ended with %v", err)
			}
		case <-time.After(joinBound):
			t.Fatal("the cancelled run did not finish")
		}
		events := recorder.recorded()
		if len(events) < 3 || events[0] != "instance-built" || events[len(events)-1] != "run-finished" {
			t.Fatalf("the events of the cancelled run came as %v", events)
		}
		if events[len(events)-2] != "close-returned" {
			t.Fatalf("the run finished before the Close of the instance returned: %v", events)
		}
		for _, instance := range recorder.built() {
			if !instance.Joined() {
				t.Fatal("the instance of the cancelled run still holds a live run, a host call or a virtual machine")
			}
		}
	})
	t.Run("background-write-rejected", func(t *testing.T) {
		f := newCodemodeFixture(t)
		f.plan([]llm.ToolUseBlock{codemodeCall(`return typeof tools["wait_code"] + "/" + typeof setTimeout;`)},
			[]llm.ToolUseBlock{codemodeCall(`setTimeout(() => tools["inner_write"]({"path":"a.txt"}), 0); return "scheduled";`)})
		run := f.startRun(t)
		ctx, cancel := context.WithTimeout(t.Context(), joinBound)
		defer cancel()
		if _, err := run.Run(ctx); err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		if !f.provider.saw("undefined/undefined") {
			t.Fatalf("the instance exposes a background tool or a timer to the script; the model saw %q", resultsSeen(f))
		}
		if executed := f.inner.executed(); executed != 0 {
			t.Fatalf("the inner tool ran %d times from a scheduled callback", executed)
		}
		if content := f.content(t, "a.txt"); content != "one" {
			t.Fatalf("a.txt holds %q: a background write reached the tree", content)
		}
	})
}

// resultsSeen renders the tool results the model saw, for a failure.
func resultsSeen(f *codemodeFixture) string {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	var out []string
	for _, message := range f.provider.seen {
		for _, block := range message.Content {
			if result, ok := block.(*llm.ToolResultBlock); ok {
				out = append(out, result.Content)
			}
		}
	}
	return strings.Join(out, " | ")
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}
