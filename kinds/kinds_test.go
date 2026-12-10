// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kinds_test

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/jigtest"
	"github.com/rauny-brandao/jig/kinds"
	"github.com/rauny-brandao/jig/manifest"
)

var (
	_home = filepath.FromSlash("/home/dev")
	_dirs = jig.Dirs{
		Base: filepath.Join(_home, ".jig"), Bin: filepath.Join(_home, ".jig", "bin"),
		Cache: filepath.Join(_home, ".jig", "cache"), Home: _home,
	}
	_linux = manifest.Platform{OS: "linux", Arch: "amd64"}
)

// setup returns fakes and a handler environment for m on platform. Tools
// are not declared, so commands resolve to bare names such as "gh".
func setup(t *testing.T, platform manifest.Platform, m *manifest.Manifest) (*jigtest.Env, jig.Env) {
	t.Helper()
	env := jigtest.NewEnv()
	j, err := jig.New(env.Deps(), _dirs, platform, jig.WithHandlers(kinds.Defaults()...))
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		m = &manifest.Manifest{}
	}
	return env, j.Env(m)
}

type contextExitRunner struct{}

func (contextExitRunner) Run(context.Context, string, ...string) (jig.CommandResult, error) {
	return jig.CommandResult{ExitCode: -1}, nil
}

func (r contextExitRunner) RunWithEnv(ctx context.Context, _ []string, name string, args ...string) (jig.CommandResult, error) {
	return r.Run(ctx, name, args...)
}

type gcloudRepairRunner struct {
	fs           *jigtest.FS
	gcloud       string
	component    string
	installCalls int
	failFirst    bool
	seedSecond   bool
	failRemove   bool
}

func (r *gcloudRepairRunner) Run(ctx context.Context, name string, args ...string) (jig.CommandResult, error) {
	return r.RunWithEnv(ctx, nil, name, args...)
}

func (r *gcloudRepairRunner) RunWithEnv(_ context.Context, _ []string, name string, args ...string) (jig.CommandResult, error) {
	if name == r.gcloud && len(args) >= 3 && args[0] == "components" {
		switch args[1] {
		case "install":
			r.installCalls++
			if r.failFirst && r.installCalls == 1 {
				return failed("install failed"), nil
			}
			if r.seedSecond && r.installCalls == 2 {
				r.fs.Seed(r.component, []byte("component"), 0o755)
			}
		case "remove":
			if r.failRemove {
				return failed("remove failed"), nil
			}
		}
	}
	return ok(""), nil
}

func extra(kind, name string, params map[string]string) manifest.Extra {
	return manifest.Extra{Kind: kind, Name: name, Params: params}
}

func gcloudCommand(platform manifest.Platform) string {
	binary := "gcloud"
	if platform.OS == "windows" {
		binary = "gcloud.exe"
	}
	return filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", binary)
}

func gcloudManifest(platform manifest.Platform) *manifest.Manifest {
	binary := "gcloud"
	if platform.OS == "windows" {
		binary = "gcloud.exe"
	}
	return &manifest.Manifest{Tools: map[string]manifest.Tool{
		"gcloud": {
			Version: "test",
			Platforms: map[string]manifest.Asset{
				platform.Key(): {
					ArchiveFormat: manifest.FormatSDK,
					SDKDir:        "google-cloud-sdk",
					BinaryName:    binary,
				},
			},
		},
	}}
}

func ok(stdout string) jig.CommandResult { return jig.CommandResult{Stdout: stdout} }

func failed(stderr string) jig.CommandResult { return jig.CommandResult{ExitCode: 1, Stderr: stderr} }

func calls(fake *jigtest.Env) []string {
	var lines []string
	for _, c := range fake.Runner.CallsWithEnv() {
		line := strings.Join(c.Args, " ")
		if len(c.Env) > 0 {
			line = strings.Join(c.Env, " ") + " " + line
		}
		lines = append(lines, line)
	}
	return lines
}

func TestRecordedRemoveHandlersRejectMissingManagedParents(t *testing.T) {
	for _, h := range kinds.Defaults() {
		var parent string
		var e manifest.Extra
		switch h.Kind() {
		case manifest.KindGhExtension:
			parent, e = "gh", extra("gh-extension", "stack", map[string]string{"repo": "owner/repo"})
		case manifest.KindGcloudComponent:
			parent, e = "gcloud", extra("gcloud-component", "plugin", nil)
		case manifest.KindUVTool:
			parent, e = "uv", extra("uv-tool", "app", map[string]string{"source": "app"})
		case manifest.KindUVPython:
			parent, e = "uv", extra("uv-python", "python", map[string]string{"version": "3.14"})
		case manifest.KindNodeRuntime:
			parent, e = "fnm", extra("node-runtime", "node", map[string]string{"channel": "22"})
		case manifest.KindNPMGlobal:
			parent, e = "fnm", manifest.Extra{Kind: manifest.KindNPMGlobal, Name: "typescript", Requires: []string{"node"}}
		case manifest.KindJDK:
			parent, e = "cs", extra("jdk", "temurin:25", nil)
		default:
			t.Fatalf("no recorded-removal case for kind %s", h.Kind())
		}
		t.Run(string(h.Kind()), func(t *testing.T) {
			env := jigtest.NewEnv()
			recordPath := filepath.Join(_dirs.Base, "record.json")
			j, err := jig.New(env.Deps(), _dirs, _linux, jig.WithHandlers(kinds.Defaults()...), jig.WithRecord(recordPath))
			if err != nil {
				t.Fatal(err)
			}
			if err := jigtest.SeedRecord(env.FS, recordPath, []jig.RecordEntry{
				{Name: e.Name, Kind: jig.Kind(h.Kind()), Extra: e, ManagedParents: []string{parent}},
			}); err != nil {
				t.Fatal(err)
			}
			plan, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{})
			if err != nil {
				t.Fatal(err)
			}
			results, err := j.Apply(t.Context(), plan, nil)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, result := range results {
				if result.Action.Name == e.Name {
					found = true
					if result.Skipped || !errors.Is(result.Err, jig.ErrNotManaged) {
						t.Errorf("Remove(%s) result = %+v, want ErrNotManaged", h.Kind(), result)
					}
				}
			}
			if !found {
				t.Errorf("Remove(%s) had no result for %s", h.Kind(), e.Name)
			}
			if got := env.Runner.Calls(); len(got) != 0 {
				t.Errorf("Remove(%s) runner calls = %v, want none", h.Kind(), got)
			}
		})
	}
}

