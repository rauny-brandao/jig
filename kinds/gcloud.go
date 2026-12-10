// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kinds

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/manifest"
)

// GcloudComponent installs a Google Cloud SDK component that provides an
// executable in <sdk>/bin. The extra's name is the component ID, such as
// "gke-gcloud-auth-plugin". Fields:
//
//	(none)
//
// Upgrading the parent gcloud SDK replaces the SDK directory, so components
// may need to be re-applied afterwards.
type GcloudComponent struct{}

var _gcloudComponentFields = fields{}
var _gcloudComponentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Kind implements jig.Handler.
func (GcloudComponent) Kind() jig.Kind { return manifest.KindGcloudComponent }

// Validate implements jig.Handler.
func (GcloudComponent) Validate(e manifest.Extra) error {
	errs := []error{}
	if err := _gcloudComponentFields.validate(e); err != nil {
		errs = append(errs, err)
	}
	if !_gcloudComponentName.MatchString(e.Name) {
		errs = append(errs, fmt.Errorf("invalid gcloud component name %q: must match ^[a-z0-9][a-z0-9-]*$", e.Name))
	}
	return errors.Join(errs...)
}

// Detect implements jig.Handler. A component is installed only when its
// executable exists in the SDK's bin directory.
func (GcloudComponent) Detect(ctx context.Context, env jig.Env, extras []manifest.Extra) (map[string]jig.Detected, error) {
	found := map[string]jig.Detected{}
	if len(extras) == 0 {
		return found, nil
	}

	gcloud := env.Command("gcloud")
	binDir, err := gcloudBinDir(ctx, env, gcloud)
	if err != nil {
		return nil, err
	}
	for _, e := range extras {
		if binDir == "" {
			found[e.Name] = jig.Detected{}
			continue
		}
		if path, ok := gcloudComponentInstalled(env, binDir, e.Name); ok {
			found[e.Name] = jig.Detected{Installed: true, Location: path}
		} else {
			found[e.Name] = jig.Detected{}
		}
	}
	return found, nil
}

// Install implements jig.Handler.
func (GcloudComponent) Install(ctx context.Context, env jig.Env, e manifest.Extra) error {
	gcloud := env.Command("gcloud")
	binDir, err := gcloudBinDir(ctx, env, gcloud)
	if err != nil {
		return err
	}
	if binDir == "" {
		return fmt.Errorf("gcloud component %s: cannot determine SDK bin directory", e.Name)
	}

	vars := []string(nil)
	if env.Platform.OS == "windows" {
		vars, err = gcloudWindowsPython(ctx, env, gcloud)
		if err != nil {
			return err
		}
	}

	componentPaths := gcloudComponentPaths(env, binDir, e.Name)
	if _, err := env.Mutate(ctx, vars, gcloud, "components", "install", e.Name, "--quiet"); err != nil {
		return err
	}
	if _, ok := gcloudComponentInstalled(env, binDir, e.Name); ok {
		return nil
	}

	if _, err := env.Mutate(ctx, vars, gcloud, "components", "remove", e.Name, "--quiet"); err != nil {
		return fmt.Errorf("repair gcloud component %s remove: %w", e.Name, err)
	}
	if _, err := env.Mutate(ctx, vars, gcloud, "components", "install", e.Name, "--quiet"); err != nil {
		return fmt.Errorf("repair gcloud component %s install: %w", e.Name, err)
	}
	if _, ok := gcloudComponentInstalled(env, binDir, e.Name); !ok {
		return fmt.Errorf("gcloud component %s: component binary still missing at %s after remove/install repair", e.Name, componentPaths[0])
	}
	return nil
}

// Remove implements jig.Handler.
func (h GcloudComponent) Remove(ctx context.Context, env jig.Env, e manifest.Extra) error {
	gcloud, err := env.ManagedCommand("gcloud")
	if err != nil {
		return err
	}
	return removeIfInstalled(ctx, h, env, e, func() error {
		vars := []string(nil)
		if env.Platform.OS == "windows" {
			var err error
			vars, err = gcloudWindowsPython(ctx, env, gcloud)
			if err != nil {
				return err
			}
		}
		_, err := env.Mutate(ctx, vars, gcloud, "components", "remove", e.Name, "--quiet")
		return err
	})
}

func gcloudBinDir(ctx context.Context, env jig.Env, gcloud string) (string, error) {
	if dir := filepath.Dir(gcloud); dir != "." {
		return dir, nil
	}

	result, err := env.Probe(ctx, gcloud, "info", "--format=value(installation.sdk_root)")
	if err != nil {
		return "", err
	}
	sdkRoot := firstLine(result.Stdout)
	if sdkRoot == "" {
		return "", nil
	}
	return filepath.Join(sdkRoot, "bin"), nil
}

func gcloudComponentPaths(env jig.Env, binDir, name string) []string {
	paths := []string{filepath.Join(binDir, executable(env, name))}
	if env.Platform.OS == "windows" {
		paths = append(paths, filepath.Join(binDir, name+".cmd"))
	}
	return paths
}

func gcloudComponentInstalled(env jig.Env, binDir, name string) (string, bool) {
	for _, path := range gcloudComponentPaths(env, binDir, name) {
		if env.FS.Exists(path) {
			return path, true
		}
	}
	return "", false
}

func gcloudWindowsPython(ctx context.Context, env jig.Env, gcloud string) ([]string, error) {
	result, err := env.Probe(ctx, gcloud, "components", "copy-bundled-python")
	if err != nil {
		return nil, fmt.Errorf("copy bundled python: %w", err)
	}
	python := firstLine(result.Stdout)
	if python == "" {
		return nil, errors.New("copy bundled python: no Python executable reported")
	}
	return []string{"CLOUDSDK_PYTHON=" + python}, nil
}
