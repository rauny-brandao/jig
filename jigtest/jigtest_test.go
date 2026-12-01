// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jigtest_test

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/jigtest"
)

func p(s string) string { return filepath.FromSlash(s) }

func TestFSRequiresParentDirectories(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := fsys.WriteFile(p("/a/b/file"), []byte("x"), 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WriteFile without parent = %v, want ErrNotExist", err)
	}
	if err := fsys.MkdirAll(p("/a/b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile(p("/a/b/file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, mode, ok := fsys.File(p("/a/b/file")); !ok || string(data) != "x" || mode != 0o600 {
		t.Errorf("File() = %q, %v, %v", data, mode, ok)
	}
	if !fsys.IsDir(p("/a")) {
		t.Error("parent directory was not created")
	}
}

func TestFSRenameMovesDirectoryTrees(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/src/dir/one"), []byte("1"), 0)
	fsys.Seed(p("/src/dir/sub/two"), []byte("2"), 0)
	fsys.Seed(p("/src/dirty"), []byte("not below dir"), 0)
	if err := fsys.MkdirAll(p("/dst"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := fsys.Rename(p("/src/dir"), p("/dst/dir")); err != nil {
		t.Fatal(err)
	}

	want := []string{p("/dst/dir/one"), p("/dst/dir/sub/two")}
	if got := fsys.Files(p("/dst")); !slices.Equal(got, want) {
		t.Errorf("moved files = %v, want %v", got, want)
	}
	if got := fsys.Files(p("/src")); !slices.Equal(got, []string{p("/src/dirty")}) {
		t.Errorf("left behind = %v", got)
	}
}

func TestFSRenameReplacesFilesButNotDirectories(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/a"), []byte("new"), 0)
	fsys.Seed(p("/b"), []byte("old"), 0)
	fsys.Seed(p("/dir/x"), []byte("x"), 0)

	if err := fsys.Rename(p("/a"), p("/b")); err != nil {
		t.Fatalf("replace file: %v", err)
	}
	if data, _, _ := fsys.File(p("/b")); string(data) != "new" {
		t.Errorf("/b = %q, want new", data)
	}
	if err := fsys.Rename(p("/b"), p("/dir")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("replace directory = %v, want ErrExist", err)
	}
}

func TestFSSymlinks(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/target/data"), []byte("through link"), 0o644)
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../target/data"), p("/links/data")); err != nil {
		t.Fatal(err)
	}
	if target, ok := fsys.Link(p("/links/data")); !ok || target != p("../target/data") {
		t.Errorf("Link() = %q, %v", target, ok)
	}
	if !fsys.Exists(p("/links/data")) {
		t.Fatal("Exists() = false for symlink")
	}
	if fsys.IsDir(p("/links/data")) {
		t.Fatal("IsDir() = true for symlink")
	}
	if data, err := fsys.ReadFile(p("/links/data")); err != nil || string(data) != "through link" {
		t.Fatalf("ReadFile(symlink) = %q, %v", data, err)
	}

	broken := p("/links/broken")
	if err := fsys.Symlink(p("../missing"), broken); err != nil {
		t.Fatal(err)
	}
	if !fsys.Exists(broken) {
		t.Fatal("Exists() = false for broken symlink")
	}
	if _, err := fsys.ReadFile(broken); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile(broken symlink) = %v, want ErrNotExist", err)
	}
	if err := fsys.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if fsys.Exists(broken) {
		t.Fatal("broken symlink still exists after Remove")
	}
}

func TestFSRenameMovesSymlinksWithoutFollowingThem(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/target"), []byte("target"), 0o644)
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../target"), p("/links/a")); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename(p("/links/a"), p("/links/b")); err != nil {
		t.Fatal(err)
	}
	if fsys.Exists(p("/links/a")) {
		t.Fatal("old symlink still exists")
	}
	if target, ok := fsys.Link(p("/links/b")); !ok || target != p("../target") {
		t.Errorf("moved Link() = %q, %v", target, ok)
	}
	if err := fsys.Remove(p("/links/b")); err != nil {
		t.Fatal(err)
	}
	if !fsys.Exists(p("/target")) {
		t.Fatal("Remove moved symlink removed its target")
	}
}

func TestFSEmptyFileThroughSymlinkedParentExists(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := fsys.MkdirAll(p("/real"), 0o755); err != nil {
		t.Fatal(err)
	}
	fsys.Seed(p("/real/empty"), nil, 0o644)
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../real"), p("/links/real")); err != nil {
		t.Fatal(err)
	}
	if !fsys.Exists(p("/links/real/empty")) {
		t.Fatal("empty file through symlinked parent does not exist")
	}
}

