// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package archive_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/rauny-brandao/jig/archive"
	"github.com/rauny-brandao/jig/manifest"
	"github.com/ulikunitz/xz"
)

type entry struct {
	name     string
	body     string
	mode     int64
	typeflag byte
	link     string
}

func TestExtractZip(t *testing.T) {
	src := writeZip(t, []entry{
		{name: "pkg/", typeflag: tar.TypeDir},
		{name: "pkg/bin/tool", body: "zip tool", mode: 0o755},
		{name: "pkg/README", body: "readme", mode: 0o644},
	})
	dest := t.TempDir()

	created, err := archive.Extractor{}.Extract(src, "zip", dest)
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "pkg", "bin", "tool"), "zip tool", 0o755)
	assertFile(t, filepath.Join(dest, "pkg", "README"), "readme", 0o644)
	if len(created) != 2 {
		t.Errorf("created = %v, want 2 files", created)
	}
}

func TestExtractZipSymlinks(t *testing.T) {
	skipWithoutSymlinks(t)
	src := writeZip(t, []entry{
		{name: "pkg/libexec/tool", body: "real", mode: 0o755},
		{name: "pkg/bin/tool", body: "../libexec/tool", typeflag: tar.TypeSymlink},
	})
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "zip", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "pkg", "bin", "tool"), "real", 0o755)

	escaping := writeZip(t, []entry{{name: "link", body: "../../outside", typeflag: tar.TypeSymlink}})
	if _, err := (archive.Extractor{}).Extract(escaping, "zip", t.TempDir()); !errors.Is(err, archive.ErrUnsafePath) {
		t.Errorf("escaping zip symlink: error = %v, want ErrUnsafePath", err)
	}
}

func TestExtractRejectsOversizedZipSymlinkTarget(t *testing.T) {
	skipWithoutSymlinks(t)
	src := writeZip(t, []entry{{name: "link", body: strings.Repeat("x", 4097), typeflag: tar.TypeSymlink}})
	_, err := (archive.Extractor{}).Extract(src, manifest.FormatZip, t.TempDir())
	if !errors.Is(err, archive.ErrUnsafePath) {
		t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
	}
}

func TestExtractorIsComparable(t *testing.T) {
	leftZero := archive.Extractor{}
	rightZero := archive.Extractor{}
	if leftZero != rightZero {
		t.Fatal("zero Extractor values are not equal")
	}
	left := any(archive.Extractor{})
	right := any(archive.Extractor{})
	if left != right {
		t.Fatal("comparing comparable Extractor values through any failed")
	}
}

