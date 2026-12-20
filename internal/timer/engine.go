package timer

import (
	"context"
	"sync"
	"time"

	"blinky/internal/core"
)

type engine struct {
	mu        sync.RWMutex
	state     core.State
	prevState core.State
	remaining time.Duration
	cfg       core.Config
	detector  core.ActivityDetector

	timer   *time.Timer
	timerCh <-chan time.Time

	subsMu sync.Mutex
	subs   []chan<- core.State

	pausedUntil time.Time
	paused      bool

	shortBreakCounter int
	isLongBreak       bool

	events chan core.BreakEvent
}

func NewEngine(cfg core.Config, det core.ActivityDetector) core.TimerEngine {
	return &engine{
		cfg:       cfg,
		detector:  det,
		state:     core.StateWorking,
		prevState: core.StateWorking,
		events:    make(chan core.BreakEvent, 16),
	}
}

func (e *engine) Events() <-chan core.BreakEvent { return e.events }

func (e *engine) emitEvent(kind string, d time.Duration) {
	select {
	case e.events <- core.BreakEvent{Kind: kind, Duration: d}:
	default:
	}
}

func (e *engine) Start(ctx context.Context) error {
	e.mu.Lock()
	e.enterWorkingLocked()
	e.mu.Unlock()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			e.stopTimer()
			return ctx.Err()
		case <-ticker.C:
			e.tick()
		case <-e.timerCh:
			e.onTimerFired()
		}
	}
}

func (e *engine) tick() {
	e.mu.Lock()
	defer e.mu.Unlock()

	idle, idleErr := e.detector.IsUserIdle(e.cfg.AFKThreshold)
	afk := idleErr == nil && idle

	// Пауза: либо по таймеру, либо бессрочная (AFK или ручная Pause(0)).
	if e.paused {
		if !e.pausedUntil.IsZero() {
			if time.Now().After(e.pausedUntil) {
				e.resumeLocked()
			}
			return
		}
		// Бессрочная пауза: авто-возврат когда пользователь вернулся.
		if !afk {
			e.resumeLocked()
		}
		return
	}

	// AFK во время работы: сбрасываем таймер на полный интервал и уходим в паузу.
	if afk && e.state == core.StateWorking {
		e.remaining = e.cfg.WorkDuration
		e.enterPausedLocked(0)
		return
	}

	e.remaining -= time.Second
	if e.remaining < 0 {
		e.remaining = 0
	}
}

func (e *engine) onTimerFired() {
	e.mu.Lock()
	defer e.mu.Unlock()

	switch e.state {
	case core.StateWorking:
		e.enterPreBreakLocked()
	case core.StatePreBreak:
		e.enterBreakLocked(e.nextBreakDurationLocked())
	case core.StateBreak:
		e.emitEvent("complete", 0)
		e.enterWorkingLocked()
	}
}

func (e *engine) enterWorkingLocked() {
	e.state = core.StateWorking
	e.remaining = e.cfg.WorkDuration
	e.isLongBreak = false
	e.paused = false
	e.pausedUntil = time.Time{}
	e.resetTimerLocked(e.remaining)
	e.notifyLocked()
}

func (e *engine) enterPreBreakLocked() {
	e.state = core.StatePreBreak
	e.remaining = e.cfg.PreBreakDuration
	e.resetTimerLocked(e.remaining)
	e.notifyLocked()
}

func (e *engine) enterBreakLocked(d time.Duration) {
	e.state = core.StateBreak
	e.remaining = d
	e.isLongBreak = d >= e.cfg.LongBreakDuration && e.cfg.LongBreakDuration > 0
	e.resetTimerLocked(e.remaining)
	e.notifyLocked()
}

func (e *engine) enterPausedLocked(d time.Duration) {
	if e.state != core.StatePaused {
		e.prevState = e.state
	}
	e.state = core.StatePaused
	e.paused = true
	if d > 0 {
		e.pausedUntil = time.Now().Add(d)
	} else {
		e.pausedUntil = time.Time{}
	}
	e.stopTimerLocked()
	e.notifyLocked()
}

func (e *engine) resumeLocked() {
	e.state = e.prevState
	e.paused = false
	e.pausedUntil = time.Time{}
	e.resetTimerLocked(e.remaining)
	e.notifyLocked()
}

func (e *engine) nextBreakDurationLocked() time.Duration {
	e.shortBreakCounter++
	if e.cfg.LongBreakEvery > 0 && e.shortBreakCounter >= e.cfg.LongBreakEvery {
		e.shortBreakCounter = 0
		return e.cfg.LongBreakDuration
	}
	return e.cfg.ShortBreakDuration
}

func (e *engine) resetTimerLocked(d time.Duration) {
	e.stopTimerLocked()
	e.timer = time.NewTimer(d)
	e.timerCh = e.timer.C
}

func (e *engine) stopTimerLocked() {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
		e.timerCh = nil
	}
}

func (e *engine) stopTimer() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopTimerLocked()
}

func (e *engine) Pause(d time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enterPausedLocked(d)
	return nil
}

func (e *engine) Resume() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == core.StatePaused {
		e.resumeLocked()
	}
	return nil
}

func (e *engine) Reset() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enterWorkingLocked()
	return nil
}

func (e *engine) SkipBreak() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == core.StateBreak || e.state == core.StatePreBreak {
		e.emitEvent("skip", 0)
		e.enterWorkingLocked()
	}
	return nil
}

func (e *engine) Snooze(d time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == core.StatePreBreak {
		e.emitEvent("snooze", d)
		e.state = core.StateWorking
		e.remaining = d
		e.resetTimerLocked(d)
		e.notifyLocked()
	}
	return nil
}

func (e *engine) ForceBreak(d time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paused = false
	e.pausedUntil = time.Time{}
	e.enterBreakLocked(d)
	return nil
}

func (e *engine) ForcePreBreak() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paused = false
	e.pausedUntil = time.Time{}
	e.enterPreBreakLocked()
	return nil
}

func (e *engine) State() core.State {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state
}

func (e *engine) IsLongBreak() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.isLongBreak
}

func (e *engine) Remaining() time.Duration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.remaining
}

func (e *engine) Subscribe(ch chan<- core.State) func() {
	e.subsMu.Lock()
	defer e.subsMu.Unlock()
	e.subs = append(e.subs, ch)
	return func() {
		e.subsMu.Lock()
		defer e.subsMu.Unlock()
		for i, s := range e.subs {
			if s == ch {
				e.subs = append(e.subs[:i], e.subs[i+1:]...)
				break
			}
		}
	}
}

func (e *engine) notifyLocked() {
	e.subsMu.Lock()
	defer e.subsMu.Unlock()
	for _, ch := range e.subs {
		select {
		case ch <- e.state:
		default:
		}
	}
}
