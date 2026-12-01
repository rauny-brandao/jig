// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package manifest

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ReinstallAlways makes an installed extra reinstall on every apply, for
// items that track a moving source such as a git branch.
const ReinstallAlways = "always"

// Built-in extra kind names.
const (
	KindGhExtension     = "gh-extension"
	KindGcloudComponent = "gcloud-component"
	KindUVTool          = "uv-tool"
	KindUVPython        = "uv-python"
	KindNodeRuntime     = "node-runtime"
	KindNPMGlobal       = "npm-global"
	KindJDK             = "jdk"
)

// Extra is an item installed through another tool rather than downloaded
// directly, such as a CLI extension, a language runtime or a global package.
// Its Kind selects the handler that installs it; fields the handler needs
// beyond the common ones are kept in Params.
type Extra struct {
	// Kind names the handler, such as "gh-extension" or "npm-global".
	Kind string `yaml:"kind" json:"kind"`
	// Name identifies the item. It must be unique across tools and extras.
	Name string `yaml:"name" json:"name"`
	// Description says what the item is for. jig doesn't use it.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	// Requires lists the tools and extras that must be installed first and
	// removed last.
	Requires []string `yaml:"requires,omitempty" json:"requires,omitempty"`
	// Platforms limits the item to operating systems ("darwin") or
	// platform keys ("darwin_arm64"). Empty means every platform.
	Platforms []string `yaml:"platforms,omitempty" json:"platforms,omitempty"`
	// Reinstall is "always" to reinstall the item on every apply.
	Reinstall string `yaml:"reinstall,omitempty" json:"reinstall,omitempty"`
	// Hooks are arguments run with the item's own executable, for kinds
	// that support them.
	Hooks Hooks `yaml:"hooks,omitempty" json:"hooks,omitzero"`
	// Params holds the kind-specific fields, such as repo or version. In
	// YAML they sit beside the common fields; in JSON under "params".
	Params map[string]string `yaml:",inline" json:"params,omitempty"`
}

// Hooks are arguments passed to an extra's own executable around install
// and removal.
type Hooks struct {
	PostInstall  []string `yaml:"post_install,omitempty" json:"post_install,omitempty"`
	PreUninstall []string `yaml:"pre_uninstall,omitempty" json:"pre_uninstall,omitempty"`
}

// IsZero reports whether no hooks are set.
func (h Hooks) IsZero() bool { return len(h.PostInstall) == 0 && len(h.PreUninstall) == 0 }

// Param returns a kind-specific field, or "" when unset.
func (e Extra) Param(key string) string { return e.Params[key] }

// AppliesTo reports whether the extra is installed on platform.
func (e Extra) AppliesTo(p Platform) bool {
	return len(e.Platforms) == 0 || slices.Contains(e.Platforms, p.OS) || slices.Contains(e.Platforms, p.Key())
}

// Extra returns the extra with the given name.
func (m *Manifest) Extra(name string) (Extra, bool) {
	if m == nil {
		return Extra{}, false
	}
	i := slices.IndexFunc(m.Extras, func(e Extra) bool { return e.Name == name })
	if i < 0 {
		return Extra{}, false
	}
	return m.Extras[i], true
}

// ExtrasOfKind returns extras whose Kind is in kinds, preserving manifest
// order. With no kinds, it returns no extras.
func (m *Manifest) ExtrasOfKind(kinds ...string) []Extra {
	if m == nil || len(kinds) == 0 {
		return nil
	}
	var extras []Extra
	for _, e := range m.Extras {
		if slices.Contains(kinds, e.Kind) {
			extras = append(extras, cloneExtra(e))
		}
	}
	return extras
}

