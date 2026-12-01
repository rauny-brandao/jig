// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package archive unpacks downloaded tool assets into a directory. Every
// entry, symlink target and hard-link target must stay inside that
// directory; anything else is rejected with ErrUnsafePath.
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/rauny-brandao/jig/manifest"
	"github.com/ulikunitz/xz"
)

// ErrUnsafePath means an archive entry would be written outside the
// destination directory.
var ErrUnsafePath = errors.New("archive entry escapes destination")

// Extractor unpacks archives on the local filesystem. The zero value is ready
// to use.
type Extractor struct{}

// Extract unpacks archivePath into destDir according to format and returns
// the paths of the files and links it created. Supported formats are zip,
// tar.gz, tar.xz, tar.bz2, gz (a single compressed file) and binary (copied
// as is).
func (Extractor) Extract(archivePath string, format manifest.Format, destDir string) ([]string, error) {
	if info, err := os.Lstat(destDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fmt.Errorf("extract %s: %w: destination %q", archivePath, ErrUnsafePath, destDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("extract %s: inspect destination: %w", archivePath, err)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("extract %s: create destination: %w", archivePath, err)
	}
	if info, err := os.Lstat(destDir); err != nil {
		return nil, fmt.Errorf("extract %s: inspect destination: %w", archivePath, err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("extract %s: %w: destination %q", archivePath, ErrUnsafePath, destDir)
	}
	var (
		created []string
		err     error
	)
	switch format {
	case manifest.FormatZip:
		created, err = extractZip(archivePath, destDir)
	case manifest.FormatTarGz:
		created, err = extractCompressedTar(archivePath, destDir, func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) })
	case manifest.FormatTarXz:
		created, err = extractCompressedTar(archivePath, destDir, func(r io.Reader) (io.Reader, error) { return xz.NewReader(r) })
	case manifest.FormatTarBz2:
		created, err = extractCompressedTar(archivePath, destDir, func(r io.Reader) (io.Reader, error) { return bzip2.NewReader(r), nil })
	case manifest.FormatGz:
		created, err = extractGz(archivePath, destDir)
	case manifest.FormatBinary:
		created, err = copyBinary(archivePath, destDir)
	case manifest.FormatSDK:
		err = fmt.Errorf("format %q must be extracted as zip, tar.gz, tar.xz or tar.bz2", format)
	default:
		err = fmt.Errorf("unsupported format %q", format)
	}
	if err != nil {
		return nil, fmt.Errorf("extract %s: %w", archivePath, err)
	}
	return created, nil
}

type deferredSymlink struct {
	name       string
	linkTarget string
	target     string
}

func extractZip(archivePath, destDir string) ([]string, error) {
	r, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer func() { _ = r.Close() }()

	var (
		created  []string
		symlinks []deferredSymlink
	)
	for _, f := range r.File {
		target, err := entryPath(destDir, f.Name)
		if err != nil {
			return nil, err
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := ensureDir(destDir, target); err != nil {
				return nil, err
			}
		case mode&fs.ModeSymlink != 0:
			linkTarget, err := readZipLink(f)
			if err != nil {
				return nil, err
			}
			symlinks = append(symlinks, deferredSymlink{name: f.Name, linkTarget: linkTarget, target: target})
		default:
			if err := writeZipFile(destDir, f, target, mode); err != nil {
				return nil, err
			}
			created = append(created, target)
		}
	}
	linksCreated, err := createDeferredSymlinks(destDir, symlinks)
	if err != nil {
		return nil, err
	}
	created = append(created, linksCreated...)
	return created, nil
}

func readZipLink(f *zip.File) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", fmt.Errorf("open zip entry %s: %w", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	target, err := io.ReadAll(io.LimitReader(rc, 4096))
	if err != nil {
		return "", fmt.Errorf("read zip symlink %s: %w", f.Name, err)
	}
	return string(target), nil
}

func writeZipFile(destDir string, f *zip.File, target string, mode fs.FileMode) error {
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("open zip entry %s: %w", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	return writeFile(destDir, target, rc, mode)
}

func extractCompressedTar(archivePath, destDir string, decompress func(io.Reader) (io.Reader, error)) ([]string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	r, err := decompress(f)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	return extractTar(tar.NewReader(r), destDir)
}

type deferredHardLink struct {
	source string
	target string
}

func extractTar(tr *tar.Reader, destDir string) ([]string, error) {
	var (
		created   []string
		symlinks  []deferredSymlink
		hardLinks []deferredHardLink
	)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		target, err := entryPath(destDir, header.Name)
		if err != nil {
			return nil, err
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(destDir, target); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			if err := writeFile(destDir, target, tr, header.FileInfo().Mode()); err != nil {
				return nil, err
			}
			created = append(created, target)
		case tar.TypeSymlink:
			symlinks = append(symlinks, deferredSymlink{name: header.Name, linkTarget: header.Linkname, target: target})
		case tar.TypeLink:
			source, err := entryPath(destDir, header.Linkname)
			if err != nil {
				return nil, err
			}
			hardLinks = append(hardLinks, deferredHardLink{source: source, target: target})
		}
		// Devices, FIFOs and other special entries are never needed to run
		// a tool, so they are skipped.
	}
	for _, link := range hardLinks {
		if err := createHardLink(destDir, link.source, link.target); err != nil {
			return nil, err
		}
		created = append(created, link.target)
	}
	linksCreated, err := createDeferredSymlinks(destDir, symlinks)
	if err != nil {
		return nil, err
	}
	created = append(created, linksCreated...)
	return created, nil
}

