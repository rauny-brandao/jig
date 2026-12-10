// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jig

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rauny-brandao/jig/fetch"
	"github.com/rauny-brandao/jig/internal/check"
	"github.com/rauny-brandao/jig/manifest"
)

// ErrChecksumMismatch means a download did not match the manifest's checksum.
var ErrChecksumMismatch = fetch.ErrChecksumMismatch

// ErrHook identifies an error returned by a post-install hook.
var ErrHook = errors.New("post-install hook")

// RetryPolicy configures retries for transient install failures in Apply.
type RetryPolicy struct {
	// Attempts is the maximum number of attempts (including the first try).
	// Values <= 1 disable retries.
	Attempts int
	// BaseDelay is the delay before the first retry; subsequent retries
	// double it (BaseDelay << (retryIndex - 1)). Zero retries immediately.
	BaseDelay time.Duration
	// ShouldRetry decides whether a failed install attempt may be retried. When
	// nil, DefaultShouldRetry is used. The callback may run concurrently for independent actions and must therefore be safe for
	// concurrent use. It is not called on the final attempt or when Attempts
	// is 1 or less. Remove actions, ErrNotInstalled, ErrUnknownKind,
	// ErrChecksumMismatch, ErrHook, ErrRequirementFailed, unsupported
	// platforms, invalid manifests, extraction/place errors, and caller-context
	// cancellation or expiry are never retried regardless of this callback.
	ShouldRetry func(action Action, err error) bool
}

// WithRetry configures retries for transient install failures.
func WithRetry(policy RetryPolicy) Option {
	return func(j *Jig) { j.retry = policy }
}

// neverRetry reports errors that cannot become successful when retried.
func neverRetry(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if _, ok := errors.AsType[*nonDownloadError](err); ok {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if _, wrappedURL := errors.AsType[*url.Error](err); wrappedURL {
			return false
		}
		if _, wrappedOp := errors.AsType[*net.OpError](err); wrappedOp {
			return false
		}
		return true
	}
	if errors.Is(err, ErrNotInstalled) ||
		errors.Is(err, ErrUnknownKind) ||
		errors.Is(err, ErrChecksumMismatch) ||
		errors.Is(err, ErrHook) ||
		errors.Is(err, ErrRequirementFailed) ||
		errors.Is(err, manifest.ErrPlatformNotSupported) {
		return true
	}
	if _, ok := errors.AsType[*invalidManifestSHA256Error](err); ok {
		return true
	}
	return false
}

