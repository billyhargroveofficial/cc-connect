package core

import (
	"context"
	"sync"
	"time"
)

type livePoolEntry struct {
	key      string
	busy     bool
	evicting bool
	pinned   bool
	lastUsed time.Time
	evict    func() bool
}

// LiveSessionPool bounds the total number of concurrent live agent sessions
// across all engines in the process. When the cap is reached, it evicts the
// least-recently-used idle (non-pinned) session, or queues callers FIFO until a
// slot becomes idle or is released.
type LiveSessionPool struct {
	mu      sync.Mutex
	limit   int
	entries map[string]*livePoolEntry
	waiters []chan struct{}
}

// NewLiveSessionPool creates a process-global live session pool.
// limit <= 0 disables the cap.
func NewLiveSessionPool(limit int) *LiveSessionPool {
	return &LiveSessionPool{
		limit:   limit,
		entries: make(map[string]*livePoolEntry),
	}
}

// Limit returns the configured maximum number of live agent sessions (<= 0 means unlimited).
func (p *LiveSessionPool) Limit() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

// SetLimit updates the pool cap and wakes queued callers if capacity opened.
func (p *LiveSessionPool) SetLimit(limit int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	old := p.limit
	p.limit = limit
	if limit <= 0 || limit > old {
		p.wakeAllWaitersLocked()
	}
	p.mu.Unlock()
}

// Count returns the current number of tracked live agent sessions.
func (p *LiveSessionPool) Count() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// Acquire reserves a slot for key, evicting an idle LRU session if needed or
// waiting FIFO when all non-pinned slots are busy. Pinned sessions never
// deadlock even if all existing slots are busy.
func (p *LiveSessionPool) Acquire(ctx context.Context, key string, pinned bool, evict func() bool) error {
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		p.mu.Lock()
		if p.limit <= 0 {
			p.mu.Unlock()
			return nil
		}

		if ent, ok := p.entries[key]; ok {
			if !ent.evicting {
				ent.busy = true
				ent.pinned = pinned
				ent.lastUsed = time.Now()
				if evict != nil {
					ent.evict = evict
				}
				p.mu.Unlock()
				return nil
			}
			// Same key is currently being evicted; wait for eviction to complete.
		} else if len(p.entries) < p.limit {
			p.entries[key] = &livePoolEntry{
				key:      key,
				busy:     true,
				pinned:   pinned,
				lastUsed: time.Now(),
				evict:    evict,
			}
			p.mu.Unlock()
			return nil
		} else {
			// Look for the least-recently-used idle, non-pinned victim.
			var victimKey string
			var victim *livePoolEntry
			for k, ent := range p.entries {
				if ent.busy || ent.evicting || ent.pinned || ent.evict == nil {
					continue
				}
				if victim == nil || ent.lastUsed.Before(victim.lastUsed) {
					victim = ent
					victimKey = k
				}
			}

			if victim != nil {
				victim.busy = true
				victim.evicting = true
				victimEvict := victim.evict
				p.mu.Unlock()

				evicted := victimEvict()

				p.mu.Lock()
				if cur, ok := p.entries[victimKey]; ok && cur == victim {
					cur.evicting = false
					if evicted {
						delete(p.entries, victimKey)
					} else {
						cur.busy = false
					}
				}
				if evicted {
					if _, exists := p.entries[key]; !exists && (len(p.entries) < p.limit || pinned) {
						p.entries[key] = &livePoolEntry{
							key:      key,
							busy:     true,
							pinned:   pinned,
							lastUsed: time.Now(),
							evict:    evict,
						}
						p.mu.Unlock()
						return nil
					}
					p.mu.Unlock()
					continue
				}
				p.popWaiterLocked()
				p.mu.Unlock()
				// Re-acquire after failed eviction (e.g. victim became busy).
				if pinned {
					p.mu.Lock()
					p.entries[key] = &livePoolEntry{
						key:      key,
						busy:     true,
						pinned:   true,
						lastUsed: time.Now(),
						evict:    evict,
					}
					p.mu.Unlock()
					return nil
				}
			} else if pinned {
				p.entries[key] = &livePoolEntry{
					key:      key,
					busy:     true,
					pinned:   true,
					lastUsed: time.Now(),
					evict:    evict,
				}
				p.mu.Unlock()
				return nil
			}
		}

		waitCh := make(chan struct{})
		p.waiters = append(p.waiters, waitCh)
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			p.removeWaiter(waitCh)
			return ctx.Err()
		case <-waitCh:
		}
	}
}

// MarkIdle marks key as idle so it can be evicted if another session needs a
// slot, and wakes the next FIFO waiter if any.
func (p *LiveSessionPool) MarkIdle(key string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if ent, ok := p.entries[key]; ok {
		ent.busy = false
		ent.lastUsed = time.Now()
	}
	p.popWaiterLocked()
	p.mu.Unlock()
}

// Release removes key from the pool and wakes the next FIFO waiter if any.
func (p *LiveSessionPool) Release(key string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.entries, key)
	p.popWaiterLocked()
	p.mu.Unlock()
}

func (p *LiveSessionPool) popWaiterLocked() {
	if len(p.waiters) == 0 {
		return
	}
	ch := p.waiters[0]
	p.waiters = p.waiters[1:]
	close(ch)
}

func (p *LiveSessionPool) wakeAllWaitersLocked() {
	for _, ch := range p.waiters {
		close(ch)
	}
	p.waiters = nil
}

func (p *LiveSessionPool) removeWaiter(target chan struct{}) {
	p.mu.Lock()
	found := false
	for i, ch := range p.waiters {
		if ch == target {
			p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
			found = true
			break
		}
	}
	if !found {
		// target was already popped and closed while our select picked ctx.Done();
		// pass the wakeup baton to the next FIFO waiter to prevent lost wakeups.
		p.popWaiterLocked()
	}
	p.mu.Unlock()
}