// extractGz decompresses a single gzip-compressed file. It is named after
// the gzip header when present, otherwise after the archive minus ".gz".
func extractGz(archivePath, destDir string) ([]string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	defer func() { _ = gr.Close() }()

	name := strings.TrimSuffix(filepath.Base(archivePath), ".gz")
	if gr.Name != "" {
		name = filepath.Base(filepath.FromSlash(gr.Name))
	}
	target, err := entryPath(destDir, name)
	if err != nil {
		return nil, err
	}
	if err := writeFile(destDir, target, gr, 0o755); err != nil {
		return nil, err
	}
	return []string{target}, nil
}

func copyBinary(archivePath, destDir string) ([]string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open binary: %w", err)
	}
	defer func() { _ = f.Close() }()

	target := filepath.Join(destDir, filepath.Base(archivePath))
	if err := writeFile(destDir, target, f, 0o755); err != nil {
		return nil, err
	}
	return []string{target}, nil
}

// entryPath joins a slash-separated archive entry name onto destDir,
// rejecting names that would land outside it.
func entryPath(destDir, name string) (string, error) {
	rel := filepath.FromSlash(name)
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, name)
	}
	return filepath.Join(destDir, rel), nil
}

func ensureDir(destDir, target string) error {
	if err := validateAncestors(destDir, target); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: directory target %q is a symlink", ErrUnsafePath, target)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: directory target %q is not a directory", ErrUnsafePath, target)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect directory %s: %w", target, err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", target, err)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("inspect directory %s: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: directory target %q is unsafe", ErrUnsafePath, target)
	}
	return nil
}

func validateAncestors(destDir, target string) error {
	destDir = filepath.Clean(destDir)
	target = filepath.Clean(target)
	info, err := os.Lstat(destDir)
	if err != nil {
		return fmt.Errorf("inspect destination %s: %w", destDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: destination %q is unsafe", ErrUnsafePath, destDir)
	}
	rel, err := filepath.Rel(destDir, target)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: target %q", ErrUnsafePath, target)
	}
	if rel == "." {
		return nil
	}
	current := destDir
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect path component %s: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: path component %q is a symlink", ErrUnsafePath, current)
		}
		if current != target && !info.IsDir() {
			return fmt.Errorf("%w: path component %q is not a directory", ErrUnsafePath, current)
		}
	}
	return nil
}

func createHardLink(destDir, source, target string) error {
	if err := validateAncestors(destDir, source); err != nil {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: hard-link source %q does not exist", ErrUnsafePath, source)
		}
		return fmt.Errorf("inspect hard-link source %s: %w", source, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: hard-link source %q is a symlink", ErrUnsafePath, source)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: hard-link source %q is a directory", ErrUnsafePath, source)
	}
	if err := validateAncestors(destDir, target); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return fmt.Errorf("%w: hard-link target %q is unsafe", ErrUnsafePath, target)
		}
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("remove hard-link target %s: %w", target, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect hard-link target %s: %w", target, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create directory for %s: %w", target, err)
	}
	if err := os.Link(source, target); err != nil {
		return fmt.Errorf("create hard link %s: %w", target, err)
	}
	return nil
}

func cleanArchiveName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	clean := path.Clean(name)
	if clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: archive name %q", ErrUnsafePath, name)
	}
	return clean, nil
}

