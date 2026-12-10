// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jig_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/archive"
	"github.com/rauny-brandao/jig/fetch"
	"github.com/rauny-brandao/jig/host"
	"github.com/rauny-brandao/jig/jigtest"
	"github.com/rauny-brandao/jig/manifest"
)

var (
	_linux  = manifest.Platform{OS: "linux", Arch: "amd64"}
	_darwin = manifest.Platform{OS: "darwin", Arch: "arm64"}
	_home   = filepath.FromSlash("/home/dev")
	_dirs   = jig.Dirs{
		Base:  filepath.Join(_home, ".jig"),
		Bin:   filepath.Join(_home, ".jig", "bin"),
		Cache: filepath.Join(_home, ".jig", "cache"),
		Home:  _home,
	}
)

type failingAssetExtractor struct {
	jig.Extractor
	calls atomic.Int32
	err   error
}

type mutatingAssetExtractor struct {
	*jigtest.Extractor
}

func (e *mutatingAssetExtractor) ExtractAsset(info jig.ExtractInfo, archivePath string, format manifest.Format, destDir string) ([]string, error) {
	if len(info.Asset.ExtraBinaries) != 0 {
		info.Asset.ExtraBinaries[0] = "mutated/mutated"
	}
	return e.Extractor.ExtractAsset(info, archivePath, format, destDir)
}

func (e *failingAssetExtractor) ExtractAsset(jig.ExtractInfo, string, manifest.Format, string) ([]string, error) {
	e.calls.Add(1)
	return nil, e.err
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newJig(t *testing.T, env *jigtest.Env, platform manifest.Platform, opts ...jig.Option) *jig.Jig {
	t.Helper()
	j, err := jig.New(env.Deps(), _dirs, platform, opts...)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return j
}

// archiveTool returns a tar.gz tool whose archive is registered with env:
// <name>_<version>/bin/<name> plus an extra binary <name>x.
func archiveTool(env *jigtest.Env, name, ver string) manifest.Tool {
	body := []byte("archive of " + name + " " + ver)
	url := "https://example.com/" + name + "/v{version}/" + name + "_{version}.tar.gz"
	env.Fetcher.Serve(strings.ReplaceAll(url, "{version}", ver), body)
	env.Extractor.Register(body, map[string]jigtest.File{
		name + "_" + ver + "/bin/" + name:       {Data: []byte(name + " binary " + ver), Mode: 0o755},
		name + "_" + ver + "/bin/" + name + "x": {Data: []byte(name + "x binary " + ver), Mode: 0o755},
		name + "_" + ver + "/README":            {Data: []byte("readme")},
	})
	asset := manifest.Asset{
		URL:           url,
		ArchiveFormat: manifest.FormatTarGz,
		BinaryName:    name,
		BinaryPath:    name + "_{version}/bin/" + name,
		ExtraBinaries: []string{name + "_{version}/bin/" + name + "x"},
		SHA256:        digest(body),
	}
	return manifest.Tool{
		Version:       ver,
		Platforms:     map[string]manifest.Asset{"linux_amd64": asset, "darwin_arm64": asset},
		VerifyCommand: []string{name, "--version"},
		VerifyPattern: name + " version {version}",
	}
}

func manifestOf(tools map[string]manifest.Tool) *manifest.Manifest {
	return &manifest.Manifest{Tools: tools}
}

// stubInstalled makes the managed binary at path report ver and seeds an
// archive tool's <name>x sibling so existing installed fixtures stay complete.
func stubInstalled(env *jigtest.Env, path, name, ver string) {
	env.FS.Seed(path, []byte("installed"), 0o755)
	env.Runner.Stub(jig.CommandResult{Stdout: name + " version " + ver + "\n"}, path, "--version")
	env.FS.Seed(filepath.Join(filepath.Dir(path), name+"x"), []byte("installed extra"), 0o755)
}

func TestNewRequiresDepsDirsAndPlatform(t *testing.T) {
	_, err := jig.New(jig.Deps{}, jig.Dirs{}, manifest.Platform{})
	if err == nil {
		t.Fatal("New() succeeded with nothing configured")
	}
	for _, want := range []string{"FS", "Fetcher", "Extractor", "Runner", "dirs", "platform"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestStatusReportsEachState(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)

	unsupported := archiveTool(env, "winonly", "1.0.0")
	unsupported.Platforms = map[string]manifest.Asset{"windows_amd64": unsupported.Platforms["linux_amd64"]}
	broken := archiveTool(env, "broken", "1.0.0")
	m := manifestOf(map[string]manifest.Tool{
		"current":  archiveTool(env, "current", "2.0.0"),
		"newer":    archiveTool(env, "newer", "2.0.0"),
		"old":      archiveTool(env, "old", "2.0.0"),
		"absent":   archiveTool(env, "absent", "2.0.0"),
		"broken":   broken,
		"winonly":  unsupported,
		"unparsed": archiveTool(env, "unparsed", "2.0.0"),
	})
	stubInstalled(env, filepath.Join(_dirs.Bin, "current"), "current", "2.0.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "newer"), "newer", "2.1.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "old"), "old", "1.9.9")
	env.FS.Seed(filepath.Join(_dirs.Bin, "broken"), []byte("x"), 0o755)
	env.Runner.Stub(jig.CommandResult{ExitCode: 1}, filepath.Join(_dirs.Bin, "broken"), "--version")
	env.FS.Seed(filepath.Join(_dirs.Bin, "unparsed"), []byte("x"), 0o755)
	env.Runner.Stub(jig.CommandResult{Stdout: "something else"}, filepath.Join(_dirs.Bin, "unparsed"), "--version")

	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}

	got := map[string]string{}
	var names []string
	for _, s := range statuses {
		names = append(names, s.Name)
		got[s.Name] = string(s.State) + " " + s.Have
		if s.Kind != jig.KindTool {
			t.Errorf("%s kind = %q", s.Name, s.Kind)
		}
	}
	want := map[string]string{
		"current":  "ok 2.0.0",
		"newer":    "newer 2.1.0",
		"old":      "outdated 1.9.9",
		"absent":   "missing ",
		"broken":   "missing ",
		"unparsed": "missing ",
		"winonly":  "unsupported ",
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %q, want %q", name, got[name], w)
		}
	}
	if !slices.IsSorted(names) {
		t.Errorf("statuses not sorted by name: %v", names)
	}
}

func TestStatusReportsMissingArchiveExtras(t *testing.T) {
	t.Run("pin and reinstall", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		tool := archiveTool(env, "x", "2.0.0")
		asset := tool.Platforms["linux_amd64"]
		asset.ExtraBinaries = []string{
			"x_2.0.0/bin/zeta",
			"x_2.0.0/bin/middle",
			"x_2.0.0/bin/alpha",
		}
		tool.Platforms["linux_amd64"] = asset
		m := manifestOf(map[string]manifest.Tool{"x": tool})
		body := []byte("archive of x 2.0.0")
		env.Extractor.Register(body, map[string]jigtest.File{
			"x_2.0.0/bin/x":      {Data: []byte("x binary 2.0.0"), Mode: 0o755},
			"x_2.0.0/bin/zeta":   {Data: []byte("zeta binary 2.0.0"), Mode: 0o755},
			"x_2.0.0/bin/middle": {Data: []byte("middle binary 2.0.0"), Mode: 0o755},
			"x_2.0.0/bin/alpha":  {Data: []byte("alpha binary 2.0.0"), Mode: 0o755},
			"x_2.0.0/README":     {Data: []byte("readme")},
		})
		main := filepath.Join(_dirs.Bin, "x")
		stubInstalled(env, main, "x", "2.0.0")
		env.FS.Seed(filepath.Join(_dirs.Bin, "middle"), []byte("middle binary 2.0.0"), 0o755)

		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 {
			t.Fatalf("Status() = %+v, want one status", statuses)
		}
		s := statuses[0]
		if s.State != jig.StateIncomplete || s.Have != "2.0.0" || s.Want != "2.0.0" {
			t.Errorf("status = %+v, want incomplete at pin", s)
		}
		wantMissing := []string{
			filepath.Join(_dirs.Bin, "zeta"),
			filepath.Join(_dirs.Bin, "alpha"),
		}
		if !slices.Equal(s.MissingPaths, wantMissing) {
			t.Errorf("MissingPaths = %v, want %v", s.MissingPaths, wantMissing)
		}

		plan := j.Plan(statuses, jig.PlanOptions{})
		if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpReinstall || plan.Actions[0].From != "2.0.0" || plan.Actions[0].To != "2.0.0" {
			t.Fatalf("plan = %+v, want one reinstall at the pin", plan.Actions)
		}
		results, err := j.Apply(t.Context(), plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := results.Err(); err != nil {
			t.Fatalf("Apply() failed: %v", err)
		}
		assertBinary(t, env, filepath.Join(_dirs.Bin, "zeta"), "zeta binary 2.0.0")
		assertBinary(t, env, filepath.Join(_dirs.Bin, "alpha"), "alpha binary 2.0.0")

		fresh, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(fresh) != 1 || fresh[0].State != jig.StateOK || fresh[0].MissingPaths != nil {
			t.Errorf("fresh status = %+v, want ok with nil MissingPaths", fresh)
		}
	})

	t.Run("outdated", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		tool := archiveTool(env, "x", "2.0.0")
		m := manifestOf(map[string]manifest.Tool{"x": tool})
		stubInstalled(env, filepath.Join(_dirs.Bin, "x"), "x", "1.9.9")
		extra := filepath.Join(_dirs.Bin, "xx")
		if err := env.FS.Remove(extra); err != nil {
			t.Fatal(err)
		}
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if statuses[0].State != jig.StateOutdated || !slices.Equal(statuses[0].MissingPaths, []string{extra}) {
			t.Errorf("status = %+v, want outdated with missing extra", statuses[0])
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpUpgrade {
			t.Errorf("plan = %+v, want upgrade", plan.Actions)
		}
	})

	t.Run("newer", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		tool := archiveTool(env, "x", "2.0.0")
		m := manifestOf(map[string]manifest.Tool{"x": tool})
		stubInstalled(env, filepath.Join(_dirs.Bin, "x"), "x", "2.1.0")
		extra := filepath.Join(_dirs.Bin, "xx")
		if err := env.FS.Remove(extra); err != nil {
			t.Fatal(err)
		}
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if statuses[0].State != jig.StateNewer || !slices.Equal(statuses[0].MissingPaths, []string{extra}) {
			t.Errorf("status = %+v, want newer with missing extra", statuses[0])
		}
		if !j.Plan(statuses, jig.PlanOptions{}).Empty() {
			t.Errorf("default plan touched newer tool: %+v", j.Plan(statuses, jig.PlanOptions{}).Actions)
		}
	})

	t.Run("main absent", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		tool := archiveTool(env, "x", "2.0.0")
		statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"x": tool}))
		if err != nil {
			t.Fatal(err)
		}
		if statuses[0].State != jig.StateMissing || statuses[0].MissingPaths != nil {
			t.Errorf("status = %+v, want missing with nil MissingPaths", statuses[0])
		}
	})
}

func TestIncompleteToolStillProbesDependentExtra(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option())
	tool := archiveTool(env, "gh", "2.0.0")
	m := &manifest.Manifest{
		Tools: map[string]manifest.Tool{"gh": tool},
		Extras: []manifest.Extra{{
			Kind: "ext", Name: "stack", Requires: []string{"gh"}, Reinstall: manifest.ReinstallAlways,
		}},
	}
	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
	if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
		t.Fatal(err)
	}
	f.ext.installed["stack"] = ""

	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]jig.Status{}
	for _, s := range statuses {
		byName[s.Name] = s
	}
	if byName["gh"].State != jig.StateIncomplete {
		t.Errorf("gh state = %s, want incomplete", byName["gh"].State)
	}
	if byName["stack"].State != jig.StateOK {
		t.Errorf("stack state = %s, want ok", byName["stack"].State)
	}
	if calls := f.ext.Calls(); !slices.Equal(calls, []string{"detect stack"}) {
		t.Errorf("ext calls = %v, want detect stack", calls)
	}
	selected := j.Plan(statuses, jig.PlanOptions{Select: jig.Named("stack")})
	if len(selected.Actions) != 1 || selected.Actions[0].Name != "stack" || selected.Actions[0].Op != jig.OpReinstall || selected.Actions[0].Blocked != nil {
		t.Errorf("selected plan = %+v, want one unblocked stack reinstall and no gh repair", selected.Actions)
	}
	defaultPlan := j.Plan(statuses, jig.PlanOptions{})
	if len(defaultPlan.Actions) != 2 {
		t.Fatalf("default plan = %+v, want gh and stack reinstalls", defaultPlan.Actions)
	}
	gh, stack := defaultPlan.Actions[0], defaultPlan.Actions[1]
	if gh.Name != "gh" || gh.Kind != jig.KindTool || gh.Op != jig.OpReinstall || gh.From != "2.0.0" || gh.To != "2.0.0" || gh.Blocked != nil {
		t.Errorf("default gh action = %+v, want unblocked reinstall gh 2.0.0->2.0.0", gh)
	}
	if stack.Name != "stack" || stack.Kind != jig.Kind("ext") || stack.Op != jig.OpReinstall || stack.From != "" || stack.To != "" || stack.Blocked != nil {
		t.Errorf("default stack action = %+v, want unblocked reinstall stack", stack)
	}
}

