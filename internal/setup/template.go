// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/cloudinit"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// ensureTemplates makes sure every selected node has the runner template.
// With shared disk storage one template serves the whole cluster.
func (s *session) ensureTemplates(ctx context.Context) error {
	s.templates = map[string]int{}
	s.usedVMIDs = map[int]bool{}
	for _, g := range s.guests {
		s.usedVMIDs[g.VMID] = true
	}
	nodes := s.nodes
	if s.diskStorage.Shared && len(s.nodes) > 1 {
		s.crossNode = true
		nodes = s.nodes[:1]
		for _, n := range s.nodes {
			if g, ok := s.findTemplate(n); ok {
				nodes = []string{g.Node}
				break
			}
		}
	}
	for _, node := range nodes {
		vmid, err := s.ensureTemplate(ctx, node)
		if err != nil {
			return err
		}
		s.templates[node] = vmid
	}
	return nil
}

// findTemplate returns the template built by init on node.
func (s *session) findTemplate(node string) (pve.Guest, bool) {
	for _, g := range s.guests {
		if g.Type == "qemu" && g.Node == node && g.Name == s.image.Template && g.Template && g.HasTag(templateTag) {
			return g, true
		}
	}
	return pve.Guest{}, false
}

func (s *session) ensureTemplate(ctx context.Context, node string) (int, error) {
	name := s.image.Template
	s.ui.Step("Template %s on %s", name, node)

	old, hasOld := s.findTemplate(node)
	for _, g := range s.guests {
		if g.Type != "qemu" || g.Node != node || !strings.HasPrefix(g.Name, name) {
			continue
		}
		ours := g.HasTag(templateTag) && g.VMID >= s.vmidMin && g.VMID <= s.vmidMax
		switch {
		case g.Name == name && !g.Template && !ours:
			return 0, fmt.Errorf("VM %d on %s is named %s but is not a template built by init: rename it", g.VMID, node, name)
		case ours && (g.Name == name+"-build" || (g.Name == name && !g.Template)):
			// Left over by an interrupted run.
			s.ui.Info("removing VM %d (%s), left over by an earlier run", g.VMID, g.Name)
			if err := s.destroy(ctx, node, g.VMID); err != nil {
				return 0, err
			}
			delete(s.usedVMIDs, g.VMID)
		case ours && g.Template && strings.HasPrefix(g.Name, name+"-old-"):
			// Replaced by a rebuild: delete it once its last clone is gone.
			if err := s.api.Delete(ctx, node, g.VMID); err == nil {
				s.ui.Info("removed the replaced template %s (VMID %d)", g.Name, g.VMID)
				delete(s.usedVMIDs, g.VMID)
			}
		}
	}

	if hasOld && !s.o.RebuildTemplate {
		s.ui.Info("already exists (VMID %d); use --rebuild-template to build it again", old.VMID)
		return old.VMID, nil
	}

	vmid, err := s.pickTemplateVMID(ctx)
	if err != nil {
		return 0, err
	}
	if err := s.buildTemplate(ctx, node, vmid); err != nil {
		return 0, err
	}

	// The provider finds the template by its name, so a template must have
	// it at every moment, and nothing else: the new one, built as
	// <name>-build, takes it once it is a template, then the old one gives
	// it up. In between, the provider may clone either.
	if err := s.api.SetConfig(ctx, node, vmid, map[string]string{"name": name}, nil); err != nil {
		return 0, err
	}
	s.ui.Info("template %s ready (VMID %d)", name, vmid)
	renamed := ""
	if hasOld {
		renamed = fmt.Sprintf("%s-old-%d", name, old.VMID)
		if err := s.api.SetConfig(ctx, node, old.VMID, map[string]string{"name": renamed}, nil); err != nil {
			return 0, fmt.Errorf("the new template (VMID %d) is ready but the old one (VMID %d) could not be renamed: %w", vmid, old.VMID, err)
		}
	}
	if hasOld {
		if err := s.api.Delete(ctx, node, old.VMID); err != nil {
			s.ui.Info("the old template still has linked clones: renamed it %s; a later run removes it", renamed)
		} else {
			s.ui.Info("removed the old template (VMID %d)", old.VMID)
		}
	}
	return vmid, nil
}

