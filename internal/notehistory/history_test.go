package notehistory

import (
	"slices"
	"testing"
)

func TestEffectiveNow(t *testing.T) {
	for _, tc := range []struct {
		name               string
		observed, floor    int64
		lastRecorded, want int64
	}{
		{name: "advance", observed: 30, floor: 10, lastRecorded: 20, want: 30},
		{name: "clock rollback", observed: 17, floor: 10, lastRecorded: 20, want: 20},
		{name: "floor ahead of head", observed: 17, floor: 25, lastRecorded: 20, want: 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveNow(tc.observed, tc.floor, tc.lastRecorded); got != tc.want {
				t.Fatalf("effective time = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFloor(t *testing.T) {
	newest := []Revision{
		{Sequence: 3, RecordedMS: 30, ValidFromMS: 30},
		{Sequence: 2, RecordedMS: 20, ValidFromMS: 20},
		{Sequence: 1, RecordedMS: 10, ValidFromMS: 10},
	}
	for _, tc := range []struct {
		name        string
		rows        []Revision
		stored, age int64
		limit       int
		want        int64
	}{
		{name: "empty history", age: 5, limit: 2, want: 5},
		{name: "exact limit", rows: newest[:2], age: 5, limit: 2, want: 5},
		{name: "count shortens both times", rows: newest, age: 5, limit: 2, want: 10},
		{name: "age before pruning", rows: newest, age: 25, limit: 2, want: 25},
		{name: "higher limit keeps durable floor", rows: newest, stored: 25, age: 5, limit: 3, want: 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Floor(tc.rows, tc.stored, tc.age, tc.limit); got != tc.want {
				t.Fatalf("floor = %d, want %d", got, tc.want)
			}
		})
	}

	end := int64(20)
	proposed := Revision{Sequence: 4, RecordedMS: 40, ValidFromMS: 10, ValidUntilMS: &end}
	prospective := append([]Revision{proposed}, newest...)
	if got := Floor(prospective, 10, 5, 2); got != 20 {
		t.Fatalf("floor including the proposed correction = %d, want 20", got)
	}
}

func TestSelectUsesBothTimes(t *testing.T) {
	end := int64(16)
	revisions := []Revision{
		{Sequence: 2, RecordedMS: 20, ValidFromMS: 12, ValidUntilMS: &end},
		{Sequence: 1, RecordedMS: 10, ValidFromMS: 10},
	}
	for _, tc := range []struct {
		name         string
		valid, known int64
		sequence     int64
	}{
		{name: "before first fact", valid: 9, known: 20},
		{name: "before recorded correction", valid: 14, known: 19, sequence: 1},
		{name: "inclusive start", valid: 12, known: 20, sequence: 2},
		{name: "exclusive end", valid: 16, known: 20, sequence: 1},
		{name: "before any recording", valid: 14, known: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Select(revisions, tc.valid, tc.known)
			if ok != (tc.sequence != 0) || got.Sequence != tc.sequence {
				t.Fatalf("selection = (%+v, %v), want sequence %d", got, ok, tc.sequence)
			}
		})
	}
}

func TestRetainPreservesTheBoundaryWinner(t *testing.T) {
	revisions := []Revision{
		{Sequence: 4, RecordedMS: 30, ValidFromMS: 30},
		{Sequence: 3, RecordedMS: 20, ValidFromMS: 20}, // a withdrawal
		{Sequence: 2, RecordedMS: 20, ValidFromMS: 20},
		{Sequence: 1, RecordedMS: 10, ValidFromMS: 10},
	}
	floor := Floor(revisions, 0, 0, 2)
	if floor != 20 {
		t.Fatalf("floor = %d, want 20", floor)
	}
	compact := Retain(revisions, floor)
	if !slices.Equal(compact, revisions[:2]) {
		t.Fatalf("retained revisions = %+v, want the two latest including the withdrawal", compact)
	}
	for _, tc := range []struct{ valid, known, sequence int64 }{
		{30, 20, 3},
		{20, 30, 3},
		{30, 30, 4},
	} {
		got, ok := Select(compact, tc.valid, tc.known)
		if !ok || got.Sequence != tc.sequence {
			t.Errorf("selection at (%d, %d) = (%+v, %v), want sequence %d",
				tc.valid, tc.known, got, ok, tc.sequence)
		}
	}
}

func TestRetainMatchesFullHistory(t *testing.T) {
	end := int64(2)
	correction := Revision{Sequence: 2, RecordedMS: 3, ValidFromMS: 1, ValidUntilMS: &end}
	original := Revision{Sequence: 1, RecordedMS: 0, ValidFromMS: 0}
	tied := Revision{Sequence: 3, RecordedMS: 3, ValidFromMS: 2}
	later := Revision{Sequence: 4, RecordedMS: 4, ValidFromMS: 4}
	for _, tc := range []struct {
		name        string
		revisions   []Revision
		keptAtThree []Revision
	}{
		{name: "open original and finite correction", revisions: []Revision{correction, original}, keptAtThree: []Revision{original}},
		{name: "finite correction alone", revisions: []Revision{correction}},
		{name: "same millisecond", revisions: []Revision{later, tied, correction, original}, keptAtThree: []Revision{later, tied}},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Retain(tc.revisions, 3); !slices.Equal(got, tc.keptAtThree) {
				t.Fatalf("retained at floor 3 = %+v, want %+v", got, tc.keptAtThree)
			}
			for cutoff := int64(0); cutoff <= 5; cutoff++ {
				compact := Retain(tc.revisions, cutoff)
				if got := Retain(compact, cutoff); !slices.Equal(got, compact) {
					t.Fatalf("repeated compaction at %d changed %+v to %+v", cutoff, compact, got)
				}
				for valid := cutoff; valid <= 5; valid++ {
					for known := cutoff; known <= 5; known++ {
						got, ok := Select(compact, valid, known)
						want, wantOK := fullHistoryAt(tc.revisions, valid, known)
						if got != want || ok != wantOK {
							t.Fatalf("at (%d, %d) with floor %d got (%+v, %v), want (%+v, %v)",
								valid, known, cutoff, got, ok, want, wantOK)
						}
					}
				}
			}
		})
	}
}

// fullHistoryAt replays eligible changes from oldest to newest without compacting.
func fullHistoryAt(revisions []Revision, valid, known int64) (Revision, bool) {
	var winner Revision
	found := false
	for i := len(revisions) - 1; i >= 0; i-- {
		revision := revisions[i]
		if revision.RecordedMS > known || revision.ValidFromMS > valid {
			continue
		}
		if revision.ValidUntilMS != nil && *revision.ValidUntilMS <= valid {
			continue
		}
		winner = revision
		found = true
	}
	return winner, found
}
