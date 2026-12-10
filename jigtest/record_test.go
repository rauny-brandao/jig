// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jigtest_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/jigtest"
	"github.com/rauny-brandao/jig/manifest"
)

func TestRecordRoundTripAndConformance(t *testing.T) {
	env := jigtest.NewEnv()
	path := filepath.FromSlash("/records/jig.json")
	entries := []jig.RecordEntry{
		{Name: "tool-b", Kind: jig.KindTool, Version: "2.0.0"},
		{Name: "extra-a", Kind: jig.Kind("npm-global"), Version: "1.0.0", ManagedParents: []string{"fnm"}},
	}
	seededBefore := slices.Clone(entries)
	if err := jigtest.SeedRecord(env.FS, path, entries); err != nil {
		t.Fatal(err)
	}
	got, err := jigtest.ReadRecord(env.FS, path)
	if err != nil {
		t.Fatal(err)
	}
	want := []jig.RecordEntry{
		{Name: "extra-a", Kind: jig.Kind("npm-global"), Version: "1.0.0", ManagedParents: []string{"fnm"}},
		{Name: "tool-b", Kind: jig.KindTool, Version: "2.0.0"},
	}
	if len(got) != 2 {
		t.Errorf("ReadRecord() = %+v, want %+v", got, want)
	} else {
		for i := range want {
			if got[i].Name != want[i].Name || got[i].Kind != want[i].Kind || got[i].Version != want[i].Version || !reflect.DeepEqual(got[i].ManagedParents, want[i].ManagedParents) {
				t.Errorf("ReadRecord()[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	}

	dirs := jig.Dirs{Base: filepath.FromSlash("/jig/base"), Bin: filepath.FromSlash("/jig/bin"), Cache: filepath.FromSlash("/jig/cache")}
	platform := manifest.Platform{OS: "linux", Arch: "amd64"}
	j, err := jig.New(env.Deps(), dirs, platform, jig.WithRecord(path))
	if err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{Tools: map[string]manifest.Tool{
		"tool-b": {Version: "2.0.0", Platforms: map[string]manifest.Asset{"linux_amd64": {BinaryName: "tool-b"}}},
	}}
	statuses, err := j.StatusRecorded(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].State != jig.StateOK {
		t.Errorf("StatusRecorded() = %+v, want ok tool-b", statuses)
	}

	remove, err := j.PlanRemoveRecorded(nil, jig.RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(remove.Actions) != 2 {
		t.Errorf("PlanRemoveRecorded() actions = %v, want 2", remove.Actions)
	}

	_, err = j.Apply(t.Context(), j.Plan(statuses, jig.PlanOptions{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = jigtest.ReadRecord(env.FS, path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(entries, seededBefore) {
		t.Errorf("SeedRecord mutated entries: got %+v, want %+v", entries, seededBefore)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadRecord() after StatusRecorded -> Plan -> Apply = %+v, want unchanged %+v", got, want)
	}
}

func TestRecordRoundTripKeepsNilAndEmptyManagedParentsApart(t *testing.T) {
	env := jigtest.NewEnv()
	path := filepath.FromSlash("/records/parents.json")
	entries := []jig.RecordEntry{
		{Name: "legacy", Kind: jig.Kind("ext")},
		{Name: "external", Kind: jig.Kind("ext"), ManagedParents: []string{}},
	}
	if err := jigtest.SeedRecord(env.FS, path, entries); err != nil {
		t.Fatal(err)
	}
	got, err := jigtest.ReadRecord(env.FS, path)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]jig.RecordEntry{}
	for _, entry := range got {
		byName[entry.Name] = entry
	}
	legacy, ok := byName["legacy"]
	if !ok {
		t.Fatal("round trip is missing legacy entry")
	}
	if legacy.ManagedParents != nil {
		t.Errorf("legacy ManagedParents = %+v, want nil", legacy.ManagedParents)
	}
	if byName["external"].ManagedParents == nil || len(byName["external"].ManagedParents) != 0 {
		t.Errorf("external ManagedParents = %+v, want non-nil empty", byName["external"].ManagedParents)
	}
}

func TestReadRecordMissingInvalidAndEmpty(t *testing.T) {
	env := jigtest.NewEnv()
	path := filepath.FromSlash("/records/missing.json")
	if _, err := jigtest.ReadRecord(env.FS, path); !errors.Is(err, jig.ErrNoRecord) {
		t.Errorf("ReadRecord(missing) error = %v, want ErrNoRecord", err)
	}
	t.Run("empty record", func(t *testing.T) {
		p := filepath.Join(filepath.Dir(path), "empty.json")
		if err := env.FS.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := env.FS.WriteFile(p, []byte(`{"format":1,"items":[]}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := jigtest.ReadRecord(env.FS, p)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || len(got) != 0 {
			t.Errorf("ReadRecord(empty) = %+v, want an empty non-nil slice", got)
		}
	})
	for name, data := range map[string][]byte{
		"invalid JSON": []byte("{"),
		"wrong format": []byte(`{"format":99,"items":[]}`),
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(path, name)
			if err := env.FS.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := env.FS.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := jigtest.ReadRecord(env.FS, p); err == nil {
				t.Fatal("ReadRecord() succeeded, want error")
			}
		})
	}
}

func TestCheckFSExistsLstat(t *testing.T) {
	fsys := jigtest.NewFS()
	if err := jigtest.CheckFSExistsLstat(fsys, filepath.FromSlash("/check")); err != nil {
		t.Fatalf("CheckFSExistsLstat(jigtest.FS) = %v", err)
	}
}

type statExistsFS struct{ *jigtest.FS }

func (f statExistsFS) Exists(path string) bool {
	_, _, ok := f.File(path)
	return ok
}

func TestCheckFSExistsLstatRejectsStatWrapper(t *testing.T) {
	buggy := statExistsFS{FS: jigtest.NewFS()}
	link := filepath.FromSlash("/check/jig-broken-symlink")
	if err := jigtest.CheckFSExistsLstat(buggy, filepath.FromSlash("/check")); err == nil {
		t.Fatal("CheckFSExistsLstat() passed an os.Stat-style wrapper")
	}
	if _, ok := buggy.Link(link); ok {
		t.Errorf("CheckFSExistsLstat() left broken symlink %s behind", link)
	}
}