// pickTemplateVMID returns --template-vmid, or the highest free VMID of
// the range.
func (s *session) pickTemplateVMID(ctx context.Context) (int, error) {
	if id := s.o.TemplateVMID; id != 0 && !s.usedVMIDs[id] {
		s.o.TemplateVMID = 0 // only for the first template
		free, err := s.api.VMIDFree(ctx, id)
		if err != nil {
			return 0, err
		}
		if !free {
			return 0, fmt.Errorf("--template-vmid %d is already used", id)
		}
		s.usedVMIDs[id] = true
		return id, nil
	}
	for id := s.vmidMax; id >= s.vmidMin; id-- {
		if s.usedVMIDs[id] {
			continue
		}
		free, err := s.api.VMIDFree(ctx, id)
		if err != nil {
			return 0, err
		}
		if free {
			s.usedVMIDs[id] = true
			return id, nil
		}
	}
	return 0, fmt.Errorf("no free VMID left in %d-%d for the template", s.vmidMin, s.vmidMax)
}

// buildTemplate imports the cloud image into a new VM, boots it once so
// that cloud-init installs the runner dependencies and powers it off, then
// converts it to a template.
func (s *session) buildTemplate(ctx context.Context, node string, vmid int) error {
	name := s.image.Template
	imageVol, sum, err := s.downloadImage(ctx, node)
	if err != nil {
		return err
	}
	defer s.removeVolume(node, imageVol)

	isoName := fmt.Sprintf("garm-template-setup-%d.iso", vmid)
	instanceID := fmt.Sprintf("garm-template-setup-%d-%d", vmid, s.env.Now().Unix())
	iso, err := cloudinit.NoCloudISO(setupUserData(s.docker), cloudinit.MetaData(instanceID, "garm-template"), "")
	if err != nil {
		return err
	}
	if err := s.api.UploadISO(ctx, node, s.isoStorage, isoName, iso); err != nil {
		return err
	}
	isoVol := s.isoStorage + ":iso/" + isoName
	defer s.removeVolume(node, isoVol)

	net0 := "virtio,bridge=" + s.bridge
	if s.vlan != 0 {
		net0 += fmt.Sprintf(",tag=%d", s.vlan)
	}
	docker := "yes"
	if !s.docker {
		docker = "no"
	}
	desc := fmt.Sprintf("GARM runner template built by garm-provider-proxmox init %s on %s.\n\nImage: %s\n%s: %s\nDocker: %s\n",
		version.Version, s.env.Now().UTC().Format("2006-01-02"), s.image.URL, strings.ToUpper(s.image.SumAlgo), sum, docker)
	s.ui.Info("creating VM %d from %s", vmid, path.Base(s.image.URL))
	err = s.api.CreateVM(ctx, node, vmid, map[string]string{
		"name":        name + "-build",
		"description": desc,
		"tags":        templateTag,
		"ostype":      "l26",
		// x86-64-v2 runs on every 64-bit CPU of the last 15 years, including
		// hosts without AVX.
		"cpu":     "x86-64-v2-AES",
		"cores":   "2",
		"memory":  "2048",
		"scsihw":  "virtio-scsi-single",
		"scsi0":   fmt.Sprintf("%s:0,import-from=%s,discard=on,iothread=1", s.diskStorage.ID, imageVol),
		"boot":    "order=scsi0",
		"net0":    net0,
		"serial0": "socket",
		"vga":     "serial0",
		"agent":   "enabled=1",
		"ide2":    isoVol + ",media=cdrom",
	})
	if err != nil {
		return err
	}
	if err := s.api.ResizeDisk(ctx, node, vmid, "scsi0", TemplateDiskSize); err != nil && !strings.Contains(err.Error(), "shrink") {
		return err
	}

	s.ui.Info("booting VM %d once to install the packages; this takes a few minutes", vmid)
	if err := s.api.Start(ctx, node, vmid); err != nil {
		return err
	}
	if err := s.waitForSetup(ctx, node, vmid); err != nil {
		s.ui.Warn("VM %d (%s-build) is kept so that you can look at it; the next run of init removes it", vmid, name)
		return err
	}

	// Still named <name>-build: ensureTemplate gives it its name.
	if err := s.api.SetConfig(ctx, node, vmid, nil, []string{"ide2"}); err != nil {
		return err
	}
	return s.api.ConvertToTemplate(ctx, node, vmid)
}

