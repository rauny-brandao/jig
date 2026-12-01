// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Command jig-checksums downloads tool assets and npm tarballs in a tools
// manifest and writes SHA-256 and SHA-512 integrity digests into the manifest.
//
// Usage:
//
//	jig-checksums [-f tools.yaml] [-base base.yaml] [-tool gh,uv] [-npm true] [-npm-registry url] [-check] [-parallel 4] [-timeout 30m]
//
// With -check, nothing is written and the command exits 1 when any checksum or
// integrity differs, which suits a CI step that verifies a committed manifest.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/rauny-brandao/jig/checksums"
	"github.com/rauny-brandao/jig/fetch"
)

var errChecksumsDiffer = errors.New("checksums differ from the manifest")

type npmRegistryContextKey struct{}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	npmFetch := fetch.New()
	integrity := func(ctx context.Context, pkg, version string) (string, error) {
		registry, _ := ctx.Value(npmRegistryContextKey{}).(string)
		return npmFetch.NPMIntegrity(ctx, registry, pkg, version)
	}
	err := run(ctx, os.Args[1:], os.Stderr, npmFetch.HashURL, integrity)
	stop()
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "jig-checksums:", err)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stderr io.Writer, hash checksums.HashFunc, integrity checksums.IntegrityFunc) error {
	flags := flag.NewFlagSet("jig-checksums", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("f", "tools.yaml", "manifest `file` to update")
	base := flags.String("base", "", "base manifest `file` to diff against; only new or changed entries are hashed")
	tools := flags.String("tool", "", "comma-separated `names` of tools and extras to update (default all)")
	check := flags.Bool("check", false, "report differences and exit 1 instead of writing")
	parallel := flags.Int("parallel", 4, "number of concurrent downloads")
	timeout := flags.Duration("timeout", 30*time.Minute, "overall time limit")
	npm := flags.Bool("npm", true, "refresh integrity digests for version-pinned npm-global extras")
	npmRegistry := flags.String("npm-registry", "", "npm registry `url` for npm-global integrity (default https://registry.npmjs.org)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	toolSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "tool" {
			toolSet = true
		}
	})
	var toolNames []string
	if *tools != "" || toolSet {
		for name := range strings.SplitSeq(*tools, ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				toolNames = append(toolNames, name)
			}
		}
		if len(toolNames) == 0 {
			return errors.New("-tool must contain at least one non-empty tool or extra name")
		}
	}

	data, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	ctx = context.WithValue(ctx, npmRegistryContextKey{}, *npmRegistry)
	opts := checksums.Options{Parallelism: *parallel}
	if *npm {
		opts.Integrity = integrity
	}
	if *base != "" {
		baseData, err := os.ReadFile(*base)
		if err != nil {
			return fmt.Errorf("read base manifest: %w", err)
		}
		opts.Base = baseData
	}
	opts.Tools = toolNames
	updated, changes, err := checksums.Update(ctx, data, hash, opts)
	if err != nil {
		return err
	}

	for _, c := range changes {
		_, _ = fmt.Fprintf(stderr, "%s/%s: %s -> %s\n", c.Tool, c.Platform, displaySum(c.Old), c.New)
	}
	switch {
	case len(changes) == 0:
		_, _ = fmt.Fprintln(stderr, "all checksums are up to date")
		return nil
	case *check:
		return fmt.Errorf("%d %w", len(changes), errChecksumsDiffer)
	}
	if err := writeFileAtomic(*file, updated); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "updated %d checksum(s) in %s\n", len(changes), *file)
	return nil
}

func displaySum(sum string) string {
	if sum == "" {
		return "(none)"
	}
	return sum
}

// writeFileAtomic replaces path with data, keeping its permissions, so an
// interrupted run never leaves a truncated manifest.
func writeFileAtomic(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".jig-checksums-*")
	if err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}
