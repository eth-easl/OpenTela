package protocol

import (
	"sync/atomic"
	"testing"
	"time"
)

const (
	testOldRun = "run-1"
	testNowRun = "run-2"
)

// useSelfRecordTestState makes this process incarnation testNowRun, gives it a
// registered self with the given status, a short re-announce interval and a
// counter in place of ReannounceLocalServices. Restored when the test ends.
func useSelfRecordTestState(t *testing.T, interval time.Duration, status string) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	oldSelf, oldIncarnation := GetSelf(), selfIncarnation
	selfRecordMu.Lock()
	oldInterval, oldHook := selfReassertMinInterval, reassertSelfHook
	lastSelfReassert, selfReassertQueued = time.Time{}, false
	selfReassertMinInterval = interval
	reassertSelfHook = func() { calls.Add(1) }
	selfRecordMu.Unlock()
	selfIncarnation = testNowRun
	SetMyselfForTest(Peer{ID: "self", Status: status})
	t.Cleanup(func() {
		// Let a queued re-announce run against the test hook, never against
		// the real ReannounceLocalServices.
		for i := 0; i < 400; i++ {
			selfRecordMu.Lock()
			queued := selfReassertQueued
			selfRecordMu.Unlock()
			if !queued {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		SetMyselfForTest(oldSelf)
		selfIncarnation = oldIncarnation
		selfRecordMu.Lock()
		defer selfRecordMu.Unlock()
		lastSelfReassert, selfReassertQueued = time.Time{}, false
		selfReassertMinInterval, reassertSelfHook = oldInterval, oldHook
	})
	return &calls
}

// waitCalls waits until calls reaches want, then checks it stays there.
func waitCalls(t *testing.T, calls *atomic.Int32, want int32, settle time.Duration) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(settle)
	if got := calls.Load(); got != want {
		t.Fatalf("re-announced %d times, want %d", got, want)
	}
}

func ownRecord(status, incarnation string) []byte {
	return []byte(`{"id":"self","status":"` + status + `","incarnation":"` + incarnation + `"}`)
}

func TestRecordOfEarlierRunTriggersReassert(t *testing.T) {
	calls := useSelfRecordTestState(t, 0, READY)
	onOwnRecordMerged(ownRecord(LEFT, testOldRun)) // our LEFT from before the restart
	waitCalls(t, calls, 1, 50*time.Millisecond)
}

func TestRecordOfCurrentRunDoesNotReassert(t *testing.T) {
	calls := useSelfRecordTestState(t, 0, READY)
	onOwnRecordMerged(ownRecord(READY, testNowRun)) // our own write
	// An eviction of this run written by a head: liveness owns it.
	onOwnRecordMerged([]byte(`{"id":"self","status":"left","evicted_by":"head","incarnation":"` + testNowRun + `"}`))
	waitCalls(t, calls, 0, 50*time.Millisecond)
}

func TestRecordWithoutIncarnationDoesNotReassert(t *testing.T) {
	calls := useSelfRecordTestState(t, 0, READY)
	onOwnRecordMerged([]byte(`{"id":"self","status":"left"}`))                 // older version
	onOwnRecordMerged([]byte(`{"id":"self","role":["relay"],"service":null}`)) // remote registration
	onOwnRecordMerged([]byte(`not json`))
	waitCalls(t, calls, 0, 50*time.Millisecond)
}

func TestNoReassertBeforeRegistration(t *testing.T) {
	calls := useSelfRecordTestState(t, 0, PENDING)
	SetMyselfForTest(Peer{}) // InitializeMyself has not run yet
	onOwnRecordMerged(ownRecord(LEFT, testOldRun))
	waitCalls(t, calls, 0, 50*time.Millisecond)
}

func TestNoReassertWhileLeaving(t *testing.T) {
	calls := useSelfRecordTestState(t, 0, LEFT)
	onOwnRecordMerged(ownRecord(READY, testOldRun))
	waitCalls(t, calls, 0, 50*time.Millisecond)
}

func TestQueuedReassertSkippedOnceLeaving(t *testing.T) {
	interval := 200 * time.Millisecond
	calls := useSelfRecordTestState(t, interval, READY)
	selfRecordMu.Lock()
	lastSelfReassert = time.Now() // a re-announce just ran: the next one waits
	selfRecordMu.Unlock()

	onOwnRecordMerged(ownRecord(LEFT, testOldRun)) // queued
	SetMyselfForTest(Peer{ID: "self", Status: LEFT})
	waitCalls(t, calls, 0, 2*interval)
}

func TestReassertIsRateLimited(t *testing.T) {
	interval := 200 * time.Millisecond
	calls := useSelfRecordTestState(t, interval, READY)

	onOwnRecordMerged(ownRecord(LEFT, testOldRun)) // runs at once
	waitCalls(t, calls, 1, 0)
	onOwnRecordMerged(ownRecord(READY, testOldRun)) // queued until the interval has passed
	onOwnRecordMerged(ownRecord(LEFT, "run-0"))     // already queued: dropped
	time.Sleep(interval / 2)
	if got := calls.Load(); got != 1 {
		t.Fatalf("re-announced %d times within the interval, want 1", got)
	}
	waitCalls(t, calls, 2, interval)
}

func TestSelfRecordsCarryIncarnation(t *testing.T) {
	useSelfRecordTestState(t, 0, READY)
	p := Peer{ID: "self", Incarnation: "set-by-caller"} // e.g. a POST /v1/dnt/_node body
	applyLocalRuntimeMetadata(&p)
	if p.Incarnation != testNowRun {
		t.Fatalf("incarnation = %q, want %q", p.Incarnation, testNowRun)
	}
}

func TestIncarnationsDiffer(t *testing.T) {
	a, b := newIncarnation(), newIncarnation()
	if a == "" || a == b {
		t.Fatalf("newIncarnation gave %q and %q", a, b)
	}
}
