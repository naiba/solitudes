package router

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// The limits are kept for the whole process: each run takes members of
// its own, or a run again (go test -count) found the lookups of the first.
func TestFollowLookupsAreLimitedPerMember(t *testing.T) {
	memberA, memberB := "member-a-"+uuid.NewString(), "member-b-"+uuid.NewString()
	start := time.Now()
	for i := 0; i < followLookupsPerWindow; i++ {
		if !allowFollowLookup(memberA, start.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("lookup %d refused", i)
		}
	}
	if allowFollowLookup(memberA, start.Add(time.Minute)) {
		t.Fatal("a lookup over the limit was allowed")
	}
	if !allowFollowLookup(memberB, start.Add(time.Minute)) {
		t.Fatal("another member was limited too")
	}
	if !allowFollowLookup(memberA, start.Add(followLookupWindow+time.Minute)) {
		t.Fatal("the limit did not end with its window")
	}
}
