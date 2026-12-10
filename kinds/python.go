// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kinds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/manifest"
)

// UVPython installs managed Python runtimes with uv. Fields:
//
//	version  the Python version or release pin (required)
type UVPython struct{}

var _uvPythonFields = fields{required: []string{"version"}}

// Kind implements jig.Handler.
func (UVPython) Kind() jig.Kind { return manifest.KindUVPython }

// Validate implements jig.Handler.
func (UVPython) Validate(e manifest.Extra) error { return _uvPythonFields.validate(e) }

// Detect implements jig.Handler. uv exits non-zero when a managed Python is
// not installed; other probe failures and context cancellation are returned.
func (UVPython) Detect(ctx context.Context, env jig.Env, extras []manifest.Extra) (map[string]jig.Detected, error) {
	found := map[string]jig.Detected{}
	for _, e := range extras {
		pin := e.Param("version")
		result, err := env.Probe(ctx, env.Command("uv"), "python", "find", "--system", "--managed-python", "--no-project", "--no-config", "--", pin)
		if err != nil {
			if _, ok := errors.AsType[*jig.CommandError](err); ok {
				found[e.Name] = jig.Detected{}
				continue
			}
			return nil, err
		}
		path := firstLine(result.Stdout)
		if path == "" {
			found[e.Name] = jig.Detected{}
			continue
		}
		found[e.Name] = jig.Detected{Installed: true, Version: pin, Location: path}
	}
	return found, nil
}

// Install implements jig.Handler.
func (UVPython) Install(ctx context.Context, env jig.Env, e manifest.Extra) error {
	_, err := env.Mutate(ctx, nil, env.Command("uv"), "python", "install", "--no-config", "--reinstall", "--", e.Param("version"))
	return err
}

type uvPythonListEntry struct {
	Key     string `json:"key"`
	Path    string `json:"path"`
	Symlink string `json:"symlink"`
}

// Remove implements jig.Handler.
func (h UVPython) Remove(ctx context.Context, env jig.Env, e manifest.Extra) error {
	uv, err := env.ManagedCommand("uv")
	if err != nil {
		return err
	}
	d, err := detectOne(ctx, h, env, e)
	if err != nil {
		return fmt.Errorf("check %s before removing: %w", e.Name, err)
	}
	if !d.Installed {
		return fmt.Errorf("%s: %w", e.Name, jig.ErrNotInstalled)
	}

	pin := e.Param("version")
	result, err := env.Probe(ctx, uv, "python", "list", "--only-installed", "--managed-python", "--no-config", "--output-format", "json", "--", pin)
	if err != nil {
		return err
	}

	var entries []uvPythonListEntry
	if err := json.Unmarshal([]byte(result.Stdout), &entries); err != nil {
		return fmt.Errorf("parse uv python list for %s: %w", pin, err)
	}
	key, err := uvPythonUninstallKey(entries, d.Location, pin)
	if err != nil {
		return err
	}
	_, err = env.Mutate(ctx, nil, uv, "python", "uninstall", "--no-config", "--", key)
	return err
}

func uvPythonUninstallKey(entries []uvPythonListEntry, location, pin string) (string, error) {
	matching := map[string]bool{}
	for _, entry := range entries {
		if entry.Key != "" && (entry.Path == location || entry.Symlink == location) {
			matching[entry.Key] = true
		}
	}
	if len(matching) == 1 {
		for key := range matching {
			return key, nil
		}
	}

	uniqueKeys := map[string]bool{}
	for _, entry := range entries {
		if entry.Key == "" {
			uniqueKeys = map[string]bool{}
			break
		}
		uniqueKeys[entry.Key] = true
	}
	if len(entries) > 0 && len(uniqueKeys) == 1 {
		for key := range uniqueKeys {
			return key, nil
		}
	}

	if len(matching) > 1 {
		return "", fmt.Errorf("refusing to uninstall uv Python %q: uv python list returned multiple keys for location %q", pin, location)
	}
	return "", fmt.Errorf("refusing to uninstall uv Python %q: uv python list returned ambiguous runtimes for location %q", pin, location)
}
