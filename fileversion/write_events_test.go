package fileversion

import "strings"

// The event log of the seams of the write service. The tests replace the
// seams and read what happened through this log.

// record notes one event. The first event with the prefix of an armed
// barrier waits for the release of the test.
func (e *writeEvents) record(name string) {
	e.mu.Lock()
	e.events[name] = true
	e.order = append(e.order, name)
	barrier := e.barrier
	if barrier != nil && strings.HasPrefix(name, barrier.prefix) {
		e.barrier = nil
	} else {
		barrier = nil
	}
	if e.watched != nil {
		select {
		case e.watched <- name:
		default:
		}
	}
	e.mu.Unlock()
	if barrier != nil {
		close(barrier.arrived)
		<-barrier.release
	}
}

// watch returns a channel that carries the name of every event. The sends
// never block, so a test that stops reading loses nothing but the names.
func (e *writeEvents) watch() chan string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.watched == nil {
		e.watched = make(chan string, 256)
	}
	return e.watched
}

// armBarrier makes the next event with the prefix wait for the release.
// The test waits on the arrived channel before it releases the write.
func (e *writeEvents) armBarrier(prefix string, arrived chan<- struct{}, release <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.barrier = &barrierEvent{prefix: prefix, arrived: arrived, release: release}
}

// armInstall makes the next installation fail.
func (e *writeEvents) armInstall() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faultInstall = true
}

// takeInstall reports whether the installation fault is armed.
func (e *writeEvents) takeInstall() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.faultInstall {
		return false
	}
	e.faultInstall = false
	return true
}

// armDirSync makes the next directory sync fail.
func (e *writeEvents) armDirSync() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faultDirSync = true
}

// takeDirSync reports whether the directory sync fault is armed.
func (e *writeEvents) takeDirSync() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.faultDirSync {
		return false
	}
	e.faultDirSync = false
	return true
}

// armRace makes the double create the target name right before the
// installation, so the installation meets a file that appeared after the
// comparison.
func (e *writeEvents) armRace() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faultRace = true
}

// takeRace reports whether the race fault is armed.
func (e *writeEvents) takeRace() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.faultRace {
		return false
	}
	e.faultRace = false
	return true
}

// armSwap makes the double replace the installed name with another file
// right after the installation.
func (e *writeEvents) armSwap() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faultSwap = true
}

// takeSwap reports whether the swap fault is armed.
func (e *writeEvents) takeSwap() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.faultSwap {
		return false
	}
	e.faultSwap = false
	return true
}

// armLogWrite makes the next write of the log fail.
func (e *writeEvents) armLogWrite() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faultLog = true
}

// takeLogWrite reports whether the log write fault is armed.
func (e *writeEvents) takeLogWrite() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.faultLog {
		return false
	}
	e.faultLog = false
	return true
}

// has reports whether an event happened.
func (e *writeEvents) has(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.events[name]
}

// count returns how often an event happened.
func (e *writeEvents) count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0
	for _, seen := range e.order {
		if seen == name {
			total++
		}
	}
	return total
}

// hasPrefix reports whether an event whose name starts with the prefix
// happened.
func (e *writeEvents) hasPrefix(prefix string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for name := range e.events {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// beforePrefix reports whether an event with the first prefix happened
// before an event with the second one.
func (e *writeEvents) beforePrefix(first, second string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	firstAt, secondAt := -1, -1
	for i, seen := range e.order {
		if strings.HasPrefix(seen, first) && firstAt < 0 {
			firstAt = i
		}
		if strings.HasPrefix(seen, second) && secondAt < 0 {
			secondAt = i
		}
	}
	return firstAt >= 0 && secondAt >= 0 && firstAt < secondAt
}

// beforeLast reports whether an event happened before the last occurrence
// of the second one.
func (e *writeEvents) beforeLast(first, second string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	firstAt, lastAt := -1, -1
	for i, seen := range e.order {
		if seen == first && firstAt < 0 {
			firstAt = i
		}
		if seen == second {
			lastAt = i
		}
	}
	return firstAt >= 0 && lastAt >= 0 && firstAt < lastAt
}
