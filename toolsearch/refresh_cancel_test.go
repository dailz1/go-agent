package toolsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

// checkContext cancels at a specified Err call: entry, lock acquired, commit.
// It is used by a single caller and never read concurrently.
type checkContext struct {
	context.Context
	cancel   context.CancelFunc
	cancelAt int
	checks   int
}

func newCheckContext(t *testing.T, at int) *checkContext {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &checkContext{Context: ctx, cancel: cancel, cancelAt: at}
}

func (c *checkContext) Err() error {
	c.checks++
	if c.checks == c.cancelAt {
		c.cancel()
	}
	return c.Context.Err()
}

func reconcileCall(ctx context.Context, s *Search, refresh bool) error {
	if refresh {
		summary, err := s.Refresh(ctx)
		if err != nil && summary != nil {
			return fmt.Errorf("failed Refresh returned summary %+v: %v", summary, err)
		}
		return err
	}
	result, err := (&searchTool{s: s}).Execute(ctx, json.RawMessage(`{"query":"alpha"}`))
	if err != nil && result != nil {
		return fmt.Errorf("cancelled search returned result %+v: %v", result, err)
	}
	return err
}

func TestReconciliationCancellationBeforeCommitLeavesState(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		for _, mode := range []string{"remove", "takeover", "empty", "noop", "update"} {
			for _, at := range []int{1, 3} {
				t.Run(fmt.Sprintf("refresh=%v/%s/check=%d", refresh, mode, at), func(t *testing.T) {
					var logs bytes.Buffer
					s, exposed, st := connectTest(t, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
					loadNames(t, s, st, "alpha")
					switch mode {
					case "remove":
						s.source.Unregister("alpha")
					case "takeover":
						s.source.Unregister("alpha")
						mustReplace(t, exposed, newStub("alpha", "host"))
					case "empty":
						s.source.Unregister("alpha")
						exposed.Unregister("alpha")
					case "update":
						mustReplace(t, s.source, newStub("alpha", "changed alpha"))
					}
					before := snapshotState(s)
					logs.Reset()
					batches := spyApply(t)
					ctx := newCheckContext(t, at)
					if err := reconcileCall(ctx, s, refresh); !errors.Is(err, context.Canceled) {
						t.Fatalf("error = %v, want context.Canceled", err)
					}
					if ctx.checks != at || len(*batches) != 0 || logs.Len() != 0 {
						t.Fatalf("checks=%d batches=%+v logs=%s", ctx.checks, *batches, &logs)
					}
					assertState(t, s, before)
				})
			}
		}
	}
}

func TestRefreshCancelWhileWaitingForLock(t *testing.T) {
	s, _, st := connectTest(t, WithLogger(nil))
	loadNames(t, s, st, "alpha")
	s.source.Unregister("alpha")
	before := snapshotState(s)
	batches := spyApply(t)
	arrived := make(chan struct{})
	oldWait := muWaitHook
	muWaitHook = func() { arrived <- struct{}{} }
	t.Cleanup(func() { muWaitHook = oldWait })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.mu.Lock()
	done := make(chan error, 1)
	go func() {
		summary, err := s.Refresh(ctx)
		if summary != nil {
			done <- fmt.Errorf("cancelled Refresh returned summary %+v", summary)
			return
		}
		done <- err
	}()
	<-arrived
	cancel()
	s.mu.Unlock()
	err := <-done
	if !errors.Is(err, context.Canceled) || len(*batches) != 0 {
		t.Fatalf("error=%v batches=%+v", err, *batches)
	}
	assertState(t, s, before)
}

func TestReconciliationCancellationAfterFinalCheckCommits(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%v", refresh), func(t *testing.T) {
			s, exposed, st := connectTest(t, WithLogger(nil))
			loadNames(t, s, st, "alpha")
			oldWrapper := s.owned["alpha"]
			mustReplace(t, s.source, newStub("alpha", "new alpha"))
			ctx := newCheckContext(t, 0)
			oldApply := applyHook
			count := 0
			applyHook = func(r *tool.Registry, removed []string, added []tool.Tool) error {
				count++
				ctx.cancel()
				return r.Apply(removed, added)
			}
			t.Cleanup(func() { applyHook = oldApply })
			if err := reconcileCall(ctx, s, refresh); err != nil {
				t.Fatalf("commit cancellation returned %v", err)
			}
			if ctx.checks != 3 || ctx.Context.Err() != context.Canceled || count != 1 {
				t.Fatalf("checks=%d cancelled=%v apply calls=%d", ctx.checks, ctx.Context.Err(), count)
			}
			current, _ := exposed.Get("alpha")
			if current == tool.Tool(oldWrapper) || current != tool.Tool(s.owned["alpha"]) ||
				current.Info().Description != "new alpha" {
				t.Fatal("commit did not keep owned and published wrapper synchronized")
			}
		})
	}
}

func TestSearchAndRefreshSerialize(t *testing.T) {
	s, exposed, _ := connectTest(t, WithLogger(nil))
	s.source.MustRegister(newStub("alpha", "alpha"))
	arrived := make(chan struct{})
	oldWait := muWaitHook
	muWaitHook = func() { arrived <- struct{}{} }
	t.Cleanup(func() { muWaitHook = oldWait })
	batches := spyApply(t)
	done := make(chan error, 2)
	s.mu.Lock()
	for _, refresh := range []bool{false, true} {
		go func() { done <- reconcileCall(context.Background(), s, refresh) }()
	}
	<-arrived
	<-arrived
	s.mu.Unlock()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(*batches) != 1 || len(s.owned) != 1 || len(exposed.List()) != 2 {
		t.Fatalf("batches=%+v owned=%v exposed=%v", *batches, sortedOwnedNames(s.owned), names(exposed.List()))
	}
	current, _ := exposed.Get("alpha")
	if current != tool.Tool(s.owned["alpha"]) {
		t.Fatal("serialized publication lost ownership")
	}
}
