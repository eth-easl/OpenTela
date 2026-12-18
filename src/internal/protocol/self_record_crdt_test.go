package protocol

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	crdt "opentela/internal/protocol/go-ds-crdt"

	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
)

// Regression tests for #73: a restarted node's row can stay lost on its
// peers. They replay the restart with real go-ds-crdt stores in memory: a
// shared block store stands in for bitswap, testHub for pubsub.

// testHub is an in-memory pubsub: a broadcast reaches every other member.
type testHub struct {
	mu      sync.Mutex
	members map[*hubMember]struct{}
}

type hubMember struct {
	hub *testHub
	in  chan []byte
}

func newTestHub() *testHub { return &testHub{members: map[*hubMember]struct{}{}} }

func (h *testHub) join() *hubMember {
	m := &hubMember{hub: h, in: make(chan []byte, 256)}
	h.mu.Lock()
	h.members[m] = struct{}{}
	h.mu.Unlock()
	return m
}

func (m *hubMember) leave() {
	m.hub.mu.Lock()
	delete(m.hub.members, m)
	m.hub.mu.Unlock()
}

func (m *hubMember) Broadcast(ctx context.Context, data []byte) error {
	cp := append([]byte(nil), data...)
	m.hub.mu.Lock()
	defer m.hub.mu.Unlock()
	for o := range m.hub.members {
		if o == m {
			continue
		}
		select {
		case o.in <- cp:
		default: // a slow member misses this one; rebroadcasts repeat it
		}
	}
	return nil
}

