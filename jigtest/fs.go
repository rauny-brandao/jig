// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jigtest

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rauny-brandao/jig"
)

// FS is an in-memory filesystem. Like a real one, it refuses to write into a
// directory that does not exist, so a missing MkdirAll fails the test.
type FS struct {
	mu    sync.Mutex
	nodes map[string]*node
}

type node struct {
	dir     bool
	symlink bool
	target  string
	data    []byte
	mode    fs.FileMode
}

var (
	_ jig.FS          = (*FS)(nil)
	_ jig.Symlinker   = (*FS)(nil)
	_ jig.DirReader   = (*FS)(nil)
	_ jig.FileRemover = (*FS)(nil)
)

// NewFS returns an empty filesystem.
func NewFS() *FS { return &FS{nodes: map[string]*node{}} }

// Seed creates a file and its parent directories. Mode 0 means 0644.
func (f *FS) Seed(path string, data []byte, mode fs.FileMode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	resolved, n, err := f.resolve(path)
	if err != nil {
		return
	}
	if n != nil && n.dir {
		return
	}
	_ = f.mkdirAll(filepath.Dir(resolved))
	f.nodes[resolved] = &node{data: slices.Clone(data), mode: fileMode(mode)}
}

// File returns a regular file's content and mode. It follows symlinks.
func (f *FS) File(path string) ([]byte, fs.FileMode, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, n, err := f.resolve(filepath.Clean(path))
	if err != nil || n == nil || n.dir || n.symlink {
		return nil, 0, false
	}
	return slices.Clone(n.data), n.mode, true
}

// IsDir reports whether path is a directory. Symlinks are nodes, not
// directories, so a symlink itself reports false.
func (f *FS) IsDir(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	resolved, err := f.resolveFinalParent(path)
	if err != nil {
		return false
	}
	if n, ok := f.nodes[resolved]; ok {
		return n.dir && !n.symlink
	}
	_, n, err := f.resolve(path)
	return err == nil && n != nil && n.dir
}

// Link reports the target stored by the symlink at path.
func (f *FS) Link(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	if n, ok := f.nodes[path]; ok {
		if n.symlink {
			return n.target, true
		}
		return "", false
	}
	resolved, err := f.resolveFinalParent(path)
	if err != nil {
		return "", false
	}
	if n, ok := f.nodes[resolved]; ok && n.symlink {
		return n.target, true
	}
	return "", false
}

// Files returns the sorted paths of all regular files at or below root.
func (f *FS) Files(root string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	root = filepath.Clean(root)
	if resolved, n, err := f.resolve(root); err == nil && n != nil && n.dir {
		root = resolved
	}
	var files []string
	for path, n := range f.nodes {
		if !n.dir && !n.symlink && (path == root || isBelow(path, root)) {
			files = append(files, path)
		}
	}
	slices.Sort(files)
	return files
}

// ReadDir implements jig.DirReader. It follows symbolic links in name and
// returns direct children sorted by name.
func (f *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = filepath.Clean(name)
	resolved, n, err := f.resolve(name)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	if n == nil {
		if !isRoot(resolved) {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
		}
	} else if !n.dir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errNotADir}
	}

	entries := []fs.DirEntry{}
	for path, child := range f.nodes {
		if path != resolved && filepath.Dir(path) == resolved {
			var mode fs.FileMode
			var size int64
			if child.dir {
				mode = fs.ModeDir | child.mode.Perm()
			} else if child.symlink {
				mode = fs.ModeSymlink | child.mode.Perm()
				size = int64(len(child.target))
			} else {
				mode = child.mode.Perm()
				size = int64(len(child.data))
			}
			entries = append(entries, dirEntry{
				name:  filepath.Base(path),
				mode:  mode,
				size:  size,
				isDir: child.dir && !child.symlink,
			})
		}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

type dirEntry struct {
	name  string
	mode  fs.FileMode
	size  int64
	isDir bool
}

func (e dirEntry) Name() string               { return e.name }
func (e dirEntry) IsDir() bool                { return e.isDir }
func (e dirEntry) Type() fs.FileMode          { return e.mode.Type() }
func (e dirEntry) String() string             { return e.name }
func (e dirEntry) Info() (fs.FileInfo, error) { return dirFileInfo{dirEntry: e}, nil }

type dirFileInfo struct {
	dirEntry
}

func (i dirFileInfo) Name() string       { return i.name }
func (i dirFileInfo) Size() int64        { return i.size }
func (i dirFileInfo) Mode() fs.FileMode  { return i.mode }
func (i dirFileInfo) ModTime() time.Time { return time.Time{} }
func (i dirFileInfo) IsDir() bool        { return i.dirEntry.IsDir() }
func (i dirFileInfo) Sys() any           { return nil }

// ReadFile implements jig.FS and follows symbolic links, including relative
// targets, while resolving a broken target as not existing.
func (f *FS) ReadFile(name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = filepath.Clean(name)
	resolved, n, err := f.resolve(name)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	if n == nil {
		return nil, &fs.PathError{Op: "open", Path: resolved, Err: fs.ErrNotExist}
	}
	if n.dir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: errIsDir}
	}
	return slices.Clone(n.data), nil
}

