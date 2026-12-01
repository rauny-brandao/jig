// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const _manifest = `tools:
  jq:
    version: "1.8.1"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}/jq"
        sha256: "old"
`

func hashOf(_ context.Context, url string) (string, error) { return "new:" + url, nil }

func failingIntegrity(context.Context, string, string) (string, error) {
	return "", errors.New("unexpected npm integrity call")
}

func writeManifest(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, []byte(_manifest), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunUpdatesTheFile(t *testing.T) {
	path := writeManifest(t)
	var stderr bytes.Buffer

	if err := run(t.Context(), []string{"-f", path}, &stderr, hashOf, failingIntegrity); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `sha256: "new:https://example.com/jq/1.8.1/jq"`) {
		t.Errorf("manifest not updated:\n%s", data)
	}
	if !strings.Contains(stderr.String(), "jq/linux_amd64: old -> new:") {
		t.Errorf("stderr = %q", stderr.String())
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 && os.PathSeparator == '/' {
		t.Errorf("permissions changed to %v", info.Mode().Perm())
	}
}

func TestRunCheckReportsWithoutWriting(t *testing.T) {
	path := writeManifest(t)
	var stderr bytes.Buffer

	err := run(t.Context(), []string{"-f", path, "-check"}, &stderr, hashOf, failingIntegrity)

	if !errors.Is(err, errChecksumsDiffer) {
		t.Fatalf("run() error = %v, want errChecksumsDiffer", err)
	}
	if data, _ := os.ReadFile(path); string(data) != _manifest {
		t.Error("-check modified the manifest")
	}
}

func TestRunReportsUpToDate(t *testing.T) {
	path := writeManifest(t)
	same := func(context.Context, string) (string, error) { return "old", nil }
	var stderr bytes.Buffer

	if err := run(t.Context(), []string{"-f", path, "-check"}, &stderr, same, failingIntegrity); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stderr.String(), "up to date") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRunRejectsAMissingFile(t *testing.T) {
	err := run(t.Context(), []string{"-f", filepath.Join(t.TempDir(), "missing.yaml")}, &bytes.Buffer{}, hashOf, failingIntegrity)
	if err == nil {
		t.Fatal("run() succeeded for a missing file")
	}
}

func TestRunBaseSkipsUnchangedEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tools.yaml")
	basePath := filepath.Join(dir, "base.yaml")
	if err := os.WriteFile(path, []byte(_manifest), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(basePath, []byte(_manifest), 0o640); err != nil {
		t.Fatal(err)
	}

	calls := 0
	hash := func(context.Context, string) (string, error) {
		calls++
		return "unexpected", nil
	}
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"-f", path, "-base", basePath}, &stderr, hash, failingIntegrity); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Errorf("hash called %d times for unchanged base", calls)
	}
	if !strings.Contains(stderr.String(), "up to date") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRunNPMGlobalIntegrityEndToEnd(t *testing.T) {
	manifest := `tools:
  jq:
    version: "1.8.1"
    platforms: {}
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
`
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o640); err != nil {
		t.Fatal(err)
	}

	integrity := func(_ context.Context, pkg, version string) (string, error) {
		return "sha512-" + pkg + "@" + version, nil
	}
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"-f", path}, &stderr, hashOf, integrity); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `integrity: "sha512-typescript@5.9.3"`) {
		t.Errorf("manifest not updated:\n%s", data)
	}
	if !strings.Contains(stderr.String(), "typescript/npm-global: (none) -> sha512-typescript@5.9.3") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRunNPMFalseSkipsIntegrity(t *testing.T) {
	manifest := `extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
`
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o640); err != nil {
		t.Fatal(err)
	}

	called := false
	integrity := func(context.Context, string, string) (string, error) {
		called = true
		return "sha512-unexpected", nil
	}
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"-f", path, "-npm=false"}, &stderr, hashOf, integrity); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Error("-npm=false called the npm integrity resolver")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != manifest {
		t.Errorf("-npm=false modified extras:\n%s", data)
	}
}

func TestRunNPMRegistryReachesResolver(t *testing.T) {
	manifest := `extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
`
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o640); err != nil {
		t.Fatal(err)
	}

	var gotRegistry string
	integrity := func(ctx context.Context, pkg, version string) (string, error) {
		gotRegistry, _ = ctx.Value(npmRegistryContextKey{}).(string)
		return "sha512-" + pkg + "@" + version, nil
	}
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"-f", path, "-npm-registry", "https://registry.example.test"}, &stderr, hashOf, integrity); err != nil {
		t.Fatal(err)
	}
	if gotRegistry != "https://registry.example.test" {
		t.Errorf("npm registry = %q", gotRegistry)
	}
}

func TestRunRejectsEmptyToolSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(path, []byte(_manifest), 0o640); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), []string{"-f", path, "-tool", " , "}, &bytes.Buffer{}, hashOf, failingIntegrity)
	if err == nil || !strings.Contains(err.Error(), "-tool") {
		t.Fatalf("run() error = %v, want clear -tool error", err)
	}
}

func TestRunBaseCheckDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tools.yaml")
	basePath := filepath.Join(dir, "base.yaml")
	base := `tools:
  jq:
    version: "1.7.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}/jq"
        sha256: "old"
`
	if err := os.WriteFile(path, []byte(_manifest), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(basePath, []byte(base), 0o640); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	err := run(t.Context(), []string{"-f", path, "-base", basePath, "-check"}, &stderr, hashOf, failingIntegrity)
	if !errors.Is(err, errChecksumsDiffer) {
		t.Fatalf("run() error = %v, want errChecksumsDiffer", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != _manifest {
		t.Error("-base -check modified the manifest")
	}
}
