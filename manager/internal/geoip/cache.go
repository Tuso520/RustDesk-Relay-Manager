package geoip

import (
	"container/list"
	"net/netip"
	"sync"
	"time"
)

type cacheEntry struct {
	key     netip.Addr
	country string
	expires time.Time
}

// CacheStats is a snapshot of cache counters.
type CacheStats struct {
	Size        int     `json:"size"`
	Capacity    int     `json:"capacity"`
	Hits        uint64  `json:"hits"`
	Misses      uint64  `json:"misses"`
	Evictions   uint64  `json:"evictions"`
	Expirations uint64  `json:"expirations"`
	HitRate     float64 `json:"hit_rate"`
	TTLSeconds  int     `json:"ttl_seconds"`
}

// Cache is a bounded LRU cache with per-entry TTL for GeoIP lookup results.
type Cache struct {
	mu          sync.Mutex
	capacity    int
	ttl         time.Duration
	ll          *list.List
	items       map[netip.Addr]*list.Element
	hits        uint64
	misses      uint64
	evictions   uint64
	expirations uint64
}

// NewCache creates a cache with the given capacity (entries) and TTL.
func NewCache(capacity int, ttl time.Duration) *Cache {
	if capacity < 1 {
		capacity = 1
	}
	return &Cache{
		capacity: capacity,
		ttl:      ttl,
		ll:       list.New(),
		items:    make(map[netip.Addr]*list.Element, capacity),
	}
}

// Get returns a cached lookup result. Negative results are cached as empty strings.
func (c *Cache) Get(addr netip.Addr) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[addr]
	if !ok {
		c.misses++
		return "", false
	}
	e := el.Value.(*cacheEntry)
	if time.Now().After(e.expires) {
		c.ll.Remove(el)
		delete(c.items, addr)
		c.expirations++
		c.misses++
		return "", false
	}
	c.ll.MoveToFront(el)
	c.hits++
	return e.country, true
}

// Put stores a lookup result, evicting the least recently used entry when full.
func (c *Cache) Put(addr netip.Addr, country string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[addr]; ok {
		e := el.Value.(*cacheEntry)
		e.country = country
		e.expires = time.Now().Add(c.ttl)
		c.ll.MoveToFront(el)
		return
	}
	for c.ll.Len() >= c.capacity {
		back := c.ll.Back()
		if back == nil {
			break
		}
		e := back.Value.(*cacheEntry)
		c.ll.Remove(back)
		delete(c.items, e.key)
		c.evictions++
	}
	el := c.ll.PushFront(&cacheEntry{key: addr, country: country, expires: time.Now().Add(c.ttl)})
	c.items[addr] = el
}

// Purge clears all cached entries (used when the database or overrides change).
func (c *Cache) Purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[netip.Addr]*list.Element, c.capacity)
}

// SetTTL updates the TTL applied to new entries.
func (c *Cache) SetTTL(ttl time.Duration) {
	c.mu.Lock()
	c.ttl = ttl
	c.mu.Unlock()
}

// Stats returns a snapshot of cache counters.
func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := c.hits + c.misses
	rate := 0.0
	if total > 0 {
		rate = float64(c.hits) / float64(total)
	}
	return CacheStats{
		Size: c.ll.Len(), Capacity: c.capacity,
		Hits: c.hits, Misses: c.misses, Evictions: c.evictions, Expirations: c.expirations,
		HitRate: rate, TTLSeconds: int(c.ttl.Seconds()),
	}
}
