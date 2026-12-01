// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build windows

package host

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/manifest"
)

func TestHelperHoldExecutable(t *testing.T) {
	if os.Getenv("JIG_TEST_HOLD_EXE") != "1" {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, "READY")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestFSRemoveFileDoesNotStallForRunningExecutable(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(bin, "tool.exe")
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(testExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, exe, 0o755); err != nil {
		t.Fatal(err)
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), dest, "-test.run=^TestHelperHoldExecutable$")
	cmd.Env = append(os.Environ(), "JIG_TEST_HOLD_EXE=1")
	cmd.Stdin = stdinR
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatal(err)
	}
	var waited bool
	stopChild := func() {
		_ = stdinW.Close()
		_ = stdinR.Close()
		if !waited {
			waited = true
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stopChild)
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("child ready = %q, %v", line, err)
	}

	newBinary := []byte("new test binary")
	sum := fmt.Sprintf("%x", sha256.Sum256(newBinary))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(newBinary) }))
	defer server.Close()

	dirs := jig.Dirs{Base: filepath.Join(root, "base"), Bin: bin, Cache: filepath.Join(root, "cache")}
	j, err := jig.New(Deps(), dirs, manifest.Platform{OS: "windows", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	asset := manifest.Asset{URL: server.URL + "/tool.exe", ArchiveFormat: manifest.FormatBinary, BinaryName: "tool.exe", SHA256: sum}
	plan := jig.Plan{Actions: []jig.Action{{Op: jig.OpInstall, Name: "tool", Kind: jig.KindTool, To: "2", Asset: asset}}}

	results, applyErr := j.Apply(t.Context(), plan, nil)
	if applyErr != nil || results.Err() != nil {
		t.Fatalf("Apply() = %v, %v", applyErr, results.Err())
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(newBinary) {
		t.Fatalf("new binary = %q, %v", got, err)
	}

	entries, err := os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	var oldPaths []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".jig-old.") {
			oldPaths = append(oldPaths, filepath.Join(bin, entry.Name()))
		}
	}
	if len(oldPaths) != 1 {
		t.Fatalf("running backups = %v, want 1", oldPaths)
	}

	// Verify host.FS.RemoveFile fails fast without RemoveAll's 2s retry loop.
	started := time.Now()
	if err := (FS{}).RemoveFile(oldPaths[0]); err == nil {
		t.Fatal("RemoveFile(running exe) succeeded, want lock error")
	}
	if elapsed := time.Since(started); elapsed >= retryFor/2 {
		t.Fatalf("RemoveFile(running exe) took %v, want fast failure below %v", elapsed, retryFor/2)
	}

	if err := stdinW.Close(); err != nil {
		t.Fatal(err)
	}
	waited = true
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	results, applyErr = j.Apply(t.Context(), plan, nil)
	if applyErr != nil || results.Err() != nil {
		t.Fatalf("second Apply() = %v, %v", applyErr, results.Err())
	}
	entries, err = os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".jig-old.") {
			t.Errorf("stale backup remains after second Apply: %s", entry.Name())
		}
	}
}