func TestPlanRemoveIncompleteTool(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	tool := archiveTool(env, "gh", "2.0.0")
	m := manifestOf(map[string]manifest.Tool{"gh": tool})
	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
	if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != jig.StateIncomplete {
		t.Fatalf("Status() = %+v, want one incomplete tool", statuses)
	}
	plan := j.PlanRemove(statuses, jig.RemoveOptions{})
	if len(plan.Actions) != 1 || plan.Actions[0].Name != "gh" || plan.Actions[0].Op != jig.OpRemove {
		t.Fatalf("PlanRemove() = %+v, want gh remove", plan.Actions)
	}
	results, err := j.Apply(t.Context(), plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := results.Err(); err != nil {
		t.Fatalf("Apply removal failed: %v", err)
	}
	if len(results) != 1 || results[0].Skipped || results[0].Err != nil {
		t.Fatalf("Apply removal results = %+v, want one successful not-skipped result", results)
	}
	if env.FS.Exists(filepath.Join(_dirs.Bin, "gh")) {
		t.Error("main binary remains after removal")
	}
}

func TestStatusRecordedAndWithRecordForIncompleteTool(t *testing.T) {
	t.Run("recorded ignores deleted extra", func(t *testing.T) {
		env := jigtest.NewEnv()
		tool := archiveTool(env, "gh", "2.0.0")
		m := manifestOf(map[string]manifest.Tool{"gh": tool})
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		entry := jig.RecordEntry{Name: "gh", Kind: jig.KindTool, Version: "2.0.0", Asset: tool.Platforms["linux_amd64"]}
		if err := jigtest.SeedRecord(env.FS, _recordPath, []jig.RecordEntry{entry}); err != nil {
			t.Fatal(err)
		}
		stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
		if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
			t.Fatal(err)
		}
		live, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 || live[0].State != jig.StateIncomplete || live[0].MissingPaths == nil {
			t.Errorf("live Status() = %+v, want incomplete with MissingPaths", live)
		}
		statuses, err := j.StatusRecorded(m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 || statuses[0].State != jig.StateOK || statuses[0].MissingPaths != nil {
			t.Errorf("StatusRecorded() = %+v, want ok with nil MissingPaths", statuses)
		}
	})

	t.Run("reinstall preserves record", func(t *testing.T) {
		env := jigtest.NewEnv()
		tool := archiveTool(env, "gh", "2.0.0")
		m := manifestOf(map[string]manifest.Tool{"gh": tool})
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		entry := jig.RecordEntry{Name: "gh", Kind: jig.KindTool, Version: "2.0.0", Asset: tool.Platforms["linux_amd64"]}
		if err := jigtest.SeedRecord(env.FS, _recordPath, []jig.RecordEntry{entry}); err != nil {
			t.Fatal(err)
		}
		stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
		if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
			t.Fatal(err)
		}
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 || statuses[0].State != jig.StateIncomplete {
			t.Fatalf("live Status() = %+v, want incomplete", statuses)
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpReinstall {
			t.Fatalf("Plan() = %+v, want one reinstall", plan.Actions)
		}
		results, err := j.Apply(t.Context(), plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := results.Err(); err != nil {
			t.Fatal(err)
		}
		assertBinary(t, env, filepath.Join(_dirs.Bin, "ghx"), "ghx binary 2.0.0")
		fresh, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(fresh) != 1 || fresh[0].State != jig.StateOK {
			t.Errorf("fresh Status() = %+v, want ok", fresh)
		}
		entries, err := j.Record()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name != "gh" || entries[0].Version != "2.0.0" {
			t.Errorf("record after reinstall = %+v, want gh at 2.0.0", entries)
		}
	})

	t.Run("unpinned fixed asset preserves have", func(t *testing.T) {
		env := jigtest.NewEnv()
		body := []byte("fixed unpinned gh archive")
		url := "https://example.com/fixed-gh.tar.gz"
		env.Fetcher.Serve(url, body)
		env.Extractor.Register(body, map[string]jigtest.File{
			"gh/bin/gh":  {Data: []byte("gh binary 2.0.0"), Mode: 0o755},
			"gh/bin/ghx": {Data: []byte("ghx binary 2.0.0"), Mode: 0o755},
		})
		asset := manifest.Asset{
			URL: url, ArchiveFormat: manifest.FormatTarGz, BinaryName: "gh",
			BinaryPath: "gh/bin/gh", ExtraBinaries: []string{"gh/bin/ghx"}, SHA256: digest(body),
		}
		tool := manifest.Tool{
			Platforms:     map[string]manifest.Asset{"linux_amd64": asset},
			VerifyCommand: []string{"gh", "--version"}, VerifyPattern: "gh version {version}",
		}
		m := manifestOf(map[string]manifest.Tool{"gh": tool})
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
		if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
			t.Fatal(err)
		}

		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 || statuses[0].State != jig.StateIncomplete || statuses[0].Have != "2.0.0" || statuses[0].Want != "" {
			t.Fatalf("live Status() = %+v, want incomplete unpinned at Have 2.0.0", statuses)
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpReinstall || plan.Actions[0].From != "2.0.0" || plan.Actions[0].To != "" {
			t.Fatalf("Plan() = %+v, want unpinned reinstall from Have", plan.Actions)
		}
		results, err := j.Apply(t.Context(), plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := results.Err(); err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].Skipped || results[0].Err != nil {
			t.Fatalf("unpinned repair results = %+v, want one successful not-skipped result", results)
		}
		assertBinary(t, env, filepath.Join(_dirs.Bin, "ghx"), "ghx binary 2.0.0")
		entries, err := j.Record()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name != "gh" || entries[0].Version != "2.0.0" {
			t.Errorf("record after unpinned reinstall = %+v, want gh at Have 2.0.0", entries)
		}
	})

	t.Run("failed repair retains have", func(t *testing.T) {
		env := jigtest.NewEnv()
		tool := archiveTool(env, "gh", "2.0.0")
		m := manifestOf(map[string]manifest.Tool{"gh": tool})
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
		if err := env.FS.Remove(filepath.Join(_dirs.Bin, "ghx")); err != nil {
			t.Fatal(err)
		}
		env.Fetcher.Fail("https://example.com/gh/v2.0.0/gh_2.0.0.tar.gz", errors.New("repair failed"))

		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 || statuses[0].State != jig.StateIncomplete || statuses[0].Have != "2.0.0" {
			t.Fatalf("live Status() = %+v, want incomplete at Have 2.0.0", statuses)
		}
		results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
		if err != nil {
			t.Fatal(err)
		}
		if results.Err() == nil {
			t.Fatal("failed repair reported success")
		}
		entries, err := j.Record()
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name != "gh" || entries[0].Version != "2.0.0" {
			t.Errorf("record after failed repair = %+v, want gh at Have 2.0.0", entries)
		}
	})
}

func TestStatusComparesToolVersions(t *testing.T) {
	tests := []struct {
		have, want string
		state      jig.State
	}{
		{"1.2.3", "1.2.3", jig.StateOK},
		{"1.2.4", "1.2.3", jig.StateNewer},
		{"2.0.0", "1.9.9", jig.StateNewer},
		{"1.2.2", "1.2.3", jig.StateOutdated},
		{"1.2.3-rc.1", "1.2.3", jig.StateOutdated},
		{"1.2.3", "1.2.3-rc.1", jig.StateNewer},
		{"v1.2.3", "1.2.3", jig.StateOK},
		{"1.2.3", "v1.2.3", jig.StateOK},
		{"1.2.3+build.7", "1.2.3", jig.StateOK},
		{"v1.2.4", "1.2.3", jig.StateNewer},
		{"anything", "", jig.StateOK},
		{"1.2", "1.2", jig.StateOK},
		{"1.3", "1.2", jig.StateOutdated},
		{"1.2", "1.2.0", jig.StateOutdated},
		{"2.0.0", "nightly", jig.StateOutdated},
	}
	for _, tt := range tests {
		t.Run(tt.have+" vs "+tt.want, func(t *testing.T) {
			env := jigtest.NewEnv()
			j := newJig(t, env, _linux)
			tool := archiveTool(env, "x", "1.0.0")
			tool.Version = tt.want
			tool.VerifyPattern = "x {version}"
			env.FS.Seed(filepath.Join(_dirs.Bin, "x"), []byte("x"), 0o755)
			env.FS.Seed(filepath.Join(_dirs.Bin, "xx"), []byte("xx"), 0o755)
			env.Runner.Stub(jig.CommandResult{Stdout: "x " + tt.have + "\n"}, filepath.Join(_dirs.Bin, "x"), "--version")

			statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"x": tool}))
			if err != nil {
				t.Fatal(err)
			}
			if s := statuses[0]; s.State != tt.state || s.Have != tt.have {
				t.Errorf("state = %s, have %q; want %s, have %q", s.State, s.Have, tt.state, tt.have)
			}
		})
	}
}

func TestStatusDoesNotRunMissingBinaries(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)

	if _, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.0.0")})); err != nil {
		t.Fatal(err)
	}
	if calls := env.Runner.Calls(); len(calls) != 0 {
		t.Errorf("ran %v for a binary that does not exist", calls)
	}
}

func TestSDKAndBinaryPathsForRelocatableAssets(t *testing.T) {
	j := newJig(t, jigtest.NewEnv(), _linux)

	classic := manifest.Asset{ArchiveFormat: manifest.FormatSDK, BinaryName: "sdk", SDKDir: "my-sdk"}
	if got := j.SDKPath(classic); got != filepath.Join(_dirs.Base, "my-sdk") {
		t.Errorf("classic SDKPath = %q", got)
	}
	if got := j.BinaryPath(classic); got != filepath.Join(_dirs.Base, "my-sdk", "bin", "sdk") {
		t.Errorf("classic BinaryPath = %q", got)
	}

	relocatable := manifest.Asset{
		ArchiveFormat: manifest.FormatSDK,
		BinaryName:    "vmtool",
		SDKDir:        "vmtool-sdk-{version}",
		InstallDir:    "vmtool",
		BinaryPath:    "runtime/bin/vmtool",
	}
	if got := j.SDKPath(relocatable); got != filepath.Join(_dirs.Base, "vmtool") {
		t.Errorf("relocatable SDKPath = %q", got)
	}
	if got := j.BinaryPath(relocatable); got != filepath.Join(_dirs.Base, "vmtool", "runtime", "bin", "vmtool") {
		t.Errorf("relocatable BinaryPath = %q", got)
	}

	symlink := relocatable
	symlink.SymlinkBin = true
	if got := j.BinaryPath(symlink); got != filepath.Join(_dirs.Bin, "vmtool") {
		t.Errorf("symlink BinaryPath = %q", got)
	}
}

func TestStatusChecksTheSDKBinary(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	tool := sdkTool(env, "2.0.0")
	asset, _ := tool.Asset(_linux.Key())
	asset.ExtraBinaries = []string{"sdkx"}
	tool.Platforms[_linux.Key()] = asset
	stubInstalled(env, j.BinaryPath(asset), "sdk", "2.0.0")

	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"sdk": tool}))
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].State != jig.StateOK {
		t.Errorf("state = %q, want ok", statuses[0].State)
	}
	if statuses[0].MissingPaths != nil {
		t.Errorf("SDK MissingPaths = %v, want nil", statuses[0].MissingPaths)
	}
	if want := filepath.Join(_dirs.Base, "my-sdk", "bin", "sdk"); j.BinaryPath(asset) != want {
		t.Errorf("BinaryPath = %q, want %q", j.BinaryPath(asset), want)
	}
}

func TestStatusDoesNotProbeBinaryExtraBinaries(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	body := []byte("raw binary")
	asset := manifest.Asset{
		URL: "https://example.com/raw.bin", ArchiveFormat: manifest.FormatBinary,
		BinaryName: "raw", ExtraBinaries: []string{"rawx"}, SHA256: digest(body),
	}
	tool := manifest.Tool{
		Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset},
		VerifyCommand: []string{"raw", "--version"}, VerifyPattern: "raw version {version}",
	}
	main := filepath.Join(_dirs.Bin, "raw")
	stubInstalled(env, main, "raw", "1.0.0")
	if err := env.FS.Remove(filepath.Join(_dirs.Bin, "rawx")); err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"raw": tool}))
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != jig.StateOK || statuses[0].MissingPaths != nil {
		t.Errorf("binary status = %+v, want ok with nil MissingPaths", statuses)
	}
}

func TestInstallInfoJSONMarshal(t *testing.T) {
	if _, err := json.Marshal(jig.InstallInfo{Name: "x", Version: "1.0.0", Env: jig.Env{}}); err != nil {
		t.Fatalf("json.Marshal(InstallInfo) = %v", err)
	}
}

func TestPathDirs(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	if got := j.PathDirs(nil); !slices.Equal(got, []string{_dirs.Bin}) {
		t.Errorf("PathDirs(nil) = %v", got)
	}

	m := &manifest.Manifest{Tools: map[string]manifest.Tool{
		"binary":      {Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatBinary, BinaryName: "binary"}}},
		"z-sdk":       {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "z-sdk", BinaryName: "z"}}},
		"a-sdk":       {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "a-sdk", InstallDir: "custom", BinaryPath: "runtime/bin/other", BinaryName: "a"}}},
		"linked":      {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "linked", BinaryName: "linked", SymlinkBin: true}}},
		"unsupported": {Version: "2.0.0", Platforms: map[string]manifest.Asset{"darwin_arm64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "darwin-sdk", BinaryName: "unsupported"}}},
		"shared":      {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "a-sdk", InstallDir: "custom", BinaryPath: "runtime/bin/other", BinaryName: "shared"}}},
		"unsafe":      {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {ArchiveFormat: manifest.FormatSDK, SDKDir: "unsafe-sdk", BinaryPath: "../../../../usr/local/bin/x", BinaryName: "unsafe"}}},
	}}
	uncleanedDirs := _dirs
	uncleanedDirs.Bin = filepath.FromSlash("/home/dev/.jig/bin/.")
	uncleaned, err := jig.New(env.Deps(), uncleanedDirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	if got := uncleaned.PathDirs(nil); !slices.Equal(got, []string{filepath.Clean(uncleanedDirs.Bin)}) {
		t.Errorf("PathDirs(nil, uncleaned Bin) = %v", got)
	}

	got := j.PathDirs(m)
	want := []string{filepath.Clean(_dirs.Bin), filepath.Join(_dirs.Base, "custom", "runtime", "bin"), filepath.Join(_dirs.Base, "z-sdk", "bin")}
	if !slices.Equal(got, want) {
		t.Errorf("PathDirs() = %v, want %v", got, want)
	}
}

func TestStatusRejectsNilManifest(t *testing.T) {
	if _, err := newJig(t, jigtest.NewEnv(), _linux).Status(t.Context(), nil); err == nil {
		t.Fatal("Status(nil) succeeded")
	}
}

func TestPlan(t *testing.T) {
	statuses := []jig.Status{
		{Name: "a", Kind: jig.KindTool, State: jig.StateMissing, Want: "1.0.0"},
		{Name: "b", Kind: jig.KindTool, State: jig.StateOutdated, Have: "0.9.0", Want: "1.0.0"},
		{Name: "c", Kind: jig.KindTool, State: jig.StateOK, Have: "1.0.0", Want: "1.0.0"},
		{Name: "d", Kind: jig.KindTool, State: jig.StateUnsupported, Want: "1.0.0"},
		{Name: "e", Kind: jig.KindTool, State: jig.StateNewer, Have: "1.1.0", Want: "1.0.0"},
		{Name: "f", Kind: "npm", State: jig.StateNewer, Have: "2.1.0", Want: "2.0.0"},
		{Name: "g", Kind: "npm", State: jig.StateMissing, Want: "3.0.0"},
		{Name: "h", Kind: jig.KindTool, State: jig.StateIncomplete, Have: "4.0.0", Want: "4.0.0"},
	}
	j := newJig(t, jigtest.NewEnv(), _linux)

	tests := []struct {
		name string
		opts jig.PlanOptions
		want []string
	}{
		{"default", jig.PlanOptions{}, []string{"install a", "upgrade b 0.9.0->1.0.0", "install g", "reinstall h 4.0.0->4.0.0"}},
		{"force", jig.PlanOptions{Force: true}, []string{
			"install a", "upgrade b 0.9.0->1.0.0", "reinstall c 1.0.0->1.0.0",
			"downgrade e 1.1.0->1.0.0", "downgrade f 2.1.0->2.0.0", "install g", "reinstall h 4.0.0->4.0.0",
		}},
		{"select named", jig.PlanOptions{Select: jig.Named("b", "d")}, []string{"upgrade b 0.9.0->1.0.0"}},
		{"select of kind", jig.PlanOptions{Select: jig.OfKind("npm")}, []string{"install g"}},
		{"select func", jig.PlanOptions{Select: func(s jig.Status) bool { return s.Name > "f" }}, []string{"install g", "reinstall h 4.0.0->4.0.0"}},
		{"select no names", jig.PlanOptions{Select: jig.Named()}, nil},
		{"select no kinds", jig.PlanOptions{Select: jig.OfKind(), Force: true}, nil},
		{"downgrade", jig.PlanOptions{Downgrade: jig.Named("e", "c")}, []string{
			"install a", "upgrade b 0.9.0->1.0.0", "downgrade e 1.1.0->1.0.0", "install g", "reinstall h 4.0.0->4.0.0",
		}},
		{"downgrade with force", jig.PlanOptions{Downgrade: jig.OfKind("npm"), Force: true}, []string{
			"install a", "upgrade b 0.9.0->1.0.0", "reinstall c 1.0.0->1.0.0",
			"downgrade e 1.1.0->1.0.0", "downgrade f 2.1.0->2.0.0", "install g", "reinstall h 4.0.0->4.0.0",
		}},
		{"downgrade outside select", jig.PlanOptions{Select: jig.OfKind("npm"), Downgrade: jig.Named("e")}, []string{"install g"}},
		{"downgrade nothing", jig.PlanOptions{Downgrade: jig.Named()}, []string{"install a", "upgrade b 0.9.0->1.0.0", "install g", "reinstall h 4.0.0->4.0.0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, a := range j.Plan(statuses, tt.opts).Actions {
				s := string(a.Op) + " " + a.Name
				if a.From != "" {
					s += " " + a.From + "->" + a.To
				}
				got = append(got, s)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Plan() = %q, want %q", got, tt.want)
			}
		})
	}
	if !j.Plan(statuses[2:6], jig.PlanOptions{}).Empty() {
		t.Error("plan for up-to-date, newer and unsupported items is not empty")
	}
}

