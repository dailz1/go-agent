package codemode

import (
	"sync"
	"time"
)

// joinGroup exposes exact Add/Done totals when host test events are enabled.
// The stats lock covers the actual group mutation, so a reader after Wait
// cannot see a Done that has only been announced, or miss one just completed.
type joinGroup struct {
	wg    sync.WaitGroup
	stats *joinStats
}

type joinStats struct {
	mu          sync.Mutex
	added, done int
}

func (g *joinGroup) Add(n int) {
	if s := g.stats; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.added += n
	}
	g.wg.Add(n)
}

func (g *joinGroup) Done() {
	if s := g.stats; s != nil {
		s.mu.Lock()
		g.wg.Done()
		s.done++
		s.mu.Unlock()
		return
	}
	g.wg.Done()
}

func (g *joinGroup) Wait() { g.wg.Wait() }

func (g *joinGroup) totals() (added, done int) {
	s := g.stats
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.added, s.done
}

type hostClock interface {
	Now() time.Time
	NewTimer(time.Duration) hostTimer
}

type hostTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type hostPoint string

type hostEvents interface {
	Reach(point hostPoint, execID string)
}

type hostRuntime struct {
	Clock  hostClock
	Events hostEvents
}

type systemClock struct{}
type systemTimer struct{ *time.Timer }

func (systemClock) Now() time.Time                     { return time.Now() }
func (systemClock) NewTimer(d time.Duration) hostTimer { return systemTimer{time.NewTimer(d)} }
func (t systemTimer) C() <-chan time.Time              { return t.Timer.C }

func (m *CodeMode) reach(point hostPoint, id string) {
	if m.runtime.Events != nil {
		m.runtime.Events.Reach(point, id)
	}
}

func (m *CodeMode) timer(d time.Duration, point hostPoint, id string) hostTimer {
	t := m.runtime.Clock.NewTimer(d)
	m.reach(point, id)
	return t
}