// DefaultShouldRetry reports whether action's tool download or network error
// is considered transient. Extras do not retry by default. Custom Fetcher
// download errors are transient unless they wrap a permanent *fetch.StatusError,
// ErrChecksumMismatch, or context.Canceled.
func DefaultShouldRetry(action Action, err error) bool {
	if err == nil || action.Kind != KindTool || action.Op == OpRemove {
		return false
	}
	if neverRetry(err) {
		return false
	}

	if statusErr, ok := errors.AsType[*fetch.StatusError](err); ok {
		return statusErr.StatusCode == http.StatusRequestTimeout ||
			statusErr.StatusCode == http.StatusTooManyRequests ||
			statusErr.StatusCode >= 500 && statusErr.StatusCode <= 599
	}

	if errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		if _, wrappedURL := errors.AsType[*url.Error](err); wrappedURL {
			return true
		}
		if _, wrappedOp := errors.AsType[*net.OpError](err); wrappedOp {
			return true
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	if _, ok := errors.AsType[*downloadError](err); ok {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// FS is the filesystem jig installs into.
type FS interface {
	ReadFile(name string) ([]byte, error)
	WriteFile(name string, data []byte, perm fs.FileMode) error
	MkdirAll(path string, perm fs.FileMode) error
	// Exists reports whether anything exists at path. Implementations use
	// Lstat semantics: a final symlink exists even when its target is missing.
	Exists(path string) bool
	// Remove deletes path and everything below it, using Lstat semantics so a
	// final symlink is removed itself rather than its target. A missing path is
	// not an error.
	Remove(path string) error
	// Rename moves a file or directory, replacing an existing file at
	// newpath. It operates on symlinks themselves without following a final
	// symlink.
	Rename(oldpath, newpath string) error
	Chmod(name string, mode fs.FileMode) error
}

// Symlinker is an optional interface implemented by FS implementations
// that support symbolic links, used by FormatSDK assets with SymlinkBin.
// On Windows, creating symlinks requires Developer Mode or the
// SeCreateSymbolicLinkPrivilege.
type Symlinker interface {
	Symlink(oldname, newname string) error
}

// DirReader is an optional interface implemented by FS implementations
// that can list directory entries. Entries follow os.ReadDir/Lstat semantics:
// directories and symlinks are identified by their entry metadata rather than
// following a final symlink. FS wrappers should forward ReadDir. It is used to
// sweep stale Windows backup binaries (*.jig-old.*) from Dirs.Bin.
type DirReader interface {
	ReadDir(name string) ([]fs.DirEntry, error)
}

// FileRemover is an optional interface implemented by FS implementations
// that can delete a single file or symbolic link in one attempt without
// retrying on Windows file-in-use errors. jig uses it for best-effort
// cleanup of Windows backup binaries (*.jig-old.*) so locked executables
// do not stall installs or sweeps. FS wrappers should forward RemoveFile
// alongside Symlink and ReadDir.
type FileRemover interface {
	RemoveFile(path string) error
}

// Fetcher downloads a URL to a local file.
type Fetcher interface {
	Download(ctx context.Context, url, dest string) error
}

// VerifyingFetcher is a Fetcher that can check the SHA-256 while it
// downloads. jig uses DownloadVerified when available; otherwise it reads
// the downloaded file back to verify it. DownloadVerified must leave nothing
// at dest when the checksum does not match and checksum mismatches must wrap
// ErrChecksumMismatch.
type VerifyingFetcher interface {
	Fetcher
	DownloadVerified(ctx context.Context, url, dest, sha256 string) error
}

// Extractor unpacks an archive of the given manifest.Format into destDir and
// returns the paths it created.
type Extractor interface {
	Extract(archivePath string, format manifest.Format, destDir string) ([]string, error)
}

// ExtractInfo identifies the tool asset an extractor is handling.
type ExtractInfo struct {
	// Name is the action's tool name.
	Name string
	// Version is the action's pinned version. It is empty for an unpinned tool.
	Version string
	// Asset is the resolved platform asset, with {version} replaced.
	Asset manifest.Asset
}

// AssetExtractor is an optional extractor interface for tool archives and SDKs.
// When it is present, jig calls ExtractAsset instead of Extract. If a dependency
// only implements Extractor, fallback behavior is unchanged and the call goes
// through Extract. host.Deps uses a strict Extractor. Wrappers of an Extractor
// should forward ExtractAsset, as with Symlinker and DirReader.
type AssetExtractor interface {
	Extractor
	ExtractAsset(info ExtractInfo, archivePath string, format manifest.Format, destDir string) ([]string, error)
}

// CommandResult is the captured outcome of a command that ran.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs external commands. A command that starts and exits non-zero
// returns its result and a nil error; an error means it could not run.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (CommandResult, error)
	// RunWithEnv is Run with extra environment variables ("KEY=value").
	RunWithEnv(ctx context.Context, env []string, name string, args ...string) (CommandResult, error)
}

// Deps are the side-effecting dependencies jig uses. Package host provides
// real implementations and package jigtest in-memory fakes.
type Deps struct {
	FS        FS
	Fetcher   Fetcher
	Extractor Extractor
	Runner    Runner
	// Getenv reads environment variables for handlers; nil means every
	// variable is unset.
	Getenv func(key string) string
}

// Dirs are the directories jig manages. Concurrent Apply calls sharing the
// same Dirs are not supported.
type Dirs struct {
	// Base holds SDK-format tools, each under Base/<install_dir>, or Base/<sdk_dir>
	// when InstallDir is empty.
	Base string
	// Bin holds installed binaries. On Windows, Apply sweeps stale
	// *.jig-old.* backup binaries from Bin before starting actions.
	// Concurrent Apply calls sharing the same Dirs are not supported.
	Bin string
	// Cache holds downloads while they are installed. It must be on the
	// same filesystem as Base so SDK directories can be moved into place.
	Cache string
	// Home is the directory cleanup_paths are relative to. When empty,
	// cleanup_paths are ignored.
	Home string
}

// InstallInfo describes an item that was just installed, for post-install
// hooks. Env is always set. Asset and Path are set for tools. Extra is set
// for extras.
type InstallInfo struct {
	Name    string
	Version string
	Env     Env `json:"-"`
	Asset   manifest.Asset
	Extra   manifest.Extra
	// Path is the installed binary, or the SDK directory for FormatSDK.
	Path string
}

// PostInstallHook runs after a tool or extra is installed. An error marks the
// install as failed.
type PostInstallHook func(ctx context.Context, info InstallInfo) error

// Option configures a Jig.
type Option func(*Jig)

// WithParallelism sets how many tools are checked or installed at once.
// Values below 1 are treated as 1. The default is 4.
func WithParallelism(n int) Option {
	return func(j *Jig) { j.parallelism = max(n, 1) }
}

// WithPostInstall registers a hook that runs after the named tool or extra
// installs.
func WithPostInstall(name string, hook PostInstallHook) Option {
	return func(j *Jig) { j.postInstall[name] = hook }
}

// WithHandlers registers handlers for extra kinds, replacing any handler
// already registered for the same kind.
func WithHandlers(handlers ...Handler) Option {
	return func(j *Jig) {
		for _, h := range handlers {
			j.handlers[h.Kind()] = h
		}
	}
}

// WithBeforeKind registers a check that runs once per Apply, before the
// first action on an extra of kind. If it fails, every action of that kind
// fails with its error; use it for preconditions such as being logged in.
func WithBeforeKind(kind Kind, check func(ctx context.Context) error) Option {
	return func(j *Jig) { j.beforeKind[kind] = check }
}

// WithCommandsFromPath makes handlers run the tools that own extras by bare
// name, found on PATH, instead of the managed binaries. Use it for health
// checks that should see what the user's shell runs, which may be another
// copy of the tool.
func WithCommandsFromPath() Option {
	return func(j *Jig) { j.commandsFromPath = true }
}

// WithTimeouts sets how long handlers may run read-only probes and
// installs or removals. The defaults are 2 and 15 minutes.
func WithTimeouts(probe, mutate time.Duration) Option {
	return func(j *Jig) { j.probeTimeout, j.mutateTimeout = probe, mutate }
}

// Jig checks, installs and removes the tools and extras in a manifest.
type Jig struct {
	deps          Deps
	dirs          Dirs
	platform      manifest.Platform
	parallelism   int
	retry         RetryPolicy
	postInstall   map[string]PostInstallHook
	handlers      map[Kind]Handler
	beforeKind    map[Kind]func(context.Context) error
	probeTimeout  time.Duration
	mutateTimeout time.Duration
	// commandsFromPath makes Env.Command return bare tool names.
	commandsFromPath bool
	// recordPath is the install record, or "" when nothing is recorded.
	recordPath string
	recordMu   sync.Mutex
}

// New returns a Jig that installs tools for platform into dirs.
func New(deps Deps, dirs Dirs, platform manifest.Platform, opts ...Option) (*Jig, error) {
	var errs []error
	if deps.FS == nil {
		errs = append(errs, errors.New("deps.FS is required"))
	}
	if deps.Fetcher == nil {
		errs = append(errs, errors.New("deps.Fetcher is required"))
	}
	if deps.Extractor == nil {
		errs = append(errs, errors.New("deps.Extractor is required"))
	}
	if deps.Runner == nil {
		errs = append(errs, errors.New("deps.Runner is required"))
	}
	if dirs.Base == "" || dirs.Bin == "" || dirs.Cache == "" {
		errs = append(errs, errors.New("dirs.Base, dirs.Bin and dirs.Cache are required"))
	}
	if platform.OS == "" || platform.Arch == "" {
		errs = append(errs, errors.New("platform OS and Arch are required"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("new jig: %w", err)
	}

	if deps.Getenv == nil {
		deps.Getenv = func(string) string { return "" }
	}
	j := &Jig{
		deps:          deps,
		dirs:          dirs,
		platform:      platform,
		parallelism:   4,
		postInstall:   map[string]PostInstallHook{},
		handlers:      map[Kind]Handler{},
		beforeKind:    map[Kind]func(context.Context) error{},
		probeTimeout:  2 * time.Minute,
		mutateTimeout: 15 * time.Minute,
	}
	for _, opt := range opts {
		opt(j)
	}
	return j, nil
}

// extraBinaryPaths returns the full paths of an archive asset's extra binaries.
func (j *Jig) extraBinaryPaths(asset manifest.Asset) []string {
	paths := make([]string, len(asset.ExtraBinaries))
	for i, extra := range asset.ExtraBinaries {
		paths[i] = filepath.Join(j.dirs.Bin, path.Base(extra))
	}
	return paths
}

// BinaryPath returns where the asset's binary is installed: in Dirs.Bin for
// a symlinked FormatSDK, otherwise inside the SDK directory for FormatSDK,
// and in Dirs.Bin for other formats.
func (j *Jig) BinaryPath(asset manifest.Asset) string {
	if asset.ArchiveFormat == manifest.FormatSDK {
		if asset.SymlinkBin {
			return filepath.Join(j.dirs.Bin, asset.BinaryName)
		}
		return j.sdkBinaryPath(asset)
	}
	return filepath.Join(j.dirs.Bin, asset.BinaryName)
}

// binaryInstalled reports whether the asset's executable is present. A
// symlinked SDK also requires the executable inside the SDK directory.
func (j *Jig) binaryInstalled(asset manifest.Asset) bool {
	if !j.deps.FS.Exists(j.BinaryPath(asset)) {
		return false
	}
	if asset.ArchiveFormat == manifest.FormatSDK && asset.SymlinkBin {
		if !j.deps.FS.Exists(j.sdkBinaryPath(asset)) {
			return false
		}
	}
	return true
}

// SDKPath returns where a FormatSDK asset's directory is installed.
func (j *Jig) SDKPath(asset manifest.Asset) string {
	return filepath.Join(j.dirs.Base, filepath.FromSlash(cmp.Or(asset.InstallDir, asset.SDKDir)))
}

// PathDirs returns the directories that should be added to PATH: Dirs.Bin,
// followed by binary directories for platform-applicable, non-symlinked
// FormatSDK tools in sorted tool-name order. Duplicate cleaned directories
// are emitted once.
func (j *Jig) PathDirs(m *manifest.Manifest) []string {
	bin := filepath.Clean(j.dirs.Bin)
	result := []string{bin}
	seen := map[string]bool{bin: true}
	if m == nil {
		return result
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		tool := m.Tools[name]
		asset, ok := tool.Asset(j.platform.Key())
		if !ok || asset.ArchiveFormat != manifest.FormatSDK || asset.SymlinkBin {
			continue
		}
		if err := j.validateSDKLayout(asset); err != nil {
			continue
		}
		if !check.IsLocalPath(cmp.Or(asset.InstallDir, asset.SDKDir)) {
			continue
		}
		if asset.BinaryPath != "" {
			if !check.IsLocalPath(asset.BinaryPath) {
				continue
			}
		} else if !check.IsLocalPath(asset.BinaryName) {
			continue
		}
		dir := filepath.Clean(filepath.Dir(j.BinaryPath(asset)))
		if seen[dir] {
			continue
		}
		seen[dir] = true
		result = append(result, dir)
	}
	return result
}

// sdkRelBinaryPath returns the executable path relative to an SDK directory.
func (j *Jig) sdkRelBinaryPath(asset manifest.Asset) string {
	return filepath.FromSlash(cmp.Or(asset.BinaryPath, path.Join("bin", asset.BinaryName)))
}

// sdkBinaryPath returns the executable path inside an installed SDK directory.
func (j *Jig) sdkBinaryPath(asset manifest.Asset) string {
	return filepath.Join(j.SDKPath(asset), j.sdkRelBinaryPath(asset))
}

func isAbsPath(p string) bool {
	return filepath.IsAbs(p) || filepath.VolumeName(p) != "" ||
		strings.HasPrefix(p, string(filepath.Separator)) || strings.HasPrefix(p, "/")
}

func isPathBelow(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	rel, err := filepath.Rel(b, a)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathsOverlap(a, b string) bool {
	return isPathBelow(a, b) || isPathBelow(b, a)
}

// sdkSymlinkTarget returns a safe symlink target for a symlinked FormatSDK.
func (j *Jig) sdkSymlinkTarget(asset manifest.Asset) (string, error) {
	baseRooted, binRooted := isAbsPath(j.dirs.Base), isAbsPath(j.dirs.Bin)
	if baseRooted != binRooted {
		return "", errors.New("Dirs.Base and Dirs.Bin must both be absolute or both be relative to form an SDK symlink target")
	}
	binary := j.sdkBinaryPath(asset)
	if binRooted {
		return binary, nil
	}
	target, err := filepath.Rel(j.dirs.Bin, binary)
	if err != nil {
		return "", fmt.Errorf("form SDK symlink target relative to Dirs.Bin: %w", err)
	}
	return target, nil
}

// validateSDKLayout rejects SDK destinations that would overlap other managed
// locations or collide with the configured bin symlink destination.
func (j *Jig) validateSDKLayout(asset manifest.Asset) error {
	if asset.ArchiveFormat != manifest.FormatSDK {
		return nil
	}
	dest := filepath.Clean(j.SDKPath(asset))
	base := filepath.Clean(j.dirs.Base)
	if dest == base {
		return fmt.Errorf("FormatSDK install directory %q overlaps Dirs.Base", dest)
	}
	for name, dir := range map[string]string{
		"Dirs.Bin":   j.dirs.Bin,
		"Dirs.Cache": j.dirs.Cache,
	} {
		if dir = filepath.Clean(dir); pathsOverlap(dest, dir) {
			return fmt.Errorf("FormatSDK install directory %q overlaps %s %q", dest, name, dir)
		}
	}
	if j.recordPath != "" {
		record := filepath.Clean(j.recordPath)
		if pathsOverlap(dest, record) {
			return fmt.Errorf("FormatSDK install directory %q overlaps install record %q", dest, record)
		}
	}
	if asset.SymlinkBin {
		binary := filepath.Clean(j.sdkBinaryPath(asset))
		binLink := filepath.Clean(filepath.Join(j.dirs.Bin, asset.BinaryName))
		if binary == binLink {
			return fmt.Errorf("FormatSDK executable %q overlaps bin symlink %q", binary, binLink)
		}
	}
	return nil
}

// Validate checks the manifest and, for every extra that applies to this
// platform, that a handler is registered for its kind and accepts its fields.
func (j *Jig) Validate(m *manifest.Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	var errs []error
	for name, tool := range m.Tools {
		if asset, ok := tool.Asset(j.platform.Key()); ok && asset.ArchiveFormat == manifest.FormatSDK {
			if err := j.validateSDKLayout(asset); err != nil {
				errs = append(errs, fmt.Errorf("tool %q: %w", name, err))
			}
			if asset.SymlinkBin {
				if _, err := j.sdkSymlinkTarget(asset); err != nil {
					errs = append(errs, fmt.Errorf("tool %q: %w", name, err))
				}
			}
		}
	}
	for _, e := range m.Extras {
		h, ok := j.handlers[Kind(e.Kind)]
		if !ok {
			errs = append(errs, fmt.Errorf("extra %q: %w %q (registered: %v)", e.Name, ErrUnknownKind, e.Kind, j.kinds()))
			continue
		}
		if err := h.Validate(e); err != nil {
			errs = append(errs, fmt.Errorf("extra %q: %w", e.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (j *Jig) kinds() []Kind { return slices.Sorted(maps.Keys(j.handlers)) }

// Env returns the environment handlers get for manifest m, so a handler can
// be called directly, for example from a health check or a test.
func (j *Jig) Env(m *manifest.Manifest) Env {
	m = sourceOrEmpty(m)
	return Env{
		Runner:           j.deps.Runner,
		FS:               j.deps.FS,
		Platform:         j.platform,
		Dirs:             j.dirs,
		Getenv:           j.deps.Getenv,
		ProbeTimeout:     j.probeTimeout,
		MutateTimeout:    j.mutateTimeout,
		commandsFromPath: j.commandsFromPath,
		command: func(tool string) string {
			if j.commandsFromPath {
				return tool
			}
			if asset, err := m.Asset(tool, j.platform.Key()); err == nil {
				return j.BinaryPath(asset)
			}
			return tool
		},
		managedBinary: func(tool string) (string, bool, bool) {
			asset, err := m.Asset(tool, j.platform.Key())
			if err != nil {
				return "", false, false
			}
			return j.BinaryPath(asset), true, j.binaryInstalled(asset)
		},
		extra: m.Extra,
	}
}