func createDeferredSymlinks(destDir string, symlinks []deferredSymlink) ([]string, error) {
	links := make(map[string]deferredSymlink, len(symlinks))
	ordered := make([]deferredSymlink, 0, len(symlinks))
	for _, link := range symlinks {
		name, err := cleanArchiveName(link.name)
		if err != nil {
			return nil, err
		}
		link.name = name
		link.linkTarget = strings.ReplaceAll(link.linkTarget, "\\", "/")
		if link.linkTarget == "" || path.IsAbs(link.linkTarget) || strings.HasPrefix(link.linkTarget, "/") ||
			strings.HasPrefix(link.linkTarget, `\`) || strings.Contains(link.linkTarget, ":") {
			return nil, fmt.Errorf("%w: symlink %q points to %q", ErrUnsafePath, link.name, link.linkTarget)
		}
		if _, exists := links[name]; exists {
			return nil, fmt.Errorf("%w: duplicate symlink %q", ErrUnsafePath, name)
		}
		target, err := entryPath(destDir, name)
		if err != nil {
			return nil, err
		}
		link.target = target
		links[name] = link
		ordered = append(ordered, link)
	}

	for _, link := range ordered {
		for ancestor := path.Dir(link.name); ancestor != "." && ancestor != ""; ancestor = path.Dir(ancestor) {
			if _, isSymlink := links[ancestor]; isSymlink {
				return nil, fmt.Errorf("%w: symlink %q has symlink ancestor %q", ErrUnsafePath, link.name, ancestor)
			}
		}
		start := path.Dir(link.name) + "/" + link.linkTarget
		if _, err := resolveArchiveSymlinks(destDir, start, links); err != nil {
			return nil, fmt.Errorf("%w: symlink %q points to %q", ErrUnsafePath, link.name, link.linkTarget)
		}
	}

	for _, link := range ordered {
		if err := validateAncestors(destDir, link.target); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(link.target); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
				return nil, fmt.Errorf("%w: symlink target %q is unsafe", ErrUnsafePath, link.target)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect symlink target %s: %w", link.target, err)
		}
	}

	created := make([]string, 0, len(ordered))
	for _, link := range ordered {
		if err := validateAncestors(destDir, link.target); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(link.target); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
				return nil, fmt.Errorf("%w: symlink target %q is unsafe", ErrUnsafePath, link.target)
			}
			if err := os.Remove(link.target); err != nil {
				return nil, fmt.Errorf("remove symlink target %s: %w", link.target, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect symlink target %s: %w", link.target, err)
		}
		if err := os.MkdirAll(filepath.Dir(link.target), 0o755); err != nil {
			return nil, fmt.Errorf("create directory for %s: %w", link.target, err)
		}
		if err := os.Symlink(filepath.FromSlash(link.linkTarget), link.target); err != nil {
			return nil, fmt.Errorf("create symlink %s: %w", link.target, err)
		}
		created = append(created, link.target)
	}
	return created, nil
}

func resolveArchiveSymlinks(destDir, start string, links map[string]deferredSymlink) (string, error) {
	if start == ".." || strings.HasPrefix(start, "../") || path.IsAbs(start) {
		return "", fmt.Errorf("%w: resolved path %q", ErrUnsafePath, start)
	}
	pending := splitArchivePath(start)
	resolved := make([]string, 0, len(pending))
	seen := make(map[string]int)
	expansions := 0
	for len(pending) != 0 {
		component := pending[0]
		pending = pending[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return "", fmt.Errorf("%w: resolved path escapes destination", ErrUnsafePath)
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, component)
		prefix := path.Join(resolved...)
		if link, ok := links[prefix]; ok {
			if seen[prefix] != 0 {
				return "", fmt.Errorf("%w: symlink cycle at %q", ErrUnsafePath, prefix)
			}
			seen[prefix]++
			expansions++
			if expansions > 256 {
				return "", fmt.Errorf("%w: symlink expansion limit", ErrUnsafePath)
			}
			base := path.Dir(prefix)
			if base == "." {
				resolved = nil
			} else {
				resolved = splitArchivePath(base)
			}
			pending = append(splitArchivePath(link.linkTarget), pending...)
			continue
		}
		filesystemPath := filepath.Join(destDir, filepath.FromSlash(prefix))
		if info, err := os.Lstat(filesystemPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%w: resolved path traverses symlink %q", ErrUnsafePath, filesystemPath)
			}
			if len(pending) != 0 && !info.IsDir() {
				return "", fmt.Errorf("%w: resolved path traverses non-directory %q", ErrUnsafePath, filesystemPath)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect resolved path %s: %w", filesystemPath, err)
		}
	}
	return path.Join(resolved...), nil
}

func splitArchivePath(name string) []string {
	if name == "" || name == "." {
		return nil
	}
	return strings.Split(name, "/")
}

// writeFile writes r to path with mode's permission bits (0644 when none are
// set), replacing an existing regular file only.
func writeFile(destDir, target string, r io.Reader, mode fs.FileMode) error {
	if err := validateAncestors(destDir, target); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return fmt.Errorf("%w: file target %q is unsafe", ErrUnsafePath, target)
		}
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("remove file target %s: %w", target, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect file target %s: %w", target, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create directory for %s: %w", target, err)
	}
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return fmt.Errorf("write %s: %w", target, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close %s: %w", target, err)
	}
	return nil
}
