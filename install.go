// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jig

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rauny-brandao/jig/fetch"
	"github.com/rauny-brandao/jig/internal/check"
	"github.com/rauny-brandao/jig/manifest"
)

const (
	_binaryPerm = 0o755
	_dirPerm    = 0o755
)

type downloadError struct {
	err error
}

func (e *downloadError) Error() string { return e.err.Error() }
func (e *downloadError) Unwrap() error { return e.err }

type nonDownloadError struct {
	err error
}

func (e *nonDownloadError) Error() string { return e.err.Error() }
func (e *nonDownloadError) Unwrap() error { return e.err }

type invalidManifestSHA256Error struct {
	err error
}

func (e *invalidManifestSHA256Error) Error() string { return e.err.Error() }
func (e *invalidManifestSHA256Error) Unwrap() error { return e.err }

func wrapNonDownloadError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*nonDownloadError](err); ok {
		return err
	}
	return &nonDownloadError{err: err}
}

func wrapDownloadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrChecksumMismatch) {
		msg := err.Error()
		if strings.HasPrefix(msg, "download ") || strings.HasPrefix(msg, "download:") {
			return err
		}
		return fmt.Errorf("download: %w", err)
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "download ") || strings.HasPrefix(msg, "download:") {
		return &downloadError{err: err}
	}
	return &downloadError{err: fmt.Errorf("download: %w", err)}
}

// installTool downloads, verifies and installs one tool. The download and
// extraction live in a per-tool cache directory that is removed afterwards,
// and each binary is written beside its destination and renamed into place,
// so a failed install never leaves a half-written binary.
func (j *Jig) installTool(ctx context.Context, action Action) (InstallInfo, error) {
	asset := action.Asset
	if !check.IsSHA256(asset.SHA256) {
		return InstallInfo{}, &invalidManifestSHA256Error{err: fmt.Errorf("sha256 %q in manifest is not 64 lowercase hex characters", asset.SHA256)}
	}
	if err := j.validateSDKLayout(asset); err != nil {
		return InstallInfo{}, wrapNonDownloadError(err)
	}
	if asset.ArchiveFormat == manifest.FormatSDK && asset.SymlinkBin {
		if _, ok := j.deps.FS.(Symlinker); !ok {
			return InstallInfo{}, wrapNonDownloadError(errors.New("FormatSDK symlink_bin requires filesystem support for symbolic links (jig.Symlinker)"))
		}
		if _, err := j.sdkSymlinkTarget(asset); err != nil {
			return InstallInfo{}, wrapNonDownloadError(err)
		}
	}

	work := filepath.Join(j.dirs.Cache, action.Name)
	if err := j.removeIfExists(work); err != nil {
		return InstallInfo{}, wrapNonDownloadError(fmt.Errorf("clear cache %s: %w", work, err))
	}
	for _, dir := range []string{work, j.dirs.Bin} {
		if err := j.deps.FS.MkdirAll(dir, _dirPerm); err != nil {
			return InstallInfo{}, wrapNonDownloadError(fmt.Errorf("create %s: %w", dir, err))
		}
	}
	defer func() { _ = j.removeIfExists(work) }()

	download := filepath.Join(work, "download", downloadName(action.Name, asset.URL))
	if err := j.deps.FS.MkdirAll(filepath.Dir(download), _dirPerm); err != nil {
		return InstallInfo{}, wrapNonDownloadError(fmt.Errorf("create %s: %w", filepath.Dir(download), err))
	}
	if err := j.download(ctx, asset, download); err != nil {
		return InstallInfo{}, err
	}

	info := ExtractInfo{Name: action.Name, Version: action.To, Asset: asset}
	var (
		installedPath string
		err           error
	)
	switch asset.ArchiveFormat {
	case manifest.FormatBinary:
		installedPath = j.BinaryPath(asset)
		err = j.place(ctx, download, installedPath)
	case manifest.FormatSDK:
		installedPath, err = j.installSDK(info, download, work)
	default:
		installedPath, err = j.installFromArchive(ctx, info, download, work)
	}
	if err != nil {
		return InstallInfo{}, wrapNonDownloadError(err)
	}

	j.cleanupHomePaths(action.Tool.CleanupPaths)

	return InstallInfo{Name: action.Name, Version: action.To, Asset: asset, Path: installedPath}, nil
}

