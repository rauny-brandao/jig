// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package checksums refreshes SHA-256 tool assets and SHA-512 npm-global
// integrity digests in a YAML tools manifest. It edits the YAML node tree,
// so comments, key order and quoting elsewhere in the file are preserved.
package checksums

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/rauny-brandao/jig/manifest"
	"github.com/rauny-brandao/jig/version"
)

// HashFunc downloads url and returns the hex-encoded SHA-256 of its content.
type HashFunc func(ctx context.Context, url string) (string, error)

// IntegrityFunc resolves the SHA-512 Subresource Integrity digest
// ("sha512-<base64>") for an npm package at version.
type IntegrityFunc func(ctx context.Context, pkg, version string) (string, error)

// Change is an asset whose checksum differs from the manifest.
type Change struct {
	Tool     string
	Platform string
	URL      string
	// Field identifies which manifest field changed. It is "integrity" for
	// npm-global extras and empty for tool sha256 assets.
	Field string
	// Old is the previous checksum ("" when unset); New the computed one.
	Old, New string
}

// Options controls Update.
type Options struct {
	// Tools limits the update to the named tools and extras. Empty means all.
	Tools []string
	// Parallelism is the number of concurrent downloads; below 1 means 4.
	Parallelism int
	// Integrity computes SHA-512 SRI digests for version-pinned npm-global
	// extras. When nil, npm-global extras are left untouched (preserving
	// backwards compatibility for callers that only pass a HashFunc).
	Integrity IntegrityFunc
	// Base is a previous version of the manifest. When non-empty, only tools
	// and extras that are new, missing a checksum/integrity, or whose
	// resolved URL or version changed relative to Base are re-hashed.
	Base []byte
}

// Update recomputes the checksums and integrity digests selected by opts in
// the YAML manifest data and returns the updated document with the values that
// changed. The document is returned unchanged, byte for byte, when nothing
// changed.
func Update(ctx context.Context, data []byte, hash HashFunc, opts Options) ([]byte, []Change, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse manifest: %w", err)
	}
	if len(doc.Content) == 0 {
		return nil, nil, errors.New("parse manifest: document is empty")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("parse manifest: root must be a mapping")
	}
	tools := mapValue(root, "tools")
	extras := mapValue(root, "extras")
	if tools == nil && extras == nil {
		return nil, nil, errors.New("parse manifest: no tools or extras section")
	}
	if tools != nil && tools.Kind != yaml.MappingNode {
		return nil, nil, errors.New("parse manifest: tools must be a mapping")
	}
	if extras != nil && extras.Kind != yaml.SequenceNode {
		return nil, nil, errors.New("parse manifest: extras must be a sequence")
	}

	var base *baseSnapshot
	if len(opts.Base) > 0 {
		var err error
		base, err = parseBaseSnapshot(opts.Base)
		if err != nil {
			return nil, nil, err
		}
	}

	var jobs []*job
	if tools != nil {
		jobs = collect(tools, opts.Tools, base)
	}
	if err := hashAll(ctx, jobs, hash, opts.Parallelism); err != nil {
		return nil, nil, err
	}

	var integrityJobs []*integrityJob
	if opts.Integrity != nil {
		integrityJobs = collectIntegrityExtras(doc.Content[0], opts.Tools, base)
		if err := integrityAll(ctx, integrityJobs, opts.Integrity, opts.Parallelism); err != nil {
			return nil, nil, err
		}
	}

	var changes []Change
	for _, job := range jobs {
		if job.change.New == job.change.Old {
			continue
		}
		setMapValue(job.asset, "sha256", job.change.New)
		changes = append(changes, job.change)
	}
	for _, job := range integrityJobs {
		if job.change.New == job.change.Old {
			continue
		}
		setMapValue(job.extra, "integrity", job.change.New)
		changes = append(changes, job.change)
	}
	if len(changes) == 0 {
		return data, nil, nil
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, nil, fmt.Errorf("encode manifest: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, nil, fmt.Errorf("encode manifest: %w", err)
	}
	return out.Bytes(), changes, nil
}

