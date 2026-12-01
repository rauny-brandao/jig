// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package jigtest

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/rauny-brandao/jig"
)

// _recordFormat and recordFile mirror record.go's install-record JSON layout.
const _recordFormat = 1

type recordFile struct {
	Format int               `json:"format"`
	Items  []jig.RecordEntry `json:"items"`
}

// SeedRecord writes entries to path in jig's install-record format,
// creating parent directories as needed.
func SeedRecord(fsys jig.FS, path string, entries []jig.RecordEntry) error {
	entries = slices.SortedFunc(slices.Values(entries), byEntryName)
	if entries == nil {
		entries = []jig.RecordEntry{}
	}
	data, err := json.MarshalIndent(recordFile{Format: _recordFormat, Items: entries}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode record: %w", err)
	}
	data = append(data, '\n')
	if err := fsys.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := fsys.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write record: %w", err)
	}
	return nil
}

// ReadRecord reads the install record at path. It returns an error
// wrapping jig.ErrNoRecord when path does not exist.
func ReadRecord(fsys jig.FS, path string) ([]jig.RecordEntry, error) {
	if !fsys.Exists(path) {
		return nil, fmt.Errorf("%w at %s", jig.ErrNoRecord, path)
	}
	data, err := fsys.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read record: %w", err)
	}
	var file recordFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("read record %s: %w", path, err)
	}
	if file.Format != _recordFormat {
		return nil, fmt.Errorf("read record %s: unsupported format %d", path, file.Format)
	}
	entries := slices.SortedFunc(slices.Values(file.Items), byEntryName)
	if entries == nil {
		entries = []jig.RecordEntry{}
	}
	return entries, nil
}

// CheckFSExistsLstat verifies that fsys.Exists uses Lstat semantics: a
// broken symbolic link counts as existing. It requires fsys to implement
// jig.Symlinker and dir to be a writable directory on fsys.
func CheckFSExistsLstat(fsys jig.FS, dir string) error {
	symlinks, ok := fsys.(jig.Symlinker)
	if !ok {
		return errors.New("filesystem does not implement jig.Symlinker")
	}
	if err := fsys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create conformance directory %s: %w", dir, err)
	}
	target := filepath.Join(dir, "jig-missing-target")
	if fsys.Exists(target) {
		return fmt.Errorf("conformance target %s already exists", target)
	}
	link := filepath.Join(dir, "jig-broken-symlink")
	if err := symlinks.Symlink(target, link); err != nil {
		return fmt.Errorf("create broken symbolic link: %w", err)
	}
	defer func() { _ = fsys.Remove(link) }()
	if !fsys.Exists(link) {
		return fmt.Errorf("Exists(%s) returned false for a broken symbolic link", link)
	}
	if err := fsys.Remove(link); err != nil {
		return fmt.Errorf("remove broken symbolic link: %w", err)
	}
	if fsys.Exists(link) {
		return fmt.Errorf("broken symbolic link %s still exists after Remove", link)
	}
	return nil
}

func byEntryName(a, b jig.RecordEntry) int { return cmp.Compare(a.Name, b.Name) }
