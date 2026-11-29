package listener

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// RunnerType is the authoritative typed shape of one runner-type config entry
// (ADR-0001 "Per-runner-type configuration"; #110). Each entry describes one
// homogeneous class of ephemeral runner and maps to exactly one GitHub scale
// set. Go is the single parser of record (ADR-0003): it reads the whole entry,
// then passes only the per-job fields a provision needs (image, devices,
// runtime, build tool, Docker socket) across the shell-out boundary to the bash
// provisioner -- bash never parses this config.
type RunnerType struct {
	// Name is the operator-facing identifier for this type, unique across the
	// config (used in logs and to disambiguate listener instances).
	Name string `yaml:"name"`
	// ScaleSet is the GitHub scale set this type binds to. Scale sets are
	// homogeneous, so the mapping is strictly one type -> one scale set (#112);
	// it must be unique across the config.
	//
	// It is an IDENTIFIER, not a routing target: a workflow's runs-on is matched
	// against the scale set's LABELS, not against its name. The two coincide
	// only when the scale set was created with its name as its single label.
	ScaleSet string `yaml:"scale_set"`
	// RunnerGroup is the GitHub runner group the scale set lives in. Optional;
	// empty means DefaultRunnerGroup, so a config written before the field
	// existed keeps its meaning.
	//
	// A scale set name is unique only WITHIN a runner group. The
	// high-availability layout (deploy/README.md) gives every host the same
	// scale set name in its own group, so the group is part of which scale set
	// a listener serves: every lookup is made in this group, never across all
	// of them (see ResolveScaleSet).
	RunnerGroup string `yaml:"runner_group"`
	// Labels are the runs-on labels workflows target this type with.
	//
	// THIS IS THE ROUTING KEY. They are fixed on the scale set when it is
	// created (see RoutingLabels / EnsureScaleSet) and used verbatim -- the
	// scale set name is never added to them. A type that wants name and routing
	// key to coincide sets these to exactly the ScaleSet value.
	Labels []string `yaml:"labels"`
	// Image is the container image jobs of this type run in. Operators are
	// expected to pin it by digest (the schema does not enforce digest form, but
	// the GPU example and docs do).
	Image string `yaml:"image"`
	// Devices are the host device nodes passed through to the job container
	// (precise --device passthrough, no --privileged -- ADR-0001). Empty for a
	// plain CPU type.
	Devices []string `yaml:"devices"`
	// Runtime is the container runtime / hardware shim (e.g. "nvidia" for GPU,
	// or a stronger sandbox like "gvisor"/"kata" later). Empty = the engine
	// default.
	Runtime string `yaml:"runtime"`
	// BuildTool is the daemonless image builder this type offers jobs (e.g.
	// "kaniko", "buildkit"). Empty = none.
	BuildTool string `yaml:"build_tool"`
	// DockerSocket opts this type into root-equivalent access to the host
	// Docker daemon through this socket path. Empty = off.
	DockerSocket string `yaml:"docker_socket"`
	// Concurrency is the worker-pool sizing for this type. Auto by default
	// (sized from host capacity, e.g. GPU count -- #113).
	Concurrency Concurrency `yaml:"concurrency"`
}

// Concurrency is a runner type's worker-pool sizing policy. The zero value is
// reactive live-admission (ADR-0005, #163): the listener admits each job
// against live per-resource headroom, keeping Reserve percent free, so the
// concurrent-runner count emerges rather than being configured. A GPU type opts
// into device-count sizing with an explicit mode: auto, or into shared-GPU
// admission by declared VRAM with mode: vram (#180, ADR-0007).
type Concurrency struct {
	// Mode is "auto" (size from a detected host device count -- GPU), "vram"
	// (admit gpu jobs by the VRAM they declare, per GPU -- #180), or empty
	// (reactive CPU/RAM live-admission, the default).
	Mode string `yaml:"mode"`
	// Reserve is the percent of each resource to keep free under reactive
	// admission. Zero means the default (defaultReservePercent, or
	// defaultVRAMReservePercent for mode: vram); it is upward-only -- an
	// operator raises it to leave more headroom for co-tenant work, and values
	// below the mode's floor (10, or 20 for vram) are rejected.
	Reserve int `yaml:"reserve"`
}

