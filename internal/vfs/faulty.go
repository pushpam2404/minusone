package vfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
)

// Errors a Faulty disk can return.
var (
	ErrPowerLost = errors.New("power lost")
	ErrIO        = errors.New("input/output error")
)

const sector = 512

// Faulty is an in-memory disk that behaves as badly as a real one is allowed
// to. Until Sync, written bytes may vanish, survive in part or turn into zeros,
// one sector at a time. Until SyncDir, each create, rename and remove may or
// may not have happened. All randomness comes from the seeded source.
type Faulty struct {
	rng     *rand.Rand
	live    map[string]*inode
	durable map[string]*inode
	pending []dirOp

	ops     int
	crashAt int
	syncErr int
	down    bool
	Trace   func(op string)
}

type inode struct {
	data   []byte
	synced int
	broken bool // a failed fsync dropped dirty pages; later fsyncs lie
}

type dirOp struct {
	kind, name, to string
	node           *inode
}

// NewFaulty returns an empty disk.
func NewFaulty(rng *rand.Rand) *Faulty {
	return &Faulty{rng: rng, live: map[string]*inode{}, durable: map[string]*inode{}}
}

// CrashAfter cuts the power in the middle of the n-th disk operation from now.
func (d *Faulty) CrashAfter(n int) { d.crashAt = d.ops + n }

// FailSyncAfter makes the first fsync at or after the n-th operation from now fail.
func (d *Faulty) FailSyncAfter(n int) { d.syncErr = d.ops + n }

// Ops counts disk operations so far.
func (d *Faulty) Ops() int { return d.ops }

// Down reports whether the power is out.
func (d *Faulty) Down() bool { return d.down }

// step counts an operation. It reports true when the power goes out during it.
func (d *Faulty) step(format string, args ...any) (bool, error) {
	if d.down {
		return false, ErrPowerLost
	}
	d.ops++
	if d.Trace != nil {
		d.Trace(fmt.Sprintf(format, args...))
	}
	if d.crashAt > 0 && d.ops >= d.crashAt {
		d.down = true
		return true, nil
	}
	return false, nil
}

// PowerOn cuts the power, if it is not out already, and restores it. Whatever was not synced is now up to luck.
func (d *Faulty) PowerOn() {
	for _, op := range d.pending {
		if d.rng.IntN(2) == 0 {
			d.apply(d.durable, op)
		}
	}
	seen := map[*inode]bool{}
	d.live = map[string]*inode{}
	for _, name := range names(d.durable) {
		n := d.durable[name]
		if !seen[n] {
			seen[n] = true
			d.tear(n)
		}
		d.live[name] = n
	}
	d.pending = nil
	d.Restart()
}

// Restart models a killed process: the page cache survives.
func (d *Faulty) Restart() { d.down, d.crashAt, d.syncErr = false, 0, 0 }

func (d *Faulty) tear(n *inode) {
	tail := n.data[n.synced:]
	kept := slices.Clone(n.data[:n.synced])
	if len(tail) > 0 && d.rng.IntN(4) > 0 {
		tail = slices.Clone(tail[:d.rng.IntN(len(tail)+1)])
		for i := 0; i < len(tail); i += sector {
			if d.rng.IntN(4) == 0 {
				clear(tail[i:min(i+sector, len(tail))])
			}
		}
		kept = append(kept, tail...)
	}
	n.data, n.synced, n.broken = kept, len(kept), false
}

func (d *Faulty) apply(m map[string]*inode, op dirOp) {
	switch op.kind {
	case "create":
		m[op.name] = op.node
	case "remove":
		if m[op.name] == op.node {
			delete(m, op.name)
		}
	case "rename":
		if m[op.name] == op.node {
			delete(m, op.name)
		}
		m[op.to] = op.node
	}
}

func (d *Faulty) dirChange(op dirOp) {
	d.apply(d.live, op)
	d.pending = append(d.pending, op)
}