func TestDefaultsCoverEveryKind(t *testing.T) {
	var got []string
	for _, h := range kinds.Defaults() {
		got = append(got, string(h.Kind()))
	}
	if want := []string{"gh-extension", "gcloud-component", "uv-tool", "uv-python", "node-runtime", "npm-global", "jdk"}; !slices.Equal(got, want) {
		t.Errorf("Defaults() kinds = %v, want %v", got, want)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name  string
		h     jig.Handler
		extra manifest.Extra
		want  string
	}{
		{"gh repo required", kinds.GhExtension{}, extra("gh-extension", "stack", nil), "repo is required"},
		{"gh typo", kinds.GhExtension{}, extra("gh-extension", "stack", map[string]string{"repo": "a/b", "rpo": "a/b"}), `unknown field "rpo"`},
		{"gh hooks", kinds.GhExtension{}, manifest.Extra{Kind: "gh-extension", Name: "s", Params: map[string]string{"repo": "a/b"}, Hooks: manifest.Hooks{PostInstall: []string{"x"}}}, "does not support hooks"},
		{"gcloud unknown field", kinds.GcloudComponent{}, extra("gcloud-component", "plugin", map[string]string{"version": "1"}), `unknown field "version"`},
		{"gcloud flag name", kinds.GcloudComponent{}, extra("gcloud-component", "--flag", nil), "invalid gcloud component name"},
		{"gcloud traversal name", kinds.GcloudComponent{}, extra("gcloud-component", "../escape", nil), "invalid gcloud component name"},
		{"gcloud hooks", kinds.GcloudComponent{}, manifest.Extra{Kind: "gcloud-component", Name: "plugin", Hooks: manifest.Hooks{PostInstall: []string{"x"}}}, "does not support hooks"},
		{"uv source required", kinds.UVTool{}, extra("uv-tool", "app", nil), "source is required"},
		{"uv unknown field", kinds.UVTool{}, extra("uv-tool", "app", map[string]string{"source": "app", "repo": "a/b"}), `unknown field "repo"`},
		{"uv python version required", kinds.UVPython{}, extra("uv-python", "python", nil), "version is required"},
		{"uv python unknown field", kinds.UVPython{}, extra("uv-python", "python", map[string]string{"version": "3.14", "channel": "stable"}), `unknown field "channel"`},
		{"uv python hooks", kinds.UVPython{}, manifest.Extra{Kind: "uv-python", Name: "python", Params: map[string]string{"version": "3.14"}, Hooks: manifest.Hooks{PostInstall: []string{"x"}}}, "does not support hooks"},
		{"node channel required", kinds.NodeRuntime{}, extra("node-runtime", "node", nil), "channel is required"},
		{"node default value", kinds.NodeRuntime{}, extra("node-runtime", "node", map[string]string{"channel": "22", "default": "yes"}), "default must be true or false"},
		{"npm needs runtime", kinds.NPMGlobal{}, extra("npm-global", "typescript", nil), "must require"},
		{"npm integrity without version", kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"integrity": sha512Integrity([]byte("tgz"))}}, "integrity requires version"},
		{"npm integrity with v-prefixed version", kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "v5.9.3", "integrity": sha512Integrity([]byte("tgz"))}}, `must not have a leading "v"`},
		{"npm integrity with non-exact version", kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "latest", "integrity": sha512Integrity([]byte("tgz"))}}, "exact semantic version"},
		{"npm integrity wrong algorithm", kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "5.9.3", "integrity": "sha256-abc"}}, `must start with "sha512-"`},
		{"npm integrity short digest", kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "5.9.3", "integrity": "sha512-YWJj"}}, "not a valid base64-encoded SHA-512"},
		{"jdk unknown field", kinds.JDK{}, extra("jdk", "temurin:25", map[string]string{"vendor": "x"}), `unknown field "vendor"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.h.Validate(tt.extra)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want %q", err, tt.want)
			}
		})
	}

	valid := []struct {
		h jig.Handler
		e manifest.Extra
	}{
		{kinds.GhExtension{}, extra("gh-extension", "stack", map[string]string{"repo": "github/gh-stack"})},
		{kinds.GhExtension{}, extra("gh-extension", "pinned", map[string]string{"repo": "github/gh-stack", "version": "v0.4.2"})},
		{kinds.GcloudComponent{}, extra("gcloud-component", "gke-gcloud-auth-plugin", nil)},
		{kinds.UVTool{}, manifest.Extra{Kind: "uv-tool", Name: "app", Params: map[string]string{"source": "app", "version": "1.2.3"}, Hooks: manifest.Hooks{PostInstall: []string{"--x"}}}},
		{kinds.UVPython{}, extra("uv-python", "python", map[string]string{"version": "3.14"})},
		{kinds.NodeRuntime{}, extra("node-runtime", "node", map[string]string{"channel": "lts-latest", "default": "true"})},
		{kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "5.9.3"}}},
		{kinds.NPMGlobal{}, manifest.Extra{Kind: "npm-global", Name: "@asyncapi/cli", Requires: []string{"node"}, Params: map[string]string{"version": "6.2.0", "integrity": sha512Integrity([]byte("tgz"))}}},
		{kinds.JDK{}, extra("jdk", "temurin:25", nil)},
	}
	for _, v := range valid {
		if err := v.h.Validate(v.e); err != nil {
			t.Errorf("%s: Validate() = %v", v.h.Kind(), err)
		}
	}
}

func TestGhExtension(t *testing.T) {
	stack := extra("gh-extension", "stack", map[string]string{"repo": "github/gh-stack"})
	dash := extra("gh-extension", "dash", map[string]string{"repo": "dlvhdr/gh-dash"})
	list := "gh stack\tGitHub/gh-stack\tv0.1.0\n"

	t.Run("detect batches one list", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(list), "gh", "extension", "list")

		found, err := kinds.GhExtension{}.Detect(t.Context(), env, []manifest.Extra{stack, dash})
		if err != nil {
			t.Fatal(err)
		}
		if !found["stack"].Installed || found["dash"].Installed {
			t.Errorf("found = %+v", found)
		}
		if got := calls(fake); len(got) != 1 {
			t.Errorf("calls = %v, want one list", got)
		}
	})

	t.Run("detect reports a broken gh", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("not logged in"), "gh", "extension", "list")
		if _, err := (kinds.GhExtension{}).Detect(t.Context(), env, []manifest.Extra{stack}); err == nil || !strings.Contains(err.Error(), "not logged in") {
			t.Errorf("Detect() error = %v", err)
		}
	})

	t.Run("install treats an existing extension as success", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("already installed"), "gh", "extension", "install", "github/gh-stack")
		fake.Runner.Stub(ok(list), "gh", "extension", "list")
		if err := (kinds.GhExtension{}).Install(t.Context(), env, stack); err != nil {
			t.Errorf("Install() = %v, want nil", err)
		}
	})

	t.Run("install reports a real failure", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("repository not found"), "gh", "extension", "install", "dlvhdr/gh-dash")
		fake.Runner.Stub(ok(list), "gh", "extension", "list")
		err := kinds.GhExtension{}.Install(t.Context(), env, dash)
		if _, isCmd := errors.AsType[*jig.CommandError](err); !isCmd || !strings.Contains(err.Error(), "repository not found") {
			t.Errorf("Install() = %v, want the gh error", err)
		}
	})

	t.Run("remove", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(list), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "github/gh-stack")

		if err := (kinds.GhExtension{}).Remove(t.Context(), env, stack); err != nil {
			t.Errorf("Remove(installed) = %v", err)
		}
		if err := (kinds.GhExtension{}).Remove(t.Context(), env, dash); !errors.Is(err, jig.ErrNotInstalled) {
			t.Errorf("Remove(missing) = %v, want ErrNotInstalled", err)
		}
		if slices.Contains(calls(fake), "gh extension remove dlvhdr/gh-dash") {
			t.Error("tried to remove an extension that is not installed")
		}
	})
}

func TestGhExtensionVersion(t *testing.T) {
	stack := extra("gh-extension", "stack", map[string]string{"repo": "GitHub/gh-stack", "version": "v0.4.2"})
	sha := extra("gh-extension", "sha", map[string]string{"repo": "owner/gh-sha", "version": "4a8f123"})
	shaFull := extra("gh-extension", "sha-full", map[string]string{"repo": "owner/gh-sha-full", "version": "4a8f1234567890abcdef1234567890abcdef1234"})
	empty := extra("gh-extension", "empty", map[string]string{"repo": "owner/gh-empty", "version": "v1.0.0"})
	collision := extra("gh-extension", "foo", map[string]string{"repo": "owner/gh-foo"})

	t.Run("tab columns parse semver sha and empty", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		list := "gh stack\tGitHub/gh-stack\tv0.4.2\r\n" +
			"gh sha\towner/gh-sha\t4a8f1234\r\n" +
			"gh sha-full\towner/gh-sha-full\t4a8f1234\r\n" +
			"gh empty\towner/gh-empty\t\r\n" +
			"gh foo\towner/gh-foobar\tv9.9.9\n"
		fake.Runner.Stub(ok(list), "gh", "extension", "list")

		found, err := kinds.GhExtension{}.Detect(t.Context(), env, []manifest.Extra{stack, sha, shaFull, empty, collision})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["stack"]; !d.Installed || d.Version != "0.4.2" {
			t.Errorf("stack = %+v", d)
		}
		if d := found["sha"]; !d.Installed || d.Version != "4a8f123" {
			t.Errorf("sha = %+v", d)
		}
		if d := found["sha-full"]; !d.Installed || d.Version != "4a8f1234567890abcdef1234567890abcdef1234" {
			t.Errorf("sha-full = %+v", d)
		}
		if d := found["empty"]; !d.Installed || d.Version != "" {
			t.Errorf("empty = %+v", d)
		}
		if found["foo"].Installed {
			t.Errorf("substring collision matched %+v", found["foo"])
		}
	})

	t.Run("whitespace fallback", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("stack GitHub/gh-stack v0.4.2\r\n"), "gh", "extension", "list")
		found, err := kinds.GhExtension{}.Detect(t.Context(), env, []manifest.Extra{stack})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["stack"]; !d.Installed || d.Version != "0.4.2" {
			t.Errorf("stack = %+v", d)
		}
	})

	t.Run("pinned install removes and reinstalls exact pin", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("gh stack\tGitHub/gh-stack\tv0.4.2\n"), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "GitHub/gh-stack")
		fake.Runner.Stub(ok(""), "gh", "extension", "install", "GitHub/gh-stack", "--pin=v0.4.2")
		if err := (kinds.GhExtension{}).Install(t.Context(), env, stack); err != nil {
			t.Fatalf("Install() = %v", err)
		}
		got := calls(fake)
		if slices.Contains(got, "gh extension install GitHub/gh-stack --pin=v0.4.2 --force") {
			t.Errorf("pinned install used --force: %v", got)
		}
	})

	t.Run("pinned install succeeds when verification matches after failure", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("gh stack\tGitHub/gh-stack\t0.4.2\n"), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "GitHub/gh-stack")
		fake.Runner.Stub(failed("already installed"), "gh", "extension", "install", "GitHub/gh-stack", "--pin=v0.4.2")
		if err := (kinds.GhExtension{}).Install(t.Context(), env, stack); err != nil {
			t.Fatalf("Install() = %v, want nil for matching pin", err)
		}
	})

	t.Run("pinned install does not swallow wrong version", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("gh stack\tGitHub/gh-stack\tv0.4.1\n"), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "GitHub/gh-stack")
		fake.Runner.Stub(failed("upgrade failed"), "gh", "extension", "install", "GitHub/gh-stack", "--pin=v0.4.2")
		err := kinds.GhExtension{}.Install(t.Context(), env, stack)
		if _, isCmd := errors.AsType[*jig.CommandError](err); !isCmd || !strings.Contains(err.Error(), "upgrade failed") {
			t.Errorf("Install() = %v, want the original upgrade failure", err)
		}
	})

	t.Run("pinned install exits zero but wrong version still fails", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("gh stack\tGitHub/gh-stack\tv0.4.1\n"), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "GitHub/gh-stack")
		fake.Runner.Stub(ok(""), "gh", "extension", "install", "GitHub/gh-stack", "--pin=v0.4.2")
		err := (kinds.GhExtension{}).Install(t.Context(), env, stack)
		if err == nil || !strings.Contains(err.Error(), "does not match pinned version") {
			t.Errorf("Install() = %v, want a pinned-version mismatch", err)
		}
		got := calls(fake)
		if !slices.Contains(got, "gh extension remove GitHub/gh-stack") || !slices.Contains(got, "gh extension install GitHub/gh-stack --pin=v0.4.2") {
			t.Errorf("calls = %v, want remove then exact pinned install", got)
		}
		if slices.Contains(got, "gh extension install GitHub/gh-stack --pin=v0.4.2 --force") {
			t.Errorf("pinned install used --force: %v", got)
		}
	})

	t.Run("pinned sha install does not swallow wrong sha", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("gh sha\towner/gh-sha\tdeadbee\n"), "gh", "extension", "list")
		fake.Runner.Stub(ok(""), "gh", "extension", "remove", "owner/gh-sha")
		fake.Runner.Stub(failed("pin failed"), "gh", "extension", "install", "owner/gh-sha", "--pin=4a8f123")
		err := kinds.GhExtension{}.Install(t.Context(), env, sha)
		if _, isCmd := errors.AsType[*jig.CommandError](err); !isCmd || !strings.Contains(err.Error(), "pin failed") {
			t.Errorf("Install() = %v, want the original pin failure", err)
		}
	})

	t.Run("outdated status", func(t *testing.T) {
		fake := jigtest.NewEnv()
		j, err := jig.New(fake.Deps(), _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		m := &manifest.Manifest{Extras: []manifest.Extra{stack}}
		fake.Runner.Stub(ok("gh stack\tGitHub/gh-stack\tv0.4.1\n"), "gh", "extension", "list")
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 {
			t.Fatalf("statuses = %+v", statuses)
		}
		s := statuses[0]
		if s.State != jig.StateOutdated || s.Want != "v0.4.2" || s.Have != "0.4.1" {
			t.Errorf("status = %+v", s)
		}
	})
}

func TestGcloudComponent(t *testing.T) {
	plugin := extra("gcloud-component", "gke-gcloud-auth-plugin", nil)

	for _, platform := range []manifest.Platform{_linux, {OS: "darwin", Arch: "arm64"}} {
		t.Run("detect direct path on "+platform.OS, func(t *testing.T) {
			fake, env := setup(t, platform, gcloudManifest(platform))
			gcloudBin := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin")
			component := filepath.Join(gcloudBin, "gke-gcloud-auth-plugin")
			if platform.OS == "windows" {
				component += ".exe"
			}
			fake.FS.Seed(component, []byte("component"), 0o755)

			found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
			if err != nil {
				t.Fatal(err)
			}
			if d := found[plugin.Name]; !d.Installed || d.Location != component {
				t.Errorf("found = %+v, want installed at %s", d, component)
			}
			if got := calls(fake); len(got) != 0 {
				t.Errorf("direct-path detection ran commands: %v", got)
			}
		})

		t.Run("install repairs stale binary on "+platform.OS, func(t *testing.T) {
			fake, env := setup(t, platform, gcloudManifest(platform))
			gcloud := gcloudCommand(platform)
			fake.Runner.Stub(ok(""), gcloud, "components", "install", "gke-gcloud-auth-plugin", "--quiet")
			fake.Runner.Stub(ok(""), gcloud, "components", "remove", "gke-gcloud-auth-plugin", "--quiet")

			err := kinds.GcloudComponent{}.Install(t.Context(), env, plugin)
			if err == nil || !strings.Contains(err.Error(), "component binary still missing") {
				t.Fatalf("Install() = %v, want missing-after-repair error", err)
			}
			got := calls(fake)
			installCall := gcloud + " components install gke-gcloud-auth-plugin --quiet"
			if strings.Count(strings.Join(got, "\n"), installCall) != 2 {
				t.Errorf("install calls = %v, want install then repair install", got)
			}
			removeCall := gcloud + " components remove gke-gcloud-auth-plugin --quiet"
			if !slices.Contains(got, removeCall) {
				t.Errorf("repair calls = %v, want remove", got)
			}
		})
	}

	windows := manifest.Platform{OS: "windows", Arch: "amd64"}

	t.Run("windows direct path detects exe", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		component := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", plugin.Name+".exe")
		fake.FS.Seed(component, []byte("component"), 0o755)
		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
		if err != nil {
			t.Fatal(err)
		}
		if d := found[plugin.Name]; !d.Installed || d.Location != component {
			t.Errorf("found = %+v, want %s", d, component)
		}
	})

	t.Run("windows direct path detects cmd", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		bq := extra("gcloud-component", "bq", nil)
		component := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", "bq.cmd")
		fake.FS.Seed(component, []byte("component"), 0o755)
		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{bq})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["bq"]; !d.Installed || d.Location != component {
			t.Errorf("found = %+v, want %s", d, component)
		}
	})

	t.Run("bare gcloud probes sdk root once for two extras", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		root := filepath.FromSlash("/opt/google-cloud-sdk")
		fake.Runner.Stub(ok(root+"\n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		for _, name := range []string{"gke-gcloud-auth-plugin", "bq"} {
			fake.FS.Seed(filepath.Join(root, "bin", name), []byte("component"), 0o755)
		}
		extras := []manifest.Extra{
			plugin,
			extra("gcloud-component", "bq", nil),
		}
		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, extras)
		if err != nil {
			t.Fatal(err)
		}
		if !found[plugin.Name].Installed || !found["bq"].Installed {
			t.Errorf("found = %+v", found)
		}
		if got := calls(fake); len(got) != 1 {
			t.Errorf("calls = %v, want one sdk-root probe", got)
		}
	})

	t.Run("bare gcloud works on Windows and detects cmd", func(t *testing.T) {
		fake, env := setup(t, windows, nil)
		root := filepath.Join(_dirs.Base, "google-cloud-sdk")
		fake.Runner.Stub(ok(root+"\r\n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		bq := extra("gcloud-component", "bq", nil)
		component := filepath.Join(root, "bin", "bq.cmd")
		fake.FS.Seed(component, []byte("component"), 0o755)
		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{bq})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["bq"]; !d.Installed || d.Location != component {
			t.Errorf("found = %+v, want %s", d, component)
		}
		if got := calls(fake); len(got) != 1 {
			t.Errorf("calls = %v, want one sdk-root probe", got)
		}
	})

	t.Run("empty bin directory fails before install", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(" \r\n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		err := (kinds.GcloudComponent{}).Install(t.Context(), env, plugin)
		if err == nil || !strings.Contains(err.Error(), "cannot determine SDK bin directory") {
			t.Fatalf("Install() = %v, want empty SDK bin directory error", err)
		}
		if got := calls(fake); len(got) != 1 {
			t.Errorf("mutation ran before SDK bin was known: %v", got)
		}
	})

	t.Run("stale repair succeeds on second install", func(t *testing.T) {
		fake := jigtest.NewEnv()
		component := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", plugin.Name)
		runner := &gcloudRepairRunner{fs: fake.FS, gcloud: gcloudCommand(_linux), component: component, seedSecond: true}
		deps := fake.Deps()
		deps.Runner = runner
		j, err := jig.New(deps, _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		m := gcloudManifest(_linux)
		if err := (kinds.GcloudComponent{}).Install(t.Context(), j.Env(m), plugin); err != nil {
			t.Fatalf("Install() = %v", err)
		}
		if runner.installCalls != 2 {
			t.Errorf("install calls = %d, want 2", runner.installCalls)
		}
	})

	t.Run("first install failure does not repair", func(t *testing.T) {
		fake := jigtest.NewEnv()
		component := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", plugin.Name)
		runner := &gcloudRepairRunner{fs: fake.FS, gcloud: gcloudCommand(_linux), component: component, failFirst: true}
		deps := fake.Deps()
		deps.Runner = runner
		j, err := jig.New(deps, _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		err = (kinds.GcloudComponent{}).Install(t.Context(), j.Env(gcloudManifest(_linux)), plugin)
		if err == nil || !strings.Contains(err.Error(), "install failed") {
			t.Errorf("Install() = %v, want first install failure", err)
		}
		if runner.installCalls != 1 {
			t.Errorf("install calls = %d, want 1", runner.installCalls)
		}
	})

	t.Run("repair remove failure is clear", func(t *testing.T) {
		fake := jigtest.NewEnv()
		component := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin", plugin.Name)
		runner := &gcloudRepairRunner{fs: fake.FS, gcloud: gcloudCommand(_linux), component: component, failRemove: true}
		deps := fake.Deps()
		deps.Runner = runner
		j, err := jig.New(deps, _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		err = (kinds.GcloudComponent{}).Install(t.Context(), j.Env(gcloudManifest(_linux)), plugin)
		if err == nil || !strings.Contains(err.Error(), "repair gcloud component") || !strings.Contains(err.Error(), "remove failed") {
			t.Errorf("Install() = %v, want clear repair-remove failure", err)
		}
	})

	t.Run("bare gcloud probes sdk root once", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		root := filepath.FromSlash("/opt/google-cloud-sdk")
		fake.Runner.Stub(ok(root+"\n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		component := filepath.Join(root, "bin", plugin.Name)
		fake.FS.Seed(component, []byte("component"), 0o755)

		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
		if err != nil {
			t.Fatal(err)
		}
		if d := found[plugin.Name]; !d.Installed || d.Location != component {
			t.Errorf("found = %+v, want installed at %s", d, component)
		}
		if got := calls(fake); len(got) != 1 {
			t.Errorf("calls = %v, want one sdk-root probe", got)
		}
	})

	t.Run("bare gcloud install uses sdk root", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		root := filepath.FromSlash("/opt/google-cloud-sdk")
		fake.Runner.Stub(ok(root+"\n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		component := filepath.Join(root, "bin", plugin.Name)
		fake.FS.Seed(component, []byte("component"), 0o755)
		fake.Runner.Stub(ok(""), "gcloud", "components", "install", plugin.Name, "--quiet")

		if err := (kinds.GcloudComponent{}).Install(t.Context(), env, plugin); err != nil {
			t.Fatalf("Install() = %v", err)
		}
	})

	t.Run("bare gcloud command error is propagated", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("gcloud unavailable"), "gcloud", "info", "--format=value(installation.sdk_root)")
		_, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
		if err == nil || !strings.Contains(err.Error(), "gcloud unavailable") {
			t.Errorf("Detect() = %v, want gcloud info failure", err)
		}
	})

	t.Run("bare gcloud empty sdk root is not installed", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(" \n"), "gcloud", "info", "--format=value(installation.sdk_root)")
		found, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
		if err != nil {
			t.Fatal(err)
		}
		if found[plugin.Name].Installed {
			t.Errorf("found = %+v, want missing", found)
		}
	})

	t.Run("bare gcloud execution error is propagated", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.StubError(context.Canceled, "gcloud", "info", "--format=value(installation.sdk_root)")
		_, err := kinds.GcloudComponent{}.Detect(t.Context(), env, []manifest.Extra{plugin})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Detect() = %v, want context.Canceled", err)
		}
	})

	t.Run("windows install copy bundled python", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		gcloudBin := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin")
		component := filepath.Join(gcloudBin, plugin.Name+".exe")
		fake.FS.Seed(component, []byte("component"), 0o755)
		gcloud := gcloudCommand(windows)
		fake.Runner.Stub(ok("C:\\Google\\Python\\python.exe\r\n"), gcloud, "components", "copy-bundled-python")
		fake.Runner.Stub(ok(""), gcloud, "components", "install", plugin.Name, "--quiet")

		if err := (kinds.GcloudComponent{}).Install(t.Context(), env, plugin); err != nil {
			t.Fatalf("Install() = %v", err)
		}
		got := calls(fake)
		want := "CLOUDSDK_PYTHON=C:\\Google\\Python\\python.exe " + gcloud + " components install gke-gcloud-auth-plugin --quiet"
		if !slices.Contains(got, want) {
			t.Errorf("calls = %v, want %q", got, want)
		}
	})

	t.Run("windows install copy failure", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		gcloud := gcloudCommand(windows)
		fake.Runner.Stub(failed("python unavailable"), gcloud, "components", "copy-bundled-python")
		err := kinds.GcloudComponent{}.Install(t.Context(), env, plugin)
		if err == nil || !strings.Contains(err.Error(), "copy bundled python") {
			t.Fatalf("Install() = %v, want copy bundled python error", err)
		}
		if slices.Contains(calls(fake), gcloud+" components install gke-gcloud-auth-plugin --quiet") {
			t.Error("install ran after copy-bundled-python failed")
		}
	})

	t.Run("windows install empty copy output", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		fake.Runner.Stub(ok(" \n"), gcloudCommand(windows), "components", "copy-bundled-python")
		err := kinds.GcloudComponent{}.Install(t.Context(), env, plugin)
		if err == nil || !strings.Contains(err.Error(), "copy bundled python") {
			t.Fatalf("Install() = %v, want copy bundled python error", err)
		}
	})

	t.Run("remove", func(t *testing.T) {
		fake, env := setup(t, _linux, gcloudManifest(_linux))
		gcloudBin := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin")
		component := filepath.Join(gcloudBin, plugin.Name)
		fake.FS.Seed(component, []byte("component"), 0o755)
		fake.Runner.Stub(ok(""), gcloudCommand(_linux), "components", "remove", plugin.Name, "--quiet")
		if err := (kinds.GcloudComponent{}).Remove(t.Context(), env, plugin); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
	})

	t.Run("remove missing", func(t *testing.T) {
		fake, env := setup(t, _linux, gcloudManifest(_linux))
		err := kinds.GcloudComponent{}.Remove(t.Context(), env, plugin)
		if !errors.Is(err, jig.ErrNotInstalled) {
			t.Errorf("Remove() = %v, want ErrNotInstalled", err)
		}
		removeCall := gcloudCommand(_linux) + " components remove gke-gcloud-auth-plugin --quiet"
		if slices.Contains(calls(fake), removeCall) {
			t.Error("tried to remove missing component")
		}
	})

	t.Run("windows remove passes bundled python", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		gcloudBin := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin")
		component := filepath.Join(gcloudBin, plugin.Name+".exe")
		fake.FS.Seed(component, []byte("component"), 0o755)
		gcloud := gcloudCommand(windows)
		fake.Runner.Stub(ok("C:\\Google\\Python\\python.exe\r\n"), gcloud, "components", "copy-bundled-python")
		fake.Runner.Stub(ok(""), gcloud, "components", "remove", plugin.Name, "--quiet")
		if err := (kinds.GcloudComponent{}).Remove(t.Context(), env, plugin); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
		want := "CLOUDSDK_PYTHON=C:\\Google\\Python\\python.exe " + gcloud + " components remove gke-gcloud-auth-plugin --quiet"
		if got := calls(fake); !slices.Contains(got, want) {
			t.Errorf("calls = %v, want %q", got, want)
		}
	})

	t.Run("windows remove copy failure is propagated", func(t *testing.T) {
		fake, env := setup(t, windows, gcloudManifest(windows))
		gcloudBin := filepath.Join(_dirs.Base, "google-cloud-sdk", "bin")
		component := filepath.Join(gcloudBin, plugin.Name+".exe")
		fake.FS.Seed(component, []byte("component"), 0o755)
		gcloud := gcloudCommand(windows)
		fake.Runner.Stub(failed("python unavailable"), gcloud, "components", "copy-bundled-python")
		fake.Runner.Stub(ok(""), gcloud, "components", "remove", plugin.Name, "--quiet")
		err := (kinds.GcloudComponent{}).Remove(t.Context(), env, plugin)
		if err == nil || !strings.Contains(err.Error(), "copy bundled python") {
			t.Errorf("Remove() = %v, want copy-bundled-python error", err)
		}
		if got := calls(fake); slices.Contains(got, gcloud+" components remove gke-gcloud-auth-plugin --quiet") {
			t.Errorf("remove ran after copy-bundled-python failed: %v", got)
		}
	})
}

func TestUVTool(t *testing.T) {
	app := manifest.Extra{
		Kind: "uv-tool", Name: "app", Params: map[string]string{"source": "git+https://example.com/app.git"},
		Hooks: manifest.Hooks{PostInstall: []string{"--register"}, PreUninstall: []string{"--unregister"}},
	}
	list := "app v0.3.1\n- app\nother v1.0.0\n- app-helper\n"

	t.Run("detect", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(list), "uv", "tool", "list")
		found, err := kinds.UVTool{}.Detect(t.Context(), env, []manifest.Extra{app, extra("uv-tool", "app-helper", nil)})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["app"]; !d.Installed || d.Version != "0.3.1" {
			t.Errorf("app = %+v", d)
		}
		if found["app-helper"].Installed {
			t.Error("an executable name was taken for a tool")
		}
	})

	for _, platform := range []manifest.Platform{_linux, {OS: "windows", Arch: "amd64"}} {
		t.Run("install on "+platform.OS, func(t *testing.T) {
			fake, env := setup(t, platform, nil)
			hookBin := filepath.Join(_dirs.Bin, "app")
			if platform.OS == "windows" {
				hookBin += ".exe"
			}
			binDir := "UV_TOOL_BIN_DIR=" + _dirs.Bin
			fake.Runner.Stub(ok(""), "uv", "tool", "install", "git+https://example.com/app.git", "--reinstall")
			fake.Runner.Stub(ok(""), hookBin, "--register")

			if err := (kinds.UVTool{}).Install(t.Context(), env, app); err != nil {
				t.Fatal(err)
			}
			want := []string{
				binDir + " uv tool install git+https://example.com/app.git --reinstall",
				binDir + " " + hookBin + " --register",
			}
			if got := calls(fake); !slices.Equal(got, want) {
				t.Errorf("calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}

	t.Run("post_install hook failure is typed and not retried", func(t *testing.T) {
		fake, _ := setup(t, _linux, nil)
		fake.Runner.Stub(ok(""), "uv", "tool", "install", "git+https://example.com/app.git", "--reinstall")
		hookBin := filepath.Join(_dirs.Bin, "app")
		fake.Runner.Stub(failed("hook broke"), hookBin, "--register")

		j, err := jig.New(fake.Deps(), _dirs, _linux,
			jig.WithHandlers(kinds.Defaults()...),
			jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool { return true }}),
		)
		if err != nil {
			t.Fatal(err)
		}
		m := &manifest.Manifest{Extras: []manifest.Extra{app}}
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		var events []jig.Event
		results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
		if applyErr != nil {
			t.Fatal(applyErr)
		}
		if err := results.Err(); err == nil || !errors.Is(err, jig.ErrHook) {
			t.Fatalf("Apply() error = %v, want ErrHook", err)
		}
		for _, event := range events {
			if event.Type == jig.EventRetrying {
				t.Fatalf("UV post_install hook was retried: %+v", events)
			}
		}
	})

	t.Run("remove survives a failing pre_uninstall hook", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(list), "uv", "tool", "list")
		fake.Runner.Stub(failed("already unregistered"), filepath.Join(_dirs.Bin, "app"), "--unregister")
		fake.Runner.Stub(ok(""), "uv", "tool", "uninstall", "app")

		if err := (kinds.UVTool{}).Remove(t.Context(), env, app); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
		if got := calls(fake); !slices.Contains(got, "uv tool uninstall app") {
			t.Errorf("calls = %v", got)
		}
	})
}

func TestUVPython(t *testing.T) {
	python314 := extra("uv-python", "python314", map[string]string{"version": "3.14"})
	python3142 := extra("uv-python", "python3142", map[string]string{"version": "3.14.2"})

	t.Run("detect installed location and matched pin", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("/managed/python/3.14/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		fake.Runner.Stub(ok("/managed/python/3.14.2/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14.2")

		found, err := kinds.UVPython{}.Detect(t.Context(), env, []manifest.Extra{python314, python3142})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["python314"]; !d.Installed || d.Version != "3.14" || d.Location != "/managed/python/3.14/bin/python" {
			t.Errorf("python314 = %+v", d)
		}
		if d := found["python3142"]; !d.Installed || d.Version != "3.14.2" || d.Location != "/managed/python/3.14.2/bin/python" {
			t.Errorf("python3142 = %+v", d)
		}
		if got := calls(fake); len(got) != 2 {
			t.Errorf("calls = %v, want two uv find probes", got)
		}
	})

	t.Run("detect missing on nonzero exit", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("No interpreter found"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		found, err := kinds.UVPython{}.Detect(t.Context(), env, []manifest.Extra{python314})
		if err != nil {
			t.Fatal(err)
		}
		if found["python314"].Installed {
			t.Errorf("found = %+v", found)
		}
	})

	t.Run("detect empty path is missing", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("  \n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		found, err := kinds.UVPython{}.Detect(t.Context(), env, []manifest.Extra{python314})
		if err != nil || found["python314"].Installed {
			t.Errorf("Detect() = %+v, %v", found, err)
		}
	})

	t.Run("detect canceled context is propagated", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.StubError(context.Canceled, "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		_, err := kinds.UVPython{}.Detect(t.Context(), env, []manifest.Extra{python314})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Detect() = %v, want context.Canceled", err)
		}
	})

	t.Run("detect nonzero exit after cancellation is context canceled", func(t *testing.T) {
		fake := jigtest.NewEnv()
		deps := fake.Deps()
		deps.Runner = contextExitRunner{}
		j, err := jig.New(deps, _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = kinds.UVPython{}.Detect(ctx, j.Env(nil), []manifest.Extra{python314})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Detect() = %v, want context.Canceled", err)
		}
		if _, ok := errors.AsType[*jig.CommandError](err); ok {
			t.Errorf("canceled probe was returned as CommandError: %v", err)
		}
	})

	t.Run("detect nonzero exit after timeout is deadline exceeded", func(t *testing.T) {
		fake := jigtest.NewEnv()
		deps := fake.Deps()
		deps.Runner = contextExitRunner{}
		j, err := jig.New(deps, _dirs, _linux, jig.WithHandlers(kinds.Defaults()...))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		_, err = kinds.UVPython{}.Detect(ctx, j.Env(nil), []manifest.Extra{python314})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Detect() = %v, want context.DeadlineExceeded", err)
		}
		if _, ok := errors.AsType[*jig.CommandError](err); ok {
			t.Errorf("timed-out probe was returned as CommandError: %v", err)
		}
	})

	t.Run("detect binary failure is propagated", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		failure := errors.New("uv executable failed")
		fake.Runner.StubError(failure, "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		_, err := kinds.UVPython{}.Detect(t.Context(), env, []manifest.Extra{python314})
		if !errors.Is(err, failure) {
			t.Errorf("Detect() = %v, want %v", err, failure)
		}
	})

	t.Run("install", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(""), "uv", "python", "install", "--no-config", "--reinstall", "--", "3.14.2")
		if err := (kinds.UVPython{}).Install(t.Context(), env, python3142); err != nil {
			t.Fatalf("Install() = %v", err)
		}
	})

	t.Run("remove", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("/managed/python/3.14.2/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		fake.Runner.Stub(ok(`[{"key":"cpython-3.14.2-linux-x86_64-gnu","path":"/managed/python/3.14.2/bin/python","symlink":""}]`), "uv", "python", "list", "--only-installed", "--managed-python", "--no-config", "--output-format", "json", "--", "3.14")
		fake.Runner.Stub(ok(""), "uv", "python", "uninstall", "--no-config", "--", "cpython-3.14.2-linux-x86_64-gnu")
		if err := (kinds.UVPython{}).Remove(t.Context(), env, python314); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
	})

	t.Run("remove resolves exact key among multiple partial matches", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("/managed/python/3.14.2/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		fake.Runner.Stub(ok(`[{"key":"cpython-3.14.1-linux-x86_64-gnu","path":"/managed/python/3.14.1/bin/python","symlink":""},{"key":"cpython-3.14.2-linux-x86_64-gnu","path":"/managed/python/3.14.2/bin/python","symlink":""}]`), "uv", "python", "list", "--only-installed", "--managed-python", "--no-config", "--output-format", "json", "--", "3.14")
		fake.Runner.Stub(ok(""), "uv", "python", "uninstall", "--no-config", "--", "cpython-3.14.2-linux-x86_64-gnu")
		if err := (kinds.UVPython{}).Remove(t.Context(), env, python314); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
		got := calls(fake)
		if !slices.Contains(got, "uv python uninstall --no-config -- cpython-3.14.2-linux-x86_64-gnu") {
			t.Errorf("calls = %v, want exact matched key", got)
		}
		if slices.Contains(got, "uv python uninstall --no-config -- cpython-3.14.1-linux-x86_64-gnu") {
			t.Errorf("remove touched another matching 3.14.x runtime: %v", got)
		}
	})

	t.Run("remove uses the unique key when paths do not match", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("/managed/python/3.14.2/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		fake.Runner.Stub(ok(`[{"key":"cpython-3.14.2-linux-x86_64-gnu","path":"/other/python","symlink":"/other/python-link"},{"key":"cpython-3.14.2-linux-x86_64-gnu","path":"/other/python-2","symlink":""}]`), "uv", "python", "list", "--only-installed", "--managed-python", "--no-config", "--output-format", "json", "--", "3.14")
		fake.Runner.Stub(ok(""), "uv", "python", "uninstall", "--no-config", "--", "cpython-3.14.2-linux-x86_64-gnu")
		if err := (kinds.UVPython{}).Remove(t.Context(), env, python314); err != nil {
			t.Fatalf("Remove() = %v", err)
		}
	})

	t.Run("remove refuses ambiguous runtimes", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("/managed/python/3.14.9/bin/python\n"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		fake.Runner.Stub(ok(`[{"key":"cpython-3.14.1-linux-x86_64-gnu","path":"/managed/python/3.14.1/bin/python","symlink":""},{"key":"cpython-3.14.2-linux-x86_64-gnu","path":"/managed/python/3.14.2/bin/python","symlink":""}]`), "uv", "python", "list", "--only-installed", "--managed-python", "--no-config", "--output-format", "json", "--", "3.14")
		err := (kinds.UVPython{}).Remove(t.Context(), env, python314)
		if err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("Remove() = %v, want ambiguous-runtime refusal", err)
		}
		for _, call := range calls(fake) {
			if strings.Contains(call, "uv python uninstall") {
				t.Errorf("uninstall ran for ambiguous runtimes: %v", calls(fake))
			}
		}
	})

	t.Run("remove missing", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(failed("not found"), "uv", "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", "3.14")
		err := kinds.UVPython{}.Remove(t.Context(), env, python314)
		if !errors.Is(err, jig.ErrNotInstalled) {
			t.Errorf("Remove() = %v, want ErrNotInstalled", err)
		}
		if slices.Contains(calls(fake), "uv python uninstall --no-config -- cpython-3.14.2-linux-x86_64-gnu") {
			t.Error("tried to uninstall missing Python")
		}
	})
}

func TestNodeRuntime(t *testing.T) {
	node := extra("node-runtime", "node", map[string]string{"channel": "lts-latest", "default": "true"})

	t.Run("detect", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok("* v22.11.0 default, lts-latest\n* system\n"), "fnm", "list")
		fake.Runner.Stub(ok("v22.11.0\n"), "fnm", "exec", "--using=lts-latest", "--", "node", "--version")
		found, err := kinds.NodeRuntime{}.Detect(t.Context(), env, []manifest.Extra{node, extra("node-runtime", "old", map[string]string{"channel": "18"})})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["node"]; !d.Installed || d.Version != "22.11.0" {
			t.Errorf("node = %+v", d)
		}
		if found["old"].Installed {
			t.Error("unlisted channel reported installed")
		}
	})

	t.Run("install sets the default, best effort", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		fake.Runner.Stub(ok(""), "fnm", "install", "lts-latest")
		fake.Runner.Stub(failed("cannot set default"), "fnm", "default", "lts-latest")
		if err := (kinds.NodeRuntime{}).Install(t.Context(), env, node); err != nil {
			t.Fatalf("Install() = %v, want success despite the default failing", err)
		}
		if got := calls(fake); !slices.Equal(got, []string{"fnm install lts-latest", "fnm default lts-latest"}) {
			t.Errorf("calls = %v", got)
		}
	})
}

func TestNPMGlobal(t *testing.T) {
	node := extra("node-runtime", "node", map[string]string{"channel": "lts-latest"})
	ts := manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}, Params: map[string]string{"version": "5.9.3"}}
	m := &manifest.Manifest{Extras: []manifest.Extra{node, ts}}

	t.Run("detect reads the named package only", func(t *testing.T) {
		fake, env := setup(t, _linux, m)
		listing := "npm warn something\n" + `{"dependencies":{"typescript":{"version":"5.9.3"},"other":{"version":"9.9.9"}}}`
		fake.Runner.Stub(ok(listing), "fnm", "exec", "--using=lts-latest", "--", "npm", "list", "-g", "typescript", "--json")
		found, err := kinds.NPMGlobal{}.Detect(t.Context(), env, []manifest.Extra{ts})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["typescript"]; !d.Installed || d.Version != "5.9.3" {
			t.Errorf("typescript = %+v", d)
		}
	})

	t.Run("missing package exits non-zero", func(t *testing.T) {
		fake, env := setup(t, _linux, m)
		fake.Runner.Stub(jig.CommandResult{ExitCode: 1, Stdout: "{}"}, "fnm", "exec", "--using=lts-latest", "--", "npm", "list", "-g", "typescript", "--json")
		found, err := kinds.NPMGlobal{}.Detect(t.Context(), env, []manifest.Extra{ts})
		if err != nil || found["typescript"].Installed {
			t.Errorf("Detect() = %+v, %v; want not installed", found, err)
		}
	})

	t.Run("install pins the version, disables scripts and uses npm.cmd on Windows", func(t *testing.T) {
		fake, env := setup(t, manifest.Platform{OS: "windows", Arch: "amd64"}, m)
		fake.Runner.Stub(ok(""), "fnm", "exec", "--using=lts-latest", "--", "npm.cmd", "install", "-g", "--ignore-scripts", "typescript@5.9.3")
		if err := (kinds.NPMGlobal{}).Install(t.Context(), env, ts); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("install with integrity packs, verifies SHA-512, installs tarball and cleans up", func(t *testing.T) {
		tarballBytes := []byte("verified package tarball")
		pinned := manifest.Extra{
			Kind: "npm-global", Name: "@asyncapi/cli", Requires: []string{"node"},
			Params: map[string]string{"version": "6.2.0", "integrity": sha512Integrity(tarballBytes)},
		}
		fake, env := setup(t, _linux, &manifest.Manifest{Extras: []manifest.Extra{node, pinned}})
		workDir := filepath.Join(_dirs.Cache, "npm-asyncapi-cli")
		tarball := filepath.Join(workDir, "asyncapi-cli-6.2.0.tgz")
		fake.FS.Seed(tarball, tarballBytes, 0o644)
		fake.Runner.Stub(ok("asyncapi-cli-6.2.0.tgz\n"), "fnm", "exec", "--using=lts-latest", "--", "npm", "pack", "--location=global", "--ignore-scripts", "--pack-destination", workDir, "@asyncapi/cli@6.2.0")
		fake.Runner.Stub(ok(""), "fnm", "exec", "--using=lts-latest", "--", "npm", "install", "-g", "--ignore-scripts", tarball)

		if err := (kinds.NPMGlobal{}).Install(t.Context(), env, pinned); err != nil {
			t.Fatalf("Install() = %v", err)
		}
		wantCalls := []string{
			"fnm exec --using=lts-latest -- npm pack --location=global --ignore-scripts --pack-destination " + workDir + " @asyncapi/cli@6.2.0",
			"fnm exec --using=lts-latest -- npm install -g --ignore-scripts " + tarball,
		}
		if got := calls(fake); !slices.Equal(got, wantCalls) {
			t.Errorf("calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantCalls, "\n"))
		}
		if fake.FS.Exists(workDir) {
			t.Errorf("work directory %s was not removed after install", workDir)
		}
	})

	t.Run("install with mismatched integrity aborts before npm install and cleans up", func(t *testing.T) {
		pinned := manifest.Extra{
			Kind: "npm-global", Name: "@asyncapi/cli", Requires: []string{"node"},
			Params: map[string]string{"version": "6.2.0", "integrity": sha512Integrity([]byte("expected bytes"))},
		}
		fake, env := setup(t, _linux, &manifest.Manifest{Extras: []manifest.Extra{node, pinned}})
		workDir := filepath.Join(_dirs.Cache, "npm-asyncapi-cli")
		tarball := filepath.Join(workDir, "asyncapi-cli-6.2.0.tgz")
		fake.FS.Seed(tarball, []byte("tampered bytes"), 0o644)
		fake.Runner.Stub(ok("asyncapi-cli-6.2.0.tgz\n"), "fnm", "exec", "--using=lts-latest", "--", "npm", "pack", "--location=global", "--ignore-scripts", "--pack-destination", workDir, "@asyncapi/cli@6.2.0")

		err := (kinds.NPMGlobal{}).Install(t.Context(), env, pinned)
		if !errors.Is(err, jig.ErrChecksumMismatch) {
			t.Fatalf("Install() = %v, want ErrChecksumMismatch", err)
		}
		for _, c := range calls(fake) {
			if strings.Contains(c, "npm install") {
				t.Errorf("npm install ran despite integrity mismatch: %s", c)
			}
		}
		if fake.FS.Exists(workDir) {
			t.Errorf("work directory %s was not removed after mismatch", workDir)
		}
	})

	t.Run("requires a node runtime", func(t *testing.T) {
		_, env := setup(t, _linux, &manifest.Manifest{Extras: []manifest.Extra{ts}})
		if err := (kinds.NPMGlobal{}).Install(t.Context(), env, ts); err == nil || !strings.Contains(err.Error(), "node-runtime") {
			t.Errorf("Install() = %v, want a missing runtime error", err)
		}
	})

	t.Run("rejects an empty node channel", func(t *testing.T) {
		emptyNode := extra("node-runtime", "node", map[string]string{})
		_, env := setup(t, _linux, &manifest.Manifest{Extras: []manifest.Extra{emptyNode, ts}})
		if _, err := (kinds.NPMGlobal{}).Detect(t.Context(), env, []manifest.Extra{ts}); err == nil || !strings.Contains(err.Error(), "empty channel") {
			t.Errorf("Detect() = %v, want an empty channel error", err)
		}
		if err := (kinds.NPMGlobal{}).Install(t.Context(), env, ts); err == nil || !strings.Contains(err.Error(), "empty channel") {
			t.Errorf("Install() = %v, want an empty channel error", err)
		}
	})
}

func sha512Integrity(data []byte) string {
	sum := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

func TestJDK(t *testing.T) {
	jdk := extra("jdk", "temurin:25", nil)
	arcHome := filepath.Join(_home, "Library", "Caches", "Coursier", "arc", "https", "github.com", "adoptium",
		"releases", "OpenJDK25U-jdk_aarch64_mac_hotspot_25.0.3_9.tar.gz", "jdk-25.0.3+9", "Contents", "Home")
	darwin := manifest.Platform{OS: "darwin", Arch: "arm64"}

	t.Run("detect never downloads", func(t *testing.T) {
		fake, env := setup(t, darwin, nil)
		fake.Runner.Stub(ok(arcHome+"\n"), "cs", "java-home", "--jvm", "temurin:25", "--mode", "offline")
		found, err := kinds.JDK{}.Detect(t.Context(), env, []manifest.Extra{jdk, extra("jdk", "zulu:8", nil)})
		if err != nil {
			t.Fatal(err)
		}
		if d := found["temurin:25"]; !d.Installed || d.Location != arcHome {
			t.Errorf("temurin = %+v", d)
		}
		if found["zulu:8"].Installed {
			t.Error("uncached JDK reported installed")
		}
		for _, c := range calls(fake) {
			if !strings.HasSuffix(c, "--mode offline") {
				t.Errorf("probe without offline mode: %s", c)
			}
		}
	})

	t.Run("the jvm field overrides the name", func(t *testing.T) {
		fake, env := setup(t, darwin, nil)
		fake.Runner.Stub(ok(""), "cs", "java-home", "--jvm", "temurin:21")
		if err := (kinds.JDK{}).Install(t.Context(), env, extra("jdk", "java", map[string]string{"jvm": "temurin:21"})); err != nil {
			t.Fatal(err)
		}
	})

	removal := []struct {
		name     string
		platform manifest.Platform
		vars     map[string]string
		home     string
		deleted  string
		download string // the archive Coursier downloaded, deleted too
	}{
		{"archive cache on macOS", darwin, nil, arcHome,
			filepath.Join(_home, "Library", "Caches", "Coursier", "arc", "https", "github.com", "adoptium", "releases", "OpenJDK25U-jdk_aarch64_mac_hotspot_25.0.3_9.tar.gz"),
			filepath.Join(_home, "Library", "Caches", "Coursier", "v1", "https", "github.com", "adoptium", "releases", "OpenJDK25U-jdk_aarch64_mac_hotspot_25.0.3_9.tar.gz")},
		{"jvm cache on Linux", _linux, nil,
			filepath.Join(_home, ".cache", "coursier", "jvm", "temurin@25", "bin", ".."),
			filepath.Join(_home, ".cache", "coursier", "jvm", "temurin@25"), ""},
		{"overridden jvm cache", _linux, map[string]string{"COURSIER_JVM_CACHE": filepath.FromSlash("/opt/jvms")},
			filepath.FromSlash("/opt/jvms/temurin@25/Contents/Home"), filepath.FromSlash("/opt/jvms/temurin@25"), ""},
		// Coursier reads COURSIER_ARCHIVE_CACHE; COURSIER_ARC_CACHE has no effect on it.
		{"overridden archive and download caches", _linux, map[string]string{"COURSIER_ARCHIVE_CACHE": filepath.FromSlash("/opt/arc"), "COURSIER_ARC_CACHE": filepath.FromSlash("/wrong"), "COURSIER_CACHE": filepath.FromSlash("/opt/dl")},
			filepath.FromSlash("/opt/arc/https/example.com/jdk.tar.gz/jdk-25/bin/.."), filepath.FromSlash("/opt/arc/https/example.com/jdk.tar.gz"),
			filepath.FromSlash("/opt/dl/https/example.com/jdk.tar.gz")},
		{"windows paths compare case-insensitively", manifest.Platform{OS: "windows", Arch: "amd64"},
			map[string]string{"LOCALAPPDATA": `C:\Users\Dev\AppData\Local`},
			`c:\users\dev\appdata\local\Coursier\Cache\jvm\temurin@25`,
			filepath.Join(`C:\Users\Dev\AppData\Local`, "Coursier", "Cache", "jvm", "temurin@25"), ""},
	}
	for _, tt := range removal {
		t.Run("remove from "+tt.name, func(t *testing.T) {
			fake, env := setup(t, tt.platform, nil)
			maps.Copy(fake.Vars, tt.vars)
			fake.Runner.Stub(ok(tt.home), "cs", "java-home", "--jvm", "temurin:25", "--mode", "offline")
			fake.FS.Seed(filepath.Join(tt.deleted, "release"), []byte("JAVA_VERSION=25"), 0)
			sibling := filepath.Join(filepath.Dir(tt.deleted), "keep", "file")
			fake.FS.Seed(sibling, []byte("x"), 0)
			var downloaded []string
			if tt.download != "" {
				checked := filepath.Join(filepath.Dir(tt.download), "."+filepath.Base(tt.download)+".checked")
				downloaded = []string{tt.download, checked}
				for _, p := range downloaded {
					fake.FS.Seed(p, []byte("x"), 0)
				}
				fake.FS.Seed(filepath.Join(filepath.Dir(tt.download), "other.tar.gz"), []byte("x"), 0)
			}

			if err := (kinds.JDK{}).Remove(t.Context(), env, jdk); err != nil {
				t.Fatalf("Remove() = %v", err)
			}
			if fake.FS.Exists(tt.deleted) {
				t.Errorf("%s not deleted", tt.deleted)
			}
			if !fake.FS.Exists(sibling) {
				t.Error("a sibling of the JDK was deleted")
			}
			for _, p := range downloaded {
				if fake.FS.Exists(p) {
					t.Errorf("download %s not deleted", p)
				}
			}
			if tt.download != "" && !fake.FS.Exists(filepath.Join(filepath.Dir(tt.download), "other.tar.gz")) {
				t.Error("another download was deleted")
			}
		})
	}

	t.Run("refuses a home outside Coursier's caches", func(t *testing.T) {
		fake, env := setup(t, _linux, nil)
		outside := filepath.FromSlash("/usr/lib/jvm/java-25")
		fake.Runner.Stub(ok(outside), "cs", "java-home", "--jvm", "temurin:25", "--mode", "offline")
		fake.FS.Seed(filepath.Join(outside, "release"), []byte("x"), 0)

		if err := (kinds.JDK{}).Remove(t.Context(), env, jdk); !errors.Is(err, jig.ErrNotManaged) || !strings.Contains(err.Error(), "not inside Coursier") {
			t.Fatalf("Remove() = %v, want an ErrNotManaged refusal", err)
		}
		if !fake.FS.Exists(outside) {
			t.Error("a JDK outside Coursier's caches was deleted")
		}
	})

	t.Run("remove of a missing JDK", func(t *testing.T) {
		_, env := setup(t, _linux, nil)
		if err := (kinds.JDK{}).Remove(t.Context(), env, jdk); !errors.Is(err, jig.ErrNotInstalled) {
			t.Errorf("Remove() = %v, want ErrNotInstalled", err)
		}
	})
}

func TestJVMSelector(t *testing.T) {
	if got := kinds.JVMSelector(manifest.Extra{Name: "temurin:25"}); got != "temurin:25" {
		t.Errorf("JVMSelector(default) = %q", got)
	}
	e := manifest.Extra{Name: "java", Params: map[string]string{"jvm": "temurin:21"}}
	if got := kinds.JVMSelector(e); got != "temurin:21" {
		t.Errorf("JVMSelector(override) = %q", got)
	}
}

func TestNodeChannel(t *testing.T) {
	runtime := manifest.Extra{Kind: manifest.KindNodeRuntime, Name: "node", Params: map[string]string{"channel": "lts-latest"}}
	npm := manifest.Extra{Kind: manifest.KindNPMGlobal, Name: "typescript", Requires: []string{"node"}}
	m := &manifest.Manifest{Extras: []manifest.Extra{runtime}}
	if got, err := kinds.NodeChannel(m, npm); err != nil || got != "lts-latest" {
		t.Errorf("NodeChannel(valid) = %q, %v", got, err)
	}
	if _, err := kinds.NodeChannel(nil, npm); err == nil {
		t.Error("NodeChannel(nil) succeeded")
	}
	if _, err := kinds.NodeChannel(&manifest.Manifest{}, npm); err == nil {
		t.Error("NodeChannel(missing runtime) succeeded")
	}
	empty := &manifest.Manifest{Extras: []manifest.Extra{{Kind: manifest.KindNodeRuntime, Name: "node", Params: map[string]string{}}}}
	if _, err := kinds.NodeChannel(empty, npm); err == nil {
		t.Error("NodeChannel(empty channel) succeeded")
	}
}
