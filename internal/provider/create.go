// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cloudbase/garm-provider-common/cloudconfig"
	commonParams "github.com/cloudbase/garm-provider-common/params"
	commonUtil "github.com/cloudbase/garm-provider-common/util"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

// maxCloneAttempts bounds the clone retries when another process takes the
// chosen VMID first.
const maxCloneAttempts = 10

// maxVMIDChecks bounds the number of VMIDs checked for one creation.
const maxVMIDChecks = 100

// instanceNameRe matches names that are valid as Proxmox VM names (DNS
// labels) and as file names.
var instanceNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// placement says where a VM is cloned from and to.
type placement struct {
	node     string // node the new VM runs on
	srcNode  string // node of the template
	srcVMID  int    // VMID of the template
	srcName  string // name of the template
	crossing bool   // the clone goes to another node (shared storage only)
}

// CreateInstance clones the template, injects the cloud-init data, tags and
// starts the VM.
//
// On failure it removes what it created and returns an instance with status
// "error" and a provider fault, with a nil error: GARM only reads the output
// of a provider that exits with code 0, and shows the fault to the user.
func (p *Provider) CreateInstance(ctx context.Context, bootstrap commonParams.BootstrapInstance) (commonParams.ProviderInstance, error) {
	log := p.log.With("command", "CreateInstance", "instance", bootstrap.Name, "pool_id", bootstrap.PoolID)

	inst, err := p.createInstance(ctx, bootstrap)
	if err != nil {
		log.Error("instance creation failed", "error", err)
		return p.errorInstance(bootstrap, err), nil
	}
	log.Info("instance created", "vmid", inst.vmid, "node", inst.node)
	return inst.ProviderInstance, nil
}

type createdInstance struct {
	commonParams.ProviderInstance
	vmid int
	node string
}

// errorInstance builds the instance GARM records for a failed creation.
func (p *Provider) errorInstance(bootstrap commonParams.BootstrapInstance, err error) commonParams.ProviderInstance {
	name := bootstrap.Name
	if name == "" {
		name = "unknown"
	}
	return commonParams.ProviderInstance{
		ProviderID:    name,
		Name:          name,
		OSType:        bootstrap.OSType,
		OSArch:        bootstrap.OSArch,
		Status:        commonParams.InstanceError,
		ProviderFault: []byte(faultMessage(err)),
	}
}

// faultMessage turns an error into a message for the GARM user.
func faultMessage(err error) string {
	msg := err.Error()
	if pve.IsForbidden(err) {
		msg += " (the Proxmox API token lacks a privilege: see docs/privileges.md)"
	}
	return "garm-provider-proxmox: " + msg
}

