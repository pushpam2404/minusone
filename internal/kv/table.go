package kv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sort"

	"github.com/pushpam2404/minusone/internal/vfs"
)

// A table is one sorted, immutable file:
//
//	block* | index | bloom | footer
//
// Every block carries its own CRC. A flipped bit becomes ErrCorrupt, never a
// wrong answer.

const (
	blockSize  = 4 << 10
	footerSize = 40
	tableMagic = 0x6d696e7573316b76
	bloomBits  = 10
	bloomK     = 7
)

// ErrCorrupt means stored bytes no longer match their checksum.
var ErrCorrupt = errors.New("stored data is corrupt")

var crcTable = crc32.MakeTable(crc32.Castagnoli)

func checksum(b []byte) uint32 { return crc32.Checksum(b, crcTable) }

type blockRef struct {
	last string
	off  int64
	size int
}

type table struct {
	num    uint64
	bytes  int64
	file   vfs.File
	blocks []blockRef
	bloom  []byte
	cache  *cache
}

type tableWriter struct {
	file   vfs.File
	off    int64
	block  []byte
	last   string
	blocks []blockRef
	hashes []uint64
}

func (w *tableWriter) add(it item) error {
	w.block = binary.AppendUvarint(w.block, uint64(len(it.key)))
	if it.dead {
		w.block = binary.AppendUvarint(w.block, 0)
	} else {
		w.block = binary.AppendUvarint(w.block, uint64(len(it.val))+1)
	}
	w.block = append(w.block, it.key...)
	w.block = append(w.block, it.val...)
	w.last = it.key
	w.hashes = append(w.hashes, hashKey(it.key))
	if len(w.block) >= blockSize {
		return w.flushBlock()
	}
	return nil
}

func (w *tableWriter) flushBlock() error {
	if len(w.block) == 0 {
		return nil
	}
	ref := blockRef{last: w.last, off: w.off, size: len(w.block) + 4}
	if err := w.write(sealed(w.block)); err != nil {
		return err
	}
	w.blocks = append(w.blocks, ref)
	w.block = w.block[:0]
	return nil
}

func (w *tableWriter) write(b []byte) error {
	n, err := w.file.Write(b)
	w.off += int64(n)
	return err
}

func sealed(b []byte) []byte { return binary.LittleEndian.AppendUint32(b, checksum(b)) }

func unseal(b []byte) ([]byte, error) {
	if len(b) < 4 {
		return nil, ErrCorrupt
	}
	body := b[:len(b)-4]
	if checksum(body) != binary.LittleEndian.Uint32(b[len(b)-4:]) {
		return nil, ErrCorrupt
	}
	return body, nil
}

func (w *tableWriter) finish() error {
	if err := w.flushBlock(); err != nil {
		return err
	}
	var index []byte
	for _, b := range w.blocks {
		index = binary.AppendUvarint(index, uint64(len(b.last)))
		index = append(index, b.last...)
		index = binary.AppendUvarint(index, uint64(b.off))
		index = binary.AppendUvarint(index, uint64(b.size))
	}
	indexOff, indexLen := w.off, len(index)+4
	if err := w.write(sealed(index)); err != nil {
		return err
	}
	bloom := buildBloom(w.hashes)
	bloomOff, bloomLen := w.off, len(bloom)+4
	if err := w.write(sealed(bloom)); err != nil {
		return err
	}
	foot := binary.LittleEndian.AppendUint64(nil, uint64(indexOff))
	foot = binary.LittleEndian.AppendUint32(foot, uint32(indexLen))
	foot = binary.LittleEndian.AppendUint64(foot, uint64(bloomOff))
	foot = binary.LittleEndian.AppendUint32(foot, uint32(bloomLen))
	foot = binary.LittleEndian.AppendUint32(foot, 0)
	foot = binary.LittleEndian.AppendUint64(foot, tableMagic)
	if err := w.write(sealed(foot)); err != nil {
		return err
	}
	return w.file.Sync()
}

func tableName(num uint64) string { return fmt.Sprintf("%08d.run", num) }

