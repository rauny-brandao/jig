// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package kinds

import (
	"context"
	"fmt"
	"strings"

	"github.com/rauny-brandao/jig"
	"github.com/rauny-brandao/jig/manifest"
	"github.com/rauny-brandao/jig/version"
)

// GhExtension installs GitHub CLI extensions. Fields:
//
//	repo     the extension's repository, such as "github/gh-stack" (required)
//	version  the extension release tag or commit (optional)
//
// Commit SHA pins match by prefix when both sides contain at least 7
// hexadecimal characters. Tag pins can only be verified for binary extensions,
// because gh lists git/script extensions by commit SHA.
type GhExtension struct{}

var _ghExtensionFields = fields{required: []string{"repo"}, optional: []string{"version"}}

// Kind implements jig.Handler.
func (GhExtension) Kind() jig.Kind { return manifest.KindGhExtension }

// Validate implements jig.Handler.
func (GhExtension) Validate(e manifest.Extra) error { return _ghExtensionFields.validate(e) }

// Detect implements jig.Handler with one `gh extension list`.
func (GhExtension) Detect(ctx context.Context, env jig.Env, extras []manifest.Extra) (map[string]jig.Detected, error) {
	found := map[string]jig.Detected{}
	if len(extras) == 0 {
		return found, nil
	}
	result, err := env.Probe(ctx, env.Command("gh"), "extension", "list")
	if err != nil {
		return nil, err
	}
	for _, e := range extras {
		wantRepo := strings.TrimSpace(e.Param("repo"))
		wantVer := strings.TrimSpace(e.Param("version"))
		installed := false
		ver := ""
		for line := range strings.SplitSeq(result.Stdout, "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.TrimSpace(line) == "" {
				continue
			}

			listedRepo, listedVer := "", ""
			if strings.Contains(line, "\t") {
				columns := strings.Split(line, "\t")
				if len(columns) >= 2 {
					listedRepo = strings.TrimSpace(columns[1])
				}
				if len(columns) >= 3 {
					listedVer = strings.TrimSpace(columns[2])
				}
			} else {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					listedRepo = strings.TrimSpace(fields[1])
					if len(fields) >= 3 {
						listedVer = strings.TrimSpace(fields[2])
					}
				}
			}

			if strings.EqualFold(listedRepo, wantRepo) {
				installed = true
				ver = listedVer
				if _, semverErr := version.Parse(ver); semverErr == nil {
					ver = strings.TrimPrefix(ver, "v")
				}
				if wantVer != "" && shaMatches(ver, wantVer) && ver != wantVer {
					ver = wantVer
				}
				break
			}
		}
		found[e.Name] = jig.Detected{Installed: installed, Version: ver}
	}
	return found, nil
}

// Install implements jig.Handler. Unpinned installs keep gh's existing
// already-installed fallback. Pinned installs remove an existing copy first
// because gh's --force option otherwise ignores --pin and upgrades the latest.
func (h GhExtension) Install(ctx context.Context, env jig.Env, e manifest.Extra) error {
	repo := e.Param("repo")
	pin := e.Param("version")
	if pin != "" {
		if d, detectErr := detectOne(ctx, h, env, e); detectErr == nil && d.Installed {
			if _, err := env.Mutate(ctx, nil, env.Command("gh"), "extension", "remove", repo); err != nil {
				return fmt.Errorf("remove gh extension %s before pinned install: %w", repo, err)
			}
		}

		_, installErr := env.Mutate(ctx, nil, env.Command("gh"), "extension", "install", repo, "--pin="+pin)

		d, verifyErr := detectOne(ctx, h, env, e)
		if verifyErr == nil && d.Installed && ghExtensionVersionMatches(d.Version, pin) {
			return nil
		}
		if installErr != nil {
			return installErr
		}
		if verifyErr != nil {
			return fmt.Errorf("verify pinned gh extension %s at %s: %w", repo, pin, verifyErr)
		}
		if d.Installed {
			return fmt.Errorf("gh extension %s: installed version %q does not match pinned version %q", repo, d.Version, pin)
		}
		return fmt.Errorf("gh extension %s: pinned version %q was not installed", repo, pin)
	}

	_, err := env.Mutate(ctx, nil, env.Command("gh"), "extension", "install", repo)
	if err == nil {
		return nil
	}
	if d, detectErr := detectOne(ctx, h, env, e); detectErr == nil && d.Installed {
		return nil
	}
	return err
}

func ghExtensionVersionMatches(have, want string) bool {
	have = strings.TrimSpace(have)
	want = strings.TrimSpace(want)
	if have == want {
		return true
	}
	if shaMatches(have, want) {
		return true
	}
	h, hErr := version.Parse(have)
	w, wErr := version.Parse(want)
	return hErr == nil && wErr == nil && h.Compare(w) == 0
}

func shaMatches(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if len(a) < 7 || len(b) < 7 {
		return false
	}
	if !isHexSHA(a) || !isHexSHA(b) {
		return false
	}
	if len(a) >= len(b) {
		return strings.HasPrefix(a, b)
	}
	return strings.HasPrefix(b, a)
}

func isHexSHA(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return s != ""
}

// Remove implements jig.Handler.
func (h GhExtension) Remove(ctx context.Context, env jig.Env, e manifest.Extra) error {
	gh, err := env.ManagedCommand("gh")
	if err != nil {
		return err
	}
	return removeIfInstalled(ctx, h, env, e, func() error {
		_, err := env.Mutate(ctx, nil, gh, "extension", "remove", e.Param("repo"))
		return err
	})
}
