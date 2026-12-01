// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package checksums_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rauny-brandao/jig/checksums"
)

const _input = `# Pinned tools.
tools:
  gh:
    version: "2.1.0" # bumped by a bot
    platforms:
      linux_amd64:
        url: "https://example.com/gh/{version}/linux.tar.gz"
        archive_format: tar.gz
        binary_name: gh
        sha256: "stale"
      darwin_arm64:
        url: "https://example.com/gh/{version}/darwin.zip"
        archive_format: zip
        binary_name: gh
    verify_command: ["gh", "version"]
  jq:
    version: "1.8.1"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}/jq"
        archive_format: binary
        binary_name: jq
        sha256: "SUM(https://example.com/jq/1.8.1/jq)"
extras:
  - kind: anything
`

// fakeHash returns a predictable "checksum" naming the URL it was asked for.
func fakeHash(_ context.Context, url string) (string, error) {
	return "SUM(" + url + ")", nil
}

func TestUpdateRewritesChangedChecksums(t *testing.T) {
	out, changes, err := checksums.Update(t.Context(), []byte(_input), fakeHash, checksums.Options{})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	var got []string
	for _, c := range changes {
		got = append(got, c.Tool+"/"+c.Platform+": "+c.Old+" -> "+c.New)
	}
	want := []string{
		"gh/linux_amd64: stale -> SUM(https://example.com/gh/2.1.0/linux.tar.gz)",
		"gh/darwin_arm64:  -> SUM(https://example.com/gh/2.1.0/darwin.zip)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	text := string(out)
	for _, keep := range []string{"# Pinned tools.", "# bumped by a bot", "kind: anything", `url: "https://example.com/gh/{version}/linux.tar.gz"`} {
		if !strings.Contains(text, keep) {
			t.Errorf("output lost %q:\n%s", keep, text)
		}
	}
	for _, sum := range []string{
		`sha256: "SUM(https://example.com/gh/2.1.0/linux.tar.gz)"`,
		`sha256: "SUM(https://example.com/gh/2.1.0/darwin.zip)"`,
	} {
		if !strings.Contains(text, sum) {
			t.Errorf("output missing %s:\n%s", sum, text)
		}
	}
}

func TestUpdateLeavesAnUpToDateDocumentUntouched(t *testing.T) {
	input := []byte("tools:\n  jq:\n    version: '1'\n    platforms:\n      linux_amd64: {url: u, sha256: 'SUM(u)'}\n")

	out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 || string(out) != string(input) {
		t.Errorf("changes = %v, output changed = %v", changes, string(out) != string(input))
	}
}

func TestUpdateOnlyHashesSelectedTools(t *testing.T) {
	var mu sync.Mutex
	var hashed []string
	hash := func(ctx context.Context, url string) (string, error) {
		mu.Lock()
		hashed = append(hashed, url)
		mu.Unlock()
		return fakeHash(ctx, url)
	}

	_, _, err := checksums.Update(t.Context(), []byte(_input), hash, checksums.Options{Tools: []string{"jq"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hashed, []string{"https://example.com/jq/1.8.1/jq"}) {
		t.Errorf("hashed %v, want only jq", hashed)
	}
}

func TestUpdateReportsDownloadFailures(t *testing.T) {
	hash := func(_ context.Context, url string) (string, error) {
		if strings.Contains(url, "darwin") {
			return "", errors.New("HTTP 404")
		}
		return "x", nil
	}

	_, _, err := checksums.Update(t.Context(), []byte(_input), hash, checksums.Options{Parallelism: 1})
	if err == nil || !strings.Contains(err.Error(), "gh/darwin_arm64") || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("Update() error = %v, want the failing asset named", err)
	}
}

func TestUpdateRejectsDocumentsWithoutTools(t *testing.T) {
	for _, input := range []string{"", "other: true\n", "tools: [\n", "tools: []\n", "extras: {}\n", "[]\n"} {
		if _, _, err := checksums.Update(t.Context(), []byte(input), fakeHash, checksums.Options{}); err == nil {
			t.Errorf("Update(%q) succeeded, want error", input)
		}
	}
}

func TestUpdateAcceptsExtrasOnlyManifest(t *testing.T) {
	input := []byte(`extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
`)
	out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{
		Integrity: func(context.Context, string, string) (string, error) { return "sha512-typescript", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || !strings.Contains(string(out), `integrity: "sha512-typescript"`) {
		t.Errorf("changes = %v, output:\n%s", changes, out)
	}
}

func TestUpdateWithRealDigests(t *testing.T) {
	sha := func(_ context.Context, url string) (string, error) {
		sum := sha256.Sum256([]byte(url))
		return hex.EncodeToString(sum[:]), nil
	}
	out, changes, err := checksums.Update(t.Context(), []byte(_input), sha, checksums.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 3 {
		t.Fatalf("changes = %d, want 3", len(changes))
	}
	if !strings.Contains(string(out), changes[0].New) {
		t.Error("digest not written")
	}
}

func TestUpdateNPMGlobalIntegrity(t *testing.T) {
	base := `tools:
  jq:
    version: "1.0.0"
    platforms: {}
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
    integrity: "old"
  - kind: npm-global
    name: unversioned
    integrity: "leave-me"
  - kind: uv-tool
    name: cowsay
    version: "5.0.0"
`

	t.Run("adds or updates version-pinned extras", func(t *testing.T) {
		var mu sync.Mutex
		var calls [][2]string
		integrity := func(_ context.Context, pkg, version string) (string, error) {
			mu.Lock()
			calls = append(calls, [2]string{pkg, version})
			mu.Unlock()
			return "sha512-" + pkg + "@" + version, nil
		}
		out, changes, err := checksums.Update(t.Context(), []byte(base), fakeHash, checksums.Options{Integrity: integrity})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 {
			t.Fatalf("changes = %d, want 1", len(changes))
		}
		change := changes[0]
		if change.Tool != "typescript" || change.Platform != "npm-global" || change.Field != "integrity" {
			t.Errorf("change = %+v", change)
		}
		if change.URL != "typescript@5.9.3" || change.Old != "old" {
			t.Errorf("change = %+v", change)
		}
		if !strings.Contains(string(out), `integrity: "sha512-typescript@5.9.3"`) {
			t.Errorf("integrity not written:\n%s", out)
		}
		if !strings.Contains(string(out), `integrity: "leave-me"`) {
			t.Errorf("unversioned extra changed:\n%s", out)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(calls, [][2]string{{"typescript", "5.9.3"}}) {
			t.Errorf("integrity calls = %v", calls)
		}
	})

	t.Run("missing integrity is added", func(t *testing.T) {
		input := []byte(`tools:
  jq:
    version: "1.0.0"
    platforms: {}
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
`)
		out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{
			Integrity: func(context.Context, string, string) (string, error) { return "sha512-new", nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 || !strings.Contains(string(out), `integrity: "sha512-new"`) {
			t.Errorf("changes = %v, output:\n%s", changes, out)
		}
	})

	t.Run("unchanged exact input is untouched", func(t *testing.T) {
		input := []byte("tools:\n  jq: {version: '1.0.0', platforms: {}}\nextras:\n  - kind: npm-global\n    name: '@scope/pkg'\n    version: '1.2.3'\n    integrity: 'sha512-same' # keep\n")
		out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{
			Integrity: func(context.Context, string, string) (string, error) { return "sha512-same", nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 0 || string(out) != string(input) {
			t.Errorf("changes = %v, output changed = %v", changes, string(out) != string(input))
		}
	})

	t.Run("nil integrity leaves extras untouched", func(t *testing.T) {
		input := []byte(base)
		out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 0 || string(out) != string(input) {
			t.Errorf("changes = %v, output changed = %v", changes, string(out) != string(input))
		}
	})

	t.Run("unversioned leading-v and non-npm extras are skipped", func(t *testing.T) {
		input := []byte(`tools:
  jq:
    version: "1.0.0"
    platforms: {}
extras:
  - kind: npm-global
    name: unversioned
  - kind: npm-global
    name: leading-v
    version: "v5.9.3"
  - kind: npm-global
    name: build
    version: "5.9.3+build"
  - kind: npm-global
    name: whitespace
    version: " 5.9.3 "
  - kind: uv-tool
    name: cowsay
    version: "5.0.0"
`)
		called := false
		out, changes, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{
			Integrity: func(context.Context, string, string) (string, error) {
				called = true
				return "sha512-unexpected", nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if called || len(changes) != 0 || string(out) != string(input) {
			t.Errorf("called = %v, changes = %v, output changed = %v", called, changes, string(out) != string(input))
		}
	})
}

func TestUpdateBaseDiff(t *testing.T) {
	base := []byte(`tools:
  unchanged:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/unchanged/{version}"
        sha256: "present"
  changed-url:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/old/{version}"
        sha256: "old"
  missing-sha:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/missing/{version}"
        sha256: "old"
  changed-version:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/version/{version}"
        sha256: "old"
  new-platform:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/platform/{version}/linux"
        sha256: "old"
extras:
  - kind: npm-global
    name: unchanged-extra
    version: "1.0.0"
    integrity: "present"
  - kind: npm-global
    name: changed-extra
    version: "1.0.0"
    integrity: "old"
  - kind: npm-global
    name: missing-integrity
    version: "1.0.0"
    integrity: "old"
`)
	target := []byte(`tools:
  unchanged:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/unchanged/{version}"
        sha256: "present"
  changed-url:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/new/{version}"
        sha256: "present"
  missing-sha:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/missing/{version}"
  changed-version:
    version: "2.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/version/{version}"
        sha256: "present"
  new-platform:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/platform/{version}/linux"
        sha256: "old"
      darwin_arm64:
        url: "https://example.com/platform/{version}/darwin"
        sha256: "present"
  new-tool:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/new-tool/{version}"
        sha256: "present"
extras:
  - kind: npm-global
    name: unchanged-extra
    version: "1.0.0"
    integrity: "present"
  - kind: npm-global
    name: changed-extra
    version: "2.0.0"
    integrity: "present"
  - kind: npm-global
    name: missing-integrity
    version: "1.0.0"
  - kind: npm-global
    name: new-extra
    version: "1.0.0"
    integrity: "present"
`)

	var mu sync.Mutex
	var hashed []string
	hash := func(_ context.Context, url string) (string, error) {
		mu.Lock()
		hashed = append(hashed, url)
		mu.Unlock()
		return "new:" + url, nil
	}
	var integrityCalls [][2]string
	integrity := func(_ context.Context, pkg, version string) (string, error) {
		mu.Lock()
		integrityCalls = append(integrityCalls, [2]string{pkg, version})
		mu.Unlock()
		return "sha512-" + pkg + "@" + version, nil
	}

	out, changes, err := checksums.Update(t.Context(), target, hash, checksums.Options{
		Base:        base,
		Integrity:   integrity,
		Parallelism: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	gotHashed := slices.Clone(hashed)
	gotIntegrity := slices.Clone(integrityCalls)
	mu.Unlock()
	slices.Sort(gotHashed)
	wantHashed := []string{
		"https://example.com/missing/1.0.0",
		"https://example.com/new/1.0.0",
		"https://example.com/new-tool/1.0.0",
		"https://example.com/platform/1.0.0/darwin",
		"https://example.com/version/2.0.0",
	}
	slices.Sort(wantHashed)
	if !slices.Equal(gotHashed, wantHashed) {
		t.Errorf("hashed = %v, want %v", gotHashed, wantHashed)
	}
	if !slices.Contains(gotIntegrity, [2]string{"changed-extra", "2.0.0"}) ||
		!slices.Contains(gotIntegrity, [2]string{"missing-integrity", "1.0.0"}) ||
		!slices.Contains(gotIntegrity, [2]string{"new-extra", "1.0.0"}) {
		t.Errorf("integrity calls = %v", gotIntegrity)
	}
	if slices.Contains(gotIntegrity, [2]string{"unchanged-extra", "1.0.0"}) {
		t.Errorf("unchanged extra was refreshed: %v", gotIntegrity)
	}
	if !strings.Contains(string(out), `sha256: "new:https://example.com/new/1.0.0"`) {
		t.Errorf("changed URL was not written:\n%s", out)
	}
	if len(changes) == 0 {
		t.Error("Base diff returned no changes")
	}
}

func TestUpdateBaseDiffInvalidYAML(t *testing.T) {
	input := []byte(`tools:
  jq:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq"
        sha256: "old"
`)
	for _, base := range []string{"tools: [\n", "[]\n", "scalar\n", "null\n"} {
		_, _, err := checksums.Update(t.Context(), input, fakeHash, checksums.Options{Base: []byte(base)})
		if err == nil || !strings.Contains(err.Error(), "base manifest") {
			t.Errorf("base %q: Update() error = %v, want invalid base YAML", base, err)
		}
	}
}

func TestUpdateBaseDiffRechecksHandEditedAndNullDigests(t *testing.T) {
	base := []byte(`tools:
  jq:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}"
        sha256: "base-sha"
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
    integrity: "base-integrity"
`)

	for _, test := range []struct {
		name   string
		target []byte
	}{
		{
			name: "hand edited",
			target: []byte(`tools:
  jq:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}"
        sha256: "hand-edited"
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
    integrity: "hand-edited"
`),
		},
		{
			name: "yaml null",
			target: []byte(`tools:
  jq:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}"
        sha256: ~
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
    integrity: ~
`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			hashCalls := 0
			integrityCalls := 0
			out, changes, err := checksums.Update(t.Context(), test.target, func(context.Context, string) (string, error) {
				mu.Lock()
				hashCalls++
				mu.Unlock()
				return "new-sha", nil
			}, checksums.Options{
				Base:        base,
				Parallelism: 1,
				Integrity: func(context.Context, string, string) (string, error) {
					mu.Lock()
					integrityCalls++
					mu.Unlock()
					return "sha512-new", nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if hashCalls != 1 || integrityCalls != 1 {
				t.Errorf("hash calls = %d, integrity calls = %d", hashCalls, integrityCalls)
			}
			if len(changes) != 2 {
				t.Errorf("changes = %v", changes)
			}
			if !strings.Contains(string(out), `sha256: "new-sha"`) || !strings.Contains(string(out), `integrity: "sha512-new"`) {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

func TestUpdateBaseDiffEmptyBaseHashesEverything(t *testing.T) {
	target := []byte(`tools:
  jq:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/jq/{version}"
        sha256: "present"
extras:
  - kind: npm-global
    name: typescript
    version: "5.9.3"
    integrity: "present"
`)

	var mu sync.Mutex
	hashCalls := 0
	integrityCalls := 0
	_, changes, err := checksums.Update(t.Context(), target, func(context.Context, string) (string, error) {
		mu.Lock()
		hashCalls++
		mu.Unlock()
		return "new-sha", nil
	}, checksums.Options{
		Base:        []byte("# no previous manifest\n"),
		Parallelism: 1,
		Integrity: func(context.Context, string, string) (string, error) {
			mu.Lock()
			integrityCalls++
			mu.Unlock()
			return "sha512-new", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hashCalls != 1 || integrityCalls != 1 || len(changes) != 2 {
		t.Errorf("hash calls = %d, integrity calls = %d, changes = %v", hashCalls, integrityCalls, changes)
	}
}

func TestUpdateBaseDiffComposesWithTools(t *testing.T) {
	base := []byte(`tools:
  keep:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/keep"
        sha256: "old"
extras:
  - kind: npm-global
    name: keep-extra
    version: "1.0.0"
    integrity: "old"
`)
	target := []byte(`tools:
  keep:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/keep"
        sha256: "old"
  refresh:
    version: "1.0.0"
    platforms:
      linux_amd64:
        url: "https://example.com/refresh"
extras:
  - kind: npm-global
    name: keep-extra
    version: "1.0.0"
    integrity: "old"
  - kind: npm-global
    name: refresh-extra
    version: "1.0.0"
`)

	var hashed []string
	var integrityCalls []string
	out, changes, err := checksums.Update(t.Context(), target, func(_ context.Context, url string) (string, error) {
		hashed = append(hashed, url)
		return "new", nil
	}, checksums.Options{
		Base:  base,
		Tools: []string{"keep", "keep-extra"},
		Integrity: func(_ context.Context, pkg, _ string) (string, error) {
			integrityCalls = append(integrityCalls, pkg)
			return "sha512-new", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hashed) != 0 || len(integrityCalls) != 0 || len(changes) != 0 || string(out) != string(target) {
		t.Errorf("composed filters: hashed=%v integrity=%v changes=%v changed=%v", hashed, integrityCalls, changes, string(out) != string(target))
	}
}
