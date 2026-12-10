// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jig_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/host"
	"github.com/rauny-brandao/jig/kinds"
	"github.com/rauny-brandao/jig/manifest"
)

// TestEndToEnd installs the example manifest for real, then removes it: it
// downloads and verifies release assets, unpacks them, runs the installed
// binaries, and installs and removes extras through gh, uv, fnm and npm. The
// JDK is left out because it is a large download. Every tool's data
// directory is redirected into a temporary directory, so nothing outside it
// changes. It needs network access (and, for the gh extension, gh being
// logged in or GH_TOKEN), so it only runs when JIG_E2E=1.
func TestEndToEnd(t *testing.T) {
	if os.Getenv("JIG_E2E") != "1" {
		t.Skip("set JIG_E2E=1 to download, install and remove the example tools")
	}
	root := t.TempDir()
	isolate(t, root)

	data, err := os.ReadFile(filepath.Join("examples", "tools.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := jig.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	dirs := jig.Dirs{Base: root, Bin: filepath.Join(root, "bin"), Cache: filepath.Join(root, "cache"), Home: root}
	platform := manifest.Current()
	j, err := jig.New(host.Deps(), dirs, platform,
		jig.WithHandlers(kinds.Defaults()...),
		jig.WithRecord(filepath.Join(root, "record.json")),
		jig.WithRetry(jig.RetryPolicy{Attempts: 3, BaseDelay: time.Second}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Validate(m); err != nil {
		t.Fatalf("example manifest is invalid: %v", err)
	}
	// The JDK is a large download, so it only runs with JIG_E2E_JDK=1.
	skipped := "temurin:25"
	if os.Getenv("JIG_E2E_JDK") == "1" {
		skipped = ""
	}
	selected := func(s jig.Status) bool { return s.Name != skipped }

	before := status(t, j, m)
	results, err := j.Apply(t.Context(), j.Plan(before, jig.PlanOptions{Select: selected}), func(e jig.Event) {
		if e.Type == jig.EventRetrying {
			t.Logf("%s %s %s attempt=%d/%d err=%v", e.Type, e.Action.Op, e.Action.Name, e.Attempt, e.MaxAttempts, e.Err)
		} else {
			t.Logf("%s %s %s", e.Type, e.Action.Op, e.Action.Name)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := results.Err(); err != nil {
		t.Fatalf("install failed: %v", err)
	}

	installed := status(t, j, m)
	for _, s := range installed {
		if s.Name == skipped || s.State == jig.StateUnsupported {
			continue
		}
		if s.State != jig.StateOK {
			t.Errorf("%s after install: %s (have %q, want %q, err %v)", s.Name, s.State, s.Have, s.Want, s.Err)
		}
		t.Logf("%-10s %-12s %s", s.Name, s.Kind, s.Have)
	}
	if !j.Plan(installed, jig.PlanOptions{Select: selected}).Empty() {
		t.Error("a second install plan is not empty")
	}

	uvx := filepath.Join(dirs.Bin, executable(platform, "uvx"))
	if err := os.Remove(uvx); err != nil {
		t.Fatalf("delete uv extra %s: %v", uvx, err)
	}
	withMissingUVX := status(t, j, m)
	uvStatus, uvKindExtraInstalled := jig.Status{}, false
	for _, s := range withMissingUVX {
		if s.Name == "uv" {
			uvStatus = s
		}
		if s.Kind == jig.Kind("uv-tool") && s.State.Installed() {
			uvKindExtraInstalled = true
		}
	}
	if uvStatus.State != jig.StateIncomplete {
		t.Errorf("uv after deleting uvx: %s (missing %v), want incomplete", uvStatus.State, uvStatus.MissingPaths)
	}
	if !uvKindExtraInstalled {
		t.Error("uv-kind extra is not still installed after deleting uvx")
	}
	reinstall := j.Plan(withMissingUVX, jig.PlanOptions{Select: selected})
	remove(t, j, reinstall)
	if _, err := os.Stat(uvx); err != nil {
		t.Errorf("uvx was not restored: %v", err)
	}
	repaired := status(t, j, m)
	for _, s := range repaired {
		if s.Name == "uv" {
			if s.State != jig.StateOK || s.MissingPaths != nil {
				t.Errorf("uv after reinstall = %s (missing %v), want ok with nil MissingPaths", s.State, s.MissingPaths)
			}
		}
		if s.Kind == jig.Kind("uv-tool") && !s.State.Installed() {
			t.Errorf("uv-kind extra %s is not installed after uvx reinstall: %s", s.Name, s.State)
		}
	}

	if _, err := os.Stat(filepath.Join(dirs.Bin, executable(platform, "cowsay"))); err != nil {
		t.Errorf("uv tool executable not in the bin directory: %v", err)
	}

	recordData, err := os.ReadFile(filepath.Join(root, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Format int                          `json:"format"`
		Items  []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(recordData, &record); err != nil {
		t.Fatal(err)
	}
	if record.Format != 1 {
		t.Errorf("e2e record format = %d, want 1", record.Format)
	}
	branchFound, ghFound := false, false
	for _, item := range record.Items {
		var name string
		if err := json.Unmarshal(item["name"], &name); err != nil {
			t.Fatalf("decode e2e record item name: %v", err)
		}
		switch name {
		case "branch":
			branchFound = true
			raw, ok := item["managed_parents"]
			if !ok {
				t.Error("recorded gh extension branch has no managed_parents")
				continue
			}
			var parents []string
			if err := json.Unmarshal(raw, &parents); err != nil {
				t.Fatalf("decode branch managed_parents: %v", err)
			}
			if len(parents) != 1 || parents[0] != "gh" {
				t.Errorf("branch managed_parents = %v, want [gh]", parents)
			}
		case "gh":
			ghFound = true
			if _, ok := item["managed_parents"]; ok {
				t.Error("tool entry gh unexpectedly has managed_parents")
			}
		}
	}
	if !branchFound {
		t.Error("record does not contain the gh extension branch entry")
	}
	if !ghFound {
		t.Error("record does not contain the gh tool entry")
	}

	// Extras are removed from the record, without the manifest, and checked
	// while the tools that detect them are still installed, so an extra that
	// comes back is noticed.
	remove(t, j, planRemoveRecorded(t, j, jig.RemoveOptions{Select: jig.Not(jig.OfKind(jig.KindTool))}))
	for _, s := range status(t, j, m) {
		if s.Kind != jig.KindTool && s.State.Installed() {
			t.Errorf("%s still installed after removal", s.Name)
		}
	}

	remove(t, j, planRemoveRecorded(t, j, jig.RemoveOptions{}))
	for _, s := range status(t, j, m) {
		if s.State.Installed() {
			t.Errorf("%s still installed after removal", s.Name)
		}
	}
	if left, err := j.Record(); err != nil || len(left) != 0 {
		t.Errorf("record after removing everything = %v, %v; want it empty", left, err)
	}
}

func planRemoveRecorded(t *testing.T, j *jig.Jig, opts jig.RemoveOptions) jig.Plan {
	t.Helper()
	plan, err := j.PlanRemoveRecorded(nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func remove(t *testing.T, j *jig.Jig, plan jig.Plan) {
	t.Helper()
	results, err := j.Apply(t.Context(), plan, func(e jig.Event) {
		if e.Type == jig.EventRetrying {
			t.Logf("%s %s %s attempt=%d/%d err=%v", e.Type, e.Action.Op, e.Action.Name, e.Attempt, e.MaxAttempts, e.Err)
		} else {
			t.Logf("%s %s %s", e.Type, e.Action.Op, e.Action.Name)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := results.Err(); err != nil {
		t.Fatalf("removal failed: %v", err)
	}
}

func status(t *testing.T, j *jig.Jig, m *manifest.Manifest) []jig.Status {
	t.Helper()
	statuses, err := j.Status(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	return statuses
}

// isolate points every tool's data directory into root.
func isolate(t *testing.T, root string) {
	t.Helper()
	for key, dir := range map[string]string{
		"XDG_DATA_HOME":          "data",     // gh extensions
		"UV_TOOL_DIR":            "uv-tools", // uv tool environments
		"UV_CACHE_DIR":           "uv-cache",
		"UV_PYTHON_INSTALL_DIR":  "uv-python",
		"FNM_DIR":                "fnm", // Node.js runtimes and their global packages
		"COURSIER_CACHE":         "coursier/v1",
		"COURSIER_ARCHIVE_CACHE": "coursier/arc",
		"COURSIER_JVM_CACHE":     "coursier/jvm",
	} {
		t.Setenv(key, filepath.Join(root, dir))
	}
}

func executable(p manifest.Platform, name string) string {
	if p.OS == "windows" {
		return name + ".exe"
	}
	return name
}
