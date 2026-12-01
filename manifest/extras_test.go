// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package manifest_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/rauny-brandao/jig/manifest"
)

func withExtras(extras ...manifest.Extra) *manifest.Manifest {
	return &manifest.Manifest{
		Tools:  map[string]manifest.Tool{"fnm": validTool(), "gh": validTool()},
		Extras: extras,
	}
}

func TestOrderPutsRequirementsFirst(t *testing.T) {
	m := withExtras(
		manifest.Extra{Kind: "npm-global", Name: "typescript", Requires: []string{"node"}},
		manifest.Extra{Kind: "gh-extension", Name: "stack", Requires: []string{"gh"}},
		manifest.Extra{Kind: "node-runtime", Name: "node", Requires: []string{"fnm"}},
	)

	order, err := m.Order()
	if err != nil {
		t.Fatalf("Order() error = %v", err)
	}
	want := []string{"fnm", "gh", "stack", "node", "typescript"}
	if !slices.Equal(order, want) {
		t.Errorf("Order() = %v, want %v", order, want)
	}
}

func TestValidateExtras(t *testing.T) {
	tests := []struct {
		name   string
		extras []manifest.Extra
		want   string
	}{
		{"missing name", []manifest.Extra{{Kind: "k"}}, "extras[0]: name is required"},
		{"missing kind", []manifest.Extra{{Name: "x"}}, "kind is required"},
		{"name used by a tool", []manifest.Extra{{Kind: "k", Name: "gh"}}, "already used"},
		{"duplicate extra", []manifest.Extra{{Kind: "k", Name: "x"}, {Kind: "k", Name: "x"}}, "already used"},
		{"bad reinstall", []manifest.Extra{{Kind: "k", Name: "x", Reinstall: "sometimes"}}, "reinstall must be"},
		{"self requirement", []manifest.Extra{{Kind: "k", Name: "x", Requires: []string{"x"}}}, "cannot require itself"},
		{"bad platform key", []manifest.Extra{{Kind: "k", Name: "x", Platforms: []string{"darwin_"}}}, "invalid platform key"},
		{"unknown requirement", []manifest.Extra{{Kind: "k", Name: "x", Requires: []string{"nope"}}}, `requires unknown item "nope"`},
		{"cycle", []manifest.Extra{
			{Kind: "k", Name: "a", Requires: []string{"b"}},
			{Kind: "k", Name: "b", Requires: []string{"a"}},
		}, "cycle among a, b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := withExtras(tt.extras...).Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestValidateAcceptsExtras(t *testing.T) {
	m := withExtras(
		manifest.Extra{Kind: "node-runtime", Name: "node", Requires: []string{"fnm"}, Platforms: []string{"darwin", "linux_amd64"}},
		manifest.Extra{Kind: "uv-tool", Name: "app", Reinstall: manifest.ReinstallAlways},
	)
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestExtraAppliesTo(t *testing.T) {
	e := manifest.Extra{Platforms: []string{"darwin", "linux_arm64"}}
	for p, want := range map[manifest.Platform]bool{
		{OS: "darwin", Arch: "amd64"}:  true,
		{OS: "linux", Arch: "arm64"}:   true,
		{OS: "linux", Arch: "amd64"}:   false,
		{OS: "windows", Arch: "amd64"}: false,
	} {
		if got := e.AppliesTo(p); got != want {
			t.Errorf("AppliesTo(%s) = %v, want %v", p.Key(), got, want)
		}
	}
	if !(manifest.Extra{}).AppliesTo(manifest.Platform{OS: "plan9", Arch: "386"}) {
		t.Error("an extra without platforms must apply everywhere")
	}
}

func TestExtraLookup(t *testing.T) {
	m := withExtras(manifest.Extra{Kind: "k", Name: "x", Params: map[string]string{"repo": "a/b"}})
	e, ok := m.Extra("x")
	if !ok || e.Param("repo") != "a/b" || e.Param("missing") != "" {
		t.Errorf("Extra(x) = %+v, %v", e, ok)
	}
	if _, ok := m.Extra("y"); ok {
		t.Error("Extra(y) found a missing extra")
	}
}

func TestExtrasOfKind(t *testing.T) {
	m := withExtras(
		manifest.Extra{Kind: manifest.KindGhExtension, Name: "stack", Requires: []string{"gh"}, Params: map[string]string{"k": "a/b"}},
		manifest.Extra{Kind: manifest.KindNPMGlobal, Name: "typescript", Params: map[string]string{"version": "5.0.0"}},
	)
	got := m.ExtrasOfKind(manifest.KindGhExtension)
	if len(got) != 1 {
		t.Fatalf("ExtrasOfKind() = %+v, want 1", got)
	}
	if got[0].Name != "stack" {
		t.Errorf("ExtrasOfKind() = %+v", got)
	}
	if got := m.ExtrasOfKind(); len(got) != 0 {
		t.Errorf("ExtrasOfKind() with no kinds = %+v, want empty", got)
	}
	if got := m.ExtrasOfKind(manifest.KindGhExtension, manifest.KindNPMGlobal); len(got) != 2 {
		t.Errorf("ExtrasOfKind(multiple) = %+v", got)
	}
	got[0].Params["k"] = "mutated"
	got[0].Requires[0] = "mutated"
	if m.Extras[0].Params["k"] != "a/b" || m.Extras[0].Requires[0] != "gh" {
		t.Error("ExtrasOfKind shared extra reference fields")
	}
	var nilManifest *manifest.Manifest
	if got := nilManifest.ExtrasOfKind(manifest.KindGhExtension); got != nil {
		t.Errorf("nil ExtrasOfKind() = %+v", got)
	}
}

func TestExtrasWithRequirements(t *testing.T) {
	m := withExtras(
		manifest.Extra{Kind: manifest.KindNodeRuntime, Name: "node", Requires: []string{"fnm"}, Params: map[string]string{"channel": "lts"}},
		manifest.Extra{Kind: manifest.KindNPMGlobal, Name: "typescript", Requires: []string{"node"}},
		manifest.Extra{Kind: manifest.KindGhExtension, Name: "stack", Requires: []string{"gh"}},
	)

	got := m.ExtrasWithRequirements(manifest.KindNPMGlobal)
	if got.Tools == nil {
		t.Fatal("ExtrasWithRequirements returned nil Tools")
	}
	if _, ok := got.Tools["fnm"]; !ok {
		t.Errorf("npm tools = %v, want fnm", got.Tools)
	}
	if len(got.Extras) < 2 {
		t.Fatalf("ExtrasWithRequirements returned %d extras, want at least 2", len(got.Extras))
	}
	if gotNames := []string{got.Extras[0].Name, got.Extras[1].Name}; !slices.Equal(gotNames, []string{"node", "typescript"}) {
		t.Errorf("npm extras = %v, want node,typescript", gotNames)
	}

	all := m.ExtrasWithRequirements()
	if len(all.Extras) != len(m.Extras) || len(all.Tools) != 2 {
		t.Errorf("empty kinds result = %+v", all)
	}

	transitive := withExtras(
		manifest.Extra{Kind: "runtime", Name: "node", Requires: []string{"fnm"}},
		manifest.Extra{Kind: "package", Name: "child", Requires: []string{"node"}},
		manifest.Extra{Kind: "package", Name: "leaf", Requires: []string{"child"}},
	).ExtrasWithRequirements("package")
	if len(transitive.Extras) != 3 || len(transitive.Tools) != 1 {
		t.Errorf("transitive result = %+v", transitive)
	}

	cyclic := &manifest.Manifest{Tools: map[string]manifest.Tool{"fnm": validTool()}, Extras: []manifest.Extra{
		{Kind: "a", Name: "a", Requires: []string{"b"}},
		{Kind: "b", Name: "b", Requires: []string{"a", "fnm"}},
	}}
	closed := cyclic.ExtrasWithRequirements("a")
	if len(closed.Extras) != 2 || len(closed.Tools) != 1 {
		t.Errorf("cyclic result = %+v", closed)
	}

	got.Extras[0].Params["changed"] = "true"
	got.Extras[0].Requires[0] = "mutated"
	fnm := got.Tools["fnm"]
	fnm.VerifyCommand[0] = "mutated"
	fnm.Platforms["linux_amd64"] = manifest.Asset{BinaryName: "mutated"}
	got.Tools["fnm"] = fnm
	if node, ok := m.Extra("node"); ok {
		if _, changed := node.Params["changed"]; changed {
			t.Error("ExtrasWithRequirements shared extra params")
		}
		if len(node.Requires) > 0 && node.Requires[0] == "mutated" {
			t.Error("ExtrasWithRequirements shared extra requires")
		}
	}
	originalFNM := m.Tools["fnm"]
	if len(originalFNM.VerifyCommand) == 0 || originalFNM.VerifyCommand[0] == "mutated" {
		t.Error("ExtrasWithRequirements shared tool verify command")
	}
	if originalAsset, ok := originalFNM.Platforms["linux_amd64"]; ok && originalAsset.BinaryName == "mutated" {
		t.Error("ExtrasWithRequirements shared tool platform asset")
	}

	var nilManifest *manifest.Manifest
	if got := nilManifest.ExtrasWithRequirements(); got == nil || got.Tools == nil || len(got.Extras) != 0 {
		t.Errorf("nil ExtrasWithRequirements() = %+v", got)
	}
}

func TestPrune(t *testing.T) {
	m := &manifest.Manifest{Tools: map[string]manifest.Tool{"fnm": validTool(), "gh": validTool()}, Extras: []manifest.Extra{
		{Kind: "runtime", Name: "node", Requires: []string{"fnm"}},
		{Kind: "package", Name: "typescript", Requires: []string{"node"}},
		{Kind: "ext", Name: "stack", Requires: []string{"gh"}},
	}}

	nilPredicates := m.Prune(nil, nil)
	if nilPredicates.Tools == nil || len(nilPredicates.Tools) != 2 || len(nilPredicates.Extras) != 3 {
		t.Errorf("nil predicates prune = %+v", nilPredicates)
	}

	droppedTool := m.Prune(func(name string) bool { return name == "gh" }, nil)
	if len(droppedTool.Tools) != 1 || len(droppedTool.Extras) != 1 || droppedTool.Extras[0].Name != "stack" {
		t.Errorf("dropped tool prune = %+v", droppedTool)
	}

	droppedExtra := m.Prune(nil, func(e manifest.Extra) bool { return e.Name != "node" })
	if len(droppedExtra.Extras) != 1 || droppedExtra.Extras[0].Name != "stack" {
		t.Errorf("dropped extra prune = %+v", droppedExtra)
	}

	valid := m.Prune(func(name string) bool { return name == "fnm" }, func(e manifest.Extra) bool { return e.Name == "typescript" || e.Name == "node" })
	if len(valid.Tools) != 1 || len(valid.Extras) != 2 {
		t.Errorf("valid prune = %+v", valid)
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("pruned manifest invalid: %v", err)
	}
	if valid.Tools == nil {
		t.Error("pruned Tools is nil")
	}

	var nilManifest *manifest.Manifest
	pruned := nilManifest.Prune(nil, nil)
	if pruned == nil || pruned.Tools == nil || len(pruned.Extras) != 0 {
		t.Errorf("nil Prune() = %+v", pruned)
	}
}

func TestDependents(t *testing.T) {
	m := &manifest.Manifest{Tools: map[string]manifest.Tool{"fnm": validTool()}, Extras: []manifest.Extra{
		{Kind: "runtime", Name: "node", Requires: []string{"fnm"}},
		{Kind: "package", Name: "typescript", Requires: []string{"node"}},
		{Kind: "package", Name: "eslint", Requires: []string{"typescript"}},
	}}
	got := m.Dependents("fnm")
	wantNames := []string{"node", "typescript", "eslint"}
	gotNames := make([]string, len(got))
	for i, e := range got {
		gotNames[i] = e.Name
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("Dependents(fnm) = %v, want %v", gotNames, wantNames)
	}
	if got := m.Dependents("missing"); len(got) != 0 {
		t.Errorf("Dependents(missing) = %+v", got)
	}

	cyclic := &manifest.Manifest{Extras: []manifest.Extra{
		{Kind: "a", Name: "a", Requires: []string{"b"}},
		{Kind: "b", Name: "b", Requires: []string{"a"}},
	}}
	if got := cyclic.Dependents("a"); len(got) != 1 || got[0].Name != "b" {
		t.Errorf("cyclic Dependents(a) = %+v, want [b]", got)
	}

	var nilManifest *manifest.Manifest
	if got := nilManifest.Dependents("a"); got != nil {
		t.Errorf("nil Dependents() = %+v, want nil", got)
	}
}

func TestParentTool(t *testing.T) {
	m := &manifest.Manifest{Tools: map[string]manifest.Tool{"fnm": validTool(), "gh": validTool()}, Extras: []manifest.Extra{
		{Kind: manifest.KindNodeRuntime, Name: "node", Requires: []string{"fnm"}},
		{Kind: manifest.KindNPMGlobal, Name: "typescript", Requires: []string{"node"}},
	}}
	for _, tt := range []struct {
		name, want string
		ok         bool
	}{
		{"fnm", "fnm", true}, {"node", "fnm", true}, {"typescript", "fnm", true},
		{"gh", "gh", true}, {"missing", "", false},
	} {
		got, ok := m.ParentTool(tt.name)
		if got != tt.want || ok != tt.ok {
			t.Errorf("ParentTool(%q) = %q,%v, want %q,%v", tt.name, got, ok, tt.want, tt.ok)
		}
	}

	cycle := &manifest.Manifest{Extras: []manifest.Extra{{Kind: "a", Name: "a", Requires: []string{"b"}}, {Kind: "b", Name: "b", Requires: []string{"a"}}}}
	if got, ok := cycle.ParentTool("a"); got != "" || ok {
		t.Errorf("cyclic ParentTool = %q,%v", got, ok)
	}

	var nilManifest *manifest.Manifest
	if got, ok := nilManifest.ParentTool("a"); got != "" || ok {
		t.Errorf("nil ParentTool() = %q,%v, want empty,false", got, ok)
	}
}
