package kv

import "sort"

// btree is a copy-on-write B-tree. A node may be changed in place only by the
// transaction that created it (same owner); everyone else copies it first. So a
// snapshot is one pointer, and dropping a transaction is forgetting its root.
//
// Nothing is ever removed: a delete is stored as a tombstone, because it has to
// hide older values in the files below.
type btree struct {
	root  *node
	bytes int
}

type item struct {
	key  string
	val  []byte
	dead bool
}

type node struct {
	owner uint64
	items []item
	kids  []*node
}

const maxItems = 63

func (n *node) mutable(owner uint64) *node {
	if n.owner == owner {
		return n
	}
	c := &node{owner: owner, items: make([]item, len(n.items), maxItems+1)}
	copy(c.items, n.items)
	if n.kids != nil {
		c.kids = make([]*node, len(n.kids), maxItems+2)
		copy(c.kids, n.kids)
	}
	return c
}

func (n *node) find(key string) (int, bool) {
	i := sort.Search(len(n.items), func(i int) bool { return n.items[i].key >= key })
	return i, i < len(n.items) && n.items[i].key == key
}

func (t *btree) get(key string) (item, bool) {
	for n := t.root; n != nil; {
		i, ok := n.find(key)
		if ok {
			return n.items[i], true
		}
		if n.kids == nil {
			break
		}
		n = n.kids[i]
	}
	return item{}, false
}

func (t *btree) set(it item, owner uint64) {
	t.bytes += len(it.key) + len(it.val) + 32
	if t.root == nil {
		t.root = &node{owner: owner, items: append(make([]item, 0, maxItems+1), it)}
		return
	}
	t.root = t.root.mutable(owner)
	t.root.set(it, owner)
	if len(t.root.items) > maxItems {
		mid, right := t.root.split(owner)
		root := &node{owner: owner, items: make([]item, 0, maxItems+1), kids: make([]*node, 0, maxItems+2)}
		root.items = append(root.items, mid)
		root.kids = append(root.kids, t.root, right)
		t.root = root
	}
}

func (n *node) set(it item, owner uint64) {
	i, ok := n.find(it.key)
	if ok {
		n.items[i] = it
		return
	}
	if n.kids == nil {
		n.items = append(n.items, item{})
		copy(n.items[i+1:], n.items[i:])
		n.items[i] = it
		return
	}
	kid := n.kids[i].mutable(owner)
	n.kids[i] = kid
	kid.set(it, owner)
	if len(kid.items) <= maxItems {
		return
	}
	mid, right := kid.split(owner)
	n.items = append(n.items, item{})
	copy(n.items[i+1:], n.items[i:])
	n.items[i] = mid
	n.kids = append(n.kids, nil)
	copy(n.kids[i+2:], n.kids[i+1:])
	n.kids[i+1] = right
}

func (n *node) split(owner uint64) (item, *node) {
	h := len(n.items) / 2
	mid := n.items[h]
	right := &node{owner: owner, items: append(make([]item, 0, maxItems+1), n.items[h+1:]...)}
	clear(n.items[h:])
	n.items = n.items[:h]
	if n.kids != nil {
		right.kids = append(make([]*node, 0, maxItems+2), n.kids[h+1:]...)
		clear(n.kids[h+1:])
		n.kids = n.kids[:h+1]
	}
	return mid, right
}

type treeIter struct {
	stack []frame
}

type frame struct {
	n *node
	i int
}

func (t *btree) seek(key string) *treeIter {
	it := &treeIter{}
	for n := t.root; n != nil; {
		i, ok := n.find(key)
		it.stack = append(it.stack, frame{n, i})
		if ok || n.kids == nil {
			break
		}
		n = n.kids[i]
	}
	return it
}

func (it *treeIter) next() (item, bool, error) {
	for len(it.stack) > 0 {
		top := &it.stack[len(it.stack)-1]
		if top.i >= len(top.n.items) {
			it.stack = it.stack[:len(it.stack)-1]
			continue
		}
		out := top.n.items[top.i]
		top.i++
		if top.n.kids != nil {
			for n := top.n.kids[top.i]; n != nil; {
				it.stack = append(it.stack, frame{n, 0})
				if n.kids == nil {
					break
				}
				n = n.kids[0]
			}
		}
		return out, true, nil
	}
	return item{}, false, nil
}
