// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jig_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/jigtest"
	"github.com/rauny-brandao/jig/manifest"
)

var _recordPath = filepath.Join(_dirs.Base, "record.json")

func recordedNames(t *testing.T, j *jig.Jig) []string {
	t.Helper()
	entries, err := j.Record()
	if err != nil {
		t.Fatalf("Record() error = %v", err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}
	return names
}

func actionNames(plan jig.Plan) []string {
	var names []string
	for _, a := range plan.Actions {
		names = append(names, a.Name)
	}
	return names
}

func applyPlan(t *testing.T, j *jig.Jig, plan jig.Plan) jig.Results {
	t.Helper()
	results, err := j.Apply(t.Context(), plan, nil)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if err := results.Err(); err != nil {
		t.Fatalf("Apply() results error = %v", err)
	}
	return results
}

func TestRecordIsMissingUntilWritten(t *testing.T) {
	env := jigtest.NewEnv()
	for name, j := range map[string]*jig.Jig{
		"without WithRecord": newJig(t, env, _linux),
		"not written yet":    newJig(t, env, _linux, jig.WithRecord(_recordPath)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := j.Record(); !errors.Is(err, jig.ErrNoRecord) {
				t.Errorf("Record() error = %v, want ErrNoRecord", err)
			}
			if _, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{}); !errors.Is(err, jig.ErrNoRecord) {
				t.Errorf("PlanRemoveRecorded() error = %v, want ErrNoRecord", err)
			}
		})
	}
}

func TestApplyRecordsWhatItInstalls(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)

	if results, _ := applyAll(t, j, m); results.Err() != nil {
		t.Fatal(results.Err())
	}

	entries, err := j.Record()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]jig.RecordEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "gh", "node", "stack", "typescript"}) {
		t.Fatalf("recorded %v", got)
	}
	if gh := byName["gh"]; gh.Kind != jig.KindTool || gh.Version != "2.0.0" || gh.Asset.BinaryName != "gh" || gh.Asset.URL != "https://example.com/gh/v2.0.0/gh_2.0.0.tar.gz" {
		t.Errorf("gh entry = %+v, want the resolved asset at 2.0.0", gh)
	}
	if ts := byName["typescript"]; ts.Kind != "npm" || ts.Version != "5.0.0" || !slices.Equal(ts.Extra.Requires, []string{"node"}) || ts.Extra.Param("version") != "5.0.0" {
		t.Errorf("typescript entry = %+v, want the extra at 5.0.0", ts)
	}
}

func TestSequentialFilteredApplyPreservesSharedSnapshotItems(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := manifestOf(map[string]manifest.Tool{
		"a": archiveTool(env, "a", "2.0.0"),
		"b": archiveTool(env, "b", "2.0.0"),
	})
	stubInstalled(env, filepath.Join(_dirs.Bin, "a"), "a", "1.0.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "b"), "b", "1.0.0")
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}

	applyPlan(t, j, j.Plan(statuses, jig.PlanOptions{Select: jig.Named("a")}))
	applyPlan(t, j, j.Plan(statuses, jig.PlanOptions{Select: jig.Named("b")}))

	entries, err := j.Record()
	if err != nil {
		t.Fatal(err)
	}
	versions := make(map[string]string)
	for _, e := range entries {
		versions[e.Name] = e.Version
	}
	if versions["a"] != "2.0.0" || versions["b"] != "2.0.0" {
		t.Errorf("record versions = %v, want a=2.0.0 b=2.0.0", versions)
	}
}