func TestFilters(t *testing.T) {
	tool := jig.Status{Name: "gh", Kind: jig.KindTool}
	extra := jig.Status{Name: "branch", Kind: "gh-extension"}

	tests := []struct {
		name        string
		filter      jig.Filter
		tool, extra bool
	}{
		{"Named()", jig.Named(), false, false},
		{"Named(gh)", jig.Named("gh"), true, false},
		{"Named(gh, branch)", jig.Named("gh", "branch"), true, true},
		{"Named(other)", jig.Named("other"), false, false},
		{"OfKind()", jig.OfKind(), false, false},
		{"OfKind(tool)", jig.OfKind(jig.KindTool), true, false},
		{"OfKind(tool, gh-extension)", jig.OfKind(jig.KindTool, "gh-extension"), true, true},
	}
	for _, tt := range tests {
		if got := tt.filter(tool); got != tt.tool {
			t.Errorf("%s(gh) = %v, want %v", tt.name, got, tt.tool)
		}
		if got := tt.filter(extra); got != tt.extra {
			t.Errorf("%s(branch) = %v, want %v", tt.name, got, tt.extra)
		}
	}

	names := []string{"gh"}
	filter := jig.Named(names...)
	names[0] = "branch"
	if !filter(tool) || filter(extra) {
		t.Error("Named changed with the caller's slice")
	}
}

func TestStateInstalled(t *testing.T) {
	for state, want := range map[jig.State]bool{
		jig.StateOK:          true,
		jig.StateIncomplete:  true,
		jig.StateNewer:       true,
		jig.StateOutdated:    true,
		jig.StateMissing:     false,
		jig.StateUnsupported: false,
	} {
		if got := state.Installed(); got != want {
			t.Errorf("%s.Installed() = %v, want %v", state, got, want)
		}
	}
}

// install runs Status, Plan and Apply for m and returns the results and the
// events emitted.
func install(t *testing.T, j *jig.Jig, m *manifest.Manifest) (jig.Results, []jig.Event) {
	t.Helper()
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	var events []jig.Event
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), func(e jig.Event) { events = append(events, e) })
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	return results, events
}

func TestApplyInstallsFromArchive(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	tool := archiveTool(env, "gh", "2.1.0")

	results, events := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))

	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	assertBinary(t, env, filepath.Join(_dirs.Bin, "gh"), "gh binary 2.1.0")
	assertBinary(t, env, filepath.Join(_dirs.Bin, "ghx"), "ghx binary 2.1.0")
	if files := env.FS.Files(_dirs.Cache); len(files) != 0 {
		t.Errorf("cache not cleaned up: %v", files)
	}
	if files := env.FS.Files(_dirs.Bin); len(files) != 2 {
		t.Errorf("bin contains %v, want only gh and ghx", files)
	}
	calls := env.Extractor.Calls()
	if len(calls) != 1 || calls[0].Format != "tar.gz" || filepath.Base(calls[0].ArchivePath) != "gh_2.1.0.tar.gz" {
		t.Errorf("extractor calls = %+v", calls)
	}
	if len(calls) == 1 {
		wantAsset := tool.Platforms["linux_amd64"].Resolve("2.1.0")
		if calls[0].Info.Name != "gh" || calls[0].Info.Version != "2.1.0" || !reflect.DeepEqual(calls[0].Info.Asset, wantAsset) {
			t.Errorf("extract info = %+v, want name gh, version 2.1.0, asset %+v", calls[0].Info, wantAsset)
		}
	}
	if got := eventTypes(events); !slices.Equal(got, []string{"started gh", "succeeded gh"}) {
		t.Errorf("events = %v", got)
	}
}

func TestApplyPlainExtractorFallbackHasZeroInfo(t *testing.T) {
	env := jigtest.NewEnv()
	deps := env.Deps()
	deps.Extractor = struct{ jig.Extractor }{env.Extractor}
	j, err := jig.New(deps, _dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	tool := archiveTool(env, "gh", "2.1.0")

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	calls := env.Extractor.Calls()
	if len(calls) != 1 {
		t.Fatalf("extractor calls = %+v, want 1", calls)
	}
	if !reflect.DeepEqual(calls[0].Info, jig.ExtractInfo{}) {
		t.Errorf("plain Extract call info = %+v, want zero", calls[0].Info)
	}
}

func TestApplyAssetExtractorMutationDoesNotChangeExtraInstalls(t *testing.T) {
	env := jigtest.NewEnv()
	tool := archiveTool(env, "gh", "2.1.0")
	deps := env.Deps()
	deps.Extractor = &mutatingAssetExtractor{Extractor: env.Extractor}
	j, err := jig.New(deps, _dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	assertBinary(t, env, filepath.Join(_dirs.Bin, "ghx"), "ghx binary 2.1.0")
	if env.FS.Exists(filepath.Join(_dirs.Bin, "mutated")) {
		t.Error("mutated extra binary was installed")
	}
}

func TestApplyUnpinnedToolHasEmptyExtractVersion(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	body := []byte("unpinned archive")
	url := "https://example.com/unpinned/tool.tar.gz"
	env.Fetcher.Serve(url, body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"tool/bin/tool": {Data: []byte("tool binary"), Mode: 0o755},
	})
	tool := manifest.Tool{
		Platforms: map[string]manifest.Asset{"linux_amd64": {
			URL: url, ArchiveFormat: manifest.FormatTarGz, BinaryName: "tool", BinaryPath: "tool/bin/tool", SHA256: digest(body),
		}},
	}

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"tool": tool}))
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	calls := env.Extractor.Calls()
	if len(calls) != 1 {
		t.Fatalf("extractor calls = %+v, want 1", calls)
	}
	if calls[0].Info.Name != "tool" || calls[0].Info.Version != "" {
		t.Errorf("extract info = %+v, want tool with empty version", calls[0].Info)
	}
}

func TestApplyAssetExtractorErrorIsNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "url deadline", err: &url.Error{Op: "extract", URL: "archive", Err: context.DeadlineExceeded}},
		{name: "network deadline", err: &net.OpError{Op: "extract", Net: "archive", Err: context.DeadlineExceeded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			tool := archiveTool(env, "gh", "2.1.0")
			extractor := &failingAssetExtractor{Extractor: env.Extractor, err: tc.err}
			deps := env.Deps()
			deps.Extractor = extractor
			var callbackCalls atomic.Int32
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{
				Attempts: 3,
				ShouldRetry: func(jig.Action, error) bool {
					callbackCalls.Add(1)
					return true
				},
			}))
			if err != nil {
				t.Fatal(err)
			}

			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))
			if err := results.Err(); err == nil || !errors.Is(err, tc.err) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Apply() error = %v, want wrapped deadline extraction failure", err)
			}
			if calls := extractor.calls.Load(); calls != 1 {
				t.Errorf("AssetExtractor calls = %d, want 1", calls)
			}
			if calls := callbackCalls.Load(); calls != 0 {
				t.Errorf("always-retry callback calls = %d, want 0 for extraction errors", calls)
			}
		})
	}
}

func TestApplyAssetExtractorScopesAbsoluteSymlinks(t *testing.T) {
	skipDir := t.TempDir()
	if err := os.Symlink("target", filepath.Join(skipDir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	binary := []byte("vm tool")
	for _, entry := range []struct {
		header tar.Header
		data   []byte
	}{
		{header: tar.Header{Name: "rootfs/bin/tool", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}, data: binary},
		{header: tar.Header{Name: "rootfs/bin/sh", Typeflag: tar.TypeSymlink, Linkname: "/bin/busybox", Mode: 0o777}},
	} {
		if err := tw.WriteHeader(&entry.header); err != nil {
			t.Fatal(err)
		}
		if len(entry.data) != 0 {
			if _, err := tw.Write(entry.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	body := buf.Bytes()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	asset := manifest.Asset{
		URL: server.URL + "/tool.tar.gz", ArchiveFormat: manifest.FormatTarGz,
		BinaryName: "tool", BinaryPath: "rootfs/bin/tool", SHA256: digest(body),
	}
	root := t.TempDir()
	dirs := jig.Dirs{Base: filepath.Join(root, "base"), Bin: filepath.Join(root, "bin"), Cache: filepath.Join(root, "cache"), Home: root}
	deps := host.Deps()
	deps.Extractor = vmAssetExtractor{Extractor: archive.Extractor{}}
	j, err := jig.New(deps, dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		wantErr bool
	}{
		{name: "vm"},
		{name: "other", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: tc.name, Kind: jig.KindTool, To: "1.0.0", Asset: asset}}}
			results, applyErr := j.Apply(t.Context(), plan, nil)
			if applyErr != nil {
				t.Fatalf("Apply() error = %v", applyErr)
			}
			err = results.Err()
			if tc.wantErr {
				if !errors.Is(err, archive.ErrUnsafePath) {
					t.Fatalf("Apply() error = %v, want ErrUnsafePath", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Apply() failed: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dirs.Bin, "tool"))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "vm tool" {
				t.Errorf("installed binary = %q, want vm tool", data)
			}
		})
	}
}

func TestApplyInstallsARawBinary(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	body := []byte("raw kubectl")
	env.Fetcher.Serve("https://example.com/kubectl/1.0.0/kubectl", body)
	tool := manifest.Tool{
		Version: "1.0.0",
		Platforms: map[string]manifest.Asset{"linux_amd64": {
			URL: "https://example.com/kubectl/{version}/kubectl", ArchiveFormat: manifest.FormatBinary,
			BinaryName: "kubectl", SHA256: digest(body),
		}},
		VerifyCommand: []string{"kubectl", "version"},
	}

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"kubectl": tool}))

	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	assertBinary(t, env, filepath.Join(_dirs.Bin, "kubectl"), "raw kubectl")
	if calls := env.Extractor.Calls(); len(calls) != 0 {
		t.Errorf("extractor used for a raw binary: %+v", calls)
	}
}

func TestApplyRemovesQuarantineOnlyOnMacOS(t *testing.T) {
	for _, platform := range []manifest.Platform{_darwin, _linux, {OS: "windows", Arch: "amd64"}} {
		t.Run(platform.Key(), func(t *testing.T) {
			env := jigtest.NewEnv()
			j := newJig(t, env, platform)
			tool := archiveTool(env, "gh", "2.1.0")
			tool.Platforms[platform.Key()] = tool.Platforms["linux_amd64"]

			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))
			if err := results.Err(); err != nil {
				t.Fatal(err)
			}

			var xattr [][]string
			for _, call := range env.Runner.Calls() {
				if call[0] == "xattr" {
					xattr = append(xattr, call)
				}
			}
			if platform.OS != "darwin" {
				if len(xattr) != 0 {
					t.Errorf("xattr ran on %s: %v", platform.OS, xattr)
				}
				return
			}
			want := []string{"xattr", "-d", "com.apple.quarantine", filepath.Join(_dirs.Bin, "gh")}
			if len(xattr) != 2 || !slices.Equal(xattr[0], want) {
				t.Errorf("xattr calls = %v, want %v and one for ghx", xattr, want)
			}
		})
	}
}

func sdkTool(env *jigtest.Env, ver string) manifest.Tool {
	body := []byte("sdk archive " + ver)
	env.Fetcher.Serve("https://example.com/sdk-"+ver+".zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"my-sdk/bin/sdk":     {Data: []byte("sdk " + ver), Mode: 0o755},
		"my-sdk/lib/core.py": {Data: []byte("core " + ver)},
	})
	asset := manifest.Asset{
		URL: "https://example.com/sdk-{version}.zip", ArchiveFormat: manifest.FormatSDK,
		BinaryName: "sdk", SDKDir: "my-sdk", SHA256: digest(body),
	}
	return manifest.Tool{
		Version:       ver,
		Platforms:     map[string]manifest.Asset{"linux_amd64": asset},
		VerifyCommand: []string{"sdk", "--version"},
		VerifyPattern: "sdk version {version}",
	}
}

func TestApplyInstallsRelocatableSDKWithBinSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	body := []byte("relocatable sdk archive")
	url := "https://example.com/vmtool-{version}.zip"
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/runtime/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
		"vmtool-sdk/lib/core":           {Data: []byte("core 2.0.0")},
	})
	tool := manifest.Tool{
		Version: "2.0.0",
		Platforms: map[string]manifest.Asset{
			"linux_amd64": {
				URL:           url,
				ArchiveFormat: manifest.FormatSDK,
				BinaryName:    "vmtool",
				SDKDir:        "vmtool-sdk",
				InstallDir:    "vmtool",
				BinaryPath:    "runtime/bin/vmtool",
				SymlinkBin:    true,
				SHA256:        digest(body),
			},
		},
		VerifyCommand: []string{"vmtool", "--version"},
		VerifyPattern: "vmtool {version}",
	}
	asset, _ := tool.Asset(_linux.Key())

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	if got := j.SDKPath(asset); got != filepath.Join(_dirs.Base, "vmtool") {
		t.Errorf("SDKPath = %q", got)
	}
	wantTarget := filepath.Join(j.SDKPath(asset), filepath.FromSlash(asset.BinaryPath))
	if target, ok := env.FS.Link(filepath.Join(_dirs.Bin, "vmtool")); !ok {
		t.Fatal("bin symlink was not created")
	} else if target != wantTarget {
		t.Errorf("symlink target = %q, want %q", target, wantTarget)
	}
	if data, err := env.FS.ReadFile(filepath.Join(_dirs.Bin, "vmtool")); err != nil || string(data) != "vmtool 2.0.0" {
		t.Fatalf("ReadFile(bin symlink) = %q, %v", data, err)
	}

	env.Runner.Stub(jig.CommandResult{Stdout: "vmtool 2.0.0"}, j.BinaryPath(asset), "--version")
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].State != jig.StateOK {
		t.Errorf("status = %s, want ok", statuses[0].State)
	}

	if err := env.FS.Remove(filepath.Join(_dirs.Bin, "vmtool")); err != nil {
		t.Fatal(err)
	}
	statuses, err = j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].State != jig.StateMissing {
		t.Errorf("status with missing symlink = %s, want missing", statuses[0].State)
	}
}