func (p *Provider) createInstance(ctx context.Context, bootstrap commonParams.BootstrapInstance) (*createdInstance, error) {
	name := bootstrap.Name
	if !instanceNameRe.MatchString(name) {
		return nil, fmt.Errorf("instance name %q is not a valid VM name (letters, digits and dashes, at most 63 characters)", name)
	}
	if bootstrap.OSType != commonParams.Linux {
		return nil, fmt.Errorf("unsupported OS type %q: only linux runners are supported", bootstrap.OSType)
	}
	if bootstrap.PoolID == "" {
		return nil, errors.New("missing pool ID")
	}

	specs, err := ParseExtraSpecs(bootstrap.ExtraSpecs)
	if err != nil {
		return nil, err
	}
	flavor, err := p.cfg.ResolveFlavor(bootstrap.Flavor)
	if err != nil {
		return nil, err
	}
	hw := resolveHardware(p.cfg, flavor, specs)
	tmplRef, err := p.cfg.ResolveTemplate(bootstrap.Image)
	if err != nil {
		return nil, err
	}

	userData, err := p.userData(bootstrap, specs)
	if err != nil {
		return nil, err
	}

	guests, err := p.api.Guests(ctx)
	if err != nil {
		return nil, err
	}
	for _, g := range guests {
		if g.Name == name && p.cfg.InRange(g.VMID) && g.Type == "qemu" && !g.Template {
			return nil, fmt.Errorf("a VM named %s already exists (VMID %d)", name, g.VMID)
		}
	}

	plc, err := p.choosePlacement(ctx, guests, tmplRef, hw.Nodes)
	if err != nil {
		return nil, err
	}

	vmid, err := p.cloneWithFreeVMID(ctx, guests, plc, pve.CloneSpec{
		Name:        name,
		Description: p.description(bootstrap.PoolID),
		Pool:        p.cfg.VM.Pool,
		Storage:     p.cfg.VM.Storage,
		Full:        p.cfg.VM.CloneMode == config.CloneFull,
	})
	if err != nil {
		return nil, err
	}
	log := p.log.With("instance", name, "vmid", vmid, "node", plc.node)
	log.Info("VM cloned", "template", plc.srcName, "template_vmid", plc.srcVMID)

	if err := p.configureAndStart(ctx, plc.node, vmid, name, bootstrap.PoolID, hw, userData); err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if cerr := p.destroy(cctx, plc.node, vmid, name); cerr != nil {
			log.Error("cleanup of the failed VM failed: remove it by hand", "error", cerr)
			return nil, fmt.Errorf("%w (cleanup of VM %d also failed: %w)", err, vmid, cerr)
		}
		log.Info("failed VM removed")
		return nil, err
	}

	return &createdInstance{
		ProviderInstance: commonParams.ProviderInstance{
			ProviderID: name,
			Name:       name,
			OSType:     bootstrap.OSType,
			OSArch:     bootstrap.OSArch,
			Status:     commonParams.InstanceRunning,
		},
		vmid: vmid,
		node: plc.node,
	}, nil
}

// runnerPathScript runs as root before the runner is installed. The runner
// keeps, for every job, the PATH of its install script: a login shell of
// the runner user. On Debian, that PATH has no sbin folder, and has
// ~/.local/bin only when that folder exists, which it does not on a new VM.
// GitHub-hosted runners have all of them and ~/.cargo/bin: workflows install
// tools in the user folders, and run programs such as nft from sbin.
const (
	runnerPathScriptName = "00-garm-provider-proxmox-path"
	runnerPathProfile    = "/etc/profile.d/garm-runner-path.sh"
	runnerPathScript     = `#!/bin/sh
# Written by garm-provider-proxmox: the PATH folders that GitHub-hosted
# runners have.
cat >` + runnerPathProfile + ` <<'END'
PATH="$HOME/.local/bin:$HOME/.cargo/bin:$PATH"
for d in /usr/local/sbin /usr/sbin /sbin; do
	case ":$PATH:" in *":$d:"*) ;; *) PATH="$PATH:$d" ;; esac
done
unset d
END
`
)

// userData renders the cloud-init user data with garm-provider-common, like
// the official providers do.
func (p *Provider) userData(bootstrap commonParams.BootstrapInstance, specs ExtraSpecs) (string, error) {
	tools, err := commonUtil.GetTools(bootstrap.OSType, bootstrap.OSArch, bootstrap.Tools)
	if err != nil {
		return "", fmt.Errorf("selecting the runner download: %w", err)
	}
	// The pre-install scripts of the pool run after this one, and replace
	// it if they use its name.
	cc := specs.CloudConfigSpec
	scripts := map[string][]byte{runnerPathScriptName: []byte(runnerPathScript)}
	maps.Copy(scripts, cc.PreInstallScripts)
	cc.PreInstallScripts = scripts
	if bootstrap.ExtraSpecs, err = json.Marshal(cc); err != nil {
		return "", err
	}
	bootstrap.UserDataOptions.DisableUpdatesOnBoot = specs.DisableUpdates
	bootstrap.UserDataOptions.ExtraPackages = specs.ExtraPackages
	bootstrap.UserDataOptions.EnableBootDebug = specs.EnableBootDebug
	ud, err := cloudconfig.GetCloudConfig(bootstrap, tools, bootstrap.Name)
	if err != nil {
		return "", fmt.Errorf("generating cloud-init user data: %w", err)
	}
	return ud, nil
}