func TestFilteredAdoptionUsesOnlySelectedStatuses(t *testing.T) {
	for _, tt := range []struct {
		name         string
		selectFilter jig.Filter
		want         []string
	}{
		{"selected", jig.Named("fnm"), []string{"fnm"}},
		{"nil selects all", nil, []string{"fnm", "node"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := jigtest.NewEnv()
			f := newFakes()
			m := &manifest.Manifest{
				Tools:  map[string]manifest.Tool{"fnm": archiveTool(env, "fnm", "1.0.0")},
				Extras: []manifest.Extra{{Kind: "runtime", Name: "node", Requires: []string{"fnm"}}},
			}
			stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")
			f.runtime.installed["node"] = ""
			path := filepath.Join(t.TempDir(), "record.json")
			j := newJig(t, env, _linux, f.option(), jig.WithRecord(path))
			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			applyPlan(t, j, j.Plan(statuses, jig.PlanOptions{Select: tt.selectFilter}))
			if got := recordedNames(t, j); !slices.Equal(got, tt.want) {
				t.Errorf("recorded %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFilteredPlanRemoveDoesNotClobberUnselectedItems(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m1 := extrasManifest(env)
	applyPlan(t, j, j.Plan(mustStatus(t, j, m1), jig.PlanOptions{}))
	stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")

	m2 := extrasManifest(env)
	m2.Tools["fnm"] = archiveTool(env, "fnm", "2.0.0")
	statuses, err := j.Status(t.Context(), m2)
	if err != nil {
		t.Fatal(err)
	}
	applyPlan(t, j, j.Plan(statuses, jig.PlanOptions{Select: jig.Named("fnm")}))

	entries, err := j.Record()
	if err != nil {
		t.Fatal(err)
	}
	versions := make(map[string]string)
	for _, e := range entries {
		versions[e.Name] = e.Version
	}
	if versions["fnm"] != "2.0.0" {
		t.Fatalf("record fnm version = %q, want 2.0.0", versions["fnm"])
	}

	removePlan := j.PlanRemove(statuses, jig.RemoveOptions{Select: jig.Named("gh")})
	if !slices.Contains(actionNames(removePlan), "gh") {
		t.Fatalf("remove plan actions = %v, want gh", actionNames(removePlan))
	}
	applyPlan(t, j, removePlan)

	entries, err = j.Record()
	if err != nil {
		t.Fatal(err)
	}
	versions = make(map[string]string)
	for _, e := range entries {
		versions[e.Name] = e.Version
	}
	if _, exists := versions["gh"]; exists {
		t.Errorf("record still contains removed gh: %v", versions)
	}
	if versions["fnm"] != "2.0.0" {
		t.Errorf("record fnm version = %q, want upgraded 2.0.0 preserved", versions["fnm"])
	}
	for _, name := range []string{"node", "typescript"} {
		if _, exists := versions[name]; !exists {
			t.Errorf("record lost unselected item %q: %v", name, versions)
		}
	}
}

func TestApplyAdoptsItemsFoundInstalled(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	m := extrasManifest(env)
	stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")
	f.runtime.installed["node"] = ""

	for _, tt := range []struct {
		name string
		opts []jig.Option
		want []string
	}{
		{"managed tools", nil, []string{"fnm", "node"}},
		{"tools from PATH", []jig.Option{jig.WithCommandsFromPath()}, []string{"fnm"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "record.json")
			j := newJig(t, env, _linux, append(tt.opts, f.option(), jig.WithRecord(path))...)
			statuses, err := j.Status(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			plan := j.Plan(statuses, jig.PlanOptions{Select: jig.Named("fnm", "node")})
			if !plan.Empty() {
				t.Fatalf("plan = %v, want empty", actionNames(plan))
			}
			applyPlan(t, j, plan)
			if got := recordedNames(t, j); !slices.Equal(got, tt.want) {
				t.Errorf("recorded %v, want %v", got, tt.want)
			}
		})
	}
}

func TestApplyDropsRemovedItemsFromTheRecord(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	if results, _ := applyAll(t, j, m); results.Err() != nil {
		t.Fatal(results.Err())
	}

	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	// stack is gone by the time it is removed: the removal is skipped and
	// it leaves the record all the same.
	delete(f.ext.installed, "stack")
	results := applyPlan(t, j, j.PlanRemove(statuses, jig.RemoveOptions{Select: jig.Named("typescript", "stack")}))
	if !slices.ContainsFunc(results, func(r jig.Result) bool { return r.Action.Name == "stack" && r.Skipped }) {
		t.Errorf("stack removal was not skipped: %+v", results)
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "gh", "node"}) {
		t.Errorf("recorded %v, want fnm, gh and node", got)
	}
}

func TestApplyKeepsTheRecordOfFailedActions(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	f.npm.installErr["typescript"] = errors.New("registry down")

	results, _ := applyAll(t, j, m)
	if results.Err() == nil {
		t.Fatal("Apply() succeeded, want typescript to fail")
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "gh", "node", "stack"}) {
		t.Errorf("recorded %v, want everything but typescript", got)
	}
}

func TestApplyDropsItemsThatAreNotManaged(t *testing.T) {
	env := jigtest.NewEnv()
	notManaged := &removeErrHandler{fakeHandler: newFake("ext"), err: jig.ErrNotManaged}
	j := newJig(t, env, _linux, jig.WithHandlers(notManaged), jig.WithRecord(_recordPath))
	m := &manifest.Manifest{Extras: []manifest.Extra{{Kind: "ext", Name: "stack"}}}
	applyPlan(t, j, j.Plan(mustStatus(t, j, m), jig.PlanOptions{}))

	results, err := j.Apply(t.Context(), j.PlanRemove(mustStatus(t, j, m), jig.RemoveOptions{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(results.Err(), jig.ErrNotManaged) {
		t.Fatalf("results error = %v, want ErrNotManaged", results.Err())
	}
	if got := recordedNames(t, j); len(got) != 0 {
		t.Errorf("recorded %v, want nothing", got)
	}
}

// removeErrHandler fails every removal with err.
type removeErrHandler struct {
	*fakeHandler
	err error
}

func (h *removeErrHandler) Remove(_ context.Context, _ jig.Env, _ manifest.Extra) error { return h.err }

func mustStatus(t *testing.T, j *jig.Jig, m *manifest.Manifest) []jig.Status {
	t.Helper()
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	return statuses
}

func TestPlanRemoveRecordedRemovesRelocatableSDKDirectoryAndSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
	body := []byte("recorded sdk")
	env.Fetcher.Serve("https://example.com/vmtool-2.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"vmtool-sdk/bin/vmtool": {Data: []byte("vmtool 2.0.0"), Mode: 0o755},
	})
	asset := manifest.Asset{URL: "https://example.com/vmtool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "vmtool", SDKDir: "vmtool-sdk", InstallDir: "vmtool", BinaryPath: "bin/vmtool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"vmtool", "--version"}, VerifyPattern: "vmtool {version}"}
	m := manifestOf(map[string]manifest.Tool{"vmtool": tool})

	applyPlan(t, j, j.Plan(mustStatus(t, j, m), jig.PlanOptions{}))
	dest := j.SDKPath(asset)
	binLink := filepath.Join(_dirs.Bin, "vmtool")
	if !env.FS.Exists(dest) || !env.FS.Exists(binLink) {
		t.Fatal("SDK directory or bin symlink was not recorded as installed")
	}

	plan, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	applyPlan(t, j, plan)
	if env.FS.Exists(dest) {
		t.Error("recorded SDK directory still exists")
	}
	if env.FS.Exists(binLink) {
		t.Error("recorded SDK bin symlink still exists")
	}
}

func TestPlanRemoveRecordedRemovesSDKArchiveRootDirectoryAndSymlink(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
	body := []byte("recorded root sdk")
	env.Fetcher.Serve("https://example.com/mytool-1.0.0.zip", body)
	env.Extractor.Register(body, map[string]jigtest.File{
		"mytool":       {Data: []byte("mytool 1.0.0"), Mode: 0o755},
		"package.json": {Data: []byte("{}")},
	})
	asset := manifest.Asset{URL: "https://example.com/mytool-{version}.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "mytool", SDKDir: manifest.ArchiveRoot, InstallDir: "mytool", BinaryPath: "mytool", SymlinkBin: true, SHA256: digest(body)}
	tool := manifest.Tool{Version: "1.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": asset}, VerifyCommand: []string{"mytool", "--version"}, VerifyPattern: "mytool {version}"}
	m := manifestOf(map[string]manifest.Tool{"mytool": tool})

	applyPlan(t, j, j.Plan(mustStatus(t, j, m), jig.PlanOptions{}))
	dest := j.SDKPath(asset)
	binLink := filepath.Join(_dirs.Bin, "mytool")
	otherFile := filepath.Join(_dirs.Base, "other", "keep")
	env.FS.Seed(otherFile, []byte("keep"), 0)

	plan, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	applyPlan(t, j, plan)
	if env.FS.Exists(dest) {
		t.Error("recorded SDK directory still exists")
	}
	if env.FS.Exists(binLink) {
		t.Error("recorded SDK bin symlink still exists")
	}
	if !env.FS.Exists(_dirs.Base) || !env.FS.Exists(otherFile) {
		t.Error("Dirs.Base or sibling tool directory was removed")
	}
}

func TestPlanRemoveRecordedRemovesWhatTheManifestDropped(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	if results, _ := applyAll(t, j, m); results.Err() != nil {
		t.Fatal(results.Err())
	}

	// The next manifest drops gh, and stack with it, and typescript.
	next := extrasManifest(env)
	delete(next.Tools, "gh")
	next.Extras = slices.DeleteFunc(next.Extras, func(e manifest.Extra) bool { return e.Name != "node" })
	plan, err := j.PlanRemoveRecorded(next, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := actionNames(plan); !slices.Equal(got, []string{"typescript", "stack", "gh"}) {
		t.Fatalf("plan = %v, want typescript, then stack before gh", got)
	}
	for _, a := range plan.Actions {
		if a.Op != jig.OpRemove {
			t.Errorf("%s op = %s, want remove", a.Name, a.Op)
		}
	}

	f.ext.calls, f.npm.calls = nil, nil
	applyPlan(t, j, plan)
	for _, path := range []string{"gh", "ghx"} {
		if env.FS.Exists(filepath.Join(_dirs.Bin, path)) {
			t.Errorf("%s was not removed", path)
		}
	}
	if !env.FS.Exists(filepath.Join(_dirs.Bin, "fnm")) {
		t.Error("fnm was removed, but the manifest still declares it")
	}
	if _, ok := f.ext.installed["stack"]; ok {
		t.Error("stack was not removed")
	}
	for _, call := range slices.Concat(f.ext.Calls(), f.npm.Calls()) {
		if strings.HasPrefix(call, "detect") {
			t.Errorf("removal asked the owning tool: %s", call)
		}
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "node"}) {
		t.Errorf("recorded %v, want fnm and node", got)
	}
}

func TestPlanRemoveRecordedWithoutAManifestRemovesEverything(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	if results, _ := applyAll(t, j, extrasManifest(env)); results.Err() != nil {
		t.Fatal(results.Err())
	}

	tests := []struct {
		name string
		opts jig.RemoveOptions
		want []string
	}{
		{"all", jig.RemoveOptions{}, []string{"typescript", "stack", "node", "gh", "fnm"}},
		{"extras", jig.RemoveOptions{Select: jig.Not(jig.OfKind(jig.KindTool))}, []string{"typescript", "stack", "node"}},
		{"named", jig.RemoveOptions{Select: jig.Named("node")}, []string{"node"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := j.PlanRemoveRecorded(nil, tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := actionNames(plan); !slices.Equal(got, tt.want) {
				t.Errorf("plan = %v, want %v", got, tt.want)
			}
		})
	}

	plan, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	applyPlan(t, j, plan)
	if got := recordedNames(t, j); len(got) != 0 {
		t.Errorf("recorded %v after removing everything", got)
	}
	if files := env.FS.Files(_dirs.Bin); len(files) != 0 {
		t.Errorf("bin still holds %v", files)
	}
}

func TestApplyReportsARecordThatCannotBeWritten(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	deps := env.Deps()
	deps.FS = failingWriteFS{FS: env.FS, path: _recordPath + ".jig-new"}
	j, err := jig.New(deps, _dirs, _linux, f.option(), jig.WithRecord(_recordPath))
	if err != nil {
		t.Fatal(err)
	}
	m := extrasManifest(env)

	results, err := j.Apply(t.Context(), j.Plan(mustStatus(t, j, m), jig.PlanOptions{}), nil)
	if err == nil || !errors.Is(err, jig.ErrRecordUpdate) {
		t.Errorf("Apply() error = %v, want ErrRecordUpdate", err)
	}
	if results.Err() != nil || len(results) != 5 {
		t.Errorf("results = %+v, want five successful installs", results)
	}
}

type failingWriteFS struct {
	*jigtest.FS
	path string
}

func (f failingWriteFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if name == f.path {
		return errors.New("disk full")
	}
	return f.FS.WriteFile(name, data, perm)
}

func TestApplyReplacesAnUnreadableRecord(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	env.FS.Seed(_recordPath, []byte("{"), 0o644)
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")

	_, err := j.Apply(t.Context(), j.Plan(mustStatus(t, j, m), jig.PlanOptions{Select: jig.Named("fnm", "gh")}), nil)
	if !errors.Is(err, jig.ErrRecordUpdate) {
		t.Errorf("Apply() error = %v, want ErrRecordUpdate", err)
	}
	if err == nil || !strings.Contains(err.Error(), "replaced unreadable record") {
		t.Errorf("Apply() error = %v, want the record reported as replaced", err)
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "gh"}) {
		t.Errorf("recorded %v, want fnm (found installed) and gh (installed)", got)
	}
	if _, err := j.Apply(t.Context(), j.Plan(mustStatus(t, j, m), jig.PlanOptions{Select: jig.Named()}), nil); err != nil {
		t.Errorf("second Apply() error = %v, want the record repaired", err)
	}
	if got := recordedNames(t, j); !slices.Equal(got, []string{"fnm", "gh"}) {
		t.Errorf("recorded after empty Apply = %v, want fnm and gh", got)
	}
}

func TestStatusRecordedDoesNotProbe(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	entries := []jig.RecordEntry{
		{Name: "fnm", Kind: jig.KindTool, Version: "1.0.0", Asset: m.Tools["fnm"].Platforms["linux_amd64"]},
		{Name: "gh", Kind: jig.KindTool, Version: "v2.0.0", Asset: m.Tools["gh"].Platforms["linux_amd64"]},
		{Name: "node", Kind: "runtime", Version: ""},
		{Name: "typescript", Kind: "npm", Version: "v5.0.0"},
		{Name: "stack", Kind: "ext", Version: ""},
	}
	if err := jigtest.SeedRecord(env.FS, _recordPath, entries); err != nil {
		t.Fatal(err)
	}

	statuses, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	got := stateOf(statuses)
	want := map[string]string{
		"fnm": "ok 1.0.0", "gh": "ok v2.0.0",
		"node": "ok", "typescript": "ok v5.0.0", "stack": "ok",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("states = %v, want %v", got, want)
	}
	if calls := env.Runner.Calls(); len(calls) != 0 {
		t.Errorf("StatusRecorded runner calls = %v, want none", calls)
	}
	for _, calls := range []struct {
		name  string
		calls []string
	}{
		{"npm", f.npm.Calls()}, {"runtime", f.runtime.Calls()}, {"ext", f.ext.Calls()},
	} {
		if len(calls.calls) != 0 {
			t.Errorf("%s Detect calls = %v, want none", calls.name, calls.calls)
		}
	}

	plan := j.Plan(statuses, jig.PlanOptions{Downgrade: jig.OfKind("npm")})
	if !plan.Empty() {
		t.Errorf("plan = %v, want empty", actionNames(plan))
	}
	remove, err := j.PlanRemoveRecorded(&manifest.Manifest{Tools: map[string]manifest.Tool{}}, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if remove.Empty() {
		t.Error("PlanRemoveRecorded plan is empty, want removed entries")
	}
}

func TestStatusRecordedStatesAndErrors(t *testing.T) {
	t.Run("nil manifest", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		if _, err := j.StatusRecorded(nil); err == nil {
			t.Fatal("StatusRecorded(nil) succeeded")
		}
	})

	t.Run("no record", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux)
		if _, err := j.StatusRecorded(&manifest.Manifest{}); !errors.Is(err, jig.ErrNoRecord) {
			t.Errorf("StatusRecorded() error = %v, want ErrNoRecord", err)
		}
	})

	t.Run("record file missing", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		if _, err := j.StatusRecorded(&manifest.Manifest{}); !errors.Is(err, jig.ErrNoRecord) {
			t.Errorf("StatusRecorded() error = %v, want ErrNoRecord", err)
		}
	})

	t.Run("unreadable record", func(t *testing.T) {
		env := jigtest.NewEnv()
		env.FS.Seed(_recordPath, []byte("{"), 0o644)
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		if _, err := j.StatusRecorded(&manifest.Manifest{}); err == nil || errors.Is(err, jig.ErrNoRecord) {
			t.Errorf("StatusRecorded() error = %v, want unreadable record", err)
		}
	})
}

