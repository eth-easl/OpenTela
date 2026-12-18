package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"opentela/internal/common"
)

// A restarted node can stay missing from its peers' node tables (#73).
//
// Every start begins with an empty CRDT store: cleanslate defaults to true,
// and a graceful shutdown wipes the store as well. A new CRDT write gets
// priority "local max height + 1", so the first records a restarted node
// publishes about itself get priority 1, 2, ... Its peers still hold the
// record of its previous run (after a graceful stop, the LEFT announcement)
// at a higher priority, and go-ds-crdt keeps the higher-priority value
// without calling the PutHook. The restarted node merges that old record a
// few seconds later, which lifts its own height above it, but the PutHook
// skipped our own key, so nothing published the current record again until
// some unrelated write did. Until then peers hid the node (LEFT) or kept
// serving the row of its previous run.
//
// Every record a node publishes about itself carries selfIncarnation (see
// applyLocalRuntimeMetadata). When a record of an earlier incarnation wins in
// our store, we re-announce: having merged it, our next write gets a higher
// priority and wins on every peer. Records of the current incarnation are
// left alone even when another node wrote them, so an eviction of this run
// stays with liveness; records without an incarnation (older versions,
// remote registrations) are left alone too.

// selfIncarnation identifies this run of the process. A variable so tests can
// set it.
var selfIncarnation = newIncarnation()

func newIncarnation() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

var (
	// selfReassertMinInterval bounds how often we re-announce. A variable so
	// tests can shorten it.
	selfReassertMinInterval = 5 * time.Second

	// reassertSelfHook replaces ReannounceLocalServices in tests. Nil in
	// production. (Not initialised to ReannounceLocalServices: that would be
	// an initialisation cycle through GetCRDTStore's PutHook.)
	reassertSelfHook func()
)

var (
	selfRecordMu       sync.Mutex
	lastSelfReassert   time.Time
	selfReassertQueued bool
)

// onOwnRecordMerged is called from the CRDT PutHook when a value for our own
// key wins in our store, including our own writes.
func onOwnRecordMerged(value []byte) {
	var rec struct {
		Incarnation string `json:"incarnation"`
	}
	if err := json.Unmarshal(value, &rec); err != nil {
		return
	}
	if rec.Incarnation == "" || rec.Incarnation == selfIncarnation {
		return
	}
	self := GetSelf()
	if self.ID == "" {
		return // not registered yet; our first record will outrank it anyway
	}
	if self.Status == LEFT {
		return // shutting down
	}

	selfRecordMu.Lock()
	defer selfRecordMu.Unlock()
	if selfReassertQueued {
		return
	}
	wait := selfReassertMinInterval - time.Since(lastSelfReassert)
	if wait < 0 {
		wait = 0
	}
	selfReassertQueued = true
	common.Logger.Infof("A record from an earlier run of this node (incarnation %.16s) replaced the current one; re-announcing in %s",
		rec.Incarnation, wait)
	time.AfterFunc(wait, func() {
		selfRecordMu.Lock()
		selfReassertQueued = false
		lastSelfReassert = time.Now()
		hook := reassertSelfHook
		selfRecordMu.Unlock()
		if GetSelf().Status == LEFT {
			return
		}
		if hook != nil {
			hook()
			return
		}
		ReannounceLocalServices()
	})
}