func TestApplyUpgradesRelocatableSDKReplacingDirectoryAndSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	bodyV1 := []byte("vmtool sdk v1")
	bodyV2 := []byte("vmtool sdk v2")
	env.Fetcher.Serve("https://example.com/vmtool-1.0.0.zip", bodyV1)
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", bodyV2)
	env.Extractor.Register(bodyV1, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 1.0.0"), Mode: 0o755},
	})
	env.Extractor.Register(bodyV2, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
		"vmtool-sdk/lib/core":   {Data: []byte("core 2.0.0")},
	})

	asset1 := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true, SHA256: digest(bodyV1)}
	asset2 := asset1
	asset2.SHA256 = digest(bodyV2)
	tool1 := manifest.Tool{Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset1}, VerifyCommand: []string{"vmtool", "--version"}, VerifyPattern: "vmtool {version}"}
	tool2 := tool1
	tool2.Version = "2.0.0"
	tool2.Platforms = map[string]manifest.Asset{"linux_amd64": asset2}

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"vmtool": tool1}))
	if err := results.Err(); err != nil {
		t.Fatal(err)
	}
	oldLink, _ := env.FS.Link(filepath.Join(_dirs.Bin, "vmtool"))

	results, _ = install(t, j, manifestOf(map[string]manifest.Tool{"vmtool": tool2}))
	if err := results.Err(); err != nil {
		t.Fatal(err)
	}
	newLink, ok := env.FS.Link(filepath.Join(_dirs.Bin, "vmtool"))
	if !ok {
		t.Fatal("new bin symlink missing")
	}
	wantLink := filepath.Join(_dirs.Base, "vmtool", "bin", "vmtool")
	if oldLink != wantLink || newLink != wantLink {
		t.Errorf("symlink targets = old %q, new %q, want %q", oldLink, newLink, wantLink)
	}
	if data, err := env.FS.ReadFile(filepath.Join(_dirs.Bin, "vmtool")); err != nil || string(data) != "vmtool 2.0.0" {
		t.Fatalf("ReadFile(upgraded symlink) = %q, %v", data, err)
	}
	dest := filepath.Join(_dirs.Base, "vmtool")
	if env.FS.Exists(dest+".jig-new") || env.FS.Exists(dest+".jig-old") {
		t.Fatal("SDK staging leftovers remain after upgrade")
	}
}

func TestApplyInstallsAndReplacesAnSDK(t *testing.T) {
	env := jigtest.NewEnv()
	var hooked []jig.InstallInfo
	j := newJig(t, env, _linux, jig.WithPostInstall("sdk", func(_ context.Context, in jig.InstallInfo) error {
		hooked = append(hooked, in)
		return nil
	}))
	sdkDir := filepath.Join(_dirs.Base, "my-sdk")
	env.FS.Seed(filepath.Join(sdkDir, "stale.txt"), []byte("from the old version"), 0)

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"sdk": sdkTool(env, "2.0.0")}))

	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	want := []string{filepath.Join(sdkDir, "bin", "sdk"), filepath.Join(sdkDir, "lib", "core.py")}
	if got := env.FS.Files(sdkDir); !slices.Equal(got, want) {
		t.Errorf("SDK files = %v, want %v", got, want)
	}
	if env.FS.Exists(sdkDir+".jig-new") || env.FS.Exists(sdkDir+".jig-old") {
		t.Error("SDK staging leftovers remain after install")
	}
	if calls := env.Extractor.Calls(); len(calls) != 1 || calls[0].Format != "zip" {
		t.Errorf("extractor calls = %+v, want one zip extraction", calls)
	}
	if len(hooked) != 1 {
		t.Fatalf("post-install hook calls = %d, want 1: %+v", len(hooked), hooked)
	}
	if hooked[0].Path != sdkDir || hooked[0].Version != "2.0.0" {
		t.Errorf("post-install hook got %+v", hooked)
	}
	wantSDK := filepath.Join(sdkDir, "bin", "sdk")
	if got := hooked[0].Env.Command("sdk"); got != wantSDK {
		t.Errorf("tool post-install Env.Command(sdk) = %q, want %q", got, wantSDK)
	}
}

func TestApplyInstallsSDKArchiveFormatsByURL(t *testing.T) {
	tests := []struct {
		name string
		ext  string
		want manifest.Format
	}{
		{"sdk_zip", ".zip", manifest.FormatZip},
		{"sdk_targz", ".tar.gz", manifest.FormatTarGz},
		{"sdk_tgz", ".tgz", manifest.FormatTarGz},
		{"sdk_tarxz", ".tar.xz", manifest.FormatTarXz},
		{"sdk_txz", ".txz", manifest.FormatTarXz},
		{"sdk_tarbz2", ".tar.bz2", manifest.FormatTarBz2},
		{"sdk_tbz2", ".tbz2", manifest.FormatTarBz2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			j := newJig(t, env, _linux)
			tool := sdkTool(env, "2.0.0")
			asset := tool.Platforms["linux_amd64"]
			body := []byte("sdk archive " + tt.ext)
			env.Fetcher.Serve("https://example.com/sdk-2.0.0"+tt.ext+"?raw=1", body)
			env.Extractor.Register(body, map[string]jigtest.File{
				"my-sdk/bin/sdk": {Data: []byte("sdk 2.0.0"), Mode: 0o755},
			})
			asset.URL = "https://example.com/sdk-{version}" + tt.ext + "?raw=1"
			asset.SHA256 = digest(body)
			tool.Platforms["linux_amd64"] = asset

			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{tt.name: tool}))
			if err := results.Err(); err != nil {
				t.Fatalf("Apply() failed: %v", err)
			}
			if calls := env.Extractor.Calls(); len(calls) != 1 || calls[0].Format != tt.want {
				t.Errorf("extractor calls = %+v, want format %q", calls, tt.want)
			} else {
				if calls[0].Info.Name != tt.name || calls[0].Info.Version != "2.0.0" {
					t.Errorf("extract info = %+v, want %s 2.0.0", calls[0].Info, tt.name)
				}
				if calls[0].Info.Asset.ArchiveFormat != manifest.FormatSDK {
					t.Errorf("extract asset archive format = %q, want sdk", calls[0].Info.Asset.ArchiveFormat)
				}
			}
		})
	}
}

func TestApplyKeepsThePreviousSDKWhenTheArchiveIsWrong(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	tool := sdkTool(env, "2.0.0")
	asset := tool.Platforms["linux_amd64"]
	asset.SDKDir = "other-dir"
	tool.Platforms["linux_amd64"] = asset
	previous := filepath.Join(_dirs.Base, "other-dir", "bin", "sdk")
	env.FS.Seed(previous, []byte("previous"), 0o755)

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"sdk": tool}))

	if err := results.Err(); err == nil || !strings.Contains(err.Error(), "other-dir") {
		t.Fatalf("Apply() error = %v, want missing directory", err)
	}
	assertBinary(t, env, previous, "previous")
}

// recordingVerifier is a verifying fetcher that records whether jig used
// streaming verification.
type recordingVerifier struct {
	jigtest.VerifyingFetcher
	verified int
}

func (r *recordingVerifier) DownloadVerified(ctx context.Context, url, dest, sha string) error {
	r.verified++
	return r.VerifyingFetcher.DownloadVerified(ctx, url, dest, sha)
}

func TestApplyRejectsChecksumMismatchAndKeepsTheOldBinary(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			env := jigtest.NewEnv()
			deps := env.Deps()
			verifier := &recordingVerifier{Fetcher: env.Fetcher}
			if streaming {
				deps.Fetcher = verifier
			}
			j, err := jig.New(deps, _dirs, _linux)
			if err != nil {
				t.Fatal(err)
			}
			tool := archiveTool(env, "gh", "2.1.0")
			env.Fetcher.Serve("https://example.com/gh/v2.1.0/gh_2.1.0.tar.gz", []byte("tampered"))
			old := filepath.Join(_dirs.Bin, "gh")
			env.FS.Seed(old, []byte("old gh"), 0o755)

			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))

			if err := results.Err(); !errors.Is(err, jig.ErrChecksumMismatch) {
				t.Fatalf("Apply() error = %v, want ErrChecksumMismatch", err)
			}
			if streaming && verifier.verified != 1 {
				t.Errorf("DownloadVerified called %d times, want 1", verifier.verified)
			}
			assertBinary(t, env, old, "old gh")
			if calls := env.Extractor.Calls(); len(calls) != 0 {
				t.Errorf("unverified download was extracted: %+v", calls)
			}
			if files := env.FS.Files(_dirs.Cache); len(files) != 0 {
				t.Errorf("cache not cleaned up: %v", files)
			}
		})
	}
}

func TestDownloadErrorsDoNotDoublePrefix(t *testing.T) {
	for _, tt := range []struct {
		name        string
		makeFetcher func(*jigtest.Env) (jig.Fetcher, string)
		want        string
		notWant     string
	}{
		{
			name: "fetch client",
			makeFetcher: func(*jigtest.Env) (jig.Fetcher, string) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "unavailable", http.StatusBadGateway)
				}))
				t.Cleanup(server.Close)
				return &fetch.Client{HTTP: server.Client()}, server.URL + "/asset"
			},
			want:    "download http",
			notWant: "download: download ",
		},
		{
			name: "generic fetcher",
			makeFetcher: func(env *jigtest.Env) (jig.Fetcher, string) {
				env.Fetcher.Fail("https://example.com/generic", errors.New("generic failure"))
				return env.Fetcher, "https://example.com/generic"
			},
			want: "download: generic failure",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			deps := env.Deps()
			fetcher, url := tt.makeFetcher(env)
			deps.Fetcher = fetcher
			j, err := jig.New(deps, _dirs, _linux)
			if err != nil {
				t.Fatal(err)
			}
			asset := manifest.Asset{URL: url, SHA256: digest([]byte("body")), BinaryName: "tool"}
			tool := manifest.Tool{Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}}
			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"tool": tool}))
			err = results.Err()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Apply() error = %v, want substring %q", err, tt.want)
			}
			if tt.notWant != "" && strings.Contains(err.Error(), tt.notWant) {
				t.Fatalf("Apply() error = %v, contains doubled prefix", err)
			}
		})
	}
}

func TestApplyRejectsAnInvalidChecksumWithoutDownloading(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	tool := archiveTool(env, "gh", "2.1.0")
	asset := tool.Platforms["linux_amd64"]
	asset.SHA256 = ""
	tool.Platforms["linux_amd64"] = asset

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))

	if err := results.Err(); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("Apply() error = %v, want sha256 error", err)
	}
	if calls := env.Fetcher.Calls(); len(calls) != 0 {
		t.Errorf("downloaded %v despite an invalid checksum", calls)
	}
}

func TestApplyContinuesAfterAFailure(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	m := manifestOf(map[string]manifest.Tool{
		"bad":  archiveTool(env, "bad", "1.0.0"),
		"good": archiveTool(env, "good", "1.0.0"),
	})
	env.Fetcher.Fail("https://example.com/bad/v1.0.0/bad_1.0.0.tar.gz", errors.New("connection reset"))

	results, events := install(t, j, m)

	err := results.Err()
	if err == nil || !strings.Contains(err.Error(), "install bad") || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("Results.Err() = %v", err)
	}
	if results[1].Action.Name != "good" || results[1].Err != nil {
		t.Errorf("good result = %+v", results[1])
	}
	assertBinary(t, env, filepath.Join(_dirs.Bin, "good"), "good binary 1.0.0")
	if !slices.Contains(eventTypes(events), "failed bad") {
		t.Errorf("events = %v, want a failed event for bad", eventTypes(events))
	}
}

func TestApplyCleansUpHomePaths(t *testing.T) {
	for _, home := range []string{_home, ""} {
		t.Run("home="+home, func(t *testing.T) {
			env := jigtest.NewEnv()
			dirs := _dirs
			dirs.Home = home
			j, err := jig.New(env.Deps(), dirs, _linux)
			if err != nil {
				t.Fatal(err)
			}
			tool := archiveTool(env, "gh", "2.1.0")
			tool.CleanupPaths = []string{".gh/pkg", "../escape"}
			stale := filepath.Join(_home, ".gh", "pkg", "old")
			outside := filepath.Join(filepath.Dir(_home), "escape")
			env.FS.Seed(stale, []byte("stale"), 0)
			env.FS.Seed(outside, []byte("not ours"), 0)

			results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"gh": tool}))
			if err := results.Err(); err != nil {
				t.Fatal(err)
			}

			if removed := !env.FS.Exists(stale); removed != (home != "") {
				t.Errorf("stale path removed = %v, want %v", removed, home != "")
			}
			if !env.FS.Exists(outside) {
				t.Error("a path outside the home directory was removed")
			}
		})
	}
}

func TestApplyFailsWhenThePostInstallHookFails(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux,
		jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool { return true }}),
		jig.WithPostInstall("gh", func(context.Context, jig.InstallInfo) error {
			return errors.New("hook broke")
		}),
	)

	results, events := install(t, j, manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.1.0")}))

	if err := results.Err(); err == nil || !errors.Is(err, jig.ErrHook) || !strings.Contains(err.Error(), "hook broke") {
		t.Fatalf("Apply() error = %v, want ErrHook and hook error", err)
	}
	for _, event := range events {
		if event.Type == jig.EventRetrying {
			t.Fatalf("hook failure was retried: %+v", events)
		}
	}
}

func TestApplyToolRemoveNeverRetriesAndPostHookDoesNotRun(t *testing.T) {
	env := jigtest.NewEnv()
	tool := archiveTool(env, "gh", "2.1.0")
	env.FS.Seed(filepath.Join(_dirs.Bin, "gh"), []byte("gh binary"), 0o755)
	removeErr := errors.New("remove failed")
	deps := env.Deps()
	deps.FS = failingRemoveFS{FS: env.FS, err: removeErr}
	var callbackCalls atomic.Int32
	var hookCalls atomic.Int32
	j, err := jig.New(deps, _dirs, _linux,
		jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool {
			callbackCalls.Add(1)
			return true
		}}),
		jig.WithPostInstall("gh", func(context.Context, jig.InstallInfo) error {
			hookCalls.Add(1)
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	asset := tool.Platforms["linux_amd64"]
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpRemove, Name: "gh", Kind: jig.KindTool, Asset: asset}}}
	var events []jig.Event
	results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	if results.Err() == nil || !strings.Contains(results.Err().Error(), "remove failed") {
		t.Fatalf("Apply() results error = %v, want remove failed", results.Err())
	}
	if callbackCalls.Load() != 0 {
		t.Errorf("ShouldRetry calls = %d, want 0", callbackCalls.Load())
	}
	if hookCalls.Load() != 0 {
		t.Errorf("post-install hook calls = %d, want 0", hookCalls.Load())
	}
	var retries, failures int
	for _, event := range events {
		if event.Type == jig.EventRetrying {
			retries++
		}
		if event.Type == jig.EventFailed {
			failures++
		}
	}
	if retries != 0 || failures != 1 {
		t.Errorf("events retries/failures = %d/%d, want 0/1; %+v", retries, failures, events)
	}
}

func TestApplyRunsManyToolsInParallel(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux, jig.WithParallelism(4))
	tools := map[string]manifest.Tool{}
	for i := range 20 {
		name := fmt.Sprintf("tool%02d", i)
		tools[name] = archiveTool(env, name, "1.0.0")
	}

	results, events := install(t, j, manifestOf(tools))

	if err := results.Err(); err != nil {
		t.Fatal(err)
	}
	if len(results) != 20 || len(events) != 40 {
		t.Errorf("got %d results and %d events, want 20 and 40", len(results), len(events))
	}
	for i, r := range results {
		if want := fmt.Sprintf("tool%02d", i); r.Action.Name != want {
			t.Errorf("results[%d] = %s, want %s (plan order)", i, r.Action.Name, want)
		}
	}
}