func TestStatusRecordedToolAndExtraStates(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := &manifest.Manifest{
		Tools: map[string]manifest.Tool{
			"match":   archiveTool(env, "match", "1.2.3"),
			"older":   archiveTool(env, "older", "2.0.0"),
			"newer":   archiveTool(env, "newer", "1.0.0"),
			"text":    archiveTool(env, "text", "stable"),
			"missing": archiveTool(env, "missing", "1.0.0"),
			"windows": {Platforms: map[string]manifest.Asset{"darwin_arm64": {BinaryName: "windows"}}},
		},
		Extras: []manifest.Extra{
			{Kind: "runtime", Name: "unsupported-tool", Requires: []string{"windows"}},
			{Kind: "runtime", Name: "missing-tool", Requires: []string{"missing"}},
			{Kind: "runtime", Name: "extra-missing"},
			{Kind: "npm", Name: "unpinned", Params: map[string]string{}},
			{Kind: "npm", Name: "now-pinned", Params: map[string]string{"version": "2.0.0"}},
			{Kind: "npm", Name: "kind-mismatch"},
			{Kind: "ext", Name: "unsupported-extra", Platforms: []string{"windows"}},
		},
	}
	entries := []jig.RecordEntry{
		{Name: "match", Kind: jig.KindTool, Version: "v1.2.3"},
		{Name: "older", Kind: jig.KindTool, Version: "1.0.0"},
		{Name: "newer", Kind: jig.KindTool, Version: "2.0.0"},
		{Name: "text", Kind: jig.KindTool, Version: "beta"},
		{Name: "windows", Kind: jig.KindTool, Version: "1.0.0"},
		{Name: "unpinned", Kind: "npm", Version: ""},
		{Name: "now-pinned", Kind: "npm", Version: ""},
		{Name: "kind-mismatch", Kind: "runtime", Version: "1.0.0"},
	}
	if err := jigtest.SeedRecord(env.FS, _recordPath, entries); err != nil {
		t.Fatal(err)
	}
	statuses, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 13 {
		t.Errorf("StatusRecorded() returned %d statuses, want 13", len(statuses))
	}
	want := map[string]jig.State{
		"match": jig.StateOK, "older": jig.StateOutdated, "newer": jig.StateNewer,
		"text": jig.StateOutdated, "missing": jig.StateMissing, "windows": jig.StateUnsupported,
		"unsupported-tool": jig.StateUnsupported, "missing-tool": jig.StateMissing,
		"extra-missing": jig.StateMissing, "unpinned": jig.StateOK,
		"now-pinned": jig.StateOutdated, "kind-mismatch": jig.StateMissing,
		"unsupported-extra": jig.StateUnsupported,
	}
	for _, s := range statuses {
		if s.State != want[s.Name] {
			t.Errorf("%s state = %s, want %s", s.Name, s.State, want[s.Name])
		}
	}
	if len(env.Runner.Calls()) != 0 {
		t.Errorf("Runner calls = %v, want none", env.Runner.Calls())
	}
	for _, h := range []*fakeHandler{f.npm, f.runtime, f.ext} {
		if calls := h.Calls(); len(calls) != 0 {
			t.Errorf("handler calls = %v, want none", calls)
		}
	}
}