// ExtrasWithRequirements returns a new manifest holding the selected extras
// and every tool and extra they transitively require. Passing no kinds selects
// every extra (unlike ExtrasOfKind, which returns nil with no kinds). Extras
// preserve manifest order and the Tools map is initialized even when it is empty.
func (m *Manifest) ExtrasWithRequirements(kinds ...string) *Manifest {
	out := &Manifest{Tools: map[string]Tool{}}
	if m == nil {
		return out
	}

	rootKinds := len(kinds) == 0
	selected := map[string]bool{}
	var roots []Extra
	for _, e := range m.Extras {
		if rootKinds || slices.Contains(kinds, e.Kind) {
			roots = append(roots, e)
			selected[e.Name] = true
		}
	}

	byName := map[string]Extra{}
	for _, e := range m.Extras {
		byName[e.Name] = e
	}
	toolsNeeded := map[string]bool{}
	visited := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		if _, ok := m.Tools[name]; ok {
			toolsNeeded[name] = true
			return
		}
		if e, ok := byName[name]; ok {
			selected[e.Name] = true
			for _, req := range e.Requires {
				visit(req)
			}
		}
	}
	for _, e := range roots {
		for _, req := range e.Requires {
			visit(req)
		}
	}

	for name, tool := range m.Tools {
		if toolsNeeded[name] {
			out.Tools[name] = cloneTool(tool)
		}
	}
	for _, e := range m.Extras {
		if selected[e.Name] {
			out.Extras = append(out.Extras, cloneExtra(e))
		}
	}
	return out
}

// Prune returns a requirement-closed subset of m. A tool is kept only when
// keepTool is nil or keepTool(name) reports true. An extra is kept only when
// keepExtra is nil or keepExtra(e) reports true and all of its requirements
// remain kept. Iteration reaches a fixed point, so dropped requirements, cyclic
// requirements, and dangling requirements also drop transitively dependent extras.
func (m *Manifest) Prune(keepTool func(name string) bool, keepExtra func(Extra) bool) *Manifest {
	out := &Manifest{Tools: map[string]Tool{}}
	if m == nil {
		return out
	}

	keptTools := map[string]bool{}
	for name, tool := range m.Tools {
		if keepTool == nil || keepTool(name) {
			keptTools[name] = true
			out.Tools[name] = cloneTool(tool)
		}
	}

	eligible := make(map[string]bool, len(m.Extras))
	for _, e := range m.Extras {
		eligible[e.Name] = keepExtra == nil || keepExtra(cloneExtra(e))
	}

	keptExtras := map[string]bool{}
	for {
		next := map[string]bool{}
		for _, e := range m.Extras {
			keep := eligible[e.Name]
			for _, req := range e.Requires {
				if !keptTools[req] && !keptExtras[req] {
					keep = false
					break
				}
			}
			if keep {
				next[e.Name] = true
			}
		}
		changed := len(next) != len(keptExtras)
		if !changed {
			for name := range next {
				if !keptExtras[name] {
					changed = true
					break
				}
			}
		}
		keptExtras = next
		if !changed {
			break
		}
	}

	for _, e := range m.Extras {
		if keptExtras[e.Name] {
			out.Extras = append(out.Extras, cloneExtra(e))
		}
	}
	return out
}

// Dependents returns extras that directly or transitively require name,
// preserving manifest order. Cycles are handled safely, and name itself is
// never reported as a dependent of itself.
func (m *Manifest) Dependents(name string) []Extra {
	if m == nil {
		return nil
	}
	byName := make(map[string]Extra, len(m.Extras))
	for _, e := range m.Extras {
		byName[e.Name] = e
	}

	var dependents []Extra
	for _, e := range m.Extras {
		if e.Name == name {
			continue
		}
		visited := map[string]bool{}
		var reaches func(string) bool
		reaches = func(current string) bool {
			if visited[current] {
				return false
			}
			visited[current] = true
			extra, ok := byName[current]
			if !ok {
				return false
			}
			for _, req := range extra.Requires {
				if req == name {
					return true
				}
				if reaches(req) {
					return true
				}
			}
			return false
		}
		if reaches(e.Name) {
			dependents = append(dependents, cloneExtra(e))
		}
	}
	return dependents
}

// ParentTool returns name itself when it is a tool, or the nearest root tool
// found in breadth-first requirement order for an extra. It returns false for
// unknown names and extras with no tool ancestor. When an extra can reach more
// than one tool, breadth-first order over Requires chooses the nearest tool
// first (for example, requires: [node, jq] returns jq before fnm).
func (m *Manifest) ParentTool(name string) (string, bool) {
	if m == nil {
		return "", false
	}
	if _, ok := m.Tools[name]; ok {
		return name, true
	}

	byName := make(map[string]Extra, len(m.Extras))
	for _, e := range m.Extras {
		byName[e.Name] = e
	}
	extra, ok := byName[name]
	if !ok {
		return "", false
	}
	queue := slices.Clone(extra.Requires)
	visited := map[string]bool{}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if visited[current] {
			continue
		}
		visited[current] = true
		if _, ok := m.Tools[current]; ok {
			return current, true
		}
		if reqExtra, ok := byName[current]; ok {
			queue = append(queue, reqExtra.Requires...)
		}
	}
	return "", false
}