func TestApplyCallsOnEventSerially(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux, jig.WithParallelism(8))
	tools := map[string]manifest.Tool{}
	for i := range 8 {
		name := fmt.Sprintf("tool%d", i)
		tools[name] = archiveTool(env, name, "1.0.0")
	}
	statuses, err := j.Status(t.Context(), manifestOf(tools))
	if err != nil {
		t.Fatal(err)
	}

	var inside, overlaps int
	var mu sync.Mutex
	_, err = j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), func(jig.Event) {
		inside++ // unsynchronised on purpose: the race detector flags concurrent calls
		if inside > 1 {
			mu.Lock()
			overlaps++
			mu.Unlock()
		}
		inside--
	})
	if err != nil {
		t.Fatal(err)
	}
	if overlaps != 0 {
		t.Errorf("onEvent overlapped %d times", overlaps)
	}
}

func TestApplyStopsWhenTheContextIsCancelled(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.1.0")}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	results, err := j.Apply(ctx, j.Plan(statuses, jig.PlanOptions{}), nil)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Apply() error = %v, want context.Canceled", err)
	}
	if results.Err() == nil {
		t.Error("cancelled action reported success")
	}
	if env.FS.Exists(filepath.Join(_dirs.Bin, "gh")) {
		t.Error("tool installed after cancellation")
	}
}

func TestStatusAfterApplyIsOK(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	m := manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.1.0")})
	results, _ := install(t, j, m)
	if err := results.Err(); err != nil {
		t.Fatal(err)
	}
	env.Runner.Stub(jig.CommandResult{Stdout: "gh version 2.1.0"}, filepath.Join(_dirs.Bin, "gh"), "--version")

	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].State != jig.StateOK {
		t.Errorf("state after install = %q, want ok", statuses[0].State)
	}
	if !j.Plan(statuses, jig.PlanOptions{}).Empty() {
		t.Error("plan after install is not empty")
	}
}

func TestApplyDowngradesANewerTool(t *testing.T) {
	env := jigtest.NewEnv()
	var hooked []jig.InstallInfo
	j := newJig(t, env, _linux, jig.WithPostInstall("gh", func(_ context.Context, in jig.InstallInfo) error {
		hooked = append(hooked, in)
		return nil
	}))
	m := manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.0.0"), "jq": archiveTool(env, "jq", "1.0.0")})
	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.1.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "jq"), "jq", "1.5.0")
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if got := stateOf(statuses); got["gh"] != "newer 2.1.0" || got["jq"] != "newer 1.5.0" {
		t.Fatalf("states = %v, want gh and jq newer", got)
	}
	if !j.Plan(statuses, jig.PlanOptions{}).Empty() {
		t.Fatal("default plan touches newer tools")
	}

	plan := j.Plan(statuses, jig.PlanOptions{Downgrade: jig.Named("gh")})
	if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpDowngrade || plan.Actions[0].Name != "gh" ||
		plan.Actions[0].From != "2.1.0" || plan.Actions[0].To != "2.0.0" {
		t.Fatalf("plan = %+v, want one downgrade of gh from 2.1.0 to 2.0.0", plan.Actions)
	}
	var events []jig.Event
	results, err := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if err := results.Err(); err != nil {
		t.Fatalf("downgrade failed: %v", err)
	}

	assertBinary(t, env, filepath.Join(_dirs.Bin, "gh"), "gh binary 2.0.0")
	if data, _, _ := env.FS.File(filepath.Join(_dirs.Bin, "jq")); string(data) != "installed" {
		t.Errorf("jq was changed: %q", data)
	}
	if got := eventTypes(events); !slices.Equal(got, []string{"started gh", "succeeded gh"}) {
		t.Errorf("events = %v", got)
	}
	for _, e := range events {
		if e.Action.Op != jig.OpDowngrade {
			t.Errorf("event %s op = %s, want downgrade", e.Type, e.Action.Op)
		}
	}
	if len(hooked) != 1 || hooked[0].Version != "2.0.0" {
		t.Errorf("post-install hook got %+v, want gh at 2.0.0", hooked)
	}
}

func assertBinary(t *testing.T, env *jigtest.Env, path, content string) {
	t.Helper()
	data, mode, ok := env.FS.File(path)
	if !ok {
		t.Fatalf("%s not installed", path)
	}
	if string(data) != content {
		t.Errorf("%s = %q, want %q", path, data, content)
	}
	if mode != fs.FileMode(0o755) {
		t.Errorf("%s mode = %v, want 0755", path, mode)
	}
}

type transientNetError struct{ timeout bool }

func (e transientNetError) Error() string   { return "transient network error" }
func (e transientNetError) Timeout() bool   { return e.timeout }
func (e transientNetError) Temporary() bool { return true }

var _ net.Error = transientNetError{}

type sequenceFetcher struct {
	mu       sync.Mutex
	fs       jig.FS
	body     []byte
	failures []error
	calls    int
	cancel   context.CancelFunc
}

func (f *sequenceFetcher) Download(ctx context.Context, _ string, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	call := f.calls
	f.calls++
	var err error
	if call < len(f.failures) {
		err = f.failures[call]
	}
	f.mu.Unlock()
	if f.cancel != nil {
		f.cancel()
	}
	if err != nil {
		return err
	}
	return f.fs.WriteFile(dest, f.body, 0o644)
}

func (f *sequenceFetcher) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func retryToolPlan(name, url string, bodies ...[]byte) jig.Plan {
	body := []byte("retry body")
	if len(bodies) > 0 {
		body = bodies[0]
	}
	asset := manifest.Asset{URL: url, SHA256: digest(body), ArchiveFormat: manifest.FormatBinary, BinaryName: name}
	return jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: name, Kind: jig.KindTool, Asset: asset}}}
}

func eventTypes(events []jig.Event) []string {
	types := make([]string, len(events))
	for i, e := range events {
		types[i] = string(e.Type) + " " + e.Action.Name
	}
	return types
}

type renameFailFS struct {
	*jigtest.FS
	fail  func(oldpath, newpath string) bool
	err   error
	calls [][2]string
}

func (f *renameFailFS) Rename(oldpath, newpath string) error {
	f.calls = append(f.calls, [2]string{oldpath, newpath})
	if f.fail(oldpath, newpath) {
		return f.err
	}
	return f.FS.Rename(oldpath, newpath)
}

type symlinkFailFS struct {
	*jigtest.FS
	err error
}

func (f *symlinkFailFS) Symlink(_, _ string) error {
	return f.err
}

type noSymlinkerFS struct {
	jig.FS
}

func TestSDKRollbackStagesBeforeTouchingPreviousDest(t *testing.T) {
	tests := []struct {
		name string
		make func(*jigtest.Env) jig.Deps
		fail func(string, string) bool
		want string
	}{
		{
			name: "staging rename failure",
			make: func(env *jigtest.Env) jig.Deps {
				deps := env.Deps()
				return deps
			},
			fail: func(_, newpath string) bool { return strings.HasSuffix(newpath, ".jig-new") },
			want: "stage",
		},
		{
			name: "swap rename failure",
			make: func(env *jigtest.Env) jig.Deps {
				deps := env.Deps()
				return deps
			},
			fail: func(oldpath, newpath string) bool {
				return strings.HasSuffix(oldpath, ".jig-new") && strings.HasSuffix(newpath, string(filepath.Separator)+"vmtool")
			},
			want: "move",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("relocatable rollback")
			env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
			env.Extractor.Register(body, map[string]jigtest.File{
				"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
			})
			asset := manifest.Asset{
				URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK,
				BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool",
				BinaryPath: "bin/vmtool", SymlinkBin: true, SHA256: digest(body),
			}
			tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}, VerifyPattern: "vmtool {version}"}
			m := manifestOf(map[string]manifest.Tool{"vmtool": tool})

			dest := filepath.Join(_dirs.Base, "vmtool")
			oldTarget := filepath.Join(dest, "bin", "vmtool")
			env.FS.Seed(oldTarget, []byte("previous"), 0o755)
			if err := env.FS.MkdirAll(_dirs.Bin, 0o755); err != nil {
				t.Fatal(err)
			}
			binLink := filepath.Join(_dirs.Bin, "vmtool")
			if err := env.FS.Symlink(oldTarget, binLink); err != nil {
				t.Fatal(err)
			}

			deps := tt.make(env)
			failing := &renameFailFS{FS: env.FS, fail: tt.fail, err: errors.New("simulated rename failure")}
			deps.FS = failing
			j, err := jig.New(deps, _dirs, _linux)
			if err != nil {
				t.Fatal(err)
			}

			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
			if err == nil && results.Err() == nil {
				t.Fatal("Apply() succeeded, want rollback failure")
			}
			if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, tt.want) {
				t.Errorf("Apply() errors = %v, want %q", errText, tt.want)
			}
			assertBinary(t, env, oldTarget, "previous")
			if tt.want == "stage" {
				for _, call := range failing.calls {
					if call[1] == dest {
						t.Errorf("staging rename touched existing destination: %v", failing.calls)
					}
				}
			}
			if env.FS.Exists(dest+".jig-new") || env.FS.Exists(dest+".jig-old") {
				t.Errorf("SDK staging leftovers remain after %s", tt.name)
			}
			if target, ok := env.FS.Link(binLink); !ok || target != oldTarget {
				t.Errorf("bin link after failure = %q, %v; want %q", target, ok, oldTarget)
			}
		})
	}
}

func TestApplyRetriesTransientToolDownloads(t *testing.T) {
	for _, statusCode := range []int{408, 429, 503} {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("retry body")
			url := "https://example.com/retry.bin"
			asset := manifest.Asset{URL: url, SHA256: digest(body), ArchiveFormat: manifest.FormatBinary, BinaryName: "retry"}
			fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{
				&fetch.StatusError{URL: url, StatusCode: statusCode, Status: fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode))},
			}}
			deps := env.Deps()
			deps.Fetcher = fetcher
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3}))
			if err != nil {
				t.Fatal(err)
			}
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "retry", Kind: jig.KindTool, Asset: asset}}}
			var events []jig.Event
			results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
			if applyErr != nil || results.Err() != nil {
				t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
			}
			if got := fetcher.Calls(); got != 2 {
				t.Errorf("download calls = %d, want 2", got)
			}
			if len(events) != 3 || events[0].Type != jig.EventStarted || events[1].Type != jig.EventRetrying || events[2].Type != jig.EventSucceeded {
				t.Fatalf("events = %+v, want started/retrying/succeeded", events)
			}
			if events[1].Attempt != 2 || events[1].MaxAttempts != 3 {
				t.Errorf("retry event = %+v, want attempt 2 of 3", events[1])
			}
		})
	}

	for _, transient := range []error{transientNetError{timeout: false}, transientNetError{timeout: true}, io.EOF, io.ErrUnexpectedEOF} {
		t.Run(fmt.Sprintf("network_%T", transient), func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("retry network body")
			url := "https://example.com/retry-network.bin"
			asset := manifest.Asset{URL: url, SHA256: digest(body), ArchiveFormat: manifest.FormatBinary, BinaryName: "retry"}
			fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{transient}}
			deps := env.Deps()
			deps.Fetcher = fetcher
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3}))
			if err != nil {
				t.Fatal(err)
			}
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "retry", Kind: jig.KindTool, Asset: asset}}}
			var events []jig.Event
			results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
			if applyErr != nil || results.Err() != nil {
				t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
			}
			if fetcher.Calls() != 2 || len(events) != 3 || events[1].Type != jig.EventRetrying {
				t.Errorf("calls/events = %d/%+v, want 2 and started/retrying/succeeded", fetcher.Calls(), events)
			}
		})
	}
}

func TestApplyFailsFastOnPermanentToolErrors(t *testing.T) {
	statusTests := []int{400, 401, 403, 404}
	for _, statusCode := range statusTests {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("permanent body")
			url := "https://example.com/permanent.bin"
			asset := manifest.Asset{URL: url, SHA256: digest(body), ArchiveFormat: manifest.FormatBinary, BinaryName: "permanent"}
			fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{
				&fetch.StatusError{URL: url, StatusCode: statusCode, Status: http.StatusText(statusCode)},
			}}
			deps := env.Deps()
			deps.Fetcher = fetcher
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3}))
			if err != nil {
				t.Fatal(err)
			}
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "permanent", Kind: jig.KindTool, Asset: asset}}}
			var events []jig.Event
			results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
			_ = applyErr
			if results.Err() == nil {
				t.Fatal("Apply() succeeded, want permanent error")
			}
			if fetcher.Calls() != 1 {
				t.Errorf("download calls = %d, want 1", fetcher.Calls())
			}
			if retryIndex := slices.IndexFunc(events, func(e jig.Event) bool { return e.Type == jig.EventRetrying }); retryIndex >= 0 {
				t.Errorf("unexpected retry event: %+v", events)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		asset manifest.Asset
	}{
		{name: "checksum mismatch", asset: manifest.Asset{URL: "https://example.com/checksum", SHA256: strings.Repeat("0", 64), ArchiveFormat: manifest.FormatBinary, BinaryName: "tool"}},
		{name: "bad manifest sha256", asset: manifest.Asset{URL: "https://example.com/badsha", SHA256: "bad", ArchiveFormat: manifest.FormatBinary, BinaryName: "tool"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			if tc.name == "checksum mismatch" {
				env.Fetcher.Serve(tc.asset.URL, []byte("tampered"))
			}
			j := newJig(t, env, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3}))
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "tool", Kind: jig.KindTool, Asset: tc.asset}}}
			var events []jig.Event
			results, _ := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
			if results.Err() == nil {
				t.Fatal("Apply() succeeded, want permanent error")
			}
			for _, e := range events {
				if e.Type == jig.EventRetrying {
					t.Fatalf("unexpected retry event: %+v", e)
				}
			}
		})
	}
}

func TestSDKSymlinkFailuresRollBackDestAndKeepPreviousLink(t *testing.T) {
	for _, tt := range []struct {
		name string
		make func(*jigtest.Env, string) jig.Deps
		want string
	}{
		{
			name: "symlink creation failure",
			make: func(env *jigtest.Env, _ string) jig.Deps {
				deps := env.Deps()
				deps.FS = &symlinkFailFS{FS: env.FS, err: errors.New("simulated symlink failure")}
				return deps
			},
			want: "create symlink",
		},
		{
			name: "symlink rename failure",
			make: func(env *jigtest.Env, binLink string) jig.Deps {
				deps := env.Deps()
				deps.FS = &renameFailFS{FS: env.FS, err: errors.New("simulated symlink rename failure"), fail: func(_ string, newpath string) bool {
					return newpath == binLink
				}}
				return deps
			},
			want: "install symlink",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("symlink rollback")
			env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
			env.Extractor.Register(body, map[string]jigtest.File{
				"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
			})
			asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", BinaryPath: "bin/vmtool", SymlinkBin: true, SHA256: digest(body)}
			tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}, VerifyPattern: "vmtool {version}"}
			m := manifestOf(map[string]manifest.Tool{"vmtool": tool})

			dest := filepath.Join(_dirs.Base, "vmtool")
			oldTarget := filepath.Join(dest, "bin", "vmtool")
			env.FS.Seed(oldTarget, []byte("previous"), 0o755)
			binLink := filepath.Join(_dirs.Bin, "vmtool")
			if err := env.FS.MkdirAll(_dirs.Bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := env.FS.Symlink(oldTarget, binLink); err != nil {
				t.Fatal(err)
			}

			deps := tt.make(env, binLink)
			j, err := jig.New(deps, _dirs, _linux)
			if err != nil {
				t.Fatal(err)
			}
			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
			if err == nil && results.Err() == nil {
				t.Fatal("Apply() succeeded, want symlink rollback")
			}
			if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, tt.want) {
				t.Errorf("Apply() errors = %v, want %q", errText, tt.want)
			}
			assertBinary(t, env, oldTarget, "previous")
			if target, ok := env.FS.Link(binLink); !ok || target != oldTarget {
				t.Errorf("bin link after failure = %q, %v; want %q", target, ok, oldTarget)
			}
		})
	}
}