// download fetches the asset to dest and verifies its checksum, streaming
// the verification when the Fetcher supports it.
func (j *Jig) download(ctx context.Context, asset manifest.Asset, dest string) error {
	if vf, ok := j.deps.Fetcher.(VerifyingFetcher); ok {
		if err := vf.DownloadVerified(ctx, asset.URL, dest, asset.SHA256); err != nil {
			return wrapDownloadError(err)
		}
		return nil
	}
	if err := j.deps.Fetcher.Download(ctx, asset.URL, dest); err != nil {
		return wrapDownloadError(err)
	}
	data, err := j.deps.FS.ReadFile(dest)
	if err != nil {
		return wrapNonDownloadError(fmt.Errorf("read download: %w", err))
	}
	if err := fetch.VerifySHA256(data, asset.SHA256); err != nil {
		_ = j.deps.FS.Remove(dest)
		return fmt.Errorf("verify download: %w", err)
	}
	return nil
}

// extract uses an optional per-tool extractor when the dependency provides one.
func (j *Jig) extract(info ExtractInfo, archivePath string, format manifest.Format, destDir string) ([]string, error) {
	if extractor, ok := j.deps.Extractor.(AssetExtractor); ok {
		callbackInfo := info
		callbackInfo.Asset.ExtraBinaries = slices.Clone(info.Asset.ExtraBinaries)
		return extractor.ExtractAsset(callbackInfo, archivePath, format, destDir)
	}
	return j.deps.Extractor.Extract(archivePath, format, destDir)
}

func (j *Jig) installFromArchive(ctx context.Context, info ExtractInfo, archivePath, work string) (string, error) {
	asset := info.Asset
	extracted := filepath.Join(work, "extract")
	if _, err := j.extract(info, archivePath, asset.ArchiveFormat, extracted); err != nil {
		return "", fmt.Errorf("extract: %w", err)
	}

	binary := j.BinaryPath(asset)
	src := filepath.Join(extracted, filepath.FromSlash(cmp.Or(asset.BinaryPath, asset.BinaryName)))
	if err := j.place(ctx, src, binary); err != nil {
		return "", err
	}
	for _, extra := range asset.ExtraBinaries {
		src := filepath.Join(extracted, filepath.FromSlash(extra))
		if err := j.place(ctx, src, filepath.Join(j.dirs.Bin, path.Base(extra))); err != nil {
			return "", err
		}
	}
	return binary, nil
}

// installSDK stages the archive's SDK directory beside its destination,
// replacing a previous copy atomically and restoring it if a swap fails.
func (j *Jig) installSDK(info ExtractInfo, archivePath, work string) (string, error) {
	asset := info.Asset
	extracted := filepath.Join(work, "extract")
	if _, err := j.extract(info, archivePath, sdkArchiveFormat(asset.URL), extracted); err != nil {
		return "", fmt.Errorf("extract: %w", err)
	}
	src := filepath.Join(extracted, filepath.FromSlash(asset.SDKDir))
	if !j.deps.FS.Exists(src) {
		if asset.SDKDir == manifest.ArchiveRoot {
			return "", errors.New("archive root is empty")
		}
		return "", fmt.Errorf("archive has no %q directory", asset.SDKDir)
	}

	if asset.SymlinkBin || asset.BinaryPath != "" {
		relBin := j.sdkRelBinaryPath(asset)
		binary := filepath.Join(src, relBin)
		if !j.deps.FS.Exists(binary) {
			if asset.SDKDir == manifest.ArchiveRoot {
				return "", fmt.Errorf("archive root has no executable %q", filepath.ToSlash(relBin))
			}
			return "", fmt.Errorf("archive SDK %q has no executable %q", asset.SDKDir, filepath.ToSlash(relBin))
		}
	}

	var symlinker Symlinker
	if asset.SymlinkBin {
		symlinker, _ = j.deps.FS.(Symlinker)
	}

	dest := j.SDKPath(asset)
	staging := dest + ".jig-new"
	if err := j.removeIfExists(staging); err != nil {
		return "", fmt.Errorf("clear %s: %w", staging, err)
	}
	if err := j.deps.FS.MkdirAll(filepath.Dir(dest), _dirPerm); err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(dest), err)
	}
	if err := j.deps.FS.Rename(src, staging); err != nil {
		return "", fmt.Errorf("stage %s beside destination: %w", sdkLabel(asset.SDKDir), err)
	}

	backup := dest + ".jig-old"
	if err := j.removeIfExists(backup); err != nil {
		_ = j.removeIfExists(staging)
		return "", fmt.Errorf("clear %s: %w", backup, err)
	}
	hadPrevious := j.deps.FS.Exists(dest)
	if hadPrevious {
		if err := j.deps.FS.Rename(dest, backup); err != nil {
			_ = j.removeIfExists(staging)
			return "", fmt.Errorf("move previous %s aside: %w", dest, err)
		}
	}
	if err := j.deps.FS.Rename(staging, dest); err != nil {
		var restoreErr error
		if hadPrevious {
			restoreErr = j.deps.FS.Rename(backup, dest)
		}
		_ = j.removeIfExists(staging)
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous %s: %w", dest, restoreErr))
		}
		return "", fmt.Errorf("move %s into place: %w", sdkLabel(asset.SDKDir), err)
	}

	if asset.SymlinkBin {
		binLink := filepath.Join(j.dirs.Bin, asset.BinaryName)
		tmpLink := binLink + ".jig-new"
		if err := j.removeIfExists(tmpLink); err != nil {
			rollbackErr := j.rollbackSDK(dest, backup, hadPrevious)
			return "", errors.Join(fmt.Errorf("clear %s: %w", tmpLink, err), rollbackErr)
		}
		targetBin, err := j.sdkSymlinkTarget(asset)
		if err != nil {
			rollbackErr := j.rollbackSDK(dest, backup, hadPrevious)
			return "", errors.Join(err, rollbackErr)
		}
		if err := symlinker.Symlink(targetBin, tmpLink); err != nil {
			_ = j.removeIfExists(tmpLink)
			rollbackErr := j.rollbackSDK(dest, backup, hadPrevious)
			return "", errors.Join(fmt.Errorf("create symlink %s: %w", tmpLink, err), rollbackErr)
		}
		if err := j.deps.FS.Rename(tmpLink, binLink); err != nil {
			_ = j.removeIfExists(tmpLink)
			rollbackErr := j.rollbackSDK(dest, backup, hadPrevious)
			return "", errors.Join(fmt.Errorf("install symlink %s: %w", binLink, err), rollbackErr)
		}
	}

	_ = j.removeIfExists(backup)
	return dest, nil
}