// choosePlacement finds the template and the node for a new VM. It prefers
// the allowed online node with the most free memory.
func (p *Provider) choosePlacement(ctx context.Context, guests []pve.Guest, ref string, allowed []string) (placement, error) {
	var templates, others []pve.Guest
	vmid, byID := config.ParseVMID(ref)
	for _, g := range guests {
		if g.Type != "qemu" {
			continue
		}
		if (byID && g.VMID == vmid) || (!byID && g.Name == ref) {
			if g.Template {
				templates = append(templates, g)
			} else {
				others = append(others, g)
			}
		}
	}
	if len(templates) == 0 && len(others) > 0 {
		return placement{}, fmt.Errorf("VM %d (%s) is not a template: convert it to a template first", others[0].VMID, others[0].Name)
	}
	if len(templates) == 0 {
		return placement{}, fmt.Errorf("template %q not found (or the API token cannot see it)", ref)
	}

	nodes, err := p.api.Nodes(ctx)
	if err != nil {
		return placement{}, err
	}
	free := map[string]uint64{}
	online := map[string]bool{}
	for _, n := range nodes {
		if !n.Online {
			continue
		}
		online[n.Name] = true
		if n.MaxMem > n.Mem {
			free[n.Name] = n.MaxMem - n.Mem
		}
	}
	isAllowed := func(n string) bool {
		return online[n] && (len(allowed) == 0 || slices.Contains(allowed, n))
	}

	var candidates []placement
	hasTemplate := map[string]bool{}
	for _, t := range templates {
		hasTemplate[t.Node] = true
		if isAllowed(t.Node) {
			candidates = append(candidates, placement{node: t.Node, srcNode: t.Node, srcVMID: t.VMID, srcName: t.Name})
		}
	}
	if p.cfg.VM.CrossNodeClone {
		src := templates[0]
		for n := range online {
			if !hasTemplate[n] && isAllowed(n) {
				candidates = append(candidates, placement{node: n, srcNode: src.Node, srcVMID: src.VMID, srcName: src.Name, crossing: true})
			}
		}
	}
	if len(candidates) == 0 {
		where := make([]string, 0, len(templates))
		for _, t := range templates {
			where = append(where, t.Node)
		}
		return placement{}, fmt.Errorf("no allowed online node has template %q (found on: %s)", ref, strings.Join(where, ", "))
	}

	// Most free memory first; shuffle first so that ties are spread.
	rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	slices.SortStableFunc(candidates, func(a, b placement) int {
		switch {
		case free[a.node] > free[b.node]:
			return -1
		case free[a.node] < free[b.node]:
			return 1
		}
		return 0
	})
	return candidates[0], nil
}

// cloneWithFreeVMID clones the template to a free VMID of the configured
// range. Several provider processes may run at the same time, so the VMID
// is picked at random and the clone is retried with another one when
// Proxmox reports the VMID as taken.
func (p *Provider) cloneWithFreeVMID(ctx context.Context, guests []pve.Guest, plc placement, spec pve.CloneSpec) (int, error) {
	used := make(map[int]bool, len(guests))
	for _, g := range guests {
		used[g.VMID] = true
	}
	var ids []int
	for id := p.cfg.VM.VMIDMin; id <= p.cfg.VM.VMIDMax; id++ {
		if !used[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return 0, fmt.Errorf("no free VMID in the range %d-%d: raise vm.vmid_max or lower the pool max_runners",
			p.cfg.VM.VMIDMin, p.cfg.VM.VMIDMax)
	}
	rand.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })

	if plc.crossing {
		spec.Target = plc.node
	}
	attempts, checks := 0, 0
	for _, id := range ids {
		if attempts >= maxCloneAttempts || checks >= maxVMIDChecks {
			break
		}
		if !p.cfg.InRange(id) {
			// Defensive: never clone outside the configured range.
			continue
		}
		checks++
		ok, err := p.api.VMIDFree(ctx, id)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		attempts++
		spec.NewID = id
		err = p.api.Clone(ctx, plc.srcNode, plc.srcVMID, spec)
		if !spec.Full && pve.IsLinkedCloneUnsupported(err) {
			// Proxmox refused before creating anything: copy instead.
			p.log.Warn("the template storage cannot hold linked clones, using a full clone: "+
				"set vm.clone_mode = \"full\" (init does it when you run it again)", "template_vmid", plc.srcVMID)
			spec.Full = true
			err = p.api.Clone(ctx, plc.srcNode, plc.srcVMID, spec)
		}
		if err == nil {
			return id, nil
		}
		if pve.IsVMIDConflict(err) {
			p.log.Debug("VMID taken by another process, trying another one", "vmid", id)
			continue
		}
		p.cleanupFailedClone(ctx, plc.node, id, spec.Name)
		return 0, err
	}
	return 0, fmt.Errorf("could not allocate a VMID in the range %d-%d after %d attempts",
		p.cfg.VM.VMIDMin, p.cfg.VM.VMIDMax, attempts)
}