func (m *hubMember) Next(ctx context.Context) ([]byte, error) {
	select {
	case b := <-m.in:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// newTestReplica starts a CRDT replica with an empty store (as every
// OpenTela start does) on the shared DAG and hub.
func newTestReplica(t *testing.T, dag *MockDAGService, hub *testHub, putHook func(ds.Key, []byte)) (*crdt.Datastore, func()) {
	t.Helper()
	member := hub.join()
	opts := crdt.DefaultOptions()
	opts.RebroadcastInterval = 300 * time.Millisecond
	opts.DAGSyncerTimeout = 10 * time.Second
	opts.PutHook = putHook
	store, err := crdt.New(dssync.MutexWrap(ds.NewMapDatastore()), ds.NewKey("/test-73"), dag, member, opts)
	if err != nil {
		t.Fatalf("crdt.New: %v", err)
	}
	stop := func() {
		member.leave()
		_ = store.Close()
	}
	return store, stop
}

// valueBecomes reports whether store holds want under key within d.
func valueBecomes(store *crdt.Datastore, key ds.Key, want []byte, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if v, err := store.Get(context.Background(), key); err == nil && bytes.Equal(v, want) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// testWorkerKey is the worker's node-table key in these tests.
var testWorkerKey = ds.NewKey("worker-73")

// restartedWorker is the worker after its restart, wired like GetCRDTStore
// wires a real node: the PutHook passes our own key to onOwnRecordMerged,
// and a re-announce publishes current.
type restartedWorker struct {
	store       *crdt.Datastore
	current     []byte
	reannounced atomic.Int32
}

// restartScenario replays #73 up to the restart. Before the restart the
// worker (incarnation testOldRun) publishes a ready record and then its LEFT
// announcement (priority 2), which the head keeps. The restarted worker
// starts from an empty store; with withFix its PutHook answers records of
// earlier runs, without it the PutHook ignores our own key as main did.
func restartScenario(t *testing.T, withFix bool) (head *crdt.Datastore, w *restartedWorker) {
	t.Helper()
	ctx := context.Background()
	dag := NewMockDAGService()
	hub := newTestHub()
	useSelfRecordTestState(t, 0, READY) // this process is the restarted worker, testNowRun

	head, stopHead := newTestReplica(t, dag, hub, nil)
	t.Cleanup(stopHead)

	before, stopBefore := newTestReplica(t, dag, hub, nil)
	if err := before.Put(ctx, testWorkerKey, ownRecord(READY, testOldRun)); err != nil {
		t.Fatal(err)
	}
	if err := before.Put(ctx, testWorkerKey, ownRecord(LEFT, testOldRun)); err != nil {
		t.Fatal(err)
	}
	if !valueBecomes(head, testWorkerKey, ownRecord(LEFT, testOldRun), 5*time.Second) {
		t.Fatal("head never received the LEFT record")
	}
	stopBefore() // the next run starts with an empty store

	w = &restartedWorker{current: ownRecord(READY, testNowRun)}
	ready := make(chan struct{})
	selfRecordMu.Lock()
	reassertSelfHook = func() {
		<-ready
		w.reannounced.Add(1)
		_ = w.store.Put(context.Background(), testWorkerKey, w.current) // what ReannounceLocalServices does
	}
	selfRecordMu.Unlock()
	var hook func(ds.Key, []byte)
	if withFix {
		hook = func(k ds.Key, v []byte) {
			if k.String() == testWorkerKey.String() {
				onOwnRecordMerged(v)
			}
		}
	}
	store, stopWorker := newTestReplica(t, dag, hub, hook)
	t.Cleanup(stopWorker)
	w.store = store
	close(ready)
	return head, w
}

// Documents the bug as it is on main: the restarted record has a lower
// priority, the head drops it, and nothing publishes it again.
func TestRestartedRecordIsDroppedWithoutReassert(t *testing.T) {
	head, w := restartScenario(t, false)
	if err := w.store.Put(context.Background(), testWorkerKey, w.current); err != nil {
		t.Fatal(err)
	}
	if valueBecomes(head, testWorkerKey, w.current, 2*time.Second) {
		t.Fatal("head took the restarted record although its priority was lower; the #73 scenario no longer reproduces")
	}
}

// The fix: the restarted worker merges its old LEFT record, sees that it is
// from an earlier run and re-announces; the new record outranks the old one.
func TestRestartedNodeReassertsItsRecord(t *testing.T) {
	head, w := restartScenario(t, true)
	if err := w.store.Put(context.Background(), testWorkerKey, w.current); err != nil {
		t.Fatal(err)
	}
	if !valueBecomes(head, testWorkerKey, w.current, 10*time.Second) {
		v, _ := head.Get(context.Background(), testWorkerKey)
		t.Fatalf("head still holds %s, want the restarted record %s", v, w.current)
	}
	if n := w.reannounced.Load(); n != 1 {
		t.Fatalf("re-announced %d times, want 1", n)
	}
}

// After the restart has been repaired, a head evicts the current run (as
// liveness does when the relay reports no reservation). The worker must not
// fight that eviction: it belongs to liveness, not to #73.
func TestEvictionOfCurrentRunIsNotAnswered(t *testing.T) {
	head, w := restartScenario(t, true)
	ctx := context.Background()
	if err := w.store.Put(ctx, testWorkerKey, w.current); err != nil {
		t.Fatal(err)
	}
	if !valueBecomes(head, testWorkerKey, w.current, 10*time.Second) {
		t.Fatal("restart was not repaired")
	}
	before := w.reannounced.Load()

	eviction := []byte(`{"id":"self","status":"left","evicted_by":"head","incarnation":"` + testNowRun + `"}`)
	if err := head.Put(ctx, testWorkerKey, eviction); err != nil {
		t.Fatal(err)
	}
	if !valueBecomes(w.store, testWorkerKey, eviction, 5*time.Second) {
		t.Fatal("worker never received the eviction")
	}
	time.Sleep(time.Second)
	if n := w.reannounced.Load(); n != before {
		t.Fatalf("worker re-announced over an eviction of its current run (%d -> %d)", before, n)
	}
	if v, _ := head.Get(ctx, testWorkerKey); !bytes.Equal(v, eviction) {
		t.Fatalf("head holds %s, want the eviction to stand", v)
	}
}