func TestApplyRecordUpdateErrorKinds(t *testing.T) {
	t.Run("context canceled only", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := j.Apply(ctx, jig.Plan{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Apply() error = %v, want context.Canceled", err)
		}
		if errors.Is(err, jig.ErrRecordUpdate) {
			t.Errorf("Apply() error = %v, must not be ErrRecordUpdate", err)
		}
	})
}

func TestStatusRecordedPreservesRecordOnEmptyAndFailedUpgrade(t *testing.T) {
	t.Run("empty plan changed binary name", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		oldAsset := manifest.Asset{URL: "https://example.com/tool.zip", ArchiveFormat: manifest.FormatZip, BinaryName: "old-name", SHA256: digest([]byte("tool"))}
		m := &manifest.Manifest{Tools: map[string]manifest.Tool{"tool": {
			Version: "1.0.0",
			Platforms: map[string]manifest.Asset{"linux_amd64": {
				URL: oldAsset.URL, ArchiveFormat: oldAsset.ArchiveFormat, BinaryName: "new-name", SHA256: oldAsset.SHA256,
			}},
		}}}
		entry := jig.RecordEntry{Name: "tool", Kind: jig.KindTool, Version: "1.0.0", Asset: oldAsset}
		if err := jigtest.SeedRecord(env.FS, _recordPath, []jig.RecordEntry{entry}); err != nil {
			t.Fatal(err)
		}
		before, err := env.FS.ReadFile(_recordPath)
		if err != nil {
			t.Fatal(err)
		}
		statuses, err := j.StatusRecorded(m)
		if err != nil {
			t.Fatal(err)
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		if !plan.Empty() {
			t.Fatalf("empty plan = %+v, want no actions", plan.Actions)
		}
		if _, err := j.Apply(t.Context(), plan, nil); err != nil {
			t.Fatal(err)
		}
		after, err := env.FS.ReadFile(_recordPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("record changed on empty plan:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("failed SDK upgrade", func(t *testing.T) {
		env := jigtest.NewEnv()
		j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
		oldAsset := manifest.Asset{URL: "https://example.com/sdk-1.0.0.zip", ArchiveFormat: manifest.FormatSDK, BinaryName: "sdk", SDKDir: "sdk-old", InstallDir: "sdk", SHA256: digest([]byte("old"))}
		entry := jig.RecordEntry{Name: "sdk", Kind: jig.KindTool, Version: "1.0.0", Asset: oldAsset}
		if err := jigtest.SeedRecord(env.FS, _recordPath, []jig.RecordEntry{entry}); err != nil {
			t.Fatal(err)
		}
		before, err := env.FS.ReadFile(_recordPath)
		if err != nil {
			t.Fatal(err)
		}
		newAsset := oldAsset
		newAsset.URL = "https://example.com/sdk-2.0.0.zip"
		newAsset.InstallDir = "sdk-new"
		newAsset.SHA256 = digest([]byte("new"))
		env.Fetcher.Fail(newAsset.URL, errors.New("download failed"))
		m := manifestOf(map[string]manifest.Tool{"sdk": {
			Version:       "2.0.0",
			Platforms:     map[string]manifest.Asset{"linux_amd64": newAsset},
			VerifyCommand: []string{"sdk", "--version"},
			VerifyPattern: "sdk version {version}",
		}})
		statuses, err := j.StatusRecorded(m)
		if err != nil {
			t.Fatal(err)
		}
		plan := j.Plan(statuses, jig.PlanOptions{})
		if len(plan.Actions) != 1 || plan.Actions[0].Op != jig.OpUpgrade {
			t.Fatalf("plan = %+v, want sdk upgrade", plan.Actions)
		}
		results, err := j.Apply(t.Context(), plan, nil)
		if err != nil {
			t.Fatalf("Apply() error = %v", err)
		}
		if results.Err() == nil {
			t.Fatal("failed SDK upgrade reported success")
		}
		after, err := env.FS.ReadFile(_recordPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("record changed after failed upgrade:\nbefore %s\nafter  %s", before, after)
		}
	})
}

func TestStatusThenApplyPreservesPinnedExtraUnknownVersion(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	extra := manifest.Extra{Kind: "npm", Name: "package", Params: map[string]string{"version": "1.2.3"}}
	m := &manifest.Manifest{Extras: []manifest.Extra{extra}}
	entry := jig.RecordEntry{Name: "package", Kind: "npm", Version: "1.2.3", Extra: extra}
	if err := jigtest.SeedRecord(env.FS, _recordPath, []jig.RecordEntry{entry}); err != nil {
		t.Fatal(err)
	}
	f.npm.installed["package"] = ""

	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != jig.StateOK || statuses[0].Have != "" {
		t.Fatalf("Status() = %+v, want installed with unknown version", statuses)
	}
	if _, err := j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil); err != nil {
		t.Fatal(err)
	}
	entries, err := j.Record()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Version != "1.2.3" {
		t.Errorf("Record() = %+v, want preserved pinned version", entries)
	}

	recorded, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 || recorded[0].State != jig.StateOK {
		t.Errorf("StatusRecorded() = %+v, want StateOK", recorded)
	}
}

func TestStatusRecordedComposesWithPlanOptions(t *testing.T) {
	env := jigtest.NewEnv()
	j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
	m := &manifest.Manifest{
		Tools:  map[string]manifest.Tool{"tool": archiveTool(env, "tool", "2.0.0")},
		Extras: []manifest.Extra{{Kind: "npm", Name: "always", Params: map[string]string{"version": "1.0.0"}, Reinstall: manifest.ReinstallAlways}},
	}
	entries := []jig.RecordEntry{
		{Name: "tool", Kind: jig.KindTool, Version: "3.0.0", Asset: m.Tools["tool"].Platforms["linux_amd64"]},
		{Name: "always", Kind: "npm", Version: "1.0.0", Extra: m.Extras[0]},
	}
	if err := jigtest.SeedRecord(env.FS, _recordPath, entries); err != nil {
		t.Fatal(err)
	}
	statuses, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}

	down := j.Plan(statuses, jig.PlanOptions{Select: jig.Named("tool"), Downgrade: jig.Named("tool")})
	if len(down.Actions) != 1 || down.Actions[0].Name != "tool" || down.Actions[0].Op != jig.OpDowngrade {
		t.Errorf("downgrade plan = %+v, want tool downgrade", down.Actions)
	}

	entries[0].Version = "2.0.0"
	if err := jigtest.SeedRecord(env.FS, _recordPath, entries); err != nil {
		t.Fatal(err)
	}
	statuses, err = j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	forced := j.Plan(statuses, jig.PlanOptions{Force: true})
	wantOps := map[string]jig.Op{"tool": jig.OpReinstall, "always": jig.OpReinstall}
	if len(forced.Actions) != 2 {
		t.Fatalf("force plan = %+v, want two reinstalls", forced.Actions)
	}
	for _, a := range forced.Actions {
		if a.Op != wantOps[a.Name] {
			t.Errorf("%s op = %s, want %s", a.Name, a.Op, wantOps[a.Name])
		}
	}
}