// WriteFile implements jig.FS. Like a real filesystem, it follows symlinks
// and refuses to write over a directory.
func (f *FS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = filepath.Clean(name)
	resolved, n, err := f.resolve(name)
	if err != nil {
		return &fs.PathError{Op: "open", Path: name, Err: err}
	}
	if n != nil && n.dir {
		return &fs.PathError{Op: "open", Path: name, Err: errIsDir}
	}
	if !f.dirExists(filepath.Dir(resolved)) {
		return &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	f.nodes[resolved] = &node{data: slices.Clone(data), mode: fileMode(perm)}
	return nil
}

// MkdirAll implements jig.FS.
func (f *FS) MkdirAll(path string, _ fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	if resolvedFinal, err := f.resolveFinalParent(path); err == nil {
		if n, ok := f.nodes[resolvedFinal]; ok && n.symlink {
			_, target, err := f.resolve(resolvedFinal)
			if err != nil || target == nil {
				return &fs.PathError{Op: "mkdir", Path: path, Err: fs.ErrExist}
			}
			if target.dir {
				return nil
			}
			return &fs.PathError{Op: "mkdir", Path: path, Err: errNotADir}
		}
	}
	resolved, n, err := f.resolve(path)
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: path, Err: err}
	}
	if n != nil && n.dir {
		return nil
	}
	if n != nil && !n.dir {
		return &fs.PathError{Op: "mkdir", Path: path, Err: errNotADir}
	}
	return f.mkdirAll(resolved)
}

// Symlink implements jig.Symlinker. Relative targets are stored as written
// and resolved relative to the symlink's parent when read or followed.
func (f *FS) Symlink(oldname, newname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	newname = filepath.Clean(newname)
	resolved, err := f.resolveFinalParent(newname)
	if err != nil {
		return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fs.ErrNotExist}
	}
	if _, ok := f.nodes[resolved]; ok {
		return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fs.ErrExist}
	}
	f.nodes[resolved] = &node{symlink: true, target: oldname, mode: fs.ModeSymlink | 0o777}
	return nil
}

// Exists implements jig.FS using Lstat semantics for the final path: the
// symlink node itself exists even when its target is missing.
func (f *FS) Exists(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	if _, ok := f.nodes[path]; ok {
		return true
	}
	resolved, err := f.resolveFinalParent(path)
	if err != nil {
		return false
	}
	if _, ok := f.nodes[resolved]; ok {
		return ok
	}
	return isRoot(resolved)
}

// RemoveFile removes a single regular file or symlink without following a
// final symlink. It does not remove directories recursively.
func (f *FS) RemoveFile(path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	if n, ok := f.nodes[path]; ok {
		if n.dir {
			return &fs.PathError{Op: "remove", Path: path, Err: errIsDir}
		}
		delete(f.nodes, path)
		return nil
	}

	resolved, err := f.resolveFinalParent(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrNotExist}
		}
		return &fs.PathError{Op: "remove", Path: path, Err: err}
	}
	if n, ok := f.nodes[resolved]; ok {
		if n.dir {
			return &fs.PathError{Op: "remove", Path: path, Err: errIsDir}
		}
		delete(f.nodes, resolved)
		return nil
	}
	return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrNotExist}
}

// Remove implements jig.FS. A symlink at the final path is removed itself,
// never its target.
func (f *FS) Remove(path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path = filepath.Clean(path)
	if n, ok := f.nodes[path]; ok {
		if n.dir {
			maps.DeleteFunc(f.nodes, func(p string, _ *node) bool { return p == path || isBelow(p, path) })
		} else {
			delete(f.nodes, path)
		}
		return nil
	}

	resolved, err := f.resolveFinalParent(path)
	if err != nil {
		return nil
	}
	if n, ok := f.nodes[resolved]; ok {
		if n.dir {
			maps.DeleteFunc(f.nodes, func(p string, _ *node) bool { return p == resolved || isBelow(p, resolved) })
		} else {
			delete(f.nodes, resolved)
		}
	}
	return nil
}