func sdkLabel(sdkDir string) string {
	if sdkDir == manifest.ArchiveRoot {
		return "archive root"
	}
	return sdkDir
}

// rollbackSDK restores the previous SDK after a symlink operation fails.
func (j *Jig) rollbackSDK(dest, backup string, hadPrevious bool) error {
	var errs []error
	if err := j.removeIfExists(dest); err != nil {
		errs = append(errs, fmt.Errorf("remove failed SDK %s: %w", dest, err))
	}
	if hadPrevious {
		if err := j.deps.FS.Rename(backup, dest); err != nil {
			errs = append(errs, fmt.Errorf("restore previous %s: %w", dest, err))
		}
	}
	return errors.Join(errs...)
}

// removeIfExists removes path when it exists. Checking first keeps jig
// working with filesystems whose Remove rejects missing paths.
func (j *Jig) removeIfExists(path string) error {
	if !j.deps.FS.Exists(path) {
		return nil
	}
	return j.deps.FS.Remove(path)
}

var oldBackupSequence atomic.Uint64

// uniqueOldBackupPath finds a distinct, unused Windows backup sibling for dest.
// The timestamp and monotonic sequence make candidates stable and unique.
func (j *Jig) uniqueOldBackupPath(dest string) (string, error) {
	const attempts = 1000
	base := dest + ".jig-old."
	stamp := time.Now().UnixNano()
	for range attempts {
		sequence := oldBackupSequence.Add(1)
		candidate := fmt.Sprintf("%s%d-%d", base, stamp, sequence)
		if !j.deps.FS.Exists(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("find unused backup path for %s", dest)
}

// isStaleBackupName reports whether name has the strict Windows backup shape:
// a non-empty prefix followed by .jig-old. and a <digits>-<digits> suffix.
func isStaleBackupName(name string) bool {
	marker := ".jig-old."
	index := strings.LastIndex(name, marker)
	if index <= 0 {
		return false
	}
	prefix, suffix := name[:index], name[index+len(marker):]
	if prefix == "" || suffix == "" {
		return false
	}
	left, right, found := strings.Cut(suffix, "-")
	if !found || left == "" || right == "" || strings.Contains(right, "-") {
		return false
	}
	for _, s := range []string{left, right} {
		for i := range len(s) {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
	}
	return true
}

// sweepStaleBinaries best-effort removes unlocked, regular stale Windows backup
// binaries from Dirs.Bin. It does not follow symlinks or remove directories.
func (j *Jig) sweepStaleBinaries(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if j.platform.OS != "windows" {
		return
	}
	reader, ok := j.deps.FS.(DirReader)
	if !ok {
		return
	}
	entries, err := reader.ReadDir(j.dirs.Bin)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !isStaleBackupName(name) {
			continue
		}
		j.tryRemoveFile(filepath.Join(j.dirs.Bin, name))
	}
}

// tryRemoveFile removes a single file without recursive RemoveAll retries when
// the filesystem supports the optional FileRemover interface.
func (j *Jig) tryRemoveFile(path string) {
	if remover, ok := j.deps.FS.(FileRemover); ok {
		_ = remover.RemoveFile(path)
		return
	}
	_ = j.deps.FS.Remove(path)
}

// place installs the file at src as an executable at dest.
func (j *Jig) place(ctx context.Context, src, dest string) error {
	data, err := j.deps.FS.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	tmp := dest + ".jig-new"
	if err := j.deps.FS.WriteFile(tmp, data, _binaryPerm); err != nil {
		_ = j.deps.FS.Remove(tmp)
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := j.deps.FS.Chmod(tmp, _binaryPerm); err != nil {
		_ = j.deps.FS.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}

	// On Windows, rename the current executable aside so a running process
	// keeps its opened file while the staged replacement moves into dest.
	// The backup is best-effort cleaned afterward and restored if the swap fails.
	if j.platform.OS == "windows" && j.deps.FS.Exists(dest) {
		if reader, ok := j.deps.FS.(DirReader); ok {
			if _, err := reader.ReadDir(dest); err == nil {
				_ = j.deps.FS.Remove(tmp)
				return fmt.Errorf("install %s: destination is a directory", dest)
			}
		}
		oldPath, err := j.uniqueOldBackupPath(dest)
		if err != nil {
			_ = j.deps.FS.Remove(tmp)
			return err
		}
		if err := j.deps.FS.Rename(dest, oldPath); err != nil {
			_ = j.deps.FS.Remove(tmp)
			return fmt.Errorf("move previous %s aside: %w", dest, err)
		}
		if err := j.deps.FS.Rename(tmp, dest); err != nil {
			restoreErr := j.deps.FS.Rename(oldPath, dest)
			_ = j.deps.FS.Remove(tmp)
			if restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore previous %s: %w", dest, restoreErr))
			}
			return fmt.Errorf("install %s: %w", dest, err)
		}
		j.tryRemoveFile(oldPath)
	} else if err := j.deps.FS.Rename(tmp, dest); err != nil {
		_ = j.deps.FS.Remove(tmp)
		return fmt.Errorf("install %s: %w", dest, err)
	}
	if j.platform.OS == "darwin" {
		// Downloads can carry the quarantine attribute, which makes
		// Gatekeeper block the binary. Its absence is not an error.
		_, _ = j.deps.Runner.Run(ctx, "xattr", "-d", "com.apple.quarantine", dest)
	}
	return nil
}

// cleanupHomePaths removes stale home-relative paths. It is best effort:
// unsafe or missing paths are skipped and errors are ignored.
func (j *Jig) cleanupHomePaths(paths []string) {
	if j.dirs.Home == "" {
		return
	}
	for _, p := range paths {
		if check.IsLocalPath(p) {
			_ = j.deps.FS.Remove(filepath.Join(j.dirs.Home, filepath.FromSlash(p)))
		}
	}
}

// downloadName picks the file name for a download: the last element of the
// URL path, which extractors use to name a single decompressed file, or the
// tool name when the URL has no usable one.
func downloadName(tool, rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		if base := path.Base(u.Path); check.IsPlainName(base) {
			return base
		}
	}
	return tool
}

// sdkArchiveFormat is the archive format an SDK asset is packed in, judged by
// its URL.
func sdkArchiveFormat(rawURL string) manifest.Format {
	p := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		p = u.Path
	}
	switch {
	case strings.HasSuffix(p, ".zip"):
		return manifest.FormatZip
	case strings.HasSuffix(p, ".tar.xz"), strings.HasSuffix(p, ".txz"):
		return manifest.FormatTarXz
	case strings.HasSuffix(p, ".tar.bz2"), strings.HasSuffix(p, ".tbz2"):
		return manifest.FormatTarBz2
	default:
		return manifest.FormatTarGz
	}
}
