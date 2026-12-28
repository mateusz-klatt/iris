package store

import (
	"testing"
	"time"
)

func reserve(r Request, key, name string) Request {
	r.Key, r.Resource = key, name
	return r
}

// makeResource reserves a name that doesn't exist yet.
func makeResource(r Request, key, name string) Request {
	r = reserve(r, key, name)
	r.New = true
	return r
}

func TestAResourceIsReservedAcrossProjects(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := session(t, s, 1)
	elsewhere, _ := outsideSession(t, s, "other", "o", "/tmp/work")
	out := call(t, s, "claim_resource", makeResource(holder, "k1", "Home/Heavy"))
	ends := clock.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if out["resource"] != "home/heavy" || out["new"] != true || out["expires_at"] != ends || out["fence"] == nil || out["token"] == nil {
		t.Fatal(out)
	}
	expectError(t, s, "claim_resource", reserve(elsewhere, "e1", "home/heavy"), "conflict")
	call(t, s, "release", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Fence: number(out["fence"])})
	if woken(t, s, elsewhere) != 1 {
		t.Fatal("the session that waited wasn't woken")
	}
	if got := call(t, s, "claim_resource", reserve(elsewhere, "e2", "home/heavy")); got["new"] != nil || got["fence"] == nil {
		t.Fatal(got)
	}
}
