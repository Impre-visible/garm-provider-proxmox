// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	commonErrors "github.com/cloudbase/garm-provider-common/errors"
	commonParams "github.com/cloudbase/garm-provider-common/params"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

// GetInstance returns the instance whose provider ID (the VM name) is
// instance. It returns a not-found error (exit code 30) if no VM tagged for
// this controller has that name.
func (p *Provider) GetInstance(ctx context.Context, instance string) (commonParams.ProviderInstance, error) {
	guests, err := p.api.Guests(ctx)
	if err != nil {
		return commonParams.ProviderInstance{}, err
	}
	matches := p.ownedByName(guests, instance)
	if len(matches) == 0 {
		return commonParams.ProviderInstance{}, commonErrors.NewNotFoundError("instance %s not found", instance)
	}
	g := matches[0]
	// The status in the cluster listing can be 10 seconds old.
	status, err := p.api.Status(ctx, g.Node, g.VMID)
	switch {
	case pve.IsNotFound(err):
		return commonParams.ProviderInstance{}, commonErrors.NewNotFoundError("instance %s not found", instance)
	case err != nil:
		return commonParams.ProviderInstance{}, err
	}
	g.Status = status
	inst := p.toInstance(g)
	if g.Status == "running" {
		addrs, err := p.api.GuestAddresses(ctx, g.Node, g.VMID)
		if err != nil {
			p.log.Debug("no address from the guest agent", "instance", instance, "error", err)
		}
		for _, a := range addrs {
			inst.Addresses = append(inst.Addresses, commonParams.Address{Address: a, Type: commonParams.PrivateAddress})
		}
	}
	return inst, nil
}

// ListInstances returns the instances of a pool: the VMs tagged with this
// controller and with the pool ID.
func (p *Provider) ListInstances(ctx context.Context, poolID string) ([]commonParams.ProviderInstance, error) {
	guests, err := p.api.Guests(ctx)
	if err != nil {
		return nil, err
	}
	tag := poolTag(poolID)
	out := []commonParams.ProviderInstance{}
	for _, g := range guests {
		if p.owned(g) && (poolID == "" || g.HasTag(tag)) {
			out = append(out, p.toInstance(g))
		}
	}
	return out, nil
}

// DeleteInstance stops and deletes the VM named instance and its cloud-init
// data. A missing VM is not an error.
func (p *Provider) DeleteInstance(ctx context.Context, instance string) error {
	log := p.log.With("command", "DeleteInstance", "instance", instance)
	guests, err := p.api.Guests(ctx)
	if err != nil {
		return err
	}
	targets := p.ownedByName(guests, instance)
	if len(targets) == 0 {
		// A creation interrupted between the clone and the tagging leaves
		// an untagged VM. It is recognised by its description.
		targets = p.untaggedLeftovers(ctx, guests, instance)
	}
	if len(targets) == 0 {
		log.Info("no VM to delete")
		return nil
	}
	var errs []error
	for _, g := range targets {
		if err := p.destroy(ctx, g.Node, g.VMID, g.Name); err != nil {
			errs = append(errs, fmt.Errorf("deleting VM %d: %w", g.VMID, err))
			continue
		}
		log.Info("VM deleted", "vmid", g.VMID, "node", g.Node)
	}
	return errors.Join(errs...)
}

// RemoveAllInstances deletes every VM tagged with this controller.
func (p *Provider) RemoveAllInstances(ctx context.Context) error {
	guests, err := p.api.Guests(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, g := range guests {
		if !p.owned(g) {
			continue
		}
		if err := p.destroy(ctx, g.Node, g.VMID, g.Name); err != nil {
			errs = append(errs, fmt.Errorf("deleting VM %d (%s): %w", g.VMID, g.Name, err))
			continue
		}
		p.log.Info("VM deleted", "command", "RemoveAllInstances", "instance", g.Name, "vmid", g.VMID)
	}
	return errors.Join(errs...)
}

// Start starts the VM named instance.
func (p *Provider) Start(ctx context.Context, instance string) error {
	g, err := p.findOne(ctx, instance)
	if err != nil {
		return err
	}
	status, err := p.api.Status(ctx, g.Node, g.VMID)
	if err != nil {
		return err
	}
	if status == "running" {
		return nil
	}
	if err := p.api.Start(ctx, g.Node, g.VMID); err != nil {
		return err
	}
	p.log.Info("VM started", "instance", instance, "vmid", g.VMID, "node", g.Node)
	return nil
}

// Stop stops the VM named instance. With force, the VM is powered off at
// once; otherwise the guest OS is asked to shut down.
func (p *Provider) Stop(ctx context.Context, instance string, force bool) error {
	g, err := p.findOne(ctx, instance)
	if err != nil {
		return err
	}
	status, err := p.api.Status(ctx, g.Node, g.VMID)
	if err != nil {
		return err
	}
	if status == "stopped" {
		return nil
	}
	if force {
		err = p.api.Stop(ctx, g.Node, g.VMID)
	} else {
		err = p.api.Shutdown(ctx, g.Node, g.VMID)
	}
	if err != nil {
		return err
	}
	p.log.Info("VM stopped", "instance", instance, "vmid", g.VMID, "node", g.Node, "force", force)
	return nil
}

func (p *Provider) findOne(ctx context.Context, instance string) (pve.Guest, error) {
	guests, err := p.api.Guests(ctx)
	if err != nil {
		return pve.Guest{}, err
	}
	matches := p.ownedByName(guests, instance)
	switch len(matches) {
	case 0:
		return pve.Guest{}, commonErrors.NewNotFoundError("instance %s not found", instance)
	case 1:
		return matches[0], nil
	default:
		return pve.Guest{}, fmt.Errorf("%d VMs are named %s", len(matches), instance)
	}
}

// ownedByName returns the owned VMs named name.
func (p *Provider) ownedByName(guests []pve.Guest, name string) []pve.Guest {
	var out []pve.Guest
	for _, g := range guests {
		if g.Name == name && p.owned(g) {
			out = append(out, g)
		}
	}
	return out
}

// untaggedLeftovers returns the VMs in the range named name that have no
// controller tag but carry this controller ID in their description.
func (p *Provider) untaggedLeftovers(ctx context.Context, guests []pve.Guest, name string) []pve.Guest {
	var out []pve.Guest
	for _, g := range guests {
		if g.Name != name || g.Type != "qemu" || g.Template || !p.cfg.InRange(g.VMID) {
			continue
		}
		if hasControllerTag(g) {
			continue // tagged by another controller, or by us (handled by owned)
		}
		vm, err := p.api.VM(ctx, g.Node, g.VMID)
		if err != nil || vm.Config == nil || !p.hasDescriptionMarker(vm.Config.Description) {
			continue
		}
		out = append(out, g)
	}
	return out
}

func hasControllerTag(g pve.Guest) bool {
	for _, t := range g.Tags {
		if strings.HasPrefix(strings.ToLower(t), tagControllerPrefix) {
			return true
		}
	}
	return false
}

// toInstance converts a guest to a GARM instance.
func (p *Provider) toInstance(g pve.Guest) commonParams.ProviderInstance {
	status := commonParams.InstanceStatusUnknown
	switch g.Status {
	case "running":
		status = commonParams.InstanceRunning
	case "stopped":
		status = commonParams.InstanceStopped
	}
	return commonParams.ProviderInstance{
		ProviderID: g.Name,
		Name:       g.Name,
		OSType:     commonParams.Linux,
		Status:     status,
	}
}
