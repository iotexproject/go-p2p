package p2p

import (
	lru "github.com/hashicorp/golang-lru"
	"github.com/libp2p/go-libp2p/core"
)

// LRUBlacklist is a blacklist implementation using an LRU cache
type LRUBlacklist struct {
	lru   *lru.Cache
	extra func(core.PeerID) bool
}

// NewLRUBlacklist creates a new LRUBlacklist with capacity cap
func NewLRUBlacklist(cap int) (*LRUBlacklist, error) {
	c, err := lru.New(cap)
	if err != nil {
		return nil, err
	}

	b := &LRUBlacklist{lru: c}
	return b, nil
}

// Purge removes all entries from the LRU cache
func (b *LRUBlacklist) Purge() {
	b.lru.Purge()
}

// Add adds a peer ID
func (b *LRUBlacklist) Add(p core.PeerID) bool {
	b.lru.Add(p, nil)
	return true
}

// Remove removes a peer ID
func (b *LRUBlacklist) Remove(p core.PeerID) {
	b.lru.Remove(p)
}

// RemoveOldest removes the oldest peer ID
func (b *LRUBlacklist) RemoveOldest() {
	b.lru.RemoveOldest()
}

// Contains checks if the peer ID is in LRU or the backing blocklist
func (b *LRUBlacklist) Contains(p core.PeerID) bool {
	if b.extra != nil && b.extra(p) {
		return true
	}
	return b.lru.Contains(p)
}