// EffectiveRunnerGroup is the runner group this type's scale set lives in:
// the configured runner_group, else DefaultRunnerGroup. It is never empty --
// an empty group would mean "search every group", which is ambiguous as soon
// as two groups hold a scale set of the same name.
func (rt RunnerType) EffectiveRunnerGroup() string {
	if rt.RunnerGroup != "" {
		return rt.RunnerGroup
	}
	return DefaultRunnerGroup
}

// DeviceSized reports whether this type sizes its pool from a detected device
// count (mode: auto -- GPU) rather than reactive live-admission (the default).
func (c Concurrency) DeviceSized() bool {
	return c.Mode == concurrencyAuto
}

// VRAMShared reports whether this type admits gpu jobs by the VRAM they
// declare, several to a GPU when their declarations fit (mode: vram, #180).
func (c Concurrency) VRAMShared() bool {
	return c.Mode == concurrencyVRAM
}

// reserveFloor is the lowest explicit Reserve this mode accepts: the stricter
// VRAM floor for mode: vram, the cpu/RAM floor otherwise.
func (c Concurrency) reserveFloor() int {
	if c.VRAMShared() {
		return minVRAMReservePercent
	}
	return minReservePercent
}

const (
	concurrencyAuto = "auto"
	concurrencyVRAM = "vram"

	// defaultReservePercent is the per-resource headroom kept free when a
	// reactive type does not set Reserve; minReservePercent is the floor an
	// explicit Reserve may not go below (Reserve is upward-only).
	defaultReservePercent = 10
	minReservePercent     = 10

	// The same for VRAM under mode: vram (#180). Stricter than the cpu floor:
	// a VRAM overshoot is an OOM, not a slowdown.
	defaultVRAMReservePercent = 20
	minVRAMReservePercent     = 20
)

// config is the on-disk YAML document: a single top-level runner_types list.
type config struct {
	RunnerTypes []RunnerType `yaml:"runner_types"`
}

// LoadConfig reads, parses and validates the runner-type config at path,
// returning the typed []RunnerType or a clear non-zero error (#111). It is the
// authoritative parser (ADR-0003). It fails closed: a missing file, malformed
// YAML, or any validation failure (missing required field, empty list,
// duplicate name/scale set, bad concurrency) yields an error, never a partial
// or silently-defaulted config.
//
// Decoding is strict (KnownFields): an unrecognised key -- a typo'd knob like
// "reserv" for "reserve", or a field removed by a schema change -- fails the
// load naming the offending field, rather than decoding into nothing and
// leaving the real field at its zero value. Configuration never fails silently.
func LoadConfig(path string) ([]RunnerType, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read runner-type config %s: %w", path, err)
	}
	var doc config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	// io.EOF is an empty document, not a parse failure: leave doc zero and let
	// validate report the operator-facing "at least one runner type" error.
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse runner-type config %s: %w", path, err)
	}
	if err := validate(doc.RunnerTypes); err != nil {
		return nil, fmt.Errorf("invalid runner-type config %s: %w", path, err)
	}
	return doc.RunnerTypes, nil
}

