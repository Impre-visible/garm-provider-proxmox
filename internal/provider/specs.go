// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudbase/garm-provider-common/cloudconfig"
	"github.com/invopop/jsonschema"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
)

var identRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\-_]*$`)

// ExtraSpecs are the per-pool settings a GARM pool can set in its
// extra_specs JSON document. They override the provider config and the
// flavor for the VMs of that pool.
type ExtraSpecs struct {
	Cores    *int     `json:"cores,omitempty" jsonschema:"minimum=1,description=Number of vCPU cores. Overrides the flavor."`
	MemoryMB *int     `json:"memory_mb,omitempty" jsonschema:"minimum=16,description=Memory in MiB. Overrides the flavor."`
	DiskGB   *int     `json:"disk_gb,omitempty" jsonschema:"minimum=1,description=Minimum boot disk size in GiB. Overrides the flavor."`
	Nodes    []string `json:"nodes,omitempty" jsonschema:"description=Nodes the VMs of this pool may be created on. Overrides vm.nodes."`
	Bridge   string   `json:"bridge,omitempty" jsonschema:"description=Bridge for net0. Overrides vm.bridge."`
	VLAN     *int     `json:"vlan,omitempty" jsonschema:"minimum=0,maximum=4094,description=VLAN tag for net0 (0 means untagged). Overrides vm.vlan."`

	ExtraPackages   []string `json:"extra_packages,omitempty" jsonschema:"description=Packages cloud-init installs on the VM."`
	DisableUpdates  bool     `json:"disable_updates,omitempty" jsonschema:"description=Skip the package upgrade cloud-init runs at boot."`
	EnableBootDebug bool     `json:"enable_boot_debug,omitempty" jsonschema:"description=Run the runner install script with set -x."`

	cloudconfig.CloudConfigSpec
}

// ParseExtraSpecs decodes and checks extra specs. Unknown keys are ignored
// so that settings GARM adds for itself do not break pools.
func ParseExtraSpecs(raw json.RawMessage) (ExtraSpecs, error) {
	var s ExtraSpecs
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, fmt.Errorf("invalid extra_specs: %w", err)
	}
	return s, s.Validate()
}

// Validate checks the extra specs values.
func (s ExtraSpecs) Validate() error {
	var errs []error
	if s.Cores != nil && *s.Cores < 1 {
		errs = append(errs, errors.New("extra_specs.cores must be at least 1"))
	}
	if s.MemoryMB != nil && *s.MemoryMB < 16 {
		errs = append(errs, errors.New("extra_specs.memory_mb must be at least 16"))
	}
	if s.DiskGB != nil && *s.DiskGB < 1 {
		errs = append(errs, errors.New("extra_specs.disk_gb must be at least 1"))
	}
	if s.VLAN != nil && (*s.VLAN < 0 || *s.VLAN > 4094) {
		errs = append(errs, errors.New("extra_specs.vlan must be between 0 and 4094"))
	}
	for _, n := range s.Nodes {
		if !identRe.MatchString(n) {
			errs = append(errs, fmt.Errorf("extra_specs.nodes: invalid node name %q", n))
		}
	}
	if s.Bridge != "" && !identRe.MatchString(s.Bridge) {
		errs = append(errs, fmt.Errorf("extra_specs.bridge: invalid bridge name %q", s.Bridge))
	}
	return errors.Join(errs...)
}

// decodeEnvExtraSpecs decodes the GARM_POOL_EXTRASPECS value, which GARM
// base64-encodes. Plain JSON is accepted too.
func decodeEnvExtraSpecs(v string) (json.RawMessage, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if strings.HasPrefix(v, "{") {
		return json.RawMessage(v), nil
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("extra specs are neither JSON nor base64: %w", err)
	}
	return json.RawMessage(b), nil
}

// hardware is the resolved VM size and network of a new runner.
type hardware struct {
	Cores    int
	MemoryMB int
	DiskGB   int
	Bridge   string
	VLAN     int
	Nodes    []string
}

func resolveHardware(cfg *config.Config, flavor config.Flavor, s ExtraSpecs) hardware {
	h := hardware{
		Cores:    flavor.Cores,
		MemoryMB: flavor.MemoryMB,
		DiskGB:   flavor.DiskGB,
		Bridge:   cfg.VM.Bridge,
		VLAN:     cfg.VM.VLAN,
		Nodes:    cfg.VM.Nodes,
	}
	if s.Cores != nil {
		h.Cores = *s.Cores
	}
	if s.MemoryMB != nil {
		h.MemoryMB = *s.MemoryMB
	}
	if s.DiskGB != nil {
		h.DiskGB = *s.DiskGB
	}
	if s.Bridge != "" {
		h.Bridge = s.Bridge
	}
	if s.VLAN != nil {
		h.VLAN = *s.VLAN
	}
	if len(s.Nodes) > 0 {
		h.Nodes = s.Nodes
	}
	return h
}

func schemaJSON(v any) (string, error) {
	r := jsonschema.Reflector{AllowAdditionalProperties: true, ExpandedStruct: true}
	b, err := json.MarshalIndent(r.Reflect(v), "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}
