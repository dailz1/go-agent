package fileversion

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// modelEvents counts the durable actions of one or more modeled filesystems

// and cuts the run after the k-th of them.

type modelEvents struct {
	mu     sync.Mutex
	count  int
	cut    int
	hook   func()
	trace  []string
	writes []string
}

// noteWrite records one write that reached the page cache, in order.
func (e *modelEvents) noteWrite(path string) {
	e.mu.Lock()
	e.writes = append(e.writes, path)
	e.mu.Unlock()
}

func newModelEvents() *modelEvents { return &modelEvents{} }

func (e *modelEvents) record(kind, path string) {
	e.mu.Lock()
	e.count++
	n, cut, hook := e.count, e.cut, e.hook
	e.trace = append(e.trace, kind+":"+path)
	e.mu.Unlock()
	if cut > 0 && n == cut && hook != nil {
		hook()
	}
}

func (e *modelEvents) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.count, e.trace, e.writes = 0, nil, nil
}

func (e *modelEvents) arm(k int, hook func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cut, e.hook = k, hook
}

func (e *modelEvents) disarm() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cut, e.hook = 0, nil
}

func (e *modelEvents) total() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.count
}

// ordinalOf returns the one-based ordinal of the first recorded durable

// action the predicate accepts, or zero when there is none.

func (e *modelEvents) ordinalOf(pred func(kind, path string) bool) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, entry := range e.trace {
		kind, path, _ := strings.Cut(entry, ":")
		if pred(kind, path) {
			return i + 1
		}
	}
	return 0
}

type modelCut struct{ k int }

// modelFSSet is a filesystem seam over several independent filesystems: the

// repository, the workspace, and later the stage slot and the session store.

// A sync on one of them never promotes another, and one crash cuts all of

// them at the same durable-action ordinal.

func runModelCut(t *testing.T, set *modelFSSet, before map[int]string, k int, op func()) bool {
	t.Helper()
	cut := false
	if k > 0 {
		set.events.arm(k, func() {
			set.freeze()
			panic(modelCut{k})
		})
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(modelCut); !ok {
					panic(r)
				}
				cut = true
			}
		}()
		op()
	}()
	set.events.disarm()
	endIncarnation(t, set, before)
	return cut
}

// endIncarnation ends the running process the way a power cut does: every

// model handle is discarded, every descriptor the incarnation still holds

// inside the modeled filesystems is closed, and the durable image is

// restored.

func endIncarnation(t *testing.T, set *modelFSSet, before map[int]string) {
	t.Helper()
	set.discardHandles()
	reapFDs(t, before, set)
	set.crash()
}

func snapshotFDs(t *testing.T, set *modelFSSet) map[int]string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("descriptor accounting unavailable: %v", err)
	}
	out := make(map[int]string, len(entries))
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue
		}
		if target = strings.TrimSuffix(target, " (deleted)"); set.owns(target) {
			out[fd] = target
		}
	}
	return out
}

// reapFDs closes the descriptors the dead incarnation left open inside the

// modeled filesystems. The kernel releases a dead process's descriptors, so a

// simulated death has to release the locks and files the abandoned store

// still holds. A descriptor number that was already open on the same file

// before the incarnation started is left alone.

func reapFDs(t *testing.T, before map[int]string, set *modelFSSet) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue
		}
		if target = strings.TrimSuffix(target, " (deleted)"); !set.owns(target) {
			continue
		}
		if prev, known := before[fd]; known && prev == target {
			continue
		}
		if err := syscall.Close(fd); err != nil {
			t.Logf("model: close leaked descriptor %d: %v", fd, err)
		}
	}
}
