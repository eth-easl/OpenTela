package scion

import (
	"context"
	"sync"
	"time"

	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/snet"

	"opentela/internal/common"
)

// pathCache caches SCION paths from the daemon (via an snet.PathQuerier) so
// that dials do not hammer sciond with path requests, while still refreshing
// before paths expire and reacting to revocations.
type pathCache struct {
	querier snet.PathQuerier
	local   addr.IA
	ttl     time.Duration

	mx      sync.Mutex
	entries map[addr.IA]pathEntry
}

type pathEntry struct {
	paths   []snet.Path
	fetched time.Time
}

func newPathCache(querier snet.PathQuerier, local addr.IA, ttl time.Duration) *pathCache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &pathCache{
		querier: querier,
		local:   local,
		ttl:     ttl,
		entries: make(map[addr.IA]pathEntry),
	}
}

// route returns a path toward dst. For the local AS it returns (nil, nil):
// no path segment is required. An empty, non-nil slice signals that no path
// is currently available.
func (c *pathCache) route(ctx context.Context, dst addr.IA) (snet.Path, error) {
	if dst.Equal(c.local) {
		return nil, nil
	}

	c.mx.Lock()
	entry, ok := c.entries[dst]
	if ok && time.Since(entry.fetched) < c.ttl && len(entry.paths) > 0 {
		c.mx.Unlock()
		return entry.paths[0], nil
	}
	c.mx.Unlock()

	paths, err := c.querier.Query(ctx, dst)
	if err != nil {
		return nil, err
	}

	c.mx.Lock()
	c.entries[dst] = pathEntry{paths: paths, fetched: time.Now()}
	c.mx.Unlock()

	if len(paths) == 0 {
		return nil, nil
	}
	return paths[0], nil
}

// invalidate drops all cached paths. Revocation messages identify the failed
// interface, not the destination AS; a coarse full invalidation keeps the
// first version simple and correct (paths are cheap to re-fetch).
func (c *pathCache) invalidate() {
	c.mx.Lock()
	c.entries = make(map[addr.IA]pathEntry)
	c.mx.Unlock()
	common.Logger.Debugf("scion: path cache invalidated after revocation")
}
