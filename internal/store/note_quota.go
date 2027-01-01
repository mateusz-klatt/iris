package store

import "sync"

// Each authenticated Execution or grant can have six attempts in flight in
// the rolling minute. Keep only the times at which those slots become free.
// The key comes from the store, never from a task name or connection.
const maxNoteWriters = 4096

type noteWriteLimits struct {
	mu    sync.Mutex
	slots map[string][6]int64
}

func (l *noteWriteLimits) charge(clock Clock, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := clock.Tick()
	if l.slots == nil {
		l.slots = make(map[string][6]int64)
	}
	slots, known := l.slots[key]
	if !known && len(l.slots) >= maxNoteWriters {
		// Expired actors require no timer or background goroutine. Never
		// discard an active window to accommodate a different grant.
		for actor, times := range l.slots {
			if times[len(times)-1] <= now {
				delete(l.slots, actor)
			}
		}
		if len(l.slots) >= maxNoteWriters {
			return &Error{"temporarily_unavailable", "note admission is busy", map[string]any{"retry_after_s": 60}}
		}
	}
	if wait := slots[0] - now; wait > 0 {
		// The HTTP adapter expects an int. A slot lasts at most 60 seconds.
		return &Error{"rate_limited", "too many handoff attempts", map[string]any{"retry_after_s": int((wait + 999) / 1000)}}
	}
	copy(slots[:], slots[1:])
	slots[len(slots)-1] = now + 60_000
	l.slots[key] = slots
	return nil
}