func TestSDKRequiresSymlinkerBeforeTouchingDest(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("no symlinker")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
	})
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", BinaryPath: "bin/vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}, VerifyPattern: "vmtool {version}"}

	dest := filepath.Join(_dirs.Base, "vmtool")
	oldTarget := filepath.Join(dest, "bin", "vmtool")
	env.FS.Seed(oldTarget, []byte("previous"), 0o755)
	binLink := filepath.Join(_dirs.Bin, "vmtool")
	if err := env.FS.MkdirAll(_dirs.Bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.FS.Symlink(oldTarget, binLink); err != nil {
		t.Fatal(err)
	}

	deps := env.Deps()
	deps.FS = noSymlinkerFS{FS: deps.FS}
	j, err := jig.New(deps, _dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err == nil && results.Err() == nil {
		t.Fatal("Apply() succeeded, want no-Symlinker error")
	}
	if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "jig.Symlinker") {
		t.Errorf("Apply() errors = %v, want jig.Symlinker", errText)
	}
	if calls := env.Fetcher.Calls(); len(calls) != 0 {
		t.Errorf("downloaded %v before rejecting missing Symlinker", calls)
	}
	assertBinary(t, env, oldTarget, "previous")
	if target, ok := env.FS.Link(binLink); !ok || target != oldTarget {
		t.Errorf("bin link after failure = %q, %v; want %q", target, ok, oldTarget)
	}
}

func TestApplyExhaustsRetriesAndHonorsAttemptLimit(t *testing.T) {
	for _, attempts := range []int{0, 1, -1} {
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("one attempt")
			url := "https://example.com/one.bin"
			fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"}}}
			deps := env.Deps()
			deps.Fetcher = fetcher
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: attempts}))
			if err != nil {
				t.Fatal(err)
			}
			plan := retryToolPlan("tool", url)
			var events []jig.Event
			results, _ := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
			if results.Err() == nil || fetcher.Calls() != 1 {
				t.Fatalf("Apply() = %v, calls=%d; want 1 permanent attempt", results.Err(), fetcher.Calls())
			}
			for _, e := range events {
				if e.Type == jig.EventRetrying {
					t.Fatalf("unexpected retry event: %+v", e)
				}
			}
		})
	}

	t.Run("exhaust 3 attempts", func(t *testing.T) {
		env := jigtest.NewEnv()
		body := []byte("never")
		url := "https://example.com/exhaust.bin"
		fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
		}}
		deps := env.Deps()
		deps.Fetcher = fetcher
		j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3}))
		if err != nil {
			t.Fatal(err)
		}
		plan := retryToolPlan("tool", url)
		var events []jig.Event
		results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
		if applyErr != nil || results.Err() == nil {
			t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
		}
		if fetcher.Calls() != 3 {
			t.Errorf("download calls = %d, want 3", fetcher.Calls())
		}
		retries := 0
		failed := 0
		for _, e := range events {
			if e.Type == jig.EventRetrying {
				retries++
			}
			if e.Type == jig.EventFailed {
				failed++
			}
		}
		if retries != 2 || failed != 1 {
			t.Errorf("event retry/failed counts = %d/%d, want 2/1; events=%+v", retries, failed, events)
		}
	})
}

func TestDefaultShouldRetry(t *testing.T) {
	tool := jig.Action{Op: jig.OpInstall, Kind: jig.KindTool}
	extra := jig.Action{Op: jig.OpInstall, Kind: jig.Kind("extra")}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "408", err: &fetch.StatusError{StatusCode: 408}, want: true},
		{name: "429", err: &fetch.StatusError{StatusCode: 429}, want: true},
		{name: "500", err: &fetch.StatusError{StatusCode: 500}, want: true},
		{name: "503", err: &fetch.StatusError{StatusCode: 503}, want: true},
		{name: "599", err: &fetch.StatusError{StatusCode: 599}, want: true},
		{name: "600", err: &fetch.StatusError{StatusCode: 600}, want: false},
		{name: "618", err: &fetch.StatusError{StatusCode: 618}, want: false},
		{name: "400", err: &fetch.StatusError{StatusCode: 400}, want: false},
		{name: "401", err: &fetch.StatusError{StatusCode: 401}, want: false},
		{name: "403", err: &fetch.StatusError{StatusCode: 403}, want: false},
		{name: "404", err: &fetch.StatusError{StatusCode: 404}, want: false},
		{name: "net timeout", err: transientNetError{timeout: true}, want: true},
		{name: "net refused", err: transientNetError{timeout: false}, want: true},
		{name: "url deadline", err: &url.Error{Op: "Get", URL: "https://example.com", Err: context.DeadlineExceeded}, want: true},
		{name: "network deadline", err: &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}, want: true},
		{name: "EOF", err: io.EOF, want: true},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, want: true},
		{name: "checksum", err: jig.ErrChecksumMismatch, want: false},
		{name: "hook", err: jig.ErrHook, want: false},
		{name: "unsafe path", err: archive.ErrUnsafePath, want: false},
		{name: "canceled", err: context.Canceled, want: false},
		{name: "deadline", err: context.DeadlineExceeded, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := jig.DefaultShouldRetry(tool, tc.err); got != tc.want {
				t.Errorf("DefaultShouldRetry() = %v, want %v", got, tc.want)
			}
		})
	}
	if jig.DefaultShouldRetry(extra, errors.New("transient")) {
		t.Error("DefaultShouldRetry() retried an extra")
	}
	if jig.DefaultShouldRetry(jig.Action{Op: jig.OpRemove, Kind: jig.KindTool}, &fetch.StatusError{StatusCode: 503}) {
		t.Error("DefaultShouldRetry() retried an OpRemove")
	}
}

func TestApplyRealHTTPClientTimeoutIsRetried(t *testing.T) {
	var requests atomic.Int32
	body := []byte("real timeout body")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := requests.Add(1)
		if call == 1 {
			time.Sleep(120 * time.Millisecond)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	dirs := jig.Dirs{Base: filepath.Join(root, "base"), Bin: filepath.Join(root, "bin"), Cache: filepath.Join(root, "cache"), Home: root}
	deps := host.Deps()
	deps.Fetcher = &fetch.Client{HTTP: &http.Client{Timeout: 50 * time.Millisecond}}
	j, err := jig.New(deps, dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3, BaseDelay: time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	asset := manifest.Asset{URL: server.URL + "/tool", SHA256: digest(body), ArchiveFormat: manifest.FormatBinary, BinaryName: "tool"}
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "tool", Kind: jig.KindTool, Asset: asset}}}
	var events []jig.Event
	results, applyErr := j.Apply(t.Context(), plan, func(e jig.Event) { events = append(events, e) })
	if applyErr != nil || results.Err() != nil {
		t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
	}
	if requests.Load() != 2 {
		t.Errorf("HTTP requests = %d, want 2", requests.Load())
	}
	if len(events) != 3 || events[0].Type != jig.EventStarted || events[1].Type != jig.EventRetrying || events[2].Type != jig.EventSucceeded {
		t.Errorf("events = %+v, want started/retrying/succeeded", events)
	}
}

func TestApplyShouldRetryNotCalledAtLimits(t *testing.T) {
	for _, attempts := range []int{0, 1, -1} {
		t.Run(fmt.Sprintf("attempts=%d", attempts), func(t *testing.T) {
			env := jigtest.NewEnv()
			body := []byte("limit body")
			url := "https://example.com/limit.bin"
			fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"}}}
			deps := env.Deps()
			deps.Fetcher = fetcher
			var calls atomic.Int32
			j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: attempts, ShouldRetry: func(jig.Action, error) bool { calls.Add(1); return true }}))
			if err != nil {
				t.Fatal(err)
			}
			results, _ := j.Apply(t.Context(), retryToolPlan("tool", url, body), nil)
			if results.Err() == nil {
				t.Fatal("Apply() succeeded, want error")
			}
			if calls.Load() != 0 || fetcher.Calls() != 1 {
				t.Errorf("ShouldRetry/download calls = %d/%d, want 0/1", calls.Load(), fetcher.Calls())
			}
		})
	}

	t.Run("final attempt", func(t *testing.T) {
		env := jigtest.NewEnv()
		body := []byte("final body")
		url := "https://example.com/final.bin"
		fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
			&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
		}}
		deps := env.Deps()
		deps.Fetcher = fetcher
		var calls atomic.Int32
		j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool { calls.Add(1); return true }}))
		if err != nil {
			t.Fatal(err)
		}
		results, _ := j.Apply(t.Context(), retryToolPlan("tool", url, body), nil)
		if results.Err() == nil {
			t.Fatal("Apply() succeeded, want error")
		}
		if calls.Load() != 2 || fetcher.Calls() != 3 {
			t.Errorf("ShouldRetry/download calls = %d/%d, want 2/3", calls.Load(), fetcher.Calls())
		}
	})
}

func TestApplyUnknownKindIsNeverRetried(t *testing.T) {
	env := jigtest.NewEnv()
	var calls atomic.Int32
	j := newJig(t, env, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool { calls.Add(1); return true }}))
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "mystery", Kind: jig.Kind("mystery")}}}
	results, applyErr := j.Apply(t.Context(), plan, nil)
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	if results.Err() == nil || !errors.Is(results.Err(), jig.ErrUnknownKind) {
		t.Fatalf("Apply() result = %v, want ErrUnknownKind", results.Err())
	}
	if calls.Load() != 0 {
		t.Errorf("ShouldRetry calls = %d, want 0", calls.Load())
	}
}

func TestApplyCancellationAfterSuccessfulFetchStillSucceeds(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("cancel after success")
	url := "https://example.com/cancel-success.bin"
	ctx, cancel := context.WithCancel(t.Context())
	fetcher := &sequenceFetcher{fs: env.FS, body: body, cancel: cancel}
	deps := env.Deps()
	deps.Fetcher = fetcher
	var hooks atomic.Int32
	j, err := jig.New(deps, _dirs, _linux,
		jig.WithRetry(jig.RetryPolicy{Attempts: 3, ShouldRetry: func(jig.Action, error) bool { return true }}),
		jig.WithPostInstall("tool", func(context.Context, jig.InstallInfo) error { hooks.Add(1); return nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	var events []jig.Event
	results, applyErr := j.Apply(ctx, retryToolPlan("tool", url, body), func(e jig.Event) { events = append(events, e) })
	if !errors.Is(applyErr, context.Canceled) {
		t.Fatalf("Apply() error = %v, want context.Canceled", applyErr)
	}
	if results.Err() != nil {
		t.Fatalf("result error = %v, want success despite post-action cancellation", results.Err())
	}
	if hooks.Load() != 1 {
		t.Errorf("hook calls = %d, want 1", hooks.Load())
	}
	if len(events) != 2 || events[0].Type != jig.EventStarted || events[1].Type != jig.EventSucceeded {
		t.Errorf("events = %+v, want started/succeeded", events)
	}
}

func TestApplyCancellationDuringBackoffAndAttempt(t *testing.T) {
	t.Run("during backoff", func(t *testing.T) {
		env := jigtest.NewEnv()
		body := []byte("backoff body")
		url := "https://example.com/backoff.bin"
		fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"}}}
		deps := env.Deps()
		deps.Fetcher = fetcher
		j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3, BaseDelay: 5 * time.Second}))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		plan := retryToolPlan("tool", url)
		var events []jig.Event
		started := time.Now()
		results, applyErr := j.Apply(ctx, plan, func(e jig.Event) {
			events = append(events, e)
			if e.Type == jig.EventRetrying {
				cancel()
			}
		})
		if time.Since(started) > time.Second {
			t.Errorf("cancellation during backoff took %v", time.Since(started))
		}
		if !errors.Is(applyErr, context.Canceled) || !errors.Is(results.Err(), context.Canceled) {
			t.Fatalf("Apply() = %v, %v; want context.Canceled", applyErr, results.Err())
		}
		if fetcher.Calls() != 1 {
			t.Errorf("download calls = %d, want 1", fetcher.Calls())
		}
		if len(events) != 3 || events[0].Type != jig.EventStarted || events[1].Type != jig.EventRetrying || events[2].Type != jig.EventFailed {
			t.Errorf("events = %+v, want started/retrying/failed", events)
		}
	})

	t.Run("during attempt", func(t *testing.T) {
		env := jigtest.NewEnv()
		body := []byte("attempt body")
		url := "https://example.com/attempt.bin"
		ctx, cancel := context.WithCancel(t.Context())
		fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{context.Canceled}, cancel: cancel}
		var callbackCalls atomic.Int32
		deps := env.Deps()
		deps.Fetcher = fetcher
		j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{
			Attempts: 3,
			ShouldRetry: func(jig.Action, error) bool {
				callbackCalls.Add(1)
				return true
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		plan := retryToolPlan("tool", url)
		_, applyErr := j.Apply(ctx, plan, nil)
		if !errors.Is(applyErr, context.Canceled) {
			t.Fatalf("Apply() error = %v, want context.Canceled", applyErr)
		}
		if fetcher.Calls() != 1 {
			t.Errorf("download calls = %d, want 1", fetcher.Calls())
		}
		if callbackCalls.Load() != 0 {
			t.Errorf("ShouldRetry calls = %d, want 0", callbackCalls.Load())
		}
	})
}

func TestApplyRetryBackoffDoubling(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("backoff body")
	url := "https://example.com/double.bin"
	fetcher := &sequenceFetcher{fs: env.FS, body: body, failures: []error{
		&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
		&fetch.StatusError{URL: url, StatusCode: 503, Status: "503 Service Unavailable"},
	}}
	deps := env.Deps()
	deps.Fetcher = fetcher
	base := 15 * time.Millisecond
	j, err := jig.New(deps, _dirs, _linux, jig.WithRetry(jig.RetryPolicy{Attempts: 3, BaseDelay: base}))
	if err != nil {
		t.Fatal(err)
	}
	plan := retryToolPlan("tool", url, body)
	started := time.Now()
	results, applyErr := j.Apply(t.Context(), plan, nil)
	elapsed := time.Since(started)
	if applyErr != nil || results.Err() != nil {
		t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
	}
	if elapsed < 3*base {
		t.Errorf("elapsed = %v, want at least %v for 15ms+30ms backoff", elapsed, 3*base)
	}
}

// strictRemoveFS rejects removing a missing path, as some Filesystem
// implementations do; jig must not depend on Remove tolerating it.
type failingRemoveFS struct {
	*jigtest.FS
	err error
}

func (f failingRemoveFS) Remove(string) error { return f.err }

type strictRemoveFS struct{ *jigtest.FS }

func (s strictRemoveFS) Remove(path string) error {
	if !s.Exists(path) {
		return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrNotExist}
	}
	return s.FS.Remove(path)
}

