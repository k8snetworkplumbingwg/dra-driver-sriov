package preparedstate

import (
	"fmt"
	"sync"
)

// keyedLocks serializes operations for one UID without holding a shared lock
// across host operations or API calls.
type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int // holder plus callers waiting to acquire mu
}

func newKeyedLocks() *keyedLocks {
	return &keyedLocks{entries: make(map[string]*lockEntry)}
}

func (p *keyedLocks) LockKey(uid string) {
	p.mu.Lock()
	entry := p.entries[uid]
	if entry == nil {
		entry = &lockEntry{}
		p.entries[uid] = entry
	}
	entry.refs++
	p.mu.Unlock()

	entry.mu.Lock()
}

func (p *keyedLocks) UnlockKey(uid string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.entries[uid]
	if entry == nil {
		return fmt.Errorf("no lock for UID %q", uid)
	}
	entry.mu.Unlock()
	entry.refs--
	if entry.refs == 0 {
		delete(p.entries, uid)
	}
	return nil
}