func cloneExtra(e Extra) Extra {
	e.Requires = slices.Clone(e.Requires)
	e.Platforms = slices.Clone(e.Platforms)
	e.Params = maps.Clone(e.Params)
	e.Hooks.PostInstall = slices.Clone(e.Hooks.PostInstall)
	e.Hooks.PreUninstall = slices.Clone(e.Hooks.PreUninstall)
	return e
}

func cloneTool(t Tool) Tool {
	t.VerifyCommand = slices.Clone(t.VerifyCommand)
	t.CleanupPaths = slices.Clone(t.CleanupPaths)
	if t.Platforms != nil {
		platforms := make(map[string]Asset, len(t.Platforms))
		for key, asset := range t.Platforms {
			asset.ExtraBinaries = slices.Clone(asset.ExtraBinaries)
			platforms[key] = asset
		}
		t.Platforms = platforms
	}
	return t
}

// Order returns every tool and extra name so that each item comes after
// everything it requires: tools first in name order, then extras in
// declaration order wherever their requirements allow. It fails when
// requirements form a cycle or name an unknown item.
func (m *Manifest) Order() ([]string, error) {
	known := map[string]bool{}
	for name := range m.Tools {
		known[name] = true
	}
	for _, e := range m.Extras {
		known[e.Name] = true
	}
	for _, e := range m.Extras {
		for _, req := range e.Requires {
			if !known[req] {
				return nil, fmt.Errorf("extra %q requires unknown item %q", e.Name, req)
			}
		}
	}

	order := slices.Sorted(maps.Keys(m.Tools))
	placed := map[string]bool{}
	for _, name := range order {
		placed[name] = true
	}
	pending := slices.Clone(m.Extras)
	for len(pending) > 0 {
		progressed := false
		for i := 0; i < len(pending); i++ {
			e := pending[i]
			if !allPlaced(e.Requires, placed) {
				continue
			}
			order = append(order, e.Name)
			placed[e.Name] = true
			pending = slices.Delete(pending, i, i+1)
			progressed = true
			break
		}
		if !progressed {
			names := make([]string, len(pending))
			for i, e := range pending {
				names[i] = e.Name
			}
			return nil, fmt.Errorf("requirements form a cycle among %s", strings.Join(names, ", "))
		}
	}
	return order, nil
}

func allPlaced(names []string, placed map[string]bool) bool {
	for _, name := range names {
		if !placed[name] {
			return false
		}
	}
	return true
}

func (m *Manifest) validateExtras() []error {
	var errs []error
	seen := map[string]bool{}
	for name := range m.Tools {
		seen[name] = true
	}
	for i, e := range m.Extras {
		label := fmt.Sprintf("extra %q", e.Name)
		if e.Name == "" {
			label = fmt.Sprintf("extras[%d]", i)
			errs = append(errs, fmt.Errorf("%s: name is required", label))
		} else if seen[e.Name] {
			errs = append(errs, fmt.Errorf("%s: name is already used by another tool or extra", label))
		}
		seen[e.Name] = true

		if e.Kind == "" {
			errs = append(errs, fmt.Errorf("%s: kind is required", label))
		}
		if e.Reinstall != "" && e.Reinstall != ReinstallAlways {
			errs = append(errs, fmt.Errorf("%s: reinstall must be empty or %q", label, ReinstallAlways))
		}
		for _, req := range e.Requires {
			if req == e.Name {
				errs = append(errs, fmt.Errorf("%s: cannot require itself", label))
			}
		}
		for _, p := range e.Platforms {
			if strings.Contains(p, "_") {
				if _, err := ParseKey(p); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", label, err))
				}
			} else if p == "" {
				errs = append(errs, fmt.Errorf("%s: empty platform", label))
			}
		}
	}
	if len(errs) == 0 {
		if _, err := m.Order(); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
