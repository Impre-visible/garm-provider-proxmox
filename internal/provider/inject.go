// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	proxmox "github.com/luthermonson/go-proxmox"

	"github.com/Impre-visible/garm-provider-proxmox/internal/cloudinit"
	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

// isoFileName is the name of the NoCloud ISO of an instance.
func isoFileName(name string) string { return name + "-cidata.iso" }

// snippetFileNames are the names of the user-data and meta-data snippets
// of an instance.
func snippetFileNames(name string) (user, meta string) {
	return name + "-user-data.yaml", name + "-meta-data.yaml"
}

// attachCloudInit stores the cloud-init data of a new VM and returns the
// config changes that attach it.
func (p *Provider) attachCloudInit(ctx context.Context, node string, vmid int, name string, cfg *proxmox.VirtualMachineConfig, userData string) (map[string]string, []string, error) {
	switch p.cfg.CloudInit.Method {
	case config.CloudInitISO:
		return p.attachISO(ctx, node, name, cfg, userData)
	case config.CloudInitSnippet:
		return p.attachSnippet(ctx, node, vmid, name, cfg, userData)
	default:
		return nil, nil, fmt.Errorf("unknown cloud-init method %q", p.cfg.CloudInit.Method)
	}
}

// attachISO uploads a NoCloud ISO and attaches it as a CD-ROM. The
// Proxmox cloud-init drives of the template are removed so that the guest
// sees a single NoCloud source.
func (p *Provider) attachISO(ctx context.Context, node, name string, cfg *proxmox.VirtualMachineConfig, userData string) (map[string]string, []string, error) {
	file := isoFileName(name)
	if !cloudinit.ValidFileName(file) {
		return nil, nil, fmt.Errorf("invalid ISO file name %q", file)
	}
	iso, err := cloudinit.NoCloudISO(userData, cloudinit.MetaData(name, name), "")
	if err != nil {
		return nil, nil, err
	}
	storage := p.cfg.CloudInit.Storage
	if err := p.api.UploadISO(ctx, node, storage, file, iso); err != nil {
		return nil, nil, fmt.Errorf("%w (does storage %q accept ISO images on node %s?)", err, storage, node)
	}

	var slot string
	var del []string
	disks := cfg.MergeDisks()
	for _, k := range sortedKeys(disks) {
		v := disks[k]
		if !isCloudInitDrive(v) {
			continue
		}
		if slot == "" && (strings.HasPrefix(k, "ide") || strings.HasPrefix(k, "sata")) {
			slot = k // replace it: Proxmox frees the replaced cloud-init volume
			continue
		}
		del = append(del, k)
	}
	if slot == "" {
		slot, err = freeDriveSlot(cfg, nil)
		if err != nil {
			return nil, nil, err
		}
	}
	set := map[string]string{
		slot: fmt.Sprintf("%s:iso/%s,media=cdrom", storage, file),
	}
	if cfg.CICustom != "" {
		del = append(del, "cicustom")
	}
	return set, del, nil
}

// attachSnippet writes the user-data and meta-data snippets over SSH and
// points the Proxmox cloud-init drive at them with cicustom.
func (p *Provider) attachSnippet(ctx context.Context, node string, vmid int, name string, cfg *proxmox.VirtualMachineConfig, userData string) (map[string]string, []string, error) {
	if p.snippets == nil {
		return nil, nil, errors.New("the snippet method needs [cloud_init.ssh] settings")
	}
	userFile, metaFile := snippetFileNames(name)
	if err := p.snippets.Write(ctx, node, userFile, []byte(userData)); err != nil {
		return nil, nil, err
	}
	if err := p.snippets.Write(ctx, node, metaFile, []byte(cloudinit.MetaData(name, name))); err != nil {
		return nil, nil, err
	}
	storage := p.cfg.CloudInit.Storage
	set := map[string]string{
		"cicustom": fmt.Sprintf("user=%s:snippets/%s,meta=%s:snippets/%s", storage, userFile, storage, metaFile),
	}
	hasDrive := false
	for _, v := range cfg.MergeDisks() {
		if isCloudInitDrive(v) {
			hasDrive = true
			break
		}
	}
	if !hasDrive {
		_, disk, err := bootDisk(cfg)
		if err != nil {
			return nil, nil, err
		}
		vol, _ := property(disk, "")
		diskStorage, _, ok := strings.Cut(vol, ":")
		if !ok {
			return nil, nil, fmt.Errorf("cannot read the storage of the boot disk of VM %d", vmid)
		}
		slot, err := freeDriveSlot(cfg, nil)
		if err != nil {
			return nil, nil, err
		}
		set[slot] = diskStorage + ":cloudinit"
	}
	// Without an ipconfig, Proxmox writes a network config with no address
	// for the interface. Ask for DHCP unless the template sets something.
	if _, ok := cfg.IPConfigs["ipconfig0"]; !ok {
		set["ipconfig0"] = "ip=dhcp"
	}
	return set, nil, nil
}