func TestExtractRejectsAbsoluteSymlinksByDefault(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz, manifest.FormatTarBz2} {
		t.Run(string(format), func(t *testing.T) {
			var src string
			switch format {
			case manifest.FormatTarBz2:
				src = filepath.Join("testdata", "abs-symlink.tar.bz2")
			default:
				entries := []entry{{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"}}
				if format == manifest.FormatZip {
					src = writeZip(t, entries)
				} else {
					src = writeTarGz(t, entries)
				}
			}
			_, err := (archive.Extractor{}).Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractAllowsAbsoluteSymlinksInPolicy(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz, manifest.FormatTarXz, manifest.FormatTarBz2} {
		t.Run(string(format), func(t *testing.T) {
			var src string
			if format == manifest.FormatTarBz2 {
				src = filepath.Join("testdata", "abs-symlink.tar.bz2")
			} else {
				entries := []entry{{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local//bin/./init"}}
				src = writeArchive(t, format, entries)
			}
			var gotEntry, gotTarget string
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, target string) bool {
				gotEntry = entry
				gotTarget = target
				return strings.HasPrefix(entry, "rootfs/")
			})}
			dest := t.TempDir()
			if _, err := extractor.Extract(src, format, dest); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if gotEntry != "rootfs/sbin/init" {
				t.Errorf("AbsoluteSymlinkPolicy entry = %q, want %q", gotEntry, "rootfs/sbin/init")
			}
			if gotTarget != "/usr/local/bin/init" {
				t.Errorf("AbsoluteSymlinkPolicy target = %q, want %q", gotTarget, "/usr/local/bin/init")
			}
			link := filepath.Join(dest, "rootfs", "sbin", "init")
			got, err := os.Readlink(link)
			if err != nil {
				t.Fatalf("Readlink(%s): %v", link, err)
			}
			if got != "/usr/local/bin/init" {
				t.Errorf("Readlink(%s) = %q, want %q", link, got, "/usr/local/bin/init")
			}
			if strings.Contains(got, `\`) {
				t.Errorf("Readlink(%s) = %q, want POSIX separators", link, got)
			}
		})
	}
}

func TestExtractRejectsAbsoluteSymlinksOutsidePolicy(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{{name: "etc/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"}}
			var src string
			if format == manifest.FormatZip {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			_, err := extractor.Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractRejectsUnsafeAbsoluteSymlinkTargetsEvenWhenAllowed(t *testing.T) {
	skipWithoutSymlinks(t)
	tests := []struct {
		name    string
		target  string
		formats []manifest.Format
	}{
		{name: "parent traversal", target: "/usr/../etc/passwd", formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "UNC", target: "//server/share", formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "drive prefix", target: "C:/Windows/System32", formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "root drive prefix", target: "/C:/foo", formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "backslash", target: `\usr\bin`, formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "empty", target: "", formats: []manifest.Format{manifest.FormatZip, manifest.FormatTarGz}},
		{name: "NUL", target: "/usr/bin\x00init", formats: []manifest.Format{manifest.FormatZip}},
	}
	for _, tt := range tests {
		for _, format := range tt.formats {
			t.Run(tt.name+"/"+string(format), func(t *testing.T) {
				entries := []entry{{name: "rootfs/test/link", typeflag: tar.TypeSymlink, link: tt.target}}
				src := writeArchive(t, format, entries)
				invoked := false
				extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(string, string) bool {
					invoked = true
					return true
				})}
				_, err := extractor.Extract(src, format, t.TempDir())
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Extract() target %q error = %v, want ErrUnsafePath", tt.target, err)
				}
				if invoked {
					t.Errorf("AbsoluteSymlinkPolicy was invoked for malformed target %q", tt.target)
				}
			})
		}
	}
}

func TestExtractRejectsWritesThroughAllowedAbsoluteSymlinks(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			outsideTarget := "/tmp/jig-outside-target"
			outsideDir := ""
			if runtime.GOOS != "windows" {
				outsideDir = t.TempDir()
				outsideTarget = filepath.ToSlash(outsideDir)
			}
			entries := []entry{
				{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: outsideTarget},
				{name: "rootfs/sbin/init/tool", body: "x", mode: 0o755, typeflag: tar.TypeReg},
			}
			src := writeArchive(t, format, entries)
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			_, err := extractor.Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			if outsideDir != "" {
				if _, err := os.Lstat(filepath.Join(outsideDir, "tool")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("file was written inside absolute target temp dir: %v", err)
				}
			}
		})
	}
}

func TestExtractRootAbsoluteSymlinkPolicy(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run("allowed/"+string(format), func(t *testing.T) {
			src := writeArchive(t, format, []entry{{name: "rootfs/test/link", typeflag: tar.TypeSymlink, link: "/"}})
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, target string) bool {
				return entry == "rootfs/test/link" && target == "/"
			})}
			dest := t.TempDir()
			if _, err := extractor.Extract(src, format, dest); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			got, err := os.Readlink(filepath.Join(dest, "rootfs", "test", "link"))
			if err != nil {
				t.Fatal(err)
			}
			if got != "/" {
				t.Errorf("Readlink() = %q, want /", got)
			}
		})
		t.Run("rejected/"+string(format), func(t *testing.T) {
			src := writeArchive(t, format, []entry{{name: "rootfs/test/link", typeflag: tar.TypeSymlink, link: "/"}})
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(string, string) bool { return false })}
			_, err := extractor.Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractAllowsRelativeChainIntoAllowedAbsoluteSymlink(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "rootfs/usr/bin/vi", typeflag: tar.TypeSymlink, link: "/etc/alternatives/vi"},
				{name: "rootfs/usr/bin/view", typeflag: tar.TypeSymlink, link: "vi"},
			}
			src := writeArchive(t, format, entries)
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			dest := t.TempDir()
			if _, err := extractor.Extract(src, format, dest); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			got, err := os.Readlink(filepath.Join(dest, "rootfs", "usr", "bin", "view"))
			if err != nil {
				t.Fatal(err)
			}
			if got != "vi" {
				t.Errorf("Readlink(view) = %q, want vi", got)
			}
		})
	}
}

func TestExtractRejectsRelativeChainsOutsideAllowedSubtree(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		for _, tt := range []struct {
			name    string
			entries []entry
		}{
			{
				name: "relative entry",
				entries: []entry{
					{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"},
					{name: "foo", typeflag: tar.TypeSymlink, link: "rootfs/sbin/init"},
				},
			},
			{
				name: "relative mid path",
				entries: []entry{
					{name: "rootfs/lib", typeflag: tar.TypeSymlink, link: "/usr/lib"},
					{name: "x", typeflag: tar.TypeSymlink, link: "rootfs/lib/libc.so"},
				},
			},
		} {
			t.Run(tt.name+"/"+string(format), func(t *testing.T) {
				src := writeArchive(t, format, tt.entries)
				extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
					return strings.HasPrefix(entry, "rootfs/")
				})}
				_, err := extractor.Extract(src, format, t.TempDir())
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
				}
			})
		}
	}
}

func TestExtractRejectsCaseAliasingEscapes(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run("default/"+string(format), func(t *testing.T) {
			entries := []entry{
				{name: "a/b", typeflag: tar.TypeSymlink, link: ".."},
				{name: "x", typeflag: tar.TypeSymlink, link: "A/B/../.."},
			}
			dest := t.TempDir()
			_, err := archive.Extractor{}.Extract(writeArchive(t, format, entries), format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			for _, name := range []string{"a/b", "x"} {
				if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("symlink %q remained after rejection: %v", name, err)
				}
			}
		})
		t.Run("policy/"+string(format), func(t *testing.T) {
			entries := []entry{
				{name: "rootfs/etc", typeflag: tar.TypeSymlink, link: "/etc"},
				{name: "x", typeflag: tar.TypeSymlink, link: "ROOTFS/ETC/hosts"},
			}
			dest := t.TempDir()
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			_, err := extractor.Extract(writeArchive(t, format, entries), format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			for _, name := range []string{"rootfs/etc", "x"} {
				if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("symlink %q remained after rejection: %v", name, err)
				}
			}
		})
	}
}

func TestExtractRejectsTarHardLinksThroughAllowedAbsoluteSymlinks(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatTarGz, manifest.FormatTarXz} {
		for _, tt := range []struct {
			name    string
			entries []entry
		}{
			{
				name: "source",
				entries: []entry{
					{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"},
					{name: "copy", typeflag: tar.TypeLink, link: "rootfs/sbin/init"},
				},
			},
			{
				name: "target through symlink",
				entries: []entry{
					{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"},
					{name: "rootfs/sbin/init/copy", typeflag: tar.TypeLink, link: "rootfs/file"},
				},
			},
		} {
			t.Run(tt.name+"/"+string(format), func(t *testing.T) {
				src := writeArchive(t, format, tt.entries)
				extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
					return strings.HasPrefix(entry, "rootfs/")
				})}
				_, err := extractor.Extract(src, format, t.TempDir())
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
				}
			})
		}
	}
}

func TestExtractRejectsAllowedAbsoluteSymlinkAncestors(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"},
				{name: "rootfs/sbin/init/tool", typeflag: tar.TypeSymlink, link: "safe"},
			}
			var src string
			if format == manifest.FormatZip {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			_, err := extractor.Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractRejectsRelativeSymlinksThroughAllowedAbsoluteSymlinks(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{manifest.FormatZip, manifest.FormatTarGz} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "rootfs/sbin/init", typeflag: tar.TypeSymlink, link: "/usr/local/bin/init"},
				{name: "foo", typeflag: tar.TypeSymlink, link: "bar"},
				{name: "bar", typeflag: tar.TypeSymlink, link: "rootfs/sbin/init"},
			}
			var src string
			if format == manifest.FormatZip {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			extractor := archive.Extractor{AbsoluteSymlinks: archive.AbsoluteSymlinkFunc(func(entry, _ string) bool {
				return strings.HasPrefix(entry, "rootfs/")
			})}
			_, err := extractor.Extract(src, format, t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractTarGz(t *testing.T) {
	src := writeTarGz(t, []entry{
		{name: "./pkg/", typeflag: tar.TypeDir},
		{name: "./pkg/tool", body: "tar tool", mode: 0o755, typeflag: tar.TypeReg},
		{name: "./pkg/tool-copy", typeflag: tar.TypeLink, link: "pkg/tool"},
	})
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "tar.gz", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "pkg", "tool"), "tar tool", 0o755)
	assertFile(t, filepath.Join(dest, "pkg", "tool-copy"), "tar tool", 0o755)
}

func TestExtractTarGzSymlinkInsideArchive(t *testing.T) {
	skipWithoutSymlinks(t)
	src := writeTarGz(t, []entry{
		{name: "pkg/libexec/tool", body: "real", mode: 0o755, typeflag: tar.TypeReg},
		{name: "pkg/bin/tool", typeflag: tar.TypeSymlink, link: "../libexec/tool"},
	})
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "tar.gz", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "pkg", "bin", "tool"), "real", 0o755)
}

func TestExtractTarBz2(t *testing.T) {
	dest := t.TempDir()
	if _, err := (archive.Extractor{}).Extract(filepath.Join("testdata", "tool.tar.bz2"), "tar.bz2", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "dir", "tool"), "bz2 tool\n", 0o755)
}

func TestExtractTarXz(t *testing.T) {
	src := writeTarXz(t, []entry{
		{name: "pkg/", typeflag: tar.TypeDir},
		{name: "pkg/tool", body: "xz tool", mode: 0o755, typeflag: tar.TypeReg},
	})
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "tar.xz", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "pkg", "tool"), "xz tool", 0o755)
}

func TestExtractGzUsesHeaderName(t *testing.T) {
	src := writeGz(t, "download.gz", "tool-darwin-arm64", "gz tool")
	dest := t.TempDir()

	created, err := archive.Extractor{}.Extract(src, "gz", dest)
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	want := filepath.Join(dest, "tool-darwin-arm64")
	if !slices.Equal(created, []string{want}) {
		t.Errorf("created = %v, want %v", created, want)
	}
	assertFile(t, want, "gz tool", 0o755)
}

func TestExtractGzFallsBackToArchiveName(t *testing.T) {
	src := writeGz(t, "tool-linux.gz", "", "gz tool")
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "gz", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "tool-linux"), "gz tool", 0o755)
}

func TestExtractGzIgnoresDirectoriesInHeaderName(t *testing.T) {
	src := writeGz(t, "download.gz", "../../evil", "gz tool")
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "gz", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "evil"), "gz tool", 0o755)
}

func TestExtractBinaryCopiesTheFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(src, []byte("binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()

	if _, err := (archive.Extractor{}).Extract(src, "binary", dest); err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	assertFile(t, filepath.Join(dest, "tool"), "binary", 0o755)
}

func TestExtractRejectsEntriesOutsideTheDestination(t *testing.T) {
	tests := []struct {
		name    string
		format  manifest.Format
		entries []entry
	}{
		{"zip parent traversal", "zip", []entry{{name: "../evil", body: "x"}}},
		{"zip nested traversal", "zip", []entry{{name: "a/../../evil", body: "x"}}},
		{"tar parent traversal", "tar.gz", []entry{{name: "../evil", body: "x", typeflag: tar.TypeReg}}},
		{"tar absolute path", "tar.gz", []entry{{name: "/tmp/evil", body: "x", typeflag: tar.TypeReg}}},
		{"symlink escaping", "tar.gz", []entry{{name: "link", typeflag: tar.TypeSymlink, link: "../outside"}}},
		{"nested symlink escaping", "tar.gz", []entry{{name: "a/b/link", typeflag: tar.TypeSymlink, link: "../../../outside"}}},
		{"absolute symlink", "tar.gz", []entry{{name: "link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}}},
		{"hard link escaping", "tar.gz", []entry{{name: "link", typeflag: tar.TypeLink, link: "../outside"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var src string
			if tt.format == "zip" {
				src = writeZip(t, tt.entries)
			} else {
				src = writeTarGz(t, tt.entries)
			}
			dest := filepath.Join(t.TempDir(), "dest")

			_, err := archive.Extractor{}.Extract(src, tt.format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "evil")); err == nil {
				t.Error("file was written outside the destination")
			}
		})
	}
}

func TestExtractRejectsUnsupportedFormats(t *testing.T) {
	for _, format := range []manifest.Format{"rar", manifest.FormatSDK} {
		if _, err := (archive.Extractor{}).Extract("unused", format, t.TempDir()); err == nil {
			t.Errorf("Extract(format %q) succeeded, want error", format)
		}
	}
}

func writeArchive(t *testing.T, format manifest.Format, entries []entry) string {
	t.Helper()
	switch format {
	case manifest.FormatZip:
		return writeZip(t, entries)
	case manifest.FormatTarGz:
		return writeTarGz(t, entries)
	case manifest.FormatTarXz:
		return writeTarXz(t, entries)
	default:
		t.Fatalf("writeArchive: unsupported format %q", format)
		return ""
	}
}

func writeZip(t *testing.T, entries []entry) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		header := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := fs.FileMode(e.mode)
		switch e.typeflag {
		case tar.TypeDir:
			mode = fs.ModeDir | 0o755
		case tar.TypeSymlink:
			mode = fs.ModeSymlink | 0o777
		}
		header.SetMode(mode)
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		body := e.body
		if e.typeflag == tar.TypeSymlink {
			body = cmp.Or(e.body, e.link)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return writeTemp(t, "archive.zip", buf.Bytes())
}

func writeTarGz(t *testing.T, entries []entry) string {
	t.Helper()
	return writeTar(t, "archive.tar.gz", func(w io.Writer) io.WriteCloser { return gzip.NewWriter(w) }, entries)
}

func writeTarXz(t *testing.T, entries []entry) string {
	t.Helper()
	return writeTar(t, "archive.tar.xz", func(w io.Writer) io.WriteCloser {
		xw, err := xz.NewWriter(w)
		if err != nil {
			t.Fatal(err)
		}
		return xw
	}, entries)
}

func writeTar(t *testing.T, name string, compress func(io.Writer) io.WriteCloser, entries []entry) string {
	t.Helper()
	var buf bytes.Buffer
	cw := compress(&buf)
	tw := tar.NewWriter(cw)
	for _, e := range entries {
		header := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.typeflag, Linkname: e.link, Size: int64(len(e.body))}
		if e.typeflag != tar.TypeReg {
			header.Size = 0
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cw.Close(); err != nil {
		t.Fatal(err)
	}
	return writeTemp(t, name, buf.Bytes())
}

func writeGz(t *testing.T, fileName, headerName, body string) string {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.Name = headerName
	if _, err := gw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return writeTemp(t, fileName, buf.Bytes())
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertFile(t *testing.T, path, body string, perm fs.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != body {
		t.Errorf("%s = %q, want %q", path, data, body)
	}
	if runtime.GOOS == "windows" {
		return // Windows has no Unix permission bits.
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != perm {
		t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), perm)
	}
}

func TestExtractRejectsChainedRelativeSymlinkEscapes(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{"zip", "tar.gz"} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "a/", typeflag: tar.TypeDir},
				{name: "a/b", typeflag: tar.TypeSymlink, link: ".."},
				{name: "a/b/c", typeflag: tar.TypeSymlink, link: ".."},
				{name: "a/b/c/evil", body: "evil", mode: 0o755, typeflag: tar.TypeReg},
			}
			var src string
			if format == "zip" {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			dest := filepath.Join(t.TempDir(), "dest")
			_, err := archive.Extractor{}.Extract(src, format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "evil")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("evil outside destination exists or Lstat failed unexpectedly: %v", err)
			}
		})
	}
}

func TestExtractRejectsSymlinkToSymlinkEscapeAndCycle(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, tt := range []struct {
		name    string
		entries []entry
	}{
		{
			name: "symlink target escape",
			entries: []entry{
				{name: "a/link1", typeflag: tar.TypeSymlink, link: ".."},
				{name: "a/x/link2", typeflag: tar.TypeSymlink, link: "../link1/.."},
			},
		},
		{
			name: "symlink cycle",
			entries: []entry{
				{name: "a/one", typeflag: tar.TypeSymlink, link: "two"},
				{name: "a/two", typeflag: tar.TypeSymlink, link: "one"},
			},
		},
	} {
		for _, format := range []manifest.Format{"zip", "tar.gz"} {
			t.Run(tt.name+"/"+string(format), func(t *testing.T) {
				var src string
				if format == "zip" {
					src = writeZip(t, tt.entries)
				} else {
					src = writeTarGz(t, tt.entries)
				}
				_, err := archive.Extractor{}.Extract(src, format, t.TempDir())
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
				}
			})
		}
	}
}

func TestExtractRejectsDuplicateSymlinkEntries(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{"zip", "tar.gz"} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "a/link", typeflag: tar.TypeSymlink, link: "../../evil"},
				{name: "a/link", typeflag: tar.TypeSymlink, link: "safe"},
			}
			var src string
			if format == "zip" {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			dest := filepath.Join(t.TempDir(), "dest")
			_, err := archive.Extractor{}.Extract(src, format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			if _, err := os.Lstat(filepath.Join(dest, "a", "link")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("duplicate symlink target was created or Lstat failed unexpectedly: %v", err)
			}
		})
	}
}

func TestExtractRejectsSymlinkAncestorOrdering(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{"zip", "tar.gz"} {
		t.Run(string(format), func(t *testing.T) {
			entries := []entry{
				{name: "a/b/d", typeflag: tar.TypeSymlink, link: "safe"},
				{name: "a/b", typeflag: tar.TypeSymlink, link: "safe"},
			}
			var src string
			if format == "zip" {
				src = writeZip(t, entries)
			} else {
				src = writeTarGz(t, entries)
			}
			dest := filepath.Join(t.TempDir(), "dest")
			_, err := archive.Extractor{}.Extract(src, format, dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
			for _, name := range []string{"a/b/d", "a/b"} {
				if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("partial symlink %q was created or Lstat failed unexpectedly: %v", name, err)
				}
			}
		})
	}
}

func TestExtractRejectsPreexistingSymlinkAncestors(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, format := range []manifest.Format{"zip", "tar.gz"} {
		for _, tt := range []struct {
			name    string
			entries []entry
		}{
			{"directory", []entry{{name: "ancestor/child", typeflag: tar.TypeDir}}},
			{"file", []entry{{name: "ancestor/file", body: "x", mode: 0o755, typeflag: tar.TypeReg}}},
			{"symlink", []entry{{name: "ancestor/link", typeflag: tar.TypeSymlink, link: "safe"}}},
		} {
			t.Run(string(format)+"/"+tt.name, func(t *testing.T) {
				dest := t.TempDir()
				outside := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(dest, "ancestor")); err != nil {
					t.Fatal(err)
				}
				var src string
				if format == "zip" {
					src = writeZip(t, tt.entries)
				} else {
					src = writeTarGz(t, tt.entries)
				}
				_, err := archive.Extractor{}.Extract(src, format, dest)
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
				}
			})
		}
	}

	for _, tt := range []struct {
		name    string
		entries []entry
	}{
		{"hard link", []entry{{name: "source", body: "x", mode: 0o755, typeflag: tar.TypeReg}, {name: "ancestor/link", typeflag: tar.TypeLink, link: "source"}}},
	} {
		t.Run("tar.gz/"+tt.name, func(t *testing.T) {
			dest := t.TempDir()
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dest, "ancestor")); err != nil {
				t.Fatal(err)
			}
			src := writeTarGz(t, tt.entries)
			_, err := archive.Extractor{}.Extract(src, "tar.gz", dest)
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}
}

func TestExtractRejectsHardLinkSourcesThatAreSymlinksOrDirectories(t *testing.T) {
	skipWithoutSymlinks(t)
	for _, tt := range []struct {
		name    string
		entries []entry
	}{
		{"symlink source", []entry{{name: "source", typeflag: tar.TypeSymlink, link: "real"}, {name: "link", typeflag: tar.TypeLink, link: "source"}}},
		{"directory source", []entry{{name: "source", typeflag: tar.TypeDir}, {name: "link", typeflag: tar.TypeLink, link: "source"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := writeTarGz(t, tt.entries)
			_, err := archive.Extractor{}.Extract(src, "tar.gz", t.TempDir())
			if !errors.Is(err, archive.ErrUnsafePath) {
				t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
			}
		})
	}

	t.Run("pre-existing symlink source", func(t *testing.T) {
		dest := t.TempDir()
		if err := os.Symlink("real", filepath.Join(dest, "source")); err != nil {
			t.Fatal(err)
		}
		src := writeTarGz(t, []entry{{name: "link", typeflag: tar.TypeLink, link: "source"}})
		_, err := archive.Extractor{}.Extract(src, "tar.gz", dest)
		if !errors.Is(err, archive.ErrUnsafePath) {
			t.Fatalf("Extract() error = %v, want ErrUnsafePath", err)
		}
	})
}

func skipWithoutSymlinks(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}