func TestStatusAndStatusRecordedParityAfterApply(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	if results, _ := applyAll(t, j, m); results.Err() != nil {
		t.Fatal(results.Err())
	}
	stubInstalled(env, filepath.Join(_dirs.Bin, "fnm"), "fnm", "1.0.0")
	stubInstalled(env, filepath.Join(_dirs.Bin, "gh"), "gh", "2.0.0")

	status, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(status) != len(recorded) {
		t.Fatalf("status lengths = %d and %d", len(status), len(recorded))
	}
	byName := func(statuses []jig.Status) map[string]jig.Status {
		got := map[string]jig.Status{}
		for _, s := range statuses {
			got[s.Name] = s
		}
		return got
	}
	a, b := byName(status), byName(recorded)
	for name, live := range a {
		rec := b[name]
		if live.Name != rec.Name || live.Kind != rec.Kind || live.State != rec.State || live.Want != rec.Want || live.Have != rec.Have {
			t.Errorf("%s parity mismatch: live=%+v recorded=%+v", name, live, rec)
		}
		if live.Err != nil || rec.Err != nil {
			t.Errorf("%s Err mismatch: live=%v recorded=%v", name, live.Err, rec.Err)
		}
		if !reflect.DeepEqual(live.Tool, rec.Tool) || !reflect.DeepEqual(live.Asset, rec.Asset) || !reflect.DeepEqual(live.Extra, rec.Extra) {
			t.Errorf("%s manifest fields mismatch: live=%+v recorded=%+v", name, live, rec)
		}
	}
}

