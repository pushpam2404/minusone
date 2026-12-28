// Package vfs is the only door to durable storage. The database never touches
// the os package, so the simulator can swap in a disk that crashes.
package vfs

import (
	"io"
	"os"
	"path/filepath"
	"sort"
)

// File is append-only for writers and random-access for readers.
type File interface {
	io.ReaderAt
	io.Writer
	Sync() error
	Size() (int64, error)
	Close() error
}

// FS is a flat directory. Creating, renaming and removing files is durable only
// after SyncDir, as on a real file system.
type FS interface {
	Create(name string) (File, error)
	Open(name string) (File, error)
	Remove(name string) error
	Rename(from, to string) error
	List() ([]string, error)
	SyncDir() error
}

type dir string

// Dir is the real file system, rooted at path.
func Dir(path string) (FS, error) {
	return dir(path), os.MkdirAll(path, 0o755)
}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (d dir) path(name string) string { return filepath.Join(string(d), name) }

func (d dir) Create(name string) (File, error) {
	f, err := os.OpenFile(d.path(name), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (d dir) Open(name string) (File, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (d dir) Remove(name string) error     { return os.Remove(d.path(name)) }
func (d dir) Rename(from, to string) error { return os.Rename(d.path(from), d.path(to)) }

func (d dir) List() ([]string, error) {
	entries, err := os.ReadDir(string(d))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (d dir) SyncDir() error {
	f, err := os.Open(string(d))
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
