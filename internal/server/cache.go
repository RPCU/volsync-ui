package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

const (
	// Someone may also change a repository with restic directly.
	cacheTTL    = 15 * time.Minute
	retryAfter  = time.Minute
	readTimeout = 2 * time.Minute
	warmEvery   = 5 * time.Minute
)

// cache remembers each volume's backups: listing them takes restic a second or
// two per repository.
type cache struct {
	store backup.Store
	log   *slog.Logger
	mu    sync.Mutex
	repos map[string]*entry
}

type entry struct {
	list    []backup.Snapshot
	err     error
	at      time.Time
	loading chan struct{} // closed when the current load ends, nil when idle
	loaded  chan struct{} // the load that list, err and at come from
	stale   bool
}

func newCache(store backup.Store, log *slog.Logger) *cache {
	return &cache{store: store, log: log, repos: map[string]*entry{}}
}

// peek returns what is known now and refreshes in the background when a backup
// ended since, or when it is old. ok is false until the first load ends.
func (c *cache) peek(repo string, lastSync *time.Time) (list []backup.Snapshot, ok bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.repos[repo]
	if e == nil {
		e = &entry{}
		c.repos[repo] = e
	}
	ttl := cacheTTL
	if e.err != nil {
		ttl = retryAfter
	}
	if e.stale || time.Since(e.at) > ttl || (lastSync != nil && lastSync.After(e.at)) {
		c.load(repo, e)
	}
	return e.list, !e.at.IsZero(), e.err
}

// warm loads what was never read, or changed since. Unlike peek it leaves an old
// list alone: nobody may be looking, and each load costs the storage a read.
func (c *cache) warm(repo string, lastSync *time.Time) {
	c.mu.Lock()
	e := c.repos[repo]
	fresh := e != nil && !e.stale && e.err == nil && !e.at.IsZero() && (lastSync == nil || !lastSync.After(e.at))
	c.mu.Unlock()
	if !fresh {
		c.peek(repo, lastSync)
	}
}

// get waits for an up-to-date list.
func (c *cache) get(ctx context.Context, repo string, lastSync *time.Time) ([]backup.Snapshot, error) {
	c.peek(repo, lastSync)
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.repos[repo]
	for wait := e.loading; wait != nil; {
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		c.mu.Lock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e.loaded == wait {
			break
		}
		wait = e.loading // a newer load took over
	}
	return e.list, e.err
}

// invalidate makes the next read load again, even if a load is running: that
// one may have started before the change.
func (c *cache) invalidate(repo string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.repos[repo]; e != nil {
		e.stale = true
	}
}

// load runs with c.mu held.
func (c *cache) load(repo string, e *entry) {
	if e.loading != nil && !e.stale {
		return
	}
	e.stale = false
	done := make(chan struct{})
	e.loading = done
	started := time.Now()
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		list, err := c.store.Snapshots(ctx, repo)
		if err != nil {
			c.log.Warn("list backups", "repository", repo, "error", err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.loading != done {
			return // a newer load took over
		}
		e.loading, e.loaded = nil, done
		e.at, e.err = started, err
		if err == nil {
			e.list = list
		}
	}()
}