func TestFSSameSymlinkTraversedTwiceIsNotAFalseCycle(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/target/file"), []byte("ok"), 0o644)
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../target"), p("/links/dir")); err != nil {
		t.Fatal(err)
	}
	if data, err := fsys.ReadFile(p("/links/dir/../dir/../dir/file")); err != nil || string(data) != "ok" {
		t.Fatalf("ReadFile() = %q, %v", data, err)
	}
}

func TestFSIsDirSymlinkToDirThroughSymlinkedParentIsFalse(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := fsys.MkdirAll(p("/real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll(p("/real/target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("target"), p("/real/link")); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../real"), p("/links/real")); err != nil {
		t.Fatal(err)
	}
	if fsys.IsDir(p("/links/real/link")) {
		t.Fatal("symlink to directory reported as directory")
	}
}

func TestFSMkdirAllDanglingSymlinkReturnsExist(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := fsys.MkdirAll(p("/links"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Symlink(p("../missing"), p("/links/dangling")); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll(p("/links/dangling"), 0o755); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("MkdirAll(dangling) = %v, want ErrExist", err)
	}
}

func TestFSRemoveIsRecursiveAndToleratesMissingPaths(t *testing.T) {
	fsys := jigtest.NewFS()
	fsys.Seed(p("/dir/sub/file"), []byte("x"), 0)
	fsys.Seed(p("/dirt"), []byte("sibling"), 0)

	if err := fsys.Remove(p("/dir")); err != nil {
		t.Fatal(err)
	}
	if fsys.Exists(p("/dir/sub/file")) || fsys.Exists(p("/dir")) {
		t.Error("directory tree not removed")
	}
	if !fsys.Exists(p("/dirt")) {
		t.Error("sibling with a shared prefix was removed")
	}
	if err := fsys.Remove(p("/missing")); err != nil {
		t.Errorf("Remove(missing) = %v", err)
	}
}

func TestFSReadDirSortedFilesDirsAndSymlinks(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := fsys.MkdirAll(p("/dir/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	fsys.Seed(p("/dir/z.txt"), []byte("z"), 0o644)
	fsys.Seed(p("/dir/a.txt"), []byte("a"), 0o644)
	if err := fsys.Symlink(p("a.txt"), p("/dir/link")); err != nil {
		t.Fatal(err)
	}

	entries, err := fsys.ReadDir(p("/dir"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
		if _, err := entry.Info(); err != nil {
			t.Errorf("Info(%s) = %v", entry.Name(), err)
		}
	}
	if want := []string{"a.txt", "link", "sub", "z.txt"}; !slices.Equal(names, want) {
		t.Errorf("ReadDir names = %v, want %v", names, want)
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "sub":
			if !entry.IsDir() {
				t.Error("sub not reported as directory")
			}
		case "link":
			if entry.IsDir() || entry.Type()&fs.ModeSymlink == 0 {
				t.Errorf("link Type/IsDir = %v/%v", entry.Type(), entry.IsDir())
			}
		}
	}
}

func TestFSReadDirMissingAndFileErrors(t *testing.T) {
	fsys := jigtest.NewFS()
	if _, err := fsys.ReadDir(p("/missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing ReadDir = %v, want ErrNotExist", err)
	}
	fsys.Seed(p("/file"), []byte("x"), 0o644)
	if _, err := fsys.ReadDir(p("/file")); err == nil {
		t.Error("file ReadDir succeeded, want not a directory")
	}
}

func TestFSReadDirRootEmptySymlinkChmodAndRemoveFile(t *testing.T) {
	fsys := jigtest.NewFS()
	for _, root := range []string{p("/"), filepath.VolumeName(p("/")) + string(filepath.Separator)} {
		entries, err := fsys.ReadDir(root)
		if err != nil {
			t.Fatalf("ReadDir(%q) = %v", root, err)
		}
		if entries == nil || len(entries) != 0 {
			t.Fatalf("ReadDir(%q) = %#v, want non-nil empty", root, entries)
		}
	}

	if err := fsys.MkdirAll(p("/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := fsys.ReadDir(p("/empty"))
	if err != nil || entries == nil || len(entries) != 0 {
		t.Fatalf("ReadDir(empty) = %#v, %v", entries, err)
	}

	fsys.Seed(p("/target"), []byte("target"), 0o644)
	if err := fsys.Symlink(p("target"), p("/name")); err != nil {
		t.Fatal(err)
	}
	if data, err := fsys.ReadFile(p("/name")); err != nil || string(data) != "target" {
		t.Fatalf("ReadFile(symlink name) = %q, %v", data, err)
	}
	entries, err = fsys.ReadDir(p("/"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name() == "name" {
			found = true
			if entry.IsDir() || entry.Type()&fs.ModeSymlink == 0 {
				t.Errorf("symlink entry Type/IsDir = %v/%v", entry.Type(), entry.IsDir())
			}
		}
	}
	if !found {
		t.Error("root ReadDir did not include symlink")
	}

	if err := fsys.Chmod(p("/empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err = fsys.ReadDir(p("/"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "empty" {
			info, err := entry.Info()
			if err != nil || info.Mode()&fs.ModeDir == 0 {
				t.Fatalf("directory mode = %v, %v; want ModeDir", info.Mode(), err)
			}
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() { _ = fsys.Chmod(p("/empty"), 0o700) })
	entries, _ = fsys.ReadDir(p("/"))
	for _, entry := range entries {
		if entry.Name() == "empty" {
			wg.Go(func() { _, _ = entry.Info() })
		}
	}
	wg.Wait()

	file := p("/remove-file")
	fsys.Seed(file, []byte("x"), 0o755)
	if err := fsys.RemoveFile(file); err != nil {
		t.Fatal(err)
	}
	if err := fsys.RemoveFile(p("/missing-remove")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("RemoveFile(missing) = %v, want ErrNotExist", err)
	}
	if err := fsys.RemoveFile(p("/empty")); err == nil {
		t.Error("RemoveFile(directory) succeeded")
	}
	link := p("/remove-link")
	if err := fsys.Symlink(p("target"), link); err != nil {
		t.Fatal(err)
	}
	if err := fsys.RemoveFile(link); err != nil {
		t.Fatal(err)
	}
	if !fsys.Exists(p("/target")) {
		t.Error("RemoveFile removed symlink target")
	}
}

func TestRunnerReturnsStubsAndRecordsCalls(t *testing.T) {
	r := jigtest.NewRunner()
	r.Stub(jig.CommandResult{Stdout: "1.0.0"}, "tool", "--version")

	got, err := r.Run(t.Context(), "tool", "--version")
	if err != nil || got.Stdout != "1.0.0" {
		t.Errorf("stubbed Run() = %+v, %v", got, err)
	}
	if _, err := r.Run(t.Context(), "tool", "other"); !errors.Is(err, jigtest.ErrCommandNotFound) {
		t.Errorf("unstubbed Run() error = %v, want ErrCommandNotFound", err)
	}
	if calls := r.Calls(); len(calls) != 2 || !slices.Equal(calls[1], []string{"tool", "other"}) {
		t.Errorf("Calls() = %v", calls)
	}
}
