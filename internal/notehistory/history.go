// Package notehistory implements the time and retention rules for scoped notes
// in ADR 057. It operates on one note's revision metadata.
package notehistory

// Revision describes when a change was recorded and when it applies. Times are
// UTC milliseconds. A nil ValidUntilMS leaves the interval open.
//
// The functions in this package receive revisions in descending sequence order.
// The store ensures recorded times are nondecreasing as sequences advance and
// validates valid-time intervals before accepting a write.
type Revision struct {
	Sequence     int64
	RecordedMS   int64
	ValidFromMS  int64
	ValidUntilMS *int64
}

// EffectiveNow keeps the assigned time at or above the note's durable floor and
// its last assigned recorded time, including after the latest revision is pruned.
func EffectiveNow(observedMS, floorMS, lastRecordedMS int64) int64 {
	return max(observedMS, floorMS, lastRecordedMS)
}

// Floor returns the shared lower bound for valid and recorded time. The limit
// is the store's positive recent-revision limit. To check a proposed write,
// include its revision at the start of the slice.
func Floor(revisions []Revision, storedFloorMS, ageCutoffMS int64, limit int) int64 {
	floor := max(storedFloorMS, ageCutoffMS)
	if len(revisions) > limit {
		floor = max(floor, revisions[limit].RecordedMS)
	}
	return floor
}

// Select returns the highest-sequence revision recorded by recordedAtMS whose
// half-open interval contains validAtMS. The store checks both query bounds and
// loads the winning revision's content, including whether it is a withdrawal.
func Select(revisions []Revision, validAtMS, recordedAtMS int64) (Revision, bool) {
	for _, revision := range revisions {
		if revision.RecordedMS <= recordedAtMS &&
			revision.ValidFromMS <= validAtMS &&
			(revision.ValidUntilMS == nil || validAtMS < *revision.ValidUntilMS) {
			return revision, true
		}
	}
	return Revision{}, false
}

// Retain returns the revisions above floorMS and the winning revision at the
// boundary, in their original order. The store retains head metadata separately.
func Retain(revisions []Revision, floorMS int64) []Revision {
	retained := make([]Revision, 0, len(revisions))
	for _, revision := range revisions {
		if revision.RecordedMS <= floorMS {
			break
		}
		retained = append(retained, revision)
	}
	if boundary, ok := Select(revisions[len(retained):], floorMS, floorMS); ok {
		retained = append(retained, boundary)
	}
	return retained
}
