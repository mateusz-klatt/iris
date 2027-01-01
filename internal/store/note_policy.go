package store

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const noteDayMS = int64(24 * time.Hour / time.Millisecond)

// NoteLimits controls the two bounds on note history. At startup a zero
// field keeps the corresponding stored limit.
type NoteLimits struct {
	Days, Versions int
}

type noteRuntime struct {
	enabled atomic.Bool

	clockMu     sync.Mutex
	observedMS  int64
	hasObserved bool
}

// NotesEnabled reports the switch for this start. Each request still checks
// its own access, scope and the durable policy in its transaction.
func (s *Store) NotesEnabled() bool { return s.notes.enabled.Load() }

type notePolicy struct {
	NoteLimits
	dayMS, cutoffMS, countGeneration int64
	countPending, recoveryPending    bool
}

func (t *transaction) notePolicy() (notePolicy, error) {
	var p notePolicy
	err := t.row(`SELECT age_days,recent_limit,committed_day_ms,age_cutoff_ms,
 count_generation,count_pending,recovery_pending FROM NotePolicy WHERE id=1`).Scan(
		&p.Days, &p.Versions, &p.dayMS, &p.cutoffMS, &p.countGeneration, &p.countPending, &p.recoveryPending)
	return p, err
}

// EnableNotes applies startup wishes before serving and returns the actual
// limits so the caller can report deferred changes. Restore recovery freezes
// the whole policy. A pending count sweep freezes just the version limit.
func (s *Store) EnableNotes(ctx context.Context, wish NoteLimits) (NoteLimits, error) {
	if wish.Days < 0 || wish.Days > 30 || wish.Versions < 0 || wish.Versions > 100 {
		return NoteLimits{}, fail("bad_request", "note limits must be 1–30 days and 1–100 versions, or zero to keep the stored limit")
	}
	var p notePolicy
	err := s.transact(ctx, "note_policy", func(t *transaction) error {
		var err error
		p, err = t.notePolicy()
		if err != nil || p.recoveryPending {
			return err
		}
		if wish.Days == 0 {
			wish.Days = p.Days
		}
		if wish.Versions == 0 || p.countPending {
			wish.Versions = p.Versions
		}
		if wish == p.NoteLimits {
			return nil
		}
		if wish.Days < p.Days {
			p.cutoffMS = max(p.cutoffMS, p.dayMS-int64(wish.Days)*noteDayMS)
		}
		if wish.Versions < p.Versions {
			p.countGeneration++
			p.countPending = true
		}
		p.NoteLimits = wish
		_, err = t.execQuiet(`UPDATE NotePolicy SET age_days=?,recent_limit=?,age_cutoff_ms=?,
 count_generation=?,count_pending=? WHERE id=1`, p.Days, p.Versions, p.cutoffMS, p.countGeneration, p.countPending)
		return err
	})
	if err != nil {
		return NoteLimits{}, err
	}
	// A clock observed before restore review could otherwise advance the
	// cutoff after recovery, even if the operator corrected it meanwhile.
	if !p.recoveryPending {
		s.noteNow(p.dayMS)
	}
	s.notes.enabled.Store(true)
	return p.NoteLimits, nil
}

// Even a refused request can observe a new UTC day. Remember it across
// readers and writers until restart. Only maintenance commits a new day.
func (s *Store) noteNow(dayMS int64) int64 {
	n := &s.notes
	n.clockMu.Lock()
	defer n.clockMu.Unlock()
	now := max(s.clock.Now().UnixMilli(), dayMS)
	if !n.hasObserved || now > n.observedMS {
		n.observedMS, n.hasObserved = now, true
	}
	return n.observedMS
}

// Call after authorization and scope checks in the read snapshot and again
// in the writer. Deletion and narrowing access bypass this clock gate.
func (t *transaction) noteWindow() (noteWindow, error) {
	p, err := t.notePolicy()
	if err != nil {
		return noteWindow{}, err
	}
	// A new scope can be open before an operator has verified the restored
	// policy. Waiting for the next maintenance pass cannot resolve that.
	if p.recoveryPending {
		return noteWindow{}, &Error{"scope_closed", "an operator must verify the restored note policy", map[string]any{"reason": "recovery_pending"}}
	}
	now := t.s.noteNow(p.dayMS)
	if now >= p.dayMS+noteDayMS {
		return noteWindow{}, fail("temporarily_unavailable", "note policy is awaiting maintenance")
	}
	return noteWindow{observedMS: now, cutoffMS: p.cutoffMS, countGeneration: p.countGeneration, limit: p.Versions}, nil
}