// cleanupFailedClone removes what a failed clone may have left behind.
// Proxmox normally removes it itself. The VM is removed only if it has the
// expected name and this controller's description marker.
func (p *Provider) cleanupFailedClone(ctx context.Context, node string, vmid int, name string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	vm, err := p.api.VM(cctx, node, vmid)
	if err != nil {
		return
	}
	if vm.Config == nil || vm.Config.Name != name || !p.hasDescriptionMarker(vm.Config.Description) {
		return
	}
	if err := p.destroy(cctx, node, vmid, name); err != nil {
		p.log.Error("cleanup of a failed clone failed: remove it by hand", "vmid", vmid, "error", err)
	}
}

// net0 returns the new value of net0 and its MAC address ("" when Proxmox
// has yet to pick one).
func (p *Provider) net0(current string, vmid int, hw hardware) (string, string) {
	v := current
	if n := netConfig(current, hw.Bridge, hw.VLAN, hw.Bridge != ""); n != "" {
		v = n
	}
	if v == "" {
		return "", ""
	}
	if !p.cfg.VM.RandomMAC {
		url, err := config.NormalizeAPIURL(p.cfg.Proxmox.APIURL)
		if err != nil {
			url = p.cfg.Proxmox.APIURL
		}
		v = withMAC(v, stableMAC(p.controllerID, url, vmid))
	}
	return v, netMAC(v)
}

// configureAndStart sets the tags, hardware and cloud-init data of a fresh
// clone, then starts it.
func (p *Provider) configureAndStart(ctx context.Context, node string, vmid int, name, poolID string, hw hardware, userData string) error {
	vm, err := p.api.VM(ctx, node, vmid)
	if err != nil {
		return err
	}
	cfg := vm.Config

	set := map[string]string{
		"tags": strings.Join([]string{TagManaged, p.controllerTag(), poolTag(poolID)}, ";"),
	}
	if hw.Cores > 0 {
		set["cores"] = strconv.Itoa(hw.Cores)
	}
	if hw.MemoryMB > 0 {
		set["memory"] = strconv.Itoa(hw.MemoryMB)
	}
	net0, mac := p.net0(cfg.Nets["net0"], vmid, hw)
	if net0 != cfg.Nets["net0"] {
		set["net0"] = net0
	}

	ciSet, ciDel, err := p.attachCloudInit(ctx, node, vmid, name, cfg, userData, mac)
	if err != nil {
		return err
	}
	for k, v := range ciSet {
		set[k] = v
	}
	if err := p.api.SetConfig(ctx, node, vmid, set, ciDel); err != nil {
		return err
	}

	if hw.DiskGB > 0 {
		key, disk, err := bootDisk(cfg)
		if err != nil {
			return err
		}
		size, err := diskSizeBytes(disk)
		if err != nil {
			return fmt.Errorf("reading the size of %s: %w", key, err)
		}
		want := int64(hw.DiskGB) << 30
		if size < want {
			if err := p.api.ResizeDisk(ctx, node, vmid, key, fmt.Sprintf("%dG", hw.DiskGB)); err != nil {
				return err
			}
		}
	}

	return p.api.Start(ctx, node, vmid)
}
