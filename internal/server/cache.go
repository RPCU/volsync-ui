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

// get waits for an up-to-date list.
func (c *cache) get(ctx context.Context, repo string, lastSync *time.Time) ([]backup.Snapshot, error) {
	c.peek(repo, lastSync)
	c.mu.Lock()
	e := c.repos[repo]
	wait := e.loading
	c.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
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
		e.loading = nil
		e.at, e.err = started, err
		if err == nil {
			e.list = list
		}
	}()
}
