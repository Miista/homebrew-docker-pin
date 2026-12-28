package queue

import (
	"testing"
	"time"

	ociversion "github.com/Miista/homebrew-docker-pin/oci/version"
)

var orphanNow = time.Date(2026, 12, 26, 2, 2, 38, 0, time.UTC)

// releasedEntry queues a due patch for a service and releases it, as the
// release job does just before handing it to the applier.
func releasedEntry(t *testing.T, q *Pending, service string) Entry {
	t.Helper()
	e, _ := q.PutEntry(Entry{Service: service, Image: "example.com/" + service, From: "1.0.0", To: "1.0.1",
		Tag: "1.0.1", Kind: ociversion.KindPatch, Auto: AutoPatch,
		ReleaseAt: orphanNow.Add(-time.Minute).Format(time.RFC3339)}, orphanNow.Add(-time.Hour))
	got, ok := q.Release(e, orphanNow)
	if !ok {
		t.Fatalf("%s was not released", service)
	}
	return got
}

func orphanServices(q *Pending) map[string]bool {
	out := map[string]bool{}
	for _, e := range q.Orphans() {
		out[e.Service] = true
	}
	return out
}

// prowlarr, 2026-12-26: released, then duva restarted before applying it.
// Nothing made it due again.
func TestAReleasedEntryNeverAppliedIsAnOrphan(t *testing.T) {
	q := NewPending()
	releasedEntry(t, q, "prowlarr")

	if got := orphanServices(q); !got["prowlarr"] {
		t.Fatalf("orphans = %v, want prowlarr", got)
	}
}

func TestAnAppliedEntryIsNoOrphan(t *testing.T) {
	q := NewPending()
	e := releasedEntry(t, q, "app")
	q.Complete(e, orphanNow.Add(time.Minute))

	if got := orphanServices(q); len(got) != 0 {
		t.Errorf("orphans = %v, want none: it was applied", got)
	}
}

// A failed apply waits for a person; a restart must not try it again.
func TestAFailedApplyIsNoOrphan(t *testing.T) {
	q := NewPending()
	e := releasedEntry(t, q, "app")
	q.Failed(e, "the pull failed", orphanNow.Add(time.Minute))

	if got := orphanServices(q); len(got) != 0 {
		t.Errorf("orphans = %v, want none: its apply failed", got)
	}
	if _, ok := q.ByID(e.ID); !ok {
		t.Error("a failed entry left the queue; it should wait for a person")
	}
}

func TestABlockedApplyIsNoOrphan(t *testing.T) {
	q := NewPending()
	e := releasedEntry(t, q, "app")
	q.MarkBlocked(e, "blocked by a person", orphanNow.Add(time.Minute))

	if got := orphanServices(q); len(got) != 0 {
		t.Errorf("orphans = %v, want none: it was blocked", got)
	}
}

// A hold is retried on a timer like a deferral, and the timer dies with the
// process, so a held entry is unfinished too.
func TestAHeldEntryIsAnOrphan(t *testing.T) {
	q := NewPending()
	e := releasedEntry(t, q, "app")
	q.Held(e, "no room for a snapshot", orphanNow.Add(time.Minute))

	if got := orphanServices(q); !got["app"] {
		t.Errorf("orphans = %v, want app: its retry died with the process", got)
	}
}

func TestAnEntryStillSoakingIsNoOrphan(t *testing.T) {
	q := NewPending()
	q.Put(Entry{Service: "app", Image: "example.com/app", From: "1.0.0", To: "1.0.1",
		Tag: "1.0.1", Kind: ociversion.KindPatch, Auto: AutoPatch,
		ReleaseAt: orphanNow.Add(time.Hour).Format(time.RFC3339)}, orphanNow)

	if got := orphanServices(q); len(got) != 0 {
		t.Errorf("orphans = %v, want none: it is still soaking", got)
	}
}