type job struct {
	asset  *yaml.Node
	change Change
}

type integrityJob struct {
	extra   *yaml.Node
	pkg     string
	version string
	change  Change
}

type baseToolSnapshot struct {
	URL     string
	Version string
	SHA256  string
}

type baseExtraSnapshot struct {
	Version   string
	Integrity string
}

type baseSnapshot struct {
	tools  map[string]baseToolSnapshot
	extras map[string]baseExtraSnapshot
}

func parseBaseSnapshot(data []byte) (*baseSnapshot, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse base manifest: %w", err)
	}

	base := &baseSnapshot{
		tools:  make(map[string]baseToolSnapshot),
		extras: make(map[string]baseExtraSnapshot),
	}
	if len(doc.Content) == 0 {
		return base, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("parse base manifest: root must be a mapping")
	}

	tools := mapValue(root, "tools")
	if tools != nil && tools.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("parse base manifest: tools must be a mapping")
	}
	if tools != nil {
		for i := 0; i+1 < len(tools.Content); i += 2 {
			name, tool := tools.Content[i].Value, tools.Content[i+1]
			version := mapValue(tool, "version")
			versionValue := ""
			if version != nil {
				versionValue = version.Value
			}
			platforms := mapValue(tool, "platforms")
			if platforms == nil || platforms.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j+1 < len(platforms.Content); j += 2 {
				platform, asset := platforms.Content[j].Value, platforms.Content[j+1]
				urlNode := mapValue(asset, "url")
				if urlNode == nil || urlNode.Value == "" {
					continue
				}
				resolved := strings.ReplaceAll(urlNode.Value, manifest.VersionPlaceholder, versionValue)
				sha := mapValue(asset, "sha256")
				base.tools[toolPlatformKey(name, platform)] = baseToolSnapshot{
					URL:     resolved,
					Version: versionValue,
					SHA256:  yamlValue(sha),
				}
			}
		}
	}

	extras := mapValue(root, "extras")
	if extras != nil && extras.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("parse base manifest: extras must be a sequence")
	}
	if extras != nil {
		for _, extra := range extras.Content {
			kind := mapValue(extra, "kind")
			name := mapValue(extra, "name")
			version := mapValue(extra, "version")
			if kind == nil || kind.Value != "npm-global" || name == nil || name.Value == "" || version == nil {
				continue
			}
			integrity := mapValue(extra, "integrity")
			base.extras[name.Value] = baseExtraSnapshot{
				Version:   version.Value,
				Integrity: yamlValue(integrity),
			}
		}
	}
	return base, nil
}

func toolPlatformKey(tool, platform string) string {
	return tool + "\x00" + platform
}

func collect(tools *yaml.Node, only []string, base *baseSnapshot) []*job {
	if tools == nil {
		return nil
	}

	var jobs []*job
	for i := 0; i+1 < len(tools.Content); i += 2 {
		name, tool := tools.Content[i].Value, tools.Content[i+1]
		if len(only) > 0 && !slices.Contains(only, name) {
			continue
		}
		version := mapValue(tool, "version")
		platforms := mapValue(tool, "platforms")
		if version == nil || platforms == nil {
			continue
		}
		for j := 0; j+1 < len(platforms.Content); j += 2 {
			asset := platforms.Content[j+1]
			urlNode := mapValue(asset, "url")
			if urlNode == nil || urlNode.Value == "" {
				continue
			}
			resolved := strings.ReplaceAll(urlNode.Value, manifest.VersionPlaceholder, version.Value)
			sha := mapValue(asset, "sha256")
			old := yamlValue(sha)
			shaIsNull := sha != nil && sha.Tag == "!!null"
			if base != nil {
				if previous, ok := base.tools[toolPlatformKey(name, platforms.Content[j].Value)]; ok {
					if previous.URL == resolved && previous.Version == version.Value && old != "" && !shaIsNull && previous.SHA256 == old {
						continue
					}
				}
			}
			jobs = append(jobs, &job{asset: asset, change: Change{
				Tool:     name,
				Platform: platforms.Content[j].Value,
				URL:      resolved,
				Old:      old,
			}})
		}
	}
	return jobs
}