func TestApplyRelativeSDKDirsAndRelativeSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	dirs := jig.Dirs{Base: "jig", Bin: "jig/bin", Cache: "jig/cache", Home: "jig"}
	body := []byte("relative sdk")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
	})
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}}
	j, err := jig.New(env.Deps(), dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err != nil || results.Err() != nil {
		t.Fatalf("Apply() = %v, %v", err, results.Err())
	}
	link := filepath.Join("jig", "bin", "vmtool")
	if target, ok := env.FS.Link(link); !ok {
		t.Fatal("relative bin symlink missing")
	} else if target != filepath.Join("..", "vmtool", "bin", "vmtool") {
		t.Errorf("relative symlink target = %q", target)
	}
	if data, err := env.FS.ReadFile(link); err != nil || string(data) != "vmtool 2.0.0" {
		t.Fatalf("ReadFile(relative symlink) = %q, %v", data, err)
	}
}

func TestRemoveSDKPartialInstalls(t *testing.T) {
	for _, tt := range []struct {
		name string
		seed func(*jigtest.Env, string)
	}{
		{
			name: "only SDK directory",
			seed: func(env *jigtest.Env, dest string) {
				env.FS.Seed(filepath.Join(dest, "bin", "vmtool"), []byte("sdk"), 0o755)
			},
		},
		{
			name: "only dangling bin symlink",
			seed: func(env *jigtest.Env, _ string) {
				if err := env.FS.MkdirAll(_dirs.Bin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := env.FS.Symlink(filepath.Join(_dirs.Base, "vmtool", "bin", "vmtool"), filepath.Join(_dirs.Bin, "vmtool")); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			j := newJig(t, env, _linux)
			dest := filepath.Join(_dirs.Base, "vmtool")
			tt.seed(env, dest)
			asset := manifest.Asset{ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true}
			plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpRemove, Name: "vmtool", Kind: jig.KindTool, Asset: asset}}}
			results, err := j.Apply(t.Context(), plan, nil)
			if err != nil || results.Err() != nil {
				t.Fatalf("Apply(remove) = %v, %v", err, results.Err())
			}
			if env.FS.Exists(dest) || env.FS.Exists(filepath.Join(_dirs.Bin, "vmtool")) {
				t.Fatal("partial SDK install remains after removal")
			}
		})
	}
}

func TestApplyMixedRelativeAbsoluteSDKDirsFailBeforeDownload(t *testing.T) {
	env := jigtest.NewEnv()
	dirs := jig.Dirs{Base: "jig", Bin: filepath.Join(_home, "bin"), Cache: "jig/cache", Home: "jig"}
	body := []byte("mixed sdk")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}}
	j, err := jig.New(env.Deps(), dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "must both be absolute or both be relative") {
		t.Fatalf("Apply() errors = %v", errText)
	}
	if calls := env.Fetcher.Calls(); len(calls) != 0 {
		t.Errorf("downloaded %v for mixed Dirs", calls)
	}
}

func TestSDKInstallDirBinRejectedByValidateAndApply(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("bin overlap")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "bin", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}}
	m := manifestOf(map[string]manifest.Tool{"vmtool": tool})
	j := newJig(t, env, _linux)
	env.FS.Seed(filepath.Join(_dirs.Bin, "other"), []byte("keep me"), 0o755)
	if err := j.Validate(m); err == nil || !strings.Contains(err.Error(), "Dirs.Bin") {
		t.Fatalf("Validate() = %v, want Dirs.Bin overlap", err)
	}
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "Dirs.Bin") {
		t.Fatalf("Apply() = %v, want Dirs.Bin overlap", errText)
	}
	if calls := env.Fetcher.Calls(); len(calls) != 0 {
		t.Errorf("downloaded %v for overlapping install_dir", calls)
	}
	if data, _, ok := env.FS.File(filepath.Join(_dirs.Bin, "other")); !ok || string(data) != "keep me" {
		t.Fatal("overlap rejection deleted or modified Dirs.Bin")
	}
}

func TestApplyMissingSDKExecutableLeavesDestAndLinkBehind(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("missing executable")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/lib/core": {Data: []byte("core")},
	})
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}}
	j := newJig(t, env, _linux)
	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err := results.Err(); err == nil || !strings.Contains(err.Error(), "has no executable") {
		t.Fatalf("Apply() = %v, want has no executable", err)
	}
	if env.FS.Exists(filepath.Join(_dirs.Base, "vmtool")) || env.FS.Exists(filepath.Join(_dirs.Bin, "vmtool")) {
		t.Fatal("missing executable left SDK destination or bin symlink behind")
	}
}

func TestApplySDKSymlinkFailureWithoutPreviousLeavesNothing(t *testing.T) {
	env := jigtest.NewEnv()
	body := []byte("symlink failure")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool"), Mode: 0o755},
	})
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}}
	deps := env.Deps()
	deps.FS = &symlinkFailFS{FS: env.FS, err: errors.New("simulated symlink failure")}
	j, err := jig.New(deps, _dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := j.Status(t.Context(), manifestOf(map[string]manifest.Tool{"vmtool": tool}))
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "create symlink") {
		t.Fatalf("Apply() = %v", errText)
	}
	dest := filepath.Join(_dirs.Base, "vmtool")
	binLink := filepath.Join(_dirs.Bin, "vmtool")
	if env.FS.Exists(dest) || env.FS.Exists(binLink) {
		t.Fatal("symlink failure left destination or bin link behind")
	}
}

type windowsSwapFS struct {
	*jigtest.FS
	mu               sync.Mutex
	locked           map[string]bool
	failDirect       bool
	failMoveAside    bool
	failSwap         bool
	failRestore      bool
	failRemoveLocked bool
	exhaustBackups   bool
	removeCalls      int
	removeFileCalls  int
}

func (f *windowsSwapFS) Exists(path string) bool {
	if f.exhaustBackups && strings.Contains(filepath.Base(path), ".jig-old.") {
		return true
	}
	return f.FS.Exists(path)
}

func (f *windowsSwapFS) Rename(oldpath, newpath string) error {
	f.mu.Lock()
	if f.locked == nil {
		f.locked = map[string]bool{}
	}
	if f.failMoveAside && strings.Contains(filepath.Base(newpath), ".jig-old.") {
		f.mu.Unlock()
		return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrPermission}
	}
	if strings.HasSuffix(oldpath, ".jig-new") {
		if f.failSwap {
			f.mu.Unlock()
			return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrPermission}
		}
		if f.failDirect && f.locked[newpath] {
			f.mu.Unlock()
			return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrPermission}
		}
	}
	restoreBackup := strings.Contains(filepath.Base(oldpath), ".jig-old.") && newpath == filepath.Join(_dirs.Bin, "tool.exe")
	if f.failRestore && restoreBackup {
		f.mu.Unlock()
		return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrPermission}
	}
	if f.locked[oldpath] && !restoreBackup {
		f.mu.Unlock()
		return &fs.PathError{Op: "rename", Path: oldpath, Err: fs.ErrPermission}
	}
	f.mu.Unlock()

	if err := f.FS.Rename(oldpath, newpath); err != nil {
		return err
	}
	f.mu.Lock()
	if strings.Contains(filepath.Base(newpath), ".jig-old.") {
		delete(f.locked, oldpath)
		f.locked[newpath] = true
	}
	if strings.Contains(filepath.Base(oldpath), ".jig-old.") && newpath == filepath.Join(_dirs.Bin, "tool.exe") {
		delete(f.locked, oldpath)
		delete(f.locked, newpath)
	}
	f.mu.Unlock()
	return nil
}

func (f *windowsSwapFS) Remove(path string) error {
	f.mu.Lock()
	if strings.Contains(filepath.Base(path), ".jig-old.") {
		f.removeCalls++
	}
	locked := f.locked[path] || f.failRemoveLocked && strings.Contains(filepath.Base(path), ".jig-old.")
	f.mu.Unlock()
	if locked {
		return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
	}
	return f.FS.Remove(path)
}

func (f *windowsSwapFS) RemoveFile(path string) error {
	f.mu.Lock()
	if strings.Contains(filepath.Base(path), ".jig-old.") {
		f.removeFileCalls++
	}
	locked := f.locked[path] || f.failRemoveLocked && strings.Contains(filepath.Base(path), ".jig-old.")
	f.mu.Unlock()
	if locked {
		return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
	}
	return f.FS.RemoveFile(path)
}

type busyRemoveFS struct{ *windowsSwapFS }

func (f busyRemoveFS) Remove(path string) error {
	if strings.Contains(filepath.Base(path), "busy.exe.jig-old.") {
		return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
	}
	return f.FS.Remove(path)
}

func (f busyRemoveFS) RemoveFile(path string) error {
	if strings.Contains(filepath.Base(path), "busy.exe.jig-old.") {
		return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
	}
	return f.FS.RemoveFile(path)
}

func rawWindowsTool(env *jigtest.Env, ver string) manifest.Tool {
	body := []byte("tool " + ver)
	url := "https://example.com/tool-" + ver + ".exe"
	env.Fetcher.Serve(url, body)
	asset := manifest.Asset{URL: url, ArchiveFormat: manifest.FormatBinary, BinaryName: "tool.exe", SHA256: digest(body)}
	return manifest.Tool{
		Version:       ver,
		Platforms:     map[string]manifest.Asset{"windows_amd64": asset},
		VerifyCommand: []string{"tool.exe", "--version"},
		VerifyPattern: "tool {version}",
	}
}

func TestWindowsReplaceRunningBinaryWithRenameAside(t *testing.T) {
	env := jigtest.NewEnv()
	dest := filepath.Join(_dirs.Bin, "tool.exe")
	env.FS.Seed(dest, []byte("tool 1"), 0o755)
	env.Runner.Stub(jig.CommandResult{Stdout: "tool 1"}, dest, "--version")

	fsys := &windowsSwapFS{FS: env.FS, failDirect: true, failRemoveLocked: true, locked: map[string]bool{}}
	deps := env.Deps()
	deps.FS = fsys
	j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}

	m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err != nil || results.Err() != nil {
		t.Fatalf("Apply() v2 = %v, %v", err, results.Err())
	}
	assertBinary(t, env, dest, "tool 2")
	if env.FS.Exists(dest + ".jig-new") {
		t.Error(".jig-new remains after v2 install")
	}

	var oldPaths []string
	entries, err := env.FS.ReadDir(_dirs.Bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".jig-old.") {
			oldPaths = append(oldPaths, filepath.Join(_dirs.Bin, entry.Name()))
		}
	}
	if len(oldPaths) != 1 {
		t.Fatalf("v2 old backups = %v, want 1 locked backup", oldPaths)
	}
	assertBinary(t, env, oldPaths[0], "tool 1")

	// Install a third version; the first backup remains locked and a fresh sibling is required.
	env.Runner.Stub(jig.CommandResult{Stdout: "tool 2"}, dest, "--version")
	m = manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "3")})
	statuses, err = j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	results, err = j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err != nil || results.Err() != nil {
		t.Fatalf("Apply() v3 = %v, %v", err, results.Err())
	}
	assertBinary(t, env, dest, "tool 3")
	entries, err = env.FS.ReadDir(_dirs.Bin)
	if err != nil {
		t.Fatal(err)
	}
	var backups []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".jig-old.") {
			backups = append(backups, filepath.Join(_dirs.Bin, entry.Name()))
		}
	}
	if len(backups) != 2 {
		t.Fatalf("v3 old backups = %v, want 2 distinct backups", backups)
	}
	for _, backup := range backups {
		if backup == oldPaths[0] {
			continue
		}
		assertBinary(t, env, backup, "tool 2")
	}
}

func TestWindowsRollbackAndMoveAsideFailures(t *testing.T) {
	for _, tt := range []struct {
		name     string
		failSwap bool
		failMove bool
		want     string
	}{
		{name: "swap rollback", failSwap: true, want: "install " + filepath.Join(_dirs.Bin, "tool.exe")},
		{name: "move aside failure", failMove: true, want: "move previous"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			dest := filepath.Join(_dirs.Bin, "tool.exe")
			env.FS.Seed(dest, []byte("tool old"), 0o755)
			env.Runner.Stub(jig.CommandResult{Stdout: "tool 1"}, dest, "--version")
			fsys := &windowsSwapFS{FS: env.FS, failSwap: tt.failSwap, failMoveAside: tt.failMove, locked: map[string]bool{}}
			deps := env.Deps()
			deps.FS = fsys
			j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
			if err != nil {
				t.Fatal(err)
			}
			m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
			if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, tt.want) {
				t.Fatalf("Apply() = %v, want %q", errText, tt.want)
			}
			if tt.failSwap && !errors.Is(results.Err(), fs.ErrPermission) {
				t.Fatalf("Apply results error = %v, want fs.ErrPermission", results.Err())
			}
			assertBinary(t, env, dest, "tool old")
			if env.FS.Exists(dest + ".jig-new") {
				t.Error(".jig-new remains after failure")
			}
			entries, err := env.FS.ReadDir(_dirs.Bin)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.Contains(entry.Name(), ".jig-old.") {
					t.Errorf("old backup remains after failure: %s", entry.Name())
				}
			}
		})
	}
}

func TestWindowsUnlockedHappyPathAndDirectoryRejected(t *testing.T) {
	t.Run("unlocked replacement", func(t *testing.T) {
		env := jigtest.NewEnv()
		dest := filepath.Join(_dirs.Bin, "tool.exe")
		env.FS.Seed(dest, []byte("tool 1"), 0o755)
		j, err := jig.New(env.Deps(), _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
		if err != nil {
			t.Fatal(err)
		}
		env.Runner.Stub(jig.CommandResult{Stdout: "tool 1"}, dest, "--version")
		m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
		if err != nil || results.Err() != nil {
			t.Fatalf("Apply() = %v, %v", err, results.Err())
		}
		assertBinary(t, env, dest, "tool 2")
		entries, err := env.FS.ReadDir(_dirs.Bin)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".jig-old.") {
				t.Errorf("old backup remains: %s", entry.Name())
			}
		}
	})

	t.Run("destination is directory", func(t *testing.T) {
		env := jigtest.NewEnv()
		dest := filepath.Join(_dirs.Bin, "tool.exe")
		if err := env.FS.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		j, err := jig.New(env.Deps(), _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
		if err != nil {
			t.Fatal(err)
		}
		m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
		if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "destination is a directory") {
			t.Fatalf("Apply() = %v, want destination-is-directory", errText)
		}
		if !env.FS.IsDir(dest) {
			t.Error("destination directory was modified")
		}
		if env.FS.Exists(dest + ".jig-new") {
			t.Error(".jig-new remains after destination rejection")
		}
	})
}

