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

// snippetFileNames are the names of the user-data, meta-data and
// network-config snippets of an instance.
func snippetFileNames(name string) (user, meta, network string) {
	return name + "-user-data.yaml", name + "-meta-data.yaml", name + "-network-config.yaml"
}

// attachCloudInit stores the cloud-init data of a new VM and returns the
// config changes that attach it. mac is the MAC address of net0, "" when
// unknown: the network config then comes from cloud-init or Proxmox.
func (p *Provider) attachCloudInit(ctx context.Context, node string, vmid int, name string, cfg *proxmox.VirtualMachineConfig, userData, mac string) (map[string]string, []string, error) {
	switch p.cfg.CloudInit.Method {
	case config.CloudInitISO:
		return p.attachISO(ctx, node, name, cfg, userData, mac)
	case config.CloudInitSnippet:
		return p.attachSnippet(ctx, node, vmid, name, cfg, userData, mac)
	default:
		return nil, nil, fmt.Errorf("unknown cloud-init method %q", p.cfg.CloudInit.Method)
	}
}

// attachISO uploads a NoCloud ISO and attaches it as a CD-ROM. The
// Proxmox cloud-init drives of the template are removed so that the guest
// sees a single NoCloud source.
func (p *Provider) attachISO(ctx context.Context, node, name string, cfg *proxmox.VirtualMachineConfig, userData, mac string) (map[string]string, []string, error) {
	file := isoFileName(name)
	if !cloudinit.ValidFileName(file) {
		return nil, nil, fmt.Errorf("invalid ISO file name %q", file)
	}
	network := ""
	if mac != "" {
		network = networkConfig(mac)
	}
	iso, err := cloudinit.NoCloudISO(userData, cloudinit.MetaData(name, name), network)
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

// attachSnippet writes the user-data, meta-data and network-config snippets
// over SSH and points the Proxmox cloud-init drive at them with cicustom.
func (p *Provider) attachSnippet(ctx context.Context, node string, vmid int, name string, cfg *proxmox.VirtualMachineConfig, userData, mac string) (map[string]string, []string, error) {
	if p.snippets == nil {
		return nil, nil, errors.New("the snippet method needs [cloud_init.ssh] settings")
	}
	userFile, metaFile, networkFile := snippetFileNames(name)
	if err := p.snippets.Write(ctx, node, userFile, []byte(userData)); err != nil {
		return nil, nil, err
	}
	if err := p.snippets.Write(ctx, node, metaFile, []byte(cloudinit.MetaData(name, name))); err != nil {
		return nil, nil, err
	}
	storage := p.cfg.CloudInit.Storage
	cicustom := fmt.Sprintf("user=%s:snippets/%s,meta=%s:snippets/%s", storage, userFile, storage, metaFile)
	// A template with an ipconfig0 keeps the network config that Proxmox
	// writes from it.
	_, hasIPConfig := cfg.IPConfigs["ipconfig0"]
	if !hasIPConfig && mac != "" {
		if err := p.snippets.Write(ctx, node, networkFile, []byte(networkConfig(mac))); err != nil {
			return nil, nil, err
		}
		cicustom += fmt.Sprintf(",network=%s:snippets/%s", storage, networkFile)
	}
	set := map[string]string{"cicustom": cicustom}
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
	// for the interface. Ask for DHCP when there is no network snippet.
	if !hasIPConfig && mac == "" {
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
	userFile, metaFile, networkFile := snippetFileNames(name)
	for _, part := range strings.Split(cfg.CICustom, ",") {
		_, vol, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		for _, f := range []string{userFile, metaFile, networkFile} {
			if strings.HasSuffix(vol, ":snippets/"+f) {
				snippets = append(snippets, f)
			}
		}
	}
	return isos, snippets
}

// destroy stops and deletes a VM, then removes its cloud-init data. It
// does not check ownership: callers do.
func (p *Provider) destroy(ctx context.Context, node string, vmid int, name string) error {
	var isos, snippets []string
	vm, err := p.api.VM(ctx, node, vmid)
	gone := pve.IsNotFound(err)
	switch {
	case err == nil:
		isos, snippets = cloudInitArtifacts(vm.Config, name)
	case !gone:
		// Still try to delete the VM: a config we cannot read must not
		// leave a runner behind.
		p.log.Warn("cannot read the VM before deleting it", "vmid", vmid, "error", err)
	}
	if !gone {
		if vm == nil || vm.Status != "stopped" {
			if err := p.api.Stop(ctx, node, vmid); err != nil && !pve.IsNotFound(err) {
				p.log.Warn("stopping the VM failed", "vmid", vmid, "error", err)
			}
		}
		if err := p.api.Delete(ctx, node, vmid); err != nil && !pve.IsNotFound(err) {
			return err
		}
	}

	// Remove the files the configured method creates even if the VM config
	// did not reference them yet (creation failed before attaching them).
	switch p.cfg.CloudInit.Method {
	case config.CloudInitISO:
		isos = appendUnique(isos, fmt.Sprintf("%s:iso/%s", p.cfg.CloudInit.Storage, isoFileName(name)))
	case config.CloudInitSnippet:
		u, m, n := snippetFileNames(name)
		snippets = appendUnique(appendUnique(appendUnique(snippets, u), m), n)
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

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}