// cloudInitArtifacts returns the ISO volumes and snippet files referenced by
// a VM config that belong to instance name.
func cloudInitArtifacts(cfg *proxmox.VirtualMachineConfig, name string) (isos []string, snippets []string) {
	if cfg == nil {
		return nil, nil
	}
	iso := ":iso/" + isoFileName(name)
	for _, v := range cfg.MergeDisks() {
		vol, _ := property(v, "")
		if strings.HasSuffix(vol, iso) {
			isos = append(isos, vol)
		}
	}
	userFile, metaFile := snippetFileNames(name)
	for _, part := range strings.Split(cfg.CICustom, ",") {
		_, vol, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.HasSuffix(vol, ":snippets/"+userFile) {
			snippets = append(snippets, userFile)
		}
		if strings.HasSuffix(vol, ":snippets/"+metaFile) {
			snippets = append(snippets, metaFile)
		}
	}
	return isos, snippets
}

// destroy stops and deletes a VM, then removes its cloud-init data. It
// does not check ownership: callers do.
func (p *Provider) destroy(ctx context.Context, node string, vmid int, name string) error {
	vm, err := p.vmNamed(ctx, node, vmid, name)
	if err != nil {
		return err
	}
	var isos, snippets []string
	if vm != nil {
		isos, snippets = cloudInitArtifacts(vm.Config, name)
		if err := p.deleteVM(ctx, vm, name); err != nil {
			return err
		}
	}

	// Remove the files the configured method creates even if the VM config
	// did not reference them yet (creation failed before attaching them).
	switch p.cfg.CloudInit.Method {
	case config.CloudInitISO:
		isos = appendUnique(isos, fmt.Sprintf("%s:iso/%s", p.cfg.CloudInit.Storage, isoFileName(name)))
	case config.CloudInitSnippet:
		u, m := snippetFileNames(name)
		snippets = appendUnique(appendUnique(snippets, u), m)
	}

	var errs []error
	for _, volid := range isos {
		storage, _, _ := strings.Cut(volid, ":")
		if err := p.api.DeleteVolume(ctx, node, storage, volid); err != nil && !pve.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if len(snippets) > 0 {
		if p.snippets == nil {
			p.log.Warn("cannot remove snippets without [cloud_init.ssh] settings", "node", node, "files", snippets)
		} else if err := p.snippets.Remove(ctx, node, snippets...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// vmNamed reads a VM. It returns nil when the VM is gone, or when its VMID
// now belongs to a VM with another name: VMIDs are used again, and the guest
// list that the VMID came from can be seconds old.
func (p *Provider) vmNamed(ctx context.Context, node string, vmid int, name string) (*pve.VM, error) {
	vm, err := p.api.VM(ctx, node, vmid)
	switch {
	case pve.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case vm.Config == nil:
		return nil, fmt.Errorf("VM %d has no readable configuration", vmid)
	case vm.Config.Name != name:
		p.log.Info("the VMID belongs to another VM now", "vmid", vmid, "expected", name, "found", vm.Config.Name)
		return nil, nil
	}
	return vm, nil
}

// deleteVM stops and deletes a VM that vmNamed returned.
func (p *Provider) deleteVM(ctx context.Context, vm *pve.VM, name string) error {
	if vm.Status != "stopped" {
		if err := p.api.Stop(ctx, vm.Node, vm.VMID); err != nil && !pve.IsNotFound(err) {
			p.log.Warn("stopping the VM failed", "vmid", vm.VMID, "error", err)
		}
		// Stopping takes seconds. Another delete of this runner can finish
		// in that time, and a new runner can take the VMID.
		current, err := p.vmNamed(ctx, vm.Node, vm.VMID, name)
		if err != nil || current == nil {
			return err
		}
	}
	if err := p.api.Delete(ctx, vm.Node, vm.VMID); err != nil && !pve.IsNotFound(err) {
		return err
	}
	return nil
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}