func TestStatusRecordedWithCommandsFromPath(t *testing.T) {
	env := jigtest.NewEnv()
	f := newFakes()
	j := newJig(t, env, _linux, f.option(), jig.WithCommandsFromPath(), jig.WithRecord(_recordPath))
	m := extrasManifest(env)
	entries := []jig.RecordEntry{
		{Name: "fnm", Kind: jig.KindTool, Version: "1.0.0", Asset: m.Tools["fnm"].Platforms["linux_amd64"]},
		{Name: "gh", Kind: jig.KindTool, Version: "2.0.0", Asset: m.Tools["gh"].Platforms["linux_amd64"]},
		{Name: "node", Kind: "runtime", Version: "", Extra: m.Extras[1]},
		{Name: "typescript", Kind: "npm", Version: "5.0.0", Extra: m.Extras[0]},
		{Name: "stack", Kind: "ext", Version: "", Extra: m.Extras[2]},
	}
	if err := jigtest.SeedRecord(env.FS, _recordPath, entries); err != nil {
		t.Fatal(err)
	}
	statuses, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	if j.Plan(statuses, jig.PlanOptions{}).Empty() == false {
		t.Error("status-recorded plan with WithCommandsFromPath is not empty")
	}
	if len(env.Runner.Calls()) != 0 {
		t.Errorf("Runner calls = %v, want none", env.Runner.Calls())
	}
}

func TestRecordRejectsAnUnreadableFile(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":       "{",
		"unknown format": `{"format": 99, "items": []}`,
	} {
		t.Run(name, func(t *testing.T) {
			env := jigtest.NewEnv()
			env.FS.Seed(_recordPath, []byte(content), 0o644)
			j := newJig(t, env, _linux, jig.WithRecord(_recordPath))
			_, err := j.Record()
			if err == nil || errors.Is(err, jig.ErrNoRecord) {
				t.Errorf("Record() error = %v, want a read error", err)
			}
		})
	}
}