// validate enforces the schema's required fields and value constraints across
// all entries, returning the first violation found.
func validate(types []RunnerType) error {
	if len(types) == 0 {
		return fmt.Errorf("at least one runner type is required")
	}
	seenName := make(map[string]bool, len(types))
	// Scale set names are unique per runner group, so uniqueness is checked on
	// the (group, name) pair: the same name in two groups is the HA layout.
	type groupedScaleSet struct{ group, name string }
	seenScaleSet := make(map[groupedScaleSet]bool, len(types))
	for i, rt := range types {
		where := fmt.Sprintf("runner type #%d", i+1)
		if rt.Name != "" {
			where = fmt.Sprintf("runner type %q", rt.Name)
		}
		if rt.Name == "" {
			return fmt.Errorf("%s: name is required", where)
		}
		if rt.ScaleSet == "" {
			return fmt.Errorf("%s: scale_set is required", where)
		}
		if len(rt.Labels) == 0 {
			return fmt.Errorf("%s: at least one label is required", where)
		}
		if rt.Image == "" {
			return fmt.Errorf("%s: image is required", where)
		}
		if seenName[rt.Name] {
			return fmt.Errorf("duplicate runner type name %q", rt.Name)
		}
		seenName[rt.Name] = true
		if err := validateRunnerGroup(rt.RunnerGroup); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		key := groupedScaleSet{rt.EffectiveRunnerGroup(), rt.ScaleSet}
		if seenScaleSet[key] {
			return fmt.Errorf("%s: scale set %q in runner group %q is already bound to another runner type (one type -> one scale set)", where, rt.ScaleSet, key.group)
		}
		seenScaleSet[key] = true
		if err := validateConcurrency(rt.Concurrency); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if err := validateBuildTool(rt.BuildTool); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if err := validateDockerSocket(rt.DockerSocket); err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
	}
	return nil
}

// validateRunnerGroup rejects a runner_group that cannot name a GitHub runner
// group: surrounding whitespace (a quoting slip that would make the lookup
// silently find nothing) or a control character. Inner spaces are allowed --
// GitHub group names may contain them. Empty means the Default group.
func validateRunnerGroup(group string) error {
	if group == "" {
		return nil
	}
	if strings.TrimSpace(group) != group {
		return fmt.Errorf("runner_group %q must not start or end with whitespace", group)
	}
	if strings.ContainsFunc(group, unicode.IsControl) {
		return fmt.Errorf("runner_group %q must not contain control characters", group)
	}
	return nil
}

// validateDockerSocket checks the host path before it is used in a volume spec.
func validateDockerSocket(path string) error {
	if path == "" {
		return nil
	}
	if !strings.HasPrefix(path, "/") || filepath.Clean(path) != path {
		return fmt.Errorf("docker_socket %q must be a clean absolute path", path)
	}
	if strings.Contains(path, ":") || strings.ContainsFunc(path, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return fmt.Errorf("docker_socket %q must not contain colons, whitespace, or control characters", path)
	}
	return nil
}

// Recognised daemonless build tools (#118/#119). Empty/none means the type
// builds no images; kaniko/buildkit route build jobs to the daemonless build
// seam (lib/runner-build.sh). Anything else fails closed -- the authoritative
// parser rejects a typo rather than silently routing nowhere.
const (
	buildToolNone     = "none"
	buildToolKaniko   = "kaniko"
	buildToolBuildKit = "buildkit"
)

// validateBuildTool enforces that a type's build_tool is one the build seam can
// route to (or empty/none).
func validateBuildTool(tool string) error {
	switch tool {
	case "", buildToolNone, buildToolKaniko, buildToolBuildKit:
		return nil
	default:
		return fmt.Errorf("unknown build_tool %q (want kaniko, buildkit, or none)", tool)
	}
}

// validateConcurrency checks the per-type concurrency block: the mode must be
// recognised (empty = reactive, "auto" = device-sized, or "vram" = shared-GPU
// admission), and an explicit reserve must be at or above the mode's
// upward-only minimum. The removed "fixed" mode
// now fails closed, so a stale config surfaces a clear migration error.
func validateConcurrency(c Concurrency) error {
	switch c.Mode {
	case "", concurrencyAuto, concurrencyVRAM:
	default:
		return fmt.Errorf("unknown concurrency mode %q (want auto, vram, or empty for reactive live-admission)", c.Mode)
	}
	if floor := c.reserveFloor(); c.Reserve != 0 && c.Reserve < floor {
		return fmt.Errorf("concurrency reserve is upward-only, minimum %d for mode %q (got %d)", floor, c.Mode, c.Reserve)
	}
	return nil
}
