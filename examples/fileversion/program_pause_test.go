package main

// The pause points of the fake program: the program has to hold at the
// barrier until the adapter releases it.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// quietWindow is the window the test watches the program while it holds
// the release of a barrier.
//
// The window bounds a negative observation: the program has to stay silent
// inside it. It is not a delay that orders two events.
const quietWindow = 500 * time.Millisecond

// TestFakeProgramPausePoints checks that the four barriers hold the program
// until the adapter releases it.
//
// While the release is held the program has to stay silent: a signal that
// arrives inside that window means the program passed the barrier without
// waiting for the release. The exchange has a short deadline: a program
// that never stops fails the test instead of passing it.
func TestFakeProgramPausePoints(t *testing.T) {
	cases := []struct {
		barrier Barrier
		// next is the signal the program sends after the release.
		next string
		run  func(*Program, *programFixture) error
	}{
		{barrier: BarrierBeforeReplace, next: "WROTE ", run: func(p *Program, f *programFixture) error {
			_, err := p.Save(context.Background(), fileversion.SaveRequest{
				Credential: saveCredential("op:save"), Mode: "inPlace",
			})
			return err
		}},
		{barrier: BarrierAfterExport, next: "DONE ", run: func(p *Program, f *programFixture) error {
			_, err := p.Save(context.Background(), fileversion.SaveRequest{
				Credential: saveCredential("op:save"), Mode: "export", ExportDir: f.export,
			})
			return err
		}},
		{barrier: BarrierDuringLoad, next: "DONE ", run: func(p *Program, f *programFixture) error {
			_, err := p.Load(context.Background(), fileversion.LoadRequest{
				Credential: loadCredential("op:load"),
			})
			return err
		}},
		{barrier: BarrierBeforeConfirm, next: "DONE ", run: func(p *Program, f *programFixture) error {
			_, err := p.Load(context.Background(), fileversion.LoadRequest{
				Credential: loadCredential("op:load"),
			})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(string(c.barrier), func(t *testing.T) {
			release := make(chan struct{})
			seen := make(chan Barrier, 1)
			events := make(chan string, 16)
			f := newProgramFixtureWith(t, c.barrier, FaultNone, programHooks{
				Barrier: func(at Barrier) {
					seen <- at
					<-release
				},
				Event: func(event string) { events <- event },
			}, 2*time.Second)
			done := make(chan error, 1)
			go func() { done <- c.run(f.program, f) }()
			select {
			case at := <-seen:
				if at != c.barrier {
					t.Fatalf("the program stopped at %q, not %q", at, c.barrier)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("the program did not stop at %q", c.barrier)
			}
			select {
			case err := <-done:
				t.Fatalf("the operation returned before the release: %v", err)
			default:
			}
			// The events the program wrote up to its barrier are the ones
			// before it stopped; the ones after it mean that the program
			// passed the barrier without the release.
			if !consumeBarrier(events, c.barrier) {
				t.Fatalf("the program did not announce the barrier %q", c.barrier)
			}
			if event := waitQuiet(events, quietWindow); event != "" {
				t.Fatalf("the program passed the barrier while the release was held: %s",
					describeEvent(event))
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the operation failed after the release: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the operation did not finish after the release")
			}
			select {
			case event := <-events:
				if !strings.HasPrefix(event, c.next) {
					t.Fatalf("the program answered %s after the release, not %q",
						describeEvent(event), c.next)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the program did not answer after the release")
			}
		})
	}
}

// consumeBarrier reads the events the program wrote up to its barrier.
//
// It reports whether the program announced the barrier. The events the
// program wrote after the barrier stay in the channel.
func consumeBarrier(events chan string, barrier Barrier) bool {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-events:
			if event == "READY "+string(barrier) {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

// waitQuiet waits for the program to stay silent for the given window.
//
// It returns the event that arrived inside the window, if any.
func waitQuiet(events chan string, window time.Duration) string {
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case event := <-events:
		return event
	case <-timer.C:
		return ""
	}
}

// describeEvent names an event of the protocol for a failure message.
func describeEvent(event string) string {
	if event == "" {
		return "the end of the stream"
	}
	return fmt.Sprintf("%q", event)
}