func openTable(fs vfs.FS, num uint64, c *cache) (*table, error) {
	f, err := fs.Open(tableName(num))
	if err != nil {
		return nil, err
	}
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	t := &table{num: num, bytes: size, file: f, cache: c}
	if size < footerSize {
		return nil, fmt.Errorf("%s: %w", tableName(num), ErrCorrupt)
	}
	foot, err := t.read(size-footerSize, footerSize)
	if err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint64(foot[28:]) != tableMagic {
		return nil, fmt.Errorf("%s: %w", tableName(num), ErrCorrupt)
	}
	index, err := t.read(int64(binary.LittleEndian.Uint64(foot)), int(binary.LittleEndian.Uint32(foot[8:])))
	if err != nil {
		return nil, err
	}
	if t.bloom, err = t.read(int64(binary.LittleEndian.Uint64(foot[12:])), int(binary.LittleEndian.Uint32(foot[20:]))); err != nil {
		return nil, err
	}
	for len(index) > 0 {
		var ref blockRef
		n, w := binary.Uvarint(index)
		ref.last = string(index[w : w+int(n)])
		index = index[w+int(n):]
		off, w := binary.Uvarint(index)
		index = index[w:]
		sz, w := binary.Uvarint(index)
		index = index[w:]
		ref.off, ref.size = int64(off), int(sz)
		t.blocks = append(t.blocks, ref)
	}
	return t, nil
}

func (t *table) read(off int64, size int) ([]byte, error) {
	buf := make([]byte, size)
	if _, err := t.file.ReadAt(buf, off); err != nil {
		return nil, fmt.Errorf("%s: %w", tableName(t.num), err)
	}
	body, err := unseal(buf)
	if err != nil {
		return nil, fmt.Errorf("%s at byte %d: %w", tableName(t.num), off, err)
	}
	return body, nil
}

func (t *table) block(i int) ([]item, error) {
	if items, ok := t.cache.get(blockID{t.num, i}); ok {
		return items, nil
	}
	b, err := t.read(t.blocks[i].off, t.blocks[i].size)
	if err != nil {
		return nil, err
	}
	size := len(b)
	var items []item
	for len(b) > 0 {
		kl, w := binary.Uvarint(b)
		b = b[w:]
		vl, w := binary.Uvarint(b)
		b = b[w:]
		it := item{key: string(b[:kl]), dead: vl == 0}
		b = b[kl:]
		if vl > 0 {
			it.val = b[: vl-1 : vl-1]
			b = b[vl-1:]
		}
		items = append(items, it)
	}
	t.cache.put(blockID{t.num, i}, items, size+len(items)*48)
	return items, nil
}

func (t *table) blockFor(key string) int {
	return sort.Search(len(t.blocks), func(i int) bool { return t.blocks[i].last >= key })
}

func (t *table) get(key string, hash uint64) (item, bool, error) {
	if !bloomHas(t.bloom, hash) {
		return item{}, false, nil
	}
	b := t.blockFor(key)
	if b == len(t.blocks) {
		return item{}, false, nil
	}
	items, err := t.block(b)
	if err != nil {
		return item{}, false, err
	}
	i := sort.Search(len(items), func(i int) bool { return items[i].key >= key })
	if i < len(items) && items[i].key == key {
		return items[i], true, nil
	}
	return item{}, false, nil
}

type tableIter struct {
	t     *table
	block int
	items []item
	i     int
}

func (t *table) seek(key string) (*tableIter, error) {
	it := &tableIter{t: t, block: t.blockFor(key)}
	if it.block == len(t.blocks) {
		return it, nil
	}
	items, err := t.block(it.block)
	if err != nil {
		return nil, err
	}
	it.items = items
	it.i = sort.Search(len(items), func(i int) bool { return items[i].key >= key })
	return it, nil
}

func (it *tableIter) next() (item, bool, error) {
	for it.i >= len(it.items) {
		if it.block+1 >= len(it.t.blocks) {
			return item{}, false, nil
		}
		it.block++
		items, err := it.t.block(it.block)
		if err != nil {
			return item{}, false, err
		}
		it.items, it.i = items, 0
	}
	it.i++
	return it.items[it.i-1], true, nil
}

// hashKey is FNV-1a with a finishing mix. It is stored on disk through the
// bloom filter, so it must never depend on a per-process seed.
func hashKey(key string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(key); i++ {
		h = (h ^ uint64(key[i])) * 1099511628211
	}
	h ^= h >> 32
	h *= 0xd6e8feb86659fd93
	return h ^ h>>32
}

func buildBloom(hashes []uint64) []byte {
	bits := uint64(max(64, len(hashes)*bloomBits))
	out := make([]byte, (bits+7)/8)
	bits = uint64(len(out)) * 8
	for _, h := range hashes {
		step := h>>33 | 1
		for range bloomK {
			b := h % bits
			out[b/8] |= 1 << (b % 8)
			h += step
		}
	}
	return out
}

func bloomHas(bloom []byte, h uint64) bool {
	bits := uint64(len(bloom)) * 8
	step := h>>33 | 1
	for range bloomK {
		b := h % bits
		if bloom[b/8]&(1<<(b%8)) == 0 {
			return false
		}
		h += step
	}
	return true
}