// downloadImage makes node download the cloud image into the ISO storage
// and returns its volume ID and checksum.
func (s *session) downloadImage(ctx context.Context, node string) (volid, sum string, err error) {
	if s.imageSum == "" {
		s.ui.Info("fetching the checksum of %s", path.Base(s.image.URL))
		if s.imageSum, err = fetchChecksum(ctx, s.env.HTTPClient, s.image); err != nil {
			return "", "", err
		}
	}
	file := s.image.Template + ".qcow2"
	volid = s.isoStorage + ":import/" + file
	vols, err := s.api.Volumes(ctx, node, s.isoStorage, "import")
	if err != nil {
		return "", "", err
	}
	for _, v := range vols {
		if v == volid {
			s.removeVolume(node, volid) // left over by an earlier run, maybe outdated
		}
	}
	s.ui.Info("downloading %s on %s (checked with %s)", s.image.URL, node, s.image.SumAlgo)
	err = s.api.DownloadURL(ctx, node, s.isoStorage, pve.Download{
		URL: s.image.URL, Content: "import", Filename: file,
		Checksum: s.imageSum, ChecksumAlgorithm: s.image.SumAlgo,
	})
	if err != nil {
		return "", "", fmt.Errorf("%w (the node needs Internet access)", err)
	}
	return volid, s.imageSum, nil
}

func (s *session) removeVolume(node, volid string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	storage, _, _ := strings.Cut(volid, ":")
	if err := s.api.DeleteVolume(ctx, node, storage, volid); err != nil && !pve.IsNotFound(err) {
		s.ui.Warn("could not remove %s: %v", volid, err)
	}
}

// destroy stops and deletes a VM.
func (s *session) destroy(ctx context.Context, node string, vmid int) error {
	status, err := s.api.Status(ctx, node, vmid)
	if pve.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "stopped" {
		if err := s.api.Stop(ctx, node, vmid); err != nil {
			return err
		}
	}
	return s.api.Delete(ctx, node, vmid)
}

// waitForSetup waits until the setup VM powers itself off, which the setup
// script only allows after success. Meanwhile it reports the progress that
// the guest agent can read.
func (s *session) waitForSetup(ctx context.Context, node string, vmid int) error {
	deadline := s.env.Now().Add(TemplateSetupTimeout)
	last := ""
	for {
		status, err := s.api.Status(ctx, node, vmid)
		if err != nil {
			return err
		}
		if status == "stopped" {
			s.ui.Info("setup finished, VM %d powered off", vmid)
			return nil
		}
		if content, err := s.api.AgentReadFile(ctx, node, vmid, setupStatusFile); err == nil {
			st := strings.TrimSpace(content)
			if st != last && st != "" {
				s.ui.Info("setup: %s", st)
				last = st
			}
			if strings.HasPrefix(st, "failed") {
				return fmt.Errorf("the template setup %s%s", st, s.setupLogTail(ctx, node, vmid))
			}
		}
		if s.env.Now().After(deadline) {
			return fmt.Errorf("the template setup did not finish within %s: open the console of VM %d on %s to see why", TemplateSetupTimeout, vmid, node)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(TemplatePollInterval):
		}
	}
}

func (s *session) setupLogTail(ctx context.Context, node string, vmid int) string {
	content, err := s.api.AgentReadFile(ctx, node, vmid, setupLogFile)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	return "\nLast lines of " + setupLogFile + " in the VM:\n" + strings.Join(lines, "\n")
}