func exactSemver(s string) bool {
	if s == "" || s != strings.TrimSpace(s) || strings.HasPrefix(s, "v") || strings.Contains(s, "+") {
		return false
	}
	if _, err := version.Parse(s); err != nil {
		return false
	}

	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	if !hasPre {
		return true
	}
	if pre == "" {
		return false
	}
	for identifier := range strings.SplitSeq(pre, ".") {
		if identifier == "" {
			return false
		}
		numeric := true
		for _, r := range identifier {
			if r < '0' || r > '9' {
				numeric = false
				break
			}
		}
		if numeric && len(identifier) > 1 && identifier[0] == '0' {
			return false
		}
		for _, r := range identifier {
			if r != '-' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') {
				return false
			}
		}
	}
	return true
}

func collectIntegrityExtras(root *yaml.Node, only []string, base *baseSnapshot) []*integrityJob {
	extras := mapValue(root, "extras")
	if extras == nil || extras.Kind != yaml.SequenceNode {
		return nil
	}

	var jobs []*integrityJob
	for _, extra := range extras.Content {
		kind := mapValue(extra, "kind")
		name := mapValue(extra, "name")
		version := mapValue(extra, "version")
		if kind == nil || kind.Value != "npm-global" || name == nil || name.Value == "" || version == nil {
			continue
		}
		if !exactSemver(version.Value) {
			continue
		}
		if len(only) > 0 && !slices.Contains(only, name.Value) {
			continue
		}

		integrity := mapValue(extra, "integrity")
		old := yamlValue(integrity)
		integrityIsNull := integrity != nil && integrity.Tag == "!!null"
		if base != nil {
			if previous, ok := base.extras[name.Value]; ok {
				if previous.Version == version.Value && old != "" && !integrityIsNull && previous.Integrity == old {
					continue
				}
			}
		}
		jobs = append(jobs, &integrityJob{
			extra:   extra,
			pkg:     name.Value,
			version: version.Value,
			change: Change{
				Tool:     name.Value,
				Platform: "npm-global",
				URL:      name.Value + "@" + version.Value,
				Field:    "integrity",
				Old:      old,
			},
		})
	}
	return jobs
}

func integrityAll(ctx context.Context, jobs []*integrityJob, integrity IntegrityFunc, parallelism int) error {
	if parallelism < 1 {
		parallelism = 4
	}
	if len(jobs) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make([]error, len(jobs))
	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[i] = ctx.Err()
				return
			}
			digest, err := integrity(ctx, j.pkg, j.version)
			if err != nil {
				errs[i] = fmt.Errorf("%s/%s: %w", j.change.Tool, j.change.Platform, err)
				cancel()
				return
			}
			j.change.New = digest
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("resolve npm-global integrity: %w", err)
	}
	return nil
}

func hashAll(ctx context.Context, jobs []*job, hash HashFunc, parallelism int) error {
	if parallelism < 1 {
		parallelism = 4
	}
	if len(jobs) == 0 {
		return nil
	}
	if hash == nil {
		return errors.New("asset hash function is nil")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make([]error, len(jobs))
	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[i] = ctx.Err()
				return
			}
			sum, err := hash(ctx, j.change.URL)
			if err != nil {
				errs[i] = fmt.Errorf("%s/%s: %w", j.change.Tool, j.change.Platform, err)
				cancel()
				return
			}
			j.change.New = sum
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("hash assets: %w", err)
	}
	return nil
}

func yamlValue(node *yaml.Node) string {
	if node == nil || node.Tag == "!!null" {
		return ""
	}
	return node.Value
}

func mapValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func setMapValue(node *yaml.Node, key, value string) {
	if existing := mapValue(node, key); existing != nil {
		existing.Kind = yaml.ScalarNode
		existing.Tag = "!!str"
		existing.Value = value
		existing.Style = yaml.DoubleQuotedStyle
		return
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: yaml.DoubleQuotedStyle},
	)
}