// Rename implements jig.FS. Like rename(2), it replaces an existing regular
// file or symlink but refuses to replace a directory. Moving a symlink moves
// the symlink node itself rather than following or moving its target.
func (f *FS) Rename(oldpath, newpath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	oldpath, newpath = filepath.Clean(oldpath), filepath.Clean(newpath)

	srcResolved := oldpath
	src, ok := f.nodes[oldpath]
	if !ok {
		var err error
		srcResolved, err = f.resolveFinalParent(oldpath)
		if err != nil {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
		}
		src, ok = f.nodes[srcResolved]
	}
	if !ok {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
	}

	dstResolved, err := f.resolveFinalParent(newpath)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrNotExist}
	}
	if srcResolved == dstResolved {
		return nil
	}
	dst, dstOK := f.nodes[dstResolved]
	if dstOK && (dst.dir || src.dir) {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: fs.ErrExist}
	}

	moved := map[string]*node{}
	if src.dir {
		for p, n := range f.nodes {
			if p == srcResolved {
				moved[dstResolved] = n
			} else if isBelow(p, srcResolved) {
				moved[dstResolved+p[len(srcResolved):]] = n
			}
		}
	} else {
		moved[dstResolved] = src
	}

	maps.DeleteFunc(f.nodes, func(p string, _ *node) bool {
		return p == srcResolved || src.dir && isBelow(p, srcResolved)
	})
	delete(f.nodes, dstResolved)
	maps.Copy(f.nodes, moved)
	return nil
}

// Chmod implements jig.FS.
func (f *FS) Chmod(name string, mode fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = filepath.Clean(name)
	n, ok := f.nodes[name]
	if !ok {
		resolved, err := f.resolveFinalParent(name)
		if err != nil {
			return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrNotExist}
		}
		n, ok = f.nodes[resolved]
	}
	if !ok {
		return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrNotExist}
	}
	if n.symlink {
		_, target, err := f.resolve(name)
		if err != nil || target == nil {
			return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrNotExist}
		}
		target.mode = target.mode.Type() | mode.Perm()
		return nil
	}
	n.mode = n.mode.Type() | mode.Perm()
	return nil
}

var (
	errIsDir         = errors.New("is a directory")
	errNotADir       = errors.New("not a directory")
	errTooManyLinks  = errors.New("too many symbolic links")
	_defaultFileMode = fs.FileMode(0o644)
)

// resolve follows symlinks until it reaches a regular node or a missing path.
// Relative symlink targets are resolved from the symlink's parent directory.
func (f *FS) resolve(name string) (string, *node, error) {
	const maxSymlinkHops = 40
	hops := 0
	var walk func(string) (string, *node, error)
	walk = func(name string) (string, *node, error) {
		name = filepath.Clean(name)
		if n, ok := f.nodes[name]; ok {
			if !n.symlink {
				return name, n, nil
			}
			hops++
			if hops > maxSymlinkHops {
				return name, nil, errTooManyLinks
			}
			target := n.target
			if !isAbsPath(target) {
				target = filepath.Join(filepath.Dir(name), target)
			}
			return walk(filepath.Clean(target))
		}

		parent := filepath.Dir(name)
		if parent == name {
			return name, nil, nil
		}
		resolvedParent, parentNode, err := walk(parent)
		if err != nil {
			return name, nil, err
		}
		if parentNode != nil && !parentNode.dir {
			return filepath.Join(resolvedParent, filepath.Base(name)), nil, errNotADir
		}
		resolved := filepath.Join(resolvedParent, filepath.Base(name))
		if n, ok := f.nodes[resolved]; ok {
			if n.symlink {
				return walk(resolved)
			}
			return resolved, n, nil
		}
		return resolved, nil, nil
	}
	return walk(filepath.Clean(name))
}

// resolveFinalParent resolves a path's parent while leaving the final node
// untouched, which is the filesystem operation needed for Lstat-like Exists,
// Remove and Rename behavior.
func (f *FS) resolveFinalParent(path string) (string, error) {
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	resolvedParent, n, err := f.resolve(parent)
	if err != nil {
		return "", err
	}
	if n != nil && !n.dir {
		return "", errNotADir
	}
	if n == nil && !isRoot(resolvedParent) && !f.dirExists(resolvedParent) {
		return "", fs.ErrNotExist
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

func (f *FS) mkdirAll(path string) error {
	for p := path; !isRoot(p); p = filepath.Dir(p) {
		if n, ok := f.nodes[p]; ok {
			if !n.dir {
				return &fs.PathError{Op: "mkdir", Path: p, Err: errNotADir}
			}
			continue
		}
		f.nodes[p] = &node{dir: true, mode: fs.ModeDir | 0o755}
	}
	return nil
}

func (f *FS) dirExists(path string) bool {
	if isRoot(path) {
		return true
	}
	n, ok := f.nodes[path]
	return ok && n.dir
}

func isRoot(path string) bool { return filepath.Dir(path) == path }

func isAbsPath(p string) bool {
	return filepath.IsAbs(p) || filepath.VolumeName(p) != "" ||
		strings.HasPrefix(p, string(filepath.Separator)) || strings.HasPrefix(p, "/")
}

func isBelow(path, root string) bool {
	if isRoot(root) {
		return path != root
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

func fileMode(mode fs.FileMode) fs.FileMode {
	if mode.Perm() == 0 {
		return _defaultFileMode
	}
	return mode.Perm()
}