// Rot flips one random bit of one durable file and says where.
func (d *Faulty) Rot(suffix string) (string, bool) {
	var candidates []string
	for _, name := range names(d.live) {
		if strings.HasSuffix(name, suffix) && len(d.live[name].data) > 0 {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	name := candidates[d.rng.IntN(len(candidates))]
	n := d.live[name]
	n.data = slices.Clone(n.data)
	at := d.rng.IntN(len(n.data))
	n.data[at] ^= 1 << d.rng.IntN(8)
	return fmt.Sprintf("%s byte %d", name, at), true
}

// FileInfo shows one file piece by piece.
type FileInfo struct {
	Name   string
	Size   int
	Pieces string // s: synced, u: written but not synced, z: turned into zeros
}

// Inspect lists every file in pieces of the given size. It works without power,
// like looking at the platter.
func (d *Faulty) Inspect(piece int) []FileInfo {
	var out []FileInfo
	for _, name := range names(d.live) {
		n := d.live[name]
		f := FileInfo{Name: name, Size: len(n.data)}
		var state strings.Builder
		for i := 0; i < len(n.data); i += piece {
			end := min(i+piece, len(n.data))
			switch {
			case strings.Trim(string(n.data[i:end]), "\x00") == "":
				state.WriteByte('z')
			case end > n.synced:
				state.WriteByte('u')
			default:
				state.WriteByte('s')
			}
		}
		f.Pieces = state.String()
		out = append(out, f)
	}
	return out
}

func names(m map[string]*inode) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (d *Faulty) Create(name string) (File, error) {
	cut, err := d.step("create %s", name)
	if err != nil {
		return nil, err
	}
	n := &inode{}
	d.dirChange(dirOp{kind: "create", name: name, node: n})
	if cut {
		return nil, ErrPowerLost
	}
	return &faultyFile{d, n, name}, nil
}

func (d *Faulty) Open(name string) (File, error) {
	if d.down {
		return nil, ErrPowerLost
	}
	n, ok := d.live[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &faultyFile{d, n, name}, nil
}

func (d *Faulty) Remove(name string) error {
	n, ok := d.live[name]
	if !ok {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	cut, err := d.step("remove %s", name)
	if err != nil {
		return err
	}
	d.dirChange(dirOp{kind: "remove", name: name, node: n})
	if cut {
		return ErrPowerLost
	}
	return nil
}

func (d *Faulty) Rename(from, to string) error {
	n, ok := d.live[from]
	if !ok {
		return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrNotExist}
	}
	cut, err := d.step("rename %s to %s", from, to)
	if err != nil {
		return err
	}
	d.dirChange(dirOp{kind: "rename", name: from, to: to, node: n})
	if cut {
		return ErrPowerLost
	}
	return nil
}

func (d *Faulty) List() ([]string, error) {
	if d.down {
		return nil, ErrPowerLost
	}
	return names(d.live), nil
}

func (d *Faulty) SyncDir() error {
	cut, err := d.step("fsync directory")
	if err != nil {
		return err
	}
	if cut {
		return ErrPowerLost
	}
	for _, op := range d.pending {
		d.apply(d.durable, op)
	}
	d.pending = nil
	return nil
}

type faultyFile struct {
	d    *Faulty
	n    *inode
	name string
}

func (f *faultyFile) Write(p []byte) (int, error) {
	cut, err := f.d.step("write %s, %d bytes", f.name, len(p))
	if err != nil {
		return 0, err
	}
	f.n.data = append(f.n.data, p...)
	if cut {
		return 0, ErrPowerLost
	}
	return len(p), nil
}

func (f *faultyFile) ReadAt(p []byte, off int64) (int, error) {
	if f.d.down {
		return 0, ErrPowerLost
	}
	if off >= int64(len(f.n.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.n.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *faultyFile) Sync() error {
	cut, err := f.d.step("fsync %s", f.name)
	if err != nil {
		return err
	}
	if cut {
		return ErrPowerLost
	}
	if f.d.syncErr > 0 && f.d.ops >= f.d.syncErr {
		f.d.syncErr = 0
		f.n.broken = true
		return ErrIO
	}
	if !f.n.broken {
		f.n.synced = len(f.n.data)
	}
	return nil
}

func (f *faultyFile) Size() (int64, error) {
	if f.d.down {
		return 0, ErrPowerLost
	}
	return int64(len(f.n.data)), nil
}

func (f *faultyFile) Close() error { return nil }
