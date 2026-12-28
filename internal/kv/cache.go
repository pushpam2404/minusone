package kv

import (
	"container/list"
	"sync"
)

type blockID struct {
	table uint64
	block int
}

// cache is an LRU over decoded blocks, limited by bytes.
type cache struct {
	mu    sync.Mutex
	limit int
	used  int
	order list.List
	byID  map[blockID]*list.Element
}

type cached struct {
	id    blockID
	items []item
	size  int
}

func newCache(limit int) *cache {
	return &cache{limit: limit, byID: map[blockID]*list.Element{}}
}

func (c *cache) get(id blockID) ([]item, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byID[id]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*cached).items, true
}

func (c *cache) put(id blockID, items []item, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byID[id]; ok {
		return
	}
	c.byID[id] = c.order.PushFront(&cached{id, items, size})
	c.used += size
	for c.used > c.limit && c.order.Len() > 1 {
		old := c.order.Remove(c.order.Back()).(*cached)
		delete(c.byID, old.id)
		c.used -= old.size
	}
}