func TestWindowsRestoreAndBackupExhaustionFailures(t *testing.T) {
	t.Run("restore failure joined", func(t *testing.T) {
		env := jigtest.NewEnv()
		dest := filepath.Join(_dirs.Bin, "tool.exe")
		env.FS.Seed(dest, []byte("tool old"), 0o755)
		fsys := &windowsSwapFS{FS: env.FS, failSwap: true, failRestore: true, locked: map[string]bool{}}
		deps := env.Deps()
		deps.FS = fsys
		j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
		if err != nil {
			t.Fatal(err)
		}
		m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
		text := fmt.Sprint(err, results.Err())
		if !strings.Contains(text, "restore previous") || !strings.Contains(text, "install ") {
			t.Fatalf("Apply() = %v, want joined swap and restore errors", text)
		}
		if env.FS.Exists(dest + ".jig-new") {
			t.Error(".jig-new remains after restore failure")
		}
	})

	t.Run("backup exhaustion", func(t *testing.T) {
		env := jigtest.NewEnv()
		dest := filepath.Join(_dirs.Bin, "tool.exe")
		env.FS.Seed(dest, []byte("tool old"), 0o755)
		fsys := &windowsSwapFS{FS: env.FS, exhaustBackups: true, locked: map[string]bool{}}
		deps := env.Deps()
		deps.FS = fsys
		j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
		if err != nil {
			t.Fatal(err)
		}
		m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
		statuses, err := j.Status(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
		if errText := fmt.Sprint(err, results.Err()); !strings.Contains(errText, "find unused backup path") {
			t.Fatalf("Apply() = %v, want backup exhaustion", errText)
		}
		assertBinary(t, env, dest, "tool old")
		if env.FS.Exists(dest + ".jig-new") {
			t.Error(".jig-new remains after backup exhaustion")
		}
	})
}

func TestWindowsFileRemoverPreference(t *testing.T) {
	env := jigtest.NewEnv()
	dest := filepath.Join(_dirs.Bin, "tool.exe")
	env.FS.Seed(dest, []byte("tool old"), 0o755)
	env.FS.Seed(filepath.Join(_dirs.Bin, "stale.exe.jig-old.1-1"), []byte("stale"), 0o755)
	fsys := &windowsSwapFS{FS: env.FS, locked: map[string]bool{}}
	deps := env.Deps()
	deps.FS = fsys
	j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	m := manifestOf(map[string]manifest.Tool{"tool": rawWindowsTool(env, "2")})
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	results, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err != nil || results.Err() != nil {
		t.Fatalf("Apply() = %v, %v", err, results.Err())
	}
	fsys.mu.Lock()
	removeCalls, removeFileCalls := fsys.removeCalls, fsys.removeFileCalls
	fsys.mu.Unlock()
	if removeCalls != 0 || removeFileCalls == 0 {
		t.Fatalf("Remove/RemoveFile calls = %d/%d, want 0/>0", removeCalls, removeFileCalls)
	}
}

func TestWindowsSweepStrictNamesSymlinksAndCanceledContext(t *testing.T) {
	env := jigtest.NewEnv()
	stale := filepath.Join(_dirs.Bin, "tool.exe.jig-old.1-1")
	note := filepath.Join(_dirs.Bin, "tool.exe.jig-old.notes")
	symlink := filepath.Join(_dirs.Bin, "tool.exe.jig-old.2-2")
	env.FS.Seed(stale, []byte("stale"), 0o755)
	env.FS.Seed(note, []byte("note"), 0o755)
	env.FS.Seed(filepath.Join(_dirs.Bin, "target"), []byte("target"), 0o755)
	if err := env.FS.Symlink("target", symlink); err != nil {
		t.Fatal(err)
	}

	j, err := jig.New(env.Deps(), _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "other", Kind: jig.KindTool}}}
	_, _ = j.Apply(ctx, plan, nil)
	if !env.FS.Exists(stale) || !env.FS.Exists(note) || !env.FS.Exists(symlink) {
		t.Error("canceled Apply modified stale entries")
	}

	ctx = t.Context()
	_, _ = j.Apply(ctx, plan, nil)
	if env.FS.Exists(stale) {
		t.Error("regular stale backup was not removed")
	}
	if !env.FS.Exists(note) {
		t.Error("non-matching .jig-old.notes was removed")
	}
	if !env.FS.Exists(symlink) {
		t.Error("symlink backup was removed")
	}
}

func TestWindowsStaleBackupSweep(t *testing.T) {
	for _, tt := range []struct {
		name     string
		platform manifest.Platform
		wantGone bool
	}{
		{name: "windows", platform: manifest.Platform{OS: "windows", Arch: "amd64"}, wantGone: true},
		{name: "linux", platform: _linux, wantGone: false},
		{name: "darwin", platform: _darwin, wantGone: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			stale := filepath.Join(_dirs.Bin, "tool.exe.jig-old.1-1")
			busy := filepath.Join(_dirs.Bin, "busy.exe.jig-old.2-2")
			other := filepath.Join(_dirs.Bin, "other.exe")
			dir := filepath.Join(_dirs.Bin, "dir.jig-old.3-3")
			env.FS.Seed(stale, []byte("stale"), 0o755)
			env.FS.Seed(busy, []byte("busy"), 0o755)
			env.FS.Seed(other, []byte("other"), 0o755)
			if err := env.FS.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}

			fsys := &windowsSwapFS{FS: env.FS, locked: map[string]bool{}}
			locked := &busyRemoveFS{windowsSwapFS: fsys}
			deps := env.Deps()
			deps.FS = locked
			j, err := jig.New(deps, _dirs, tt.platform)
			if err != nil {
				t.Fatal(err)
			}
			tool := archiveTool(env, "gh", "2.1.0")
			tool.Platforms[tt.platform.Key()] = tool.Platforms["linux_amd64"]
			m := manifestOf(map[string]manifest.Tool{"gh": tool})
			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			plan := j.Plan(statuses, jig.PlanOptions{})
			results, err := j.Apply(t.Context(), plan, nil)
			if err != nil || results.Err() != nil {
				t.Fatalf("Apply() = %v, %v", err, results.Err())
			}
			if env.FS.Exists(stale) == tt.wantGone {
				t.Errorf("stale exists = %v, wantGone = %v", env.FS.Exists(stale), tt.wantGone)
			}
			if tt.platform.OS == "windows" {
				if !env.FS.Exists(busy) {
					t.Error("locked backup was removed")
				}
				if !env.FS.Exists(other) {
					t.Error("normal file was removed")
				}
				if !env.FS.IsDir(dir) {
					t.Error("old-pattern directory was removed")
				}
			}
		})
	}
}

func TestWindowsSweepDegradesWithoutDirReader(t *testing.T) {
	env := jigtest.NewEnv()
	stale := filepath.Join(_dirs.Bin, "tool.exe.jig-old.1-1")
	env.FS.Seed(stale, []byte("stale"), 0o755)
	deps := env.Deps()
	deps.FS = noSymlinkerFS{FS: deps.FS}
	j, err := jig.New(deps, _dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "other", Kind: jig.KindTool}}}
	_, _ = j.Apply(t.Context(), plan, nil)
	if !env.FS.Exists(stale) {
		t.Error("sweep removed stale backup without DirReader")
	}
}

func TestApplyWorksWithAStrictRemove(t *testing.T) {
	env := jigtest.NewEnv()
	deps := env.Deps()
	deps.FS = strictRemoveFS{env.FS}
	j, err := jig.New(deps, _dirs, _linux)
	if err != nil {
		t.Fatal(err)
	}
	m := manifestOf(map[string]manifest.Tool{"gh": archiveTool(env, "gh", "2.1.0"), "sdk": sdkTool(env, "2.0.0")})

	results, _ := install(t, j, m)

	if err := results.Err(); err != nil {
		t.Fatalf("Apply() with a strict Remove failed: %v", err)
	}
}

func TestValidateSDKArchiveRootRequiresInstallDir(t *testing.T) {
	j := newJig(t, jigtest.NewEnv(), _linux)
	m := manifestOf(map[string]manifest.Tool{
		"mytool": {
			Version: "1.0.0",
			Platforms: map[string]manifest.Asset{
				"linux_amd64": {
					URL:           "https://example.com/mytool-1.0.0.zip",
					ArchiveFormat: manifest.FormatSDK,
					BinaryName:    "mytool",
					SDKDir:        manifest.ArchiveRoot,
					BinaryPath:    "mytool",
					SHA256:        digest([]byte("x")),
				},
			},
			VerifyCommand: []string{"mytool", "--version"},
		},
	})
	if err := j.Validate(m); err == nil || !strings.Contains(err.Error(), `sdk_dir "." (the archive root) requires install_dir`) {
		t.Fatalf("Validate() = %v, want archive root requires install_dir error", err)
	}
}

func TestApplyInstallsSDKArchiveRootWithoutSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	windows := manifest.Platform{OS: "windows", Arch: "amd64"}
	j := newJig(t, env, windows)
	body := []byte("root sdk archive")
	env.Fetcher.Serve("https://example.com/mytool-1.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"mytool.exe":        {Data: []byte("mytool 1.0.0"), Mode: 0o755},
		"package.json":      {Data: []byte(`{"name":"mytool"}`)},
		"assets/logo.png":   {Data: []byte("png")},
		"native/addon.node": {Data: []byte("node")},
	})
	asset := manifest.Asset{
		URL:           "https://example.com/mytool-{version}.zip",
		ArchiveFormat: manifest.FormatSDK,
		BinaryName:    "mytool.exe",
		SDKDir:        manifest.ArchiveRoot,
		InstallDir:    "mytool",
		BinaryPath:    "mytool.exe",
		SHA256:        digest(body),
	}
	tool := manifest.Tool{
		Version:       "1.0.0",
		Platforms:     map[string]manifest.Asset{windows.Key(): asset},
		VerifyCommand: []string{"mytool.exe", "--version"},
		VerifyPattern: "mytool {version}",
	}
	m := manifestOf(map[string]manifest.Tool{"mytool": tool})

	results, _ := install(t, j, m)
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}

	dest := filepath.Join(_dirs.Base, "mytool")
	wantFiles := []string{
		filepath.Join(dest, "assets", "logo.png"),
		filepath.Join(dest, "mytool.exe"),
		filepath.Join(dest, "native", "addon.node"),
		filepath.Join(dest, "package.json"),
	}
	if got := env.FS.Files(_dirs.Base); !slices.Equal(got, wantFiles) {
		t.Errorf("Base files = %v, want %v", got, wantFiles)
	}
	if got := env.FS.Files(_dirs.Cache); len(got) != 0 {
		t.Errorf("Cache files remain after install: %v", got)
	}
	wantBin := filepath.Join(dest, "mytool.exe")
	if got := j.BinaryPath(asset); got != wantBin {
		t.Errorf("BinaryPath = %q, want %q", got, wantBin)
	}
	if got := j.PathDirs(m); !slices.Contains(got, dest) {
		t.Errorf("PathDirs = %v, want to contain %q", got, dest)
	}

	env.Runner.Stub(jig.CommandResult{Stdout: "mytool 1.0.0"}, wantBin, "--version")
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].State != jig.StateOK {
		t.Errorf("status = %s, want ok", statuses[0].State)
	}
}

func TestApplyInstallsSDKArchiveRootWithBinSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	windows := manifest.Platform{OS: "windows", Arch: "amd64"}
	j := newJig(t, env, windows)
	body := []byte("root sdk symlink archive")
	env.Fetcher.Serve("https://example.com/mytool-1.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"mytool.exe":   {Data: []byte("mytool 1.0.0"), Mode: 0o755},
		"package.json": {Data: []byte(`{"name":"mytool"}`)},
	})
	asset := manifest.Asset{
		URL:           "https://example.com/mytool-{version}.zip",
		ArchiveFormat: manifest.FormatSDK,
		BinaryName:    "mytool.exe",
		SDKDir:        manifest.ArchiveRoot,
		InstallDir:    "mytool",
		BinaryPath:    "mytool.exe",
		SymlinkBin:    true,
		SHA256:        digest(body),
	}
	tool := manifest.Tool{
		Version:       "1.0.0",
		Platforms:     map[string]manifest.Asset{windows.Key(): asset},
		VerifyCommand: []string{"mytool.exe", "--version"},
		VerifyPattern: "mytool {version}",
	}
	m := manifestOf(map[string]manifest.Tool{"mytool": tool})

	results, _ := install(t, j, m)
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() failed: %v", err)
	}
	binLink := filepath.Join(_dirs.Bin, "mytool.exe")
	wantTarget := filepath.Join(_dirs.Base, "mytool", "mytool.exe")
	if target, ok := env.FS.Link(binLink); !ok {
		t.Fatal("bin symlink was not created")
	} else if target != wantTarget {
		t.Errorf("symlink target = %q, want %q", target, wantTarget)
	}
	if data, err := env.FS.ReadFile(binLink); err != nil || string(data) != "mytool 1.0.0" {
		t.Fatalf("ReadFile(bin symlink) = %q, %v", data, err)
	}
}

func TestApplyUpgradesSDKArchiveRoot(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	bodyV1 := []byte("root sdk v1")
	bodyV2 := []byte("root sdk v2")
	env.Fetcher.Serve("https://example.com/mytool-1.0.0.zip", bodyV1)
	env.Fetcher.Serve("https://example.com/mytool-2.0.0.zip", bodyV2)
	env.Extractor.Register(bodyV1, map[string]jigtest.File{
		"mytool":       {Data: []byte("mytool 1.0.0"), Mode: 0o755},
		"old-only.txt": {Data: []byte("old")},
	})
	env.Extractor.Register(bodyV2, map[string]jigtest.File{
		"mytool":       {Data: []byte("mytool 2.0.0"), Mode: 0o755},
		"new-only.txt": {Data: []byte("new")},
	})
	asset1 := manifest.Asset{URL: "https://example.com/mytool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "mytool", SDKDir: manifest.ArchiveRoot, InstallDir: "mytool", BinaryPath: "mytool", SHA256: digest(bodyV1)}
	asset2 := asset1
	asset2.SHA256 = digest(bodyV2)
	tool1 := manifest.Tool{Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset1}, VerifyCommand: []string{"mytool", "--version"}, VerifyPattern: "mytool {version}"}
	tool2 := tool1
	tool2.Version = "2.0.0"
	tool2.Platforms = map[string]manifest.Asset{"linux_amd64": asset2}

	if results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"mytool": tool1})); results.Err() != nil {
		t.Fatal(results.Err())
	}
	if results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"mytool": tool2})); results.Err() != nil {
		t.Fatal(results.Err())
	}

	dest := filepath.Join(_dirs.Base, "mytool")
	want := []string{filepath.Join(dest, "mytool"), filepath.Join(dest, "new-only.txt")}
	if got := env.FS.Files(dest); !slices.Equal(got, want) {
		t.Errorf("upgraded SDK files = %v, want %v", got, want)
	}
	if env.FS.Exists(dest+".jig-new") || env.FS.Exists(dest+".jig-old") {
		t.Error("SDK staging leftovers remain after upgrade")
	}
}

func TestApplyMissingSDKArchiveRootExecutableLeavesPreviousBehind(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux)
	dest := filepath.Join(_dirs.Base, "mytool")
	prevBin := filepath.Join(dest, "mytool")
	env.FS.Seed(prevBin, []byte("mytool 1.0.0"), 0o755)

	body := []byte("missing root executable")
	env.Fetcher.Serve("https://example.com/mytool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"package.json": {Data: []byte(`{"name":"mytool"}`)},
	})
	asset := manifest.Asset{URL: "https://example.com/mytool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "mytool", SDKDir: manifest.ArchiveRoot, InstallDir: "mytool", BinaryPath: "mytool", SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"mytool", "--version"}}

	results, _ := install(t, j, manifestOf(map[string]manifest.Tool{"mytool": tool}))
	if err := results.Err(); err == nil || !strings.Contains(err.Error(), `archive root has no executable "mytool"`) {
		t.Fatalf("Apply() = %v, want archive root missing executable error", err)
	}
	assertBinary(t, env, prevBin, "mytool 1.0.0")
}
